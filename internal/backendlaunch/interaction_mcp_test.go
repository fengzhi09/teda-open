package backendlaunch

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/backend"
	"teda/internal/builtins"
	"teda/internal/interaction"
	"teda/internal/interactionbridge"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const testInteractionNativeToken = "bl-native-tok-012345"

type testLaunchSynthDriver struct {
	desc         interaction.DriverDescriptor
	observeCalls atomic.Int32
	executeCalls atomic.Int32
	verifyCalls  atomic.Int32
	cancelCalls  atomic.Int32
}

func newTestLaunchSynthDriver(id string) *testLaunchSynthDriver {
	return &testLaunchSynthDriver{
		desc: interaction.DriverDescriptor{
			ID:         id,
			Kind:       interaction.DriverBrowser,
			Version:    "1.0.0",
			InstanceID: "drv-inst-" + id,
			Title:      "合成浏览器驱动 " + id,
			Summary:    "仅用于隔离测试，不触碰真实桌面或网络",
			Actions: []interaction.ActionKind{
				interaction.ActionRead,
				interaction.ActionScreenshot,
				interaction.ActionClick,
				interaction.ActionInput,
				interaction.ActionNavigate,
				interaction.ActionVerify,
			},
			Scopes: []interaction.Scope{
				interaction.ScopeObserve,
				interaction.ScopeScreenshot,
				interaction.ScopeInteract,
			},
		},
	}
}

func (d *testLaunchSynthDriver) Descriptor() interaction.DriverDescriptor { return d.desc }

func (d *testLaunchSynthDriver) Observe(_ context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	d.observeCalls.Add(1)
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		CurrentTarget:  req.Target,
		CurrentControl: req.Control,
		Summary:        "合成前置观察一致",
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "text/plain; charset=utf-8",
			Data:      []byte("BL_PRIVATE_OBS_SECRET"),
			Summary:   "执行前观察",
		},
	}, nil
}

func (d *testLaunchSynthDriver) Execute(_ context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	d.executeCalls.Add(1)
	return interaction.ExecuteResult{
		DriverReceiptID: "bl-drv-" + req.ClaimID,
		Applied:         true,
		Summary:         "合成执行完成",
		Evidence: []interaction.EvidencePayload{{
			Kind:      interaction.EvidenceScreenshot,
			MediaType: "image/png",
			Data:      []byte("\x89PNG\r\n\x1a\nBL_PRIVATE_SCREENSHOT_SECRET"),
			Summary:   "执行后私有截图",
		}},
	}, nil
}

func (d *testLaunchSynthDriver) Verify(_ context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	d.verifyCalls.Add(1)
	return interaction.VerifyResult{
		Verified:        true,
		AppliedObserved: true,
		Summary:         "合成核验通过",
		Assertions: []interaction.AssertionResult{{
			ID:          "a1",
			Kind:        "control_state",
			ControlID:   req.Control.ControlID,
			Passed:      true,
			Summary:     "状态一致",
			EvaluatedAt: time.Now().UTC(),
		}},
	}, nil
}

func (d *testLaunchSynthDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	d.cancelCalls.Add(1)
	return interaction.CancelResult{Acknowledged: true, Stopped: true, Detail: "已停止"}, nil
}

func (d *testLaunchSynthDriver) totalCalls() int32 {
	return d.observeCalls.Load() + d.executeCalls.Load() + d.verifyCalls.Load() + d.cancelCalls.Load()
}

type realInteractionTestEnv struct {
	svc            *backend.Service
	srv            *httptest.Server
	client         *uiclient.Client
	wsDir          string
	wsID           string
	stateDir       string
	nativeConnPath string
	tempRoot       string
	binPath        string
	driver         *testLaunchSynthDriver
	goal           uiprotocol.BoardGoal
}

func buildRealTedaMCPForBackendLaunch(t *testing.T) string {
	t.Helper()
	name := "teda-mcp"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), name)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", outPath, "../../cmd/teda-mcp")
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译真实 cmd/teda-mcp 失败: %v\n%s", err, string(out))
	}
	return outPath
}

func newRealInteractionTestEnv(t *testing.T, withDriver bool) *realInteractionTestEnv {
	t.Helper()
	base := t.TempDir()
	wsDir := filepath.Join(base, "workspace")
	stateDir := filepath.Join(base, "state")
	tempRoot := filepath.Join(base, "imcp-tmp")
	for _, dir := range []string{wsDir, stateDir, tempRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	wsID, err := WorkspaceID(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	var drv *testLaunchSynthDriver
	var drivers []interaction.Driver
	if withDriver {
		drv = newTestLaunchSynthDriver("synth-browser")
		drivers = append(drivers, drv)
	}

	svc, err := backend.New(backend.Config{
		Workspace:          wsDir,
		WorkspaceID:        wsID,
		WorkspaceLabel:     "bl-synth-ws",
		WorkspaceMode:      backend.WorkspaceModeExplicit,
		Token:              testInteractionNativeToken,
		StateDir:           stateDir,
		InteractionDrivers: drivers,
		Interaction:        &backend.InteractionConfig{},
	})
	if err != nil {
		t.Fatalf("backend.New 失败: %v", err)
	}
	t.Cleanup(svc.Close)

	srv := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	t.Cleanup(srv.Close)

	nativeConnPath := filepath.Join(base, "connection.json")
	if err := interactionbridge.WritePrivateJSONFile(nativeConnPath, interactionbridge.NativeConnection{
		URL:               srv.URL,
		Token:             testInteractionNativeToken,
		BackendInstanceID: svc.InstanceID(),
	}); err != nil {
		t.Fatal(err)
	}

	cli, err := uiclient.New(uiclient.Config{
		URL:        srv.URL,
		Token:      testInteractionNativeToken,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	topicBoard, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-bl-topic-1",
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "B14 启动器联测主题",
	})
	if err != nil {
		t.Fatalf("创建主题失败: %v", err)
	}
	goalBoard, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-bl-goal-1",
		Action:    uiprotocol.BoardActionCreateGoal,
		TopicID:   topicBoard.Topics[0].ID,
		Title:     "B14 合成目标",
		SuiteID:   builtins.SuiteCodingID,
	})
	if err != nil {
		t.Fatalf("创建目标失败: %v", err)
	}

	return &realInteractionTestEnv{
		svc:            svc,
		srv:            srv,
		client:         cli,
		wsDir:          wsDir,
		wsID:           wsID,
		stateDir:       stateDir,
		nativeConnPath: nativeConnPath,
		tempRoot:       tempRoot,
		binPath:        buildRealTedaMCPForBackendLaunch(t),
		driver:         drv,
		goal:           goalBoard.Goals[0],
	}
}

