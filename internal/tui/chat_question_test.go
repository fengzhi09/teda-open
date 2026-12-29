package tui

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// chatQuestionFake 是草稿期结构化待答的离线合成后台，只走真实 JSON 严格往返，不依赖外部进程或用户数据。
type chatQuestionFake struct {
	sends       []uiprotocol.ChatSendArgs
	gets        []uiprotocol.ChatGetArgs
	closes      int
	stage       string
	entries     []uiprotocol.ChatEntry
	question    *uiprotocol.BoardQuestion
	workOfferID string
	sendHandler func(req uiprotocol.ChatSendArgs, base uiprotocol.Base) any
	getHandler  func(req uiprotocol.ChatGetArgs, base uiprotocol.Base) any
}

func decodeMapStrict[T any](t *testing.T, args map[string]any) T {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	var out T
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		t.Fatalf("strict decode %T failed: %v\nraw=%s", out, err, raw)
	}
	return out
}

func newChatQuestionTestModel(t *testing.T, f *chatQuestionFake) (*model, *fakeBackend) {
	t.Helper()
	if f.stage == "" {
		f.stage = "idle"
	}
	routes := map[string]route{
		uiprotocol.FuncChatSend: func(args map[string]any, base uiprotocol.Base) any {
			req := decodeMapStrict[uiprotocol.ChatSendArgs](t, args)
			f.sends = append(f.sends, req)
			if f.sendHandler != nil {
				return f.sendHandler(req, base)
			}
			ref := firstNonEmpty(req.ConversationRef, "conv-q-1")
			if req.DraftAnswer != nil {
				if req.DraftAnswer.Cancel {
					f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "status", Text: "已取消澄清问题"})
				} else {
					f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "assistant", Text: "已收到澄清答复，继续原步骤。"})
				}
				f.question = nil
				return uiprotocol.ChatOut{
					Base:            base,
					ConversationRef: ref,
					AgentRef:        firstNonEmpty(req.AgentRef, "mcode"),
					Stage:           "idle",
					LastCommandID:   req.CommandID,
					Entries:         append([]uiprotocol.ChatEntry(nil), f.entries...),
				}
			}
			f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "user", Text: req.Text})
			out := uiprotocol.ChatOut{
				Base:            base,
				ConversationRef: ref,
				AgentRef:        firstNonEmpty(req.AgentRef, "mcode"),
				Stage:           f.stage,
				LastCommandID:   req.CommandID,
				WorkOfferID:     f.workOfferID,
				Entries:         append([]uiprotocol.ChatEntry(nil), f.entries...),
			}
			if f.stage == "idle" && req.SupportsDraftQuestion && f.question != nil {
				out.DraftQuestion = f.question
			}
			return out
		},
		uiprotocol.FuncChatGet: func(args map[string]any, base uiprotocol.Base) any {
			req := decodeMapStrict[uiprotocol.ChatGetArgs](t, args)
			f.gets = append(f.gets, req)
			if f.getHandler != nil {
				return f.getHandler(req, base)
			}
			out := uiprotocol.ChatOut{
				Base:            base,
				ConversationRef: firstNonEmpty(req.ConversationRef, "conv-q-1"),
				AgentRef:        "mcode",
				Stage:           f.stage,
				LastCommandID:   "cmd-get",
				WorkOfferID:     f.workOfferID,
				Entries:         append([]uiprotocol.ChatEntry(nil), f.entries...),
			}
			if f.stage == "idle" && req.SupportsDraftQuestion && f.question != nil {
				out.DraftQuestion = f.question
			}
			return out
		},
		uiprotocol.FuncChatClose: func(args map[string]any, base uiprotocol.Base) any {
			f.closes++
			return uiprotocol.ChatCloseOut{Base: base, ConversationRef: asString(args["conversation_ref"]), Status: "closed"}
		},
		uiprotocol.FuncTasksRespond: func(args map[string]any, base uiprotocol.Base) any {
			t.Fatalf("草稿待答绝不得调用 ui.tasks.respond：%v", args)
			return nil
		},
		uiprotocol.FuncGoalsStart: func(args map[string]any, base uiprotocol.Base) any {
			t.Fatalf("草稿待答绝不得调用 ui.goals.start：%v", args)
			return nil
		},
		uiprotocol.FuncBoardApply: func(args map[string]any, base uiprotocol.Base) any {
			t.Fatalf("草稿待答绝不得调用 ui.board.apply：%v", args)
			return nil
		},
	}
	client, fb := newBackend(t, routes)
	m := newChatModel(client, chatCaps())
	m.width, m.height = 104, 30
	return m, fb
}

// runQuestionCmd 执行包括 chatMsg 与 chatQuestionMsg 在内的完整异步消息链。
func runQuestionCmd(m *model, cmd tea.Cmd) *model {
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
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
		case chatMsg, chatQuestionMsg:
			next, more := m.Update(msg)
			m = next.(*model)
			if more != nil {
				queue = append(queue, more)
			}
		default:
			next, _ := m.Update(msg)
			m = next.(*model)
		}
	}
	return m
}

func sendKeyAndRun(m *model, msg tea.KeyPressMsg) *model {
	next, cmd := m.Update(msg)
	m = next.(*model)
	return runQuestionCmd(m, cmd)
}

