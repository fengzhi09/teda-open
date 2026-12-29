package backend

import (
	"context"
	"time"

	"teda/internal/uiprotocol"
)

type managerChatScopeKey struct{}

func managerChatScope(ctx context.Context) string {
	scope, _ := ctx.Value(managerChatScopeKey{}).(string)
	return scope
}

func usesWebProjectReadBinding(name string) bool {
	return name == uiprotocol.FuncBSPImportRead || name == uiprotocol.FuncBSPImportApply ||
		name == uiprotocol.FuncCodingPRRead || name == uiprotocol.FuncCodingPRApply ||
		name == uiprotocol.FuncPresalesSimulate || name == uiprotocol.FuncProfessionsRead || name == uiprotocol.FuncProfessionsApply || name == uiprotocol.FuncDataDisplayRead || name == uiprotocol.FuncManagersRead || name == uiprotocol.FuncBoardActivity || name == uiprotocol.FuncPresalesReplyRead || name == uiprotocol.FuncPresalesStartRead || name == uiprotocol.FuncGoalsStart
}

func decodeManagersRead(raw []byte) (uiprotocol.ManagersReadArgs, *uiprotocol.Problem) {
	args, err := uiprotocol.DecodeManagersReadArgs(raw)
	if err != nil {
		return args, problem(uiprotocol.CodeInvalidArgument, "管理器请求须包含有效的工程、后台实例和视图。", false)
	}
	if args.APIVersion != uiprotocol.APIVersion {
		return args, problem(uiprotocol.CodeVersionUnsupported, "不支持的 api_version。", false)
	}
	return args, nil
}

func guardManagersBinding(args uiprotocol.ManagersReadArgs, workspaceID, instanceID string) *uiprotocol.Problem {
	if workspaceID == "" || args.WorkspaceID != workspaceID {
		return problem(uiprotocol.CodeAccessDenied, "管理器请求所属工程与当前网页会话不匹配。", false)
	}
	return guardInstance(instanceID, args.ExpectedBackendInstanceID)
}

func matchesManagersRead(raw []byte, args uiprotocol.ManagersReadArgs) bool {
	var out uiprotocol.ManagersReadOut
	if uiprotocol.DecodeStrict(raw, &out) != nil || out.WorkspaceID != args.WorkspaceID ||
		out.APIVersion != args.APIVersion || out.RequestID != args.RequestID || out.InstanceID != args.ExpectedBackendInstanceID {
		return false
	}
	if _, err := time.Parse(time.RFC3339, out.ObservedAt); err != nil {
		return false
	}
	switch args.View {
	case uiprotocol.ManagerViewMCP:
		return out.MCP != nil && out.BSP == nil
	case uiprotocol.ManagerViewBSP:
		return out.MCP == nil && out.BSP != nil && out.BSP.WorkspaceID == args.WorkspaceID
	default:
		return false
	}
}

func managersReadRoute(ctx context.Context, s *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
	binding, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding)
	if !ok || clientChannelOf(ctx) != "web" || len(s.cfg.AllowFiles) != 0 {
		return nil, problem(uiprotocol.CodeAccessDenied, "读取管理器需要已授权的工程网页会话。", false)
	}
	args, prob := decodeManagersRead(raw)
	if prob != nil {
		return nil, prob
	}
	if prob := guardManagersBinding(args, binding.workspaceID, binding.instanceID); prob != nil {
		return nil, prob
	}
	if !binding.active() {
		return nil, problem(uiprotocol.CodeBackendChanged, "管理器会话已变更。请重新选择工程。", false)
	}

	out := uiprotocol.ManagersReadOut{WorkspaceID: binding.workspaceID}
	switch args.View {
	case uiprotocol.ManagerViewMCP:
		mcp := s.mcpInventory(ctx, binding.workspaceID)
		out.MCP = &mcp
	case uiprotocol.ManagerViewBSP:
		bsp, bspProblem := s.bspInventory(ctx, binding.workspaceID)
		out.BSP, prob = &bsp, bspProblem
	}
	if !binding.active() {
		return nil, problem(uiprotocol.CodeBackendChanged, "管理器会话已变更。请重新选择工程。", false)
	}
	if prob != nil {
		return nil, prob
	}
	out.ObservedAt = stamp(time.Now().UTC())
	return withBase(out, base, binding.instanceID), nil
}
