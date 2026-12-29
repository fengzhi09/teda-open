package backend

import (
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

func TestBackendL3ConfigErrorAndFixedAdviserCapabilities(t *testing.T) {
	t.Run("explicit_l3_config_error_exposed_without_secret", func(t *testing.T) {
		ws := t.TempDir()
		svc, err := New(Config{
			Workspace:          ws,
			Token:              "test-token-123456",
			StateDir:           t.TempDir(),
			BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
			ChatGoalAdviser:    true,
			L3:                 &l3model.Config{Mode: l3model.ModeDefault},
		})
		if err != nil {
			t.Fatalf("New service failed: %v", err)
		}
		defer svc.Close()

		svc.SetL3ConfigError("l3model: L3 配置文件 JSON 格式无效\x1b[31m")
		caps := svc.chatCapabilities()
		if caps.L3 == nil || caps.L3.Mode != uiprotocol.ChatL3ModeError || !strings.Contains(caps.L3.Error, "JSON 格式无效") {
			t.Fatalf("expected L3 error capability, got %+v", caps.L3)
		}
		if strings.Contains(caps.L3.Error, "\x1b") {
			t.Fatalf("control chars not sanitized in L3.Error: %q", caps.L3.Error)
		}
		var foundErrAgent bool
		for _, a := range caps.Agents {
			if a.Ref == uiprotocol.ChatAgentRefL3Model {
				foundErrAgent = true
				if a.Available || !strings.Contains(a.UnavailableReason, "JSON 格式无效") {
					t.Fatalf("expected unavailable l3-model error entry, got %+v", a)
				}
			}
		}
		if !foundErrAgent {
			t.Fatalf("expected l3-model error entry in Agents: %+v", caps.Agents)
		}
	})

	t.Run("fixed_adviser_unregistered_agent_reports_error", func(t *testing.T) {
		ws := t.TempDir()
		svc, err := New(Config{
			Workspace:          ws,
			Token:              "test-token-123456",
			StateDir:           t.TempDir(),
			BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
			ChatGoalAdviser:    true,
			L3: &l3model.Config{
				Mode: l3model.ModeFixedAdviser,
				Adviser: l3model.AdviserConfig{
					AgentRef: "unknown-adviser",
					Model:    "gpt-5.4-exact",
				},
			},
		})
		if err != nil {
			t.Fatalf("New service failed: %v", err)
		}
		defer svc.Close()

		caps := svc.chatCapabilities()
		if caps.L3 == nil || caps.L3.Mode != l3model.ModeFixedAdviser || caps.L3.AdviserAgent != "unknown-adviser" || caps.L3.Model != "gpt-5.4-exact" {
			t.Fatalf("unexpected fixed_adviser capability: %+v", caps.L3)
		}
		if caps.L3.Error == "" || !strings.Contains(caps.L3.Error, "未在后台登记") {
			t.Fatalf("expected unregistered fixed_adviser error, got %+v", caps.L3)
		}
	})
}