func samplePlatformSingleQuestion() *uiprotocol.BoardQuestion {
	return &uiprotocol.BoardQuestion{
		ID:               "dq-platform-1",
		QuestionRevision: 1,
		Kind:             "single",
		KindLabel:        "单选",
		Prompt:           "首版运行在哪个平台？",
		Purpose:          "决定渲染框架与首版打包方式",
		Options: []uiprotocol.BoardOption{
			{ID: "web", Label: "网页浏览器", Description: "打开链接直接试玩"},
			{ID: "desktop", Label: "桌面端", Description: "本地窗口运行，支持键盘手柄"},
		},
		AllowCustom: true,
		MinLength:   2,
		MaxLength:   40,
		Status:      "pending",
	}
}

func TestChatDraftQuestionNoEscalationToAuthOrApproval(t *testing.T) {
	f := &chatQuestionFake{
		stage:       "idle",
		workOfferID: "offer-should-be-cleared",
		question: &uiprotocol.BoardQuestion{
			ID:               "dq-auth-bait",
			QuestionRevision: 1,
			Kind:             "single",
			KindLabel:        "单选",
			Prompt:           "请选择下一步",
			Purpose:          "需求澄清",
			Options: []uiprotocol.BoardOption{
				{ID: "opt-all", Label: "全部授权"},
				{ID: "opt-start", Label: "按方案开始"},
			},
			Status: "pending",
		},
	}
	m, fb := newChatQuestionTestModel(t, f)
	m.chat.input.SetValue("整理方案")
	m = sendKeyAndRun(m, tea.KeyPressMsg{Code: tea.KeyEnter})

	// 选中文字为“全部授权”的选项提交。
	m = sendKeyAndRun(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(f.sends) != 2 {
		t.Fatalf("应提交一次 DraftAnswer，sends=%d", len(f.sends))
	}
	req := f.sends[1]
	if req.DraftAnswer == nil || req.Text != "" || req.WorkOfferID != "" {
		t.Fatalf("回答草稿问题绝不能携带 WorkOfferID 或普通 Text 转成开工授权：%+v", req)
	}
	if fb.count(uiprotocol.FuncTasksRespond) != 0 || fb.count(uiprotocol.FuncGoalsStart) != 0 || fb.count(uiprotocol.FuncBoardApply) != 0 {
		t.Fatal("回答草稿问题绝不能触发任务审批、目标启动或看板写操作")
	}
}

func TestChatDraftQuestionBudgetConfirmationPreservesDraft(t *testing.T) {
	f := &chatQuestionFake{stage: "idle", question: samplePlatformSingleQuestion()}
	quoted := false
	f.sendHandler = func(req uiprotocol.ChatSendArgs, base uiprotocol.Base) any {
		ref := firstNonEmpty(req.ConversationRef, "conv-budget-q")
		if req.DraftAnswer != nil {
			if req.BudgetApproval == "" {
				quoted = true
				return uiprotocol.ChatOut{
					Base: base, ConversationRef: ref, AgentRef: "mcode", Stage: "idle",
					Budget: &uiprotocol.BudgetQuote{
						Model: "demo-model", Currency: "CNY", Reason: "over_limit",
						ApprovalID: "appr-q-1", InputTokens: 200, OutputTokens: 100,
						Amount: 50000, Limit: 10000, Known: true, NeedsConfirmation: true,
					},
				}
			}
			f.question = nil
			f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "assistant", Text: "预算确认后已消费答复"})
			return uiprotocol.ChatOut{
				Base: base, ConversationRef: ref, AgentRef: "mcode", Stage: "idle",
				LastCommandID: req.CommandID, Entries: append([]uiprotocol.ChatEntry(nil), f.entries...),
			}
		}
		return uiprotocol.ChatOut{
			Base: base, ConversationRef: ref, AgentRef: "mcode", Stage: "idle",
			LastCommandID: req.CommandID, DraftQuestion: f.question,
		}
	}

	m, _ := newChatQuestionTestModel(t, f)
	m.chat.input.SetValue("规划游戏")
	m = sendKeyAndRun(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m.chat.input.SetValue("保持原草稿")

	// 提交单选 -> 收到预算报价 -> 按 N 返回待答并保留选项与草稿。
	m = sendKeyAndRun(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = sendKeyAndRun(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !quoted || m.chat.question.budgetQuote == nil || !strings.Contains(m.view(), "预算确认") {
		t.Fatalf("应进入待答内预算确认：quoted=%v view=\n%s", quoted, m.view())
	}
	m = sendKeyAndRun(m, tea.KeyPressMsg{Code: 'n', Text: "n"})
	if m.chat.question.budgetQuote != nil || m.chat.question.optCursor != 1 || m.chat.input.Value() != "保持原草稿" {
		t.Fatalf("按 N 应回到待答且保留选择与草稿：cursor=%d draft=%q", m.chat.question.optCursor, m.chat.input.Value())
	}

	// 再次提交并按 Y 确认 -> 复用同一 CommandID + BudgetApproval，成功消费。
	m = sendKeyAndRun(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = sendKeyAndRun(m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if len(f.sends) != 4 {
		t.Fatalf("应共发送 4 次（首轮+首次报价+二次报价+确认提交），实际 %d", len(f.sends))
	}
	if f.sends[2].CommandID != f.sends[3].CommandID || f.sends[3].BudgetApproval != "appr-q-1" ||
		f.sends[3].DraftAnswer == nil || !slices.Equal(f.sends[3].DraftAnswer.OptionIDs, []string{"desktop"}) {
		t.Fatalf("预算确认重发应复用原命令号并只补充确认号：s2=%+v s3=%+v", f.sends[2], f.sends[3])
	}
	if m.chat.input.Value() != "保持原草稿" || m.chatQuestionPending() {
		t.Fatalf("确认提交后应消费待答并保留原草稿：pending=%v draft=%q", m.chatQuestionPending(), m.chat.input.Value())
	}
}
