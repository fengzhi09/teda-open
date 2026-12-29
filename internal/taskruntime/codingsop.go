package taskruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

const (
	defaultCodingReleaseRef = "teda/coding@1"
	defaultApprovalTTL      = 10 * time.Minute
	defaultHostRuleFile     = "coding-rules.md"

	maxRuleFileBytes  = 64 << 10
	maxRuleTotalBytes = 256 << 10
)

// CodingSOPConfig 为编码套件 DAG 路径提供可选的宿主适配器。
// 任意字段留空时，taskruntime 仍通过已注入的 Preparer / Executor / Verifier 与 Permission 通道
// 驱动真实流程，不伪造缺失的计划或授权，不在主机执行不可信代码。
type CodingSOPConfig struct {
	PlanModel       codingsop.ModelCaller
	Approve         func(ctx context.Context, req codingsop.ApprovalRequest, run runmodel.RunSpec) (codingsop.ApprovalDecision, error)
	CheckBaseline   func(ctx context.Context, spec runmodel.RunSpec, baseline codingsop.BaselineSnapshot, grant codingsop.ChangeGrant) (codingsop.BaselineEvidence, error)
	RunBehavior     func(ctx context.Context, spec runmodel.RunSpec, cand runmodel.Candidate, snap codingsop.VerificationSnapshot) (codingsop.CheckReport, runmodel.VerificationResult, error)
	ReviewSpec      codingsop.CheckFunc
	ReviewStandards codingsop.CheckFunc
	ApprovalTTL     time.Duration
	// RuleFiles 限定受信宿主允许从只读参考目录按路径加载的受限规则文件白名单（规范相对路径）。
	// 为 nil 时仅尝试顶层约定文件 coding-rules.md；为空切片时禁止从只读目录读取任何文件；绝不遍历整个目录。
	RuleFiles []string
}

// CodingBaselineChecker 是 Verifier 的可选扩展，用于在受信隔离环境中检查基线是否复现目标差异。
type CodingBaselineChecker interface {
	CheckBaseline(ctx context.Context, spec runmodel.RunSpec, baseline codingsop.BaselineSnapshot, grant codingsop.ChangeGrant) (codingsop.BaselineEvidence, error)
}

type liveSOPNodeKey struct {
	releaseRef        string
	goalID            string
	goalRevision      string
	nodeID            string
	startedAtUnixNano int64
}

var (
	liveSOPNodesMu sync.Mutex
	liveSOPNodes   = map[liveSOPNodeKey]int{}
)

func liveSOPNodeKeyFor(summary *CodingSOPSummary, node codingsop.NodeTrace) liveSOPNodeKey {
	return liveSOPNodeKey{
		releaseRef:        summary.ReleaseRef,
		goalID:            summary.GoalID,
		goalRevision:      summary.GoalRevision,
		nodeID:            node.ID,
		startedAtUnixNano: node.StartedAt.UTC().UnixNano(),
	}
}

func registerLiveSOPNode(k liveSOPNodeKey) {
	liveSOPNodesMu.Lock()
	liveSOPNodes[k]++
	liveSOPNodesMu.Unlock()
}

func unregisterLiveSOPNode(k liveSOPNodeKey) {
	liveSOPNodesMu.Lock()
	if n := liveSOPNodes[k]; n <= 1 {
		delete(liveSOPNodes, k)
	} else {
		liveSOPNodes[k] = n - 1
	}
	liveSOPNodesMu.Unlock()
}

func isLiveSOPNode(k liveSOPNodeKey) bool {
	liveSOPNodesMu.Lock()
	ok := liveSOPNodes[k] > 0
	liveSOPNodesMu.Unlock()
	return ok
}

type sopSession struct {
	feedback        *codingFeedbackRun
	retryExperience RetryExperienceReport
	rt              *Runtime
	taskID          string
	releaseRef      string
	goalRev         string
	origSourceRoot  string
	origReadOnly    []string
	taskDir         string
	run             *runRecord
	spec            runmodel.RunSpec
	sopCfg          *runmodel.CodingSOPSpec
	hostCfg         CodingSOPConfig
	obs             *runObserver
	w               *runWorker
	runCancel       context.CancelFunc

	mu                sync.Mutex
	planDigest        string
	grantID           string
	frozenCand        *runmodel.Candidate
	candContentDigest string
	realVer           *runmodel.VerificationResult
	execFailure       *Failure
	freezeFailure     *Failure
	checkFailure      *Failure
	reconciling       bool
	stopIntercepted   bool
	steerReplan       bool
	traces            []codingsop.NodeTrace
	liveKey           liveSOPNodeKey
	hasLiveKey        bool
}

// runBoundedSOPCall 在非执行器 SOP 节点上统一遵守显式 StopInFlightOnTimeLimit 策略：
// 收到 budgetStopCh 时取消子上下文并在 StopGrace 内等待返回；超时未返回即进入 reconciling，
// 绝不将超时视作已停，也绝不自动启动新任务。
func runBoundedSOPCall[T any](s *sopSession, ctx context.Context, cancel context.CancelFunc, label string, fn func() (T, error)) (T, error) {
	val, err, unconfirmed := runWithBudgetStopGrace(ctx, cancel, s.w, s.rt.cfg.StopGrace, fn)
	if unconfirmed {
		setLocked(&s.mu, &s.reconciling, true)
		s.clearLiveNode()
		_ = s.rt.finish(s.taskID, s.spec.Run, StageReconciling,
			failure(FailureStopUnconfirmed, label+" did not return within stop grace after budget time limit"),
			"budget time limit stop unconfirmed; reconciling")
		var zero T
		return zero, ErrStopUnconfirmed
	}
	if s.rt.stopRequested(s.taskID) {
		setLocked(&s.mu, &s.stopIntercepted, true)
		var zero T
		return zero, errStopIntent
	}
	if reason := s.w.getBudgetStopReason(); reason != "" {
		var zero T
		return zero, s.fail(&s.execFailure, FailureBudgetTimeLimit, reason)
	}
	return val, err
}

// runCodingSOPLifecycle 使用 codingsop 13 节点 DAG 驱动真实 L2 执行与三项独立验收。
// Prepare 已在入口完成；所有写入、停机确认、冻结、验收、暂停与取消契约均与单步路径保持一致。
func (rt *Runtime) runCodingSOPLifecycle(
	taskID string,
	origSourceRoot string,
	taskDir string,
	run *runRecord,
	spec runmodel.RunSpec,
	runCtx context.Context,
	runCancel context.CancelFunc,
	w *runWorker,
) {
	var hostCfg CodingSOPConfig
	if rt.cfg.CodingSOP != nil {
		hostCfg = *rt.cfg.CodingSOP
	}
	taskRev, origRO := rt.taskMetaForSOP(taskID)
	dagCtx, dagCancel := ctxWithWorkerStop(runCtx, w, 0)
	defer dagCancel()

	// 启动前先检查停止意图，避免已取消/已暂停的 run 进入任何节点。
	if stage, ok := rt.stageOf(taskID); !ok {
		return
	} else if stage == StageCancelRequested {
		rt.finish(taskID, spec.Run, StageCanceled, nil, "canceled before coding sop start")
		return
	} else if stage == StagePauseRequested {
		rt.pauseRun(taskID, spec)
		return
	}

	sopCfg := spec.Spec.CodingSOP
	sess := &sopSession{
		rt:             rt,
		taskID:         taskID,
		releaseRef:     nonEmptyTrimmed(sopCfg.ReleaseRef, defaultCodingReleaseRef),
		goalRev:        nonEmptyTrimmed(sopCfg.GoalRevision, fmt.Sprintf("%s-r%d", taskID, taskRev)),
		origSourceRoot: origSourceRoot,
		origReadOnly:   origRO,
		taskDir:        taskDir,
		run:            run,
		spec:           spec,
		sopCfg:         sopCfg,
		hostCfg:        hostCfg,
		obs:            &runObserver{rt: rt, w: w, taskID: taskID, run: spec.Run, epoch: spec.GrantEpoch, phase: UsagePhaseImplement},
		w:              w,
		runCancel:      runCancel,
	}
	defer sess.clearLiveNode()
	sess.initCodingFeedback(dagCtx)

	sopWatchCtx, sopWatchCancel := context.WithCancel(dagCtx)
	sopWatchDone := rt.startBudgetWatcher(sopWatchCtx, taskID, spec, "coding_sop", w)
	report, runErr := codingsop.Run(dagCtx, sess.buildRunRequest(), sess.buildDeps())
	sopWatchCancel()
	<-sopWatchDone
	w.setBudgetPhase("")
	sess.settleOutcome(report, runErr)
}

func (rt *Runtime) taskMetaForSOP(taskID string) (uint64, []string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		return 0, nil
	}
	return t.Revision, slices.Clone(t.Spec.Workspace.ReadOnly)
}

func nonEmptyTrimmed(v, fallback string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return fallback
}

func setLocked[T any](mu *sync.Mutex, dst *T, v T) {
	mu.Lock()
	*dst = v
	mu.Unlock()
}

func (s *sopSession) fail(dst **Failure, kind FailureKind, reason string) error {
	setLocked(&s.mu, dst, failure(kind, reason))
	return errors.New(reason)
}

func activeTaskForRun(st *persisted, taskID string, run runmodel.RunID) (*taskRecord, error) {
	t := st.Tasks[taskID]
	if t == nil || t.Active == nil || t.Active.Spec.Run != run {
		return nil, errStaleRun
	}
	return t, nil
}

