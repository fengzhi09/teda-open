package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

type boardCheckEditor struct {
	objective string
	initial   []uiprotocol.BoardRequiredCheck
	selected  []uiprotocol.BoardRequiredCheck
	workspace int
	cursor    int
}

type boardCheckChoice struct {
	check   uiprotocol.BoardRequiredCheck
	offered bool
}

func (m *model) boardCheckChoices() (string, []boardCheckChoice) {
	editor := &m.board.checkEditor
	workspace := "未提供可选工程"
	var choices []boardCheckChoice
	if w, ok := atVal(m.tasks.options.Workspaces, editor.workspace); ok && m.tasks.optionsLoaded {
		workspace = w.Label
		for _, verifier := range w.EvidenceVerifiers {
			ids := make([]string, 0, len(verifier.Checks))
			for id := range verifier.Checks {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			for _, id := range ids {
				scope := verifier.Checks[id]
				check := uiprotocol.BoardRequiredCheck{ID: id, Label: scope, Scope: scope, VerifierRef: verifier.Ref}
				if saved, ok := findVal(editor.initial, func(c uiprotocol.BoardRequiredCheck) bool {
					return c.ID == id && c.Scope == scope && c.VerifierRef == verifier.Ref
				}); ok {
					check = saved
				}
				choices = append(choices, boardCheckChoice{check: check, offered: true})
			}
		}
	}
	for _, checks := range [][]uiprotocol.BoardRequiredCheck{editor.initial, editor.selected} {
		for _, check := range checks {
			if !slices.ContainsFunc(choices, func(choice boardCheckChoice) bool { return choice.check == check }) {
				choices = append(choices, boardCheckChoice{check: check})
			}
		}
	}
	return workspace, choices
}

func (m *model) handleBoardRequiredChecksKey(key string) (tea.Model, tea.Cmd) {
	editor := &m.board.checkEditor
	_, choices := m.boardCheckChoices()
	editor.cursor = min(editor.cursor, max(len(choices)-1, 0))
	switch key {
	case "enter", "esc":
		m.board.screen = boardScreenForm
		m.board.formFields[m.board.formIdx].input.Focus()
		return m, textinput.Blink
	case "left", "right":
		count := len(m.tasks.options.Workspaces)
		if count > 0 {
			editor.workspace = (editor.workspace + stepDir(key == "left") + count) % count
			editor.cursor = 0
		}
	case "up", "down":
		editor.cursor = min(max(editor.cursor+stepDir(key == "up"), 0), max(len(choices)-1, 0))
	case "space", " ":
		choice, ok := atVal(choices, editor.cursor)
		if !ok {
			break
		}
		if i := slices.Index(editor.selected, choice.check); i >= 0 {
			editor.selected = slices.Delete(editor.selected, i, i+1)
		} else if len(editor.selected) >= 32 {
			m.board.notice = "最多选择 32 项必验项。"
		} else if slices.ContainsFunc(editor.selected, func(c uiprotocol.BoardRequiredCheck) bool { return c.ID == choice.check.ID }) {
			m.board.notice = "已选同名检查，请先取消原项再选用这个范围。"
		} else {
			editor.selected = append(editor.selected, choice.check)
		}
	case "ctrl+r":
		return m, m.startTaskOptions()
	}
	return m, nil
}

func (m *model) renderBoardRequiredChecks() string {
	editor := &m.board.checkEditor
	workspace, choices := m.boardCheckChoices()
	lines := []string{
		"【必验项】←→ 切换工程 · ↑↓ 选择 · 空格 勾选 · Enter/Esc 返回表单 · Ctrl+R 重读",
		fmt.Sprintf("工程：%s · 已选 %d 项", SafeText(workspace), len(editor.selected)),
	}
	if !m.tasks.optionsLoaded {
		lines = append(lines, "可用检查尚未读取，原必验项仍保留。")
	} else if !slices.ContainsFunc(choices, func(choice boardCheckChoice) bool { return choice.offered }) {
		lines = append(lines, "该工程没有列出可选的已授权独立检查。")
	}
	cursor := min(editor.cursor, max(len(choices)-1, 0))
	page := max(m.listHeight()-len(lines)-1, 1)
	offset := max(cursor-page+1, 0)
	for i := offset; i < min(offset+page, len(choices)); i++ {
		choice := choices[i]
		mark := "[ ]"
		if slices.Contains(editor.selected, choice.check) {
			mark = "[x]"
		}
		name := choice.check.Label
		if choice.check.Scope != name {
			name += " · " + choice.check.Scope
		}
		if !choice.offered {
			name += " · 当前工程未列出"
		}
		lines = append(lines, selectMark(i == cursor)+mark+" "+SafeText(name)+" · "+SafeText(choice.check.VerifierRef))
	}
	return fitLines(lines, m.listHeight(), m.width)
}

func (m *model) applyRequiredChecksToConfirm(spec *boardConfirmSpec) string {
	if spec.args.Action != uiprotocol.BoardActionCreateGoal && spec.args.Action != uiprotocol.BoardActionUpdateGoal {
		return ""
	}
	editor := &m.board.checkEditor
	if slices.Equal(editor.initial, editor.selected) {
		return ""
	}
	checks := append([]uiprotocol.BoardRequiredCheck{}, editor.selected...)
	spec.args.RequiredChecks, spec.args.ConfirmRequiredChecks = &checks, true
	for _, check := range checks {
		if !slices.Contains(editor.initial, check) {
			spec.summary = append(spec.summary, "新增必验项："+SafeText(strings.Join([]string{check.Label, check.Scope}, " · ")))
		}
	}
	for _, check := range editor.initial {
		if !slices.ContainsFunc(checks, func(item uiprotocol.BoardRequiredCheck) bool {
			return item.ID == check.ID && item.Scope == check.Scope && item.VerifierRef == check.VerifierRef
		}) {
			if objective := strings.TrimSpace(spec.args.Objective); objective == "" || objective == strings.TrimSpace(editor.objective) {
				return "移除或替换必验项前，请同步更新原目标说明以确认要收窄的范围。"
			}
			spec.title = "确认缩小验收范围"
			spec.summary = append(spec.summary, "移除原目标必验项，后续验收仍须符合档位范围："+SafeText(check.Label+" · "+check.Scope))
		}
	}
	return ""
}
