package backend

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/suiterun"
	"teda/internal/uiprotocol"
)

// goalStartPresalesDispatchKey 仅由 ui.goals.start 的当前正式售前解释路径挂到 ctx。
type goalStartPresalesDispatchKey struct{}

type goalStartPresalesDispatchState struct {
	claimed bool
	closed  bool
	prob    *uiprotocol.Problem
}

type goalStartPresalesDispatchHook struct {
	commandID       string
	requestHash     string
	ownerInstanceID string
	state           *goalStartPresalesDispatchState
	verify          func(context.Context, goalbook.Goal, *suiterun.PresalesOptions) *uiprotocol.Problem
}

// beforeGoalStartPresalesInterpret 在即将向售前模型出站前重核网页快照活性、最新目标与当前正式资料授权，
// 再用唯一回执 CAS 写入派发证据；不可核验或过期时绝不发模型。
func (s *Service) beforeGoalStartPresalesInterpret(ctx context.Context, g goalbook.Goal, opts *suiterun.PresalesOptions) error {
	hook, _ := ctx.Value(goalStartPresalesDispatchKey{}).(*goalStartPresalesDispatchHook)
	if hook == nil || opts == nil || opts.Scope == nil || opts.Scope.SyntheticDemo {
		return nil
	}
	if g.Suite == nil {
		return presales.ErrForbidden
	}
	reject := func(p *uiprotocol.Problem) error {
		if hook.state.prob == nil {
			hook.state.prob = p
		}
		return presales.ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if b, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding); ok && (b.active == nil || !b.active()) {
		return reject(presalesStartSessionChanged())
	}
	if hook.verify != nil {
		if prob := hook.verify(ctx, g, opts); prob != nil {
			return reject(prob)
		}
	}
	deadline, _ := ctx.Deadline()
	ev := goalStartPresalesDispatch{
		CommandID:        hook.commandID,
		RequestHash:      hook.requestHash,
		OwnerInstanceID:  hook.ownerInstanceID,
		Subject:          s.presalesSubject(),
		WorkspaceID:      s.boardWorkspaceID(),
		Store:            strings.TrimSpace(opts.Scope.Store),
		Team:             strings.TrimSpace(opts.Scope.Team),
		GoalID:           g.ID,
		GoalSpecRevision: g.SpecRevision,
		SuiteID:          g.Suite.SuiteID,
		SuiteRevision:    g.Suite.SuiteRevision,
		SourceRevision:   strings.TrimSpace(opts.Scope.ExpectedRevision),
		SourceDigest:     strings.TrimSpace(opts.Scope.ExpectedDigest),
		Deadline:         deadline,
	}
	if _, prob := s.claimGoalStartPresalesDispatch(ev); prob != nil {
		return reject(prob)
	}
	hook.state.claimed = true
	if err := ctx.Err(); err != nil {
		return err
	}
	if b, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding); ok && (b.active == nil || !b.active()) {
		return reject(presalesStartSessionChanged())
	}
	return nil
}

func goalStartArgsInterpretObjective(args *uiprotocol.PresalesDemandArgs) bool {
	return args != nil && args.InterpretObjective != nil && *args.InterpretObjective
}

