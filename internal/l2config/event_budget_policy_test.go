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

func TestInitAndOpenDefaultNoImplicitEventBudget(t *testing.T) {
	initHome(t)
	root := t.TempDir()
	base := filepath.Join(root, "control")
	demo := filepath.Join(root, "demo")

	res, err := Init(InitOptions{Isolation: IsolationDocker, Base: base, Demo: demo, Profiles: []string{"mcode"}})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	raw, err := os.ReadFile(res.ConfigPath)
	if err != nil {
		t.Fatalf("ReadFile config.yaml: %v", err)
	}
	if strings.Contains(string(raw), "event_budget: 2000") {
		t.Fatalf("新建配置不得写死默认 event_budget: 2000：\n%s", string(raw))
	}

	cfg, err := Load(res.ConfigPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.EventBudget != 0 {
		t.Fatalf("新建配置默认 EventBudget 必须为 0（不设隐含次数限制），got=%d", cfg.EventBudget)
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
	if opened.Tasks.EventBudget != 0 {
		t.Fatalf("默认 Open Tasks.EventBudget 必须为 0，got=%d", opened.Tasks.EventBudget)
	}
}

func TestConfigLoadEventBudgetPolicyAndPreservesUserConfig(t *testing.T) {
	initHome(t)
	writeYAML := func(t *testing.T, budgetLine string) (string, string) {
		t.Helper()
		base := privateDir(t, "base")
		projDir, checkDir := makeSameNameProjectDirs(t, "p", "demo")
		raw := "version: 1\nisolation: docker\n" +
			"workspace:\n  id: ws-event-budget-test\n  label: 测试空间\n" +
			budgetLine +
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
		return p, raw
	}

	t.Run("omitted or zero stays zero without injecting 2000", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			line string
		}{
			{"omitted", ""},
			{"explicit_zero", "event_budget: 0\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, before := writeYAML(t, tc.line)
				cfg, err := Load(p)
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				if cfg.EventBudget != 0 {
					t.Fatalf("want 0, got %d", cfg.EventBudget)
				}
				after, err := os.ReadFile(p)
				if err != nil || string(after) != before {
					t.Fatalf("Load 不得改写已有配置文件")
				}
			})
		}
	})

	t.Run("preserves explicit short, legacy 2000, and >10000 values without mutating user file", func(t *testing.T) {
		for _, want := range []int{1, 10, 499, 2000, 10001, 50000} {
			t.Run(strconv.Itoa(want), func(t *testing.T) {
				p, before := writeYAML(t, "event_budget: "+strconv.Itoa(want)+"\n")
				cfg, err := Load(p)
				if err != nil {
					t.Fatalf("Load(%d): %v", want, err)
				}
				if cfg.EventBudget != want {
					t.Fatalf("显式 event_budget 必须原样保留：got=%d want=%d", cfg.EventBudget, want)
				}
				after, err := os.ReadFile(p)
				if err != nil || string(after) != before {
					t.Fatalf("Load 不得改写用户自定义配置文件")
				}
				opened, err := Open(cfg)
				if err != nil {
					t.Fatalf("Open(%d): %v", want, err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = opened.Close(ctx)
				cancel()
				if opened.Tasks.EventBudget != want {
					t.Fatalf("Open Tasks.EventBudget = %d, want %d", opened.Tasks.EventBudget, want)
				}
			})
		}
	})

	t.Run("rejects negative event_budget", func(t *testing.T) {
		for _, rawVal := range []string{"-1", "-500"} {
			t.Run(rawVal, func(t *testing.T) {
				p, _ := writeYAML(t, "event_budget: "+rawVal+"\n")
				if _, err := Load(p); err == nil {
					t.Fatalf("非法 event_budget=%s 必须被拒绝", rawVal)
				}
			})
		}
	})
}
