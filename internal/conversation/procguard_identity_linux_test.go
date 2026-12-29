//go:build linux

package conversation

import (
	"testing"
)

func TestParseLinuxProcStatHandlesParensAndSpacesInComm(t *testing.T) {
	raw := "4321 (node (codex helper)) S 1234 4321 4321 0 -1 4194304 1 2 3 4 5 6 7 8 20 0 1 0 987654321 100 200\n"
	st, err := parseLinuxProcStat(raw)
	if err != nil {
		t.Fatalf("parseLinuxProcStat 应能解析含空格与括号的 comm: %v", err)
	}
	if st.pid != 4321 || st.ppid != 1234 || st.pgid != 4321 || st.state != 'S' || st.startTicks != 987654321 {
		t.Fatalf("解析结果不符：%+v", st)
	}
	if _, err := parseLinuxProcStat("invalid"); err == nil {
		t.Fatal("非法 stat 文本必须报错")
	}
}
