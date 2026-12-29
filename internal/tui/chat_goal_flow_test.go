package tui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func newNamedBackend(t *testing.T, instanceID string, routes map[string]route) (*uiclient.Client, *fakeBackend) {
	t.Helper()
	fb := &fakeBackend{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req uiprotocol.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var args map[string]any
		_ = json.Unmarshal(req.FuncArgs, &args)
		fb.record(req.FuncName, args)
		base := uiprotocol.Base{
			APIVersion: uiprotocol.APIVersion,
			RequestID:  asString(args["request_id"]),
			InstanceID: instanceID,
		}
		w.Header().Set("Content-Type", "application/json")
		handler, ok := routes[req.FuncName]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
				APIVersion: base.APIVersion, RequestID: base.RequestID, InstanceID: base.InstanceID,
				Error: uiprotocol.Problem{Code: uiprotocol.CodeUnknownFunction, Message: "unknown"},
			})
			return
		}
		out := handler(args, base)
		if problem, isProblem := out.(*uiprotocol.Problem); isProblem {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
				APIVersion: base.APIVersion, RequestID: base.RequestID, InstanceID: base.InstanceID,
				Error: *problem,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	client, err := uiclient.New(uiclient.Config{
		URL:        srv.URL,
		Token:      "test-token",
		InstanceID: instanceID,
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("uiclient.New(%s): %v", instanceID, err)
	}
	return client, fb
}

type fakeGoalHost struct {
	mu         sync.Mutex
	planCalls  []uiprotocol.ChatGoalOffer
	startCalls []fakeGoalStartCall
	planFn     func(context.Context, uiprotocol.ChatGoalOffer) (GoalPlan, error)
	startFn    func(context.Context, GoalPlan, string) (GoalStarted, error)
}

type fakeGoalStartCall struct {
	plan      GoalPlan
	commandID string
}

func (h *fakeGoalHost) Plan(ctx context.Context, offer uiprotocol.ChatGoalOffer) (GoalPlan, error) {
	h.mu.Lock()
	h.planCalls = append(h.planCalls, offer)
	fn := h.planFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, offer)
	}
	return sampleReadyGoalPlan(offer), nil
}

func (h *fakeGoalHost) Start(ctx context.Context, plan GoalPlan, commandID string) (GoalStarted, error) {
	h.mu.Lock()
	h.startCalls = append(h.startCalls, fakeGoalStartCall{plan: plan, commandID: commandID})
	fn := h.startFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, plan, commandID)
	}
	return GoalStarted{
		Result: uiprotocol.GoalsStartOut{
			CommandID:        commandID,
			TopicID:          "topic-1",
			TopicCreated:     true,
			GoalID:           "goal-1",
			GoalRevision:     1,
			GoalSpecRevision: 1,
			GoalCreated:      true,
			SuiteID:          plan.StartArgs.SuiteID,
			SuiteRevision:    plan.StartArgs.SuiteRevision,
			TaskID:           "task-1",
			Task: &uiprotocol.TaskDetailOut{
				TaskID:   "task-1",
				Revision: 1,
				Stage:    "succeeded",
				Model:    "gpt-5-codex",
			},
		},
	}, nil
}

func (h *fakeGoalHost) planCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.planCalls)
}

func (h *fakeGoalHost) startCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.startCalls)
}

func (h *fakeGoalHost) startCallAt(i int) fakeGoalStartCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.startCalls[i]
}

func sampleGoalOffer(id string) uiprotocol.ChatGoalOffer {
	return uiprotocol.ChatGoalOffer{
		OfferID:   id,
		CommandID: "cmd-advisor-1",
		Draft: uiprotocol.GoalStartDraft{
			Title:       "补齐登录鉴权单元测试",
			Objective:   "在隔离副本中补充 auth 包边界测试并验证通过",
			Constraints: []string{"不修改线上配置", "只改 auth 测试文件"},
			Acceptance:  []string{"go test ./internal/auth 全部通过"},
		},
		Steps: []string{"分析现有鉴权分支", "补充边界用例并运行验收器"},
		Dimensions: uiprotocol.BoardDimensions{
			Deliverable:  "code_patch",
			Intent:       "test",
			Stage:        "verify",
			DomainObject: "auth",
		},
		Assertions: []uiprotocol.ChatGoalAssertion{
			{Kind: uiprotocol.ChatGoalAssertionFileContains, Name: "auth-test", Path: "internal/auth/auth_test.go", Text: "TestAuthRejectExpired"},
		},
	}
}

