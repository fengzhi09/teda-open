package tui

import (
	"encoding/json"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// budgetFake 在离线假后台上补充预算函数：报价未确认时 ui.chat.send 只返回 Budget，
// 填入确认号后才真正回复。设置只存在内存里，测试不读写任何用户配置。
type budgetFake struct {
	chatFake
	quote    uiprotocol.BudgetQuote
	quoting  bool
	quotes   int
	reject   bool
	settings uiprotocol.BudgetSettings
	getFails bool
	setErr   *uiprotocol.Problem
}

func (bf *budgetFake) routes() map[string]route {
	send := chatRoutes(&bf.chatFake)[uiprotocol.FuncChatSend]
	routes := chatRoutes(&bf.chatFake)
	routes[uiprotocol.FuncChatSend] = func(args map[string]any, base uiprotocol.Base) any {
		approval := asString(args["budget_approval"])
		switch {
		case approval != "" && bf.reject:
			return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidArgument, Message: "approval is stale"}
		case approval == "" && bf.quoting:
			bf.quotes++
			quote := bf.quote
			quote.NeedsConfirmation = true
			return uiprotocol.ChatOut{Base: base, Budget: &quote}
		}
		return send(args, base)
	}
	routes[uiprotocol.FuncBudgetGet] = func(_ map[string]any, base uiprotocol.Base) any {
		if bf.getFails {
			return &uiprotocol.Problem{Code: uiprotocol.CodeDependencyUnavailable, Message: "settings unavailable"}
		}
		return uiprotocol.BudgetOut{Base: base, Settings: bf.settings}
	}
	routes[uiprotocol.FuncBudgetSet] = func(args map[string]any, base uiprotocol.Base) any {
		if bf.setErr != nil {
			return bf.setErr
		}
		raw, _ := json.Marshal(args["settings"])
		var settings uiprotocol.BudgetSettings
		if err := json.Unmarshal(raw, &settings); err != nil || asString(args["expected_backend_instance_id"]) != "test-instance" {
			return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidArgument, Message: "bad settings"}
		}
		settings.Revision++
		bf.settings = settings
		return uiprotocol.BudgetOut{Base: base, Settings: settings}
	}
	return routes
}

func newBudgetModel(t *testing.T, bf *budgetFake) (*model, *fakeBackend) {
	t.Helper()
	client, fb := newBackend(t, bf.routes())
	m := newChatModel(client, chatCaps())
	m.width, m.height = 100, 30
	return m, fb
}

func knownBudgetQuote() uiprotocol.BudgetQuote {
	return uiprotocol.BudgetQuote{Model: "reference-model", Currency: "CNY", ApprovalID: "approval-1",
		InputTokens: 123, OutputTokens: 1024, Amount: 1266, Limit: 1000, Known: true}
}

func referenceBudgetSettings() uiprotocol.BudgetSettings {
	return uiprotocol.BudgetSettings{Enabled: true, Currency: "CNY", Model: "reference-model",
		InputRate: 300000, OutputRate: 1200000, Limit: 1000, OutputTokens: 1024, Revision: 4}
}

// budgetAsk 像用户一样输入并按 Enter，走完真实消息循环，停在后台给出的报价上。
func budgetAsk(m *model, text string) *model {
	m.chat.input.SetValue(text)
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	return runCmd(m, cmd)
}

func TestBudgetQuoteShowsReferenceEstimateAndKeepsDraftWithoutSending(t *testing.T) {
	bf := &budgetFake{chatFake: chatFake{stage: "idle"}, quote: knownBudgetQuote()}
	bf.quoting, bf.settings = true, referenceBudgetSettings()
	m, fb := newBudgetModel(t, bf)
	const text = "介绍一下你自己"
	m = budgetAsk(m, text)

	if got := fb.count(uiprotocol.FuncChatSend); got != 1 || bf.quotes != 1 || len(bf.entries) != 0 {
		t.Fatalf("待确认的报价不得发起模型请求：send=%d quotes=%d entries=%d", got, bf.quotes, len(bf.entries))
	}
	if m.chat.pending != nil || m.chat.ref != "" || m.chat.polling {
		t.Fatalf("报价阶段不得处于发送中或创建对话：pending=%v ref=%q polling=%v", m.chat.pending != nil, m.chat.ref, m.chat.polling)
	}
	if m.chat.input.Value() != text || m.mode != modeChat {
		t.Fatalf("报价阶段应保留草稿并停留在对话：input=%q mode=%v", m.chat.input.Value(), m.mode)
	}
	view := m.view()
	for _, want := range []string{"预算确认", "参考估算 ¥0.001266", "不是扣款", "输入 0.30", "输出 1.20", "每百万 Token",
		"输入 123", "预估输出 1024", "reference-model", "发送文本共 7 字", text, "Y 本次继续", "Esc 留稿"} {
		if !strings.Contains(view, want) {
			t.Fatalf("确认弹窗缺少 %q：\n%s", want, view)
		}
	}
	for _, unwanted := range []string{"正在发送", "正在回复", "已回复"} {
		if strings.Contains(view, unwanted) {
			t.Fatalf("报价阶段不得显示 %q：\n%s", unwanted, view)
		}
	}
	if fb.count(uiprotocol.FuncChatGet) != 0 {
		t.Fatalf("报价阶段不读取回复：get=%d", fb.count(uiprotocol.FuncChatGet))
	}
}

