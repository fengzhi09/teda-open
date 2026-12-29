package tui

import (
	"context"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const (
	historyMaxPages       = 5
	tedaHistoryMaxEntries = 400
	tedaHistoryMaxPages   = 400
)

func isTedaHistoryProvider(provider string) bool {
	return strings.TrimSpace(provider) == "teda"
}

func isTedaHistoryMsg(msg historyReadMsg) bool {
	return isTedaHistoryProvider(firstNonEmpty(msg.openOut.Source.Provider, msg.cand.Provider))
}

func isTedaHistoryInfoNote(msg string) bool {
	return strings.HasPrefix(msg, "本快照来自 TEDA 本机对话历史") ||
		strings.HasPrefix(msg, "行号是本次冻结的逻辑证据行")
}

func splitTedaHistoryNotes(gaps []uiprotocol.Gap) (notes []string, realGaps []uiprotocol.Gap) {
	for _, gap := range gaps {
		msg := strings.TrimSpace(gap.Message)
		if gap.Line == 0 && isTedaHistoryInfoNote(msg) {
			if msg != "" {
				notes = append(notes, msg)
			}
			continue
		}
		realGaps = append(realGaps, gap)
	}
	return notes, realGaps
}

type historyReadMsg struct {
	gen       int
	cand      Candidate
	openOut   uiprotocol.SessionOpenOut
	entries   []uiprotocol.Entry
	partial   bool
	gapsCount int
	truncated bool
	err       error
}

func (m *model) dispatchChatSessionView(match Match, aliasOf string) tea.Cmd {
	st := &m.chat.menu
	if st.active && st.match == match {
		if st.loading {
			m.chat.notice = "正在按当前访问范围读取 session 历史候选（未发送给聊天模型）…"
			return nil
		}
		// 显式 #ID 引用必须原样精确命中；大小写不符时不得回退打开另一条同名历史。
		if match.HasID && match.ExplicitID != "" {
			cand, ok := st.selected()
			if !ok || cand.ID != match.ExplicitID {
				m.chat.notice = "未找到会话引用 " + SafeText(match.ExplicitID) +
					"（区分大小写；可改用 L@session 关键词搜索，未发送给聊天模型，草稿已保留）。"
				return nil
			}
		}
		if cand, ok := st.selected(); ok {
			return m.openChatSessionHistory(cand, match.Operation, aliasOf)
		}
		if len(st.gaps) > 0 {
			m.chat.notice = SafeText(st.gaps[0]) + "（未发送给聊天模型，草稿已保留）"
		} else {
			m.chat.notice = "当前工作区没有匹配的 session 历史候选（未发送给聊天模型，草稿已保留）。"
		}
		return nil
	}
	st.dismissed = false
	cmd := m.syncChatMenu()
	if len(st.gaps) > 0 {
		m.chat.notice = SafeText(st.gaps[0]) + "（未发送给聊天模型，草稿已保留）"
	} else if st.loading {
		m.chat.notice = "正在按当前访问范围读取 session 历史候选（未发送给聊天模型）…"
	} else {
		m.chat.notice = "当前工作区没有匹配的 session 历史候选（未发送给聊天模型，草稿已保留）。"
	}
	return cmd
}

func (m *model) openChatSessionHistory(cand Candidate, op Operation, aliasOf string) tea.Cmd {
	m.setRef(Ref{
		Operation: op,
		Resource:  cand.Resource,
		Provider:  cand.Provider,
		ID:        cand.ID,
		SourceRef: cand.SourceRef,
	})
	prefix := ""
	if aliasOf != "" {
		prefix = "规范拼法为 session · "
	}
	if !cand.Openable || strings.TrimSpace(cand.SourceRef) == "" {
		m.openChatMetadataHistory(cand, prefix)
		return nil
	}
	m.cancelReader()
	m.reader.gen++
	gen := m.reader.gen
	m.reader.loading = true
	m.chat.notice = prefix + "已记录只读引用 " + SafeText(refText(cand)) + "，正在只读查看（不发送给聊天模型）"

	title := firstNonEmpty(cand.Label, cand.ID, "历史会话")
	origin := []string{
		fmt.Sprintf("来源：%s · ID：%s · 正在安全读取只读历史…", SafeText(firstNonEmpty(cand.Provider, "未知")), SafeText(firstNonEmpty(cand.ID, "无"))),
		"操作：↑↓ / PgUp / PgDn 滚动 · Esc 返回对话（转录与草稿已保留，不发给聊天模型）",
	}
	body := "正在通过后台只读时间线通道加载会话内容，请稍候…\n（仅在当前界面只读展示脱敏摘要，不向聊天模型发送任何历史内容。）"
	if isTedaHistoryProvider(cand.Provider) {
		body = "正在通过后台只读通道加载本机脱敏对话历史，请稍候…\n（仅在当前项目界面只读回看，不支持续接，也不向聊天模型发送任何历史内容。）"
	}
	m.openChatReader(title, origin, body, "正在只读读取历史会话，Esc 取消并返回对话")

	ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
	m.reader.cancel = cancel
	client, leases, sourceRef := m.client, m.leases, cand.SourceRef
	return func() tea.Msg {
		defer cancel()
		var openOut uiprotocol.SessionOpenOut
		if err := client.Call(ctx, uiprotocol.FuncSessionOpen, uiprotocol.SessionOpenArgs{SourceRef: sourceRef}, &openOut); err != nil {
			return historyReadMsg{gen: gen, cand: cand, err: err}
		}
		snapRef := openOut.SnapshotRef
		if snapRef != "" {
			if !leases.track(snapRef) {
				releaseSnapshots(client, []string{snapRef})
				return historyReadMsg{gen: gen, cand: cand, err: context.Canceled}
			}
			defer func() {
				leases.forget(snapRef)
				releaseSnapshots(client, []string{snapRef})
			}()
		}
		entries, partial, gapsCount, truncated, err := fetchHistoryTimeline(ctx, client, openOut)
		if err != nil {
			return historyReadMsg{gen: gen, cand: cand, openOut: openOut, err: err}
		}
		return historyReadMsg{
			gen:       gen,
			cand:      cand,
			openOut:   openOut,
			entries:   entries,
			partial:   partial,
			gapsCount: gapsCount,
			truncated: truncated,
		}
	}
}

func (m *model) openChatMetadataHistory(cand Candidate, prefix string) {
	m.cancelReader()
	m.reader.gen++
	m.reader.loading = false

	provider := firstNonEmpty(cand.Provider, "该来源")
	title := firstNonEmpty(cand.Label, cand.ID, "历史会话")
	origin := []string{
		fmt.Sprintf("来源：%s · ID：%s · 仅元数据（不可直接打开）", SafeText(provider), SafeText(firstNonEmpty(cand.ID, "无"))),
		"操作：↑↓ / PgUp / PgDn 滚动 · Esc 返回对话（转录与草稿已保留，不发给聊天模型）",
	}
	var b strings.Builder
	fmt.Fprintf(&b, "标题：%s\n", SafeText(title))
	fmt.Fprintf(&b, "来源提供方：%s\n", SafeText(provider))
	if cand.ID != "" {
		fmt.Fprintf(&b, "原生标识：%s\n", SafeText(cand.ID))
	}
	if cand.Detail != "" {
		fmt.Fprintf(&b, "候选说明：%s\n", SafeText(cand.Detail))
	}
	b.WriteString("\n当前状态：仅提供元数据，不可直接打开完整内容。\n")
	fmt.Fprintf(&b, "不可打开原因：%s 只提供当前工作区的会话列表元数据，不提供只读正文打开通道，因此无法加载会话时间线或消息内容。\n", SafeText(provider))
	b.WriteString("安全边界：仅只读展示当前工作区元数据；不会读取其他项目目录，也不会向聊天模型发送任何历史内容。\n")

	m.chat.notice = prefix + fmt.Sprintf("%s 仅提供元数据，不可直接打开正文（已记录只读引用 %s，未发送给聊天模型）", SafeText(provider), SafeText(refText(cand)))
	m.openChatReader(title, origin, b.String(), "仅元数据，不可直接打开；Esc 返回对话")
}

func fetchHistoryTimeline(ctx context.Context, client caller, openOut uiprotocol.SessionOpenOut) ([]uiprotocol.Entry, bool, int, bool, error) {
	isTeda := isTedaHistoryProvider(openOut.Source.Provider)
	infoNotes := 0
	partial := openOut.GapsPartial
	gapsCount := max(openOut.GapCount, len(openOut.Gaps))
	if isTeda {
		notes, realGaps := splitTedaHistoryNotes(openOut.Gaps)
		infoNotes = len(notes)
		gapsCount = max(gapsCount-infoNotes, len(realGaps))
	}
	if strings.TrimSpace(openOut.SnapshotRef) == "" {
		entries := openOut.Page.Entries
		truncated := !openOut.Page.Complete && openOut.Page.NextCursor != ""
		if isTeda && len(entries) > tedaHistoryMaxEntries {
			entries = entries[:tedaHistoryMaxEntries]
			truncated = true
		}
		return entries, partial, gapsCount, truncated, nil
	}
	maxPages := historyMaxPages
	if isTeda {
		maxPages = tedaHistoryMaxPages
	}
	var all []uiprotocol.Entry
	cursor := ""
	seen := map[string]bool{}
	for pageNum := 0; pageNum < maxPages; pageNum++ {
		var tl uiprotocol.SessionTimelineOut
		args := uiprotocol.SessionTimelineArgs{
			SnapshotRef: openOut.SnapshotRef,
			Cursor:      cursor,
			Limit:       pageLimit,
		}
		if err := client.Call(ctx, uiprotocol.FuncSessionTimeline, args, &tl); err != nil {
			return nil, false, 0, false, err
		}
		all = append(all, tl.Page.Entries...)
		if isTeda {
			if tl.SourceGapsCount > infoNotes {
				partial = true
			}
			gapsCount = max(gapsCount, max(tl.SourceGapsCount-infoNotes, 0))
		} else {
			partial = partial || tl.SourcePartial
			gapsCount = max(gapsCount, tl.SourceGapsCount)
		}
		if isTeda && len(all) > tedaHistoryMaxEntries {
			all = all[:tedaHistoryMaxEntries]
			return all, partial, gapsCount, true, nil
		}
		if tl.Page.Complete || tl.Page.NextCursor == "" {
			return all, partial, gapsCount, false, nil
		}
		if isTeda && len(all) >= tedaHistoryMaxEntries {
			return all, partial, gapsCount, true, nil
		}
		if isTeda && len(tl.Page.Entries) == 0 {
			return all, true, gapsCount, true, nil
		}
		if seen[tl.Page.NextCursor] {
			return all, true, gapsCount, true, nil
		}
		seen[tl.Page.NextCursor] = true
		cursor = tl.Page.NextCursor
	}
	return all, partial, gapsCount, true, nil
}

func (m *model) applyHistoryRead(msg historyReadMsg) {
	if msg.gen != m.reader.gen || !m.reader.returnToChat {
		return
	}
	m.reader.loading = false
	m.cancelReader()

	title := firstNonEmpty(msg.openOut.Source.Title, msg.openOut.Source.Label, msg.cand.Label, msg.cand.ID, "历史会话")
	provider := firstNonEmpty(msg.openOut.Source.Provider, msg.cand.Provider, "未知")
	nativeID := firstNonEmpty(msg.openOut.Source.NativeID, msg.cand.ID, "无")

	if msg.err != nil {
		origin := []string{
			fmt.Sprintf("来源：%s · ID：%s · 打开失败", SafeText(provider), SafeText(nativeID)),
			"操作：Esc 返回对话（转录与草稿已保留，不发给聊天模型）",
		}
		body := "只读打开历史会话失败：" + SafeText(msg.err.Error()) + "\n\n不会自动扩大目录权限，也不会向聊天模型发送任何历史内容。\n按 Esc 返回对话。"
		m.chat.notice = "只读打开历史失败：" + SafeText(msg.err.Error()) + "（草稿已保留）"
		m.setReaderContent(title, origin, body)
		m.status = "只读打开历史失败，Esc 返回对话"
		return
	}

	turns := max(msg.openOut.Turns, len(msg.openOut.TurnNumbers))
	var origin []string
	if isTedaHistoryMsg(msg) {
		_, realGaps := splitTedaHistoryNotes(msg.openOut.Gaps)
		realGapCount := max(msg.gapsCount, len(realGaps))
		header := fmt.Sprintf("来源：%s · ID：%s · 本机脱敏只读对话历史 · %d 回合 · %d 条记录",
			SafeText(provider), SafeText(nativeID), turns, len(msg.entries))
		if realGapCount > 0 {
			header += fmt.Sprintf(" · 缺口 %d 处", realGapCount)
		}
		origin = []string{
			header,
			"操作：↑↓ / PgUp / PgDn 滚动 · Esc 返回对话（转录与草稿已保留，不发给聊天模型）",
		}
		if msg.partial || msg.truncated {
			origin = append(origin, "提示：当前为当前项目只读对话历史，不支持续接，不向聊天模型发送内容（结果可能不全或已截断）")
		} else {
			origin = append(origin, "提示：当前为当前项目脱敏后的本机只读对话历史，仅供回看，不支持续接。")
		}
	} else {
		origin = []string{
			fmt.Sprintf("来源：%s · ID：%s · %d 行 · %d 回合 · %d 条记录 · 缺口 %d 处",
				SafeText(provider), SafeText(nativeID), msg.openOut.Lines, turns, len(msg.entries), msg.gapsCount),
			"操作：↑↓ / PgUp / PgDn 滚动 · Esc 返回对话（转录与草稿已保留，不发给聊天模型）",
		}
		if msg.partial || msg.truncated {
			origin = append(origin, "提示：以下为后台脱敏后的只读时间线摘录（结果可能不全或已截断）")
		}
	}
	m.setReaderContent(title, origin, formatHistoryBody(msg))
	m.status = fmt.Sprintf("只读历史 %s（%d 条记录），↑↓/PgUp/PgDn 滚动，Esc 返回对话", SafeText(title), len(msg.entries))
}

func formatHistoryBody(msg historyReadMsg) string {
	var b strings.Builder
	isTeda := isTedaHistoryMsg(msg)
	if len(msg.entries) == 0 {
		if isTeda {
			b.WriteString("（该本机只读对话历史暂无可展示的记录。）\n")
		} else {
			b.WriteString("（该历史会话暂无可展示的时间线条目。）\n")
		}
	} else {
		for i, entry := range msg.entries {
			if i > 0 {
				b.WriteString("\n")
			}
			if isTeda {
				fmt.Fprintf(&b, "[回合 %02d · %s · :%d]\n",
					entry.Ref.Turn, kindLabel(entry.Kind), entry.Ref.Line)
				text := SafeText(strings.ReplaceAll(entry.Summary, "\r\n", "\n"))
				if text != "" {
					for _, line := range strings.Split(text, "\n") {
						if line != "" {
							b.WriteString("  ")
							b.WriteString(line)
						}
						b.WriteByte('\n')
					}
				}
			} else {
				fmt.Fprintf(&b, "[回合 %02d · %s · %s · :%d]",
					entry.Ref.Turn, kindLabel(entry.Kind), statusLabel(entry.Status), entry.Ref.Line)
				if entry.Name != "" {
					fmt.Fprintf(&b, " %s", SafeText(entry.Name))
				}
				b.WriteString("\n")
				if summary := strings.TrimSpace(entry.Summary); summary != "" {
					fmt.Fprintf(&b, "  %s\n", SafeText(summary))
				}
			}
			for _, rel := range entry.Related {
				relText := firstNonEmpty(rel.Summary, rel.Name)
				fmt.Fprintf(&b, "  ↳ [:%d %s · %s] %s\n",
					rel.Ref.Line, kindLabel(rel.Kind), statusLabel(rel.Status), SafeText(relText))
			}
		}
	}
	if isTeda {
		if msg.truncated {
			fmt.Fprintf(&b, "\n…（仅展示前 %d 条本机只读对话历史，其余记录已截断。）\n", len(msg.entries))
		}
		notes, realGaps := splitTedaHistoryNotes(msg.openOut.Gaps)
		if len(notes) > 0 {
			b.WriteString("\n只读说明：\n")
			for _, note := range notes {
				fmt.Fprintf(&b, "  %s\n", SafeText(note))
			}
		}
		if len(realGaps) > 0 {
			b.WriteString("\n可见资料缺口：\n")
			if msg.openOut.GapsPartial {
				fmt.Fprintf(&b, "  仅展示前 %d 处，总缺口 %d 处。\n", len(realGaps), max(msg.gapsCount, len(realGaps)))
			}
			limit := min(len(realGaps), 20)
			for i := 0; i < limit; i++ {
				gap := realGaps[i]
				if gap.Line > 0 {
					fmt.Fprintf(&b, "  第 %d 行：%s\n", gap.Line, SafeText(gap.Message))
				} else {
					fmt.Fprintf(&b, "  %s\n", SafeText(gap.Message))
				}
			}
		}
		return strings.TrimRight(b.String(), "\n")
	}
	if msg.truncated {
		fmt.Fprintf(&b, "\n…（仅展示前 %d 页共 %d 条只读时间线记录；完整诊断请使用 teda inspect。）\n", historyMaxPages, len(msg.entries))
	}
	if len(msg.openOut.Gaps) > 0 {
		b.WriteString("\n可见资料缺口：\n")
		if msg.openOut.GapsPartial {
			fmt.Fprintf(&b, "  仅展示前 %d 处，总缺口 %d 处。\n", len(msg.openOut.Gaps), max(msg.openOut.GapCount, len(msg.openOut.Gaps)))
		}
		limit := min(len(msg.openOut.Gaps), 20)
		for i := 0; i < limit; i++ {
			gap := msg.openOut.Gaps[i]
			fmt.Fprintf(&b, "  第 %d 行：%s\n", gap.Line, SafeText(gap.Message))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m *model) openChatReader(title string, origin []string, body, status string) {
	m.chat.input.Blur()
	m.reader.returnToChat = true
	m.setReaderContent(title, origin, body)
	m.mode = modeReader
	m.status = status
}

func (m *model) handleReaderKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "ctrl+c":
		return m, m.quit()
	case "q":
		if m.reader.returnToChat {
			return m.exitChatReader("")
		}
		return m, m.quit()
	case "esc":
		if m.reader.returnToChat {
			return m.exitChatReader("")
		}
		m.invalidateSelector()
		m.mode, m.status = modePicker, "已返回列表"
		m.picker.input.Focus()
		return m, textinput.Blink
	case "home":
		m.reader.vp.SetYOffset(0)
	default:
		scrollViewport(&m.reader.vp, key, m.reader.returnToChat)
	}
	return m, nil
}

func (m *model) exitChatReader(notice string) (tea.Model, tea.Cmd) {
	m.cancelReader()
	m.reader.gen++
	m.reader.loading = false
	m.reader.returnToChat = false
	m.mode, m.err = modeChat, nil
	m.chat.input.Focus()
	if notice != "" {
		m.chat.notice = notice
	} else {
		m.chat.notice = "已返回对话（转录与草稿已保留）"
	}
	return m, nil
}

// findExactCandidateID 按原样大小写精确定位显式引用；不做大小写回退，避免同名历史被错开。
func findExactCandidateID(cands []Candidate, id string) int {
	for i, c := range cands {
		if c.ID == id {
			return i
		}
	}
	return -1
}

func formatSessionProviderStatuses(providers []uiprotocol.ProviderStatus) string {
	if len(providers) == 0 {
		return ""
	}
	parts := make([]string, 0, len(providers))
	for _, st := range providers {
		state := "可用"
		if st.Status != "" && st.Status != "ok" {
			state = SafeText(st.Status)
		}
		item := SafeText(st.Provider) + " " + state
		if msg := strings.TrimSpace(st.Message); msg != "" {
			item += "：" + SafeText(msg)
		}
		parts = append(parts, item)
	}
	return strings.Join(parts, "；")
}
