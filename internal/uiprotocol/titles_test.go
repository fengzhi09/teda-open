package uiprotocol

import (
	"strings"
	"testing"
)

func TestProjectAndTaskGoalTitleLimits(t *testing.T) {
	chinese := strings.Repeat("回", 70)
	if got := ProjectTitle("", chinese+"\nrest"); got != strings.Repeat("回", 24) {
		t.Fatalf("project title = %q", got)
	}
	if got := ProjectTitle(" 项目名称 ", chinese); got != "项目名称" {
		t.Fatalf("explicit project label = %q", got)
	}
	if got := TaskGoalTitle(chinese + "\r\nrest"); got != strings.Repeat("回", 40) {
		t.Fatalf("goal title at byte limit = %q", got)
	}
	if got := TaskGoalTitle(strings.Repeat("a", 70)); got != strings.Repeat("a", 60) {
		t.Fatalf("goal title at rune limit = %q", got)
	}
}
