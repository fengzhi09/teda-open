package backend

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"teda/internal/conversation"
	"teda/internal/goalbook"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

const (
	l4OverviewDefaultWindowHours = 4
	l4OverviewTaskScanLimit      = 40
)

func l4OverviewRoute(ctx context.Context, s *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
	args, err := uiprotocol.DecodeL4OverviewArgs(raw)
	if err != nil {
		return nil, problem(uiprotocol.CodeInvalidArgument, "L4 总控请求参数不合法："+err.Error(), false)
	}
	out, prob := s.l4Overview(ctx, args)
	if prob != nil {
		return nil, prob
	}
	return withBase(out, base, s.instanceID), nil
}

// l4Overview 汇总当前工作空间各项目 L3 上报的目标状态、活跃 Bot 摘要与窗口用量。
// 严格遵循分层边界：不越级读取 L2 容器命令正文或只读 Diff。
func (s *Service) l4Overview(ctx context.Context, args uiprotocol.L4OverviewArgs) (uiprotocol.L4OverviewOut, *uiprotocol.Problem) {
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.L4OverviewOut{}, prob
	}
	wsIdentity := s.workspaceIdentity()
	if expWS := strings.TrimSpace(args.ExpectedWorkspaceID); expWS != "" && wsIdentity.WorkspaceID != "" && expWS != wsIdentity.WorkspaceID {
		return uiprotocol.L4OverviewOut{}, problem(uiprotocol.CodeAccessDenied, "请求的 workspace_id 与当前后台工作空间不匹配。", false)
	}
	windowHours := args.WindowHours
	if windowHours <= 0 {
		windowHours = l4OverviewDefaultWindowHours
	}
	now := time.Now().UTC()
	windowStart := now.Add(-time.Duration(windowHours) * time.Hour)

	lanes := map[string][]uiprotocol.L4LaneGoalCard{
		uiprotocol.L4LanePendingDecision: {},
		uiprotocol.L4LaneRunning:         {},
		uiprotocol.L4LanePlayableReview:  {},
		uiprotocol.L4LaneBacklog:         {},
	}

	projID := wsIdentity.WorkspaceID
	if projID == "" {
		projID = "workspace"
	}
	projLabel := strings.TrimSpace(wsIdentity.Label)
	if projLabel == "" {
		projLabel = "当前工程"
	}

	// 1. 汇总 L3 目标簿（Board）目标到 4 列泳道。
	linkedTaskIDs := map[string]bool{}
	if !wsIdentity.ReadOnly {
		boardOut, prob := s.boardGet(ctx, uiprotocol.BoardGetArgs{IncludeClosed: false})
		if prob == nil {
			for _, g := range boardOut.Goals {
				if isClosedGoalStatus(goalbook.GoalStatus(g.Status)) {
					continue
				}
				if g.CurrentTask != nil && g.CurrentTask.TaskID != "" {
					linkedTaskIDs[g.CurrentTask.TaskID] = true
				}
				card := projectL4GoalCard(projID, projLabel, g)
				lanes[card.Lane] = append(lanes[card.Lane], card)
			}
		}
	}

	// 2. 汇总尚未绑定到 BoardGoal 的独立 L2 任务摘要，以及窗口内用量与活跃 Bot 摘要。
	activeBots := s.collectL4AdviserBots(ctx, projID)
	var totalTokens int64
	var toolCalls int

	if s.tasks != nil && s.tasks.cfg.Runtime != nil {
		if summaries, err := s.tasks.cfg.Runtime.List(ctx, l4OverviewTaskScanLimit); err == nil {
			seenBot := map[string]bool{}
			for _, b := range activeBots {
				seenBot[b.AgentRef] = true
			}
			for _, summary := range summaries {
				if ctx.Err() != nil {
					break
				}
				tv, gerr := s.tasks.cfg.Runtime.Get(ctx, summary.ID)
				if gerr != nil {
					continue
				}
				if tv.UpdatedAt.After(windowStart) || tv.CreatedAt.After(windowStart) {
					if tv.Usage != nil {
						for _, att := range tv.Usage.Attempts {
							if att.Usage.Input.Known && att.Usage.Input.Count > 0 {
								totalTokens += att.Usage.Input.Count
							}
							if att.Usage.Output.Known && att.Usage.Output.Count > 0 {
								totalTokens += att.Usage.Output.Count
							}
						}
						toolCalls += tv.Usage.Phases
						if tv.Usage.Runs > 0 && tv.Usage.Phases == 0 {
							toolCalls += tv.Usage.Runs
						}
					}
				}
				// 未归属到 BoardGoal 的独立任务补投影为泳道摘要卡，保证真实运行态可见。
				if !linkedTaskIDs[tv.ID] {
					card := projectL4StandaloneTaskCard(projID, projLabel, tv)
					lanes[card.Lane] = append(lanes[card.Lane], card)
				}
				botSummary := projectL4TaskBot(projID, tv)
				if botSummary.AgentRef != "" && !seenBot[botSummary.AgentRef] {
					seenBot[botSummary.AgentRef] = true
					activeBots = append(activeBots, botSummary)
				}
			}
		}
	}

	// 泳道内按更新时间倒序排列，最新进展排最前。
	for laneKey := range lanes {
		cards := lanes[laneKey]
		slices.SortStableFunc(cards, func(a, b uiprotocol.L4LaneGoalCard) int {
			return strings.Compare(b.UpdatedAt, a.UpdatedAt)
		})
		lanes[laneKey] = cards
	}

	orderedLanes := []uiprotocol.L4SwimlaneOut{
		{Lane: uiprotocol.L4LanePendingDecision, Title: "待你拍板", Cards: lanes[uiprotocol.L4LanePendingDecision]},
		{Lane: uiprotocol.L4LaneRunning, Title: "Bot 运行中", Cards: lanes[uiprotocol.L4LaneRunning]},
		{Lane: uiprotocol.L4LanePlayableReview, Title: "可试玩终审", Cards: lanes[uiprotocol.L4LanePlayableReview]},
		{Lane: uiprotocol.L4LaneBacklog, Title: "规划挂起", Cards: lanes[uiprotocol.L4LaneBacklog]},
	}

	feedbackMetrics := s.collectL4FeedbackMetrics(ctx, wsIdentity)
	return uiprotocol.L4OverviewOut{
		ObservedAt: stamp(now),
		Lanes:      orderedLanes,
		ActiveBots: activeBots,
		UsageSummary: uiprotocol.L4UsageSummaryOut{
			WindowHours: windowHours,
			WindowLabel: fmt.Sprintf("近 %d 小时", windowHours),
			TotalTokens: totalTokens,
			ToolCalls:   toolCalls,
		},
		FeedbackMetrics: feedbackMetrics,
	}, nil
}