func sampleReadyGoalPlan(offer uiprotocol.ChatGoalOffer) GoalPlan {
	return GoalPlan{
		Offer:      offer,
		PlanDigest: "plan-digest-abc123",
		Summary:    []string{"将在新建议题下创建持久目标并派发编程套件执行"},
		Ready:      true,
		StartArgs: uiprotocol.GoalsStartArgs{
			TopicTitle:    "鉴权测试加固",
			Draft:         offer.Draft,
			SuiteID:       "teda/coding",
			SuiteRevision: "v1",
			Dimensions:    &offer.Dimensions,
			ProfileRef:    "prof-codex",
			WorkspaceRef:  "ws-app",
			VerifierRef:   "ver-go-test",
			ReadRefs:      []string{"docs-spec"},
		},
		Preview: uiprotocol.GoalsPreviewOut{
			Draft:      offer.Draft,
			Dimensions: &offer.Dimensions,
			Workspace: &uiprotocol.WorkspaceIdentityOut{
				WorkspaceID: "ws-id-1",
				Label:       "demo-repo",
				Status:      uiprotocol.WorkspaceStatusExplicit,
			},
			ManualOptions: []uiprotocol.GoalsPreviewManualOption{
				{
					SuiteID:       "teda/coding",
					SuiteRevision: "v1",
					Name:          "编程交付套件",
					Status:        uiprotocol.GoalsPreviewReady,
					StatusLabel:   "已就绪",
					Reason:        "已核实执行档位、工程与独立验收器",
					Required:      []string{"isolated_copy_rw", "independent_verifier"},
					Effects:       []string{"仅修改隔离副本，交付候选补丁，不自动合入原工程"},
					Agents:        []string{"mcode", "codex-acp"},
				},
			},
			Execution: &uiprotocol.GoalsPreviewExecutionOut{
				Available: true,
				Profiles: []uiprotocol.TaskProfileOut{
					{Ref: "prof-codex", Label: "编码标准档", Agent: "mcode", Model: "gpt-5-codex", NetworkMode: "restricted", Available: true},
				},
				Workspaces: []uiprotocol.TaskWorkspaceOut{
					{Ref: "ws-app", Label: "demo-app"},
				},
				Verifiers: []uiprotocol.TaskVerifierOut{
					{Ref: "ver-go-test", Label: "Go 单测验收器", Checks: []string{"go-test", "diff-check"}},
				},
			},
			Notes: []string{"执行中若触发未知敏感操作将暂停并请求单独审批"},
		},
	}
}

type advisorFake struct {
	mu      sync.Mutex
	sends   []uiprotocol.ChatSendArgs
	entries []uiprotocol.ChatEntry
	offer   *uiprotocol.ChatGoalOffer
	workID  string
	replyFn func(uiprotocol.ChatSendArgs) (string, *uiprotocol.ChatGoalOffer)
}

func (f *advisorFake) routes() map[string]route {
	return map[string]route{
		uiprotocol.FuncChatSend: func(args map[string]any, base uiprotocol.Base) any {
			f.mu.Lock()
			defer f.mu.Unlock()
			req := uiprotocol.ChatSendArgs{
				ConversationRef:           asString(args["conversation_ref"]),
				AgentRef:                  asString(args["agent_ref"]),
				CommandID:                 asString(args["command_id"]),
				Text:                      asString(args["text"]),
				WorkOfferID:               asString(args["work_offer_id"]),
				ExpectedBackendInstanceID: asString(args["expected_backend_instance_id"]),
			}
			f.sends = append(f.sends, req)
			f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "user", Text: req.Text})
			replyText := "顾问已收到：" + req.Text
			offer := f.offer
			if f.replyFn != nil {
				replyText, offer = f.replyFn(req)
				f.offer = offer
			}
			f.entries = append(f.entries, uiprotocol.ChatEntry{Seq: len(f.entries) + 1, Kind: "assistant", Text: replyText})
			return uiprotocol.ChatOut{
				Base:            base,
				ConversationRef: "conv-advisor-1",
				AgentRef:        req.AgentRef,
				Stage:           "idle",
				LastCommandID:   req.CommandID,
				WorkOfferID:     f.workID,
				Entries:         append([]uiprotocol.ChatEntry(nil), f.entries...),
				GoalOffer:       cloneGoalOffer(offer),
			}
		},
		uiprotocol.FuncChatGet: func(args map[string]any, base uiprotocol.Base) any {
			f.mu.Lock()
			defer f.mu.Unlock()
			return uiprotocol.ChatOut{
				Base:            base,
				ConversationRef: "conv-advisor-1",
				AgentRef:        "mcode",
				Stage:           "idle",
				LastCommandID:   "cmd-last",
				WorkOfferID:     f.workID,
				Entries:         append([]uiprotocol.ChatEntry(nil), f.entries...),
				GoalOffer:       cloneGoalOffer(f.offer),
			}
		},
		uiprotocol.FuncChatClose: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.ChatCloseOut{Base: base, ConversationRef: asString(args["conversation_ref"]), Status: "closed"}
		},
		uiprotocol.FuncSourcesList: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.SourcesListOut{Base: base}
		},
	}
}

func newGoalChatTestModel(t *testing.T, host GoalHost, adv *advisorFake) (*model, *fakeBackend) {
	t.Helper()
	caps := chatCaps()
	caps.InstanceID = "inst-advisor-1"
	client, fb := newNamedBackend(t, "inst-advisor-1", adv.routes())
	m := newChatModelWithGoals(client, caps, host)
	m.width, m.height = 120, 48
	return m, fb
}

func stepGoalCmd(m *model, cmd tea.Cmd) (*model, tea.Cmd) {
	var follow tea.Cmd
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
		if cmd, queue = queue[0], queue[1:]; cmd == nil {
			continue
		}
		switch msg := cmd().(type) {
		case nil:
		case tea.BatchMsg:
			for i := len(msg) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{msg[i]}, queue...)
			}
		default:
			next, more := m.Update(msg)
			m = next.(*model)
			switch msg.(type) {
			case chatMsg, goalPlanMsg, goalStartMsg, goalTaskPollMsg, goalPermRespondMsg:
				follow = more
			}
		}
	}
	return m, follow
}

func drainCmds(m *model, cmd tea.Cmd, maxSteps int) *model {
	for i := 0; i < maxSteps && cmd != nil; i++ {
		m, cmd = stepGoalCmd(m, cmd)
	}
	return m
}
