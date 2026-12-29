package session

import (
	"strings"
	"unicode/utf8"
)

// SafeText 过滤终端控制序列，返回可安全显示的文本。
//
// 处理范围：C0 控制字符（保留换行和制表）、DEL、C1 控制字符、CSI（ANSI 转义）、
// OSC、DCS、APC、PM、SOS 以及未写完的转义序列。终端注入只能影响显示，不能被执行。
func SafeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == 0x1b:
			i = skipEscape(s, i+1)
		case c == '\n' || c == '\t':
			b.WriteByte(c)
			i++
		case c < 0x20 || c == 0x7f:
			i++
		case c < 0x80:
			b.WriteByte(c)
			i++
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			// 非法 UTF-8 字节里的 C1 控制字符同样可以操控终端，直接丢弃。
			if r == utf8.RuneError && size == 1 {
				i++
				continue
			}
			// U+0080–U+009F 是 C1 控制字符，其 CSI 等价形式同样可以操控终端。
			if r >= 0x80 && r <= 0x9f {
				i += size
				continue
			}
			b.WriteString(s[i : i+size])
			i += size
		}
	}
	return b.String()
}

// skipEscape 返回 ESC 之后首个完整转义序列的结束位置；序列未写完时吞到文本末尾，
// 避免未终止的 OSC/DCS 把后续内容带进终端。
func skipEscape(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[':
		for i++; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return len(s)
	case ']', 'P', '_', '^', 'X':
		for i++; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b {
				if i+1 < len(s) && s[i+1] == '\\' {
					return i + 2
				}
				return i
			}
		}
		return len(s)
	default:
		if s[i] >= 0x20 && s[i] <= 0x3f {
			for i < len(s) && s[i] >= 0x20 && s[i] <= 0x3f {
				i++
			}
			if i < len(s) && s[i] >= 0x40 && s[i] <= 0x5f {
				return i + 1
			}
			return i
		}
		if s[i] >= 0x40 && s[i] <= 0x5f {
			return i + 1
		}
		return i
	}
}
