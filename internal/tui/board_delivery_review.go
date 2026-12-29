package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

type boardDeliveryReviewState struct {
	back     boardScreen
	ready    bool
	revision uint64
	digest   string
	cursor   int
	checked  []int
	reason   textinput.Model
}

func boardCurrentReviewDelivery(g uiprotocol.BoardGoal) (uiprotocol.BoardDelivery, bool) {
	var latest uiprotocol.BoardDelivery
	presales := g.Suite != nil && g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID
	for _, d := range g.Deliveries {
		matches := presales && d.Kind == "presales_draft" ||
			!presales && d.Kind == "coding_patch" && g.CurrentTask != nil && d.TaskID == g.CurrentTask.TaskID
		if matches && d.Version >= latest.Version {
			latest = d
		}
	}
	return latest, latest.ID != ""
}

func (m *model) openBoardDeliveryReview(back boardScreen) tea.Cmd {
	g, ok := m.requireBoardGoal("复核交付")
	if !ok {
		return nil
	}
	d, ok := boardCurrentReviewDelivery(g)
	if !ok {
		m.board.notice = "当前目标没有可复核的交付。"
		return nil
	}
	digest := ""
	if d.Review != nil {
		digest = d.Review.ReviewDigest
	}
	m.board.deliveryReview = boardDeliveryReviewState{
		back: back, revision: g.Revision, digest: digest, reason: newBoardInput("说明交付的具体缺陷", 4096),
	}
	m.board.screen, m.board.detailY = boardScreenDeliveryReview, 0
	return m.startBoardGet(uiprotocol.BoardGetArgs{GoalID: g.ID, IncludeClosed: true}, false, 0)
}

func (m *model) handleBoardDeliveryReviewKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	state := &m.board.deliveryReview
	g, ok := m.selectedBoardGoal()
	d, found := boardCurrentReviewDelivery(g)
	review := d.Review
	key := msg.String()
	if key == "ctrl+r" && ok {
		return m, m.openBoardDeliveryReview(state.back)
	}
	if key == "esc" {
		if state.reason.Focused() {
			state.reason.Blur()
			return m, nil
		}
		m.board.screen, m.board.detailY = state.back, 0
		return m, nil
	}
	if !ok || !found || review == nil {
		return m, nil
	}
	if !state.ready || m.board.loading || m.board.backendChanged {
		return m, nil
	}
	if state.revision != g.Revision || state.digest != review.ReviewDigest {
		m.board.notice = "交付复核信息已变化，请按 Ctrl+R 重新核对。"
		return m, nil
	}
	if state.reason.Focused() && key != "enter" {
		var cmd tea.Cmd
		state.reason, cmd = state.reason.Update(msg)
		return m, cmd
	}
	switch key {
	case "pgup", "pgdown":
		m.scrollBoardDetail(key)
	case "up", "down":
		state.cursor = min(max(state.cursor+stepDir(key == "up"), 0), max(len(g.Acceptance)-1, 0))
	case "space", " ":
		if state.cursor < len(g.Acceptance) {
			if i := slices.Index(state.checked, state.cursor); i >= 0 {
				state.checked = slices.Delete(state.checked, i, i+1)
			} else {
				state.checked = append(state.checked, state.cursor)
			}
		}
	case "r":
		if review.CanReturn && review.ReviewDigest != "" {
			state.reason.Focus()
			return m, textinput.Blink
		}
	case "enter":
		args := uiprotocol.BoardApplyArgs{
			GoalID: g.ID, ExpectedRevision: g.Revision, DeliveryID: d.ID,
			DeliveryVersion: d.Version, ReviewDigest: review.ReviewDigest,
			CheckedCriteria: slices.Clone(state.checked),
		}
		slices.Sort(args.CheckedCriteria)
		title := "确认接受交付"
		if d.Kind == "presales_draft" {
			title = "确认采纳客服草稿"
		}
		summary := []string{fmt.Sprintf("%s · 原目标修订 %d · 交付 v%d", SafeText(g.Title), g.Revision, d.Version)}
		if state.reason.Focused() {
			args.Reason = strings.TrimSpace(state.reason.Value())
			if !review.CanReturn || review.ReviewDigest == "" || args.Reason == "" || len(args.Reason) > 4096 {
				m.board.notice = "退回需要有效的复核摘要和具体原因，原因最多 4096 字节。"
				return m, nil
			}
			args.Action = uiprotocol.BoardActionReturnDelivery
			title = "确认退回交付"
			summary = append(summary, "退回原因："+SafeText(args.Reason))
			state.reason.Blur()
		} else {
			if !review.CanAccept || review.ReviewDigest == "" || len(state.checked) != len(g.Acceptance) {
				m.board.notice = "当前不能接受，请核对原目标验收条件和独立证据。"
				return m, nil
			}
			args.Action = uiprotocol.BoardActionAcceptDelivery
			summary = append(summary, fmt.Sprintf("已人工核对 %d 项文字验收条件；确认接受此版本。", len(state.checked)))
			if d.Kind == "presales_draft" {
				summary = append(summary, "只记录客服决定，不对客发送。")
			}
		}
		m.openBoardConfirm(boardConfirmSpec{title: title, summary: summary, args: args, backTo: boardScreenDeliveryReview},
			"按 y 或 Enter 提交决定，Esc 返回复核。")
	}
	return m, nil
}

