package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
)

// lipWidth 按终端显示宽度测量，兼容中文等宽字符。
func lipWidth(s string) int { return lipgloss.Width(s) }

// clip 按显示宽度截断，超出部分以省略号收尾。
func clip(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipWidth(s) <= width {
		return s
	}
	var b strings.Builder
	used := 0
	for _, r := range s {
		w := lipWidth(string(r))
		if used+w > width-1 {
			break
		}
		b.WriteRune(r)
		used += w
	}
	return b.String() + "…"
}

// pad 截断后补齐到指定显示宽度。
func pad(s string, width int) string {
	s = clip(s, width)
	if d := width - lipWidth(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return s
}

// fitLines 把正文截到固定高度并用空行补齐，不足的行保持空白。
func fitLines(lines []string, height, width int) string {
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, strings.Repeat(" ", width))
	}
	return strings.Join(lines, "\n")
}

// wrap 按显示宽度折行，不切断宽字符。
func wrap(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	out := []string{}
	for _, line := range strings.Split(s, "\n") {
		var b strings.Builder
		used := 0
		for _, r := range line {
			w := lipWidth(string(r))
			if used+w > width {
				out = append(out, b.String())
				b.Reset()
				used = 0
			}
			b.WriteRune(r)
			used += w
		}
		out = append(out, b.String())
	}
	return out
}
