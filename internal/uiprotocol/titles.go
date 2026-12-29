package uiprotocol

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ProjectTitle applies the display limit for a project whose label was left blank.
func ProjectTitle(label, objective string) string {
	if label := strings.TrimSpace(label); label != "" {
		return label
	}
	line, _, _ := strings.Cut(strings.TrimSpace(objective), "\n")
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, line)
	chars := []rune(strings.TrimSpace(line))
	if len(chars) == 0 {
		return "未命名工程"
	}
	return string(chars[:min(len(chars), 24)])
}

// TaskGoalTitle takes the first line of an objective within the goal title limits.
func TaskGoalTitle(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	runes := []rune(s)
	if len(runes) > 60 {
		runes = runes[:60]
	}
	out := string(runes)
	for len(out) > 120 && utf8.RuneCountInString(out) > 1 {
		r := []rune(out)
		out = string(r[:len(r)-1])
	}
	return out
}
