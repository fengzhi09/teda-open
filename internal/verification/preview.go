package verification

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/patchtext"
	"teda/internal/runmodel"
)

var (
	// ErrUTF8OffsetMisaligned 表示请求偏移落在多字节 UTF-8 码点内部而非码点起始边界。
	ErrUTF8OffsetMisaligned = fmt.Errorf("%w: offset is not on a UTF-8 rune boundary", ErrInvalid)
	// ErrUTF8WindowTooSmall 表示请求的 max_bytes 小于当前偏移处单个 UTF-8 码点的字节长度。
	ErrUTF8WindowTooSmall = fmt.Errorf("%w: max_bytes smaller than next UTF-8 rune", ErrInvalid)
	// ErrNonUTF8Content 表示文件内容为二进制（含 NUL）或包含非法 UTF-8 字节，无法通过文本接口无损输出。
	ErrNonUTF8Content = fmt.Errorf("%w: content is binary or invalid UTF-8", ErrUnsupported)
)

const (
	// PreviewDefaultMaxFiles 是独立副本预览索引默认返回的最大文件数。
	PreviewDefaultMaxFiles = 200
	// PreviewMaxFilesCap 是独立副本预览索引允许的最大文件数硬上限。
	PreviewMaxFilesCap = 500
	// PreviewMaxPageBytes 是单次独立副本只读预览读取的字节硬上限（64KiB）。
	PreviewMaxPageBytes = 64 << 10
	// PreviewCopyFrozen 表示预览指向已封存候选独立副本（<run>/candidate）。
	PreviewCopyFrozen = "frozen_candidate"
	// PreviewCopyApplied 表示预览指向经补丁应用与复测封存的独立副本（<run>/delivery/<applyID>/applied）。
	PreviewCopyApplied = "applied_copy"
)

var previewFileRefPattern = regexp.MustCompile(`^f-[0-9a-f]{24}$`)

// IsValidPreviewFileRef 报告 ref 是否为合法的服务端不透明预览文件引用。
func IsValidPreviewFileRef(ref string) bool {
	return previewFileRefPattern.MatchString(ref)
}

