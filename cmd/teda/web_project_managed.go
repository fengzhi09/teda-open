package main

import (
	"net/http"
	"strings"

	"teda/internal/backend"
	"teda/internal/uiprotocol"
)

func checkProjectManagedPrepare(w http.ResponseWriter, project webProjectInfo, raw []byte) bool {
	var req backend.WebManagedPrepareRequest
	if uiprotocol.DecodeStrict(raw, &req) != nil {
		writeProjectProblem(w, project.InstanceID, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "受管准备请求格式无效。")
		return false
	}
	if req.WorkspaceID != project.WorkspaceID {
		writeProjectProblem(w, project.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "准备请求所属工程与当前会话不匹配。")
		return false
	}
	return true
}

func isProjectManagedEndpoint(path string) bool {
	switch path {
	case "/web/managed/preflight", "/web/managed/prepare", "/web/handoff":
		return true
	default:
		return false
	}
}

// The transport proves the physical host. Only that host can attest the active
// instance from the authenticated session; the browser's request cannot select it.
func validProjectResponse(project webProjectInfo, path string, request []byte, resp *http.Response, raw []byte, instance, csrf string) bool {
	active := project.InstanceID
	if values := resp.Header.Values(backend.WebSessionInstanceHeader); len(values) != 0 {
		if len(values) != 1 || values[0] == "" {
			return false
		}
		active = values[0]
	}
	if resp.StatusCode != http.StatusOK {
		return instance == project.InstanceID || instance == active
	}
	switch path {
	case "/web/session":
		var out backend.WebSessionOut
		return uiprotocol.DecodeStrict(raw, &out) == nil && out.InstanceID == active && out.CSRF != "" && !out.ExpiresAt.IsZero() &&
			validProjectHandoffHint(project, out.InstanceID, out.Handoff)
	case "/web/managed/preflight":
		var out backend.WebManagedPreflightOut
		return uiprotocol.DecodeStrict(raw, &out) == nil && out.WorkspaceID == project.WorkspaceID &&
			(!out.Running || (out.InstanceID != "" && out.ConfigRevision != ""))
	case "/web/managed/prepare":
		var in backend.WebManagedPrepareRequest
		var out backend.WebManagedPrepareOut
		return uiprotocol.DecodeStrict(request, &in) == nil && uiprotocol.DecodeStrict(raw, &out) == nil &&
			in.WorkspaceID == project.WorkspaceID && out.WorkspaceID == project.WorkspaceID &&
			out.PlanDigest != "" && out.PlanDigest == in.PlanDigest && out.Running && out.Registered && out.InstanceID != "" && out.ConfigRevision != ""
	case "/web/handoff":
		var out backend.WebHandoffOut
		var in struct {
			Action                 string `json:"action"`
			ExpectedInstanceID     string `json:"expected_instance_id"`
			ExpectedConfigRevision string `json:"expected_config_revision"`
		}
		if uiprotocol.DecodeStrict(request, &in) != nil || uiprotocol.DecodeStrict(raw, &out) != nil ||
			out.PreviousInstanceID != active || out.CSRF == "" || out.ExpiresAt.IsZero() || out.Handoff == nil ||
			!validProjectHandoffHint(project, out.InstanceID, out.Handoff) {
			return false
		}
		if out.Switched != (out.CSRF != csrf) || (!out.Switched && out.InstanceID != active) {
			return false
		}
		if strings.TrimSpace(in.Action) == "revoke" {
			return out.Revoked && out.InstanceID == project.InstanceID && out.Handoff.State == backend.WebManagedStatePaused
		}
		return !out.Revoked && out.InstanceID != project.InstanceID && out.Handoff.State == backend.WebManagedStateActive &&
			(strings.TrimSpace(in.ExpectedInstanceID) == "" || strings.TrimSpace(in.ExpectedInstanceID) == out.InstanceID) &&
			(strings.TrimSpace(in.ExpectedConfigRevision) == "" || strings.TrimSpace(in.ExpectedConfigRevision) == out.Handoff.ConfigRevision)
	default:
		return instance == active
	}
}

func validProjectHandoffHint(project webProjectInfo, instance string, hint *backend.WebHandoffHint) bool {
	if hint != nil && ((hint.WorkspaceID != "" && hint.WorkspaceID != project.WorkspaceID) ||
		(hint.TargetInstance != "" && (hint.WorkspaceID != project.WorkspaceID || hint.ConfigRevision == ""))) {
		return false
	}
	if instance != project.InstanceID {
		return hint != nil && hint.State == backend.WebManagedStateActive && hint.WorkspaceID == project.WorkspaceID &&
			hint.TargetInstance == instance && hint.ConfigRevision != ""
	}
	return hint == nil || hint.State != backend.WebManagedStateActive
}
