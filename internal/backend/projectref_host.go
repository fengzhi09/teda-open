package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"teda/internal/goalbook"
	"teda/internal/projectref"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

const (
	projectRefMaxFileBytes = 32 << 20
	// ProjectRefPurpose 是阶段一资料读取的固定用途，用户不能自行改写为其他用途。
	ProjectRefPurpose = "当前目标规划时由当前顾问读取本工程内一份已选资料的固定版本"
	// ProjectRefRecipientCategory 是当前阶段可见的固定接收方类别；真实工作台登记顾问身份前不显示个人或工程标签。
	ProjectRefRecipientCategory = "当前目标顾问"
	// ProjectRefFutureL2Scope 说明将来 L2 执行读取必须另批授权，不能沿用本次确认。
	ProjectRefFutureL2Scope = "仅当前目标在本轮另批 L2 执行授权后读取此固定版本，不扩展到其他目标或其他文件版本"
)

// ProjectRefGoalBinding 由已认证的工作台会话服务端构造，绑定主体、工程、实例、活动目标及其规格修订。
// 它不从用户提交的参数读取根路径、审批身份、摘要事实或目标归属。
type ProjectRefGoalBinding struct {
	scope      projectref.Scope
	instanceID string
	target     projectref.Target
	root       string
}

// ProjectRefGoalFilePreview 是确认前可见的只读预览；只包含摘要事实与固定说明，不携带文件正文。
type ProjectRefGoalFilePreview struct {
	GoalID       string
	SpecRevision string
	Path         string
	Digest       string
	Identity     string
	Size         int64
	Summary      string
	Purpose      string
	// RecipientCategory 只表示固定的接收方类别，不代表已登记的顾问身份。
	RecipientCategory string
	// Adviser 仅为兼容旧调用方保留且始终为空；真实身份须由工作台登记后另行提供。
	Adviser       string `json:"-"`
	FutureL2Scope string
}

func (s *Service) projectRefScope() (projectref.Scope, error) {
	workspace := strings.TrimSpace(s.boardWorkspaceID())
	subject := strings.TrimSpace(s.interactionSubject())
	if workspace == "" || subject == "" {
		return projectref.Scope{}, errors.New("project file authorization scope unavailable")
	}
	return projectref.Scope{Subject: subject, Workspace: workspace}, nil
}

func (s *Service) projectRefDir() string {
	return filepath.Join(s.boardStateBaseDir(), s.boardWorkspaceID(), "projectref")
}

func (s *Service) projectRefStoreIfPresent() (*projectref.Store, bool, error) {
	dir := s.projectRefDir()
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
		return nil, false, errors.New("unsafe projectref store directory")
	}
	store, err := projectref.NewStore(dir)
	if err != nil {
		return nil, false, err
	}
	return store, true, nil
}

func (s *Service) ensureProjectRefStore() (*projectref.Store, error) {
	dir := s.projectRefDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	return projectref.NewStore(dir)
}

func (s *Service) activeProjectRefGoal(goalID string) (goalbook.Goal, *uiprotocol.Problem) {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidArgument, "需要当前活动目标标识。", false)
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return goalbook.Goal{}, prob
	}
	g, err := st.GetGoal(goalID)
	if err != nil || g.DeletedAt != nil || g.Status != goalbook.GoalActive || g.SpecRevision == 0 {
		return goalbook.Goal{}, problem(uiprotocol.CodeAccessDenied, "当前目标不是可授权的活动目标。", false)
	}
	return g, nil
}

// BindProjectRefGoal 绑定已认证网页会话的工程、后台实例与当前活动目标；调用方只传会话已核实的标识。
func (s *Service) BindProjectRefGoal(workspaceID, instanceID, goalID string) (ProjectRefGoalBinding, *uiprotocol.Problem) {
	if s.isClosed() {
		return ProjectRefGoalBinding{}, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}
	workspace := strings.TrimSpace(s.boardWorkspaceID())
	if workspace == "" || strings.TrimSpace(workspaceID) != workspace {
		return ProjectRefGoalBinding{}, problem(uiprotocol.CodeAccessDenied, "资料请求所属工程与当前会话不匹配。", false)
	}
	if strings.TrimSpace(instanceID) == "" || strings.TrimSpace(instanceID) != s.instanceID {
		return ProjectRefGoalBinding{}, problem(uiprotocol.CodeBackendChanged, "资料请求所属的后台实例已变更。", false)
	}
	scope, err := s.projectRefScope()
	if err != nil {
		return ProjectRefGoalBinding{}, problem(uiprotocol.CodeAccessDenied, "无法绑定当前资料授权主体。", false)
	}
	g, prob := s.activeProjectRefGoal(goalID)
	if prob != nil {
		return ProjectRefGoalBinding{}, prob
	}
	return ProjectRefGoalBinding{
		scope:      scope,
		instanceID: s.instanceID,
		target:     projectref.Target{GoalID: g.ID, SpecRevision: strconv.FormatUint(g.SpecRevision, 10)},
		root:       filepath.Clean(s.cfg.Workspace),
	}, nil
}