func TestBudgetApproveResendsIdenticalArgsWithOnlyApprovalFilled(t *testing.T) {
	bf := &budgetFake{chatFake: chatFake{stage: "idle"}, quote: knownBudgetQuote()}
	bf.quoting = true
	m, fb := newBudgetModel(t, bf)
	m = budgetAsk(m, "介绍一下你自己")
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m = runCmd(m, cmd)

	sent := fb.argsOf(uiprotocol.FuncChatSend)
	if len(sent) != 2 {
		t.Fatalf("确认后应原样重发一次：send=%d", len(sent))
	}
	if got := asString(sent[0]["budget_approval"]); got != "" {
		t.Fatalf("首次请求不得带确认号：%q", got)
	}
	for key, want := range sent[0] {
		if key == "request_id" { // 请求关联号每次调用都由客户端新生成
			continue
		}
		if sent[1][key] != want {
			t.Fatalf("确认重发只能新增 budget_approval，%s 由 %v 变为 %v", key, want, sent[1][key])
		}
	}
	if len(sent[1]) != len(sent[0])+1 || asString(sent[1]["budget_approval"]) != "approval-1" {
		t.Fatalf("确认重发应只多出 budget_approval=approval-1：%v", sent[1])
	}
	if m.chat.approval != nil || m.chat.pending != nil || m.chat.ref != "conv-1" || m.chat.stage != "idle" {
		t.Fatalf("确认后应按正常发送处理：approval=%v pending=%v ref=%q stage=%q",
			m.chat.approval != nil, m.chat.pending != nil, m.chat.ref, m.chat.stage)
	}
	if m.chat.input.Value() != "" || bf.sends != 1 || len(bf.entries) != 1 {
		t.Fatalf("确认后应真正发送一次并清掉已提交输入：input=%q sends=%d entries=%d", m.chat.input.Value(), bf.sends, len(bf.entries))
	}
	// 确认只生效一次：随后的 y 是普通输入字符，不再产生请求。
	m.press('y', 0)
	if fb.count(uiprotocol.FuncChatSend) != 2 || m.chat.input.Value() != "y" {
		t.Fatalf("确认不得重复发送：send=%d input=%q", fb.count(uiprotocol.FuncChatSend), m.chat.input.Value())
	}
}

func TestBudgetDeclineKeepsDraftAndLeavesNoSendingState(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{"小写 n", tea.KeyPressMsg{Code: 'n', Text: "n"}},
		{"大写 N", tea.KeyPressMsg{Code: 'N', Mod: tea.ModShift, Text: "N"}},
		{"Esc", tea.KeyPressMsg{Code: tea.KeyEsc}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bf := &budgetFake{chatFake: chatFake{stage: "idle"}, quote: knownBudgetQuote()}
			bf.quoting = true
			m, fb := newBudgetModel(t, bf)
			m = budgetAsk(m, "介绍一下你自己")
			_, cmd := m.Update(tc.key)
			if cmd != nil {
				t.Fatal("拒绝不得发起任何请求")
			}
			if m.chat.approval != nil || m.chat.pending != nil || m.chat.ref != "" || m.chat.input.Value() != "介绍一下你自己" {
				t.Fatalf("拒绝后应留稿且不在发送中：approval=%v pending=%v ref=%q input=%q",
					m.chat.approval != nil, m.chat.pending != nil, m.chat.ref, m.chat.input.Value())
			}
			view := m.view()
			if strings.Contains(view, "预算确认") || strings.Contains(view, "正在发送") || !strings.Contains(view, "草稿已保留") {
				t.Fatalf("拒绝后应回到对话并说明草稿已保留：\n%s", view)
			}
			if fb.count(uiprotocol.FuncChatSend) != 1 || len(bf.entries) != 0 {
				t.Fatalf("拒绝不得发送：send=%d entries=%d", fb.count(uiprotocol.FuncChatSend), len(bf.entries))
			}
			// 拒绝后再按 Enter：重新请求报价，而不是沿用旧确认号。
			m = budgetAsk(m, "介绍一下你自己")
			if fb.count(uiprotocol.FuncChatSend) != 2 || m.chat.approval == nil || bf.quotes != 2 {
				t.Fatalf("再次 Enter 应重新报价：send=%d quotes=%d approval=%v",
					fb.count(uiprotocol.FuncChatSend), bf.quotes, m.chat.approval != nil)
			}
		})
	}
}

