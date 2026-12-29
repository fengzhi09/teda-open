package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"teda/internal/backendlaunch"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type goalEntryMockServer struct {
	mu          sync.Mutex
	server      *httptest.Server
	instanceID  string
	token       string
	chatGetFunc func(args uiprotocol.ChatGetArgs) (uiprotocol.ChatOut, *uiprotocol.Problem)
	capsFunc    func() uiprotocol.CapabilitiesOut
	previewFunc func(args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem)
	startFunc   func(args uiprotocol.GoalsStartArgs) (uiprotocol.GoalsStartOut, *uiprotocol.Problem)
	calls       []string
}

func newGoalEntryMockServer(t *testing.T, instanceID string) *goalEntryMockServer {
	t.Helper()
	m := &goalEntryMockServer{
		instanceID: instanceID,
		token:      "entry-mock-token",
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *goalEntryMockServer) client(t *testing.T, instID string) *uiclient.Client {
	t.Helper()
	cli, err := uiclient.New(uiclient.Config{
		URL:        m.server.URL,
		Token:      m.token,
		InstanceID: instID,
	})
	if err != nil {
		t.Fatalf("uiclient.New: %v", err)
	}
	return cli
}

func (m *goalEntryMockServer) handle(w http.ResponseWriter, r *http.Request) {
	var req uiprotocol.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var meta struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(req.FuncArgs, &meta)
	w.Header().Set("Content-Type", "application/json")
	m.mu.Lock()
	m.calls = append(m.calls, req.FuncName)
	instID := m.instanceID
	chatGetFn := m.chatGetFunc
	capsFn := m.capsFunc
	previewFn := m.previewFunc
	startFn := m.startFunc
	m.mu.Unlock()

	base := uiprotocol.Base{
		APIVersion: uiprotocol.APIVersion,
		RequestID:  meta.RequestID,
		InstanceID: instID,
	}
	writeProb := func(p *uiprotocol.Problem) {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
			APIVersion: uiprotocol.APIVersion,
			RequestID:  meta.RequestID,
			InstanceID: instID,
			Error:      *p,
		})
	}

	switch req.FuncName {
	case uiprotocol.FuncChatGet:
		var args uiprotocol.ChatGetArgs
		_ = json.Unmarshal(req.FuncArgs, &args)
		out, prob := chatGetFn(args)
		if prob != nil {
			writeProb(prob)
			return
		}
		out.Base = base
		_ = json.NewEncoder(w).Encode(out)
	case uiprotocol.FuncCapabilitiesGet:
		out := capsFn()
		out.Base = base
		_ = json.NewEncoder(w).Encode(out)
	case uiprotocol.FuncGoalsPreview:
		var args uiprotocol.GoalsPreviewArgs
		_ = json.Unmarshal(req.FuncArgs, &args)
		out, prob := previewFn(args)
		if prob != nil {
			writeProb(prob)
			return
		}
		out.Base = base
		_ = json.NewEncoder(w).Encode(out)
	case uiprotocol.FuncGoalsStart:
		var args uiprotocol.GoalsStartArgs
		_ = json.Unmarshal(req.FuncArgs, &args)
		out, prob := startFn(args)
		if prob != nil {
			writeProb(prob)
			return
		}
		out.Base = base
		_ = json.NewEncoder(w).Encode(out)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func makeRegisteredGoalFixture(t *testing.T, root, instID, agentRef string) (uiprotocol.CapabilitiesOut, uiprotocol.GoalsPreviewOut, uiprotocol.ChatGoalOffer) {
	t.Helper()
	paths, err := backendlaunch.LocateManaged(root)
	if err != nil {
		t.Fatalf("LocateManaged: %v", err)
	}
	ws := &uiprotocol.WorkspaceIdentityOut{
		WorkspaceID:    paths.WorkspaceID,
		Label:          "demo-proj",
		ConfigRevision: "cfg-rev-1",
		Status:         uiprotocol.WorkspaceStatusExplicit,
	}
	caps := uiprotocol.CapabilitiesOut{
		Base:      uiprotocol.Base{InstanceID: instID},
		Workspace: ws,
		Tasks: uiprotocol.TasksCapabilities{
			Mode:               uiprotocol.TaskModePersistent,
			ExecutionAvailable: true,
		},
		Chat: uiprotocol.ChatCapabilities{
			Agents: []uiprotocol.ChatAgent{
				{Ref: "mcode", Label: "mcode", Available: true, DefaultModel: "mcode-default"},
				{Ref: "codex", Label: "codex", Available: true, DefaultModel: "gpt-5.3-codex"},
				{Ref: "pi", Label: "pi", Available: true, DefaultModel: "pi-default"},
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
			Available:      true,
			ConfigRevision: "cfg-rev-1",
			Profiles: []uiprotocol.TaskProfileOut{
				{
					Ref:       "prof-mcode",
					Label:     "mcode 档位",
					Agent:     "mcode",
					Model:     "mcode-model",
					ModelRef:  "mcode/mcode-model",
					Digest:    "dig-mcode",
					Available: true,
				},
				{
					Ref:       "prof-codex",
					Label:     "codex 档位",
					Agent:     "codex",
					Model:     "gpt-5.3-codex",
					ModelRef:  "openai/gpt-5.3-codex",
					Digest:    "dig-codex",
					Available: true,
				},
				{
					Ref:       "prof-pi",
					Label:     "pi 档位",
					Agent:     "pi",
					Model:     "pi-default",
					ModelRef:  "pi-default",
					Digest:    "dig-pi",
					Available: true,
				},
			},
			Workspaces: []uiprotocol.TaskWorkspaceOut{
				{Ref: "ws-1", Label: "demo-proj"},
			},
			Verifiers: []uiprotocol.TaskVerifierOut{
				{Ref: "ver-1", Label: "独立验收器"},
			},
			Combinations: []uiprotocol.TaskCombinationOut{
				{
					WorkspaceRef:   "ws-1",
					WorkspaceLabel: "demo-proj",
					VerifierRef:    "ver-1",
					VerifierLabel:  "独立验收器",
					VerifierDigest: "vdig-1",
					AllowedPaths:   []string{"README.md"},
					Checks:         []string{"go test ./..."},
				},
			},
		},
	}
	offer := uiprotocol.ChatGoalOffer{
		OfferID:         "goal-offer-001",
		CommandID:       "chat-cmd-1",
		ConversationRef: "conv-1",
		AgentRef:        agentRef,
		Draft: uiprotocol.GoalStartDraft{
			Title:      "实现登录入口",
			Objective:  "补齐登录逻辑并通过测试",
			Acceptance: []string{"go test 通过"},
		},
		Steps: []string{"实现逻辑", "补齐测试"},
		Dimensions: uiprotocol.BoardDimensions{
			Deliverable: "code",
			Intent:      "feature",
		},
	}
	return caps, preview, offer
}

// TestGoalHostCodexACPUnavailableBaseAgentNeverForgesProfile 验证当 caps.Chat.Agents 仅登记 codex-acp
// 且标记为不可用时，即使本机存在 ~/.codex/config.toml，也绝不伪造已就绪档位；
// 且当 codex 与 codex-acp 同时出现且可用性不同时，按提议原 agent_ref 精确核对，不混淆两个身份。
func TestGoalHostCodexACPUnavailableBaseAgentNeverForgesProfile(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	home, root, paths := setupIsolatedGoalEnv(t)
	writeGoalTestCodexConfig(t, home, "codex-synth-model")

	const instID = "inst-codex-acp-unavail"
	srv := newGoalEntryMockServer(t, instID)
	offer := sampleCodingOffer()
	offer.ConversationRef = "conv-codex-unavail"
	offer.AgentRef = "codex-acp"
	offer.OfferID = "goal-offer-codex-unavail"
	offer.CommandID = "chat-cmd-codex-unavail"

	caps := uiprotocol.CapabilitiesOut{
		Base:      uiprotocol.Base{InstanceID: instID},
		Workspace: &uiprotocol.WorkspaceIdentityOut{WorkspaceID: paths.WorkspaceID, Label: "sample-app", Status: uiprotocol.WorkspaceStatusExplicit},
		Chat: uiprotocol.ChatCapabilities{
			Agents: []uiprotocol.ChatAgent{
				{Ref: "codex", Label: "Codex", Available: true},
				{Ref: "codex-acp", Label: "Codex（本机 codex，只读模式）", Available: false, UnavailableReason: "未找到可用的 Codex ACP 适配器"},
			},
		},
	}
	srv.capsFunc = func() uiprotocol.CapabilitiesOut { return caps }
	srv.chatGetFunc = func(args uiprotocol.ChatGetArgs) (uiprotocol.ChatOut, *uiprotocol.Problem) {
		o := offer
		return uiprotocol.ChatOut{
			ConversationRef: offer.ConversationRef,
			AgentRef:        offer.AgentRef,
			Stage:           "idle",
			GoalOffer:       &o,
		}, nil
	}
	srv.previewFunc = func(args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		return ephemeralPreviewOut(paths, args.Draft), nil
	}

	entry := newGoalEntryHost(srv.client(t, instID), caps, root)
	defer func() { _ = entry.Close() }()

	plan, err := entry.Plan(context.Background(), offer)
	if err != nil {
		t.Fatalf("Plan(codex-acp unavailable): %v", err)
	}
	if plan.Ready || plan.StartArgs.ProfileRef != "" ||
		(plan.Preview.Execution != nil && len(plan.Preview.Execution.Profiles) != 0) {
		t.Fatalf("codex-acp 基础 Agent 不可用时不得伪造已配置 Profile：ready=%v ref=%q exec=%+v",
			plan.Ready, plan.StartArgs.ProfileRef, plan.Preview.Execution)
	}
	joinedGaps := strings.Join(plan.Gaps, "\n")
	if !strings.Contains(joinedGaps, "codex-acp") {
		t.Fatalf("缺口应明确指出不可用的 codex-acp 基础 Agent，实际=%v", plan.Gaps)
	}
}
