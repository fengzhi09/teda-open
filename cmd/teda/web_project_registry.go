package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"teda/internal/backendlaunch"
	"teda/internal/filelock"
	"teda/internal/l4route"
	"teda/internal/privatepath"
	"teda/internal/uiprotocol"
)

const (
	webProjectIndexMaxBytes = 8 << 20
	webProjectIdentityFile  = ".teda-project-id"
)

type webProjectWorkspaceRegistry struct {
	mu       sync.Mutex
	root     *os.Root
	disk     string
	lock     *filelock.Lock
	opts     webRunOptions
	records  map[string]webProjectRecord
	examples webExampleTrash
}

type webProjectRecord struct {
	DeletedGoalCount *int                       `json:"deleted_goal_count,omitempty"`
	ID               string                     `json:"id"`
	Folder           string                     `json:"folder"`
	Label            string                     `json:"label"`
	Digest           string                     `json:"digest"`
	Created          bool                       `json:"created"`
	GoalID           string                     `json:"goal_id,omitempty"`
	Revision         uint64                     `json:"revision,omitempty"`
	DeletedAt        *time.Time                 `json:"deleted_at,omitempty"`
	TrashCommands    map[string]webTrashCommand `json:"trash_commands,omitempty"`
}

func (h *webProjectsHandler) openProjectRegistry(ctx context.Context, path string, opts webRunOptions) error {
	paths, err := backendlaunch.LocateManaged(path)
	if err != nil {
		return errors.New("--projects-root 必须指定已经存在的父目录")
	}
	root, err := os.OpenRoot(paths.Root)
	if err != nil {
		return errors.New("--projects-root 必须指定可访问的现有父目录")
	}
	reg := &webProjectWorkspaceRegistry{root: root, opts: opts, records: make(map[string]webProjectRecord)}
	h.creation = reg
	if err := os.MkdirAll(paths.DataRoot, 0o700); err != nil {
		return errors.New("无法准备本机工程索引")
	}
	data := filepath.Join(paths.DataRoot, "web-projects")
	if err := ensureProjectPrivateDirectory(data); err != nil {
		return errors.New("无法准备本机工程索引")
	}
	data = filepath.Join(data, paths.WorkspaceID)
	if err := ensureProjectPrivateDirectory(data); err != nil {
		return errors.New("无法准备此父目录的工程索引")
	}
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	reg.lock, err = filelock.AcquireExclusive(lockCtx, filepath.Join(data, "index.lock"))
	if err != nil {
		return errors.New("无法锁定工程索引，请核对此父目录是否已在另一网页进程中打开")
	}
	reg.disk = filepath.Join(data, "index.json")
	if err := reg.load(); err != nil {
		return errors.New("此父目录的工程索引无法验证")
	}

	if err := h.loadExampleTrash(); err != nil {
		return err
	}
	if err := h.loadRouteThreshold(); err != nil {
		return fmt.Errorf("本机工作台的归属评分阈值无法读取：%w", err)
	}
	if err := h.openProjectCreator(ctx, filepath.Join(data, "creator"), paths.WorkspaceID, opts); err != nil {
		return err
	}
	return h.restoreProjects(ctx)
}

func (h *webProjectsHandler) openDefaultProjectRegistry(ctx context.Context, opts webRunOptions) error {
	location, err := l4route.OpenLocation(ctx)
	if err != nil {
		return err
	}
	h.location = location
	root, err := location.OpenSavedRoot()
	if err != nil {
		return err
	}
	dir := location.Directory()
	reg := &webProjectWorkspaceRegistry{
		root: root, opts: opts, disk: filepath.Join(dir, "index.json"), records: make(map[string]webProjectRecord),
	}
	h.creation = reg
	if err := reg.load(); err != nil || (root == nil && len(reg.records) != 0) {
		return errors.New("本机工作台的工程索引无法验证")
	}
	if err := h.loadExampleTrash(); err != nil {
		return err
	}
	if err := h.loadRouteThreshold(); err != nil {
		return fmt.Errorf("本机工作台的归属评分阈值无法读取：%w", err)
	}
	if err := h.openProjectCreator(ctx, filepath.Join(dir, "creator"), "", opts); err != nil {
		return err
	}
	view := location.View()
	h.locationView = &view
	return h.restoreProjects(ctx)
}

func (h *webProjectsHandler) openProjectCreator(ctx context.Context, folder, workspaceID string, opts webRunOptions) error {
	if err := ensureProjectPrivateDirectory(folder); err != nil {
		return errors.New("无法准备隔离的工程创建入口")
	}
	paths, err := backendlaunch.LocateManaged(folder)
	if err != nil {
		return errors.New("无法解析隔离的工程创建入口")
	}
	if workspaceID == "" {
		workspaceID = paths.WorkspaceID
	}
	creator, err := openWebProjectBinding(ctx, paths, webProjectInfo{
		ID: "creator-" + strings.TrimPrefix(workspaceID, "ws-"), Label: "新建项目",
	}, opts)
	if err != nil {
		return fmt.Errorf("隔离的工程创建入口不可用：%w", err)
	}
	h.creator = &creator
	return nil
}

func (h *webProjectsHandler) restoreProjects(ctx context.Context) error {
	reg := h.creation
	var complete []webProjectRecord
	for _, record := range reg.records {
		if record.GoalID != "" {
			h.hadRealProjects = true
			if record.DeletedAt == nil {
				complete = append(complete, record)
			}
		}
	}
	sort.Slice(complete, func(i, j int) bool { return complete[i].ID < complete[j].ID })
	for _, record := range complete {
		folder, err := reg.projectFolder(record, false)
		if err != nil {
			return fmt.Errorf("本机工程 %s 的目录无法核验，已停止接入", record.Folder)
		}
		p, err := reg.bind(ctx, record, folder)
		if err != nil {
			return fmt.Errorf("本机工程 %s 的后台无法绑定：%w", record.Folder, err)
		}
		h.projects[record.ID] = p
		h.info = append(h.info, p.info)
	}
	return nil
}