func TestBudgetWaitIgnoresEnterTabLettersAndPaste(t *testing.T) {
	bf := &budgetFake{chatFake: chatFake{stage: "idle"}, quote: knownBudgetQuote()}
	bf.quoting = true
	m, fb := newBudgetModel(t, bf)
	const text = "介绍一下你自己"
	m = budgetAsk(m, text)
	for _, key := range []tea.KeyPressMsg{
		{Code: tea.KeyEnter}, {Code: tea.KeyTab}, {Code: 'a', Text: "a"}, {Code: tea.KeyTab, Mod: tea.ModShift},
		{Code: '4', Text: "4"}, {Code: 'f', Text: "f"}, {Code: tea.KeySpace, Text: " "}, {Code: tea.KeyBackspace},
		{Code: 'r', Mod: tea.ModCtrl | tea.ModShift}, {Code: 'Y', Mod: tea.ModCtrl, Text: "Y"},
	} {
		if _, cmd := m.Update(key); cmd != nil {
			t.Fatalf("等待确认时 %s 不得发起请求", key.String())
		}
	}
	for _, pasted := range []string{"y", "Y\n", "n", "\x1b", text} {
		next, cmd := m.Update(tea.PasteMsg{Content: pasted})
		m = next.(*model)
		if cmd != nil {
			t.Fatalf("等待确认时粘贴 %q 不得发起请求", pasted)
		}
	}
	if m.chat.input.Value() != text || m.chat.approval == nil || m.mode != modeChat {
		t.Fatalf("等待确认时其它按键与粘贴不得改草稿或离开弹窗：input=%q approval=%v mode=%v",
			m.chat.input.Value(), m.chat.approval != nil, m.mode)
	}
	if got := fb.count(uiprotocol.FuncChatSend); got != 1 || len(bf.entries) != 0 {
		t.Fatalf("粘贴与其它按键不得确认或发送：send=%d entries=%d", got, len(bf.entries))
	}
	// 明确按 y 才继续，且只发送一次。
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'Y', Mod: tea.ModShift, Text: "Y"})
	m = runCmd(m, cmd)
	if fb.count(uiprotocol.FuncChatSend) != 2 || m.chat.ref != "conv-1" {
		t.Fatalf("大写 Y 也应只确认一次：send=%d ref=%q", fb.count(uiprotocol.FuncChatSend), m.chat.ref)
	}
}

