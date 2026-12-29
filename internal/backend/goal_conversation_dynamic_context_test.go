package backend

import (
	"strings"
	"testing"

	"teda/internal/uiprotocol"
)

func TestGoalTurnDynamicContextExclusionAndTopicIsolation(t *testing.T) {
	binding := goalConversationBinding{scope: "scope-1"}
	items := []goalContextItem{
		{
			GoalConversationSource: uiprotocol.GoalConversationSource{
				Kind: "goal_spec", Source: "goalbook", Ref: "goal-1", Revision: 1, Reason: "current_goal",
			},
			Text: "开发太空射击原型",
		},
		{
			GoalConversationSource: uiprotocol.GoalConversationSource{
				Kind: "confirmed_answer", Source: "goalbook", Ref: "controls.md", Revision: 2, Reason: "current_goal_answer",
			},
			Text: "按 controls.md 绑定方向键与开火键",
		},
	}
	turns := []goalTurnRecord{
		{
			GoalConversationTurn: uiprotocol.GoalConversationTurn{
				Sequence: 1, CommandID: "cmd-topic-a", Status: goalTurnComplete,
				TopicID: "topic-a", Input: "议题A：射击移动", Reply: "已在议题A规划移动",
			},
			Scope: "scope-1",
		},
		{
			GoalConversationTurn: uiprotocol.GoalConversationTurn{
				Sequence: 2, CommandID: "cmd-topic-b", Status: goalTurnComplete,
				TopicID: "topic-b", Input: "议题B：太空飞车赛道", Reply: "议题B赛道噪声",
			},
			Scope: "scope-1",
		},
		{
			GoalConversationTurn: uiprotocol.GoalConversationTurn{
				Sequence: 3, CommandID: "cmd-cross", Status: goalTurnComplete,
				TopicID: "topic-a", Input: "@开发Bot 议题B做到哪了", Reply: "议题B进度80%",
				CrossTopicRef: &uiprotocol.GoalConversationCrossTopicRef{
					TargetTopicID: "topic-b", TargetTopicTitle: "议题B", IsolatedFromCurrentTopic: true,
				},
			},
			Scope: "scope-1",
		},
	}

	// BU-W05 + BU-W09: 在议题 A 下排除 controls.md 后组装动态上下文。
	prompt, sources, excluded, prob := goalTurnContextWithOptions(binding, items, turns, nil, goalTurnContextOptions{
		TopicID:     "topic-a",
		ExcludeRefs: []string{"controls.md"},
		PinRefs:     []string{"goal-1"},
	})
	if prob != nil {
		t.Fatalf("goalTurnContextWithOptions failed: %+v", prob)
	}
	// 1. 被排除的 controls.md 绝不能进入模型 Prompt。
	if strings.Contains(prompt, "controls.md") {
		t.Fatalf("excluded ref leaked into prompt: %s", prompt)
	}
	// 2. 议题 B 噪声和跨议题 @Bot 引文绝不能混入议题 A 的模型 Prompt。
	if strings.Contains(prompt, "太空飞车赛道") || strings.Contains(prompt, "进度80%") {
		t.Fatalf("other-topic or cross-topic noise leaked into Topic A prompt: %s", prompt)
	}
	// 3. 议题 A 原记录和置顶目标必须保留。
	if !strings.Contains(prompt, "议题A：射击移动") || !strings.Contains(prompt, "开发太空射击原型") {
		t.Fatalf("expected Topic A context missing from prompt: %s", prompt)
	}
	// 4. sources 与 excluded 完整可解释。
	pinnedFound := false
	for _, s := range sources {
		if s.Ref == "goal-1" && s.Reason == "pinned_by_user" {
			pinnedFound = true
		}
		if s.Ref == "controls.md" {
			t.Fatalf("excluded source appeared in sources: %+v", s)
		}
	}
	if !pinnedFound {
		t.Fatalf("expected goal-1 pinned_by_user in sources: %+v", sources)
	}
	reasons := map[string]string{}
	for _, e := range excluded {
		reasons[e.Ref] = e.Reason
	}
	if reasons["controls.md"] != "excluded_by_user" {
		t.Fatalf("expected controls.md excluded_by_user, got %+v", excluded)
	}
	if reasons["cmd-topic-b"] != "isolated_other_topic" {
		t.Fatalf("expected cmd-topic-b isolated_other_topic, got %+v", excluded)
	}
	if reasons["cmd-cross"] != "isolated_cross_topic_ref" {
		t.Fatalf("expected cmd-cross isolated_cross_topic_ref, got %+v", excluded)
	}
}
