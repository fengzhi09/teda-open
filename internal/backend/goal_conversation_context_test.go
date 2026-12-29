package backend

import (
	"strings"
	"testing"

	"teda/internal/uiprotocol"
)

func TestGoalConversationContextStaticFirstOrdering(t *testing.T) {
	binding := goalConversationBinding{scope: "scope-1"}
	items := []goalContextItem{
		{GoalConversationSource: uiprotocol.GoalConversationSource{Kind: "private_experience", Source: "experience_store", Ref: "exp-1", Revision: 1}, Text: "经验"},
		{GoalConversationSource: uiprotocol.GoalConversationSource{Kind: "confirmed_answer", Source: "goalbook", Ref: "qa-1", Revision: 1}, Text: "确认答复"},
		{GoalConversationSource: uiprotocol.GoalConversationSource{Kind: "verified_tags", Source: "goalbook", Ref: "g-1", Revision: 3}, Text: "标签"},
		{GoalConversationSource: uiprotocol.GoalConversationSource{Kind: "goal", Source: "goalbook", Ref: "g-1", Revision: 3}, Text: "目标正文"},
		{GoalConversationSource: uiprotocol.GoalConversationSource{Kind: "confirmed_answer", Source: "goalbook", Ref: "pin-qa", Revision: 1}, Text: "置顶答复"},
	}
	turns := []goalTurnRecord{
		{GoalConversationTurn: uiprotocol.GoalConversationTurn{Sequence: 1, CommandID: "c1", Status: goalTurnComplete, Input: "第一轮"}, Scope: "scope-1"},
		{GoalConversationTurn: uiprotocol.GoalConversationTurn{Sequence: 2, CommandID: "c2", Status: goalTurnComplete, Input: "第二轮"}, Scope: "scope-1"},
	}
	prompt, sources, _, prob := goalTurnContextWithOptions(binding, items, turns, nil, goalTurnContextOptions{PinRefs: []string{"pin-qa"}})
	if prob != nil {
		t.Fatalf("goalTurnContextWithOptions failed: %+v", prob)
	}
	wantKinds := []string{"goal", "verified_tags", "confirmed_answer", "turn_receipt", "turn_receipt", "private_experience", "confirmed_answer"}
	wantRefs := []string{"g-1", "g-1", "qa-1", "c1", "c2", "exp-1", "pin-qa"}
	if len(sources) != len(wantRefs) {
		t.Fatalf("sources length = %d, want %d: %+v", len(sources), len(wantRefs), sources)
	}
	for i := range sources {
		if sources[i].Kind != wantKinds[i] || sources[i].Ref != wantRefs[i] {
			t.Fatalf("sources[%d] = %+v, want kind=%s ref=%s", i, sources[i], wantKinds[i], wantRefs[i])
		}
	}
	if sources[6].Reason != "pinned_by_user" {
		t.Fatalf("pinned override reason = %s, want pinned_by_user", sources[6].Reason)
	}
	markers := []string{"目标正文", "确认答复", "第一轮", "第二轮", "经验", "置顶答复"}
	last := -1
	for _, m := range markers {
		idx := strings.Index(prompt, m)
		if idx <= last {
			t.Fatalf("prompt marker %q out of order (idx=%d last=%d): %s", m, idx, last, prompt)
		}
		last = idx
	}
}