func (s *Service) collectL4AdviserBots(ctx context.Context, projID string) []uiprotocol.L4BotSummaryOut {
	bots := make([]uiprotocol.L4BotSummaryOut, 0, 4)
	if s.chat != nil {
		for _, obs := range s.chat.AdviserInstances(managerChatScope(ctx)) {
			name := "常驻顾问"
			if obs.AgentRef == conversation.AgentRefL3Model {
				name = "常驻顾问 · L3 模型"
			}
			statusLabel := "状态未知"
			switch obs.Stage {
			case conversation.StageIdle:
				statusLabel = "空闲"
			case conversation.StageStarting:
				statusLabel = "正在启动"
			case conversation.StageResponding:
				statusLabel = "正在回复"
			case conversation.StageFailed:
				statusLabel = "回复失败"
			case conversation.StageCancelled:
				statusLabel = "已取消"
			}
			bots = append(bots, uiprotocol.L4BotSummaryOut{
				AgentRef:    obs.AgentRef,
				Role:        "adviser",
				Name:        name,
				Layer:       "L3",
				State:       obs.Stage,
				StatusLabel: statusLabel,
				ProjectID:   projID,
			})
		}
	}
	return bots
}

func projectL4GoalCard(projID, projLabel string, g uiprotocol.BoardGoal) uiprotocol.L4LaneGoalCard {
	lane := classifyGoalLane(g)
	stageLabel := strings.TrimSpace(g.StatusLabel)
	if stageLabel == "" {
		stageLabel = g.Status
	}
	progress := estimateGoalProgress(g, lane)
	accAll := len(g.Acceptance)
	if len(g.RequiredChecks) > accAll {
		accAll = len(g.RequiredChecks)
	}
	accDone := 0
	if lane == uiprotocol.L4LanePlayableReview && accAll > 0 {
		accDone = accAll
	}
	pendingBadge := ""
	switch {
	case g.CurrentTask != nil && g.CurrentTask.PendingApproval != nil:
		pendingBadge = "待审批"
	case g.PendingQuestion != nil:
		pendingBadge = "待补答"
	case g.PlanQuestion != nil:
		pendingBadge = "待定方案"
	case lane == uiprotocol.L4LanePlayableReview:
		pendingBadge = "待终审"
	}
	leadRef, leadName := conversation.AgentRefL3Model, "常驻顾问"
	activeTaskID, activeRunID := "", ""
	if g.CurrentTask != nil {
		activeTaskID = g.CurrentTask.TaskID
		activeRunID = g.CurrentTask.RunID
		if strings.TrimSpace(g.CurrentTask.Agent) != "" {
			leadRef = strings.TrimSpace(g.CurrentTask.Agent)
			leadName = "开发 · " + leadRef
		}
		if g.CurrentTask.StatusLabel != "" {
			stageLabel = g.CurrentTask.StatusLabel
		}
	}
	return uiprotocol.L4LaneGoalCard{
		ProjectID:      projID,
		ProjectLabel:   projLabel,
		ProjectIcon:    projectIconFor(projLabel),
		GoalID:         g.ID,
		GoalTitle:      g.Title,
		GoalRevision:   g.Revision,
		Lane:           lane,
		StageLabel:     stageLabel,
		ProgressPct:    progress,
		AcceptanceDone: accDone,
		AcceptanceAll:  accAll,
		PendingBadge:   pendingBadge,
		LeadBotRef:     leadRef,
		LeadBotName:    leadName,
		ActiveTaskID:   activeTaskID,
		ActiveRunID:    activeRunID,
		UpdatedAt:      stamp(g.UpdatedAt),
	}
}

