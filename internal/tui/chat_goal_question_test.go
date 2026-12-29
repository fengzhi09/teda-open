package tui

import (
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// goalQuestionFake 是正式目标待答（ui.board.get / ui.board.apply / ui.tasks.get）的离线合成后端，
// 全程走真实 JSON 严格解码，不依赖外部进程、用户配置或真实业务数据。
type goalQuestionFake struct {
	mu           sync.Mutex
	instanceID   string
	goals        map[string]uiprotocol.BoardGoal
	boardGets    []uiprotocol.BoardGetArgs
	boardApplies []uiprotocol.BoardApplyArgs
	taskGets     int
	taskResponds int
	taskDetail   *uiprotocol.TaskDetailOut

	getHandler   func(req uiprotocol.BoardGetArgs, base uiprotocol.Base) any
	applyHandler func(req uiprotocol.BoardApplyArgs, base uiprotocol.Base) any
	taskHandler  func(args map[string]any, base uiprotocol.Base) any

	receivedSecrets []string
	lastBudgetText  string
}

func newGoalQuestionFake(instanceID string, goals ...uiprotocol.BoardGoal) *goalQuestionFake {
	f := &goalQuestionFake{
		instanceID: instanceID,
		goals:      make(map[string]uiprotocol.BoardGoal, len(goals)),
	}
	for _, g := range goals {
		f.goals[g.ID] = g
	}
	return f
}

func (f *goalQuestionFake) setGoal(g uiprotocol.BoardGoal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.goals[g.ID] = g
}

func (f *goalQuestionFake) getGoal(id string) (uiprotocol.BoardGoal, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.goals[id]
	return g, ok
}

func (f *goalQuestionFake) applyCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.boardApplies)
}

func (f *goalQuestionFake) getCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.boardGets)
}

func (f *goalQuestionFake) applyAt(i int) uiprotocol.BoardApplyArgs {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.boardApplies[i]
}

func (f *goalQuestionFake) boardOutLocked(base uiprotocol.Base, goalID string, includeClosed bool, rec *uiprotocol.BoardReceipt) uiprotocol.BoardOut {
	goals := make([]uiprotocol.BoardGoal, 0, len(f.goals))
	for _, g := range f.goals {
		if goalID != "" && g.ID != goalID {
			continue
		}
		if !includeClosed && isGoalClosedOrPausedStatus(g.Status) {
			continue
		}
		goals = append(goals, *cloneBoardGoal(&g))
	}
	return uiprotocol.BoardOut{
		Base:           base,
		WorkspaceLabel: "demo-ws",
		Summary: uiprotocol.BoardSummary{
			TopicCount: 1,
			GoalCount:  len(goals),
		},
		Goals:   goals,
		Receipt: rec,
	}
}

