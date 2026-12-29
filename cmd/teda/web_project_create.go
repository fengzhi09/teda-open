package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/l4route"
	"teda/internal/uiprotocol"
)

var webProjectCommandID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

const webProjectLabelMaxBytes = 120

var errProjectCommandConflict = errors.New("project create command disagrees with indexed request")
var errProjectInTrash = errors.New("project is in trash")

type webProjectCreateResponse struct {
	InstanceID  string                         `json:"instance_id"`
	WorkspaceID string                         `json:"workspace_id"`
	Project     webProjectInfo                 `json:"project"`
	GoalID      string                         `json:"goal_id"`
	Location    *uiprotocol.WebProjectLocation `json:"location,omitempty"`
}

func (h *webProjectsHandler) createProject(w http.ResponseWriter, r *http.Request, creator webProjectBinding, cookie string, body []byte) {
	instance := creator.info.InstanceID
	in, err := uiprotocol.DecodeWebProjectCreateRequest(body)
	if err != nil || !webProjectCommandID.MatchString(in.CommandID) || len(in.Label) > webProjectLabelMaxBytes ||
		strings.ContainsFunc(in.Label, unicode.IsControl) || len(in.Objective) > uiprotocol.TaskGoalMaxBytes ||
		(in.AdvisorID != "" && !webProjectAdvisorID.MatchString(in.AdvisorID)) {
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请提供有效的工程名称、原始需求、顾问和创建请求号。")
		return
	}
	if in.WorkspaceID != creator.info.WorkspaceID {
		writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "此创建请求与新建项目入口的工作空间不匹配。")
		return
	}
	if in.InstanceID != instance {
		writeProjectUnavailable(w, instance)
		return
	}
	if !h.creation.mu.TryLock() {
		writeProjectProblem(w, instance, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "正在创建另一个工程，请使用同一请求号稍后重试。")
		return
	}
	defer h.creation.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if verifyCreatorSession(ctx, w, creator, cookie, r.Header.Get(backend.WebCSRFHeader)).IsZero() {
		return
	}
	ref := r.Header.Get(webRouteRefHeader)
	if ref != "" {
		h.mu.RLock()
		item := h.routeConfirmations[ref]
		existing := h.creation.records[in.CommandID]
		valid := len(r.Header.Values(webRouteRefHeader)) == 1 && item.action == "new" &&
			item.creatorCookie == sha256.Sum256([]byte(cookie)) && item.matches(in.CommandID, in.Objective) &&
			h.routeMatchesLocked(item.projects, item.threshold, existing.ID)
		h.mu.RUnlock()
		if !valid {
			writeStaleProjectRoute(w, instance)
			return
		}
	}
	digest := projectCommandDigest(in)
	// Invalid location or parameters have no effect; do not leave a fake resumable record.
	if err := h.confirmProjectLocation(ctx, in, digest); err != nil {
		h.writeProjectCreateError(w, instance, err)
		return
	}
	// Bind the accepted attempt in host memory after verification and before any directory side effect.
	if err := h.freezeProjectCreation(creator, cookie, in, digest); err != nil {
		h.writeProjectCreateError(w, instance, err)
		return
	}
	h.markProjectCreation(in.CommandID, true)
	project, err := h.createOrRestoreProject(ctx, in)
	h.finishProjectCreation(in.CommandID, err, project)
	if err != nil {
		h.writeProjectCreateError(w, instance, err)
		return
	}
	h.confirmCreatedProjectRoute(ctx, ref, cookie, in, project)
	writeProjectJSON(w, webProjectCreateResponse{
		InstanceID: instance, WorkspaceID: creator.info.WorkspaceID, Project: project, GoalID: project.GoalID, Location: h.locationView,
	})
}

