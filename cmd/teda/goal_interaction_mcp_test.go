package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/backend"
	"teda/internal/builtins"
	"teda/internal/interaction"
	"teda/internal/interactionbridge"
	"teda/internal/interactionmcp"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const cmdTestInteractionNativeToken = "cmd-native-tok-012345"

type cmdInteractionSynthDriver struct {
	desc         interaction.DriverDescriptor
	observeCalls atomic.Int32
	executeCalls atomic.Int32
	verifyCalls  atomic.Int32
	cancelCalls  atomic.Int32
}

func newCmdInteractionSynthDriver(id string) *cmdInteractionSynthDriver {
	return &cmdInteractionSynthDriver{
		desc: interaction.DriverDescriptor{
			ID:         id,
			Kind:       interaction.DriverBrowser,
			Version:    "1.0.0",
			InstanceID: "cmd-drv-inst-" + id,
			Title:      "合成测试驱动 " + id,
			Summary:    "隔离合成驱动，不操作真实桌面、浏览器或网络",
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

func (d *cmdInteractionSynthDriver) Descriptor() interaction.DriverDescriptor { return d.desc }

func (d *cmdInteractionSynthDriver) Observe(_ context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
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
			Data:      []byte("CMD_PRIVATE_OBS_BODY"),
			Summary:   "执行前观察",
		},
	}, nil
}

func (d *cmdInteractionSynthDriver) Execute(_ context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	d.executeCalls.Add(1)
	return interaction.ExecuteResult{
		DriverReceiptID: "cmd-drv-" + req.ClaimID,
		Applied:         true,
		Summary:         "合成执行成功",
		Evidence: []interaction.EvidencePayload{{
			Kind:      interaction.EvidenceScreenshot,
			MediaType: "image/png",
			Data:      []byte("\x89PNG\r\n\x1a\nCMD_PRIVATE_SCREENSHOT_PAYLOAD"),
			Summary:   "执行后私有截图",
		}},
	}, nil
}

func (d *cmdInteractionSynthDriver) Verify(_ context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	d.verifyCalls.Add(1)
	return interaction.VerifyResult{
		Verified:        true,
		AppliedObserved: true,
		Summary:         "合成核验通过",
		Assertions: []interaction.AssertionResult{{
			ID:          "cmd-a1",
			Kind:        "control_state",
			ControlID:   req.Control.ControlID,
			Passed:      true,
			Summary:     "控件状态通过",
			EvaluatedAt: time.Now().UTC(),
		}},
	}, nil
}

func (d *cmdInteractionSynthDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	d.cancelCalls.Add(1)
	return interaction.CancelResult{Acknowledged: true, Stopped: true, Detail: "已停止"}, nil
}

func (d *cmdInteractionSynthDriver) totalCalls() int32 {
	return d.observeCalls.Load() + d.executeCalls.Load() + d.verifyCalls.Load() + d.cancelCalls.Load()
}

func buildRealTedaMCPForCmdTest(t *testing.T) string {
	t.Helper()
	name := "teda-mcp"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), name)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", outPath, "../teda-mcp")
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译真实 cmd/teda-mcp 失败: %v\n%s", err, string(out))
	}
	return outPath
}

type cmdRealInteractionBackend struct {
	svc            *backend.Service
	srv            *httptest.Server
	client         *uiclient.Client
	caps           uiprotocol.CapabilitiesOut
	nativeConnPath string
	stateDir       string
	driver         *cmdInteractionSynthDriver
}

func startRealBackendWithNativeConn(t *testing.T, cfg backend.Config, connDir string) *cmdRealInteractionBackend {
	t.Helper()
	svc, err := backend.New(cfg)
	if err != nil {
		t.Fatalf("backend.New 失败: %v", err)
	}
	t.Cleanup(svc.Close)

	srv := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	t.Cleanup(srv.Close)

	connPath := filepath.Join(connDir, "connection.json")
	if err := interactionbridge.WritePrivateJSONFile(connPath, interactionbridge.NativeConnection{
		URL:               srv.URL,
		Token:             cfg.Token,
		BackendInstanceID: svc.InstanceID(),
	}); err != nil {
		t.Fatalf("写入 0600 connection.json 失败: %v", err)
	}

	probe, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: cfg.Token})
	if err != nil {
		t.Fatalf("uiclient.New probe 失败: %v", err)
	}
	var caps uiprotocol.CapabilitiesOut
	if err := probe.Call(context.Background(), uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
		t.Fatalf("capabilities 失败: %v", err)
	}
	pinned, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: cfg.Token, InstanceID: caps.InstanceID})
	if err != nil {
		t.Fatalf("uiclient.New pinned 失败: %v", err)
	}
	return &cmdRealInteractionBackend{
		svc:            svc,
		srv:            srv,
		client:         pinned,
		caps:           caps,
		nativeConnPath: connPath,
		stateDir:       cfg.StateDir,
	}
}

