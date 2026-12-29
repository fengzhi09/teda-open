package conversation

import (
	"errors"
	"strings"
	"testing"
)

// B12-T65：剪贴板多行文本的首尾空白与空行原样到达 ACP prompt，字节上限按原始文本计。

func TestSendRawTextReceiptsAndLimits(t *testing.T) {
	o := newOwner(t, "slow")
	raw := "  带首尾空白  "
	first, err := o.Send("mcode", "", "same", raw)
	if err != nil {
		t.Fatal(err)
	}
	again, err := o.Send("mcode", "", "same", raw)
	if err != nil || again.ConversationRef != first.ConversationRef {
		t.Fatalf("identical raw text must return the original receipt: %+v %v", again, err)
	}
	for _, tc := range []struct{ name, id, text string }{
		{"same id, different edges", "same", strings.TrimSpace(raw)},
		{"same id, extra leading newline", "same", "\n" + raw},
		{"same id, extra trailing blank line", "same", raw + "\n"},
	} {
		if _, err := o.Send("mcode", "", tc.id, tc.text); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s: got %v, want ErrConflict", tc.name, err)
		}
	}
	for _, tc := range []struct{ name, text string }{
		{"spaces only", "   \t "},
		{"blank lines only", "\n\n \n"},
		{"whitespace bypasses byte limit", strings.Repeat(" ", TextMaxBytes) + "x"},
		{"over limit by trailing space", strings.Repeat("x", TextMaxBytes) + " "},
	} {
		if _, err := o.Send("mcode", "", "lim", tc.text); !errors.Is(err, ErrLimit) {
			t.Fatalf("%s: got %v, want ErrLimit", tc.name, err)
		}
	}
	// 恰到上限的原始文本仍然接受，空白计入字节。
	if _, err := o.Send("mcode", "", "lim-max", strings.Repeat(" ", TextMaxBytes-1)+"x"); err != nil {
		t.Fatalf("text of exactly TextMaxBytes rejected: %v", err)
	}
	// 带首尾空白的 command_id 仍按去空白后的值识别。
	padded, err := o.Send("mcode", "", " same ", raw)
	if err != nil || padded.ConversationRef != first.ConversationRef {
		t.Fatalf("padded command_id must match the original receipt: %+v %v", padded, err)
	}
}

// F019/T69：普通问答的显式超时、流量上限、响应断连都如实报告停止未确认、不误报下游任务或写入、不自动重发，并给出可靠核实途径。