func (h *webProjectsHandler) writeProjectCreateError(w http.ResponseWriter, instance string, err error) {
	switch {
	case errors.Is(err, l4route.ErrLocationRequired):
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "创建第一个工程前，请确认工程位置。")
	case errors.Is(err, l4route.ErrLocationName):
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请输入用户目录下的单个新文件夹名称。")
	case errors.Is(err, l4route.ErrLocationConflict):
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeProjectLocationConflict, "工程位置已变更或被占用。请刷新并核对当前位置。")
	case errors.Is(err, errProjectInTrash):
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "此工程已移入回收站，请在回收站恢复。")
	case errors.Is(err, errProjectCommandConflict):
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeInvalidArgument, "创建请求号已绑定另一条需求，请核对名称和原始需求。")
	case errors.Is(err, errProjectCreationFrozenFull):
		writeProjectProblem(w, instance, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "短期创建记录已满，请稍后重试。")
	default:
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "当前无法完成工程或目标初始化。请核对父目录和后台服务，使用同一请求号重试。")
	}
}

func verifyCreatorSession(ctx context.Context, w http.ResponseWriter, creator webProjectBinding, cookie, csrf string) time.Time {
	return verifyProjectSession(ctx, w, creator, cookie, csrf, "新建项目")
}

func verifyProjectSession(ctx context.Context, w http.ResponseWriter, project webProjectBinding, cookie, csrf, label string) time.Time {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, project.origin+"/web/session", strings.NewReader("{}"))
	if err != nil {
		writeProjectUnavailable(w, project.info.InstanceID)
		return time.Time{}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", project.origin)
	req.AddCookie(&http.Cookie{Name: "teda_web_" + project.info.InstanceID, Value: cookie})
	resp, err := project.client.ProjectWebRequest(req)
	if err != nil {
		writeProjectUnavailable(w, project.info.InstanceID)
		return time.Time{}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, backend.MaxBodyBytes+1))
	if err != nil || len(raw) > backend.MaxBodyBytes || !isProjectJSON(resp.Header.Get("Content-Type")) || project.client.ContainsToken(string(raw)) {
		writeProjectUnavailable(w, project.info.InstanceID)
		return time.Time{}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		writeProjectProblem(w, project.info.InstanceID, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, label+"会话已失效，请刷新网页。")
		return time.Time{}
	}
	var session backend.WebSessionOut
	if resp.StatusCode != http.StatusOK || uiprotocol.DecodeStrict(raw, &session) != nil || session.InstanceID != project.info.InstanceID || session.Handoff != nil ||
		len(resp.Header.Values("Set-Cookie")) != 0 || session.CSRF == "" || !time.Now().Before(session.ExpiresAt) {
		writeProjectUnavailable(w, project.info.InstanceID)
		return time.Time{}
	}
	if subtle.ConstantTimeCompare([]byte(csrf), []byte(session.CSRF)) != 1 {
		writeProjectProblem(w, project.info.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, label+"的防伪令牌与网页会话不匹配。")
		return time.Time{}
	}
	return session.ExpiresAt
}

// createOrRestoreProject runs under the registry lock. The allocation is durable before the first
// side effect and each board operation uses an independent, stable command ID for recovery.
func (h *webProjectsHandler) createOrRestoreProject(ctx context.Context, in uiprotocol.WebProjectCreateRequest) (webProjectInfo, error) {
	reg := h.creation
	intent, _ := json.Marshal([2]string{in.Label, in.Objective})
	digest := fmt.Sprintf("%x", sha256.Sum256(intent))
	record, exists := reg.records[in.CommandID]
	if exists && record.Digest != digest {
		return webProjectInfo{}, errProjectCommandConflict
	}
	if record.DeletedAt != nil {
		return webProjectInfo{}, errProjectInTrash
	}
	if err := h.confirmProjectLocation(ctx, in, digest); err != nil {
		return webProjectInfo{}, err
	}
	if !exists {
		if err := reg.checkParent(); err != nil {
			return webProjectInfo{}, err
		}
		var random [16]byte
		rand.Read(random[:])
		id := hex.EncodeToString(random[:])
		record = webProjectRecord{ID: "p-" + id, Folder: "project-" + id, Digest: digest, Label: projectTitle(in)}
		if err := reg.save(in.CommandID, record); err != nil {
			return webProjectInfo{}, err
		}
	}
	folder, err := reg.projectFolder(record, !record.Created)
	if err != nil {
		return webProjectInfo{}, err
	}
	if !record.Created {
		record.Created = true
		if err := reg.save(in.CommandID, record); err != nil {
			return webProjectInfo{}, err
		}
	}
	if record.GoalID != "" {
		h.mu.RLock()
		p, found := h.projects[record.ID]
		h.mu.RUnlock()
		if found {
			static, err := p.client.CheckWebStatic(ctx)
			if err != nil || !static.Available {
				return webProjectInfo{}, errors.New("registered project backend unavailable")
			}
			return p.info, nil
		}
	}
	p, err := reg.bind(ctx, record, folder)
	if err != nil {
		return webProjectInfo{}, err
	}
	added := false
	defer func() {
		if !added {
			p.close()
		}
	}()
	if record.GoalID == "" {
		goal, err := createProjectGoal(ctx, p, record, in.Objective)
		if err != nil {
			return webProjectInfo{}, err
		}
		record.GoalID = goal
		if err := reg.save(in.CommandID, record); err != nil {
			return webProjectInfo{}, err
		}
	}
	p.info.GoalID = record.GoalID
	h.mu.Lock()
	h.projects[record.ID] = p
	h.hadRealProjects = true
	h.info = append(h.info, p.info)
	h.mu.Unlock()
	added = true
	return p.info, nil
}

