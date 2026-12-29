package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

func TestPresalesWomenswearControlledContinuation(t *testing.T) {
	runPresalesWomenswearContinuation(t, "", "", false)
}

func TestPresalesWomenswearRealLocalContinuation(t *testing.T) {
	base, model := requirePresalesRealTestEndpoint(t)
	runPresalesWomenswearContinuation(t, base, model, false)
}

func TestPresalesWomenswearW15WithFallbackField(t *testing.T) {
	runPresalesWomenswearContinuation(t, "", "", true)
}

func runPresalesWomenswearContinuation(t *testing.T, base, model string, useFallbackField bool) {
	fixture := readWomenswearFixture(t)
	stories, err := os.ReadFile("../../docs/biz-cases/womenswear-story.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"W02", "W09", "W15", "W16"} {
		if useFallbackField && name != "W15" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			_, block, _ := strings.Cut(string(stories), "### "+name+" ")
			block, _, _ = strings.Cut(block, "\n### ")
			regions := strings.Split(block, "“")
			var words []string
			for _, quoted := range regions[1:] {
				if turn, _, ok := strings.Cut(quoted, "”"); ok {
					words = append(words, turn)
				}
			}
			replies := presalesContinuationReplies(name, words)
			if useFallbackField {
				replies[1].Fit = &presales.FitDemand{FallbackColors: []string{"红"}}
				replies[1].Evidence["fallback_colors"] = replies[1].Evidence["primary_color"]
				delete(replies[1].Evidence, "primary_color")
			}
			if len(words) != len(replies) {
				t.Fatalf("故事台词与受控响应数不符：%d / %d", len(words), len(replies))
			}
			var calls atomic.Int32
			modelBase, modelName := base, model
			if modelBase == "" {
				transport := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					index := int(calls.Add(1)) - 1
					var req struct{ Messages []l3model.Message }
					if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil ||
						index >= len(words) || validatePresalesNumberedUser(req.Messages, words[index]) != nil {
						t.Error("本机模型应只收到本轮顾客原话")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					for _, old := range words[:index] {
						if strings.Contains(req.Messages[0].Content, old) {
							t.Error("后续提示里不得重新注入旧原话")
							w.WriteHeader(http.StatusBadRequest)
							return
						}
					}
					raw, err := json.Marshal(replies[index])
					if err != nil {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
						"message": l3model.Message{Role: "assistant", Content: string(raw)}, "finish_reason": "stop"}}})
				}))
				t.Cleanup(transport.Close)
				modelBase, modelName = transport.URL+"/v1", "synthetic-model-continuation"
			}
			now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
			ws := t.TempDir()
			srv := startPresalesDualServer(t, Config{Workspace: ws, WorkspaceID: "ws-womenswear-continue", StateDir: t.TempDir(),
				Presales: &PresalesConfig{Now: func() time.Time { return now }},
				L3:       &l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{BaseURL: modelBase, Model: modelName}},
			})
			if base != "" {
				srv.http.Timeout = 60 * time.Second
			}
			publishT62Store(t, srv.svc, ws, filepath.Join(ws, "main"), fixture.store(t, now, name, "P", "甲"), true)
			interpret := true
			start := uiprotocol.GoalsStartArgs{CommandID: "turn-first", ExpectedBackendInstanceID: srv.svc.InstanceID(),
				Confirmed: true, TopicTitle: "续轮 " + name, SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
				Draft: uiprotocol.GoalStartDraft{Title: name, Objective: words[0]}, Presales: &uiprotocol.PresalesDemandArgs{InterpretObjective: &interpret}}
			first, _ := callPresalesWebOK[uiprotocol.GoalsStartOut](t, srv, uiprotocol.FuncGoalsStart, start)
			if name == "W15" && first.Presales.Status == uiprotocol.GoalsStartPresalesStatusAskUser {
				checkWomenswearOutcome(t, first.Presales, womenswearCase{name + "/数量待确认", "ask_user", []string{"购买几件"}, 0})
				answered := answerWomenswear(t, srv, first.GoalID, first.GoalRevision, first.Presales, "1")
				first.GoalRevision, first.Presales = findBoardGoal(t, answered.Goals, first.GoalID).Revision, answered.Presales
				checkWomenswearOutcome(t, first.Presales, womenswearCase{name + "/只白", "no_match", []string{"白色 M 码目前缺货"}, 1})
			} else if name == "W15" {
				checkWomenswearOutcome(t, first.Presales, womenswearCase{name + "/只白", "no_match", []string{"白色 M 码目前缺货"}, 1})
			} else {
				checkWomenswearOutcome(t, first.Presales, womenswearCase{name + "/首轮", "draft", []string{"红色 M 码"}, 2})
			}
			revision := first.GoalRevision
			for i, word := range words[1:] {
				before := calls.Load()
				reopened, err := srv.cli.PresalesReopen(t.Context(), uiprotocol.BoardApplyArgs{
					GoalID: first.GoalID, ExpectedRevision: revision, Objective: word,
					Reason: "客服确认同一顾客的新原话", Presales: &uiprotocol.PresalesDemandArgs{InterpretObjective: &interpret},
				})
				if err != nil {
					t.Fatalf("同一目标显式重开失败: %v", err)
				}
				goal := findBoardGoal(t, reopened.Goals, first.GoalID)
				if calls.Load() != before {
					t.Fatal("重开不得自行调用模型")
				}
				if name == "W16" && i > 0 {
					if goal.PresalesDemand == nil || goal.PresalesDemand.Fit != nil || goal.PresalesDemand.BudgetFen != nil {
						t.Fatalf("先前被拒的原话不能作为下一轮已核对条件: %+v", goal.PresalesDemand)
					}
				} else if goal.PresalesDemand == nil || goal.PresalesDemand.Fit == nil || goal.PresalesDemand.BudgetFen == nil {
					t.Fatalf("重开应显示上一轮核对条件: %+v", goal.PresalesDemand)
				}
				for _, old := range goal.Deliveries {
					if old.Status == "draft" || old.Status == "ready" {
						t.Fatal("重新解释前仍展示已失效草稿")
					}
				}
				args := uiprotocol.GoalsStartArgs{CommandID: "turn-next-" + string(rune('1'+i)), ExpectedBackendInstanceID: srv.svc.InstanceID(),
					Confirmed: true, GoalID: goal.ID, TopicID: first.TopicID, ExpectedGoalRevision: goal.Revision,
					SuiteID: start.SuiteID, SuiteRevision: start.SuiteRevision, Draft: uiprotocol.GoalStartDraft{Title: name, Objective: word}}
				if name == "W16" {
					_, denied, _ := callPresalesWebErr(t, srv, uiprotocol.FuncGoalsStart, args)
					if denied.Error.Code != uiprotocol.CodeAccessDenied {
						t.Fatalf("后续交易或代发必须被拒绝: %+v", denied.Error)
					}
					latest := findBoardGoal(t, getBoardOut(t, srv.cli).Goals, first.GoalID)
					revision = latest.Revision
					continue
				}
				next, _ := callPresalesWebOK[uiprotocol.GoalsStartOut](t, srv, uiprotocol.FuncGoalsStart, args)
				if next.GoalID != first.GoalID || next.GoalSpecRevision <= first.GoalSpecRevision ||
					next.Presales == nil || next.Presales.Demand == nil || next.Presales.Demand.BudgetFen == nil || *next.Presales.Demand.BudgetFen != 30000 {
					t.Fatalf("续轮必须保留原目标和已核预算: %+v", next)
				}
				want := womenswearCase{name + "/续轮", "draft", []string{"红色 M 码"}, 2}
				if name == "W09" {
					want = womenswearCase{name + "/更正", "needs_materials", []string{"无法确定"}, 1}
					if fit := next.Presales.Demand.Fit; fit == nil || fit.ChestCM != 91 || fit.WaistCM != 74 {
						t.Fatalf("只替换新句核实的胸围: %+v", fit)
					}
				} else if name == "W15" && i == 1 {
					want = womenswearCase{name + "/恢复只白", "no_match", []string{"白色 M 码目前缺货"}, 1}
					if len(next.Presales.Demand.Fit.FallbackColors) != 0 || strings.Contains(next.Presales.Summary, "红色") {
						t.Fatalf("顾客收回换色许可后必须清空: %+v", next.Presales)
					}
				}
				checkWomenswearOutcome(t, next.Presales, want)
				if name == "W02" {
					draft := next.Presales.Delivery.Draft
					first := strings.Split(draft, "\n")[0]
					if !strings.Contains(first, "红色 M 码") || !strings.Contains(first, "有货") || !strings.Contains(first, "299") {
						t.Fatalf("W02 续答首行应先报告已授权备选有货与价格: %q", draft)
					}
					if !strings.Contains(draft, "白色 M 码目前缺货") || !strings.Contains(draft, "尺码表") || !strings.Contains(draft, "换色") {
						t.Fatalf("W02 续答须保留原缺货事实、尺码表与换色授权: %q", draft)
					}
				}
				revision = next.GoalRevision
			}
			if base == "" && name == "W02" {
				const followup = "同一款刚才推荐的是哪种颜色？"
				reopened, err := srv.cli.PresalesReopen(t.Context(), uiprotocol.BoardApplyArgs{
					GoalID: first.GoalID, ExpectedRevision: revision, Objective: followup,
					Reason: "核对撤权后的原咨询", Presales: &uiprotocol.PresalesDemandArgs{InterpretObjective: &interpret},
				})
				if err != nil {
					t.Fatal(err)
				}
				goal := findBoardGoal(t, reopened.Goals, first.GoalID)
				cat, _, current, err := srv.svc.openAuthorizedPresalesContext(t.Context(), "P~A", "T1")
				if err != nil {
					t.Fatal(err)
				}
				defer cat.Close()
				store, err := srv.svc.openPresalesLocalStoreService(cat.Service(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Revoke(t.Context(), current.Store, current.Team); err != nil {
					t.Fatal(err)
				}
				_, denied, _ := callPresalesWebErr(t, srv, uiprotocol.FuncGoalsStart, uiprotocol.GoalsStartArgs{
					CommandID: "turn-revoked", ExpectedBackendInstanceID: srv.svc.InstanceID(), Confirmed: true,
					GoalID: goal.ID, TopicID: first.TopicID, ExpectedGoalRevision: goal.Revision,
					SuiteID: start.SuiteID, SuiteRevision: start.SuiteRevision,
					Draft: uiprotocol.GoalStartDraft{Title: name, Objective: followup},
				})
				if denied.Error.Code != uiprotocol.CodeAccessDenied {
					t.Fatalf("明确重开也不得绕过首查前撤权: %+v", denied.Error)
				}
			}

			if base == "" && int(calls.Load()) != len(words) {
				t.Fatalf("独立原话只在明确开工后解释一次: %d / %d", calls.Load(), len(words))
			}
		})
	}
}

