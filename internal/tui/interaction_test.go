package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type syntheticInteractionServer struct {
	mu          sync.Mutex
	calls       []string
	lastApprove uiprotocol.InteractionApproveArgs
	lastGrant   uiprotocol.InteractionGrantArgs
	lastPropose uiprotocol.InteractionProposeArgs
	lastEvArgs  uiprotocol.InteractionEvidenceArgs
	failNext    bool

	grants    []uiprotocol.InteractionGrant
	proposals []uiprotocol.InteractionProposal
	receipts  []uiprotocol.InteractionReceipt
}

func newSyntheticInteractionServer(t *testing.T) (*syntheticInteractionServer, *uiclient.Client) {
	t.Helper()
	now := time.Now().UTC()
	s := &syntheticInteractionServer{
		grants: []uiprotocol.InteractionGrant{
			{
				GrantID:      "grant-1",
				GoalID:       "goal-1",
				GoalRevision: 3,
				DriverID:     "synth-browser",
				Scopes:       []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeInteract},
				AllowedTargets: []uiprotocol.InteractionTargetScopeRule{
					{Kind: uiprotocol.InteractionTargetSite, SiteOrigin: "https://example.test", PathPrefix: "/"},
				},
				Status:    "active",
				CreatedAt: now,
				ExpiresAt: now.Add(10 * time.Minute),
			},
		},
		proposals: []uiprotocol.InteractionProposal{
			{
				ProposalID:       "prop-1",
				GoalID:           "goal-1",
				GoalRevision:     3,
				DriverID:         "synth-browser",
				DriverVersion:    "1.0.0",
				DriverInstanceID: "drv-inst-1",
				Target: uiprotocol.InteractionTargetRef{
					Kind:       uiprotocol.InteractionTargetSite,
					SiteOrigin: "https://example.test",
					URL:        "https://example.test/form",
				},
				Control:       uiprotocol.InteractionControlRef{ControlID: "btn-submit", Label: "提交按钮"},
				Action:        uiprotocol.InteractionActionClick,
				RequiredScope: uiprotocol.InteractionScopeInteract,
				ParamsSummary: "点击提交按钮",
				ImpactPreview: uiprotocol.InteractionImpactPreview{
					Title:            "点击示例表单提交按钮",
					TargetLabel:      "https://example.test/form",
					ControlLabel:     "提交按钮 (btn-submit)",
					ActionSummary:    "点击按钮",
					InputPreview:     "无文本输入",
					SideEffectLevel:  "medium",
					IrreversibleNote: "提交后表单状态将变更",
				},
				Expected:           uiprotocol.InteractionExpectedOutcome{Summary: "页面显示已提交"},
				PresentationDigest: "sha256:digest-prop-1",
				Status:             "pending",
				CreatedAt:          now,
				ExpiresAt:          now.Add(5 * time.Minute),
			},
			{
				ProposalID:       "prop-2",
				GoalID:           "goal-1",
				GoalRevision:     3,
				DriverID:         "synth-browser",
				DriverVersion:    "1.0.0",
				DriverInstanceID: "drv-inst-1",
				Action:           uiprotocol.InteractionActionRead,
				RequiredScope:    uiprotocol.InteractionScopeObserve,
				ImpactPreview: uiprotocol.InteractionImpactPreview{
					Title:         "读取页面标题",
					TargetLabel:   "https://example.test",
					ActionSummary: "只读读取",
				},
				Expected:           uiprotocol.InteractionExpectedOutcome{Summary: "返回标题"},
				PresentationDigest: "sha256:digest-prop-2",
				Status:             "pending",
				CreatedAt:          now,
				ExpiresAt:          now.Add(5 * time.Minute),
			},
			{
				ProposalID:         "prop-old",
				GoalID:             "goal-1",
				GoalRevision:       2,
				DriverID:           "synth-browser",
				Action:             uiprotocol.InteractionActionClick,
				RequiredScope:      uiprotocol.InteractionScopeInteract,
				PresentationDigest: "sha256:digest-old",
				Status:             "rejected",
				CreatedAt:          now.Add(-time.Minute),
				ExpiresAt:          now,
			},
		},
		receipts: []uiprotocol.InteractionReceipt{
			{
				ReceiptID:      "rcpt-1",
				ProposalID:     "prop-0",
				GoalID:         "goal-1",
				GoalRevision:   3,
				DriverID:       "synth-browser",
				Action:         uiprotocol.InteractionActionClick,
				Status:         "unknown",
				EffectStatus:   "unknown",
				StopState:      "none",
				NeedsReconcile: true,
				Summary:        "连接中断，效果不明，请只读核对",
				AfterEvidence: []uiprotocol.InteractionEvidenceRef{
					{
						EvidenceID: "ev-1",
						GoalID:     "goal-1",
						ProposalID: "prop-0",
						ReceiptID:  "rcpt-1",
						Kind:       "dom_summary",
						MediaType:  "text/plain",
						ByteSize:   42,
						SHA256:     "abcdef1234567890",
						Summary:    "脱敏页面摘要",
						CapturedAt: now,
					},
				},
				StartedAt: now,
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req uiprotocol.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, req.FuncName)
		if s.failNext {
			s.failNext = false
			// 强制关闭连接模拟失联
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "disconnect", http.StatusBadGateway)
			return
		}

		var reqID struct {
			RequestID string `json:"request_id"`
		}
		_ = json.Unmarshal(req.FuncArgs, &reqID)
		base := uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: reqID.RequestID, InstanceID: "inst-test-1"}
		writeJSON := func(v any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}

		switch req.FuncName {
		case uiprotocol.FuncInteractionGet:
			writeJSON(uiprotocol.InteractionGetOut{
				Base:      base,
				Workspace: &uiprotocol.WorkspaceIdentityOut{WorkspaceID: "ws-1"},
				Capabilities: uiprotocol.InteractionCapabilities{
					Available:          true,
					ExecutionAvailable: true,
					DriverCount:        1,
					EnabledCount:       1,
					SupportedScopes:    []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeScreenshot, uiprotocol.InteractionScopeInteract},
					SupportedActions:   []string{uiprotocol.InteractionActionRead, uiprotocol.InteractionActionClick, uiprotocol.InteractionActionInput},
				},
				GoalID:       "goal-1",
				GoalRevision: 3,
				GoalStatus:   "active",
				Drivers: []uiprotocol.InteractionDriverStatus{
					{
						ID:         "synth-browser",
						Kind:       "browser",
						Version:    "1.0.0",
						InstanceID: "drv-inst-1",
						Title:      "合成浏览器驱动",
						Actions:    []string{uiprotocol.InteractionActionRead, uiprotocol.InteractionActionClick, uiprotocol.InteractionActionInput},
						Scopes:     []string{uiprotocol.InteractionScopeObserve, uiprotocol.InteractionScopeInteract},
						Enabled:    true,
						Available:  true,
					},
				},
				Grants:    append([]uiprotocol.InteractionGrant(nil), s.grants...),
				Proposals: append([]uiprotocol.InteractionProposal(nil), s.proposals...),
				Receipts:  append([]uiprotocol.InteractionReceipt(nil), s.receipts...),
			})
		case uiprotocol.FuncInteractionGrant:
			var args uiprotocol.InteractionGrantArgs
			_ = json.Unmarshal(req.FuncArgs, &args)
			s.lastGrant = args
			g := uiprotocol.InteractionGrant{
				GrantID:        "grant-new",
				GoalID:         args.GoalID,
				GoalRevision:   args.ExpectedGoalRevision,
				DriverID:       args.DriverID,
				Scopes:         args.Scopes,
				AllowedTargets: args.AllowedTargets,
				Status:         "active",
				ExpiresAt:      time.Now().UTC().Add(time.Duration(args.TTLSeconds) * time.Second),
			}
			s.grants = append(s.grants, g)
			writeJSON(uiprotocol.InteractionGrantOut{Base: base, CommandID: args.CommandID, Grant: g})
		case uiprotocol.FuncInteractionRevoke:
			var args uiprotocol.InteractionRevokeArgs
			_ = json.Unmarshal(req.FuncArgs, &args)
			for i := range s.grants {
				if s.grants[i].GrantID == args.GrantID {
					s.grants[i].Status = "revoked"
				}
			}
			writeJSON(uiprotocol.InteractionGrantOut{
				Base:      base,
				CommandID: args.CommandID,
				Grant:     uiprotocol.InteractionGrant{GrantID: args.GrantID, Status: "revoked"},
			})
		case uiprotocol.FuncInteractionPropose:
			var args uiprotocol.InteractionProposeArgs
			_ = json.Unmarshal(req.FuncArgs, &args)
			s.lastPropose = args
			p := uiprotocol.InteractionProposal{
				ProposalID:         "prop-new",
				GoalID:             args.GoalID,
				GoalRevision:       args.ExpectedGoalRevision,
				DriverID:           args.DriverID,
				Action:             args.Action,
				Status:             "pending",
				PresentationDigest: "sha256:digest-new",
				Expected:           args.Expected,
			}
			s.proposals = append(s.proposals, p)
			writeJSON(uiprotocol.InteractionProposeOut{Base: base, CommandID: args.CommandID, Proposal: p})
		case uiprotocol.FuncInteractionApprove:
			var args uiprotocol.InteractionApproveArgs
			_ = json.Unmarshal(req.FuncArgs, &args)
			s.lastApprove = args
			for i := range s.proposals {
				if s.proposals[i].ProposalID == args.ProposalID {
					s.proposals[i].Status = "approved"
				}
			}
			writeJSON(uiprotocol.InteractionDecisionOut{
				Base:      base,
				CommandID: args.CommandID,
				Approval:  uiprotocol.InteractionApprovalReceipt{ApprovalID: "appr-1", ProposalID: args.ProposalID, Decision: "approved"},
			})
		case uiprotocol.FuncInteractionReject:
			var args uiprotocol.InteractionRejectArgs
			_ = json.Unmarshal(req.FuncArgs, &args)
			for i := range s.proposals {
				if s.proposals[i].ProposalID == args.ProposalID {
					s.proposals[i].Status = "rejected"
				}
			}
			writeJSON(uiprotocol.InteractionDecisionOut{
				Base:      base,
				CommandID: args.CommandID,
				Approval:  uiprotocol.InteractionApprovalReceipt{ApprovalID: "rej-1", ProposalID: args.ProposalID, Decision: "rejected"},
			})
		case uiprotocol.FuncInteractionStop:
			var args uiprotocol.InteractionStopArgs
			_ = json.Unmarshal(req.FuncArgs, &args)
			writeJSON(uiprotocol.InteractionStopOut{
				Base:      base,
				CommandID: args.CommandID,
				Stop:      uiprotocol.InteractionStopResult{GoalID: args.GoalID, ProposalID: args.ProposalID, StopState: "stopped"},
			})
		case uiprotocol.FuncInteractionReconcile:
			var args uiprotocol.InteractionReconcileArgs
			_ = json.Unmarshal(req.FuncArgs, &args)
			s.receipts[0].NeedsReconcile = false
			s.receipts[0].EffectStatus = "confirmed_applied"
			s.receipts[0].Summary = "只读核对确认已生效"
			writeJSON(uiprotocol.InteractionReconcileOut{
				Base:      base,
				CommandID: args.CommandID,
				Receipt:   s.receipts[0],
			})
		case uiprotocol.FuncInteractionEvidence:
			var args uiprotocol.InteractionEvidenceArgs
			_ = json.Unmarshal(req.FuncArgs, &args)
			s.lastEvArgs = args
			writeJSON(uiprotocol.InteractionEvidenceOut{
				Base:     base,
				Evidence: s.receipts[0].AfterEvidence[0],
				Encoding: uiprotocol.InteractionEvidenceEncodingUTF8,
				Text:     "脱敏后的只读证据文本（不含本机路径）",
			})
		default:
			http.Error(w, "unknown func", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := uiclient.New(uiclient.Config{
		URL:        srv.URL,
		Token:      "test-token",
		InstanceID: "inst-test-1",
	})
	if err != nil {
		t.Fatalf("uiclient.New: %v", err)
	}
	return s, client
}

