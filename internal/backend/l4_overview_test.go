package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

func TestL4OverviewStrictValidationAndClassification(t *testing.T) {
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	ctx := context.Background()
	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)

	// 1. 建立两个不同状态的目标（规划挂起 + 待补答），验证 4 列状态泳道分组。
	boardOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "l4-t1",
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "主线研发",
	})
	if err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	topicID := boardOut.Topics[0].ID

	boardOut, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "l4-g1",
		Action:    uiprotocol.BoardActionCreateGoal,
		TopicID:   topicID,
		Title:     "规划中的飞车原型",
		Objective: "待排期",
	})
	if err != nil {
		t.Fatalf("CreateGoal backlog: %v", err)
	}
	gBacklogID := boardOut.Goals[0].ID

	boardOut, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "l4-g2",
		Action:    uiprotocol.BoardActionCreateGoal,
		TopicID:   topicID,
		Title:     "确认平台范围",
		Objective: "确认鸿蒙与苹果范围",
	})
	if err != nil {
		t.Fatalf("CreateGoal ask: %v", err)
	}
	var gAskID string
	for _, g := range boardOut.Goals {
		if g.ID != gBacklogID {
			gAskID = g.ID
			break
		}
	}
	if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:    "l4-q1",
		Action:       uiprotocol.BoardActionAskQuestion,
		GoalID:       gAskID,
		QuestionKind: string(goalbook.QuestionSingle),
		Prompt:       "首轮先做哪个平台？",
		Options: []uiprotocol.BoardOption{
			{ID: "iphone", Label: "iPhone"},
			{ID: "android", Label: "Android"},
		},
	}); err != nil {
		t.Fatalf("AskQuestion: %v", err)
	}

	// 2. 校验错误入参（未知字段、越界 window_hours、错误 instance_id）必须被拒绝。
	badPayloads := [][]byte{
		[]byte(`{"api_version":"1","request_id":"r1","expected_backend_instance_id":"` + svc.instanceID + `","extra":1}`),
		[]byte(`{"api_version":"1","request_id":"r2","expected_backend_instance_id":"` + svc.instanceID + `","window_hours":999}`),
		[]byte(`{"api_version":"1","request_id":"r3","expected_backend_instance_id":"b-wrong"}`),
	}
	for i, raw := range badPayloads {
		if _, p := l4OverviewRoute(ctx, svc, raw, baseArgsView{APIVersion: "1", RequestID: "r"}); p == nil {
			t.Fatalf("bad payload #%d should fail validation", i)
		}
	}

	// 3. 合法请求：返回 4 列固定泳道 + 活跃 Bot 条 + 近 4 小时用量摘要。
	goodRaw, _ := json.Marshal(map[string]any{
		"api_version":                  "1",
		"request_id":                   "r-ok",
		"expected_backend_instance_id": svc.instanceID,
		"expected_workspace_id":        svc.boardWorkspaceID(),
	})
	respAny, prob := l4OverviewRoute(ctx, svc, goodRaw, baseArgsView{APIVersion: "1", RequestID: "r-ok"})
	if prob != nil {
		t.Fatalf("l4OverviewRoute failed: %+v", prob)
	}
	rawResp, err := json.Marshal(respAny)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var out uiprotocol.L4OverviewOut
	if err := uiprotocol.DecodeStrict(rawResp, &out); err != nil {
		t.Fatalf("DecodeStrict L4OverviewOut failed: %v (raw=%s)", err, string(rawResp))
	}
	if len(out.Lanes) != 4 {
		t.Fatalf("want 4 lanes, got %d", len(out.Lanes))
	}
	if out.UsageSummary.WindowHours != 4 || out.UsageSummary.WindowLabel != "近 4 小时" {
		t.Fatalf("unexpected usage summary: %+v", out.UsageSummary)
	}
	if out.ActiveBots == nil || len(out.ActiveBots) != 0 {
		t.Fatalf("只有目标、没有顾问或任务时应返回空数组，得到 %#v", out.ActiveBots)
	}

	laneMap := map[string][]uiprotocol.L4LaneGoalCard{}
	for _, lane := range out.Lanes {
		laneMap[lane.Lane] = lane.Cards
	}
	if len(laneMap[uiprotocol.L4LanePendingDecision]) != 1 || laneMap[uiprotocol.L4LanePendingDecision][0].GoalID != gAskID {
		t.Fatalf("pending_decision lane mismatch: %+v", laneMap[uiprotocol.L4LanePendingDecision])
	}
	if len(laneMap[uiprotocol.L4LaneBacklog]) != 1 || laneMap[uiprotocol.L4LaneBacklog][0].GoalID != gBacklogID {
		t.Fatalf("backlog lane mismatch: %+v", laneMap[uiprotocol.L4LaneBacklog])
	}

	// 4. 验证已登记在 Web 允许调用清单中。
	if !slices.Contains(WebAllowedFunctions(), uiprotocol.FuncL4Overview) {
		t.Fatalf("FuncL4Overview must be in WebAllowedFunctions")
	}

	// 5. 校验 classifyGoalLane 覆盖 running / playable_review 边界。
	runningGoal := uiprotocol.BoardGoal{
		ID: "g-run", Title: "运行中", Status: "active", UpdatedAt: time.Now().UTC(),
		CurrentTask: &uiprotocol.BoardTaskRef{TaskID: "t-1", Stage: "running", Agent: "mcode"},
	}
	if got := classifyGoalLane(runningGoal); got != uiprotocol.L4LaneRunning {
		t.Fatalf("runningGoal lane = %q, want running", got)
	}
	reviewGoal := uiprotocol.BoardGoal{
		ID: "g-rev", Title: "可试玩", Status: "active", UpdatedAt: time.Now().UTC(),
		CurrentTask: &uiprotocol.BoardTaskRef{TaskID: "t-2", Stage: "succeeded", Agent: "mcode"},
	}
	if got := classifyGoalLane(reviewGoal); got != uiprotocol.L4LanePlayableReview {
		t.Fatalf("reviewGoal lane = %q, want playable_review", got)
	}
}