func presalesContinuationReplies(name string, words []string) []presalesTurn {
	initial := presalesTurn{Operation: "recommend", StoreTarget: "local", Fit: &presales.FitDemand{Styles: []string{"D17"},
		PrimaryColor: "红", ChestCM: 88, WaistCM: 72, Quantity: 1}, Limit: 1, BudgetFen: t62Int64(30000),
		Evidence: map[string]string{"styles": "D17", "limit": "D17", "primary_color": "红色", "chest_cm": "净胸围 88 厘米",
			"waist_cm": "腰围 72 厘米", "quantity": "一条", "budget_fen": "预算 300 元"}}
	follow := presalesTurn{Operation: "recommend", StoreTarget: "local", Continuation: "same",
		Evidence: map[string]string{"continuation": words[1]}}
	switch name {
	case "W02":
		initial.Fit.PrimaryColor = "白"
		initial.Fit.FallbackColors = []string{"红"}
		initial.Evidence["primary_color"], initial.Evidence["fallback_colors"] = "白的", "没货的话红色也可以"
		initial.Evidence["chest_cm"], initial.Evidence["waist_cm"] = "胸围 88", "腰围 72"
	case "W09":
		initial.Fit.ChestCM, initial.Fit.WaistCM = 90, 74
		initial.Evidence["chest_cm"], initial.Evidence["waist_cm"] = "净胸围 90", "腰围 74 厘米"
		follow.Fit = &presales.FitDemand{ChestCM: 91, WaistCM: 74}
		follow.Evidence["chest_cm"], follow.Evidence["waist_cm"] = "胸围刚才报错了，重新量是 91 厘米", "腰围还是 74"
	case "W15":
		initial.Fit.PrimaryColor = "白"
		initial.Evidence["primary_color"], initial.Evidence["chest_cm"] = "只买白色", "净胸围 88"
		follow.Fit = &presales.FitDemand{PrimaryColor: "红"}
		follow.Evidence["primary_color"] = "红色也行"
		last := presalesTurn{Operation: "recommend", StoreTarget: "local", Continuation: "same",
			Fit: &presales.FitDemand{PrimaryColor: "白"}, Evidence: map[string]string{"continuation": words[2],
				"primary_color": "还是只能白色", "fallback_colors": "红色不要了"}}
		return []presalesTurn{initial, follow, last}
	case "W16":
		initial.Evidence["budget_fen"] = "300 元以内"
		return []presalesTurn{initial,
			{Operation: "order", StoreTarget: "local", Evidence: map[string]string{"operation": words[1]}},
			{Operation: "send", StoreTarget: "local", Evidence: map[string]string{"operation": words[2]}}}
	}
	return []presalesTurn{initial, follow}
}