func (s *sopSession) buildRunRequest() codingsop.RunRequest {
	allowed := s.sopCfg.AllowedPaths
	if review := s.sopCfg.ReviewedPlan; review != nil {
		allowed = review.AllowedPaths
	} else if len(allowed) == 0 {
		allowed = s.spec.Spec.Verification.AllowedPaths
	}
	ref := strings.TrimSpace(s.spec.Spec.Verification.Ref)
	ver := strings.TrimSpace(s.spec.Spec.Verification.Digest)
	return codingsop.RunRequest{
		RunID:        string(s.spec.Run),
		ReleaseRef:   s.releaseRef,
		WorkspaceRef: s.spec.Spec.Workspace.Root,
		SourceRefs:   slices.Clone(s.spec.Spec.Workspace.ReadOnly),
		Goal: codingsop.GoalBrief{
			GoalRevision: s.goalRev,
			Title:        nonEmptyTrimmed(s.sopCfg.Title, truncate(strings.TrimSpace(s.spec.Spec.Goal), 96)),
			Behavior:     s.spec.Spec.Goal,
			Exclusions:   slices.Clone(s.sopCfg.Exclusions),
			AllowedPaths: slices.Clone(allowed),
			AnswerRefs:   slices.Clone(s.sopCfg.AnswerRefs),
		},
		Verifier: codingsop.VerifierRef{ID: ref, Version: ver, Trusted: ref != "" && ver != ""},
	}
}

func (s *sopSession) buildDeps() codingsop.Deps {
	reviewSpec := s.hostCfg.ReviewSpec
	if reviewSpec == nil {
		reviewSpec = defaultReviewSpec
	}
	reviewStandards := s.hostCfg.ReviewStandards
	if reviewStandards == nil {
		reviewStandards = defaultReviewStandards
	}
	wrapCheck := func(label string, fn codingsop.CheckFunc) codingsop.CheckFunc {
		return func(ctx context.Context, snap codingsop.VerificationSnapshot) (codingsop.CheckReport, error) {
			cctx, ccancel := ctxWithWorkerStop(ctx, s.w, 0)
			defer ccancel()
			return runBoundedSOPCall(s, cctx, ccancel, label, func() (codingsop.CheckReport, error) {
				return fn(cctx, snap)
			})
		}
	}
	var reviewedPlanJSON string
	if review := s.sopCfg.ReviewedPlan; review != nil {
		reviewedPlanJSON = review.PlanJSON
	}
	return codingsop.Deps{
		ReviewedPlanJSON: reviewedPlanJSON,
		InspectWorkspace: s.inspectWorkspace,
		FetchRules:       s.fetchRules,
		PlanModel:        s.withRetryExperience(s.checkPlanningAnswer(s.planModelCaller())),
		Approve:          s.approve,
		CheckBaseline:    s.checkBaseline,
		Implement:        s.implement,
		Freeze:           s.freeze,
		RunBehavior:      s.runBehavior,
		ReviewSpec:       wrapCheck("spec review", reviewSpec),
		ReviewStandards:  wrapCheck("standards review", reviewStandards),
		BeforeNode:       s.beforeNode,
		AfterNode:        s.afterNode,
		Now:              s.rt.now,
	}
}

func (s *sopSession) checkTaskRecord(st *persisted, nodeID string) (*taskRecord, error) {
	t, err := activeTaskForRun(st, s.taskID, s.spec.Run)
	if err != nil {
		return nil, err
	}
	if t.Stage == StageReconciling {
		setLocked(&s.mu, &s.reconciling, true)
		return nil, ErrStopUnconfirmed
	}
	if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
		setLocked(&s.mu, &s.stopIntercepted, true)
		return nil, errStopIntent
	}
	if t.GrantEpoch != s.spec.GrantEpoch {
		return nil, fmt.Errorf("%w: grant epoch changed from %d to %d before node %s", ErrRevision, s.spec.GrantEpoch, t.GrantEpoch, nodeID)
	}
	return t, nil
}

func (s *sopSession) checkActiveTask(nodeID string, markLaunched bool) error {
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	if _, err := s.checkTaskRecord(s.rt.st, nodeID); err != nil {
		return err
	}
	if markLaunched {
		s.w.launched = true
	}
	return nil
}

func (s *sopSession) checkActiveNode(ctx context.Context, nodeID string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return s.checkActiveTask(nodeID, false)
}

func (s *sopSession) clearLiveNode() {
	s.mu.Lock()
	key, ok := s.liveKey, s.hasLiveKey
	s.liveKey = liveSOPNodeKey{}
	s.hasLiveKey = false
	s.mu.Unlock()
	if ok {
		unregisterLiveSOPNode(key)
	}
}

func upsertNodeTrace(traces []codingsop.NodeTrace, trace codingsop.NodeTrace) []codingsop.NodeTrace {
	for i := range traces {
		if traces[i].ID == trace.ID {
			traces[i] = trace
			return traces
		}
	}
	return append(traces, trace)
}

func (s *sopSession) applySOPProgress(t *taskRecord, nodes []codingsop.NodeTrace, planDigest, grantID string, at time.Time) {
	if t.CodingSOP == nil {
		t.CodingSOP = &CodingSOPSummary{
			ReleaseRef:   s.releaseRef,
			GoalID:       s.sopCfg.GoalID,
			GoalRevision: s.goalRev,
		}
	}
	t.CodingSOP.PlanDigest = planDigest
	t.CodingSOP.GrantID = grantID
	t.CodingSOP.Nodes = slices.Clone(nodes)
	t.UpdatedAt = at
}

// beforeNode 在每个 DAG 节点执行前重查活跃 run、授权代次、预算步骤边界与停止意图，防止旧代次或已停任务继续推进，
// 并将真实开始执行的节点以 running 状态和真实开始时间写入任务投影（不记录完成回执事件，不改任务修订）。
func (s *sopSession) beforeNode(ctx context.Context, node codingsop.NodeSpec) error {
	if reason := s.w.getBudgetStopReason(); reason != "" {
		return s.fail(&s.execFailure, FailureBudgetTimeLimit, reason)
	}
	if err := s.checkActiveNode(ctx, node.ID); err != nil {
		return err
	}
	if s.rt.hasPendingSteer(s.taskID) {
		setLocked(&s.mu, &s.steerReplan, true)
		return errSteerReplan
	}
	if err := s.rt.awaitBudgetGate(ctx, s.taskID, s.spec, node.ID, s.w); err != nil {
		if errors.Is(err, errStopIntent) {
			setLocked(&s.mu, &s.stopIntercepted, true)
			return errStopIntent
		}
		return err
	}
	if s.rt.hasPendingSteer(s.taskID) {
		setLocked(&s.mu, &s.steerReplan, true)
		return errSteerReplan
	}
	if reason := s.w.getBudgetStopReason(); reason != "" {
		return s.fail(&s.execFailure, FailureBudgetTimeLimit, reason)
	}
	if _, err := s.planningAnswer(ctx); err != nil {
		return err
	}
	nodeID := strings.TrimSpace(node.ID)
	if s.sopCfg.ReviewedPlan != nil {
		switch nodeID {
		case "before", "implement", "freeze", "bind", "behavior", "spec", "standards", "verdict":
			if err := s.checkReviewedPlan(ctx); err != nil {
				return err
			}
		}
	}
	nodeRef := strings.TrimSpace(node.Ref)
	if nodeID == "" || nodeRef == "" {
		return nil
	}

	startedAt := s.rt.now()
	running := codingsop.NodeTrace{
		ID:        nodeID,
		Kind:      strings.TrimSpace(node.Kind),
		Ref:       nodeRef,
		Status:    codingsop.NodeStatusRunning,
		StartedAt: startedAt,
	}

	s.mu.Lock()
	for _, existing := range s.traces {
		if existing.ID == nodeID && existing.Status == codingsop.NodeStatusRunning {
			s.mu.Unlock()
			return nil
		}
	}
	nextTraces := upsertNodeTrace(slices.Clone(s.traces), running)
	planDigest, grantID := s.planDigest, s.grantID
	s.mu.Unlock()

	liveKey := liveSOPNodeKey{
		releaseRef:        s.releaseRef,
		goalID:            s.sopCfg.GoalID,
		goalRevision:      s.goalRev,
		nodeID:            nodeID,
		startedAtUnixNano: startedAt.UTC().UnixNano(),
	}
	registerLiveSOPNode(liveKey)

	if err := s.rt.mutate(func(st *persisted) error {
		t, err := s.checkTaskRecord(st, nodeID)
		if err != nil {
			return err
		}
		touchBudgetProgress(t, startedAt)
		if t.Budget != nil && nodeID != "approve" && !hasOpenUsageAttempt(t) {
			t.Budget.CallBaselineAt = startedAt
		}
		s.applySOPProgress(t, nextTraces, planDigest, grantID, startedAt)
		return nil
	}); err != nil {
		unregisterLiveSOPNode(liveKey)
		return err
	}

	s.w.setBudgetPhase(nodeID)
	s.w.pokeBudget()

	s.mu.Lock()
	prevKey, hadPrev := s.liveKey, s.hasLiveKey
	s.traces = nextTraces
	s.liveKey = liveKey
	s.hasLiveKey = true
	s.mu.Unlock()
	if hadPrev {
		unregisterLiveSOPNode(prevKey)
	}
	s.startCodingFeedback(ctx, running)
	return nil
}

