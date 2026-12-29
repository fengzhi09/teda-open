package resourceapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"teda/internal/filelock"
)

const (
	FuncProjectFileInspect = "resource.project_file.inspect"
	FuncProjectFileRead    = "resource.project_file.read"
	FuncProjectFileCopy    = "resource.project_file.copy"
	FuncProjectFileReceipt = "resource.project_file.receipt"

	ToolProjectFileInspect = "teda_project_file_inspect"
	ToolProjectFileRead    = "teda_project_file_read"
	ToolProjectFileCopy    = "teda_project_file_copy"
	ToolProjectFileReceipt = "teda_project_file_receipt"
)

type ProjectFileInput struct {
	GrantID string `json:"grant_id"`
}

type ProjectFileReadInput struct {
	GrantID                string `json:"grant_id"`
	ExpectedSHA256         string `json:"expected_sha256"`
	ExpectedReadGeneration string `json:"expected_read_generation"`
}

type ProjectFileTransferInput struct {
	GrantID                 string `json:"grant_id"`
	OperationID             string `json:"operation_id"`
	ExpectedSHA256          string `json:"expected_sha256"`
	ExpectedReadGeneration  string `json:"expected_read_generation"`
	ExpectedWriteGeneration string `json:"expected_write_generation"`
}

type ProjectFileCopyInput struct {
	GrantID     string `json:"grant_id"`
	OperationID string `json:"operation_id"`
}

type ProjectFileInfo struct {
	Purpose           string `json:"purpose"`
	GrantID           string `json:"grant_id"`
	SourceWorkspaceID string `json:"source_workspace_id"`
	Revision          string `json:"revision"`
	SHA256            string `json:"sha256"`
	ReadGeneration    string `json:"read_generation"`
	TargetWorkspaceID string `json:"target_workspace_id,omitempty"`
	WriteGeneration   string `json:"write_generation,omitempty"`
	CanCopy           bool   `json:"can_copy"`
}

type ProjectFileReadOutput struct {
	File    ProjectFileInfo `json:"file"`
	Content string          `json:"content_base64"`
}

type ProjectFileReceipt struct {
	File              ProjectFileInfo `json:"file"`
	OperationID       string          `json:"operation_id,omitempty"`
	Action            string          `json:"action"`
	Status            string          `json:"status"`
	Bytes             int             `json:"bytes"`
	Writes            int             `json:"writes"`
	DestinationBefore string          `json:"destination_before,omitempty"`
	DestinationAfter  string          `json:"destination_after,omitempty"`
	RecordedAt        time.Time       `json:"recorded_at"`
}

type projectFileRecord struct {
	Scope       ProjectFileScope
	Receipt     ProjectFileReceipt
	GrantDigest string
	Stage       string
	LinkPhase   string `json:",omitempty"`
}

func (g ProjectFileGrant) info() ProjectFileInfo {
	info := ProjectFileInfo{
		GrantID: g.ID, Purpose: g.Purpose, SourceWorkspaceID: g.Source.WorkspaceID, Revision: g.Revision,
		SHA256: g.SHA256, ReadGeneration: g.ReadGeneration, CanCopy: g.canWrite(),
	}
	if info.CanCopy {
		info.TargetWorkspaceID, info.WriteGeneration = g.Write.Destination.WorkspaceID, g.Write.Generation
	}
	return info
}

func (d *Dispatcher) projectFileInfo(g ProjectFileGrant) ProjectFileInfo {
	if d.projectFiles.ReadOnly {
		g.Write = nil
	}
	return g.info()
}

