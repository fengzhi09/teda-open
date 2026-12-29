package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func (m *model) interactionFooter() string {
	it := &m.board.interaction
	switch it.sub {
	case interactionScreenGrantForm:
		if it.formSensitiveBlocked {
			return "该草稿因敏感内容已清空并锁定，禁止提交或重发  按 Esc 退出表单"
		}
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModeCodingPreview {
			if m.wide() {
				return "Ctrl+V 独立/交付  F2/Ctrl+D 驱动  F3-5 作用域  Tab/↑↓/PgUpDn 项  Enter 授权(服务端派生站点)  Esc 取消"
			}
			return "Ctrl+V 模式 F3-5 作用域 Tab 切 Enter 提 Esc 取消"
		}
		if it.currentTargetKind() == uiprotocol.InteractionTargetWindow {
			if m.wide() {
				return "Ctrl+V 独立/交付  Ctrl+P 练习窗  F2/Ctrl+D 驱动  F3-5 作用域  Ctrl+B 绑定  Tab/↑↓ 切项  Enter 提交  Esc 取消"
			}
			return "Ctrl+P 练习窗 F3-5 作用域 Ctrl+B 绑定 Tab 切 Enter 提 Esc 取消"
		}
		if m.wide() {
			return "Ctrl+V 独立/交付  F2/Ctrl+D 切驱动  F3/F4/F5 作用域(观/截/交)  Ctrl+T 类型  Ctrl+B 选绑定  Tab/↑↓ 切项  Enter 提交  Esc 取消"
		}
		return "Ctrl+D 驱动 F3-5 作用域 Ctrl+B 绑定 Tab 切 Enter 提 Esc 取消"
	case interactionScreenProposeForm:
		if it.formSensitiveBlocked {
			return "该草稿因敏感内容已清空并锁定，禁止提交或重发  按 Esc 退出表单"
		}
		switch it.formDeliveryMode() {
		case uiprotocol.InteractionDeliveryModeCodingPreview:
			if m.wide() {
				return "Ctrl+V 独立/交付  Ctrl+A 动作  Ctrl+K 安全控件  Ctrl+E 断言  Ctrl+L 清空  Tab/↑↓/PgUpDn 切项  Enter 提案  Esc 取消"
			}
			return "Ctrl+A 动作 Ctrl+K 控件 Ctrl+E 断言 Tab 切 Enter 提 Esc 取消"
		case uiprotocol.InteractionDeliveryModePresalesPractice:
			if m.wide() {
				return "Ctrl+V 独立/交付  Ctrl+B 练习窗  Ctrl+K 输入控件  Ctrl+L 清空  Tab/↑↓ 切项  Enter 提案(不发送)  Esc 取消"
			}
			return "Ctrl+B 练习窗 Ctrl+K 控件 Tab 切 Enter 提 Esc 取消"
		default:
			if m.wide() {
				return "Ctrl+V 独立/交付  Ctrl+D 驱动  Ctrl+A 动作  Ctrl+T 类型  Ctrl+B 绑定  Ctrl+K 控件  Ctrl+L 清空  Tab/↑↓ 切项  Enter 提案  Esc 取消"
			}
			return "Ctrl+D 驱动 Ctrl+A 动作 Ctrl+B 绑定 Tab 切 Enter 提 Esc 取消"
		}
	case interactionScreenReview:
		if it.busy {
			return "正在提交审批，请等待回执（防连按，不会重发）"
		}
		return "y 批准执行  n 拒绝提案  ↑↓/PgUp/PgDn 滚动核查  Esc 取消弹窗(不批准)"
	case interactionScreenConfirm:
		if it.busy {
			return "正在提交操作，请等待回执（不会重发）"
		}
		return "y / Enter 确认执行  ↑↓/PgUp/PgDn 滚动  n / Esc 取消不执行"
	case interactionScreenEvidence:
		return "↑↓/PgUp/PgDn 滚动证据  Esc 返回工具终端"
	default:
		if m.wide() {
			return "Tab/1-5 切区(驱动/授权/提案/回执/交付)  y 交付核验  ↑↓ 选  PgUp/Dn 滚  g 授权  x 撤  p 提案  Enter 核查/证据  e 证据  c 核对  s/S 停  Ctrl+R 刷  Esc 返回"
		}
		return "1-5 切区 y 交付 ↑↓/PgUpDn 滚 g 授权 x 撤 p 提案 Enter 核查 c 核对 Esc 返"
	}
}

func (m *model) interactionStatusLine() string {
	it := &m.board.interaction
	if it.unknownCmdID != "" {
		return fmt.Sprintf("上次请求(%s)结果不明，绝不自动重发：正在只读跟进，也可按 Ctrl+R 刷新或对回执按 c 只读核对。", SafeText(it.unknownCmdID))
	}
	if it.busy {
		return fmt.Sprintf("正在提交 %s，请等待回执（防连按）…", SafeText(it.busyAction))
	}
	if it.loading {
		return "正在刷新工具终端状态…"
	}
	if it.errText != "" {
		return "错误：" + SafeText(it.errText)
	}
	awaiting := it.awaitingReceiptProposals()
	if it.sub == interactionScreenMain && it.pollErr != "" {
		if len(awaiting) > 0 {
			return fmt.Sprintf("自动只读同步暂遇波动（%s），将重试且绝不重发审批；当前待回执 %d 项，可按 Ctrl+R 立即刷新。",
				SafeText(it.pollErr), len(awaiting))
		}
		return fmt.Sprintf("后台只读同步暂遇波动：%s（可按 Ctrl+R 手动刷新）", SafeText(it.pollErr))
	}
	if it.notice != "" {
		if it.sub == interactionScreenMain && len(awaiting) > 0 &&
			!strings.Contains(it.notice, "待回执") && !strings.Contains(it.notice, "只读") {
			return fmt.Sprintf("%s · 待回执 %d（自动只读同步中）", SafeText(it.notice), len(awaiting))
		}
		return SafeText(it.notice)
	}
	if len(awaiting) > 0 {
		return fmt.Sprintf("已有 %d 项已批准动作等待首条匹配回执，正在自动只读同步（不会重发审批）…", len(awaiting))
	}
	return "按 1-4 切换分区，g 授权，p 发起结构化提案，Enter 核查待审提案。"
}

func (m *model) renderBoardInteraction() (string, *tea.Cursor) {
	it := &m.board.interaction
	switch it.sub {
	case interactionScreenGrantForm:
		return m.renderInteractionGrantForm()
	case interactionScreenProposeForm:
		return m.renderInteractionProposeForm()
	case interactionScreenReview:
		return m.renderInteractionReview(), nil
	case interactionScreenConfirm:
		return m.renderInteractionConfirm(), nil
	case interactionScreenEvidence:
		return m.renderInteractionEvidence(), nil
	default:
		return m.renderInteractionMain(), nil
	}
}

