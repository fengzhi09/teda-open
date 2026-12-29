package backend

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"teda/internal/builtins"
	"teda/internal/filelock"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

const (
	presalesStateSchemaVersion = 1
	presalesStateFileName      = "presales-state.json"
	presalesStateLockName      = "presales-state.lock"
	presalesStateMaxBytes      = 2 << 20

	presalesDiscoverMaxDepth      = 3
	presalesDiscoverMaxEntries    = 128
	presalesDiscoverMaxCandidates = 32
	presalesMaxSubDirLen          = 256
)

var (
	presalesRootRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,95}$`)
	presalesStoreIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]{0,63}$`)
	presalesStateLocks     = newKeyedLockTable()
	presalesWriteLocks     = newKeyedLockTable()
)

// presalesWriteTestHook 仅用于包内测试在底层写入与本地回执落盘之间注入精确中断，以验证丢回执复核。
type presalesWriteTestHook struct {
	afterPublishBeforeReceipt   func(cmdID, store, team string, rev int) error
	afterRevokeBeforeReceipt    func(cmdID, store, team string, rev int) error
	beforeRevokeWithdrawAttempt func(goalID, deliveryID string, attempt int) error
}

var (
	testPresalesWriteHookMu sync.RWMutex
	testPresalesWriteHook   *presalesWriteTestHook
)

func setTestPresalesWriteHook(h *presalesWriteTestHook) {
	testPresalesWriteHookMu.Lock()
	testPresalesWriteHook = h
	testPresalesWriteHookMu.Unlock()
}

func getTestPresalesWriteHook() *presalesWriteTestHook {
	testPresalesWriteHookMu.RLock()
	h := testPresalesWriteHook
	testPresalesWriteHookMu.RUnlock()
	return h
}

// PresalesMaterialRef 描述同工程当前实时核验后的单店客服资料引用与未处理项，供 T62 与后台各入口稳定复用。
// 全程不含宿主磁盘路径与凭据；每次解析均实时重检授权、版本、时效与磁盘文件完整性，绝不缓存。
type PresalesMaterialRef struct {
	WorkspaceID    string
	Subject        string
	Mode           string // "formal" | "demo" | "none"
	Available      bool
	FormalImported bool
	Synthetic      bool
	Store          string
	Team           string
	Brands         []string
	Revision       int
	Source         string
	SourceDigest   string
	Currency       string
	CollectedAt    time.Time
	ExpiresAt      time.Time
	styles         []string
	// ProblemCode 与 ProblemReason 在当前已选正式资料不可用（已撤权/过期/损坏）或未配置资料时非空；
	// 此时 Available=false，绝不回退演示。
	ProblemCode   string
	ProblemReason string
	// Unresolved 是留待下一单元（T62）或人工处理的未处理项清单。
	Unresolved []string
}

type presalesTrustedRoot struct {
	ref      string
	label    string
	kind     string
	absPath  string
	realPath string
}

type presalesScopeRef struct {
	Store string `json:"store"`
	Team  string `json:"team"`
}

// presalesCommandReceipt 持久化单店资料写操作的幂等关系回执（绝不含本机路径、正文或凭据），
// 用于断线丢回执与后台重启后按同一 command_id 精确复核。
type presalesCommandReceipt struct {
	CommandID       string                             `json:"command_id"`
	Action          string                             `json:"action"` // "publish" | "revoke" | "select"
	RequestHash     string                             `json:"request_hash"`
	WorkspaceID     string                             `json:"workspace_id"`
	Subject         string                             `json:"subject"`
	Channel         string                             `json:"channel,omitempty"`
	Completed       bool                               `json:"completed"`
	RootRef         string                             `json:"root_ref,omitempty"`
	SubDir          string                             `json:"sub_dir,omitempty"`
	Mode            string                             `json:"mode,omitempty"`
	Store           string                             `json:"store,omitempty"`
	Team            string                             `json:"team,omitempty"`
	Brands          []string                           `json:"brands,omitempty"`
	Revision        int                                `json:"revision,omitempty"`
	Source          string                             `json:"source,omitempty"`
	SourceDigest    string                             `json:"source_digest,omitempty"`
	PreflightDigest string                             `json:"preflight_digest,omitempty"`
	Currency        string                             `json:"currency,omitempty"`
	CollectedAt     time.Time                          `json:"collected_at,omitempty"`
	ExpiresAt       time.Time                          `json:"expires_at,omitempty"`
	RevokeStoreWide bool                               `json:"revoke_store_wide,omitempty"`
	ActiveAffected  bool                               `json:"active_affected,omitempty"`
	UpdatedAt       time.Time                          `json:"updated_at,omitempty"`
	Materials       *uiprotocol.GoalsStartMaterialsOut `json:"materials,omitempty"`
}

// presalesStateFile 只保存工作空间级的单店资料绑定关系与命令回执；
// 商品事实、品牌指南与团队话术正文全部经既有 resource.Service 存放，绝不写入本文件。
type presalesStateFile struct {
	SchemaVersion int                               `json:"schema_version"`
	Mode          string                            `json:"mode"`
	ActiveStore   string                            `json:"active_store,omitempty"`
	ActiveTeam    string                            `json:"active_team,omitempty"`
	KnownScopes   []presalesScopeRef                `json:"known_scopes,omitempty"`
	UpdatedAt     time.Time                         `json:"updated_at,omitempty"`
	Receipts      map[string]presalesCommandReceipt `json:"receipts,omitempty"`
}

func validatePresalesConfig(cfg *PresalesConfig) error {
	if cfg == nil {
		return nil
	}
	seenRef := map[string]bool{}
	for i, r := range cfg.StoreRoots {
		if strings.TrimSpace(r.Path) == "" {
			return fmt.Errorf("presales store root #%d 路径不能为空", i+1)
		}
		abs, err := filepath.Abs(r.Path)
		if err != nil {
			return fmt.Errorf("presales store root #%d 路径无法解析", i+1)
		}
		fi, err := os.Lstat(abs)
		if err != nil || !fi.IsDir() {
			return fmt.Errorf("presales store root #%d 必须是可读目录", i+1)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("presales store root #%d 不能是符号链接", i+1)
		}
		if isOverbroadLocalWorkRoot(abs) {
			return fmt.Errorf("presales store root #%d 范围过宽", i+1)
		}
		if ref := strings.TrimSpace(r.Ref); ref != "" {
			if !presalesRootRefPattern.MatchString(ref) {
				return fmt.Errorf("presales store root #%d ref 不合法", i+1)
			}
			if seenRef[ref] {
				return fmt.Errorf("presales store root ref 重复")
			}
			seenRef[ref] = true
		}
	}
	return nil
}

func (s *Service) presalesNow() time.Time {
	if s != nil && s.cfg.Presales != nil && s.cfg.Presales.Now != nil {
		return s.cfg.Presales.Now()
	}
	return time.Now()
}

func (s *Service) presalesLimits() presales.StoreLimits {
	if s != nil && s.cfg.Presales != nil {
		return s.cfg.Presales.Limits
	}
	return presales.StoreLimits{}
}

// presalesSubject 返回当前后台固定且脱敏的真实用户主体（不含系统账号名、宿主路径或凭据）。
func (s *Service) presalesSubject() string {
	return "local-user:" + s.boardWorkspaceID()
}

func (s *Service) presalesWritable() bool {
	if s == nil || s.isClosed() || len(s.cfg.AllowFiles) > 0 {
		return false
	}
	return !s.workspaceIdentity().ReadOnly
}

func (s *Service) guardPresalesWritable() *uiprotocol.Problem {
	if s.isClosed() {
		return problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}
	if len(s.cfg.AllowFiles) > 0 {
		return problem(uiprotocol.CodeInvalidState, "单文件只读检查模式不支持修改单店客服资料。", false)
	}
	return s.guardBoardWritable()
}

func (s *Service) guardPresalesUserChannel(ctx context.Context) *uiprotocol.Problem {
	switch clientChannelOf(ctx) {
	case "native", "web":
		return nil
	default:
		return problem(uiprotocol.CodeAccessDenied, "仅允许受信用户终端或本机受限网页管理单店客服资料，拒绝角色或工具通道修改。", false)
	}
}

func (s *Service) presalesStateDir() string {
	return filepath.Join(s.boardStateBaseDir(), s.boardWorkspaceID())
}

// presalesTrustedRoots 按当前受信工作空间、已登记受管工程与显式本地资料根目录生成受控根列表。
// 全程仅来源于启动配置，绝不接受客户端传入任意路径；根目录不能是符号链接或过宽系统目录。
func (s *Service) presalesTrustedRoots() []presalesTrustedRoot {
	if s == nil || len(s.cfg.AllowFiles) > 0 {
		return nil
	}
	if s.workspaceIdentity().ReadOnly {
		return nil
	}

	var out []presalesTrustedRoot
	seenReal := map[string]bool{}
	seenRef := map[string]bool{}

	addRoot := func(ref, label, kind, rawPath string) {
		if strings.TrimSpace(rawPath) == "" {
			return
		}
		abs, err := filepath.Abs(rawPath)
		if err != nil {
			return
		}
		fi, err := os.Lstat(abs)
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return
		}
		if isOverbroadLocalWorkRoot(abs) {
			return
		}
		realPath, err := filepath.EvalSymlinks(abs)
		if err != nil || realPath == "" {
			return
		}
		realPath = filepath.Clean(realPath)
		if isOverbroadLocalWorkRoot(realPath) {
			return
		}
		if seenReal[realPath] || seenRef[ref] {
			return
		}
		seenReal[realPath] = true
		seenRef[ref] = true
		out = append(out, presalesTrustedRoot{
			ref:      ref,
			label:    sanitizeDisplayLabel(label, ref),
			kind:     kind,
			absPath:  filepath.Clean(abs),
			realPath: realPath,
		})
	}

	// 1. 宿主显式授权的本地单店资料根目录。
	if s.cfg.Presales != nil {
		for _, r := range s.cfg.Presales.StoreRoots {
			ref := strings.TrimSpace(r.Ref)
			if ref == "" {
				abs, err := filepath.Abs(r.Path)
				if err != nil {
					continue
				}
				ref = shortHash("store-", cleanRealPath(abs), 6)
			}
			lbl := r.Label
			if strings.TrimSpace(lbl) == "" {
				lbl = filepath.Base(filepath.Clean(r.Path))
			}
			addRoot(ref, lbl, uiprotocol.PresalesRootKindConfigured, r.Path)
		}
	}

	// 2. 当前后台已登记的受管工程及其显式只读参考目录（默认受管工程直接可用）。
	if s.tasks != nil {
		for i := range s.tasks.cfg.Workspaces {
			w := &s.tasks.cfg.Workspaces[i]
			addRoot("project:"+w.Ref, s.tasks.workspaceDisplayLabel(w), uiprotocol.PresalesRootKindProject, w.Root)
			for _, rr := range w.ReadOnly {
				lbl := sanitizeDisplayLabel(rr.Label, rr.Ref)
				addRoot("project-read:"+w.Ref+":"+rr.Ref, lbl, uiprotocol.PresalesRootKindProjectRead, rr.Path)
			}
		}
	}

	// 3. 当前启动的受信工作空间目录。
	addRoot("workspace", s.label, uiprotocol.PresalesRootKindWorkspace, s.cfg.Workspace)

	// 4. 启动时显式授予的额外只读目录。
	for _, r := range s.cfg.ReadRoots {
		abs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		ref := shortHash("read-root-", cleanRealPath(abs), 6)
		addRoot(ref, filepath.Base(abs), uiprotocol.PresalesRootKindReadRoot, abs)
	}

	return out
}

func (s *Service) presalesRootDTOs() []uiprotocol.PresalesStoreRootOut {
	roots := s.presalesTrustedRoots()
	out := make([]uiprotocol.PresalesStoreRootOut, 0, len(roots))
	for _, r := range roots {
		out = append(out, uiprotocol.PresalesStoreRootOut{
			RootRef:    r.ref,
			Label:      r.label,
			Kind:       r.kind,
			Candidates: discoverPresalesCandidateDirs(r),
		})
	}
	return out
}