func classifyGoalLane(g uiprotocol.BoardGoal) string {
	if g.PendingQuestion != nil || g.PlanQuestion != nil ||
		(g.CurrentTask != nil && g.CurrentTask.PendingApproval != nil) {
		return uiprotocol.L4LanePendingDecision
	}
	if g.CurrentTask != nil {
		switch strings.ToLower(strings.TrimSpace(g.CurrentTask.Stage)) {
		case string(taskruntime.StageStarting), string(taskruntime.StageRunning),
			string(taskruntime.StageVerifying), string(taskruntime.StageReconciling),
			string(taskruntime.StagePauseRequested), string(taskruntime.StageCancelRequested):
			return uiprotocol.L4LaneRunning
		case string(taskruntime.StagePendingReview), string(taskruntime.StageSucceeded):
			return uiprotocol.L4LanePlayableReview
		}
	}
	for _, d := range g.Deliveries {
		st := strings.ToLower(strings.TrimSpace(d.Status))
		if st == "pending" || st == "ready" || st == "awaiting_review" || st == "pending_review" {
			return uiprotocol.L4LanePlayableReview
		}
	}
	switch strings.ToLower(strings.TrimSpace(g.Status)) {
	case "needs_user", "awaiting_decision", "awaiting_approval", "blocked", "needs_clarification":
		return uiprotocol.L4LanePendingDecision
	case "in_progress", "running", "executing":
		return uiprotocol.L4LaneRunning
	case "ready_for_review", "pending_review", "delivered", "verified":
		return uiprotocol.L4LanePlayableReview
	default:
		return uiprotocol.L4LaneBacklog
	}
}

func estimateGoalProgress(g uiprotocol.BoardGoal, lane string) int {
	switch lane {
	case uiprotocol.L4LanePlayableReview:
		return 95
	case uiprotocol.L4LaneRunning:
		if g.CurrentTask != nil && strings.EqualFold(g.CurrentTask.Stage, string(taskruntime.StageVerifying)) {
			return 85
		}
		return 55
	case uiprotocol.L4LanePendingDecision:
		if g.CurrentTask != nil {
			return 40
		}
		return 25
	default:
		if len(g.Deliveries) > 0 {
			return 70
		}
		return 15
	}
}

