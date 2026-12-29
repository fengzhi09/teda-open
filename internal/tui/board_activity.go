package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

type boardActivityState struct {
	cancel     context.CancelFunc
	gen        int
	back       boardScreen
	fromChat   bool
	loading    bool
	notice     string
	goals      []uiprotocol.BoardActivityGoal
	detail     *uiprotocol.BoardActivityGoal
	goalID     string
	goalRev    uint64
	listNext   string
	detailNext string
	listIndex  int
	detailY    int
}

type boardActivityMsg struct {
	gen, backendGen int
	args            uiprotocol.BoardActivityArgs
	out             uiprotocol.BoardActivityOut
	err             error
}

func (m *model) clearBoardActivity() {
	state := &m.board.activity
	cancelSlot(&state.cancel)
	*state = boardActivityState{gen: state.gen + 1, back: state.back, fromChat: state.fromChat}
}

func (m *model) openBoardActivity(fromChat bool) tea.Cmd {
	m.clearBoardActivity()
	a := &m.board.activity
	a.back, a.fromChat = m.board.screen, fromChat
	m.mode, m.board.screen, m.err = modeBoard, boardScreenActivity, nil
	return m.readBoardActivity(uiprotocol.BoardActivityArgs{})
}

func (m *model) readBoardActivity(args uiprotocol.BoardActivityArgs) tea.Cmd {
	a := &m.board.activity
	client, caps, instance, workspace, backendGen := m.boardBackend()
	if client == nil || instance == "" || workspace == "" {
		a.notice = "当前没有已绑定的工程后台。"
		return nil
	}
	if !slices.Contains(caps.Functions, uiprotocol.FuncBoardActivity) {
		a.notice = "当前工程后台不提供运行摘要。"
		return nil
	}
	args.ExpectedBackendInstanceID, args.ExpectedWorkspaceID = instance, workspace
	a.loading, a.notice = true, ""
	return startSlotRPC(&a.cancel, &a.gen, callTimeout, client, uiprotocol.FuncBoardActivity, args,
		func(gen int, out uiprotocol.BoardActivityOut, err error) tea.Msg {
			return boardActivityMsg{gen: gen, backendGen: backendGen, args: args, out: out, err: err}
		})
}

func (m *model) applyBoardActivity(msg boardActivityMsg) {
	a := &m.board.activity
	if m.mode != modeBoard || m.board.screen != boardScreenActivity || msg.gen != a.gen ||
		msg.backendGen != m.boardBackendGen() || msg.args.ExpectedBackendInstanceID != m.boardInstanceID() ||
		msg.args.ExpectedWorkspaceID != m.boardWorkspaceID() || msg.args.GoalID != a.goalID || msg.args.GoalRevision != a.goalRev {
		return
	}
	a.loading = false
	a.cancel = nil
	if msg.err != nil {
		a.notice = "读取失败。按 Ctrl+R 重新读取工程目标。 " + SafeText(msg.err.Error())
		a.detail, a.detailNext = nil, ""
		a.goals, a.listNext, a.listIndex = nil, "", 0
		return
	}
	// The HTTP client has already verified the API version and request ID.
	args := msg.args
	args.APIVersion, args.RequestID = msg.out.APIVersion, msg.out.RequestID
	if !uiprotocol.MatchesBoardActivity(msg.out, args) {
		a.notice = "回执与当前工程或目标不匹配。按 Ctrl+R 重新读取。"
		a.detail, a.detailNext = nil, ""
		a.goals, a.listNext, a.listIndex = nil, "", 0
		return
	}
	if msg.args.GoalID == "" {
		a.listNext = msg.out.NextCursor
		if msg.args.Cursor != "" {
			a.goals = append(a.goals, msg.out.Goals...)
		} else {
			a.goals = msg.out.Goals
		}
		return
	}
	detail := msg.out.Goals[0]
	if msg.args.Cursor != "" && a.detail != nil {
		detail.Evidence = slices.Concat(a.detail.Evidence, detail.Evidence)
	}
	a.detail, a.detailNext = &detail, msg.out.NextCursor
}

func (m *model) handleBoardActivityKey(key string) tea.Cmd {
	a := &m.board.activity
	switch key {
	case "esc":
		if a.goalID != "" {
			cancelSlot(&a.cancel)
			a.gen++
			a.goalID, a.goalRev, a.detail, a.detailNext, a.detailY = "", 0, nil, "", 0
			a.loading, a.notice = false, ""
		} else {
			m.clearBoardActivity()
			if a.fromChat {
				m.mode = modeChat
			}
			m.board.screen = a.back
		}
	case "ctrl+r":
		m.clearBoardActivity()
		return m.readBoardActivity(uiprotocol.BoardActivityArgs{})
	case "enter":
		if a.goalID == "" && !a.loading && len(a.goals) > 0 {
			goal := a.goals[a.listIndex]
			a.goalID, a.goalRev, a.detailY = goal.GoalID, goal.Revision, 0
			return m.readBoardActivity(uiprotocol.BoardActivityArgs{GoalID: a.goalID, GoalRevision: a.goalRev})
		}
	case "n":
		if a.loading {
			return nil
		}
		cursor := a.listNext
		if a.goalID != "" {
			cursor = a.detailNext
		}
		if cursor != "" {
			return m.readBoardActivity(uiprotocol.BoardActivityArgs{GoalID: a.goalID, GoalRevision: a.goalRev, Cursor: cursor})
		}
	case "up", "k", "down", "j", "pgup", "pgdown":
		page := max(m.listHeight()-2, 1)
		step := map[string]int{"up": -1, "k": -1, "down": 1, "j": 1, "pgup": -page, "pgdown": page}[key]
		if a.goalID == "" {
			a.listIndex = clampInt(a.listIndex+step, 0, max(len(a.goals)-1, 0))
		} else {
			a.detailY = max(0, a.detailY+step)
		}
	}
	return nil
}

