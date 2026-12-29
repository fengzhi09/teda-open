package l4route

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"teda/internal/decision"
)

func TestNewRouteRequiresConsistentActionEvidence(t *testing.T) {
	for _, tt := range []struct {
		name                                  string
		candidateConfusion, forward, reversed float64
		action                                string
	}{
		{"separate objective", 30, .57, .56, actionNew},
		{"uncertain action", 30, .54, .55, actionAsk},
		{"option order disagreement", 30, .63, .49, actionAsk},
		{"at threshold", 30, .5625, .5625, actionAsk},
		{"uncertain candidate", 90, .70, .70, actionAsk},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveNewProject(Result{Action: actionAsk, Confusion: &tt.candidateConfusion, Threshold: DefaultThreshold}, tt.forward, tt.reversed)
			if got.Action != tt.action || got.ProjectID != "" || got.Confusion == nil ||
				*got.Confusion < 0 || *got.Confusion > 100 {
				t.Fatalf("route = %+v", got)
			}
		})
	}
}

func TestExistingRouteRequiresOneNamedProject(t *testing.T) {
	projects := []Project{{ID: "p-1", Label: "仓库台账"}, {ID: "p-2", Label: "仓库台账"}, {ID: "p-3", Label: "仓库月报"}}
	cases := []struct {
		name, objective, winner string
		probabilities           map[string]float64
		action, id              string
	}{
		{"named continuation", "给仓库月报增加统计", "E", map[string]float64{"E": .7, newKey: .2, askKey: .1}, actionExisting, "p-3"},
		{"unidentified continuation", "给那个增加统计", "E", map[string]float64{"E": .7, newKey: .2, askKey: .1}, actionAsk, ""},
		{"duplicate titles", "给仓库台账增加统计", "C", map[string]float64{"C": .7, newKey: .2, askKey: .1}, actionAsk, ""},
		{"only a title", "「仓库月报」", "E", map[string]float64{"E": .7, newKey: .2, askKey: .1}, actionAsk, ""},
		{"opinion disagreement", "给仓库月报增加统计", "E", map[string]float64{"E": .2, newKey: .7, askKey: .1}, actionAsk, ""},
		{"candidate tie", "给仓库月报增加统计", "E", map[string]float64{"E": .5, newKey: .5, askKey: 0}, actionAsk, ""},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			firstConfusion := 40.0
			input := Result{Action: actionAsk, Confusion: &firstConfusion, Threshold: DefaultThreshold, Provider: "valen", Model: "test-model"}
			got := resolveNamedProject(input, tt.winner, namedProjects(tt.objective, projects), projects, tt.probabilities, tt.objective)
			if got.Action != tt.action || got.ProjectID != tt.id || got.Confusion == nil ||
				*got.Confusion < 0 || *got.Confusion > 100 || got.Provider != input.Provider || got.Model != input.Model {
				t.Fatalf("route = %+v", got)
			}
		})
	}
}

