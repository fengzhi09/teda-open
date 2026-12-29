package conversation

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestGoalAdviserStreamingIsolationAndMalformedNoLeak(t *testing.T) {
	secretPayload := `{"title":"越权","objective":"bad","suite_id":"teda/coding","secret_marker":"SHOULD_NEVER_LEAK"}`
	overflowPayload := `{"title":"超长","objective":"` + strings.Repeat("长", maxGoalOfferBytes) + `"}`

	steps := []scriptFixtureStep{
		// 1. 流式慢速到达：跨块尾标 + 合法提议，期间轮询绝不能泄漏尾标或 JSON。
		{
			DelayMS: 25,
			Chunks: []string{
				"流式正文第一段\n",
				"流式正文第二段\n【TE",
				"DA_GOAL_OFFER】\n```json\n",
				`{"title":"流式提议",`,
				`"objective":"测试隔离",`,
				`"steps":["步骤一"]}`,
				"\n```\n",
			},
		},
		// 2. 畸形提议（含禁止字段）：绝不产出 GoalOffer，绝不把 JSON 写入转录。
		{Text: "这是中文说明。\n" + goalOfferMarker + "\n```json\n" + secretPayload + "\n```\n"},
		// 3. 只有空白正文 + 合法 JSON：缺少中文可见方案，拒绝且不泄漏。
		{Text: "   \n\t\n" + goalOfferMarker + "\n```json\n{\"title\":\"无正文\",\"objective\":\"应被拒\"}\n```\n"},
		// 4. 尾段超长：按流量上限失败，绝不截断成残缺提议或泄漏正文。
		{Text: "简短说明\n" + goalOfferMarker + "\n" + overflowPayload},
	}

	o, _ := newScriptTestOwner(t, steps)
	o.EnableGoalAdviser("stream-repo")

	s1, err := o.Send("mcode", "", "s1", "流式给方案")
	if err != nil {
		t.Fatal(err)
	}
	// 轮询在途快照，核对流式阶段绝不泄漏标记或 JSON。
	deadline := time.Now().Add(10 * time.Second)
	for {
		snap, err := o.Get(s1.ConversationRef)
		if err != nil {
			t.Fatal(err)
		}
		txt := allTranscriptText(snap)
		if strings.Contains(txt, goalOfferMarker) || strings.Contains(txt, "流式提议") || strings.Contains(txt, `"objective"`) {
			t.Fatalf("流式期间泄漏了提议尾段：\n%s", txt)
		}
		if snap.Stage == StageIdle {
			if snap.GoalOffer == nil || snap.GoalOffer.Draft.Title != "流式提议" {
				t.Fatalf("流式提议完成后应产出合法 GoalOffer：%+v", snap.GoalOffer)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待流式提议完成超时：stage=%s", snap.Stage)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 第 2 轮：含禁止字段 suite_id 的畸形提议。
	if _, err := o.Send("mcode", s1.ConversationRef, "s2", "再给一个"); err != nil {
		t.Fatal(err)
	}
	d2 := waitStage(t, o, s1.ConversationRef, StageIdle)
	if d2.GoalOffer != nil {
		t.Fatalf("越权畸形提议必须拒绝：%+v", d2.GoalOffer)
	}
	if txt := allTranscriptText(d2); strings.Contains(txt, "SHOULD_NEVER_LEAK") || strings.Contains(txt, "suite_id") && !strings.Contains(txt, "未通过校验") {
		t.Fatalf("畸形提议不得泄漏原文：\n%s", txt)
	}
	if txt := allTranscriptText(d2); strings.Contains(txt, "SHOULD_NEVER_LEAK") || strings.Contains(txt, goalOfferMarker) {
		t.Fatalf("畸形提议尾段内容泄漏进转录：\n%s", txt)
	}

	// 第 3 轮：仅空白正文。
	if _, err := o.Send("mcode", s1.ConversationRef, "s3", "只给JSON"); err != nil {
		t.Fatal(err)
	}
	d3 := waitStage(t, o, s1.ConversationRef, StageIdle)
	if d3.GoalOffer != nil {
		t.Fatalf("缺少中文可见方案时必须拒绝：%+v", d3.GoalOffer)
	}
	if txt := allTranscriptText(d3); !strings.Contains(txt, goalOfferNoBodyReason) || strings.Contains(txt, `"无正文"`) {
		t.Fatalf("应报告缺少正文且不泄漏 JSON：\n%s", txt)
	}

	// 第 4 轮：尾段超长 -> StageFailed 且不泄漏。
	if _, err := o.Send("mcode", s1.ConversationRef, "s4", "超长尾段"); err != nil {
		t.Fatal(err)
	}
	d4 := waitStage(t, o, s1.ConversationRef, StageFailed)
	if d4.GoalOffer != nil {
		t.Fatalf("超长尾段失败后不得产生提议：%+v", d4.GoalOffer)
	}
	if txt := allTranscriptText(d4); strings.Contains(txt, `"超长"`) || strings.Contains(txt, goalOfferMarker) {
		t.Fatalf("超长尾段不得泄漏进转录：\n%s", txt)
	}
}

func TestGoalAdviserNoWorkFallbackAndBindingLifecycle(t *testing.T) {
	validJSON := `{"title":"核对生命周期","objective":"验证消费、取消与关闭失效"}`
	prompt4Ready := filepath.Join(t.TempDir(), "w4.ready")
	steps := []scriptFixtureStep{
		// 1. 模型误输出旧开工标记：顾问模式绝不回退旧开工协议。
		{Text: "方案：准备改动 README.md。\n" + workOfferMarker},
		// 2. 正常产出正式提议用于消费测试。
		{Text: "中文方案一。\n" + goalOfferMarker + "\n```json\n" + validJSON + "\n```\n"},
		// 3. 产出正式提议后下一轮取消验证旧提议失效。
		{Text: "中文方案二。\n" + goalOfferMarker + "\n```json\n" + validJSON + "\n```\n"},
		// 4. 在途等待取消的轮次：合成对端收到该轮请求后写出确定性回执再等待 session/cancel。
		{SignalPromptFile: prompt4Ready, WaitCancel: true},
		// 5. 再次产出正式提议用于关闭失效测试。
		{Text: "中文方案三。\n" + goalOfferMarker + "\n```json\n" + validJSON + "\n```\n"},
	}

	o, logPath := newScriptTestOwner(t, steps)
	o.EnableGoalAdviser("no-work-repo")

	s1, err := o.Send("mcode", "", "w1", "改一下 README")
	if err != nil {
		t.Fatal(err)
	}
	d1 := waitStage(t, o, s1.ConversationRef, StageIdle)
	if d1.GoalOffer != nil {
		t.Fatalf("旧开工标记不得触发 GoalOffer：goal=%+v", d1.GoalOffer)
	}
	if _, err := o.SendWithOptions("mcode", s1.ConversationRef, "w-bad", "按方案开始", SendOptions{OfferID: "offer-any"}); !errors.Is(err, ErrOffer) {
		t.Fatalf("携带旧 work_offer_id 必须返回 ErrOffer，got=%v", err)
	}

	// 产出提议后验证 ConsumeGoalOffer 严格绑定会话、轮次与一次性消费。
	if _, err := o.Send("mcode", s1.ConversationRef, "w2", "给正式提议"); err != nil {
		t.Fatal(err)
	}
	d2 := waitStage(t, o, s1.ConversationRef, StageIdle)
	if d2.GoalOffer == nil {
		t.Fatal("应产出正式提议")
	}
	oid := d2.GoalOffer.OfferID
	if _, ok := o.ConsumeGoalOffer(s1.ConversationRef, "wrong-cmd", oid); ok {
		t.Fatal("错误 command_id 不得消费提议")
	}
	if _, ok := o.ConsumeGoalOffer("chat-wrong", "w2", oid); ok {
		t.Fatal("错误会话不得消费提议")
	}
	consumed, ok := o.ConsumeGoalOffer(s1.ConversationRef, "w2", oid)
	if !ok || consumed.OfferID != oid || consumed.CommandID != "w2" {
		t.Fatalf("合法 ConsumeGoalOffer 失败：ok=%v got=%+v", ok, consumed)
	}
	if _, ok := o.ConsumeGoalOffer(s1.ConversationRef, "w2", oid); ok {
		t.Fatal("已消费提议不得重放复用")
	}
	if _, ok := o.CurrentGoalOffer(s1.ConversationRef, oid); ok {
		t.Fatal("已消费提议不得再出现在 CurrentGoalOffer")
	}

	// 取消在途轮次后，旧提议已失效且 cancelled 终态不残留提议。
	if _, err := o.Send("mcode", s1.ConversationRef, "w3", "给一份用于取消测试"); err != nil {
		t.Fatal(err)
	}
	d3 := waitStage(t, o, s1.ConversationRef, StageIdle)
	if d3.GoalOffer == nil {
		t.Fatal("第 3 轮应产出正式提议")
	}
	oid3 := d3.GoalOffer.OfferID
	if _, err := o.Send("mcode", s1.ConversationRef, "w4", "开始长轮次后取消"); err != nil {
		t.Fatal(err)
	}
	// 等待合成对端收到第 4 轮在途请求并落盘确定性回执，避免在派发前取消导致第 5 轮错位拿到第 4 轮步骤。
	waitFileExists(t, prompt4Ready)
	if snap, err := o.Get(s1.ConversationRef); err != nil {
		t.Fatal(err)
	} else if snap.Stage != StageResponding {
		t.Fatalf("合成对端已收到第 4 轮在途请求时应处于 responding：stage=%s", snap.Stage)
	}
	if _, ok := o.CurrentGoalOffer(s1.ConversationRef, oid3); ok {
		t.Fatal("新轮次开始后旧提议必须立即失效")
	}
	cancelling, err := o.Cancel(s1.ConversationRef, "w4")
	if err != nil {
		t.Fatal(err)
	}
	if cancelling.Stage != StageResponding || cancelling.LastCommandID != "w4" {
		t.Fatalf("已提交在途轮次取消受理时应保持 responding：%+v", cancelling)
	}
	d4 := waitStage(t, o, s1.ConversationRef, StageCancelled)
	if d4.Stage != StageCancelled || d4.Error != "" || d4.GoalOffer != nil {
		t.Fatalf("cancelled 终态不得失败或残留提议：stage=%s err=%q goal=%+v", d4.Stage, d4.Error, d4.GoalOffer)
	}
	if got := retryLast(d4, "status"); got != cancelConfirmedMsg {
		t.Fatalf("已提交在途轮次取消应由对端确认停止：got=%q want=%q entries=%+v", got, cancelConfirmedMsg, d4.Entries)
	}
	if _, ok := o.CurrentGoalOffer(s1.ConversationRef, oid3); ok {
		t.Fatal("取消后旧提议不得复用")
	}
	if _, ok := o.ConsumeGoalOffer(s1.ConversationRef, "w3", oid3); ok {
		t.Fatal("取消后旧提议不得被消费")
	}
	if recs := readPromptLog(t, logPath); len(recs) != 4 {
		t.Fatalf("第 4 轮在途取消前必须已送达合成对端：prompts=%d", len(recs))
	}

	// 新提议在会话关闭后彻底失效。
	if _, err := o.Send("mcode", s1.ConversationRef, "w5", "再给一份"); err != nil {
		t.Fatal(err)
	}
	d5 := waitStage(t, o, s1.ConversationRef, StageIdle)
	if d5.Stage != StageIdle || d5.Error != "" {
		t.Fatalf("第 5 轮应正常结束为 idle：stage=%s err=%q entries=%+v", d5.Stage, d5.Error, d5.Entries)
	}
	if d5.GoalOffer == nil {
		t.Fatal("第 5 轮应产出正式提议")
	}
	oid5 := d5.GoalOffer.OfferID
	if oid5 == oid3 || d5.GoalOffer.CommandID != "w5" || d5.GoalOffer.Draft.Title != "核对生命周期" {
		t.Fatalf("第 5 轮新提议内容不符：%+v", d5.GoalOffer)
	}
	if got5, ok := o.CurrentGoalOffer(s1.ConversationRef, oid5); !ok || got5.OfferID != oid5 || got5.CommandID != "w5" {
		t.Fatalf("第 5 轮新提议应可通过 CurrentGoalOffer 核实：ok=%v got=%+v", ok, got5)
	}
	if recs := readPromptLog(t, logPath); len(recs) != 5 || recs[4].Session != recs[3].Session {
		t.Fatalf("已确认取消后的第 5 轮应复用同一 session：recs=%+v", recs)
	}
	if err := o.CloseConversation(s1.ConversationRef); err != nil {
		t.Fatal(err)
	}
	if _, ok := o.CurrentGoalOffer(s1.ConversationRef, oid5); ok {
		t.Fatal("关闭会话后提议必须失效")
	}
	if _, ok := o.ConsumeGoalOffer(s1.ConversationRef, "w5", oid5); ok {
		t.Fatal("关闭会话后不得消费提议")
	}
}

// 合成分片回归使用的可见正文、合法提议与畸形提议；全部为合成数据，不涉及任何真实用户内容。
const (
	goalAdviserSplitBody = "商品卡低库存提示。先定位展示逻辑，再验证边界值。\n"
	// goalAdviserSplitValidTail 是合法 json 围栏提议。
	goalAdviserSplitValidTail = "\n```json\n" +
		`{"title":"商品卡低库存提示","objective":"定位展示逻辑并验证边界值","steps":["定位商品卡展示逻辑","验证库存边界值"]}` +
		"\n```\n"
	// goalAdviserSplitBadTail 是截断且含越权字段的畸形提议。
	goalAdviserSplitBadTail = "\n```json\n" +
		`{"title":"畸形提议","objective":"SHOULD_NEVER_LEAK","suite_id":"teda/coding"` +
		"\n```\n"
	goalAdviserSplitOfferTitle = "商品卡低库存提示"
)

// newAdviserDirectConversation 构造仅用于包内分片测试的顾问会话，不启动进程、不触碰任何工程。
func newAdviserDirectConversation() *Conversation {
	c := newConversation(context.Background(), "adviser-split", "mcode", true)
	c.lastID = "cmd-split"
	return c
}

func adviserTranscriptText(c *Conversation) string {
	var b strings.Builder
	for _, e := range c.entries {
		b.WriteString(e.Kind)
		b.WriteString(":")
		b.WriteString(e.Text)
		b.WriteString("\n")
	}
	return b.String()
}

func adviserAssistantText(c *Conversation) string {
	var b strings.Builder
	for _, e := range c.entries {
		if e.Kind == "assistant" {
			b.WriteString(e.Text)
		}
	}
	return b.String()
}

// assertNoGoalOfferLeak 断言聊天历史、轮询片段与终态中都没有完整或残缺的内部提议。
func assertNoGoalOfferLeak(t *testing.T, label, text string) {
	t.Helper()
	for _, bad := range []string{goalOfferMarker, "GOAL_OFFER", "```json", `"title"`, `"objective"`, `"steps"`, "SHOULD_NEVER_LEAK"} {
		if strings.Contains(text, bad) {
			t.Fatalf("%s 泄漏提议尾段片段 %q：\n%s", label, bad, text)
		}
	}
}

// feedAdviserChunks 逐段喂入并检查每个流式阶段：可见正文只能是原文的合法 UTF-8 前缀。
func feedAdviserChunks(t *testing.T, label string, c *Conversation, chunks []string) {
	t.Helper()
	for i, chunk := range chunks {
		if c.appendAdviserTextLocked(chunk) {
			t.Fatalf("%s 第 %d 段不应触发上限", label, i)
		}
		stage := fmt.Sprintf("%s 第 %d 段后", label, i)
		assertNoGoalOfferLeak(t, stage, adviserTranscriptText(c))
		got := adviserAssistantText(c)
		if len(got) > len(goalAdviserSplitBody) || got != goalAdviserSplitBody[:len(got)] || !utf8.ValidString(got) {
			t.Fatalf("%s 可见正文必须是合法 UTF-8 的原文前缀：got=%q", stage, got)
		}
	}
}

// finishAdviserDirect 结算一轮并检查终态：合法提议形成只读提议，畸形提议只给出固定说明。
func finishAdviserDirect(t *testing.T, label string, c *Conversation, wantOffer bool) *Conversation {
	t.Helper()
	if got := adviserAssistantText(c); got != goalAdviserSplitBody {
		t.Fatalf("%s 结算前可见正文不符：got=%q", label, got)
	}
	c.finishGoalOfferLocked()
	assertNoGoalOfferLeak(t, label+" 终态", adviserTranscriptText(c))
	if got := adviserAssistantText(c); got != goalAdviserSplitBody {
		t.Fatalf("%s 终态可见正文不符：got=%q", label, got)
	}
	if !wantOffer {
		if c.goalOffer != nil {
			t.Fatalf("%s 畸形提议不得产出：%+v", label, c.goalOffer)
		}
		if txt := adviserTranscriptText(c); !strings.Contains(txt, "未通过校验") {
			t.Fatalf("%s 应报告校验失败：%s", label, txt)
		}
		return c
	}
	if c.goalOffer == nil || c.goalOffer.Draft.Title != goalAdviserSplitOfferTitle || c.goalOffer.CommandID != "cmd-split" {
		t.Fatalf("%s 应产出合法提议：%+v", label, c.goalOffer)
	}
	return c
}

// TestGoalAdviserMarkerSplitCancelNoCarryover 在标记每个切点以及标记后已收到部分 JSON 时取消，
// 半截标记与缓冲绝不能写入转录，也不得夹带进下一轮。
func TestGoalAdviserMarkerSplitCancelNoCarryover(t *testing.T) {
	full := goalAdviserSplitBody + goalOfferMarker + goalAdviserSplitValidTail
	base := len(goalAdviserSplitBody)
	cancelAt := func(t *testing.T, label string, chunks []string) {
		t.Helper()
		c := newAdviserDirectConversation()
		feedAdviserChunks(t, label, c, chunks)
		c.cancelLocked(cancelConfirmedMsg)
		assertNoGoalOfferLeak(t, label+" 取消", adviserTranscriptText(c))
		if got := adviserAssistantText(c); got != goalAdviserSplitBody {
			t.Fatalf("%s 取消后可见正文不符：got=%q", label, got)
		}
		if c.offerOpen || c.adviserHold != "" || c.goalOffer != nil {
			t.Fatalf("%s 取消后提议状态必须清空：open=%v hold=%q goal=%+v", label, c.offerOpen, c.adviserHold, c.goalOffer)
		}
		c.resetOfferStateLocked()
		if c.appendAdviserTextLocked("下一轮正文") {
			t.Fatalf("%s 下一轮不应超限", label)
		}
		if got := adviserAssistantText(c); got != goalAdviserSplitBody+"下一轮正文" {
			t.Fatalf("%s 下一轮夹带了上一轮内容：got=%q", label, got)
		}
		assertNoGoalOfferLeak(t, label+" 下一轮", adviserTranscriptText(c))
	}
	for i := 0; i <= len(goalOfferMarker); i++ {
		cancelAt(t, fmt.Sprintf("标记切点%d", i), []string{full[:base+i]})
	}
	// 标记后已收到部分 JSON 时取消，缓冲同样不得进入转录或下一轮。
	cancelAt(t, "标记后部分JSON", []string{full[:len(full)-6]})
}

// TestGoalAdviserMarkerSplitEndToEnd 用现有离线 ACP 夹具走完整轮次：三段到达、两段到达与下一轮，
// 轮询每个快照与终态都不得出现标记或提议 JSON。
func TestGoalAdviserMarkerSplitEndToEnd(t *testing.T) {
	full := goalAdviserSplitBody + goalOfferMarker + goalAdviserSplitValidTail
	runes := []rune(full)
	steps := []scriptFixtureStep{
		{Chunks: []string{string(runes[:27]), string(runes[27:36]), string(runes[36:])}, DelayMS: 20},
		{Chunks: []string{goalAdviserSplitBody, goalOfferMarker + goalAdviserSplitValidTail}, DelayMS: 20},
		{Text: "下一轮普通回答。"},
	}
	o, _ := newScriptTestOwner(t, steps)
	o.EnableGoalAdviser("split-repo")

	pollIdle := func(t *testing.T, ref, label string) Snapshot {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			snap, err := o.Get(ref)
			if err != nil {
				t.Fatal(err)
			}
			assertNoGoalOfferLeak(t, label+" 轮询", allTranscriptText(snap))
			if snap.Stage == StageIdle {
				return snap
			}
			if snap.Stage == StageFailed || snap.Stage == StageCancelled || snap.Stage == StageClosed {
				t.Fatalf("%s 未正常结束：stage=%s entries=%+v", label, snap.Stage, snap.Entries)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s 等待完成超时：stage=%s", label, snap.Stage)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	s1, err := o.Send("mcode", "", "e1", "给一个商品卡方案")
	if err != nil {
		t.Fatal(err)
	}
	d1 := pollIdle(t, s1.ConversationRef, "三段到达")
	if d1.GoalOffer == nil || d1.GoalOffer.Draft.Title != goalAdviserSplitOfferTitle || d1.GoalOffer.CommandID != "e1" {
		t.Fatalf("三段到达应产出合法提议：%+v", d1.GoalOffer)
	}
	if got := assistantText(d1); got != goalAdviserSplitBody {
		t.Fatalf("三段到达可见正文不符：got=%q", got)
	}

	if _, err := o.Send("mcode", s1.ConversationRef, "e2", "再给一次"); err != nil {
		t.Fatal(err)
	}
	d2 := pollIdle(t, s1.ConversationRef, "两段到达")
	if d2.GoalOffer == nil || d2.GoalOffer.Draft.Title != goalAdviserSplitOfferTitle || d2.GoalOffer.CommandID != "e2" {
		t.Fatalf("两段到达应产出合法提议：%+v", d2.GoalOffer)
	}
	if got := assistantText(d2); got != goalAdviserSplitBody+goalAdviserSplitBody {
		t.Fatalf("两段到达可见正文不符：got=%q", got)
	}

	if _, err := o.Send("mcode", s1.ConversationRef, "e3", "继续讨论"); err != nil {
		t.Fatal(err)
	}
	d3 := pollIdle(t, s1.ConversationRef, "下一轮")
	if d3.GoalOffer != nil {
		t.Fatalf("下一轮开始后旧提议必须失效：%+v", d3.GoalOffer)
	}
	if got := assistantText(d3); got != goalAdviserSplitBody+goalAdviserSplitBody+"下一轮普通回答。" {
		t.Fatalf("下一轮夹带了提议内容：got=%q", got)
	}
	assertNoGoalOfferLeak(t, "下一轮终态", allTranscriptText(d3))
}
