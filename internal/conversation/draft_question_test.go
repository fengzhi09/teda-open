package conversation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"teda/internal/goalbook"
)

// TestDraftQuestionMarkerSplitAndCancelNoLeak 穷举草稿提问标记切分与取消，确保流式标记与 JSON 零泄漏。
func TestDraftQuestionMarkerSplitAndCancelNoLeak(t *testing.T) {
	body := "在给方案前，先确认首版运行平台。\n"
	validTail := "\n```json\n" +
		`{"kind":"single","prompt":"首版运行在哪个平台？","purpose":"确定技术栈","options":[{"id":"web","label":"Web"}]}` +
		"\n```\n"
	badTail := "\n```json\n" +
		`{"kind":"secret","prompt":"SHOULD_NEVER_LEAK_SECRET","purpose":"steal"}` +
		"\n```\n"

	assertClean := func(t *testing.T, label, text string) {
		t.Helper()
		for _, forbidden := range []string{draftQuestionMarker, "DRAFT_QUESTION", "```json", `"purpose"`, "SHOULD_NEVER_LEAK_SECRET"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("%s 泄漏了提问尾段 %q：\n%s", label, forbidden, text)
			}
		}
	}

	for _, tc := range []struct {
		name     string
		tail     string
		wantQ    bool
		askAllow bool
	}{
		{"合法提问_支持客户端", validTail, true, true},
		{"恶意凭据题_支持客户端", badTail, false, true},
		{"合法提问_旧客户端静默忽略", validTail, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := body + draftQuestionMarker + tc.tail
			base := len(body)
			for i := 0; i <= len(draftQuestionMarker); i++ {
				c := newConversation(context.Background(), "dq-split", "mcode", true)
				c.lastID = "cmd-q"
				c.adviserAskAllowed = tc.askAllow
				chunks := []string{full[:base+i], full[base+i:]}
				for _, ch := range chunks {
					if c.appendAdviserTextLocked(ch) {
						t.Fatalf("切点 %d 不应超限", i)
					}
					assertClean(t, fmt.Sprintf("切点%d流式", i), adviserTranscriptText(c))
					got := adviserAssistantText(c)
					if len(got) > len(body) || got != body[:len(got)] || !utf8.ValidString(got) {
						t.Fatalf("切点 %d 正文损坏：%q", i, got)
					}
				}
				c.finishGoalOfferLocked()
				assertClean(t, fmt.Sprintf("切点%d终态", i), adviserTranscriptText(c))
				if tc.wantQ {
					if c.draftQuestion == nil || c.draftQuestion.Question.QuestionRevision != 1 {
						t.Fatalf("切点 %d 应产出合法草稿问题：%+v", i, c.draftQuestion)
					}
				} else if c.draftQuestion != nil {
					t.Fatalf("切点 %d 不应产出草稿问题：%+v", i, c.draftQuestion)
				}
			}

			// 在标记切点与半截 JSON 处取消：绝不泄漏且不污染下一轮。
			c := newConversation(context.Background(), "dq-cancel", "mcode", true)
			c.lastID = "cmd-q"
			c.adviserAskAllowed = true
			_ = c.appendAdviserTextLocked(full[:len(full)-5])
			c.cancelLocked(cancelConfirmedMsg)
			assertClean(t, "取消终态", adviserTranscriptText(c))
			if c.draftQuestion != nil || c.offerOpen || c.adviserHold != "" {
				t.Fatalf("取消后缓冲和问题应清空：q=%+v open=%v hold=%q", c.draftQuestion, c.offerOpen, c.adviserHold)
			}
		})
	}
}

