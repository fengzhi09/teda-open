// Package verification 实现任务私有副本准备、候选冻结与独立验收。
//
// Store 同时实现 runmodel.Preparer、runmodel.Verifier 与 ArtifactReader。目录布局（Root 0700，
// 必须位于所有授权 source/read/test roots 之外）：
//
//	<Root>/tasks/<taskID>/<runID>/source      基线副本
//	<Root>/tasks/<taskID>/<runID>/workspace   执行副本（RunSpec.Spec.Workspace.Root）
//	<Root>/tasks/<taskID>/<runID>/ro/<n>      只读参考副本
//	<Root>/tasks/<taskID>/<runID>/candidate   冻结候选（只读）
//	<Root>/tasks/<taskID>/artifacts/          patch-<cand>.txt、report-<cand>.json
//
// 验收在独立 Docker 容器内运行固定镜像与 Argv：candidate 与受信测试树只读挂载，仅 /tmp 可写，
// 无网络、非 root、cap-drop、只读 rootfs 与资源上限；不在宿主执行不可信项目。
package verification

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"teda/internal/patchtext"
	"teda/internal/runmodel"
)

var (
	ErrInvalid       = errors.New("verification: invalid argument")
	ErrSourceChanged = errors.New("verification: source changed during copy")
	ErrTampered      = errors.New("verification: candidate or harness digest mismatch")
	ErrUnsupported   = errors.New("verification: binary content has no text patch")
)

// Config 构造 Store。
type Config struct {
	Root          string        // 私有根目录，0700
	MaxFiles      int           // 单棵树文件数上限，默认 2000
	MaxFileBytes  int64         // 单文件上限，默认 4 MiB
	MaxTotalBytes int64         // 单棵树总量上限，默认 64 MiB
	MaxOutput     int           // 容器 stdout/stderr 上限，默认 64 KiB
	Docker        string        // docker 可执行文件，默认 "docker"
	Timeout       time.Duration // 单项检查上限，默认 5m
	Redact        []string      // 需要在输出中遮蔽的宿主值（如凭据），由调用方读取后传入
}

const (
	ArtifactPageSize = 64 << 10
	verifyLabel      = "teda.verify"
	verifyCheckLabel = "teda.verify.check"
	verifyNamePrefix = "teda-verify-"
	ckptMetaName     = "checkpoint.json"
)

// containerUser 是验收容器使用的宿主 uid:gid。候选保留真实 mode（如 0600），容器以属主身份只读挂载读取，
// 不靠把文件改成全局可读来伪装不可变。没有 uid 概念的平台（Windows）回退 1000，其 ACL 行为未实测。
func containerUser() string {
	uid, gid := os.Getuid(), os.Getgid()
	if uid < 0 || gid < 0 {
		uid, gid = 1000, 1000
	}
	return fmt.Sprintf("%d:%d", uid, gid)
}

// TreeBudget 返回本 Store 的有效单棵树预算（扫描、复制与冻结共用）。
func (c Config) TreeBudget() runmodel.TreeBudget {
	return runmodel.TreeBudget{MaxFiles: c.MaxFiles, MaxFileBytes: c.MaxFileBytes, MaxTotalBytes: c.MaxTotalBytes}
}

// dirPermPrivate 报告目录权限是否只对属主开放。Windows 的 mode 位不代表 ACL（目录恒为 0777），
// 按位判断会让该平台永远 ErrInvalid，因此 Windows 只校验真实目录与符号链接；ACL 校验尚未实现也未实测。
func dirPermPrivate(fi os.FileInfo) bool {
	if runtime.GOOS == "windows" {
		return true
	}
	return fi.Mode().Perm()&0o077 == 0
}

// Store 实现准备、冻结、验收与产物读取。
type Store struct {
	cfg Config
}

// TreeBudget 返回 Store 构造时已补齐默认值的有效预算，供交付复测等只读扫描共用。
func (s *Store) TreeBudget() runmodel.TreeBudget {
	if s == nil {
		return runmodel.TreeBudget{}.WithDefaults()
	}
	return s.cfg.TreeBudget().WithDefaults()
}

// ArtifactPage 是一页最多 64KiB 的产物内容。
type ArtifactPage struct {
	Data []byte `json:"data"`
	Next uint64 `json:"next"`
	EOF  bool   `json:"eof"`
}

// ArtifactReader 按 artifact ref 有界读取报告或补丁，不提供任意路径读取。
type ArtifactReader interface {
	ReadArtifact(ctx context.Context, taskID, ref string, offset uint64) (ArtifactPage, error)
}

var (
	taskIDPattern = regexp.MustCompile(`^t-[0-9a-f]{16}$`)
	runIDPattern  = regexp.MustCompile(`^r-[0-9a-f]{16}$`)
	candPattern   = regexp.MustCompile(`^cand-[0-9a-f]{32}$`)
	refPattern    = regexp.MustCompile(`^(patch|report)/(cand-[0-9a-f]{32})$`)
	ckptPattern   = regexp.MustCompile(`^ckpt-[0-9a-f]{32}$`)
)

// New 创建私有根目录并校验权限。
func New(cfg Config) (*Store, error) {
	if cfg.Root == "" {
		return nil, fmt.Errorf("%w: Root is required", ErrInvalid)
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("verification: create root: %w", err)
	}
	fi, err := os.Lstat(root)
	if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 || !dirPermPrivate(fi) {
		return nil, fmt.Errorf("%w: root must be a real private (0700) directory", ErrInvalid)
	}
	if err := os.MkdirAll(filepath.Join(root, "tasks"), 0o700); err != nil {
		return nil, err
	}
	if cfg.MaxFiles <= 0 {
		cfg.MaxFiles = 2000
	}
	if cfg.MaxFileBytes <= 0 {
		cfg.MaxFileBytes = 4 << 20
	}
	if cfg.MaxTotalBytes <= 0 {
		cfg.MaxTotalBytes = 64 << 20
	}
	if cfg.MaxOutput <= 0 {
		cfg.MaxOutput = 64 << 10
	}
	if cfg.Docker == "" {
		cfg.Docker = "docker"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Minute
	}
	cfg.Root = root
	return &Store{cfg: cfg}, nil
}