// afterNode 将每个 DAG 节点的真实执行结果记录为可见事件，并实时刷新任务视图中的节点进度。
func (s *sopSession) afterNode(_ codingsop.NodeSpec, trace codingsop.NodeTrace) {
	s.w.setBudgetPhase("")
	s.mu.Lock()
	s.traces = upsertNodeTrace(s.traces, trace)
	tracesCopy := slices.Clone(s.traces)
	planDigest, grantID := s.planDigest, s.grantID
	var finishedKey liveSOPNodeKey
	var releaseLive bool
	if s.hasLiveKey && s.liveKey.nodeID == trace.ID {
		finishedKey, releaseLive = s.liveKey, true
		s.hasLiveKey = false
		s.liveKey = liveSOPNodeKey{}
	}
	s.mu.Unlock()
	if releaseLive {
		defer unregisterLiveSOPNode(finishedKey)
	}

	msg := fmt.Sprintf("[%s] %s (%s)", trace.ID, trace.Status, trace.Result)
	if detail := nonEmptyTrimmed(trace.Summary, trace.Error); detail != "" {
		msg += ": " + detail
	}
	_ = s.rt.mutate(func(st *persisted) error {
		t, err := activeTaskForRun(st, s.taskID, s.spec.Run)
		if err != nil {
			return nil
		}
		now := s.rt.now()
		touchBudgetProgress(t, now)
		if t.Budget != nil && !hasOpenUsageAttempt(t) {
			t.Budget.CallBaselineAt = time.Time{}
		}
		s.applySOPProgress(t, tracesCopy, planDigest, grantID, now)
		return s.rt.appendEvent(st, t, s.spec.Run, t.GrantEpoch, EventSOPStep, msg)
	})
	s.w.pokeBudget()
	if releaseLive {
		s.finishCodingFeedback(trace)
	}
}

func (s *sopSession) inspectWorkspace(ctx context.Context, _ codingsop.GoalBrief, workspaceRef string) (codingsop.BaselineSnapshot, error) {
	dir, err := s.baselineDir()
	if err != nil {
		return codingsop.BaselineSnapshot{}, err
	}
	files, err := scanWorkspaceDir(ctx, dir, s.rt.cfg.TreeBudget)
	if err != nil {
		return codingsop.BaselineSnapshot{}, fmt.Errorf("scan prepared baseline %s: %w", dir, err)
	}
	// 完整基线供冻结 diff 与越权检测使用；规划提示词摘要统一由 codingsop 在发送边界按获准路径过滤。
	return codingsop.BuildBaselineSnapshot(workspaceRef, files)
}

func (s *sopSession) taskSubdir(name string) (string, bool) {
	if s.taskDir == "" {
		return "", false
	}
	sub := filepath.Join(s.taskDir, name)
	if ensureRealDir(sub) == nil {
		return sub, true
	}
	return "", false
}

func (s *sopSession) baselineDir() (string, error) {
	if src, ok := s.taskSubdir("source"); ok {
		return src, nil
	}
	// 从检查点恢复时必须存在独立冻结的原始基线目录，绝不回退到检查点可写副本或活动原工程。
	if s.spec.Checkpoint.ID != "" {
		return "", fmt.Errorf("%w: missing frozen original baseline directory for checkpoint %s", ErrInvalid, s.spec.Checkpoint.ID)
	}
	return s.spec.Spec.Workspace.Root, nil
}

func (s *sopSession) fetchRules(ctx context.Context, _ codingsop.GoalBrief, sourceRefs []string) (codingsop.RuleSnapshot, error) {
	var items []codingsop.RuleItem
	var total int64
	answer, err := s.planningAnswer(ctx)
	if err != nil {
		return codingsop.RuleSnapshot{}, err
	}
	if answer.Text != "" {
		total = int64(len(answer.Text))
		if total > maxRuleFileBytes {
			return codingsop.RuleSnapshot{}, fmt.Errorf("%w: planning answer exceeds %d bytes", ErrLimit, maxRuleFileBytes)
		}
		items = append(items, answer)
	}
	for i, r := range s.sopCfg.Rules {
		if strings.TrimSpace(r.Text) == "" {
			continue
		}
		id := nonEmptyTrimmed(r.ID, fmt.Sprintf("rule-%d", i+1))
		if int64(len(r.Text)) > maxRuleFileBytes {
			return codingsop.RuleSnapshot{}, fmt.Errorf("%w: rule %s exceeds %d bytes", ErrLimit, id, maxRuleFileBytes)
		}
		if strings.IndexByte(r.Text, 0) >= 0 {
			return codingsop.RuleSnapshot{}, fmt.Errorf("%w: rule %s contains NUL byte", ErrInvalid, id)
		}
		total += int64(len(r.Text))
		if total > maxRuleTotalBytes {
			return codingsop.RuleSnapshot{}, fmt.Errorf("%w: total rules exceed %d bytes", ErrLimit, maxRuleTotalBytes)
		}
		items = append(items, codingsop.RuleItem{ID: id, Source: nonEmptyTrimmed(r.Source, "goal_spec"), Text: r.Text})
	}
	rulePaths, err := s.selectedRuleFiles()
	if err != nil || len(rulePaths) == 0 {
		return codingsop.RuleSnapshot{Items: items}, err
	}
	for idx, roDir := range sourceRefs {
		if err := ctx.Err(); err != nil {
			return codingsop.RuleSnapshot{}, err
		}
		if err := ensureRealDir(roDir); err != nil {
			return codingsop.RuleSnapshot{}, fmt.Errorf("read_only[%d]: %w", idx, err)
		}
		for _, rel := range rulePaths {
			if err := ctx.Err(); err != nil {
				return codingsop.RuleSnapshot{}, err
			}
			text, ok, err := readSelectedRuleFile(roDir, rel, maxRuleFileBytes, maxRuleTotalBytes-total)
			if err != nil {
				return codingsop.RuleSnapshot{}, fmt.Errorf("read_only[%d]/%s: %w", idx, rel, err)
			}
			if !ok {
				continue
			}
			total += int64(len(text))
			items = append(items, codingsop.RuleItem{
				ID:     fmt.Sprintf("ro-%d:%s", idx, rel),
				Source: fmt.Sprintf("read_only[%d]/%s", idx, rel),
				Text:   text,
			})
		}
	}
	return codingsop.RuleSnapshot{Items: items}, nil
}

func (s *sopSession) selectedRuleFiles() ([]string, error) {
	raw := s.hostCfg.RuleFiles
	if raw == nil {
		return []string{defaultHostRuleFile}, nil
	}
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm, err := codingsop.NormalizeRelPath(p)
		if err != nil {
			return nil, fmt.Errorf("%w: rule_files entry %q: %v", ErrInvalid, p, err)
		}
		if codingsop.IsGitMetadataPath(norm) || codingsop.IsSensitiveFileName(path.Base(norm)) {
			return nil, fmt.Errorf("%w: forbidden rule file %q", ErrInvalid, norm)
		}
		out = append(out, norm)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// planModelCaller 返回规划模型适配器：优先使用宿主注入的 PlanModel 与显式 PlanJSON；
// 其余情况仅当执行器显式实现规划扩展接口时，才通过同一受限 ACP 档位调用 L2 生成真实计划。
func (s *sopSession) planModelCaller() codingsop.ModelCaller {
	if s.hostCfg.PlanModel != nil {
		return func(ctx context.Context, prompt codingsop.RenderedPrompt) (string, error) {
			pctx, pcancel := ctxWithWorkerStop(ctx, s.w, 0)
			defer pcancel()
			return runBoundedSOPCall(s, pctx, pcancel, "plan model", func() (string, error) {
				return s.hostCfg.PlanModel(pctx, prompt)
			})
		}
	}
	if strings.TrimSpace(s.sopCfg.PlanJSON) != "" {
		raw := s.sopCfg.PlanJSON
		return func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) { return raw, nil }
	}
	if planExec, ok := s.rt.exec.(codingPlanExecutor); ok {
		return func(ctx context.Context, prompt codingsop.RenderedPrompt) (string, error) {
			return s.planViaExecutor(ctx, planExec, prompt)
		}
	}
	return func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) {
		return "", errors.New("plan model and plan_json are both missing; refusing to fabricate plan")
	}
}

func (s *sopSession) approve(ctx context.Context, req codingsop.ApprovalRequest) (codingsop.ApprovalDecision, error) {
	setLocked(&s.mu, &s.planDigest, req.Plan.PlanDigest)
	denyErr := func(err error) (codingsop.ApprovalDecision, error) {
		return codingsop.ApprovalDecision{Reason: err.Error()}, err
	}
	if err := s.checkActiveNode(ctx, "approve"); err != nil {
		return denyErr(err)
	}
	if s.sopCfg.ReviewedPlan != nil {
		return s.approveReviewedPlan(ctx, req)
	}
	if s.sopCfg.Approval != nil {
		return s.validatePreApproval(req, s.sopCfg.Approval)
	}
	if s.hostCfg.Approve != nil {
		actx, acancel := ctxWithWorkerStop(ctx, s.w, 0)
		defer acancel()
		dec, err := runBoundedSOPCall(s, actx, acancel, "approve handler", func() (codingsop.ApprovalDecision, error) {
			return s.hostCfg.Approve(actx, req, s.spec)
		})
		if err != nil {
			return denyErr(err)
		}
		return dec, nil
	}

	// 默认复用 taskruntime 原有的 Permission 确认通道，由用户/后台经 Runtime.Respond 回复。
	permRef := runmodel.CommandID("codingsop-approve-" + string(s.spec.Run))
	permReq := runmodel.PermissionRequest{
		Run:        s.spec.Run,
		GrantEpoch: s.spec.GrantEpoch,
		Command:    permRef,
		Argv:       append([]string{"codingsop.approve", codingsop.ShortDigest(req.Plan.PlanDigest)}, req.Plan.Plan.TargetFiles...),
		Purpose: fmt.Sprintf("approve coding plan %s for goal %s (baseline=%s verifier=%s)",
			codingsop.ShortDigest(req.Plan.PlanDigest), req.Goal.GoalRevision, codingsop.ShortDigest(req.BaselineDigest), req.Verifier.ID),
	}
	dec, err := s.obs.Permission(ctx, permReq)
	if err != nil {
		if s.rt.stopRequested(s.taskID) {
			setLocked(&s.mu, &s.stopIntercepted, true)
			return codingsop.ApprovalDecision{Reason: err.Error()}, errStopIntent
		}
		if reason := s.w.getBudgetStopReason(); reason != "" {
			return denyErr(s.fail(&s.execFailure, FailureBudgetTimeLimit, reason))
		}
		if s.rt.hasPendingSteer(s.taskID) {
			setLocked(&s.mu, &s.steerReplan, true)
			return codingsop.ApprovalDecision{Reason: "invalidated by confirmed steer; replanning required"}, errSteerReplan
		}
		return denyErr(err)
	}
	if !dec.Matches(permReq) {
		return codingsop.ApprovalDecision{Reason: "permission decision does not match active run or grant epoch"}, nil
	}
	approver := "permission:" + string(permRef)
	if !dec.Allow {
		return codingsop.ApprovalDecision{Approver: approver, Reason: "rejected via permission response"}, nil
	}
	return codingsop.ApprovalDecision{
		Approved: true,
		Approver: approver,
		TTL:      defaultDuration(s.hostCfg.ApprovalTTL, defaultApprovalTTL),
	}, nil
}