func (f *goalQuestionFake) routes(t *testing.T) map[string]route {
	t.Helper()
	return map[string]route{
		uiprotocol.FuncBoardGet: func(args map[string]any, base uiprotocol.Base) any {
			req := decodeMapStrict[uiprotocol.BoardGetArgs](t, args)
			f.mu.Lock()
			f.boardGets = append(f.boardGets, req)
			handler := f.getHandler
			f.mu.Unlock()
			if handler != nil {
				return handler(req, base)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.boardOutLocked(base, req.GoalID, req.IncludeClosed, nil)
		},
		uiprotocol.FuncBoardApply: func(args map[string]any, base uiprotocol.Base) any {
			req := decodeMapStrict[uiprotocol.BoardApplyArgs](t, args)
			f.mu.Lock()
			f.boardApplies = append(f.boardApplies, req)
			handler := f.applyHandler
			f.mu.Unlock()
			if handler != nil {
				return handler(req, base)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			g, ok := f.goals[req.GoalID]
			if !ok {
				return &uiprotocol.Problem{Code: uiprotocol.CodeNotFound, Message: "goal not found"}
			}
			if req.ExpectedRevision > 0 && req.ExpectedRevision != g.Revision {
				return &uiprotocol.Problem{Code: uiprotocol.CodeRevisionMismatch, Message: "goal revision mismatch"}
			}
			switch req.Action {
			case uiprotocol.BoardActionAnswerQuestion:
				if req.ContinuePresales && (g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID) {
					return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidState, Message: "仅女装售前客服套件目标支持 continue_presales 原地续跑。"}
				}
				if g.PendingQuestion == nil || g.PendingQuestion.ID != req.QuestionID {
					return &uiprotocol.Problem{Code: uiprotocol.CodeConflict, Message: "question already consumed"}
				}
				if req.QuestionRevision > 0 && req.QuestionRevision != g.PendingQuestion.QuestionRevision {
					return &uiprotocol.Problem{Code: uiprotocol.CodeRevisionMismatch, Message: "question revision mismatch"}
				}
				qKind := g.PendingQuestion.Kind
				if qKind == "secret" && !req.Canceled {
					f.receivedSecrets = append(f.receivedSecrets, req.SecretValue)
				}
				if qKind == "text" && !req.Canceled {
					f.lastBudgetText = req.Text
				}
				if qKind == "score" && !req.Canceled {
					g.Scores = append(g.Scores, uiprotocol.BoardScore{
						ID:        "score-1",
						RaterKind: "user",
						Skipped:   req.Skipped,
						Value:     req.ScoreValue,
						Comment:   req.ScoreComment,
					})
				}
				g.PendingQuestion = nil
				g.Revision++
				var presalesOut *uiprotocol.GoalsStartPresalesOut
				if req.ContinuePresales && !req.Canceled && qKind != "score" && qKind != "secret" &&
					g.Suite != nil && g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID {
					dlv := samplePresalesDelivery()
					g.Deliveries = append(g.Deliveries, dlv)
					g.Revision++
					scoreQ := samplePresalesScoreQuestion(g.ID, g.Revision, dlv.ID, dlv.Version)
					g.PendingQuestion = scoreQ
					presalesOut = &uiprotocol.GoalsStartPresalesOut{
						Status:          uiprotocol.GoalsStartPresalesStatusDraft,
						StatusLabel:     "待人工审核草稿",
						Summary:         "已根据预算生成待人工复核草稿（未外发）",
						ReviewRequired:  true,
						Delivery:        cloneBoardDeliveryPtr(&dlv),
						PendingQuestion: scoreQ,
					}
				}
				f.goals[g.ID] = g
				out := f.boardOutLocked(base, "", true, &uiprotocol.BoardReceipt{
					CommandID: req.CommandID,
					Operation: uiprotocol.BoardActionAnswerQuestion,
					TargetID:  g.ID,
					ResultID:  req.QuestionID,
					Revision:  g.Revision,
					Summary:   "answered question",
				})
				out.Presales = presalesOut
				return out
			case uiprotocol.BoardActionCancelQuestion:
				if g.PendingQuestion == nil || g.PendingQuestion.ID != req.QuestionID {
					return &uiprotocol.Problem{Code: uiprotocol.CodeConflict, Message: "question already closed"}
				}
				g.PendingQuestion = nil
				g.Revision++
				f.goals[g.ID] = g
				return f.boardOutLocked(base, "", true, &uiprotocol.BoardReceipt{
					CommandID: req.CommandID,
					Operation: uiprotocol.BoardActionCancelQuestion,
					TargetID:  g.ID,
					ResultID:  req.QuestionID,
					Revision:  g.Revision,
					Summary:   "canceled question",
				})
			case uiprotocol.BoardActionStartWork:
				if g.PendingQuestion != nil {
					return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidState, Message: "pending question remains"}
				}
				dlv := samplePresalesDelivery()
				g.Deliveries = append(g.Deliveries, dlv)
				g.Revision++
				g.PendingQuestion = samplePresalesScoreQuestion(g.ID, g.Revision, dlv.ID, dlv.Version)
				f.goals[g.ID] = g
				return f.boardOutLocked(base, "", true, &uiprotocol.BoardReceipt{
					CommandID: req.CommandID,
					Operation: uiprotocol.BoardActionStartWork,
					TargetID:  g.ID,
					ResultID:  dlv.ID,
					Revision:  g.Revision,
					Summary:   "recorded delivery",
				})
			default:
				return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidArgument, Message: "unsupported action"}
			}
		},
		uiprotocol.FuncTasksGet: func(args map[string]any, base uiprotocol.Base) any {
			f.mu.Lock()
			f.taskGets++
			handler := f.taskHandler
			detail := cloneTaskDetail(f.taskDetail)
			f.mu.Unlock()
			if handler != nil {
				return handler(args, base)
			}
			if detail == nil {
				return &uiprotocol.Problem{Code: uiprotocol.CodeNotFound, Message: "task not found"}
			}
			detail.Base = base
			return *detail
		},
		uiprotocol.FuncTasksRespond: func(args map[string]any, base uiprotocol.Base) any {
			f.mu.Lock()
			f.taskResponds++
			f.mu.Unlock()
			return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidState, Message: "unexpected tasks.respond"}
		},
	}
}

