package resourceapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const projectFileLinkPrepared = "prepared"

func prepareProjectFileConfig(cfg ProjectFileConfig) (os.FileInfo, error) {
	if !filepath.IsAbs(cfg.PolicyFile) || !filepath.IsAbs(cfg.StateDir) {
		return nil, NewProblem("InvalidQuery", "项目文件服务需要绝对配置路径和私有状态目录。")
	}
	for _, root := range append([]string{cfg.WorkspaceRoot}, cfg.ExcludedSourceRoots...) {
		if root != "" && (projectFileRootsOverlap(root, cfg.PolicyFile) || projectFileRootsOverlap(root, cfg.StateDir)) {
			return nil, NewProblem("AccessDenied", "项目工作区不能包含宿主文件授权状态。")
		}
	}
	if _, err := loadProjectFileGrants(cfg.PolicyFile); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, NewProblem("DependencyUnavailable", "项目文件私有状态目录不可用。")
	}
	return projectFileStateIdentity(cfg.StateDir)
}

func projectFileStateIdentity(dir string) (os.FileInfo, error) {
	info, err := os.Lstat(dir)
	resolved, resolveErr := filepath.EvalSymlinks(dir)
	if err != nil || resolveErr != nil || filepath.Clean(dir) != resolved || !info.IsDir() || info.Mode().Perm() != 0o700 || !projectFileOwnedByHost(info) {
		return nil, NewProblem("AccessDenied", "项目文件状态必须位于真实的 0700 私有目录。")
	}
	return info, nil
}

func openProjectFileParent(loc ProjectFileLocation) (*os.Root, string, error) {
	return openProjectFileParentIdentity(loc, nil)
}

func openProjectFileParentIdentity(loc ProjectFileLocation, identity *os.FileInfo) (*os.Root, string, error) {
	denied := NewProblem("AccessDenied", "项目文件所在目录已变化、包含符号链接或不可用。")
	volume := filepath.VolumeName(loc.Root) + string(filepath.Separator)
	root, err := os.OpenRoot(volume)
	if err != nil {
		return nil, "", denied
	}
	dirs := strings.Split(strings.TrimPrefix(loc.Root, volume), string(filepath.Separator))
	parts := strings.Split(loc.Path, "/")
	for i, part := range append(dirs, parts[:len(parts)-1]...) {
		expected, err := root.Lstat(part)
		if err != nil || !expected.IsDir() {
			root.Close()
			return nil, "", denied
		}
		child, err := root.OpenRoot(part)
		root.Close()
		if err != nil {
			return nil, "", denied
		}
		info, err := child.Stat(".")
		if err != nil || !os.SameFile(expected, info) {
			child.Close()
			return nil, "", denied
		}
		if identity != nil && i == len(dirs)-1 {
			*identity = info
		}
		root = child
	}
	return root, parts[len(parts)-1], nil
}

func readProjectFile(root *os.Root, name, expected string, limit int) ([]byte, error) {
	return readProjectFileIdentity(root, name, expected, limit, nil)
}

func readProjectFileIdentity(root *os.Root, name, expected string, limit int, identity *os.FileInfo) ([]byte, error) {
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() {
		return nil, NewProblem("AccessDenied", "项目文件缺失或不是普通文件。")
	}
	if before.Size() > int64(limit) {
		return nil, NewProblem("BudgetExceeded", "项目文件超出授权字节上限。")
	}
	f, err := openRegularProjectFile(root, name)
	if err != nil {
		return nil, NewProblem("AccessDenied", "项目文件不可读。")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return nil, NewProblem("RevisionConflict", "项目文件已被替换。")
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, NewProblem("BudgetExceeded", "项目文件不可读或超出授权字节上限。")
	}
	after, err := root.Lstat(name)
	if err != nil || !os.SameFile(opened, after) || projectFileDigest(data) != expected {
		return nil, NewProblem("RevisionConflict", "项目文件与授权版本摘要不符。")
	}
	if identity != nil {
		*identity = opened
	}
	return data, nil
}

func projectFileDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func saveProjectFileRecord(dir, name string, record projectFileRecord) error {
	f, err := os.CreateTemp(dir, ".record-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(record); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncProjectFileDir(dir)
}

func syncProjectFileDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (d *Dispatcher) publishProjectFileCopy(ctx context.Context, key string, record projectFileRecord, b Binding, g ProjectFileGrant, source projectFileSourceIdentity, content []byte) (ProjectFileReceipt, error) {
	target, name, err := openProjectFileParent(g.Write.Destination)
	if err != nil {
		return ProjectFileReceipt{}, err
	}
	defer target.Close()
	if _, err := target.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		return ProjectFileReceipt{}, NewProblem("RevisionConflict", "复制目标已存在或无法核验。")
	}
	if err := d.reverifyCopy(ctx, b, g); err != nil {
		return ProjectFileReceipt{}, err
	}

	stageDir := ".teda-copy-" + rand.Text()
	if err := target.Mkdir(stageDir, 0o700); err != nil {
		return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "目标目录不能暂存受控文件。")
	}
	record.Stage = stageDir + "/data"
	cleanup := true
	defer func() {
		if cleanup {
			_ = removeProjectFileStage(target, record.Stage)
		}
	}()
	f, err := target.OpenFile(record.Stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "目标目录不能暂存受控文件。")
	}
	_, writeErr := f.Write(content)
	stageInfo, statErr := f.Stat()
	if err := errors.Join(writeErr, statErr, f.Sync(), f.Close()); err != nil {
		return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "暂存受控文件失败。")
	}
	if err := syncProjectFileRoot(target, stageDir); err != nil {
		return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "无法持久化复制暂存记录。")
	}
	if err := syncProjectFileRoot(target, "."); err != nil {
		return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "无法持久化复制暂存目录。")
	}
	record.Receipt.DestinationBefore = "absent"
	record.LinkPhase = projectFileLinkPrepared
	if err := d.saveProjectFileRecord(key, record); err != nil {
		return ProjectFileReceipt{}, err
	}
	// Persist an unknown outcome before attempting the link so a crash cannot authorize a second write.
	record.LinkPhase = ""
	cleanup = false
	if err := d.saveProjectFileRecord(key, record); err != nil {
		return ProjectFileReceipt{}, err
	}
	linkErr := d.verifyProjectFileCopyCommit(ctx, b, g, source, target, record.Stage, stageInfo)
	if linkErr == nil {
		linkErr = target.Link(record.Stage, name)
		if errors.Is(linkErr, os.ErrExist) {
			linkErr = NewProblem("RevisionConflict", "复制目标已存在。")
		} else if linkErr != nil {
			return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "无法原子创建目标文件。")
		}
	}
	if linkErr != nil {
		record.LinkPhase = projectFileLinkPrepared
		if err := d.saveProjectFileRecord(key, record); err != nil {
			return ProjectFileReceipt{}, err
		}
		cleanup = true
		return ProjectFileReceipt{}, linkErr
	}
	receipt, err := d.finishProjectFileCopy(target, name, key, record)
	cleanup = err == nil
	return receipt, err
}

func (d *Dispatcher) verifyProjectFileCopyCommit(ctx context.Context, b Binding, g ProjectFileGrant, source projectFileSourceIdentity, target *os.Root, stagePath string, stageInfo os.FileInfo) error {
	if err := d.reverifyCopy(ctx, b, g); err != nil {
		return err
	}
	_, freshSource, err := d.projectFileSource(b, g)
	if err != nil {
		return err
	}
	if !source.same(freshSource) {
		return NewProblem("RevisionConflict", "复制来源已被替换。")
	}
	freshTarget, _, err := openProjectFileParent(g.Write.Destination)
	if err != nil {
		return err
	}
	defer freshTarget.Close()
	oldDir, oldErr := target.Stat(".")
	freshDir, freshErr := freshTarget.Stat(".")
	currentStage, currentErr := target.Lstat(stagePath)
	if oldErr != nil || freshErr != nil || currentErr != nil || !os.SameFile(oldDir, freshDir) || !os.SameFile(stageInfo, currentStage) {
		return NewProblem("RevisionConflict", "目标目录或暂存文件发生变化。")
	}
	if err := d.reverifyCopy(ctx, b, g); err != nil {
		return err
	}
	return nil
}

