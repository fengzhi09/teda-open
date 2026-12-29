package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/collab/ledger"
	"teda/internal/collab/pool"
	"teda/internal/uiprotocol"
)

// collabDispatch 是 ui.collab.dispatch 的处理函数，只对本机原生命令开放：缺省只预览、不执行；
// 显式 start 或 reconcile 持宿主批准令牌经本机胶合执行，以回执作答，回执不是独立验收。
// 授权只取宿主配置中可见的绑定：预览不打开账本，不回放 pool，也不建处理器、产物或心跳。
// 除任务标识、动作与批准令牌外，派发绑定的每一项事实都由后台从受信配置与业务状态读取，请求不能自报。
func (s *Service) collabDispatch(ctx context.Context, args uiprotocol.CollabDispatchArgs) (out uiprotocol.CollabDispatchOut, prob *uiprotocol.Problem) {
	if clientChannelOf(ctx) != "native" {
		return out, problem(uiprotocol.CodeAccessDenied, "协作派发预览只对本机原生命令开放。", false)
	}
	if strings.TrimSpace(args.TaskID) == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "task_id 必须给出要预览派发的任务 ID。", false)
	}
	// 动作严格封闭：只有 start 与 reconcile 执行，二者必须带宿主批准令牌，缺批准即拒绝；
	// 预览（零值亦按预览）不带令牌，只读。
	execute := args.Action == uiprotocol.CollabDispatchActionStart || args.Action == uiprotocol.CollabDispatchActionReconcile
	reconcile := args.Action == uiprotocol.CollabDispatchActionReconcile
	switch {
	case execute:
		if strings.TrimSpace(args.ApprovalProof) == "" {
			return out, problem(uiprotocol.CodeAccessDenied, "缺少绑定本预览输入的宿主批准令牌，已拒绝。", false)
		}
	case args.Action == "" || args.Action == uiprotocol.CollabDispatchActionPreview:
		if args.ApprovalProof != "" {
			return out, problem(uiprotocol.CodeInvalidArgument, "预览不带批准令牌；实际启动或对账须选择 start 或 reconcile。", false)
		}
	default:
		return out, problem(uiprotocol.CodeInvalidArgument, "action 只允许 preview、start 或 reconcile。", false)
	}
	now := time.Now()
	cfg, err := loadCollabConfig(s.cfg.CollabConfigPath)
	if err == nil {
		err = validateCollabConfig(cfg, now)
	}
	if err != nil {
		return out, collabProblem(ctx, err)
	}
	if s.tasks == nil {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台没有任务服务，无法核对协作配置登记的工程，已拒绝。", false)
	}
	// 当前后台受信工程授权：宿主配置只承认与后台工作空间、受信登记工程精确一致，且现任代次未到期的绑定。
	workspaceID := s.WorkspaceID()
	project := s.collabProject(cfg.ProjectRef)
	if cfg.WorkspaceID != workspaceID || project == nil {
		message := fmt.Sprintf("协作配置的 workspace_id（当前后台为 %s）或登记工程与当前后台不一致，已拒绝。", workspaceID)
		return out, problem(uiprotocol.CodeAccessDenied, message, false)
	}
	if !cfg.ExpiresAt.After(now) {
		return out, problem(uiprotocol.CodeAccessDenied, "协作配置的现任授权代次已到期，已拒绝。", false)
	}
	if prob = s.tasks.require(); prob != nil {
		return out, prob
	}
	view, loadProb := s.tasks.loadTask(ctx, args.TaskID)
	if loadProb != nil {
		return out, loadProb
	}
	// 原任务来源：任务的工作根必须属于协作配置登记的同一个工程。
	if source := s.tasks.workspaceForRoot(view.SourceRoot); source == nil || source.Ref != cfg.ProjectRef {
		return out, problem(uiprotocol.CodeAccessDenied, "任务不属于协作配置登记的工程，已拒绝。", false)
	}
	goal, goalProb := s.lookupInteractionGoal(string(view.GoalID))
	if goalProb != nil {
		return out, goalProb
	}
	// 关联的规格修订一并记下：只有 start 与 reconcile 核对它，预览仍只要求现行目标明确关联该任务。
	linked, linkSpecRevision := false, uint64(0)
	for _, link := range goal.TaskLinks {
		if string(link.TaskID) == view.ID {
			linked, linkSpecRevision = true, link.SpecRevision
		}
	}
	if !linked {
		return out, problem(uiprotocol.CodeAccessDenied, "任务的现行目标没有明确关联该任务，已拒绝。", false)
	}
	// 原运行取现行运行（先 ActiveRun 后 LastRun）。目标修订、规格修订与原运行都必须真实存在：派发记录要冻结的正是它们。
	run := currentTaskRun(view)
	if goal.Revision == 0 || goal.SpecRevision == 0 || run == nil || string(run.Run) == "" {
		return out, problem(uiprotocol.CodeInvalidState, "任务的现行目标缺少修订，或任务没有真实运行，不能预览派发。", false)
	}
	facts := uiprotocol.CollabDispatchFacts{
		WorkspaceID: workspaceID, SpaceID: cfg.SpaceID, ProjectRef: cfg.ProjectRef, HostID: cfg.HostID,
		Generation: cfg.Generation, TaskID: view.ID, TaskRevision: view.Revision,
		GoalID: string(goal.ID), GoalRevision: goal.Revision, SpecRevision: goal.SpecRevision,
		RunID: string(run.Run), GrantEpoch: run.GrantEpoch,
		Capability: uiprotocol.CollabDispatchCapability, CapabilityRevision: uiprotocol.CollabDispatchCapabilityRevision,
	}
	// 受控合成输入是格式标记与全部事实按固定字段顺序编码的 JSON；摘要是它的 SHA-256，
	// 同一组事实必得同一摘要。输出只给摘要与字节数。
	raw, err := json.Marshal(struct {
		Kind string `json:"kind"`
		uiprotocol.CollabDispatchFacts
	}{uiprotocol.CollabDispatchInputKind, facts})
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "合成输入构造失败。", false)
	}
	if execute {
		// 换版核对：任务在现行目标中的关联规格修订须等于目标现行规格修订，原运行的授权代次须等于任务现行代次。
		// 任一不符即拒绝：预览已失效，须重新预览取得绑定新输入的批准。
		if linkSpecRevision != goal.SpecRevision {
			return out, problem(uiprotocol.CodeInvalidState, "任务在现行目标中的规格修订已变化，与预览不一致，请重新预览。", false)
		}
		if run.GrantEpoch != view.GrantEpoch {
			return out, problem(uiprotocol.CodeInvalidState, "任务的授权代次已变化，与预览不一致，请重新预览。", false)
		}
		// 本机执行胶合：宿主目录只取固定配置里 collab.json 所在目录，不取请求中的路径、主机或任何业务输入。
		receipt, runErr := runCollabLocalDispatch(ctx, cfg, filepath.Dir(s.cfg.CollabConfigPath), facts, raw, args.ApprovalProof, reconcile)
		if runErr != nil {
			return out, collabDispatchProblem(ctx, runErr)
		}
		if receipt.Artifact == nil {
			return out, problem(uiprotocol.CodeInternal, "本机协作派发没有返回产物回执。", false)
		}
		// 批准已核对并已执行：标已获准。回执只报告本机派发的执行记录，不是对任务或目标的独立验收。
		out = uiprotocol.CollabDispatchOut{
			CollabDispatchFacts: facts,
			ExpiresAt:           stamp(cfg.ExpiresAt),
			Input: uiprotocol.CollabDispatchInputOut{
				Kind: uiprotocol.CollabDispatchInputKind, Digest: string(pool.DigestOf(raw)), Bytes: len(raw),
			},
			Approval: uiprotocol.CollabDispatchApprovalOut{
				Required: true, BoundTo: uiprotocol.CollabDispatchApprovalBoundTo, Status: uiprotocol.CollabDispatchApprovalApproved,
			},
			Receipt: &uiprotocol.CollabDispatchReceiptOut{
				DispatchID: string(receipt.DispatchID),
				Artifact: uiprotocol.CollabDispatchArtifactOut{
					Digest: string(receipt.Artifact.Digest), Size: receipt.Artifact.Size,
				},
				ExecutionCount: int(receipt.ExecutionCount),
				At:             stamp(receipt.At),
			},
		}
		return out, nil
	}
	// 预览保持只读：不执行，批准仍缺，executable 保持零值 false，没有回执。
	out = uiprotocol.CollabDispatchOut{
		CollabDispatchFacts: facts,
		ExpiresAt:           stamp(cfg.ExpiresAt),
		Input: uiprotocol.CollabDispatchInputOut{
			Kind: uiprotocol.CollabDispatchInputKind, Digest: string(pool.DigestOf(raw)), Bytes: len(raw),
		},
		Approval: uiprotocol.CollabDispatchApprovalOut{
			Required: true, BoundTo: uiprotocol.CollabDispatchApprovalBoundTo, Status: uiprotocol.CollabDispatchApprovalMissing,
		},
	}
	return out, nil
}

