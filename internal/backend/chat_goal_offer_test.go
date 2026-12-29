package backend

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func TestProposeOriginalGoalThroughACP(t *testing.T) {
	stack := &fakeStack{}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir: filepath.Join(t.TempDir(), "tasks"), Executor: stack, Preparer: stack, Verifier: stack,
	})
	if err != nil {
		t.Fatal(err)
	}
	s, workspace, _, logPath := newActionOfferChatServer(t, func(c *Config) { c.Tasks = &TasksConfig{Runtime: rt} })
	st, g := newChatProposalGoal(t, s.service, nil)
	args := uiprotocol.ChatSendArgs{ExpectedBackendInstanceID: s.instance, GoalID: g.ID, ExpectedGoalRevision: g.Revision,
		AgentRef: "mcode", CommandID: "original-plan", Text: "NEW_PROTOTYPE_PROPOSAL", ProposeGoal: true, SupportsDraftQuestion: true}
	for _, mutate := range []func(*uiprotocol.ChatSendArgs){
		func(in *uiprotocol.ChatSendArgs) { in.GoalID = "" },
		func(in *uiprotocol.ChatSendArgs) { in.ExpectedGoalRevision = 0 },
		func(in *uiprotocol.ChatSendArgs) { in.SupportsDataDisplay = true },
		func(in *uiprotocol.ChatSendArgs) { in.PlanInGoal = true },
		func(in *uiprotocol.ChatSendArgs) { in.WorkOfferID = "not-an-approval" },
		func(in *uiprotocol.ChatSendArgs) { in.DraftAnswer = &uiprotocol.ChatDraftAnswer{} },
	} {
		bad := args
		mutate(&bad)
		if err := callErr(t, s.client, uiprotocol.FuncChatSend, bad); err.Code != uiprotocol.CodeInvalidArgument {
			t.Fatalf("混用协议未拦截：%v", err)
		}
	}
	previous := args
	previous.CommandID, previous.Text = "incomplete-scope", "LEGACY_PROTOTYPE_PROPOSAL"
	incomplete := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, previous)
	result := waitActionChatIdle(t, s, incomplete.ConversationRef, true, g.ID)
	transcript, _ := json.Marshal(result.Entries)
	if result.GoalOffer != nil || !strings.Contains(string(transcript), "拟改文件清单缺失") ||
		!strings.Contains(string(transcript), "拟新增 src/rules.mjs") {
		t.Fatalf("旧格式主动拟案应保留正文并提示补齐文件清单：%s", transcript)
	}
	args.ConversationRef = incomplete.ConversationRef
	start := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, args)
	out := waitActionChatIdle(t, s, start.ConversationRef, true, g.ID)
	p := out.GoalOffer
	if p == nil || p.SourceGoalID != g.ID || p.SourceGoalRevision != g.Revision ||
		p.Draft.Title != g.Title || p.Draft.Objective != g.Objective || len(p.Assertions) != 1 ||
		p.Assertions[0].Path != "src/rules.mjs" || !slices.Equal(p.TargetFiles, []string{"src/rules.mjs"}) || !slices.Equal(p.Draft.Constraints, []string{"保留旧偏好", "新建议"}) ||
		!slices.Equal(p.Draft.Acceptance, []string{"原始验收", "输入 2 返回 4"}) {
		t.Fatalf("应保留原目标并追加候选条目：%+v", p)
	}
	if _, err := os.Stat(filepath.Join(workspace, "src", "rules.mjs")); !os.IsNotExist(err) {
		t.Fatalf("拟案读取或写入了候选交付位置：%v", err)
	}
	if stored, err := st.GetGoal(g.ID); err != nil || stored.Revision != g.Revision || stored.Suite != nil || listTasksCount(t, s.client) != 0 {
		t.Fatalf("拟案不应改目标、选用套件或启动任务：%+v %v", stored, err)
	}
	prompts := readDQPromptLog(t, logPath)
	if len(prompts) != 2 || prompts[0].Session != prompts[1].Session ||
		!strings.Contains(prompts[0].Text, "用户明确请求为当前原目标拟案") ||
		!strings.Contains(prompts[1].Text, "assertions 中的 path 集合必须与 target_files 完全相同") ||
		!strings.Contains(prompts[1].Text, "把操作和预期写在验收及交付后核验中") ||
		!strings.Contains(prompts[0].Text, "拟新增的工程内相对路径") || strings.Count(prompts[0].Text, g.Title) != 1 {
		t.Fatal("顾问应收到拟案指令、原文和新交付契约，截短标题不应被当作第二份原话")
	}

	wrong := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{
		ConversationRef: start.ConversationRef, GoalID: "different-goal",
	})
	if wrong.GoalOffer != nil {
		t.Fatal("读取参数不能替换提议来源")
	}
	foreignCtx := context.WithValue(t.Context(), managerChatScopeKey{}, "different-window")
	if _, prob := s.service.chatGet(foreignCtx, uiprotocol.ChatGetArgs{ConversationRef: start.ConversationRef, GoalID: g.ID}); prob == nil ||
		prob.Code != uiprotocol.CodeNotFound {
		t.Fatalf("跨会话管理范围应拒绝：%+v", prob)
	}

	changed := "原目标已修改，保留所有前提"
	if _, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{GoalID: g.ID, Objective: &changed}); err != nil {
		t.Fatal(err)
	}
	stale := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{
		ConversationRef: start.ConversationRef, GoalID: g.ID,
	})
	if stale.GoalOffer != nil || len(stale.Entries) == 0 {
		t.Fatal("规格变更要隐藏旧提议，允许用户回看方案正文")
	}
	if _, ok := s.service.CurrentChatGoalOffer(start.ConversationRef, p.OfferID); ok {
		t.Fatal("当前提议查找不得接受旧修订")
	}
	args.CommandID = "stale-plan"
	if err := callErr(t, s.client, uiprotocol.FuncChatSend, args); err.Code != uiprotocol.CodeRevisionMismatch {
		t.Fatalf("旧规格发起新拟案应拒绝：%v", err)
	}

	args.CommandID, args.GoalID, args.ExpectedGoalRevision, args.ProposeGoal = "unbound-plan", "", 0, false
	args.ConversationRef, args.Text = "", "LEGACY_PROTOTYPE_PROPOSAL"
	free := callOK[uiprotocol.ChatOut](t, s.client, uiprotocol.FuncChatSend, args)
	unbound := waitActionChatIdle(t, s, free.ConversationRef, true, g.ID)
	if unbound.GoalOffer == nil || unbound.GoalOffer.SourceGoalID != "" || unbound.GoalOffer.SourceGoalRevision != 0 || len(unbound.GoalOffer.TargetFiles) != 0 {
		t.Fatal("未绑定的普通提议不能被 ui.chat.get 赋予目标来源")
	}
}

func newChatProposalGoal(t *testing.T, svc *Service, suite *goalbook.SuiteBinding) (*goalbook.Store, goalbook.Goal) {
	t.Helper()
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "可核对原型"})
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := st.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, Title: "实现倍增原型，输",
		Objective: "实现倍增原型，输入 2 时返回 4。", Suite: suite, Constraints: []string{"保留旧偏好"}, Acceptance: []string{"原始验收"}})
	if err != nil {
		t.Fatal(err)
	}
	return st, g
}