func TestBudgetWaitKeepsOtherChatKeys(t *testing.T) {
	newWaiting := func(t *testing.T) (*model, *fakeBackend, *budgetFake) {
		t.Helper()
		bf := &budgetFake{chatFake: chatFake{stage: "idle"}, quote: knownBudgetQuote()}
		bf.quoting = true
		m, fb := newBudgetModel(t, bf)
		return budgetAsk(m, "介绍一下你自己"), fb, bf
	}

	t.Run("帮助不代替确认", func(t *testing.T) {
		m, fb, _ := newWaiting(t)
		m = m.key(tea.KeyF1)
		if !strings.Contains(m.view(), "TEDA 使用说明") || m.chat.approval == nil {
			t.Fatalf("F1 应照常打开帮助并保留待确认报价：\n%s", m.view())
		}
		if _, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"}); cmd != nil || fb.count(uiprotocol.FuncChatSend) != 1 {
			t.Fatalf("帮助打开时 y 不得确认发送：send=%d", fb.count(uiprotocol.FuncChatSend))
		}
		m = m.key(tea.KeyF1)
		if !strings.Contains(m.view(), "预算确认") {
			t.Fatalf("收起帮助后应回到确认弹窗：\n%s", m.view())
		}
		if _, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc}); cmd != nil || m.chat.approval != nil {
			t.Fatal("Esc 应拒绝并保留草稿")
		}
	})

	t.Run("新对话让旧报价失效", func(t *testing.T) {
		m, fb, bf := newWaiting(t)
		_, cmd := m.Update(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
		m = runCmd(m, cmd)
		if m.chat.approval != nil || m.chat.input.Value() != "介绍一下你自己" || fb.count(uiprotocol.FuncChatSend) != 1 {
			t.Fatalf("Ctrl+N 应照常新建对话并丢弃旧报价：approval=%v input=%q", m.chat.approval != nil, m.chat.input.Value())
		}
		m = budgetAsk(m, "介绍一下你自己")
		if bf.quotes != 2 || m.chat.approval == nil {
			t.Fatalf("新对话中 Enter 应重新报价：quotes=%d", bf.quotes)
		}
	})

	t.Run("重读回复不打断待确认报价", func(t *testing.T) {
		m, fb, bf := newWaiting(t)
		bf.entries = []uiprotocol.ChatEntry{{Seq: 1, Kind: "user", Text: "上一轮"}}
		m.chat.ref = "conv-1"
		m.chat.approval = nil
		m = budgetAsk(m, "接着问")
		before := fb.count(uiprotocol.FuncChatSend)
		_, cmd := m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
		m = runCmd(m, cmd)
		if fb.count(uiprotocol.FuncChatGet) != 1 || m.chat.approval == nil || m.chat.polling {
			t.Fatalf("Ctrl+R 应照常只读一次并保留待确认报价：get=%d approval=%v polling=%v",
				fb.count(uiprotocol.FuncChatGet), m.chat.approval != nil, m.chat.polling)
		}
		if fb.count(uiprotocol.FuncChatSend) != before {
			t.Fatalf("重读不得重发：send=%d", fb.count(uiprotocol.FuncChatSend))
		}
	})

	t.Run("Ctrl+C 仍然退出", func(t *testing.T) {
		m, _, _ := newWaiting(t)
		if _, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); cmd == nil || !m.closing {
			t.Fatal("等待确认时 Ctrl+C 应退出")
		}
	})
}

func TestBudgetUnknownPriceIsShownAsUnknownNeverAsZero(t *testing.T) {
	for _, tc := range []struct {
		name     string
		quote    uiprotocol.BudgetQuote
		settings uiprotocol.BudgetSettings
		missing  []string
	}{
		{"单价未填", uiprotocol.BudgetQuote{Model: "reference-model", Currency: "CNY", Reason: "missing_price", ApprovalID: "a1",
			InputTokens: 12, OutputTokens: 1024, Known: false},
			uiprotocol.BudgetSettings{Enabled: true, Currency: "CNY", Model: "reference-model", OutputTokens: 1024},
			[]string{"输入单价未填", "输出单价未填", "缺少参考单价"}},
		{"仅有输入单价", uiprotocol.BudgetQuote{Currency: "USD", ApprovalID: "a2", InputTokens: 12, OutputTokens: 1024, Known: false},
			uiprotocol.BudgetSettings{Enabled: true, Currency: "USD", InputRate: 1500000, OutputTokens: 1024},
			[]string{"输出单价未填", "参考模型未填"}},
		{"声称已知却是零金额", uiprotocol.BudgetQuote{Currency: "CNY", ApprovalID: "a3", InputTokens: 12, OutputTokens: 1024, Amount: 0, Known: true},
			referenceBudgetSettings(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bf := &budgetFake{chatFake: chatFake{stage: "idle"}, quote: tc.quote, settings: tc.settings}
			bf.quoting = true
			m, _ := newBudgetModel(t, bf)
			m = budgetAsk(m, "你好")
			view := m.view()
			if !strings.Contains(view, "金额未知") || strings.Contains(view, "¥0.00") || strings.Contains(view, "$0.00") ||
				strings.Contains(view, "参考估算") {
				t.Fatalf("价格未知时必须显示未知且不得估成零：\n%s", view)
			}
			for _, want := range append([]string{"输入 12", "预估输出 1024", "需你本次确认"}, tc.missing...) {
				if !strings.Contains(view, want) {
					t.Fatalf("未知报价缺少 %q：\n%s", want, view)
				}
			}
		})
	}
}