func runAllGoalQuestionCmds(m *model, cmd tea.Cmd, maxSteps int) *model {
	m, _ = drainGoalQuestionReturnPoll(m, cmd, maxSteps)
	return m
}

// drainGoalQuestionReturnPoll 排空命令链但不消费挂起的自动轮询 tick，并把末尾自动轮询 Cmd 返回给测试按需步进。
func drainGoalQuestionReturnPoll(m *model, cmd tea.Cmd, maxSteps int) (*model, tea.Cmd) {
	if maxSteps <= 0 {
		maxSteps = 20
	}
	var pollCmd tea.Cmd
	queue := []tea.Cmd{cmd}
	for steps := 0; len(queue) > 0 && steps < maxSteps; steps++ {
		cur := queue[0]
		queue = queue[1:]
		if cur == nil {
			continue
		}
		switch msg := cur().(type) {
		case nil:
		case tea.BatchMsg:
			for i := len(msg) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{msg[i]}, queue...)
			}
		case chatGoalBoardSyncMsg:
			if msg.tick {
				captured := msg
				pollCmd = func() tea.Msg { return captured }
				continue
			}
			next, more := m.Update(msg)
			m = next.(*model)
			if more != nil {
				queue = append(queue, more)
			}
		default:
			next, more := m.Update(msg)
			m = next.(*model)
			if more != nil {
				queue = append(queue, more)
			}
		}
	}
	return m, pollCmd
}

// runOneGoalBoardPollStep 驱动一次挂起的自动只读看板轮询（tick -> ui.board.get -> 同步状态 -> 返回下一轮 tick）。
func runOneGoalBoardPollStep(t *testing.T, m *model, pollCmd tea.Cmd) (*model, tea.Cmd) {
	t.Helper()
	if pollCmd == nil {
		t.Fatal("预期存在已挂起的自动看板轮询命令，实际为 nil")
	}
	msg := pollCmd()
	tickMsg, ok := msg.(chatGoalBoardSyncMsg)
	if !ok || !tickMsg.tick {
		t.Fatalf("预期挂起命令产生 chatGoalBoardSyncMsg{tick:true}，实际：%#v", msg)
	}
	next, syncCmd := m.Update(tickMsg)
	return drainGoalQuestionReturnPoll(next.(*model), syncCmd, 20)
}

func pressGoalQKey(m *model, msg tea.KeyPressMsg) *model {
	next, cmd := m.Update(msg)
	m = next.(*model)
	return runAllGoalQuestionCmds(m, cmd, 20)
}

