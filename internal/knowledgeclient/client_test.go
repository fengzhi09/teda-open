package knowledgeclient_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/knowledge"
	"teda/internal/knowledgeclient"
)

const (
	token       = "unit-token-0123456789"
	taskID      = "task_stock_card"
	note        = "库存小于 5 时显示库存提示；凭据示例 sk-live-999 用于证明客户端不改写原文。"
	sourceText  = note + "\n库存大于 5 时同样保持原展示。"
	problemJSON = "application/problem+json"
)

type envelope struct {
	FuncName string          `json:"func_name"`
	FuncArgs json.RawMessage `json:"func_args"`
	FuncAuth string          `json:"func_auth"`
}

type reply struct {
	status int
	ctype  string
	body   []byte
}

// strictJSON 按合同的严格程度解析：未知字段与尾部多余内容都算失败。
func strictJSON(raw []byte, target any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("尾部有多余内容")
	}
	return nil
}

// start 启动真实 HTTP 服务：记录每个请求的封套，由 respond 决定响应，并返回请求计数。
func start(t *testing.T, respond func(*http.Request, envelope) reply) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var env envelope
		if err := strictJSON(raw, &env); err != nil {
			t.Errorf("请求封套不符合合同：%v", err)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/func_routes" || r.URL.RawQuery != "" {
			t.Errorf("请求行不符合合同：%s %s", r.Method, r.URL)
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Content-Type 应为 application/json，实际 %q", ct)
		}
		if env.FuncAuth != token {
			t.Errorf("func_auth 与配置的凭据不一致，实际 %q", env.FuncAuth)
		}
		out := respond(r, env)
		w.Header().Set("Content-Type", out.ctype)
		w.WriteHeader(out.status)
		_, _ = w.Write(out.body)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func jsonReply(t *testing.T, status int, payload any) reply {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return reply{status: status, ctype: "application/json", body: raw}
}

