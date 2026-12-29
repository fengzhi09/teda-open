package tui

import (
	"context"
	"errors"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
)

// callRPC 统一执行带取消回调的异步后台调用，把结果包装为 tea.Msg。
func callRPC[Out any](ctx context.Context, cancel context.CancelFunc, client caller, fn string, args any, wrap func(Out, error) tea.Msg) tea.Cmd {
	return func() tea.Msg {
		defer cancel()
		var out Out
		err := client.Call(ctx, fn, args, &out)
		return wrap(out, err)
	}
}

// startSlotRPC 取消槽内旧请求、推进代次并在有界超时内发起异步调用。
func startSlotRPC[Out any](slot *context.CancelFunc, gen *int, timeout time.Duration, client caller, fn string, args any, wrap func(int, Out, error) tea.Msg) tea.Cmd {
	cancelSlot(slot)
	*gen++
	g := *gen
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	*slot = cancel
	return callRPC[Out](ctx, cancel, client, fn, args, func(out Out, err error) tea.Msg {
		return wrap(g, out, err)
	})
}

// callTaskRPC 使用任务面板的有界取消队列发起异步调用，统一走当前绑定的正式后台客户端。
func callTaskRPC[Out any](m *model, fn string, args any, wrap func(Out, error) tea.Msg) tea.Cmd {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	m.trackCancel(cancel)
	return callRPC[Out](ctx, cancel, m.boardClient(), fn, args, wrap)
}

func atPtr[T any](items []T, idx int) *T {
	if idx < 0 || idx >= len(items) {
		return nil
	}
	return &items[idx]
}

func atVal[T any](items []T, idx int) (T, bool) {
	if idx < 0 || idx >= len(items) {
		var zero T
		return zero, false
	}
	return items[idx], true
}

func findPtr[T any](items []T, match func(T) bool) *T {
	for i := range items {
		if match(items[i]) {
			return &items[i]
		}
	}
	return nil
}

func findVal[T any](items []T, match func(T) bool) (T, bool) {
	for _, item := range items {
		if match(item) {
			return item, true
		}
	}
	var zero T
	return zero, false
}

func formatSelectedOption[T any](items []T, idx int, empty string, format func(T) string) string {
	if len(items) == 0 {
		return empty
	}
	return format(items[clampInt(idx, 0, len(items)-1)])
}

func selectMark(selected bool) string {
	if selected {
		return "> "
	}
	return "  "
}

func stepDir(back bool) int {
	if back {
		return -1
	}
	return 1
}

func padLines(lines []string, width int) []string {
	for i := range lines {
		lines[i] = pad(lines[i], width)
	}
	return lines
}

// slicePaddedLines 从 lines[offset:] 截取最多 limit 行并按宽度补齐。
func slicePaddedLines(lines []string, offset, limit, width int, prefix string) []string {
	out := make([]string, 0, limit)
	for i := offset; i < len(lines) && len(out) < limit; i++ {
		out = append(out, pad(prefix+lines[i], width))
	}
	return out
}

// resizeTextInput 仅在宽度变化时重算可见区，确保中文输入与横向滚动时光标仍在可见范围。
func resizeTextInput(in *textinput.Model, width int) {
	width = max(width, 4)
	if in.Width() == width {
		return
	}
	pos := in.Position()
	in.SetWidth(width)
	in.CursorEnd()
	in.SetCursor(pos)
}

func wrapPrefixed(prefix, contPrefix, text string, width int) []string {
	firstW := max(width-lipWidth(prefix), 8)
	contW := max(width-lipWidth(contPrefix), 8)
	parts := wrap(text, firstW)
	out := make([]string, 0, len(parts))
	out = append(out, prefix+parts[0])
	if len(parts) > 1 {
		for _, sub := range wrap(strings.Join(parts[1:], ""), contW) {
			out = append(out, contPrefix+sub)
		}
	}
	return out
}

// uiErrCode 提取稳定客户端错误码与 HTTP 状态码。
func uiErrCode(err error) (string, int, bool) {
	var uerr *uiclient.Error
	if !errors.As(err, &uerr) {
		return "", 0, false
	}
	return uerr.Code, uerr.Status, true
}