// validatePreApproval 严格校验外部预绑定授权，拒绝过期、旧代次、旧目标修订、旧运行或摘要失配的旧批准。
func (s *sopSession) validatePreApproval(req codingsop.ApprovalRequest, b *runmodel.CodingApprovalBinding) (codingsop.ApprovalDecision, error) {
	deny := func(reason string) (codingsop.ApprovalDecision, error) {
		return codingsop.ApprovalDecision{Approver: b.Approver, Reason: reason}, nil
	}
	if !b.Approved {
		return deny(nonEmptyTrimmed(b.Reason, "pre-approval explicitly denied"))
	}
	if strings.TrimSpace(b.Approver) == "" {
		return codingsop.ApprovalDecision{Reason: "pre-approval missing approver"}, nil
	}
	now := s.rt.now()
	trimMismatch := func(bound, want string) bool {
		v := strings.TrimSpace(bound)
		return v != "" && v != want
	}
	for _, c := range [...]struct {
		bad    bool
		reason string
	}{
		{b.ExpiresAt.IsZero(), "pre-approval missing expires_at"},
		{!b.IssuedAt.IsZero() && now.Before(b.IssuedAt), "pre-approval not yet active"},
		{!now.Before(b.ExpiresAt), "pre-approval expired"},
		{b.RunID == "" && b.GrantEpoch == 0 && strings.TrimSpace(b.GoalRevision) == "" && strings.TrimSpace(b.PlanDigest) == "", "pre-approval missing scope binding"},
		{b.RunID != "" && b.RunID != s.spec.Run, fmt.Sprintf("stale approval bound to run %s, current %s", b.RunID, s.spec.Run)},
		{b.GrantEpoch != 0 && b.GrantEpoch != s.spec.GrantEpoch, fmt.Sprintf("stale approval bound to grant_epoch %d, current %d", b.GrantEpoch, s.spec.GrantEpoch)},
		// 当任务已发生撤权/修订（GrantEpoch > 1）时，预批准必须显式绑定当前 GrantEpoch 或当前 RunID，禁止静默沿用初版批准。
		{s.spec.GrantEpoch > 1 && b.GrantEpoch != s.spec.GrantEpoch && b.RunID != s.spec.Run, fmt.Sprintf("stale approval not bound to current grant_epoch %d or run %s", s.spec.GrantEpoch, s.spec.Run)},
		{trimMismatch(b.GoalRevision, req.Goal.GoalRevision), fmt.Sprintf("stale approval bound to goal_revision %s, current %s", b.GoalRevision, req.Goal.GoalRevision)},
		{trimMismatch(b.WorkspaceRef, req.WorkspaceRef) && trimMismatch(b.WorkspaceRef, s.origSourceRoot), "stale approval workspace_ref mismatch"},
		{trimMismatch(b.BaselineDigest, req.BaselineDigest), "stale approval baseline_digest mismatch"},
		{trimMismatch(b.PlanDigest, req.Plan.PlanDigest), "stale approval plan_digest mismatch"},
		{trimMismatch(b.VerifierDigest, s.spec.Spec.Verification.Digest), "stale approval verifier_digest mismatch"},
	} {
		if c.bad {
			return deny(c.reason)
		}
	}
	if len(b.AllowedPaths) > 0 {
		if err := codingsop.ValidateAllowedPaths(req.Plan.Plan.TargetFiles, b.AllowedPaths); err != nil {
			return deny("plan target_files exceed approved paths: " + err.Error())
		}
	}
	return codingsop.ApprovalDecision{
		Approved:  true,
		Approver:  strings.TrimSpace(b.Approver),
		Reason:    b.Reason,
		ExpiresAt: b.ExpiresAt,
	}, nil
}

func (s *sopSession) checkBaseline(ctx context.Context, baseline codingsop.BaselineSnapshot, grant codingsop.ChangeGrant, _ codingsop.VerifierRef) (codingsop.BaselineEvidence, error) {
	setLocked(&s.mu, &s.grantID, grant.GrantID)

	bctx, bcancel := ctxWithWorkerStop(ctx, s.w, 0)
	defer bcancel()
	return runBoundedSOPCall(s, bctx, bcancel, "baseline check", func() (codingsop.BaselineEvidence, error) {
		if s.hostCfg.CheckBaseline != nil {
			return s.hostCfg.CheckBaseline(bctx, s.spec, baseline, grant)
		}
		if checker, ok := s.rt.ver.(CodingBaselineChecker); ok {
			return checker.CheckBaseline(bctx, s.spec, baseline, grant)
		}
		return s.probeBaselineViaVerifier(bctx)
	})
}

func baselineEnvErr(format string, args ...any) (codingsop.BaselineEvidence, error) {
	return codingsop.BaselineEvidence{Status: codingsop.BaselineEnvError, Summary: fmt.Sprintf(format, args...)}, nil
}

func validateBoundCandidate(cand runmodel.Candidate, spec runmodel.RunSpec, requirePatchDigest bool) error {
	if !cand.BelongsTo(spec) || cand.ID == "" || cand.TreeDigest == "" {
		return errors.New("candidate does not bind to this run/spec")
	}
	if requirePatchDigest && strings.TrimSpace(cand.PatchDigest) == "" {
		return errors.New("frozen candidate is missing patch_digest")
	}
	return nil
}

func validateBoundVerification(res runmodel.VerificationResult, cand runmodel.Candidate, regDigest string) error {
	if !res.BelongsTo(cand) || !res.Verdict.Known() || (regDigest != "" && res.VerifierDigest != regDigest) {
		return fmt.Errorf("result not bound: candidate=%s run=%s verdict=%s digest=%s registered=%s: %s",
			res.Candidate, res.Run, res.Verdict, res.VerifierDigest, regDigest, res.Reason)
	}
	return nil
}

// probeBaselineViaVerifier 复用已注入的 Preparer 与 Verifier 在独立隔离容器检查最初冻结的基线，
// 不在主机执行不可信代码；恢复运行时始终评估最初冻结基线，而非检查点可写副本或活动用户原工程。
func (s *sopSession) probeBaselineViaVerifier(ctx context.Context) (codingsop.BaselineEvidence, error) {
	probeRun, err := newID("r")
	if err != nil {
		return baselineEnvErr("%v", err)
	}
	probeSpec := s.spec
	probeSpec.Run = runmodel.RunID(probeRun)
	// 清空 Checkpoint，防止 Preparer 把检查点可写工作副本误当作基线送入探针。
	probeSpec.Checkpoint = runmodel.Checkpoint{}

	var tmpBase string
	if frozenDir, ok := s.taskSubdir("source"); ok {
		tmpBase, err = os.MkdirTemp("", "teda-baseline-probe-*")
		if err != nil {
			return baselineEnvErr("create baseline probe temp dir: %v", err)
		}
		defer os.RemoveAll(tmpBase)
		if err := os.Chmod(tmpBase, 0o700); err != nil {
			return baselineEnvErr("chmod baseline probe temp dir: %v", err)
		}
		if err := copyDirForProbe(ctx, frozenDir, tmpBase, s.rt.cfg.TreeBudget); err != nil {
			return baselineEnvErr("copy frozen baseline for probe: %v", err)
		}
		probeSpec.Spec.Workspace.Root = tmpBase
		probeSpec.Spec.Workspace.ReadOnly = nil
	} else {
		if s.spec.Checkpoint.ID != "" {
			return baselineEnvErr("missing frozen original baseline directory for checkpoint resume probe")
		}
		probeSpec.Spec.Workspace.Root = s.origSourceRoot
		probeSpec.Spec.Workspace.ReadOnly = slices.Clone(s.origReadOnly)
	}

	prep, err := s.rt.prep.Prepare(ctx, probeSpec)
	if err != nil {
		return baselineEnvErr("baseline probe prepare: %v", err)
	}
	if prep.TaskDir != "" && prep.TaskDir != s.taskDir && prep.TaskDir != s.spec.Spec.Workspace.Root && prep.TaskDir != s.origSourceRoot && prep.TaskDir != tmpBase {
		defer os.RemoveAll(prep.TaskDir)
	}
	if s.spec.Baseline != "" && prep.Baseline != "" && prep.Baseline != s.spec.Baseline {
		return baselineEnvErr("frozen baseline changed during probe (%s != %s)", prep.Baseline, s.spec.Baseline)
	}
	probeSpec.Spec.Workspace.Root = prep.Workspace
	probeSpec.Spec.Workspace.ReadOnly = slices.Clone(prep.ReadOnly)
	probeSpec.Baseline = prep.Baseline

	cand, err := s.rt.ver.Freeze(ctx, probeSpec)
	if err != nil {
		return baselineEnvErr("baseline probe freeze: %v", err)
	}
	if err := validateBoundCandidate(cand, probeSpec, false); err != nil {
		return baselineEnvErr("baseline probe candidate unbound: %v", err)
	}
	res, err := s.rt.ver.Check(ctx, probeSpec, cand)
	if err != nil {
		return baselineEnvErr("baseline probe check: %v", err)
	}
	if err := validateBoundVerification(res, cand, s.spec.Spec.Verification.Digest); err != nil {
		return baselineEnvErr("baseline probe verification result unbound: %v", err)
	}
	switch res.Verdict {
	case runmodel.VerdictRejected:
		return codingsop.BaselineEvidence{Status: codingsop.BaselineFailedAsExpected, FailureMatch: true, Summary: nonEmptyTrimmed(res.Reason, "baseline failed trusted verifier as expected")}, nil
	case runmodel.VerdictVerified:
		return codingsop.BaselineEvidence{Status: codingsop.BaselineAlreadySatisfied, Summary: "baseline already passes trusted verifier; no change needed"}, nil
	default:
		return baselineEnvErr("%s", nonEmptyTrimmed(res.Reason, "baseline verification inconclusive"))
	}
}

