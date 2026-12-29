package uiclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/backend"
	"teda/internal/sessioncatalog"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const token = "0123456789abcdef"

// sessionStub 是不提供任何会话的合成来源，测试不读取本机真实会话。
type sessionStub struct{}

func (sessionStub) Name() string { return "stub" }
func (sessionStub) Note() string { return "合成来源" }
func (sessionStub) List(context.Context, string) ([]sessioncatalog.Entry, error) {
	return nil, errors.New("合成来源不可用")
}

func TestRealBackendHandshakeListOpenRelease(t *testing.T) {
	ws := t.TempDir()
	sessionPath := filepath.Join(ws, "synthetic.jsonl")
	lines := []string{
		`{"type":"session_meta","payload":{"id":"s-1","cwd":"/tmp"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"shell","call_id":"c-1","arguments":"echo hi"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"c-1","output":"Process exited with code 0"}}`,
	}
	if err := os.WriteFile(sessionPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc, err := backend.New(backend.Config{
		Workspace:  ws,
		AllowFiles: []string{sessionPath},
		Token:      token,
		Providers:  []sessioncatalog.Provider{sessionStub{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	t.Cleanup(func() {
		server.Close()
		svc.Close()
	})
	ctx := context.Background()

	// 手工连接先用 Capabilities 握手取得实例标识，再按它固定；握手本身不改变客户端。
	handshake, err := uiclient.New(uiclient.Config{URL: server.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	var caps uiprotocol.CapabilitiesOut
	if err := handshake.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
		t.Fatal(err)
	}
	if caps.InstanceID != svc.InstanceID() || handshake.InstanceID() != "" {
		t.Fatalf("握手实例不符或被隐式固定：%+v %q", caps.Base, handshake.InstanceID())
	}

	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: token, InstanceID: caps.InstanceID})
	if err != nil {
		t.Fatal(err)
	}
	var list uiprotocol.SourcesListOut
	if err := client.Call(ctx, uiprotocol.FuncSourcesList, uiprotocol.SourcesListArgs{Resource: uiprotocol.ResourceSession}, &list); err != nil {
		t.Fatal(err)
	}
	var opened uiprotocol.SessionOpenOut
	for _, item := range list.Items {
		if !item.Openable {
			continue
		}
		if err := client.Call(ctx, uiprotocol.FuncSessionOpen, uiprotocol.SessionOpenArgs{SourceRef: item.SourceRef}, &opened); err != nil {
			t.Fatalf("打开 %s 失败：%v", item.SourceRef, err)
		}
		break
	}
	if opened.SnapshotRef == "" || opened.Lines != len(lines) || opened.InstanceID != caps.InstanceID {
		t.Fatalf("打开结果不符：%+v", opened.Base)
	}
	var timeline uiprotocol.SessionTimelineOut
	if err := client.Call(ctx, uiprotocol.FuncSessionTimeline, uiprotocol.SessionTimelineArgs{SnapshotRef: opened.SnapshotRef, Limit: 50}, &timeline); err != nil {
		t.Fatal(err)
	}
	if len(timeline.Page.Entries) == 0 {
		t.Fatal("时间线为空")
	}
	var released uiprotocol.SessionReleaseOut
	if err := client.Call(ctx, uiprotocol.FuncSessionRelease, uiprotocol.SessionReleaseArgs{SnapshotRef: opened.SnapshotRef}, &released); err != nil {
		t.Fatal(err)
	}
	if released.Status != "released" {
		t.Fatalf("释放状态不符：%s", released.Status)
	}

	// 错误凭据得到 401 且 request_id 为空：这是错误，不得当作链路成功。
	wrongToken, _ := uiclient.New(uiclient.Config{URL: server.URL, Token: "wrong-token-000000"})
	var ignored uiprotocol.CapabilitiesOut
	err = wrongToken.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &ignored)
	var uerr *uiclient.Error
	if !errors.As(err, &uerr) || uerr.Code != uiprotocol.CodeUnauthenticated || uerr.Status != http.StatusUnauthorized || ignored.InstanceID != "" {
		t.Fatalf("401 未被判定为错误：%v", err)
	}

	// 固定了错误实例时，成功响应也被拒绝。
	wrongPin, _ := uiclient.New(uiclient.Config{URL: server.URL, Token: token, InstanceID: "b-other"})
	err = wrongPin.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &ignored)
	if !errors.As(err, &uerr) || uerr.Code != uiprotocol.CodeBackendChanged || ignored.InstanceID != "" {
		t.Fatalf("实例不符未被拒绝：%v", err)
	}
}

// 本客户端带 Teda-UI-Revision: 2：预算读取与看板的成功响应都能被严格解码；
// 同一后台对不带协商头的请求拒绝预算函数。
func TestRealBackendBudgetAndBoardWithCurrentRevision(t *testing.T) {
	svc, err := backend.New(backend.Config{
		Workspace:          t.TempDir(),
		Token:              token,
		StateDir:           t.TempDir(),
		BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	t.Cleanup(func() {
		server.Close()
		svc.Close()
	})
	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: token, InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	var settings uiprotocol.BudgetOut
	if err := client.Call(ctx, uiprotocol.FuncBudgetGet, uiprotocol.BudgetGetArgs{}, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.InstanceID != svc.InstanceID() || settings.Settings.Revision != 0 {
		t.Fatalf("预算读取不符：%+v", settings)
	}
	board, err := client.BoardApply(ctx, uiprotocol.BoardApplyArgs{CommandID: "cmd-topic", Action: uiprotocol.BoardActionCreateTopic, Title: "当前视图议题"})
	if err != nil || len(board.Topics) != 1 || board.InstanceID != svc.InstanceID() {
		t.Fatalf("看板写入失败：out=%+v err=%v", board, err)
	}

	body := `{"func_name":"` + uiprotocol.FuncBudgetGet + `","func_auth":"` + token + `","func_args":{"api_version":"1","request_id":"r-legacy"}}`
	resp, err := http.Post(server.URL+"/api/func_routes", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var problem uiprotocol.ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&problem); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest || problem.Error.Code != uiprotocol.CodeVersionUnsupported {
		t.Fatalf("不带协商头的预算读取应被拒绝：status=%d code=%s", resp.StatusCode, problem.Error.Code)
	}
}
