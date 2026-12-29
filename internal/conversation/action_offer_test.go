package conversation

import (
	"errors"
	"strings"
	"testing"

	"teda/internal/interaction"
)

func TestActionOfferPromptSanitizationAndDraftQuestionIsolation(t *testing.T) {
	// supportsDraftQuestion=false 时不得注入 draftQuestionMarker。
	if strings.Contains(adviserActionOfferContext(false), draftQuestionMarker) {
		t.Fatal("未启用草稿提问时，动作提示词不得包含 draftQuestionMarker")
	}
	if !strings.Contains(adviserActionOfferContext(true), draftQuestionMarker) {
		t.Fatal("启用草稿提问时，动作提示词应指明用 draftQuestionMarker 澄清")
	}

	actCtx := &AdviserActionContext{
		WorkspaceID:     "ws-secret-internal-id",
		ExplicitGoalID:  "goal-internal-999",
		ActiveGoalCount: 1,
		GoalSelected:    true,
		GoalID:          "goal-internal-999",
		GoalRevision:    7,
		GoalTitle:       "商品库存巡检",
		Drivers: []AdviserActionDriverSnapshot{
			{
				ID:         "drv-internal-browser-id",
				Kind:       "browser",
				Version:    "9.9.9-internal",
				InstanceID: "drv-inst-secret-888",
				Title:      "受控浏览器驱动",
				Actions:    []string{"read", "click", "input"},
				Scopes:     []string{"observe", "interact"},
				Enabled:    true,
				Available:  true,
			},
		},
		Grants: []AdviserActionGrantSnapshot{
			{
				GrantID:       "grt-secret-777",
				GoalID:        "goal-internal-999",
				GoalRevision:  7,
				DriverID:      "drv-internal-browser-id",
				DriverVersion: "9.9.9-internal",
				Scopes:        []string{"observe"},
				Status:        string(interaction.GrantActive),
				AllowedTargets: []interaction.TargetScopeRule{
					{Kind: interaction.TargetSite, SiteOrigin: "http://127.0.0.1:18080", PathPrefix: "/card"},
					{Kind: interaction.TargetWindow, AppID: "org.teda.draft", ProcessID: 54321, WindowID: "0xdeadbeef", WindowTitlePrefix: "草稿A"},
					{Kind: interaction.TargetWindow, AppID: "org.teda.draft", ProcessID: 54322, WindowID: "0xcafebabe", WindowTitlePrefix: "草稿B"},
				},
			},
		},
	}

	formatted := formatAdviserActionContext(actCtx)
	for _, want := range []string{
		"受控浏览器驱动", "商品库存巡检", "http://127.0.0.1:18080", "/card",
		"org.teda.draft", "草稿A", "草稿B", "存在多个已授权窗口",
	} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("脱敏工具明细缺少 %q：\n%s", want, formatted)
		}
	}
	// 严禁把任何内部 ID、驱动编号/版本/实例、授权 ID、原生窗口 ID 或 PID 喂给模型。
	for _, secret := range []string{
		"ws-secret-internal-id", "goal-internal-999", "drv-internal-browser-id",
		"9.9.9-internal", "drv-inst-secret-888", "grt-secret-777",
		"0xdeadbeef", "0xcafebabe", "54321", "54322",
	} {
		if strings.Contains(formatted, secret) {
			t.Fatalf("工具明细提示词泄露了内部标识 %q：\n%s", secret, formatted)
		}
	}
}