func (s *Service) verifyGoalStartPresalesDispatch(
	ctx context.Context,
	st *goalbook.Store,
	goalID string,
	opts *suiterun.PresalesOptions,
) *uiprotocol.Problem {
	latest, err := st.GetGoal(goalID)
	if err != nil {
		return boardProblem(err)
	}
	if latest.ID != goalID || latest.Suite == nil || latest.Suite.SuiteID != builtins.SuiteCustomerServiceID ||
		opts == nil || opts.Scope == nil || opts.Scope.SyntheticDemo {
		return problem(uiprotocol.CodeConflict, "最新目标或套件已变化，拒绝向售前模型派发。", false)
	}
	cat, _, ref, err := s.openAuthorizedPresalesContext(ctx, opts.Scope.Store, opts.Scope.Team)
	if err != nil {
		return presalesRunProblem(ctx, err)
	}
	defer func() { _ = cat.Close() }()
	if ref.Subject != s.presalesSubject() || ref.Mode != uiprotocol.PresalesModeFormal || !ref.Available || ref.Synthetic ||
		ref.Store != strings.TrimSpace(opts.Scope.Store) || ref.Team != strings.TrimSpace(opts.Scope.Team) ||
		strconv.Itoa(ref.Revision) != strings.TrimSpace(opts.Scope.ExpectedRevision) ||
		ref.SourceDigest != strings.TrimSpace(opts.Scope.ExpectedDigest) ||
		!s.presalesNow().UTC().Before(ref.ExpiresAt) {
		return problem(uiprotocol.CodeConflict, "当前正式资料修订、摘要、授权或有效期与请求不一致，拒绝向售前模型派发。", false)
	}
	if opts.InterpretObjective {
		latest.Objective = ""
	}
	return s.verifyPresalesSuiteStepBindingForScope(ctx, cat, latest, ref.Store, true, false)
}

// executePresalesGoalStart 在持久 Topic/Goal 已创建或复用后执行客服套件。
// 不创建 L2 任务，不套用编程工程、档位或验收器；结果以结构化草稿/待补资料返回。
func (s *Service) executePresalesGoalStart(
	ctx context.Context,
	st *goalbook.Store,
	req *preparedGoalStart,
	rec goalStartReceipt,
) (uiprotocol.GoalsStartOut, *uiprotocol.Problem) {
	var out uiprotocol.GoalsStartOut
	if hook := getTestGoalStartHook(); hook != nil && hook.beforePresalesRun != nil {
		if err := hook.beforePresalesRun(req.cmdID, rec.TopicID, rec.GoalID); err != nil {
			return out, mapError(ctx, err, "请求在执行客服套件前已中断。")
		}
	}
	var dispatch *goalStartPresalesDispatchState
	if goalStartArgsInterpretObjective(req.presales) && !rec.Completed {
		if rec.PresalesDispatch != nil {
			return out, problem(uiprotocol.CodeConflict, "同一 command_id 已登记售前模型派发可能，拒绝重新启动或补发第二笔。", false)
		}
		if !rec.InitialUndispatched {
			return out, problem(uiprotocol.CodeConflict, "旧版未完成启动回执无法确认是否已派发，已按不确定处理，请使用新的 command_id。", false)
		}
		dispatch = &goalStartPresalesDispatchState{}
		ctx = context.WithValue(ctx, goalStartPresalesDispatchKey{}, &goalStartPresalesDispatchHook{
			commandID: req.cmdID, requestHash: req.hash, ownerInstanceID: s.instanceID, state: dispatch,
			verify: func(vctx context.Context, g goalbook.Goal, opts *suiterun.PresalesOptions) *uiprotocol.Problem {
				if g.Suite == nil {
					return problem(uiprotocol.CodeConflict, "目标套件已变化，拒绝向售前模型派发。", false)
				}
				prob := s.verifyGoalStartPresalesDispatch(vctx, st, rec.GoalID, opts)
				if prob != nil {
					return prob
				}
				latest, err := st.GetGoal(rec.GoalID)
				if err != nil || latest.SpecRevision != g.SpecRevision ||
					latest.Suite == nil || latest.Suite.SuiteRevision != g.Suite.SuiteRevision {
					return problem(uiprotocol.CodeConflict, "最新目标规格已变化，拒绝向售前模型派发。", false)
				}
				return nil
			},
		})
	}
	res, prob := s.runPresalesOutcomeForGoalStart(ctx, st, rec.GoalID, req.cmdID, rec.InitialGoalRev, req.presales)
	if prob != nil {
		if dispatch == nil {
			return out, prob
		}
		if dispatch.prob != nil {
			if dispatch.claimed && !dispatch.closed {
				dispatch.closed = true
				if p := s.updateGoalStartPresalesDispatch(req.cmdID, s.instanceID, req.hash, goalStartPresalesPhaseFailed, ""); p != nil {
					return out, p
				}
			}
			return out, dispatch.prob
		}
		if dispatch.claimed && !dispatch.closed {
			dispatch.closed = true
			phase := goalStartPresalesPhaseUnknown
			switch {
			case prob.Code == uiprotocol.CodeTimeout:
				phase = goalStartPresalesPhaseTimeout
			case prob.Code == uiprotocol.CodeCanceled:
				phase = goalStartPresalesPhaseCanceled
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				phase = goalStartPresalesPhaseTimeout
			case errors.Is(ctx.Err(), context.Canceled):
				phase = goalStartPresalesPhaseCanceled
			case prob.Code == uiprotocol.CodeInvalidArgument:
				phase = goalStartPresalesPhaseFailed
			}
			if prob.Code == uiprotocol.CodeTimeout || prob.Code == uiprotocol.CodeCanceled {
				prob = problem(prob.Code, "售前理解未完成，原命令已登记派发可能；请只读核对原命令启动状态，不要重发。", false)
			}
			if p := s.updateGoalStartPresalesDispatch(req.cmdID, s.instanceID, req.hash, phase, ""); p != nil {
				return out, p
			}
		}
		return out, prob
	}
	rec.Completed = true
	rec.ResultID = res.outcome.ResultID
	if dispatch != nil && dispatch.claimed && !dispatch.closed {
		dispatch.closed = true
		if prob := s.completeGoalStartPresalesReceipt(rec); prob != nil {
			return out, prob
		}
	} else if prob := s.saveGoalStartReceipt(rec); prob != nil {
		return out, prob
	}
	return s.buildPresalesGoalsStartOut(rec, res), nil
}