func (d *Dispatcher) projectFileRoutes() []boundRoute {
	if d.projectFiles == nil {
		return nil
	}
	routes := []boundRoute{
		bind(d, FuncProjectFileInspect, readOnlyTool(ToolProjectFileInspect, "核对当前任务获准文件的归属、固定版本和复制资格。"), d.inspectProjectFile, nil),
		bind(d, FuncProjectFileRead, readOnlyTool(ToolProjectFileRead, "按当前任务的授权标识读取固定版本的单个文件。"), d.readProjectFile, nil),
	}
	if d.projectFiles.ReadOnly {
		return routes
	}
	return append(routes,
		bind(d, FuncProjectFileCopy, newTool(ToolProjectFileCopy, "按独立复制授权创建指定文件；重试请使用原 operation_id。"), d.copyProjectFile, nil),
		bind(d, FuncProjectFileReceipt, readOnlyTool(ToolProjectFileReceipt, "查询当前任务的原始复制回执。"), d.projectFileReceipt, nil),
	)
}

func (d *Dispatcher) inspectProjectFile(ctx context.Context, b Binding, in ProjectFileInput) (ProjectFileInfo, error) {
	g, err := d.projectFileGrant(b, in.GrantID)
	if err != nil {
		return ProjectFileInfo{}, err
	}
	if err := d.reverifyProjectFile(ctx, b, g); err != nil {
		return ProjectFileInfo{}, err
	}
	content, source, err := d.projectFileSource(b, g)
	if err != nil {
		return ProjectFileInfo{}, err
	}
	if err := d.reverifyProjectFile(ctx, b, g); err != nil {
		return ProjectFileInfo{}, err
	}
	if err := d.trackProjectFile(b, g, source); err != nil {
		return ProjectFileInfo{}, err
	}
	return d.projectFileInfo(g), d.recordProjectFile(b, g, "inspect", len(content))
}

func (d *Dispatcher) readProjectFile(ctx context.Context, b Binding, in ProjectFileReadInput) (ProjectFileReadOutput, error) {
	g, err := d.projectFileGrant(b, in.GrantID)
	if err != nil {
		return ProjectFileReadOutput{}, err
	}
	if in.ExpectedSHA256 != g.SHA256 || in.ExpectedReadGeneration != g.ReadGeneration {
		return ProjectFileReadOutput{}, NewProblem("RevisionConflict", "读取请求的摘要或授权代次已失效。")
	}
	if err := d.reverifyProjectFile(ctx, b, g); err != nil {
		return ProjectFileReadOutput{}, err
	}
	content, source, err := d.projectFileSource(b, g)
	if err != nil {
		return ProjectFileReadOutput{}, err
	}
	if err := d.reverifyProjectFile(ctx, b, g); err != nil {
		return ProjectFileReadOutput{}, err
	}
	if err := d.trackProjectFile(b, g, source); err != nil {
		return ProjectFileReadOutput{}, err
	}
	if err := d.recordProjectFile(b, g, "read", len(content)); err != nil {
		return ProjectFileReadOutput{}, err
	}
	return ProjectFileReadOutput{File: d.projectFileInfo(g), Content: base64.StdEncoding.EncodeToString(content)}, nil
}

func (d *Dispatcher) projectFileSource(b Binding, g ProjectFileGrant) ([]byte, projectFileSourceIdentity, error) {
	var source projectFileSourceIdentity
	limit, err := d.effectiveMaxBytes(b, 0)
	if err != nil {
		return nil, source, err
	}
	root, name, err := openProjectFileParentIdentity(g.Source, &source.root)
	if err != nil {
		return nil, source, err
	}
	defer root.Close()
	source.parent, err = root.Stat(".")
	if err != nil {
		return nil, source, NewProblem("AccessDenied", "项目文件父目录不可用。")
	}
	content, err := readProjectFileIdentity(root, name, g.SHA256, limit, &source.file)
	return content, source, err
}

func projectFileHash(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return projectFileDigest(data)
}