func newBoardModelForInteraction(t *testing.T, client *uiclient.Client) *model {
	t.Helper()
	caps := uiprotocol.CapabilitiesOut{
		WorkspaceLabel: "测试工作区",
		Workspace:      &uiprotocol.WorkspaceIdentityOut{WorkspaceID: "ws-1"},
	}
	caps.Board.Available = true
	m := newModel(client, "", caps)
	m.mode = modeBoard
	m.width, m.height = 100, 30
	m.board.screen = boardScreenMain
	m.board.data.Topics = []uiprotocol.BoardTopic{
		{ID: "topic-1", Title: "测试议题", GoalCount: 1},
	}
	m.board.data.Goals = []uiprotocol.BoardGoal{
		{ID: "goal-1", TopicID: "topic-1", Title: "受控工具测试目标", Revision: 3, Status: "active"},
	}
	m.board.items = []boardItem{
		{kind: "topic", topicID: "topic-1"},
		{kind: "goal", topicID: "topic-1", goalID: "goal-1"},
	}
	m.board.cursor = 1
	m.board.selectedKind = "goal"
	m.board.selectedGoalID = "goal-1"
	m.board.interaction.pollFastOverride = time.Millisecond
	m.board.interaction.pollIdleOverride = time.Millisecond
	return m
}

