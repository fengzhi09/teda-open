package backend

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

// presalesStartRead 是 ui.presales.start.read 的只读入口：不写业务、不创建锁文件、不发起模型调用，
// 只依据原子替换回执文件与当前正式授权/资料快照报告启动所处状态。
func (s *Service) presalesStartRead(ctx context.Context, args uiprotocol.PresalesStartReadArgs) (uiprotocol.PresalesStartReadOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesStartReadOut
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return out, prob
	}
	binding, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding)
	if !ok || clientChannelOf(ctx) != "web" || binding.scope == "" || binding.active == nil ||
		binding.instanceID != s.instanceID {
		return out, presalesStartDenied()
	}
	if s.isClosed() || s.workspaceIdentity().ReadOnly || len(s.cfg.AllowFiles) > 0 {
		return out, presalesStartUnavailable()
	}
	args.CommandID = strings.TrimSpace(args.CommandID)
	args.GoalID = strings.TrimSpace(args.GoalID)
	workspaceID := strings.TrimSpace(args.ExpectedWorkspaceID)
	if workspaceID == "" || workspaceID != binding.workspaceID || binding.workspaceID != s.boardWorkspaceID() {
		return out, presalesStartDenied()
	}
	if args.CommandID == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "读取客服启动状态需要 command_id。", false)
	}
	if !binding.active() || ctx.Err() != nil {
		return out, presalesStartSessionChanged()
	}

	data, err := readGoalStartReceiptFile(filepath.Join(s.boardStateBaseDir(), workspaceID, goalStartReceiptFileName))
	if err != nil {
		return out, presalesStartUnavailable()
	}
	rec, found := data.Receipts[args.CommandID]
	if !found {
		if !binding.active() || ctx.Err() != nil {
			return out, presalesStartSessionChanged()
		}
		return uiprotocol.PresalesStartReadOut{
			WorkspaceID: workspaceID, CommandID: args.CommandID,
			State: uiprotocol.PresalesStartStateNotAccepted,
		}, nil
	}
	if rec.CommandID != args.CommandID || rec.WorkspaceID != workspaceID || rec.SuiteID != builtins.SuiteCustomerServiceID {
		return out, presalesStartDenied()
	}
	if args.GoalID != "" && rec.GoalID != args.GoalID {
		return out, problem(uiprotocol.CodeConflict, "启动回执所属目标与请求的精确目标不一致。", false)
	}

	// 旧回执缺少身份与当前资料绑定证据时保守只返回 generic uncertain，不推测目标或结果。
	if rec.PresalesDispatch == nil {
		if !binding.active() || ctx.Err() != nil {
			return out, presalesStartSessionChanged()
		}
		state := uiprotocol.PresalesStartStateUncertain
		if !rec.Completed && rec.InitialUndispatched {
			state = uiprotocol.PresalesStartStateUndispatched
		}
		return uiprotocol.PresalesStartReadOut{
			WorkspaceID: workspaceID, CommandID: args.CommandID, State: state,
		}, nil
	}
	ev := rec.PresalesDispatch
	if ev.CommandID != args.CommandID || ev.WorkspaceID != workspaceID ||
		ev.GoalID == "" || rec.GoalID != ev.GoalID ||
		ev.SuiteID != rec.SuiteID || ev.SuiteRevision != rec.SuiteRevision ||
		ev.Subject == "" || ev.Subject != s.presalesSubject() ||
		strings.TrimSpace(ev.OwnerInstanceID) == "" || ev.RequestHash == "" ||
		strings.TrimSpace(ev.Store) == "" || strings.TrimSpace(ev.Team) == "" ||
		strings.TrimSpace(ev.SourceRevision) == "" || strings.TrimSpace(ev.SourceDigest) == "" ||
		ev.GoalSpecRevision == 0 {
		return out, presalesStartDenied()
	}

	// 先核对当前有效 published 资料与套件授权，再读取目标与规格并确认未换版。
	if prob := s.verifyPresalesStartMaterial(ctx, workspaceID, ev); prob != nil {
		return out, prob
	}
	if !binding.active() || ctx.Err() != nil {
		return out, presalesStartSessionChanged()
	}

	goal, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), workspaceID, ev.GoalID, s.cfg.BoardOptions...)
	if err != nil {
		return out, boardProblem(err)
	}
	if goal.ID != ev.GoalID || goal.Suite == nil || goal.Suite.SuiteID != ev.SuiteID ||
		goal.Suite.SuiteRevision != ev.SuiteRevision || goal.SpecRevision != ev.GoalSpecRevision ||
		goal.Status == goalbook.GoalCanceled {
		return out, presalesStartDenied()
	}
	if !binding.active() || ctx.Err() != nil {
		return out, presalesStartSessionChanged()
	}

	state, resultID := s.presalesStartReadState(workspaceID, rec, goal)
	out = uiprotocol.PresalesStartReadOut{
		WorkspaceID: workspaceID, CommandID: args.CommandID, State: state,
		GoalID: goal.ID, GoalRevision: goal.Revision, GoalSpecRevision: goal.SpecRevision,
		ResultID: resultID,
	}
	return out, nil
}