func newClient(t *testing.T, cfg knowledgeclient.Config) *knowledgeclient.Client {
	t.Helper()
	c, err := knowledgeclient.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func localClient(t *testing.T, url string) *knowledgeclient.Client {
	t.Helper()
	return newClient(t, knowledgeclient.Config{URL: url, Token: token, TaskID: taskID, Purpose: "audit"})
}

// errorCode 断言错误是客户端的稳定错误类型，并返回其代码。
func errorCode(t *testing.T, err error) string {
	t.Helper()
	var e *knowledgeclient.Error
	if !errors.As(err, &e) {
		t.Fatalf("应返回 *knowledgeclient.Error，实际 %T：%v", err, err)
	}
	return e.Code
}

func errorStatus(t *testing.T, err error) int {
	t.Helper()
	var e *knowledgeclient.Error
	if !errors.As(err, &e) {
		t.Fatalf("应返回 *knowledgeclient.Error，实际 %T：%v", err, err)
	}
	return e.Status
}

func fixture() (knowledge.SearchOutput, knowledge.Hit) {
	hit := knowledge.Hit{
		EvidenceRef: "ev_stock_rule@2:span_1", ContextItemID: "knowledge_stock_rule", Revision: 2,
		Title: "商品卡库存提示边界规则", Excerpt: note,
		Source: knowledge.Source{
			SnapshotRef: "snap_1", UpstreamVersion: "commit_demo_1", Locator: "docs/stock.md#L1",
			ContentDigest: knowledge.Digest([]byte(sourceText)), SpanDigest: knowledge.Digest([]byte(note)),
		},
		MatchedDimensions: []string{"what"}, Reason: "标题命中 1 个检索词。",
		Validation:  knowledge.Validation{SourceFaithfulness: "pass", ProfessionalCorrectness: "pass", TaskApplicability: "pass", RecordRef: "rec_1"},
		Eligibility: "current",
	}
	out := knowledge.SearchOutput{
		APIVersion: "1", RequestID: "req_1", Status: "ok", Items: []knowledge.Hit{hit},
		View: knowledge.View{QueryView: "qv_1", ReleaseRef: "release_1", IndexRevision: "index_1", GovernanceRevision: 1,
			AuthorizationRevision: 1, TaskBindingRevision: 1, CheckedAt: "2026-12-11T00:00:00Z", DeliveryPolicyRevision: 1},
		NextCursor: nil, PartialReasons: []string{}, Limitations: []string{},
	}
	return out, hit
}

func fetchOutput(hit knowledge.Hit) knowledge.FetchOutput {
	return knowledge.FetchOutput{
		APIVersion: "1", RequestID: "req_2", EvidenceRef: hit.EvidenceRef, Text: note, MimeType: "text/plain",
		Source: hit.Source, Validation: hit.Validation, Eligibility: "current", CheckedAt: "2026-12-11T00:00:01Z",
	}
}

func problemBody(code string, status int, detail string) []byte {
	raw, _ := json.Marshal(knowledge.Problem{
		Type: knowledge.NewProblem(code, "").Type, Title: "x", Status: status, Code: code,
		RequestID: "req_9", Detail: detail, Retryable: false,
	})
	return raw
}

func TestTokenNeverReachesFormattedOutput(t *testing.T) {
	cfg := knowledgeclient.Config{URL: "http://127.0.0.1:8787", Token: token, TaskID: taskID}
	for _, verb := range []string{"%v", "%s", "%q", "%+v", "%#v", "%d", "%x"} {
		if got := fmt.Sprintf(verb, cfg); strings.Contains(got, token) {
			t.Errorf("动词 %s 泄漏了凭据：%s", verb, got)
		}
	}
	if raw, err := json.Marshal(cfg); err != nil || strings.Contains(string(raw), token) {
		t.Errorf("序列化泄漏了凭据：%s %v", raw, err)
	}
	_, err := knowledgeclient.New(knowledgeclient.Config{URL: "http://user:" + token + "@example.com", Token: token, TaskID: taskID})
	if errorCode(t, err) != knowledgeclient.CodeInvalidConfig || strings.Contains(err.Error(), token) {
		t.Errorf("地址校验错误不得带出地址里的凭据：%v", err)
	}
}

func TestFetchRejectsChangedEvidence(t *testing.T) {
	out, hit := fixture()
	for name, change := range map[string]func(*knowledge.FetchOutput){
		"原文被改写":       func(f *knowledge.FetchOutput) { f.Text = strings.Replace(f.Text, "小于 5", "小于等于 5", 1) },
		"来源定位变化":      func(f *knowledge.FetchOutput) { f.Source.Locator = "docs/stock.md#L9" },
		"上游版本变化":      func(f *knowledge.FetchOutput) { f.Source.UpstreamVersion = "commit_other" },
		"整篇摘要变化":      func(f *knowledge.FetchOutput) { f.Source.ContentDigest = knowledge.Digest([]byte("other")) },
		"验证记录更新":      func(f *knowledge.FetchOutput) { f.Validation.ProfessionalCorrectness = "not_checked" },
		"可用性变化":       func(f *knowledge.FetchOutput) { f.Eligibility = "stale" },
		"证据引用不符":      func(f *knowledge.FetchOutput) { f.EvidenceRef = "ev_other@1:span_1" },
		"合同版本不符":      func(f *knowledge.FetchOutput) { f.APIVersion = "2" },
		"缺少原文字节摘要校验项": func(f *knowledge.FetchOutput) { f.MimeType = "" },
	} {
		t.Run(name, func(t *testing.T) {
			server, calls := start(t, func(_ *http.Request, _ envelope) reply {
				f := fetchOutput(hit)
				change(&f)
				return jsonReply(t, http.StatusOK, f)
			})
			got, err := localClient(t, server.URL).Fetch(context.Background(), hit, out.View)
			want := knowledgeclient.CodeIntegrity
			if map[string]bool{"可用性变化": true, "合同版本不符": true, "缺少原文字节摘要校验项": true}[name] {
				want = knowledgeclient.CodeProtocol
			}
			if errorCode(t, err) != want {
				t.Fatalf("应为 %s，实际 %v", want, err)
			}
			if got.Text != "" || got.Source.SpanDigest != "" {
				t.Error("校验失败时不应返回任何原文或来源")
			}
			if calls.Load() != 1 {
				t.Errorf("不得自动重试，实际请求 %d 次", calls.Load())
			}
		})
	}
}

func TestSearchRejectsUntrustedResults(t *testing.T) {
	good, _ := fixture()
	raw, _ := json.Marshal(good)
	nearLimit, overLimit := good, good
	nearLimit.Limitations = []string{strings.Repeat("长", 300000)}
	overLimit.Limitations = []string{strings.Repeat("长", 400000)}
	fakeEmpty, noItems, badStatus, noView, badDigest, badVersion, badPartial := good, good, good, good, good, good, good
	noItems.Items = nil
	fakeEmpty.Status = "empty"
	badStatus.Status = "done"
	noView.View.QueryView = ""
	badDigest.Items = []knowledge.Hit{good.Items[0]}
	badDigest.Items[0].Source.SpanDigest = "md5:abc"
	badVersion.APIVersion = "2"
	badPartial.Status = "partial"
	problem := problemBody("AccessDenied", http.StatusForbidden, "内部 /home/demo/.minimax/x")
	for _, tc := range []struct {
		name  string
		reply reply
		want  string
	}{
		{"合法结果", jsonReply(t, http.StatusOK, good), ""},
		{"接近 1 MiB 但字段长度超合同", jsonReply(t, http.StatusOK, nearLimit), knowledgeclient.CodeProtocol},
		{"超过 1 MiB", jsonReply(t, http.StatusOK, overLimit), knowledgeclient.CodeProtocol},
		{"尾部多一个值", reply{http.StatusOK, "application/json", append(append([]byte{}, raw...), []byte(" {}")...)}, knowledgeclient.CodeProtocol},
		{"未知字段", reply{http.StatusOK, "application/json", append([]byte(`{"extra":1,`), raw[1:]...)}, knowledgeclient.CodeProtocol},
		{"不是 JSON", reply{http.StatusOK, "application/json", []byte("<html>请登录</html>")}, knowledgeclient.CodeProtocol},
		{"顶层不是对象", reply{http.StatusOK, "application/json", []byte("[]")}, knowledgeclient.CodeProtocol},
		{"顶层是 null", reply{http.StatusOK, "application/json", []byte("null")}, knowledgeclient.CodeProtocol},
		{"Content-Type 不对", reply{http.StatusOK, "text/plain", raw}, knowledgeclient.CodeProtocol},
		{"状态 ok 却没有命中", jsonReply(t, http.StatusOK, noItems), knowledgeclient.CodeProtocol},
		{"状态 empty 却带命中", jsonReply(t, http.StatusOK, fakeEmpty), knowledgeclient.CodeProtocol},
		{"状态不合法", jsonReply(t, http.StatusOK, badStatus), knowledgeclient.CodeProtocol},
		{"缺少 query_view", jsonReply(t, http.StatusOK, noView), knowledgeclient.CodeProtocol},
		{"片段摘要不合法", jsonReply(t, http.StatusOK, badDigest), knowledgeclient.CodeProtocol},
		{"api_version 不符", jsonReply(t, http.StatusOK, badVersion), knowledgeclient.CodeProtocol},
		{"partial 却没有原因", jsonReply(t, http.StatusOK, badPartial), knowledgeclient.CodeProtocol},
		{"200 却返回问题体", reply{http.StatusOK, problemJSON, problem}, knowledgeclient.CodeProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, calls := start(t, func(_ *http.Request, _ envelope) reply { return tc.reply })
			_, err := localClient(t, server.URL).Search(context.Background(), "库存")
			if tc.want == "" {
				if err != nil {
					t.Fatalf("合法结果不应报错：%v", err)
				}
				return
			}
			if errorCode(t, err) != tc.want {
				t.Fatalf("应为 %s，实际 %v", tc.want, err)
			}
			if strings.Contains(err.Error(), "/home/demo") {
				t.Errorf("错误文本带出了服务端路径：%v", err)
			}
			if calls.Load() != 1 {
				t.Errorf("不得自动重试，实际请求 %d 次", calls.Load())
			}
		})
	}
}