// DerivePreviewFileRef 派生与任务、运行、候选、副本摘要及工程内相对路径强绑定的不透明预览文件引用。
func DerivePreviewFileRef(taskID runmodel.TaskID, runID runmodel.RunID, candID runmodel.ArtifactID, copyDigest, relPath string) string {
	h := sha256.New()
	fmt.Fprintf(h, "preview|%s|%s|%s|%s|%s", taskID, runID, candID, copyDigest, relPath)
	return "f-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// PreviewRequest 标识一次严格运行绑定的独立副本只读预览请求（不接受任何宿主或任意路径）。
type PreviewRequest struct {
	Spec                   runmodel.RunSpec
	Candidate              runmodel.Candidate
	ExpectedPatchDigest    string
	ExpectedVerifierDigest string
	ApplyID                string // 可选：非空时绑定至 <run>/delivery/<applyID>/applied；为空时绑定至已封存 <run>/candidate
	MaxFiles               int    // 可选：默认 200，硬上限 500
}

// PreviewReadRequest 通过服务端签发的不透明 FileRef 有界读取独立副本中的单个文件片段；不包含任何路径字段。
type PreviewReadRequest struct {
	PreviewRequest
	FileRef  string // 必填：^f-[0-9a-f]{24}$
	Offset   uint64
	MaxBytes int  // 可选：默认 64KiB，硬上限 64KiB
	UTF8Text bool // 可选：为 true 时按 UTF-8 码点边界无损分页并拒绝二进制/非法 UTF-8/半字符偏移/过小窗口
}

// PreviewBinding 是经防篡改核验确认的独立副本预览绑定摘要，不含宿主路径。
type PreviewBinding struct {
	TaskID         runmodel.TaskID     `json:"task_id"`
	Run            runmodel.RunID      `json:"run"`
	CandidateID    runmodel.ArtifactID `json:"candidate_id"`
	Baseline       runmodel.ArtifactID `json:"baseline"`
	BaselineDigest string              `json:"baseline_digest"`
	TreeDigest     string              `json:"tree_digest"`
	AppliedDigest  string              `json:"applied_digest,omitempty"`
	PatchDigest    string              `json:"patch_digest"`
	VerifierDigest string              `json:"verifier_digest,omitempty"`
	ApplyID        string              `json:"apply_id,omitempty"`
	CopyKind       string              `json:"copy_kind"`
	ReadOnly       bool                `json:"read_only"`
}

// PreviewFileEntry 描述独立副本内的单个工程内可预览条目（不含宿主路径）。
type PreviewFileEntry struct {
	FileRef        string `json:"file_ref"`
	RelPath        string `json:"rel_path"`
	Size           int64  `json:"size"`
	SHA256         string `json:"sha256"`
	Mode           uint32 `json:"mode"`
	Changed        bool   `json:"changed"`
	InAllowedScope bool   `json:"in_allowed_scope"`
	Binary         bool   `json:"binary"`
	MediaType      string `json:"media_type"`
}

// PreviewIndex 是目标工程独立副本的有界只读文件索引。
type PreviewIndex struct {
	Binding    PreviewBinding     `json:"binding"`
	Files      []PreviewFileEntry `json:"files"`
	TotalFiles int                `json:"total_files"`
	Truncated  bool               `json:"truncated"`
}

// PreviewPage 是独立副本中单个文件的有界只读分页内容。
type PreviewPage struct {
	Binding    PreviewBinding   `json:"binding"`
	Entry      PreviewFileEntry `json:"entry"`
	Data       []byte           `json:"data"`
	NextOffset uint64           `json:"next_offset"`
	EOF        bool             `json:"eof"`
}

// PreviewReader 提供给服务端与 T63 的有界只读独立副本预览端口。*Store 默认实现它。
type PreviewReader interface {
	ListPreview(ctx context.Context, req PreviewRequest) (PreviewIndex, error)
	ReadPreviewFile(ctx context.Context, req PreviewReadRequest) (PreviewPage, error)
	OpenPreviewFS(ctx context.Context, req PreviewRequest) (*PreviewFS, error)
}

type resolvedPreviewCopy struct {
	copyDir      string
	binding      PreviewBinding
	entries      []PreviewFileEntry
	byRef        map[string]PreviewFileEntry
	byRelPath    map[string]PreviewFileEntry
	maxFileBytes int64
}

func (s *Store) resolvePreviewCopy(ctx context.Context, req PreviewRequest) (*resolvedPreviewCopy, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !req.Candidate.BelongsTo(req.Spec) || !candPattern.MatchString(string(req.Candidate.ID)) {
		return nil, fmt.Errorf("%w: candidate %s does not belong to run %s", ErrTampered, req.Candidate.ID, req.Spec.Run)
	}
	if !IsSHA256Hex(req.Candidate.PatchDigest) {
		return nil, fmt.Errorf("%w: invalid candidate patch digest", ErrTampered)
	}
	if req.ExpectedPatchDigest != "" && req.ExpectedPatchDigest != req.Candidate.PatchDigest {
		return nil, fmt.Errorf("%w: expected patch digest mismatch", ErrTampered)
	}
	verDigest := strings.TrimSpace(req.Spec.Spec.Verification.Digest)
	if req.ExpectedVerifierDigest != "" && verDigest != "" && req.ExpectedVerifierDigest != verDigest {
		return nil, fmt.Errorf("%w: expected verifier digest mismatch", ErrTampered)
	}

	runDir, err := s.runDir(req.Spec.Task, req.Spec.Run)
	if err != nil {
		return nil, err
	}
	sourceDir := filepath.Join(runDir, "source")
	candDir := filepath.Join(runDir, "candidate")
	base, candTree, patchDigest, err := s.verifyCandidate(req.Spec, req.Candidate, runDir, candDir)
	if err != nil {
		return nil, err
	}
	// 核对候选变更都在工程允许范围内，防止越界副本被用于预览。
	changedList := changedPaths(base, candTree)
	allowedPaths := req.Spec.Spec.Verification.AllowedPaths
	for _, p := range changedList {
		if !allowed(p, allowedPaths) {
			return nil, fmt.Errorf("%w: preview candidate path %q outside AllowedPaths", ErrScopeExceeded, p)
		}
	}
	changedSet := make(map[string]bool, len(changedList))
	for _, p := range changedList {
		changedSet[p] = true
	}

	copyDir := candDir
	copyManifest := candTree
	copyKind := PreviewCopyFrozen
	appliedDigest := ""
	applyID := strings.TrimSpace(req.ApplyID)
	if applyID != "" {
		if !applyIDPattern.MatchString(applyID) {
			return nil, fmt.Errorf("%w: invalid apply id %q", ErrInvalid, applyID)
		}
		deliveryDir := filepath.Join(runDir, "delivery", applyID)
		if !within(runDir, deliveryDir) {
			return nil, fmt.Errorf("%w: apply dir escapes run dir", ErrInvalid)
		}
		appliedDir := filepath.Join(deliveryDir, "applied")
		appliedManifest, err := s.verifyAppliedDirMatches(sourceDir, appliedDir, base, candTree, patchDigest, allowedPaths)
		if err != nil {
			return nil, err
		}
		copyDir = appliedDir
		copyManifest = appliedManifest
		copyKind = PreviewCopyApplied
		appliedDigest = appliedManifest.Digest()
	}

	copyDigest := copyManifest.Digest()
	binding := PreviewBinding{
		TaskID:         req.Spec.Task,
		Run:            req.Spec.Run,
		CandidateID:    req.Candidate.ID,
		Baseline:       req.Candidate.Baseline,
		BaselineDigest: req.Candidate.BaselineDigest,
		TreeDigest:     req.Candidate.TreeDigest,
		AppliedDigest:  appliedDigest,
		PatchDigest:    patchDigest,
		VerifierDigest: verDigest,
		ApplyID:        applyID,
		CopyKind:       copyKind,
		ReadOnly:       true,
	}

	entries := make([]PreviewFileEntry, 0, len(copyManifest.Files))
	byRef := make(map[string]PreviewFileEntry, len(copyManifest.Files))
	byRel := make(map[string]PreviewFileEntry, len(copyManifest.Files))
	for _, f := range copyManifest.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := patchtext.ValidateRelPath(f.Path); err != nil {
			return nil, fmt.Errorf("%w: preview entry %q invalid: %v", ErrScopeExceeded, f.Path, err)
		}
		full := filepath.Join(copyDir, filepath.FromSlash(f.Path))
		if !within(copyDir, full) {
			return nil, fmt.Errorf("%w: preview entry %q escapes copy root", ErrScopeExceeded, f.Path)
		}
		bin := isBinary(full)
		ref := DerivePreviewFileRef(req.Spec.Task, req.Spec.Run, req.Candidate.ID, copyDigest, f.Path)
		ent := PreviewFileEntry{
			FileRef:        ref,
			RelPath:        f.Path,
			Size:           f.Size,
			SHA256:         f.SHA256,
			Mode:           f.Mode,
			Changed:        changedSet[f.Path],
			InAllowedScope: allowed(f.Path, allowedPaths),
			Binary:         bin,
			MediaType:      safePreviewMediaType(f.Path, bin),
		}
		entries = append(entries, ent)
		byRef[ref] = ent
		byRel[f.Path] = ent
	}
	return &resolvedPreviewCopy{
		copyDir:      copyDir,
		binding:      binding,
		entries:      entries,
		byRef:        byRef,
		byRelPath:    byRel,
		maxFileBytes: s.cfg.MaxFileBytes,
	}, nil
}

