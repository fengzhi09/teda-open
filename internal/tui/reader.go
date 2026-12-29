package tui

import (
	"context"
	"strings"

	"charm.land/bubbles/v2/viewport"
)

// readerState 是只读查看器：只显示后台给出的出处、摘要、验证状态与正文，不执行任何内容。
type readerState struct {
	title        string
	origin       []string
	rawBody      string
	vp           viewport.Model
	returnToChat bool
	gen          int
	loading      bool
	cancel       context.CancelFunc
}

func (m *model) cancelReader() { cancelSlot(&m.reader.cancel) }

func (m *model) openReader(title string, origin []string, body string) {
	m.cancelReader()
	m.reader.gen++
	m.reader.loading = false
	m.reader.returnToChat = false
	m.setReaderContent(title, origin, body)
	m.mode = modeReader
	m.status = "只读查看中，Esc 返回列表"
}

func (m *model) setReaderContent(title string, origin []string, body string) {
	m.reader.title = title
	m.reader.origin = append([]string(nil), origin...)
	m.reader.rawBody = body
	m.layoutReader()
	m.reader.vp.SetYOffset(0)
}

func (m *model) layoutReader() {
	width := max(m.width-2, 10)
	height := max(m.listHeight()-1-len(m.reader.origin), 1)
	m.reader.vp.SetWidth(width)
	m.reader.vp.SetHeight(height)
	wrapped := strings.Join(wrap(SafeText(m.reader.rawBody), width), "\n")
	m.reader.vp.SetContent(wrapped)
}

func (m *model) readerView() string {
	height := m.listHeight()
	lines := make([]string, 0, height)
	lines = append(lines, pad("只读查看 · "+SafeText(m.reader.title), m.width))
	for _, item := range m.reader.origin {
		if len(lines) >= height {
			break
		}
		lines = append(lines, pad(SafeText(item), m.width))
	}
	for _, line := range strings.Split(m.reader.vp.View(), "\n") {
		if len(lines) >= height {
			break
		}
		lines = append(lines, pad(line, m.width))
	}
	return fitLines(lines, height, m.width)
}
