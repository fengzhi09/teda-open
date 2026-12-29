package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"teda/internal/backendlaunch"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type goalMockCall struct {
	FuncName string
	RawArgs  json.RawMessage
}

type goalMockServer struct {
	mu          sync.Mutex
	server      *httptest.Server
	instanceID  string
	token       string
	calls       []goalMockCall
	capsHandler func() uiprotocol.CapabilitiesOut
	previewFunc func(args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem)
	startFunc   func(args uiprotocol.GoalsStartArgs) (uiprotocol.GoalsStartOut, *uiprotocol.Problem)
}

func newGoalMockServer(t *testing.T, instanceID string) *goalMockServer {
	t.Helper()
	m := &goalMockServer{
		instanceID: instanceID,
		token:      "mock-token-secret-do-not-leak",
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *goalMockServer) client(t *testing.T) *uiclient.Client {
	t.Helper()
	cli, err := uiclient.New(uiclient.Config{
		URL:        m.server.URL,
		Token:      m.token,
		InstanceID: m.instanceID,
	})
	if err != nil {
		t.Fatalf("uiclient.New: %v", err)
	}
	return cli
}

func (m *goalMockServer) recordedCalls() []goalMockCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]goalMockCall, len(m.calls))
	copy(out, m.calls)
	return out
}

func (m *goalMockServer) handle(w http.ResponseWriter, r *http.Request) {
	var req uiprotocol.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if req.FuncAuth != m.token {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
			APIVersion: uiprotocol.APIVersion,
			InstanceID: m.instanceID,
			Error:      uiprotocol.Problem{Code: uiprotocol.CodeUnauthenticated, Message: "unauth"},
		})
		return
	}

	var meta struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(req.FuncArgs, &meta)

	m.mu.Lock()
	m.calls = append(m.calls, goalMockCall{FuncName: req.FuncName, RawArgs: append(json.RawMessage(nil), req.FuncArgs...)})
	capsFn := m.capsHandler
	previewFn := m.previewFunc
	startFn := m.startFunc
	instID := m.instanceID
	m.mu.Unlock()

	base := uiprotocol.Base{
		APIVersion: uiprotocol.APIVersion,
		RequestID:  meta.RequestID,
		InstanceID: instID,
	}

	writeProblem := func(prob *uiprotocol.Problem) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
			APIVersion: uiprotocol.APIVersion,
			RequestID:  meta.RequestID,
			InstanceID: instID,
			Error:      *prob,
		})
	}

	switch req.FuncName {
	case uiprotocol.FuncCapabilitiesGet:
		var out uiprotocol.CapabilitiesOut
		if capsFn != nil {
			out = capsFn()
		}
		out.Base = base
		_ = json.NewEncoder(w).Encode(out)
	case uiprotocol.FuncGoalsPreview:
		var args uiprotocol.GoalsPreviewArgs
		if err := json.Unmarshal(req.FuncArgs, &args); err != nil {
			writeProblem(&uiprotocol.Problem{Code: uiprotocol.CodeInvalidArgument, Message: "bad preview args"})
			return
		}
		if previewFn == nil {
			writeProblem(&uiprotocol.Problem{Code: uiprotocol.CodeInternal, Message: "no preview handler"})
			return
		}
		out, prob := previewFn(args)
		if prob != nil {
			writeProblem(prob)
			return
		}
		out.Base = base
		_ = json.NewEncoder(w).Encode(out)
	case uiprotocol.FuncGoalsStart:
		var args uiprotocol.GoalsStartArgs
		if err := json.Unmarshal(req.FuncArgs, &args); err != nil {
			writeProblem(&uiprotocol.Problem{Code: uiprotocol.CodeInvalidArgument, Message: "bad start args"})
			return
		}
		if startFn == nil {
			writeProblem(&uiprotocol.Problem{Code: uiprotocol.CodeInternal, Message: "no start handler"})
			return
		}
		out, prob := startFn(args)
		if prob != nil {
			writeProblem(prob)
			return
		}
		out.Base = base
		_ = json.NewEncoder(w).Encode(out)
	default:
		writeProblem(&uiprotocol.Problem{Code: uiprotocol.CodeUnknownFunction, Message: "unknown func"})
	}
}