func TestBudgetApprovalFailureKeepsDraftAndRequotesOnEnter(t *testing.T) {
	bf := &budgetFake{chatFake: chatFake{stage: "idle"}, quote: knownBudgetQuote(), reject: true}
	bf.quoting = true
	m, fb := newBudgetModel(t, bf)
	m = budgetAsk(m, "介绍一下你自己")
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m = runCmd(m, cmd)

	sent := fb.argsOf(uiprotocol.FuncChatSend)
	if len(sent) != 2 || m.chat.pending != nil || m.chat.approval != nil || m.chat.ref != "" {
		t.Fatalf("确认被拒后应结束在途且不创建对话：send=%d pending=%v approval=%v ref=%q",
			len(sent), m.chat.pending != nil, m.chat.approval != nil, m.chat.ref)
	}
	status := m.chatStatus()
	if m.chat.input.Value() != "介绍一下你自己" || !strings.Contains(status, "确认后的发送未完成") ||
		!strings.Contains(status, "未自动重发") || strings.Contains(m.view(), "正在发送") {
		t.Fatalf("确认被拒后应留稿、说明未完成且不在发送中：input=%q status=%q", m.chat.input.Value(), status)
	}
	// 再次 Enter 沿用原编号重新报价，不带旧确认号；后台可返回新报价或原收据。
	m = budgetAsk(m, "介绍一下你自己")
	sent = fb.argsOf(uiprotocol.FuncChatSend)
	if len(sent) != 3 || asString(sent[2]["budget_approval"]) != "" ||
		asString(sent[2]["command_id"]) != asString(sent[1]["command_id"]) || m.chat.approval == nil {
		t.Fatalf("被拒后 Enter 应同编号重新报价：%v approval=%v", sent, m.chat.approval != nil)
	}
}