func (d *Dispatcher) reverifyCopy(ctx context.Context, b Binding, g ProjectFileGrant) error {
	if err := d.reverifyProjectFile(ctx, b, g); err != nil {
		return err
	}
	if !g.canWrite() {
		return NewProblem("AccessDenied", "复制写授权已失效。")
	}
	return nil
}

func (d *Dispatcher) recoverProjectFileCopy(key string, record projectFileRecord, g ProjectFileGrant) (ProjectFileReceipt, error) {
	target, name, err := openProjectFileParent(g.Write.Destination)
	if err != nil {
		return ProjectFileReceipt{}, err
	}
	defer target.Close()
	receipt, err := d.finishProjectFileCopy(target, name, key, record)
	if err == nil {
		_ = removeProjectFileStage(target, record.Stage)
	}
	return receipt, err
}

func (d *Dispatcher) discardPreparedProjectFileStage(record projectFileRecord, g ProjectFileGrant) error {
	target, _, err := openProjectFileParent(g.Write.Destination)
	if err != nil {
		return err
	}
	defer target.Close()
	return removeProjectFileStage(target, record.Stage)
}

func removeProjectFileStage(target *os.Root, stage string) error {
	stageRoot, stageName, err := openProjectFileStage(target, stage)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer stageRoot.Close()
	if err := stageRoot.Remove(stageName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return NewProblem("DependencyUnavailable", "不能清理尚未写入的复制暂存文件。")
	}
	if err := target.Remove(filepath.Dir(stage)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return NewProblem("DependencyUnavailable", "不能清理尚未写入的复制暂存目录。")
	}
	return nil
}

func openProjectFileStage(target *os.Root, stagePath string) (*os.Root, string, error) {
	stageDir, stageName, ok := strings.Cut(stagePath, "/")
	if !ok || !strings.HasPrefix(stageDir, ".teda-copy-") || !projectFileID.MatchString(strings.TrimPrefix(stageDir, ".teda-copy-")) || stageName != "data" {
		return nil, "", NewProblem("DependencyUnavailable", "复制暂存证据缺失。")
	}
	stageRootInfo, err := target.Lstat(stageDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	if err != nil || !stageRootInfo.IsDir() || stageRootInfo.Mode().Perm() != 0o700 || !projectFileOwnedByHost(stageRootInfo) {
		return nil, "", NewProblem("DependencyUnavailable", "复制暂存目录无法核验。")
	}
	stageRoot, err := target.OpenRoot(stageDir)
	if err != nil {
		return nil, "", NewProblem("DependencyUnavailable", "复制暂存目录无法打开。")
	}
	openedStage, err := stageRoot.Stat(".")
	if err != nil || !os.SameFile(stageRootInfo, openedStage) {
		stageRoot.Close()
		return nil, "", NewProblem("DependencyUnavailable", "复制暂存目录已被替换。")
	}
	return stageRoot, stageName, nil
}

func (d *Dispatcher) finishProjectFileCopy(target *os.Root, name, key string, record projectFileRecord) (ProjectFileReceipt, error) {
	stageRoot, stageName, err := openProjectFileStage(target, record.Stage)
	if err != nil {
		return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "原复制回执待核验，无法确认写入结果。")
	}
	defer stageRoot.Close()
	stage, stageErr := stageRoot.Lstat(stageName)
	destination, destErr := target.Lstat(name)
	if stageErr != nil || destErr != nil || !stage.Mode().IsRegular() || !destination.Mode().IsRegular() || !os.SameFile(stage, destination) {
		return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "原复制回执待核验，无法确认写入结果。")
	}
	if _, err := readProjectFile(target, name, record.Receipt.File.SHA256, record.Receipt.Bytes); err != nil {
		return ProjectFileReceipt{}, err
	}
	if err := syncProjectFileRoot(target, "."); err != nil {
		return ProjectFileReceipt{}, NewProblem("DependencyUnavailable", "无法持久化目标目录。")
	}
	record.Receipt.Status = "copied"
	record.Receipt.Writes = 1
	record.Receipt.DestinationAfter = record.Receipt.File.SHA256
	if err := d.saveProjectFileRecord(key, record); err != nil {
		return ProjectFileReceipt{}, err
	}
	return record.Receipt, nil
}

func syncProjectFileRoot(root *os.Root, name string) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
