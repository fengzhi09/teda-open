package backend

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/governance"
	"teda/internal/uiprotocol"
)

var (
	optimizationDigestPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	optimizationCommandPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,95}$`)
)

type optimizationWebAdmissionKey struct{}

type optimizationPoint struct {
	public   uiprotocol.OptimizationOpportunity
	evidence governance.OptimizationEvidence
}

type optimizationGoalScope struct {
	goal      goalbook.Goal
	board     *goalbook.Store
	workspace *TaskWorkspace
	root      string
}

func (s *Service) governanceOpportunities(ctx context.Context, args uiprotocol.GovernanceOpportunitiesArgs) (uiprotocol.GovernanceOpportunitiesOut, *uiprotocol.Problem) {
	var out uiprotocol.GovernanceOpportunitiesOut
	if p := trustedOptimizationWeb(ctx); p != nil {
		return out, p
	}
	scope, p := s.optimizationScope(args.OptimizationScope)
	if p != nil {
		return out, p
	}
	out.WorkspaceID, out.GoalID, out.GoalRevision = args.WorkspaceID, scope.goal.ID, scope.goal.Revision
	out.Opportunities = []uiprotocol.OptimizationOpportunity{}
	out.Comparisons = []uiprotocol.OptimizationComparison{}
	points, p := s.goalOptimizationPoints(ctx, scope)
	if p != nil {
		return out, p
	}
	for _, point := range points {
		out.Opportunities = append(out.Opportunities, point.public)
	}
	out.Comparisons, p = s.goalOptimizationComparisons(ctx, scope)
	return out, p
}

func (s *Service) governanceSelect(ctx context.Context, args uiprotocol.GovernanceSelectArgs) (uiprotocol.GovernanceSelectOut, *uiprotocol.Problem) {
	var out uiprotocol.GovernanceSelectOut
	if p := trustedOptimizationWeb(ctx); p != nil {
		return out, p
	}
	if !args.Approved {
		return out, problem(uiprotocol.CodeConsentRequired, "请明确选取一项改进点。", false)
	}
	if args.ExpectedGoalRevision == 0 || !optimizationDigestPattern.MatchString(args.OpportunityID) ||
		!optimizationDigestPattern.MatchString(args.EvidenceDigest) || !optimizationCommandPattern.MatchString(args.CommandID) {
		return out, taskInvalid("选取需要目标修订、改进点、证据摘要和命令标识。")
	}
	scope, p := s.optimizationScope(args.OptimizationScope)
	if p != nil {
		return out, p
	}
	unlock, err := lockCodingGoalContext(ctx, args.WorkspaceID+":"+scope.goal.ID)
	if err != nil {
		return out, mapError(ctx, err, "无法锁定当前目标。")
	}
	defer unlock()
	scope, p = s.optimizationScope(args.OptimizationScope)
	if p != nil {
		return out, p
	}
	if args.ExpectedGoalRevision != scope.goal.Revision {
		return out, errBoardRevisionMismatch()
	}
	points, p := s.goalOptimizationPoints(ctx, scope)
	if p != nil {
		return out, p
	}
	index := slices.IndexFunc(points, func(point optimizationPoint) bool {
		return point.public.ID == args.OpportunityID && constantTimeEqual(point.public.EvidenceDigest, args.EvidenceDigest)
	})
	if index < 0 {
		return out, optimizationChanged()
	}
	point := points[index]
	admit, ok := ctx.Value(optimizationWebAdmissionKey{}).(func() bool)
	if !ok || !admit() {
		return out, problem(uiprotocol.CodeAccessDenied, "当前网页会话已失效，请重新连接。", false)
	}
	dir, err := s.optimizationStoreDir(scope)
	if err != nil {
		return out, problem(uiprotocol.CodeAccessDenied, "工程可读范围内不能存放私有选取。", false)
	}
	store, err := governance.Open(dir)
	if err != nil {
		return out, problem(uiprotocol.CodeDependencyUnavailable, "无法打开本工程的私有选取记录。", true)
	}
	selection, err := store.SelectOptimization(ctx, args.CommandID, governance.SelectedOptimization{
		Selection: uiprotocol.OptimizationSelection{Opportunity: point.public, GoalRevision: scope.goal.Revision},
		Evidence:  point.evidence,
		Actor:     "trusted_web",
	}, admit)
	if errors.Is(err, governance.ErrOptimizationAccess) {
		return out, problem(uiprotocol.CodeAccessDenied, "当前网页会话已失效，请重新连接。", false)
	}
	if errors.Is(err, governance.ErrOptimizationConflict) {
		return out, optimizationChanged()
	}
	if err != nil {
		return out, mapError(ctx, err, "无法保存私有选取。")
	}
	out.Selection = selection.Selection
	return out, nil
}

// loadOptimizationSelection revalidates a private selection before a downstream comparison.
func (s *Service) loadOptimizationSelection(ctx context.Context, in uiprotocol.OptimizationScope, selectionID string) (governance.SelectedOptimization, *uiprotocol.Problem) {
	var empty governance.SelectedOptimization
	if !optimizationDigestPattern.MatchString(selectionID) {
		return empty, taskInvalid("选取标识无效。")
	}
	scope, p := s.optimizationScope(in)
	if p != nil {
		return empty, p
	}
	dir, err := s.optimizationStoreDir(scope)
	if err != nil {
		return empty, problem(uiprotocol.CodeAccessDenied, "工程可读范围内不能读取私有选取。", false)
	}
	if _, err := os.Lstat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return empty, optimizationChanged()
		}
		return empty, problem(uiprotocol.CodeDependencyUnavailable, "无法读取本工程的私有选取。", true)
	}
	store, err := governance.Open(dir)
	if err != nil {
		return empty, problem(uiprotocol.CodeDependencyUnavailable, "无法读取本工程的私有选取。", true)
	}
	selected, err := store.ReadOptimizationSelection(selectionID)
	if err != nil || selected.Evidence.GoalID != scope.goal.ID || selected.Selection.GoalRevision != scope.goal.Revision {
		return empty, optimizationChanged()
	}
	points, p := s.goalOptimizationPoints(ctx, scope)
	if p != nil {
		return empty, p
	}
	for _, point := range points {
		if point.public == selected.Selection.Opportunity && point.evidence == selected.Evidence {
			return selected, nil
		}
	}
	return empty, optimizationChanged()
}

func trustedOptimizationWeb(ctx context.Context) *uiprotocol.Problem {
	if clientChannelOf(ctx) != "web" || responseViewOf(ctx) != viewCurrent {
		return problem(uiprotocol.CodeAccessDenied, "改进点需要当前受信本机网页会话。", false)
	}
	return nil
}

func (s *Service) optimizationScope(in uiprotocol.OptimizationScope) (optimizationGoalScope, *uiprotocol.Problem) {
	var scope optimizationGoalScope
	if in.ExpectedBackendInstanceID == "" || in.ExpectedBackendInstanceID != s.instanceID {
		return scope, problem(uiprotocol.CodeBackendChanged, "后台实例已变化，请重新连接。", false)
	}
	if in.WorkspaceID == "" || in.WorkspaceID != s.boardWorkspaceID() || len(s.cfg.AllowFiles) != 0 || s.workspaceIdentity().ReadOnly {
		return scope, problem(uiprotocol.CodeAccessDenied, "未获准核对本工程的改进点。", false)
	}
	if in.GoalID == "" || in.GoalID != strings.TrimSpace(in.GoalID) {
		return scope, taskInvalid("请提供一个当前工程的目标。")
	}
	if p := validateChatGoalIDArg(in.GoalID); p != nil {
		return scope, p
	}
	if s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return scope, problem(uiprotocol.CodeCapabilityUnavailable, "本工程没有可核对的任务登记。", false)
	}
	root := s.reviewedGoalRoot()
	scope.workspace = s.tasks.workspaceForRoot(root)
	if root == "" || scope.workspace == nil {
		return scope, problem(uiprotocol.CodeRegistrationChanged, "无法确认目标所属工程的受信登记。", false)
	}
	scope.root = s.tasks.registeredObservationRoot(scope.workspace)
	if scope.root == "" {
		return scope, problem(uiprotocol.CodeRegistrationChanged, "无法确认目标所属工程的受信登记。", false)
	}
	var p *uiprotocol.Problem
	scope.board, p = s.openBoardStore()
	if p != nil {
		return scope, p
	}
	g, err := scope.board.GetGoal(in.GoalID)
	if err != nil {
		return scope, boardProblem(err)
	}
	scope.goal = g
	return scope, nil
}

func (s *Service) optimizationStoreDir(scope optimizationGoalScope) (string, error) {
	base, err := resolveReviewStatePath(s.goalStartReceiptDir())
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "optimization-"+projectBinding(scope.root))
	roots := slices.Clone(s.roots)
	for _, workspace := range s.tasks.cfg.Workspaces {
		roots = append(roots, workspace.Root)
		for _, readable := range workspace.ReadOnly {
			roots = append(roots, readable.Path)
		}
	}
	for _, root := range roots {
		rel, err := filepath.Rel(cleanRealPath(root), dir)
		if err != nil || filepath.IsLocal(rel) {
			return "", errors.New("治理选取目录须与工程可读目录隔离")
		}
	}
	return dir, nil
}

func optimizationChanged() *uiprotocol.Problem {
	return problem(uiprotocol.CodeConflict, "改进点、原始证据或当前授权已有变化，请刷新后重新选取。", false)
}

func optimizationDigest(value any) string {
	raw, _ := json.Marshal(value)
	return governance.Digest(raw)
}
