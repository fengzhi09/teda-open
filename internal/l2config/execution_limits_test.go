package l2config

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// writeLimitsConfig 写入一份最小可装配配置，extra 追加执行层限额键。
func writeLimitsConfig(t *testing.T, extra string) string {
	t.Helper()
	initHome(t)
	base := privateDir(t, "base")
	projDir, checkDir := makeSameNameProjectDirs(t, "p", "demo")
	raw := "version: 1\nisolation: docker\n" +
		"workspace:\n  id: ws-execution-limits\n  label: 测试空间\n" +
		extra +
		"profiles:\n" +
		"  - ref: mcode-test\n    agent: mcode\n    label: mcode\n    model: synth\n    model_ref: synth\n    provider: prov\n" +
		"workspaces:\n" +
		"  - ref: ws-a\n    label: demo\n    path: " + strconv.Quote(projDir) + "\n    verifier_refs: [ver-a]\n" +
		"verifiers:\n" +
		"  - ref: ver-a\n    label: 验收\n    workspace_ref: ws-a\n    argv: [node, /checks/check.js]\n    read_root: " + strconv.Quote(checkDir) + "\n    allowed_paths: [stock.js]\n"
	p := filepath.Join(base, configFile)
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExecutionLimitsLoadAndProjectToExecutorConfig(t *testing.T) {
	p := writeLimitsConfig(t, ""+
		"acp_frame_limit: 2048\n"+
		"acp_total_byte_limit: 8388608\n"+
		"acp_notification_text_limit: 2097152\n"+
		"acp_event_text_limit: 8192\n"+
		"max_observed_subagents: 128\n"+
		"permission_timeout_seconds: 900\n"+
		"handshake_timeout_seconds: 45\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ACPFrameLimit != 2048 || cfg.ACPTotalByteLimit != 8388608 || cfg.ACPNotificationTextLimit != 2097152 ||
		cfg.ACPEventTextLimit != 8192 || cfg.MaxObservedSubagents != 128 ||
		cfg.PermissionTimeoutSeconds != 900 || cfg.HandshakeTimeoutSeconds != 45 {
		t.Fatalf("limits not preserved: %+v", cfg)
	}
	execCfg := cfg.executionConfig(nil)
	if execCfg.FrameLimit != 2048 || execCfg.TotalByteLimit != 8388608 ||
		execCfg.NotificationTextLimit != 2097152 || execCfg.EventTextLimit != 8192 ||
		execCfg.MaxObservedSubagents != 128 || execCfg.PermissionTimeout != 900*time.Second ||
		execCfg.HandshakeTimeout != 45*time.Second {
		t.Fatalf("executionConfig projection = %+v", execCfg)
	}
	if cfg.permissionTimeout() != 900*time.Second {
		t.Fatalf("permissionTimeout = %s, want 15m", cfg.permissionTimeout())
	}
	if execCfg.CredentialResolver != nil {
		t.Fatal("executionConfig must not invent a credential resolver")
	}
}

func TestExecutionLimitsDefaultWhenOmittedOrZero(t *testing.T) {
	for _, extra := range []string{"", "acp_frame_limit: 0\nacp_total_byte_limit: 0\nmax_observed_subagents: 0\npermission_timeout_seconds: 0\n"} {
		cfg, err := Load(writeLimitsConfig(t, extra))
		if err != nil {
			t.Fatalf("Load(%q): %v", extra, err)
		}
		execCfg := cfg.executionConfig(nil)
		if execCfg.FrameLimit != defaultACPFrameLimit || execCfg.TotalByteLimit != defaultACPTotalByteLimit ||
			execCfg.NotificationTextLimit != defaultACPNotificationTextLimit || execCfg.EventTextLimit != defaultACPEventTextLimit ||
			execCfg.MaxObservedSubagents != defaultMaxObservedSubagents ||
			execCfg.PermissionTimeout != time.Duration(defaultPermissionTimeoutSeconds)*time.Second ||
			execCfg.HandshakeTimeout != time.Duration(defaultHandshakeTimeoutSeconds)*time.Second {
			t.Fatalf("defaults not applied for %q: %+v", extra, execCfg)
		}
		if cfg.permissionTimeout() != 0 {
			t.Fatalf("omitted permission timeout must keep taskruntime default, got %s", cfg.permissionTimeout())
		}
	}
}

func TestExecutionLimitsRejectNegativeOverflowAndMemoryRisk(t *testing.T) {
	cases := []struct{ key, raw string }{
		{"acp_frame_limit", "-1"},
		{"acp_frame_limit", "67108865"},
		{"acp_total_byte_limit", "-1"},
		{"acp_total_byte_limit", "1099511627777"},
		{"acp_notification_text_limit", "-1"},
		{"acp_notification_text_limit", "1073741825"},
		{"acp_event_text_limit", "-1"},
		{"acp_event_text_limit", "16777217"},
		{"max_observed_subagents", "-1"},
		{"max_observed_subagents", "4097"},
		{"permission_timeout_seconds", "-1"},
		{"permission_timeout_seconds", "9223372037"},
		{"handshake_timeout_seconds", "-1"},
		{"handshake_timeout_seconds", "9223372037"},
	}
	for _, tc := range cases {
		t.Run(tc.key+"="+tc.raw, func(t *testing.T) {
			p := writeLimitsConfig(t, tc.key+": "+tc.raw+"\n")
			_, err := Load(p)
			if err == nil {
				t.Fatalf("invalid %s=%s must be rejected", tc.key, tc.raw)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("error must name the adjustable key %s: %v", tc.key, err)
			}
		})
	}
}

func TestExecutionLimitsOpenWiresPermissionTimeoutAndEventText(t *testing.T) {
	cfg, err := Load(writeLimitsConfig(t, "permission_timeout_seconds: 7\nacp_event_text_limit: 3000\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	opened, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = opened.Close(ctx)
	}()
	if opened.Config.PermissionTimeoutSeconds != 7 || opened.Config.ACPEventTextLimit != 3000 {
		t.Fatalf("opened config lost limits: %+v", opened.Config)
	}
}
