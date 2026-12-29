package tui

import "strings"

// SafeText 是本地纯呈现防御：去掉终端控制序列与不可见控制字符，只保留换行与制表。
// 它不是后台脱敏或授权的证据，也不改变字节数语义。
func SafeText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			i = skipEscape(s, i)
			continue
		}
		if c < 0x20 && c != '\n' && c != '	' {
			i++
			continue
		}
		if c == 0x7f {
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// skipEscape 返回控制序列之后的位置；无法判定时只跳过 ESC 本身。
func skipEscape(s string, i int) int {
	j := i + 1
	if j >= len(s) {
		return j
	}
	switch s[j] {
	case '[':
		j++
		for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
			j++
		}
		if j < len(s) {
			j++
		}
		return j
	case ']', 'P', 'X', '^', '_':
		j++
		for j < len(s) {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return j
	default:
		return j + 1
	}
}

func lineText(value string) string { return strings.Join(strings.Fields(SafeText(value)), " ") }