func TestRouteRequiresIndependentEvidenceBesidesModelConfidence(t *testing.T) {
	const provider = "valen"
	projects := []Project{{ID: "p-1", Label: "仓库月报"}}
	for _, tt := range []struct {
		name         string
		objective    string
		ownership    string
		independent  bool
		failAction   bool
		denyAction   bool
		cancelGoal   bool
		wantAction   string
		wantID       string
		wantScore    bool
		wantDecision int
		wantGoal     bool
	}{
		{name: "named action", objective: "给仓库月报增加统计", ownership: "C", wantAction: actionExisting, wantID: "p-1", wantScore: true, wantDecision: 2, wantGoal: true},
		{name: "title only", objective: "「仓库月报」🎨", ownership: "C", wantAction: actionAsk, wantScore: true, wantDecision: 1},
		{name: "title with year", objective: "仓库月报（2026）", ownership: "C", wantAction: actionAsk, wantScore: true, wantDecision: 1},
		{name: "related title", objective: "仓库月报统计表", ownership: "C", denyAction: true, wantAction: actionAsk, wantScore: true, wantDecision: 2},
		{name: "named conflict", objective: "为仓库月报另做一个独立统计平台", ownership: "C", independent: true, wantAction: actionAsk, wantScore: true, wantDecision: 2, wantGoal: true},
		{name: "unregistered title", objective: "媒体素材库", ownership: newKey, wantAction: actionAsk, wantScore: true, wantDecision: 2, wantGoal: true},
		{name: "independent work", objective: "开发独立的社区服务预约系统", ownership: newKey, independent: true, wantAction: actionNew, wantScore: true, wantDecision: 2, wantGoal: true},
		{name: "action unavailable", objective: "开发独立的校园门禁系统", ownership: newKey, independent: true, failAction: true, wantAction: actionAsk, wantDecision: 2},
		{name: "canceled semantic check", objective: "开发独立的桌面录音软件", ownership: newKey, independent: true, cancelGoal: true, wantAction: actionAsk, wantScore: true, wantDecision: 2, wantGoal: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls int
			var checkedGoal bool
			propose := func(_ context.Context, in decision.Input) (decision.Result, error) {
				calls++
				res := decision.Result{Provider: provider, Model: valenRouteTestModel}
				if calls == 2 && tt.failAction {
					return res, decision.ErrUnavailable
				}
				res.Answers = make(map[string]decision.Answer, len(in.Questions))
				for id, question := range in.Questions {
					winner := tt.ownership
					switch id {
					case action:
						winner = newKey
					case reversedAction:
						winner = askKey
					}
					if tt.denyAction && calls == 2 {
						if winner == newKey {
							winner = askKey
						} else {
							winner = newKey
						}
					}
					var opts map[string]string
					if err := json.Unmarshal(question.Criteria, &opts); err != nil {
						t.Fatal(err)
					}
					dist := make(map[string]float64, len(opts))
					for key := range opts {
						dist[key] = 0
					}
					if _, ok := dist[winner]; !ok {
						t.Fatalf("cannot select %q in %s", winner, id)
					}
					dist[winner] = 1
					res.Answers[id] = decision.Answer{Distribution: dist}
				}
				return res, nil
			}
			checkGoal := func(_ context.Context, objective string) (bool, error) {
				checkedGoal = true
				if objective != tt.objective {
					t.Fatalf("goal = %q, want text submitted by the user", objective)
				}
				if tt.cancelGoal {
					cancel()
				}
				return tt.independent, nil
			}
			result := route(ctx, propose, checkGoal, tt.objective, projects, DefaultThreshold)
			if result.Action != tt.wantAction || result.ProjectID != tt.wantID || (result.Confusion != nil) != tt.wantScore ||
				result.Provider != provider || result.Model != valenRouteTestModel || calls != tt.wantDecision || checkedGoal != tt.wantGoal {
				t.Fatalf("route = %+v, decision calls = %d, goal checked = %t", result, calls, checkedGoal)
			}
		})
	}
}

func TestRoutingOmitsUnavailableAndStaleScores(t *testing.T) {
	input := make([]Project, maxProjects+1)
	got := Route(context.Background(), nil, "做好交付", input, 80)
	if got.Action != actionAsk || got.Confusion != nil || got.Provider != "none" || got.Threshold != 80 {
		t.Fatalf("overflow route = %+v", got)
	}
	got = Route(context.Background(), nil, "做好交付", nil, 0)
	if got.Action != actionAsk || got.Confusion != nil || got.Provider != "none" || got.Threshold != 0 {
		t.Fatalf("unavailable route = %+v", got)
	}
	score := 4.0
	got = ChangedProjects(Result{Action: actionExisting, ProjectID: "p-1", Confusion: &score, Provider: "valen"})
	if got.Action != actionAsk || got.Confusion != nil || got.ProjectID != "" {
		t.Fatalf("stale route = %+v", got)
	}
}

const valenRouteTestModel = "Valen-Team/Valen-Decision-1.5-0.8B@dc9d3924ae3f129264b89ee6ce18ec30c8defb73"

func TestValenProjectRouteLocal(t *testing.T) {
	if os.Getenv("TEDA_TEST_VALEN_ROUTE") != "1" {
		t.Skip("set TEDA_TEST_VALEN_ROUTE=1 with Valen configured on the test host")
	}
	engine := &decision.Engine{}
	defer engine.Close()
	projects := []Project{
		{ID: "month", Label: "仓库月报"},
		{ID: "race", Label: "太空飞车"},
		{ID: "expense", Label: "报销审批系统"},
	}
	for _, tt := range []struct {
		objective string
		projects  []Project
		action    string
		projectID string
	}{
		{"仓库月报（2026）", projects, actionAsk, ""},
		{"仓库月报统计表", projects, actionAsk, ""},
		{"那个改一下", projects, actionAsk, ""},
		{"继续太空飞车，给比赛计时加上毫秒显示", projects, actionExisting, "race"},
		{"把报销审批系统的金额上限从两千提高到五千", projects, actionExisting, "expense"},
		{"开发一套独立的社区停车预约平台，供居民预约访客车位", nil, actionNew, ""},
	} {
		t.Run(tt.objective, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
			defer cancel()
			result := Route(ctx, engine, tt.objective, tt.projects, DefaultThreshold)
			raw, _ := json.Marshal(result)
			t.Log(string(raw))
			if result.Action != tt.action || result.ProjectID != tt.projectID || result.Threshold != 75 ||
				result.Provider != "valen" || result.Model != valenRouteTestModel || result.Confusion == nil {
				t.Fatalf("route = %s, want action %s for %q with a valid Valen score", raw, tt.action, tt.projectID)
			}
		})
	}
}