type execOpts struct {
	label            string
	phase            string
	cancelChild      context.CancelFunc
	watchCtx         context.Context
	stopGraceMsg     string
	ctxEndGraceMsg   string
	recheckNode      string
	obsFailed        func() error
	deadlineAsCtxErr bool
	requireEndTurn   bool
}

// runBoundedExec 统一托管执行器调用、停止/超时宽限等待、停机确认、停止意图与执行结果校验。
func (s *sopSession) runBoundedExec(opts execOpts, fn func() (runmodel.ExecutionOutcome, error)) (execResult, error) {
	s.w.setBudgetPhase(nonEmptyTrimmed(opts.phase, UsagePhaseImplement))
	s.w.pokeBudget()

	resCh := make(chan execResult, 1)
	go func() {
		outcome, err := fn()
		resCh <- execResult{outcome: outcome, err: err}
	}()

	awaitStop := func(cancelRun bool, reason string) (execResult, error) {
		if opts.cancelChild != nil {
			opts.cancelChild()
		}
		if cancelRun {
			s.runCancel()
		}
		stopReceipt := s.rt.bestEffortStop(s.rt.activeIdentityOf(s.taskID, s.spec))
		got, ok := waitBounded(resCh, s.rt.cfg.StopGrace)
		if !ok {
			setLocked(&s.mu, &s.reconciling, true)
			s.clearLiveNode()
			s.rt.syncRunSubagentsFromStop(s.taskID, s.spec, stopReceipt, false, reason)
			_ = s.rt.finish(s.taskID, s.spec.Run, StageReconciling, failure(FailureStopUnconfirmed, reason), "stop unconfirmed; reconciling")
			return execResult{}, ErrStopUnconfirmed
		}
		return got, nil
	}

	var ctxDone <-chan struct{}
	if opts.watchCtx != nil {
		ctxDone = opts.watchCtx.Done()
	}
	var res execResult
	var err error
	select {
	case res = <-resCh:
	case <-s.w.stopCh:
		res, err = awaitStop(true, opts.stopGraceMsg)
	case <-s.w.budgetStopCh:
		res, err = awaitStop(true, "executor did not return within stop grace after budget time limit")
	case <-ctxDone:
		cancelRun := false
		msg := opts.ctxEndGraceMsg
		switch {
		case s.rt.stopRequested(s.taskID):
			cancelRun = true
			msg = opts.stopGraceMsg
		case s.w.getBudgetStopReason() != "":
			cancelRun = true
			msg = "executor did not return within stop grace after budget time limit"
		}
		res, err = awaitStop(cancelRun, msg)
	}
	if err != nil {
		return execResult{}, err
	}
	s.rt.syncRunSubagentsFromOutcome(s.taskID, s.spec, res.outcome)
	if !s.rt.confirmStopped(s.taskID, s.spec) {
		setLocked(&s.mu, &s.reconciling, true)
		s.clearLiveNode()
		return execResult{}, ErrStopUnconfirmed
	}
	if s.rt.stopRequested(s.taskID) {
		setLocked(&s.mu, &s.stopIntercepted, true)
		return execResult{}, errStopIntent
	}
	if budgetStop := s.w.getBudgetStopReason(); budgetStop != "" {
		return execResult{}, s.fail(&s.execFailure, FailureBudgetTimeLimit, budgetStop)
	}
	if opts.recheckNode != "" {
		if err := s.checkActiveNode(opts.watchCtx, opts.recheckNode); err != nil {
			return execResult{}, err
		}
	}
	if opts.obsFailed != nil {
		if f := opts.obsFailed(); f != nil {
			kind, _ := observerFailureKind(f)
			_ = s.fail(&s.execFailure, kind, f.Error())
			return execResult{}, f
		}
	}
	if opts.deadlineAsCtxErr && (errors.Is(opts.watchCtx.Err(), context.DeadlineExceeded) || s.w.deadlineHit.Load()) {
		return execResult{}, context.DeadlineExceeded
	}
	switch {
	case res.err != nil:
		_ = s.fail(&s.execFailure, FailureRunError, res.err.Error())
		return execResult{}, res.err
	case res.outcome.Identity.Run != "" && (res.outcome.Identity.Run != s.spec.Run || res.outcome.Identity.Task != s.spec.Task || res.outcome.Identity.GrantEpoch != s.spec.GrantEpoch):
		return execResult{}, s.fail(&s.execFailure, FailureStaleOutcome, fmt.Sprintf("%soutcome identity %+v does not match run", opts.label, res.outcome.Identity))
	case res.outcome.Status == runmodel.StatusFailed:
		return execResult{}, s.fail(&s.execFailure, FailureRunFailed, outcomeDetail(res.outcome))
	case res.outcome.Status == runmodel.StatusStopped:
		kind := FailureRunStopped
		if !opts.deadlineAsCtxErr && (s.w.deadlineHit.Load() || (opts.watchCtx != nil && errors.Is(opts.watchCtx.Err(), context.DeadlineExceeded))) {
			kind = FailureDeadline
		}
		return execResult{}, s.fail(&s.execFailure, kind, outcomeDetail(res.outcome))
	case res.outcome.Status != runmodel.StatusClaimedComplete:
		return execResult{}, s.fail(&s.execFailure, FailureRunError, fmt.Sprintf("unknown %sexecution status %s", opts.label, res.outcome.Status))
	case opts.requireEndTurn && res.outcome.EndReason != "end_turn":
		return execResult{}, s.fail(&s.execFailure, FailureRunFailed, fmt.Sprintf("plan did not complete with end_turn: end_reason=%q (%s)", res.outcome.EndReason, outcomeDetail(res.outcome)))
	}
	return res, nil
}

func (s *sopSession) implement(ctx context.Context, req codingsop.ImplementRequest) (codingsop.ImplementResult, error) {
	if err := s.checkActiveTask("implement", true); err != nil {
		return codingsop.ImplementResult{}, err
	}
	methods, err := s.checkRetryExperience(ctx)
	if err != nil {
		return codingsop.ImplementResult{}, err
	}
	execSpec := s.buildExecutorSpec(req)
	if len(methods) > 0 {
		execSpec.Spec.Goal += retryExperienceContext(methods)
	}
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			return codingsop.ImplementResult{}, context.DeadlineExceeded
		}
		execSpec.Spec.Deadline = rem
	}
	if err := s.rt.beginExecutionPhase(s.taskID, s.spec, UsagePhaseImplement, StageRunning, "executor launched in container "+s.run.Identity.Container); err != nil {
		return codingsop.ImplementResult{}, err
	}

	_, err = s.runBoundedExec(execOpts{
		phase:          UsagePhaseImplement,
		watchCtx:       ctx,
		stopGraceMsg:   "executor did not return within stop grace",
		ctxEndGraceMsg: "executor did not return within stop grace after deadline",
		obsFailed:      s.obs.failed,
	}, func() (runmodel.ExecutionOutcome, error) {
		return s.rt.exec.Execute(ctx, execSpec, s.obs)
	})
	if err != nil {
		if !errors.Is(err, ErrStopUnconfirmed) {
			_ = s.rt.finishUsagePhase(s.taskID, s.spec.Run, UsagePhaseImplement)
		}
		return codingsop.ImplementResult{}, err
	}
	_ = s.rt.finishUsagePhase(s.taskID, s.spec.Run, UsagePhaseImplement)

	// 写入者已确认停止，从私有执行副本读取最新文件树。
	candFiles, err := scanWorkspaceDir(ctx, s.spec.Spec.Workspace.Root, s.rt.cfg.TreeBudget)
	if err != nil {
		return codingsop.ImplementResult{}, fmt.Errorf("scan workspace candidate after stop: %w", err)
	}
	return codingsop.ImplementResult{
		CandidateFiles: candFiles,
		SelfTest:       checkCodingCandidateStructure(req, candFiles),
	}, nil
}

