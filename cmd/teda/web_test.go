//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/l2config"
)

const webCmdTestToken = "web-cmd-secret-9876"

func newWebCmdTestFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html": {
			Data: []byte(`<!doctype html><html lang="zh-CN"><head><script type="module" crossorigin src="/web/assets/index-AABBCCDD.js"></script></head><body><div id="root"></div></body></html>`),
		},
		"assets/index-AABBCCDD.js": {
			Data: []byte(`console.log("teda-web-test");`),
		},
	}
}

func startTestBackendHTTPWithConfig(t *testing.T, cfg backend.Config, opts backend.HandlerOptions) (*backend.Service, string) {
	t.Helper()
	svc, err := backend.New(cfg)
	if err != nil {
		t.Fatalf("backend.New 失败：%v", err)
	}
	t.Cleanup(svc.Close)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen 失败：%v", err)
	}
	addr := ln.Addr().String()
	opts.Address = addr
	srv := &http.Server{Handler: svc.Handler(opts)}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return svc, "http://" + addr
}

func isolateWebCmdEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("TEDA_BACKEND_URL", "")
	t.Setenv("TEDA_BACKEND_TOKEN", "")
	t.Setenv("TEDA_BACKEND_BINARY", "")
	t.Setenv(webBoxLiteRegistrationEnv, "")
}

func writeWebTestConfig(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "web-config.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWebCommandMissingStaticBuildAndProtocolMismatch(t *testing.T) {
	// 2. 纯默认 go build（不含 -tags webui）在未登记工程下应启动临时后端、检测到 503 并明确提示构建未含 WebUI，随后退出不写任何配置
	// 注意先于修改 HOME 构建二进制，以沿用本机已有 Go 模块与构建缓存，不触发联网下载。
	binDir := t.TempDir()
	backendBin := filepath.Join(binDir, "teda-backend")
	build := exec.Command("go", "build", "-o", backendBin, "teda/cmd/teda-backend")
	if out, bErr := build.CombinedOutput(); bErr != nil {
		t.Fatalf("默认 go build teda-backend 失败：%v\n%s", bErr, string(out))
	}
	isolateWebCmdEnv(t)
	ws := t.TempDir()

	// 1. 协议不兼容（426）明确报错
	svcMismatch, mismatchURL := startTestBackendHTTPWithConfig(t, backend.Config{
		Workspace: ws,
		Token:     webCmdTestToken,
	}, backend.HandlerOptions{
		WebStaticFS:         newWebCmdTestFS(),
		WebStaticUIRevision: "99",
	})
	connDir := t.TempDir()
	_ = os.Chmod(connDir, 0o700)
	connPath := filepath.Join(connDir, "connection.json")
	if err := l2config.WriteConnection(connPath, l2config.Connection{
		URL:               mismatchURL,
		Token:             webCmdTestToken,
		BackendInstanceID: svcMismatch.InstanceID(),
	}); err != nil {
		t.Fatal(err)
	}
	err := runWebWithOptions(context.Background(), []string{"-c", writeWebTestConfig(t, map[string]any{"backend_config": connPath})}, webRunOptions{Out: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "不兼容") || !strings.Contains(err.Error(), "重启") {
		t.Fatalf("协议不兼容应明确提示重启匹配版本，got %v", err)
	}

	unregRoot := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = runWebWithOptions(ctx, nil, webRunOptions{
		Root:   unregRoot,
		Out:    io.Discard,
		Binary: backendBin,
	})
	if err == nil || !strings.Contains(err.Error(), "未包含 WebUI 静态资源") {
		t.Fatalf("默认无 webui 构建运行 teda web 应明确提示构建未含 WebUI，got %v", err)
	}
	// 确认未向受管目录静默写入任何配置
	paths, pErr := backendlaunch.LocateManaged(unregRoot)
	if pErr != nil {
		t.Fatal(pErr)
	}
	if _, statErr := os.Stat(paths.ConfigPath); !os.IsNotExist(statErr) {
		t.Fatalf("未登记工程不应静默创建受管配置：%s", paths.ConfigPath)
	}
}