func (s *Service) presalesStartReadState(workspaceID string, rec goalStartReceipt, goal goalbook.Goal) (string, string) {
	ev := rec.PresalesDispatch
	if ev == nil {
		return uiprotocol.PresalesStartStateUncertain, ""
	}
	if ev.Phase == goalStartPresalesPhaseCompleted || rec.Completed {
		if !rec.Completed || ev.Phase != goalStartPresalesPhaseCompleted ||
			ev.ResultID == "" || ev.ResultID != rec.ResultID {
			return uiprotocol.PresalesStartStateUncertain, ""
		}
		if !s.verifyPresalesStartResult(workspaceID, rec, goal) {
			return uiprotocol.PresalesStartStateUncertain, ""
		}
		return uiprotocol.PresalesStartStateCompleted, rec.ResultID
	}
	switch ev.Phase {
	case goalStartPresalesPhaseClaimed:
		// 仅在原实例仍存活且真实请求期限未过时明确在途；否则保守不确定。
		if ev.OwnerInstanceID == s.instanceID && !ev.Deadline.IsZero() && time.Now().UTC().Before(ev.Deadline) {
			return uiprotocol.PresalesStartStateInFlight, ""
		}
		return uiprotocol.PresalesStartStateUncertain, ""
	case goalStartPresalesPhaseTimeout:
		return uiprotocol.PresalesStartStateTimeout, ""
	case goalStartPresalesPhaseCanceled:
		return uiprotocol.PresalesStartStateCanceled, ""
	case goalStartPresalesPhaseFailed:
		return uiprotocol.PresalesStartStateFailed, ""
	default:
		return uiprotocol.PresalesStartStateUncertain, ""
	}
}

// verifyPresalesStartResult 确认目标簿中的运行、交付/问题确属该完成结果且套件修订一致。
func (s *Service) verifyPresalesStartResult(workspaceID string, rec goalStartReceipt, goal goalbook.Goal) bool {
	if goal.Suite == nil || goal.Suite.SuiteID != builtins.SuiteCustomerServiceID {
		return false
	}
	cmdRec, err := goalbook.ReadWorkspaceReceipt(s.boardStateBaseDir(), workspaceID, rec.CommandID, s.cfg.BoardOptions...)
	if err != nil || cmdRec.CommandID != rec.CommandID || cmdRec.Operation != "start_run" ||
		cmdRec.TargetID != goal.ID {
		return false
	}
	var run *goalbook.RunRecord
	for i := range goal.Runs {
		r := &goal.Runs[i]
		if r.RunID == cmdRec.ResultID && r.Kind == builtins.SuiteCustomerServiceID &&
			r.Status == "succeeded" && r.SpecRevision == goal.SpecRevision &&
			r.SuiteID == goal.Suite.SuiteID && r.SuiteRevision == goal.Suite.SuiteRevision {
			run = r
			break
		}
	}
	if run == nil {
		return false
	}
	if rec.ResultID == run.RunID {
		return true
	}
	if q := goal.PendingQuestion; q != nil && q.ID == rec.ResultID {
		return true
	}
	for i := range goal.Deliveries {
		d := &goal.Deliveries[i]
		if d.ID == rec.ResultID && d.RunID == run.RunID &&
			(d.Status == goalbook.DeliveryReady || d.Status == goalbook.DeliveryDraft) &&
			d.SuiteID == goal.Suite.SuiteID && d.SuiteRevision == goal.Suite.SuiteRevision {
			return true
		}
	}
	return false
}