func (d *Dispatcher) reverifyProjectFile(ctx context.Context, b Binding, g ProjectFileGrant) error {
	if err := ctx.Err(); err != nil {
		return NewProblem("DependencyUnavailable", "项目文件操作已取消。")
	}
	if check := d.projectFiles.CheckRun; check != nil && check(ctx) != nil {
		return NewProblem("AccessDenied", "项目文件运行授权已失效。")
	}
	ra, ok := authFromContext(ctx)
	if !ok || d.authorizer == nil {
		return NewProblem("AccessDenied", "缺少可复核的项目文件授权。")
	}
	freshBinding, err := d.authorizer.Reverify(ctx, ra.digest, b)
	if err != nil {
		return err
	}
	if freshBinding.projectFileScope() != b.projectFileScope() {
		return NewProblem("AccessDenied", "项目文件任务或目标修订已变更。")
	}
	fresh, err := d.projectFileGrant(b, g.ID)
	if err != nil {
		return err
	}
	if projectFileHash(fresh) != projectFileHash(g) {
		return NewProblem("RevisionConflict", "项目文件授权已变化。")
	}
	return nil
}

func (d *Dispatcher) recordProjectFile(b Binding, g ProjectFileGrant, action string, bytes int) error {
	return d.saveProjectFileRecord("access-"+rand.Text(), projectFileRecord{
		Scope: b.projectFileScope(), GrantDigest: projectFileHash(g),
		Receipt: ProjectFileReceipt{File: d.projectFileInfo(g), Action: action, Status: "verified", Bytes: bytes, RecordedAt: time.Now().UTC()},
	})
}

func (d *Dispatcher) saveProjectFileRecord(key string, record projectFileRecord) error {
	if err := d.checkProjectFileState(); err != nil {
		return err
	}
	if err := saveProjectFileRecord(d.projectFiles.StateDir, key+".json", record); err != nil {
		return NewProblem("DependencyUnavailable", "项目文件回执无法持久化。")
	}
	return nil
}

func projectFileOperationKey(b Binding, in ProjectFileCopyInput) (string, error) {
	if !projectFileID.MatchString(in.GrantID) || !projectFileID.MatchString(in.OperationID) {
		return "", NewProblem("InvalidQuery", "需要有效的 grant_id 与 operation_id。")
	}
	return "copy-" + projectFileHash(struct {
		Scope     ProjectFileScope
		Operation string
	}{b.projectFileScope(), in.OperationID}), nil
}

func (d *Dispatcher) checkProjectFileState() error {
	info, err := projectFileStateIdentity(d.projectFiles.StateDir)
	if err != nil || !os.SameFile(d.projectFileState, info) {
		return NewProblem("DependencyUnavailable", "项目文件回执状态目录已变化。")
	}
	return nil
}

func (d *Dispatcher) loadProjectFileReceipt(key string, b Binding, in ProjectFileCopyInput) (projectFileRecord, error) {
	if err := d.checkProjectFileState(); err != nil {
		return projectFileRecord{}, err
	}
	denied := NewProblem("DependencyUnavailable", "无法核验原始项目文件回执。")
	root, err := os.OpenRoot(d.projectFiles.StateDir)
	if err != nil {
		return projectFileRecord{}, denied
	}
	defer root.Close()
	rootInfo, err := root.Stat(".")
	if err != nil || !os.SameFile(d.projectFileState, rootInfo) {
		return projectFileRecord{}, denied
	}
	name := key + ".json"
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return projectFileRecord{}, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !projectFileOwnedByHost(info) {
		return projectFileRecord{}, denied
	}
	f, err := openRegularProjectFile(root, name)
	if err != nil {
		return projectFileRecord{}, denied
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return projectFileRecord{}, denied
	}
	data, err := io.ReadAll(io.LimitReader(f, maxProjectFilePolicyBytes+1))
	var record projectFileRecord
	if err != nil || len(data) > maxProjectFilePolicyBytes || StrictDecodeJSON(data, &record) != nil || record.Scope != b.projectFileScope() ||
		record.Receipt.OperationID != in.OperationID || record.Receipt.Action != "copy" {
		return projectFileRecord{}, NewProblem("DependencyUnavailable", "无法核验原始项目文件回执。")
	}
	if record.Receipt.File.GrantID != in.GrantID {
		return projectFileRecord{}, NewProblem("RevisionConflict", "operation_id 已用于其他文件授权。")
	}
	return record, nil
}

