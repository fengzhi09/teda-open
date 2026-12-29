package uiprotocol

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestL4OverviewFunctionRegisteredAndStrictDecode(t *testing.T) {
	if FuncL4Overview != "ui.l4.overview" || !slices.Contains(SupportedFunctions, FuncL4Overview) {
		t.Fatalf("FuncL4Overview 未正确登记在 SupportedFunctions 中")
	}

	valid := `{"api_version":"1","request_id":"req-1","expected_backend_instance_id":"inst-1","window_hours":4}`
	got, err := DecodeL4OverviewArgs([]byte(valid))
	if err != nil {
		t.Fatalf("合法 L4OverviewArgs 解析失败: %v", err)
	}
	if got.ExpectedBackendInstanceID != "inst-1" || got.WindowHours != 4 {
		t.Fatalf("解析结果不符合预期: %+v", got)
	}

	rejects := []struct {
		name string
		raw  string
	}{
		{"unknown_field", `{"api_version":"1","request_id":"r1","expected_backend_instance_id":"i1","extra":1}`},
		{"missing_instance", `{"api_version":"1","request_id":"r1"}`},
		{"bad_api_version", `{"api_version":"2","request_id":"r1","expected_backend_instance_id":"i1"}`},
		{"window_too_large", `{"api_version":"1","request_id":"r1","expected_backend_instance_id":"i1","window_hours":999}`},
		{"trailing_token", `{"api_version":"1","request_id":"r1","expected_backend_instance_id":"i1"}{}`},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeL4OverviewArgs([]byte(tc.raw)); err == nil {
				t.Fatalf("用例 %s 应被拒绝，但解码成功", tc.name)
			}
		})
	}
}

func TestGoalConversationL3MeetingAndContextBackwardCompatible(t *testing.T) {
	// 旧格式 JSON 仍可正常解码
	legacy := `{"sequence":1,"command_id":"c1","status":"completed","goal_revision":2,"input":"hi","reply":"ok"}`
	var legacyTurn GoalConversationTurn
	if err := json.Unmarshal([]byte(legacy), &legacyTurn); err != nil {
		t.Fatalf("旧版 GoalConversationTurn 兼容性损坏: %v", err)
	}
	if legacyTurn.Sequence != 1 || legacyTurn.CrossTopicRef != nil || legacyTurn.CompressedCard != nil {
		t.Fatalf("旧版解码结果异常: %+v", legacyTurn)
	}

	// 新格式完整字段往返一致
	turn := GoalConversationTurn{
		Sequence:     3,
		CommandID:    "cmd-3",
		Status:       "completed",
		GoalRevision: 2,
		TopicID:      "topic-a",
		TopicTitle:   "移动与开火",
		SenderKind:   "bot",
		FromAgentRef: "dev-godot",
		ToAgentRef:   "adviser",
		CrossTopicRef: &GoalConversationCrossTopicRef{
			TargetTopicID:            "topic-b",
			TargetTopicTitle:         "敌机碰撞判定",
			TargetTurnSeq:            12,
			IsolatedFromCurrentTopic: true,
		},
		CompressedCard: &GoalConversationCompressedCard{
			TaskID:           "task-9",
			RunID:            "run-0824",
			BotRef:           "dev-godot",
			BotName:          "Godot开发 Bot",
			Status:           "running",
			DurationMS:       380000,
			CommandCount:     5,
			Summary:          "移动、开火与碰撞自检完成",
			AnchorEventSeq:   14,
			ArtifactCount:    2,
			ChangedFileCount: 2,
		},
		ExcludedSources: []GoalConversationExcludedSource{
			{Kind: "topic", Source: "conversation", Ref: "topic-a", Reason: "cross_topic_isolated"},
		},
	}
	raw, err := json.Marshal(turn)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var round GoalConversationTurn
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if round.CompressedCard == nil || round.CompressedCard.AnchorEventSeq != 14 ||
		round.CrossTopicRef == nil || !round.CrossTopicRef.IsolatedFromCurrentTopic ||
		len(round.ExcludedSources) != 1 {
		t.Fatalf("新字段往返不一致: %+v", round)
	}
}

func TestC1LinkedAnchorFieldsRoundTrip(t *testing.T) {
	detail := TaskDetailOut{
		TaskID: "t-1",
		Subtasks: []TaskLinkedSubtaskOut{
			{ID: "t2", Title: "移动与开火", Status: "done", DurationMS: 18, AnchorEventSeq: 2, RelPath: "scripts/player.gd"},
		},
		Artifacts: []TaskArtifactOut{
			{Ref: "art-1", Kind: "playable", Title: "蒸汽太空射击原型 r2", AnchorEventSeq: 5, PlayableEntryRef: "entry-r2"},
		},
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("TaskDetailOut 序列化失败: %v", err)
	}
	var gotDetail TaskDetailOut
	if err := json.Unmarshal(raw, &gotDetail); err != nil {
		t.Fatalf("TaskDetailOut 反序列化失败: %v", err)
	}
	if len(gotDetail.Subtasks) != 1 || gotDetail.Subtasks[0].AnchorEventSeq != 2 || gotDetail.Artifacts[0].PlayableEntryRef != "entry-r2" {
		t.Fatalf("TaskDetailOut 锚点字段丢失: %+v", gotDetail)
	}

	preview := TaskDeliveryPreviewReadOut{
		File: TaskDeliveryPreviewFileOut{
			FileRef: "f-1", RelPath: "scripts/player.gd", Changed: true, Additions: 84, Deletions: 6, AnchorEventSeq: 2,
		},
		UnifiedDiff:    "+ func _physics_process(delta):",
		AnchorEventSeq: 2,
		EOF:            true,
	}
	praw, err := json.Marshal(preview)
	if err != nil {
		t.Fatalf("TaskDeliveryPreviewReadOut 序列化失败: %v", err)
	}
	var gotPreview TaskDeliveryPreviewReadOut
	if err := json.Unmarshal(praw, &gotPreview); err != nil {
		t.Fatalf("TaskDeliveryPreviewReadOut 反序列化失败: %v", err)
	}
	if gotPreview.File.Additions != 84 || gotPreview.File.Deletions != 6 || gotPreview.AnchorEventSeq != 2 || gotPreview.UnifiedDiff == "" {
		t.Fatalf("预览 Diff 与锚点字段丢失: %+v", gotPreview)
	}
}