func writeBoardDeliveryReview(b *strings.Builder, d uiprotocol.BoardDelivery, indent string) {
	review := d.Review
	if review == nil {
		if d.Kind == "coding_patch" {
			fmt.Fprintln(b, indent+"用户复核状态未知。")
		}
		return
	}
	status := map[string]string{"pending": "待你复核", "blocked": "复核受阻", "accepted": "用户已接受", "returned": "用户已退回"}
	label := firstNonEmpty(status[review.Status], "用户复核状态未知")
	if d.Kind == "presales_draft" && review.Status == uiprotocol.BoardDeliveryReviewAccepted {
		label = "客服已采纳草稿"
	}
	fmt.Fprintln(b, indent+label)
	if review.ReviewedAt != nil {
		fmt.Fprintln(b, indent+"决定时间："+review.ReviewedAt.Format("2006-01-02 15:04:05Z07:00"))
	}
	if review.Reason != "" {
		fmt.Fprintln(b, indent+SafeText(review.Reason))
	}
	if d.Kind == "coding_patch" && len(review.Criteria) == 0 {
		fmt.Fprintln(b, indent+"核验方法：当前复核未列出分项核验方法。")
	}
	if review.Evidence != nil && review.Evidence.ReportRef != "" {
		fmt.Fprintf(b, "%s实际证据：独立报告 %s · 摘要 %s\n", indent,
			SafeText(review.Evidence.ReportRef), emptyDash(SafeText(review.Evidence.ReportDigest)))
	}
	for _, item := range review.Criteria {
		status := map[string]string{"passed": "通过", "missing": "未验", "failed": "失败"}
		fmt.Fprintf(b, "%s%s · %s · 范围：%s\n", indent, SafeText(item.Label), firstNonEmpty(status[item.Status], "状态未知"), SafeText(item.Scope))
		if item.VerifierRef == "" {
			fmt.Fprintln(b, indent+"尚未记录核验方法或验收器。")
		} else {
			fmt.Fprintln(b, indent+"登记验收器："+SafeText(item.VerifierRef)+"。当前记录未展开具体核验步骤。")
		}
		if item.Reason != "" {
			fmt.Fprintln(b, indent+SafeText(item.Reason))
		}
		if item.Evidence != nil {
			fmt.Fprintf(b, "%s回执：%s · 独立报告：%s · 冻结候选：%s\n", indent,
				emptyDash(SafeText(item.Evidence.ReceiptRef)), emptyDash(SafeText(item.Evidence.ReportRef)),
				emptyDash(SafeText(item.Evidence.CandidateID)))
			fmt.Fprintf(b, "%s回执摘要：%s · 报告摘要：%s\n", indent,
				emptyDash(SafeText(item.Evidence.ReceiptDigest)), emptyDash(SafeText(item.Evidence.ReportDigest)))
		} else {
			fmt.Fprintln(b, indent+"当前版本没有对应证据。")
		}
	}
	for _, limit := range review.Limitations {
		fmt.Fprintln(b, indent+SafeText(limit))
	}
	for index, item := range review.Acceptance {
		label := "未核对"
		if slices.Contains(review.CheckedCriteria, index) {
			label = "已核对"
		}
		fmt.Fprintf(b, "%s%s · %s\n", indent, label, SafeText(item))
	}
}

