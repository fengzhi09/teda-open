package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

// TestPresalesStartReadSeparatesInFlightTimeoutAndRejectsDuplicateDispatch 用真实 /web/api：
// 一次 POST 进入模型后等待超时；等待时只读状态明确不是完成，新实例按原命令查为 timeout 且不含结果，
// 同号再次启动被拒绝且模型只收到一笔请求。
func TestPresalesStartReadSeparatesInFlightTimeoutAndRejectsDuplicateDispatch(t *testing.T) {
	entered := make(chan struct{}, 1)
	var calls atomic.Int32
	model := newPresalesBlockingModelServer(t, entered, &calls)
	t.Cleanup(model.Close)

	now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	ws, stateDir := t.TempDir(), t.TempDir()
	l3Path := filepath.Join(t.TempDir(), "l3.json")
	if err := writeJSONFile(l3Path, l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{
		BaseURL: model.URL + "/v1", Model: "test-timeout", TimeoutSeconds: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Workspace: ws, WorkspaceID: "ws-start-read", StateDir: stateDir,
		Presales:     &PresalesConfig{Now: func() time.Time { return now }},
		L3ConfigPath: l3Path,
	}
	srv := startPresalesDualServer(t, cfg)
	publishT62Store(t, srv.svc, ws, filepath.Join(ws, "store"), readWomenswearFixture(t).store(t, now, "W07", "P", "甲"), true)

	const commandID = "start-timeout-read"
	interpret := true
	words := "我穿多大？"
	args := uiprotocol.GoalsStartArgs{
		CommandID: commandID, ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: cfg.WorkspaceID,
		Confirmed: true, TopicTitle: "单店咨询", SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Draft:    uiprotocol.GoalStartDraft{Title: "尺码咨询", Objective: words},
		Presales: &uiprotocol.PresalesDemandArgs{InterpretObjective: &interpret},
	}
	readArgs := uiprotocol.PresalesStartReadArgs{
		ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: cfg.WorkspaceID, CommandID: commandID,
	}
	notAccepted, _ := callPresalesWebOK[uiprotocol.PresalesStartReadOut](t, srv, uiprotocol.FuncPresalesStartRead, readArgs)
	if notAccepted.State != uiprotocol.PresalesStartStateNotAccepted {
		t.Fatalf("无回执应明确未获受理: %+v", notAccepted)
	}

	wire := mustJSON(t, struct {
		uiprotocol.GoalsStartArgs
		APIVersion string `json:"api_version"`
		RequestID  string `json:"request_id"`
	}{args, uiprotocol.APIVersion, "start-read-timeout"})
	body := mustJSON(t, webAPIRequest{FuncName: uiprotocol.FuncGoalsStart, FuncArgs: wire})
	type result struct {
		status int
		raw    []byte
		err    error
	}
	resultCh := make(chan result, 1)
	go func() {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.origin+"/web/api", bytes.NewReader(body))
		if err != nil {
			resultCh <- result{err: err}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", srv.origin)
		req.Header.Set(WebCSRFHeader, srv.csrf)
		req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
		req.Header.Set("Cookie", srv.cookie)
		resp, err := srv.http.Do(req)
		if err != nil {
			resultCh <- result{err: err}
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		resultCh <- result{status: resp.StatusCode, raw: raw}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("启动未进入售前模型")
	}
	inflight, _ := callPresalesWebOK[uiprotocol.PresalesStartReadOut](t, srv, uiprotocol.FuncPresalesStartRead, readArgs)
	if inflight.State != uiprotocol.PresalesStartStateInFlight || inflight.ResultID != "" || inflight.GoalID == "" {
		t.Fatalf("等待模型时只读状态应明确在途且不是完成: %+v", inflight)
	}
	res := <-resultCh
	if res.err != nil {
		t.Fatalf("普通 JSON 启动请求失败: %v", res.err)
	}
	if res.status == http.StatusOK {
		t.Fatalf("模型传输超时必须返回错误而非成功: body=%s", res.raw)
	}
	var startErr uiprotocol.ErrorResponse
	if err := json.Unmarshal(res.raw, &startErr); err != nil || startErr.Error.Code != uiprotocol.CodeTimeout || startErr.Error.Retryable {
		t.Fatalf("模型传输超时必须返回同码非重试 timeout: status=%d body=%s err=%v", res.status, res.raw, err)
	}

	srv.svc.Close()
	srv2 := startPresalesDualServer(t, cfg)
	readArgs.ExpectedBackendInstanceID = srv2.svc.InstanceID()
	timedOut, raw := callPresalesWebOK[uiprotocol.PresalesStartReadOut](t, srv2, uiprotocol.FuncPresalesStartRead, readArgs)
	if timedOut.State != uiprotocol.PresalesStartStateTimeout {
		t.Fatalf("重启后原命令只读状态应为具名 timeout: state=%s raw=%s", timedOut.State, raw)
	}
	if timedOut.ResultID != "" || timedOut.GoalID == "" || timedOut.GoalSpecRevision == 0 {
		t.Fatalf("超时或断连不得冒充完成或返回结果: %+v", timedOut)
	}
	args.ExpectedBackendInstanceID = srv2.svc.InstanceID()
	dupStatus, dupRaw := srv2.callWebRaw(uiprotocol.FuncGoalsStart, args)
	if dupStatus == http.StatusOK {
		t.Fatalf("同号重提不得再次执行: status=%d body=%s", dupStatus, dupRaw)
	}
	var errResp uiprotocol.ErrorResponse
	if err := json.Unmarshal(dupRaw, &errResp); err != nil || errResp.Error.Code != uiprotocol.CodeConflict {
		t.Fatalf("同号重提应返回明确冲突: body=%s err=%v", dupRaw, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("同号重提向模型发出了第二笔请求: calls=%d", calls.Load())
	}

	t.Run("普通 JSON 在派发前登出", func(t *testing.T) {
		staleArgs := args
		staleArgs.CommandID = "start-after-logout"
		var loggedOut atomic.Bool
		setTestGoalStartHook(&goalStartTestHook{beforePresalesRun: func(_, _, _ string) error {
			req, err := http.NewRequest(http.MethodPost, srv2.origin+"/web/logout", strings.NewReader("{}"))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", srv2.origin)
			req.Header.Set(WebCSRFHeader, srv2.csrf)
			req.Header.Set("Cookie", srv2.cookie)
			resp, err := srv2.http.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			loggedOut.Store(resp.StatusCode == http.StatusOK)
			return nil
		}})
		defer setTestGoalStartHook(nil)

		status, errResp, raw := callPresalesWebErr(t, srv2, uiprotocol.FuncGoalsStart, staleArgs)
		if !loggedOut.Load() || status != http.StatusConflict || errResp.Error.Code != uiprotocol.CodeBackendChanged || calls.Load() != 1 {
			t.Fatalf("登出后的普通 JSON 不得派发模型: loggedOut=%v status=%d calls=%d body=%s", loggedOut.Load(), status, calls.Load(), raw)
		}
	})

	t.Run("缺少资源索引时查询不初始化", func(t *testing.T) {
		srv2.pairWeb()
		root := srv2.svc.boardBuiltinsResourceDir()
		if err := os.Rename(root, root+"-saved"); err != nil {
			t.Fatal(err)
		}
		_, errResp, raw := callPresalesWebErr(t, srv2, uiprotocol.FuncPresalesStartRead, readArgs)
		if errResp.Error.Code != uiprotocol.CodeDependencyUnavailable {
			t.Fatalf("缺少既有资源索引应拒绝查询: body=%s", raw)
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("只读查询不得创建资源目录: %v", err)
		}
	})
}

func newPresalesBlockingModelServer(t *testing.T, entered chan<- struct{}, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		select {
		case entered <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
}

func writeJSONFile(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}
