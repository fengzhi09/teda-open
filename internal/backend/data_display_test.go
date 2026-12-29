package backend

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"teda/internal/uiprotocol"
)

const testProgressQuery = `{"version":1,"template":"bar","source":"project_progress"}`

func TestWebDataDisplayManagedBinding(t *testing.T) {
	handoff := &fakeManagedHandoff{}
	s := newWebHandoffTestServer(t, handoff)
	workspace := s.svc.boardWorkspaceID()
	target := newReadyTarget("managed-display", workspace)
	managed := &fakeManagedSession{target: target, expiresAt: s.clock.Now().Add(WebSessionTTL)}
	handoff.setOpenSession(managed, nil)
	handoff.setProbe(WebManagedStatus{State: WebManagedStateReady, Target: &target})

	s.open()
	cookie, session, _, _ := s.session(nil)
	switchRequest, _ := json.Marshal(map[string]string{"action": "switch", "expected_instance_id": target.InstanceID})
	resp, raw := s.webHandoffRequest(cookie, session.CSRF, string(switchRequest))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("受管交接失败：%s", raw)
	}
	switched := decodeHandoffOut(t, raw)
	read := func(project, instance string) (*http.Response, []byte) {
		t.Helper()
		return s.callWebAPI(cookie, switched.CSRF, uiprotocol.FuncDataDisplayRead, map[string]any{
			"instance_id": instance, "workspace_id": project, "query": json.RawMessage(testProgressQuery),
		}, nil)
	}
	if resp, raw := read("another-project", target.InstanceID); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("受管入口接受了错配工程：status=%d body=%s", resp.StatusCode, raw)
	}
	if resp, raw := read(workspace, session.InstanceID); resp.StatusCode != http.StatusConflict {
		t.Fatalf("受管入口接受了旧实例：status=%d body=%s", resp.StatusCode, raw)
	}
	if managed.callCount() != 0 {
		t.Fatal("受管入口转发了错配工程或旧实例")
	}

	downstream := uiprotocol.DataDisplayReadOut{
		Base:        uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: "web-req-1", InstanceID: target.InstanceID},
		WorkspaceID: workspace,
	}
	success, _ := json.Marshal(downstream)
	managed.setCallResponse(http.StatusOK, success)
	if resp, raw := read(workspace, target.InstanceID); resp.StatusCode != http.StatusOK || !bytes.Equal(raw, success) {
		t.Fatalf("受管入口未透传同工程回执：status=%d body=%s", resp.StatusCode, raw)
	}
	downstream.WorkspaceID = "wrong-response-project"
	wrong, _ := json.Marshal(downstream)
	managed.setCallResponse(http.StatusOK, wrong)
	if resp, raw := read(workspace, target.InstanceID); resp.StatusCode != http.StatusConflict || bytes.Contains(raw, []byte(downstream.WorkspaceID)) {
		t.Fatalf("受管入口透传了错配回执：status=%d body=%s", resp.StatusCode, raw)
	}
}
