package resourceapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	maxProjectFilePolicyBytes = 1 << 20
	ProjectFilePolicyEnv      = "TEDA_PROJECT_FILE_POLICY"
	ProjectFileStateEnv       = "TEDA_PROJECT_FILE_STATE"
)

var projectFileID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

type ProjectFileScope struct {
	WorkspaceID  string `json:"workspace_id"`
	SubjectID    string `json:"subject_id"`
	GoalID       string `json:"goal_id"`
	TaskID       string `json:"task_id"`
	GoalRevision uint64 `json:"goal_revision"`
	StoreID      string `json:"store_id,omitempty"`
	BrandID      string `json:"brand_id,omitempty"`
	TeamID       string `json:"team_id,omitempty"`
}

type ProjectFileLocation struct {
	WorkspaceID string `json:"workspace_id"`
	Root        string `json:"root"`
	Path        string `json:"path"`
}

type ProjectFileWriteGrant struct {
	Destination ProjectFileLocation `json:"destination"`
	Generation  string              `json:"generation"`
	ExpiresAt   time.Time           `json:"expires_at"`
}

type ProjectFileGrant struct {
	Purpose        string                 `json:"purpose"`
	ID             string                 `json:"grant_id"`
	Scope          ProjectFileScope       `json:"scope"`
	Source         ProjectFileLocation    `json:"source"`
	Revision       string                 `json:"revision"`
	SHA256         string                 `json:"sha256"`
	ReadGeneration string                 `json:"read_generation"`
	ExpiresAt      time.Time              `json:"expires_at"`
	Write          *ProjectFileWriteGrant `json:"write,omitempty"`
}

// ProjectFileConfig is supplied by the trusted host. Policy is re-read on each
// operation so atomic replacement or removal revokes live grants.
type ProjectFileConfig struct {
	CheckRun            func(context.Context) error
	PolicyFile          string
	StateDir            string
	WorkspaceRoot       string
	WorkspaceID         string
	ExcludedSourceRoots []string
	TrackSession        bool
	ReadOnly            bool
}

func (b Binding) projectFileScope() ProjectFileScope {
	return ProjectFileScope{
		WorkspaceID: b.Caller.WorkspaceID, SubjectID: b.SubjectID, GoalID: b.GoalID, TaskID: b.TaskID,
		GoalRevision: b.GoalRevision, StoreID: b.Caller.StoreID, BrandID: b.Caller.BrandID, TeamID: b.Caller.TeamID,
	}
}

func (s ProjectFileScope) valid() bool {
	return s.WorkspaceID != "" && s.SubjectID != "" && s.GoalID != "" && s.TaskID != "" && s.GoalRevision > 0
}

func (l ProjectFileLocation) valid() bool {
	return l.WorkspaceID != "" && filepath.IsAbs(l.Root) && filepath.VolumeName(l.Root)+string(filepath.Separator) != l.Root &&
		filepath.Clean(l.Root) == l.Root && fs.ValidPath(l.Path) && l.Path != "." && !strings.ContainsAny(l.Path, "\\:\x00")
}

func (g ProjectFileGrant) valid() bool {
	digest, err := hex.DecodeString(g.SHA256)
	if strings.TrimSpace(g.Purpose) == "" || len(g.Purpose) > 256 || err != nil || len(digest) != sha256.Size || g.SHA256 != strings.ToLower(g.SHA256) ||
		!projectFileID.MatchString(g.ID) || !projectFileID.MatchString(g.Revision) || !projectFileID.MatchString(g.ReadGeneration) ||
		!g.Scope.valid() || !g.Source.valid() || g.Source.WorkspaceID == g.Scope.WorkspaceID || g.ExpiresAt.IsZero() {
		return false
	}
	return g.Write == nil || (g.Write.Destination.valid() && g.Write.Destination.WorkspaceID == g.Scope.WorkspaceID &&
		!pathWithinProject(g.Source.Root, g.Write.Destination.Root) && !pathWithinProject(g.Write.Destination.Root, g.Source.Root) && projectFileID.MatchString(g.Write.Generation) && !g.Write.ExpiresAt.IsZero())
}

func loadProjectFileGrants(file string) ([]ProjectFileGrant, error) {
	before, err := os.Lstat(file)
	resolved, resolveErr := filepath.EvalSymlinks(file)
	if resolveErr != nil || resolved != file || err != nil || !before.Mode().IsRegular() || before.Mode().Perm() != 0o600 || !projectFileOwnedByHost(before) {
		return nil, NewProblem("AccessDenied", "项目文件授权配置不可用。")
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, NewProblem("AccessDenied", "项目文件授权配置不可用。")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) {
		return nil, NewProblem("AccessDenied", "项目文件授权配置已变化。")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxProjectFilePolicyBytes+1))
	if err != nil || len(data) > maxProjectFilePolicyBytes {
		return nil, NewProblem("AccessDenied", "项目文件授权配置不可用。")
	}
	var grants []ProjectFileGrant
	if err := StrictDecodeJSON(data, &grants); err != nil || grants == nil {
		return nil, NewProblem("AccessDenied", "项目文件授权配置无效。")
	}
	seen := make(map[string]bool, len(grants))
	for _, g := range grants {
		if !g.valid() || seen[g.ID] {
			return nil, NewProblem("AccessDenied", "项目文件授权配置无效。")
		}
		seen[g.ID] = true
	}
	return grants, nil
}