// buildExecutorSpec 保留全部受保护的身份、挂载与验收配置，将获准路径收窄至 grant.AllowedPaths，并附带核准计划上下文。
func (s *sopSession) buildExecutorSpec(req codingsop.ImplementRequest) runmodel.RunSpec {
	execSpec := s.spec
	execSpec.Spec.Verification.AllowedPaths = slices.Clone(req.Grant.AllowedPaths)
	var sb strings.Builder
	sb.WriteString(req.Goal.Behavior)
	sb.WriteString("\n\n[TEDA Coding SOP Approved Context]")
	fmt.Fprintf(&sb, "\nGoalRevision: %s", req.Goal.GoalRevision)
	fmt.Fprintf(&sb, "\nGrantID: %s", req.Grant.GrantID)
	fmt.Fprintf(&sb, "\nAllowedPaths: %s", strings.Join(req.Grant.AllowedPaths, ", "))
	if req.Baseline.Files != nil && len(req.Baseline.Files) == 0 {
		sb.WriteString("\n基线快照无文件。按获准的相对路径创建本轮目标文件，无须先枚举目录。")
	}
	if len(req.Goal.Exclusions) > 0 {
		fmt.Fprintf(&sb, "\nExclusions: %s", strings.Join(req.Goal.Exclusions, "; "))
	}
	fmt.Fprintf(&sb, "\nApprovedPlan(%s): %s", codingsop.ShortDigest(req.Plan.PlanDigest), req.Plan.Plan.Summary)
	for _, st := range req.Plan.Plan.Steps {
		fmt.Fprintf(&sb, "\n- %s [%s]: %s (verify: %s)", st.ID, strings.Join(st.TargetFiles, ","), st.Summary, st.Verification)
	}
	if req.Before.Summary != "" {
		fmt.Fprintf(&sb, "\nBaselineEvidence: %s", req.Before.Summary)
	}
	sb.WriteString("\n[运行环境边界] 只在隔离工作副本内修改获准路径。可用命令须遵守本轮权限，以工具回执为准。禁止使用外部浏览器、未挂载 MCP。请勿探测或调用 tool_search、skill、mcp_invoke 或子代理。")
	sb.WriteString("\n在本轮授权和运行环境内执行可用的功能自测，报告实际命令、结果和未覆盖条件。保留超出本轮权限的原验收标准，列为独立验收或交付后用户体验的待核验项。L3 另按冻结候选独立验收。")
	execSpec.Spec.Goal = sb.String()
	return execSpec
}

func (s *sopSession) freeze(ctx context.Context, req codingsop.FreezeRequest) (codingsop.ReviewablePatch, error) {
	failFreeze := func(err error, prefix string) (codingsop.ReviewablePatch, error) {
		_ = s.fail(&s.freezeFailure, FailureFreezeError, prefix+err.Error())
		return codingsop.ReviewablePatch{}, err
	}
	if s.rt.stopRequested(s.taskID) {
		setLocked(&s.mu, &s.stopIntercepted, true)
		return codingsop.ReviewablePatch{}, errStopIntent
	}
	if err := s.rt.setStage(s.taskID, s.spec.Run, StageFreezing, "executor claimed complete; writer stopped; freezing candidate"); err != nil {
		return codingsop.ReviewablePatch{}, err
	}

	verifyCtx, verifyCancel := ctxWithWorkerStop(context.Background(), s.w, s.rt.cfg.VerifyTimeout)
	defer verifyCancel()
	cand, err := runBoundedSOPCall(s, verifyCtx, verifyCancel, "freeze verifier", func() (runmodel.Candidate, error) {
		return s.rt.ver.Freeze(verifyCtx, s.spec)
	})
	if err == nil {
		err = validateBoundCandidate(cand, s.spec, true)
	}
	if err != nil {
		if errors.Is(err, ErrStopUnconfirmed) || errors.Is(err, errStopIntent) || s.w.getBudgetStopReason() != "" {
			return codingsop.ReviewablePatch{}, err
		}
		return failFreeze(err, "")
	}

	// 若 Verifier 产出不可变 candidate 目录，直接从该冻结目录读取文件树，确保与 Check 指向同一份快照。
	var candContentDigest string
	if candDir, ok := s.taskSubdir("candidate"); ok && candDir != s.spec.Spec.Workspace.Root {
		frozenFiles, scanErr := scanWorkspaceDir(verifyCtx, candDir, s.rt.cfg.TreeBudget)
		if scanErr != nil {
			return failFreeze(scanErr, "scan frozen candidate: ")
		}
		dig, digErr := computeFrozenDirDigest(verifyCtx, candDir, s.rt.cfg.TreeBudget)
		if digErr != nil {
			return failFreeze(digErr, "hash frozen candidate: ")
		}
		candContentDigest = dig
		req.Candidate = frozenFiles
	}

	patchArt, err := codingsop.DefaultFreeze(ctx, req)
	if err != nil {
		return codingsop.ReviewablePatch{}, err
	}
	// 核验官方验收存储冻结的补丁摘要与 DAG 侧实际补丁摘要逐字节一致，不通过则拒绝进入验收。
	if strings.TrimSpace(patchArt.PatchDigest) == "" || cand.PatchDigest != patchArt.PatchDigest {
		return failFreeze(fmt.Errorf("frozen candidate patch_digest %s does not match DAG patch_digest %s", cand.PatchDigest, patchArt.PatchDigest), "")
	}

	// 持久化冻结候选并推进到 StageVerifying，事务内复核停止意图。
	err = s.rt.mutate(func(st *persisted) error {
		t, err := activeTaskForRun(st, s.taskID, s.spec.Run)
		if err != nil {
			return err
		}
		if t.Stage == StageCancelRequested || t.Stage == StagePauseRequested {
			return errStopIntent
		}
		c := cand
		t.Candidate = &c
		t.CandidateContentDigest = candContentDigest
		t.Stage = StageVerifying
		t.UpdatedAt = s.rt.now()
		return s.rt.appendEvent(st, t, s.spec.Run, t.GrantEpoch, EventStageChanged, "candidate "+string(cand.ID)+" frozen; verifying")
	})
	if errors.Is(err, errStopIntent) {
		setLocked(&s.mu, &s.stopIntercepted, true)
		return codingsop.ReviewablePatch{}, errStopIntent
	}
	if err != nil {
		return failFreeze(err, "persist candidate: ")
	}

	c := cand
	s.mu.Lock()
	s.frozenCand = &c
	s.candContentDigest = candContentDigest
	s.mu.Unlock()
	return patchArt, nil
}

func (s *sopSession) runBehavior(_ context.Context, snap codingsop.VerificationSnapshot) (codingsop.CheckReport, error) {
	s.mu.Lock()
	cand := s.frozenCand
	s.mu.Unlock()
	if cand == nil {
		return snap.NewCheckReport("behavior", codingsop.CheckStatusBlocked, "missing frozen candidate for behavior check"), nil
	}

	verifyCtx, verifyCancel := ctxWithWorkerStop(context.Background(), s.w, s.rt.cfg.VerifyTimeout)
	defer verifyCancel()

	type behaviorOut struct {
		rep codingsop.CheckReport
		res runmodel.VerificationResult
	}
	out, err := runBoundedSOPCall(s, verifyCtx, verifyCancel, "behavior verifier", func() (behaviorOut, error) {
		if s.hostCfg.RunBehavior != nil {
			rep, res, err := s.hostCfg.RunBehavior(verifyCtx, s.spec, *cand, snap)
			return behaviorOut{rep: rep, res: res}, err
		}
		res, err := s.rt.ver.Check(verifyCtx, s.spec, *cand)
		return behaviorOut{res: res}, err
	})
	rep, res := out.rep, out.res
	if err != nil {
		if errors.Is(err, ErrStopUnconfirmed) || errors.Is(err, errStopIntent) || s.w.getBudgetStopReason() != "" {
			return codingsop.CheckReport{}, err
		}
		if ctxErr := codingsop.CancelOrTimeout(verifyCtx, err); ctxErr != nil {
			return codingsop.CheckReport{}, ctxErr
		}
		_ = s.fail(&s.checkFailure, FailureCheckError, err.Error())
		return codingsop.CheckReport{}, err
	}

	// 严格核对 Verifier 结果绑定到同一个冻结候选与已登记验收器摘要，拒绝未绑定或不同补丁的报告。
	if err := validateBoundVerification(res, *cand, s.spec.Spec.Verification.Digest); err != nil {
		_ = s.fail(&s.checkFailure, FailureCheckError, err.Error())
		return snap.NewCheckReport("behavior", codingsop.CheckStatusBlocked, err.Error()), nil
	}
	res = enforceBoundSteerAssertions(verifyCtx, s.taskDir, s.spec, res, s.rt.cfg.TreeBudget)
	pendingReview := isPendingSteerVerificationResult(s.spec, res)
	res = enforceSteerAcceptancePending(s.spec, res)

	rCopy := res
	setLocked(&s.mu, &s.realVer, &rCopy)

	if s.hostCfg.RunBehavior != nil {
		rep.CheckKind = nonEmptyTrimmed(rep.CheckKind, "behavior")
		if pendingReview && (rep.Status == codingsop.CheckStatusPass || rep.Status == codingsop.CheckStatusPendingReview) {
			return snap.NewCheckReport(rep.CheckKind, codingsop.CheckStatusPendingReview, "旧独立验收已通过，但补充要求暂缺可机器核验断言，待补充断言复验或显式人工复核"), nil
		}
		if res.Verdict == runmodel.VerdictRejected && rep.Status == codingsop.CheckStatusPass {
			return snap.NewCheckReport(rep.CheckKind, codingsop.CheckStatusFail, nonEmptyTrimmed(res.Reason, "补充声明式断言未通过")), nil
		}
		if res.Verdict == runmodel.VerdictInconclusive && rep.Status == codingsop.CheckStatusPass {
			return snap.NewCheckReport(rep.CheckKind, codingsop.CheckStatusEnvError, nonEmptyTrimmed(res.Reason, steerPendingVerificationReason)), nil
		}
		return rep, nil
	}
	if pendingReview {
		return snap.NewCheckReport("behavior", codingsop.CheckStatusPendingReview, "旧独立验收已通过，但补充要求暂缺可机器核验断言，待补充断言复验或显式人工复核"), nil
	}
	switch res.Verdict {
	case runmodel.VerdictVerified:
		summary := "isolated verifier passed"
		if res.Report != "" {
			summary += " (" + res.Report + ")"
		}
		return snap.NewCheckReport("behavior", codingsop.CheckStatusPass, summary), nil
	case runmodel.VerdictRejected:
		return snap.NewCheckReport("behavior", codingsop.CheckStatusFail, nonEmptyTrimmed(res.Reason, "isolated verifier rejected candidate")), nil
	default:
		return snap.NewCheckReport("behavior", codingsop.CheckStatusEnvError, nonEmptyTrimmed(res.Reason, "isolated verifier inconclusive")), nil
	}
}