func TestDeadlineAndCancellation(t *testing.T) {
	hold := func(r *http.Request, _ envelope) reply {
		<-r.Context().Done()
		return reply{http.StatusOK, "application/json", []byte("{}")}
	}
	server, _ := start(t, hold)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if _, err := localClient(t, server.URL).Search(ctx, "库存"); errorCode(t, err) != knowledgeclient.CodeTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("超过调用方期限应报 Timeout：%v", err)
	}
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Errorf("没有遵守调用方更早的期限，耗时 %v", elapsed)
	}
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := localClient(t, server.URL).Search(canceled, "库存"); errorCode(t, err) != knowledgeclient.CodeCanceled || !errors.Is(err, context.Canceled) {
		t.Errorf("调用方取消应报 Canceled：%v", err)
	}
}

// TestBuiltinDeadline 真实等待内置的 10 秒期限，证明期限确实生效。
func TestBuiltinDeadline(t *testing.T) {
	if testing.Short() {
		t.Skip("skip: 需要真实等待 10 秒，-short 时跳过")
	}
	server, _ := start(t, func(r *http.Request, _ envelope) reply {
		<-r.Context().Done()
		return reply{http.StatusOK, "application/json", []byte("{}")}
	})
	begin := time.Now()
	_, err := localClient(t, server.URL).Search(context.Background(), "库存")
	if errorCode(t, err) != knowledgeclient.CodeTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("服务不回应时应按内置期限报 Timeout：%v", err)
	}
	if elapsed := time.Since(begin); elapsed < 9*time.Second || elapsed > 20*time.Second {
		t.Errorf("内置期限应约为 10 秒，实际 %v", elapsed)
	}
}