func (reg *webProjectWorkspaceRegistry) close() {
	_ = reg.lock.Close()
	if reg.root != nil {
		_ = reg.root.Close()
	}
}

func ensureProjectPrivateDirectory(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || !privatepath.Private(path, info) {
		return errors.New("directory is not private")
	}
	return nil
}

func (reg *webProjectWorkspaceRegistry) load() error {
	if err := loadProjectState(reg.disk, &reg.records); err != nil || reg.records == nil {
		return errors.New("project index is invalid")
	}
	seen := make(map[string]bool, len(reg.records))
	for command, rec := range reg.records {
		if !webProjectCommandID.MatchString(command) || !rec.valid() || seen[rec.ID] {
			return errors.New("project index has invalid or duplicate entries")
		}
		seen[rec.ID] = true
	}
	return nil
}

func loadProjectState(path string, out any) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || !privatepath.Private(path, info) {
		return errors.New("project state is not a private regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("project state was replaced")
	}
	raw, err := io.ReadAll(io.LimitReader(f, webProjectIndexMaxBytes+1))
	if err != nil || len(raw) > webProjectIndexMaxBytes || uiprotocol.DecodeStrict(raw, out) != nil {
		return errors.New("project state is invalid")
	}
	return nil
}

func (r webProjectRecord) valid() bool {
	return r.validFolder() && isWebProjectHex(r.Digest, 64) &&
		r.Label != "" && len(r.Label) <= webProjectLabelMaxBytes &&
		(r.GoalID == "" || (r.Created && webProjectCommandID.MatchString(r.GoalID))) &&
		(r.GoalID != "" || r.Revision == 0) &&
		validWebTrashHistory(r.ID, r.revision(), r.DeletedAt, r.TrashCommands, "project")
}

func (r webProjectRecord) validFolder() bool {
	id, prefix := strings.CutPrefix(r.ID, "p-")
	return prefix && isWebProjectHex(id, 32) && r.Folder == "project-"+id
}

func isWebProjectHex(value string, length int) bool {
	if len(value) != length || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (reg *webProjectWorkspaceRegistry) save(command string, record webProjectRecord) error {
	previous, existed := reg.records[command]
	reg.records[command] = record
	if err := reg.write(); err != nil {
		if existed {
			reg.records[command] = previous
		} else {
			delete(reg.records, command)
		}
		return err
	}
	return filelock.SyncDir(filepath.Dir(reg.disk))
}

func (reg *webProjectWorkspaceRegistry) write() error {
	raw, err := json.Marshal(reg.records)
	if err != nil || len(raw) > webProjectIndexMaxBytes {
		return errors.New("project index exceeds its storage budget")
	}
	return writeProjectState(reg.disk, raw)
}

func writeProjectState(path string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".projects-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (reg *webProjectWorkspaceRegistry) checkParent() error {
	path, err := os.Lstat(reg.root.Name())
	if err != nil || !path.IsDir() {
		return errors.New("authorized projects directory moved")
	}
	anchored, err := reg.root.Stat(".")
	if err != nil || !os.SameFile(path, anchored) {
		return errors.New("authorized projects directory was replaced")
	}
	return nil
}

func (reg *webProjectWorkspaceRegistry) projectFolder(record webProjectRecord, create bool) (string, error) {
	if !record.validFolder() {
		return "", errors.New("invalid project registration")
	}
	if err := reg.checkParent(); err != nil {
		return "", err
	}
	folder := record.Folder
	path := filepath.Join(reg.root.Name(), folder)
	info, err := reg.root.Lstat(folder)
	newFolder := create && errors.Is(err, os.ErrNotExist)
	if newFolder {
		if err := reg.root.Mkdir(folder, 0o700); err != nil {
			return "", err
		}
		info, err = reg.root.Lstat(folder)
	}
	if err != nil || !info.IsDir() {
		return "", errors.New("project must be a direct directory within the authorized parent")
	}
	dir, err := reg.root.OpenRoot(folder)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	actual, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		return "", errors.New("project directory was replaced")
	}
	if newFolder {
		marker, err := dir.OpenFile(webProjectIdentityFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", err
		}
		_, err = io.WriteString(marker, record.ID)
		if err := errors.Join(err, marker.Sync(), marker.Close()); err != nil {
			return "", err
		}
		if err := errors.Join(filelock.SyncDir(path), filelock.SyncDir(reg.root.Name())); err != nil {
			return "", err
		}
	}
	markerInfo, err := dir.Lstat(webProjectIdentityFile)
	if err != nil || !markerInfo.Mode().IsRegular() || markerInfo.Size() != int64(len(record.ID)) {
		return "", errors.New("project directory has no matching registration marker")
	}
	marker, err := dir.Open(webProjectIdentityFile)
	if err != nil {
		return "", err
	}
	defer marker.Close()
	opened, err := marker.Stat()
	if err != nil || !os.SameFile(markerInfo, opened) {
		return "", errors.New("project registration marker was replaced")
	}
	value, err := io.ReadAll(io.LimitReader(marker, int64(len(record.ID)+1)))
	if err != nil || string(value) != record.ID {
		return "", errors.New("project registration marker does not match")
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(current, actual) {
		return "", errors.New("project directory was replaced")
	}
	return path, nil
}