// replayPresalesGoalStart 按同一 command_id 重放既有客服终态；不重复查询商品、创建交付或发起问答。
func (s *Service) replayPresalesGoalStart(
	ctx context.Context,
	st *goalbook.Store,
	req *preparedGoalStart,
	rec goalStartReceipt,
) (uiprotocol.GoalsStartOut, *uiprotocol.Problem) {
	var out uiprotocol.GoalsStartOut
	if strings.TrimSpace(rec.GoalID) == "" {
		return out, problem(uiprotocol.CodeConflict, "客服启动回执缺少目标，拒绝重放。", false)
	}
	if rec.ConfigRevision != "" && rec.ConfigRevision != req.configRevision {
		return out, problem(uiprotocol.CodeRegistrationChanged, "受信配置修订已变化，不能按原回执重放客服结果，请刷新后使用新的 command_id。", false)
	}
	res, prob := s.runPresalesOutcomeForGoalStart(ctx, st, rec.GoalID, req.cmdID, 0, req.presales)
	if prob != nil {
		return out, prob
	}
	if rec.TopicID != "" && res.goal.TopicID != rec.TopicID {
		return out, problem(uiprotocol.CodeConflict, "客服启动回执所属议题与当前目标不一致，拒绝重放。", false)
	}
	return s.buildPresalesGoalsStartOut(rec, res), nil
}

func (s *Service) runPresalesOutcomeForGoalStart(
	ctx context.Context,
	st *goalbook.Store,
	goalID, cmdID string,
	expectedRev uint64,
	presalesArgs *uiprotocol.PresalesDemandArgs,
) (presalesRunOutcome, *uiprotocol.Problem) {
	res, prob := s.runPresalesOutcome(ctx, st, goalID, uiprotocol.BoardApplyArgs{
		ExpectedRevision: expectedRev,
		WorkKind:         uiprotocol.SuiteCustomerServiceID,
		Presales:         presalesArgs,
	}, cmdID)
	if prob != nil {
		return presalesRunOutcome{}, prob
	}
	if prob := presalesStartOutcomeProblem(res.outcome); prob != nil {
		return presalesRunOutcome{}, prob
	}
	return res, nil
}

