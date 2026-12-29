package l2config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/execution"
)

func TestL2PermissionPolicyConfigNormalization(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	checks := filepath.Join(base, "checks")
	for _, d := range []string{ws, checks} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checks, "check.js"), []byte("process.exit(0)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeYAML := func(name, extra string) string {
		p := filepath.Join(base, name)
		body := strings.Join([]string{
			"version: 1",
			"isolation: docker",
			"network: none",
			extra,
			"profiles: []",
			"workspaces:",
			"  - ref: app",
			"    label: app",
			"    path: " + ws,
			"verifiers:",
			"  - ref: v1",
			"    label: v1",
			"    workspace_ref: app",
			"    argv: [node, /checks/check.js]",
			"    read_root: " + checks,
			"    allowed_paths: [stock.js]",
		}, "\n") + "\n"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. 缺省即为 auto（默认自动放行 + 内置黑名单）。
	cfg, err := Load(writeYAML("default.yaml", ""))
	if err != nil {
		t.Fatalf("default Load failed: %v", err)
	}
	execCfg := cfg.executionConfig(nil)
	if execCfg.PermissionPolicy.EffectiveMode() != execution.PermissionModeAuto {
		t.Fatalf("default mode = %q, want auto", execCfg.PermissionPolicy.EffectiveMode())
	}
	if execCfg.PermissionPolicy.EffectiveBlacklistCount() < 8 {
		t.Fatalf("expected built-in blacklist count >= 8, got %d", execCfg.PermissionPolicy.EffectiveBlacklistCount())
	}

	// 2. yolo / full 别名 + 自定义黑名单。
	cfg, err = Load(writeYAML("yolo.yaml", "l2_permission_mode: yolo\nl2_permission_blacklist:\n  - cmd:curl\n  - tool:delete"))
	if err != nil {
		t.Fatalf("yolo Load failed: %v", err)
	}
	execCfg = cfg.executionConfig(nil)
	if execCfg.PermissionPolicy.EffectiveMode() != execution.PermissionModeAuto {
		t.Fatalf("yolo mode = %q, want auto", execCfg.PermissionPolicy.EffectiveMode())
	}
	if len(execCfg.PermissionPolicy.Blacklist) != 2 {
		t.Fatalf("custom blacklist = %#v, want 2 rules", execCfg.PermissionPolicy.Blacklist)
	}

	// 3. ask 模式。
	cfg, err = Load(writeYAML("ask.yaml", "l2_permission_mode: ask"))
	if err != nil {
		t.Fatalf("ask Load failed: %v", err)
	}
	if cfg.executionConfig(nil).PermissionPolicy.EffectiveMode() != execution.PermissionModeAsk {
		t.Fatalf("ask mode not preserved")
	}

	// 4. 非法模式必须拒绝。
	if _, err := Load(writeYAML("bad.yaml", "l2_permission_mode: allow-everything-no-checks")); err == nil {
		t.Fatalf("expected error for invalid l2_permission_mode")
	}
}