func setupIsolatedGoalEnv(t *testing.T) (string, string, backendlaunch.ManagedPaths) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	for _, key := range []string{"TEDA_BACKEND_URL", "TEDA_BACKEND_TOKEN", "TEDA_BACKEND_BINARY", "TEDA_STATE_DIR"} {
		t.Setenv(key, "")
	}
	root := filepath.Join(t.TempDir(), "sample-app")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# sample-app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	paths, err := backendlaunch.LocateManaged(root)
	if err != nil {
		t.Fatalf("LocateManaged: %v", err)
	}
	return home, root, paths
}

// writeGoalTestMcodeConfig 在测试隔离 HOME 下写入最小真实合成 mcode 配置，供首次登记测试绑定真实模型与 reasoning 声明。
func writeGoalTestMcodeConfig(t *testing.T, home, provider, model, baseURL string, reasoning bool) {
	t.Helper()
	dir := filepath.Join(home, ".minimax")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`defaultModel: custom_provider:%s/%s
custom_provider:
  %s:
    api: openai-compatible
    options:
      baseURL: %s
      apiKey: synthetic-goal-test-key
    models:
      %s:
        reasoning: %t
`, provider, model, provider, baseURL, model, reasoning)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeGoalTestCodexConfig(t *testing.T, home, model string) {
	t.Helper()
	dir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("model = %q\nmodel_reasoning_effort = \"medium\"\n", model)
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sampleCodingOffer() uiprotocol.ChatGoalOffer {
	return uiprotocol.ChatGoalOffer{
		OfferID:   "offer-coding-01",
		CommandID: "chat-cmd-01",
		Draft: uiprotocol.GoalStartDraft{
			Title:       "补齐健康检查端点",
			Objective:   "为服务新增 /healthz 端点并确保 README 记录说明",
			Constraints: []string{"不改动公共 API 签名"},
			Acceptance:  []string{"README.md 包含 /healthz 说明"},
		},
		Steps: []string{"阅读现有路由", "实现 /healthz 处理函数", "更新 README.md 并通过核验"},
		Dimensions: uiprotocol.BoardDimensions{
			Deliverable: "code_patch",
			Intent:      "modify_code",
		},
		Assertions: []uiprotocol.ChatGoalAssertion{
			{
				Kind: uiprotocol.ChatGoalAssertionFileContains,
				Name: "文档含健康检查说明",
				Path: "README.md",
				Text: "/healthz",
			},
		},
	}
}

func codingManualOptions(execReady bool) []uiprotocol.GoalsPreviewManualOption {
	codingStatus := uiprotocol.GoalsPreviewNeedsConfig
	codingLabel := "待配置"
	codingReason := "套件已授权，但执行条件未齐：未连接执行服务。"
	var agents []string
	if execReady {
		codingStatus = uiprotocol.GoalsPreviewReady
		codingLabel = "已就绪"
		codingReason = "执行服务、执行档位、编码工程与独立验收器均已核实可用。"
		agents = []string{"mcode"}
	}
	return []uiprotocol.GoalsPreviewManualOption{
		{
			SuiteID:       uiprotocol.SuiteCodingID,
			SuiteRevision: uiprotocol.SuiteCodingRevision,
			Name:          "编程基础套件",
			Summary:       "隔离副本编程与独立验收",
			Mode:          "coding_dag",
			Status:        codingStatus,
			StatusLabel:   codingLabel,
			Reason:        codingReason,
			Required:      []string{"docker", "coding_dag", "independent_verifier"},
			Effects:       []string{"在隔离副本生成补丁", "调用独立验收器"},
			Agents:        agents,
		},
		{
			SuiteID:       uiprotocol.SuiteCustomerServiceID,
			SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
			Name:          "售前客服套件",
			Summary:       "生成待审草稿",
			Mode:          "draft",
			Status:        uiprotocol.GoalsPreviewNeedsConfig,
			StatusLabel:   "待配置",
			Reason:        "当前工作区尚未配置有效正式单店资料，请先在单店资料管理中预检并确认发布。",
			Required:      []string{"knowledge_catalog"},
			Effects:       []string{"生成待审草稿，不外发"},
		},
	}
}

func ephemeralPreviewOut(paths backendlaunch.ManagedPaths, draft uiprotocol.GoalStartDraft) uiprotocol.GoalsPreviewOut {
	return uiprotocol.GoalsPreviewOut{
		Draft: draft,
		Dimensions: &uiprotocol.BoardDimensions{
			Deliverable: "code_patch",
			Intent:      "modify_code",
		},
		Workspace: &uiprotocol.WorkspaceIdentityOut{
			WorkspaceID: paths.WorkspaceID,
			Label:       "sample-app",
			Status:      uiprotocol.WorkspaceStatusExplicit,
		},
		Suggestion: &uiprotocol.SuiteSuggestion{
			Recommended:    uiprotocol.SuiteCodingID,
			RecommendedRev: uiprotocol.SuiteCodingRevision,
			Status:         "recommended",
			DecidedBy:      "dimension_tree",
			Reason:         "命中编程维度（code_patch/implement）",
			Candidates: []uiprotocol.SuiteCandidate{
				{SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision, Name: "编程基础套件", Reason: "匹配代码补丁交付"},
			},
		},
		ManualOptions: codingManualOptions(false),
		Execution: &uiprotocol.GoalsPreviewExecutionOut{
			Available:    false,
			Reason:       "自动模式临时后台未连接持久执行服务",
			Profiles:     []uiprotocol.TaskProfileOut{},
			Workspaces:   []uiprotocol.TaskWorkspaceOut{},
			Verifiers:    []uiprotocol.TaskVerifierOut{},
			Combinations: []uiprotocol.TaskCombinationOut{},
			Gaps: []string{
				"未连接执行服务",
				"没有实际可用的执行档位（Agent/模型）",
				"没有已登记的编码工程",
				"没有与工程绑定的独立验收器",
			},
		},
	}
}

func registeredPreviewOut(paths backendlaunch.ManagedPaths, draft uiprotocol.GoalStartDraft) uiprotocol.GoalsPreviewOut {
	return uiprotocol.GoalsPreviewOut{
		Draft: draft,
		Dimensions: &uiprotocol.BoardDimensions{
			Deliverable: "code_patch",
			Intent:      "modify_code",
		},
		Workspace: &uiprotocol.WorkspaceIdentityOut{
			WorkspaceID:    paths.WorkspaceID,
			Label:          "sample-app",
			Status:         uiprotocol.WorkspaceStatusExplicit,
			ConfigRevision: "cfg-rev-101",
			ProjectCount:   1,
		},
		Suggestion: &uiprotocol.SuiteSuggestion{
			Recommended:    uiprotocol.SuiteCodingID,
			RecommendedRev: uiprotocol.SuiteCodingRevision,
			Status:         "recommended",
			DecidedBy:      "dimension_tree",
			Reason:         "命中编程维度（code_patch/implement）",
		},
		ManualOptions: codingManualOptions(true),
		Execution: &uiprotocol.GoalsPreviewExecutionOut{
			Available:      true,
			ConfigRevision: "cfg-rev-101",
			Profiles: []uiprotocol.TaskProfileOut{
				{
					Ref:         "mcode-primary",
					Label:       "mcode · real-model",
					Agent:       "mcode",
					Model:       "real-model-x",
					ModelRef:    "m:provider:real-model-x",
					Digest:      "prof-dig-1",
					Network:     true,
					NetworkMode: "host-proxy",
					Destination: "zai-max · https://api.example.invalid",
					Available:   true,
				},
			},
			Workspaces: []uiprotocol.TaskWorkspaceOut{
				{Ref: "ws-sample", Label: "sample-app", VerifierRefs: []string{"project-checks"}},
			},
			Verifiers: []uiprotocol.TaskVerifierOut{
				{Ref: "project-checks", Label: "项目核验器", Digest: "ver-dig-1", AllowedPaths: []string{"README.md"}, Checks: []string{"check.js"}, Bound: true},
			},
			Combinations: []uiprotocol.TaskCombinationOut{
				{
					WorkspaceRef:   "ws-sample",
					WorkspaceLabel: "sample-app",
					VerifierRef:    "project-checks",
					VerifierLabel:  "项目核验器",
					VerifierDigest: "ver-dig-1",
					AllowedPaths:   []string{"README.md"},
					Checks:         []string{"check.js"},
				},
			},
		},
	}
}

// TestGoalHostPlanRegisteredBackendUniqueBinding 验证已登记执行服务优先核对唯一工程/档位/验收绑定。
func TestGoalHostPlanRegisteredBackendUniqueBinding(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	_, root, paths := setupIsolatedGoalEnv(t)
	srv := newGoalMockServer(t, "b-managed-1")
	srv.previewFunc = func(args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		return registeredPreviewOut(paths, args.Draft), nil
	}
	caps := uiprotocol.CapabilitiesOut{
		Base: uiprotocol.Base{InstanceID: "b-managed-1"},
		Workspace: &uiprotocol.WorkspaceIdentityOut{
			WorkspaceID:    paths.WorkspaceID,
			Label:          "sample-app",
			Status:         uiprotocol.WorkspaceStatusExplicit,
			ConfigRevision: "cfg-rev-101",
		},
		Tasks: uiprotocol.TasksCapabilities{
			ExecutionAvailable: true,
			Mode:               uiprotocol.TaskModePersistent,
		},
	}

	host := newGoalHost(srv.client(t), caps, root, "mcode")
	defer func() { _ = host.Close() }()

	// 已登记后端即使提议不带 assertions 也可复用已绑定的独立验收器。
	offer := sampleCodingOffer()
	offer.Assertions = nil
	plan, err := host.Plan(context.Background(), offer)
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if !plan.Ready || len(plan.Gaps) != 0 {
		t.Fatalf("期望已登记唯一绑定 Ready=true，实际 ready=%v gaps=%v", plan.Ready, plan.Gaps)
	}
	if plan.StartArgs.ProfileRef != "mcode-primary" ||
		plan.StartArgs.WorkspaceRef != "ws-sample" ||
		plan.StartArgs.VerifierRef != "project-checks" ||
		plan.StartArgs.ExpectedConfigRevision != "cfg-rev-101" {
		t.Fatalf("StartArgs 引用未对齐真实登记：%+v", plan.StartArgs)
	}
	joined := strings.Join(plan.Summary, "\n")
	for _, want := range []string{"m:provider:real-model-x", "real-model-x", "zai-max", "project-checks"} {
		if !strings.Contains(joined, want) {
			t.Errorf("已登记摘要缺少真实字段 %q：\n%s", want, joined)
		}
	}
}

func TestGoalHostPlanDefersWeakCodingSuggestion(t *testing.T) {
	_, root, paths := setupIsolatedGoalEnv(t)
	srv := newGoalMockServer(t, "b-scope")
	srv.previewFunc = func(args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		out := registeredPreviewOut(paths, args.Draft)
		out.Suggestion.DecidedBy = "bm25"
		out.Scope = &uiprotocol.GoalsPreviewScopeOut{
			Status:  uiprotocol.GoalsPreviewPlanningOnly,
			Summary: "可以先规划或明确选择已登记能力。",
		}
		return out, nil
	}
	host := newGoalHost(srv.client(t), uiprotocol.CapabilitiesOut{
		Base:  uiprotocol.Base{InstanceID: "b-scope"},
		Tasks: uiprotocol.TasksCapabilities{ExecutionAvailable: true, Mode: uiprotocol.TaskModePersistent},
	}, root, "mcode")
	defer func() { _ = host.Close() }()
	offer := sampleCodingOffer()
	offer.Assertions = nil
	plan, err := host.Plan(context.Background(), offer)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Ready || plan.StartArgs.SuiteID != "" || !strings.Contains(strings.Join(plan.Gaps, " "), "先规划") ||
		plan.Preview.Suggestion.Recommended != uiprotocol.SuiteCodingID {
		t.Fatalf("弱候选保留证据但不能代选或委托：ready=%v suite=%q gaps=%v", plan.Ready, plan.StartArgs.SuiteID, plan.Gaps)
	}
}
