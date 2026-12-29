package desktop

import (
	"fmt"
	"strings"
	"time"

	"teda/internal/interaction"
)

// EvaluateAssertions 对只读窗口快照执行结构化预期断言，结果仅含摘要与哈希，绝不回泄敏感正文。
func EvaluateAssertions(
	snap WindowSnapshot,
	defaultControl interaction.ControlRef,
	assertions []interaction.OutcomeAssertion,
	now time.Time,
) (results []interaction.AssertionResult, allPassed bool) {
	if len(assertions) == 0 {
		return nil, true
	}
	clean := SanitizeWindowSnapshot(snap)
	results = make([]interaction.AssertionResult, 0, len(assertions))
	allPassed = true

	for _, a := range assertions {
		res := evaluateSingleAssertion(clean, defaultControl, a, now)
		if !res.Passed {
			allPassed = false
		}
		results = append(results, res)
	}
	return results, allPassed
}

func evaluateSingleAssertion(
	snap WindowSnapshot,
	defaultControl interaction.ControlRef,
	a interaction.OutcomeAssertion,
	now time.Time,
) interaction.AssertionResult {
	res := interaction.AssertionResult{
		ID:          a.ID,
		Kind:        a.Kind,
		ControlID:   a.ControlID,
		EvaluatedAt: now,
	}

	kind := strings.ToLower(strings.TrimSpace(a.Kind))
	switch kind {
	case "window_title_equals":
		res.ActualHash = SHA256Hex([]byte(snap.WindowTitle))
		res.Passed = snap.WindowTitle == a.ExpectedValue
		if res.Passed {
			res.Summary = "窗口标题与预期一致"
		} else {
			res.Summary = "窗口标题与预期不一致"
		}
		return res

	case "window_title_contains":
		res.ActualHash = SHA256Hex([]byte(snap.WindowTitle))
		res.Passed = strings.Contains(snap.WindowTitle, a.ExpectedValue)
		if res.Passed {
			res.Summary = "窗口标题包含预期片段"
		} else {
			res.Summary = "窗口标题不包含预期片段"
		}
		return res

	case "window_focused":
		want := strings.EqualFold(strings.TrimSpace(a.ExpectedValue), "true")
		actualStr := fmt.Sprintf("%t", snap.Focused)
		res.ActualHash = SHA256Hex([]byte(actualStr))
		res.Passed = snap.Focused == want
		if res.Passed {
			res.Summary = fmt.Sprintf("窗口焦点状态符合预期 (%t)", snap.Focused)
		} else {
			res.Summary = fmt.Sprintf("窗口焦点状态不符合预期（当前=%t，预期=%t）", snap.Focused, want)
		}
		return res
	}

	// 其余断言均需先唯一匹配目标安全控件
	ctrlRef := defaultControl
	if strings.TrimSpace(a.ControlID) != "" {
		ctrlRef = interaction.ControlRef{ControlID: strings.TrimSpace(a.ControlID)}
	}
	ctrl, matched, reason := MatchControl(ctrlRef, snap.Controls)
	if !matched {
		res.Passed = false
		res.Summary = fmt.Sprintf("断言核验失败：%s", reason)
		return res
	}
	res.ControlID = ctrl.ControlID

	if err := ValidateControlForAction(interaction.ActionVerify, ctrlRef, ctrl); err != nil {
		res.Passed = false
		res.Summary = fmt.Sprintf("拒绝核验敏感或不受支持控件：%v", err)
		return res
	}

	switch kind {
	case "control_text_equals":
		res.ActualHash = SHA256Hex([]byte(ctrl.Text))
		res.Passed = ctrl.Text == a.ExpectedValue
		if res.Passed {
			res.Summary = fmt.Sprintf("控件 %s 文本与预期完全一致（长度 %d）", ctrl.ControlID, len(ctrl.Text))
		} else {
			res.Summary = fmt.Sprintf("控件 %s 文本与预期不一致（实测长度 %d，预期长度 %d）", ctrl.ControlID, len(ctrl.Text), len(a.ExpectedValue))
		}

	case "control_text_contains":
		res.ActualHash = SHA256Hex([]byte(ctrl.Text))
		res.Passed = strings.Contains(ctrl.Text, a.ExpectedValue)
		if res.Passed {
			res.Summary = fmt.Sprintf("控件 %s 文本包含预期内容", ctrl.ControlID)
		} else {
			res.Summary = fmt.Sprintf("控件 %s 文本未包含预期内容", ctrl.ControlID)
		}

	case "control_label_equals":
		res.ActualHash = SHA256Hex([]byte(ctrl.Label))
		res.Passed = ctrl.Label == a.ExpectedValue
		if res.Passed {
			res.Summary = fmt.Sprintf("控件 %s 标签与预期一致", ctrl.ControlID)
		} else {
			res.Summary = fmt.Sprintf("控件 %s 标签与预期不一致", ctrl.ControlID)
		}

	case "control_label_contains":
		res.ActualHash = SHA256Hex([]byte(ctrl.Label))
		res.Passed = strings.Contains(ctrl.Label, a.ExpectedValue)
		if res.Passed {
			res.Summary = fmt.Sprintf("控件 %s 标签包含预期内容", ctrl.ControlID)
		} else {
			res.Summary = fmt.Sprintf("控件 %s 标签不包含预期内容", ctrl.ControlID)
		}

	case "control_state":
		wantState := strings.ToLower(strings.TrimSpace(a.ExpectedValue))
		negated := false
		if strings.HasPrefix(wantState, "!") {
			negated = true
			wantState = strings.TrimPrefix(wantState, "!")
		}
		has := controlHasState(ctrl, wantState)
		res.ActualHash = SHA256Hex([]byte(fmt.Sprintf("%s=%t", wantState, has)))
		if negated {
			res.Passed = !has
		} else {
			res.Passed = has
		}
		if res.Passed {
			res.Summary = fmt.Sprintf("控件 %s 状态满足 %q", ctrl.ControlID, a.ExpectedValue)
		} else {
			res.Summary = fmt.Sprintf("控件 %s 状态不满足 %q", ctrl.ControlID, a.ExpectedValue)
		}

	default:
		res.Passed = false
		res.Summary = fmt.Sprintf("不支持的断言类型 %q", a.Kind)
	}
	return res
}

func controlHasState(ctrl ControlSnapshot, state string) bool {
	switch state {
	case "editable":
		return ctrl.Editable
	case "enabled":
		return ctrl.Enabled
	case "showing":
		return ctrl.Showing
	case "visible":
		return ctrl.Visible
	case "focused":
		return ctrl.Focused
	case "checked":
		return ctrl.Checked
	case "read-only", "readonly":
		return ctrl.ReadOnly
	}
	for _, s := range ctrl.States {
		if strings.EqualFold(s, state) {
			return true
		}
	}
	return false
}