func samplePresalesDelivery() uiprotocol.BoardDelivery {
	return uiprotocol.BoardDelivery{
		ID:            "dlv-cs-1",
		Version:       1,
		Kind:          "presales_draft",
		Status:        "pending_review",
		StatusLabel:   "待人工审核",
		Summary:       "已为您挑选两款300元内通勤纯色裙（演示草稿，未外发）",
		Draft:         "您好！根据您300元内预算，推荐本店藏青色纯色直筒裙（269元）与米白色A字通勤裙（289元）。",
		EvidenceCount: 1,
		Evidence: []uiprotocol.BoardEvidenceItem{
			{Source: "合成商品库", RefID: "SKU-201", Revision: "r1", Snippet: "藏青色纯色直筒裙 ¥269 库存充足", Verified: true},
		},
		PendingChecks: []string{"请人工核对尺码库存后再向顾客发送"},
		SourceNote:    "仅使用本机合成演示资料，未外发",
	}
}

func samplePresalesScoreQuestion(goalID string, goalRev uint64, dlvID string, dlvVer int) *uiprotocol.BoardQuestion {
	return &uiprotocol.BoardQuestion{
		ID:               "q-score-1",
		GoalID:           goalID,
		GoalRevision:     goalRev,
		QuestionRevision: 1,
		Kind:             "score",
		KindLabel:        "评分",
		Prompt:           "请为本次客服推荐草稿质量打分（1–5分，可跳过）",
		Purpose:          "评估草稿准确性与话术风格，跳过不计为 0 分",
		Status:           "pending",
		Score: &uiprotocol.BoardScoreSpec{
			Min:             0,
			Max:             5,
			Step:            1,
			AllowSkip:       true,
			Labels:          map[string]string{"0": "需重写", "3": "基本可用", "5": "可直接发送"},
			DeliveryID:      dlvID,
			DeliveryVersion: dlvVer,
		},
	}
}

func newGoalQuestionChatSetup(t *testing.T, gf *goalQuestionFake, cf *chatQuestionFake, host GoalHost) (*model, *fakeBackend, caller, uiprotocol.CapabilitiesOut) {
	t.Helper()
	origBoardInterval := goalBoardPollInterval
	goalBoardPollInterval = time.Millisecond
	t.Cleanup(func() { goalBoardPollInterval = origBoardInterval })
	if cf == nil {
		cf = &chatQuestionFake{stage: "idle"}
	}
	chatClient, chatFB := newNamedBackend(t, "inst-chat-1", map[string]route{
		uiprotocol.FuncChatSend: func(args map[string]any, base uiprotocol.Base) any {
			req := decodeMapStrict[uiprotocol.ChatSendArgs](t, args)
			cf.sends = append(cf.sends, req)
			if cf.sendHandler != nil {
				return cf.sendHandler(req, base)
			}
			ref := firstNonEmpty(req.ConversationRef, "conv-goal-q-1")
			if req.DraftAnswer != nil {
				cf.question = nil
				cf.entries = append(cf.entries, uiprotocol.ChatEntry{Seq: len(cf.entries) + 1, Kind: "assistant", Text: "草稿澄清已处理。"})
			} else {
				cf.entries = append(cf.entries, uiprotocol.ChatEntry{Seq: len(cf.entries) + 1, Kind: "user", Text: req.Text})
				cf.entries = append(cf.entries, uiprotocol.ChatEntry{Seq: len(cf.entries) + 1, Kind: "assistant", Text: "已收到消息：" + req.Text})
			}
			out := uiprotocol.ChatOut{
				Base:            base,
				ConversationRef: ref,
				AgentRef:        firstNonEmpty(req.AgentRef, "mcode"),
				Stage:           "idle",
				LastCommandID:   req.CommandID,
				Entries:         append([]uiprotocol.ChatEntry(nil), cf.entries...),
			}
			if req.SupportsDraftQuestion && cf.question != nil {
				out.DraftQuestion = cf.question
			}
			return out
		},
		uiprotocol.FuncChatGet: func(args map[string]any, base uiprotocol.Base) any {
			req := decodeMapStrict[uiprotocol.ChatGetArgs](t, args)
			cf.gets = append(cf.gets, req)
			if cf.getHandler != nil {
				return cf.getHandler(req, base)
			}
			out := uiprotocol.ChatOut{
				Base:            base,
				ConversationRef: firstNonEmpty(req.ConversationRef, "conv-goal-q-1"),
				AgentRef:        "mcode",
				Stage:           "idle",
				LastCommandID:   "cmd-get",
				Entries:         append([]uiprotocol.ChatEntry(nil), cf.entries...),
			}
			if req.SupportsDraftQuestion && cf.question != nil {
				out.DraftQuestion = cf.question
			}
			return out
		},
		uiprotocol.FuncChatClose: func(args map[string]any, base uiprotocol.Base) any {
			cf.closes++
			return uiprotocol.ChatCloseOut{Base: base, ConversationRef: asString(args["conversation_ref"]), Status: "closed"}
		},
		uiprotocol.FuncBudgetGet: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.BudgetOut{Base: base}
		},
	})
	goalClient, _ := newNamedBackend(t, gf.instanceID, gf.routes(t))
	goalCaps := uiprotocol.CapabilitiesOut{
		Base:  uiprotocol.Base{InstanceID: gf.instanceID},
		Board: uiprotocol.BoardCapabilities{Available: true},
	}
	caps := chatCaps()
	caps.InstanceID = "inst-chat-1"
	m := newChatModelWithGoals(chatClient, caps, host)
	m.width, m.height = 120, 30
	// 建立活跃对话上下文
	m.chat.input.SetValue("开始协作")
	m = pressGoalQKey(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	return m, chatFB, goalClient, goalCaps
}

