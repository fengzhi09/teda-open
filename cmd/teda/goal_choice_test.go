package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/backendlaunch"
	"teda/internal/tui"
	"teda/internal/uiprotocol"
)

func isolateChoiceHostEnv(t *testing.T) (home, xdg, root string) {
	t.Helper()
	home = t.TempDir()
	xdg = t.TempDir()
	root = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	return home, xdg, root
}

func writeSynthMcodeConfig(t *testing.T, home, body string) string {
	t.Helper()
	full := filepath.Join(home, ".minimax", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return full
}

func choicePrefPath(t *testing.T) string {
	t.Helper()
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("os.UserConfigDir: %v", err)
	}
	return filepath.Join(cfgDir, "teda", "execution.json")
}

func makeUnregisteredMcodeFixture(
	t *testing.T,
	root, instID, convRef, offerID, cmdID string,
) (uiprotocol.CapabilitiesOut, uiprotocol.GoalsPreviewOut, uiprotocol.ChatGoalOffer) {
	t.Helper()
	paths, err := backendlaunch.LocateManaged(root)
	if err != nil {
		t.Fatalf("LocateManaged: %v", err)
	}
	ws := &uiprotocol.WorkspaceIdentityOut{
		WorkspaceID: paths.WorkspaceID,
		Label:       "choice-proj",
		Status:      uiprotocol.WorkspaceStatusExplicit,
	}
	caps := uiprotocol.CapabilitiesOut{
		Base:      uiprotocol.Base{InstanceID: instID},
		Workspace: ws,
		Tasks: uiprotocol.TasksCapabilities{
			Mode:               uiprotocol.TaskModeNone,
			ExecutionAvailable: false,
		},
		Chat: uiprotocol.ChatCapabilities{
			Agents: []uiprotocol.ChatAgent{
				{Ref: "mcode", Label: "mcode", Available: true, DefaultModel: "minimax/MiniMax-M4"},
				{Ref: "codex", Label: "codex", Available: true, DefaultModel: "gpt-5.3-codex"},
			},
		},
	}
	preview := uiprotocol.GoalsPreviewOut{
		Base:      uiprotocol.Base{InstanceID: instID},
		Workspace: ws,
		Suggestion: &uiprotocol.SuiteSuggestion{
			Recommended:    uiprotocol.SuiteCodingID,
			RecommendedRev: uiprotocol.SuiteCodingRevision,
			Status:         uiprotocol.GoalsPreviewReady,
			DecidedBy:      "dimensions",
			Reason:         "代码实现目标",
		},
		ManualOptions: []uiprotocol.GoalsPreviewManualOption{
			{
				SuiteID:       uiprotocol.SuiteCodingID,
				SuiteRevision: uiprotocol.SuiteCodingRevision,
				Name:          "编程套件",
				Status:        uiprotocol.GoalsPreviewReady,
				Required:      []string{"workspace_copy", "verifier"},
			},
		},
		Execution: &uiprotocol.GoalsPreviewExecutionOut{
			Available: false,
			Reason:    "当前为咨询会话，确认后自动准备执行服务",
		},
	}
	offer := uiprotocol.ChatGoalOffer{
		ConversationRef: convRef,
		AgentRef:        "mcode",
		OfferID:         offerID,
		CommandID:       cmdID,
		Draft: uiprotocol.GoalStartDraft{
			Title:     "补齐首次执行模型选择",
			Objective: "在未登记工程首次 mcode 开工时提供同界面自定义渠道选择并自动重核方案",
		},
		Steps: []string{"展示受校验候选", "人工回复选定偏好", "自动重核后再确认开工"},
		Assertions: []uiprotocol.ChatGoalAssertion{
			{
				Kind: uiprotocol.ChatGoalAssertionFileContains,
				Name: "核验产物",
				Path: "README.md",
				Text: "teda",
			},
		},
	}
	return caps, preview, offer
}