func (s *Service) verifyProjectRefGoalBinding(binding ProjectRefGoalBinding) *uiprotocol.Problem {
	if s.isClosed() {
		return problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}
	scope, err := s.projectRefScope()
	if err != nil || binding.scope != scope || binding.instanceID != s.instanceID ||
		binding.root != filepath.Clean(s.cfg.Workspace) || !validProjectRefTarget(binding.target) {
		return problem(uiprotocol.CodeBackendChanged, "资料授权绑定的工作台实例或工程已变化。", false)
	}
	g, prob := s.activeProjectRefGoal(binding.target.GoalID)
	if prob != nil {
		return prob
	}
	if strconv.FormatUint(g.SpecRevision, 10) != binding.target.SpecRevision {
		return problem(uiprotocol.CodeRevisionMismatch, "当前目标规格修订已变化，请重新确认资料与范围。", false)
	}
	return nil
}

func validProjectRefTarget(t projectref.Target) bool {
	return strings.TrimSpace(t.GoalID) != "" && strings.TrimSpace(t.SpecRevision) != ""
}

func projectRefRelativePath(rel string) (string, error) {
	deny := errors.New("invalid project file path")
	if strings.TrimSpace(rel) != rel || rel == "" || strings.ContainsAny(rel, "\\\x00") || strings.IndexFunc(rel, unicode.IsControl) >= 0 || path.IsAbs(rel) || filepath.IsAbs(rel) {
		return "", deny
	}
	if path.Clean(rel) != rel || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", deny
	}
	for _, part := range strings.Split(rel, "/") {
		// 只按路径结构拒绝点目录与工程元数据；文件名本身不参与业务决策。
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") {
			return "", deny
		}
	}
	return rel, nil
}

// PreviewProjectRefGoalFile 只读核验同工程一份已有资料并返回稳定摘要事实；正文只参与摘要计算，不落盘也不返回。
func (s *Service) PreviewProjectRefGoalFile(ctx context.Context, binding ProjectRefGoalBinding, relPath string) (ProjectRefGoalFilePreview, *uiprotocol.Problem) {
	if prob := s.verifyProjectRefGoalBinding(binding); prob != nil {
		return ProjectRefGoalFilePreview{}, prob
	}
	rel, err := projectRefRelativePath(relPath)
	if err != nil {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeInvalidArgument, "资料路径必须是工程内规范相对路径。", false)
	}
	file, err := s.openWebResource(rel)
	if err != nil {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeAccessDenied, "资料不在工程内或无法安全读取。", false)
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm()&0111 != 0 || before.Size() < 0 || before.Size() > projectRefMaxFileBytes {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeAccessDenied, "资料必须是工程内不过大的普通只读文件。", false)
	}
	rawIdentity, ok := projectRefFileIdentity(before)
	if !ok {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeAccessDenied, "资料稳定身份无法核验。", false)
	}
	// 只向网页返回不含宿主 inode 的不透明身份标记。
	identitySum := sha256.Sum256([]byte(rawIdentity))
	identity := "opaque:" + hex.EncodeToString(identitySum[:])
	hasher := sha256.New()
	prefix := make([]byte, 512)
	n, err := io.ReadFull(file, prefix)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeAccessDenied, "资料不可安全读取。", false)
	}
	prefix = prefix[:n]
	if bytes.HasPrefix(prefix, []byte("#!")) || bytes.HasPrefix(prefix, []byte("\x7fELF")) || bytes.HasPrefix(prefix, []byte("MZ")) {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeAccessDenied, "不接受可执行脚本或程序作为资料。", false)
	}
	_, _ = hasher.Write(prefix)
	rest, err := io.Copy(hasher, io.LimitReader(file, projectRefMaxFileBytes+1-int64(n)))
	total := int64(n) + rest
	if err != nil || total > projectRefMaxFileBytes {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeBudgetExceeded, "资料超出安全读取上限。", false)
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || total != before.Size() {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeConflict, "资料在核验期间发生变化，请重新选择。", false)
	}
	recheck, err := s.openWebResource(rel)
	if err != nil {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeConflict, "资料在核验期间被替换，请重新选择。", false)
	}
	current, statErr := recheck.Stat()
	recheck.Close()
	if statErr != nil || !os.SameFile(before, current) || current.Size() != before.Size() || !current.ModTime().Equal(before.ModTime()) {
		return ProjectRefGoalFilePreview{}, problem(uiprotocol.CodeConflict, "资料稳定身份已变化，请重新选择。", false)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ProjectRefGoalFilePreview{}, mapError(ctx, ctxErr, "资料核验已取消。")
	}
	if prob := s.verifyProjectRefGoalBinding(binding); prob != nil {
		return ProjectRefGoalFilePreview{}, prob
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	return ProjectRefGoalFilePreview{
		GoalID:            binding.target.GoalID,
		SpecRevision:      binding.target.SpecRevision,
		Path:              rel,
		Digest:            digest,
		Identity:          identity,
		Size:              total,
		Summary:           fmt.Sprintf("普通文件 %d 字节，SHA-256 %s", total, digest),
		Purpose:           ProjectRefPurpose,
		RecipientCategory: ProjectRefRecipientCategory,
		FutureL2Scope:     ProjectRefFutureL2Scope,
	}, nil
}