// ListPreview 返回严格运行绑定的独立副本有界只读文件索引（不含宿主路径）。
func (s *Store) ListPreview(ctx context.Context, req PreviewRequest) (PreviewIndex, error) {
	resolved, err := s.resolvePreviewCopy(ctx, req)
	if err != nil {
		return PreviewIndex{}, err
	}
	limit := req.MaxFiles
	if limit <= 0 {
		limit = PreviewDefaultMaxFiles
	}
	if limit > PreviewMaxFilesCap {
		limit = PreviewMaxFilesCap
	}
	// 将变更文件排在前面，其余按相对路径字典序，确保截断时优先覆盖本次改动。
	ordered := slices.Clone(resolved.entries)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Changed != ordered[j].Changed {
			return ordered[i].Changed
		}
		return ordered[i].RelPath < ordered[j].RelPath
	})
	truncated := len(ordered) > limit
	if truncated {
		ordered = ordered[:limit]
	}
	return PreviewIndex{
		Binding:    resolved.binding,
		Files:      ordered,
		TotalFiles: len(resolved.entries),
		Truncated:  truncated,
	}, nil
}

// ReadPreviewFile 按服务端签发的不透明 FileRef 有界读取独立副本中的单个文件片段；
// 每次读取均重算校验副本完整性与该文件 SHA-256，防跨运行错绑与篡改。
func (s *Store) ReadPreviewFile(ctx context.Context, req PreviewReadRequest) (PreviewPage, error) {
	if !IsValidPreviewFileRef(req.FileRef) {
		return PreviewPage{}, fmt.Errorf("%w: invalid preview file_ref %q", ErrInvalid, req.FileRef)
	}
	resolved, err := s.resolvePreviewCopy(ctx, req.PreviewRequest)
	if err != nil {
		return PreviewPage{}, err
	}
	ent, ok := resolved.byRef[req.FileRef]
	if !ok {
		return PreviewPage{}, fmt.Errorf("%w: preview file_ref %q not found in bound copy", fs.ErrNotExist, req.FileRef)
	}
	return readVerifiedPreviewSlice(ctx, resolved.copyDir, resolved.binding, ent, req.Offset, req.MaxBytes, resolved.maxFileBytes, req.UTF8Text)
}