func (m *model) renderInteractionMain() string {
	it := &m.board.interaction
	w := max(m.width-2, 20)
	var lines []string

	// 顶部摘要：能力状态 + 已绑定目标 + 自动只读跟进状态
	capStatus := "不可用"
	if it.data.Capabilities.Available {
		capStatus = "可用"
		if !it.data.Capabilities.ExecutionAvailable {
			capStatus = "仅查询（执行不可用）"
		}
	}
	awaiting := it.awaitingReceiptProposals()
	syncTag := ""
	if len(awaiting) > 0 {
		syncTag = fmt.Sprintf(" · 待回执:%d(只读同步中)", len(awaiting))
	} else if it.hasActiveInFlightReceipt() {
		syncTag = " · 执行中(只读同步中)"
	}
	headLine := fmt.Sprintf("工具终端 · 状态:%s · 驱动:%d(启用%d) · 实例:%s%s",
		capStatus, it.data.Capabilities.DriverCount, it.data.Capabilities.EnabledCount,
		SafeText(firstNonEmpty(it.instanceID, "-")), syncTag)
	lines = append(lines, wrap(headLine, w)...)
	if it.data.Capabilities.Reason != "" {
		lines = append(lines, wrap("能力说明："+SafeText(it.data.Capabilities.Reason), w)...)
	}
	goalLine := "未绑定目标（只读模式，回看板选中目标后再进入可授权/提案）"
	if it.goalID != "" {
		goalLine = fmt.Sprintf("绑定目标：%s [%s] 修订 r%d 状态:%s",
			SafeText(firstNonEmpty(it.goalTitle, it.goalID)), SafeText(it.goalID), it.goalRev, SafeText(firstNonEmpty(it.data.GoalStatus, "-")))
	}
	lines = append(lines, wrap(goalLine, w)...)

	// 分区标签栏：窄屏自动分行，避免截断 [2]授权 / [3]提案 / [4]回执
	activeGrants, historyGrants := it.grantCounts()
	grantTab := fmt.Sprintf("[2]授权(%d)", activeGrants)
	if historyGrants > 0 {
		grantTab = fmt.Sprintf("[2]授权(有效%d/历史%d)", activeGrants, historyGrants)
	}
	reconcileCount := it.reconcileReceiptCount()
	receiptTab := fmt.Sprintf("[4]回执(%d/待核%d)", len(it.data.Receipts), reconcileCount)
	if len(awaiting) > 0 {
		if reconcileCount > 0 {
			receiptTab = fmt.Sprintf("[4]回执(%d/待回执%d/待核%d)", len(it.data.Receipts), len(awaiting), reconcileCount)
		} else {
			receiptTab = fmt.Sprintf("[4]回执(%d/待回执%d)", len(it.data.Receipts), len(awaiting))
		}
	}
	deliveryTab := fmt.Sprintf("[5]交付核验(%d)", len(it.data.DeliveryVerifications))
	if mm := it.mismatchDeliveryCount(); mm > 0 {
		deliveryTab = fmt.Sprintf("[5]交付核验(%d/不一致%d)", len(it.data.DeliveryVerifications), mm)
	}
	tabs := []struct {
		sec   interactionSection
		label string
	}{
		{interactionSecDrivers, fmt.Sprintf("[1]驱动(%d)", len(it.data.Drivers))},
		{interactionSecGrants, grantTab},
		{interactionSecProposals, fmt.Sprintf("[3]提案(%d/待审%d)", len(it.data.Proposals), it.pendingProposalCount())},
		{interactionSecReceipts, receiptTab},
		{interactionSecDeliveries, deliveryTab},
	}
	var tabParts []string
	for _, t := range tabs {
		if t.sec == it.section {
			tabParts = append(tabParts, "*"+t.label+"*")
		} else {
			tabParts = append(tabParts, t.label)
		}
	}
	lines = append(lines, layoutInteractionTabLines(tabParts, w)...)
	lines = append(lines, strings.Repeat("─", min(w, 72)))

	// 当前分区列表
	listLines := m.interactionSectionLines(w)
	lines = append(lines, listLines...)

	// 选中项详情
	detailLines := m.interactionSelectedDetail(w)
	if len(detailLines) > 0 {
		lines = append(lines, strings.Repeat("─", min(w, 72)))
		lines = append(lines, detailLines...)
	}

	return m.interactionScrollSlice(lines, &it.detailY)
}

func layoutInteractionTabLines(parts []string, w int) []string {
	joined := strings.Join(parts, "  ")
	if lipWidth(joined) <= w {
		return []string{joined}
	}
	var lines []string
	cur := ""
	for _, part := range parts {
		if cur == "" {
			cur = part
			continue
		}
		cand := cur + "  " + part
		if lipWidth(cand) <= w {
			cur = cand
		} else {
			lines = append(lines, wrap(cur, w)...)
			cur = part
		}
	}
	if cur != "" {
		lines = append(lines, wrap(cur, w)...)
	}
	return lines
}

func (m *model) interactionSectionLines(w int) []string {
	it := &m.board.interaction
	var out []string
	switch it.section {
	case interactionSecDrivers:
		if len(it.data.Drivers) == 0 {
			return []string{"  （暂无已登记的浏览器或桌面驱动）"}
		}
		for i, d := range it.data.Drivers {
			mark := "  "
			if i == it.cursor {
				mark = "> "
			}
			st := "停用"
			if d.Enabled && d.Available {
				st = "就绪"
			} else if d.Enabled {
				st = "不可用"
			}
			line := fmt.Sprintf("%s (%s v%s) [%s] 作用域:%s 动作:%s",
				SafeText(firstNonEmpty(d.Title, d.ID)), SafeText(d.Kind), SafeText(d.Version),
				st, strings.Join(d.Scopes, ","), strings.Join(d.Actions, ","))
			out = append(out, wrapPrefixed(mark, "  ", line, w)...)
		}
	case interactionSecGrants:
		entries := it.orderedGrants()
		if len(entries) == 0 {
			return []string{"  （当前目标暂无授权，按 g 授予观察/截图/交互范围）"}
		}
		activeCount, historyCount := 0, 0
		for _, e := range entries {
			if e.eval.effective {
				activeCount++
			} else {
				historyCount++
			}
		}
		out = append(out, wrap(fmt.Sprintf("有效授权 (%d)：", activeCount), w)...)
		if activeCount == 0 {
			out = append(out, wrap("  （当前无生效授权；历史记录不计入生效，按 g 重新授权）", w)...)
		}
		historyHeaderShown := false
		for i, entry := range entries {
			g := entry.grant
			ev := entry.eval
			if !ev.effective && !historyHeaderShown {
				historyHeaderShown = true
				out = append(out, wrap(fmt.Sprintf("历史/非生效授权 (%d)（仅审计回看，不可执行）：", historyCount), w)...)
			}
			mark := "  "
			if i == it.cursor {
				mark = "> "
			}
			rawStatus := strings.TrimSpace(g.Status)
			statusTag := ev.label
			if rawStatus != "" {
				statusTag = fmt.Sprintf("%s/%s", ev.label, SafeText(rawStatus))
			}
			line := fmt.Sprintf("%s [%s] 驱动:%s 修订:r%d 作用域:%s 目标数:%d",
				SafeText(g.GrantID), statusTag, SafeText(g.DriverID), g.GoalRevision,
				strings.Join(g.Scopes, ","), len(g.AllowedTargets))
			out = append(out, wrapPrefixed(mark, "  ", line, w)...)
		}
	case interactionSecProposals:
		if len(it.data.Proposals) == 0 {
			return []string{"  （当前目标暂无提案，按 p 发起结构化动作提案）"}
		}
		awaitingMap := make(map[string]interactionAwaitingReceipt)
		for _, aw := range it.awaitingReceiptProposals() {
			awaitingMap[aw.proposal.ProposalID] = aw
		}
		for i, p := range it.data.Proposals {
			mark := "  "
			if i == it.cursor {
				mark = "> "
			}
			statusTag := fmt.Sprintf("%s/%s", interactionProposalStatusLabel(p.Status), SafeText(p.Status))
			if aw, ok := awaitingMap[p.ProposalID]; ok {
				statusTag = fmt.Sprintf("%s/%s", interactionAwaitingStageLabel(aw), SafeText(p.Status))
			}
			dlvTag := ""
			if p.Delivery != nil {
				dlvTag = fmt.Sprintf(" [交付:v%d·%s]", p.Delivery.DeliveryVersion, interactionDeliveryModeShortTag(p.Delivery.Mode))
			}
			line := fmt.Sprintf("%s [%s]%s %s(%s) 对象:%s — %s",
				SafeText(p.ProposalID), statusTag, dlvTag, SafeText(p.Action), SafeText(p.RequiredScope),
				SafeText(firstNonEmpty(p.ImpactPreview.TargetLabel, p.Target.SiteOrigin, p.Target.WindowTitle, p.Target.Kind)),
				SafeText(firstNonEmpty(p.ImpactPreview.Title, p.ParamsSummary)))
			out = append(out, wrapPrefixed(mark, "  ", line, w)...)
		}
	case interactionSecReceipts:
		awaiting := it.awaitingReceiptProposals()
		if len(awaiting) > 0 {
			out = append(out, wrap(fmt.Sprintf("待回执动作 (%d) · 自动只读同步中（不会重发审批）：", len(awaiting)), w)...)
			for _, aw := range awaiting {
				p := aw.proposal
				targetLabel := firstNonEmpty(p.ImpactPreview.TargetLabel, formatInteractionTarget(p.Target), p.Target.Kind)
				itemLine := fmt.Sprintf("%s [%s] %s(%s) 对象:%s",
					SafeText(p.ProposalID), interactionAwaitingStageLabel(aw),
					SafeText(p.Action), SafeText(p.RequiredScope), SafeText(targetLabel))
				out = append(out, wrapPrefixed("  … ", "    ", itemLine, w)...)
			}
			if len(it.data.Receipts) == 0 {
				out = append(out, wrap("  （尚无已落盘回执，正在等待首条匹配回执写入，无需手动 Ctrl+R）", w)...)
				return out
			}
			out = append(out, wrap("  （历史旧回执不会抵充以上待回执动作；以下为已落盘回执：）", w)...)
		} else if len(it.data.Receipts) == 0 {
			return []string{"  （当前目标暂无执行回执）"}
		}
		for i, r := range it.data.Receipts {
			mark := "  "
			if i == it.cursor {
				mark = "> "
			}
			var tags []string
			if r.Delivery != nil {
				tags = append(tags, fmt.Sprintf("[交付:v%d·%s]", r.Delivery.DeliveryVersion, interactionDeliveryModeShortTag(r.Delivery.Mode)))
			}
			if interactionReceiptIsInFlight(r) {
				if strings.EqualFold(r.StopState, "stop_requested") {
					tags = append(tags, "[停机确认中]")
				} else {
					tags = append(tags, "[执行中]")
				}
			}
			if interactionReceiptNeedsReconcile(r) {
				tags = append(tags, "[需核对:c]")
			}
			if r.EffectStatus == "verification_mismatch" {
				tags = append(tags, "[证据不一致]")
			}
			tagStr := ""
			if len(tags) > 0 {
				tagStr = " " + strings.Join(tags, " ")
			}
			line := fmt.Sprintf("%s [%s(%s)/%s(%s)] %s%s — %s",
				SafeText(r.ReceiptID),
				interactionReceiptStatusLabel(r.Status), SafeText(r.Status),
				interactionEffectStatusLabel(r.EffectStatus), SafeText(r.EffectStatus),
				SafeText(r.Action), tagStr, SafeText(r.Summary))
			out = append(out, wrapPrefixed(mark, "  ", line, w)...)
		}
	case interactionSecDeliveries:
		if len(it.data.DeliveryVerifications) == 0 {
			return []string{"  （当前目标尚无可核验交付版本；可按 1-4 使用普通独立工具动作，或在看板运行套件生成交付后再按 y 核验）"}
		}
		out = append(out, wrap("交付核验列表（原套件交付态与外部验证态严格分列，保留原历史，套件调用增量 +0）：", w)...)
		for i, v := range it.data.DeliveryVerifications {
			mark := "  "
			if i == it.cursor {
				mark = "> "
			}
			pres := deriveDeliveryVerificationPresentation(v, it.data.Proposals, it.data.Receipts)
			verTag := "旧版"
			if v.IsLatest {
				verTag = "最新版"
			}
			line := fmt.Sprintf("v%d [%s] [%s] 原交付:%s(%s) | 外部验证:%s(%s) | 证据:%d",
				v.DeliveryVersion, verTag, interactionDeliveryModeLabel(v.Mode),
				pres.RawStatusLabel, SafeText(v.DeliveryStatus),
				pres.VerifyStatusLabel, SafeText(v.VerificationStatus),
				len(v.EvidenceIDs))
			if v.DeliverySummary != "" {
				line += " — " + SafeText(clip(lineText(v.DeliverySummary), 48))
			}
			out = append(out, wrapPrefixed(mark, "  ", line, w)...)
		}
	}
	return out
}

