package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"teda/internal/backend"
	"teda/internal/uiprotocol"
)

const (
	webProjectCreationLifetime = 30 * time.Minute
	webProjectCreationsMax     = 256
)

var webProjectAdvisorID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

var errProjectCreationFrozenFull = errors.New("project creation freeze table is full")

type webProjectCreationFreeze struct {
	WorkspaceID   string
	InstanceID    string
	SessionDigest [32]byte
	CommandID     string
	Digest        string
	Request       uiprotocol.WebProjectCreateRequest
	AcceptedAt    time.Time
	InFlight      bool
	Attached      bool
	ProjectID     string
	GoalID        string
	// TargetWorkspaceID and TargetInstanceID identify the created project, not the creator session.
	TargetWorkspaceID string
	TargetInstanceID  string
}

// webPlanReceipt remembers only the HTTP acceptance of one fixed first-planning command.
type webPlanReceipt struct {
	WorkspaceID   string
	InstanceID    string
	ProjectID     string
	GoalID        string
	AdvisorID     string
	BrowserDigest string
	AcceptedAt    time.Time
}

func projectCommandDigest(in uiprotocol.WebProjectCreateRequest) string {
	intent, _ := json.Marshal([2]string{in.Label, in.Objective})
	return fmt.Sprintf("%x", sha256.Sum256(intent))
}

func sameCreateRequest(a, b uiprotocol.WebProjectCreateRequest) bool {
	return a.Label == b.Label && a.Objective == b.Objective && a.LocationRef == b.LocationRef &&
		a.LocationName == b.LocationName && a.AdvisorID == b.AdvisorID
}

func (h *webProjectsHandler) freezeProjectCreation(creator webProjectBinding, cookie string, in uiprotocol.WebProjectCreateRequest, digest string) error {
	now := time.Now()
	h.freezeMu.Lock()
	defer h.freezeMu.Unlock()
	if h.creationFreezes == nil {
		h.creationFreezes = make(map[string]*webProjectCreationFreeze)
	}
	for command, item := range h.creationFreezes {
		if !now.Before(item.AcceptedAt.Add(webProjectCreationLifetime)) {
			// Attached freezes expire too, so frozen bodies are never retained without bound.
			delete(h.creationFreezes, command)
		}
	}
	for command, item := range h.planReceipts {
		if !now.Before(item.AcceptedAt.Add(webProjectCreationLifetime)) {
			delete(h.planReceipts, command)
		}
	}
	session := sha256.Sum256([]byte(cookie))
	if existing, ok := h.creationFreezes[in.CommandID]; ok {
		if existing.WorkspaceID != creator.info.WorkspaceID || existing.InstanceID != creator.info.InstanceID ||
			existing.SessionDigest != session {
			// Another session reusing the same command stays on the existing indexed idempotency path.
			return nil
		}
		if existing.Digest != digest || !sameCreateRequest(existing.Request, in) {
			return errProjectCommandConflict
		}
		return nil
	}
	active := 0
	for _, item := range h.creationFreezes {
		if !item.Attached {
			active++
		}
	}
	if active >= webProjectCreationsMax {
		return errProjectCreationFrozenFull
	}
	h.creationFreezes[in.CommandID] = &webProjectCreationFreeze{
		WorkspaceID: creator.info.WorkspaceID, InstanceID: creator.info.InstanceID,
		SessionDigest: session, CommandID: in.CommandID, Digest: digest,
		Request: in, AcceptedAt: now,
	}
	return nil
}

func (h *webProjectsHandler) markProjectCreation(commandID string, inFlight bool) {
	h.freezeMu.Lock()
	defer h.freezeMu.Unlock()
	if item := h.creationFreezes[commandID]; item != nil {
		item.InFlight = inFlight
	}
}

func (h *webProjectsHandler) finishProjectCreation(commandID string, err error, project webProjectInfo) {
	h.freezeMu.Lock()
	defer h.freezeMu.Unlock()
	item := h.creationFreezes[commandID]
	if item == nil {
		return
	}
	item.InFlight = false
	if err == nil && project.GoalID != "" {
		item.Attached = true
		item.ProjectID = project.ID
		item.GoalID = project.GoalID
		item.TargetWorkspaceID = project.WorkspaceID
		item.TargetInstanceID = project.InstanceID
	}
}

func creationStatusLabel(item *webProjectCreationFreeze, projectLabels map[string]string) string {
	if item.Attached {
		if label := strings.TrimSpace(projectLabels[item.ProjectID]); label != "" {
			return label
		}
	}
	if label := strings.TrimSpace(item.Request.Label); label != "" {
		return label
	}
	if name := strings.TrimSpace(item.Request.LocationName); name != "" {
		return name
	}
	tail := item.CommandID
	if index := strings.LastIndex(tail, "-"); index >= 0 && index+1 < len(tail) {
		tail = tail[index+1:]
	}
	var safe strings.Builder
	for _, r := range tail {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			safe.WriteRune(r)
		}
	}
	label := safe.String()
	if len(label) > 12 {
		label = label[len(label)-12:]
	}
	if label == "" {
		return "原创建"
	}
	return label
}