// OpenPreviewFS 打开一个供 T63 进程内只读检查使用的有界独立副本文件系统视图。
// 该视图不暴露宿主目录路径，仅允许访问已核验清单内的工程内部普通文件，并在每次 Open/ReadFile 时实时复核 SHA-256 防篡改。
func (s *Store) OpenPreviewFS(ctx context.Context, req PreviewRequest) (*PreviewFS, error) {
	resolved, err := s.resolvePreviewCopy(ctx, req)
	if err != nil {
		return nil, err
	}
	dirs := buildPreviewDirSet(resolved.entries)
	return &PreviewFS{
		root:         resolved.copyDir,
		binding:      resolved.binding,
		entries:      slices.Clone(resolved.entries),
		byRef:        resolved.byRef,
		byRelPath:    resolved.byRelPath,
		dirs:         dirs,
		maxFileBytes: resolved.maxFileBytes,
	}, nil
}

// PreviewFS 是供 T63 消费的有界只读独立副本 fs.FS / fs.ReadFileFS 句柄，不外泄宿主路径。
type PreviewFS struct {
	root         string
	binding      PreviewBinding
	entries      []PreviewFileEntry
	byRef        map[string]PreviewFileEntry
	byRelPath    map[string]PreviewFileEntry
	dirs         map[string][]string
	maxFileBytes int64
}

var (
	_ fs.FS         = (*PreviewFS)(nil)
	_ fs.ReadFileFS = (*PreviewFS)(nil)
)

// Format 确保任何日志或断言格式化都不会泄漏底层宿主目录路径。
func (p *PreviewFS) Format(f fmt.State, _ rune) {
	if p == nil {
		_, _ = io.WriteString(f, "verification.PreviewFS{<nil>}")
		return
	}
	fmt.Fprintf(f, "verification.PreviewFS{task=%s run=%s cand=%s kind=%s files=%d}",
		p.binding.TaskID, p.binding.Run, p.binding.CandidateID, p.binding.CopyKind, len(p.entries))
}

// Binding 返回已确认的运行、候选与摘要绑定。
func (p *PreviewFS) Binding() PreviewBinding {
	if p == nil {
		return PreviewBinding{}
	}
	return p.binding
}

// Entries 返回独立副本内所有已核验文件条目的只读副本。
func (p *PreviewFS) Entries() []PreviewFileEntry {
	if p == nil {
		return nil
	}
	return slices.Clone(p.entries)
}

// EntryByRef 按不透明 FileRef 查询目标工程内部条目。
func (p *PreviewFS) EntryByRef(fileRef string) (PreviewFileEntry, bool) {
	if p == nil || !IsValidPreviewFileRef(fileRef) {
		return PreviewFileEntry{}, false
	}
	ent, ok := p.byRef[fileRef]
	return ent, ok
}

