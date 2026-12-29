package backend

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"teda/internal/knowledge"
	"teda/internal/uiprotocol"
)

// knowledgeToken 生成 20 个随机字符的合成凭据，满足目录对 12 到 24 位不透明值的要求。
func knowledgeToken(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 15)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

// knowledgeCall 是知识服务实际收到的任务与用途。
type knowledgeCall struct{ task, purpose string }

type knowledgeFixture struct {
	server *httptest.Server
	path   string
	token  string
	mu     sync.Mutex
	calls  []knowledgeCall
}

func (f *knowledgeFixture) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// startKnowledge 以真实 knowledge.Service.Routes 启动合成目录服务，并记录每个请求携带的任务与用途。
func startKnowledge(t *testing.T, catalog knowledge.Catalog) *knowledgeFixture {
	t.Helper()
	f := &knowledgeFixture{path: filepath.Join(t.TempDir(), "catalog.json"), token: knowledgeToken(t)}
	f.writeCatalog(t, catalog)
	t.Setenv("TEDA_KNOWLEDGE_SERVER_TEST_TOKEN", f.token)
	t.Setenv(knowledge.DefaultCredentialEnv+"_OTHER", knowledgeToken(t))
	service, err := knowledge.NewService(knowledge.NewStore(f.path))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := service.Routes(knowledge.DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var env struct {
			FuncArgs struct {
				TaskID  string `json:"task_id"`
				Purpose string `json:"purpose"`
			} `json:"func_args"`
		}
		if json.Unmarshal(raw, &env) == nil {
			f.mu.Lock()
			f.calls = append(f.calls, knowledgeCall{task: env.FuncArgs.TaskID, purpose: env.FuncArgs.Purpose})
			f.mu.Unlock()
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *knowledgeFixture) writeCatalog(t *testing.T, catalog knowledge.Catalog) {
	t.Helper()
	catalog.Authorizations[0].TokenEnv = "TEDA_KNOWLEDGE_SERVER_TEST_TOKEN"
	raw, err := knowledge.MarshalCatalog(catalog)
	if err != nil {
		t.Fatal(err)
	}
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, f.path); err != nil {
		t.Fatal(err)
	}
}

func configureKnowledge(t *testing.T, url, token, task, purpose string) {
	t.Helper()
	t.Setenv("TEDA_KNOWLEDGE_URL", url)
	t.Setenv("TEDA_RETRIEVAL_TOKEN", token)
	t.Setenv("TEDA_TASK_ID", task)
	t.Setenv("TEDA_PURPOSE", purpose)
}

func searchOnce(t *testing.T, r *KnowledgeRuntime) (uiprotocol.KnowledgeSearchOut, uiprotocol.KnowledgeHit) {
	t.Helper()
	out, prob := r.Search(context.Background(), uiprotocol.KnowledgeSearchArgs{Query: "库存提示"})
	if prob != nil {
		t.Fatalf("检索失败：%+v", prob)
	}
	if out.Result.Status != "ok" || len(out.Result.Items) == 0 {
		t.Fatalf("期望有命中，实际 %s/%d", out.Result.Status, len(out.Result.Items))
	}
	return out, out.Result.Items[0]
}

func problemJSON(t *testing.T, prob *uiprotocol.Problem) string {
	t.Helper()
	if prob == nil {
		t.Fatal("期望被拒绝，实际成功返回")
	}
	raw, err := json.Marshal(prob)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestKnowledgeArgsRejectClientChosenScope(t *testing.T) {
	var args uiprotocol.KnowledgeSearchArgs
	if err := uiprotocol.DecodeStrict([]byte(`{"api_version":"1","request_id":"ui-7","query":"库存提示"}`), &args); err != nil {
		t.Fatal(err)
	}
	if args.Query != "库存提示" || args.ID() != "ui-7" || args.Version() != "1" {
		t.Fatalf("入参公共字段解析错误：%+v", args)
	}
	for _, raw := range []string{
		`{"api_version":"1","request_id":"ui-7","query":"库存","task_id":"task_other"}`,
		`{"api_version":"1","request_id":"ui-7","query":"库存","purpose":"audit"}`,
		`{"api_version":"1","request_id":"ui-7","query":"库存","actor":"forged"}`,
	} {
		if err := uiprotocol.DecodeStrict([]byte(raw), &args); err == nil {
			t.Fatalf("前端指定任务、用途或主体必须被严格解码拒绝：%s", raw)
		}
	}
	var fetch uiprotocol.KnowledgeFetchArgs
	forged := `{"api_version":"1","request_id":"ui-8","view":{},"hit":{"evidence_ref":"ev","text":"forged"}}`
	if err := uiprotocol.DecodeStrict([]byte(forged), &fetch); err == nil {
		t.Fatal("命中里的未知字段必须被拒绝")
	}
}

func TestKnowledgeUnconfiguredSendsNothing(t *testing.T) {
	f := startKnowledge(t, knowledge.SyntheticCatalog())
	cases := map[string]func(t *testing.T){
		"全部缺失": func(t *testing.T) {
			configureKnowledge(t, "", "", "", "")
		},
		"缺任务": func(t *testing.T) {
			configureKnowledge(t, f.server.URL, f.token, "", "coding")
		},
		"缺凭据": func(t *testing.T) {
			configureKnowledge(t, f.server.URL, "", "task_stock_card", "coding")
		},
		"地址不是回环字面 IP": func(t *testing.T) {
			configureKnowledge(t, "http://knowledge.example:8787", f.token, "task_stock_card", "coding")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			setup(t)
			runtime := NewKnowledgeRuntime()
			if caps := runtime.Capabilities(); caps.Configured {
				t.Fatalf("未配置却报告已配置：%+v", caps)
			}
			if _, prob := runtime.Search(context.Background(), uiprotocol.KnowledgeSearchArgs{Query: "库存提示"}); prob == nil || prob.Code != uiprotocol.CodeCapabilityUnavailable {
				t.Fatalf("未配置的检索应返回 CapabilityUnavailable：%s", problemJSON(t, prob))
			}
			_, prob := runtime.Fetch(context.Background(), uiprotocol.KnowledgeFetchArgs{})
			if prob == nil || prob.Code != uiprotocol.CodeCapabilityUnavailable {
				t.Fatalf("未配置的精读应返回 CapabilityUnavailable：%s", problemJSON(t, prob))
			}
			if n := f.count(); n != 0 {
				t.Fatalf("未配置时不应发出任何请求，实际 %d", n)
			}
		})
	}
}

func TestKnowledgeWrongTokenIsDeniedWithoutLeak(t *testing.T) {
	f := startKnowledge(t, knowledge.SyntheticCatalog())
	wrong := knowledgeToken(t)
	configureKnowledge(t, f.server.URL, wrong, "task_stock_card", "coding")
	runtime := NewKnowledgeRuntime()
	_, prob := runtime.Search(context.Background(), uiprotocol.KnowledgeSearchArgs{Query: "库存提示"})
	raw := problemJSON(t, prob)
	if prob.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("错误凭据应映射为 AccessDenied：%s", raw)
	}
	if strings.Contains(raw, wrong) || strings.Contains(raw, f.token) {
		t.Fatalf("错误体泄漏了凭据：%s", raw)
	}
}

