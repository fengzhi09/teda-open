package goalbook

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestDecodeStateSummaryMatchesStoreLoad 确认只读摘要解码与 Store 加载共用同一契约。
func TestDecodeStateSummaryMatchesStoreLoad(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws-summary")
	s := openStore(t, dir)
	topic, _, err := s.CreateTopic(CreateTopicInput{ID: "top_summary", Title: "摘要议题"})
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	if _, _, err := s.CreateGoal(CreateGoalInput{ID: "goal_summary", TopicID: topic.ID, Title: "摘要目标"}); err != nil {
		t.Fatalf("create goal: %v", err)
	}
	goals, err := s.ListGoals(GoalFilter{})
	if err != nil {
		t.Fatalf("list goals: %v", err)
	}
	wantLatest := goals[0].UpdatedAt
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, stateFileName))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}

	summary, err := DecodeStateSummary(raw)
	if err != nil {
		t.Fatalf("DecodeStateSummary: %v", err)
	}
	if summary.TopicCount != 1 || summary.GoalCount != 1 || !summary.UpdatedAt.Equal(wantLatest) {
		t.Fatalf("摘要与真实加载不一致：%+v want updated_at %s", summary, wantLatest.Format(time.RFC3339Nano))
	}

	for name, bad := range map[string][]byte{
		"未知版本":     []byte(`{"schema_version":999,"store_seq":0,"topics":{},"goals":{},"commands":{}}`),
		"缺必需映射":    []byte(`{"schema_version":1,"store_seq":0,"topics":{},"goals":{}}`),
		"损坏":       []byte(`{not json`),
		"非法议题":     []byte(`{"schema_version":1,"store_seq":0,"topics":{"top_x":{"id":"top_x","revision":1,"title":"","created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-01T00:00:00Z"}},"goals":{},"commands":{}}`),
		"目标引用缺失议题": []byte(`{"schema_version":1,"store_seq":0,"topics":{},"goals":{"goal_x":{"id":"goal_x","topic_id":"missing","revision":1,"spec_revision":1,"title":"t","status":"active","created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-01T00:00:00Z"}},"commands":{}}`),
		"目标状态未知":   []byte(`{"schema_version":1,"store_seq":0,"topics":{},"goals":{"goal_x":{"id":"goal_x","topic_id":"top_x","revision":1,"spec_revision":1,"title":"t","status":"weird","created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-01T00:00:00Z"}},"commands":{}}`),
		"尾随内容":     append([]byte(`{"schema_version":1,"store_seq":0,"topics":{},"goals":{},"commands":{}}`), []byte(" {}")...),
		"超限":       make([]byte, defaultMaxStateBytes+1),
	} {
		if _, err := DecodeStateSummary(bad); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("%s 应按加载契约返回 ErrCorrupt，得到 %v", name, err)
		}
	}

	// 含未知字段的旧库与 Store 加载一致：容忍并给出真实计数。
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	doc["future_field"] = map[string]any{"x": 1}
	withUnknown, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if _, err := DecodeStateSummary(withUnknown); err != nil {
		t.Fatalf("未知字段应与 Store 加载一致被容忍：%v", err)
	}
}
