package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"

	"teda/internal/uiprotocol"
)

func isGoalConversationFunction(name string) bool {
	return name == uiprotocol.FuncGoalConversationSend || name == uiprotocol.FuncGoalConversationGet
}

func goalConversationRoute[A, V any](name string, handle func(*Service, context.Context, A) (V, *uiprotocol.Problem)) routeHandler {
	route := typedRoute(handle)
	return func(ctx context.Context, svc *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
		if prob := guardGoalConversationKeys(name, raw); prob != nil {
			return nil, prob
		}
		return route(ctx, svc, raw, base)
	}
}

func guardGoalConversationKeys(name string, raw []byte) *uiprotocol.Problem {
	valid := []string{"api_version", "request_id", "expected_workspace_id", "expected_backend_instance_id", "goal_id", "agent_ref", "command_id", "topic_id"}
	if name == uiprotocol.FuncGoalConversationSend {
		valid = append(valid, "goal_revision", "text", "budget_approval", "context_command_ids", "topic_title", "target_agent_ref", "pin_context_refs", "exclude_context_refs")
	} else {
		valid = append(valid, "after_sequence", "limit")
	}
	if !validRequestKeys(raw, valid) {
		return problem(uiprotocol.CodeInvalidArgument, "目标对话入参含无效、重复或未登记字段。", false)
	}
	return nil
}

func validRequestKeys(raw []byte, valid []string) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool, len(valid))
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || !slices.Contains(valid, key) || seen[key] {
			return false
		}
		seen[key] = true
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || bytes.Equal(value, []byte("null")) {
			return false
		}
	}
	return true
}

func verifyGoalConversationWorkspace(ctx context.Context, workspace, expected string) *uiprotocol.Problem {
	if expected == "" {
		if clientChannelOf(ctx) != "web" {
			return nil
		}
		return problem(uiprotocol.CodeInvalidArgument, "目标对话需要网页会话的工作空间标识。", false)
	}
	if !validWorkspaceID(expected) {
		return problem(uiprotocol.CodeInvalidArgument, "目标对话的工作空间标识无效。", false)
	}
	if expected != workspace {
		return problem(uiprotocol.CodeAccessDenied, "目标对话所属工程与当前会话不匹配。", false)
	}
	return nil
}

func guardWebGoalConversationBinding(ctx context.Context, req webAPIRequest, workspace, instance string) *uiprotocol.Problem {
	if prob := guardGoalConversationKeys(req.FuncName, req.FuncArgs); prob != nil {
		return prob
	}
	var expectedWorkspace, expectedInstance string
	if req.FuncName == uiprotocol.FuncGoalConversationSend {
		var in uiprotocol.GoalConversationSendArgs
		if prob := decodeArgs(req.FuncArgs, &in); prob != nil {
			return prob
		}
		expectedWorkspace, expectedInstance = in.ExpectedWorkspaceID, in.ExpectedBackendInstanceID
	} else {
		var in uiprotocol.GoalConversationGetArgs
		if prob := decodeArgs(req.FuncArgs, &in); prob != nil {
			return prob
		}
		expectedWorkspace, expectedInstance = in.ExpectedWorkspaceID, in.ExpectedBackendInstanceID
	}
	if prob := verifyGoalConversationWorkspace(withClientChannel(ctx, "web"), workspace, expectedWorkspace); prob != nil {
		return prob
	}
	if expectedInstance == "" {
		return problem(uiprotocol.CodeInvalidArgument, "目标对话需要网页会话的后台实例标识。", false)
	}
	return guardInstance(instance, expectedInstance)
}