func (h *webProjectsHandler) creationStatusLocked(item *webProjectCreationFreeze, projectLabels map[string]string) uiprotocol.WebProjectCreationStatus {
	state := uiprotocol.WebProjectCreationPending
	if item.Attached {
		state = uiprotocol.WebProjectCreationAttached
	} else if item.InFlight {
		state = uiprotocol.WebProjectCreationInFlight
	}
	return uiprotocol.WebProjectCreationStatus{
		CommandID: item.CommandID, State: state, CanResume: state == uiprotocol.WebProjectCreationPending,
		Label: creationStatusLabel(item, projectLabels), Objective: item.Request.Objective, AdvisorID: item.Request.AdvisorID,
		ProjectID: item.ProjectID, GoalID: item.GoalID,
	}
}

// creationStatus is read-only: it never creates, resumes, or restores a project binding.
func (h *webProjectsHandler) creationStatus(w http.ResponseWriter, r *http.Request, creator webProjectBinding, cookie string, body []byte) {
	instance := creator.info.InstanceID
	in, err := uiprotocol.DecodeWebProjectCreationStatusRequest(body)
	if err != nil || (in.CommandID != "" && !webProjectCommandID.MatchString(in.CommandID)) {
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请提供有效的创建状态查询请求。")
		return
	}
	if in.WorkspaceID != creator.info.WorkspaceID {
		writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "此创建状态查询与当前工作空间不匹配。")
		return
	}
	if in.InstanceID != instance {
		writeProjectUnavailable(w, instance)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if verifyCreatorSession(ctx, w, creator, cookie, r.Header.Get(backend.WebCSRFHeader)).IsZero() {
		return
	}
	session := sha256.Sum256([]byte(cookie))
	now := time.Now()
	out := uiprotocol.WebProjectCreationStatusOut{
		InstanceID: instance, WorkspaceID: creator.info.WorkspaceID, Creations: []uiprotocol.WebProjectCreationStatus{},
	}
	h.freezeMu.Lock()
	matches := func(item *webProjectCreationFreeze) bool {
		return item != nil && now.Before(item.AcceptedAt.Add(webProjectCreationLifetime)) &&
			item.WorkspaceID == creator.info.WorkspaceID && item.InstanceID == instance && item.SessionDigest == session
	}
	browserDigest := h.routeBrowser(r)
	projectLabels := make(map[string]string)
	h.mu.RLock()
	for id, project := range h.projects {
		projectLabels[id] = project.info.Label
	}
	h.mu.RUnlock()
	planFor := func(item *webProjectCreationFreeze) uiprotocol.WebProjectCreationStatus {
		status := h.creationStatusLocked(item, projectLabels)
		if !item.Attached {
			return status
		}
		planCommand := "goal-plan-" + item.CommandID
		status.PlanCommandID = planCommand
		// The receipt describes the target project; the freeze describes the creation entry.
		if receipt := h.planReceipts[planCommand]; receipt != nil &&
			item.TargetWorkspaceID != "" && receipt.WorkspaceID == item.TargetWorkspaceID &&
			item.TargetInstanceID != "" && receipt.InstanceID == item.TargetInstanceID &&
			receipt.ProjectID == item.ProjectID && receipt.GoalID == item.GoalID &&
			receipt.AdvisorID == item.Request.AdvisorID &&
			receipt.BrowserDigest == browserDigest && now.Before(receipt.AcceptedAt.Add(webProjectCreationLifetime)) {
			status.PlanState = uiprotocol.WebProjectCreationAttached
			// An accepted first plan no longer needs the frozen request body.
			status.Objective = ""
		}
		return status
	}
	if in.CommandID != "" {
		item := h.creationFreezes[in.CommandID]
		if matches(item) {
			out.Creations = append(out.Creations, planFor(item))
		} else {
			out.Creations = append(out.Creations, uiprotocol.WebProjectCreationStatus{
				CommandID: in.CommandID, State: uiprotocol.WebProjectCreationUnknown,
			})
		}
	} else {
		selected := make([]*webProjectCreationFreeze, 0)
		for _, item := range h.creationFreezes {
			if matches(item) {
				selected = append(selected, item)
			}
		}
		sort.Slice(selected, func(i, j int) bool { return selected[i].AcceptedAt.Before(selected[j].AcceptedAt) })
		for _, item := range selected {
			out.Creations = append(out.Creations, planFor(item))
		}
	}
	h.freezeMu.Unlock()
	writeProjectJSON(w, out)
}

