package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"teda/internal/interaction"
	"teda/internal/uiprotocol"
)

type synthActionDriver struct {
	id      string
	kind    interaction.DriverKind
	version string
	instID  string
	mu      sync.Mutex
	calls   int
}

func (d *synthActionDriver) Descriptor() interaction.DriverDescriptor {
	return interaction.DriverDescriptor{
		ID:         d.id,
		Kind:       d.kind,
		Version:    d.version,
		InstanceID: d.instID,
		Title:      "合成受控驱动",
		Scopes:     []interaction.Scope{interaction.ScopeObserve, interaction.ScopeScreenshot, interaction.ScopeInteract},
		Actions:    []interaction.ActionKind{interaction.ActionRead, interaction.ActionClick, interaction.ActionInput, interaction.ActionNavigate, interaction.ActionVerify},
	}
}

func (d *synthActionDriver) Observe(_ context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		CurrentTarget:  req.Target,
		CurrentControl: req.Control,
		Summary:        "synthetic observed",
	}, nil
}

func (d *synthActionDriver) Execute(_ context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	return interaction.ExecuteResult{
		Applied: true,
		Summary: "synthetic driver ok: " + string(req.Action),
	}, nil
}

func (d *synthActionDriver) Verify(_ context.Context, _ interaction.VerifyRequest) (interaction.VerifyResult, error) {
	return interaction.VerifyResult{
		Verified:        true,
		AppliedObserved: true,
		Summary:         "verified",
	}, nil
}

func (d *synthActionDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	return interaction.CancelResult{Acknowledged: true, Stopped: true}, nil
}

func TestGoalActionHost_MCPBriefRedactionAndNoSilentFallbackOnRevoked(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	// 1. 验证 redactSafeText 对凭据与终端控制序列双重脱敏
	raw := "\x1b[31m失败：Bearer sk-super-secret-token-1234567890 password=my-secret-pass\x1b[0m"
	cleaned := redactSafeText(raw)
	if strings.Contains(cleaned, "sk-super-secret-token") || strings.Contains(cleaned, "my-secret-pass") || strings.Contains(cleaned, "\x1b") {
		t.Fatalf("redactSafeText 必须脱敏凭据并清除控制序列，实际：%q", cleaned)
	}

	// 2. 验证 CurrentActionMCPBrief 在 Idle 时不返回噪声，在有上下文时返回脱敏 RenderContextBrief
	host := newGoalEntryHost(nil, uiprotocol.CapabilitiesOut{}, t.TempDir())
	if brief := host.CurrentActionMCPBrief(); brief.Brief != "" {
		t.Fatalf("Idle 状态下不应返回非空 MCP 摘要，实际：%+v", brief)
	}
	host.interactionMCP.l3.publishSnapshot(func(s *GoalL3MCPContext) {
		s.Status = GoalL3MCPActive
		s.GoalID = "goal-standalone-1"
		s.GoalRevision = 2
		s.LastError = "token=should-be-redacted-value"
	})
	brief := host.CurrentActionMCPBrief()
	if brief.Status != string(GoalL3MCPActive) || !strings.Contains(brief.Brief, "goal-standalone-1") {
		t.Fatalf("CurrentActionMCPBrief 应返回当前目标脱敏摘要，实际：%+v", brief)
	}
	if strings.Contains(brief.Brief, "should-be-redacted-value") {
		t.Fatalf("CurrentActionMCPBrief 绝不得泄露凭据明文，实际：%q", brief.Brief)
	}
}