// verifyPresalesStartMaterial 只读核对派发证据所属正式单店、团队、套件与现行资料修订/摘要/有效期及主体。
func (s *Service) verifyPresalesStartMaterial(ctx context.Context, workspaceID string, ev *goalStartPresalesDispatch) *uiprotocol.Problem {
	unlock := presalesWriteLocks.lock(workspaceID)
	defer unlock()
	if ctx.Err() != nil {
		return presalesStartSessionChanged()
	}
	state, prob := s.loadPresalesStateReadOnly()
	if prob != nil {
		return presalesStartUnavailable()
	}
	if state.Mode != uiprotocol.PresalesModeFormal || state.ActiveStore != ev.Store || state.ActiveTeam != ev.Team {
		return presalesStartDenied()
	}
	res, err := resource.OpenReadOnly(ctx, s.boardBuiltinsResourceDir())
	if err != nil {
		return presalesStartUnavailable()
	}
	defer res.Close()
	caller := resource.Caller{Role: resource.RoleReader, WorkspaceID: workspaceID, StoreID: ev.Store, TeamID: ev.Team}
	items, err := res.Search(ctx, caller, resource.SearchRequest{
		Source: builtins.SourceBuiltin, PackageID: builtins.PackageCustomerService,
	})
	if err != nil {
		return suiteTargetProblem(err)
	}
	if len(items) == 0 {
		return presalesStartDenied()
	}
	if strconv.Itoa(items[0].Ref.Revision) != ev.SuiteRevision {
		return suiteTargetProblem(resource.ErrRevisionConflict)
	}
	store, err := s.openPresalesLocalStoreService(res, nil)
	if err != nil {
		return presalesStartUnavailable()
	}
	snapshot, err := store.ReadPublishedStore(ctx, ev.Store, ev.Team)
	if errors.Is(err, presales.ErrForbidden) || errors.Is(err, presales.ErrStoreScope) {
		return presalesStartDenied()
	}
	if err != nil {
		return presalesStartUnavailable()
	}
	if snapshot.Store != ev.Store || snapshot.Material.Team != ev.Team || snapshot.Material.Synthetic {
		return presalesStartDenied()
	}
	if strconv.Itoa(snapshot.Revision) != ev.SourceRevision || snapshot.SourceDigest != ev.SourceDigest {
		return problem(uiprotocol.CodeConflict, "客服资料修订或来源已变化，请刷新后重新读取启动状态。", false)
	}
	if !s.presalesNow().UTC().Before(snapshot.Material.ExpiresAt) {
		return problem(uiprotocol.CodeSnapshotExpired, "客服资料已过有效期，不能读取启动状态。", false)
	}
	return nil
}

func presalesStartDenied() *uiprotocol.Problem {
	return problem(uiprotocol.CodeAccessDenied, "当前网页会话、目标、回执或授权已失效，不能读取客服启动状态。", false)
}

func presalesStartUnavailable() *uiprotocol.Problem {
	return problem(uiprotocol.CodeDependencyUnavailable, "无法读取客服启动状态，请稍后重试。", true)
}

func presalesStartSessionChanged() *uiprotocol.Problem {
	return problem(uiprotocol.CodeBackendChanged, "网页会话已变更，不能读取客服启动状态。", false)
}