// discoverPresalesCandidateDirs 对受控根目录执行浅层只读目录扫描，帮助用户明确选择本工程子目录；
// 绝不跟随符号链接、绝不返回绝对路径。
func discoverPresalesCandidateDirs(root presalesTrustedRoot) []uiprotocol.PresalesStoreCandidateDir {
	var out []uiprotocol.PresalesStoreCandidateDir
	scanned := 0

	var walk func(relSlash string, depth int)
	walk = func(relSlash string, depth int) {
		if len(out) >= presalesDiscoverMaxCandidates || scanned >= presalesDiscoverMaxEntries {
			return
		}
		dirPath := root.absPath
		if relSlash != "." {
			dirPath = filepath.Join(root.absPath, filepath.FromSlash(relSlash))
		}
		fi, err := os.Lstat(dirPath)
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return
		}
		entries, err := os.ReadDir(dirPath)
		if err != nil {
			return
		}
		hasCatalog := false
		var childDirs []string
		for _, e := range entries {
			if scanned >= presalesDiscoverMaxEntries {
				break
			}
			scanned++
			name := e.Name()
			if name == "" || strings.HasPrefix(name, ".") || name == "node_modules" {
				continue
			}
			if e.Type()&os.ModeSymlink != 0 {
				continue
			}
			if name == "store.json" {
				if info, statErr := os.Lstat(filepath.Join(dirPath, name)); statErr == nil && info.Mode().IsRegular() {
					hasCatalog = true
				}
				continue
			}
			if e.IsDir() && depth < presalesDiscoverMaxDepth {
				if info, statErr := os.Lstat(filepath.Join(dirPath, name)); statErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
					childDirs = append(childDirs, name)
				}
			}
		}
		if hasCatalog {
			out = append(out, uiprotocol.PresalesStoreCandidateDir{
				SubDir:     relSlash,
				HasCatalog: true,
			})
		}
		slices.Sort(childDirs)
		for _, child := range childDirs {
			if len(out) >= presalesDiscoverMaxCandidates || scanned >= presalesDiscoverMaxEntries {
				break
			}
			nextRel := child
			if relSlash != "." {
				nextRel = relSlash + "/" + child
			}
			walk(nextRel, depth+1)
		}
	}

	walk(".", 0)
	return out
}

// cleanPresalesSubDir 校验并规范化客户端选择的受信相对子目录；
// 严格拒绝空串、绝对路径、盘符、~、..、反斜杠、空段与控制字符。
func cleanPresalesSubDir(raw string) (string, *uiprotocol.Problem) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", problem(uiprotocol.CodeInvalidArgument, "必须明确选择本工程内的相对子目录（sub_dir）。", false)
	}
	if len(trimmed) > presalesMaxSubDirLen {
		return "", problem(uiprotocol.CodeInvalidArgument, "子目录路径超出允许长度。", false)
	}
	for _, r := range trimmed {
		if r == 0 || unicode.IsControl(r) {
			return "", problem(uiprotocol.CodeInvalidArgument, "子目录路径包含非法控制字符。", false)
		}
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") ||
		strings.HasPrefix(trimmed, "~") || windowsDrivePrefix.MatchString(trimmed) {
		return "", problem(uiprotocol.CodeAccessDenied, "禁止提交绝对路径或主目录路径，只能选择本工程受控根下的相对子目录。", false)
	}
	if strings.Contains(trimmed, "\\") {
		return "", problem(uiprotocol.CodeInvalidArgument, "子目录路径只允许使用正斜杠相对路径。", false)
	}
	if trimmed == "." {
		return ".", nil
	}
	parts := strings.Split(trimmed, "/")
	cleaned := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			return "", problem(uiprotocol.CodeInvalidArgument, "子目录路径不能包含空路径段或尾随斜杠。", false)
		}
		if seg == ".." {
			return "", problem(uiprotocol.CodeAccessDenied, "禁止使用上级目录跳转（..）越界访问受控目录之外的路径。", false)
		}
		if seg == "." {
			continue
		}
		if strings.Contains(seg, "..") {
			return "", problem(uiprotocol.CodeAccessDenied, "子目录名称包含不允许的路径跳转片段。", false)
		}
		cleaned = append(cleaned, seg)
	}
	if len(cleaned) == 0 {
		return ".", nil
	}
	joined := path.Join(cleaned...)
	if joined == ".." || strings.HasPrefix(joined, "../") || strings.HasPrefix(joined, "/") {
		return "", problem(uiprotocol.CodeAccessDenied, "子目录路径越界。", false)
	}
	return joined, nil
}

// resolvePresalesSubDir 按受控 root_ref 与合法相对 sub_dir 校验真实路径，严禁跟随符号链接或跳出受控根目录。
func (s *Service) resolvePresalesSubDir(rootRef, rawSubDir string) (presalesTrustedRoot, string, string, *uiprotocol.Problem) {
	ref := strings.TrimSpace(rootRef)
	if ref == "" {
		return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeInvalidArgument, "必须明确指定受控资料根目录引用（root_ref）。", false)
	}
	subDir, prob := cleanPresalesSubDir(rawSubDir)
	if prob != nil {
		return presalesTrustedRoot{}, "", "", prob
	}
	roots := s.presalesTrustedRoots()
	idx := slices.IndexFunc(roots, func(r presalesTrustedRoot) bool { return r.ref == ref })
	if idx < 0 {
		return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeAccessDenied, "所选资料根目录引用未在当前受信工作空间登记或无权访问。", false)
	}
	root := roots[idx]

	rootInfo, err := os.Lstat(root.absPath)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeAccessDenied, "受控资料根目录不可访问或包含符号链接。", false)
	}
	realRoot, err := filepath.EvalSymlinks(root.absPath)
	if err != nil || filepath.Clean(realRoot) != root.realPath {
		return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeAccessDenied, "受控资料根目录真实路径已变化，已拒绝访问。", false)
	}

	targetAbs := root.absPath
	if subDir != "." {
		cur := root.absPath
		for _, seg := range strings.Split(subDir, "/") {
			cur = filepath.Join(cur, seg)
			info, err := os.Lstat(cur)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeNotFound, "所选受控子目录不存在。", false)
				}
				return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeAccessDenied, "所选受控子目录不可访问。", false)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeAccessDenied, "禁止跟随符号链接目录或符号链接路径段。", false)
			}
			if !info.IsDir() {
				return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeInvalidArgument, "所选导入目标必须是目录。", false)
			}
		}
		targetAbs = cur
	}

	realTarget, err := filepath.EvalSymlinks(targetAbs)
	if err != nil {
		return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeAccessDenied, "无法验证受控子目录的真实路径。", false)
	}
	realTarget = filepath.Clean(realTarget)
	rel, err := filepath.Rel(root.realPath, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return presalesTrustedRoot{}, "", "", problem(uiprotocol.CodeAccessDenied, "受控子目录真实路径越出当前受信根目录范围，已拒绝访问。", false)
	}
	return root, subDir, targetAbs, nil
}

// loadPresalesStateReadOnly 以严格只读方式读取工作空间单店资料关系文件；
// 文件不存在时绝不创建目录或锁文件，保证只读接口与 goals.preview 零磁盘副作用。
func (s *Service) loadPresalesStateReadOnly() (presalesStateFile, *uiprotocol.Problem) {
	dir := s.presalesStateDir()
	unlock := presalesStateLocks.lock(dir)
	defer unlock()

	statePath := filepath.Join(dir, presalesStateFileName)
	fi, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return defaultPresalesState(), nil
	}
	if err != nil {
		return presalesStateFile{}, problem(uiprotocol.CodeInternal, "读取单店资料状态关系失败。", false)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > presalesStateMaxBytes {
		return presalesStateFile{}, problem(uiprotocol.CodeInternal, "本地单店资料状态关系文件异常或已损坏。", false)
	}

	lockPath := filepath.Join(dir, presalesStateLockName)
	if fiLock, lockStatErr := os.Lstat(lockPath); lockStatErr == nil {
		if fiLock.Mode()&os.ModeSymlink != 0 {
			return presalesStateFile{}, problem(uiprotocol.CodeInternal, "本地单店资料状态锁文件异常。", false)
		}
		lf, openErr := os.OpenFile(lockPath, os.O_RDONLY, 0o600)
		if openErr == nil {
			defer func() { _ = lf.Close() }()
			if err := filelock.LockShared(lf); err == nil {
				defer func() { _ = filelock.Unlock(lf) }()
			}
		}
	}

	st, err := readPresalesStateFile(statePath)
	if err != nil {
		return presalesStateFile{}, problem(uiprotocol.CodeInternal, "本地单店资料状态关系文件已损坏或版本不兼容。", false)
	}
	return st, nil
}

func defaultPresalesState() presalesStateFile {
	return presalesStateFile{
		SchemaVersion: presalesStateSchemaVersion,
		Mode:          uiprotocol.PresalesModeNone,
		Receipts:      map[string]presalesCommandReceipt{},
	}
}

func readPresalesStateFile(statePath string) (presalesStateFile, error) {
	fi, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return defaultPresalesState(), nil
	}
	if err != nil {
		return presalesStateFile{}, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > presalesStateMaxBytes {
		return presalesStateFile{}, errors.New("invalid presales state file")
	}
	f, err := os.Open(statePath)
	if err != nil {
		return presalesStateFile{}, err
	}
	defer func() { _ = f.Close() }()

	var out presalesStateFile
	dec := json.NewDecoder(io.LimitReader(f, presalesStateMaxBytes+1))
	if err := dec.Decode(&out); err != nil || dec.More() || out.SchemaVersion != presalesStateSchemaVersion {
		return presalesStateFile{}, errors.New("corrupt presales state")
	}
	if out.Mode == "" {
		out.Mode = uiprotocol.PresalesModeNone
	}
	if out.Receipts == nil {
		out.Receipts = map[string]presalesCommandReceipt{}
	}
	return out, nil
}

func (s *Service) updatePresalesState(fn func(*presalesStateFile) *uiprotocol.Problem) (presalesStateFile, *uiprotocol.Problem) {
	dir := s.presalesStateDir()
	unlock := presalesStateLocks.lock(dir)
	defer unlock()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return presalesStateFile{}, problem(uiprotocol.CodeInternal, "初始化单店资料状态目录失败。", false)
	}
	_ = os.Chmod(dir, 0o700)

	lockPath := filepath.Join(dir, presalesStateLockName)
	if fi, err := os.Lstat(lockPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return presalesStateFile{}, problem(uiprotocol.CodeInternal, "本地单店资料状态锁文件异常。", false)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return presalesStateFile{}, problem(uiprotocol.CodeInternal, "打开单店资料状态锁失败。", false)
	}
	defer func() { _ = lf.Close() }()
	if err := filelock.LockExclusive(lf); err != nil {
		return presalesStateFile{}, problem(uiprotocol.CodeInternal, "锁定单店资料状态失败。", false)
	}
	defer func() { _ = filelock.Unlock(lf) }()

	statePath := filepath.Join(dir, presalesStateFileName)
	st, err := readPresalesStateFile(statePath)
	if err != nil {
		return presalesStateFile{}, problem(uiprotocol.CodeInternal, "本地单店资料状态关系文件已损坏或版本不兼容。", false)
	}
	if prob := fn(&st); prob != nil {
		return presalesStateFile{}, prob
	}
	st.SchemaVersion = presalesStateSchemaVersion
	if st.Receipts == nil {
		st.Receipts = map[string]presalesCommandReceipt{}
	}
	if err := writePresalesStateFile(dir, statePath, st); err != nil {
		return presalesStateFile{}, problem(uiprotocol.CodeInternal, "写入单店资料状态关系失败。", false)
	}
	return st, nil
}

func writePresalesStateFile(dir, statePath string, data presalesStateFile) error {
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	if len(raw) > presalesStateMaxBytes {
		return errors.New("presales state exceeds size limit")
	}
	if fi, err := os.Lstat(statePath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("presales state path is symlink")
	}
	tmp, err := os.CreateTemp(dir, "presales-state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	closed, cleanup := false, true
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, statePath); err != nil {
		return err
	}
	cleanup = false
	return filelock.SyncDir(dir)
}

func addKnownPresalesScope(scopes []presalesScopeRef, store, team string) []presalesScopeRef {
	store, team = strings.TrimSpace(store), strings.TrimSpace(team)
	if store == "" || team == "" {
		return scopes
	}
	for _, sc := range scopes {
		if sc.Store == store && sc.Team == team {
			return scopes
		}
	}
	out := append(slices.Clone(scopes), presalesScopeRef{Store: store, Team: team})
	slices.SortFunc(out, func(a, b presalesScopeRef) int {
		if c := cmp.Compare(a.Store, b.Store); c != 0 {
			return c
		}
		return cmp.Compare(a.Team, b.Team)
	})
	return out
}

func (s *Service) openPresalesLocalStoreService(resSvc *resource.Service, trustedRoots []string) (*presales.LocalStoreService, error) {
	return presales.OpenLocalStoreService(presales.LocalStoreConfig{
		Service:      resSvc,
		WorkspaceID:  s.boardWorkspaceID(),
		TrustedRoots: trustedRoots,
		Limits:       s.presalesLimits(),
		Now:          s.presalesNow,
	})
}