func (d *Dispatcher) projectFileReceipt(ctx context.Context, b Binding, in ProjectFileCopyInput) (ProjectFileReceipt, error) {
	g, err := d.projectFileGrant(b, in.GrantID)
	if err != nil {
		return ProjectFileReceipt{}, err
	}
	key, err := projectFileOperationKey(b, in)
	if err != nil {
		return ProjectFileReceipt{}, err
	}
	record, err := d.loadProjectFileReceipt(key, b, in)
	if err != nil {
		return ProjectFileReceipt{}, err
	}
	if record.Receipt.Status == "" {
		return ProjectFileReceipt{}, NewProblem("NotFound", "当前任务没有该复制回执。")
	}
	if record.GrantDigest != projectFileHash(g) || !g.canWrite() {
		return ProjectFileReceipt{}, NewProblem("AccessDenied", "原复制回执所属授权已失效。")
	}
	return record.Receipt, d.reverifyProjectFile(ctx, b, g)
}

func (d *Dispatcher) copyProjectFile(ctx context.Context, b Binding, in ProjectFileTransferInput) (ProjectFileReceipt, error) {
	g, err := d.projectFileGrant(b, in.GrantID)
	if err != nil {
		return ProjectFileReceipt{}, err
	}
	if !g.canWrite() {
		return ProjectFileReceipt{}, NewProblem("AccessDenied", "复制需要独立、有效的目标写授权。")
	}
	if in.ExpectedSHA256 != g.SHA256 || in.ExpectedReadGeneration != g.ReadGeneration || in.ExpectedWriteGeneration != g.Write.Generation {
		return ProjectFileReceipt{}, NewProblem("RevisionConflict", "复制请求的摘要或授权代次已失效。")
	}
	lookup := ProjectFileCopyInput{GrantID: in.GrantID, OperationID: in.OperationID}
	key, err := projectFileOperationKey(b, lookup)
	if err != nil {
		return ProjectFileReceipt{}, err
	}
	if err := d.checkProjectFileState(); err != nil {
		return ProjectFileReceipt{}, err
	}
	lock, err := filelock.AcquireExclusive(ctx, filepath.Join(d.projectFiles.StateDir, key+".lock"))
	if err != nil {
		return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "复制回执锁不可用。")
	}
	defer lock.Close()
	record, err := d.loadProjectFileReceipt(key, b, lookup)
	if err != nil {
		return ProjectFileReceipt{}, err
	}
	if record.Receipt.Status != "" {
		if record.GrantDigest != projectFileHash(g) {
			return ProjectFileReceipt{}, NewProblem("RevisionConflict", "原复制回执绑定的授权代次已变化。")
		}
		if err := d.reverifyProjectFile(ctx, b, g); err != nil {
			return ProjectFileReceipt{}, err
		}
		if record.Receipt.Status != "pending" {
			return record.Receipt, nil
		}
		if record.LinkPhase != projectFileLinkPrepared {
			return d.recoverProjectFileCopy(key, record, g)
		}
		if err := d.discardPreparedProjectFileStage(record, g); err != nil {
			return ProjectFileReceipt{}, err
		}
	}
	if err := d.reverifyCopy(ctx, b, g); err != nil {
		return ProjectFileReceipt{}, err
	}
	content, source, err := d.projectFileSource(b, g)
	if err != nil {
		return ProjectFileReceipt{}, err
	}
	record = projectFileRecord{
		Scope: b.projectFileScope(), GrantDigest: projectFileHash(g),
		Receipt: ProjectFileReceipt{File: g.info(), OperationID: in.OperationID, Action: "copy",
			Status: "pending", Bytes: len(content), RecordedAt: time.Now().UTC()},
	}
	if err := d.trackProjectFile(b, g, source); err != nil {
		return ProjectFileReceipt{}, err
	}
	return d.publishProjectFileCopy(ctx, key, record, b, g, source, content)
}
