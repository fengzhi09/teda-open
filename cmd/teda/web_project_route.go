package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"teda/internal/backend"
	"teda/internal/feedback"
	"teda/internal/l4route"
	"teda/internal/uiprotocol"
)

type webProjectRouteResponse struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
	RouteRef    string `json:"route_ref,omitempty"`
	l4route.Result
}

func (h *webProjectsHandler) routeProject(w http.ResponseWriter, r *http.Request, creator webProjectBinding, cookie string, body []byte) {
	instance := creator.info.InstanceID
	in, err := uiprotocol.DecodeWebProjectRouteRequest(body)
	switch {
	case err != nil || !webProjectCommandID.MatchString(in.CommandID):
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请提供有效的原始需求、请求号、后台实例和工作空间。")
		return
	case in.WorkspaceID != creator.info.WorkspaceID:
		writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "此路由请求与新建项目入口的工作空间不匹配。")
		return
	case in.InstanceID != instance:
		writeProjectUnavailable(w, instance)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 75*time.Second)
	defer cancel()
	authorizedUntil := verifyCreatorSession(ctx, w, creator, cookie, r.Header.Get(backend.WebCSRFHeader))
	if authorizedUntil.IsZero() {
		return
	}

	h.mu.RLock()
	threshold := h.effectiveRouteThreshold()
	projects := make([]l4route.Project, len(h.info))
	for i, project := range h.info {
		projects[i] = l4route.Project{ID: project.ID, Label: project.Label, Revision: project.Revision}
	}
	h.mu.RUnlock()
	proposal := l4route.Route(ctx, &h.routeEngine, in.Objective, projects, threshold)
	result := h.checkRouteSnapshot(projects, proposal)
	var ref string
	if result == proposal {
		measurement := recordProjectRouteScore(ctx, creator, in, result)
		ref = h.rememberRouteConfirmation(in, result, projects, cookie, h.routeBrowser(r), authorizedUntil, measurement)
	}
	if ref == "" && (result.Action == "existing" || result.Action == "new") {
		result = h.checkRouteSnapshot(projects, result)
		if result.Action != "ask" {
			result.Action, result.ProjectID, result.Confusion = "ask", "", nil
			result.Reason = "当前无法保留自动选择，请手动选择项目。"
		}
	}
	writeProjectJSON(w, webProjectRouteResponse{
		InstanceID: instance, WorkspaceID: creator.info.WorkspaceID, RouteRef: ref, Result: result,
	})
}

func (h *webProjectsHandler) checkRouteSnapshot(snapshot []l4route.Project, result l4route.Result) l4route.Result {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if current := h.effectiveRouteThreshold(); result.Threshold != current {
		return l4route.ChangedThreshold(result, current)
	}
	if !h.routeMatchesLocked(snapshot, result.Threshold, "") {
		return l4route.ChangedProjects(result)
	}
	return result
}

// Only the creator grant can own an unresolved decision. Advice does not attest
// receipt by a project or the correctness of the destination.
func recordProjectRouteScore(ctx context.Context, creator webProjectBinding, request uiprotocol.WebProjectRouteRequest, result l4route.Result) *webRouteMeasurement {
	if creator.root == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	identity := feedback.HostIdentity{WorkspaceID: creator.info.WorkspaceID, ProjectID: creator.info.ID, ProjectRoot: creator.root}
	binding, err := feedback.LookupHost(ctx, identity)
	if err != nil || !binding.Collect || len(binding.Labels) != 1 {
		return nil
	}
	identity.PermissionScope, identity.ScorerVersion = binding.PermissionScope, binding.ScorerVersion
	label := binding.Labels[0]
	issueID := fmt.Sprintf("route-%x", sha256.Sum256([]byte(request.CommandID)))
	id := routeAttemptID(identity, request.CommandID, request.Objective)
	handling := feedback.Handling{
		ID: id, IssueID: issueID, TaskID: id, RunID: id, GoalRevision: id,
		Layer: "L4", ActorID: "l4-project-router", ActorVersion: binding.ScorerVersion,
		BSPID: label.BSPID, BSPRevision: label.BSPRevision, Industry: label.Industry, Profession: label.Profession,
		Category: "工程路由",
	}
	err = feedback.RecordHost(ctx, identity, feedback.Fact{
		EventID: issueID + "-handling", EvidenceID: id, At: time.Now(), Handling: &handling,
	})
	if err != nil && !errors.Is(err, feedback.ErrConflict) {
		return nil
	}
	if result.Confusion == nil || !feedback.ConfusionScorerMatches(binding.ScorerVersion, result.Provider, result.Model) {
		return nil
	}
	// A replay may supply the first score. The store checks that the
	// handling for this exact command and input exists and links at most
	// one first score. A reused command with different input cannot link.
	if err := feedback.RecordHost(ctx, identity, feedback.Fact{
		EventID: id + "-first-score", EvidenceID: id, At: time.Now(), Decision: &feedback.Decision{
			HandlingID: id, PointID: "project-route", Type: "工程路由", Order: 1, Score: result.Confusion,
		},
	}); err != nil {
		return nil
	}
	return &webRouteMeasurement{identity: identity, handlingID: id}
}

func routeAttemptID(identity feedback.HostIdentity, commandID, objective string) string {
	command, _ := json.Marshal([3]string{identity.WorkspaceID, identity.ProjectID, commandID})
	evidence, _ := json.Marshal([2]string{string(command), objective})
	return fmt.Sprintf("attempt-%x", sha256.Sum256(evidence))
}
