package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/backend"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type projectGoalsStartStream struct {
	args     uiprotocol.GoalsStartArgs
	session  *projectGoalsStartSession
	material *projectGoalsStartMaterial
}

func (h *webProjectsHandler) negotiateProjectGoalsStart(r *http.Request, p webProjectBinding, path, cookie string, body []byte) *projectGoalsStartStream {
	accept := r.Header.Values("Accept")
	if path != "/web/api" || len(accept) != 1 || strings.TrimSpace(accept[0]) != uiprotocol.GoalsStartStreamMediaType {
		return nil
	}
	var call projectWebCall
	var args uiprotocol.GoalsStartArgs
	if uiprotocol.DecodeStrict(body, &call) != nil || call.FuncName != uiprotocol.FuncGoalsStart ||
		uiprotocol.DecodeStrict(call.FuncArgs, &args) != nil || !args.Confirmed ||
		strings.TrimSpace(args.SuiteID) != uiprotocol.SuiteCustomerServiceID ||
		strings.TrimSpace(args.ExpectedBackendInstanceID) != p.info.InstanceID {
		return nil
	}
	workspace := strings.TrimSpace(args.ExpectedWorkspaceID)
	if workspace != "" && workspace != p.info.WorkspaceID {
		return nil
	}
	session := h.projectGoalsStartSession(p, cookie)
	if session == nil || session.binding != makeWebRouteSessionBinding(cookie, r.Header.Get(backend.WebCSRFHeader), p.info.InstanceID) ||
		!h.currentProjectGoalsStart(r, p, session) {
		return nil
	}
	return &projectGoalsStartStream{args: args, session: session}
}

func (h *webProjectsHandler) currentProjectGoalsStart(r *http.Request, p webProjectBinding, session *projectGoalsStartSession) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.currentProjectGoalsStartLocked(r, p, session)
}

func (h *webProjectsHandler) currentProjectGoalsStartLocked(r *http.Request, p webProjectBinding, session *projectGoalsStartSession) bool {
	current := h.projects[p.info.ID]
	return current.client == p.client && sameRouteTarget(current.info, p.info) &&
		session.live.Err() == nil && time.Now().Before(session.expires) && r.Context().Err() == nil
}

func (h *webProjectsHandler) publishProjectGoalsStart(r *http.Request, p webProjectBinding, start *projectGoalsStartStream) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.currentProjectGoalsStartLocked(r, p, start.session) {
		return false
	}
	if material := start.material; material != nil {
		if material.state == projectGoalsStartRevoked {
			return false
		}
		material.state = projectGoalsStartPublished
	}
	return true
}

func isProjectGoalsStartStream(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == uiprotocol.GoalsStartStreamMediaType
}

func (h *webProjectsHandler) forwardProjectGoalsStart(w http.ResponseWriter, r *http.Request, p webProjectBinding, cookie string, start *projectGoalsStartStream, resp *http.Response) {
	instance := p.info.InstanceID
	instances := resp.Header.Values(backend.WebSessionInstanceHeader)
	if resp.StatusCode != http.StatusOK || len(resp.Header.Values("Content-Type")) != 1 ||
		len(instances) != 1 || instances[0] != instance || len(resp.Header.Values("Set-Cookie")) != 0 {
		writeProjectUnavailable(w, instance)
		return
	}
	limited := &io.LimitedReader{R: resp.Body, N: uiclient.MaxResponseBytes + 1}
	lines := bufio.NewReader(limited)
	first, err := lines.ReadBytes('\n')
	var opening uiprotocol.GoalsStartOpeningEvent
	if err != nil || limited.N == 0 || !utf8.Valid(first) || uiprotocol.DecodeStrict(first, &opening) != nil ||
		!start.matchesOpening(p.info, opening) {
		if r.Context().Err() == nil {
			writeProjectUnavailable(w, instance)
		}
		return
	}
	openingJSON, err := json.Marshal(opening)
	if err != nil || !safeProjectGoalsStartLine(p, cookie, openingJSON) || !h.publishProjectGoalsStart(r, p, start) ||
		resp.Request.Context().Err() != nil {
		writeProjectUnavailable(w, instance)
		return
	}

	w.Header().Set("Content-Type", uiprotocol.GoalsStartStreamMediaType)
	encoder := json.NewEncoder(w)
	if encoder.Encode(json.RawMessage(openingJSON)) != nil || http.NewResponseController(w).Flush() != nil {
		return
	}
	// A missing terminal event invalidates the provisional opening on the client.
	last, err := lines.ReadBytes('\n')
	if err != nil || limited.N == 0 || !utf8.Valid(last) {
		return
	}
	terminal, failed := start.terminal(p.info, opening, last)
	if terminal == nil || !safeProjectGoalsStartLine(p, cookie, terminal) {
		return
	}
	if !failed {
		if _, err := lines.ReadByte(); err != io.EOF {
			return
		}
	}
	if resp.Request.Context().Err() != nil || !h.currentProjectGoalsStart(r, p, start.session) {
		return
	}
	_ = encoder.Encode(terminal)
}

