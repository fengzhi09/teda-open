package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

type boardBillingState struct {
	goalID     string
	invocation string
	boundGen   int
	request    int
	cancel     context.CancelFunc
	detail     *uiprotocol.SuiteBillingGetOut
	err        string
}

type boardBillingMsg struct {
	request    int
	boundGen   int
	instanceID string
	out        uiprotocol.SuiteBillingGetOut
	err        error
}

func (m *model) closeBoardBilling() {
	state := &m.board.billing
	cancelSlot(&state.cancel)
	*state = boardBillingState{request: state.request + 1}
}

func (m *model) boardBillingOpen() bool {
	goal, ok := m.selectedBoardGoal()
	return ok && goal.ID == m.board.billing.goalID && m.board.billing.boundGen == m.boardBackendGen()
}

func (m *model) readBoardBilling(move int) tea.Cmd {
	goal, ok := m.selectedBoardGoal()
	client, caps, instanceID, _, boundGen := m.boardBackend()
	if !ok || !slices.Contains(caps.Functions, uiprotocol.FuncSuiteBillingGet) ||
		slices.ContainsFunc(caps.Unavailable, func(item uiprotocol.UnavailableCapability) bool {
			return item.FuncName == uiprotocol.FuncSuiteBillingGet
		}) {
		m.board.notice = "当前目标没有可用的套件账单查询。"
		return nil
	}
	var calls []string
	for i := len(goal.Runs) - 1; i >= 0; i-- {
		id := goal.Runs[i].InvocationID
		if id != "" && !slices.Contains(calls, id) {
			calls = append(calls, id)
		}
	}
	if len(calls) == 0 {
		m.board.notice = "当前目标未记录套件业务调用。"
		return nil
	}
	position := max(slices.Index(calls, m.board.billing.invocation), 0)
	invocation := calls[clampInt(position+move, 0, len(calls)-1)]
	m.closeBoardBilling()
	m.board.detailY = 0
	m.board.billing.goalID, m.board.billing.invocation, m.board.billing.boundGen = goal.ID, invocation, boundGen
	state := &m.board.billing
	request := state.request
	ctx, cancel := context.WithCancel(context.Background())
	state.cancel = cancel
	return callRPC(ctx, cancel, client, uiprotocol.FuncSuiteBillingGet,
		uiprotocol.SuiteBillingGetArgs{GoalID: goal.ID, InvocationID: invocation},
		func(out uiprotocol.SuiteBillingGetOut, err error) tea.Msg {
			return boardBillingMsg{request: request, boundGen: boundGen, instanceID: instanceID, out: out, err: err}
		})
}

func (m *model) applyBoardBilling(msg boardBillingMsg) {
	state := &m.board.billing
	if msg.request != state.request || msg.boundGen != m.boardBackendGen() || !m.boardBillingOpen() {
		return
	}
	state.cancel = nil
	switch {
	case msg.err != nil:
		state.err = lineText(msg.err.Error())
	case msg.out.GoalID != state.goalID || msg.out.InvocationID != state.invocation:
		state.err = "账单回执与当前目标或调用不一致。"
	default:
		if reason, bad := validateBackendIdentity(msg.instanceID, msg.out.InstanceID, "", nil); bad {
			state.err = reason
		} else {
			state.detail = &msg.out
		}
	}
}

func (m *model) boardBillingView() string {
	state := m.board.billing
	var b strings.Builder
	fmt.Fprintf(&b, "套件调用账单 · 本机预览\n业务调用 %s\n", SafeText(state.invocation))
	switch {
	case state.detail != nil:
		d := state.detail
		fmt.Fprintf(&b, "收据 %s · %s · 更正修订 %d\n", SafeText(d.ReceiptID), suiteBillingStatus(d.Status), d.Revision)
		fmt.Fprintf(&b, "%s/%s@%d · %s\n", SafeText(d.PublisherID), SafeText(d.SuiteID), d.SuiteRevision, SafeText(d.Entry))
		fmt.Fprintf(&b, "价目 %s · %s 最小货币单位 · 原单 %s · 更正后 %s\n",
			SafeText(d.PriceRevision), SafeText(d.Currency), SafeText(d.OriginalMinor), SafeText(d.NetMinor))
		b.WriteString("业务调用与更正记录\n")
		for _, line := range d.Lines {
			fmt.Fprintf(&b, "%s · %s · %s · %s\n", suiteBillingStatus(line.Kind),
				SafeText(line.Minor), SafeText(line.Reference), SafeText(line.At))
			if line.Evidence != "" {
				fmt.Fprintf(&b, "  依据 %s\n", SafeText(line.Evidence))
			}
			if line.Reason != "" {
				fmt.Fprintf(&b, "  %s\n", SafeText(line.Reason))
			}
		}
		b.WriteString("\n功能与持有依据\n")
		writeSuiteBillingBasis(&b, d.Basis)
	case state.err != "":
		b.WriteString(state.err)
	default:
		b.WriteString("正在核对原单")
	}
	return m.boardScrollView(wrap(b.String(), max(m.width-2, 12)))
}

func writeSuiteBillingBasis(b *strings.Builder, entries []uiprotocol.SuiteBillingBasisOut) {
	hasFeature, hasHolding := false, false
	for _, entry := range entries {
		var label string
		switch entry.Kind {
		case "feature_granted":
			label = "功能授权"
		case "holding_granted":
			label = "套件持有"
		case "holding_updated":
			label = "持有条款更新"
		default:
			continue
		}
		if !hasFeature && !hasHolding {
			b.WriteString("以下金额按记录币种列示，不重复计入本次业务调用。\n")
		}
		hasFeature = hasFeature || entry.Kind == "feature_granted"
		hasHolding = hasHolding || entry.Kind != "feature_granted"
		amountLabel := "记录金额"
		if entry.Kind == "holding_updated" {
			amountLabel = "更新事件额"
		}
		fmt.Fprintf(b, "%s · %s\n  价目 %s\n  %s · %s 最小货币单位 %s\n",
			label, SafeText(entry.Feature), SafeText(entry.PriceRevision), amountLabel, SafeText(entry.Currency), SafeText(entry.Minor))
		if entry.Kind == "holding_updated" {
			b.WriteString("  金额是本次条款更新的记录，持有定价须另查原依据。\n")
		}
		fmt.Fprintf(b, "  %s\n", SafeText(entry.At))
	}
	switch {
	case !hasFeature && !hasHolding:
		b.WriteString("无法从原单核对功能授权或持有依据。\n")
	case !hasFeature:
		b.WriteString("无法从原单核对功能授权依据。\n")
	case !hasHolding:
		b.WriteString("无法从原单核对持有依据。\n")
	}
}

func suiteBillingStatus(status string) string {
	switch status {
	case "succeeded":
		return "已核实成功"
	case "failed":
		return "已核实失败"
	case "reserved":
		return "已预留"
	case "unknown":
		return "待核对"
	case "canceled":
		return "已取消"
	case "call_adjusted":
		return "更正"
	default:
		return lineText(status)
	}
}