func decodeCmdMCPToolJSON[T any](t *testing.T, res *mcp.CallToolResult) T {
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
		t.Fatalf("解析工具返回 JSON 失败: %v\nraw=%s", err, tc.Text)
	}
	return out
}

func assertCmdProcessDead(t *testing.T, pid int) {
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

// TestGoalInteractionMCPNoDriverInstalledStillAllowsDiscover 验证 T58 要求：
// 未安装任何驱动时，默认只读发现仍可通过真实 teda-mcp stdio 查看说明与驱动缺口。
func TestGoalInteractionMCPNoDriverInstalledStillAllowsDiscover(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	mcpBin := buildRealTedaMCPForCmdTest(t)
	_, root, paths := setupIsolatedGoalEnv(t)
	stateDir := filepath.Join(t.TempDir(), "state")
	tempRoot := filepath.Join(t.TempDir(), "tmp")
	for _, d := range []string{stateDir, tempRoot} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	be := startRealBackendWithNativeConn(t, backend.Config{
		Workspace:      paths.Root,
		WorkspaceID:    paths.WorkspaceID,
		WorkspaceLabel: "no-drv-ws",
		WorkspaceMode:  backend.WorkspaceModeExplicit,
		Token:          cmdTestInteractionNativeToken,
		StateDir:       stateDir,
		Interaction:    &backend.InteractionConfig{},
	}, t.TempDir())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tb, err := be.client.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-nodrv-topic",
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "无驱动主题",
	})
	if err != nil {
		t.Fatal(err)
	}
	gb, err := be.client.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-nodrv-goal",
		Action:    uiprotocol.BoardActionCreateGoal,
		TopicID:   tb.Topics[0].ID,
		Title:     "无驱动说明目标",
		SuiteID:   builtins.SuiteCodingID,
	})
	if err != nil {
		t.Fatal(err)
	}

	host := newGoalEntryHost(be.client, be.caps, root)
	defer func() { _ = host.Close() }()
	host.ConfigureInteractionMCP(GoalInteractionMCPOptions{
		NativeConnectionPath: be.nativeConnPath,
		StateDir:             stateDir,
		Binary:               mcpBin,
		TempRoot:             tempRoot,
		PollInterval:         50 * time.Millisecond,
	})

	sess, err := host.OpenInteractionMCP(ctx, GoalInteractionMCPRequest{GoalID: gb.Goals[0].ID})
	if err != nil {
		t.Fatalf("无驱动只读发现 OpenInteractionMCP 失败: %v", err)
	}
	defer func() { _ = sess.Close(ctx) }()

	tr, err := sess.StdioTransport()
	if err != nil {
		t.Fatal(err)
	}
	cli, err := mcp.NewClient(&mcp.Implementation{Name: "cmd-nodrv", Version: "0.1.0"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	res, err := cli.CallTool(ctx, &mcp.CallToolParams{Name: interactionmcp.ToolDiscover, Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("无驱动 discover 失败: err=%v res=%+v", err, res)
	}
	disc := decodeCmdMCPToolJSON[interactionmcp.DiscoverOutput](t, res)
	if disc.TotalDrivers != 0 || disc.ReadyDrivers != 0 || disc.ProposalEligible || strings.TrimSpace(disc.Instructions) == "" {
		t.Fatalf("无驱动 discover 结果异常: %+v", disc)
	}
	hasGap := slices.ContainsFunc(disc.Gaps, func(g interactionmcp.DiscoveryGap) bool { return g.Code == "no_drivers_installed" })
	if !hasGap {
		t.Fatalf("无驱动时应返回 no_drivers_installed 缺口: %+v", disc.Gaps)
	}
}
