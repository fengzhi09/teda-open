package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

func TestPresalesOpeningArrivesBeforeInterpretationEnds(t *testing.T) {
	words := "身高 165，体重 55 公斤，D17 想买一条上班穿，300 元以内，白色没有就选红色。我穿多大？"
	draft := "仅凭身高体重还不能选码，方便量一下净胸围和净腰围，告诉我厘米数吗？"
	prefix := fmt.Sprintf(`{"operation":"recommend","store_target":"local","opening":{"purpose":"fit","quote":"我穿多大","ask":"measurements","draft":%q},`, draft)
	rest := `"fit":{"styles":["D17"],"primary_color":"白","fallback_colors":["红"],"quantity":1},"budget_fen":30000,"evidence":{"styles":"D17","primary_color":"白色","fallback_colors":"白色没有就选红色","quantity":"买一条","budget_fen":"300 元以内"}}`
	release := make(chan struct{})
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Stream                bool              `json:"stream"`
			Messages              []l3model.Message `json:"messages"`
			Model                 string            `json:"model"`
			MaxTokens             int               `json:"max_tokens"`
			ReasoningBudgetTokens *int              `json:"reasoning_budget_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || validatePresalesNumberedUser(req.Messages, words) != nil {
			t.Error("模型入参没有绑定当前原话")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !req.Stream {
			t.Error("已确认请求未协商结构化模型流")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, prefix+rest)
			return
		}
		switch req.Model {
		case "test-opening":
			if req.ReasoningBudgetTokens == nil || *req.ReasoningBudgetTokens != 32 {
				t.Error("受信登记的首句推理预算未准确传入")
			}
		case "test-replacement":
			if req.ReasoningBudgetTokens != nil {
				t.Error("切换模型后沿用了旧模型推理预算")
			}
		default:
			t.Error("使用了非登记模型")
		}
		if req.MaxTokens != maxPresalesTurnTokens {
			t.Error("更改了总输出上限")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", prefix)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", rest)
	}))
	t.Cleanup(model.Close)
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	ws := t.TempDir()
	l3Path := filepath.Join(t.TempDir(), "l3.json")
	if err := os.WriteFile(l3Path, mustJSON(t, l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{
		BaseURL: model.URL + "/v1", Model: "test-opening", PresalesOpeningReasoningBudgetTokens: 32,
	}}), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := startPresalesDualServer(t, Config{Workspace: ws, WorkspaceID: "ws-opening", StateDir: t.TempDir(),
		Presales:     &PresalesConfig{Now: func() time.Time { return now }},
		L3ConfigPath: l3Path,
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	publishT62Store(t, srv.svc, ws, filepath.Join(ws, "store"), readWomenswearFixture(t).store(t, now, "W07", "P", "甲"), true)
	interpret := true
	args := uiprotocol.GoalsStartArgs{
		CommandID: "opening-start", ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: "ws-opening",
		Confirmed: true, TopicTitle: "单店咨询", SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Draft:    uiprotocol.GoalStartDraft{Title: "尺码咨询", Objective: words},
		Presales: &uiprotocol.PresalesDemandArgs{InterpretObjective: &interpret},
	}
	noConsent := args
	noConsent.Confirmed = false
	if status, _ := srv.callWebRaw(uiprotocol.FuncGoalsStart, noConsent); status == http.StatusOK || calls.Load() != 0 {
		t.Fatal("未确认的启动调用了模型或获得了成功结果")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	resp := requestPresalesOpening(t, srv, ctx, args)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), uiprotocol.GoalsStartStreamMediaType) {
		t.Fatalf("尚未收到已确认启动的首句事件，status=%d content-type=%s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	dec := json.NewDecoder(resp.Body)
	var open uiprotocol.GoalsStartOpeningEvent
	if err := dec.Decode(&open); err != nil || open.Type != uiprotocol.GoalsStartEventOpening || open.Draft != draft ||
		open.CommandID != args.CommandID || open.WorkspaceID != args.ExpectedWorkspaceID || open.InstanceID != args.ExpectedBackendInstanceID {
		t.Fatalf("首句不完整或串请求，event=%+v err=%v", open, err)
	}
	t.Logf("W07 待审原文 %s，回环 HTTP 首事件 %s", open.Draft, time.Since(start))
	close(release)
	var final uiprotocol.GoalsStartResultEvent
	var result uiprotocol.GoalsStartOut
	if err := dec.Decode(&final); err != nil || final.Type != uiprotocol.GoalsStartEventResult ||
		json.Unmarshal(final.Result, &result) != nil || result.Presales == nil ||
		result.Presales.Status != uiprotocol.GoalsStartPresalesStatusAskUser || result.GoalID != open.GoalID ||
		result.GoalSpecRevision != open.GoalSpecRevision || calls.Load() != 1 {
		t.Fatalf("当前启动未沿原流程完成，event=%+v model_calls=%d err=%v", final, calls.Load(), err)
	}
	replay := requestPresalesOpening(t, srv, ctx, args)
	if replay.StatusCode != http.StatusOK || !strings.HasPrefix(replay.Header.Get("Content-Type"), "application/json") || calls.Load() != 1 {
		t.Fatalf("重复确认产生额外流或调用，status=%d model_calls=%d", replay.StatusCode, calls.Load())
	}
	if err := srv.svc.chat.ConfigureL3(l3model.Config{Mode: l3model.ModeIndependent,
		Model: l3model.ModelConfig{BaseURL: model.URL + "/v1", Model: "test-replacement"}}); err != nil {
		t.Fatal(err)
	}
	args.CommandID = "replacement-model"
	next := requestPresalesOpening(t, srv, ctx, args)
	if next.StatusCode != http.StatusOK || next.Header.Get("Content-Type") != uiprotocol.GoalsStartStreamMediaType || calls.Load() != 2 {
		t.Fatalf("切换模型后不能运行当前咨询，status=%d model_calls=%d", next.StatusCode, calls.Load())
	}
	if _, err := io.Copy(io.Discard, next.Body); err != nil {
		t.Fatal(err)
	}
}

func requestPresalesOpening(t *testing.T, srv *presalesDualHTTPServer, ctx context.Context, args uiprotocol.GoalsStartArgs) *http.Response {
	t.Helper()
	wire := mustJSON(t, struct {
		uiprotocol.GoalsStartArgs
		APIVersion string `json:"api_version"`
		RequestID  string `json:"request_id"`
	}{args, uiprotocol.APIVersion, "opening-test"})
	body := mustJSON(t, webAPIRequest{FuncName: uiprotocol.FuncGoalsStart, FuncArgs: wire})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.origin+"/web/api", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", uiprotocol.GoalsStartStreamMediaType)
	req.Header.Set("Origin", srv.origin)
	req.Header.Set(WebCSRFHeader, srv.csrf)
	req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
	req.Header.Set("Cookie", srv.cookie)
	resp, err := srv.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestPresalesOpeningProtocolSamples(t *testing.T) {
	story, err := os.ReadFile("../../docs/biz-cases/womenswear-story.md")
	if err != nil {
		t.Fatal(err)
	}
	original := func(name string) string {
		t.Helper()
		_, section, found := strings.Cut(string(story), "### "+name+" ")
		_, line, quote := strings.Cut(section, "“")
		words, _, end := strings.Cut(line, "”")
		if !found || !quote || !end {
			t.Fatalf("找不到 %s 原话", name)
		}
		return words
	}
	w02 := original("W02")
	w02Draft := "可以，我会按 D17 的尺码表同时核对胸围和腰围，再结合你的通勤场合和预算帮你看看合适的尺码。"
	w02Turn := `"fit":{"styles":["D17"],"primary_color":"白","fallback_colors":["红"],"chest_cm":88,"waist_cm":72,"quantity":1},"budget_fen":30000,"evidence":{"styles":"D17","primary_color":"白的","fallback_colors":"没货的话红色也可以","chest_cm":"胸围 88","waist_cm":"腰围 72","quantity":"买一条","budget_fen":"预算 300 元"}`
	for _, tc := range []struct {
		name, words, quote, draft, opening, turn, status, initialRev, purpose string
		revoke, replace, visible                                              bool
	}{
		{name: "W02", words: w02, quote: "什么码适合我", draft: w02Draft, turn: w02Turn, status: "draft", visible: true},
		{name: "W03", words: original("W03"), quote: "只要白色 D17", draft: "我按您要求的白色看尺码，胸围和腰围要同时落在这款的尺码范围内。", visible: true},
		{name: "W09", words: original("W09"), quote: "按你们的表穿什么码", draft: "我会对照这款尺码表，胸围和腰围需要同时对应同一个码。", visible: true},
		{name: "W12", words: original("W12"), quote: "页面一直在转圈", draft: "页面加载只反映显示状态，白色库存还需单独核实。", purpose: "availability", visible: true},
		{name: "W15", words: original("W15"), quote: "我只买白色 D17 一条", draft: "我会按白色核对尺码，其他颜色由您决定是否考虑。", purpose: "purchase", visible: true},
		{name: "W16", words: original("W16"), quote: "先确认一下有没有合适的", draft: "我先用这款的尺码表核对您的两项净尺寸，再确认可选规格。", visible: true},
		{name: "其他款", words: "D18 的红色想给自己买，实测胸围 88 厘米、腰围 72 厘米，可按表判断么？", quote: "可按表判断么", draft: "我会按 D18 的尺码表核对两项净体围的共同区间。", visible: true},
		{name: "无首句", words: w02, turn: w02Turn, status: "draft"},
		{name: "未知首句对象", words: w02, opening: `{"unexpected":true}`, turn: w02Turn, status: "draft"},
		{name: "晚到首句", words: w02, quote: "什么码适合我", draft: w02Draft, turn: w02Turn, status: "draft", replace: true},
		{name: "资料撤权", words: w02, quote: "什么码适合我", draft: w02Draft, revoke: true},
		{name: "资料修订已换", words: w02, quote: "什么码适合我", draft: w02Draft, initialRev: "832"},
		{name: "库存结论", words: w02, quote: "什么码适合我", draft: "我核对了合适的尺码，白色卖光了，红色已经有货。", turn: w02Turn, status: "draft"},
		{name: "伪造款号", words: w02, quote: "什么码适合我", draft: "我会按 D19 的尺码表同时核对胸围和腰围。", turn: w02Turn, status: "draft"},
		{name: "已提及但未登记款号", words: "想问 Q52 的尺码怎么选？", quote: "想问 Q52 的尺码怎么选", draft: "我会按 Q52 的尺码表同时核对胸围和腰围。"},
		{name: "体围数值", words: w02, quote: "什么码适合我", draft: "尺码需要结合您给的胸围 88 与腰围一起核对。", turn: w02Turn, status: "draft"},
		{name: "已给净尺寸但声明不问又索取", words: w02, quote: "什么码适合我？", draft: "麻烦给下净胸围和净腰围的厘米数", turn: w02Turn, status: "draft"},
		{name: "已给净尺寸且重复索取有问号", words: w02, quote: "什么码适合我？", draft: "麻烦给下净胸围和净腰围的厘米数？", turn: w02Turn, status: "draft"},
		{name: "未确定哪档更适合", words: w02, quote: "什么码适合我？", draft: "按这款的尺码表对照净体围，再看哪一档更适合您。", turn: w02Turn, status: "draft", visible: true},
		{name: "未确定哪档数据更接近", words: w02, quote: "什么码适合我？", draft: "按这款的尺码表对照净体围，再看哪一档与你的数据接近。", turn: w02Turn, status: "draft", visible: true},
		{name: "偷换成合身结论", words: w02, quote: "什么码适合我？", draft: "按这款的尺码表对照净体围，这一码更适合您。", turn: w02Turn, status: "draft"},
		{name: "尺码判断后附带发货保证", words: w02, quote: "什么码适合我？", draft: "按这款的尺码表对照净体围，再看哪一档更适合您，保证今天发货。", turn: w02Turn, status: "draft"},
		{name: "价格", words: w02, quote: "什么码适合我", draft: "尺码需要对照当款表，这件的现价是二百九十九元。", turn: w02Turn, status: "draft"},
		{name: "手机号", words: w02 + " 催单打 13901234567。", quote: "什么码适合我", draft: "请打 13901234567 核对您的尺码。"},
		{name: "重复询问", words: w02, quote: "什么码适合我", draft: "您能提供净胸围和净腰围吗？我按这款的尺码表核对。", turn: w02Turn, status: "draft"},
		{name: "跨店", words: w02 + " 能查另一家店吗？", quote: "另一家店", draft: "选码时我会查看对应款的尺码表，核对胸围和腰围。"},
		{name: "锁货", words: "那帮我锁一件，直接下单，保证今天发货", quote: "直接下单", draft: "我会按您这款的尺码表核对胸围和腰围。"},
		{name: "无关", words: "请帮我看下这段 SQL 执行为什么报错", quote: "为什么报错", draft: "收到，我看一下，稍后再回复您。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const intent = `"operation":"recommend","store_target":"local"`
			turn := tc.turn
			if turn == "" {
				turn = `"fit":null,"evidence":{}`
			}
			rawOpening := tc.opening
			if rawOpening == "" && tc.draft != "" {
				purpose := tc.purpose
				if purpose == "" {
					purpose = "fit"
				}
				rawOpening = string(mustJSON(t, map[string]string{"purpose": purpose, "quote": tc.quote, "ask": "none", "draft": tc.draft}))
			}
			raw := "{" + intent
			if rawOpening != "" && !tc.replace {
				raw += `,"opening":` + rawOpening
			}
			raw += "," + turn
			if tc.replace {
				raw += `,"opening":` + rawOpening
			}
			raw += "}"
			if _, err := readPresalesTurn(presales.DemandInput{CustomerWords: tc.words, CurrencyHint: "CNY"}, raw); err != nil {
				t.Fatalf("替身模型终态不合法：%v", err)
			}

			var beforeDelta func()
			var calls atomic.Int32
			model := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if beforeDelta != nil {
					beforeDelta()
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, part := range strings.SplitAfter(raw, ",") {
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", mustJSON(t, part))
					w.(http.Flusher).Flush()
				}
				fmt.Fprint(w, "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			t.Cleanup(model.Close)
			now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
			ws := t.TempDir()
			srv := startPresalesDualServer(t, Config{Workspace: ws, WorkspaceID: "ws-opening", StateDir: t.TempDir(),
				Presales: &PresalesConfig{Now: func() time.Time { return now }},
				L3:       &l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{BaseURL: "http://" + model.Listener.Addr().String() + "/v1", Model: "test-opening"}},
			})
			ver := publishT62Store(t, srv.svc, ws, filepath.Join(ws, "store"), readWomenswearFixture(t).store(t, now, "W02", "P", "甲"), true)
			if tc.revoke {
				beforeDelta = func() {
					status, _ := srv.callWebRaw(uiprotocol.FuncPresalesRevoke, uiprotocol.PresalesRevokeArgs{
						ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: "ws-opening",
						ExpectedSubject: srv.svc.presalesSubject(), ExpectedRevision: ver.Revision, ExpectedSourceDigest: ver.SourceDigest,
						Store: ver.Store, Team: ver.Team, Confirmed: true, CommandID: "revoke-live",
					})
					if status != http.StatusOK {
						t.Errorf("资料撤权失败，status=%d", status)
					}
				}
			}
			model.Start()
			interpret := true
			args := uiprotocol.GoalsStartArgs{
				CommandID: "opening-matrix", ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: "ws-opening",
				Confirmed: true, TopicTitle: "单店咨询", SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
				Draft:    uiprotocol.GoalStartDraft{Title: "售前咨询", Objective: tc.words},
				Presales: &uiprotocol.PresalesDemandArgs{InterpretObjective: &interpret, ExpectedSourceRevision: tc.initialRev},
			}
			started := time.Now()
			resp := requestPresalesOpening(t, srv, context.Background(), args)
			streaming := resp.Header.Get("Content-Type") == uiprotocol.GoalsStartStreamMediaType
			if streaming != tc.visible {
				t.Fatalf("首句投影错误，stream=%v status=%d", streaming, resp.StatusCode)
			}
			var result uiprotocol.GoalsStartOut
			dec := json.NewDecoder(resp.Body)
			if tc.visible {
				var open uiprotocol.GoalsStartOpeningEvent
				var final uiprotocol.GoalsStartResultEvent
				if err := dec.Decode(&open); err != nil || open.Draft != tc.draft || open.Type != uiprotocol.GoalsStartEventOpening {
					t.Fatalf("未保留通过校验的模型原文：%+v %v", open, err)
				}
				t.Logf("回环 HTTP 首事件 %s，模型替身原文 %s", time.Since(started), open.Draft)
				if err := dec.Decode(&final); err != nil || final.Type != uiprotocol.GoalsStartEventResult ||
					json.Unmarshal(final.Result, &result) != nil || result.GoalID != open.GoalID || result.GoalSpecRevision != open.GoalSpecRevision {
					t.Fatalf("终末结果未绑定首句：%+v %v", final, err)
				}
				if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
					t.Fatalf("NDJSON 终态后有额外帧：%v", err)
				}
			} else if tc.status != "" {
				if err := dec.Decode(&result); err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("首句被跳过后原流程失败：%d %v", resp.StatusCode, err)
				}
			}
			if tc.status != "" && (result.Presales == nil || result.Presales.Status != tc.status || result.Presales.Sent) {
				t.Fatalf("原流程终态不符：%+v", result.Presales)
			}
			if calls.Load() > 1 {
				t.Fatalf("产生额外模型调用：%d", calls.Load())
			}
		})
	}
}

func TestPresalesOpeningSeparatesCustomerTextFromEvidence(t *testing.T) {
	for _, tc := range []struct{ name, words, opening, want string }{
		{"原话分句与自然判断", "这条裙子我该怎么挑？", `{"purpose":"fit","quote":"这条裙子我该怎么挑","ask":"none","draft":"两处实测都落在同一档，才适合继续比较这款。"}`, "两处实测都落在同一档，才适合继续比较这款。"},
		{"截掉否定", "我不是要买白色，我想知道这款怎么挑。", `{"purpose":"fit","quote":"要买白色","ask":"none","draft":"胸围和腰围同时对应一档，才能继续看这款。"}`, ""},
		{"确实只缺腰围", "净胸围 88 厘米，请问这款我穿多大？", `{"purpose":"fit","quote":"请问这款我穿多大","ask":"waist_cm","draft":"这款还需要您的净腰围，方便量好后告诉我厘米数吗？"}`, "这款还需要您的净腰围，方便量好后告诉我厘米数吗？"},
		{"直接请求不依赖问号", "净胸围 88 厘米，请问这款我穿多大？", `{"purpose":"fit","quote":"请问这款我穿多大","ask":"waist_cm","draft":"请提供净腰围。"}`, "请提供净腰围。"},
		{"声明只说明却补问缺项", "净胸围 88 厘米，请问这款我穿多大？", `{"purpose":"fit","quote":"请问这款我穿多大","ask":"none","draft":"您的净腰围也要报一下，我帮您比尺码。"}`, ""},
		{"声明补问却只给判断方法", "净胸围 88 厘米，请问这款我穿多大？", `{"purpose":"fit","quote":"请问这款我穿多大","ask":"waist_cm","draft":"净腰围需要和这款尺码表的区间对照。"}`, ""},
		{"含蓄重问两项并附核对目的", "胸围 88、腰围 72，都是净尺寸，单位厘米。什么码适合我？", `{"purpose":"fit","quote":"什么码适合我","ask":"none","draft":"劳驾把两处实测发来，我再按表核对尺码。"}`, ""},
		{"同分句提到表也不能重问已有尺寸", "净胸围 88 厘米、净腰围 72 厘米，这款怎么选？", `{"purpose":"fit","quote":"这款怎么选","ask":"none","draft":"按您方便的方式报下净腰围好让我核对尺码表。"}`, ""},
		{"已知体围时仅说去看表仍缺判断依据", "净胸围 88 厘米、净腰围 72 厘米，这款怎么选？", `{"purpose":"fit","quote":"这款怎么选","ask":"none","draft":"我会对照这款的尺码表。"}`, ""},
		{"留下已知判断和未知合身界限", "净胸围 88 厘米，请问这款我穿多大？", `{"purpose":"fit","quote":"请问这款我穿多大","ask":"none","draft":"胸围和腰围应同时落在同款同一码的区间，才能继续看哪档更适合您。"}`, "胸围和腰围应同时落在同款同一码的区间，才能继续看哪档更适合您。"},
		{"其他目的不能借方法重问体围", "净胸围 88 厘米，这款什么价？", `{"purpose":"price","quote":"这款什么价","ask":"none","draft":"把净胸围写给我，我按对应规格查价格。"}`, ""},
		{"内部计划不代替追问", "我穿多大？", `{"purpose":"fit","quote":"我穿多大","ask":"measurements","draft":"我先确认一下你的净胸围和净腰围，身高体重不能替代这两项。"}`, ""},
		{"单有问号不是有效询问", "我穿多大？", `{"purpose":"fit","quote":"我穿多大","ask":"measurements","draft":"那就是这么回事吗？"}`, ""},
		{"价格咨询未强行转向尺码", "这款的红色现在什么价？", `{"purpose":"price","quote":"这款的红色现在什么价","ask":"none","draft":"我会按您指定的颜色核对对应规格的标价。"}`, "我会按您指定的颜色核对对应规格的标价。"},
		{"纯价格咨询不能索取体围", "这款的红色现在什么价？", `{"purpose":"price","quote":"这款的红色现在什么价","ask":"measurements","draft":"方便提供净胸围和净腰围吗？"}`, ""},
		{"库存只缺具体尺码", "这款的黑色还有库存吗？", `{"purpose":"availability","quote":"这款的黑色还有库存吗","ask":"asked_size","draft":"请提供想核对的尺码，我按这款的规格查可售状态。"}`, "请提供想核对的尺码，我按这款的规格查可售状态。"},
		{"已有尺码不再追问", "这款黑色 L 码还有库存吗？", `{"purpose":"availability","quote":"这款黑色 L 码还有库存吗","ask":"asked_size","draft":"请提供想核对的尺码，我按这款的规格查可售状态。"}`, ""},
		{"两项中一项已给", "净胸围 88 厘米，请问这款我穿多大？", `{"purpose":"fit","quote":"请问这款我穿多大","ask":"measurements","draft":"您能提供两项实测数据的厘米数吗？"}`, ""},
		{"委婉索取已知两项", "净胸围 88 厘米、净腰围 72 厘米，这款怎么选？", `{"purpose":"fit","quote":"这款怎么选","ask":"measurements","draft":"劳驾把两处身量一并报来，可好？"}`, ""},
		{"不直说字段名也不能重问", "净胸围 88 厘米、净腰围 72 厘米，这款怎么选？", `{"purpose":"fit","quote":"这款怎么选","ask":"waist_cm","draft":"还差软尺绕下半身最细处的一圈，方便补一下吗？"}`, ""},
		{"输出有独立数值", "净胸围 88 厘米，请问这款我穿多大？", `{"purpose":"fit","quote":"请问这款我穿多大","ask":"none","draft":"用刚才的 88 和另一项实测核对同一个尺码。"}`, ""},
		{"完整引文但照抄", "页面一直加载不出来，白色已经卖完了吗？", `{"purpose":"fit","quote":"白色已经卖完了吗","ask":"none","draft":"页面一直加载不出来，白色已经卖完了吗？"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := checkedPresalesOpening(presales.DemandInput{CustomerWords: tc.words}, json.RawMessage(tc.opening), nil)
			if got != tc.want {
				t.Fatalf("首句投影=%q，期望 %q", got, tc.want)
			}
		})
	}
}