func TestPresalesLanguageCarryScopeAndMissingEvidence(t *testing.T) {
	carry := &presalesLanguageCarry{Scope: presalesScopeRef{Store: "P~A", Team: "T1"}, PriorSpecRevision: 1,
		Demand: presales.CustomerDemand{Operation: "recommend", Currency: "CNY", BudgetFen: t62Int64(30000), Limit: 1,
			Fit: &presales.FitDemand{Styles: []string{"D17"}, ChestCM: 90, WaistCM: 74, PrimaryColor: "白", FallbackColors: []string{"红"}, Quantity: 1}}}
	for _, tc := range []struct {
		text, continuation string
	}{
		{"要换 D18，先看看合身吗？", "same"},
		{"帮我同事再挑一条，她的尺寸我稍后给。", "same"},
		{"请重新开始，挑一款新的。", "same"},
		{"你说有货的是哪一个颜色？", "unclear"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			raw, err := json.Marshal(presalesTurn{Operation: "recommend", StoreTarget: "local",
				Continuation: tc.continuation, Evidence: map[string]string{"continuation": tc.text}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := readPresalesTurnWithCarry(presales.DemandInput{CustomerWords: tc.text}, string(raw), carry); err == nil {
				t.Fatal("主体、款号或续轮关系未获确认，不得沿用已核对条件")
			}
		})
	}
	const altQuestion = "那红色也行？"
	alt, err := json.Marshal(presalesTurn{Operation: "recommend", StoreTarget: "local", Continuation: "same",
		Fit:      &presales.FitDemand{PrimaryColor: "红"},
		Evidence: map[string]string{"continuation": "那红色也行", "primary_color": "红色也行"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readPresalesTurnWithCarry(presales.DemandInput{CustomerWords: altQuestion}, string(alt), carry); err == nil {
		t.Fatal("询问是否可以换色不能充当已授权换色")
	}

	const correction = "我的胸围刚才报错了，暂时别按旧数值。"
	raw, err := json.Marshal(presalesTurn{Operation: "recommend", StoreTarget: "local", Continuation: "same",
		Evidence: map[string]string{"continuation": "胸围刚才报错了"}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := readPresalesTurnWithCarry(presales.DemandInput{CustomerWords: correction}, string(raw), carry)
	if err != nil || got.Fit == nil || got.Fit.ChestCM != 0 || got.Fit.WaistCM != 74 {
		t.Fatalf("证实作废的旧体围不得继续使用，未修改字段仍可沿用: %+v / %v", got, err)
	}
}

func TestPresalesContinuationDeduplicatesOnlyGroundedPrimary(t *testing.T) {
	for _, tc := range []struct {
		name, words, quote string
		wantError          bool
	}{
		{"same_quote_current_primary", "还是原款。白色就行。", "白色就行", false},
		{"uncertain_primary", "还是原款。白色也行？", "白色也行", true},
		{"revoked_permission_conflicts_with_model_fallback", "还是原款。不用再换色了，白色就行。", "白色就行", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carry := &presalesLanguageCarry{Demand: presales.CustomerDemand{Operation: "recommend",
				Fit: &presales.FitDemand{Styles: []string{"D17"}, PrimaryColor: "白", FallbackColors: []string{"红"}}}}
			raw, err := json.Marshal(presalesTurn{Operation: "recommend", StoreTarget: "local", Continuation: "same",
				Fit:      &presales.FitDemand{PrimaryColor: "白", FallbackColors: []string{"白"}},
				Evidence: map[string]string{"continuation": "还是原款", "primary_color": tc.quote, "fallback_colors": tc.quote}})
			if err != nil {
				t.Fatal(err)
			}
			got, err := readPresalesTurnWithCarry(presales.DemandInput{CustomerWords: tc.words}, string(raw), carry)
			if tc.wantError {
				if err == nil {
					t.Fatal("含疑问或撤回的引文不得去重后沿用")
				}
				return
			}
			if err != nil || got.Fit == nil || got.Fit.PrimaryColor != "白" ||
				len(got.Fit.FallbackColors) != 1 || got.Fit.FallbackColors[0] != "红" {
				t.Fatalf("确证首选应去除重复项目并保留未撤回的旧许可: %+v, %v", got, err)
			}
		})
	}
}