func (m *model) boardActivityBody() string {
	a := &m.board.activity
	height := m.listHeight()
	if a.goalID == "" {
		return m.boardActivityList(m.width, height)
	}
	if m.wide() {
		left := m.width / 3
		right := m.width - left - 3
		return joinColumns(m.boardActivityList(left, height), m.boardActivityDetail(right, height), left, right, height)
	}
	return m.boardActivityDetail(m.width, height)
}

func (m *model) boardActivityList(width, height int) string {
	a := &m.board.activity
	if len(a.goals) == 0 {
		text := "当前工程暂无目标。"
		switch {
		case a.loading:
			text = "正在读取工程目标…"
		case a.notice != "":
			text = a.notice
		}
		return fitLines(wrap(text, max(width-2, 12)), height, width)
	}
	lines := make([]string, 0, len(a.goals)*3)
	bottom := 0
	for i, g := range a.goals {
		marker := "  "
		if i == a.listIndex {
			marker = "› "
		}
		lines = append(lines, marker+SafeText(g.Title))
		if g.ObjectivePreview != "" {
			lines = append(lines, "  "+SafeText(g.ObjectivePreview))
		}
		lines = append(lines, "  "+SafeText(g.StatusLabel))
		if i == a.listIndex {
			bottom = len(lines)
		}
	}
	start := max(0, bottom-height)
	return fitLines(slicePaddedLines(lines, start, height, width, " "), height, width)
}

func (m *model) boardActivityDetail(width, height int) string {
	a := &m.board.activity
	if a.detail == nil {
		text := "正在读取目标详情…"
		if a.notice != "" {
			text = a.notice
		}
		return fitLines(wrap(text, max(width-2, 12)), height, width)
	}
	d := a.detail
	var body strings.Builder
	fmt.Fprintf(&body, "%s\n%s · 修订 %d · 规格 %d\n", SafeText(d.Title), SafeText(d.StatusLabel), d.Revision, d.SpecRevision)
	if d.CurrentAction != "" {
		fmt.Fprintf(&body, "当前动作　%s\n", SafeText(d.CurrentAction))
	}
	if d.NextStep != "" {
		fmt.Fprintf(&body, "下一步　%s\n", SafeText(d.NextStep))
	}
	body.WriteString("\n")
	for _, fact := range d.Facts {
		fmt.Fprintf(&body, "%s　%s\n", SafeText(fact.Label), SafeText(fact.Value))
		if fact.Version != "" {
			fmt.Fprintf(&body, "  %s · %s\n", SafeText(fact.Source), SafeText(fact.Version))
		}
	}
	lastLayer := ""
	for _, e := range d.Evidence {
		if e.Layer != lastLayer {
			fmt.Fprintf(&body, "\n%s\n", boardActivityLayerLabel(e.Layer))
			lastLayer = e.Layer
		}
		label := SafeText(e.Label)
		if e.Historical {
			label += "（历史版本）"
		}
		fmt.Fprintf(&body, "%s · %s\n", label, boardActivityStatusLabel(e))
		if e.Summary != "" {
			fmt.Fprintf(&body, "  %s\n", SafeText(e.Summary))
		}
		version := SafeText(e.Version)
		if e.Kind == "tool_action" && version != "" {
			version = "事件序号 " + version
		}
		fmt.Fprintf(&body, "  %s · %s\n", SafeText(e.Source), version)
		for _, field := range []struct{ label, value string }{
			{"任务", e.TaskID}, {"运行", e.RunID}, {"委托", e.DelegationID}, {"候选", e.CandidateID},
			{"补丁摘要", e.PatchDigest}, {"快照摘要", e.SnapshotDigest}, {"回执", e.Ref},
		} {
			if field.value != "" {
				fmt.Fprintf(&body, "  %s　%s\n", field.label, SafeText(field.value))
			}
		}
	}
	if len(d.Evidence) == 0 && a.detailNext == "" {
		body.WriteString("\n暂无可读取的证据。\n")
	}
	lines := wrap(strings.TrimRight(body.String(), "\n"), max(width-2, 12))
	a.detailY = clampInt(a.detailY, 0, max(len(lines)-height, 0))
	return fitLines(slicePaddedLines(lines, a.detailY, height, width, " "), height, width)
}

func boardActivityLayerLabel(layer string) string {
	return firstNonEmpty(map[string]string{
		"L4": "L4 目标与用户选择", "L3": "L3 独立验收", "L2": "L2 执行编排与自测", "L1": "L1 动作",
	}[layer], SafeText(layer))
}

func boardActivityStatusLabel(e uiprotocol.BoardActivityEvidence) string {
	if e.Kind == "delegation" && e.Status == "accepted" {
		return "执行器已接收"
	}
	return firstNonEmpty(map[string]string{
		"failed": "失败", "fail": "失败", "missing": "缺证", "access_denied": "无权读取", "inconclusive": "未能判定",
		"verified": "已核验", "passed": "通过", "pass": "通过", "answered": "已答复", "historical": "历史",
		"accepted": "已签收", "returned": "已退回", "verification_failed": "独立验收失败",
		"human_approved": "人工复核通过", "human_rejected": "人工复核驳回",
		"starting": "准备中", "running": "执行中", "succeeded": "运行结束", "canceled": "已取消",
		"reported": "已报告", "started": "已开始", "completed": "已完成", "referenced": "已关联引用",
		"unknown": "状态未知", "missing_id": "缺少动作编号", "orphaned": "缺少对应动作", "conflict": "回执冲突",
		"blocked": "已阻塞", "skipped": "已跳过", "timed_out": "已超时",
	}[e.Status], SafeText(e.Status))
}
