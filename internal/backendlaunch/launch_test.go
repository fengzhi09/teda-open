package backendlaunch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/uiprotocol"
)

// 合成后台：由测试二进制自身充当，只实现就绪合同与最小能力握手，不接触真实后台。
const (
	helperEnv    = "TEDA_BACKENDLAUNCH_TEST_HELPER"
	helperMode   = "TEDA_BACKENDLAUNCH_TEST_MODE"
	helperReport = "TEDA_BACKENDLAUNCH_TEST_REPORT"
	helperToken  = "fixedtoken-000000"
	helperInst   = "b-helpertest"
)

type helperRecord struct {
	Args        []string `json:"args"`
	TokenInArgv bool     `json:"token_in_argv"`
	TokenEnvLen int      `json:"token_env_len"`
	ModelEnv    string   `json:"model_env"`
	EOFExit     bool     `json:"eof_exit"`
}

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		helperMain()
		return
	}
	os.Exit(m.Run())
}

func helperMain() {
	mode := os.Getenv(helperMode)
	token := os.Getenv(TokenEnv)
	record := helperRecord{Args: os.Args[1:], TokenEnvLen: len(token), ModelEnv: os.Getenv("TEDA_MODEL_NAME")}
	if token != "" {
		for _, arg := range os.Args {
			if strings.Contains(arg, token) {
				record.TokenInArgv = true
			}
		}
	}
	finish := func() {
		raw, _ := json.Marshal(record)
		_ = os.WriteFile(os.Getenv(helperReport), raw, 0o600)
	}
	switch mode {
	case "exit":
		finish()
		os.Exit(3)
	case "hang":
		time.Sleep(time.Hour)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(4)
	}
	address := listener.Addr().String()
	instance := helperInst
	switch mode {
	case "garbage":
		fmt.Printf("raw failure text %s\n", token)
		time.Sleep(time.Hour)
	case "leak":
		instance = token
	}
	fmt.Printf("{\"address\":%q,\"http_url\":\"http://%s/api/func_routes\",\"backend_instance_id\":%q}\n", address, address, instance)
	go serveFake(listener, token, helperInst)
	if mode == "ignore-eof" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		time.Sleep(time.Hour)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	record.EOFExit = true
	finish()
}

// serveFake 提供最小的 ui.capabilities.get，用来证明固定实例的客户端可用。
func serveFake(listener net.Listener, token, instance string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/func_routes", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			FuncName string `json:"func_name"`
			FuncAuth string `json:"func_auth"`
			FuncArgs struct {
				RequestID string `json:"request_id"`
			} `json:"func_args"`
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		w.Header().Set("Content-Type", "application/json")
		if json.Unmarshal(body, &req) != nil || req.FuncAuth != token {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, "{\"api_version\":\"1\",\"request_id\":\"\",\"instance_id\":%q,\"error\":{\"code\":\"Unauthenticated\",\"message\":\"\",\"retryable\":false}}", helperInst)
			return
		}
		if req.FuncName != uiprotocol.FuncCapabilitiesGet {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, "{\"api_version\":\"1\",\"request_id\":%q,\"instance_id\":%q,\"error\":{\"code\":\"NotFound\",\"message\":\"\",\"retryable\":false}}", req.FuncArgs.RequestID, helperInst)
			return
		}
		fmt.Fprintf(w, "{\"api_version\":\"1\",\"request_id\":%q,\"instance_id\":%q,\"initial_source_refs\":[\"s-1\"]}", req.FuncArgs.RequestID, helperInst)
	})
	_ = http.Serve(listener, mux)
}

// 共享后台由测试直接启动，不经 launcher；关闭自有后台不得影响它。

func TestRejectsUntrustedReadiness(t *testing.T) {
	cases := map[string]string{
		"exit":    "就绪",
		"garbage": "就绪",
		"leak":    "凭据",
		"hang":    "期限",
	}
	for mode, want := range cases {
		t.Run(mode, func(t *testing.T) {
			generateToken = func() (string, error) { return helperToken, nil }
			t.Setenv(helperEnv, "1")
			t.Setenv(helperMode, mode)
			t.Setenv(helperReport, filepath.Join(t.TempDir(), "report.json"))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			backend, err := Start(ctx, Options{Binary: os.Args[0], Workspace: t.TempDir(), ReadyTimeout: 400 * time.Millisecond, StopTimeout: time.Second})
			if err == nil {
				_ = backend.Close()
				t.Fatal("不合规的后台被接受")
			}
			if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), helperToken) || strings.Contains(err.Error(), "raw failure") {
				t.Fatalf("错误应说明 %q 且不含凭据或后台原文：%v", want, err)
			}
		})
	}
}

func TestStartCanceledBeforeReadinessStopsOwnProcess(t *testing.T) {
	generateToken = func() (string, error) { return helperToken, nil }
	t.Setenv(helperEnv, "1")
	t.Setenv(helperMode, "hang")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Start(ctx, Options{Binary: os.Args[0], Workspace: t.TempDir(), StopTimeout: time.Second})
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	began := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errorsIsCanceled(err) {
			t.Fatalf("应报告取消：%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("取消后 Start 没有返回")
	}
	if elapsed := time.Since(began); elapsed > 6*time.Second {
		t.Fatalf("取消后终止耗时 %v", elapsed)
	}
}

func TestRejectsInvalidOptionsBeforeLaunching(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dir.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]Options{
		"相对二进制":  {Binary: "teda-backend", Workspace: dir},
		"二进制不存在": {Binary: filepath.Join(dir, "missing-backend"), Workspace: dir},
		"会话不存在":  {Workspace: dir, SessionPath: filepath.Join(dir, "missing.jsonl")},
		"会话是目录":  {Workspace: dir, SessionPath: dir},
	}
	for name, opt := range cases {
		backend, err := Start(context.Background(), opt)
		if err == nil {
			_ = backend.Close()
			t.Fatalf("%s：不合法的配置被接受", name)
		}
	}
}

func errorsIsCanceled(err error) bool {
	return err != nil && strings.Contains(err.Error(), "context canceled")
}