func TestBudgetStaleQuoteDoesNotOpenDialog(t *testing.T) {
	bf := &budgetFake{chatFake: chatFake{stage: "idle"}, quote: knownBudgetQuote()}
	bf.quoting = true
	m, _ := newBudgetModel(t, bf)
	m.chat.input.SetValue("旧对话的一轮")
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	gen := m.chat.gen
	_, end := m.Update(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	m = runCmd(m, end)
	m.chat.input.SetValue("新对话的草稿")
	m.Update(cmd()) // 请求已被取消，回执无效
	quote := knownBudgetQuote()
	quote.NeedsConfirmation = true
	m.Update(chatMsg{gen: gen, kind: "send", out: uiprotocol.ChatOut{Budget: &quote}}) // 服务端已给出报价，回执迟到
	if m.chat.approval != nil || strings.Contains(m.view(), "预算确认") || m.chat.input.Value() != "新对话的草稿" {
		t.Fatalf("旧代次的报价不得打开弹窗或覆盖新草稿：approval=%v input=%q", m.chat.approval != nil, m.chat.input.Value())
	}
}

func TestBudgetOffByDefaultNeverCallsBudgetFunctions(t *testing.T) {
	m, fb, _ := newChatTestModel(t)
	for _, text := range []string{"介绍一下你自己", "我该如何开始"} {
		m.chat.input.SetValue(text)
		_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = runCmd(m, cmd)
	}
	view := m.view()
	if fb.count(uiprotocol.FuncChatSend) != 2 || !strings.Contains(view, "回复：我该如何开始") {
		t.Fatalf("未开启预算时发送流程应保持原样：send=%d\n%s", fb.count(uiprotocol.FuncChatSend), view)
	}
	if fb.count(uiprotocol.FuncBudgetGet) != 0 || fb.count(uiprotocol.FuncBudgetSet) != 0 {
		t.Fatalf("未开启预算不得调用预算函数：get=%d set=%d", fb.count(uiprotocol.FuncBudgetGet), fb.count(uiprotocol.FuncBudgetSet))
	}
	if strings.Contains(view, "预算确认") || m.chat.approval != nil {
		t.Fatalf("未开启预算不得出现确认弹窗：\n%s", view)
	}
}

func TestBudgetUnknownPriceDedupesBackendReasonAndFits50x20(t *testing.T) {
	const backendReason = "参考模型或单价未填写，价格未知；本次必须确认，仅估算可见输入，非实际扣款。"

	t.Run("读到设置时不重复复制后台长理由", func(t *testing.T) {
		bf := &budgetFake{
			chatFake: chatFake{stage: "idle"},
			quoting:  true,
			quote: uiprotocol.BudgetQuote{
				Currency: "USD", Reason: backendReason, ApprovalID: "a-verbose",
				InputTokens: 18, OutputTokens: 1024, Known: false,
			},
			settings: uiprotocol.BudgetSettings{Enabled: true, Currency: "USD", OutputTokens: 1024, Revision: 1},
		}
		m, _ := newBudgetModel(t, bf)
		m.Update(tea.WindowSizeMsg{Width: 50, Height: 20})
		m = budgetAsk(m, "请帮我核对这一段")
		view := m.view()
		unwrapped := ""
		for _, line := range strings.Split(view, "\n") {
			unwrapped += strings.TrimSpace(line)
		}
		for _, want := range []string{"金额未知", "输入单价未填", "输出单价未填", "参考模型未填", "Y 本次继续", "N"} {
			if !strings.Contains(unwrapped, want) {
				t.Fatalf("50x20 缺价弹窗应显示 %q：\n%s", want, view)
			}
		}
		if strings.Contains(unwrapped, "参考模型或单价未填写") || strings.Contains(unwrapped, "原因：") {
			t.Fatalf("已逐项列出缺项时不应重复复制后台长理由：\n%s", view)
		}
	})

	t.Run("读不到设置时只转述一次后台理由", func(t *testing.T) {
		bf := &budgetFake{
			chatFake: chatFake{stage: "idle"},
			quoting:  true,
			getFails: true,
			quote: uiprotocol.BudgetQuote{
				Currency: "USD", Reason: backendReason, ApprovalID: "a-getfail",
				InputTokens: 18, OutputTokens: 1024, Known: false,
			},
		}
		m, _ := newBudgetModel(t, bf)
		m.Update(tea.WindowSizeMsg{Width: 50, Height: 20})
		m = budgetAsk(m, "请帮我核对这一段")
		view := m.view()
		if strings.Count(view, "参考模型或单价未填写") != 1 {
			t.Fatalf("读不到设置时后台理由应只显示一次：\n%s", view)
		}
		if strings.Contains(view, "原因：") {
			t.Fatalf("未知报价不应再重复原因行：\n%s", view)
		}
		for _, want := range []string{"金额未知", "Y 本次继续", "N"} {
			if !strings.Contains(view, want) {
				t.Fatalf("50x20 缺价弹窗应显示 %q：\n%s", want, view)
			}
		}
	})
}

func TestBudgetConfirmWithMultilineDraftPreservesWhitespaceAndFits50x20(t *testing.T) {
	bf := &budgetFake{chatFake: chatFake{stage: "idle"}, quote: knownBudgetQuote(), quoting: true, settings: referenceBudgetSettings()}
	m, fb := newBudgetModel(t, bf)
	m.Update(tea.WindowSizeMsg{Width: 50, Height: 20})
	const draft = "  第一行\n\n\t第二行  "
	m = m.paste(draft)
	_, cmd := m.handleChatKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = runCmd(m, cmd)

	view := m.view()
	if got := len(strings.Split(view, "\n")); got != 19 {
		t.Fatalf("50x20 确认视图应为 19 行，实际 %d 行", got)
	}
	for _, want := range []string{"预算确认", "参考估算 ¥0.001266", "Y 本次继续", "N"} {
		if !strings.Contains(view, want) {
			t.Fatalf("50x20 确认视图应可见 %q：\n%s", want, view)
		}
	}
	// 等待确认期间 Ctrl+J、Shift+Enter 与粘贴不得修改冻结的多行草稿。
	for _, key := range []tea.KeyPressMsg{
		{Code: 'j', Mod: tea.ModCtrl},
		{Code: tea.KeyEnter, Mod: tea.ModShift},
	} {
		if _, again := m.Update(key); again != nil {
			t.Fatalf("确认等待期间 %s 不得触发命令", key.String())
		}
	}
	m = m.paste("\n不应写入")
	if m.chat.input.Value() != draft || m.chat.approval == nil {
		t.Fatalf("确认等待期间应冻结多行草稿：got=%q approval=%v", m.chat.input.Value(), m.chat.approval != nil)
	}
	x, y := chatCursor(t, m)
	if x < 2 || x >= 50 || y < 1 || y > m.listHeight() {
		t.Fatalf("冻结多行草稿光标应在输入区内，实际 x%d y%d", x, y)
	}
	_, cmd = m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m = runCmd(m, cmd)
	sent := fb.argsOf(uiprotocol.FuncChatSend)
	if len(sent) != 2 || asString(sent[1]["text"]) != draft || asString(sent[1]["budget_approval"]) != "approval-1" {
		t.Fatalf("确认后应原样发送多行空白原稿：%v", sent)
	}
	if m.chat.input.Value() != "" {
		t.Fatalf("发送完成后应清空已提交草稿：%q", m.chat.input.Value())
	}
}