func TestUnreachableServiceIsTransportError(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	_, err := localClient(t, url).Search(context.Background(), "库存")
	if errorCode(t, err) != knowledgeclient.CodeTransport || errorStatus(t, err) != 0 {
		t.Errorf("连不上服务应报 Transport：%v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("传输错误带出了凭据：%v", err)
	}
}

// TestRoundTripAgainstServiceRoutes 用真实的 knowledge.Service 路由做端到端核对。
func TestRoundTripAgainstServiceRoutes(t *testing.T) {
	dir := t.TempDir()
	if _, err := knowledge.InitCatalog(dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEDA_RETRIEVAL_TOKEN", token)
	service, err := knowledge.NewService(knowledge.NewStore(filepath.Join(dir, "catalog.json")))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := service.Routes(knowledge.DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	cfg := knowledgeclient.Config{URL: server.URL, Token: token, TaskID: taskID}
	out, err := newClient(t, cfg).Search(context.Background(), "库存")
	if err != nil || out.Status != "ok" || len(out.Items) != 2 {
		t.Fatalf("真实服务检索应返回两条可见证据：%v %+v", err, out)
	}
	wrong := cfg
	wrong.Token = "wrong-token-0123456789"
	if _, err := newClient(t, wrong).Search(context.Background(), "库存"); errorCode(t, err) != "AccessDenied" || errorStatus(t, err) != 401 {
		t.Errorf("错误凭据应被真实服务以 401 拒绝：%v", err)
	} else if strings.Contains(err.Error(), wrong.Token) {
		t.Errorf("拒绝错误带出了凭据：%v", err)
	}
	otherTask := cfg
	otherTask.TaskID = "task_other"
	if _, err := newClient(t, otherTask).Search(context.Background(), "库存"); errorCode(t, err) != "AccessDenied" || errorStatus(t, err) != 403 {
		t.Errorf("未授权的任务应被真实服务以 403 拒绝：%v", err)
	}
	got, err := newClient(t, cfg).Fetch(context.Background(), out.Items[0], out.View)
	if err != nil {
		t.Fatalf("真实服务精读失败：%v", err)
	}
	if knowledge.Digest([]byte(got.Text)) != out.Items[0].Source.SpanDigest {
		t.Fatal("真实精读原文摘要不符")
	}
}