func presalesStartStatus(status presales.Status) (string, string) {
	switch status {
	case presales.StatusDraft:
		return uiprotocol.GoalsStartPresalesStatusDraft, "待人工审核"
	case presales.StatusAskUser:
		return uiprotocol.GoalsStartPresalesStatusAskUser, "待补充条件"
	case presales.StatusNeedsEvidence:
		return uiprotocol.GoalsStartPresalesStatusNeedsMaterials, "待补资料"
	case presales.StatusNoMatch:
		return uiprotocol.GoalsStartPresalesStatusNoMatch, "无匹配"
	default:
		return string(status), "执行受阻"
	}
}

func presalesStartGaps(outcome suiterun.Outcome, materials uiprotocol.GoalsStartMaterialsOut) []string {
	gaps := make([]string, 0, len(materials.Gaps)+2)
	gaps = append(gaps, materials.Gaps...)
	switch outcome.Status {
	case presales.StatusDraft:
		gaps = append(gaps, "草稿仅待人工审核；系统不会发送消息、建单或收款。")
	case presales.StatusAskUser:
		if outcome.Reason == presales.ReasonMissingFit {
			gaps = append(gaps, "已发起缺失款式条件的澄清，确认前未查询商品。")
		} else {
			gaps = append(gaps, "缺少单件预算等必要条件，已发起客服预算问答；确认前未查询商品。")
		}
	case presales.StatusNeedsEvidence:
		if summary := strings.TrimSpace(outcome.Summary); summary != "" {
			gaps = append(gaps, summary)
		}
		gaps = append(gaps, "关键商品事实待核实，未生成草稿；请补齐或更新授权单店资料后重新确认。")
	case presales.StatusNoMatch:
		if summary := strings.TrimSpace(outcome.Summary); summary != "" {
			gaps = append(gaps, summary)
		}
		gaps = append(gaps, "当前条件下没有合资格商品，未生成草稿；请调整顾客条件或更新单店资料后重新确认。")
	}
	return gaps
}

func presalesStartNextActions(outcome suiterun.Outcome, q *uiprotocol.BoardQuestion) []string {
	switch outcome.Status {
	case presales.StatusDraft:
		return []string{
			"人工审核草稿与内部依据后再决定是否手动回复；评分仅用于评估本草稿帮助程度，不评价客服人员，也不触发外发或下单。",
			"评分或审核后如需按新条件调整，可在同一原目标显式重开并重新核实，保留全部历史交付、依据与评分。",
		}
	case presales.StatusAskUser:
		actions := []string{"请在当前原目标回复待补充的顾客条件，提交后将在原目标继续核实并起草，无需新建目标。"}
		if q != nil {
			actions = append(actions, "待答问题："+q.ID)
		}
		return actions
	case presales.StatusNeedsEvidence, presales.StatusNoMatch:
		return []string{"请调整顾客条件或更新授权单店资料后，在同一原目标重开并重新确认。"}
	default:
		return nil
	}
}

func findPresalesBoardDelivery(deliveries []uiprotocol.BoardDelivery, resultID string, allowLatest bool) *uiprotocol.BoardDelivery {
	if resultID != "" {
		for i := len(deliveries) - 1; i >= 0; i-- {
			d := deliveries[i]
			if d.Kind != "presales_draft" {
				continue
			}
			if d.ID == resultID || d.RunID == resultID {
				return &d
			}
		}
	}
	if !allowLatest {
		return nil
	}
	for i := len(deliveries) - 1; i >= 0; i-- {
		d := deliveries[i]
		if d.Kind == "presales_draft" && (d.Status == "ready" || d.Status == "draft") {
			return &d
		}
	}
	return nil
}