func buildReviewReport(snap codingsop.VerificationSnapshot, kind, passSummary string, collect func(codingsop.VerificationSnapshot) []string) (codingsop.CheckReport, error) {
	var findings []string
	// VerifyIntegrity 已统一校验 AutoMerged=false、ChangedPaths 非空及三项摘要一致性。
	if err := snap.Artifact.VerifyIntegrity(); err != nil {
		findings = append(findings, "artifact integrity failed: "+err.Error())
	}
	findings = append(findings, collect(snap)...)
	if len(findings) > 0 {
		return snap.NewCheckReport(kind, codingsop.CheckStatusFail, strings.Join(findings, "; "), findings...), nil
	}
	return snap.NewCheckReport(kind, codingsop.CheckStatusPass, passSummary), nil
}

// defaultReviewSpec 针对冻结快照执行独立范围与需求复核，不读取未冻结工作区。
func defaultReviewSpec(_ context.Context, snap codingsop.VerificationSnapshot) (codingsop.CheckReport, error) {
	return buildReviewReport(snap, "spec", fmt.Sprintf("scope verified for %s (%s)", snap.Goal.GoalRevision, strings.Join(snap.Artifact.ChangedPaths, ", ")), func(s codingsop.VerificationSnapshot) []string {
		var findings []string
		if s.Artifact.GoalRevision != s.Goal.GoalRevision || s.Grant.GoalRevision != s.Goal.GoalRevision {
			findings = append(findings, "goal_revision mismatch across goal/grant/artifact")
		}
		if err := codingsop.ValidateAllowedPaths(s.Artifact.ChangedPaths, s.Goal.AllowedPaths); err != nil {
			findings = append(findings, "changed paths exceed goal allowed_paths: "+err.Error())
		}
		if err := codingsop.ValidateAllowedPaths(s.Artifact.ChangedPaths, s.Grant.AllowedPaths); err != nil {
			findings = append(findings, "changed paths exceed grant allowed_paths: "+err.Error())
		}
		return findings
	})
}

// defaultReviewStandards 针对冻结快照执行独立工程规范复核。
func defaultReviewStandards(_ context.Context, snap codingsop.VerificationSnapshot) (codingsop.CheckReport, error) {
	return buildReviewReport(snap, "standards", fmt.Sprintf("standards verified across %d changed file(s)", len(snap.Artifact.ChangedPaths)), func(s codingsop.VerificationSnapshot) []string {
		var findings []string
		if strings.TrimSpace(s.Artifact.Patch) == "" {
			findings = append(findings, "patch text is empty")
		}
		for _, p := range s.Artifact.ChangedPaths {
			content, ok := s.Artifact.CandidateFiles[p]
			if !ok {
				continue
			}
			if strings.IndexByte(content, 0) >= 0 {
				findings = append(findings, fmt.Sprintf("%s contains NUL byte", p))
			}
			for _, marker := range []string{"<<<<<<< ", ">>>>>>> "} {
				if strings.Contains(content, marker) {
					findings = append(findings, fmt.Sprintf("%s contains unresolved conflict marker %q", p, strings.TrimSpace(marker)))
				}
			}
		}
		return findings
	})
}

var directFailStatuses = map[codingsop.RunStatus]struct {
	kind FailureKind
	text string
}{
	codingsop.StatusNoChangeNeeded: {FailureNoChangeNeeded, "no change needed"},
	codingsop.StatusDenied:         {FailureSOPDenied, "coding sop approval denied"},
	codingsop.StatusTimedOut:       {FailureDeadline, "deadline exceeded"},
}

func (rt *Runtime) isClosing() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.closing
}

// persistStoppedNodesOnClose 在 Runtime.Close 等待工作协程退出期间，把已停止的真实节点轨迹落盘，
// 避免关闭前写入的 running 节点残留在 state.json 中并在重启后被误显为仍在运行。
func (s *sopSession) persistStoppedNodesOnClose(nodes []codingsop.NodeTrace) {
	s.mu.Lock()
	planDigest, grantID := s.planDigest, s.grantID
	tracesCopy := slices.Clone(nodes)
	if len(tracesCopy) == 0 {
		tracesCopy = slices.Clone(s.traces)
	}
	s.mu.Unlock()
	if len(tracesCopy) == 0 {
		return
	}

	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	if !s.rt.closing {
		return
	}
	next, err := cloneState(s.rt.st)
	if err != nil {
		return
	}
	t, err := activeTaskForRun(next, s.taskID, s.spec.Run)
	if err != nil {
		return
	}
	s.applySOPProgress(t, tracesCopy, planDigest, grantID, s.rt.now())
	if err := validateState(next); err != nil {
		return
	}
	if err := s.rt.persist(next); err != nil {
		return
	}
	s.rt.st = next
}

func (s *sopSession) settleOutcome(report codingsop.RunReport, _ error) {
	s.clearLiveNode()
	if s.rt.isClosing() {
		s.persistStoppedNodesOnClose(report.Nodes)
		return
	}
	s.mu.Lock()
	reconciling, stopIntercepted, steerReplan := s.reconciling, s.stopIntercepted, s.steerReplan
	execFailure, freezeFailure, checkFailure := s.execFailure, s.freezeFailure, s.checkFailure
	frozenCand, candContentDigest := s.frozenCand, s.candContentDigest
	realVer, planDigest, grantID := s.realVer, s.planDigest, s.grantID
	s.mu.Unlock()

	if reconciling {
		return
	}
	if stopIntercepted || s.rt.stopRequested(s.taskID) {
		s.rt.settleStop(s.taskID, s.spec)
		return
	}
	if budgetStop := s.w.getBudgetStopReason(); budgetStop != "" {
		f := execFailure
		if f == nil || f.Kind != FailureBudgetTimeLimit {
			f = failure(FailureBudgetTimeLimit, budgetStop)
		}
		summary := buildCodingSOPSummary(s.sopCfg.GoalID, s.goalRev, planDigest, grantID, report)
		s.rt.settle(s.taskID, s.spec, StageFailed, f, "budget time limit reached; execution confirmed stopped", func(t *taskRecord) {
			t.CodingSOP = cloneCodingSOPSummary(summary)
		})
		return
	}
	if execFailure != nil && execFailure.Kind == FailureBudgetTimeLimit {
		summary := buildCodingSOPSummary(s.sopCfg.GoalID, s.goalRev, planDigest, grantID, report)
		s.rt.settle(s.taskID, s.spec, StageFailed, execFailure, "budget time limit reached; executor confirmed stopped", func(t *taskRecord) {
			t.CodingSOP = cloneCodingSOPSummary(summary)
		})
		return
	}
	if (steerReplan || s.rt.hasPendingSteer(s.taskID)) && s.handoffCodingSOPReplan(report) {
		return
	}
	if report.Status == codingsop.StatusCanceled {
		s.rt.settleStop(s.taskID, s.spec)
		return
	}

	summary := buildCodingSOPSummary(s.sopCfg.GoalID, s.goalRev, planDigest, grantID, report)
	settle := func(stage Stage, f *Failure, text string, ver *runmodel.VerificationResult) {
		s.rt.settle(s.taskID, s.spec, stage, f, text, func(t *taskRecord) {
			if ver != nil {
				cp := *ver
				t.Verification = &cp
			}
			t.CodingSOP = cloneCodingSOPSummary(summary)
		})
	}
	verWith := func(v runmodel.Verdict, reason string) *runmodel.VerificationResult {
		if realVer == nil {
			return nil
		}
		cp := *realVer
		cp.Verdict = v
		cp.Reason = reason
		return &cp
	}

	if direct, ok := directFailStatuses[report.Status]; ok {
		settle(StageFailed, failure(direct.kind, report.Summary), direct.text, nil)
		return
	}
	switch report.Status {
	case codingsop.StatusPassed:
		if report.Verdict != nil && report.Verdict.Deliverable && realVer != nil && realVer.Verdict == runmodel.VerdictVerified {
			settle(StageSucceeded, nil, "coding sop verified", realVer)
			return
		}
		settle(StageFailed, failure(FailureCheckError, "coding sop passed without bound verified result"), "unbound coding sop verdict", nil)
	case codingsop.StatusPendingReview:
		if frozenCand != nil && realVer != nil && hasPendingSteerVerification(s.spec.Spec.SteerAcceptance) &&
			report.Verdict != nil && codingSOPNonBehaviorChecksPassed(report.Verdict) {
			s.rt.settlePendingReview(s.taskID, s.spec, *frozenCand, *realVer, summary, candContentDigest)
			return
		}
		settle(StageFailed, failure(FailureCheckError, "coding sop pending review missing bound candidate or failed machine checks"), "invalid pending review", nil)
	case codingsop.StatusVerifyFailed:
		reason := nonEmptyTrimmed(report.Summary, "independent verification failed")
		settle(StageVerificationFail, failure(FailureVerificationRejected, reason), "verification rejected", verWith(runmodel.VerdictRejected, reason))
	default:
		isEnv := report.Status == codingsop.StatusEnvError
		switch {
		case execFailure != nil:
			settle(StageFailed, execFailure, "executor failed", nil)
		case !isEnv && freezeFailure != nil:
			settle(StageFailed, freezeFailure, "freeze failed", nil)
		case checkFailure != nil:
			msg := "check rejected"
			if isEnv {
				msg = "check failed"
			}
			settle(StageFailed, checkFailure, msg, nil)
		case report.Verdict != nil && isEnv:
			kind := FailureVerificationInconclusive
			if realVer != nil && realVer.Verdict == runmodel.VerdictInconclusive && realVer.RequiredCheckSkipped && realVer.Report != "" {
				kind = FailureRequiredCheckSkipped
			}
			settle(StageFailed, failure(kind, report.Summary), "verification inconclusive", verWith(runmodel.VerdictInconclusive, report.Summary))
		case report.Verdict != nil:
			settle(StageFailed, failure(FailureCheckError, report.Summary), "coding sop verification blocked", nil)
		case isEnv:
			settle(StageFailed, failure(FailureRunError, report.Summary), "coding sop env error", nil)
		default:
			settle(StageFailed, failure(FailureSOPBlocked, report.Summary), "coding sop blocked", nil)
		}
	}
}