// TestChatGoalQuestionCodingGoalResumeTaskPollAndApprovalMutualExclusion 验证默认对话正式编码目标：
// 答题绝不代替批准、Ctrl+P 与待答互斥、普通消息与粘贴不自动回答、可靠答完续接原任务轮询。
func TestChatGoalQuestionCodingGoalResumeTaskPollAndApprovalMutualExclusion(t *testing.T) {
	codingGoal := uiprotocol.BoardGoal{
		ID: "goal-code-1", Revision: 2, Status: "active", StatusLabel: "进行中",
		Suite: &uiprotocol.BoardSuiteBinding{SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision},
		PendingQuestion: &uiprotocol.BoardQuestion{
			ID: "q-code-1", GoalID: "goal-code-1", GoalRevision: 2, QuestionRevision: 1,
			Kind: "single", KindLabel: "单选", Prompt: "优先修复哪条测试路径？", Status: "pending",
			Options: []uiprotocol.BoardOption{
				{ID: "unit", Label: "单元测试"},
				{ID: "e2e", Label: "端到端测试"},
			},
		},
	}
	gf := newGoalQuestionFake("inst-exec-1", codingGoal)
	gf.taskDetail = &uiprotocol.TaskDetailOut{
		TaskID:   "task-code-1",
		Revision: 3,
		Stage:    "waiting_approval",
		Goal:     "修复编码测试路径",
		Pending: []uiprotocol.TaskPermissionOut{{
			Run:           "run-1",
			GrantEpoch:    1,
			PermissionRef: "codingsop-approve-1",
			Purpose:       "approve coding plan",
			Argv:          []string{"codingsop.approve", "digest-1", "main.go"},
			Options:       []string{uiprotocol.TaskPermissionAllowOnce, uiprotocol.TaskPermissionReject},
		}},
	}
	cf := &chatQuestionFake{stage: "idle"}
	m, _, goalClient, goalCaps := newGoalQuestionChatSetup(t, gf, cf, nil)

	// 绑定编码目标与任务（含待审批项与待答问题）
	startOut := uiprotocol.GoalsStartOut{
		CommandID:     "cmd-code-start",
		TopicID:       "topic-code-1",
		GoalID:        "goal-code-1",
		GoalRevision:  2,
		SuiteID:       uiprotocol.SuiteCodingID,
		SuiteRevision: uiprotocol.SuiteCodingRevision,
		TaskID:        "task-code-1",
		Task:          cloneTaskDetail(gf.taskDetail),
	}
	m = runAllGoalQuestionCmds(m, m.BindChatGoalQuestionFromStartReceipt(ChatGoalQuestionBinding{
		Client: goalClient, Caps: goalCaps, Result: startOut, Goal: &codingGoal,
	}), 10)
	m.syncGoalApprovalFromTask(m.chat.goal.run, *gf.taskDetail)

	if !m.chatQuestionFocused() {
		t.Fatal("应聚焦编码目标待答问题")
	}

	// 1. 选项列表焦点下粘贴文本绝不自动选择或提交
	next, pasteCmd := m.Update(tea.PasteMsg{Content: "单元测试\n"})
	m = runAllGoalQuestionCmds(next.(*model), pasteCmd, 5)
	if gf.applyCount() != 0 {
		t.Fatal("选项列表粘贴绝不能自动回答")
	}

	// 2. Ctrl+P 打开审批弹窗与待答互斥：暂收起待答并打开审批弹窗，Esc 关闭审批弹窗后再 F7 回到待答
	m = pressGoalQKey(m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	if m.chat.goal.permModal == nil || m.chatQuestionViewActive() {
		t.Fatalf("Ctrl+P 应互斥打开审批弹窗并暂收起待答：permModal=%v qView=%v", m.chat.goal.permModal != nil, m.chatQuestionViewActive())
	}
	// 审批弹窗打开期间，尝试按 F7 不可抢走审批焦点
	m = pressGoalQKey(m, tea.KeyPressMsg{Code: tea.KeyF7})
	if m.chat.goal.permModal == nil || m.chatQuestionViewActive() {
		t.Fatal("审批弹窗打开期间待答视图不得抢占焦点")
	}
	m = pressGoalQKey(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.chat.goal.permModal != nil {
		t.Fatal("Esc 应关闭审批弹窗")
	}

	// 3. 暂收起状态下，普通输入“同意本次计划”或“全部授权”或粘贴均不能自动回答，也不能绕过审批
	next, pCmd := m.Update(tea.PasteMsg{Content: "单元测试"})
	m = runAllGoalQuestionCmds(next.(*model), pCmd, 5)
	m = pressGoalQKey(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m.chat.input.SetValue("同意本次计划")
	m = pressGoalQKey(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if gf.applyCount() != 0 || gf.taskResponds != 0 {
		t.Fatalf("待答期间普通消息与粘贴绝不能自动回答或审批：apply=%d respond=%d", gf.applyCount(), gf.taskResponds)
	}

	// 4. 回到待答提交答案：可靠答完不调用 tasks.respond，并自动续接原任务 ui.tasks.get 轮询
	m = pressGoalQKey(m, tea.KeyPressMsg{Code: tea.KeyF7})
	// 模拟提交在途按 Ctrl+P 被互斥拦截
	next, submitCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(*model)
	if !m.chat.question.submitting {
		t.Fatal("Enter 后应处于提交中锁定状态")
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	m = next.(*model)
	if m.chat.goal.permModal != nil {
		t.Fatal("待答提交中不得并发打开审批弹窗")
	}

	// 完成答复回执：触发原任务 ui.tasks.get 轮询（绝不调用 tasks.respond）
	oldInterval := goalTaskPollInterval
	goalTaskPollInterval = time.Millisecond
	defer func() { goalTaskPollInterval = oldInterval }()
	m = runAllGoalQuestionCmds(m, submitCmd, 5)
	if gf.applyCount() != 1 || gf.taskResponds != 0 {
		t.Fatalf("答完目标问题绝不能代替批准：apply=%d respond=%d", gf.applyCount(), gf.taskResponds)
	}
	if gf.taskGets == 0 {
		t.Fatal("编码目标答完后应续接原任务 ui.tasks.get 轮询")
	}
	// 原任务仍有待审批，队列仍不得自动派发
	if len(m.chat.queue.items) != 2 {
		t.Fatalf("存在待审批时队列不应自动派发：queue=%d", len(m.chat.queue.items))
	}
}
