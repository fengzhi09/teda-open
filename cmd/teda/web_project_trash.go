package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/backend"
	"teda/internal/filelock"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type webTrashScope struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
}

type webTrashRequest struct {
	webTrashScope
	CommandID        string `json:"command_id"`
	Action           string `json:"action"`
	TargetID         string `json:"target_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	Confirmed        bool   `json:"confirmed"`
}

type webTrashCommand struct {
	Operation string `json:"operation"`
	TargetID  string `json:"target_id"`
	Revision  uint64 `json:"revision"`
}

type webTrashEntry struct {
	GoalCount *int      `json:"goal_count,omitempty"`
	ID        string    `json:"id"`
	Label     string    `json:"label,omitempty"`
	Revision  uint64    `json:"revision"`
	DeletedAt time.Time `json:"deleted_at"`
}

type webExampleRecord struct {
	Revision  uint64     `json:"revision"`
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

type webExampleTrash struct {
	Items    map[string]webExampleRecord `json:"items"`
	Commands map[string]webTrashCommand  `json:"commands"`
}

var releaseExampleIDs = [...]string{"example-coding", "example-retail"}

func (reg *webProjectWorkspaceRegistry) exampleTrashPath() string {
	return filepath.Join(filepath.Dir(reg.disk), "examples.json")
}

func (r webProjectRecord) revision() uint64 { return max(1, r.Revision) }

func validWebTrashHistory(id string, revision uint64, deletedAt *time.Time, commands map[string]webTrashCommand, kind string) bool {
	if revision == 0 || (revision%2 == 0) != (deletedAt != nil) || (deletedAt != nil && deletedAt.IsZero()) {
		return false
	}
	seen := make(map[uint64]bool)
	for command, receipt := range commands {
		if receipt.TargetID != id && kind == "example" {
			continue
		}
		operation := "restore_" + kind
		if receipt.Revision%2 == 0 {
			operation = "delete_" + kind
		}
		if !webProjectCommandID.MatchString(command) || receipt.TargetID != id || receipt.Operation != operation ||
			receipt.Revision < 2 || receipt.Revision > revision || seen[receipt.Revision] {
			return false
		}
		seen[receipt.Revision] = true
	}
	return uint64(len(seen)) == revision-1
}

func (h *webProjectsHandler) loadExampleTrash() error {
	reg := h.creation
	state := webExampleTrash{
		Items:    make(map[string]webExampleRecord, len(releaseExampleIDs)),
		Commands: make(map[string]webTrashCommand),
	}
	for _, id := range releaseExampleIDs {
		state.Items[id] = webExampleRecord{Revision: 1}
	}
	if err := loadProjectState(reg.exampleTrashPath(), &state); err != nil ||
		len(state.Items) != len(releaseExampleIDs) || state.Commands == nil {
		return errors.New("本机示例回收站无法验证")
	}
	knownCommands := make(map[string]bool)
	for key, cmd := range state.Commands {
		if !slices.Contains(releaseExampleIDs[:], cmd.TargetID) {
			return errors.New("本机示例回收站无法验证")
		}
		knownCommands[key] = true
	}
	for _, id := range releaseExampleIDs {
		item := state.Items[id]
		if !validWebTrashHistory(id, item.Revision, item.DeletedAt, state.Commands, "example") {
			return errors.New("本机示例回收站无法验证")
		}
	}
	for _, record := range reg.records {
		for key := range record.TrashCommands {
			if knownCommands[key] {
				return errors.New("回收站请求号重复")
			}
			knownCommands[key] = true
		}
	}
	reg.examples = state
	h.removedExampleIDs = state.removed()
	return nil
}

func (state webExampleTrash) removed() []string {
	var ids []string
	for _, id := range releaseExampleIDs {
		if state.Items[id].DeletedAt != nil {
			ids = append(ids, id)
		}
	}
	return ids
}

func (h *webProjectsHandler) serveTrash(w http.ResponseWriter, r *http.Request, creator webProjectBinding, cookie, path string, body []byte) {
	scope := webTrashScope{InstanceID: creator.info.InstanceID, WorkspaceID: creator.info.WorkspaceID}
	var in webTrashRequest
	if path == "/web/trash" {
		if !decodeWebTrashObject(body, &in.webTrashScope, "instance_id", "workspace_id") {
			writeProjectProblem(w, scope.InstanceID, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请指定本工作台的实例与工作空间。")
			return
		}
	} else if !decodeWebTrashObject(body, &in, "instance_id", "workspace_id", "command_id", "action", "target_id", "expected_revision", "confirmed") ||
		!webProjectCommandID.MatchString(in.CommandID) || in.TargetID == "" ||
		!in.Confirmed || in.ExpectedRevision == 0 || in.ExpectedRevision == math.MaxUint64 {
		writeProjectProblem(w, scope.InstanceID, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请核对回收站对象、请求号、当前修订并明确确认。")
		return
	}
	if in.WorkspaceID != scope.WorkspaceID {
		writeProjectProblem(w, scope.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "该请求与回收站工作空间不匹配。")
		return
	}
	if in.InstanceID != scope.InstanceID {
		writeProjectUnavailable(w, scope.InstanceID)
		return
	}
	ctx := r.Context()
	sessionLabel := "新建项目"
	if h.mounted != nil {
		sessionLabel = "临时回收站"
	}
	if verifyProjectSession(ctx, w, creator, cookie, r.Header.Get(backend.WebCSRFHeader), sessionLabel).IsZero() {
		return
	}
	lock := h.trashLock()
	if !lock.TryLock() {
		writeProjectProblem(w, scope.InstanceID, http.StatusConflict, uiprotocol.CodeBusy, "工作台仍在处理另一个请求，请稍后重试。")
		return
	}
	defer lock.Unlock()
	if path == "/web/trash" {
		h.readTrash(w, scope)
		return
	}
	receipt, err := h.applyTrash(ctx, in)
	if err != nil {
		writeWebTrashError(w, scope.InstanceID, err)
		return
	}
	writeProjectJSON(w, struct {
		webTrashScope
		Receipt uiprotocol.BoardReceipt `json:"receipt"`
	}{scope, receipt})
}

func (h *webProjectsHandler) trashLock() *sync.Mutex {
	if h.mounted != nil {
		return &h.mounted.mu
	}
	return &h.creation.mu
}

type webTrashResponse struct {
	webTrashScope
	Projects         []webTrashEntry   `json:"projects"`
	Examples         []webTrashEntry   `json:"examples"`
	ExampleRevisions map[string]uint64 `json:"example_revisions"`
}

func decodeWebTrashObject(body []byte, out any, keys ...string) bool {
	if uiprotocol.DecodeStrict(body, out) != nil {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool, len(keys))
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] || !slices.Contains(keys, key) {
			return false
		}
		seen[key] = true
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return false
		}
	}
	return len(seen) == len(keys)
}

func (h *webProjectsHandler) readTrash(w http.ResponseWriter, scope webTrashScope) {
	if h.mounted != nil {
		writeProjectJSON(w, webTrashResponse{scope, h.mounted.entries(), []webTrashEntry{}, map[string]uint64{}})
		return
	}
	reg := h.creation
	projects, examples := []webTrashEntry{}, []webTrashEntry{}
	exampleRevisions := make(map[string]uint64, len(releaseExampleIDs))
	for _, record := range reg.records {
		if record.DeletedAt != nil {
			projects = append(projects, webTrashEntry{ID: record.ID, Label: record.Label, Revision: record.revision(), DeletedAt: *record.DeletedAt, GoalCount: record.DeletedGoalCount})
		}
	}
	slices.SortFunc(projects, func(a, b webTrashEntry) int { return strings.Compare(a.ID, b.ID) })
	for _, id := range releaseExampleIDs {
		record := reg.examples.Items[id]
		exampleRevisions[id] = record.Revision
		if record.DeletedAt != nil {
			examples = append(examples, webTrashEntry{ID: id, Revision: record.Revision, DeletedAt: *record.DeletedAt})
		}
	}
	writeProjectJSON(w, webTrashResponse{scope, projects, examples, exampleRevisions})
}

var (
	errTrashInvalid = errors.New("invalid trash operation")
	errTrashMissing = errors.New("trash target missing")
	errTrashStale   = errors.New("trash target changed")
	errTrashCommand = errors.New("trash command already used")
	errTrashBusy    = errors.New("project request in progress")
)

func (h *webProjectsHandler) applyTrash(ctx context.Context, in webTrashRequest) (uiprotocol.BoardReceipt, error) {
	if h.mounted != nil {
		return h.applyMountedTrash(ctx, in)
	}
	reg := h.creation
	var zero uiprotocol.BoardReceipt
	deleteItem := false
	switch in.Action {
	case "delete_project", "delete_example":
		deleteItem = true
	case "restore_project", "restore_example":
	default:
		return zero, errTrashInvalid
	}
	isExample := strings.HasSuffix(in.Action, "_example")
	want := webTrashCommand{Operation: in.Action, TargetID: in.TargetID, Revision: in.ExpectedRevision + 1}
	previous, replayed := reg.examples.Commands[in.CommandID]
	var key string
	var record webProjectRecord
	for command, candidate := range reg.records {
		if p, ok := candidate.TrashCommands[in.CommandID]; ok {
			previous, replayed = p, true
		}
		if candidate.ID == in.TargetID {
			key, record = command, candidate
		}
	}
	receipt := uiprotocol.BoardReceipt{
		CommandID: in.CommandID, Operation: in.Action, TargetID: in.TargetID, Revision: want.Revision, Replayed: replayed,
	}
	if replayed {
		if previous != want {
			return zero, errTrashCommand
		}
		return receipt, filelock.SyncDir(filepath.Dir(reg.disk))
	}

	var deletedAt *time.Time
	if deleteItem {
		now := time.Now().UTC()
		deletedAt = &now
	}
	if isExample {
		current, ok := reg.examples.Items[in.TargetID]
		if !ok {
			return zero, errTrashMissing
		}
		if current.Revision != in.ExpectedRevision || (current.DeletedAt != nil) == deleteItem {
			return zero, errTrashStale
		}
		return receipt, h.saveExampleTrash(in, want, deletedAt)
	}
	if key == "" || record.GoalID == "" {
		return zero, errTrashMissing
	}
	if record.revision() != in.ExpectedRevision || (record.DeletedAt != nil) == deleteItem {
		return zero, errTrashStale
	}
	folder, err := reg.projectFolder(record, false)
	if err != nil {
		return zero, err
	}
	record.Revision, record.DeletedAt = want.Revision, deletedAt
	record.TrashCommands = maps.Clone(record.TrashCommands)
	if record.TrashCommands == nil {
		record.TrashCommands = make(map[string]webTrashCommand)
	}
	record.TrashCommands[in.CommandID] = want
	if deleteItem {
		return receipt, h.archiveProject(ctx, key, record)
	}
	record.DeletedGoalCount = nil
	return receipt, h.restoreTrashedProject(ctx, key, record, folder)
}

func (h *webProjectsHandler) saveExampleTrash(in webTrashRequest, receipt webTrashCommand, deletedAt *time.Time) error {
	reg := h.creation
	next := webExampleTrash{Items: maps.Clone(reg.examples.Items), Commands: maps.Clone(reg.examples.Commands)}
	next.Items[in.TargetID] = webExampleRecord{receipt.Revision, deletedAt}
	next.Commands[in.CommandID] = receipt
	raw, err := json.Marshal(next)
	if err != nil || len(raw) > webProjectIndexMaxBytes {
		return errors.New("example trash exceeds its storage budget")
	}
	if err := writeProjectState(reg.exampleTrashPath(), raw); err != nil {
		return err
	}
	reg.examples = next
	h.mu.Lock()
	h.removedExampleIDs = next.removed()
	h.mu.Unlock()
	return filelock.SyncDir(filepath.Dir(reg.disk))
}

func (h *webProjectsHandler) archiveProject(ctx context.Context, key string, record webProjectRecord) error {
	h.mu.RLock()
	p, ok := h.projects[record.ID]
	h.mu.RUnlock()
	if !ok || p.gate == nil {
		return errTrashStale
	}
	if !p.gate.TryLock() {
		return errTrashBusy
	}
	defer p.gate.Unlock()
	count, err := p.checkRemoval(ctx)
	if err != nil {
		return err
	}
	record.DeletedGoalCount = &count
	err = h.creation.save(key, record)
	if h.creation.records[key].Revision == record.Revision {
		h.mu.Lock()
		delete(h.projects, record.ID)
		h.info = slices.DeleteFunc(h.info, func(info webProjectInfo) bool { return info.ID == record.ID })
		clear(h.routeConfirmations)
		for binding := range h.routeSessions {
			if binding.project == record.ID {
				delete(h.routeSessions, binding)
			}
		}
		h.mu.Unlock()
		p.close()
	}
	return err
}

func (p webProjectBinding) checkRemoval(ctx context.Context) (int, error) {
	out, err := p.client.BoardGet(ctx, uiprotocol.BoardGetArgs{CheckRemoval: true})
	if err != nil {
		return 0, err
	}
	if out.InstanceID != p.info.InstanceID || out.Workspace == nil || out.Workspace.WorkspaceID != p.info.WorkspaceID {
		return 0, errors.New("removal check disagrees with project binding")
	}
	return out.Summary.GoalCount, nil
}

func (h *webProjectsHandler) restoreTrashedProject(ctx context.Context, key string, record webProjectRecord, folder string) error {
	reg := h.creation
	p, err := reg.bind(ctx, record, folder)
	if err != nil {
		return err
	}
	err = reg.save(key, record)
	if reg.records[key].Revision != record.Revision {
		p.close()
		return err
	}
	h.mu.Lock()
	clear(h.routeConfirmations)
	h.projects[record.ID] = p
	h.info = append(h.info, p.info)
	h.mu.Unlock()
	return err
}

func writeWebTrashError(w http.ResponseWriter, instance string, err error) {
	var uiErr *uiclient.Error
	switch {
	case errors.Is(err, errTrashInvalid):
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "未知的回收站操作。")
	case errors.Is(err, errTrashMissing):
		writeProjectProblem(w, instance, http.StatusNotFound, uiprotocol.CodeNotFound, "未找到此回收站对象。")
	case errors.Is(err, errTrashStale):
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeRevisionMismatch, "对象状态已变化，请刷新后重试。")
	case errors.Is(err, errTrashCommand):
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "该请求号已用于不同的回收站操作。")
	case errors.Is(err, errTrashBusy):
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeBusy, "工程仍在处理请求，请稍后重试。")
	case errors.As(err, &uiErr) && uiErr.Code == uiprotocol.CodeConflict:
		writeProjectProblem(w, instance, http.StatusConflict, uiErr.Code, "工程还有未结束的任务、对话、待答或操作。请处理后再尝试移除。")
	case errors.As(err, &uiErr) && uiErr.Code == uiprotocol.CodeBusy:
		writeProjectProblem(w, instance, http.StatusConflict, uiErr.Code, uiErr.Message)
	default:
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "无法完成回收站操作。请刷新核对对象状态，使用同一请求号重试。")
	}
}