func (m *model) interactionSelectedDetail(w int) []string {
	it := &m.board.interaction
	var out []string
	switch it.section {
	case interactionSecDrivers:
		if it.cursor >= 0 && it.cursor < len(it.data.Drivers) {
			d := it.data.Drivers[it.cursor]
			out = append(out, fmt.Sprintf("驱动详情：%s (ID:%s 实例:%s)", SafeText(d.Title), SafeText(d.ID), SafeText(d.InstanceID)))
			if d.Summary != "" {
				out = append(out, "说明："+SafeText(d.Summary))
			}
		}
	case interactionSecGrants:
		if entry, ok := it.selectedGrantEntry(); ok {
			g := entry.grant
			ev := entry.eval
			ver := ""
			if g.DriverVersion != "" {
				ver = " v" + SafeText(g.DriverVersion)
			}
			category := "历史/非生效"
			if ev.effective {
				category = "当前生效"
			}
			rawStatus := firstNonEmpty(strings.TrimSpace(g.Status), "-")
			out = append(out, fmt.Sprintf("授权详情：%s 分类:%s 状态:%s(%s) 驱动:%s%s 目标修订:r%d",
				SafeText(g.GrantID), category, ev.label, SafeText(rawStatus), SafeText(g.DriverID), ver, g.GoalRevision))
			out = append(out, fmt.Sprintf("  有效期：创建 %s | 过期 %s",
				formatInteractionTime(g.CreatedAt), formatInteractionTime(g.ExpiresAt)))
			if g.RevokedAt != nil && !g.RevokedAt.IsZero() {
				revLine := "  撤销时间：" + formatInteractionTime(*g.RevokedAt)
				if strings.TrimSpace(g.RevokedReason) != "" {
					revLine += " | 原因：" + SafeText(g.RevokedReason)
				}
				out = append(out, revLine)
			} else if strings.TrimSpace(g.RevokedReason) != "" {
				out = append(out, "  撤销原因："+SafeText(g.RevokedReason))
			}
			out = append(out, "  生效判定："+SafeText(ev.reason))
			for _, t := range g.AllowedTargets {
				if t.Kind == uiprotocol.InteractionTargetSite {
					out = append(out, fmt.Sprintf("  允许站点：%s%s", SafeText(t.SiteOrigin), SafeText(t.PathPrefix)))
				} else {
					var parts []string
					parts = append(parts, "app="+SafeText(t.AppID))
					if t.WindowID != "" {
						parts = append(parts, "win="+SafeText(t.WindowID))
					}
					if t.ProcessID > 0 {
						parts = append(parts, fmt.Sprintf("pid=%d", t.ProcessID))
					}
					if t.WindowTitlePrefix != "" {
						parts = append(parts, "标题前缀="+SafeText(t.WindowTitlePrefix))
					}
					if t.PracticeWindow {
						parts = append(parts, "[练习窗口 PracticeWindow=true]")
					}
					out = append(out, "  允许窗口："+strings.Join(parts, " "))
				}
			}
			if ev.effective {
				out = append(out, "  操作：按 x 撤销此授权并联动停止在途动作")
			} else if ev.bucket == "pending_verify" {
				out = append(out, "  说明：该授权处于待核实状态，不计入有效授权；请等待只读同步或按 Ctrl+R 核对。")
			} else {
				out = append(out, "  说明：该授权为历史/非生效记录，仅作审计回看，不可执行或再次撤销。")
			}
		}
	case interactionSecProposals:
		if p, ok := it.selectedProposal(); ok {
			out = append(out, fmt.Sprintf("提案详情：%s 状态:%s(%s) 目标修订:r%d 所需作用域:%s",
				SafeText(p.ProposalID), interactionProposalStatusLabel(p.Status), SafeText(p.Status),
				p.GoalRevision, SafeText(p.RequiredScope)))
			out = append(out, fmt.Sprintf("  期限：创建 %s | 有效期至 %s",
				formatInteractionTime(p.CreatedAt), formatInteractionTime(p.ExpiresAt)))
			out = append(out, fmt.Sprintf("  作用对象：%s | 控件：%s",
				SafeText(firstNonEmpty(formatInteractionTarget(p.Target), p.ImpactPreview.TargetLabel)),
				SafeText(firstNonEmpty(p.ImpactPreview.ControlLabel, formatInteractionControl(p.Control)))))
			out = append(out, fmt.Sprintf("  动作影响：%s | 副作用:%s",
				SafeText(firstNonEmpty(p.ImpactPreview.ActionSummary, p.ParamsSummary)),
				SafeText(interactionSideEffectLabel(p.ImpactPreview.SideEffectLevel))))
			if sens, sensReason := inspectProposalSensitivity(p); sens {
				out = append(out, fmt.Sprintf("  真实敏感状态：⚠ 敏感/受限（%s，禁止经通用通道批准）", SafeText(sensReason)))
			} else {
				out = append(out, "  真实敏感状态：非敏感（不含密码/凭据明文）")
			}
			if p.ImpactPreview.InputPreview != "" {
				out = append(out, "  输入预览："+SafeText(p.ImpactPreview.InputPreview))
			}
			if p.Expected.Summary != "" {
				out = append(out, "  预期结果："+SafeText(p.Expected.Summary))
			}
			if len(p.Expected.Assertions) > 0 {
				for _, a := range p.Expected.Assertions {
					out = append(out, fmt.Sprintf("  预期断言：%s [%s] 期望=%s",
						SafeText(a.Kind), SafeText(firstNonEmpty(a.ControlID, "-")), SafeText(a.ExpectedValue)))
				}
			}
			if p.Delivery != nil {
				out = append(out, "  交付绑定："+formatDeliveryBindingSummary(p.Delivery))
				if p.Delivery.Mode == uiprotocol.InteractionDeliveryModeCodingPreview && p.Delivery.PreviewURL != "" {
					out = append(out, "  独立副本预览地址（服务端冻结）："+SafeText(p.Delivery.PreviewURL))
				}
				if p.Delivery.Mode == uiprotocol.InteractionDeliveryModePresalesPractice {
					out = append(out, "  客服填充约束：仅填入获准单店对客正文，不带内部依据、不发送、证据不记正文")
				}
			}
			if matchedRec := findInteractionReceiptForProposal(p.ProposalID, it.goalID, it.data.Receipts); matchedRec != nil {
				out = append(out, fmt.Sprintf("  关联回执：%s（%s/%s，按 4 查看回执详情）",
					SafeText(matchedRec.ReceiptID),
					interactionReceiptStatusLabel(matchedRec.Status),
					interactionEffectStatusLabel(matchedRec.EffectStatus)))
			}
			switch strings.ToLower(strings.TrimSpace(p.Status)) {
			case "pending":
				out = append(out, "  操作：按 Enter 打开核查弹窗（y 批准 / n 拒绝 / Esc 取消不批准）")
			case "approved", "claimed":
				if findInteractionReceiptForProposal(p.ProposalID, it.goalID, it.data.Receipts) == nil {
					out = append(out, "  说明：该提案已批准/执行中，正在自动只读跟进首条匹配回执（不会重发审批）；如需中止可按 s 停止。")
				} else {
					out = append(out, "  说明：该提案已产出匹配回执，可按 4 查看执行结果。")
				}
			case "rejected":
				out = append(out, "  说明：该提案已拒绝终结，两端均不可再次批准或执行。")
			case "expired":
				out = append(out, "  说明：该提案已过期终结，不可批准，如需操作请重新提案。")
			case "canceled":
				out = append(out, "  说明：该提案已取消终结，未执行。")
			default:
				out = append(out, "  说明：该提案已非待审批状态，不可再次批准或拒绝。")
			}
		}
	case interactionSecReceipts:
		if r, ok := it.selectedReceipt(); ok {
			out = append(out, fmt.Sprintf("回执详情：%s 提案:%s 状态:%s(%s) 效果:%s(%s) 停止:%s(%s)",
				SafeText(r.ReceiptID), SafeText(r.ProposalID),
				interactionReceiptStatusLabel(r.Status), SafeText(r.Status),
				interactionEffectStatusLabel(r.EffectStatus), SafeText(r.EffectStatus),
				interactionStopStateLabel(r.StopState), SafeText(r.StopState)))
			finished := "进行中/未结束"
			if r.FinishedAt != nil && !r.FinishedAt.IsZero() {
				finished = formatInteractionTime(*r.FinishedAt)
			}
			out = append(out, fmt.Sprintf("  时间与去重：开始 %s | 结束 %s | 审批至派发:%dms | 去重命中:%d",
				formatInteractionTime(r.StartedAt), finished, r.ApprovalToDispatchMS, r.DuplicateReceiptHits))
			if r.StopReason != "" {
				out = append(out, "  停止原因："+SafeText(r.StopReason))
			}
			if r.Summary != "" {
				out = append(out, "  摘要："+SafeText(r.Summary))
			}
			if r.Delivery != nil {
				out = append(out, "  关联交付："+formatDeliveryBindingSummary(r.Delivery))
			}
			if len(r.Assertions) > 0 {
				passedCnt, failedCnt, totalCnt := countReceiptAssertions(r)
				out = append(out, fmt.Sprintf("  结构化断言结果：通过 %d / 失败 %d（共 %d 项）", passedCnt, failedCnt, totalCnt))
				for _, a := range r.Assertions {
					mark := "✗ 未通过"
					if a.Passed {
						mark = "✓ 通过"
					}
					aLine := fmt.Sprintf("    %s %s [%s]", mark, SafeText(a.Kind), SafeText(firstNonEmpty(a.ControlID, "-")))
					if a.Summary != "" {
						aLine += " — " + SafeText(a.Summary)
					}
					out = append(out, aLine)
				}
			}
			if receiptIsSingleReadWithoutBusinessAssertion(r) {
				out = append(out, "  ⚠ 核验边界：单次只读/截图动作成功仅代表页面可读，不代表整份商品卡业务结果已通过；请继续执行交互与断言回读。")
			} else if receiptIsCodingStepWithoutBusinessAssertion(r) {
				out = append(out, "  ⚠ 核验边界：该单步动作未附带结构化业务断言，成功仅表示动作已执行，不代表整份业务结果已通过。")
			}
			if r.EffectStatus == "verification_mismatch" {
				out = append(out, "  ⚠ 证据不一致：外部验证结果与原交付预期不符，已停止同授权后续动作；原套件交付历史保持不变。可按 e 查看证据，或到 [5]交付区核对后按 g 重新授权复验。")
			}
			if r.ErrorMessage != "" || r.ErrorCode != "" {
				out = append(out, fmt.Sprintf("  错误(%s)：%s", SafeText(firstNonEmpty(r.ErrorCode, "unknown")), SafeText(r.ErrorMessage)))
			}
			if len(r.Reconciliations) > 0 {
				latest := r.Reconciliations[len(r.Reconciliations)-1]
				out = append(out, fmt.Sprintf("  只读核对记录：%d 次（最近 %s 结论:%s(%s) — %s）",
					len(r.Reconciliations), formatInteractionTime(latest.CheckedAt),
					interactionEffectStatusLabel(latest.EffectStatus), SafeText(latest.EffectStatus),
					SafeText(latest.Summary)))
			}
			evCount := len(r.BeforeEvidence) + len(r.AfterEvidence)
			if evCount > 0 {
				out = append(out, fmt.Sprintf("  证据引用：%d 条（按 Enter 或 e 只读查看，不含本机路径）", evCount))
				for _, ev := range r.AfterEvidence {
					out = append(out, fmt.Sprintf("    [后] %s (%s %dB sha:%s)", SafeText(ev.EvidenceID), SafeText(ev.MediaType), ev.ByteSize, shortHash(ev.SHA256)))
				}
				for _, ev := range r.BeforeEvidence {
					out = append(out, fmt.Sprintf("    [前] %s (%s %dB sha:%s)", SafeText(ev.EvidenceID), SafeText(ev.MediaType), ev.ByteSize, shortHash(ev.SHA256)))
				}
			}
			if interactionReceiptNeedsReconcile(r) {
				out = append(out, "  ⚠ 核对提示：执行结果或外部效果不明，请按 c 发起只读核对（绝不重放动作）。")
			} else if interactionReceiptIsAbnormalTerminal(r) {
				out = append(out, "  终态说明：该动作已异常终结，未自动重发或重放；请结合摘要与错误确认是否需重新提案。")
			}
		}
	case interactionSecDeliveries:
		if v, ok := it.selectedDeliveryVerification(); ok {
			pres := deriveDeliveryVerificationPresentation(v, it.data.Proposals, it.data.Receipts)
			latestText := "否（旧版）"
			if v.IsLatest {
				latestText = "是（最新版）"
			}
			out = append(out, fmt.Sprintf("【原套件交付状态】交付号:%s | 版本:v%d | 最新:%s | 原状态:%s(%s)",
				SafeText(v.DeliveryID), v.DeliveryVersion, latestText, pres.RawStatusLabel, SafeText(v.DeliveryStatus)))
			metaParts := []string{"类型:" + SafeText(firstNonEmpty(v.DeliveryKind, "-"))}
			if v.SuiteID != "" {
				metaParts = append(metaParts, "套件:"+SafeText(v.SuiteID))
			}
			if v.TaskID != "" {
				metaParts = append(metaParts, "任务:"+SafeText(v.TaskID))
			}
			if v.SourceRunID != "" {
				metaParts = append(metaParts, "运行:"+SafeText(v.SourceRunID))
			}
			if v.CandidateID != "" {
				metaParts = append(metaParts, "候选:"+SafeText(v.CandidateID))
			}
			if v.PatchDigest != "" {
				metaParts = append(metaParts, "补丁摘要:"+shortHash(v.PatchDigest))
			}
			if v.Store != "" {
				metaParts = append(metaParts, "获准单店:"+SafeText(v.Store))
			}
			out = append(out, "  原交付标识："+strings.Join(metaParts, " · "))
			if v.DeliverySummary != "" {
				out = append(out, "  原交付摘要："+SafeText(v.DeliverySummary))
			}
			out = append(out, fmt.Sprintf("  历史隔离：保留原套件历史=%t | 套件调用增量=+%d（外部工具失败不冒充套件失败）",
				v.PreservesSuiteHistory, v.SuiteCallCountDelta))

			out = append(out, fmt.Sprintf("【独立外部验证状态】模式:%s(%s) | 外部验证:%s(%s) | 效果:%s(%s)",
				interactionDeliveryModeLabel(v.Mode), SafeText(v.Mode),
				pres.VerifyStatusLabel, SafeText(v.VerificationStatus),
				interactionEffectStatusLabel(v.EffectStatus), SafeText(firstNonEmpty(v.EffectStatus, "-"))))
			if pres.Caveat != "" {
				out = append(out, "  核验说明："+SafeText(pres.Caveat))
			}
			if v.Mismatch || v.VerificationStatus == uiprotocol.InteractionDeliveryVerifyMismatch {
				out = append(out, "  ⚠ 证据不一致原因："+SafeText(firstNonEmpty(v.MismatchReason, "外部验证证据与原交付预期不一致，已停止后续动作。")))
			}
			if v.Summary != "" {
				out = append(out, "  最新回执摘要："+SafeText(v.Summary))
			}
			if v.LatestProposalID != "" || v.LatestReceiptID != "" {
				linkParts := []string{}
				if v.LatestProposalID != "" {
					linkParts = append(linkParts, fmt.Sprintf("提案:%s(%s)", SafeText(v.LatestProposalID), interactionProposalStatusLabel(v.LatestProposalStatus)))
				}
				if v.LatestReceiptID != "" {
					linkParts = append(linkParts, fmt.Sprintf("回执:%s(%s)", SafeText(v.LatestReceiptID), interactionReceiptStatusLabel(v.LatestReceiptStatus)))
				}
				if v.CheckedAt != nil && !v.CheckedAt.IsZero() {
					linkParts = append(linkParts, "核验时间:"+formatInteractionTime(*v.CheckedAt))
				}
				out = append(out, "  最新关联："+strings.Join(linkParts, " · "))
			}
			if len(v.EvidenceIDs) > 0 {
				shown := v.EvidenceIDs
				if len(shown) > 6 {
					shown = shown[len(shown)-6:]
				}
				out = append(out, fmt.Sprintf("  证据引用：%d 条（按 e 只读查看；最近: %s）", len(v.EvidenceIDs), SafeText(strings.Join(shown, ", "))))
			}
			if len(pres.MatchedReceipts) > 0 {
				out = append(out, fmt.Sprintf("  已执行外部动作记录（共 %d 步，通过断言 %d / 失败 %d）：",
					len(pres.MatchedReceipts), pres.PassedAssertionCount, pres.FailedAssertionCount))
				for _, r := range pres.MatchedReceipts {
					pCnt, fCnt, tCnt := countReceiptAssertions(r)
					stepLine := fmt.Sprintf("    - %s [%s/%s] %s",
						SafeText(r.ReceiptID),
						interactionReceiptStatusLabel(r.Status),
						interactionEffectStatusLabel(r.EffectStatus),
						SafeText(r.Action))
					if tCnt > 0 {
						stepLine += fmt.Sprintf(" (断言:%d/%d通过,失败%d)", pCnt, tCnt, fCnt)
					} else if receiptIsSingleReadWithoutBusinessAssertion(r) {
						stepLine += " (单次读取，无业务断言)"
					} else if receiptIsCodingStepWithoutBusinessAssertion(r) {
						stepLine += " (单步执行，无业务断言)"
					}
					if r.Summary != "" {
						stepLine += " · " + SafeText(clip(lineText(r.Summary), 64))
					}
					out = append(out, stepLine)
				}
			}
			if okGrant, grantReason := canGrantDeliveryVerify(v); !okGrant {
				out = append(out, "  ⚠ 已阻断后续核验："+SafeText(grantReason))
			} else if isDeliveryVerificationMismatch(v) {
				if newGrant, hasNew := it.postMismatchGrantForDelivery(v, "", "", "", nil); hasNew {
					if pres.PendingProposal != nil {
						out = append(out, fmt.Sprintf("  新一轮复核已就绪（新授权:%s，保留历史不一致记录；无断言单步成功不代表验证通过）：按 Enter 核查待审提案 %s，按 p 发起新断言提案，按 g 调整授权，按 e 看证据。",
							SafeText(newGrant.GrantID), SafeText(pres.PendingProposal.ProposalID)))
					} else {
						out = append(out, fmt.Sprintf("  新一轮复核已就绪（新授权:%s，保留历史不一致记录；无断言单步成功不代表验证通过）：按 p 发起新断言核验提案，按 g 调整授权，按 e 看证据。",
							SafeText(newGrant.GrantID)))
					}
				} else {
					_, proposeReason := it.canProposeDeliveryVerify(v, "", "", "", nil)
					out = append(out, "  ⚠ 旧授权已阻断后续核验："+SafeText(proposeReason))
					out = append(out, "  恢复操作：先按 e 查看只读证据（或按 c 只读核对）；确认后按 g 为本交付重新授予全新权限，再按 p 发起新断言核验。")
				}
			} else {
				if pres.PendingProposal != nil {
					out = append(out, fmt.Sprintf("  操作：按 Enter 核查待审提案 %s（单次审批），按 g 授权，按 p 发起下一步核验提案，按 e 看证据。",
						SafeText(pres.PendingProposal.ProposalID)))
				} else if v.Mode == uiprotocol.InteractionDeliveryModeCodingPreview {
					out = append(out, "  操作：按 g 授予本交付独立副本预览权限（服务端派生站点，不填 URL），按 p 发起交互、点击或断言回读提案，按 e 查看证据。")
				} else {
					out = append(out, "  操作：按 g 显式授权具体练习窗口 (PracticeWindow=true)，按 p 发起对客草稿填充提案（仅填充不发送），按 e 查看证据。")
				}
			}
		}
	}
	var wrapped []string
	for _, l := range out {
		wrapped = append(wrapped, wrap(l, w)...)
	}
	return wrapped
}

