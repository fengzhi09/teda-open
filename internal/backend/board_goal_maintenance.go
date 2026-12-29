package backend

import (
	"context"
	"strings"
	"time"

	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

const goalMaintenancePurpose = "sop-maintenance"

type goalMaintenanceProof struct {
	GoalID       string                     `json:"goal_id"`
	GoalRevision uint64                     `json:"goal_revision"`
	Dimensions   uiprotocol.BoardDimensions `json:"dimensions"`
	Snapshot     string                     `json:"snapshot"`
}

type goalMaintenanceBoardArgs struct {
	uiprotocol.Base
	Action                    string                         `json:"action"`
	ExpectedBackendInstanceID string                         `json:"expected_backend_instance_id"`
	GoalID                    string                         `json:"goal_id"`
	ExpectedRevision          uint64                         `json:"expected_revision"`
	CommandID                 string                         `json:"command_id"`
	Maintenance               uiprotocol.GoalMaintenanceArgs `json:"maintenance"`
}

func (s *Service) offerGoalMaintenance(g goalbook.Goal, coverage *goalCoverage) {
	if s.reviewedGoalRoot() == "" {
		return
	}
	proof := goalReviewProof{Purpose: goalMaintenancePurpose, Expires: stamp(time.Now().UTC().Add(goalReviewLifetime)),
		Maintenance: &goalMaintenanceProof{GoalID: g.ID, GoalRevision: g.Revision, Dimensions: coverage.dims, Snapshot: coverage.snapshot}}
	coverage.out.Proof = s.issueGoalReviewProof(proof, false)
	if coverage.out.Proof != "" {
		coverage.out.ExpiresAt = proof.Expires
		coverage.out.Reason += "也可登记首版流程维护草稿。"
	}
}

func (s *Service) ensureGoalMaintenance(ctx context.Context, args goalMaintenanceBoardArgs) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	var out uiprotocol.BoardOut
	if responseViewOf(ctx) == viewLegacy {
		return out, problem(uiprotocol.CodeVersionUnsupported, "登记流程维护需要当前协议版本。", false)
	}
	if s.isClosed() || len(s.cfg.AllowFiles) > 0 {
		return out, problem(uiprotocol.CodeAccessDenied, "当前工作区无权登记流程维护。", false)
	}
	if p := s.guardBoardWritable(); p != nil {
		return out, p
	}
	if strings.TrimSpace(args.CommandID) == "" || len(args.CommandID) > 64 || args.GoalID == "" || args.ExpectedRevision == 0 {
		return out, taskInvalid("登记流程维护须指定当前工程的目标、修订和命令标识。")
	}
	if !args.Maintenance.Approved || args.Maintenance.Proof == "" {
		return out, problem(uiprotocol.CodeConsentRequired, "请在原目标审阅并明确批准登记维护草稿。", false)
	}
	proof, ok := s.readGoalReviewProof(args.Maintenance.Proof, goalMaintenancePurpose)
	if !ok || proof.Maintenance == nil || proof.Maintenance.GoalID != args.GoalID || proof.Maintenance.GoalRevision != args.ExpectedRevision {
		return out, problem(uiprotocol.CodePlanMismatch, "维护登记与当前工程的原目标或已审阅修订不符。", false)
	}
	if !goalReviewProofFresh(proof) {
		return out, problem(uiprotocol.CodeSnapshotExpired, "维护登记的核对结果已过期，请重新预览。", false)
	}
	g, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), s.boardWorkspaceID(), args.GoalID, s.cfg.BoardOptions...)
	if err != nil {
		return out, boardProblem(err)
	}
	if p := validateReviewGoal(g, args.ExpectedRevision); p != nil {
		return out, p
	}
	live, err := s.loadLiveSuites(ctx)
	coverage := s.reviewGoalCoverage(ctx, g, &proof.Maintenance.Dimensions, false, live, err)
	if coverage.out.Status != uiprotocol.GoalCoverageMissing {
		if coverage.out.Status == uiprotocol.GoalCoverageNeedsAuthorization || coverage.out.Status == uiprotocol.GoalCoverageDependencyUnavailable {
			return out, coverage.problem()
		}
		return out, problem(uiprotocol.CodeConflict, "当前发布目录已变化，请重新核对本目标的覆盖情况。", false)
	}
	if coverage.snapshot != proof.Maintenance.Snapshot {
		return out, problem(uiprotocol.CodePlanMismatch, "目录、适用范围或授权已变化，请重新核对。", false)
	}
	if err := ctx.Err(); err != nil {
		return out, mapError(ctx, err, "登记流程维护请求已取消。")
	}
	if !goalReviewProofFresh(proof) {
		return out, problem(uiprotocol.CodeSnapshotExpired, "维护登记的核对结果已过期，请重新预览。", false)
	}
	st, p := s.openBoardStore()
	if p != nil {
		return out, p
	}
	key := goalReviewHash(struct {
		Scope      resource.Caller
		Dimensions uiprotocol.BoardDimensions
	}{coverage.scope, coverage.dims})
	rec, created, err := st.EnsureMaintenance(goalbook.EnsureMaintenanceInput{
		CommandMeta: goalbook.CommandMeta{CommandID: strings.TrimSpace(args.CommandID), ExpectedRevision: g.Revision},
		WorkspaceID: s.boardWorkspaceID(), GoalID: g.ID, DraftID: "sop-maintenance-" + key, Evidence: coverage.snapshot,
		Title: "维护" + aftersalesScopeLabel(coverage.dims) + "流程",
	})
	if err != nil {
		return out, boardProblem(err)
	}
	draft, err := st.GetGoal(rec.ResultID)
	if err != nil {
		return out, boardProblem(err)
	}
	receipt := &uiprotocol.BoardReceipt{CommandID: rec.CommandID, Operation: rec.Operation, TargetID: rec.TargetID,
		ResultID: rec.ResultID, Revision: rec.Revision, Replayed: rec.Replayed, Summary: rec.Summary}
	out, p = s.projectBoard(ctx, st, "", g.ID, false, receipt, nil, nil)
	out.Maintenance = &uiprotocol.GoalMaintenanceOut{GoalID: draft.ID, TopicID: draft.TopicID, Created: created}
	return out, p
}
