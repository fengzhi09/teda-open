package backend

import (
	"strings"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

func TestGoalConsultationExcludesIneligibleAnswersAndReceipts(t *testing.T) {
	svc := &Service{}
	g := goalbook.Goal{ID: "current", TopicID: "topic", SpecRevision: 2, Objective: "当期目标"}
	valid := goalbook.Question{
		ID: "valid", GoalID: g.ID, TopicID: g.TopicID, SpecRevision: g.SpecRevision, QuestionRevision: 3,
		QuestionSpec: goalbook.QuestionSpec{Kind: goalbook.QuestionText, Prompt: "当前业务问题"},
		Status:       goalbook.QuestionAnswered, Answer: &goalbook.AnswerRecord{Text: "当前业务答案"},
	}
	g.QuestionHistory = append(g.QuestionHistory, valid)
	secret, canceled, stale, foreign := valid, valid, valid, valid
	secret.ID, secret.Kind, secret.Prompt = "secret", goalbook.QuestionSecret, "凭据题不得进入输入"
	canceled.ID, canceled.Status, canceled.Prompt = "canceled", goalbook.QuestionCanceled, "取消题不得进入输入"
	stale.ID, stale.SpecRevision, stale.Prompt = "stale", 1, "旧规格题不得进入输入"
	foreign.ID, foreign.GoalID, foreign.Prompt = "foreign", "other", "其他目标题不得进入输入"
	g.QuestionHistory = append(g.QuestionHistory, secret, canceled, stale, foreign)
	items := svc.goalConsultationItems(t.Context(), g)
	prompt := formatGoalConsultation(items)
	if len(items) != 2 || !strings.Contains(prompt, valid.Answer.Text) || strings.Contains(prompt, "不得进入输入") {
		t.Fatalf("目标顾问收到的事实范围不符：%s", prompt)
	}
	receipt := goalTurnRecord{Scope: "live", GoalConversationTurn: uiprotocol.GoalConversationTurn{
		CommandID: "answered-turn", Status: goalTurnComplete, GoalRevision: g.SpecRevision, Reply: valid.Answer.Text,
		ContextSources: []uiprotocol.GoalConversationSource{items[1].GoalConversationSource},
	}}
	binding := goalConversationBinding{goal: g, scope: receipt.Scope}
	result, sources, prob := goalTurnContext(binding, items[:1], []goalTurnRecord{receipt}, nil)
	if prob != nil || len(sources) != 1 || strings.Contains(result, valid.Answer.Text) {
		t.Fatal("失效答复仍能通过默认选择的目标回执进入模型")
	}
	ids := []string{receipt.CommandID}
	if _, _, prob := goalTurnContext(binding, items[:1], []goalTurnRecord{receipt}, &ids); prob == nil || prob.Code != uiprotocol.CodeAccessDenied {
		t.Fatal("显式选择回执绕过了答复当前可见性检查")
	}
	g.Objective = strings.Repeat("长", goalContextMaxBytes)
	if _, _, prob := goalTurnContext(binding, svc.goalConsultationItems(t.Context(), g), nil, nil); prob == nil {
		t.Fatal("超过预算的目标正文不能静默截断")
	}
}
