package l4route

import (
	"context"
	"os"
	"testing"
	"time"

	"teda/internal/decision"
	"teda/internal/uiprotocol"
)

func TestValenGoalRouteLocal(t *testing.T) {
	if os.Getenv("TEDA_TEST_VALEN_ROUTE") != "1" {
		t.Skip("set TEDA_TEST_VALEN_ROUTE=1 with Valen configured on the test host")
	}
	engine := &decision.Engine{}
	defer engine.Close()
	lap := GoalCandidate{ID: "lap", Objective: "有效计圈和比赛计时。交付 lap.js，导出 lap(trace)，按顺序通过两个检查点再正向过线才加一圈。逐一核对完整、漏点和逆向过线。比赛用时先按秒显示。"}
	replay := GoalCandidate{ID: "replay", Objective: "再单独做一个赛后回放，显示回放进度，先给我方案。"}
	suppliers := GoalCandidate{ID: "supplier-registry", Objective: "供应商资料登记，核对企业名称与联系方式，重复登记须拦截。"}
	for _, tt := range []struct {
		name       string
		text       string
		answer     string
		candidates []GoalCandidate
		want       GoalResult
	}{
		{"auto project", "给太空飞车再单独做一个赛后回放，显示回放进度，先给我方案。", "", []GoalCandidate{lap}, GoalResult{Action: uiprotocol.GoalRouteNew}},
		{"ambiguous", "把时间改成毫秒", "", []GoalCandidate{lap, replay}, GoalResult{Action: uiprotocol.GoalRouteAskUser}},
		{"answer replay", "把时间改成毫秒", "回放进度", []GoalCandidate{lap, replay}, GoalResult{Action: uiprotocol.GoalRouteExisting, GoalID: replay.ID}},
		{"reordered answer", "把时间改成毫秒", "回放进度", []GoalCandidate{replay, lap}, GoalResult{Action: uiprotocol.GoalRouteExisting, GoalID: replay.ID}},
		{"existing supplier work", "继续供应商资料登记，给企业联系方式增加校验。", "", []GoalCandidate{suppliers}, GoalResult{Action: uiprotocol.GoalRouteExisting, GoalID: suppliers.ID}},
		{"still ambiguous", "把时间改成毫秒", "就是刚才那个", []GoalCandidate{lap, replay}, GoalResult{Action: uiprotocol.GoalRouteAskUser}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
			defer cancel()
			proposer := valenGoalTestProposer{engine: engine, t: t}
			got := RouteGoal(ctx, proposer, tt.text, tt.answer, tt.candidates)
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
			t.Logf("action=%s goal=%s", got.Action, got.GoalID)
		})
	}
}

type valenGoalTestProposer struct {
	engine *decision.Engine
	t      *testing.T
}

func (p valenGoalTestProposer) Propose(ctx context.Context, in decision.Input) (decision.Result, error) {
	p.t.Helper()
	result, err := p.engine.Propose(ctx, in)
	if err != nil || result.Provider != "valen" || result.Model != valenRouteTestModel || len(result.Answers) != len(in.Questions) {
		p.t.Fatalf("expected answers from pinned Valen revision, got %q %q with %d answers (%v)",
			result.Provider, result.Model, len(result.Answers), err)
	}
	return result, nil
}