func safeProjectGoalsStartLine(p webProjectBinding, cookie string, raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
		if value, ok := token.(string); ok && (p.client.ContainsToken(value) || strings.Contains(value, cookie)) {
			return false
		}
	}
}

func (s projectGoalsStartStream) matchesOpening(project webProjectInfo, event uiprotocol.GoalsStartOpeningEvent) bool {
	goal := strings.TrimSpace(s.args.GoalID)
	return event.Type == uiprotocol.GoalsStartEventOpening && event.InstanceID == project.InstanceID &&
		event.WorkspaceID == project.WorkspaceID && event.CommandID != "" && event.CommandID == strings.TrimSpace(s.args.CommandID) &&
		strings.TrimSpace(event.GoalID) != "" && (goal == "" || event.GoalID == goal) &&
		event.GoalSpecRevision > 0 && strings.TrimSpace(event.Draft) != ""
}

func (s projectGoalsStartStream) terminal(project webProjectInfo, opening uiprotocol.GoalsStartOpeningEvent, line []byte) (json.RawMessage, bool) {
	var event struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &event) != nil {
		return nil, false
	}
	switch event.Type {
	case uiprotocol.GoalsStartEventResult:
		var result uiprotocol.GoalsStartResultEvent
		var out uiprotocol.GoalsStartOut
		if uiprotocol.DecodeStrict(line, &result) != nil || uiprotocol.DecodeStrict(result.Result, &out) != nil ||
			out.APIVersion != uiprotocol.APIVersion || out.RequestID != s.args.RequestID || out.InstanceID != project.InstanceID ||
			out.Workspace == nil || out.Workspace.WorkspaceID != project.WorkspaceID ||
			out.CommandID != opening.CommandID || out.GoalID != opening.GoalID || out.GoalSpecRevision != opening.GoalSpecRevision ||
			out.GoalRevision < s.args.ExpectedGoalRevision || out.SuiteID != uiprotocol.SuiteCustomerServiceID ||
			out.SuiteRevision != strings.TrimSpace(s.args.SuiteRevision) || out.Presales == nil || out.Presales.Sent || out.Replayed {
			return nil, false
		}
		result.Result, _ = json.Marshal(out)
		raw, _ := json.Marshal(result)
		return raw, false
	case uiprotocol.GoalsStartEventError:
		var failure uiprotocol.GoalsStartErrorEvent
		if uiprotocol.DecodeStrict(line, &failure) != nil || failure.Error.APIVersion != uiprotocol.APIVersion ||
			failure.Error.InstanceID != project.InstanceID || failure.Error.Error.Code == "" ||
			(failure.Error.RequestID != "" && failure.Error.RequestID != s.args.RequestID) {
			return nil, false
		}
		raw, _ := json.Marshal(failure)
		return raw, true
	}
	return nil, false
}
