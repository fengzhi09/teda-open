package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"teda/internal/backend"
	"teda/internal/feedback"
	"teda/internal/l4route"
	"teda/internal/uiprotocol"
)

const webRouteRefHeader = uiprotocol.ProjectRouteRefHeader
const webRouteStaleCode = "ProjectRouteStale"

type webRouteMeasurement struct {
	identity   feedback.HostIdentity
	handlingID string
}

type webRouteConfirmation struct {
	measurement   *webRouteMeasurement
	browser       [32]byte
	objective     [32]byte
	creatorCookie [32]byte
	targetSession webRouteSessionBinding
	projects      []l4route.Project
	target        webProjectInfo
	commandID     string
	action        string
	expires       time.Time
	threshold     int
	goalsRouted   bool
	goalRouteRef  string
	goalID        string
}

func (h *webProjectsHandler) rememberRouteConfirmation(in uiprotocol.WebProjectRouteRequest, result l4route.Result, projects []l4route.Project, cookie, browser string, authorizedUntil time.Time, measurement *webRouteMeasurement) string {
	if result.Confusion == nil || *result.Confusion >= float64(result.Threshold) ||
		(result.Action != "new" && result.Action != "existing") {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.routeMatchesLocked(projects, result.Threshold, "") {
		return ""
	}
	cookieDigest := sha256.Sum256([]byte(cookie))
	browserDigest := sha256.Sum256([]byte(browser))
	var target webProjectInfo
	var targetSession webRouteSessionBinding
	if result.Action == "existing" {
		target = h.projects[result.ProjectID].info
		targetSession = h.routeSessionLocked(browserDigest, target.ID)
		if target.ID == "" || target.WorkspaceID == "" || targetSession.instanceID == "" ||
			h.creator == nil || h.routeSessionLocked(browserDigest, h.creator.info.ID).tokenDigest != cookieDigest {
			return ""
		}
	}
	for ref, item := range h.routeConfirmations {
		if time.Now().After(item.expires) || (item.action == "existing" && !h.routeIssuerCurrentLocked(item)) {
			delete(h.routeConfirmations, ref)
			continue
		}
		if item.creatorCookie == cookieDigest && item.targetSession == targetSession &&
			item.browser == browserDigest && item.action == result.Action && sameRouteTarget(item.target, target) &&
			item.matches(in.CommandID, in.Objective) && h.routeMatchesLocked(item.projects, item.threshold, "") {
			return ref
		}
	}

	if len(h.routeConfirmations) >= 64 {
		return ""
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	ref := hex.EncodeToString(nonce)
	if h.routeConfirmations == nil {
		h.routeConfirmations = make(map[string]webRouteConfirmation)
	}
	h.routeConfirmations[ref] = webRouteConfirmation{
		measurement: measurement, creatorCookie: cookieDigest, targetSession: targetSession, browser: browserDigest,
		objective: sha256.Sum256([]byte(in.Objective)),
		projects:  projects, target: target, commandID: in.CommandID, action: result.Action,
		threshold: result.Threshold, expires: earlierRouteDeadline(authorizedUntil, time.Now().Add(10*time.Minute)),
	}
	return ref
}

func (h *webProjectsHandler) routeMatchesLocked(projects []l4route.Project, threshold int, added string) bool {
	if h.effectiveRouteThreshold() != threshold {
		return false
	}
	count := 0
	for _, project := range h.info {
		if project.ID == added {
			continue
		}
		if count == len(projects) || project.ID != projects[count].ID || project.Label != projects[count].Label || project.Revision != projects[count].Revision {
			return false
		}
		count++
	}
	return count == len(projects)
}

func (h *webProjectsHandler) confirmCreatedProjectRoute(ctx context.Context, ref, cookie string, in uiprotocol.WebProjectCreateRequest, project webProjectInfo) {
	if ref == "" || project.GoalID == "" || h.creation == nil {
		return
	}
	// createProject holds the registry lock. The goal in this record was
	// accepted by the project's bound backend before it entered the index.
	record, found := h.creation.records[in.CommandID]
	if !found || !record.Created || record.ID != project.ID || record.GoalID != project.GoalID {
		return
	}
	h.mu.RLock()
	item := h.routeConfirmations[ref]
	valid := item.action == "new" && item.creatorCookie == sha256.Sum256([]byte(cookie)) &&
		item.matches(in.CommandID, in.Objective) && h.routeMatchesLocked(item.projects, item.threshold, project.ID)
	h.mu.RUnlock()
	if valid {
		h.recordRouteDisposition(ctx, item, project)
	}
}

func (h *webProjectsHandler) confirmProjectChatRoute(ctx context.Context, ref, browser, cookie, csrf string, project webProjectBinding, rawRequest, rawResponse []byte) {
	if ref == "" {
		return
	}
	var envelope uiprotocol.Request
	var args uiprotocol.ChatSendArgs
	var receipt uiprotocol.ChatOut
	if uiprotocol.DecodeStrict(rawRequest, &envelope) != nil || envelope.FuncName != uiprotocol.FuncChatSend ||
		uiprotocol.DecodeStrict(envelope.FuncArgs, &args) != nil ||
		uiprotocol.DecodeStrict(rawResponse, &receipt) != nil || !acceptedProjectRouteChat(args, receipt) {
		return
	}
	h.mu.RLock()
	item := h.routeConfirmations[ref]
	browserDigest := sha256.Sum256([]byte(browser))
	binding := makeWebRouteSessionBinding(cookie, csrf, args.ExpectedBackendInstanceID)
	valid := browser != "" && item.browser == browserDigest && item.targetSession == binding &&
		h.currentChatRouteLocked(item, project.info, args, browserDigest, binding)
	h.mu.RUnlock()
	if valid {
		target := project.info
		target.GoalID = args.GoalID
		h.recordRouteDisposition(ctx, item, target)
	}
}

func acceptedProjectRouteChat(args uiprotocol.ChatSendArgs, receipt uiprotocol.ChatOut) bool {
	return receipt.Budget == nil && receipt.Error == "" && receipt.LastCommandID == args.CommandID &&
		receipt.RequestID == args.RequestID && receipt.InstanceID == args.ExpectedBackendInstanceID &&
		receipt.AgentRef == args.AgentRef && receipt.ConversationRef != "" && receipt.GoalRouteRef == args.GoalRouteRef &&
		(args.ConversationRef == "" || args.ConversationRef == receipt.ConversationRef) &&
		(receipt.Stage == "starting" || receipt.Stage == "responding" || receipt.Stage == "idle")
}

func validProjectRouteChat(body, raw []byte) bool {
	var call uiprotocol.Request
	var args uiprotocol.ChatSendArgs
	var out uiprotocol.ChatOut
	if uiprotocol.DecodeStrict(body, &call) != nil || uiprotocol.DecodeStrict(call.FuncArgs, &args) != nil ||
		uiprotocol.DecodeStrict(raw, &out) != nil {
		return false
	}
	if out.Budget != nil {
		return out.InstanceID == args.ExpectedBackendInstanceID && out.RequestID == args.RequestID &&
			out.GoalRouteRef == "" && out.LastCommandID == "" && out.ConversationRef == "" &&
			out.Budget.NeedsConfirmation && out.Budget.ApprovalID != ""
	}
	return acceptedProjectRouteChat(args, out)
}

func (r webRouteConfirmation) matches(commandID, objective string) bool {
	return r.commandID == commandID && time.Now().Before(r.expires) &&
		r.objective == sha256.Sum256([]byte(objective))
}

func (h *webProjectsHandler) recordRouteDisposition(ctx context.Context, item webRouteConfirmation, target webProjectInfo) {
	if item.measurement == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	measurement := item.measurement
	evidence, _ := json.Marshal([4]string{measurement.handlingID, target.WorkspaceID, target.ID, target.GoalID})
	_ = feedback.RecordHost(ctx, measurement.identity, feedback.Fact{
		EventID: measurement.handlingID + "-route-confirmed", EvidenceID: fmt.Sprintf("route-receipt-%x", sha256.Sum256(evidence)), At: time.Now(),
		Disposition: &feedback.Disposition{HandlingID: measurement.handlingID, Outcome: "direct"},
	})
}

func (h *webProjectsHandler) currentProjectRouteCall(r *http.Request, ref string, project webProjectInfo, cookie string, body []byte) bool {
	browser := h.routeBrowser(r)
	if browser == "" {
		return false
	}
	var envelope uiprotocol.Request
	if uiprotocol.DecodeStrict(body, &envelope) != nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	item := h.routeConfirmations[ref]
	browserDigest := sha256.Sum256([]byte(browser))
	switch envelope.FuncName {
	case uiprotocol.FuncGoalsRoute:
		var args uiprotocol.GoalsRouteArgs
		if uiprotocol.DecodeStrict(envelope.FuncArgs, &args) != nil || args.ExpectedWorkspaceID != project.WorkspaceID {
			return false
		}
		binding := makeWebRouteSessionBinding(cookie, r.Header.Get(backend.WebCSRFHeader), args.ExpectedBackendInstanceID)
		return h.currentProjectRouteLocked(item, project, args.CommandID, args.Text, browserDigest, binding)
	case uiprotocol.FuncChatSend:
		var args uiprotocol.ChatSendArgs
		if uiprotocol.DecodeStrict(envelope.FuncArgs, &args) != nil {
			return false
		}
		binding := makeWebRouteSessionBinding(cookie, r.Header.Get(backend.WebCSRFHeader), args.ExpectedBackendInstanceID)
		return h.currentChatRouteLocked(item, project, args, browserDigest, binding)
	default:
		return false
	}
}

func (h *webProjectsHandler) currentChatRouteLocked(item webRouteConfirmation, project webProjectInfo, args uiprotocol.ChatSendArgs, browser [32]byte, binding webRouteSessionBinding) bool {
	if args.GoalRouteRef == "" {
		current := h.projects[project.ID].info
		return !item.goalsRouted && item.action == "existing" && sameRouteTarget(item.target, project) && sameRouteTarget(project, current) &&
			project.GoalID != "" && project.GoalID == args.GoalID && binding.instanceID == item.targetSession.instanceID &&
			h.routeIssuerCurrentLocked(item) && h.routeSessionLocked(browser, project.ID) == binding &&
			item.matches(args.CommandID, args.Text) && h.routeMatchesLocked(item.projects, item.threshold, "")
	}
	return args.GoalID != "" && item.goalID == args.GoalID && item.goalRouteRef == args.GoalRouteRef &&
		h.currentProjectRouteLocked(item, project, args.CommandID, args.Text, browser, binding)
}

func (h *webProjectsHandler) currentProjectRouteLocked(item webRouteConfirmation, project webProjectInfo, commandID, text string, browser [32]byte, binding webRouteSessionBinding) bool {
	current := h.projects[project.ID].info
	return item.action == "existing" && sameRouteTarget(item.target, project) && sameRouteTarget(project, current) &&
		item.browser == browser && item.targetSession == binding && h.routeIssuerCurrentLocked(item) &&
		item.matches(commandID, text) && h.routeMatchesLocked(item.projects, item.threshold, "")
}

func (h *webProjectsHandler) bindProjectGoalRoute(r *http.Request, ref string, project webProjectInfo, cookie string, in uiprotocol.GoalsRouteArgs, out *uiprotocol.GoalsRouteOut) bool {
	browser := h.routeBrowser(r)
	if browser == "" {
		return false
	}
	binding := makeWebRouteSessionBinding(cookie, r.Header.Get(backend.WebCSRFHeader), in.ExpectedBackendInstanceID)
	h.mu.Lock()
	defer h.mu.Unlock()
	item := h.routeConfirmations[ref]
	if in.ExpectedWorkspaceID != project.WorkspaceID ||
		!h.currentProjectRouteLocked(item, project, in.CommandID, in.Text, sha256.Sum256([]byte(browser)), binding) {
		return false
	}
	if out != nil && out.GoalRouteRef != "" {
		if item.goalRouteRef != "" && (item.goalRouteRef != out.GoalRouteRef || item.goalID != out.GoalID) {
			return false
		}
		item.goalRouteRef, item.goalID = out.GoalRouteRef, out.GoalID
	}
	item.goalsRouted = true
	h.routeConfirmations[ref] = item
	return true
}

// goalRouteCallNeedsProjectRef keeps the legacy header behavior for older first-goal sends.
func goalRouteCallNeedsProjectRef(body []byte) bool {
	var envelope uiprotocol.Request
	if uiprotocol.DecodeStrict(body, &envelope) != nil {
		return false
	}
	switch envelope.FuncName {
	case uiprotocol.FuncGoalsRoute:
		return true
	case uiprotocol.FuncChatSend:
		var args uiprotocol.ChatSendArgs
		return uiprotocol.DecodeStrict(envelope.FuncArgs, &args) == nil && args.GoalRouteRef != ""
	default:
		return false
	}
}

func (h *webProjectsHandler) routeIssuerCurrentLocked(item webRouteConfirmation) bool {
	return h.creator != nil && h.routeSessionLocked(item.browser, h.creator.info.ID).tokenDigest == item.creatorCookie &&
		h.routeSessionLocked(item.browser, item.target.ID) == item.targetSession
}

func sameRouteTarget(a, b webProjectInfo) bool {
	return a.ID == b.ID && a.InstanceID == b.InstanceID && a.WorkspaceID == b.WorkspaceID && a.GoalID == b.GoalID && a.Revision == b.Revision
}

func writeStaleProjectRoute(w http.ResponseWriter, instance string) {
	writeProjectProblem(w, instance, http.StatusConflict, webRouteStaleCode, "自动选择已失效，请重新选择项目。")
}

func (h *webProjectsHandler) revokeCreatorRouteAttribution(token string) {
	digest := sha256.Sum256([]byte(token))
	h.mu.Lock()
	defer h.mu.Unlock()
	for ref, item := range h.routeConfirmations {
		if item.creatorCookie == digest {
			item.measurement = nil
			h.routeConfirmations[ref] = item
		}
	}
}

func validProjectGoalRouteOut(out uiprotocol.GoalsRouteOut) bool {
	switch out.Action {
	case uiprotocol.GoalRouteAskUser:
		return out.QuestionID != "" && out.Prompt != "" && len(out.Options) > 0 &&
			out.GoalRouteRef == "" && out.GoalID == "" && out.GoalRevision == 0
	case uiprotocol.GoalRouteExisting, uiprotocol.GoalRouteNew:
		return out.GoalRouteRef != "" && out.GoalID != "" && out.GoalRevision != 0 &&
			out.QuestionID == "" && out.Prompt == "" && len(out.Options) == 0
	default:
		return false
	}
}
