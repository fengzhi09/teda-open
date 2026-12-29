package taskruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"teda/internal/codingsop"
	"teda/internal/feedback"
	"teda/internal/runmodel"
)

// CodingFeedbackHostResolver binds the original workspace to a trusted host registration.
type CodingFeedbackHostResolver func(context.Context, runmodel.RunSpec, string, []string) (feedback.HostIdentity, CodingFeedbackScorer, *slog.Logger, bool)

type CodingFeedbackScorer func(context.Context, CodingFeedbackInput) *float64

type CodingFeedbackInput struct {
	Goal               string
	ScorerVersion      string
	DecisionRef        string
	ChangeScopeCount   int
	ReadRootCount      int
	CheckCount         int
	GoalAssertionCount int
}

func (rt *Runtime) SetCodingFeedbackHostResolver(resolve CodingFeedbackHostResolver) {
	rt.codingFeedbackMu.Lock()
	defer rt.codingFeedbackMu.Unlock()
	if rt.stopCodingFeedback != nil {
		rt.stopCodingFeedback()
	}
	rt.codingFeedback = resolve
	if resolve != nil {
		rt.codingFeedbackCtx, rt.stopCodingFeedback = context.WithCancel(context.Background())
		rt.codingFeedbackSlots = make(chan struct{}, 4)
	}
}

// CodingFeedbackHandlingID identifies one accepted problem across attempts of the same bound task.
func CodingFeedbackHandlingID(layer, taskID, goalRevision string) string {
	return codingFeedbackID("handling", layer, taskID, goalRevision)
}

func codingFeedbackID(kind string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "coding-" + kind + "-" + fmt.Sprintf("%x", sum)
}

type codingFeedbackRun struct {
	ctx    context.Context
	host   feedback.HostIdentity
	labels feedback.HostLabels
	score  CodingFeedbackScorer
	logger *slog.Logger
	slots  chan struct{}
}

func (s *sopSession) initCodingFeedback(ctx context.Context) {
	if os.Getenv(feedback.HostConfigEnv) == "" || s.sopCfg.GoalID == "" || s.sopCfg.GoalRevision == "" {
		return
	}
	s.rt.codingFeedbackMu.RLock()
	resolve := s.rt.codingFeedback
	observerCtx, slots := s.rt.codingFeedbackCtx, s.rt.codingFeedbackSlots
	s.rt.codingFeedbackMu.RUnlock()
	if resolve == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	host, score, logger, ok := resolve(ctx, s.spec, s.origSourceRoot, s.origReadOnly)
	if !ok {
		return
	}
	grant, err := feedback.LookupHost(ctx, host)
	r := &codingFeedbackRun{ctx: observerCtx, host: host, score: score, logger: logger, slots: slots}
	if err != nil {
		r.report("binding", err)
		return
	}
	if !grant.Collect {
		r.report("binding", feedback.ErrDenied)
		return
	}
	if len(grant.Labels) != 1 {
		r.report("binding", feedback.ErrInvalid)
		return
	}
	r.host.PermissionScope, r.host.ScorerVersion = grant.PermissionScope, grant.ScorerVersion
	r.labels = grant.Labels[0]
	s.feedback = r
}

func (s *sopSession) codingHandling(layer string) feedback.Handling {
	l := s.feedback.labels
	actor, version, category := "coding-domain", "coding-sop@1", "domain-validation"
	if layer == "L2" {
		actor = codingFeedbackID("actor", s.spec.Spec.Runtime.Ref)
		version = codingFeedbackID("version", s.spec.Spec.Runtime.Digest, codingsop.PlanPromptID)
		category = "change-planning"
	}
	return feedback.Handling{
		ID:      CodingFeedbackHandlingID(layer, s.taskID, s.goalRev),
		IssueID: codingFeedbackID("issue", layer, s.taskID, s.goalRev),
		TaskID:  s.taskID, RunID: string(s.spec.Run), Layer: layer, ActorID: actor, ActorVersion: version,
		GoalRevision: s.goalRev, BSPID: l.BSPID, BSPRevision: l.BSPRevision, Industry: l.Industry,
		Profession: l.Profession, Category: category,
	}
}

func (s *sopSession) codingFeedbackFact(at time.Time, keys ...string) feedback.Fact {
	return feedback.Fact{
		EventID:    codingFeedbackID("event", keys...),
		EvidenceID: codingFeedbackID("evidence", append(keys, string(s.spec.Run))...),
		At:         at,
	}
}

func (s *sopSession) startCodingFeedback(ctx context.Context, trace codingsop.NodeTrace) {
	if s.feedback == nil {
		return
	}
	var layer string
	switch trace.ID {
	case "brief":
		layer = "L3"
	case "plan":
		layer = "L2"
	default:
		return
	}
	h := s.codingHandling(layer)
	accept := s.codingFeedbackFact(trace.StartedAt, h.ID, "accepted")
	accept.Handling = &h
	facts := []feedback.Fact{accept}
	if layer == "L2" {
		domain := s.codingHandling("L3")
		delegate := s.codingFeedbackFact(trace.StartedAt, h.ID, "delegated")
		delegate.Delegation = &feedback.Delegation{
			TaskID: h.TaskID, RunID: h.RunID, FromLayer: "L3", ToLayer: "L2", FromID: domain.ActorID, ToID: h.ActorID,
			ActorVersion: h.ActorVersion, BSPID: h.BSPID, BSPRevision: h.BSPRevision, Industry: h.Industry, Profession: h.Profession,
		}
		facts = append(facts, delegate)
	}
	s.feedback.record(ctx, facts...)
}