func runInteractionCmd(m *model, cmd tea.Cmd) {
	queue := []tea.Cmd{}
	if cmd != nil {
		queue = append(queue, cmd)
	}
	for steps := 0; len(queue) > 0 && steps < 32; steps++ {
		cur := queue[0]
		queue = queue[1:]
		if cur == nil {
			continue
		}
		msg := cur()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			queue = append(queue, batch...)
			continue
		}
		if _, isPoll := msg.(interactionPollMsg); isPoll {
			continue
		}
		_, next := m.Update(msg)
		if next != nil {
			queue = append(queue, next)
		}
	}
}

func TestInteractionReviewEscCancelAndApproveRejectAndStale(t *testing.T) {
	srv, client := newSyntheticInteractionServer(t)
	m := newBoardModelForInteraction(t, client)

	_, cmd := m.handleBoardKey(tea.KeyPressMsg{Text: "b"})
	runInteractionCmd(m, cmd)

	// 1. 打开待审提案 prop-1 的核查弹窗
	_, cmd = m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	runInteractionCmd(m, cmd)
	if m.board.interaction.sub != interactionScreenReview {
		t.Fatalf("expected review screen, got %v", m.board.interaction.sub)
	}
	reviewView := m.boardBodyView()
	for _, want := range []string{
		"prop-1", "提交按钮", "sha256:digest-prop-1", "Esc 取消弹窗",
		"影响范围", "有效授权 grant-1", "提案期限", "真实敏感状态：非敏感",
		formatInteractionTime(m.board.interaction.data.Proposals[0].ExpiresAt),
	} {
		if !strings.Contains(reviewView, want) {
			t.Fatalf("review view missing %q:\n%s", want, reviewView)
		}
	}

	// 2. Esc 取消弹窗绝不批准
	_, cmd = m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd != nil {
		t.Fatal("Esc on review must not dispatch any RPC")
	}
	if m.board.interaction.sub != interactionScreenMain {
		t.Fatalf("expected return to main, got %v", m.board.interaction.sub)
	}

	// 3. 再次打开并按 y 批准，验证协议字段完整绑定
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, cmd = m.handleInteractionKey(tea.KeyPressMsg{Text: "y"})
	// 防连按：busy 期间再按 y 不应产生新请求
	if !m.board.interaction.busy {
		t.Fatal("expected busy=true during approve")
	}
	_, dupCmd := m.handleInteractionKey(tea.KeyPressMsg{Text: "y"})
	if dupCmd != nil {
		t.Fatal("duplicate keypress while busy must not dispatch RPC")
	}
	runInteractionCmd(m, cmd)

	srv.mu.Lock()
	gotApprove := srv.lastApprove
	srv.mu.Unlock()
	if gotApprove.ProposalID != "prop-1" || gotApprove.ExpectedGoalRevision != 3 ||
		gotApprove.PresentationDigest != "sha256:digest-prop-1" ||
		gotApprove.GoalID != "goal-1" || gotApprove.ExpectedBackendInstanceID != "inst-test-1" ||
		gotApprove.CommandID == "" {
		t.Fatalf("approve args not properly bound: %+v", gotApprove)
	}

	// 4. 选中 prop-2 并按 n 拒绝
	m.board.interaction.cursor = 1
	_, _ = m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, cmd = m.handleInteractionKey(tea.KeyPressMsg{Text: "n"})
	runInteractionCmd(m, cmd)

	// 5. 选中已拒绝的旧提案 prop-old，按 Enter 应被拦截，不能打开核查弹窗
	m.board.interaction.cursor = 2
	_, cmd = m.handleInteractionKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd != nil || m.board.interaction.sub == interactionScreenReview {
		t.Fatal("non-pending proposal must not open review modal")
	}
}
