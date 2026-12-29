package interactionbridge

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

func TestValidateLoopbackURL_RejectsExternalAndMalformed(t *testing.T) {
	good := []string{
		"http://127.0.0.1:8787",
		"http://127.0.0.1:8787/",
		"http://[::1]:8787",
		"http://[::1]:65535/",
	}
	for _, raw := range good {
		if _, err := ValidateLoopbackURL(raw); err != nil {
			t.Fatalf("期望合法回环地址 %q 通过，实际错误: %v", raw, err)
		}
	}

	bad := []string{
		"",
		"https://127.0.0.1:8787",
		"http://localhost:8787",
		"http://example.com:8787",
		"http://192.168.1.10:8787",
		"http://0.0.0.0:8787",
		"http://127.0.0.1",
		"http://127.0.0.1:0",
		"http://127.0.0.1:70000",
		"http://user:pass@127.0.0.1:8787",
		"http://127.0.0.1:8787/extra",
		"http://127.0.0.1:8787/?a=1",
		"http://127.0.0.1:8787/#frag",
		"file:///etc/passwd",
	}
	for _, raw := range bad {
		if _, err := ValidateLoopbackURL(raw); err == nil {
			t.Fatalf("期望拒绝非法或非回环地址 %q，却通过校验", raw)
		}
	}
}

func TestPrivateFileValidation_RejectsWidePermsSymlinkAndUnknownFields(t *testing.T) {
	dir := t.TempDir()
	valid := ConnectionFile{
		URL:               "http://127.0.0.1:8787",
		BackendInstanceID: "b-test-1",
		WorkspaceID:       "ws-test-1",
		LeaseID:           "imcp-1",
		Token:             "bridge-secret-token-value-123456",
		GoalID:            "g-1",
		GoalRevision:      1,
		Subject:           "local-user:ws-test-1",
		RunID:             "run-1",
		StepID:            "step-1",
		AllowPropose:      true,
		AllowReceipt:      true,
		ExpiresAt:         time.Now().Add(time.Hour),
	}

	goodPath := filepath.Join(dir, "bridge.json")
	if err := WriteConnectionFile(goodPath, valid); err != nil {
		t.Fatalf("WriteConnectionFile 失败: %v", err)
	}
	if _, err := ReadConnectionFile(goodPath); err != nil {
		t.Fatalf("读取合法 0600 桥接文件失败: %v", err)
	}

	// 1. 放宽权限到 0644 -> 必须拒绝。
	widePath := filepath.Join(dir, "wide.json")
	if err := WriteConnectionFile(widePath, valid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(widePath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConnectionFile(widePath); err == nil {
		t.Fatal("0644 权限文件必须被拒绝")
	}

	// 2. 符号链接 -> 必须拒绝。
	linkPath := filepath.Join(dir, "link.json")
	if err := os.Symlink(goodPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConnectionFile(linkPath); err == nil {
		t.Fatal("符号链接连接文件必须被拒绝")
	}

	// 3. 未知字段 -> 严格解码拒绝。
	extraPath := filepath.Join(dir, "extra.json")
	raw := []byte(`{"url":"http://127.0.0.1:8787","backend_instance_id":"b-1","workspace_id":"ws-1","lease_id":"l-1","token":"tok-abcdef123456","goal_id":"g-1","goal_revision":1,"subject":"local-user:ws-1","unknown_field":true}`)
	if err := os.WriteFile(extraPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConnectionFile(extraPath); err == nil {
		t.Fatal("含未知字段的连接文件必须被拒绝")
	}

	// 4. 禁止在桥接连接文件引用后台原生凭据环境变量 TEDA_BACKEND_TOKEN。
	nativeEnv := valid
	nativeEnv.Token = ""
	nativeEnv.TokenEnv = BackendNativeTokenEnv
	if err := ValidateConnectionFile(nativeEnv); err == nil {
		t.Fatal("禁止在桥接连接文件引用 TEDA_BACKEND_TOKEN")
	}

	// 5. 格式化输出绝不泄漏明文凭据。
	for _, verb := range []string{"%s", "%v", "%+v", "%#v"} {
		if s := fmt.Sprintf(verb, valid); strings.Contains(s, valid.Token) {
			t.Fatalf("ConnectionFile 格式化 %s 泄漏凭据: %s", verb, s)
		}
		nc := NativeConnection{URL: "http://127.0.0.1:8787", Token: "native-secret-1234", BackendInstanceID: "b-1"}
		if s := fmt.Sprintf(verb, nc); strings.Contains(s, nc.Token) {
			t.Fatalf("NativeConnection 格式化 %s 泄漏凭据: %s", verb, s)
		}
	}
}

func TestBridgeHTTPClient_RefusesRedirectsAndTokenReuse(t *testing.T) {
	// 1. 服务端返回 302 重定向到外部或本机地址 -> 客户端必须拒绝跟随。
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/evil", http.StatusFound)
	}))
	defer redirectSrv.Close()

	if _, err := IssueLease(context.Background(), redirectSrv.URL, "native-token-12345", IssueLeaseRequest{
		ExpectedBackendInstanceID: "b-1",
		WorkspaceID:               "ws-1",
		GoalID:                    "g-1",
	}); err == nil {
		t.Fatal("收到 302 重定向时必须拒绝跟随")
	}

	// 2. OpenClient 拒绝 MCP 令牌与桥接令牌复用同一值。
	dir := t.TempDir()
	connPath := filepath.Join(dir, "bridge.json")
	sharedTok := "shared-token-must-be-rejected-12345"
	if err := WriteConnectionFile(connPath, ConnectionFile{
		URL:               redirectSrv.URL,
		BackendInstanceID: "b-1",
		WorkspaceID:       "ws-1",
		LeaseID:           "imcp-1",
		Token:             sharedTok,
		GoalID:            "g-1",
		GoalRevision:      1,
		Subject:           "local-user:ws-1",
		ExpiresAt:         time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenClient(context.Background(), ClientConfig{
		ConnectionFile: connPath,
		MCPToken:       sharedTok,
	}); err == nil {
		t.Fatal("MCP 令牌与桥接令牌相同时必须拒绝启动")
	}

	// 3. 文件 token 与环境变量 token 不一致时必须拒绝。
	t.Setenv("TEST_CONFLICT_BRIDGE_TOK", "other-token-value-123456")
	if _, err := OpenClient(context.Background(), ClientConfig{
		ConnectionFile: connPath,
		TokenEnv:       "TEST_CONFLICT_BRIDGE_TOK",
		MCPToken:       "distinct-mcp-token-123456",
	}); err == nil {
		t.Fatal("桥接令牌来源冲突时必须拒绝启动")
	}

	// 4. IssueLease 拒绝后台返回与原生凭据相同的桥接令牌。
	echoNativeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(IssueLeaseResponse{
			LeaseID:           "imcp-bad",
			Token:             "native-token-12345",
			BackendInstanceID: "b-1",
		})
	}))
	defer echoNativeSrv.Close()
	if _, err := IssueLease(context.Background(), echoNativeSrv.URL, "native-token-12345", IssueLeaseRequest{
		ExpectedBackendInstanceID: "b-1",
		WorkspaceID:               "ws-1",
		GoalID:                    "g-1",
	}); err == nil {
		t.Fatal("桥接令牌与原生凭据未分离时必须拒绝")
	}
}
