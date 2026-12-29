package backend

import (
	"strings"
	"testing"

	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func TestTasksL2C1ParseUnifiedPatchByFileAndSanitize(t *testing.T) {
	patch := strings.Join([]string{
		"diff --git a/scripts/player.gd b/scripts/player.gd",
		"index 1111111..2222222 100644",
		"--- a/scripts/player.gd",
		"+++ b/scripts/player.gd",
		"@@ -1,3 +1,5 @@",
		" extends CharacterBody2D",
		"-var speed = 100",
		"+var speed = 220",
		"+func fire():",
		"+    spawn_bullet()",
		"diff --git a/../etc/passwd b/../etc/passwd",
		"--- a/../etc/passwd",
		"+++ b/../etc/passwd",
		"@@ -1 +1 @@",
		"-root",
		"+hacked",
		"diff --git a/scripts/collision.gd b/scripts/collision.gd",
		"new file mode 100644",
		"--- /dev/null",
		"+++ b/scripts/collision.gd",
		"@@ -0,0 +1,2 @@",
		"+const LAYER_BULLET = 2",
		"+const LAYER_ENEMY = 3",
	}, "\n")

	got := parseUnifiedPatchByFile(patch)
	if len(got) != 2 {
		t.Fatalf("应仅解析 2 个合法相对路径文件（拒绝路径穿越），实际=%d: %+v", len(got), got)
	}
	player, ok := got["scripts/player.gd"]
	if !ok || player.Additions != 3 || player.Deletions != 1 {
		t.Fatalf("player.gd 增删行数错误: %+v", player)
	}
	if !strings.Contains(player.UnifiedDiff, "+func fire():") || strings.Contains(player.UnifiedDiff, "/home/") {
		t.Fatalf("player.gd diff 异常: %q", player.UnifiedDiff)
	}
	coll, ok := got["scripts/collision.gd"]
	if !ok || coll.Additions != 2 || coll.Deletions != 0 {
		t.Fatalf("collision.gd 增删行数错误: %+v", coll)
	}
}

func TestTasksL2C1SubtasksAndEventAnchorMapping(t *testing.T) {
	events := []taskruntime.EventView{
		{Seq: 1, Command: "godot --headless --check-only", Text: "check controls.md"},
		{Seq: 2, Command: "apply_patch scripts/player.gd", Text: "updated player controls"},
		{Seq: 3, Command: "apply_patch scripts/collision.gd", Text: "enemy layer collision"},
		{Seq: 4, Command: "scripts/smoke_play.sh --verify move,fire", Text: "smoke ok"},
	}

	if seq := findEventSeqForRelPath(events, "scripts/player.gd"); seq != 2 {
		t.Fatalf("scripts/player.gd 应定位到 seq=2，实际=%d", seq)
	}
	if seq := findEventSeqForRelPath(events, "collision.gd"); seq != 3 {
		t.Fatalf("collision.gd 应按文件名定位到 seq=3，实际=%d", seq)
	}

	detail := uiprotocol.TaskDetailOut{
		TaskID: "task-1",
		CodingSOP: &uiprotocol.TaskCodingSOPOut{
			Nodes: []uiprotocol.TaskCodingSOPNodeOut{
				{ID: "n1", Kind: "patch", Ref: "scripts/player.gd", Status: "passed", Summary: "实现移动与开火"},
				{ID: "n2", Kind: "verify", Ref: "smoke_play.sh", Status: "running", Summary: "运行自检"},
			},
		},
	}
	subs := buildTaskC1Subtasks(detail, events)
	if len(subs) != 2 {
		t.Fatalf("应生成 2 条子任务，实际=%d", len(subs))
	}
	if subs[0].Status != "done" || subs[0].AnchorEventSeq != 2 {
		t.Fatalf("子任务 0 映射错误: %+v", subs[0])
	}
	if subs[1].Status != "running" || subs[1].AnchorEventSeq != 4 {
		t.Fatalf("子任务 1 映射错误: %+v", subs[1])
	}
}