func (m *model) interactionScrollSlice(lines []string, offset *int) string {
	h := max(m.listHeight(), 6)
	if len(lines) <= h {
		*offset = 0
		return strings.Join(lines, "\n")
	}
	bodyH := max(h-1, 4)
	maxOff := max(len(lines)-bodyH, 0)
	if *offset > maxOff {
		*offset = maxOff
	}
	if *offset < 0 {
		*offset = 0
	}
	end := min(*offset+bodyH, len(lines))
	visible := append([]string(nil), lines[*offset:end]...)
	w := max(m.width-2, 20)
	indicator := clip(fmt.Sprintf("─ 滚动 %d-%d/%d 行（PgUp/PgDn 或 ↑↓） ─", *offset+1, end, len(lines)), w)
	visible = append(visible, indicator)
	return strings.Join(visible, "\n")
}

func shortHash(h string) string {
	h = SafeText(h)
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// --- 子视图渲染 ---

func (m *model) renderInteractionFormBody(headerLines []string, w int) (string, *tea.Cursor) {
	it := &m.board.interaction
	var fieldLines []string
	focusStart := 0
	focusInputRow := -1
	var focusCursorX int
	hasFocusCursor := false

	for i := range it.formFields {
		f := &it.formFields[i]
		resizeTextInput(&f.input, max(w-4, 10))
		prefix := "  "
		if i == it.formIdx {
			prefix = "> "
			focusStart = len(fieldLines)
		}
		fieldLines = append(fieldLines, clip(prefix+f.label, w))
		if i == it.formIdx && !it.formSensitiveBlocked {
			focusInputRow = len(fieldLines)
			if c := f.input.Cursor(); c != nil {
				focusCursorX = c.X + 2
				hasFocusCursor = true
			}
		}
		fieldLines = append(fieldLines, "  "+f.input.View())
	}

	totalH := max(m.listHeight(), 6)
	avail := max(totalH-len(headerLines), 2)
	if len(fieldLines) <= avail {
		it.formScrollY = 0
	} else {
		if focusStart < it.formScrollY {
			it.formScrollY = focusStart
		}
		if focusStart+2 > it.formScrollY+avail {
			it.formScrollY = focusStart + 2 - avail
		}
		maxOff := max(len(fieldLines)-avail, 0)
		if it.formScrollY > maxOff {
			it.formScrollY = maxOff
		}
		if it.formScrollY < 0 {
			it.formScrollY = 0
		}
	}
	end := min(it.formScrollY+avail, len(fieldLines))
	visibleFields := fieldLines[it.formScrollY:end]

	var cur *tea.Cursor
	if hasFocusCursor && focusInputRow >= it.formScrollY && focusInputRow < end {
		// 1-based，Header 占第 0 行
		row := len(headerLines) + (focusInputRow - it.formScrollY) + 1
		cur = tea.NewCursor(focusCursorX, row)
	}
	lines := make([]string, 0, len(headerLines)+len(visibleFields))
	lines = append(lines, headerLines...)
	lines = append(lines, visibleFields...)
	return strings.Join(lines, "\n"), cur
}

func (it *interactionState) formBindingSummaryLine() string {
	if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModeCodingPreview {
		return "目标来源：由服务端从真实交付与独立副本派生（禁止端上填写任意 URL 冒充交付）"
	}
	if it.formBindingIdx >= 0 && it.formBindingIdx < len(it.formBindings) {
		return fmt.Sprintf("可靠绑定 [Ctrl+B 切换 %d/%d]：%s",
			it.formBindingIdx+1, len(it.formBindings), formatInteractionBinding(it.formBindings[it.formBindingIdx]))
	}
	if len(it.formBindings) > 0 {
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModePresalesPractice {
			return fmt.Sprintf("已授权练习窗口 [Ctrl+B 选择]：已发现 %d 个练习窗口（如 %s）",
				len(it.formBindings), formatInteractionBinding(it.formBindings[0]))
		}
		return fmt.Sprintf("可靠绑定 [Ctrl+B 选择]：已发现 %d 项真实绑定（如 %s）",
			len(it.formBindings), formatInteractionBinding(it.formBindings[0]))
	}
	if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModePresalesPractice {
		return "⚠ 练习窗口绑定：尚无已标记 PracticeWindow=true 的练习窗口授权（请先 Esc 回交付区按 g 显式授权具体窗口）"
	}
	if it.currentTargetKind() == uiprotocol.InteractionTargetWindow {
		return "可靠窗口绑定：暂无已登记窗口候选，请填精确 AppID/WindowID/ContextID（禁止用标题代替 WindowID）"
	}
	return "站点绑定：可手动填写来源/地址与可选 ContextID"
}

func (it *interactionState) formSafeControlSummaryLine() string {
	if it.formSafeControlIdx >= 0 && it.formSafeControlIdx < len(it.formSafeControls) {
		return fmt.Sprintf("安全控件 [Ctrl+K 切换 %d/%d]：%s",
			it.formSafeControlIdx+1, len(it.formSafeControls),
			SafeText(formatInteractionControl(it.formSafeControls[it.formSafeControlIdx])))
	}
	if len(it.formSafeControls) > 0 {
		return fmt.Sprintf("安全控件 [Ctrl+K 选择]：已有 %d 个受信控件（如 %s）",
			len(it.formSafeControls), SafeText(formatInteractionControl(it.formSafeControls[0])))
	}
	return "安全控件 [Ctrl+K]：尚无缓存控件（可先执行只读观察并查看证据，或手动填写受信控件 ID）"
}

func (m *model) renderInteractionGrantForm() (string, *tea.Cursor) {
	it := &m.board.interaction
	w := max(m.width-2, 20)
	dLabel := "（无可用驱动）"
	if d, ok := it.currentDriver(); ok {
		st := "就绪"
		if !d.Enabled || !d.Available {
			st = "不可用"
		}
		dLabel = fmt.Sprintf("%s (%s v%s) [%s]", SafeText(firstNonEmpty(d.Title, d.ID)), SafeText(d.Kind), SafeText(d.Version), st)
	}
	check := func(bit int, label string) string {
		if it.formScopeMask&bit != 0 {
			return "[x]" + label
		}
		return "[ ]" + label
	}
	targetLabel := "站点 (site)"
	if it.currentTargetKind() == uiprotocol.InteractionTargetWindow {
		targetLabel = "应用窗口 (window)"
	}

	var header []string
	mode := it.formDeliveryMode()
	switch mode {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		dv := it.formDeliveryVerify
		title := fmt.Sprintf("授予编程预览核验权限 · 目标:%s (r%d) · 交付:%s v%d",
			SafeText(firstNonEmpty(it.goalTitle, it.goalID)), it.effectiveGoalRev(), SafeText(dv.DeliveryID), dv.DeliveryVersion)
		if it.formRegrantConfirmed {
			title += " [核对后重授]"
		}
		header = append(header, clip(title, w))
		header = append(header, clip("模式 [Ctrl+V]：编程商品卡预览 (coding_preview · allowed_targets 留空由服务端派生)", w))
	case uiprotocol.InteractionDeliveryModePresalesPractice:
		dv := it.formDeliveryVerify
		title := fmt.Sprintf("授予客服练习窗口权限 · 目标:%s (r%d) · 交付:%s v%d",
			SafeText(firstNonEmpty(it.goalTitle, it.goalID)), it.effectiveGoalRev(), SafeText(dv.DeliveryID), dv.DeliveryVersion)
		if it.formRegrantConfirmed {
			title += " [核对后重授]"
		}
		header = append(header, clip(title, w))
		header = append(header, clip(fmt.Sprintf("模式 [Ctrl+V]：客服练习窗口 (presales_practice · 单店:%s · 严禁发送)",
			SafeText(firstNonEmpty(dv.Store, "获准单店"))), w))
	default:
		header = append(header, clip(fmt.Sprintf("授予工具权限 · 目标:%s (r%d) · TTL上限:24h(86400s)", SafeText(firstNonEmpty(it.goalTitle, it.goalID)), it.effectiveGoalRev()), w))
		if v, ok := it.latestGrantableDelivery(); ok {
			header = append(header, clip(fmt.Sprintf("模式 [Ctrl+V]：普通独立授权（可切换为交付 %s v%d 核验授权）", SafeText(v.DeliveryID), v.DeliveryVersion), w))
		}
	}
	header = append(header, clip("驱动 [Ctrl+D/F2]："+dLabel, w))
	header = append(header, clip(fmt.Sprintf("作用域 [F3/F4/F5]：%s  %s  %s",
		check(1, "观察(observe)"), check(2, "截图(screenshot)"), check(4, "交互(interact)")), w))
	if mode != uiprotocol.InteractionDeliveryModeCodingPreview {
		targetLine := "目标类型 [Ctrl+T]：" + targetLabel
		if it.currentTargetKind() == uiprotocol.InteractionTargetWindow {
			pwMark := "[ ]普通窗口"
			if it.formPracticeWindow {
				pwMark = "[x]练习窗口(PracticeWindow=true)"
			}
			targetLine += "  |  练习窗 [Ctrl+P]：" + pwMark
		}
		header = append(header, clip(targetLine, w))
	}
	header = append(header, clip(it.formBindingSummaryLine(), w))
	if it.formSensitiveBlocked {
		header = append(header, clip("⚠ "+SafeText(it.formSensitiveReason)+"（已清空并锁定，请按 Esc 退出）", w))
		header = append(header, clip(interactionCredentialHint, w))
	}
	header = append(header, strings.Repeat("─", min(w, 72)))
	return m.renderInteractionFormBody(header, w)
}

func (m *model) renderInteractionProposeForm() (string, *tea.Cursor) {
	it := &m.board.interaction
	w := max(m.width-2, 20)
	dLabel := "（无可用驱动）"
	if d, ok := it.currentDriver(); ok {
		st := "就绪"
		if !d.Enabled || !d.Available {
			st = "不可用"
		}
		dLabel = fmt.Sprintf("%s (%s v%s) [%s]", SafeText(firstNonEmpty(d.Title, d.ID)), SafeText(d.Kind), SafeText(d.Version), st)
	}
	targetLabel := "站点 (site)"
	if it.currentTargetKind() == uiprotocol.InteractionTargetWindow {
		targetLabel = "应用窗口 (window)"
	}
	action := it.currentAction()
	actLabel := SafeText(firstNonEmpty(action, "（无兼容动作）"))
	if reqScope, ok := interactionRequiredScope(action); ok {
		actLabel += fmt.Sprintf("（需:%s）", reqScope)
	}
	mode := it.formDeliveryMode()
	actionLine := fmt.Sprintf("动作 [Ctrl+A]：%s  |  目标类型 [Ctrl+T]：%s", actLabel, targetLabel)
	if mode == uiprotocol.InteractionDeliveryModeCodingPreview {
		actionLine = fmt.Sprintf("动作 [Ctrl+A]：%s  |  断言 [Ctrl+E]：%s", actLabel, interactionAssertKindLabel(it.currentAssertKind()))
	} else if mode == uiprotocol.InteractionDeliveryModePresalesPractice {
		actionLine = "动作：input（仅定向填充对客草稿，严禁点击或发送）"
	}
	if action == uiprotocol.InteractionActionInput {
		clearStr := "否"
		if it.formClear {
			clearStr = "是"
		}
		actionLine += fmt.Sprintf("  |  清空 [Ctrl+L]：%s", clearStr)
	}

	var header []string
	switch mode {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		dv := it.formDeliveryVerify
		header = append(header, clip(fmt.Sprintf("编程商品卡预览核验提案（不直接执行）· 交付:%s v%d (r%d)",
			SafeText(dv.DeliveryID), dv.DeliveryVersion, it.effectiveGoalRev()), w))
		header = append(header, clip("驱动 [Ctrl+D]："+dLabel+"  |  [Ctrl+V 切回独立动作]", w))
	case uiprotocol.InteractionDeliveryModePresalesPractice:
		dv := it.formDeliveryVerify
		header = append(header, clip(fmt.Sprintf("客服草稿填入练习窗口提案（不直接执行/严禁发送）· 交付:%s v%d (单店:%s)",
			SafeText(dv.DeliveryID), dv.DeliveryVersion, SafeText(firstNonEmpty(dv.Store, "获准单店"))), w))
		header = append(header, clip("驱动 [Ctrl+D]："+dLabel+"  |  正文由服务端提取，不含内部依据、不记入证据", w))
	default:
		header = append(header, clip(fmt.Sprintf("发起结构化动作提案（绝不直接执行）· 目标:%s (r%d)", SafeText(firstNonEmpty(it.goalTitle, it.goalID)), it.effectiveGoalRev()), w))
		drvLine := "驱动 [Ctrl+D]：" + dLabel
		if v, ok := it.latestProposableDelivery(); ok {
			drvLine += fmt.Sprintf("  |  [Ctrl+V 绑定交付 %s v%d]", SafeText(v.DeliveryID), v.DeliveryVersion)
		}
		header = append(header, clip(drvLine, w))
	}
	header = append(header, clip(actionLine, w))
	header = append(header, clip(it.formBindingSummaryLine(), w))
	if interactionActionSupportsControl(action) && (mode != "" || len(it.formSafeControls) > 0) {
		header = append(header, clip(it.formSafeControlSummaryLine(), w))
	}
	if it.formSensitiveBlocked {
		header = append(header, clip("⚠ "+SafeText(it.formSensitiveReason)+"（已清空并锁定，禁止重发，请按 Esc 退出）", w))
		header = append(header, clip(interactionCredentialHint, w))
	} else if mode == "" {
		header = append(header, clip("安全边界：通用动作仅允许非敏感输入，禁止密码/密钥/敏感控件（"+interactionCredentialHint+"）", w))
	}
	header = append(header, strings.Repeat("─", min(w, 72)))
	return m.renderInteractionFormBody(header, w)
}

func (m *model) renderInteractionReview() string {
	it := &m.board.interaction
	w := max(m.width-2, 20)
	if it.reviewProposal == nil {
		return "（无待核查提案，按 Esc 返回）"
	}
	p := it.reviewProposal
	now := interactionNow()
	grantMatch := evaluateInteractionGrantMatchWithContext(*p, it.data.Grants, it.data.Drivers, it.pendingRevokeGrantID(), now)
	grantLine := "授权范围：⚠ " + SafeText(grantMatch.reason)
	if grantMatch.matched {
		grantLine = "授权范围：" + SafeText(grantMatch.reason)
	}
	if p.Delivery != nil {
		if live, found := findDeliveryVerification(it.data.DeliveryVerifications, p.Delivery.DeliveryID, p.Delivery.DeliveryVersion); found && isDeliveryVerificationMismatch(live) {
			if newGrant, okNew := it.postMismatchGrantForDelivery(live, p.RequiredScope, p.DriverID, p.DriverVersion, &p.Target); okNew {
				if p.Delivery.Mode == uiprotocol.InteractionDeliveryModePresalesPractice {
					grantLine = fmt.Sprintf("授权范围：有效复验练习窗口新授权 %s（PracticeWindow=true，范围:%s，到期:%s）",
						SafeText(newGrant.GrantID), strings.Join(newGrant.Scopes, ","), formatInteractionTime(newGrant.ExpiresAt))
				} else {
					grantLine = fmt.Sprintf("授权范围：有效复验新授权 %s（范围:%s，到期:%s）",
						SafeText(newGrant.GrantID), strings.Join(newGrant.Scopes, ","), formatInteractionTime(newGrant.ExpiresAt))
				}
			} else {
				grantLine = "授权范围：⚠ 失配前旧授权已阻断，当前缺少失配后覆盖本动作的新有效授权。"
			}
		}
	}

	targetSummary := formatInteractionTarget(p.Target)
	if p.Target.Kind == "" && p.ImpactPreview.TargetLabel != "" {
		targetSummary = p.ImpactPreview.TargetLabel
	}
	controlSummary := firstNonEmpty(p.ImpactPreview.ControlLabel, formatInteractionControl(p.Control))
	if p.Control.Role != "" && !strings.Contains(controlSummary, p.Control.Role) {
		controlSummary += " [role=" + p.Control.Role + "]"
	}
	if p.Control.Locator != "" && !strings.Contains(controlSummary, p.Control.Locator) {
		controlSummary += " [locator=" + p.Control.Locator + "]"
	}

	deadlineLine := fmt.Sprintf("提案期限：创建 %s | 有效期至 %s",
		formatInteractionTime(p.CreatedAt), formatInteractionTime(p.ExpiresAt))
	if !p.CreatedAt.IsZero() && !p.ExpiresAt.IsZero() && p.ExpiresAt.After(p.CreatedAt) {
		deadlineLine += fmt.Sprintf("（窗口 %s）", p.ExpiresAt.Sub(p.CreatedAt).Round(time.Second))
	}

	expired := interactionProposalExpired(*p, now)
	deliveryBlock := it.deliveryApprovalBlockReason(*p)
	sens, sensReason := inspectProposalSensitivity(*p)
	var sensLines []string
	var confirmLine string
	switch {
	case sens:
		sensLines = []string{
			fmt.Sprintf("真实敏感状态：⚠ 敏感/受限（Params.Sensitive=%t Control.Sensitive=%t；%s）",
				p.NormalizedParams.Sensitive, p.Control.Sensitive, SafeText(sensReason)),
			"凭据入口提示：" + interactionCredentialHint,
		}
		confirmLine = "确认操作：已阻断批准（禁止经通用通道执行敏感操作）；按 n 拒绝提案，按 Esc 取消弹窗。"
	case expired:
		sensLines = []string{
			fmt.Sprintf("真实敏感状态：非敏感（Params.Sensitive=%t，Control.Sensitive=%t）",
				p.NormalizedParams.Sensitive, p.Control.Sensitive),
		}
		confirmLine = "确认操作：已阻断批准（提案已过期，过期不重试）；请按 Esc 取消弹窗。"
	case deliveryBlock != "":
		sensLines = []string{
			fmt.Sprintf("真实敏感状态：非敏感（Params.Sensitive=%t，Control.Sensitive=%t）",
				p.NormalizedParams.Sensitive, p.Control.Sensitive),
		}
		confirmLine = "确认操作：已阻断批准（" + SafeText(deliveryBlock) + "）；按 n 拒绝提案，按 Esc 取消弹窗。"
	default:
		sensLines = []string{
			fmt.Sprintf("真实敏感状态：非敏感（Params.Sensitive=%t，Control.Sensitive=%t，未命中敏感控件/凭据）",
				p.NormalizedParams.Sensitive, p.Control.Sensitive),
		}
		confirmLine = "确认操作：按 y 单独批准本次执行，按 n 拒绝提案，按 Esc 取消弹窗（绝不批准）。"
	}

	expectedLine := SafeText(p.Expected.Summary)
	if len(p.Expected.Assertions) > 0 {
		expectedLine += fmt.Sprintf("（含 %d 条核验断言）", len(p.Expected.Assertions))
	}

	raw := []string{
		fmt.Sprintf("核查受控动作提案 · %s（Esc 取消不批准）", SafeText(p.ProposalID)),
		strings.Repeat("─", min(w, 72)),
	}
	if expired {
		raw = append(raw, "⚠ 提案已过期：有效期已过，禁止批准或自动重试；按 Esc 关闭弹窗。")
	}
	if deliveryBlock != "" {
		raw = append(raw, "⚠ 交付绑定状态拦截："+SafeText(deliveryBlock))
	}
	for _, live := range it.data.Proposals {
		if live.ProposalID == p.ProposalID && live.Status != "pending" {
			raw = append(raw, fmt.Sprintf("⚠ 实时状态变更：该提案当前已变为「%s(%s)」，不可再批准；按 Esc 关闭弹窗。",
				interactionProposalStatusLabel(live.Status), SafeText(live.Status)))
			break
		}
	}
	raw = append(raw,
		fmt.Sprintf("影响范围：目标 %s (r%d) | 作用域:%s(%s) | 副作用:%s",
			SafeText(p.GoalID), p.GoalRevision, SafeText(p.RequiredScope),
			SafeText(interactionScopeLabel(p.RequiredScope)),
			SafeText(interactionSideEffectLabel(p.ImpactPreview.SideEffectLevel))),
		grantLine,
	)
	if p.Delivery != nil {
		raw = append(raw,
			"交付核验绑定："+formatDeliveryBindingSummary(p.Delivery),
		)
		if p.Delivery.Mode == uiprotocol.InteractionDeliveryModeCodingPreview {
			raw = append(raw, fmt.Sprintf("  编程交付核验：独立副本只读预览（补丁:%s · 预览摘要:%s · 绝不改原工程）",
				shortHash(p.Delivery.PatchDigest), shortHash(p.Delivery.PreviewDigest)))
			if p.Delivery.PreviewURL != "" {
				raw = append(raw, "  冻结预览地址："+SafeText(p.Delivery.PreviewURL))
			}
		} else if p.Delivery.Mode == uiprotocol.InteractionDeliveryModePresalesPractice {
			raw = append(raw, fmt.Sprintf("  客服练习窗口核验：获准单店 %s · 练习窗口=%t · 仅填入对客正文（不含内部依据、严禁发送、证据不记正文）",
				SafeText(firstNonEmpty(p.Delivery.Store, "-")), p.Delivery.PracticeWindow))
		}
	}
	raw = append(raw,
		fmt.Sprintf("驱动与实例：%s v%s（驱动实例:%s） | 后台实例:%s",
			SafeText(p.DriverID), SafeText(p.DriverVersion), SafeText(firstNonEmpty(p.DriverInstanceID, "-")),
			SafeText(firstNonEmpty(it.instanceID, "-"))),
		fmt.Sprintf("作用对象：%s", SafeText(targetSummary)),
		fmt.Sprintf("控件对象：%s", SafeText(controlSummary)),
		fmt.Sprintf("具体动作：%s — %s", SafeText(p.Action), SafeText(firstNonEmpty(p.ImpactPreview.ActionSummary, p.ParamsSummary))),
		fmt.Sprintf("输入影响：%s", SafeText(firstNonEmpty(p.ImpactPreview.InputPreview, p.ParamsSummary, "（无文本输入）"))),
		fmt.Sprintf("预期结果：%s", expectedLine),
	)
	for _, a := range p.Expected.Assertions {
		raw = append(raw, fmt.Sprintf("  核验断言：%s [%s] 期望=%s",
			SafeText(a.Kind), SafeText(firstNonEmpty(a.ControlID, "-")), SafeText(a.ExpectedValue)))
	}
	raw = append(raw,
		fmt.Sprintf("不可逆提示：%s", SafeText(firstNonEmpty(p.ImpactPreview.IrreversibleNote, "请确认外部状态可能无法自动回滚。"))),
		deadlineLine,
	)
	raw = append(raw, sensLines...)
	raw = append(raw,
		fmt.Sprintf("展示摘要绑定：%s", SafeText(p.PresentationDigest)),
		strings.Repeat("─", min(w, 72)),
		confirmLine,
	)
	var lines []string
	for _, l := range raw {
		lines = append(lines, wrap(l, w)...)
	}
	return m.interactionScrollSlice(lines, &it.scrollY)
}

func (m *model) renderInteractionConfirm() string {
	it := &m.board.interaction
	w := max(m.width-2, 20)
	if it.confirm == nil {
		return "（无待确认操作，按 Esc 返回）"
	}
	var lines []string
	lines = append(lines, wrap(it.confirm.title, w)...)
	lines = append(lines, strings.Repeat("─", min(w, 72)))
	for _, s := range it.confirm.summary {
		lines = append(lines, wrap(s, w)...)
	}
	lines = append(lines, strings.Repeat("─", min(w, 72)))
	if it.confirm.kind == interactionConfirmDeliveryRegrant {
		lines = append(lines, wrap("按 y 或 Enter 确认进入全新授权表单（不会自动重派），按 n 或 Esc 取消。", w)...)
	} else {
		lines = append(lines, wrap("按 y 或 Enter 确认执行，按 n 或 Esc 取消不执行。", w)...)
	}
	return m.interactionScrollSlice(lines, &it.confirmScrollY)
}

func (m *model) renderInteractionEvidence() string {
	it := &m.board.interaction
	w := max(m.width-2, 20)
	if it.evidenceLoading {
		return "正在通过私有证据接口加载证据（不含本机路径）…"
	}
	if it.evidenceErr != "" {
		return "加载证据失败：" + SafeText(it.evidenceErr) + "\n\n按 Esc 返回。"
	}
	if it.evidenceOut == nil {
		return "（暂无证据内容，按 Esc 返回）"
	}
	ev := it.evidenceOut.Evidence
	raw := []string{
		fmt.Sprintf("私有证据只读查看 · %s（不含本机文件路径）", SafeText(ev.EvidenceID)),
		strings.Repeat("─", min(w, 72)),
		fmt.Sprintf("目标：%s  提案：%s  回执：%s", SafeText(ev.GoalID), SafeText(ev.ProposalID), SafeText(ev.ReceiptID)),
		fmt.Sprintf("类型：%s (%s)  大小：%d B  SHA256：%s", SafeText(ev.Kind), SafeText(ev.MediaType), ev.ByteSize, shortHash(ev.SHA256)),
		fmt.Sprintf("摘要：%s", SafeText(ev.Summary)),
		strings.Repeat("─", min(w, 72)),
	}
	if len(it.evidenceOut.SafeControls) > 0 {
		raw = append(raw, fmt.Sprintf("解析到的安全控件 (%d 个，返回提案表单按 Ctrl+K 可直接选用，不含敏感/密码控件)：", len(it.evidenceOut.SafeControls)))
		for _, sc := range it.evidenceOut.SafeControls {
			if sens, _ := isSensitiveInteractionControl(sc); sens {
				continue
			}
			raw = append(raw, "  · "+SafeText(formatInteractionControl(sc)))
		}
		raw = append(raw, strings.Repeat("─", min(w, 72)))
	}
	if it.evidenceOut.Encoding == uiprotocol.InteractionEvidenceEncodingUTF8 && it.evidenceOut.Text != "" {
		raw = append(raw, SafeText(it.evidenceOut.Text))
	} else if it.evidenceOut.Encoding == uiprotocol.InteractionEvidenceEncodingBase64 {
		raw = append(raw, fmt.Sprintf("[二进制/图像证据已脱敏展示：%s，%d 字节，编码 base64，不输出原始字节或本机路径]",
			SafeText(ev.MediaType), ev.ByteSize))
	} else {
		raw = append(raw, "（无文本正文）")
	}
	var lines []string
	for _, l := range raw {
		lines = append(lines, wrap(l, w)...)
	}
	return m.interactionScrollSlice(lines, &it.evidenceY)
}