func (d *Dispatcher) projectFileGrant(b Binding, id string) (ProjectFileGrant, error) {
	if d.projectFiles == nil || !b.projectFileScope().valid() {
		return ProjectFileGrant{}, NewProblem("AccessDenied", "当前身份缺少任务级文件授权。")
	}
	if !projectFileID.MatchString(id) {
		return ProjectFileGrant{}, NewProblem("InvalidQuery", "需要有效的 grant_id。")
	}
	grants, err := loadProjectFileGrants(d.projectFiles.PolicyFile)
	if err != nil {
		return ProjectFileGrant{}, err
	}
	for _, g := range grants {
		if g.ID != id || g.Scope != b.projectFileScope() || !time.Now().Before(g.ExpiresAt) {
			continue
		}
		if err := d.checkProjectFileGrantLocation(b, g); err != nil {
			return ProjectFileGrant{}, err
		}
		return g, nil
	}
	return ProjectFileGrant{}, NewProblem("AccessDenied", "当前任务的文件授权缺失或已失效。")
}

func projectFileWorkspaceIdentity(root string) (os.FileInfo, error) {
	actual, err := filepath.EvalSymlinks(root)
	if err != nil || actual != root || !filepath.IsAbs(root) {
		return nil, NewProblem("AccessDenied", "项目文件需要登记真实的工作区根目录。")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return nil, NewProblem("AccessDenied", "项目文件工作区不可用。")
	}
	return info, nil
}

func (d *Dispatcher) checkProjectFileGrantLocation(b Binding, g ProjectFileGrant) error {
	if expected := d.projectFiles.WorkspaceID; expected != "" && b.Caller.WorkspaceID != expected {
		return NewProblem("AccessDenied", "项目文件授权不属于该网关登记的工作区。")
	}
	if root := d.projectFiles.WorkspaceRoot; root != "" {
		current, err := projectFileWorkspaceIdentity(root)
		if err != nil || !os.SameFile(current, d.projectFileWorkspace) {
			return NewProblem("AccessDenied", "项目文件授权的工作区目录已变化。")
		}
		if projectFileRootsOverlap(root, g.Source.Root) {
			return NewProblem("AccessDenied", "来源工程与当前工作区重叠。")
		}
		if !d.projectFiles.ReadOnly && g.Write != nil && g.Write.Destination.Root != root {
			return NewProblem("AccessDenied", "项目文件复制目标与当前工作区不符。")
		}
	}
	for _, root := range d.projectFiles.ExcludedSourceRoots {
		if projectFileRootsOverlap(root, g.Source.Root) || (!d.projectFiles.ReadOnly && g.Write != nil && projectFileRootsOverlap(root, g.Write.Destination.Root)) {
			return NewProblem("AccessDenied", "项目文件授权与运行副本或挂载重叠。")
		}
	}
	roots := []string{g.Source.Root}
	if !d.projectFiles.ReadOnly && g.Write != nil {
		if d.projectFiles.WorkspaceRoot == "" {
			return NewProblem("AccessDenied", "复制需要登记任务所归属的工作区根目录。")
		}
		destination := g.Write.Destination.Root
		if projectFileRootsOverlap(g.Source.Root, destination) {
			return NewProblem("AccessDenied", "来源工程与复制目标重叠。")
		}
		roots = append(roots, destination)
	}
	for _, root := range roots {
		if projectFileRootsOverlap(root, d.projectFiles.StateDir) || projectFileRootsOverlap(root, d.projectFiles.PolicyFile) {
			return NewProblem("AccessDenied", "项目目录不能包含宿主文件授权状态。")
		}
	}
	return nil
}

func (g ProjectFileGrant) canWrite() bool {
	return g.Write != nil && time.Now().Before(g.Write.ExpiresAt)
}

func projectFileRootsOverlap(a, b string) bool {
	if actual, err := filepath.EvalSymlinks(a); err == nil {
		a = actual
	}
	if actual, err := filepath.EvalSymlinks(b); err == nil {
		b = actual
	}
	if pathWithinProject(a, b) || pathWithinProject(b, a) {
		return true
	}
	return projectFileRootWithin(a, b) || projectFileRootWithin(b, a)
}

func projectFileRootWithin(ancestor, path string) bool {
	root, err := os.Stat(ancestor)
	if err != nil {
		return false
	}
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(root, info) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

func pathWithinProject(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (d *Dispatcher) projectFileToolScope(b Binding) (read, write bool) {
	scope := b.projectFileScope()
	if d.projectFiles == nil || !scope.valid() {
		return false, false
	}
	grants, err := loadProjectFileGrants(d.projectFiles.PolicyFile)
	if err != nil {
		return false, false
	}
	now := time.Now()
	for _, grant := range grants {
		if grant.Scope != scope || !now.Before(grant.ExpiresAt) || d.checkProjectFileGrantLocation(b, grant) != nil {
			continue
		}
		if !d.projectFiles.ReadOnly && grant.canWrite() {
			return true, true
		}
		read = true
	}
	return read, false
}
