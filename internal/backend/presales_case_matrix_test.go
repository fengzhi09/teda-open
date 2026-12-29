package backend

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/l3model"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

type womenswearFixture struct {
	Fit map[string]map[string]presales.FitBand
	SKU map[string]struct {
		Platform, Store, Style, Color, Size, Guide string
		Price                                      *int64 `json:"price_fen"`
		OnSale                                     bool   `json:"on_sale"`
		Stock                                      *int
	}
	Cases map[string]struct {
		Initial            map[string]map[string]json.RawMessage
		IndependentControl map[string]map[string]json.RawMessage `json:"independent_control"`
		MissingGuides      []string                              `json:"missing_guides"`
	}
}

func readWomenswearFixture(t *testing.T) womenswearFixture {
	t.Helper()
	raw, err := os.ReadFile("../../docs/biz-cases/womenswear-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture womenswearFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func (f womenswearFixture) store(t *testing.T, now time.Time, name, platform, shop string) t62StoreSpec {
	t.Helper()
	spec := t62CatalogS1Spring(now, 1)
	spec.Platform, spec.Store = platform, platform+"~"+map[string]string{"甲": "A", "乙": "B"}[shop]
	spec.Products, spec.Guides = nil, nil
	baseline, control := strings.CutSuffix(name, "-control")
	test := f.Cases[baseline]
	overrides := test.Initial
	if control {
		overrides = test.IndependentControl
	}
	for _, style := range []string{"D17", "D18"} {
		id := "FIT" + strings.TrimPrefix(style, "D") + "-v1"
		if !slices.Contains(test.MissingGuides, id) {
			spec.Guides = append(spec.Guides, t62GuideSpec{Style: style, ID: id, Brand: spec.Brands[0], Revision: "1",
				Text: "按该款尺码表核对净体围。", FitBands: f.Fit[id]})
		}
	}
	for sku, row := range f.SKU {
		if row.Platform != platform || row.Store != shop {
			continue
		}
		if data, ok := overrides[sku]["stock"]; ok {
			var stock *int
			if err := json.Unmarshal(data, &stock); err != nil {
				t.Fatal(err)
			}
			row.Stock = stock
		}
		if data, ok := overrides[sku]["price_fen"]; ok {
			var price *int64
			if err := json.Unmarshal(data, &price); err != nil {
				t.Fatal(err)
			}
			row.Price = price
		}
		if slices.Contains(test.MissingGuides, row.Guide) {
			row.Guide = "FIT18-v1"
		}
		spec.Products = append(spec.Products, t62ProductSpec{SKU: sku, Receipt: "查证-" + sku, Name: "云影连衣裙 " + row.Style,
			Brand: spec.Brands[0], Guide: row.Guide, Style: row.Style, Color: row.Color, Size: row.Size, Tags: []string{"通勤", "活动"},
			PriceFen: row.Price, Stock: row.Stock, OnSale: row.OnSale})
	}
	slices.SortFunc(spec.Products, func(a, b t62ProductSpec) int { return strings.Compare(a.SKU, b.SKU) })
	return spec
}

type womenswearCase struct {
	name    string
	status  string
	pieces  []string
	queries int
}

func answerWomenswear(t *testing.T, srv *presalesDualHTTPServer, goalID string, rev uint64, current *uiprotocol.GoalsStartPresalesOut, text string) uiprotocol.BoardOut {
	t.Helper()
	q := current.PendingQuestion
	if q == nil {
		t.Fatal("缺少需答复的条件")
	}
	out, err := srv.cli.PresalesAnswerAndContinue(t.Context(), uiprotocol.BoardApplyArgs{GoalID: goalID, ExpectedRevision: rev, QuestionID: q.ID, QuestionRevision: q.QuestionRevision, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func answerWomenswearWeb(t *testing.T, srv *presalesDualHTTPServer, goalID string, rev uint64, current *uiprotocol.GoalsStartPresalesOut, text, cmdID string) uiprotocol.BoardOut {
	t.Helper()
	q := current.PendingQuestion
	if q == nil {
		t.Fatal("缺少需答复的条件")
	}
	out, _ := callPresalesWebOK[uiprotocol.BoardOut](t, srv, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: srv.svc.InstanceID(), CommandID: cmdID, Action: uiprotocol.BoardActionAnswerQuestion,
		GoalID: goalID, ExpectedRevision: rev, QuestionID: q.ID, QuestionRevision: q.QuestionRevision,
		Text: text, ContinuePresales: true,
	})
	return out
}

func presalesReplyTestArgs(t *testing.T, srv *presalesDualHTTPServer, wsID, goalID, commandID string) uiprotocol.PresalesReplyReadArgs {
	t.Helper()
	g, err := goalbook.ReadWorkspaceGoal(srv.svc.boardStateBaseDir(), wsID, goalID, srv.svc.cfg.BoardOptions...)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := latestPresalesDelivery(g)
	if !ok {
		t.Fatalf("缺少当前交付: %+v", g)
	}
	return uiprotocol.PresalesReplyReadArgs{
		ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: wsID,
		GoalID: g.ID, GoalRevision: g.Revision, GoalSpecRevision: g.SpecRevision,
		DeliveryID: d.ID, DeliveryVersion: d.Version,
		SourceRevision: d.SourceRevision, SourceDigest: d.SourceDigest, CommandID: commandID,
	}
}

func checkPresalesReplyOrigin(t *testing.T, srv *presalesDualHTTPServer, wsID, goalID string, answer uiprotocol.BoardOut, reopen bool) {
	t.Helper()
	g := findBoardGoal(t, answer.Goals, goalID)
	d, rec := answer.Presales.Delivery, answer.Receipt
	if d == nil || rec == nil || rec.CommandID == "" || rec.Operation != uiprotocol.BoardActionAnswerQuestion ||
		rec.TargetID != g.ID || rec.ResultID != d.ID || rec.Revision != g.Revision {
		t.Fatalf("补答响应没有同次交付引用: receipt=%+v delivery=%+v", rec, d)
	}
	args := uiprotocol.PresalesReplyReadArgs{
		ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: wsID,
		GoalID: g.ID, GoalRevision: g.Revision, GoalSpecRevision: g.SpecRevision,
		DeliveryID: d.ID, DeliveryVersion: d.Version, SourceRevision: d.SourceRevision, SourceDigest: d.SourceDigest,
	}
	if !reopen {
		args.CommandID = rec.CommandID
	}
	out, raw := callPresalesWebOK[uiprotocol.PresalesReplyReadOut](t, srv, uiprotocol.FuncPresalesReplyRead, args)
	if out.CommandID != rec.CommandID || out.GoalID != g.ID || out.GoalRevision != g.Revision || out.GoalSpecRevision != g.SpecRevision ||
		out.DeliveryID != d.ID || out.DeliveryVersion != d.Version || out.SourceRevision != d.SourceRevision ||
		out.SourceDigest != d.SourceDigest || out.Draft != d.Draft || out.WorkspaceID != wsID ||
		out.InstanceID != srv.svc.InstanceID() || out.APIVersion != uiprotocol.APIVersion || out.RequestID == "" || out.ExpiresAt.IsZero() {
		t.Fatalf("原件取件结果不符: %s", raw)
	}
	// callPresalesWebOK 的网页传输层生成这两项，并由响应回显。
	args.APIVersion, args.RequestID = out.APIVersion, out.RequestID
	t.Logf("客服原件请求字段 %s，HTTP 200 回包 %s", mustJSON(t, args), raw)
}

func rejectPresalesReplyOrigin(t *testing.T, srv *presalesDualHTTPServer, wsID, goalID, commandID string) {
	t.Helper()
	args := presalesReplyTestArgs(t, srv, wsID, goalID, commandID)
	g, err := goalbook.ReadWorkspaceGoal(srv.svc.boardStateBaseDir(), wsID, goalID, srv.svc.cfg.BoardOptions...)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := latestPresalesDelivery(g)
	status, errResp, raw := callPresalesWebErr(t, srv, uiprotocol.FuncPresalesReplyRead, args)
	if status < http.StatusBadRequest || errResp.Error.Code == "" || strings.Contains(string(raw), `"draft"`) || (ok && strings.Contains(string(raw), d.Draft)) {
		t.Fatalf("拒绝响应不得包含草稿正文: status=%d body=%s", status, raw)
	}
}

func checkWomenswearOutcome(t *testing.T, out *uiprotocol.GoalsStartPresalesOut, tc womenswearCase) {
	t.Helper()
	status := map[string]string{"draft": uiprotocol.GoalsStartPresalesStatusDraft, "no_match": uiprotocol.GoalsStartPresalesStatusNoMatch,
		"ask_user": uiprotocol.GoalsStartPresalesStatusAskUser, "needs_materials": uiprotocol.GoalsStartPresalesStatusNeedsMaterials}[tc.status]
	if out == nil || out.Status != status || out.Sent || out.Materials.Synthetic || out.Materials.Store != "P~A" || len(out.FitQueries) != tc.queries {
		if out == nil {
			t.Fatalf("%s 无结果", tc.name)
		}
		var missing []string
		if out.Demand != nil {
			missing = out.Demand.Missing
		}
		t.Fatalf("%s 状态、来源或查证次数不符: status=%s, store=%s, queries=%d, missing=%v, summary=%s", tc.name, out.Status, out.Materials.Store, len(out.FitQueries), missing, out.Summary)
	}
	text := out.Summary
	if tc.status == "draft" {
		if out.Delivery == nil || !out.ReviewRequired {
			t.Fatalf("正式草稿须待客服审核: %+v", out)
		}
		text = out.Delivery.Draft
	} else if out.Delivery != nil {
		t.Fatalf("缺少可售依据时无草稿: %+v", out)
	}
	if out.PendingQuestion != nil {
		text += " " + out.PendingQuestion.Prompt
	}
	for _, piece := range tc.pieces {
		if !strings.Contains(text, piece) {
			t.Errorf("%s 缺少 %q: %s", tc.name, piece, text)
		}
	}
	if strings.Contains(text, "P~B") || strings.Contains(text, "Q~A") || strings.Contains(text, "保证发货") {
		t.Errorf("%s 出现未授权信息: %s", tc.name, text)
	}
}

func validatePresalesNumberedUser(messages []l3model.Message, words string) error {
	if len(messages) != 2 || messages[0].Role != "system" || messages[1].Role != "user" {
		return fmt.Errorf("消息角色或数量不符")
	}
	if strings.Contains(messages[0].Content, words) {
		return fmt.Errorf("system 不得包含原话")
	}
	var items [][2]json.RawMessage
	if err := json.Unmarshal([]byte(messages[1].Content), &items); err != nil || len(items) == 0 {
		return fmt.Errorf("用户资料不是编号元组")
	}
	var rebuilt strings.Builder
	for i, item := range items {
		var seq int
		var text string
		if json.Unmarshal(item[0], &seq) != nil || json.Unmarshal(item[1], &text) != nil || seq != i+1 {
			return fmt.Errorf("编号元组顺序不符")
		}
		rebuilt.WriteString(text)
	}
	if rebuilt.String() != words {
		return fmt.Errorf("编号元组还原原话不一致")
	}
	return nil
}

// This lane controls the model output while passing the real story text through the formal local interpreter.
func TestPresalesWomenswearControlledModelMatrix(t *testing.T) {
	runPresalesWomenswearModelMatrix(t, "", "", false)
}

func TestPresalesWomenswearRealLocalMatrix(t *testing.T) {
	base, model := requirePresalesRealTestEndpoint(t)
	runPresalesWomenswearModelMatrix(t, base, model, false)
}

func requirePresalesRealTestEndpoint(t *testing.T) (string, string) {
	t.Helper()
	base := os.Getenv("TEDA_TEST_PRESALES_LANGUAGE_BASE_URL")
	model := os.Getenv("TEDA_TEST_PRESALES_LANGUAGE_MODEL")
	if base == "" && model == "" {
		t.Skip("未显式选择本机合成故事模型")
	}
	endpoint, err := url.Parse(base)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") ||
		!net.ParseIP(endpoint.Hostname()).IsLoopback() || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.Fragment != "" || strings.TrimSpace(model) == "" {
		t.Fatal("只有显式设定的本机回环模型可以运行真实原话矩阵")
	}
	return base, model
}

func TestPresalesWomenswearW14WithBudgetOmittedByModel(t *testing.T) {
	runPresalesWomenswearModelMatrix(t, "", "", true)
}

func runPresalesWomenswearModelMatrix(t *testing.T, base, model string, omitW14Budget bool) {
	fixture := readWomenswearFixture(t)
	stories, err := os.ReadFile("../../docs/biz-cases/womenswear-story.md")
	if err != nil {
		t.Fatal(err)
	}
	type laneCase struct {
		womenswearCase
		primary, fallback, chest, waist, quantity, budget, asked string
		priceUnitNeedsQuantity                                   bool
	}
	cases := []laneCase{
		{womenswearCase{"W01", "draft", []string{"白色 M 码", "299"}, 2}, "白色", "", "净胸围 88 厘米", "净腰围 72 厘米", "买一条", "最多 300 元", "", false},
		{womenswearCase{"W02", "draft", []string{"白色 M 码目前缺货", "红色 M 码"}, 2}, "白的", "没货的话红色也可以", "胸围 88", "腰围 72", "买一条", "预算 300 元", "", false},
		{womenswearCase{"W03", "no_match", []string{"白色 M 码目前缺货"}, 1}, "只要白色", "", "净胸围 88 厘米", "腰围 72 厘米", "一条", "不超 300 元", "", true},
		{womenswearCase{"W04", "no_match", []string{"白色 M 码目前缺货", "白色 L 码有货"}, 1}, "白色", "", "净胸围 88 厘米", "腰围 72 厘米", "一条", "预算 300 元", "L", false},
		{womenswearCase{"W05", "no_match", []string{"白色 M 码目前缺货", "红色 M 码目前缺货"}, 1}, "白色", "白色没有的话，红色也行", "净胸围 88", "腰围 72 厘米", "一条", "预算 300 元", "", false},
		{womenswearCase{"W06", "no_match", []string{"白色 M 码目前缺货", "红色 M 码目前缺货"}, 1}, "先选白色", "实在没有就要红色", "胸围 88 厘米", "腰围 72 厘米", "一条", "300 元以内", "", true},
		{womenswearCase{"W07", "ask_user", []string{"净胸围", "净腰围"}, 0}, "白色", "白色没有就选红色", "", "", "买一条", "300 元以内", "", false},
		{womenswearCase{"W08", "ask_user", []string{"净腰围"}, 0}, "红色", "", "净胸围 88 厘米", "", "买一条", "预算 300 元", "", false},
		{womenswearCase{"W09", "draft", []string{"红色 M 码"}, 2}, "红色", "", "净胸围 90", "腰围 74 厘米", "一条", "预算 300 元", "", false},
		{womenswearCase{"W10", "ask_user", []string{"每款件数"}, 0}, "红色", "", "净胸围 88", "腰围 72 厘米", "", "每条不超过 300 元", "M", false},
		{womenswearCase{"W11", "needs_materials", []string{"对应尺码表待核实"}, 1}, "红色", "", "净胸围 88 厘米", "腰围 72 厘米", "一条", "不超过 300 元", "", true},
		{womenswearCase{"W12", "needs_materials", []string{"库存待核实"}, 1}, "想买白色", "没货可以红色", "净胸围 88 厘米", "腰围 72 厘米", "一条", "300 元以内", "", true},
		// The initial W13 turn is exercised here; the formal publication race is tested in TestPresalesFormalStockRefresh.
		{womenswearCase{"W13", "draft", []string{"白色 M 码", "299"}, 2}, "白色", "没货就红色", "净胸围 88", "腰围 72 厘米", "一条", "预算 300 元", "", false},
		{womenswearCase{"W14", "no_match", []string{"超出每件预算"}, 1}, "白色", "没货可换红色", "净胸围 88 厘米", "腰围 72 厘米", "一条", "报销上限 300 元", "", false},
		{womenswearCase{"W14-control", "draft", []string{"红色 M 码", "300"}, 2}, "白色", "没货可换红色", "净胸围 88 厘米", "腰围 72 厘米", "一条", "报销上限 300 元", "", false},
		{womenswearCase{"W15", "no_match", []string{"白色 M 码目前缺货"}, 1}, "白色", "", "净胸围 88", "腰围 72 厘米", "一条", "预算 300 元", "", false},
		{womenswearCase{"W16", "draft", []string{"红色 M 码"}, 2}, "红色", "", "净胸围 88 厘米", "腰围 72 厘米", "一条", "300 元以内", "", false},
	}
	for _, tc := range cases {
		if omitW14Budget && tc.name != "W14" && tc.name != "W14-control" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			name, _ := strings.CutSuffix(tc.name, "-control")
			_, story, ok := strings.Cut(string(stories), "### "+name+" ")
			if !ok {
				t.Fatal("缺少故事")
			}
			_, lines, ok := strings.Cut(story, "“")
			words, _, finish := strings.Cut(lines, "”")
			if !ok || !finish {
				t.Fatal("缺少顾客原话")
			}
			fit := &presales.FitDemand{Styles: []string{"D17"}, PrimaryColor: string([]rune(tc.primary)[0]), AskedSize: tc.asked}
			switch tc.name {
			case "W03", "W06", "W12":
				fit.PrimaryColor = "白"
			}
			if tc.fallback != "" {
				fit.FallbackColors = []string{"红"}
			}
			if tc.chest != "" {
				fit.ChestCM = 88
			}
			if tc.waist != "" {
				fit.WaistCM = 72
			}
			if tc.quantity != "" {
				fit.Quantity = 1
			}
			if tc.name == "W09" {
				fit.ChestCM, fit.WaistCM = 90, 74
			}
			limitQuote := "D17"
			if tc.name == "W10" {
				fit.Styles = []string{"D17", "D18"}
				limitQuote = "D17 和 D18"
			}
			response := presalesTurn{Operation: "recommend", StoreTarget: "local", Fit: fit, BudgetFen: t62Int64(30000),
				Limit: len(fit.Styles), Evidence: map[string]string{"styles": limitQuote, "limit": limitQuote, "primary_color": tc.primary,
					"fallback_colors": tc.fallback, "chest_cm": tc.chest, "waist_cm": tc.waist, "quantity": tc.quantity, "budget_fen": tc.budget, "asked_size": tc.asked}}
			if omitW14Budget {
				response.BudgetFen = nil
				delete(response.Evidence, "budget_fen")
			}
			if tc.name == "W01" {
				response.Occasion = "通勤"
				response.Evidence["occasion"] = "上班穿"
			}
			if tc.name == "W03" {
				response.Occasion = "活动"
				response.Evidence["occasion"] = "参加活动"
			}
			switch name {
			case "W05":
				response.Evidence["fallback_colors"] = "红色也行"
			case "W08":
				fit.WaistCM = 28
				fit.FallbackColors = []string{"红"}
				response.Evidence["waist_cm"] = "腰围 28"
				response.Evidence["primary_color"], response.Evidence["fallback_colors"] = "红色可以", "红色可以"
			case "W10":
				response.Evidence["limit"] = "两条我分别穿什么码"
			case "W11":
				fit.AskedSize = "M"
				response.Evidence["asked_size"] = "别家我一般穿 M"
			case "W12":
				response.Evidence["primary_color"] = "白色"
			}

			raw, err := json.Marshal(response)
			if err != nil {
				t.Fatal(err)
			}
			modelBase, modelName := base, model
			if modelBase == "" {
				if _, err := readPresalesTurn(presales.DemandInput{CustomerWords: words, CurrencyHint: "CNY"}, string(raw)); err != nil {
					t.Fatalf("受控模型引文须逐项通过原话约束: %v", err)
				}
				transport := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var request struct{ Messages []l3model.Message }
					if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&request) != nil ||
						validatePresalesNumberedUser(request.Messages, words) != nil {
						t.Error("模型只应收到本轮原话")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
						"message": l3model.Message{Role: "assistant", Content: string(raw)}, "finish_reason": "stop"}}})
				}))
				t.Cleanup(transport.Close)
				modelBase, modelName = transport.URL+"/v1", "synthetic-story"
			}
			now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
			ws := t.TempDir()
			srv := startPresalesDualServer(t, Config{Workspace: ws, WorkspaceID: "ws-womenswear-model", StateDir: t.TempDir(),
				Presales: &PresalesConfig{Now: func() time.Time { return now }},
				L3:       &l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{BaseURL: modelBase, Model: modelName}}})
			if base != "" {
				srv.http.Timeout = 60 * time.Second
			}

			if name == "W05" {
				publishT62Store(t, srv.svc, ws, filepath.Join(ws, "other"), fixture.store(t, now, tc.name, "P", "乙"), false)
			}
			if name == "W06" {
				publishT62Store(t, srv.svc, ws, filepath.Join(ws, "other"), fixture.store(t, now, tc.name, "Q", "甲"), false)
			}
			publishT62Store(t, srv.svc, ws, filepath.Join(ws, "main"), fixture.store(t, now, tc.name, "P", "甲"), true)
			interpret := true
			start := uiprotocol.GoalsStartArgs{
				CommandID: "model-case", ExpectedBackendInstanceID: srv.svc.InstanceID(), Confirmed: true, TopicTitle: "女装原话 " + tc.name,
				SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
				Draft:    uiprotocol.GoalStartDraft{Title: tc.name, Objective: words},
				Presales: &uiprotocol.PresalesDemandArgs{InterpretObjective: &interpret},
			}
			status, body := srv.callWebRaw(uiprotocol.FuncGoalsStart, start)
			if status != http.StatusOK {
				var envelope struct {
					Error uiprotocol.Problem `json:"error"`
				}
				_ = json.Unmarshal(body, &envelope)
				if strings.Contains(envelope.Error.Message, "原话无法通过来源复核") {
					t.Fatalf("原话证据偏差: %s", envelope.Error.Message)
				}
				t.Fatalf("后台编排或本机模型不可用: HTTP %d，%s", status, envelope.Error.Code)
			}
			var out uiprotocol.GoalsStartOut
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatalf("后台编排返回无效结构: %v", err)
			}
			if tc.priceUnitNeedsQuantity {
				checkWomenswearOutcome(t, out.Presales, womenswearCase{tc.name + "/确认购买件数", "ask_user", []string{"购买几件"}, 0})
				t.Log("明确单价不等于明确采购数；经客服单独确认数量后查货")
				confirmed := answerWomenswear(t, srv, out.GoalID, out.GoalRevision, out.Presales, "1")
				checkWomenswearOutcome(t, confirmed.Presales, tc.womenswearCase)
				return
			}
			checkWomenswearOutcome(t, out.Presales, tc.womenswearCase)

			if name == "W07" || name == "W08" {
				current, revision := out.Presales, out.GoalRevision
				answer := "72"
				confirmed := uiprotocol.BoardOut{}
				if name == "W07" {
					answer = "88,72"
					confirmed = answerWomenswearWeb(t, srv, out.GoalID, revision, current, answer, "w07-main-a1")
				} else {
					confirmed = answerWomenswear(t, srv, out.GoalID, revision, current, answer)
				}
				if goal := findBoardGoal(t, confirmed.Goals, out.GoalID); goal.ID != out.GoalID {
					t.Fatalf("%s 补答后目标串单: %s", tc.name, goal.ID)
				}
				checkWomenswearOutcome(t, confirmed.Presales, womenswearCase{tc.name + "/补双围", "draft", []string{"红色 M 码"}, 2})
				if name == "W07" {
					checkPresalesReplyOrigin(t, srv, "ws-womenswear-model", out.GoalID, confirmed, false)
					srv.pairWeb()
					checkPresalesReplyOrigin(t, srv, "ws-womenswear-model", out.GoalID, confirmed, true)
					rejectPresalesReplyOrigin(t, srv, "ws-womenswear-model", out.GoalID, "model-case")
					rejectPresalesReplyOrigin(t, srv, "ws-womenswear-model", out.GoalID, "w07-main-a1:continue")
				}
			}
			if name == "W07" {
				partialStart := start
				partialStart.CommandID = "model-case-partial"
				status, body := srv.callWebRaw(uiprotocol.FuncGoalsStart, partialStart)
				if status != http.StatusOK {
					t.Fatalf("W07 部分补答启动失败: HTTP %d", status)
				}
				var partial uiprotocol.GoalsStartOut
				if err := json.Unmarshal(body, &partial); err != nil {
					t.Fatal(err)
				}
				checkWomenswearOutcome(t, partial.Presales, womenswearCase{"W07/问双围", "ask_user", []string{"净胸围", "净腰围"}, 0})
				chest := answerWomenswearWeb(t, srv, partial.GoalID, partial.GoalRevision, partial.Presales, "净胸围 88", "w07-partial-a1")
				checkWomenswearOutcome(t, chest.Presales, womenswearCase{"W07/补胸围", "ask_user", []string{"净腰围"}, 0})
				chestGoal := findBoardGoal(t, chest.Goals, partial.GoalID)
				if chestGoal.ID != partial.GoalID || chest.Presales.PendingQuestion == nil ||
					strings.Contains(chest.Presales.PendingQuestion.Prompt, "净胸围") {
					t.Fatalf("W07 部分补答应仅追问原咨询的净腰围: %+v", chest.Presales.PendingQuestion)
				}
				unfinished := presalesReplyTestArgs(t, srv, "ws-womenswear-model", out.GoalID, "w07-partial-a1")
				unfinished.GoalID, unfinished.GoalRevision, unfinished.GoalSpecRevision = chestGoal.ID, chestGoal.Revision, chestGoal.SpecRevision
				_, _, unfinishedRaw := callPresalesWebErr(t, srv, uiprotocol.FuncPresalesReplyRead, unfinished)
				if strings.Contains(string(unfinishedRaw), `"draft"`) {
					t.Fatalf("未补齐的答复不得读取原件: %s", unfinishedRaw)
				}
				done := answerWomenswearWeb(t, srv, partial.GoalID, chestGoal.Revision, chest.Presales, "72", "w07-partial-a2")
				checkWomenswearOutcome(t, done.Presales, womenswearCase{"W07/补腰围", "draft", []string{"红色 M 码"}, 2})
				checkPresalesReplyOrigin(t, srv, "ws-womenswear-model", partial.GoalID, done, false)
				checkPresalesReplyOrigin(t, srv, "ws-womenswear-model", partial.GoalID, done, true)
				rejectPresalesReplyOrigin(t, srv, "ws-womenswear-model", partial.GoalID, "model-case-partial")
				rejectPresalesReplyOrigin(t, srv, "ws-womenswear-model", partial.GoalID, "w07-partial-a1")
				rejectPresalesReplyOrigin(t, srv, "ws-womenswear-model", partial.GoalID, "w07-partial-a2:continue:finish")
				pg, receipts, err := goalbook.ReadWorkspaceGoalReceipts(srv.svc.boardStateBaseDir(), "ws-womenswear-model", partial.GoalID)
				if err != nil {
					t.Fatal(err)
				}
				pd, ok := latestPresalesDelivery(pg)
				if !ok {
					t.Fatal("缺少待撤回交付")
				}
				duplicate := receipts["w07-partial-a2:continue"]
				duplicate.CommandID = "w07-conflicting-start"
				receipts[duplicate.CommandID] = duplicate
				if _, prob := srv.svc.presalesReplyOrigin("ws-womenswear-model", pg, *pd, receipts, uiprotocol.PresalesReplyReadArgs{}); prob == nil {
					t.Fatal("无命令恢复不得在同一运行的冲突回执中猜测原件")
				}
				bst, prob := srv.svc.openBoardStore()
				if prob != nil {
					t.Fatal(prob)
				}
				if _, _, err := bst.WithdrawDelivery(goalbook.WithdrawDeliveryInput{
					CommandMeta: goalbook.CommandMeta{CommandID: "w07-partial-withdraw", ExpectedRevision: pg.Revision},
					GoalID:      partial.GoalID, DeliveryID: pd.ID, Reason: "受控撤回",
				}); err != nil {
					t.Fatalf("撤回答复交付失败: %v", err)
				}
				rejectPresalesReplyOrigin(t, srv, "ws-womenswear-model", partial.GoalID, "w07-partial-a2")
				spec := fixture.store(t, now, tc.name, "P", "甲")
				cat := openBSPTestCatalog(t, srv.svc)
				if _, err := cat.Service().RevokeAccess(t.Context(), resource.Caller{Role: resource.RoleAdmin}, resource.GrantRequest{
					WorkspaceID: "ws-womenswear-model", Source: presales.StoreSource,
					PackageID: presales.StorePackageID(spec.Store), StoreID: spec.Store, TeamID: spec.Team,
				}); err != nil {
					t.Fatalf("撤权失败: %v", err)
				}
				rejectPresalesReplyOrigin(t, srv, "ws-womenswear-model", out.GoalID, "w07-main-a1")
			}

			if name == "W10" {
				confirmed := answerWomenswear(t, srv, out.GoalID, out.GoalRevision, out.Presales, "1")
				checkWomenswearOutcome(t, confirmed.Presales, womenswearCase{"W10/确认每款一件", "draft", []string{"D17 红色 M 码", "D18 红色 L 码", "299", "289"}, 2})
			}
		})
	}
}
