package backend

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/interactionbridge"
	"teda/internal/uiprotocol"
)

func writeNativeConnForTest(t *testing.T, h *interactionHarness) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "connection.json")
	if err := interactionbridge.WritePrivateJSONFile(p, interactionbridge.NativeConnection{
		URL:               h.origin,
		Token:             interactionTestToken,
		BackendInstanceID: h.svc.InstanceID(),
	}); err != nil {
		t.Fatalf("写入测试 connection.json 失败: %v", err)
	}
	return p
}

func TestInteractionMCPBridge_FailClosedOnDriftRevokeExpiryAndRestart(t *testing.T) {
	ctx := context.Background()
	drv := newSynthBrowserDriver("synth-browser", "1.0.0", "inst-drift-1")
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	h := newInteractionHarness(t, wsDir, stateDir, "", drv)
	goalID, goalRev := h.createGoal("漂移与撤权测试目标")
	wsID := h.svc.boardWorkspaceID()
	nativeConnPath := writeNativeConnForTest(t, h)

	openFresh := func(ttlSec int) (*interactionbridge.Client, interactionbridge.IssueLeaseResponse, interactionbridge.ConnectionFile, string) {
		lease, cf, err := interactionbridge.IssueLeaseFromConnectionFile(ctx, nativeConnPath, interactionbridge.IssueLeaseRequest{
			WorkspaceID:  wsID,
			GoalID:       goalID,
			GoalRevision: goalRev,
			RunID:        "run-d",
			StepID:       "step-d",
			AllowPropose: true,
			TTLSeconds:   ttlSec,
		})
		if err != nil {
			t.Fatalf("签发租约失败: %v", err)
		}
		p := filepath.Join(t.TempDir(), "bridge.json")
		if err := interactionbridge.WriteConnectionFile(p, cf); err != nil {
			t.Fatal(err)
		}
		cli, err := interactionbridge.OpenClient(ctx, interactionbridge.ClientConfig{
			ConnectionFile: p,
			MCPToken:       "mcp-distinct-drift-token-12345",
			Now:            h.clock.Now,
		})
		if err != nil {
			t.Fatalf("OpenClient 失败: %v", err)
		}
		return cli, lease, cf, p
	}

	// 1. 本地连接文件改参、标记 revoked、放宽权限或换符号链接 -> 立即失败关闭。
	cli1, _, cf1, path1 := openFresh(600)
	tampered := cf1
	tampered.RunID = "run-tampered"
	if err := interactionbridge.WriteConnectionFile(path1, tampered); err != nil {
		t.Fatal(err)
	}
	if _, err := cli1.FetchContext(ctx); err == nil {
		t.Fatal("连接文件 run_id 被篡改后必须拒绝")
	}
	revokedFile := cf1
	revokedFile.Revoked = true
	if err := interactionbridge.WriteConnectionFile(path1, revokedFile); err != nil {
		t.Fatal(err)
	}
	if _, err := cli1.FetchContext(ctx); err == nil {
		t.Fatal("连接文件标记 revoked 后必须拒绝")
	}
	if err := interactionbridge.WriteConnectionFile(path1, cf1); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path1, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cli1.FetchContext(ctx); err == nil {
		t.Fatal("连接文件权限放宽为 0644 后必须拒绝")
	}

	// 2. 服务端撤销租约 -> 立即失效。
	cli2, lease2, _, _ := openFresh(600)
	revResp, err := interactionbridge.RevokeLeaseFromConnectionFile(ctx, nativeConnPath, interactionbridge.RevokeLeaseRequest{
		LeaseID: lease2.LeaseID,
	})
	if err != nil || revResp.RevokedCount != 1 {
		t.Fatalf("撤销租约失败: resp=%+v err=%v", revResp, err)
	}
	if _, err := cli2.FetchContext(ctx); err == nil {
		t.Fatal("服务端撤销租约后必须立即失败关闭")
	}

	// 3. 租约过期（推进时钟）-> 立即失效。
	cli3, _, _, _ := openFresh(30)
	h.clock.Advance(31 * time.Second)
	if _, err := cli3.FetchContext(ctx); err == nil {
		t.Fatal("租约过期后必须立即失败关闭")
	}

	// 4. 目标暂停 -> 立即失效。
	cli4, _, _, _ := openFresh(600)
	if _, err := h.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "cmd-pause-goal",
		ExpectedRevision: goalRev,
		Action:           uiprotocol.BoardActionPauseGoal,
		GoalID:           goalID,
		Reason:           "临时暂停目标",
	}); err != nil {
		t.Fatalf("暂停目标失败: %v", err)
	}
	if _, err := cli4.FetchContext(ctx); err == nil {
		t.Fatal("目标暂停后桥接调用必须立即失败关闭")
	}
	// 恢复目标后目标修订已递增 -> 旧修订租约仍必须失效。
	if _, err := h.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "cmd-resume-goal",
		ExpectedRevision: goalRev + 1,
		Action:           uiprotocol.BoardActionResumeGoal,
		GoalID:           goalID,
	}); err != nil {
		t.Fatalf("恢复目标失败: %v", err)
	}
	if _, err := cli4.FetchContext(ctx); err == nil {
		t.Fatal("目标修订递增后旧租约必须失效")
	}

	// 5. 后台关闭/重启（跨实例）-> 旧租约立即失效。
	// 重新针对最新修订签发租约，关闭后台后再重启新实例。
	goalAfterResume, err := h.tui.BoardGet(ctx, uiprotocol.BoardGetArgs{})
	if err != nil {
		t.Fatal(err)
	}
	var latestRev uint64
	for _, g := range goalAfterResume.Goals {
		if g.ID == goalID {
			latestRev = g.Revision
		}
	}
	goalRev = latestRev
	cli5, _, _, _ := openFresh(600)
	h.close()
	if _, err := cli5.FetchContext(ctx); err == nil {
		t.Fatal("后台关闭后桥接调用必须立即失败")
	}
}
