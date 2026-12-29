package l2config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInitAndOpenDefaultNoImplicitDeadlineLimits(t *testing.T) {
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
	if strings.Contains(string(raw), "deadline_max_seconds: 1800") {
		t.Fatalf("新建配置不得写死 1800 秒上限：\n%s", string(raw))
	}

	cfg, err := Load(res.ConfigPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DeadlineMaxSeconds != 0 {
		t.Fatalf("新建配置默认 DeadlineMaxSeconds 必须为 0，got=%d", cfg.DeadlineMaxSeconds)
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
	if opened.Tasks.MaxDeadlineSeconds != 0 {
		t.Fatalf("默认 Open Tasks.MaxDeadlineSeconds 必须为 0，got=%d", opened.Tasks.MaxDeadlineSeconds)
	}
	if opened.Tasks.DefaultDeadlineSeconds != 0 {
		t.Fatalf("默认 Open Tasks.DefaultDeadlineSeconds 必须为 0（不得私加 900s），got=%d", opened.Tasks.DefaultDeadlineSeconds)
	}
}