// ProjectRefRecordsForGoal 是宿主只读查询入口；不对外注册为网页或 RPC 能力。
func (s *Service) ProjectRefRecordsForGoal(ctx context.Context, goalID string) ([]projectref.Record, error) {
	scope, err := s.projectRefScope()
	if err != nil {
		return nil, err
	}
	store, ok, err := s.projectRefStoreIfPresent()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return store.RecordsByGoal(ctx, scope, goalID)
}

// ProjectRefNextGeneration 是宿主生成新代次的窄只读入口；并发提交仍由 projectref.Propose 裁决。
func (s *Service) ProjectRefNextGeneration(ctx context.Context) (uint64, error) {
	scope, err := s.projectRefScope()
	if err != nil {
		return 0, err
	}
	store, ok, err := s.projectRefStoreIfPresent()
	if err != nil {
		return 0, err
	}
	if !ok {
		return 1, nil
	}
	return store.NextGeneration(ctx, scope)
}

// projectRefTaskAdmission 是内部独立查询能力：返回当前工程受保护资料路径与任务原始源根、
// 固有只读根是否相交，供宿主后续接入完整受信准入时复用。
// 该能力当前不安装为 TaskRuntime 生产 guard，也不注册网页或 RPC 写入口；恢复启动与关闭窗口
// 尚未证明能现任核验前，不得把它当作已启用的生产 gate。
func (s *Service) projectRefTaskAdmission(ctx context.Context, spec runmodel.TaskSpec) error {
	scope, err := s.projectRefScope()
	if err != nil {
		return err
	}
	store, ok, err := s.projectRefStoreIfPresent()
	if err != nil {
		return errors.New("project file authorization state unavailable")
	}
	if !ok {
		return nil
	}
	protected, err := store.ProtectedPaths(ctx, scope)
	if err != nil {
		return errors.New("project file authorization state unavailable")
	}
	if len(protected) == 0 {
		return nil
	}
	root := filepath.Clean(s.cfg.Workspace)
	roots := make([]string, 0, 2+len(spec.Workspace.ReadOnly))
	roots = append(roots, spec.Workspace.Root)
	roots = append(roots, spec.Workspace.ReadOnly...)
	if spec.Verification.ReadRoot != "" {
		roots = append(roots, spec.Verification.ReadRoot)
	}
	for _, rel := range protected {
		target := filepath.Join(root, filepath.FromSlash(rel))
		for _, source := range roots {
			if strings.TrimSpace(source) == "" {
				continue
			}
			abs, err := filepath.Abs(source)
			if err != nil {
				return errors.New("project file authorization source root unavailable")
			}
			if projectRefPathWithin(filepath.Clean(abs), target) {
				return taskruntime.ErrUnavailable
			}
		}
	}
	return nil
}

func projectRefPathWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