func TestKnowledgeRevokedSourceRejected(t *testing.T) {
	f := startKnowledge(t, knowledge.SyntheticCatalog())
	configureKnowledge(t, f.server.URL, f.token, "task_stock_card", "coding")
	runtime := NewKnowledgeRuntime()
	searched, hit := searchOnce(t, runtime)
	// 检索后来源被撤回：任务绑定不再对该任务公开任何证据。
	catalog := knowledge.SyntheticCatalog()
	catalog.TaskBindings[0].VisibleEvidenceRefs = nil
	f.writeCatalog(t, catalog)
	_, prob := runtime.Fetch(context.Background(), uiprotocol.KnowledgeFetchArgs{Hit: hit, View: searched.Result.View})
	if raw := problemJSON(t, prob); prob.Code != uiprotocol.CodeSnapshotExpired {
		t.Fatalf("来源撤回后精读必须被拒绝：%s", raw)
	}
	catalog = knowledge.SyntheticCatalog()
	catalog.Entries[0].Lifecycle = "archived"
	f.writeCatalog(t, catalog)
	if hit.EvidenceRef != catalog.Entries[0].EvidenceRef {
		hit = searched.Result.Items[0]
	}
	_, prob = runtime.Fetch(context.Background(), uiprotocol.KnowledgeFetchArgs{Hit: hit, View: searched.Result.View})
	if raw := problemJSON(t, prob); prob.Code != uiprotocol.CodeSnapshotExpired {
		t.Fatalf("归档证据必须被拒绝：%s", raw)
	}
}

func TestKnowledgeCanceledContext(t *testing.T) {
	f := startKnowledge(t, knowledge.SyntheticCatalog())
	configureKnowledge(t, f.server.URL, f.token, "task_stock_card", "coding")
	runtime := NewKnowledgeRuntime()
	searched, hit := searchOnce(t, runtime)
	before := f.count()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, prob := runtime.Search(ctx, uiprotocol.KnowledgeSearchArgs{Query: "库存提示"}); prob == nil || prob.Code != uiprotocol.CodeCanceled || !prob.Retryable {
		t.Fatalf("已取消的检索应返回 Canceled：%s", problemJSON(t, prob))
	}
	if _, prob := runtime.Fetch(ctx, uiprotocol.KnowledgeFetchArgs{Hit: hit, View: searched.Result.View}); prob == nil || prob.Code != uiprotocol.CodeCanceled {
		t.Fatalf("已取消的精读应返回 Canceled：%s", problemJSON(t, prob))
	}
	if n := f.count(); n != before {
		t.Fatalf("已取消的请求不应到达知识服务：%d → %d", before, n)
	}
}