// FileEntry 是基线清单中的一个普通文件。Mode 只保留权限位。
type FileEntry struct {
	Path   string `json:"path"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest 是按相对路径排序的固定清单，覆盖路径、mode 与内容摘要。
type Manifest struct {
	Files []FileEntry `json:"files"`
}

// ContentDigest 覆盖路径、mode、大小与内容摘要，用于复制前后与冻结前后的稳定性比较；
// mode 变化（如只 chmod 不改内容）同样算改动。
func (m Manifest) ContentDigest() string {
	h := sha256.New()
	for _, f := range m.Files {
		fmt.Fprintf(h, "%s|%o|%d|%s\n", f.Path, f.Mode, f.Size, f.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Digest 返回清单的规范摘要。
func (m Manifest) Digest() string {
	b, _ := json.Marshal(m)
	return hex.EncodeToString(sha256Sum(b))
}

func sha256Sum(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

func hashFile(p string, max int64) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, max+1))
	if err != nil {
		return "", 0, err
	}
	if n > max {
		return "", 0, fmt.Errorf("%w: file %s grew past %d bytes while hashing", ErrUnsupported, p, max)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// buildManifest 遍历目录树，拒绝符号链接与非普通节点，并套用数量与大小上限。
func (s *Store) buildManifest(root string) (Manifest, error) {
	return s.buildManifestFiltered(root, cloneFilter{})
}

func (s *Store) buildManifestFiltered(root string, filter cloneFilter) (Manifest, error) {
	var m Manifest
	var total int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			if !d.IsDir() {
				return fmt.Errorf("%w: root is not a directory", ErrInvalid)
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %s not allowed", ErrInvalid, p)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: path escape %s", ErrInvalid, p)
		}
		skip, info, err := filter.skip(p, d, filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		if skip {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%w: non-regular file %s", ErrInvalid, p)
		}
		if len(m.Files) >= s.cfg.MaxFiles {
			return fmt.Errorf("%w: %w", ErrUnsupported,
				s.cfg.TreeBudget().Exceeded(runmodel.CopyMaxFilesKey, "more than %d files", s.cfg.MaxFiles))
		}
		if info == nil {
			info, err = d.Info()
			if err != nil {
				return err
			}
		}
		if info.Size() > s.cfg.MaxFileBytes {
			return fmt.Errorf("%w: %w", ErrUnsupported,
				s.cfg.TreeBudget().Exceeded(runmodel.CopyMaxFileBytesKey, "file %s exceeds %d bytes", filepath.ToSlash(rel), s.cfg.MaxFileBytes))
		}
		sum, n, err := hashFile(p, s.cfg.MaxFileBytes)
		if err != nil {
			return err
		}
		total += n
		if total > s.cfg.MaxTotalBytes {
			return fmt.Errorf("%w: %w", ErrUnsupported,
				s.cfg.TreeBudget().Exceeded(runmodel.CopyMaxTotalBytesKey, "tree exceeds %d bytes", s.cfg.MaxTotalBytes))
		}
		m.Files = append(m.Files, FileEntry{Path: filepath.ToSlash(rel), Mode: uint32(info.Mode().Perm()), Size: n, SHA256: sum})
		return nil
	})
	if err != nil {
		return Manifest{}, err
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	return m, nil
}

// copyTree 复制普通文件（不使用硬链接），目标目录 0700、文件 0600。
// copyTree 以硬上限复制普通文件（不用硬链接）：文件数、单文件与总量都在复制过程中限制，
// 文件在复制中增长会立即中断，不会先把磁盘写满再由事后摘要拒绝；每个文件前检查 ctx。
// 目标保留源的权限位（含可执行位），显式 chmod 抵消 umask。任何失败都返回错误，由调用方删除副本。
func copyTree(ctx context.Context, src, dst string, maxFiles int, maxFileBytes, maxTotalBytes int64) error {
	return copyTreeFiltered(ctx, src, dst, maxFiles, maxFileBytes, maxTotalBytes, cloneFilter{})
}

func copyTreeFiltered(ctx context.Context, src, dst string, maxFiles int, maxFileBytes, maxTotalBytes int64, filter cloneFilter) error {
	var total int64
	count := 0
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: path escape %s", ErrInvalid, p)
		}
		target := filepath.Join(dst, rel)
		if p == src {
			return os.MkdirAll(target, 0o700)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %s not allowed", ErrInvalid, p)
		}
		skip, info, err := filter.skip(p, d, filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		if skip {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o700)
		case !d.Type().IsRegular():
			return fmt.Errorf("%w: non-regular file %s", ErrInvalid, p)
		}
		count++
		if count > maxFiles {
			return fmt.Errorf("%w: %w", ErrUnsupported,
				runmodel.TreeBudget{MaxFiles: maxFiles}.Exceeded(runmodel.CopyMaxFilesKey, "more than %d files during copy", maxFiles))
		}
		if info == nil {
			info, err = d.Info()
			if err != nil {
				return err
			}
		}
		if info.Size() > maxFileBytes {
			return fmt.Errorf("%w: %w", ErrUnsupported,
				runmodel.TreeBudget{MaxFileBytes: maxFileBytes}.Exceeded(runmodel.CopyMaxFileBytesKey, "file %s exceeds %d bytes during copy", filepath.ToSlash(rel), maxFileBytes))
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(in, maxFileBytes+1))
		if closeErr := out.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			return copyErr
		}
		if n > maxFileBytes {
			return fmt.Errorf("%w: %w", ErrUnsupported,
				runmodel.TreeBudget{MaxFileBytes: maxFileBytes}.Exceeded(runmodel.CopyMaxFileBytesKey, "file %s grew past %d bytes during copy", filepath.ToSlash(rel), maxFileBytes))
		}
		total += n
		if total > maxTotalBytes {
			return fmt.Errorf("%w: %w", ErrUnsupported,
				runmodel.TreeBudget{MaxTotalBytes: maxTotalBytes}.Exceeded(runmodel.CopyMaxTotalBytesKey, "tree exceeds %d bytes during copy", maxTotalBytes))
		}
		return os.Chmod(target, info.Mode().Perm())
	})
}

// cloneTree 把 src 复制为私有副本：复制前清单、有界复制、副本清单、源事后清单必须内容一致，
// 否则删除副本并返回错误，不留下可被执行或验收的半成品。
// allowInside 为 true 表示 src 是本 Store 自己的私有副本（基线、检查点包），允许位于 Root 内；
// 用户授权的 source/read/test 树必须位于 Root 之外。
func (s *Store) cloneTree(ctx context.Context, src, dst string, allowInside bool) (Manifest, error) {
	return s.cloneTreeWithPolicy(ctx, src, dst, allowInside, SourceClonePolicy{})
}

func (s *Store) cloneTreeWithPolicy(ctx context.Context, src, dst string, allowInside bool, policy SourceClonePolicy) (Manifest, error) {
	filter, err := compileCloneFilter(policy)
	if err != nil {
		return Manifest{}, err
	}
	if !allowInside && within(s.cfg.Root, src) {
		return Manifest{}, fmt.Errorf("%w: source %s is inside verification root", ErrInvalid, src)
	}
	if filter.active() {
		canonical, err := validateProtectedSourceRoot(src)
		if err != nil {
			return Manifest{}, err
		}
		if !allowInside && within(s.cfg.Root, canonical) {
			return Manifest{}, fmt.Errorf("%w: source %s is inside verification root", ErrInvalid, src)
		}
		src = canonical
	}
	before, err := s.buildManifestFiltered(src, filter)
	if err != nil {
		return Manifest{}, err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return Manifest{}, err
	}
	if fi, err := os.Lstat(dst); err != nil || fi.Mode()&fs.ModeSymlink != 0 {
		return Manifest{}, fmt.Errorf("%w: destination is a symlink", ErrInvalid)
	}
	fail := func(err error) (Manifest, error) {
		_ = os.RemoveAll(dst)
		return Manifest{}, err
	}
	if err := copyTreeFiltered(ctx, src, dst, s.cfg.MaxFiles, s.cfg.MaxFileBytes, s.cfg.MaxTotalBytes, filter); err != nil {
		return fail(err)
	}
	copied, err := s.buildManifest(dst)
	if err != nil {
		return fail(err)
	}
	after, err := s.buildManifestFiltered(src, filter)
	if err != nil {
		return fail(err)
	}
	if before.ContentDigest() != copied.ContentDigest() || before.ContentDigest() != after.ContentDigest() {
		return fail(fmt.Errorf("%w: manifest differs before/copy/after for %s", ErrSourceChanged, src))
	}
	return before, nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeReadOnly(path, b)
}

func writeReadOnly(path string, content []byte) error {
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o400)
}

func (s *Store) taskDir(taskID string) (string, error) {
	if !taskIDPattern.MatchString(taskID) {
		return "", fmt.Errorf("%w: task id %q", ErrInvalid, taskID)
	}
	return filepath.Join(s.cfg.Root, "tasks", taskID), nil
}

func (s *Store) runDir(task runmodel.TaskID, id runmodel.RunID) (string, error) {
	td, err := s.taskDir(string(task))
	if err != nil {
		return "", err
	}
	if !runIDPattern.MatchString(string(id)) {
		return "", fmt.Errorf("%w: run id %q", ErrInvalid, id)
	}
	return filepath.Join(td, string(id)), nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Prepare 把 source root 与只读参考复制到任务私有目录，固定基线；复制前后源摘要不一致则拒绝。
// Prepare 把 source root 与只读参考复制到任务私有目录并固定基线；每棵树都经同一套上限与
// 复制前/副本/复制后摘要核对。RunSpec.Checkpoint 非空时不读原工程，而是按本 Store 登记的
// 检查点产物元数据恢复原基线与检查点工作副本，Baseline 保持原基线 ID。
func (s *Store) Prepare(ctx context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	runDir, err := s.runDir(spec.Task, spec.Run)
	if err != nil {
		return runmodel.Preparation{}, err
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return runmodel.Preparation{}, err
	}
	if fi, err := os.Lstat(runDir); err != nil || fi.Mode()&fs.ModeSymlink != 0 {
		return runmodel.Preparation{}, fmt.Errorf("%w: run dir is a symlink", ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return runmodel.Preparation{}, err
	}
	if _, err := os.Lstat(filepath.Join(runDir, "candidate")); !errors.Is(err, fs.ErrNotExist) {
		return runmodel.Preparation{}, fmt.Errorf("%w: run %s already has a frozen candidate", ErrInvalid, spec.Run)
	}
	// 已完成准备的 run 不得再 Prepare（避免删掉执行器正在用的副本）；上次失败留下的半成品则先清掉再重试。
	if _, err := os.Lstat(filepath.Join(runDir, "baseline.manifest.json")); err == nil {
		return runmodel.Preparation{}, fmt.Errorf("%w: run %s is already prepared", ErrInvalid, spec.Run)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return runmodel.Preparation{}, err
	}
	for _, d := range []string{"workspace", "source", "ro", "checks"} {
		if err := os.RemoveAll(filepath.Join(runDir, d)); err != nil {
			return runmodel.Preparation{}, err
		}
	}
	if spec.Checkpoint.ID != "" {
		return s.prepareFromCheckpoint(ctx, spec, runDir)
	}
	before, err := s.cloneTree(ctx, spec.Spec.Workspace.Root, filepath.Join(runDir, "workspace"), false)
	if err != nil {
		return runmodel.Preparation{}, err
	}
	ws := filepath.Join(runDir, "workspace")
	base, err := s.cloneTree(ctx, ws, filepath.Join(runDir, "source"), true)
	if err != nil {
		return runmodel.Preparation{}, err
	}
	if base.Digest() != before.Digest() {
		return runmodel.Preparation{}, fmt.Errorf("%w: baseline copy differs", ErrSourceChanged)
	}
	if err := writeJSON(filepath.Join(runDir, "baseline.manifest.json"), base); err != nil {
		return runmodel.Preparation{}, err
	}
	var ro []string
	for i, r := range spec.Spec.Workspace.ReadOnly {
		dst := filepath.Join(runDir, "ro", fmt.Sprintf("%d", i))
		if _, err := s.cloneTree(ctx, r, dst, false); err != nil {
			return runmodel.Preparation{}, fmt.Errorf("read_only[%d]: %w", i, err)
		}
		ro = append(ro, dst)
	}
	baseline := runmodel.ArtifactID("base-" + base.Digest()[:32])
	return runmodel.Preparation{TaskDir: runDir, Workspace: ws, ReadOnly: ro, Baseline: baseline}, nil
}

// checkpointMeta 是 Store 自己登记的检查点元数据；内核只持有其中的 ID、Task、Run、Baseline 与 TreeDigest。
type checkpointMeta struct {
	ID             string              `json:"id"`
	Task           runmodel.TaskID     `json:"task"`
	Run            runmodel.RunID      `json:"run"`
	Baseline       runmodel.ArtifactID `json:"baseline"`
	BaselineDigest string              `json:"baseline_digest"`
	TreeDigest     string              `json:"tree_digest"`
	ReadOnly       int                 `json:"read_only"`
	CreatedAt      time.Time           `json:"created_at"`
}

func (s *Store) checkpointBundle(task runmodel.TaskID, id runmodel.ArtifactID) (string, error) {
	td, err := s.taskDir(string(task))
	if err != nil {
		return "", err
	}
	if !ckptPattern.MatchString(string(id)) {
		return "", fmt.Errorf("%w: checkpoint id %q", ErrInvalid, id)
	}
	return filepath.Join(td, "checkpoints", string(id)), nil
}

// Checkpoint 实现 runmodel.Checkpointer：只在写入者停止并确认后调用。把工作副本与原基线各自复制进
// 内容寻址的自包含检查点包，摘要不一致即失败；ID 由 task|run|baseline|tree 摘要生成，HTTP 不能提供路径。
func (s *Store) Checkpoint(ctx context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	runDir, err := s.runDir(spec.Task, spec.Run)
	if err != nil {
		return runmodel.Checkpoint{}, err
	}
	ws := spec.Spec.Workspace.Root
	if !within(runDir, ws) {
		return runmodel.Checkpoint{}, fmt.Errorf("%w: workspace root is not the private copy", ErrInvalid)
	}
	base, err := readManifest(filepath.Join(runDir, "baseline.manifest.json"))
	if err != nil {
		return runmodel.Checkpoint{}, err
	}
	if spec.Baseline == "" || "base-"+base.Digest()[:32] != string(spec.Baseline) {
		return runmodel.Checkpoint{}, fmt.Errorf("%w: baseline id %s does not match manifest", ErrTampered, spec.Baseline)
	}
	tree, err := s.buildManifest(ws)
	if err != nil {
		return runmodel.Checkpoint{}, err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s", spec.Task, spec.Run, spec.Baseline, tree.Digest())
	id := runmodel.ArtifactID("ckpt-" + hex.EncodeToString(h.Sum(nil))[:32])
	bundle, err := s.checkpointBundle(spec.Task, id)
	if err != nil {
		return runmodel.Checkpoint{}, err
	}
	if _, err := os.Lstat(bundle); !errors.Is(err, fs.ErrNotExist) {
		return runmodel.Checkpoint{}, fmt.Errorf("%w: checkpoint %s already exists", ErrInvalid, id)
	}
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		return runmodel.Checkpoint{}, err
	}
	fail := func(err error) (runmodel.Checkpoint, error) {
		_ = os.RemoveAll(bundle)
		return runmodel.Checkpoint{}, err
	}
	frozen, err := s.cloneTree(ctx, ws, filepath.Join(bundle, "workspace"), true)
	if err != nil {
		return fail(err)
	}
	if frozen.Digest() != tree.Digest() {
		return fail(fmt.Errorf("%w: workspace changed while checkpointing", ErrSourceChanged))
	}
	meta := checkpointMeta{ID: string(id), Task: spec.Task, Run: spec.Run, Baseline: spec.Baseline, BaselineDigest: base.Digest(), TreeDigest: frozen.Digest(), CreatedAt: time.Now().UTC()}
	for i := range spec.Spec.Workspace.ReadOnly {
		if _, err := s.cloneTree(ctx, filepath.Join(runDir, "ro", fmt.Sprintf("%d", i)), filepath.Join(bundle, "ro", fmt.Sprintf("%d", i)), true); err != nil {
			return fail(err)
		}
		meta.ReadOnly = i + 1
	}
	if _, err := s.cloneTree(ctx, filepath.Join(runDir, "source"), filepath.Join(bundle, "source"), true); err != nil {
		return fail(err)
	}
	if err := writeJSON(filepath.Join(bundle, ckptMetaName), meta); err != nil {
		return fail(err)
	}
	return runmodel.Checkpoint{ID: id, Task: spec.Task, Run: spec.Run, Baseline: spec.Baseline, TreeDigest: frozen.Digest()}, nil
}

// prepareFromCheckpoint 按 Store 自己登记的元数据恢复：内核持有的检查点值必须与包内记录逐项一致，
// 基线包与工作副本的摘要必须与记录一致，否则拒绝；原工程不参与、不被读取或修改。
func (s *Store) prepareFromCheckpoint(ctx context.Context, spec runmodel.RunSpec, runDir string) (runmodel.Preparation, error) {
	ck := spec.Checkpoint
	if ck.Task != spec.Task || ck.ID == "" || ck.TreeDigest == "" {
		return runmodel.Preparation{}, fmt.Errorf("%w: checkpoint %+v not bound to task %s", ErrInvalid, ck, spec.Task)
	}
	bundle, err := s.checkpointBundle(spec.Task, ck.ID)
	if err != nil {
		return runmodel.Preparation{}, err
	}
	meta, err := readCheckpointMeta(filepath.Join(bundle, ckptMetaName))
	if err != nil {
		return runmodel.Preparation{}, err
	}
	if meta.ID != string(ck.ID) || meta.Task != ck.Task || meta.Run != ck.Run || meta.Baseline != ck.Baseline || meta.TreeDigest != ck.TreeDigest || meta.Task != spec.Task {
		return runmodel.Preparation{}, fmt.Errorf("%w: stored checkpoint metadata differs from kernel record", ErrTampered)
	}
	base, err := s.cloneTree(ctx, filepath.Join(bundle, "source"), filepath.Join(runDir, "source"), true)
	if err != nil {
		return runmodel.Preparation{}, err
	}
	if base.Digest() != meta.BaselineDigest {
		return runmodel.Preparation{}, fmt.Errorf("%w: checkpoint baseline digest changed", ErrTampered)
	}
	ws := filepath.Join(runDir, "workspace")
	tree, err := s.cloneTree(ctx, filepath.Join(bundle, "workspace"), ws, true)
	if err != nil {
		return runmodel.Preparation{}, err
	}
	if tree.Digest() != meta.TreeDigest {
		return runmodel.Preparation{}, fmt.Errorf("%w: checkpoint work tree digest changed", ErrTampered)
	}
	if err := writeJSON(filepath.Join(runDir, "baseline.manifest.json"), base); err != nil {
		return runmodel.Preparation{}, err
	}
	var ro []string
	codingRecovery := spec.Spec.CodingSOP != nil && spec.Spec.CodingSOP.Enabled && spec.Spec.CodingSOP.GoalID != ""
	if codingRecovery && len(spec.Spec.Workspace.ReadOnly) != meta.ReadOnly {
		return runmodel.Preparation{}, fmt.Errorf("%w: 检查点的只读参考范围已变更，请重新规划", ErrSourceChanged)
	}
	for i := 0; i < meta.ReadOnly; i++ {
		dst := filepath.Join(runDir, "ro", fmt.Sprintf("%d", i))
		source := filepath.Join(bundle, "ro", fmt.Sprintf("%d", i))
		if codingRecovery {
			previous, err := s.buildManifest(source)
			if err != nil {
				return runmodel.Preparation{}, err
			}
			current, err := s.cloneTree(ctx, spec.Spec.Workspace.ReadOnly[i], dst, false)
			if err != nil || current.Digest() != previous.Digest() {
				return runmodel.Preparation{}, fmt.Errorf("%w: 检查点的只读参考内容已变更，请重新规划", ErrSourceChanged)
			}
		} else if _, err := s.cloneTree(ctx, source, dst, true); err != nil {
			return runmodel.Preparation{}, fmt.Errorf("read_only[%d]: %w", i, err)
		}
		ro = append(ro, dst)
	}
	return runmodel.Preparation{TaskDir: runDir, Workspace: ws, ReadOnly: ro, Baseline: ck.Baseline}, nil
}

func readCheckpointMeta(p string) (checkpointMeta, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return checkpointMeta{}, err
	}
	var m checkpointMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return checkpointMeta{}, fmt.Errorf("%w: checkpoint metadata: %v", ErrTampered, err)
	}
	return m, nil
}

func readManifest(p string) (Manifest, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return Manifest{}, fmt.Errorf("%w: %v", ErrTampered, err)
	}
	return m, nil
}

// Freeze 只对写入者已停止的 RunSpec 调用：复制候选树、设为只读、重算摘要并生成相对基线的文本补丁。
// 二进制差异只在清单中标注，不伪造 diff。
func (s *Store) Freeze(ctx context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	runDir, err := s.runDir(spec.Task, spec.Run)
	if err != nil {
		return runmodel.Candidate{}, err
	}
	ws := spec.Spec.Workspace.Root
	if !within(runDir, ws) {
		return runmodel.Candidate{}, fmt.Errorf("%w: workspace root is not the private copy", ErrInvalid)
	}
	base, err := readManifest(filepath.Join(runDir, "baseline.manifest.json"))
	if err != nil {
		return runmodel.Candidate{}, err
	}
	if spec.Baseline == "" || "base-"+base.Digest()[:32] != string(spec.Baseline) {
		return runmodel.Candidate{}, fmt.Errorf("%w: baseline id %s does not match manifest", ErrTampered, spec.Baseline)
	}
	tree, err := s.buildManifest(ws)
	if err != nil {
		return runmodel.Candidate{}, err
	}
	candDir := filepath.Join(runDir, "candidate")
	if _, err := os.Lstat(candDir); !errors.Is(err, fs.ErrNotExist) {
		return runmodel.Candidate{}, fmt.Errorf("%w: candidate already frozen for run %s", ErrInvalid, spec.Run)
	}
	if err := copyTree(ctx, ws, candDir, s.cfg.MaxFiles, s.cfg.MaxFileBytes, s.cfg.MaxTotalBytes); err != nil {
		_ = os.RemoveAll(candDir)
		return runmodel.Candidate{}, err
	}
	// 候选保留真实 mode（含可执行位）；不可变性由验收容器只读挂载保证，不靠宿主 chmod 伪装。
	frozen, err := s.buildManifest(candDir)
	if err != nil {
		_ = os.RemoveAll(candDir)
		return runmodel.Candidate{}, err
	}
	if frozen.ContentDigest() != tree.ContentDigest() {
		_ = os.RemoveAll(candDir)
		return runmodel.Candidate{}, fmt.Errorf("%w: candidate changed during freeze", ErrSourceChanged)
	}
	tree = frozen
	patch, binary, err := s.buildPatch(runDir, base, frozen)
	if err != nil {
		return runmodel.Candidate{}, err
	}
	patchDigest := hex.EncodeToString(sha256Sum(patch))
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s", spec.Task, spec.Run, spec.Baseline, tree.Digest(), patchDigest)
	id := runmodel.ArtifactID("cand-" + hex.EncodeToString(h.Sum(nil))[:32])
	artDir := filepath.Join(filepath.Dir(runDir), "artifacts")
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		return runmodel.Candidate{}, err
	}
	if err := os.WriteFile(filepath.Join(artDir, "patch-"+string(id)+".txt"), patch, 0o600); err != nil {
		return runmodel.Candidate{}, err
	}
	if err := writeJSON(filepath.Join(artDir, "candidate-"+string(id)+".manifest.json"), frozen); err != nil {
		return runmodel.Candidate{}, err
	}
	_ = binary
	return runmodel.Candidate{ID: id, Task: spec.Task, Run: spec.Run, Baseline: spec.Baseline,
		BaselineDigest: base.Digest(), TreeDigest: tree.Digest(), PatchDigest: patchDigest}, nil
}

func isBinary(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return true
	}
	defer f.Close()
	buf := make([]byte, patchtext.BinaryProbeSize)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return patchtext.IsBinaryBytes(buf[:n])
}

// buildPatch 从真实基线与候选目录树重算 unified diff 文本补丁；二进制差异以 "Binary files" 行加清单标注。
func (s *Store) buildPatch(runDir string, base, cand Manifest) ([]byte, []string, error) {
	baseIdx := map[string]FileEntry{}
	for _, f := range base.Files {
		baseIdx[f.Path] = f
	}
	candIdx := map[string]FileEntry{}
	changed := map[string]bool{}
	for _, f := range cand.Files {
		candIdx[f.Path] = f
		if b, ok := baseIdx[f.Path]; !ok || b.SHA256 != f.SHA256 || b.Mode != f.Mode || b.Size != f.Size {
			changed[f.Path] = true
		}
	}
	for p := range baseIdx {
		if _, ok := candIdx[p]; !ok {
			changed[p] = true
		}
	}
	paths := make([]string, 0, len(changed))
	for p := range changed {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var out bytes.Buffer
	var binary []string
	for _, p := range paths {
		bp, cp := filepath.Join(runDir, "source", filepath.FromSlash(p)), filepath.Join(runDir, "candidate", filepath.FromSlash(p))
		bEntry, bOK := baseIdx[p]
		cEntry, cOK := candIdx[p]
		entry := patchtext.Entry{
			Path:        p,
			HasOld:      bOK,
			HasNew:      cOK,
			CheckMode:   true,
			ContentSame: bOK && cOK && bEntry.SHA256 == cEntry.SHA256 && bEntry.Size == cEntry.Size,
		}
		if bOK {
			entry.Old.Mode = bEntry.Mode
		}
		if cOK {
			entry.New.Mode = cEntry.Mode
		}
		if !entry.ContentSame {
			if bOK {
				entry.Old.Binary = isBinary(bp)
			}
			if cOK {
				entry.New.Binary = isBinary(cp)
			}
			if !entry.Old.Binary && !entry.New.Binary {
				if bOK {
					data, err := os.ReadFile(bp)
					if err != nil {
						return nil, nil, err
					}
					entry.Old.Data = data
				}
				if cOK {
					data, err := os.ReadFile(cp)
					if err != nil {
						return nil, nil, err
					}
					entry.New.Data = data
				}
			}
		}
		if patchtext.WriteEntry(&out, entry) {
			binary = append(binary, p)
		}
	}
	return out.Bytes(), binary, nil
}

// ProfileDigest 计算验收档位摘要：镜像、Argv、检查项、允许路径与受信测试树清单。后端登记档位时填写。
func ProfileDigest(p runmodel.VerifierProfile, image string) (string, error) {
	return ProfileDigestWithBudget(p, image, runmodel.TreeBudget{})
}

// ProfileDigestWithBudget 按给定有效单棵树预算计算验收档位摘要；零值预算取既有默认值。
// 测试树超出预算时返回 runmodel.ErrTreeBudgetExceeded，调用方不得把它当作登记摘要不符。
func ProfileDigestWithBudget(p runmodel.VerifierProfile, image string, budget runmodel.TreeBudget) (string, error) {
	budget = budget.WithDefaults()
	h := sha256.New()
	fmt.Fprintf(h, "image=%s\n", image)
	for _, a := range p.Argv {
		fmt.Fprintf(h, "argv=%s\n", a)
	}
	for _, c := range p.Checks {
		fmt.Fprintf(h, "check=%s", c.Name)
		for _, a := range c.Args {
			fmt.Fprintf(h, " %s", a)
		}
		h.Write([]byte("\n"))
	}
	for _, a := range p.AllowedPaths {
		fmt.Fprintf(h, "allow=%s\n", a)
	}
	if p.ExitOnly {
		rel, err := exitOnlyEntry(p.Argv)
		if err != nil {
			return "", err
		}
		if err := exitOnlyEntryFile(p.ReadRoot, rel); err != nil {
			return "", err
		}
	}
	fmt.Fprintf(h, "exit_only=%v\n", p.ExitOnly)
	if p.ReadRoot != "" {
		// 摘要按测试内容（相对路径清单）、固定 image 与 argv 合同计算，不含宿主或私有副本的物理路径。
		s := &Store{cfg: Config{MaxFiles: budget.MaxFiles, MaxFileBytes: budget.MaxFileBytes, MaxTotalBytes: budget.MaxTotalBytes}}
		m, err := s.buildManifest(p.ReadRoot)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "read_root=%s\n", m.Digest())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type checkResult struct {
	Name     string   `json:"name"`
	Argv     []string `json:"argv"`
	ExitCode int      `json:"exit_code"`
	OK       bool     `json:"ok"`
	Stdout   string   `json:"stdout"`
	Stderr   string   `json:"stderr"`
	Reason   string   `json:"reason,omitempty"`
	// Truncated 为 true 表示输出被 MaxOutput 截断，exit 0 的结果因此不可判定。
	Truncated bool   `json:"truncated,omitempty"`
	Skipped   string `json:"skipped,omitempty"`
}

type report struct {
	Candidate             runmodel.ArtifactID `json:"candidate"`
	Run                   runmodel.RunID      `json:"run"`
	Baseline              runmodel.ArtifactID `json:"baseline"`
	TreeDigest            string              `json:"tree_digest"`
	PatchDigest           string              `json:"patch_digest"`
	VerifierDigest        string              `json:"verifier_digest"`
	Image                 string              `json:"image"`
	ChangedPaths          []string            `json:"changed_paths"`
	ChecksDigest          string              `json:"checks_digest"` // 本次实际执行的冻结测试树摘要
	ScopeOK               bool                `json:"scope_ok"`
	SteerAcceptanceStatus string              `json:"steer_acceptance_status,omitempty"`
	SteerAssertionDigest  string              `json:"steer_assertion_digest,omitempty"`
	Checks                []checkResult       `json:"checks"`
	Verdict               runmodel.Verdict    `json:"verdict"`
	Reason                string              `json:"reason"`
	At                    time.Time           `json:"at"`
}

// Check 重算候选与测试档位摘要、做范围检查，并在独立容器中运行固定测试。
// verifyCandidate 重算候选树、相对基线的补丁与候选 ID，并核对基线清单；任何一项不符即 ErrTampered。
// Check 在容器运行前与全部测试退出后各调用一次，期间候选、补丁或基线被改都不能通过。
func (s *Store) verifyCandidate(spec runmodel.RunSpec, cand runmodel.Candidate, runDir, candDir string) (Manifest, Manifest, string, error) {
	tree, err := s.buildManifest(candDir)
	if err != nil {
		return Manifest{}, Manifest{}, "", fmt.Errorf("%w: %v", ErrTampered, err)
	}
	if tree.Digest() != cand.TreeDigest {
		return Manifest{}, Manifest{}, "", fmt.Errorf("%w: candidate tree digest changed after freeze", ErrTampered)
	}
	base, err := readManifest(filepath.Join(runDir, "baseline.manifest.json"))
	if err != nil {
		return Manifest{}, Manifest{}, "", err
	}
	patch, _, err := s.buildPatch(runDir, base, tree)
	if err != nil {
		return Manifest{}, Manifest{}, "", err
	}
	patchDigest := hex.EncodeToString(sha256Sum(patch))
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s", spec.Task, spec.Run, spec.Baseline, tree.Digest(), patchDigest)
	if hex.EncodeToString(h.Sum(nil))[:32] != string(cand.ID)[5:] || patchDigest != cand.PatchDigest || base.Digest() != cand.BaselineDigest {
		return Manifest{}, Manifest{}, "", fmt.Errorf("%w: candidate tree/patch/baseline digest changed after freeze", ErrTampered)
	}
	return base, tree, patchDigest, nil
}

// snapshotChecks 在任何验收容器启动前，把 ReadRoot 快照到任务私有的验收副本（<run>/checks，
// 从不挂载给 L2），复制前/副本/复制后摘要一致才算冻结；返回副本路径与其内容摘要。
func (s *Store) snapshotChecks(ctx context.Context, runDir, readRoot string) (string, string, error) {
	if readRoot == "" {
		return "", "", nil
	}
	dst := filepath.Join(runDir, "checks")
	if err := os.RemoveAll(dst); err != nil {
		return "", "", err
	}
	m, err := s.cloneTree(ctx, readRoot, dst, false)
	if err != nil {
		return "", "", err
	}
	return dst, m.Digest(), nil
}

// Check 先复核候选并冻结测试树，档位摘要按冻结副本计算并对照已登记摘要，再在独立容器中运行冻结的测试，最后在全部测试退出后再次复核候选、补丁、
// 基线与冻结测试内容；期间被改只能得到 inconclusive，不会 Verified。
func (s *Store) Check(ctx context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	if !cand.BelongsTo(spec) || !candPattern.MatchString(string(cand.ID)) {
		return runmodel.VerificationResult{}, fmt.Errorf("%w: candidate %s does not belong to run %s", ErrTampered, cand.ID, spec.Run)
	}
	runDir, err := s.runDir(spec.Task, spec.Run)
	if err != nil {
		return runmodel.VerificationResult{}, err
	}
	candDir := filepath.Join(runDir, "candidate")
	base, tree, patchDigest, err := s.verifyCandidate(spec, cand, runDir, candDir)
	if err != nil {
		return runmodel.VerificationResult{}, err
	}
	profile := spec.Spec.Verification
	image := profile.Image
	if image == "" {
		image = spec.Spec.Runtime.Image
	}
	// 摘要未知（冻结或摘要计算失败）时不能把登记摘要冒充成已执行内容，只能返回 error，由调用方按验收失败处理。
	inconclusive := func(digest, reason string) (runmodel.VerificationResult, error) {
		return runmodel.VerificationResult{Candidate: cand.ID, Run: spec.Run, VerifierDigest: digest, Verdict: runmodel.VerdictInconclusive, Reason: reason}, nil
	}
	checksDir, checksDigest, err := s.snapshotChecks(ctx, runDir, profile.ReadRoot)
	if err != nil {
		return runmodel.VerificationResult{}, fmt.Errorf("freeze test tree: %w", err)
	}
	// 档位摘要从冻结副本计算：VerifierDigest 内嵌的 read_root 摘要、报告的 ChecksDigest 与实际执行的测试树是同一份内容。
	// 活的 ReadRoot 在登记之后、冻结之前被改，这里得到的摘要就不再等于已登记的 profile.Digest。
	frozenProfile := profile
	frozenProfile.ReadRoot = checksDir
	// 目标断言绑定档位的 Digest 是绑定摘要：先按冻结副本重算原登记摘要，再把它与断言、允许路径、
	// 实际固定脚本内容和模式一起重算绑定摘要；任一不符都只能 inconclusive，不能把登记摘要冒充已执行内容。
	registeredProfile, err := registeredVerifierProfile(frozenProfile)
	if err != nil {
		return runmodel.VerificationResult{}, fmt.Errorf("verifier profile registration: %w", err)
	}
	registeredDigest, err := ProfileDigestWithBudget(registeredProfile, image, s.cfg.TreeBudget())
	if err != nil {
		return runmodel.VerificationResult{}, fmt.Errorf("verifier profile digest over frozen test tree: %w", err)
	}
	verifierDigest := registeredDigest
	if len(profile.GoalAssertions) > 0 {
		if profile.RegisteredDigest == "" || profile.RegisteredDigest != registeredDigest {
			return inconclusive(registeredDigest, fmt.Sprintf("verifier profile registration digest mismatch (actual %s, registered %s)", registeredDigest, profile.RegisteredDigest))
		}
		verifierDigest, err = boundGoalVerifierDigest(registeredDigest, profile)
		if err != nil {
			return runmodel.VerificationResult{}, fmt.Errorf("verifier goal assertion digest: %w", err)
		}
	}
	if profile.Digest != "" && profile.Digest != verifierDigest {
		return inconclusive(verifierDigest, fmt.Sprintf("verifier harness digest differs from registered profile (actual %s, registered %s)", verifierDigest, profile.Digest))
	}
	changed := changedPaths(base, tree)
	scopeOK := true
	for _, p := range changed {
		if !allowed(p, profile.AllowedPaths) {
			scopeOK = false
			break
		}
	}
	rep := report{Candidate: cand.ID, Run: spec.Run, Baseline: spec.Baseline, TreeDigest: tree.Digest(), PatchDigest: patchDigest,
		VerifierDigest: verifierDigest, Image: image, ChangedPaths: changed, ScopeOK: scopeOK, Checks: []checkResult{}, At: time.Now().UTC()}
	if !scopeOK {
		rep.Verdict, rep.Reason = runmodel.VerdictRejected, "changed paths outside AllowedPaths"
		return s.writeReport(spec, cand, rep)
	}
	// 固定验收脚本只写入运行私有目录；脚本字节来自 goalcheck.Files，绝不写原工程或持久登记。
	goalChecksDir, goalChecksDigest := "", ""
	if len(profile.GoalAssertions) > 0 {
		goalChecksDir, goalChecksDigest, err = s.writeGoalChecks(runDir, profile.GoalAssertions)
		if err != nil {
			return runmodel.VerificationResult{}, fmt.Errorf("materialize goal assertions: %w", err)
		}
	}
	// 报告的 ChecksDigest 只描述本次实际执行的测试树：自动登记被目标断言替代时不冒充原树已执行。
	switch {
	case goalChecksDigest != "" && profile.ManagedAssertions:
		rep.ChecksDigest = goalChecksDigest
	case goalChecksDigest != "":
		rep.ChecksDigest = combinedChecksDigest(checksDigest, goalChecksDigest)
	default:
		rep.ChecksDigest = checksDigest
	}
	// 执行命令按“Argv 是完整命令”的约定解释，与镜像 entrypoint 无关；旧版 init 的裸脚本路径在冻结副本上验证后规范化。
	baseArgv, err := NormalizeCheckArgv(profile.Argv, checksDir)
	if err != nil {
		return runmodel.VerificationResult{}, fmt.Errorf("%w: verifier argv: %v", ErrInvalid, err)
	}
	// 全部测试退出后复核：候选树/补丁/基线与冻结测试内容必须与运行前完全一致。
	// 复核在通过路径与失败路径都执行：被改期间的任何结果（包括失败）都不可信，只能 inconclusive。
	tampered := func() bool {
		if _, tree2, patch2, err := s.verifyCandidate(spec, cand, runDir, candDir); err != nil || tree2.Digest() != tree.Digest() || patch2 != patchDigest {
			rep.Verdict, rep.Reason = runmodel.VerdictInconclusive, "candidate, patch or baseline changed while checks were running"
			return true
		}
		if checksDir != "" {
			if after, err := s.buildManifest(checksDir); err != nil || after.Digest() != checksDigest {
				rep.Verdict, rep.Reason = runmodel.VerdictInconclusive, "frozen test tree changed while checks were running"
				return true
			}
		}
		if goalChecksDir != "" {
			if after, err := s.buildManifest(goalChecksDir); err != nil || after.Digest() != goalChecksDigest {
				rep.Verdict, rep.Reason = runmodel.VerdictInconclusive, "goal assertion test tree changed while checks were running"
				return true
			}
		}
		return false
	}
	// 自动登记（ManagedAssertions）绑定目标断言后只跑本次新目标检查；自定义工程验收器保留原有检查，
	// 并在其后并列执行系统固定断言，两者都必须通过。
	type plannedCheck struct {
		name      string
		argv      []string
		checksDir string
		exitOnly  bool
	}
	var plans []plannedCheck
	if len(profile.GoalAssertions) > 0 && profile.ManagedAssertions {
		plans = append(plans, plannedCheck{name: goalCheckName, argv: goalCheckArgv(), checksDir: goalChecksDir})
	} else {
		checks := profile.Checks
		if len(checks) == 0 {
			checks = []runmodel.VerifierCheck{{Name: "default"}}
		}
		for i, c := range checks {
			argv := append(append([]string(nil), baseArgv...), c.Args...)
			name := c.Name
			if name == "" {
				name = fmt.Sprintf("check-%d", i)
			}
			plans = append(plans, plannedCheck{name: name, argv: argv, checksDir: checksDir, exitOnly: profile.ExitOnly})
		}
		if goalChecksDir != "" {
			plans = append(plans, plannedCheck{name: goalCheckName, argv: goalCheckArgv(), checksDir: goalChecksDir})
		}
	}
	for _, plan := range plans {
		res := s.runCheck(ctx, spec, plan.name, image, plan.argv, candDir, plan.checksDir, plan.exitOnly)
		rep.Checks = append(rep.Checks, res)
		if res.Skipped != "" {
			rep.Verdict, rep.Reason = runmodel.VerdictInconclusive, res.Skipped
			return s.writeReport(spec, cand, rep)
		}
		if res.ExitCode == 0 && res.Truncated {
			rep.Verdict, rep.Reason = runmodel.VerdictInconclusive, fmt.Sprintf("check %s output truncated; result cannot be judged", res.Name)
			return s.writeReport(spec, cand, rep)
		}
		if !res.OK {
			rep.Verdict, rep.Reason = runmodel.VerdictRejected, fmt.Sprintf("check %s failed (exit %d): %s", res.Name, res.ExitCode, res.Reason)
			if tampered() {
				return s.writeReport(spec, cand, rep)
			}
			return s.writeReport(spec, cand, rep)
		}
	}
	if len(rep.Checks) == 0 {
		rep.Verdict, rep.Reason = runmodel.VerdictInconclusive, "no checks ran"
		return s.writeReport(spec, cand, rep)
	}
	if sa := spec.Spec.SteerAcceptance; sa != nil {
		rep.SteerAcceptanceStatus = string(sa.Status)
		rep.SteerAssertionDigest = sa.AssertionDigest
		steerChecks, failReason, err := evaluateSteerAssertions(candDir, s.cfg.MaxFileBytes, sa)
		if err != nil {
			rep.Verdict, rep.Reason = runmodel.VerdictInconclusive, fmt.Sprintf("steer acceptance spec invalid or tampered: %v", err)
			return s.writeReport(spec, cand, rep)
		}
		rep.Checks = append(rep.Checks, steerChecks...)
		if failReason != "" {
			rep.Verdict, rep.Reason = runmodel.VerdictRejected, failReason
			if tampered() {
				return s.writeReport(spec, cand, rep)
			}
			return s.writeReport(spec, cand, rep)
		}
		if sa.Status == runmodel.SteerAcceptancePendingVerification || len(sa.PendingSteerIDs) > 0 {
			if tampered() {
				return s.writeReport(spec, cand, rep)
			}
			rep.Verdict = runmodel.VerdictInconclusive
			rep.Reason = "补充要求暂缺可机器核验断言，旧验收通过不代表全目标已核验，需补验或显式用户复核"
			return s.writeReport(spec, cand, rep)
		}
	}
	if tampered() {
		return s.writeReport(spec, cand, rep)
	}
	rep.Verdict = runmodel.VerdictVerified
	return s.writeReport(spec, cand, rep)
}

func allowed(p string, allowed []string) bool {
	for _, a := range allowed {
		if p == a || strings.HasPrefix(p, strings.TrimSuffix(a, "/")+"/") {
			return true
		}
	}
	return false
}

// changedPaths 列出相对基线有变化的路径：内容、mode 或大小任一不同，或被新增/删除。
func changedPaths(base, cand Manifest) []string {
	bi := map[string]FileEntry{}
	for _, f := range base.Files {
		bi[f.Path] = f
	}
	var out []string
	for _, f := range cand.Files {
		if b, ok := bi[f.Path]; !ok || b.SHA256 != f.SHA256 || b.Mode != f.Mode || b.Size != f.Size {
			out = append(out, f.Path)
		}
	}
	ci := map[string]bool{}
	for _, f := range cand.Files {
		ci[f.Path] = true
	}
	for p := range bi {
		if !ci[p] {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func (s *Store) writeReport(spec runmodel.RunSpec, cand runmodel.Candidate, rep report) (runmodel.VerificationResult, error) {
	artDir := filepath.Join(s.cfg.Root, "tasks", string(spec.Task), "artifacts")
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		return runmodel.VerificationResult{}, err
	}
	content, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return runmodel.VerificationResult{}, err
	}
	if err := writeReadOnly(filepath.Join(artDir, "report-"+string(cand.ID)+".json"), content); err != nil {
		return runmodel.VerificationResult{}, err
	}
	return runmodel.VerificationResult{Candidate: cand.ID, Run: spec.Run, VerifierDigest: rep.VerifierDigest,
		Verdict: rep.Verdict, Report: "report/" + string(cand.ID), ReportDigest: hex.EncodeToString(sha256Sum(content)), Reason: rep.Reason,
		RequiredCheckSkipped: slices.ContainsFunc(rep.Checks, func(check checkResult) bool { return check.Skipped != "" })}, nil
}

// runCheck 在新容器中运行一项检查；任何基础设施失败都记为 Skipped，使结论为 inconclusive。
// limitedBuffer 最多保留 max 字节并吞掉其余输出（避免子进程阻塞），Truncated 记录是否发生截断。
type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	Truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	room := b.max - b.buf.Len()
	if room < len(p) {
		b.buf.Write(p[:max0(room)])
		b.Truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// judgeSuccess 是默认的固定 stdout 成功合同：exit 0，输出未截断，且 stdout 恰有一行 JSON 对象、
// 其 "ok" 字段是布尔 true。任意子串（如 text 里出现 "ok":true）、字符串 "true"、多个对象、
// 畸形或截断的输出都不通过。exit 本身不为 0 直接不通过。
func judgeSuccess(exitCode int, stdout string, truncated bool) (bool, string) {
	if exitCode != 0 {
		return false, fmt.Sprintf("exit %d", exitCode)
	}
	if truncated {
		return false, "output truncated"
	}
	found, ok := 0, false
	sc := bufio.NewScanner(strings.NewReader(stdout))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] != '{' {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			return false, "malformed JSON result line"
		}
		found++
		v, present := obj["ok"]
		b, isBool := v.(bool)
		if !present || !isBool {
			return false, `"ok" must be a JSON boolean`
		}
		ok = b
	}
	if found != 1 {
		return false, fmt.Sprintf("stdout must contain exactly one JSON result object, got %d", found)
	}
	if !ok {
		return false, `check reported "ok": false`
	}
	return true, ""
}

// exitOnlyInterpreters 是 ExitOnly 档位允许的固定解释器：解释器后必须紧跟 /checks/<普通文件>，
// 其余参数原样传给脚本。解释器选项与 inline 代码（node -e、sh -c）不在其中。
var exitOnlyInterpreters = map[string]bool{"node": true, "sh": true, "bash": true, "python3": true}

const checksMount = "/checks"

// exitOnlyEntry 要求 ExitOnly 档位的 argv 执行 /checks/<普通文件>：直接执行，或固定解释器紧跟其后。
// 候选内路径、相对路径（工作目录是 /candidate）、路径逃逸与其他复杂 argv 一律拒绝，返回入口相对测试树根的路径。
func exitOnlyEntry(argv []string) (string, error) {
	entry := ""
	switch {
	case len(argv) > 0 && strings.HasPrefix(argv[0], checksMount+"/"):
		entry = argv[0]
	case len(argv) > 1 && exitOnlyInterpreters[argv[0]] && strings.HasPrefix(argv[1], checksMount+"/"):
		entry = argv[1]
	default:
		return "", errors.New("ExitOnly argv must run /checks/<file> directly, or a fixed interpreter (node, sh, bash, python3) followed by /checks/<file>; wrap complex commands in a trusted script inside the test tree")
	}
	rel := strings.TrimPrefix(entry, checksMount+"/")
	if rel == "" || path.Clean("/"+rel) != "/"+rel || strings.ContainsAny(rel, "\x00\\") {
		return "", fmt.Errorf("ExitOnly entry %q must be a clean relative path under /checks", entry)
	}
	return rel, nil
}

// NormalizeCheckArgv 把验收档位的 Argv 规范为容器内的完整命令：Argv[0] 是入口程序，由 runCheck 显式设为
// entrypoint，其余是它的参数。旧版 init 只写了裸 /checks/check.js 并依赖镜像 ENTRYPOINT=node；仅此一种形态被
// 解释为 node 脚本，root 非空时先确认它是测试树内的普通文件。其他形态原样返回：不改写 candidate 路径，不生成 inline 代码。
func NormalizeCheckArgv(argv []string, root string) ([]string, error) {
	if len(argv) != 1 || argv[0] != checksMount+"/check.js" {
		return argv, nil
	}
	if err := exitOnlyEntryFile(root, "check.js"); err != nil {
		return nil, err
	}
	return []string{"node", argv[0]}, nil
}

// exitOnlyEntryFile 核对入口在测试树 root 内是普通文件，且解析符号链接后仍在树内；root 为空时只做形状校验。
func exitOnlyEntryFile(root, rel string) error {
	if root == "" {
		return nil
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if err != nil {
		return fmt.Errorf("ExitOnly entry %s/%s: %w", checksMount, rel, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("ExitOnly entry %s/%s is not a regular file", checksMount, rel)
	}
	real, err := filepath.EvalSymlinks(full)
	if err != nil {
		return fmt.Errorf("ExitOnly entry %s/%s: %w", checksMount, rel, err)
	}
	base, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("test tree %s: %w", root, err)
	}
	if !strings.HasPrefix(real+string(filepath.Separator), base+string(filepath.Separator)) {
		return fmt.Errorf("ExitOnly entry %s/%s escapes the test tree", checksMount, rel)
	}
	return nil
}

// runCheck 在新容器中运行一项检查。Argv 是完整命令：argv[0] 作为 --entrypoint 显式覆盖镜像的 entrypoint，
// 其余是它的参数，因此结果不依赖镜像自带的 ENTRYPOINT。容器以宿主 uid 非 root 运行、候选与冻结测试树只读挂载、
// 无网络、cap-drop、只读 rootfs；基础设施失败记为 Skipped 使结论为 inconclusive。exitOnly 为 true 时只看退出码。
func (s *Store) runCheck(ctx context.Context, spec runmodel.RunSpec, name, image string, argv []string, candDir, checksDir string, exitOnly bool) checkResult {
	res := checkResult{Name: name, Argv: argv}
	if checksDir == "" {
		res.Skipped = "verifier profile has no ReadRoot"
		return res
	}
	if len(argv) == 0 {
		res.Skipped = "verifier profile has no argv"
		return res
	}
	// 退出码只在命令确定执行冻结测试树内的受信入口时才有意义，核对发生在启动容器之前。
	rel, err := exitOnlyEntry(argv)
	if err == nil {
		err = exitOnlyEntryFile(checksDir, rel)
	}
	if err != nil {
		res.Skipped = "exit-only profile rejected: " + err.Error()
		return res
	}
	cctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	user := containerUser()
	checkID := rand.Text()
	container := verifyNamePrefix + checkID
	tmpfs := fmt.Sprintf("/tmp:rw,noexec,nosuid,size=16m,uid=%d,gid=%d", os.Getuid(), os.Getgid())
	if os.Getuid() < 0 || os.Getgid() < 0 {
		tmpfs = "/tmp:rw,noexec,nosuid,size=16m,uid=1000,gid=1000"
	}
	args := []string{"run", "--rm", "--name", container, "--entrypoint", argv[0],
		"--label", verifyLabel + "=1", "--label", verifyCheckLabel + "=" + checkID, "--label", "teda.task=" + string(spec.Task), "--label", "teda.run=" + string(spec.Run),
		"--network", "none", "--read-only", "--user", user, "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--pids-limit", "64", "--memory", "256m", "--memory-swap", "256m", "--cpus", "1",
		"--tmpfs", tmpfs,
		"-v", candDir + ":/candidate:ro", "-v", checksDir + ":/checks:ro", "-w", "/candidate",
		"-e", "HOME=/tmp", "-e", "NODE_OPTIONS="}
	args = append(args, image)
	args = append(args, argv[1:]...)
	cmd := exec.CommandContext(cctx, s.cfg.Docker, args...)
	outBuf := &limitedBuffer{max: s.cfg.MaxOutput}
	errBuf := &limitedBuffer{max: s.cfg.MaxOutput}
	cmd.Stdout, cmd.Stderr = outBuf, errBuf
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run()
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	} else {
		res.ExitCode = -1
	}
	res.Truncated = outBuf.Truncated
	res.Stdout = s.redact(outBuf.buf.String())
	if res.ExitCode != 0 || res.Truncated {
		res.Stderr = s.redact(errBuf.buf.String())
	}
	// 125–127 属于 Docker 启动错误，128 及以上也可能是容器进程被信号终止。
	// 这些状态不能证明候选未通过业务检查，即使验收入口自行返回了这个范围内的码。
	if cctx.Err() != nil || res.ExitCode < 0 || res.ExitCode >= 125 || (err != nil && res.ExitCode == 0) {
		switch {
		case cctx.Err() != nil:
			res.Skipped = "docker check interrupted: " + cctx.Err().Error()
		case err != nil:
			res.Skipped = "docker check did not complete: " + s.redact(err.Error())
		default:
			res.Skipped = fmt.Sprintf("docker check did not complete (exit %d)", res.ExitCode)
		}
		if cmd.Process != nil {
			if cleanupErr := s.removeCheckContainer(checkID); cleanupErr != nil {
				res.Skipped += ". Docker container cleanup could not be confirmed."
			}
		}
		return res
	}
	if exitOnly {
		res.OK = res.ExitCode == 0
		if !res.OK {
			res.Reason = fmt.Sprintf("exit %d", res.ExitCode)
		}
		return res
	}
	res.OK, res.Reason = judgeSuccess(res.ExitCode, res.Stdout, res.Truncated)
	return res
}

func firstJSONLine(s string) string {
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "{") {
			return line
		}
	}
	return ""
}

func truncateBytes(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	return append(b[:n:n], []byte("...[truncated]")...)
}

func (s *Store) redact(text string) string {
	for _, v := range s.cfg.Redact {
		if v != "" {
			text = strings.ReplaceAll(text, v, "[redacted]")
		}
	}
	return text
}

var fullDockerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// removeCheckContainer 通过本次检查独有的标签和名称确认归属，再按完整 ID 删除。
func (s *Store) removeCheckContainer(checkID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, s.cfg.Docker, "ps", "-a", "--no-trunc",
		"--filter", "name=^/"+verifyNamePrefix+checkID+"$", "--filter", "label="+verifyLabel+"=1",
		"--filter", "label="+verifyCheckLabel+"="+checkID, "--format", "{{.ID}}").Output()
	if err != nil {
		return err
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return nil
	}
	if !fullDockerID.MatchString(id) {
		return errors.New("unexpected verifier container ID")
	}
	if err := exec.CommandContext(ctx, s.cfg.Docker, "rm", "-f", id).Run(); err != nil {
		// --rm 可能在查询后自行移除了已退出的容器。
		out, queryErr := exec.CommandContext(ctx, s.cfg.Docker, "ps", "-a", "--filter", "id="+id, "--format", "{{.ID}}").Output()
		if queryErr != nil || len(bytes.TrimSpace(out)) != 0 {
			return err
		}
	}
	return nil
}

// ReadArtifact 按 ref（patch/<cand> 或 report/<cand>）读取最多 64KiB 一页；ref 不合法或越界即拒绝。
func (s *Store) ReadArtifact(ctx context.Context, taskID, ref string, offset uint64) (ArtifactPage, error) {
	m := refPattern.FindStringSubmatch(ref)
	if m == nil {
		return ArtifactPage{}, fmt.Errorf("%w: artifact ref %q", ErrInvalid, ref)
	}
	td, err := s.taskDir(taskID)
	if err != nil {
		return ArtifactPage{}, err
	}
	ext := "txt"
	if m[1] == "report" {
		ext = "json"
	}
	p := filepath.Join(td, "artifacts", m[1]+"-"+m[2]+"."+ext)
	if !within(td, p) {
		return ArtifactPage{}, fmt.Errorf("%w: artifact path escape", ErrInvalid)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return ArtifactPage{}, err
	}
	if !fi.Mode().IsRegular() {
		return ArtifactPage{}, fmt.Errorf("%w: artifact is not a regular file", ErrInvalid)
	}
	if offset >= uint64(fi.Size()) {
		return ArtifactPage{Data: []byte{}, Next: offset, EOF: true}, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return ArtifactPage{}, err
	}
	defer f.Close()
	buf := make([]byte, ArtifactPageSize)
	n, err := f.ReadAt(buf, int64(offset))
	if err != nil && !errors.Is(err, io.EOF) {
		return ArtifactPage{}, err
	}
	return ArtifactPage{Data: buf[:n], Next: offset + uint64(n), EOF: offset+uint64(n) >= uint64(fi.Size())}, nil
}