// ReadByRef 按不透明 FileRef 有界分页读取独立副本文件，并在读取时实时复核 SHA-256。
func (p *PreviewFS) ReadByRef(ctx context.Context, fileRef string, offset uint64, maxBytes int) (PreviewPage, error) {
	if p == nil {
		return PreviewPage{}, fmt.Errorf("%w: nil PreviewFS", ErrInvalid)
	}
	ent, ok := p.EntryByRef(fileRef)
	if !ok {
		return PreviewPage{}, fmt.Errorf("%w: preview file_ref %q not found", fs.ErrNotExist, fileRef)
	}
	return readVerifiedPreviewSlice(ctx, p.root, p.binding, ent, offset, maxBytes, p.maxFileBytes, false)
}

// Open 实现只读 fs.FS：仅允许访问工程内已核验清单中的目录或文件，每次打开文件均重算 SHA-256 防篡改。
func (p *PreviewFS) Open(name string) (fs.File, error) {
	if p == nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return p.openDir(".")
	}
	if err := patchtext.ValidateRelPath(name); err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	if ent, ok := p.byRelPath[name]; ok {
		data, err := readFullVerifiedPreviewFile(context.Background(), p.root, ent, p.maxFileBytes)
		if err != nil {
			return nil, &fs.PathError{Op: "open", Path: name, Err: err}
		}
		return &previewMemFile{
			name: path.Base(name),
			mode: fs.FileMode(ent.Mode) & 0o555,
			r:    bytes.NewReader(data),
			size: int64(len(data)),
		}, nil
	}
	if _, isDir := p.dirs[name]; isDir {
		return p.openDir(name)
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

// ReadFile 实现 fs.ReadFileFS，读取完整已校验的工程内部文件内容（受 MaxFileBytes 上限约束）。
func (p *PreviewFS) ReadFile(name string) ([]byte, error) {
	if p == nil || !fs.ValidPath(name) || name == "." {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	if err := patchtext.ValidateRelPath(name); err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrPermission}
	}
	ent, ok := p.byRelPath[name]
	if !ok {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	data, err := readFullVerifiedPreviewFile(context.Background(), p.root, ent, p.maxFileBytes)
	if err != nil {
		return nil, &fs.PathError{Op: "read", Path: name, Err: err}
	}
	return data, nil
}

func (p *PreviewFS) openDir(dir string) (fs.File, error) {
	children := p.dirs[dir]
	ents := make([]fs.DirEntry, 0, len(children))
	for _, child := range children {
		childPath := child
		if dir != "." {
			childPath = dir + "/" + child
		}
		if fe, ok := p.byRelPath[childPath]; ok {
			ents = append(ents, previewDirEntry{
				name: child,
				mode: fs.FileMode(fe.Mode) & 0o555,
				size: fe.Size,
			})
		} else {
			ents = append(ents, previewDirEntry{
				name:  child,
				mode:  fs.ModeDir | 0o500,
				isDir: true,
			})
		}
	}
	base := "."
	if dir != "." {
		base = path.Base(dir)
	}
	return &previewMemDir{name: base, entries: ents}, nil
}

func buildPreviewDirSet(entries []PreviewFileEntry) map[string][]string {
	childSets := map[string]map[string]struct{}{
		".": {},
	}
	for _, e := range entries {
		parts := strings.Split(e.RelPath, "/")
		parent := "."
		for i, seg := range parts {
			if childSets[parent] == nil {
				childSets[parent] = map[string]struct{}{}
			}
			childSets[parent][seg] = struct{}{}
			if i < len(parts)-1 {
				if parent == "." {
					parent = seg
				} else {
					parent = parent + "/" + seg
				}
				if childSets[parent] == nil {
					childSets[parent] = map[string]struct{}{}
				}
			}
		}
	}
	dirs := make(map[string][]string, len(childSets))
	for d, set := range childSets {
		list := make([]string, 0, len(set))
		for name := range set {
			list = append(list, name)
		}
		sort.Strings(list)
		dirs[d] = list
	}
	return dirs
}

func readFullVerifiedPreviewFile(ctx context.Context, copyDir string, ent PreviewFileEntry, maxFileBytes int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := patchtext.ValidateRelPath(ent.RelPath); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrScopeExceeded, err)
	}
	if maxFileBytes <= 0 {
		maxFileBytes = 4 << 20
	}
	relOS := filepath.FromSlash(ent.RelPath)
	parentRel := filepath.Dir(relOS)
	parentDir := copyDir
	if parentRel != "." {
		if err := ensureRealDirPathNoSymlink(copyDir, filepath.Join(copyDir, parentRel)); err != nil {
			return nil, err
		}
		parentDir = filepath.Join(copyDir, parentRel)
	}
	f, fi, err := openVerifiedRegularFile(parentDir, filepath.Base(relOS))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi.Size() > maxFileBytes {
		return nil, fmt.Errorf("%w: preview file exceeds MaxFileBytes", ErrUnsupported)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxFileBytes {
		return nil, fmt.Errorf("%w: preview file grew past MaxFileBytes", ErrTampered)
	}
	if int64(len(raw)) != ent.Size || hex.EncodeToString(sha256Sum(raw)) != ent.SHA256 {
		return nil, fmt.Errorf("%w: preview file %q changed after verification", ErrTampered, ent.RelPath)
	}
	return raw, nil
}