// recordPlanReceipt stores only a trusted ChatOut acceptance of the fixed first-planning command.
func (h *webProjectsHandler) recordPlanReceipt(r *http.Request, p webProjectBinding, args uiprotocol.ChatSendArgs, raw []byte) {
	if !strings.HasPrefix(args.CommandID, "goal-plan-") || args.GoalID == "" || args.ExpectedBackendInstanceID != p.info.InstanceID {
		return
	}
	var out uiprotocol.ChatOut
	if uiprotocol.DecodeStrict(raw, &out) != nil || out.InstanceID != p.info.InstanceID ||
		out.Error != "" || out.LastCommandID != args.CommandID || strings.TrimSpace(out.ConversationRef) == "" ||
		(out.Budget != nil && out.Budget.NeedsConfirmation) || out.Stage == "failed" || out.Stage == "cancelled" ||
		out.AgentRef != args.AgentRef || (args.ConversationRef != "" && args.ConversationRef != out.ConversationRef) {
		return
	}
	createCommand := strings.TrimPrefix(args.CommandID, "goal-plan-")
	browserDigest := h.routeBrowser(r)
	now := time.Now()
	h.freezeMu.Lock()
	defer h.freezeMu.Unlock()
	creation := h.creationFreezes[createCommand]
	if creation == nil || !creation.Attached || creation.ProjectID != p.info.ID ||
		creation.GoalID != args.GoalID || creation.TargetWorkspaceID == "" ||
		creation.TargetWorkspaceID != p.info.WorkspaceID || creation.TargetInstanceID == "" ||
		creation.TargetInstanceID != p.info.InstanceID ||
		creation.Request.AdvisorID == "" || creation.Request.AdvisorID != args.AgentRef {
		return
	}
	if h.planReceipts == nil {
		h.planReceipts = make(map[string]*webPlanReceipt)
	}
	for command, item := range h.planReceipts {
		if !now.Before(item.AcceptedAt.Add(webProjectCreationLifetime)) {
			delete(h.planReceipts, command)
		}
	}
	if len(h.planReceipts) >= webProjectCreationsMax {
		return
	}
	h.planReceipts[args.CommandID] = &webPlanReceipt{
		WorkspaceID: p.info.WorkspaceID, InstanceID: p.info.InstanceID, ProjectID: p.info.ID,
		GoalID: args.GoalID, AdvisorID: args.AgentRef, BrowserDigest: browserDigest, AcceptedAt: now,
	}
}

// resumeCreation explicitly continues a host-frozen creation command for the original verified session.
func (h *webProjectsHandler) resumeCreation(w http.ResponseWriter, r *http.Request, creator webProjectBinding, cookie string, body []byte) {
	instance := creator.info.InstanceID
	in, err := uiprotocol.DecodeWebProjectCreationResumeRequest(body)
	if err != nil || !webProjectCommandID.MatchString(in.CommandID) {
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请提供有效的同号恢复请求。")
		return
	}
	if in.WorkspaceID != creator.info.WorkspaceID {
		writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "此恢复请求与当前工作空间不匹配。")
		return
	}
	if in.InstanceID != instance {
		writeProjectUnavailable(w, instance)
		return
	}
	if h.creation == nil || !h.creation.mu.TryLock() {
		writeProjectProblem(w, instance, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "正在创建另一个工程，请稍后重试。")
		return
	}
	defer h.creation.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if verifyCreatorSession(ctx, w, creator, cookie, r.Header.Get(backend.WebCSRFHeader)).IsZero() {
		return
	}
	session := sha256.Sum256([]byte(cookie))
	now := time.Now()
	h.freezeMu.Lock()
	item := h.creationFreezes[in.CommandID]
	if item == nil || (!item.Attached && !now.Before(item.AcceptedAt.Add(webProjectCreationLifetime))) ||
		item.WorkspaceID != creator.info.WorkspaceID || item.InstanceID != instance || item.SessionDigest != session {
		h.freezeMu.Unlock()
		writeProjectProblem(w, instance, http.StatusNotFound, uiprotocol.CodeInvalidArgument, "未找到此会话已受理的创建请求，请刷新并重新发起。")
		return
	}
	if item.InFlight {
		h.freezeMu.Unlock()
		writeProjectProblem(w, instance, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "此创建请求正在处理，请稍后使用同一请求号重试。")
		return
	}
	request := item.Request
	item.InFlight = true
	h.freezeMu.Unlock()
	project, err := h.createOrRestoreProject(ctx, request)
	h.finishProjectCreation(request.CommandID, err, project)
	if err != nil {
		h.writeProjectCreateError(w, instance, err)
		return
	}
	writeProjectJSON(w, webProjectCreateResponse{
		InstanceID: instance, WorkspaceID: creator.info.WorkspaceID, Project: project, GoalID: project.GoalID, Location: h.locationView,
	})
}