const sampleRealLikeMcodeYAML = `defaultModel: minimax/MiniMax-M4
advisor:
  enabled: true
  model: minimax/MiniMax-M4
custom_provider:
  zai-max:
    name: Zai Max
    enabled: true
    api: anthropic-messages
    options:
      baseURL: https://zai.example.invalid/v1
      apiKey: synth-secret-zai-001
      authMode: api-key
    models:
      MiniMax-M4:
        name: MiniMax M4 (Zai)
        reasoning: true
      glm-5.4:
        reasoning: false
    whitelist:
      - MiniMax-M4
      - glm-5.4
  restricted-gw:
    name: Restricted GW
    enabled: true
    api: openai
    options:
      baseURL: https://restricted.example.invalid/v1
      apiKey: synth-secret-restricted-002
    models:
      MiniMax-M4:
        reasoning: true
      allowed-only:
        reasoning: false
    whitelist:
      - allowed-only
  disabled-gw:
    enabled: false
    api: openai
    options:
      baseURL: https://disabled.example.invalid/v1
      apiKey: synth-secret-disabled-003
    models:
      MiniMax-M4:
        reasoning: true
`

func TestGoalEntryHostChoiceOptionLabelAndConfigDriftRejected(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	home, _, root := isolateChoiceHostEnv(t)
	writeSynthMcodeConfig(t, home, sampleRealLikeMcodeYAML)

	const instID = "inst-choice-drift"
	caps, preview, offer := makeUnregisteredMcodeFixture(t, root, instID, "conv-drift", "offer-drift", "cmd-drift")
	srv := newGoalEntryMockServer(t, instID)
	srv.capsFunc = func() uiprotocol.CapabilitiesOut { return caps }
	srv.previewFunc = func(uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		return preview, nil
	}
	srv.chatGetFunc = func(args uiprotocol.ChatGetArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
		return uiprotocol.ChatOut{
			ConversationRef: args.ConversationRef,
			AgentRef:        "mcode",
			Stage:           "idle",
			GoalOffer:       &offer,
		}, nil
	}

	entry := newGoalEntryHost(srv.client(t, instID), caps, root)
	defer func() { _ = entry.Close() }()

	planV1, err := entry.Plan(context.Background(), offer)
	if err != nil || planV1.ExecutionChoice == nil {
		t.Fatalf("Plan V1 失败：plan=%+v err=%v", planV1, err)
	}
	candV1 := planV1.ExecutionChoice.Candidates[0]

	// 修改宿主配置中的渠道标签与端点，原快照必须失效且不落盘
	updatedYAML := strings.ReplaceAll(sampleRealLikeMcodeYAML, "name: Zai Max", "name: Zai Max v2")
	updatedYAML = strings.ReplaceAll(updatedYAML, "https://zai.example.invalid/v1", "https://zai-v2.example.invalid/v1")
	writeSynthMcodeConfig(t, home, updatedYAML)

	_, err = entry.ChooseExecutionModel(context.Background(), offer, tui.GoalExecutionChoiceSelection{
		ConversationRef: offer.ConversationRef,
		AgentRef:        offer.AgentRef,
		OfferID:         offer.OfferID,
		CommandID:       offer.CommandID,
		PlanDigest:      planV1.PlanDigest,
		ConfigDigest:    planV1.ExecutionChoice.ConfigDigest,
		Provider:        candV1.Provider,
		Model:           candV1.Model,
		CredentialStamp: candV1.CredentialStamp,
	})
	if err == nil {
		t.Fatal("宿主配置变更后使用旧候选快照选择必须被拒绝")
	}
	if _, statErr := os.Lstat(choicePrefPath(t)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("拒绝过期选择后不得写入 execution.json：%v", statErr)
	}

	// 重新 Plan 后拿到新标签、新 ConfigDigest 与新 PlanDigest
	planV2, err := entry.Plan(context.Background(), offer)
	if err != nil || planV2.ExecutionChoice == nil {
		t.Fatalf("Plan V2 失败：%v", err)
	}
	if planV2.PlanDigest == planV1.PlanDigest || planV2.ExecutionChoice.ConfigDigest == planV1.ExecutionChoice.ConfigDigest {
		t.Fatal("宿主选项和标签变更后 PlanDigest 与 ConfigDigest 必须随之变化")
	}
	if planV2.ExecutionChoice.Candidates[0].ProviderLabel != "Zai Max v2" {
		t.Fatalf("刷新后应展示新渠道标签，得到 %q", planV2.ExecutionChoice.Candidates[0].ProviderLabel)
	}
}