func projectL4StandaloneTaskCard(projID, projLabel string, tv taskruntime.TaskView) uiprotocol.L4LaneGoalCard {
	lane := uiprotocol.L4LaneBacklog
	stageLabel := string(tv.Stage)
	progress := 20
	pendingBadge := ""
	hasOpenPending := false
	for _, p := range tv.Pending {
		if p.Decision == nil && p.Reason == "" {
			hasOpenPending = true
			break
		}
	}
	switch {
	case hasOpenPending:
		lane = uiprotocol.L4LanePendingDecision
		stageLabel = "待审批"
		pendingBadge = "待审批"
		progress = 45
	case tv.Stage == taskruntime.StageStarting || tv.Stage == taskruntime.StageRunning ||
		tv.Stage == taskruntime.StageVerifying || tv.Stage == taskruntime.StageReconciling:
		lane = uiprotocol.L4LaneRunning
		stageLabel = "L2 执行中"
		progress = 60
		if tv.Stage == taskruntime.StageVerifying {
			stageLabel = "独立验收中"
			progress = 85
		}
	case tv.Stage == taskruntime.StageSucceeded || tv.Stage == taskruntime.StagePendingReview:
		lane = uiprotocol.L4LanePlayableReview
		stageLabel = "验收通过 · 待终审"
		pendingBadge = "待终审"
		progress = 100
	case tv.Stage == taskruntime.StageFailed:
		lane = uiprotocol.L4LanePendingDecision
		stageLabel = "执行失败 · 待处置"
		pendingBadge = "需处理"
		progress = 30
	}
	runID := ""
	if tv.ActiveRun != nil {
		runID = string(tv.ActiveRun.Run)
	} else if tv.LastRun != nil {
		runID = string(tv.LastRun.Run)
	}
	leadRef := strings.TrimSpace(tv.ProfileRef)
	if leadRef == "" {
		leadRef = "l2"
	}
	title := strings.TrimSpace(tv.Goal)
	if title == "" {
		title = "任务 " + tv.ID
	}
	if len([]rune(title)) > 48 {
		title = string([]rune(title)[:48]) + "…"
	}
	return uiprotocol.L4LaneGoalCard{
		ProjectID:    projID,
		ProjectLabel: projLabel,
		ProjectIcon:  projectIconFor(projLabel),
		GoalID:       "",
		GoalTitle:    title,
		GoalRevision: tv.Revision,
		Lane:         lane,
		StageLabel:   stageLabel,
		ProgressPct:  progress,
		PendingBadge: pendingBadge,
		LeadBotRef:   leadRef,
		LeadBotName:  "开发 · " + leadRef,
		ActiveTaskID: tv.ID,
		ActiveRunID:  runID,
		UpdatedAt:    stamp(tv.UpdatedAt),
	}
}

func projectL4TaskBot(projID string, tv taskruntime.TaskView) uiprotocol.L4BotSummaryOut {
	ref := strings.TrimSpace(tv.ProfileRef)
	if ref == "" {
		return uiprotocol.L4BotSummaryOut{}
	}
	runID := ""
	if tv.ActiveRun != nil {
		runID = string(tv.ActiveRun.Run)
	} else if tv.LastRun != nil {
		runID = string(tv.LastRun.Run)
	}
	statusLabel := "状态未知"
	switch tv.Stage {
	case taskruntime.StageStarting, taskruntime.StageRunning:
		statusLabel = "隔离执行中"
	case taskruntime.StageCancelRequested:
		statusLabel = "正在取消"
	case taskruntime.StagePauseRequested:
		statusLabel = "正在暂停"
	case taskruntime.StagePaused:
		statusLabel = "已暂停"
	case taskruntime.StageFreezing:
		statusLabel = "正在冻结候选版本"
	case taskruntime.StageReconciling:
		statusLabel = "正在核对运行状态"
	case taskruntime.StageVerifying:
		statusLabel = "独立验收中"
	case taskruntime.StageSucceeded:
		statusLabel = "最近任务已通过"
	case taskruntime.StagePendingReview:
		statusLabel = "等待人工终审"
	case taskruntime.StageFailed:
		statusLabel = "最近任务失败"
	case taskruntime.StageVerificationFail:
		statusLabel = "验收未通过"
	case taskruntime.StageCanceled:
		statusLabel = "已取消"
	}
	return uiprotocol.L4BotSummaryOut{
		AgentRef:      ref,
		Role:          "coding",
		Name:          "开发 Bot · " + ref,
		Layer:         "L2",
		State:         string(tv.Stage),
		StatusLabel:   statusLabel,
		ProjectID:     projID,
		GoalID:        tv.GoalID,
		TaskID:        tv.ID,
		RunID:         runID,
		Isolated:      true,
		ProgressLabel: statusLabel,
	}
}

func projectIconFor(label string) string {
	low := strings.ToLower(strings.TrimSpace(label))
	switch {
	case strings.Contains(low, "shoot") || strings.Contains(low, "射击") || strings.Contains(low, "game"):
		return "🚀"
	case strings.Contains(low, "race") || strings.Contains(low, "飞车") || strings.Contains(low, "car"):
		return "🏎"
	case strings.Contains(low, "dress") || strings.Contains(low, "女装") || strings.Contains(low, "shop"):
		return "👗"
	default:
		return "📦"
	}
}