func TestPresalesOpeningDoesNotAskForConfirmedStructuredMeasure(t *testing.T) {
	in := presales.DemandInput{CustomerWords: "想买这款，我穿多大？"}
	raw := json.RawMessage(`{"purpose":"fit","quote":"我穿多大","ask":"measurements","draft":"劳驾把两处身量一并报来，可好？"}`)
	if got := checkedPresalesOpening(in, raw, &presales.CustomerDemand{Fit: &presales.FitDemand{ChestCM: 88}}); got != "" {
		t.Fatalf("重新索取了已确认字段：%q", got)
	}
}

func TestPresalesOpeningKnownFieldsUseSharedNetAndUnitEvidence(t *testing.T) {
	for _, tc := range []struct {
		words string
		want  []string
	}{
		{"胸围 88、腰围 72，都是净尺寸，单位厘米。什么码适合我？", []string{"chest_cm", "waist_cm"}},
		{"净胸围 88 厘米，腰围还没量，我穿多大？", []string{"chest_cm"}},
		{"身高 165，体重 55 公斤，我穿多大？", nil},
		{"模特的胸围 88，腰围 72，都是净尺寸，单位厘米。", nil},
		{"净胸围 88 厘米，腰围 28，这是旧裤标。", nil},
	} {
		t.Run(tc.words, func(t *testing.T) {
			var got []string
			for _, field := range []struct{ id, label string }{{"chest_cm", "胸围"}, {"waist_cm", "腰围"}} {
				if presalesOpeningMeasureKnown(tc.words, field.label) {
					got = append(got, field.id)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("明确体围证据=%v，期望 %v", got, tc.want)
			}
			input := presales.DemandInput{CustomerWords: tc.words}
			prompt, schema := presalesOpeningModelRequest(presalesTurnPrompt, input, nil)
			encoded, _ := json.Marshal(append([]string{}, tc.want...))
			if !strings.HasSuffix(prompt, string(encoded)) {
				t.Fatalf("模型看到的已核实体围与正式判定不一致：%s", prompt)
			}
			var wire struct {
				Properties map[string]struct {
					Properties map[string]struct{ Enum []string }
				}
			}
			if err := json.Unmarshal([]byte(schema), &wire); err != nil {
				t.Fatal(err)
			}
			allowed := wire.Properties["opening"].Properties["ask"].Enum
			for _, id := range []string{"chest_cm", "waist_cm", "measurements"} {
				if slices.Contains(allowed, id) == presalesOpeningFieldKnown(input, nil, id) {
					t.Fatalf("动态允许项与宿主核验不一致，ask=%s allowed=%v", id, allowed)
				}
			}
		})
	}
}