func decodeMCPToolResult[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("工具返回为空: %+v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("期望 TextContent，实际 %T", res.Content[0])
	}
	var out T
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("解析工具输出 JSON 失败: %v\nraw=%s", err, tc.Text)
	}
	return out
}

func assertProcessExited(t *testing.T, pid int) {
	t.Helper()
	if pid <= 0 || runtime.GOOS == "windows" {
		return
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	if err := proc.Signal(syscall.Signal(0)); err == nil {
		t.Fatalf("预期特定子进程 PID=%d 已退出，但仍存活", pid)
	}
}

// TestLaunchInteractionMCPLifecycleCancelAndChildExitCleanup 验证父上下文取消与子进程异常退出都会自动撤租约、停子进程并清临时凭据。
func TestLaunchInteractionMCPLifecycleCancelAndChildExitCleanup(t *testing.T) {
	env := newRealInteractionTestEnv(t, true)
	ctx := context.Background()

	// Case A: 父上下文取消。
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	sessA, err := LaunchInteractionMCP(ctx, InteractionMCPOptions{
		NativeConnectionPath:      env.nativeConnPath,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		WorkspaceDir:              env.wsDir,
		WorkspaceID:               env.wsID,
		StateDir:                  env.stateDir,
		GoalID:                    env.goal.ID,
		GoalRevision:              env.goal.Revision,
		SuiteID:                   builtins.SuiteCodingID,
		SuiteRevision:             "1",
		Binary:                    env.binPath,
		TempRoot:                  env.tempRoot,
		LifecycleContext:          lifeCtx,
	})
	if err != nil {
		t.Fatalf("启动 Case A 失败: %v", err)
	}
	snapA := sessA.Snapshot()
	lifeCancel()
	select {
	case <-sessA.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("父上下文取消后未在期限内完成清理")
	}
	if sessA.CloseReason() != "parent_context_canceled" {
		t.Fatalf("关闭原因不符: %q", sessA.CloseReason())
	}
	assertProcessExited(t, snapA.StdioPID)
	if _, err := os.Stat(snapA.TempDir); !os.IsNotExist(err) {
		t.Fatalf("父上下文取消后未删除临时目录: %s", snapA.TempDir)
	}
	if left := env.svc.RevokeInteractionMCPBridgeGoal(env.goal.ID); left != 0 {
		t.Fatalf("父上下文取消后仍残留租约 %d", left)
	}

	// Case B: 子进程异常退出 -> 自动撤销租约并删除临时凭据目录。
	sessB, err := LaunchInteractionMCP(ctx, InteractionMCPOptions{
		NativeConnectionPath:      env.nativeConnPath,
		ExpectedBackendInstanceID: env.svc.InstanceID(),
		WorkspaceDir:              env.wsDir,
		WorkspaceID:               env.wsID,
		StateDir:                  env.stateDir,
		GoalID:                    env.goal.ID,
		GoalRevision:              env.goal.Revision,
		SuiteID:                   builtins.SuiteCodingID,
		SuiteRevision:             "1",
		Transport:                 InteractionMCPTransportHTTP,
		Binary:                    env.binPath,
		TempRoot:                  env.tempRoot,
	})
	if err != nil {
		t.Fatalf("启动 Case B 失败: %v", err)
	}
	snapB := sessB.Snapshot()
	if err := sessB.httpChild.cmd.Process.Kill(); err != nil {
		t.Fatalf("模拟子进程异常终止失败: %v", err)
	}
	select {
	case <-sessB.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("子进程异常退出后未自动撤销租约与清理临时目录")
	}
	if sessB.CloseReason() != "child_exited" {
		t.Fatalf("子进程退出关闭原因不符: %q", sessB.CloseReason())
	}
	if _, err := os.Stat(snapB.TempDir); !os.IsNotExist(err) {
		t.Fatalf("子进程退出后未删除临时目录: %s", snapB.TempDir)
	}
	if left := env.svc.RevokeInteractionMCPBridgeGoal(env.goal.ID); left != 0 {
		t.Fatalf("子进程退出后仍残留租约 %d", left)
	}
}