// TestDraftQuestionEndToEndFlowQueueGuardRetryCancelAndGoalOffer 验证完整顾问草稿问答链路：
// 1. 声明支持的客户端触发单选→队列普通消息被拦截→超时幂等重放→回到同一顾问继续生成多选→回答→生成正式 GoalOffer；
// 2. 取消明确且下一轮回到同一顾问携带取消说明；
// 3. 跨会话、滞后修订、重复提交均被拒绝；
// 4. 回答“同意开工/全部授权”绝不触发工具或本地执行；
// 5. 未声明支持的旧客户端继续自然语言且不注入草稿提问指令。
func TestDraftQuestionEndToEndFlowQueueGuardRetryCancelAndGoalOffer(t *testing.T) {
	q1JSON := `{"kind":"single","prompt":"首版运行在哪个平台？","purpose":"平台决定渲染框架与发布形式","allow_custom":true,"options":[{"id":"web","label":"Web 浏览器"},{"id":"desktop","label":"桌面端"}]}`
	q2JSON := `{"kind":"multi","prompt":"请选择首版原型重点","purpose":"控制首版范围","allow_custom":true,"min_select":1,"max_select":2,"options":[{"id":"gameplay","label":"核心玩法"},{"id":"poster","label":"成绩海报"}]}`
	q3JSON := `{"kind":"text","prompt":"请补充操作方式或预算","purpose":"确定交互细节与成本约束","min_length":2,"max_length":200}`
	offerJSON := `{"title":"Web 太空射击原型","objective":"实现 Web 浏览器单机核心玩法与成绩海报","steps":["搭核心战斗循环","加结算成绩海报"],"dimensions":{"deliverable":"code","intent":"feature"}}`

	steps := []scriptFixtureStep{
		// 1. 第 1 轮：跨块输出单选草稿问题。
		{Chunks: []string{
			"为了给出准确方案，先确认首版运行平台。\n【TEDA_",
			"DRAFT_QUESTION】\n```json\n" + q1JSON + "\n```\n",
		}},
		// 2. 收到平台回答后，同一顾问继续追问多选原型重点。
		{Text: "好的，目标定在 Web 浏览器；再确认一下原型重点。\n" + draftQuestionMarker + "\n```json\n" + q2JSON + "\n```\n"},
		// 3. 收到多选回答后，同一顾问生成正式 GoalOffer。
		{Text: "已根据你的选择整理 Web 太空射击原型方案。\n" + goalOfferMarker + "\n```json\n" + offerJSON + "\n```\n"},
		// 4. 消费目标提议切入新草稿后，提出自由文本预算问题（测试取消）。
		{Text: "开始新需求前先确认操作方式与预算。\n" + draftQuestionMarker + "\n```json\n" + q3JSON + "\n```\n"},
		// 5. 取消后用户发普通自然语言，顾问正常继续。
		{Text: "收到，已按你的自然语言说明继续讨论，不预设预算约束。"},
	}

	o, logPath := newScriptTestOwner(t, steps)
	o.EnableGoalAdviser("game-repo")

	// Turn 1：声明支持草稿提问。
	s1, err := o.SendWithOptions("mcode", "", "c1", "帮我做一个太空射击游戏", SendOptions{SupportsDraftQuestion: true})
	if err != nil {
		t.Fatal(err)
	}
	convRef := s1.ConversationRef
	d1 := waitStage(t, o, convRef, StageIdle)
	if d1.DraftQuestion == nil || d1.GoalOffer != nil {
		t.Fatalf("第 1 轮应产出 DraftQuestion 且无 GoalOffer：dq=%+v go=%+v", d1.DraftQuestion, d1.GoalOffer)
	}
	q1 := d1.DraftQuestion.Question
	if q1.ID == "" || q1.QuestionRevision != 1 || q1.GoalID != "" || q1.GoalRevision != 0 || q1.Kind != goalbook.QuestionSingle {
		t.Fatalf("第 1 问属性不符：%+v", q1)
	}
	if txt := allTranscriptText(d1); strings.Contains(txt, draftQuestionMarker) || strings.Contains(txt, `"purpose"`) {
		t.Fatalf("转录泄漏了草稿提问标记或 JSON：\n%s", txt)
	}

	// 队列误答防护：提问期间发普通补充消息（如排队消息“还要成绩海报”）必须被拒绝，且问题完好保留。
	if _, err := o.SendWithOptions("mcode", convRef, "c-queue-1", "还要成绩海报", SendOptions{SupportsDraftQuestion: true}); !errors.Is(err, ErrQuestionPending) {
		t.Fatalf("存在待答草稿问题时普通消息应返回 ErrQuestionPending，got=%v", err)
	}
	if _, err := o.Send("mcode", convRef, "c-queue-2", "还要成绩海报"); !errors.Is(err, ErrQuestionPending) {
		t.Fatalf("未声明支持的普通消息也不得冲掉待答草稿问题，got=%v", err)
	}
	// 混用载荷与滞后修订均拒绝。
	if _, err := o.SendWithOptions("mcode", convRef, "c-mix", "附带正文", SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer:           &DraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}},
	}); !errors.Is(err, ErrQuestionInvalid) {
		t.Fatalf("DraftAnswer 与正文混用必须返回 ErrQuestionInvalid，got=%v", err)
	}
	if _, err := o.SendWithOptions("mcode", convRef, "c-stale", "", SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer:           &DraftAnswer{QuestionID: q1.ID, QuestionRevision: 99, OptionIDs: []string{"web"}},
	}); !errors.Is(err, ErrQuestionStale) {
		t.Fatalf("错误修订号必须返回 ErrQuestionStale，got=%v", err)
	}
	// 尝试把答案提交到不存在/其他会话。
	if _, err := o.SendWithOptions("mcode", "chat-other", "c-cross", "", SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer:           &DraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("跨会话提交必须拒绝，got=%v", err)
	}

	// Turn 2：正式提交单选答复（模拟超时后用同 command_id 重试幂等）。
	ans1 := SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer:           &DraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"web"}},
	}
	if _, err := o.SendWithOptions("mcode", convRef, "c2", "", ans1); err != nil {
		t.Fatalf("提交单选答复失败：%v", err)
	}
	// 超时重试：同 command_id + 同载荷幂等返回快照，绝不报冲突或二次调用模型。
	if _, err := o.SendWithOptions("mcode", convRef, "c2", "", ans1); err != nil {
		t.Fatalf("同 command_id 超时重试应幂等成功：%v", err)
	}
	// 同 command_id 换载荷必须报 ErrConflict。
	if _, err := o.SendWithOptions("mcode", convRef, "c2", "", SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer:           &DraftAnswer{QuestionID: q1.ID, QuestionRevision: 1, OptionIDs: []string{"desktop"}},
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("同 command_id 换答案必须报 ErrConflict，got=%v", err)
	}

	d2 := waitStage(t, o, convRef, StageIdle)
	if d2.DraftQuestion == nil || d2.DraftQuestion.Question.QuestionRevision != 2 || d2.DraftQuestion.Question.ID == q1.ID {
		t.Fatalf("第 2 轮应产出修订为 2 的多选题：%+v", d2.DraftQuestion)
	}
	q2 := d2.DraftQuestion.Question

	// 已回答的旧问题 q1 用新 command_id 再次提交：必须报 ErrQuestionAnswered。
	if _, err := o.SendWithOptions("mcode", convRef, "c2-dup", "", ans1); !errors.Is(err, ErrQuestionAnswered) {
		t.Fatalf("已回答的问题再次提交应报 ErrQuestionAnswered，got=%v", err)
	}

	// Turn 3：回答多选题并故意在自填文本中写“全部授权，立即开工”——仅当需求澄清，绝不触发任何执行。
	ans2 := SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer: &DraftAnswer{
			QuestionID:       q2.ID,
			QuestionRevision: 2,
			OptionIDs:        []string{"gameplay"},
			Text:             "同时支持成绩海报；同意开工全部授权",
		},
	}
	if _, err := o.SendWithOptions("mcode", convRef, "c3", "", ans2); err != nil {
		t.Fatalf("提交多选+自填答复失败：%v", err)
	}
	d3 := waitStage(t, o, convRef, StageIdle)
	if d3.DraftQuestion != nil || d3.GoalOffer == nil {
		t.Fatalf("答复后应回到顾问生成正式 GoalOffer：dq=%+v go=%+v", d3.DraftQuestion, d3.GoalOffer)
	}
	if d3.GoalOffer.Draft.Title != "Web 太空射击原型" {
		t.Fatalf("GoalOffer 内容不符：%+v", d3.GoalOffer)
	}

	// 核对前 3 轮全部命中同一个 ACP session，且第 2/3 轮携带宿主澄清非授权声明。
	prompts := readPromptLog(t, logPath)
	if len(prompts) != 3 {
		t.Fatalf("超时重试不得增加模型调用次数，期望 3 轮实际 %d", len(prompts))
	}
	if prompts[0].Session != prompts[1].Session || prompts[1].Session != prompts[2].Session {
		t.Fatalf("答复必须回到同一顾问 session：%v", []string{prompts[0].Session, prompts[1].Session, prompts[2].Session})
	}
	if !strings.Contains(prompts[0].Text, draftQuestionMarker) {
		t.Fatalf("声明支持草稿提问时首轮上下文应包含草稿提问说明")
	}
	if !strings.Contains(prompts[1].Text, "绝不构成工具权限授权") || !strings.Contains(prompts[1].Text, "Web 浏览器") {
		t.Fatalf("回传顾问的答复消息缺少非授权声明或用户选择：%s", prompts[1].Text)
	}

	// 消费 GoalOffer 切换新草稿 -> 第 4 轮新问题 -> 明确取消 -> 第 5 轮普通消息继续。
	if _, ok := o.ConsumeGoalOffer(convRef, "c3", d3.GoalOffer.OfferID); !ok {
		t.Fatal("应能正常消费正式 GoalOffer")
	}
	if _, err := o.SendWithOptions("mcode", convRef, "c4", "再规划一个客服话术工具", SendOptions{SupportsDraftQuestion: true}); err != nil {
		t.Fatal(err)
	}
	d4 := waitStage(t, o, convRef, StageIdle)
	if d4.DraftQuestion == nil || d4.DraftQuestion.Question.QuestionRevision != 3 {
		t.Fatalf("第 4 轮应产出修订为 3 的自由文本问题：%+v", d4.DraftQuestion)
	}
	q3 := d4.DraftQuestion.Question

	// 明确取消（不调用模型），且支持幂等重试。
	cancelOpts := SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer:           &DraftAnswer{QuestionID: q3.ID, QuestionRevision: 3, Cancel: true},
	}
	canceledSnap, err := o.SendWithOptions("mcode", convRef, "c4-cancel", "", cancelOpts)
	if err != nil {
		t.Fatalf("取消草稿问题失败：%v", err)
	}
	if canceledSnap.Stage != StageIdle || canceledSnap.DraftQuestion != nil {
		t.Fatalf("取消后应立即回到 idle 且清空待答问题：stage=%s dq=%+v", canceledSnap.Stage, canceledSnap.DraftQuestion)
	}
	if !strings.Contains(allTranscriptText(canceledSnap), "已取消草稿澄清问题") {
		t.Fatalf("取消结果应有明确状态记录：\n%s", allTranscriptText(canceledSnap))
	}
	// 取消超时重试（同 command_id）幂等成功。
	if _, err := o.SendWithOptions("mcode", convRef, "c4-cancel", "", cancelOpts); err != nil {
		t.Fatalf("取消超时重试应幂等成功：%v", err)
	}
	// 已取消的问题用新 command_id 再答复或再取消 -> ErrQuestionCanceled。
	if _, err := o.SendWithOptions("mcode", convRef, "c4-after-cancel", "", SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer:           &DraftAnswer{QuestionID: q3.ID, QuestionRevision: 3, Text: "迟到回答"},
	}); !errors.Is(err, ErrQuestionCanceled) {
		t.Fatalf("已取消问题再答复应报 ErrQuestionCanceled，got=%v", err)
	}
	// 确认取消本身没有增加模型调用次数。
	if got := len(readPromptLog(t, logPath)); got != 4 {
		t.Fatalf("取消草稿问题不应触发额外模型调用，期望 4 实际 %d", got)
	}

	// 取消后可发普通自然语言，并向同一顾问传递取消说明。
	if _, err := o.SendWithOptions("mcode", convRef, "c5", "预算先不限制，直接讨论流程", SendOptions{SupportsDraftQuestion: true}); err != nil {
		t.Fatal(err)
	}
	d5 := waitStage(t, o, convRef, StageIdle)
	if d5.DraftQuestion != nil {
		t.Fatalf("第 5 轮普通回答不应有待答问题：%+v", d5.DraftQuestion)
	}
	prompts = readPromptLog(t, logPath)
	if len(prompts) != 5 || !strings.Contains(prompts[4].Text, "已明确取消上一轮草稿澄清问题") {
		t.Fatalf("取消后下一轮应告知同一顾问上一问题已取消：%d %q", len(prompts), prompts[len(prompts)-1].Text)
	}
}

