package l3model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigPriorityAndDiagnosticIsolation(t *testing.T) {
	// 1. 仅设置诊断模型环境变量时，不得被 L3 聊天配置误用。
	env := map[string]string{
		"XDG_CONFIG_HOME":    t.TempDir(),
		"TEDA_MODEL_BASE_URL": "http://127.0.0.1:9999/v1",
		"TEDA_MODEL_NAME":     "diag-only-model",
		"TEDA_MODEL_API_KEY":  "diag-secret-key",
	}
	cfg, err := Load(LoadOptions{Getenv: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatalf("Load default failed: %v", err)
	}
	if cfg.Mode != ModeDefault || cfg.Source != "default" {
		t.Fatalf("diagnostic env leaked into L3 config: %+v", cfg)
	}

	// 2. 显式 TEDA_L3_* 环境变量生效。
	env[EnvModelBaseURL] = "http://127.0.0.1:18080/v1"
	env[EnvModelName] = "env-reasoner"
	env[EnvModelKeyEnv] = "CUSTOM_L3_TOKEN"
	env["CUSTOM_L3_TOKEN"] = "tok-from-env-ref"
	cfg, err = Load(LoadOptions{Getenv: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatalf("Load env failed: %v", err)
	}
	if cfg.Mode != ModeIndependent || cfg.Source != "env" || cfg.Model.Model != "env-reasoner" || cfg.Model.APIKey != "tok-from-env-ref" {
		t.Fatalf("unexpected env config: %+v", cfg)
	}

	// 3. 本机 XDG 配置文件优先于环境变量。
	xdgPath := filepath.Join(env["XDG_CONFIG_HOME"], DefaultConfigRelPath)
	if err := os.MkdirAll(filepath.Dir(xdgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(Config{
		Mode: ModeFixedAdviser,
		Adviser: AdviserConfig{
			AgentRef: "mcode",
			Model:    "gpt-5.4-exact",
		},
	})
	if err := os.WriteFile(xdgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(LoadOptions{Getenv: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatalf("Load xdg failed: %v", err)
	}
	if cfg.Mode != ModeFixedAdviser || cfg.Source != "xdg" || cfg.Adviser.AgentRef != "mcode" || cfg.Adviser.Model != "gpt-5.4-exact" {
		t.Fatalf("unexpected xdg config: %+v", cfg)
	}

	// 4. 显式注入优先于 XDG。
	explicit := &Config{
		Mode: ModeIndependent,
		Model: ModelConfig{
			BaseURL: "https://example.com/v1",
			Model:   "explicit-model",
		},
	}
	cfg, err = Load(LoadOptions{Explicit: explicit, Getenv: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatalf("Load explicit failed: %v", err)
	}
	if cfg.Mode != ModeIndependent || cfg.Source != "explicit" || cfg.Model.Model != "explicit-model" {
		t.Fatalf("unexpected explicit config: %+v", cfg)
	}
}

func TestChatCompletionsEndpointValidation(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"https://api.example.com/v1", "https://api.example.com/v1/chat/completions"},
		{"http://127.0.0.1:8080/v1/", "http://127.0.0.1:8080/v1/chat/completions"},
		{"http://localhost:11434/v1/chat/completions", "http://localhost:11434/v1/chat/completions"},
	}
	for _, tc := range valid {
		got, err := ChatCompletionsEndpoint(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("Endpoint(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	invalid := []string{
		"",
		"http://example.com/v1",
		"https://user:pass@api.example.com/v1",
		"ftp://127.0.0.1/v1",
	}
	for _, in := range invalid {
		if got, err := ChatCompletionsEndpoint(in); err == nil {
			t.Fatalf("Endpoint(%q) should fail, got %q", in, got)
		}
	}
}

func TestClientStreamChatAndUsage(t *testing.T) {
	const secret = "sk-synthetic-l3-secret-token"
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"model":"reasoner-v1","choices":[{"delta":{"content":"你好，"}}]}`,
			`{"model":"reasoner-v1","choices":[{"delta":{"content":"这是流式回复。"},"finish_reason":"stop"}]}`,
			`{"model":"reasoner-v1","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client, err := NewClient(ModelConfig{
		BaseURL: srv.URL + "/v1",
		Model:   "reasoner-v1",
		APIKey:  secret,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	var deltas []string
	res, err := client.StreamChat(context.Background(), []Message{{Role: "user", Content: "hi"}}, func(d string) error {
		deltas = append(deltas, d)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	if gotAuth != "Bearer "+secret {
		t.Fatalf("Authorization header mismatch: got %q", gotAuth)
	}
	if res.Content != "你好，这是流式回复。" || len(deltas) != 2 {
		t.Fatalf("unexpected stream content=%q deltas=%v", res.Content, deltas)
	}
	if res.Usage.PromptTokens != 12 || res.Usage.CompletionTokens != 8 || res.Usage.TotalTokens != 20 || res.Usage.Model != "reasoner-v1" {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}
}

func TestClientCancelAndSecretRedaction(t *testing.T) {
	const secret = "sk-never-leak-this-token"
	// 1. 取消测试
	blockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"部分\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer blockSrv.Close()

	client, err := NewClient(ModelConfig{BaseURL: blockSrv.URL + "/v1", Model: "m1", APIKey: secret}, blockSrv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	_, err = client.StreamChat(ctx, []Message{{Role: "user", Content: "wait"}}, func(delta string) error {
		cancel()
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected context canceled, got %v", err)
	}

	// 2. 错误信息脱敏测试
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"error":{"message":"upstream failed with key %s"}}`, secret)
	}))
	defer errSrv.Close()

	errClient, err := NewClient(ModelConfig{BaseURL: errSrv.URL + "/v1", Model: "m1", APIKey: secret, TimeoutSeconds: 5}, errSrv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	_, err = errClient.StreamChat(ctx2, []Message{{Role: "user", Content: "err"}}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("secret leaked in error: %v", err)
	}
}