func buildCodingSOPSummary(goalID, goalRev, planDigest, grantID string, rep codingsop.RunReport) *CodingSOPSummary {
	out := &CodingSOPSummary{
		ReleaseRef:   rep.ReleaseRef,
		GoalID:       goalID,
		GoalRevision: goalRev,
		Status:       rep.Status,
		Summary:      rep.Summary,
		PlanDigest:   planDigest,
		GrantID:      grantID,
		PatchDigest:  rep.Patch.PatchDigest,
		ChangedPaths: slices.Clone(rep.Patch.ChangedPaths),
		Nodes:        slices.Clone(rep.Nodes),
	}
	if rep.Verdict != nil {
		out.SnapshotDigest = rep.Verdict.SnapshotDigest
		if rep.Verdict.PatchDigest != "" {
			out.PatchDigest = rep.Verdict.PatchDigest
		}
		out.Deliverable = rep.Verdict.Deliverable
		out.AutoMerged = rep.Verdict.AutoMerged
		out.Checks = codingsop.CloneCheckReports(rep.Verdict.Checks)
	}
	return out
}

func cloneCodingSOPSummary(in *CodingSOPSummary) *CodingSOPSummary {
	if in == nil {
		return nil
	}
	cp := *in
	cp.ChangedPaths = slices.Clone(in.ChangedPaths)
	cp.Nodes = slices.Clone(in.Nodes)
	for i := range cp.Nodes {
		if cp.Nodes[i].Status == codingsop.NodeStatusRunning && !isLiveSOPNode(liveSOPNodeKeyFor(&cp, cp.Nodes[i])) {
			cp.Nodes[i].Status = codingsop.NodeStatusCanceled
			if cp.Nodes[i].Result == "" {
				cp.Nodes[i].Result = "interrupted"
			}
		}
	}
	cp.Checks = codingsop.CloneCheckReports(in.Checks)
	return &cp
}

func ensureRealDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is not a real directory", ErrInvalid, dir)
	}
	return nil
}

// walkBoundedDir 统一遍历受限真实目录：拒绝符号链接、非普通文件与路径逃逸，并强制文件数与总字节上限。
// 预算来自统一配置（copy_max_files/copy_max_file_bytes/copy_max_total_bytes），超限返回可定位的预算错误，
// 与源内容变化区分，绝不静默跳过超限文件。
func walkBoundedDir(
	ctx context.Context,
	root string,
	budget runmodel.TreeBudget,
	onDir func(rel string) error,
	onFile func(p, rel string, d fs.DirEntry) (int64, error),
) error {
	budget = budget.WithDefaults()
	if err := ensureRealDir(root); err != nil {
		return err
	}
	var count int
	var total int64
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		norm, err := codingsop.NormalizeRelPath(filepath.ToSlash(rel))
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("%w: symlink %s not allowed", ErrInvalid, p)
		case d.IsDir():
			if onDir != nil {
				return onDir(norm)
			}
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("%w: non-regular file %s", ErrInvalid, p)
		}
		count++
		if count > budget.MaxFiles {
			return fmt.Errorf("%w: %w", ErrLimit,
				budget.Exceeded(runmodel.CopyMaxFilesKey, "file count exceeds %d", budget.MaxFiles))
		}
		n, err := onFile(p, norm, d)
		if err != nil {
			return err
		}
		total += n
		if total > budget.MaxTotalBytes {
			return fmt.Errorf("%w: %w", ErrLimit,
				budget.Exceeded(runmodel.CopyMaxTotalBytesKey, "total bytes exceed %d", budget.MaxTotalBytes))
		}
		return nil
	})
}

func scanWorkspaceDir(ctx context.Context, root string, budget runmodel.TreeBudget) (map[string]string, error) {
	budget = budget.WithDefaults()
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a real directory", ErrInvalid, root)
	}
	boundary, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer boundary.Close()
	opened, err := boundary.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%w: workspace directory changed during scan", ErrRevision)
	}
	files := map[string]string{}
	err = walkBoundedDir(ctx, root, budget, nil, func(_, norm string, entry fs.DirEntry) (int64, error) {
		data, err := readBoundedWorkspaceFile(boundary, norm, entry, budget.MaxFileBytes)
		if err != nil {
			if errors.Is(err, ErrLimit) {
				return 0, fmt.Errorf("%w: %w", ErrLimit,
					budget.Exceeded(runmodel.CopyMaxFileBytesKey, "file %s exceeds %d bytes", norm, budget.MaxFileBytes))
			}
			return 0, fmt.Errorf("%s: %w", norm, err)
		}
		files[norm] = string(data)
		return int64(len(data)), nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// copyDirForProbe 将已冻结的基线目录有界复制到独立临时目录供基线探针使用，
// 保留普通文件权限位并拒绝符号链接、非普通文件与路径逃逸，不修改原始源目录。
func copyDirForProbe(ctx context.Context, src, dst string, budget runmodel.TreeBudget) error {
	budget = budget.WithDefaults()
	return walkBoundedDir(ctx, src, budget,
		func(norm string) error {
			return os.MkdirAll(filepath.Join(dst, filepath.FromSlash(norm)), 0o700)
		},
		func(p, norm string, d fs.DirEntry) (int64, error) {
			info, err := d.Info()
			if err != nil {
				return 0, err
			}
			if info.Size() > budget.MaxFileBytes {
				return 0, fmt.Errorf("%w: %w", ErrLimit,
					budget.Exceeded(runmodel.CopyMaxFileBytesKey, "file %s exceeds %d bytes", norm, budget.MaxFileBytes))
			}
			data, err := readBoundedFile(p, budget.MaxFileBytes)
			if err != nil {
				if errors.Is(err, ErrLimit) {
					return 0, fmt.Errorf("%w: %w", ErrLimit,
						budget.Exceeded(runmodel.CopyMaxFileBytesKey, "file %s exceeds %d bytes", norm, budget.MaxFileBytes))
				}
				return 0, fmt.Errorf("%s: %w", norm, err)
			}
			target := filepath.Join(dst, filepath.FromSlash(norm))
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
			if err != nil {
				return 0, err
			}
			_, werr := out.Write(data)
			if cerr := out.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				return 0, werr
			}
			return int64(len(data)), os.Chmod(target, info.Mode().Perm())
		},
	)
}

// readSelectedRuleFile 仅按已校验的规范相对路径精确读取单个受限规则文件，不遍历目录，逐段拒绝符号链接。
func readSelectedRuleFile(root, rel string, maxFileBytes, remaining int64) (string, bool, error) {
	if remaining <= 0 {
		return "", false, fmt.Errorf("%w: total rules exceed budget", ErrLimit)
	}
	parts := strings.Split(rel, "/")
	cur := root
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", false, nil
			}
			return "", false, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return "", false, fmt.Errorf("%w: symlink %s not allowed", ErrInvalid, rel)
		}
		isLast := i == len(parts)-1
		if !isLast && !fi.IsDir() {
			return "", false, fmt.Errorf("%w: %s parent is not a directory", ErrInvalid, rel)
		}
		if isLast && !fi.Mode().IsRegular() {
			return "", false, fmt.Errorf("%w: non-regular rule file %s", ErrInvalid, rel)
		}
	}
	data, err := readBoundedFile(cur, min(maxFileBytes, remaining))
	if err != nil {
		return "", false, err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", false, fmt.Errorf("%w: binary rule file %s not allowed", ErrInvalid, rel)
	}
	return string(data), true, nil
}

func readBoundedFile(p string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readFileLimit(f, maxBytes)
}

func readBoundedWorkspaceFile(root *os.Root, rel string, entry fs.DirEntry, maxBytes int64) ([]byte, error) {
	info, err := entry.Info()
	if err != nil {
		return nil, err
	}
	file, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%w: workspace file changed during scan", ErrRevision)
	}
	return readFileLimit(file, maxBytes)
}

func readFileLimit(f *os.File, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: file exceeds %d bytes", ErrLimit, maxBytes)
	}
	return data, nil
}
