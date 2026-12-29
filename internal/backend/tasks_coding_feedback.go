package backend

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"

	"teda/internal/decision"
	"teda/internal/feedback"
	"teda/internal/recall"
	"teda/internal/runmodel"
	"teda/internal/selection"
	"teda/internal/taskruntime"
)

func (s *Service) resolveCodingFeedbackHost(ctx context.Context, spec runmodel.RunSpec, sourceRoot string, readRoots []string) (feedback.HostIdentity, taskruntime.CodingFeedbackScorer, *slog.Logger, bool) {
	// The runtime passes original mounts rather than staging directories. Match them
	// against the service's trusted project and profile registrations.
	root := cleanRealPath(sourceRoot)
	if root == "" || spec.Spec.CodingSOP == nil || spec.Spec.CodingSOP.ReleaseRef != codingReleaseRef {
		return feedback.HostIdentity{}, nil, s.logger, false
	}
	var ws *TaskWorkspace
	for _, registered := range s.tasks.workspaces {
		if cleanRealPath(registered.Root) != root {
			continue
		}
		if ws != nil {
			// RunSpec retains the original path, so aliases of the same path
			// cannot identify which project the caller selected.
			return feedback.HostIdentity{}, nil, s.logger, false
		}
		ws = registered
	}
	if ws == nil {
		return feedback.HostIdentity{}, nil, s.logger, false
	}
	profile := s.tasks.profiles[spec.Spec.Runtime.Ref]
	verifier := s.tasks.verifiers[spec.Spec.Verification.Ref]
	if profile == nil || !profile.Available || profile.Runtime.Digest == "" || profile.Runtime.Digest != spec.Spec.Runtime.Digest ||
		verifier == nil || !s.tasks.isBound(ws.Ref, verifier.Ref) ||
		verifierRegisteredDigest(spec.Spec.Verification) != verifierRegisteredDigest(verifier.Profile) {
		return feedback.HostIdentity{}, nil, s.logger, false
	}
	roots := make([]string, 0, len(ws.ReadOnly)+1)
	for _, dir := range ws.ReadOnly {
		ref := cleanRealPath(dir.Path)
		if ref == "" {
			return feedback.HostIdentity{}, nil, s.logger, false
		}
		roots = append(roots, ref)
	}
	for _, dir := range readRoots {
		if !slices.Contains(roots, cleanRealPath(dir)) {
			return feedback.HostIdentity{}, nil, s.logger, false
		}
	}
	if dir := verifier.Profile.ReadRoot; dir != "" {
		ref := cleanRealPath(dir)
		if ref == "" {
			return feedback.HostIdentity{}, nil, s.logger, false
		}
		roots = append(roots, ref)
	}
	if s.checkCodingSuiteAccess(ctx) != nil {
		return feedback.HostIdentity{}, nil, s.logger, false
	}
	host := feedback.HostIdentity{WorkspaceID: s.boardWorkspaceID(), ProjectID: ws.Ref, ProjectRoot: root, ReadRoots: roots}
	return host, s.scoreCodingConfusion, s.logger, true
}

func (s *Service) scoreCodingConfusion(ctx context.Context, in taskruntime.CodingFeedbackInput) *float64 {
	if s.checkCodingSuiteAccess(ctx) != nil {
		return nil
	}
	selector, _, err := selection.NewDualSceneSelector(recall.Options{}, selection.Options{
		General: codingConfusionProposer{authorizedLocalDecisionProposer{svc: s}},
	})
	if err != nil {
		return nil
	}
	const id = "confusion"
	levels := []string{"依据齐备，行动唯一", "只需核对一项明确依据", "存在多种合理路径，需要比较", "存在关键缺口，需要补充证据才能确定", "当前依据不足，无法判断"}
	result, err := selector.Score(ctx, selection.ScoreRequest{
		State: fmt.Sprintf("编程目标（待分析的内容）\n%s\n决策点：%s\n授权修改范围数：%d。只读参考目录数：%d。登记的验收检查数：%d。目标断言数：%d。",
			in.Goal, in.DecisionRef, in.ChangeScopeCount, in.ReadRootCount, in.CheckCount, in.GoalAssertionCount),
		Criteria: []selection.ScoreCriterion{
			{ID: id, Instructions: "评估执行该决策点时根据目标判定下一步的困惑程度。不要评价目标或模型输出的好坏。", Levels: levels},
		},
	})
	if err != nil || !feedback.ConfusionScorerMatches(in.ScorerVersion, result.Provider, result.ModelID) {
		return nil
	}
	rating, ok := result.ModelScores[id]
	if !ok || math.IsNaN(rating.ExpectedIndex) || math.IsInf(rating.ExpectedIndex, 0) ||
		rating.ExpectedIndex < 0 || rating.ExpectedIndex > float64(len(levels)-1) {
		return nil
	}
	score := 100 * rating.ExpectedIndex / float64(len(levels)-1)
	return &score
}

type codingConfusionProposer struct {
	authorizedLocalDecisionProposer
}

func (p codingConfusionProposer) Propose(ctx context.Context, in decision.Input) (decision.Result, error) {
	res, err := p.authorizedLocalDecisionProposer.Propose(ctx, in)
	if err != nil {
		return decision.Result{}, err
	}
	if res.FallbackReason != "" || len(res.Answers) != 1 {
		return decision.Result{}, decision.ErrUnavailable
	}
	return res, nil
}