func TestActionOfferLifecycleDedupMutexAndConsumption(t *testing.T) {
	buJSON := `{"requirement":"去页面读取库存","title":"读取商品卡库存","target":{"kind":"site","url":"http://127.0.0.1:18080/card"},"action":"read","control":{"control_id":"stock","role":"text","label":"库存"},"params":{"attribute":"text"},"expected":{"summary":"读取库存数值"}}`
	dqJSON := `{"kind":"single","prompt":"请选择要查看的目标窗口","purpose":"当前存在多个可选桌面窗口，需确认具体窗口","options":[{"id":"win_a","label":"草稿窗口A"},{"id":"win_b","label":"草稿窗口B"}]}`
	cuJSON := `{"requirement":"查看草稿窗口A的标题","target":{"kind":"window","app_id":"org.teda.draft","window_title":"草稿窗口A"},"action":"read","control":{"control_id":"window_title","role":"label","label":"窗口标题"},"expected":{"summary":"只读查看已授权窗口标题"}}`
	goalJSON := `{"title":"实现库存导出","objective":"补齐导出接口","dimensions":{"deliverable":"code_patch","intent":"modify_code"}}`

	steps := []scriptFixtureStep{
		// 1. BU 动作提议（跨块切分）
		{Chunks: []string{
			"已为你准备只读读取商品卡库存的受控动作提议，确认前不会访问该地址。\n【TEDA_",
			"ACTION_OFFER】\n```json\n" + buJSON[:45],
			buJSON[45:] + "\n```\n",
		}},
		// 2. 窗口有歧义时优先发起结构化澄清（DraftQuestion）
		{Text: "当前存在多个已授权窗口，请先选择具体窗口。\n" + draftQuestionMarker + "\n```json\n" + dqJSON + "\n```\n"},
		// 3. 用户回答澄清后，同一顾问输出 CU 动作提议
		{Text: "好的，已为你起草查看草稿窗口A标题的只读动作提议。\n" + actionOfferMarker + "\n```json\n" + cuJSON + "\n```\n"},
		// 4. 切回编程 GoalOffer（与 ActionOffer 互斥，旧 ActionOffer 立即失效）
		{Text: "好的，改为整理正式编程目标方案。\n" + goalOfferMarker + "\n```json\n" + goalJSON + "\n```\n"},
		// 5. 普通问答（不产出任何提议）
		{Text: "好的，先只做普通说明，不发起任何提案或目标。"},
	}

	o, logPath := newScriptTestOwner(t, steps)
	o.EnableGoalAdviser("shop-repo")

	actCtx := &AdviserActionContext{
		WorkspaceID:     "ws-shop",
		ActiveGoalCount: 1,
		GoalSelected:    true,
		GoalID:          "goal-1",
		GoalRevision:    1,
		GoalTitle:       "库存巡检",
		Drivers: []AdviserActionDriverSnapshot{
			{ID: "bu-1", Kind: "browser", Version: "1.0", InstanceID: "bi-1", Title: "浏览器", Actions: []string{"read"}, Scopes: []string{"observe"}, Enabled: true, Available: true},
		},
	}

	// 第 1 轮：BU 动作提议
	s1, err := o.SendWithOptions("mcode", "", "c1", "帮我去 http://127.0.0.1:18080/card 读库存", SendOptions{
		SupportsDraftQuestion: true,
		GoalID:                "goal-1",
		ActionContext:         actCtx,
	})
	if err != nil {
		t.Fatal(err)
	}
	convRef := s1.ConversationRef
	d1 := waitStage(t, o, convRef, StageIdle)
	if d1.ActionOffer == nil || d1.GoalOffer != nil || d1.DraftQuestion != nil {
		t.Fatalf("第 1 轮应只产出 ActionOffer：action=%+v goal=%+v dq=%+v", d1.ActionOffer, d1.GoalOffer, d1.DraftQuestion)
	}
	oid1 := d1.ActionOffer.OfferID
	if oid1 == "" || d1.ActionOffer.CommandID != "c1" || d1.ActionOffer.Context == nil || d1.ActionOffer.Context.GoalID != "goal-1" {
		t.Fatalf("第 1 轮 ActionOffer 绑定信息不符：%+v", d1.ActionOffer)
	}
	if txt := allTranscriptText(d1); strings.Contains(txt, actionOfferMarker) || strings.Contains(txt, `"requirement"`) {
		t.Fatalf("转录不得泄漏动作协议尾段：\n%s", txt)
	}

	// 丢回执去重：相同 command_id 与参数重放不得二次调用模型，返回同一 OfferID。
	dup, err := o.SendWithOptions("mcode", convRef, "c1", "帮我去 http://127.0.0.1:18080/card 读库存", SendOptions{
		SupportsDraftQuestion: true,
		GoalID:                "goal-1",
		ActionContext:         actCtx,
	})
	if err != nil || dup.ActionOffer == nil || dup.ActionOffer.OfferID != oid1 {
		t.Fatalf("丢回执重试应幂等返回同一 ActionOffer：err=%v got=%+v", err, dup.ActionOffer)
	}
	// 同 command_id 换 GoalID 或换文本必须报 ErrConflict。
	if _, err := o.SendWithOptions("mcode", convRef, "c1", "帮我去 http://127.0.0.1:18080/card 读库存", SendOptions{
		SupportsDraftQuestion: true,
		GoalID:                "goal-2",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("同 command_id 换 goal_id 应报 ErrConflict，实际 %v", err)
	}

	// CurrentActionOffer / CurrentActionOfferSnapshot / ConsumeActionOffer 一次性核验与防重放。
	if cur, ok := o.CurrentActionOffer(convRef, oid1); !ok || cur.OfferID != oid1 {
		t.Fatalf("CurrentActionOffer 应命中 %q", oid1)
	}
	if snap, ok := o.CurrentActionOfferSnapshot(convRef, "c1", oid1); !ok || snap.ActionOffer == nil || snap.ActionOffer.OfferID != oid1 || snap.LastCommandID != "c1" {
		t.Fatalf("CurrentActionOfferSnapshot 应返回一致快照：ok=%v snap=%+v", ok, snap)
	}
	if _, ok := o.CurrentActionOfferSnapshot(convRef, "wrong-cmd", oid1); ok {
		t.Fatal("错误 command_id 时 CurrentActionOfferSnapshot 不得命中")
	}
	if _, ok := o.ConsumeActionOffer(convRef, "wrong-cmd", oid1); ok {
		t.Fatal("错误 command_id 不得消费 ActionOffer")
	}
	if consumed, ok := o.ConsumeActionOffer(convRef, "c1", oid1); !ok || consumed.OfferID != oid1 {
		t.Fatalf("ConsumeActionOffer 应成功消费一次：%v %+v", ok, consumed)
	}
	if _, ok := o.CurrentActionOfferSnapshot(convRef, "c1", oid1); ok {
		t.Fatal("已消费的 ActionOffer 不得再被 CurrentActionOfferSnapshot 命中")
	}
	if _, ok := o.ConsumeActionOffer(convRef, "c1", oid1); ok {
		t.Fatal("已消费的 ActionOffer 不得重放")
	}

	// 第 2 轮：多窗口发起澄清（DraftQuestion）
	if _, err := o.SendWithOptions("mcode", convRef, "c2", "查看当前授权窗口标题", SendOptions{
		SupportsDraftQuestion: true,
		GoalID:                "goal-1",
		ActionContext:         actCtx,
	}); err != nil {
		t.Fatal(err)
	}
	d2 := waitStage(t, o, convRef, StageIdle)
	if d2.DraftQuestion == nil || d2.ActionOffer != nil || d2.GoalOffer != nil {
		t.Fatalf("多窗口澄清轮次应只产出 DraftQuestion：dq=%+v act=%+v goal=%+v", d2.DraftQuestion, d2.ActionOffer, d2.GoalOffer)
	}

	// 第 3 轮：回答澄清后产出 CU ActionOffer
	if _, err := o.SendWithOptions("mcode", convRef, "c3", "", SendOptions{
		SupportsDraftQuestion: true,
		GoalID:                "goal-1",
		ActionContext:         actCtx,
		DraftAnswer: &DraftAnswer{
			QuestionID:       d2.DraftQuestion.Question.ID,
			QuestionRevision: d2.DraftQuestion.Question.QuestionRevision,
			OptionIDs:        []string{"win_a"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	d3 := waitStage(t, o, convRef, StageIdle)
	if d3.ActionOffer == nil || d3.DraftQuestion != nil || d3.GoalOffer != nil {
		t.Fatalf("澄清后应只产出 CU ActionOffer：act=%+v dq=%+v goal=%+v", d3.ActionOffer, d3.DraftQuestion, d3.GoalOffer)
	}
	if d3.ActionOffer.Target.Kind != interaction.TargetWindow || d3.ActionOffer.Target.WindowID != "" {
		t.Fatalf("CU 提议不得将模糊标题充当 WindowID：%+v", d3.ActionOffer.Target)
	}
	oid3 := d3.ActionOffer.OfferID

	// 第 4 轮：切换编程 GoalOffer，旧 ActionOffer 立即失效
	if _, err := o.SendWithOptions("mcode", convRef, "c4", "帮我实现库存导出代码", SendOptions{SupportsDraftQuestion: true}); err != nil {
		t.Fatal(err)
	}
	d4 := waitStage(t, o, convRef, StageIdle)
	if d4.GoalOffer == nil || d4.ActionOffer != nil {
		t.Fatalf("编程轮次应产出 GoalOffer 并清空 ActionOffer：goal=%+v act=%+v", d4.GoalOffer, d4.ActionOffer)
	}
	if _, ok := o.CurrentActionOffer(convRef, oid3); ok {
		t.Fatal("新轮次之后旧 ActionOffer 必须失效")
	}

	// 第 5 轮：普通问答不受影响
	if _, err := o.SendWithOptions("mcode", convRef, "c5", "解释一下只读权限", SendOptions{SupportsDraftQuestion: true}); err != nil {
		t.Fatal(err)
	}
	d5 := waitStage(t, o, convRef, StageIdle)
	if d5.GoalOffer != nil || d5.ActionOffer != nil || d5.DraftQuestion != nil {
		t.Fatalf("普通问答不得产出任何结构化提议：%+v", d5)
	}

	prompts := readPromptLog(t, logPath)
	if len(prompts) != 5 {
		t.Fatalf("5 轮对话含 1 次去重重放，模型调用次数应为 5，实际 %d", len(prompts))
	}
	if !strings.Contains(prompts[0].Text, actionOfferMarker) || !strings.Contains(prompts[0].Text, "库存巡检") {
		t.Fatalf("首轮提示词应包含受控动作说明与脱敏工具上下文：%s", prompts[0].Text)
	}
	if strings.Contains(prompts[0].Text, "ws-shop") || strings.Contains(prompts[0].Text, "goal-1") || strings.Contains(prompts[0].Text, "bi-1") {
		t.Fatalf("提示词不得泄露内部标识：%s", prompts[0].Text)
	}
}
