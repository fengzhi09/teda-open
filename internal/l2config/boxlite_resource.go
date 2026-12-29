package l2config

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"

	"teda/internal/boxlite"
	"teda/internal/builtins"
	"teda/internal/execution"
	"teda/internal/resourceapi"
	"teda/internal/runmodel"
	"teda/internal/suitemcp"
)

func openBoxLiteResources(ctx context.Context, workspace ResolvedWorkspace, agent string, spec runmodel.RunSpec, checkRun func(context.Context) error) (*execution.BoxLiteResources, error) {
	sop := spec.Spec.CodingSOP
	if sop == nil || !sop.Enabled || sop.GoalID == "" {
		return nil, nil
	}
	denied := configErr("BoxLite 缺少当前运行与目标委托的资源授权")
	suiteRev := strconv.Itoa(builtins.SuiteCodingRevision)
	if workspace.ID == "" || spec.Task == "" || spec.Run == "" || spec.GrantEpoch == 0 || sop.InvocationID == "" ||
		sop.ReleaseRef != builtins.SuiteCodingID+"@"+suiteRev || checkRun == nil || checkRun(ctx) != nil {
		return nil, denied
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(secret[:])
	var projectFiles *resourceapi.ProjectFileConfig
	policy, state := os.Getenv(resourceapi.ProjectFilePolicyEnv), os.Getenv(resourceapi.ProjectFileStateEnv)
	if resourceapi.ProjectFilesSupported && (policy == "") != (state == "") {
		return nil, configErr("项目文件授权需要同时配置 TEDA_PROJECT_FILE_POLICY 与 TEDA_PROJECT_FILE_STATE")
	}
	if resourceapi.ProjectFilesSupported && policy != "" {
		var excluded []string
		for _, root := range append([]string{spec.Spec.Workspace.Root}, spec.Spec.Workspace.ReadOnly...) {
			if root != "" && root != workspace.Root {
				excluded = append(excluded, root)
			}
		}
		projectFiles = &resourceapi.ProjectFileConfig{
			PolicyFile: policy, StateDir: state, CheckRun: checkRun,
			TrackSession: true, ReadOnly: true, ExcludedSourceRoots: excluded,
		}
	}
	runtime, err := suitemcp.Open(ctx, suitemcp.Config{
		WorkspaceID: workspace.ID, WorkspaceDir: workspace.Root,
		GoalID: sop.GoalID, InvocationID: sop.InvocationID,
		SuiteID: builtins.SuiteCodingID, SuiteRevision: suiteRev, Token: token,
		TaskBinding:  &suitemcp.TaskBinding{TaskID: string(spec.Task), Agent: agent},
		ProjectFiles: projectFiles,
	})
	if err != nil {
		return nil, denied
	}
	closeGateway := func() {
		runtime.Authorizer().Revoke()
		_ = runtime.Close()
	}
	check := func(ctx context.Context) error {
		if err := checkRun(ctx); err != nil {
			return err
		}
		if _, _, err := runtime.Authorizer().ResolveToken(ctx, token); err != nil {
			return err
		}
		return runtime.Dispatcher().CheckProjectFileSession()
	}
	if check(ctx) != nil {
		closeGateway()
		return nil, denied
	}
	tools := []string{
		resourceapi.ToolSearch, resourceapi.ToolFetch, resourceapi.ToolSkillList, resourceapi.ToolSkillGet,
		resourceapi.ToolGuide, suitemcp.ToolCodingWorkflow,
	}
	if projectFiles != nil {
		tools = append(tools, resourceapi.ToolProjectFileInspect, resourceapi.ToolProjectFileRead)
	}
	handler, err := runtime.Dispatcher().NativeResourceHandler(tools...)
	if err != nil {
		closeGateway()
		return nil, err
	}
	return &execution.BoxLiteResources{
		Check: check, Close: closeGateway,
		Forward: func(ctx context.Context, call boxlite.Call) (boxlite.Reply, error) {
			if err := runtime.Dispatcher().CheckProjectFileSession(); err != nil {
				return boxlite.Reply{}, err
			}
			reply, err := serveBoxLiteMCP(ctx, call, handler, token)
			if revoked := runtime.Dispatcher().CheckProjectFileSession(); revoked != nil {
				return boxlite.Reply{}, revoked
			}
			return reply, err
		},
	}, nil
}

func serveBoxLiteMCP(ctx context.Context, call boxlite.Call, handler http.Handler, token string) (boxlite.Reply, error) {
	version := call.Headers["mcp-protocol-version"]
	const codexProtocolOffer = "2025-06-18"
	if call.Route != boxlite.MCP || call.Headers["mcp-session-id"] != "" || call.Headers["content-encoding"] != "" ||
		(version != "" && version != resourceapi.ProtocolVersion && version != resourceapi.NativeProtocolVersion && version != codexProtocolOffer) {
		return boxlite.Reply{Status: http.StatusBadRequest}, nil
	}
	if call.Method == http.MethodPost {
		var msg struct {
			JSONRPC string `json:"jsonrpc"`
			Method  string `json:"method"`
			Params  struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if err := json.Unmarshal(call.Body, &msg); err != nil || msg.JSONRPC != "2.0" {
			return boxlite.Reply{Status: http.StatusBadRequest}, nil
		}
		switch msg.Method {
		case "initialize":
			offer := msg.Params.ProtocolVersion
			if (offer != resourceapi.NativeProtocolVersion && offer != codexProtocolOffer) || (version != "" && version != offer) {
				return boxlite.Reply{Status: http.StatusBadRequest}, nil
			}
			if version == codexProtocolOffer {
				version = ""
			}
		case "notifications/initialized", "notifications/cancelled", "ping", "server/discover", "tools/list", "tools/call", "resources/list", "resources/read", "resources/templates/list", "skills/list", "skills/get":
		default:
			return boxlite.Reply{Status: http.StatusForbidden}, nil
		}
	}
	if version == codexProtocolOffer {
		return boxlite.Reply{Status: http.StatusBadRequest}, nil
	}
	request, err := http.NewRequestWithContext(ctx, call.Method, "http://127.0.0.1/mcp", bytes.NewReader(call.Body))
	if err != nil {
		return boxlite.Reply{}, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", call.Headers["accept"])
	request.Header.Set("Content-Type", call.Headers["content-type"])
	if version != "" {
		request.Header.Set("Mcp-Protocol-Version", version)
	}
	for _, header := range []string{"mcp-method", "mcp-name"} {
		if value, exists := call.Headers[header]; exists {
			request.Header.Set(header, value)
		}
	}
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	return boxlite.Reply{
		Status: result.Code, Body: result.Body.Bytes(),
		Headers: map[string]string{
			"content-type": result.Header().Get("Content-Type"), "allow": result.Header().Get("Allow"),
			"cache-control": "no-store",
		},
	}, nil
}