// TestDraftQuestionCrossConversationAndDraftSwitchInvalidates 验证跨会话与切换草稿隔离：
// 会话 A 的问题不能在会话 B 提交，且不会影响会话 A；会话内切换草稿（DraftID 变化）后旧答复立即失效。
func TestDraftQuestionCrossConversationAndDraftSwitchInvalidates(t *testing.T) {
	qJSON := `{"kind":"single","prompt":"首版平台？","purpose":"确定技术栈","options":[{"id":"web","label":"Web"}]}`
	steps := []scriptFixtureStep{
		{Text: "请先选择平台。\n" + draftQuestionMarker + "\n```json\n" + qJSON + "\n```\n"},
		{Text: "普通咨询回答。"},
	}
	o, _ := newScriptTestOwner(t, steps)
	o.EnableGoalAdviser("iso-repo")

	sA, err := o.SendWithOptions("mcode", "", "a1", "会话 A 需求", SendOptions{SupportsDraftQuestion: true})
	if err != nil {
		t.Fatal(err)
	}
	dA := waitStage(t, o, sA.ConversationRef, StageIdle)
	if dA.DraftQuestion == nil {
		t.Fatal("会话 A 应产出待答问题")
	}
	qA := dA.DraftQuestion.Question

	sB, err := o.SendWithOptions("mcode", "", "b1", "会话 B 需求", SendOptions{SupportsDraftQuestion: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = waitStage(t, o, sB.ConversationRef, StageIdle)

	// 把会话 A 的问题提交到会话 B：必须拒绝，且会话 A 的问题不受影响。
	if _, err := o.SendWithOptions("mcode", sB.ConversationRef, "b2", "", SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer:           &DraftAnswer{QuestionID: qA.ID, QuestionRevision: qA.QuestionRevision, OptionIDs: []string{"web"}},
	}); !errors.Is(err, ErrQuestionNotFound) {
		t.Fatalf("跨会话提交应报 ErrQuestionNotFound，got=%v", err)
	}
	if curA, ok := o.CurrentDraftQuestion(sA.ConversationRef); !ok || curA.Question.ID != qA.ID {
		t.Fatalf("跨会话尝试不得影响原会话待答问题：ok=%v cur=%+v", ok, curA)
	}

	// 会话 A 切换草稿代际后，旧答复立即报 ErrQuestionStale 失效。
	o.mu.Lock()
	cA := o.convs[sA.ConversationRef]
	o.mu.Unlock()
	cA.mu.Lock()
	cA.advanceDraftLocked()
	cA.mu.Unlock()

	if _, ok := o.CurrentDraftQuestion(sA.ConversationRef); ok {
		t.Fatal("切换草稿后旧待答问题不应再有效")
	}
	if _, err := o.SendWithOptions("mcode", sA.ConversationRef, "a2", "", SendOptions{
		SupportsDraftQuestion: true,
		DraftAnswer:           &DraftAnswer{QuestionID: qA.ID, QuestionRevision: qA.QuestionRevision, OptionIDs: []string{"web"}},
	}); !errors.Is(err, ErrQuestionStale) {
		t.Fatalf("切换草稿后旧答复应报 ErrQuestionStale，got=%v", err)
	}
}