func (s *Service) buildPresalesOutcomeDTO(res presalesRunOutcome) uiprotocol.GoalsStartPresalesOut {
	g := res.goal
	replayed := res.outcome.Replayed
	status, statusLabel := presalesStartStatus(res.outcome.Status)
	materials := res.materials
	materials.Gaps = slices.Clone(materials.Gaps)
	p := uiprotocol.GoalsStartPresalesOut{
		Status:         status,
		StatusLabel:    statusLabel,
		Reason:         string(res.outcome.Reason),
		Summary:        res.outcome.Summary,
		ResultID:       res.outcome.ResultID,
		RunID:          res.outcome.RunID,
		Replayed:       replayed,
		ReviewRequired: false,
		Sent:           false,
		SourceRevision: res.outcome.SourceRevision,
		SourceDigest:   res.outcome.SourceDigest,
		Demand:         projectPresalesDemandOut(res.outcome.Demand, materials.Currency),
		DeliveryCheck:  res.deliveryCheck,
		Conflicts:      projectPresalesConflicts(res.outcome.Conflicts),
		FitQueries:     protocolFitQueries(res.outcome.FitQueries),
		Materials:      materials,
		Gaps:           presalesStartGaps(res.outcome, materials),
		NextActions:    presalesStartNextActions(res.outcome, nil),
	}
	if p.Demand == nil {
		p.Demand = s.projectBoardGoalPresalesDemand(g)
	}
	if q := g.PendingQuestion; q != nil {
		p.PendingQuestion = projectBoardQuestion(*q)
		p.NextActions = presalesStartNextActions(res.outcome, p.PendingQuestion)
	}
	boardGoal := s.projectBoardGoal(g, nil)
	p.Delivery = findPresalesBoardDelivery(boardGoal.Deliveries, res.outcome.ResultID, res.outcome.Status == presales.StatusDraft)
	if p.Delivery != nil {
		p.Evidence = slices.Clone(p.Delivery.Evidence)
		p.PendingChecks = slices.Clone(p.Delivery.PendingChecks)
		if p.SourceRevision == "" {
			p.SourceRevision = p.Delivery.SourceRevision
		}
		if p.SourceDigest == "" {
			p.SourceDigest = p.Delivery.SourceDigest
		}
		p.ReviewRequired = status == uiprotocol.GoalsStartPresalesStatusDraft &&
			(p.Delivery.Status == "ready" || p.Delivery.Status == "draft")
		if p.Delivery.Status == "withdrawn" || p.Delivery.Status == "superseded" {
			p.Gaps = append(p.Gaps, "原草稿已被撤回或替代，不能直接复用；请在同一原目标重开并重新确认生成新版草稿。")
		}
	}
	if res.deliveryCheck != nil && !res.deliveryCheck.Valid {
		p.ReviewRequired = false
		if len(res.deliveryCheck.Conflicts) > 0 {
			p.Conflicts = append(p.Conflicts, res.deliveryCheck.Conflicts...)
		}
		if res.deliveryCheck.Reason != "" && p.Reason == "" {
			p.Reason = res.deliveryCheck.Reason
		}
	}
	return p
}

func (s *Service) buildPresalesGoalsStartOut(rec goalStartReceipt, res presalesRunOutcome) uiprotocol.GoalsStartOut {
	wsIdentity := s.workspaceIdentity()
	g := res.goal
	p := s.buildPresalesOutcomeDTO(res)
	return uiprotocol.GoalsStartOut{
		CommandID:        rec.CommandID,
		Replayed:         res.outcome.Replayed,
		Workspace:        &wsIdentity,
		ConfigRevision:   wsIdentity.ConfigRevision,
		TopicID:          g.TopicID,
		TopicCreated:     rec.TopicCreated,
		GoalID:           g.ID,
		GoalRevision:     g.Revision,
		GoalSpecRevision: g.SpecRevision,
		GoalCreated:      rec.GoalCreated,
		SuiteID:          rec.SuiteID,
		SuiteRevision:    rec.SuiteRevision,
		Presales:         &p,
	}
}
