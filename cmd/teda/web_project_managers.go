package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"teda/internal/backend"
	"teda/internal/uiprotocol"
)

type projectWebCall struct {
	FuncName string          `json:"func_name"`
	FuncArgs json.RawMessage `json:"func_args"`
}

func checkProjectManagersRead(w http.ResponseWriter, r *http.Request, project webProjectInfo, body, argsRaw []byte, fixedInstance bool) *uiprotocol.ManagersReadArgs {
	args, err := uiprotocol.DecodeManagersReadArgs(argsRaw)
	revisions := r.Header.Values(uiprotocol.UIRevisionHeader)
	switch {
	case err != nil || !exactProjectManagersEnvelope(body):
		writeProjectProblem(w, project.InstanceID, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "管理器请求须包含有效的工程、后台实例和视图。")
	case args.APIVersion != uiprotocol.APIVersion || len(revisions) > 1 ||
		(len(revisions) == 1 && revisions[0] != "" && revisions[0] != uiprotocol.UIRevisionCurrent):
		writeProjectProblem(w, project.InstanceID, http.StatusBadRequest, uiprotocol.CodeVersionUnsupported, "管理器请求使用了不支持的协议版本。")
	case args.WorkspaceID != project.WorkspaceID:
		writeProjectProblem(w, project.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "管理器请求所属工程与网页会话不匹配。")
	case fixedInstance && args.ExpectedBackendInstanceID != project.InstanceID:
		writeProjectProblem(w, project.InstanceID, http.StatusConflict, uiprotocol.CodeBackendChanged, "管理器请求绑定的后台实例已变更。")
	default:
		return &args
	}
	return nil
}

func exactProjectManagersEnvelope(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	fields := map[string]bool{"func_name": true, "func_args": true}
	for decoder.More() {
		token, err := decoder.Token()
		key, _ := token.(string)
		if err != nil || !fields[key] || decoder.Decode(new(json.RawMessage)) != nil {
			return false
		}
		delete(fields, key)
	}
	return len(fields) == 0
}

func readCreatorManagers(w http.ResponseWriter, r *http.Request, creator webProjectBinding, cookie string, args uiprotocol.ManagersReadArgs) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	csrf := r.Header.Get(backend.WebCSRFHeader)
	if verifyCreatorSession(ctx, w, creator, cookie, csrf).IsZero() {
		return
	}
	out, err := backend.PublicManagerCatalog(ctx, args.View)
	if err != nil {
		writeProjectProblem(w, creator.info.InstanceID, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法读取系统目录。")
		return
	}
	if verifyCreatorSession(ctx, w, creator, cookie, csrf).IsZero() {
		return
	}
	out.Base = uiprotocol.Base{APIVersion: args.APIVersion, RequestID: args.RequestID, InstanceID: creator.info.InstanceID}
	out.WorkspaceID = creator.info.WorkspaceID
	out.ObservedAt = time.Now().UTC().Format(time.RFC3339)
	if out.BSP != nil {
		out.BSP.WorkspaceID = out.WorkspaceID
	}
	writeProjectJSON(w, out)
}

func decodeProjectManagersRead(raw []byte, args uiprotocol.ManagersReadArgs) (uiprotocol.ManagersReadOut, bool) {
	var out uiprotocol.ManagersReadOut
	if uiprotocol.DecodeStrict(raw, &out) != nil || out.APIVersion != args.APIVersion || out.RequestID != args.RequestID ||
		out.WorkspaceID != args.WorkspaceID || out.InstanceID != args.ExpectedBackendInstanceID {
		return out, false
	}
	if _, err := time.Parse(time.RFC3339, out.ObservedAt); err != nil {
		return out, false
	}
	switch args.View {
	case uiprotocol.ManagerViewMCP:
		return out, out.MCP != nil && out.BSP == nil
	case uiprotocol.ManagerViewBSP:
		return out, out.BSP != nil && out.MCP == nil && out.BSP.WorkspaceID == out.WorkspaceID
	default:
		return out, false
	}
}

func writeProjectManagersError(w http.ResponseWriter, status int, raw []byte, args uiprotocol.ManagersReadArgs, hostInstance string) {
	var out uiprotocol.ErrorResponse
	if uiprotocol.DecodeStrict(raw, &out) != nil || out.APIVersion != args.APIVersion ||
		(out.InstanceID != args.ExpectedBackendInstanceID && out.InstanceID != hostInstance) || (out.RequestID != "" && out.RequestID != args.RequestID) {
		writeProjectUnavailable(w, args.ExpectedBackendInstanceID)
		return
	}
	message := "暂时无法读取此工程的管理器。"
	switch status {
	case http.StatusUnauthorized:
		if out.Error.Code != uiprotocol.CodeUnauthenticated {
			writeProjectUnavailable(w, args.ExpectedBackendInstanceID)
			return
		}
		message = "工程网页会话已失效，请刷新网页。"
	case http.StatusForbidden:
		out.Error.Code = uiprotocol.CodeAccessDenied
		message = "当前网页会话无权读取此工程的管理器。"
	case http.StatusConflict:
		if out.Error.Code != uiprotocol.CodeConflict {
			out.Error.Code = uiprotocol.CodeBackendChanged
		}
		message = "工程或权限状态已变更，请重新读取管理器。"
	default:
		status = http.StatusServiceUnavailable
		out.Error.Code = uiprotocol.CodeDependencyUnavailable
	}
	out.RequestID = args.RequestID
	out.Error.Message = message
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}

func creatorCapabilities(raw []byte, creator webProjectInfo) ([]byte, error) {
	var caps uiprotocol.CapabilitiesOut
	if uiprotocol.DecodeStrict(raw, &caps) != nil || caps.Workspace == nil || caps.Workspace.WorkspaceID != creator.WorkspaceID {
		return nil, errors.New("创建入口的能力回执与工作区不匹配")
	}
	caps.Functions = []string{uiprotocol.FuncCapabilitiesGet, uiprotocol.FuncManagersRead}
	caps.Unavailable = []uiprotocol.UnavailableCapability{}
	return json.Marshal(caps)
}