// IsValidUTF8Text 报告 raw 是否为不含 NUL 字节的合法 UTF-8 文本。
func IsValidUTF8Text(raw []byte) bool {
	if bytes.IndexByte(raw, 0) >= 0 {
		return false
	}
	return utf8.Valid(raw)
}

// SliceUTF8Page 按原始字节偏移从完整 UTF-8 文本 raw 中切出不超过 maxBytes 的一页合法 UTF-8 字节切片。
// 返回切片可逐字节无损还原原始数据，偏移始终以原始字节计数；严禁替换乱码。
// 对二进制/非法 UTF-8、半字符起始偏移以及 maxBytes 小于当前码点长度的请求一律明确报错；
// 当 offset >= len(raw) 且内容为合法 UTF-8 文本时，按既有分页协议返回空切片与 eof=true。
func SliceUTF8Page(raw []byte, offset uint64, maxBytes int) (data []byte, nextOffset uint64, eof bool, err error) {
	if maxBytes <= 0 {
		return nil, 0, false, fmt.Errorf("%w: max_bytes must be positive", ErrInvalid)
	}
	if !IsValidUTF8Text(raw) {
		return nil, 0, false, ErrNonUTF8Content
	}
	total := uint64(len(raw))
	if offset >= total {
		return []byte{}, offset, true, nil
	}
	start := int(offset)
	if !utf8.RuneStart(raw[start]) {
		return nil, 0, false, fmt.Errorf("%w: byte offset %d is inside a multi-byte UTF-8 rune", ErrUTF8OffsetMisaligned, offset)
	}
	limit := start + maxBytes
	if limit > len(raw) || limit < start {
		limit = len(raw)
	}
	end := limit
	if end < len(raw) {
		for end > start && !utf8.RuneStart(raw[end]) {
			end--
		}
		if end == start {
			_, runeSize := utf8.DecodeRune(raw[start:])
			return nil, 0, false, fmt.Errorf("%w: rune at byte offset %d requires %d bytes, max_bytes=%d", ErrUTF8WindowTooSmall, offset, runeSize, maxBytes)
		}
	}
	out := make([]byte, end-start)
	copy(out, raw[start:end])
	next := uint64(end)
	return out, next, next >= total, nil
}

