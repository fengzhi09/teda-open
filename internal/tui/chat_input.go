package tui

import (
	"math"
	"strings"
	"unicode/utf8"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
)

const (
	chatInputMaxHeight = 6
	// textarea 会把 Tab 展开成空格，显示时用等宽空白暂存，读取原稿时还原。
	chatTabRune    = '\u00a0'
	chatEscapeRune = '\ue001'
)

type chatInput struct {
	textarea.Model
	width, maxHeight int
}

func newChatInput() chatInput {
	in := textarea.New()
	in.Placeholder = "输入想聊的内容，Enter 发送"
	in.ShowLineNumbers = false
	in.MaxWidth = 0
	// MaxHeight 只限制可见高度，内容上限与发送长度无关。
	in.MaxHeight = chatInputMaxHeight
	in.MaxContentHeight = math.MaxInt
	in.DynamicHeight, in.MinHeight = true, 1
	in.SetVirtualCursor(false)
	in.SetPromptFunc(2, func(info textarea.PromptInfo) string {
		if info.LineNumber == 0 {
			return "> "
		}
		return "  "
	})
	return chatInput{Model: in}
}

func (in chatInput) Update(msg tea.Msg) (chatInput, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.PasteMsg:
		msg.Content = encodeChatDraft(normalizeChatPaste(msg.Content))
		in.Model, cmd = in.Model.Update(msg)
		return in, cmd
	case tea.KeyPressMsg:
		switch msg.String() {
		case "ctrl+j", "shift+enter":
			msg = tea.KeyPressMsg{Code: tea.KeyEnter}
		default:
			msg.Text = encodeChatDraft(msg.Text)
		}
		in.Model, cmd = in.Model.Update(msg)
		return in, cmd
	}
	in.Model, cmd = in.Model.Update(msg)
	return in, cmd
}

func (in chatInput) Value() string { return decodeChatDraft(in.Model.Value()) }

func (in *chatInput) SetValue(value string) { in.Model.SetValue(encodeChatDraft(value)) }

func (in chatInput) Position() int {
	rawLines := strings.Split(in.Model.Value(), "\n")
	offset := 0
	for row, rawLine := range rawLines {
		if row == in.Line() {
			runes := []rune(rawLine)
			col := min(in.Column(), len(runes))
			return offset + utf8.RuneCountInString(decodeChatDraft(string(runes[:col])))
		}
		offset += utf8.RuneCountInString(decodeChatDraft(rawLine)) + 1
	}
	return max(offset-1, 0)
}

func (in *chatInput) SetCursor(position int) {
	lines := strings.Split(in.Value(), "\n")
	offset := 0
	for row, line := range lines {
		runes := []rune(line)
		if position <= offset+len(runes) {
			column := max(position-offset, 0)
			encodedColumn := utf8.RuneCountInString(encodeChatDraft(string(runes[:column])))
			in.MoveToBegin()
			// 软折行时单次 CursorDown 只移动一个视觉行，需前进到目标逻辑行。
			for in.Line() < row {
				prevLine, prevCol := in.Line(), in.Column()
				in.CursorDown()
				if in.Line() == prevLine && in.Column() == prevCol {
					break
				}
			}
			in.SetCursorColumn(encodedColumn)
			return
		}
		offset += len(runes) + 1
	}
	in.MoveToEnd()
}

// ClickAt 按输入框内部相对坐标（含前缀提示符列）定位光标，兼容中文双宽字符与软折行。
func (in *chatInput) ClickAt(x, y int) {
	if !in.Focused() {
		return
	}
	in.BeginSelection(max(x, 0), max(y, 0))
	in.EndSelection()
	in.ClearSelection()
}

func (in *chatInput) Resize(width, maxHeight int) {
	width, maxHeight = max(width, 3), max(maxHeight, 1)
	if in.width == width && in.maxHeight == maxHeight {
		return
	}
	in.width, in.maxHeight = width, maxHeight
	in.MaxHeight = maxHeight
	in.SetWidth(width)
}

func normalizeChatPaste(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	return SafeText(strings.ReplaceAll(value, "\r", "\n"))
}

func encodeChatDraft(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for _, r := range value {
		switch r {
		case '\t':
			b.WriteRune(chatTabRune)
		case chatTabRune, chatEscapeRune:
			b.WriteRune(chatEscapeRune)
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func decodeChatDraft(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for i := 0; i < len(value); {
		r, size := utf8.DecodeRuneInString(value[i:])
		i += size
		switch r {
		case chatTabRune:
			b.WriteRune('\t')
		case chatEscapeRune:
			if i < len(value) {
				next, nextSize := utf8.DecodeRuneInString(value[i:])
				if next == chatTabRune || next == chatEscapeRune {
					b.WriteRune(next)
					i += nextSize
					continue
				}
			}
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