func TestL4OverviewAdviserFailureIsSessionScoped(t *testing.T) {
	s := newWebTestServer(t)
	s.open()
	cookie, session, _, _ := s.session(nil)
	other, otherSession, _, _ := s.session(nil)
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{\"choices\":[{\"message\":{\"content\":\"已恢复\"}}]}")
	}))
	defer model.Close()
	if err := s.svc.chat.ConfigureL3(l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{
		BaseURL: model.URL + "/v1", Model: "local-test",
	}}); err != nil {
		t.Fatal(err)
	}
	check := func(c *http.Cookie, csrf, want string) {
		t.Helper()
		resp, raw := s.callWebAPI(c, csrf, uiprotocol.FuncL4Overview, map[string]any{"expected_backend_instance_id": s.svc.InstanceID()}, nil)
		var out uiprotocol.L4OverviewOut
		if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil || len(out.ActiveBots) != 1 {
			t.Fatalf("独立顾问总览异常，HTTP %d，顾问 %v", resp.StatusCode, out.ActiveBots)
		}
		bot := out.ActiveBots[0]
		if bot.AgentRef != uiprotocol.ChatAgentRefL3Model || bot.State != want || bot.StatusLabel == "在线待命" {
			t.Errorf("当前会话期望 %s，实际 %+v", want, bot)
		}
	}
	ref := ""
	for _, want := range []string{"failed", "idle"} {
		resp, raw := s.callWebAPI(cookie, session.CSRF, uiprotocol.FuncChatSend, map[string]any{
			"agent_ref": uiprotocol.ChatAgentRefL3Model, "command_id": "l4-" + want, "text": "查询进度",
			"conversation_ref": ref, "expected_backend_instance_id": s.svc.InstanceID(),
		}, nil)
		var sent uiprotocol.ChatOut
		if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &sent) != nil || sent.ConversationRef == "" {
			t.Fatalf("发送失败，HTTP %d", resp.StatusCode)
		}
		ref = sent.ConversationRef
		deadline := time.Now().Add(5 * time.Second)
		for {
			snap, err := s.svc.chat.Get(ref)
			if err != nil || time.Now().After(deadline) {
				t.Fatalf("等待 %s，实际 %s，err=%v", want, snap.Stage, err)
			}
			if snap.Stage == want {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		check(cookie, session.CSRF, want)
		check(other, otherSession.CSRF, "idle")
	}
}