func readVerifiedPreviewSlice(
	ctx context.Context,
	copyDir string,
	binding PreviewBinding,
	ent PreviewFileEntry,
	offset uint64,
	maxBytes int,
	maxFileBytes int64,
	utf8Text bool,
) (PreviewPage, error) {
	if utf8Text && maxBytes < 0 {
		return PreviewPage{}, fmt.Errorf("%w: max_bytes cannot be negative", ErrInvalid)
	}
	if maxBytes <= 0 || maxBytes > PreviewMaxPageBytes {
		maxBytes = PreviewMaxPageBytes
	}
	raw, err := readFullVerifiedPreviewFile(ctx, copyDir, ent, maxFileBytes)
	if err != nil {
		return PreviewPage{}, err
	}
	if utf8Text {
		if ent.Binary {
			return PreviewPage{}, fmt.Errorf("%w: preview file %q is binary", ErrNonUTF8Content, ent.RelPath)
		}
		out, next, eof, err := SliceUTF8Page(raw, offset, maxBytes)
		if err != nil {
			return PreviewPage{}, err
		}
		return PreviewPage{
			Binding:    binding,
			Entry:      ent,
			Data:       out,
			NextOffset: next,
			EOF:        eof,
		}, nil
	}
	total := uint64(len(raw))
	if offset >= total {
		return PreviewPage{
			Binding:    binding,
			Entry:      ent,
			Data:       []byte{},
			NextOffset: offset,
			EOF:        true,
		}, nil
	}
	end := offset + uint64(maxBytes)
	if end > total || end < offset {
		end = total
	}
	out := make([]byte, end-offset)
	copy(out, raw[offset:end])
	return PreviewPage{
		Binding:    binding,
		Entry:      ent,
		Data:       out,
		NextOffset: end,
		EOF:        end >= total,
	}, nil
}

func ensureRealDirPathNoSymlink(root, targetDir string) error {
	rel, err := filepath.Rel(root, targetDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: preview path escapes copy root", ErrScopeExceeded)
	}
	if rel == "." {
		return nil
	}
	cur := root
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: preview parent is not a real directory", ErrTampered)
		}
	}
	return nil
}

func safePreviewMediaType(relPath string, binary bool) string {
	switch strings.ToLower(path.Ext(relPath)) {
	case ".html", ".htm":
		return "text/html"
	case ".css":
		return "text/css"
	case ".js", ".mjs", ".cjs":
		return "text/javascript"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".md":
		return "text/markdown"
	default:
		if binary {
			return "application/octet-stream"
		}
		return "text/plain"
	}
}

type previewMemFile struct {
	name string
	mode fs.FileMode
	r    *bytes.Reader
	size int64
}

func (f *previewMemFile) Stat() (fs.FileInfo, error) {
	return previewFileInfo{name: f.name, size: f.size, mode: f.mode}, nil
}
func (f *previewMemFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *previewMemFile) Close() error               { return nil }

type previewMemDir struct {
	name    string
	entries []fs.DirEntry
	offset  int
}

func (d *previewMemDir) Stat() (fs.FileInfo, error) {
	return previewFileInfo{name: d.name, mode: fs.ModeDir | 0o500, isDir: true}, nil
}
func (d *previewMemDir) Read([]byte) (int, error) { return 0, fs.ErrInvalid }
func (d *previewMemDir) Close() error             { return nil }
func (d *previewMemDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		rem := d.entries[d.offset:]
		d.offset = len(d.entries)
		return slices.Clone(rem), nil
	}
	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}
	end := d.offset + n
	if end > len(d.entries) {
		end = len(d.entries)
	}
	out := slices.Clone(d.entries[d.offset:end])
	d.offset = end
	return out, nil
}

type previewFileInfo struct {
	name  string
	size  int64
	mode  fs.FileMode
	isDir bool
}

func (i previewFileInfo) Name() string       { return i.name }
func (i previewFileInfo) Size() int64        { return i.size }
func (i previewFileInfo) Mode() fs.FileMode  { return i.mode }
func (i previewFileInfo) ModTime() time.Time { return time.Time{} }
func (i previewFileInfo) IsDir() bool        { return i.isDir }
func (i previewFileInfo) Sys() any           { return nil }

type previewDirEntry struct {
	name  string
	mode  fs.FileMode
	size  int64
	isDir bool
}

func (e previewDirEntry) Name() string      { return e.name }
func (e previewDirEntry) IsDir() bool       { return e.isDir }
func (e previewDirEntry) Type() fs.FileMode { return e.mode.Type() }
func (e previewDirEntry) Info() (fs.FileInfo, error) {
	return previewFileInfo{name: e.name, size: e.size, mode: e.mode, isDir: e.isDir}, nil
}