func TestKnowledgeServerEchoNeverReachesError(t *testing.T) {
	token := knowledgeToken(t)
	respond := func(status int, ctype string, body func(string) string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var env struct {
				FuncAuth string `json:"func_auth"`
			}
			_ = json.Unmarshal(raw, &env)
			w.Header().Set("Content-Type", ctype)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body(env.FuncAuth)))
		}
	}
	cases := map[string]struct {
		status int
		ctype  string
		body   func(string) string
		code   string
	}{
		"问题体 detail 回显凭据": {500, "application/problem+json", func(tok string) string {
			return `{"type":"urn:teda:problem:dependency-unavailable","title":"x","status":500,"code":"DependencyUnavailable","request_id":"req_x","detail":"token=` + tok + `","retryable":true}`
		}, uiprotocol.CodeDependencyUnavailable},
		"裸文本回显凭据":   {500, "text/plain", func(tok string) string { return "failed for " + tok + " at /home/someone/secret.json" }, uiprotocol.CodeDependencyUnavailable},
		"伪造成功体回显凭据": {200, "application/json", func(tok string) string { return `{"api_version":"1","echo":"` + tok + `"}` }, uiprotocol.CodeDependencyUnavailable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(respond(tc.status, tc.ctype, tc.body))
			defer server.Close()
			configureKnowledge(t, server.URL, token, "task_stock_card", "coding")
			runtime := NewKnowledgeRuntime()
			_, prob := runtime.Search(context.Background(), uiprotocol.KnowledgeSearchArgs{Query: "库存提示"})
			raw := problemJSON(t, prob)
			if prob.Code != tc.code {
				t.Fatalf("期望 %s，实际 %s", tc.code, raw)
			}
			if strings.Contains(raw, token) || strings.Contains(raw, "/home/") || strings.Contains(raw, server.URL) {
				t.Fatalf("错误体带出了凭据、路径或地址：%s", raw)
			}
		})
	}
}

func TestKnowledgeAliasesKeepCoreTypesIdentical(t *testing.T) {
	pairs := []struct {
		name           string
		core, protocol reflect.Type
	}{
		{"Source", reflect.TypeOf(knowledge.Source{}), reflect.TypeOf(uiprotocol.KnowledgeSource{})},
		{"Validation", reflect.TypeOf(knowledge.Validation{}), reflect.TypeOf(uiprotocol.KnowledgeValidation{})},
		{"SearchInput", reflect.TypeOf(knowledge.SearchInput{}), reflect.TypeOf(uiprotocol.KnowledgeSearchInput{})},
		{"FetchInput", reflect.TypeOf(knowledge.FetchInput{}), reflect.TypeOf(uiprotocol.KnowledgeFetchInput{})},
		{"Hit", reflect.TypeOf(knowledge.Hit{}), reflect.TypeOf(uiprotocol.KnowledgeHit{})},
		{"View", reflect.TypeOf(knowledge.View{}), reflect.TypeOf(uiprotocol.KnowledgeView{})},
		{"SearchOutput", reflect.TypeOf(knowledge.SearchOutput{}), reflect.TypeOf(uiprotocol.KnowledgeSearchOutput{})},
		{"FetchOutput", reflect.TypeOf(knowledge.FetchOutput{}), reflect.TypeOf(uiprotocol.KnowledgeFetchOutput{})},
	}
	for _, pair := range pairs {
		// 同一个 reflect.Type 意味着按反射生成的 MCP schema、JSON 标签与显式合同与迁移前完全一致。
		if pair.core != pair.protocol {
			t.Fatalf("%s 不是同一个类型：内核 %s ≠ 协议 %s", pair.name, pair.core, pair.protocol)
		}
	}
	// 别名迁移后，内核自己的输出合同校验仍然接受运行时 DTO 序列化出的结果。
	f := startKnowledge(t, knowledge.SyntheticCatalog())
	configureKnowledge(t, f.server.URL, f.token, "task_stock_card", "coding")
	result, _ := searchOnce(t, NewKnowledgeRuntime())
	out := result.Result
	raw, _ := json.Marshal(out)
	if err := knowledge.ValidateOutput(knowledge.ToolSearch, raw); err != nil {
		t.Fatalf("协议 DTO 不再满足内核输出合同：%v", err)
	}
}
