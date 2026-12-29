package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func TestTaskBudgetPrefsF4TabLoadEditSaveAndScopeSeparation(t *testing.T) {
	var savedArgs uiprotocol.TaskBudgetPrefsSetArgs
	fc := &fakeTaskBudgetCaller{
		handler: func(fn string, args any, out any) error {
			switch fn {
			case uiprotocol.FuncTaskBudgetPrefsGet:
				resp := uiprotocol.TaskBudgetPrefsOut{
					Base:                   uiprotocol.Base{InstanceID: "inst-a"},
					ReferenceOnly:          true,
					AutoCharge:             false,
					SeparateFromSingleTurn: true,
					PricingModel:           "sample-model",
					Gaps:                   []string{"missing_output_price"},
					Prefs: uiprotocol.TaskBudgetPrefs{
						Enabled:                 false,
						CostEnabled:             false,
						SmallAmountExempt:       false,
						Currency:                "USD",
						SmallAmountLimitMicros:  0,
						CallTimeoutMs:           0,
						IdleTimeoutMs:           0,
						MaxCumulativeMs:         0,
						StopInFlightOnTimeLimit: false,
						Revision:                3,
					},
				}
				mustAssignJSON(t, resp, out)
				return nil
			case uiprotocol.FuncTaskBudgetPrefsSet:
				savedArgs = args.(uiprotocol.TaskBudgetPrefsSetArgs)
				resp := uiprotocol.TaskBudgetPrefsOut{
					Base:                   uiprotocol.Base{InstanceID: "inst-a"},
					ReferenceOnly:          true,
					AutoCharge:             false,
					SeparateFromSingleTurn: true,
					Prefs:                  savedArgs.Prefs,
				}
				resp.Prefs.Revision = savedArgs.Prefs.Revision + 1
				mustAssignJSON(t, resp, out)
				return nil
			}
			return nil
		},
	}

	caps := uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{InstanceID: "inst-a"}}
	m := newModel(fc, "", caps)
	m.mode = modeChat
	m.chat = newChatState(caps)
	m.width, m.height = 90, 28

	// 打开 F4：默认进入单轮预算设置页签，不影响原有单轮预算体验。
	m.openBudgetSettings()
	if m.mode != modeBudget || m.taskBudget.prefs.active {
		t.Fatal("F4 默认应进入单轮对话预算设置页签")
	}

	// 按 F5 切换到受管任务默认预算偏好，自动触发 ui.task_budget.prefs_get
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyF5})
	if !m.taskBudget.prefs.active {
		t.Fatal("按 F5 应切换到受管任务默认预算页签")
	}
	if cmd == nil {
		t.Fatal("首次切入受管任务偏好页签应加载 ui.task_budget.prefs_get")
	}
	m.Update(cmd())
	if !m.taskBudget.prefs.loaded {
		t.Fatal("prefs_get 完成后应标记 loaded=true")
	}

	body, _ := m.renderBudgetBody()
	for _, want := range []string{"受管后台任务全局默认偏好", "与 F4 单轮对话预算独立", "非扣款或真实账单", "sample-model", "missing_output_price", "到时硬停在途步骤"} {
		if !strings.Contains(body, want) {
			t.Fatalf("受管任务偏好视图缺少 %q:\n%s", want, body)
		}
	}

	// 开启受管任务预算提醒、参考费用提醒、小额免提醒，并填写阈值与硬停开关
	m.Update(tea.KeyPressMsg{Code: ' '}) // field 0: Enabled = true
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: ' '}) // field 1: CostEnabled = true
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: ' '}) // field 2: SmallAmountExempt = true
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: ' '}) // field 3: Currency -> CNY
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.taskBudget.prefs.inputs[0].SetValue("0.50") // field 4: SmallAmountLimitMicros
	m.taskBudget.prefs.inputs[1].SetValue("45")   // field 5: CallTimeoutMs = 45000
	m.taskBudget.prefs.inputs[2].SetValue("120")  // field 6: IdleTimeoutMs = 120000
	m.taskBudget.prefs.inputs[3].SetValue("30")   // field 7: MaxCumulativeMs = 1800000
	m.taskBudget.prefs.field = tbPrefsFieldHardStop
	m.Update(tea.KeyPressMsg{Code: ' '}) // field 8: StopInFlightOnTimeLimit = true

	// Ctrl+S 保存
	_, cmd = m.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	if cmd == nil {
		t.Fatal("按 Ctrl+S 应触发 ui.task_budget.prefs_set")
	}
	m.Update(cmd())

	if savedArgs.ExpectedBackendInstanceID != "inst-a" {
		t.Fatalf("保存必须携带实例标识：got=%q", savedArgs.ExpectedBackendInstanceID)
	}
	if !savedArgs.Prefs.Enabled || !savedArgs.Prefs.CostEnabled || !savedArgs.Prefs.SmallAmountExempt || !savedArgs.Prefs.StopInFlightOnTimeLimit {
		t.Fatalf("保存的开关字段不符合预期：%+v", savedArgs.Prefs)
	}
	if savedArgs.Prefs.Currency != "CNY" || savedArgs.Prefs.SmallAmountLimitMicros != 500_000 {
		t.Fatalf("保存的币种或小额阈值不符合预期：%+v", savedArgs.Prefs)
	}
	if savedArgs.Prefs.CallTimeoutMs != 45_000 || savedArgs.Prefs.IdleTimeoutMs != 120_000 || savedArgs.Prefs.MaxCumulativeMs != 1_800_000 {
		t.Fatalf("保存的时间阈值不符合预期：%+v", savedArgs.Prefs)
	}
	if savedArgs.Prefs.Revision != 3 {
		t.Fatalf("保存必须携带原乐观修订 3，实际=%d", savedArgs.Prefs.Revision)
	}
	if m.taskBudget.prefs.saved.Revision != 4 {
		t.Fatalf("保存后应更新本地修订为 4，实际=%d", m.taskBudget.prefs.saved.Revision)
	}
}