func (m *model) renderBoardDeliveryReview() string {
	state := &m.board.deliveryReview
	g, _ := m.selectedBoardGoal()
	d, _ := boardCurrentReviewDelivery(g)
	var b strings.Builder
	fmt.Fprintf(&b, "【交付复核】%s · 原目标修订 %d · 交付 v%d\n", SafeText(g.Title), g.Revision, d.Version)
	fmt.Fprintln(&b, "当前目标："+SafeText(firstNonEmpty(g.Objective, "尚未记录目标正文。")))
	if d.Kind == "presales_draft" && state.ready && !m.board.loading && !m.board.backendChanged && d.Draft != "" {
		fmt.Fprintf(&b, "资料修订 %s · 对客草稿\n%s\n", SafeText(d.SourceRevision), SafeText(d.Draft))
		fmt.Fprintln(&b, "内部查证依据")
		for _, ev := range d.Evidence {
			fmt.Fprintln(&b, SafeText(ev.Snippet))
		}
		for _, item := range d.PendingChecks {
			fmt.Fprintln(&b, SafeText(item))
		}
	}
	for _, item := range g.Constraints {
		fmt.Fprintln(&b, "约束："+SafeText(item))
	}
	fmt.Fprintln(&b, "验收标准")
	if len(g.Acceptance) == 0 {
		fmt.Fprintln(&b, "原目标没有文字验收条目；接受仍需明确确认。")
	}
	for i, item := range g.Acceptance {
		mark := "[ ]"
		if slices.Contains(state.checked, i) {
			mark = "[x]"
		}
		fmt.Fprintln(&b, selectMark(i == state.cursor)+mark+" "+SafeText(item))
	}
	if d.Review == nil || len(d.Review.Criteria) == 0 {
		for _, item := range g.RequiredChecks {
			fmt.Fprintf(&b, "%s · 状态未知 · 核验范围：%s\n", SafeText(item.Label), SafeText(item.Scope))
			if item.VerifierRef != "" {
				fmt.Fprintln(&b, "登记验收器："+SafeText(item.VerifierRef)+"，尚无独立回执。")
			} else {
				fmt.Fprintln(&b, "尚未记录核验方法或验收器。")
			}
		}
	}
	writeBoardDeliveryReview(&b, d, "")
	head := "↑↓ 选条目 · 空格 核对 · PgUp/PgDn 卷动 · Ctrl+R 重读 · Esc 返回"
	if d.Review != nil && d.Review.CanAccept {
		if d.Kind == "presales_draft" {
			head += " · Enter 采纳"
		} else {
			head += " · Enter 接受"
		}
	}
	if d.Review != nil && d.Review.CanReturn {
		head += " · r 退回"
	}
	if state.reason.Focused() {
		head = "退回原因 · Enter 核对提交 · Esc 结束填写\n" + state.reason.View()
	}
	// Keep the selected text criterion in view while navigating the checklist.
	offset := max(m.board.detailY, state.cursor-max(m.listHeight()-6, 0))
	lines := wrap(b.String(), max(m.width-2, 12))
	offset = min(offset, max(len(lines)-1, 0))
	return fitLines(append(strings.Split(head, "\n"), lines[offset:]...), m.listHeight(), m.width)
}