func presalesVersionToDTO(ver *presales.StoreVersion, now time.Time) uiprotocol.PresalesStoreVersionOut {
	if ver == nil {
		return uiprotocol.PresalesStoreVersionOut{}
	}
	expired := !now.Before(ver.ExpiresAt)
	return uiprotocol.PresalesStoreVersionOut{
		Store:        ver.Store,
		Revision:     ver.Revision,
		Source:       ver.Source,
		SourceDigest: ver.SourceDigest,
		Team:         ver.Team,
		Brands:       slices.Clone(ver.Brands),
		CollectedAt:  ver.CollectedAt,
		ExpiresAt:    ver.ExpiresAt,
		Currency:     ver.Currency,
		Active:       ver.Active && !expired,
		Expired:      expired,
	}
}

func presalesPreflightToDTO(wsID string, pf *presales.StorePreflight) uiprotocol.PresalesPreflightReportOut {
	if pf == nil {
		return uiprotocol.PresalesPreflightReportOut{}
	}
	return uiprotocol.PresalesPreflightReportOut{
		Schema:          pf.Schema,
		Subject:         pf.Subject,
		WorkspaceID:     wsID,
		Store:           pf.Store,
		Team:            pf.Team,
		Brands:          slices.Clone(pf.Brands),
		Revision:        pf.Revision,
		Source:          pf.Source,
		SourceDigest:    pf.SourceDigest,
		PreflightDigest: pf.PreflightDigest,
		CollectedAt:     pf.CollectedAt,
		ExpiresAt:       pf.ExpiresAt,
		Currency:        pf.Currency,
		ProductCount:    pf.ProductCount,
		GuideCount:      pf.GuideCount,
		UnknownPrice:    pf.UnknownPrice,
		UnknownStock:    pf.UnknownStock,
		OutOfStock:      pf.OutOfStock,
		OffSale:         pf.OffSale,
		DuplicateSKUs:   slices.Clone(pf.DuplicateSKUs),
		MissingGuides:   slices.Clone(pf.MissingGuides),
		MixedCurrency:   slices.Clone(pf.MixedCurrency),
		Warnings:        slices.Clone(pf.Warnings),
		Bytes:           pf.Bytes,
		Expired:         pf.Expired,
		AlreadyExists:   pf.AlreadyExists,
		Conflict:        pf.Conflict,
	}
}

// materialsOutFromRef 把实时核验后的 PresalesMaterialRef 转换为公开 DTO，不含任何本机路径。
func materialsOutFromRef(ref PresalesMaterialRef) uiprotocol.GoalsStartMaterialsOut {
	switch {
	case ref.Mode == uiprotocol.PresalesModeFormal && ref.Available && ref.FormalImported:
		gaps := slices.Clone(ref.Unresolved)
		return uiprotocol.GoalsStartMaterialsOut{
			Kind:           uiprotocol.GoalsStartMaterialsFormal,
			KindLabel:      "正式单店资料",
			Source:         ref.Source,
			Revision:       strconv.Itoa(ref.Revision),
			Synthetic:      false,
			FormalImported: true,
			Store:          ref.Store,
			Team:           ref.Team,
			Brands:         slices.Clone(ref.Brands),
			SourceDigest:   ref.SourceDigest,
			Currency:       ref.Currency,
			CollectedAt:    stamp(ref.CollectedAt),
			ExpiresAt:      stamp(ref.ExpiresAt),
			Gaps:           gaps,
		}
	case ref.Mode == uiprotocol.PresalesModeDemo && ref.Available && ref.Synthetic:
		return uiprotocol.GoalsStartMaterialsOut{
			Kind:           uiprotocol.GoalsStartMaterialsDemo,
			KindLabel:      "合成演示资料",
			Source:         builtins.SyntheticDemoSourceID,
			Revision:       uiprotocol.SuiteCustomerServiceRev,
			Synthetic:      true,
			FormalImported: false,
			Gaps:           slices.Clone(ref.Unresolved),
		}
	default:
		var gaps []string
		if strings.TrimSpace(ref.ProblemReason) != "" {
			gaps = append(gaps, ref.ProblemReason)
		}
		for _, item := range ref.Unresolved {
			if !slices.Contains(gaps, item) {
				gaps = append(gaps, item)
			}
		}
		if len(gaps) == 0 {
			gaps = []string{"未识别到已发布的正式单店资料，且未显式选择合成演示；不会生成草稿。"}
		}
		return uiprotocol.GoalsStartMaterialsOut{
			Kind:           uiprotocol.GoalsStartMaterialsNone,
			KindLabel:      "无可用资料",
			Source:         ref.Source,
			Synthetic:      false,
			FormalImported: false,
			Store:          ref.Store,
			Team:           ref.Team,
			Brands:         slices.Clone(ref.Brands),
			SourceDigest:   ref.SourceDigest,
			Currency:       ref.Currency,
			CollectedAt:    stamp(ref.CollectedAt),
			ExpiresAt:      stamp(ref.ExpiresAt),
			Gaps:           gaps,
		}
	}
}

func buildPresalesFormalUnresolved(store, team string) []string {
	return []string{
		"正式单店资料已接入，草稿仍需人工审核；系统不会发送消息、建单或收款。",
	}
}

func buildPresalesDemoUnresolved() []string {
	return []string{
		"当前为用户显式选择的合成演示资料（T61 正式单店导入可按店铺替换）；草稿只用于人工审核演练，不得作为真实对客资料。",
		"正式资料修订未启用，历史证据只对应合成演示修订。",
	}
}

// ResolvePresalesMaterialRef 实时重检当前工作空间的客服单店资料引用与未处理项（供 T62 与后台各入口复用）。
// 每次调用均从磁盘与资源服务实时核验，绝不缓存、绝不静默回退演示。
func (s *Service) ResolvePresalesMaterialRef(ctx context.Context) (PresalesMaterialRef, error) {
	if s == nil {
		return PresalesMaterialRef{
			Mode:          uiprotocol.PresalesModeNone,
			ProblemCode:   uiprotocol.PresalesProblemUnavailable,
			ProblemReason: "后台服务未初始化。",
		}, presales.ErrUnavailable
	}
	ref, _, err := s.resolvePresalesMaterialWithCatalog(ctx, nil, true)
	return ref, err
}

// PresalesMaterialsOut 返回当前工作空间实时核验后的公开资料摘要 DTO（供预览、开工与 T62 使用）。
func (s *Service) PresalesMaterialsOut(ctx context.Context) uiprotocol.GoalsStartMaterialsOut {
	ref, _ := s.ResolvePresalesMaterialRef(ctx)
	return materialsOutFromRef(ref)
}

// resolvePresalesMaterialWithCatalog 在可选共享 builtins.Catalog 上实时核验工作空间资料绑定。
// allowOpenBuiltins=false 时仅在 builtins-resources 已存在的情况下打开，保证 ui.capabilities.get 零磁盘初始化副作用。
func (s *Service) resolvePresalesMaterialWithCatalog(
	ctx context.Context,
	existingCat *builtins.Catalog,
	allowOpenBuiltins bool,
) (PresalesMaterialRef, *presales.StoreVersion, error) {
	wsID := s.boardWorkspaceID()
	subj := s.presalesSubject()
	base := PresalesMaterialRef{
		WorkspaceID: wsID,
		Subject:     subj,
		Mode:        uiprotocol.PresalesModeNone,
	}

	st, prob := s.loadPresalesStateReadOnly()
	if prob != nil {
		base.ProblemCode = uiprotocol.PresalesProblemCorrupted
		base.ProblemReason = prob.Message
		base.Unresolved = []string{"本地单店资料状态关系损坏，已阻止读取，绝不回退演示。"}
		return base, nil, presales.ErrUnavailable
	}

	switch st.Mode {
	case uiprotocol.PresalesModeDemo:
		base.Mode = uiprotocol.PresalesModeDemo
		base.Available = true
		base.FormalImported = false
		base.Synthetic = true
		base.Source = builtins.SyntheticDemoSourceID
		base.Unresolved = buildPresalesDemoUnresolved()
		return base, nil, nil

	case uiprotocol.PresalesModeFormal:
		base.Mode = uiprotocol.PresalesModeFormal
		base.Store = strings.TrimSpace(st.ActiveStore)
		base.Team = strings.TrimSpace(st.ActiveTeam)
		if base.Store == "" || base.Team == "" {
			base.ProblemCode = uiprotocol.PresalesProblemNotConfigured
			base.ProblemReason = "当前工作空间未绑定有效的正式单店店铺与团队，请先预检发布或显式选择有效店铺。"
			base.Unresolved = []string{"请先在单店资料管理（终端按 F2 进入，或网页工作台）完成资料目录预检并确认发布，或选择已发布的授权店铺。"}
			return base, nil, presales.ErrUnavailable
		}
		cat := existingCat
		var closeCat func() error
		if cat == nil {
			if !allowOpenBuiltins {
				if _, err := os.Stat(s.boardBuiltinsResourceDir()); errors.Is(err, fs.ErrNotExist) {
					base.ProblemCode = uiprotocol.PresalesProblemCorrupted
					base.ProblemReason = "已选正式单店资料的资源目录不存在，已阻止读取，绝不回退到演示资料。"
					base.Unresolved = []string{"请检查或重新导入发布正式单店资料。"}
					return base, nil, presales.ErrUnavailable
				}
			}
			opened, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), wsID)
			if err != nil {
				base.ProblemCode = uiprotocol.PresalesProblemUnavailable
				base.ProblemReason = "无法打开预置与单店共享资源库，已阻止读取，绝不回退到演示资料。"
				return base, nil, fmt.Errorf("%w: %v", presales.ErrUnavailable, err)
			}
			cat = opened
			closeCat = opened.Close
		}
		if closeCat != nil {
			defer func() { _ = closeCat() }()
		}
		return s.inspectFormalScopeWithCatalog(ctx, cat, base.Store, base.Team)

	default:
		base.Mode = uiprotocol.PresalesModeNone
		base.Available = false
		base.ProblemCode = uiprotocol.PresalesProblemNotConfigured
		base.ProblemReason = "当前工作空间尚未发布正式单店资料，也未显式选择合成演示演练；请先通过单店资料导入预检并确认发布，或由用户明确选择演示模式。"
		base.Unresolved = []string{
			"尚未发布单店正式商品与话术资料：请先在单店资料管理（终端按 F2 进入，或网页工作台）完成资料目录预检并确认发布。",
			"演示模式默认关闭；仅当用户在单店资料管理中显式确认演示演练后才可用，不会自动回退到模拟事实。",
		}
		return base, nil, nil
	}
}

func (s *Service) inspectFormalScopeWithCatalog(
	ctx context.Context,
	cat *builtins.Catalog,
	storeID, teamID string,
) (PresalesMaterialRef, *presales.StoreVersion, error) {
	wsID := s.boardWorkspaceID()
	ref := PresalesMaterialRef{
		WorkspaceID: wsID,
		Subject:     s.presalesSubject(),
		Mode:        uiprotocol.PresalesModeFormal,
		Store:       strings.TrimSpace(storeID),
		Team:        strings.TrimSpace(teamID),
	}
	storeSvc, err := s.openPresalesLocalStoreService(cat.Service(), nil)
	if err != nil {
		ref.ProblemCode = uiprotocol.PresalesProblemUnavailable
		ref.ProblemReason = "无法初始化单店资料读取服务，已阻止读取，绝不回退到演示资料。"
		return ref, nil, err
	}
	ver, err := storeSvc.Current(ctx, ref.Store, ref.Team)
	if err != nil {
		switch {
		case errors.Is(err, presales.ErrForbidden), errors.Is(err, resource.ErrForbidden), errors.Is(err, resource.ErrDisabled):
			ref.ProblemCode = uiprotocol.PresalesProblemRevoked
			ref.ProblemReason = "该店铺单店资料未发布、已被撤权或已停用，已停止读取，不会回退到演示资料。"
			ref.Unresolved = []string{"请重新确认授权或预检发布新的正式单店资料。"}
			if !errors.Is(err, presales.ErrForbidden) {
				err = fmt.Errorf("%w: %w", presales.ErrForbidden, err)
			}
		case errors.Is(err, presales.ErrStoreScope):
			ref.ProblemCode = uiprotocol.PresalesProblemUnavailable
			ref.ProblemReason = "店铺或团队标识不合法，无法读取正式单店资料。"
		default:
			ref.ProblemCode = uiprotocol.PresalesProblemCorrupted
			ref.ProblemReason = "已发布单店资料文件缺失、摘要校验失败或内容损坏，已阻止读取，不会回退到演示资料。"
			ref.Unresolved = []string{"请修复源目录后重新预检并发布新版本。"}
		}
		return ref, nil, err
	}

	ref.Brands = slices.Clone(ver.Brands)
	ref.Revision = ver.Revision
	ref.Source = ver.Source
	ref.SourceDigest = ver.SourceDigest
	ref.Currency = ver.Currency
	ref.CollectedAt = ver.CollectedAt
	ref.ExpiresAt = ver.ExpiresAt
	ref.styles = ver.Styles

	if !s.presalesNow().Before(ver.ExpiresAt) {
		ref.Available = false
		ref.FormalImported = false
		ref.ProblemCode = uiprotocol.PresalesProblemExpired
		ref.ProblemReason = "已发布单店资料已超过有效期，已停止使用，不会回退到演示资料；请重新采集预检并发布新版本。"
		ref.Unresolved = []string{"单店正式资料已过期，须重新预检并发布有效版本。"}
		return ref, ver, fmt.Errorf("%w: 店铺 %s 版本 %d 已过期", presales.ErrStoreExpired, ver.Store, ver.Revision)
	}

	ref.Available = true
	ref.FormalImported = true
	ref.Synthetic = false
	ref.Unresolved = buildPresalesFormalUnresolved(ver.Store, ver.Team)
	return ref, ver, nil
}