func (h *webProjectsHandler) confirmProjectLocation(ctx context.Context, in uiprotocol.WebProjectCreateRequest, digest string) error {
	if h.location == nil {
		if in.LocationRef != "" {
			return l4route.ErrLocationName
		}
		return nil
	}
	err := h.location.Confirm(ctx, in.LocationRef, in.LocationName, in.CommandID, digest)
	view := h.location.View()
	h.mu.Lock()
	h.locationView = &view
	h.mu.Unlock()
	if err != nil {
		return err
	}
	if h.creation.root == nil {
		h.creation.root, err = h.location.OpenSavedRoot()
	}
	return err
}

func projectTitle(in uiprotocol.WebProjectCreateRequest) string {
	return uiprotocol.ProjectTitle(in.Label, in.Objective)
}

func createProjectGoal(ctx context.Context, p webProjectBinding, record webProjectRecord, objective string) (string, error) {
	topicCmd := record.ID + "-topic"
	topic, err := p.client.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		Action: uiprotocol.BoardActionCreateTopic, CommandID: topicCmd, Title: record.Label,
	})
	if err != nil || !validCreateReceipt(topic, p.info, topicCmd, uiprotocol.BoardActionCreateTopic) {
		return "", errors.New("Unable to initialize the project topic")
	}
	goalCmd := record.ID + "-goal"
	goal, err := p.client.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		Action: uiprotocol.BoardActionCreateGoal, CommandID: goalCmd, TopicID: topic.Receipt.TargetID, Title: record.Label, Objective: objective,
	})
	if err != nil || !validCreateReceipt(goal, p.info, goalCmd, uiprotocol.BoardActionCreateGoal) {
		return "", errors.New("Unable to initialize the project goal")
	}
	return goal.Receipt.TargetID, nil
}

func validCreateReceipt(out uiprotocol.BoardOut, project webProjectInfo, command, operation string) bool {
	return out.InstanceID == project.InstanceID && out.Workspace != nil && out.Workspace.WorkspaceID == project.WorkspaceID &&
		out.Receipt != nil && out.Receipt.CommandID == command && out.Receipt.Operation == operation && out.Receipt.TargetID != ""
}

func (reg *webProjectWorkspaceRegistry) bind(ctx context.Context, record webProjectRecord, folder string) (webProjectBinding, error) {
	paths, err := backendlaunch.LocateManaged(folder)
	if err != nil || paths.Root != filepath.Join(reg.root.Name(), record.Folder) {
		return webProjectBinding{}, errors.New("Unauthorized project directory")
	}
	p, err := openWebProjectBinding(ctx, paths, webProjectInfo{ID: record.ID, Label: record.Label, Folder: record.Folder, GoalID: record.GoalID, Revision: record.revision()}, reg.opts)
	if err != nil {
		return webProjectBinding{}, err
	}
	if _, err := reg.projectFolder(record, false); err != nil {
		p.close()
		return webProjectBinding{}, err
	}
	return p, nil
}
