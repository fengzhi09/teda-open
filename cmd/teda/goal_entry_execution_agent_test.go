package main

import (
	"context"
	"strings"
	"testing"

	"teda/internal/l2config"
	"teda/internal/uiprotocol"
)

func TestGoalEntryHostExecutionAgentRememberConfirmedPlanSource(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	_, root, _ := setupIsolatedGoalEnv(t)
	entry := newGoalEntryHost(nil, uiprotocol.CapabilitiesOut{}, root)
	entry.enableExecutionAgentPersistence()

	entry.rememberConfirmedExecutionAgent(uiprotocol.ChatAgentRefCodex)
	choice, ok, err := l2config.LoadExecutionAgentChoice(root)
	if err != nil || !ok || choice.Agent != uiprotocol.ChatAgentRefCodex || choice.Source != l2config.ExecutionAgentSourceConfirmed {
		t.Fatalf("确认方案后应记住执行器：ok=%v err=%v choice=%+v", ok, err, choice)
	}
	if entry.SelectedExecutionAgent() != uiprotocol.ChatAgentRefCodex || entry.ExecutionAgentSource() != l2ProfileSourceConfirmed {
		t.Fatalf("确认后内存状态异常：agent=%q source=%q", entry.SelectedExecutionAgent(), entry.ExecutionAgentSource())
	}

	// 已有明确选择时，确认方案不得覆盖来源。
	if err := entry.SelectExecutionAgent(uiprotocol.ChatAgentRefMcode); err != nil {
		t.Fatalf("SelectExecutionAgent(mcode): %v", err)
	}
	entry.rememberConfirmedExecutionAgent(uiprotocol.ChatAgentRefPi)
	if entry.SelectedExecutionAgent() != uiprotocol.ChatAgentRefMcode || entry.ExecutionAgentSource() != l2ProfileSourceSession {
		t.Fatalf("不得覆盖明确选择：agent=%q source=%q", entry.SelectedExecutionAgent(), entry.ExecutionAgentSource())
	}
}

func TestGoalEntryHostExecutionAgentNeverReplacesUnavailableSelection(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	root := t.TempDir()
	const instID = "inst-l3-unavailable"
	caps, preview, offer := makeRegisteredGoalFixture(t, root, instID, uiprotocol.ChatAgentRefL3Model)
	caps.Chat.Agents = append(caps.Chat.Agents, uiprotocol.ChatAgent{
		Ref: uiprotocol.ChatAgentRefL3Model, Label: "独立推理模型", Available: true, DefaultModel: "reasoner-v2",
	})
	caps.Chat.L3 = &uiprotocol.ChatL3Capability{Mode: uiprotocol.ChatL3ModeIndependent, Model: "reasoner-v2"}
	preview.Execution.Profiles = []uiprotocol.TaskProfileOut{
		{Ref: "prof-mcode", Label: "mcode 档位", Agent: "mcode", Model: "mcode-model", ModelRef: "mcode/mcode-model", Available: true},
		{Ref: "prof-codex", Label: "codex 档位", Agent: "codex", Model: "gpt-5.3-codex", ModelRef: "openai/gpt-5.3-codex", Available: false, UnavailableReason: "本机未配置 codex"},
	}

	mock := newGoalEntryMockServer(t, instID)
	mock.capsFunc = func() uiprotocol.CapabilitiesOut { return caps }
	mock.chatGetFunc = func(args uiprotocol.ChatGetArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
		cp := offer
		return uiprotocol.ChatOut{ConversationRef: args.ConversationRef, AgentRef: uiprotocol.ChatAgentRefL3Model, Stage: "idle", GoalOffer: &cp}, nil
	}
	mock.previewFunc = func(uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		return preview, nil
	}

	entry := newGoalEntryHost(mock.client(t, instID), caps, root)
	defer func() { _ = entry.Close() }()
	if err := entry.SelectExecutionAgent(uiprotocol.ChatAgentRefCodex); err != nil {
		t.Fatalf("SelectExecutionAgent(codex): %v", err)
	}
	plan, err := entry.Plan(context.Background(), offer)
	if err != nil {
		t.Fatalf("Plan with unavailable selected codex: %v", err)
	}
	if plan.Ready {
		t.Fatalf("已选但不可用的档位不得静默替换为其他可用档位：ready=%v gaps=%v", plan.Ready, plan.Gaps)
	}
	gaps := strings.Join(plan.Gaps, "\n")
	if !strings.Contains(gaps, "codex") || !strings.Contains(gaps, "不可用") {
		t.Fatalf("缺口应明确指出所选 codex 不可用：%v", plan.Gaps)
	}
	if plan.StartArgs.ProfileRef == "prof-mcode" {
		t.Fatalf("不得偷偷改用 mcode 档位：%+v", plan.StartArgs)
	}
}

func TestGoalEntryHostExecutionAgentStartRejectsStalePreview(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	root := t.TempDir()
	const instID = "inst-l3-stale-preview"
	caps, preview, offer := makeRegisteredGoalFixture(t, root, instID, uiprotocol.ChatAgentRefL3Model)
	caps.Chat.Agents = append(caps.Chat.Agents, uiprotocol.ChatAgent{
		Ref: uiprotocol.ChatAgentRefL3Model, Label: "独立推理模型", Available: true, DefaultModel: "reasoner-v2",
	})
	caps.Chat.L3 = &uiprotocol.ChatL3Capability{Mode: uiprotocol.ChatL3ModeIndependent, Model: "reasoner-v2"}

	mock := newGoalEntryMockServer(t, instID)
	mock.capsFunc = func() uiprotocol.CapabilitiesOut { return caps }
	mock.chatGetFunc = func(args uiprotocol.ChatGetArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
		cp := offer
		return uiprotocol.ChatOut{ConversationRef: args.ConversationRef, AgentRef: uiprotocol.ChatAgentRefL3Model, Stage: "idle", GoalOffer: &cp}, nil
	}
	mock.previewFunc = func(uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		return preview, nil
	}

	entry := newGoalEntryHost(mock.client(t, instID), caps, root)
	defer func() { _ = entry.Close() }()
	if err := entry.SelectExecutionAgent(uiprotocol.ChatAgentRefCodex); err != nil {
		t.Fatalf("SelectExecutionAgent(codex): %v", err)
	}
	first, err := entry.Plan(context.Background(), offer)
	if err != nil {
		t.Fatalf("first Plan: %v", err)
	}
	// 同一提议产生新版本预览（配置修订变化 -> 摘要变化）。
	preview.Execution.ConfigRevision = "cfg-rev-2"
	second, err := entry.Plan(context.Background(), offer)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if second.PlanDigest == first.PlanDigest {
		t.Fatal("测试夹具应产生不同预览摘要")
	}
	if _, err := entry.Start(context.Background(), first, "cmd-stale-preview"); err == nil || !strings.Contains(err.Error(), "更新版本的预览") {
		t.Fatalf("旧版本预览必须在 Start 被拒绝，实际 err=%v", err)
	}
}