// OpenAuthorizedPresalesDeps 供 T62 与后台执行入口实时打开授权的客服套件依赖与当前工作空间资料引用。
// 绝不缓存、绝不静默回退演示；调用方须在结束后调用 closeFn()。
func (s *Service) OpenAuthorizedPresalesDeps(ctx context.Context) (presales.Deps, PresalesMaterialRef, func() error, error) {
	cat, deps, ref, err := s.openAuthorizedPresalesContext(ctx, "", "")
	if err != nil {
		return presales.Deps{}, ref, nil, err
	}
	return deps, ref, cat.Close, nil
}

// OpenAuthorizedPresalesDepsForScope 供 T62 按显式店铺与团队作用域实时打开授权的单店正式资料依赖；
// 若 storeID 与 teamID 均为空则沿用当前工作空间已选资料。绝不跨店、绝不回退演示。
func (s *Service) OpenAuthorizedPresalesDepsForScope(ctx context.Context, storeID, teamID string) (presales.Deps, PresalesMaterialRef, func() error, error) {
	storeID, teamID = strings.TrimSpace(storeID), strings.TrimSpace(teamID)
	if (storeID == "") != (teamID == "") {
		return presales.Deps{}, PresalesMaterialRef{}, nil, fmt.Errorf("%w: store 与 team 必须同时指定或同时留空", presales.ErrStoreScope)
	}
	cat, deps, ref, err := s.openAuthorizedPresalesContext(ctx, storeID, teamID)
	if err != nil {
		return presales.Deps{}, ref, nil, err
	}
	return deps, ref, cat.Close, nil
}

// openAuthorizedPresalesContext 实时打开预置客服套件与同工程有效资料依赖，返回 Catalog、Deps 与实时资料引用。
func (s *Service) openAuthorizedPresalesContext(
	ctx context.Context,
	overrideStore, overrideTeam string,
) (*builtins.Catalog, presales.Deps, PresalesMaterialRef, error) {
	if s == nil || s.isClosed() {
		return nil, presales.Deps{}, PresalesMaterialRef{}, fmt.Errorf("%w: 后台已关闭", presales.ErrUnavailable)
	}
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return nil, presales.Deps{}, PresalesMaterialRef{}, err
	}

	// 1. 先实时核验预置客服套件本身是否获授权且启用，确保套件撤权优先按 ErrForbidden 拦截。
	docs, err := cat.ListDocs(ctx, builtins.SuiteCustomerServiceID)
	if err != nil {
		_ = cat.Close()
		if (errors.Is(err, resource.ErrForbidden) || errors.Is(err, resource.ErrDisabled)) && !errors.Is(err, presales.ErrForbidden) {
			err = fmt.Errorf("%w: %w", presales.ErrForbidden, err)
		}
		return nil, presales.Deps{}, PresalesMaterialRef{}, err
	}
	if len(docs) == 0 {
		_ = cat.Close()
		return nil, presales.Deps{}, PresalesMaterialRef{}, fmt.Errorf("%w: %w: 套件 %s 未获授权或已停用",
			presales.ErrForbidden, resource.ErrForbidden, builtins.SuiteCustomerServiceID)
	}

	// 2. 实时核验目标单店资料（显式作用域或当前工作空间活动资料）。
	var (
		ref PresalesMaterialRef
		ver *presales.StoreVersion
	)
	if overrideStore != "" && overrideTeam != "" {
		ref, ver, err = s.inspectFormalScopeWithCatalog(ctx, cat, overrideStore, overrideTeam)
	} else {
		ref, ver, err = s.resolvePresalesMaterialWithCatalog(ctx, cat, true)
	}
	if err != nil {
		_ = cat.Close()
		return nil, presales.Deps{}, ref, err
	}

	switch ref.Mode {
	case uiprotocol.PresalesModeFormal:
		if !ref.Available || ver == nil {
			_ = cat.Close()
			return nil, presales.Deps{}, ref, fmt.Errorf("%w: 正式单店资料不可用，绝不回退演示", presales.ErrUnavailable)
		}
		storeSvc, err := s.openPresalesLocalStoreService(cat.Service(), nil)
		if err != nil {
			_ = cat.Close()
			return nil, presales.Deps{}, ref, err
		}
		ds, err := storeSvc.DataSource(ctx, ver.Store, ver.Team)
		if err != nil {
			_ = cat.Close()
			return nil, presales.Deps{}, ref, err
		}
		brandID := ""
		if len(ver.Brands) == 1 {
			brandID = ver.Brands[0]
		}
		deps, err := cat.PresalesWithOptions(ctx, builtins.PresalesOptions{
			StoreID: ver.Store,
			BrandID: brandID,
			TeamID:  ver.Team,
			Source:  ds,
			UseDemo: false,
			Now:     s.presalesNow,
		})
		if err != nil {
			_ = cat.Close()
			return nil, presales.Deps{}, ref, err
		}
		return cat, deps, ref, nil

	case uiprotocol.PresalesModeDemo:
		if !ref.Available || !ref.Synthetic {
			_ = cat.Close()
			return nil, presales.Deps{}, ref, fmt.Errorf("%w: 未显式启用演示模式", presales.ErrUnavailable)
		}
		deps, err := cat.PresalesWithOptions(ctx, builtins.PresalesOptions{
			UseDemo: true,
			Now:     s.presalesNow,
		})
		if err != nil {
			_ = cat.Close()
			return nil, presales.Deps{}, ref, err
		}
		return cat, deps, ref, nil

	default:
		_ = cat.Close()
		return nil, presales.Deps{}, ref, fmt.Errorf("%w: 当前工作空间未发布正式单店资料且未显式选择演示模式", presales.ErrUnavailable)
	}
}

func (s *Service) presalesCapabilities() uiprotocol.PresalesCapabilities {
	writable := s.presalesWritable()
	roots := s.presalesTrustedRoots()
	ref, _, _ := s.resolvePresalesMaterialWithCatalog(context.Background(), nil, false)
	caps := uiprotocol.PresalesCapabilities{
		Available:      ref.Available,
		Writable:       writable,
		Mode:           ref.Mode,
		FormalImported: ref.FormalImported,
		Synthetic:      ref.Synthetic,
		RootCount:      len(roots),
		Store:          ref.Store,
		Team:           ref.Team,
		Revision:       ref.Revision,
		ProblemCode:    ref.ProblemCode,
		Reason:         ref.ProblemReason,
	}
	if !writable && caps.Reason == "" {
		caps.Reason = "当前工作空间为只读模式，不能导入或变更单店资料。"
	}
	return caps
}

func (s *Service) checkPresalesStartMaterials(ctx context.Context) *uiprotocol.Problem {
	cat, _, _, err := s.openAuthorizedPresalesContext(ctx, "", "")
	if err != nil {
		return presalesRunProblem(ctx, err)
	}
	_ = cat.Close()
	return nil
}

// --- ui.presales.status / ui.presales.current / ui.presales.preflight ---

func (s *Service) presalesStatus(ctx context.Context, args uiprotocol.PresalesStatusArgs) (uiprotocol.PresalesStatusOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesStatusOut
	if args.ExpectedBackendInstanceID != "" {
		if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
			return out, prob
		}
	}
	if s.isClosed() {
		return out, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}

	ws := s.workspaceIdentity()
	ws.LegacyCandidates = nil
	out.Workspace = ws
	out.Subject = s.presalesSubject()
	out.Channel = clientChannelOf(ctx)
	out.Writable = s.presalesWritable()
	out.Roots = s.presalesRootDTOs()

	st, prob := s.loadPresalesStateReadOnly()
	if prob != nil {
		return out, prob
	}

	// 检查预置客服套件授权并按需实时重检已发布店铺（若尚无 builtins-resources 且无已知店铺与正式绑定，则只打开读取套件授权）。
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), ws.WorkspaceID)
	if err != nil {
		return out, mapError(ctx, err, "无法读取客服资料资源库。")
	}
	defer func() { _ = cat.Close() }()

	if docs, docErr := cat.ListDocs(ctx, builtins.SuiteCustomerServiceID); docErr == nil && len(docs) > 0 {
		out.SuiteAuthorized = true
	}

	ref, ver, _ := s.resolvePresalesMaterialWithCatalog(ctx, cat, true)
	now := s.presalesNow()
	out.Mode = ref.Mode
	out.Available = ref.Available && out.SuiteAuthorized
	out.FormalImported = ref.FormalImported
	out.Synthetic = ref.Synthetic
	out.ActiveStore = ref.Store
	out.ActiveTeam = ref.Team
	out.ProblemCode = ref.ProblemCode
	out.ProblemReason = ref.ProblemReason
	out.Unresolved = slices.Clone(ref.Unresolved)
	out.Materials = materialsOutFromRef(ref)
	if !out.SuiteAuthorized && out.ProblemReason == "" {
		out.ProblemCode = uiprotocol.PresalesProblemRevoked
		out.ProblemReason = "预置客服套件当前未获授权或已停用。"
	}
	if ver != nil {
		dto := presalesVersionToDTO(ver, now)
		out.Current = &dto
	}

	// 对本工作空间历史发布的每个 (store, team) 实时调用 LocalStoreService.Current 重检，绝不使用旧缓存。
	if len(st.KnownScopes) > 0 {
		if storeSvc, svcErr := s.openPresalesLocalStoreService(cat.Service(), nil); svcErr == nil {
			for _, sc := range st.KnownScopes {
				v, curErr := storeSvc.Current(ctx, sc.Store, sc.Team)
				if curErr != nil {
					continue
				}
				out.PublishedStores = append(out.PublishedStores, presalesVersionToDTO(v, now))
			}
		}
	}
	return out, nil
}

func (s *Service) presalesCurrent(ctx context.Context, args uiprotocol.PresalesCurrentArgs) (uiprotocol.PresalesCurrentOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesCurrentOut
	if args.ExpectedBackendInstanceID != "" {
		if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
			return out, prob
		}
	}
	if s.isClosed() {
		return out, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}

	store := strings.TrimSpace(args.Store)
	team := strings.TrimSpace(args.Team)
	if (store == "") != (team == "") {
		return out, problem(uiprotocol.CodeInvalidArgument, "查询指定单店版本时必须同时提供 store 与 team，或两者同时留空以查询当前活动店铺。", false)
	}
	if store != "" && !presalesStoreIDPattern.MatchString(store) {
		return out, problem(uiprotocol.CodeInvalidArgument, "店铺标识格式不合法。", false)
	}

	ws := s.workspaceIdentity()
	ws.LegacyCandidates = nil
	out.Workspace = ws
	out.Subject = s.presalesSubject()

	if store == "" {
		st, prob := s.loadPresalesStateReadOnly()
		if prob != nil {
			return out, prob
		}
		if st.Mode != uiprotocol.PresalesModeFormal || strings.TrimSpace(st.ActiveStore) == "" || strings.TrimSpace(st.ActiveTeam) == "" {
			return out, problem(uiprotocol.CodeNotFound, "当前工作空间尚未绑定已发布的正式单店资料（不会回退到演示资料）。", false)
		}
		store = strings.TrimSpace(st.ActiveStore)
		team = strings.TrimSpace(st.ActiveTeam)
	}

	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), ws.WorkspaceID)
	if err != nil {
		return out, mapError(ctx, err, "无法打开单店资料资源库。")
	}
	defer func() { _ = cat.Close() }()

	ref, ver, err := s.inspectFormalScopeWithCatalog(ctx, cat, store, team)
	if err != nil {
		return out, mapPresalesStoreProblem(ctx, err)
	}
	out.Version = presalesVersionToDTO(ver, s.presalesNow())
	out.Materials = materialsOutFromRef(ref)
	return out, nil
}