func (r *codingFeedbackRun) record(ctx context.Context, facts ...feedback.Fact) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := feedback.RecordHost(ctx, r.host, facts...); err != nil {
		r.report("record", err)
		return false
	}
	return true
}

func (r *codingFeedbackRun) report(phase string, err error) {
	if r.logger == nil || errors.Is(err, context.Canceled) {
		return
	}
	switch {
	case errors.Is(err, feedback.ErrConflict):
		// The first acceptance and the first receipt for each decision retain their original times.
		r.logger.Debug("编程反馈已登记或缺少关联回执", "phase", phase)
	case errors.Is(err, feedback.ErrDenied):
		r.logger.Info("编程反馈采集当前无授权", "phase", phase)
	default:
		r.logger.Warn("编程反馈缺少证据", "phase", phase)
	}
}

func codingDecisionLayer(trace codingsop.NodeTrace) string {
	switch trace.ID {
	case "plan":
		return "L2"
	case "spec", "standards":
		return "L3"
	default:
		return ""
	}
}

func (s *sopSession) codingDecisionFact(trace codingsop.NodeTrace, layer string, score *float64) feedback.Fact {
	id := CodingFeedbackHandlingID(layer, s.taskID, s.goalRev)
	at := trace.StartedAt.Add(trace.Duration)
	order, phase := 1, "decision"
	if score != nil {
		order, phase = 2, "score"
		// A subsequent score becomes available when the local model returns.
		at = s.rt.now()
	}
	f := s.codingFeedbackFact(at, id, trace.ID, phase)
	f.Decision = &feedback.Decision{HandlingID: id, PointID: trace.ID, Order: order, Score: score}
	return f
}

func (s *sopSession) finishCodingFeedback(trace codingsop.NodeTrace) {
	r := s.feedback
	if r == nil {
		return
	}
	if layer := codingDecisionLayer(trace); layer != "" {
		if r.record(r.ctx, s.codingDecisionFact(trace, layer, nil)) {
			s.scoreCodingDecision(trace, layer)
		}
	}
	if trace.Status != codingsop.NodeStatusPassed {
		return
	}
	if trace.ID != "verdict" {
		return
	}
	id := CodingFeedbackHandlingID("L3", s.taskID, s.goalRev)
	f := s.codingFeedbackFact(trace.StartedAt.Add(trace.Duration), id, "resolved")
	f.Disposition = &feedback.Disposition{HandlingID: id, Outcome: "direct"}
	r.record(r.ctx, f)
	s.resolveCodingPlanFeedback(f.At)
}

func (s *sopSession) resolveCodingPlanFeedback(at time.Time) {
	s.mu.Lock()
	adopted := s.planDigest != "" && s.grantID != "" && s.frozenCand != nil &&
		s.realVer != nil && s.realVer.Verdict == runmodel.VerdictVerified && s.realVer.BelongsTo(*s.frozenCand)
	s.mu.Unlock()
	if !adopted {
		return
	}
	r := s.feedback
	id := CodingFeedbackHandlingID("L2", s.taskID, s.goalRev)
	f := s.codingFeedbackFact(at, id, "resolved")
	f.Disposition = &feedback.Disposition{HandlingID: id, Outcome: "direct"}
	s.rt.wg.Add(1)
	go func() {
		defer s.rt.wg.Done()
		ctx, cancel := context.WithTimeout(r.ctx, time.Second)
		defer cancel()
		var cursor int64
		const pageSize = 500
		for {
			rows, err := feedback.PageHost(ctx, r.host, cursor, pageSize)
			if err != nil {
				r.report("plan_assistance", err)
				return
			}
			for _, receipt := range rows {
				ask := receipt.Fact.Ask
				if ask != nil && ask.HandlingID == id && ask.Phase == "answered" && !receipt.Fact.At.After(at) {
					// Delivery of an answer does not establish whether the planner used it.
					if r.logger != nil {
						r.logger.Info("编程规划收到咨询答复，缺少采用证据")
					}
					return
				}
				cursor = receipt.Sequence
			}
			if len(rows) < pageSize {
				break
			}
		}
		r.record(ctx, f)
	}()
}

func (s *sopSession) scoreCodingDecision(trace codingsop.NodeTrace, layer string) {
	r := s.feedback
	if r.score == nil || !feedback.SupportsConfusionScorer(r.host.ScorerVersion) {
		return
	}
	select {
	case r.slots <- struct{}{}:
	case <-r.ctx.Done():
		return
	default:
		r.report("score_queue", errors.New("scoring capacity exhausted"))
		return
	}
	input := CodingFeedbackInput{
		Goal: s.spec.Spec.Goal, DecisionRef: trace.Ref, ScorerVersion: r.host.ScorerVersion,
		ChangeScopeCount:   len(s.buildRunRequest().Goal.AllowedPaths),
		ReadRootCount:      len(s.origReadOnly),
		CheckCount:         len(s.spec.Spec.Verification.Checks),
		GoalAssertionCount: len(s.spec.Spec.Verification.GoalAssertions),
	}
	s.rt.wg.Add(1)
	go func() {
		defer s.rt.wg.Done()
		defer func() { <-r.slots }()
		ctx, cancel := context.WithTimeout(r.ctx, 75*time.Second)
		defer cancel()
		grant, err := feedback.LookupHost(ctx, r.host)
		if err != nil {
			r.report("score_binding", err)
			return
		}
		if !grant.Collect {
			r.report("score_binding", feedback.ErrDenied)
			return
		}
		score := r.score(ctx, input)
		if score == nil {
			if err := ctx.Err(); err != nil {
				r.report("score", err)
				return
			}
			r.report("score", errors.New("local score unavailable"))
			return
		}
		r.record(ctx, s.codingDecisionFact(trace, layer, score))
	}()
}