// collabDispatchProblem 把本机派发胶合返回的错误映射为稳定问题码：清单内的类别各得固定文本，
// 其余一律按内部错误处理。不回显底层错误文本，也不含令牌、路径或配置内容。
func collabDispatchProblem(ctx context.Context, err error) *uiprotocol.Problem {
	is := func(kinds ...error) bool {
		for _, kind := range kinds {
			if errors.Is(err, kind) {
				return true
			}
		}
		return false
	}
	switch {
	case is(errCollabDispatchPermit, errCollabDispatchProof):
		return problem(uiprotocol.CodeAccessDenied, "缺少绑定本预览输入的有效宿主批准，已拒绝。", false)
	case is(errCollabDispatchHost, pool.ErrUnauthorized, pool.ErrStaleGeneration, pool.ErrAuthorizationRevoked,
		pool.ErrAuthorizationExpired, pool.ErrHostRevoked, pool.ErrHostNotRegistered,
		pool.ErrCrossMachineDisabled, pool.ErrCapabilityNotGranted):
		return problem(uiprotocol.CodeAccessDenied, "本机协作授权不足、已被撤销或已过期，已拒绝。", false)
	case is(errCollabDisabled, errCollabConfigUnsafe, errCollabConfigMalformed, errCollabSpaceMismatch, errCollabRecordConflict):
		return collabProblem(ctx, err)
	case is(errCollabDispatchLedger):
		return problem(uiprotocol.CodeCapabilityUnavailable, "本机派发账本暂不可用，请稍后重试。", false)
	case is(errCollabDispatchDir):
		return problem(uiprotocol.CodeInvalidState, "本机处理器私有目录不受信，已拒绝。", false)
	case is(ledger.ErrSpaceMismatch):
		return problem(uiprotocol.CodeInvalidState, "协作配置与本机空间账本不一致，已拒绝。", false)
	case is(errCollabDispatchFacts, pool.ErrInputMismatch):
		return problem(uiprotocol.CodeInvalidState, "派发事实或输入与预览不一致，请重新预览。", false)
	case is(pool.ErrTaskDispatched, pool.ErrDispatchConflict, pool.ErrInstanceConflict, pool.ErrHostBindingConflict, pool.ErrDispatchExpired):
		return problem(uiprotocol.CodeInvalidState, "本机派发账本已有冲突或已过期的派发记录，请先对账。", false)
	case is(pool.ErrDelegationNotFound):
		return problem(uiprotocol.CodeInvalidState, "本机派发账本没有该派发的记录，须先实际启动。", false)
	case is(pool.ErrNoExecutor, pool.ErrHostOffline, pool.ErrStaleHeartbeat):
		return problem(uiprotocol.CodeCapabilityUnavailable, "本机协作执行者不在线，请稍后重试。", false)
	case is(pool.ErrDispatchUnknown, pool.ErrResultUnknown):
		return problem(uiprotocol.CodeInvalidState, "本机派发结果未知，请对账确认。", false)
	case is(pool.ErrArtifactMismatch, pool.ErrInvalidDigest):
		return problem(uiprotocol.CodeInvalidState, "本机派发的产物与回执不一致，未通过核验。", false)
	case is(context.Canceled, context.DeadlineExceeded):
		return problem(uiprotocol.CodeInternal, "本机协作派发未完成，结果未知，请对账确认。", false)
	}
	return problem(uiprotocol.CodeInternal, "本机协作派发失败。", false)
}