func (s *Service) presalesPreflight(ctx context.Context, args uiprotocol.PresalesPreflightArgs) (uiprotocol.PresalesPreflightOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesPreflightOut
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return out, prob
	}
	if prob := s.guardPresalesWritable(); prob != nil {
		return out, prob
	}

	ws := s.workspaceIdentity()
	ws.LegacyCandidates = nil
	if _, prob := validateExpectedWorkspaceID(args.ExpectedWorkspaceID, ws); prob != nil {
		return out, prob
	}
	realSubject := s.presalesSubject()
	if expSubj := strings.TrimSpace(args.ExpectedSubject); expSubj != "" && expSubj != realSubject {
		return out, problem(uiprotocol.CodeAccessDenied, "请求声明的主体与当前后台真实主体不一致，拒绝跨账号预检。", false)
	}

	root, subDir, targetAbs, prob := s.resolvePresalesSubDir(args.RootRef, args.SubDir)
	if prob != nil {
		return out, prob
	}

	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), ws.WorkspaceID)
	if err != nil {
		return out, mapError(ctx, err, "无法打开单店资料资源库。")
	}
	defer func() { _ = cat.Close() }()

	// 只传本次选定的单个受控根路径给 LocalStoreService，形成纵深防御，杜绝跨根逃逸。
	storeSvc, err := s.openPresalesLocalStoreService(cat.Service(), []string{root.absPath})
	if err != nil {
		return out, mapPresalesStoreProblem(ctx, err)
	}
	if docs, err := cat.ListDocs(ctx, builtins.SuiteCustomerServiceID); err != nil || len(docs) == 0 {
		return out, problem(uiprotocol.CodeAccessDenied, "请先核对当前客服套件授权。", false)
	}
	if args.InspectCandidate {
		if args.Store != "" || args.Team != "" || len(args.Brands) != 0 || args.Revision != 0 ||
			args.ExpectedSubject != realSubject || args.ExpectedWorkspaceID != ws.WorkspaceID {
			return out, problem(uiprotocol.CodeInvalidArgument, "候选预检需要核对当前主体与工作空间，不能同时指定手填范围。", false)
		}
		candidate, err := storeSvc.CandidateScope(ctx, targetAbs)
		if err != nil {
			return out, mapPresalesStoreProblem(ctx, err)
		}
		// 首次导入沿用管理员的显式发布确认。已有门店不得借新目录扩大团队或品牌范围。
		state, prob := s.loadPresalesStateReadOnly()
		if prob != nil {
			return out, prob
		}
		for _, known := range state.KnownScopes {
			if known.Store != candidate.Store {
				continue
			}
			current, err := storeSvc.Current(ctx, known.Store, known.Team)
			if err != nil || current.Team != candidate.Team ||
				!slices.Equal(cleanPresalesStrings(current.Brands), cleanPresalesStrings(candidate.Brands)) {
				return out, problem(uiprotocol.CodeAccessDenied, "该店团队或品牌与现行授权不符，请核对资料和授权后重试。", false)
			}
		}
		args.Store, args.Team, args.Brands, args.Revision = candidate.Store, candidate.Team, candidate.Brands, candidate.Revision
	}
	store := strings.TrimSpace(args.Store)
	team := strings.TrimSpace(args.Team)
	brands := cleanPresalesStrings(args.Brands)
	if !presalesStoreIDPattern.MatchString(store) {
		return out, problem(uiprotocol.CodeInvalidArgument, "店铺标识（store）必填且格式必须合法。", false)
	}
	if team == "" || len(team) > 128 || strings.Contains(team, "..") || strings.ContainsAny(team, `/\`) {
		return out, problem(uiprotocol.CodeInvalidArgument, "团队标识（team）必填且格式必须合法。", false)
	}
	if len(brands) == 0 {
		return out, problem(uiprotocol.CodeInvalidArgument, "必须至少绑定一个品牌（brands）。", false)
	}
	if args.Revision < 0 {
		return out, problem(uiprotocol.CodeInvalidArgument, "revision 不能为负数。", false)
	}

	report, err := storeSvc.Preflight(ctx, presales.StorePreflightRequest{
		Dir:      targetAbs,
		Subject:  realSubject,
		Store:    store,
		Team:     team,
		Brands:   brands,
		Revision: args.Revision,
	})
	if err != nil {
		return out, mapPresalesStoreProblem(ctx, err)
	}

	out.Workspace = ws
	out.Subject = realSubject
	out.Channel = clientChannelOf(ctx)
	out.RootRef = root.ref
	out.SubDir = subDir
	out.Preflight = presalesPreflightToDTO(ws.WorkspaceID, report)
	return out, nil
}

// --- ui.presales.publish / ui.presales.revoke / ui.presales.select ---

func (s *Service) guardPresalesWriteHeader(
	ctx context.Context,
	cmdID, expInstID, expWSID, expSubject string,
	confirmed bool,
) (uiprotocol.WorkspaceIdentityOut, string, *uiprotocol.Problem) {
	var zero uiprotocol.WorkspaceIdentityOut
	if prob := s.guardPresalesUserChannel(ctx); prob != nil {
		return zero, "", prob
	}
	if prob := guardInstance(s.instanceID, expInstID); prob != nil {
		return zero, "", prob
	}
	if !confirmed {
		return zero, "", problem(uiprotocol.CodeConsentRequired, "尚未取得用户明确确认，未执行单店资料变更。", false)
	}
	if !taskCommandPattern.MatchString(cmdID) {
		return zero, "", problem(uiprotocol.CodeInvalidArgument, "command_id 必须是 1 到 64 字节的字母、数字、. _ : -，且以字母或数字开头。", false)
	}
	if prob := s.guardPresalesWritable(); prob != nil {
		return zero, "", prob
	}
	ws := s.workspaceIdentity()
	ws.LegacyCandidates = nil
	if strings.TrimSpace(expWSID) == "" {
		return zero, "", problem(uiprotocol.CodeInvalidArgument, "必须显式确认目标工作区标识（expected_workspace_id）。", false)
	}
	if _, prob := validateExpectedWorkspaceID(expWSID, ws); prob != nil {
		return zero, "", prob
	}
	realSubject := s.presalesSubject()
	trimmedSubj := strings.TrimSpace(expSubject)
	if trimmedSubj == "" {
		return zero, "", problem(uiprotocol.CodeInvalidArgument, "必须显式确认真实操作主体（expected_subject）。", false)
	}
	if trimmedSubj != realSubject {
		return zero, "", problem(uiprotocol.CodeAccessDenied, "确认的主体与当前后台真实主体不一致，拒绝跨账号操作。", false)
	}
	return ws, realSubject, nil
}

func validatePresalesTeamToken(team string) bool {
	if team == "" || len(team) > 128 || strings.Contains(team, "..") || strings.ContainsAny(team, `/\`) {
		return false
	}
	for _, r := range team {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func buildPublishOutFromReceipt(ws uiprotocol.WorkspaceIdentityOut, rec presalesCommandReceipt, now time.Time, replayed bool) uiprotocol.PresalesPublishOut {
	ver := presalesVersionToDTO(&presales.StoreVersion{
		Store:        rec.Store,
		Revision:     rec.Revision,
		Source:       rec.Source,
		SourceDigest: rec.SourceDigest,
		Team:         rec.Team,
		Brands:       slices.Clone(rec.Brands),
		CollectedAt:  rec.CollectedAt,
		ExpiresAt:    rec.ExpiresAt,
		Currency:     rec.Currency,
		Active:       true,
	}, now)
	var mat uiprotocol.GoalsStartMaterialsOut
	if rec.Materials != nil {
		mat = *rec.Materials
		mat.Brands = slices.Clone(mat.Brands)
		mat.Gaps = slices.Clone(mat.Gaps)
	}
	return uiprotocol.PresalesPublishOut{
		CommandID: rec.CommandID,
		Replayed:  replayed,
		Workspace: ws,
		Subject:   rec.Subject,
		Channel:   rec.Channel,
		RootRef:   rec.RootRef,
		SubDir:    rec.SubDir,
		Version:   ver,
		Materials: mat,
	}
}

func buildRevokeOutFromReceipt(ws uiprotocol.WorkspaceIdentityOut, rec presalesCommandReceipt, replayed bool) uiprotocol.PresalesRevokeOut {
	return uiprotocol.PresalesRevokeOut{
		CommandID:       rec.CommandID,
		Replayed:        replayed,
		Workspace:       ws,
		Subject:         rec.Subject,
		Channel:         rec.Channel,
		Store:           rec.Store,
		Team:            rec.Team,
		RevokedRevision: rec.Revision,
		SourceDigest:    rec.SourceDigest,
		RevokeStoreWide: rec.RevokeStoreWide,
		Revoked:         true,
		ActiveAffected:  rec.ActiveAffected,
	}
}

func buildSelectOutFromReceipt(ws uiprotocol.WorkspaceIdentityOut, rec presalesCommandReceipt, now time.Time, replayed bool) uiprotocol.PresalesSelectOut {
	var verPtr *uiprotocol.PresalesStoreVersionOut
	if rec.Mode == uiprotocol.PresalesModeFormal && rec.Store != "" && rec.Revision > 0 {
		v := presalesVersionToDTO(&presales.StoreVersion{
			Store:        rec.Store,
			Revision:     rec.Revision,
			Source:       rec.Source,
			SourceDigest: rec.SourceDigest,
			Team:         rec.Team,
			Brands:       slices.Clone(rec.Brands),
			CollectedAt:  rec.CollectedAt,
			ExpiresAt:    rec.ExpiresAt,
			Currency:     rec.Currency,
			Active:       true,
		}, now)
		verPtr = &v
	}
	var mat uiprotocol.GoalsStartMaterialsOut
	if rec.Materials != nil {
		mat = *rec.Materials
		mat.Brands = slices.Clone(mat.Brands)
		mat.Gaps = slices.Clone(mat.Gaps)
	}
	return uiprotocol.PresalesSelectOut{
		CommandID: rec.CommandID,
		Replayed:  replayed,
		Workspace: ws,
		Subject:   rec.Subject,
		Channel:   rec.Channel,
		Mode:      rec.Mode,
		Available: rec.Mode == uiprotocol.PresalesModeFormal || rec.Mode == uiprotocol.PresalesModeDemo,
		Synthetic: rec.Mode == uiprotocol.PresalesModeDemo,
		Version:   verPtr,
		Materials: mat,
	}
}

// presalesPublish 处理 ui.presales.publish：显式核对真实主体、工作区、店铺、团队、品牌、版本与预检摘要后，
// 原子发布至共享资源服务并更新活动绑定；失败绝不改变上一有效版本；支持按原 command_id 丢回执复核。
func (s *Service) presalesPublish(ctx context.Context, args uiprotocol.PresalesPublishArgs) (uiprotocol.PresalesPublishOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesPublishOut
	ws, realSubject, prob := s.guardPresalesWriteHeader(
		ctx, args.CommandID, args.ExpectedBackendInstanceID, args.ExpectedWorkspaceID, args.ExpectedSubject, args.Confirmed,
	)
	if prob != nil {
		return out, prob
	}

	rootRef := strings.TrimSpace(args.RootRef)
	if rootRef == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "必须明确指定受控资料根目录引用（root_ref）。", false)
	}
	subDir, prob := cleanPresalesSubDir(args.SubDir)
	if prob != nil {
		return out, prob
	}
	store := strings.TrimSpace(args.Store)
	team := strings.TrimSpace(args.Team)
	brands := cleanPresalesStrings(args.Brands)
	sourceDigest := strings.TrimSpace(args.SourceDigest)
	preflightDigest := strings.TrimSpace(args.PreflightDigest)
	if !presalesStoreIDPattern.MatchString(store) {
		return out, problem(uiprotocol.CodeInvalidArgument, "店铺标识（store）必填且格式必须合法。", false)
	}
	if !validatePresalesTeamToken(team) {
		return out, problem(uiprotocol.CodeInvalidArgument, "团队标识（team）必填且格式必须合法。", false)
	}
	if len(brands) == 0 {
		return out, problem(uiprotocol.CodeInvalidArgument, "发布必须显式确认至少一个品牌（brands）。", false)
	}
	if args.Revision <= 0 {
		return out, problem(uiprotocol.CodeInvalidArgument, "发布必须显式确认正整数版本号（revision）。", false)
	}
	if sourceDigest == "" || preflightDigest == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "发布必须显式确认预检源摘要（source_digest）与预检令牌（preflight_digest）。", false)
	}

	reqHash, err := hashPresalesRequest(struct {
		Action          string   `json:"action"`
		WorkspaceID     string   `json:"workspace_id"`
		Subject         string   `json:"subject"`
		RootRef         string   `json:"root_ref"`
		SubDir          string   `json:"sub_dir"`
		Store           string   `json:"store"`
		Team            string   `json:"team"`
		Brands          []string `json:"brands"`
		Revision        int      `json:"revision"`
		SourceDigest    string   `json:"source_digest"`
		PreflightDigest string   `json:"preflight_digest"`
	}{
		Action:          "publish",
		WorkspaceID:     ws.WorkspaceID,
		Subject:         realSubject,
		RootRef:         rootRef,
		SubDir:          subDir,
		Store:           store,
		Team:            team,
		Brands:          brands,
		Revision:        args.Revision,
		SourceDigest:    sourceDigest,
		PreflightDigest: preflightDigest,
	})
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "计算发布请求指纹失败。", false)
	}

	unlock := presalesWriteLocks.lock(ws.WorkspaceID)
	defer unlock()

	if err := ctx.Err(); err != nil {
		return out, mapError(ctx, err, "请求已取消。")
	}

	st, prob := s.loadPresalesStateReadOnly()
	if prob != nil {
		return out, prob
	}
	existingRec, hasRec := st.Receipts[args.CommandID]
	if hasRec {
		if existingRec.Action != "publish" || existingRec.RequestHash != reqHash ||
			existingRec.WorkspaceID != ws.WorkspaceID || existingRec.Subject != realSubject {
			return out, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同的单店资料操作或参数，未执行任何变更，请更换新的 command_id。", false)
		}
		if existingRec.Completed {
			return buildPublishOutFromReceipt(ws, existingRec, s.presalesNow(), true), nil
		}
	}

	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), ws.WorkspaceID)
	if err != nil {
		return out, mapError(ctx, err, "无法打开单店资料资源库。")
	}
	defer func() { _ = cat.Close() }()

	// 中断恢复分支：若此前已落盘待决回执且底层资源库已完成同一版本+摘要的发布，直接收口复核而不依赖原目录仍在场。
	if hasRec && !existingRec.Completed {
		roStoreSvc, svcErr := s.openPresalesLocalStoreService(cat.Service(), nil)
		if svcErr == nil {
			if cur, curErr := roStoreSvc.Current(ctx, store, team); curErr == nil &&
				cur.Revision == args.Revision && cur.SourceDigest == sourceDigest {
				ref, _, _ := s.inspectFormalScopeWithCatalog(ctx, cat, cur.Store, cur.Team)
				mat := materialsOutFromRef(ref)
				completed := presalesCommandReceipt{
					CommandID:       args.CommandID,
					Action:          "publish",
					RequestHash:     reqHash,
					WorkspaceID:     ws.WorkspaceID,
					Subject:         realSubject,
					Channel:         existingRec.Channel,
					Completed:       true,
					RootRef:         rootRef,
					SubDir:          subDir,
					Mode:            uiprotocol.PresalesModeFormal,
					Store:           cur.Store,
					Team:            cur.Team,
					Brands:          slices.Clone(cur.Brands),
					Revision:        cur.Revision,
					Source:          cur.Source,
					SourceDigest:    cur.SourceDigest,
					PreflightDigest: preflightDigest,
					Currency:        cur.Currency,
					CollectedAt:     cur.CollectedAt,
					ExpiresAt:       cur.ExpiresAt,
					UpdatedAt:       s.presalesNow().UTC(),
					Materials:       &mat,
				}
				if _, prob := s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
					state.Mode = uiprotocol.PresalesModeFormal
					state.ActiveStore = cur.Store
					state.ActiveTeam = cur.Team
					state.KnownScopes = addKnownPresalesScope(state.KnownScopes, cur.Store, cur.Team)
					state.UpdatedAt = completed.UpdatedAt
					state.Receipts[args.CommandID] = completed
					return nil
				}); prob != nil {
					return out, prob
				}
				return buildPublishOutFromReceipt(ws, completed, s.presalesNow(), true), nil
			}
		}
	}

	if docs, err := cat.ListDocs(ctx, builtins.SuiteCustomerServiceID); err != nil || len(docs) == 0 {
		return out, problem(uiprotocol.CodeAccessDenied, "请先核对当前客服套件授权。", false)
	}
	root, resolvedSubDir, targetAbs, prob := s.resolvePresalesSubDir(rootRef, subDir)
	if prob != nil {
		return out, prob
	}
	storeSvc, err := s.openPresalesLocalStoreService(cat.Service(), []string{root.absPath})
	if err != nil {
		return out, mapPresalesStoreProblem(ctx, err)
	}

	pfReq := presales.StorePreflightRequest{
		Dir:      targetAbs,
		Subject:  realSubject,
		Store:    store,
		Team:     team,
		Brands:   brands,
		Revision: args.Revision,
	}
	pubReq := presales.StorePublishRequest{
		StorePreflightRequest: pfReq,
		SourceDigest:          sourceDigest,
		PreflightDigest:       preflightDigest,
	}

	// 写入任何待决回执前，先执行无副作用二次预检、预检令牌与版本冲突校验，确保失败不留任何状态脏数据。
	report, err := storeSvc.Preflight(ctx, pfReq)
	if err != nil {
		return out, mapPresalesStoreProblem(ctx, err)
	}
	if err := presales.VerifyStorePreflight(pubReq, report); err != nil {
		return out, mapPresalesStoreProblem(ctx, err)
	}
	if report.Conflict {
		return out, mapPresalesStoreProblem(ctx, resource.ErrRevisionConflict)
	}
	if report.Expired {
		return out, mapPresalesStoreProblem(ctx, presales.ErrStoreExpired)
	}

	channel := clientChannelOf(ctx)
	pending := presalesCommandReceipt{
		CommandID:       args.CommandID,
		Action:          "publish",
		RequestHash:     reqHash,
		WorkspaceID:     ws.WorkspaceID,
		Subject:         realSubject,
		Channel:         channel,
		Completed:       false,
		RootRef:         root.ref,
		SubDir:          resolvedSubDir,
		Mode:            uiprotocol.PresalesModeFormal,
		Store:           store,
		Team:            team,
		Brands:          slices.Clone(brands),
		Revision:        args.Revision,
		SourceDigest:    sourceDigest,
		PreflightDigest: preflightDigest,
		UpdatedAt:       s.presalesNow().UTC(),
	}
	if _, prob := s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
		state.Receipts[args.CommandID] = pending
		return nil
	}); prob != nil {
		return out, prob
	}

	ver, err := storeSvc.Publish(ctx, pubReq)
	// Activation can precede a later failure in the publish path. Check what
	// actually remains authorized before returning or recording the receipt.
	s.recheckPublishedPresalesOpenings(store, storeSvc)
	if err != nil {
		_, _ = s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
			if r, ok := state.Receipts[args.CommandID]; ok && !r.Completed && r.RequestHash == reqHash {
				delete(state.Receipts, args.CommandID)
			}
			return nil
		})
		return out, mapPresalesStoreProblem(ctx, err)
	}

	if hook := getTestPresalesWriteHook(); hook != nil && hook.afterPublishBeforeReceipt != nil {
		if hookErr := hook.afterPublishBeforeReceipt(args.CommandID, ver.Store, ver.Team, ver.Revision); hookErr != nil {
			return out, mapError(ctx, hookErr, "发布后在落盘确认回执前中断，请用原 command_id 重试复核。")
		}
	}

	ref, _, _ := s.inspectFormalScopeWithCatalog(ctx, cat, ver.Store, ver.Team)
	mat := materialsOutFromRef(ref)
	completed := presalesCommandReceipt{
		CommandID:       args.CommandID,
		Action:          "publish",
		RequestHash:     reqHash,
		WorkspaceID:     ws.WorkspaceID,
		Subject:         realSubject,
		Channel:         channel,
		Completed:       true,
		RootRef:         root.ref,
		SubDir:          resolvedSubDir,
		Mode:            uiprotocol.PresalesModeFormal,
		Store:           ver.Store,
		Team:            ver.Team,
		Brands:          slices.Clone(ver.Brands),
		Revision:        ver.Revision,
		Source:          ver.Source,
		SourceDigest:    ver.SourceDigest,
		PreflightDigest: preflightDigest,
		Currency:        ver.Currency,
		CollectedAt:     ver.CollectedAt,
		ExpiresAt:       ver.ExpiresAt,
		UpdatedAt:       s.presalesNow().UTC(),
		Materials:       &mat,
	}
	if _, prob := s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
		state.Mode = uiprotocol.PresalesModeFormal
		state.ActiveStore = ver.Store
		state.ActiveTeam = ver.Team
		state.KnownScopes = addKnownPresalesScope(state.KnownScopes, ver.Store, ver.Team)
		state.UpdatedAt = completed.UpdatedAt
		state.Receipts[args.CommandID] = completed
		return nil
	}); prob != nil {
		return out, prob
	}
	return buildPublishOutFromReceipt(ws, completed, s.presalesNow(), false), nil
}

// presalesRevoke 处理 ui.presales.revoke：显式核对真实主体、工作区、店铺、团队、当前生效版本与摘要后立即撤权；
// 绝不回退演示、重启不恢复；支持按原 command_id 丢回执复核。
func (s *Service) presalesRevoke(ctx context.Context, args uiprotocol.PresalesRevokeArgs) (uiprotocol.PresalesRevokeOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesRevokeOut
	ws, realSubject, prob := s.guardPresalesWriteHeader(
		ctx, args.CommandID, args.ExpectedBackendInstanceID, args.ExpectedWorkspaceID, args.ExpectedSubject, args.Confirmed,
	)
	if prob != nil {
		return out, prob
	}

	store := strings.TrimSpace(args.Store)
	team := strings.TrimSpace(args.Team)
	expDigest := strings.TrimSpace(args.ExpectedSourceDigest)
	if !presalesStoreIDPattern.MatchString(store) {
		return out, problem(uiprotocol.CodeInvalidArgument, "撤权必须显式确认合法的店铺标识（store）。", false)
	}
	if !validatePresalesTeamToken(team) {
		return out, problem(uiprotocol.CodeInvalidArgument, "撤权必须显式确认合法的团队标识（team）。", false)
	}
	if args.ExpectedRevision <= 0 {
		return out, problem(uiprotocol.CodeInvalidArgument, "撤权必须显式确认当前生效版本号（expected_revision）。", false)
	}
	if expDigest == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "撤权必须显式确认当前生效资料源摘要（expected_source_digest）。", false)
	}

	reqHash, err := hashPresalesRequest(struct {
		Action               string `json:"action"`
		WorkspaceID          string `json:"workspace_id"`
		Subject              string `json:"subject"`
		Store                string `json:"store"`
		Team                 string `json:"team"`
		ExpectedRevision     int    `json:"expected_revision"`
		ExpectedSourceDigest string `json:"expected_source_digest"`
		RevokeStoreWide      bool   `json:"revoke_store_wide,omitempty"`
	}{
		Action:               "revoke",
		WorkspaceID:          ws.WorkspaceID,
		Subject:              realSubject,
		Store:                store,
		Team:                 team,
		ExpectedRevision:     args.ExpectedRevision,
		ExpectedSourceDigest: expDigest,
		RevokeStoreWide:      args.RevokeStoreWide,
	})
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "计算撤权请求指纹失败。", false)
	}

	unlock := presalesWriteLocks.lock(ws.WorkspaceID)
	defer unlock()

	if err := ctx.Err(); err != nil {
		return out, mapError(ctx, err, "请求已取消。")
	}

	st, prob := s.loadPresalesStateReadOnly()
	if prob != nil {
		return out, prob
	}
	existingRec, hasRec := st.Receipts[args.CommandID]
	if hasRec {
		if existingRec.Action != "revoke" || existingRec.RequestHash != reqHash ||
			existingRec.WorkspaceID != ws.WorkspaceID || existingRec.Subject != realSubject {
			return out, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同的单店资料操作或参数，未执行任何变更，请更换新的 command_id。", false)
		}
		if existingRec.Completed {
			// 旧完成撤权回执回放：此前版本可能已撤权但未持久撤回遗留待审草稿。
			// 这里只补撤回该回执完成时刻之前已存在、或仍绑定被撤权版本来源的最新草稿；
			// 重新授权后新建的版本一律跳过，绝不借旧命令撤回后来版本。
			cutoff := existingRec.UpdatedAt
			if err := s.persistPresalesRevokeWithdrawalsWithScope(presalesRevokeWithdrawalScope{
				cmdID:           args.CommandID,
				store:           existingRec.Store,
				team:            existingRec.Team,
				revokeStoreWide: existingRec.RevokeStoreWide,
				replayCutoff:    &cutoff,
				allowPostCutoffSource: !existingRec.RevokeStoreWide &&
					s.presalesStoreStillUnauthorized(ctx, ws.WorkspaceID, existingRec.Store, existingRec.Team),
				revokedRevision: existingRec.Revision,
				revokedDigest:   existingRec.SourceDigest,
			}); err != nil {
				return out, problem(uiprotocol.CodeInternal, "单店资料撤权回执复核时撤回遗留客服草稿失败；请用原 command_id 重试。", false)
			}
			return buildRevokeOutFromReceipt(ws, existingRec, true), nil
		}
	}

	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), ws.WorkspaceID)
	if err != nil {
		return out, mapError(ctx, err, "无法打开单店资料资源库。")
	}
	defer func() { _ = cat.Close() }()

	storeSvc, err := s.openPresalesLocalStoreService(cat.Service(), nil)
	if err != nil {
		return out, mapPresalesStoreProblem(ctx, err)
	}

	// 中断恢复分支：若待决回执表明此前已进入撤权且底层已无访问权，直接收口确认回执。
	if hasRec && !existingRec.Completed {
		if _, curErr := storeSvc.Current(ctx, store, team); errors.Is(curErr, presales.ErrForbidden) {
			if args.RevokeStoreWide {
				if storeSvc.Revoke(ctx, store, "") == nil {
					s.revokePresalesOpenings(store, "")
				}
			}
			// 中断恢复同样必须完成持久撤回：撤权已生效，绑定该店铺/团队的最新待审草稿不得继续沿用。
			if err := s.persistPresalesRevokeWithdrawals(args.CommandID, store, team, args.RevokeStoreWide); err != nil {
				return out, problem(uiprotocol.CodeInternal, "单店资料已撤权，但撤回关联客服草稿失败；请用原 command_id 重试。", false)
			}
			activeAffected := st.Mode == uiprotocol.PresalesModeFormal && st.ActiveStore == store &&
				(args.RevokeStoreWide || st.ActiveTeam == team)
			completed := presalesCommandReceipt{
				CommandID:       args.CommandID,
				Action:          "revoke",
				RequestHash:     reqHash,
				WorkspaceID:     ws.WorkspaceID,
				Subject:         realSubject,
				Channel:         existingRec.Channel,
				Completed:       true,
				Store:           store,
				Team:            team,
				Revision:        args.ExpectedRevision,
				SourceDigest:    expDigest,
				RevokeStoreWide: args.RevokeStoreWide,
				ActiveAffected:  activeAffected,
				UpdatedAt:       s.presalesNow().UTC(),
			}
			if _, prob := s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
				state.UpdatedAt = completed.UpdatedAt
				state.Receipts[args.CommandID] = completed
				return nil
			}); prob != nil {
				return out, prob
			}
			return buildRevokeOutFromReceipt(ws, completed, true), nil
		}
	}

	// 实时核对当前生效版本与摘要，防盲撤或版本漂移。
	cur, err := storeSvc.Current(ctx, store, team)
	if err != nil {
		return out, mapPresalesStoreProblem(ctx, err)
	}
	if cur.Revision != args.ExpectedRevision || cur.SourceDigest != expDigest {
		return out, problem(uiprotocol.CodeRevisionMismatch, "当前生效单店资料的版本或摘要与确认内容不一致，未执行撤权，请刷新后重新确认。", false)
	}

	channel := clientChannelOf(ctx)
	pending := presalesCommandReceipt{
		CommandID:       args.CommandID,
		Action:          "revoke",
		RequestHash:     reqHash,
		WorkspaceID:     ws.WorkspaceID,
		Subject:         realSubject,
		Channel:         channel,
		Completed:       false,
		Store:           store,
		Team:            team,
		Revision:        args.ExpectedRevision,
		SourceDigest:    expDigest,
		RevokeStoreWide: args.RevokeStoreWide,
		UpdatedAt:       s.presalesNow().UTC(),
	}
	if _, prob := s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
		state.Receipts[args.CommandID] = pending
		return nil
	}); prob != nil {
		return out, prob
	}

	if err := storeSvc.Revoke(ctx, store, team); err != nil {
		_, _ = s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
			if r, ok := state.Receipts[args.CommandID]; ok && !r.Completed && r.RequestHash == reqHash {
				delete(state.Receipts, args.CommandID)
			}
			return nil
		})
		return out, mapPresalesStoreProblem(ctx, err)
	}
	s.revokePresalesOpenings(store, team)
	if args.RevokeStoreWide {
		if err := storeSvc.Revoke(ctx, store, ""); err != nil {
			return out, mapPresalesStoreProblem(ctx, err)
		}
		s.revokePresalesOpenings(store, "")
	}

	// 显式撤权是唯一允许持久撤回关联客服草稿的写路径；只读复核与看板读取绝不改写原交付。
	if err := s.persistPresalesRevokeWithdrawals(args.CommandID, store, team, args.RevokeStoreWide); err != nil {
		return out, problem(uiprotocol.CodeInternal, "单店资料已撤权，但撤回关联客服草稿失败；请用原 command_id 重试。", false)
	}

	if hook := getTestPresalesWriteHook(); hook != nil && hook.afterRevokeBeforeReceipt != nil {
		if hookErr := hook.afterRevokeBeforeReceipt(args.CommandID, store, team, args.ExpectedRevision); hookErr != nil {
			return out, mapError(ctx, hookErr, "撤权后在落盘确认回执前中断，请用原 command_id 重试复核。")
		}
	}

	var completed presalesCommandReceipt
	if _, prob := s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
		activeAffected := state.Mode == uiprotocol.PresalesModeFormal && state.ActiveStore == store &&
			(args.RevokeStoreWide || state.ActiveTeam == team)
		// 保持 Mode=formal 指向已撤权的店铺，绝不静默回退到演示或其他店铺。
		completed = presalesCommandReceipt{
			CommandID:       args.CommandID,
			Action:          "revoke",
			RequestHash:     reqHash,
			WorkspaceID:     ws.WorkspaceID,
			Subject:         realSubject,
			Channel:         channel,
			Completed:       true,
			Store:           store,
			Team:            team,
			Revision:        args.ExpectedRevision,
			SourceDigest:    expDigest,
			RevokeStoreWide: args.RevokeStoreWide,
			ActiveAffected:  activeAffected,
			UpdatedAt:       s.presalesNow().UTC(),
		}
		state.UpdatedAt = completed.UpdatedAt
		state.Receipts[args.CommandID] = completed
		return nil
	}); prob != nil {
		return out, prob
	}
	return buildRevokeOutFromReceipt(ws, completed, false), nil
}

// presalesRevokeWithdrawalScope 描述一次显式撤权需要持久撤回的不可变来源范围。
// 候选草稿只按交付自身记录的真实类型与 presales_manifest 中的不可变 store/team/source
// 归属判定，绝不依赖目标当前套件绑定（套件可被清空或更换），也绝不撤回其他店铺、团队或更早版本。
type presalesRevokeWithdrawalScope struct {
	cmdID           string
	store           string
	team            string
	revokeStoreWide bool
	// replayCutoff 仅用于旧完成撤权回执的回放：只处理该时刻之前已存在，或仍绑定
	// 被撤权版本来源（source_revision/source_digest 与回执一致）的最新草稿，
	// 绝不撤回重新授权后新建的版本。
	replayCutoff *time.Time
	// allowPostCutoffSource 仅在店铺当前仍处于撤权/无权状态时启用，
	// 用于补偿“截止时间之后才落库、但仍来自被撤权版本”的并发记录；
	// 一旦店铺已重新授权，即使版本来源相同也不得撤回截止时间之后的新版本。
	allowPostCutoffSource bool
	revokedRevision       int
	revokedDigest         string
}

// allows 判定最新草稿是否属于本次撤回范围。普通撤权没有时间截止；
// 旧回执回放时优先按创建时间截断，并用不可变版本来源兜底并发时序。
func (scope presalesRevokeWithdrawalScope) allows(d goalbook.Delivery, manifest presalesDeliveryManifestView) bool {
	if scope.replayCutoff == nil {
		return true
	}
	if !d.CreatedAt.After(*scope.replayCutoff) {
		return true
	}
	if !scope.allowPostCutoffSource {
		return false
	}
	rev := strings.TrimSpace(manifest.SourceRevision)
	digest := strings.TrimSpace(manifest.SourceDigest)
	if rev == "" || digest == "" || scope.revokedRevision <= 0 || strings.TrimSpace(scope.revokedDigest) == "" {
		return false
	}
	return rev == strconv.Itoa(scope.revokedRevision) && digest == strings.TrimSpace(scope.revokedDigest)
}

// presalesStoreStillUnauthorized 只读判断店铺当前是否仍处于撤权/无权状态。
// 仅用于旧完成撤权回执回放时决定是否补偿截止时间之后、但仍来自被撤权版本的并发记录；
// 任何读取失败都按“未确认仍无权”处理，绝不因此扩大撤回范围。
func (s *Service) presalesStoreStillUnauthorized(ctx context.Context, wsID, store, team string) bool {
	if s == nil || strings.TrimSpace(store) == "" || strings.TrimSpace(team) == "" {
		return false
	}
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), wsID)
	if err != nil {
		return false
	}
	defer func() { _ = cat.Close() }()
	storeSvc, err := s.openPresalesLocalStoreService(cat.Service(), nil)
	if err != nil {
		return false
	}
	_, curErr := storeSvc.Current(ctx, store, team)
	return errors.Is(curErr, presales.ErrForbidden)
}

// persistPresalesRevokeWithdrawals 在显式撤权成功后，将所有绑定被撤权店铺/团队的最新待审客服草稿持久撤回。
// 该函数只允许由 presales.revoke 这一明确写操作调用；只读复核、看板读取与自动同步绝不调用它，
// 因此不会为了让旧确认失效而“不实推进修订”。撤回原因写入独立 WithdrawnReason，绝不覆盖 SourceNote。
func (s *Service) persistPresalesRevokeWithdrawals(cmdID, store, team string, revokeStoreWide bool) error {
	return s.persistPresalesRevokeWithdrawalsWithScope(presalesRevokeWithdrawalScope{
		cmdID:           cmdID,
		store:           store,
		team:            team,
		revokeStoreWide: revokeStoreWide,
	})
}

// persistPresalesRevokeWithdrawalsWithScope 按不可变交付来源扫描并撤回最新待审客服草稿。
// 旧完成回执回放通过 scope.replayCutoff 限定范围，绝不影响重新授权后新建的版本。
func (s *Service) persistPresalesRevokeWithdrawalsWithScope(scope presalesRevokeWithdrawalScope) error {
	if s == nil || s.cfg.BoardWorkStarter != nil {
		return nil
	}
	st, exists, ok := s.peekBoardStoreReadOnly()
	if !ok || !exists || st == nil {
		return nil
	}
	goals, err := st.ListGoals(goalbook.GoalFilter{})
	if err != nil {
		return err
	}
	reason := fmt.Sprintf("单店资料已撤权或无权访问：店铺 %s（团队 %s）资料未发布、未授权或已停用。", scope.store, scope.team)
	for _, g := range goals {
		if err := s.withdrawLatestPresalesDeliveryForRevoke(st, g.ID, scope, reason); err != nil {
			return err
		}
	}
	return nil
}

// latestDeliveryOverall 按版本号最高、同版本取最晚记录定位目标的最新交付（不限类型）。
// 撤权撤回必须以该真实类型为准：最新交付已不是客服草稿时，绝不回退撤回更早的客服版本。
func latestDeliveryOverall(g goalbook.Goal) (*goalbook.Delivery, bool) {
	bestIdx := -1
	for i := len(g.Deliveries) - 1; i >= 0; i-- {
		if bestIdx < 0 || g.Deliveries[i].Version > g.Deliveries[bestIdx].Version {
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return nil, false
	}
	cp := g.Deliveries[bestIdx]
	return &cp, true
}

// withdrawLatestPresalesDeliveryForRevoke 撤回指定目标的最新客服草稿（若其属于撤权范围）。
// 每次尝试都重新读取目标，冲突时按最新修订重试；耗尽后返回错误，由调用方保留待决回执供原 command_id 补偿。
// 最新交付不是待审状态、无法归属到不可变来源或属于其他店铺/团队时直接跳过，绝不回退撤回更早版本。
func (s *Service) withdrawLatestPresalesDeliveryForRevoke(
	st *goalbook.Store,
	goalID string,
	scope presalesRevokeWithdrawalScope,
	reason string,
) error {
	for attempt := 0; attempt < 3; attempt++ {
		cur, err := st.GetGoal(goalID)
		if err != nil {
			return err
		}
		latest, ok := latestDeliveryOverall(cur)
		if !ok || latest == nil || latest.Kind != "presales_draft" {
			return nil
		}
		if latest.Status != goalbook.DeliveryReady && latest.Status != goalbook.DeliveryDraft {
			// 已撤回、已替代或其他非待审状态：保持现状，绝不回退撤回更早版本。
			return nil
		}
		manifest, has := parsePresalesDeliveryManifest(*latest)
		if !has || strings.TrimSpace(manifest.Store) != scope.store {
			return nil
		}
		if !scope.revokeStoreWide && strings.TrimSpace(manifest.Team) != scope.team {
			return nil
		}
		if !scope.allows(*latest, manifest) {
			return nil
		}
		if hook := getTestPresalesWriteHook(); hook != nil && hook.beforeRevokeWithdrawAttempt != nil {
			if hookErr := hook.beforeRevokeWithdrawAttempt(goalID, latest.ID, attempt); hookErr != nil {
				return hookErr
			}
		}
		_, _, err = st.WithdrawDelivery(goalbook.WithdrawDeliveryInput{
			CommandMeta: goalbook.CommandMeta{
				CommandID:        fmt.Sprintf("%s:revoke-withdraw:%s", scope.cmdID, latest.ID),
				ExpectedRevision: cur.Revision,
			},
			GoalID:     cur.ID,
			DeliveryID: latest.ID,
			Reason:     reason,
		})
		if err == nil {
			return nil
		}
		if !errors.Is(err, goalbook.ErrConflict) {
			return err
		}
	}
	return fmt.Errorf("撤权后未能持久撤回目标 %s 的最新客服草稿", goalID)
}

// presalesSelect 处理 ui.presales.select：用户显式选择当前工作空间的活动客服资料来源
// （已发布的正式店铺+团队、双重显式确认的合成演示模式，或清空选择回到未配置态）。
func (s *Service) presalesSelect(ctx context.Context, args uiprotocol.PresalesSelectArgs) (uiprotocol.PresalesSelectOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesSelectOut
	ws, realSubject, prob := s.guardPresalesWriteHeader(
		ctx, args.CommandID, args.ExpectedBackendInstanceID, args.ExpectedWorkspaceID, args.ExpectedSubject, args.Confirmed,
	)
	if prob != nil {
		return out, prob
	}

	mode := strings.TrimSpace(args.Mode)
	store := strings.TrimSpace(args.Store)
	team := strings.TrimSpace(args.Team)
	expDigest := strings.TrimSpace(args.ExpectedSourceDigest)

	switch mode {
	case uiprotocol.PresalesModeFormal:
		if args.AllowSyntheticDemo {
			return out, problem(uiprotocol.CodeInvalidArgument, "选择正式单店资料时不能同时启用合成演示标记。", false)
		}
		if !presalesStoreIDPattern.MatchString(store) || !validatePresalesTeamToken(team) {
			return out, problem(uiprotocol.CodeInvalidArgument, "选择正式单店资料时必须显式提供合法的 store 与 team。", false)
		}
		if args.ExpectedRevision <= 0 || expDigest == "" {
			return out, problem(uiprotocol.CodeInvalidArgument, "选择正式单店资料时必须显式确认 expected_revision 与 expected_source_digest。", false)
		}
	case uiprotocol.PresalesModeDemo:
		if !args.AllowSyntheticDemo {
			return out, problem(uiprotocol.CodeConsentRequired, "启用合成演示资料必须显式设置 allow_synthetic_demo=true，防止误用模拟事实。", false)
		}
		if store != "" || team != "" || args.ExpectedRevision != 0 || expDigest != "" {
			return out, problem(uiprotocol.CodeInvalidArgument, "选择合成演示模式时不能同时指定正式店铺、团队、版本或源摘要。", false)
		}
	case uiprotocol.PresalesModeNone:
		if args.AllowSyntheticDemo || store != "" || team != "" || args.ExpectedRevision != 0 || expDigest != "" {
			return out, problem(uiprotocol.CodeInvalidArgument, "清空资料选择时不能携带演示标记或店铺参数。", false)
		}
	default:
		return out, problem(uiprotocol.CodeInvalidArgument, "mode 必须为 formal、demo 或 none。", false)
	}

	reqHash, err := hashPresalesRequest(struct {
		Action               string `json:"action"`
		WorkspaceID          string `json:"workspace_id"`
		Subject              string `json:"subject"`
		Mode                 string `json:"mode"`
		Store                string `json:"store,omitempty"`
		Team                 string `json:"team,omitempty"`
		ExpectedRevision     int    `json:"expected_revision,omitempty"`
		ExpectedSourceDigest string `json:"expected_source_digest,omitempty"`
		AllowSyntheticDemo   bool   `json:"allow_synthetic_demo,omitempty"`
	}{
		Action:               "select",
		WorkspaceID:          ws.WorkspaceID,
		Subject:              realSubject,
		Mode:                 mode,
		Store:                store,
		Team:                 team,
		ExpectedRevision:     args.ExpectedRevision,
		ExpectedSourceDigest: expDigest,
		AllowSyntheticDemo:   args.AllowSyntheticDemo,
	})
	if err != nil {
		return out, problem(uiprotocol.CodeInternal, "计算选择请求指纹失败。", false)
	}

	unlock := presalesWriteLocks.lock(ws.WorkspaceID)
	defer unlock()

	if err := ctx.Err(); err != nil {
		return out, mapError(ctx, err, "请求已取消。")
	}

	st, prob := s.loadPresalesStateReadOnly()
	if prob != nil {
		return out, prob
	}
	if existingRec, hasRec := st.Receipts[args.CommandID]; hasRec {
		if existingRec.Action != "select" || existingRec.RequestHash != reqHash ||
			existingRec.WorkspaceID != ws.WorkspaceID || existingRec.Subject != realSubject {
			return out, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同的单店资料操作或参数，未执行任何变更，请更换新的 command_id。", false)
		}
		if existingRec.Completed {
			return buildSelectOutFromReceipt(ws, existingRec, s.presalesNow(), true), nil
		}
	}

	channel := clientChannelOf(ctx)
	var completed presalesCommandReceipt

	switch mode {
	case uiprotocol.PresalesModeFormal:
		cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), ws.WorkspaceID)
		if err != nil {
			return out, mapError(ctx, err, "无法打开单店资料资源库。")
		}
		defer func() { _ = cat.Close() }()

		ref, ver, err := s.inspectFormalScopeWithCatalog(ctx, cat, store, team)
		if err != nil {
			return out, mapPresalesStoreProblem(ctx, err)
		}
		if ver.Revision != args.ExpectedRevision || ver.SourceDigest != expDigest {
			return out, problem(uiprotocol.CodeRevisionMismatch, "目标店铺当前生效版本或摘要与确认值不一致，请刷新后重新选择。", false)
		}
		mat := materialsOutFromRef(ref)
		completed = presalesCommandReceipt{
			CommandID:    args.CommandID,
			Action:       "select",
			RequestHash:  reqHash,
			WorkspaceID:  ws.WorkspaceID,
			Subject:      realSubject,
			Channel:      channel,
			Completed:    true,
			Mode:         uiprotocol.PresalesModeFormal,
			Store:        ver.Store,
			Team:         ver.Team,
			Brands:       slices.Clone(ver.Brands),
			Revision:     ver.Revision,
			Source:       ver.Source,
			SourceDigest: ver.SourceDigest,
			Currency:     ver.Currency,
			CollectedAt:  ver.CollectedAt,
			ExpiresAt:    ver.ExpiresAt,
			UpdatedAt:    s.presalesNow().UTC(),
			Materials:    &mat,
		}
		if _, prob := s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
			state.Mode = uiprotocol.PresalesModeFormal
			state.ActiveStore = ver.Store
			state.ActiveTeam = ver.Team
			state.KnownScopes = addKnownPresalesScope(state.KnownScopes, ver.Store, ver.Team)
			state.UpdatedAt = completed.UpdatedAt
			state.Receipts[args.CommandID] = completed
			return nil
		}); prob != nil {
			return out, prob
		}

	case uiprotocol.PresalesModeDemo:
		cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), ws.WorkspaceID)
		if err != nil {
			return out, mapError(ctx, err, "无法打开预置客服套件目录。")
		}
		docs, docErr := cat.ListDocs(ctx, builtins.SuiteCustomerServiceID)
		_ = cat.Close()
		if docErr != nil || len(docs) == 0 {
			return out, problem(uiprotocol.CodeAccessDenied, "预置客服套件当前未获授权或已停用，无法启用演示模式。", false)
		}
		demoRef := PresalesMaterialRef{
			WorkspaceID: ws.WorkspaceID,
			Subject:     realSubject,
			Mode:        uiprotocol.PresalesModeDemo,
			Available:   true,
			Synthetic:   true,
			Source:      builtins.SyntheticDemoSourceID,
			Unresolved:  buildPresalesDemoUnresolved(),
		}
		mat := materialsOutFromRef(demoRef)
		completed = presalesCommandReceipt{
			CommandID:   args.CommandID,
			Action:      "select",
			RequestHash: reqHash,
			WorkspaceID: ws.WorkspaceID,
			Subject:     realSubject,
			Channel:     channel,
			Completed:   true,
			Mode:        uiprotocol.PresalesModeDemo,
			UpdatedAt:   s.presalesNow().UTC(),
			Materials:   &mat,
		}
		if _, prob := s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
			state.Mode = uiprotocol.PresalesModeDemo
			state.ActiveStore = ""
			state.ActiveTeam = ""
			state.UpdatedAt = completed.UpdatedAt
			state.Receipts[args.CommandID] = completed
			return nil
		}); prob != nil {
			return out, prob
		}

	case uiprotocol.PresalesModeNone:
		noneRef := PresalesMaterialRef{
			WorkspaceID:   ws.WorkspaceID,
			Subject:       realSubject,
			Mode:          uiprotocol.PresalesModeNone,
			ProblemCode:   uiprotocol.PresalesProblemNotConfigured,
			ProblemReason: "已清空当前工作空间的客服资料选择；执行前须发布正式单店资料或显式选择演示模式。",
		}
		mat := materialsOutFromRef(noneRef)
		completed = presalesCommandReceipt{
			CommandID:   args.CommandID,
			Action:      "select",
			RequestHash: reqHash,
			WorkspaceID: ws.WorkspaceID,
			Subject:     realSubject,
			Channel:     channel,
			Completed:   true,
			Mode:        uiprotocol.PresalesModeNone,
			UpdatedAt:   s.presalesNow().UTC(),
			Materials:   &mat,
		}
		if _, prob := s.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
			state.Mode = uiprotocol.PresalesModeNone
			state.ActiveStore = ""
			state.ActiveTeam = ""
			state.UpdatedAt = completed.UpdatedAt
			state.Receipts[args.CommandID] = completed
			return nil
		}); prob != nil {
			return out, prob
		}
	}

	return buildSelectOutFromReceipt(ws, completed, s.presalesNow(), false), nil
}

func cleanPresalesStrings(items []string) []string {
	out := make([]string, 0, len(items))
	for _, v := range items {
		if t := strings.TrimSpace(v); t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

func hashPresalesRequest(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// mapPresalesStoreProblem 把底层 presales/resource 错误映射为稳定、脱敏的中文 Problem，
// 绝不泄露宿主本机路径、系统错误文本或凭据。
func mapPresalesStoreProblem(ctx context.Context, err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return mapError(ctx, err, "单店资料操作已中断。")
	case errors.Is(err, presales.ErrStorePath):
		return problem(uiprotocol.CodeAccessDenied, "资料目录不在当前受控根目录白名单内、不可访问或包含符号链接。", false)
	case errors.Is(err, presales.ErrStoreScope):
		return problem(uiprotocol.CodeAccessDenied, "资料目录中的店铺、团队、品牌或版本绑定与请求范围不符（拒绝混店或越权）。", false)
	case errors.Is(err, presales.ErrStoreTooLarge):
		return problem(uiprotocol.CodeBudgetExceeded, "单店资料文件或条目数超出允许上限。", false)
	case errors.Is(err, presales.ErrStoreInvalid):
		return problem(uiprotocol.CodeInvalidArgument, "单店资料格式不合法、缺少必需文件或商品/指南校验未通过。", false)
	case errors.Is(err, presales.ErrStoreExpired):
		return problem(uiprotocol.CodeInvalidState, "单店资料已超过有效期，不能发布或继续使用，也不会回退到演示资料。", false)
	case errors.Is(err, presales.ErrStoreChanged):
		return problem(uiprotocol.CodeConflict, "预检后资料内容或绑定已发生变化，请重新执行预检后再确认发布。", false)
	case errors.Is(err, resource.ErrRevisionConflict):
		return problem(uiprotocol.CodeConflict, "该店铺相同版本号的资料已存在且内容摘要不同，请递增版本号后重新预检发布。", false)
	case errors.Is(err, presales.ErrForbidden), errors.Is(err, resource.ErrForbidden), errors.Is(err, resource.ErrDisabled):
		return problem(uiprotocol.CodeAccessDenied, "该店铺单店资料未发布、未获授权、已被撤权或已停用。", false)
	case errors.Is(err, presales.ErrUnavailable), errors.Is(err, resource.ErrDigestMismatch), errors.Is(err, resource.ErrNotFound):
		return problem(uiprotocol.CodeDependencyUnavailable, "单店资料不可用、文件缺失或完整性校验未通过（不会回退到演示资料）。", false)
	default:
		return mapError(ctx, err, "单店客服资料处理失败。")
	}
}
