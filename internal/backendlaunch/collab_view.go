package backendlaunch

// 本机协作只读视图的宿主侧入口。写查看许可只发生在本机交互确认之后：先只读预览登记状态，
// 拿到 y 确认后在受管文件锁内重核登记、配置摘要、受管实例、只读路由与当前许可代次，
// 再写入 viewperm；拒绝、配置或原任务变化、宿主关闭或撤权都不会写许可、启动后台或创建账本。

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"

	"teda/internal/collab/ledger"
	"teda/internal/collab/pool"
	"teda/internal/collab/viewperm"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

// CollabViewOptions 是宿主本机开启/查看协作只读视图的参数。Root 为空取当前目录；
// 显式 Root 只用于定位既有受管登记，不会新建或替换登记。
type CollabViewOptions struct {
	Root      string
	TaskID    string
	SavedTask bool
}

// collabPreviewTTL 约束确认前的预览时效；超过后必须重新预览确认。
const collabPreviewTTL = 2 * time.Minute

// hostConfigFingerprint 是相邻 collab.json 的受信指纹（含不存在状态）。
type hostConfigFingerprint struct {
	Exists bool
	Hash   [32]byte
}

// CollabViewPreview 是一次只读预览及其提交时用来重核的宿主侧事实。
type CollabViewPreview struct {
	Out          uiprotocol.CollabLocalViewOut
	Running      bool
	paths        ManagedPaths
	sourceHash   [32]byte
	instanceID   string
	root         string
	hostConfig   hostConfigFingerprint
	expiresAt    time.Time
	permissionTo time.Time
}

type hostCollabWriteConfig struct {
	Enabled     bool      `json:"enabled"`
	WorkspaceID string    `json:"workspace_id"`
	ProjectRef  string    `json:"project_ref"`
	SpaceID     string    `json:"space_id"`
	HostID      string    `json:"host_id"`
	Generation  uint64    `json:"generation"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// ViewCollabView 是只读查看入口：复用可信项目定位，后台已运行时调用只读路由；
// 指定原任务且后台停止时只读取已确认的本机查看许可与私有任务快照，不启动后台。
// 无任务时保留既有连接或拉起受管后台的行为。它不写查看许可，也不创建或写入协作账本。
func ViewCollabView(ctx context.Context, opt CollabViewOptions) (uiprotocol.CollabLocalViewOut, error) {
	if opt.SavedTask && strings.TrimSpace(opt.TaskID) != "" {
		return uiprotocol.CollabLocalViewOut{}, errors.New("--saved-task 与显式 --task 不能同时使用，已拒绝。")
	}
	root := rootOrCwd(opt.Root)
	binding, err := loadManagedBinding(root)
	if err != nil {
		if errors.Is(err, ErrNoManagedConfig) {
			return uiprotocol.CollabLocalViewOut{}, errors.New("当前工程尚未登记受管后台，已拒绝；本命令不会新建登记或配对。")
		}
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if opt.SavedTask {
		return viewSavedTask(ctx, binding, root, opt.Root)
	}
	taskID := strings.TrimSpace(opt.TaskID)
	if taskID != "" {
		return viewExplicitTask(ctx, binding, opt.Root, taskID)
	}
	handle, err := ConnectManaged(ctx, ManagedConnectOptions{Root: opt.Root})
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, fmt.Errorf("无法连接或拉起已登记的受管后台：%w", err)
	}
	defer handle.Release()
	return readCollabViewHandle(ctx, binding, handle, opt.TaskID)
}

// viewExplicitTask 是原任务查看的共用分支：后台已运行时调用只读路由，停止时只读已确认许可与既有任务快照；
// 不启动受管后台。给出任务号时沿用原入口行为，许可过期或换版仍返回原始许可状态。
func viewExplicitTask(ctx context.Context, binding *managedBinding, root, taskID string) (uiprotocol.CollabLocalViewOut, error) {
	handle, derr := discoverBinding(ctx, binding, ManagedConnectOptions{Root: root})
	if derr != nil {
		if errors.Is(derr, ErrManagedNotRunning) {
			return localCollabPreviewWithTask(binding, taskID, time.Now())
		}
		return uiprotocol.CollabLocalViewOut{}, fmt.Errorf("无法连接已登记的受管后台：%w", derr)
	}
	defer handle.Release()
	return readCollabViewHandle(ctx, binding, handle, taskID)
}

// resolveSavedTaskPermit 在解析原任务前核对当前受信单登记与私有查看许可：身份、工程 ref、配置修订必须一致，
// 许可必须绑定非空任务与修订且未到期；任何缺失、冲突、过期或损坏都明确拒绝并指向既有 enable --task 入口。
func resolveSavedTaskPermit(binding *managedBinding, now time.Time) (viewperm.Record, error) {
	var selected viewperm.Record
	if len(binding.cfg.Workspaces) != 1 {
		return selected, errors.New("受管配置必须且只能登记当前工程，已拒绝；本命令不会猜测工程。")
	}
	if configured := binding.cfg.ResolveWorkspace().ID; configured == "" || configured != binding.paths.WorkspaceID {
		return selected, errors.New("受管配置登记的工作空间标识与当前工程不一致，已拒绝。")
	}
	rec, err := viewperm.Load(binding.paths.Dir)
	switch {
	case errors.Is(err, viewperm.ErrNotExist):
		return selected, errors.New("尚无已确认的本机查看许可，无法按已保存原任务查看；请先在本机终端运行 teda collab enable --task <原任务ID> 明确确认。")
	case err != nil:
		return selected, errors.New("查看许可文件不受信或已损坏，已拒绝；请先在本机终端重新运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if strings.TrimSpace(rec.TaskID) == "" || rec.TaskID != strings.TrimSpace(rec.TaskID) || rec.TaskRevision == 0 {
		return selected, errors.New("已保存的查看许可没有有效的原任务绑定，已拒绝；请运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if rec.GrantedAt.After(now) || rec.ExpiresAt.Sub(rec.GrantedAt) > viewperm.TTL {
		return selected, errors.New("已保存的查看许可的授予时间在未来或有效期超过本机确认上限，已视为无效并拒绝；请重新运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if rec.WorkspaceID != binding.paths.WorkspaceID || rec.ProjectRef != binding.cfg.Workspaces[0].Ref {
		return selected, errors.New("已保存的查看许可绑定的是其他登记工程，与当前工程不一致，已拒绝；请运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if rec.ConfigRevision != binding.cfg.ConfigRevision() {
		return selected, errors.New("已保存的查看许可绑定的配置修订（config_revision）与当前登记配置修订不一致，已拒绝；请运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if !rec.ExpiresAt.After(now) {
		return selected, errors.New("已保存的查看许可已到期，已拒绝；请重新运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	return rec, nil
}

// viewSavedTask 只按既有已确认许可里的唯一原任务读取：复用原任务读取分支，不写入、不续期、不启动后台；
// 读取后再次核验当前许可记录、受管登记、宿主授权与结果，任何换版、撤权、到期或替换都停止显示。
func viewSavedTask(ctx context.Context, binding *managedBinding, root, optRoot string) (uiprotocol.CollabLocalViewOut, error) {
	selected, err := resolveSavedTaskPermit(binding, time.Now())
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if err := validateHostCollabForSavedView(binding, time.Now()); err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	out, err := viewExplicitTask(ctx, binding, optRoot, selected.TaskID)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	now := time.Now()
	if err := checkSavedTaskResult(selected, out, now); err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	fresh, err := loadManagedBinding(root)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, errors.New("受管登记在查看期间已不可用，已停止显示。")
	}
	if fresh.paths.Dir != binding.paths.Dir || fresh.paths.Root != binding.paths.Root ||
		fresh.paths.WorkspaceID != binding.paths.WorkspaceID ||
		fresh.cfg.SourceHash() != binding.cfg.SourceHash() ||
		fresh.cfg.ConfigRevision() != selected.ConfigRevision ||
		len(fresh.cfg.Workspaces) != 1 || fresh.cfg.Workspaces[0].Ref != selected.ProjectRef {
		return uiprotocol.CollabLocalViewOut{}, errors.New("受管登记、配置或配置修订在查看期间已变化，已停止显示；请重新运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if err := validateHostCollabForSavedView(fresh, time.Now()); err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	current, err := viewperm.Load(binding.paths.Dir)
	if err != nil || !samePermitRecord(current, selected) {
		return uiprotocol.CollabLocalViewOut{}, errors.New("查看许可在查看期间已变化或不可读，已停止显示；请重新运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if !selected.ExpiresAt.After(time.Now()) {
		return uiprotocol.CollabLocalViewOut{}, errors.New("已保存的查看许可已到期，已停止显示；请重新运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	return out, nil
}

// checkSavedTaskResult 核对读取结果精确对应已选许可的原任务、修订、登记身份、配置修订、许可代次与有效期，
// 且宿主现任授权仍有效；失效、过期或任一不一致都返回安全错误而不回带岗位或任务数据。
func checkSavedTaskResult(selected viewperm.Record, out uiprotocol.CollabLocalViewOut, now time.Time) error {
	if !selected.ExpiresAt.After(now) {
		return errors.New("已保存的查看许可已到期，已停止显示；请重新运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if out.WorkspaceID != selected.WorkspaceID || out.ProjectRef != selected.ProjectRef ||
		out.ConfigRevision != selected.ConfigRevision || out.Task == nil ||
		out.Task.TaskID != selected.TaskID || out.Task.Revision != selected.TaskRevision {
		return errors.New("读取结果与已保存查看许可绑定的登记身份、配置修订或原任务修订不一致，已停止显示；请重新运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if out.Permission.Status != uiprotocol.CollabPermissionValid || out.Permission.Generation != selected.Generation ||
		out.Permission.ExpiresAt != selected.ExpiresAt.Format(time.RFC3339) {
		return errors.New("查看许可已失效、过期、代次或到期时间不一致，已停止显示；请重新运行 teda collab enable --task <原任务ID> 明确确认。")
	}
	if out.Observation != nil && (out.Observation.Status == uiprotocol.CollabObservationExpired ||
		out.Observation.Authorization.Status == uiprotocol.CollabAuthorizationExpired) {
		return errors.New("宿主现任协作授权已到期或不再有效，已拒绝显示；只读视图不会续期或复活它。")
	}
	return nil
}

// samePermitRecord 逐字段比较两份许可；时间按瞬间比较，避免时区指针差异造成误判。
func samePermitRecord(a, b viewperm.Record) bool {
	return a.Version == b.Version && a.WorkspaceID == b.WorkspaceID && a.ProjectRef == b.ProjectRef &&
		a.ConfigRevision == b.ConfigRevision && a.Generation == b.Generation &&
		a.TaskID == b.TaskID && a.TaskRevision == b.TaskRevision &&
		a.GrantedAt.Equal(b.GrantedAt) && a.ExpiresAt.Equal(b.ExpiresAt)
}

// validateHostCollabForSavedView 在只读保存任务查看前后沿用同一份宿主配置与账本校验，并额外拒绝已到期的现任宿主授权代次；
// collab.json 不存在时按既有本机只读契约允许，但不会产生任何岗位数据。
func validateHostCollabForSavedView(binding *managedBinding, now time.Time) error {
	err := validateHostCollab(binding, now)
	if err == nil || errors.Is(err, errHostCollabExpiredSaved) {
		return err
	}
	return fmt.Errorf("当前宿主配置、工程或授权不允许本机只读查看：%w", err)
}

// readCollabViewHandle 核对已运行受管句柄与受信登记一致后调用既有只读路由。
func readCollabViewHandle(ctx context.Context, binding *managedBinding, handle *ManagedHandle,
	taskID string) (uiprotocol.CollabLocalViewOut, error) {
	if handle.Paths.Dir != binding.paths.Dir || handle.Paths.Root != binding.paths.Root ||
		handle.Paths.WorkspaceID != binding.paths.WorkspaceID ||
		handle.Config == nil || handle.Config.SourceHash() != binding.cfg.SourceHash() {
		return uiprotocol.CollabLocalViewOut{}, errors.New("受管后台实例与当前受信登记不一致，已拒绝查看。")
	}
	out, err := callCollabLocalView(ctx, handle, taskID)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if out.WorkspaceID != binding.paths.WorkspaceID {
		return uiprotocol.CollabLocalViewOut{}, errors.New("受管后台报告的工作空间与登记不一致，已拒绝。")
	}
	return out, nil
}

// PreviewCollabView 只读预览当前登记的受管后台或私有 config 单登记；不写文件、不启动后台、不建账本。
func PreviewCollabView(ctx context.Context, opt CollabViewOptions) (*CollabViewPreview, error) {
	root := rootOrCwd(opt.Root)
	binding, err := loadManagedBinding(root)
	if err != nil {
		if errors.Is(err, ErrNoManagedConfig) {
			return nil, errors.New("当前工程尚未登记受管后台，已拒绝；本命令不会新建登记或配对。")
		}
		return nil, err
	}
	now := time.Now()
	fp, err := collabHostFingerprint(binding.paths.Dir)
	if err != nil {
		return nil, err
	}
	base := CollabViewPreview{
		paths: binding.paths, sourceHash: binding.cfg.SourceHash(), root: binding.paths.Root,
		hostConfig: fp, expiresAt: now.Add(collabPreviewTTL),
		permissionTo: now.Truncate(time.Second).Add(viewperm.TTL),
	}
	handle, derr := discoverBinding(ctx, binding, ManagedConnectOptions{Root: opt.Root})
	if derr == nil {
		defer handle.Release()
		out, err := callCollabLocalView(ctx, handle, opt.TaskID)
		if err != nil {
			return nil, err
		}
		if out.WorkspaceID != binding.paths.WorkspaceID {
			return nil, errors.New("受管后台报告的工作空间与登记不一致，已拒绝。")
		}
		base.Out, base.Running, base.instanceID = out, true, handle.InstanceID
		return &base, nil
	}
	if !errors.Is(derr, ErrManagedNotRunning) {
		return nil, derr
	}
	out, err := localCollabPreviewWithTask(binding, strings.TrimSpace(opt.TaskID), now)
	if err != nil {
		return nil, err
	}
	base.Out, base.Running = out, false
	return &base, nil
}

// 宿主协作配置读取边界与后台 T309 一致：当前用户所有的 0600 普通文件、非符号链接、上限 32KiB；
// 协作空间标识同时用作账本子目录名，只允许字母、数字、点、下划线与连字符。
const hostCollabConfigMaxBytes = 32 << 10

var (
	hostCollabIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	errHostCollabUnsafe = errors.New("宿主协作配置不受信，已拒绝。")
	errHostCollabRead   = errors.New("无法读取宿主协作配置，已拒绝。")
)

// readHostCollabConfig 严格读取受管私有目录中相邻的 collab.json；不存在返回 exists=false，不视为错误。
// 预检与指纹计算共用此读取，核对当前用户所有、0600、普通文件、Lstat 与打开句柄一致及 32KiB 长度边界。
func readHostCollabConfig(dir string) ([]byte, bool, error) {
	path := filepath.Join(dir, "collab.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 ||
		!ownedByCurrentUser(path) || info.Size() > hostCollabConfigMaxBytes {
		return nil, false, errHostCollabUnsafe
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, false, errHostCollabRead
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) ||
		opened.Size() > hostCollabConfigMaxBytes {
		return nil, false, errHostCollabUnsafe
	}
	raw, err := io.ReadAll(io.LimitReader(file, hostCollabConfigMaxBytes+1))
	if err != nil {
		return nil, false, errHostCollabRead
	}
	if len(raw) > hostCollabConfigMaxBytes {
		return nil, false, errHostCollabUnsafe
	}
	return raw, true, nil
}

// collabHostFingerprint 读取受管私有目录中相邻 collab.json 的受信指纹；不存在也作为显式状态记录。
func collabHostFingerprint(dir string) (hostConfigFingerprint, error) {
	var fp hostConfigFingerprint
	raw, exists, err := readHostCollabConfig(dir)
	if err != nil {
		return fp, err
	}
	if !exists {
		return fp, nil
	}
	fp.Exists, fp.Hash = true, sha256.Sum256(raw)
	return fp, nil
}

// RunCollabView 展示本机预览，要求本机终端单键确认，再提交查看许可并立即用只读路由显示真实结果。
func RunCollabView(ctx context.Context, opt CollabViewOptions, in io.Reader, out io.Writer) (uiprotocol.CollabLocalViewOut, error) {
	file, ok := in.(*os.File)
	if !ok || !term.IsTerminal(file.Fd()) {
		return uiprotocol.CollabLocalViewOut{}, errors.New("teda collab enable 需要在本机终端交互确认，已拒绝非终端输入，未写入任何许可。")
	}
	preview, err := PreviewCollabView(ctx, opt)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	writeCollabPreview(out, preview)
	confirmed, err := promptCollabConfirm(file, out)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if !confirmed {
		return uiprotocol.CollabLocalViewOut{}, errors.New("已拒绝：未写入查看许可，未启动后台，也未创建账本或许可。")
	}
	return commitCollabView(ctx, opt, preview)
}

// recheckLockedPreview 在锁内重新核对登记路径、源路径、配置摘要与 collab.json 指纹。
func recheckLockedPreview(root string, preview *CollabViewPreview, now time.Time) (*managedBinding, error) {
	if !preview.expiresAt.IsZero() && !now.Before(preview.expiresAt) {
		return nil, errors.New("本机预览已过期，已拒绝写入；请重新运行 teda collab enable。")
	}
	binding, err := loadManagedBinding(root)
	if err != nil {
		return nil, fmt.Errorf("受管登记已不可用，已拒绝写入：%w", err)
	}
	if binding.paths.Dir != preview.paths.Dir || binding.paths.Root != preview.root ||
		binding.cfg.SourceHash() != preview.sourceHash {
		return nil, errors.New("受管配置、源路径或登记已变化，已拒绝写入；请重新预览确认。")
	}
	fp, err := collabHostFingerprint(binding.paths.Dir)
	if err != nil {
		return nil, err
	}
	if fp != preview.hostConfig {
		return nil, errors.New("宿主协作配置 collab.json 在确认前已变化，已拒绝写入；请重新预览确认。")
	}
	if err := validateHostCollabForWrite(binding); err != nil {
		return nil, err
	}
	return binding, nil
}

// confirmCollabWriteBoundary 在最终写入许可前最后重读一次宿主清单指纹与登记当前修订，
// 发现加载只读路由结果到落盘之间有修改时拒绝写入。
func confirmCollabWriteBoundary(preview *CollabViewPreview, current uiprotocol.CollabLocalViewOut, now time.Time) error {
	if !preview.expiresAt.IsZero() && !now.Before(preview.expiresAt) {
		return errors.New("本机预览已过期，已拒绝写入；请重新运行 teda collab enable。")
	}
	binding, err := loadManagedBinding(preview.root)
	if err != nil {
		return fmt.Errorf("受管登记已不可用，已拒绝写入：%w", err)
	}
	if binding.paths.Dir != preview.paths.Dir || binding.paths.Root != preview.root ||
		binding.paths.WorkspaceID != preview.paths.WorkspaceID ||
		binding.cfg.SourceHash() != preview.sourceHash ||
		binding.cfg.ConfigRevision() != preview.Out.ConfigRevision ||
		binding.cfg.ConfigRevision() != current.ConfigRevision {
		return errors.New("受管登记或当前配置修订在写入前已变化，已拒绝写入；请重新预览确认。")
	}
	fp, err := collabHostFingerprint(binding.paths.Dir)
	if err != nil {
		return err
	}
	if fp != preview.hostConfig {
		return errors.New("宿主协作配置 collab.json 在写入前已变化，已拒绝写入；请重新预览确认。")
	}
	return nil
}

// commitViewResult 在只读路由通过后写入查看许可，并回读真实结果；运行中与冷启动共用。
func commitViewResult(ctx context.Context, binding *managedBinding, handle *ManagedHandle, opt CollabViewOptions,
	preview *CollabViewPreview, current uiprotocol.CollabLocalViewOut, now time.Time) (uiprotocol.CollabLocalViewOut, error) {
	rec, err := currentViewPerm(binding.paths.Dir, current.Permission.Generation)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if current.Permission.Status == uiprotocol.CollabPermissionValid {
		if rec == nil || !rec.ExpiresAt.After(now) {
			return uiprotocol.CollabLocalViewOut{}, errors.New("查看许可在确认前已变化，已拒绝写入；请重新预览确认。")
		}
		return current, nil
	}
	next, err := viewperm.Next(rec, current.WorkspaceID, current.ProjectRef, current.ConfigRevision,
		taskIDOf(current), taskRevisionOf(current), now, preview.permissionTo)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, errors.New("无法构造新的查看许可代次，已拒绝写入。")
	}
	if err := confirmCollabWriteBoundary(preview, current, time.Now()); err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if err := viewperm.Save(binding.paths.Dir, next); err != nil {
		return uiprotocol.CollabLocalViewOut{}, errors.New("无法写入查看许可，已有许可保持不变。")
	}
	out, err := callCollabLocalView(ctx, handle, opt.TaskID)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if out.WorkspaceID != current.WorkspaceID || out.ProjectRef != current.ProjectRef ||
		out.ConfigRevision != current.ConfigRevision || out.Permission.Status != uiprotocol.CollabPermissionValid ||
		taskIDOf(out) != taskIDOf(current) || taskRevisionOf(out) != taskRevisionOf(current) {
		return uiprotocol.CollabLocalViewOut{}, errors.New("受管后台回读的登记身份、原任务或许可状态不一致，已停止显示。")
	}
	return out, nil
}

// commitCollabView 仅在本机人工确认成功后由 RunCollabView 调用：锁内重核预览，冷启动时释放锁后启动并重新锁定校验，
// 只有实际只读请求通过后才写入查看许可。
func commitCollabView(ctx context.Context, opt CollabViewOptions, preview *CollabViewPreview) (uiprotocol.CollabLocalViewOut, error) {
	if preview == nil {
		return uiprotocol.CollabLocalViewOut{}, errors.New("缺少本机确认过的预览，已拒绝写入。")
	}
	root := rootOrCwd(opt.Root)
	lock, err := acquireManagedLock(ctx, preview.paths.LockPath, DefaultManagedLockTimeout)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	locked := true
	defer func() {
		if locked {
			_ = lock.Release()
		}
	}()

	now := time.Now()
	binding, err := recheckLockedPreview(root, preview, now)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if preview.Running {
		handle, err := discoverBinding(ctx, binding, ManagedConnectOptions{Root: opt.Root})
		if err != nil {
			return uiprotocol.CollabLocalViewOut{}, fmt.Errorf("受管后台状态已变化，已拒绝写入：%w", err)
		}
		defer handle.Release()
		if handle.InstanceID != preview.instanceID {
			return uiprotocol.CollabLocalViewOut{}, errors.New("受管后台实例已变化，已拒绝写入；请重新预览确认。")
		}
		current, err := callCollabLocalView(ctx, handle, opt.TaskID)
		if err != nil {
			return uiprotocol.CollabLocalViewOut{}, err
		}
		if !sameCollabPreview(preview.Out, current) {
			return uiprotocol.CollabLocalViewOut{}, errors.New("登记、配置修订、原任务或许可状态在确认前已变化，已拒绝写入；请重新预览确认。")
		}
		return commitViewResult(ctx, binding, handle, opt, preview, current, now)
	}

	if preview.Out.Task != nil || strings.TrimSpace(opt.TaskID) != "" {
		return commitColdTaskView(ctx, binding, opt, preview, now)
	}

	// 冷启动：锁内复核预览与当前许可，不写任何文件，再释放锁启动或连接既有受管后台。
	local, err := localCollabPreview(binding, now)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if !sameCollabPreview(preview.Out, local) {
		return uiprotocol.CollabLocalViewOut{}, errors.New("登记、配置修订或许可状态在确认前已变化，已拒绝写入；请重新预览确认。")
	}
	if _, err := currentViewPerm(binding.paths.Dir, local.Permission.Generation); err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if err := lock.Release(); err != nil {
		return uiprotocol.CollabLocalViewOut{}, errors.New("无法释放受管后台锁。")
	}
	locked = false

	handle, err := ConnectManaged(ctx, ManagedConnectOptions{Root: opt.Root})
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, fmt.Errorf("受管后台未能启动，未写入查看许可：%w", err)
	}
	defer handle.Release()

	lock, err = acquireManagedLock(ctx, preview.paths.LockPath, DefaultManagedLockTimeout)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	locked = true
	now = time.Now()
	binding, err = recheckLockedPreview(root, preview, now)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if handle.Paths.Dir != binding.paths.Dir || handle.Paths.Root != binding.paths.Root ||
		handle.Paths.WorkspaceID != binding.paths.WorkspaceID || handle.InstanceID == "" ||
		handle.Config == nil || handle.Config.SourceHash() != binding.cfg.SourceHash() {
		return uiprotocol.CollabLocalViewOut{}, errors.New("受管后台身份、源路径或配置与当前登记不一致，已拒绝写入；请重新预览确认。")
	}
	local, err = localCollabPreview(binding, now)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	current, err := callCollabLocalView(ctx, handle, opt.TaskID)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, fmt.Errorf("受管后台只读请求未通过，未写入查看许可：%w", err)
	}
	if !sameCollabPreview(local, current) || !sameCollabPreview(preview.Out, current) {
		return uiprotocol.CollabLocalViewOut{}, errors.New("受管后台启动后登记身份、配置修订、原任务或许可状态不一致，已拒绝写入。")
	}
	return commitViewResult(ctx, binding, handle, opt, preview, current, now)
}

func callCollabLocalView(ctx context.Context, handle *ManagedHandle, taskID string) (uiprotocol.CollabLocalViewOut, error) {
	var out uiprotocol.CollabLocalViewOut
	if err := handle.Client.Call(ctx, uiprotocol.FuncCollabLocalView, uiprotocol.CollabLocalViewArgs{TaskID: taskID}, &out); err != nil {
		return out, err
	}
	return out, nil
}

func localCollabPreview(binding *managedBinding, now time.Time) (uiprotocol.CollabLocalViewOut, error) {
	return localCollabPreviewWithTask(binding, "", now)
}

func localCollabPreviewWithTask(binding *managedBinding, taskID string, now time.Time) (uiprotocol.CollabLocalViewOut, error) {
	if err := validateHostCollabForWrite(binding); err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if len(binding.cfg.Workspaces) != 1 {
		return uiprotocol.CollabLocalViewOut{}, errors.New("受管配置必须且只能登记当前工程，已拒绝。")
	}
	ws := binding.cfg.Workspaces[0]
	taskID = strings.TrimSpace(taskID)
	var task *uiprotocol.CollabTaskOut
	if taskID != "" {
		bound, err := coldTaskBinding(binding, taskID)
		if err != nil {
			return uiprotocol.CollabLocalViewOut{}, err
		}
		task = &bound
	}
	out := uiprotocol.CollabLocalViewOut{
		WorkspaceID: binding.paths.WorkspaceID, ProjectRef: ws.Ref,
		ProjectLabel: localProjectLabel(ws.Label, ws.Ref), ConfigRevision: binding.cfg.ConfigRevision(),
		Task: task,
	}
	rec, err := viewperm.Load(binding.paths.Dir)
	perm := uiprotocol.CollabPermissionOut{Status: uiprotocol.CollabPermissionAbsent}
	switch {
	case errors.Is(err, viewperm.ErrNotExist):
	case err != nil:
		return out, errors.New("查看许可文件不受信或已损坏，已拒绝；请检查受管私有目录权限后再试。")
	case !rec.Bound(out.WorkspaceID, out.ProjectRef, out.ConfigRevision, taskIDOf(out), taskRevisionOf(out)):
		perm.Status = uiprotocol.CollabPermissionStale
		perm.Generation, perm.ExpiresAt = rec.Generation, rec.ExpiresAt.Format(time.RFC3339)
	case !rec.ExpiresAt.After(now):
		perm.Status = uiprotocol.CollabPermissionExpired
		perm.Generation, perm.ExpiresAt = rec.Generation, rec.ExpiresAt.Format(time.RFC3339)
	default:
		perm.Status = uiprotocol.CollabPermissionValid
		perm.Generation, perm.ExpiresAt = rec.Generation, rec.ExpiresAt.Format(time.RFC3339)
	}
	out.Permission = perm
	reason := "受管后台尚未运行：预览仅核对私有登记，确认后才会启动后台并读取真实只读观测。"
	if task != nil {
		reason = "受管后台尚未运行：仅按私有登记核对原任务与修订，无可核实的实时岗位观测；确认只保存本机查看许可，不会启动后台。"
	}
	out.Observation = &uiprotocol.CollabObservationOut{
		Status: uiprotocol.CollabObservationNone, Roles: []uiprotocol.CollabRoleOut{}, Reason: reason,
	}
	return out, nil
}

// coldTaskBinding 从已确认受信登记的私有 cfg.Base()/runtime 读取指定原任务的最小快照，
// 并以真实工程根核对归属；不跟随任意路径，也不根据源码根推断授权。
func coldTaskBinding(binding *managedBinding, taskID string) (uiprotocol.CollabTaskOut, error) {
	var bound uiprotocol.CollabTaskOut
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return bound, errors.New("缺少原任务 ID，已拒绝。")
	}
	if len(binding.cfg.Workspaces) != 1 {
		return bound, errors.New("受管配置必须且只能登记当前工程，已拒绝。")
	}
	if configured := binding.cfg.ResolveWorkspace().ID; configured == "" || configured != binding.paths.WorkspaceID {
		return bound, errors.New("受管配置登记的工作空间标识与当前工程不一致")
	}
	const denied = "无法确认指定的原任务属于当前登记的工程，已拒绝。"
	snap, err := taskruntime.ReadTaskSnapshot(filepath.Join(binding.cfg.Base(), "runtime"), taskID)
	if err != nil {
		switch {
		case errors.Is(err, taskruntime.ErrTaskSnapshotNotFound):
			return bound, errors.New(denied)
		case errors.Is(err, taskruntime.ErrInvalid):
			return bound, errors.New("原任务 ID 不合法，已拒绝。")
		default:
			return bound, errors.New("受管任务状态快照不受信、已损坏或不可读，已拒绝。")
		}
	}
	root := strings.TrimSpace(snap.WorkspaceRoot)
	if root == "" {
		return bound, errors.New(denied)
	}
	real, err := canonicalRoot(root)
	if err != nil || real != binding.paths.Root {
		return bound, errors.New(denied)
	}
	return uiprotocol.CollabTaskOut{TaskID: snap.TaskID, Revision: snap.Revision}, nil
}

// commitColdTaskView 在受管锁内确认冷原任务视图：绝不启动后台或执行所有者；
// 所有登记、宿主清单、授权、期限、许可代次、任务修订与工程归属仍一致时才写查看许可。
func commitColdTaskView(ctx context.Context, binding *managedBinding, opt CollabViewOptions,
	preview *CollabViewPreview, now time.Time) (uiprotocol.CollabLocalViewOut, error) {
	taskID := strings.TrimSpace(opt.TaskID)
	handle, derr := discoverBinding(ctx, binding, ManagedConnectOptions{Root: opt.Root})
	switch {
	case derr == nil:
		_ = handle.Release()
		return uiprotocol.CollabLocalViewOut{}, errors.New("受管后台在确认前已启动，已拒绝旧预览；请重新运行 teda collab enable。")
	case !errors.Is(derr, ErrManagedNotRunning):
		return uiprotocol.CollabLocalViewOut{}, fmt.Errorf("受管后台状态已变化，已拒绝写入：%w", derr)
	}
	local, err := localCollabPreviewWithTask(binding, taskID, now)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	// 完整快照读取可能耗时较长，此后用实际现在判断预览与许可期限。
	now = time.Now()
	if !preview.expiresAt.IsZero() && !now.Before(preview.expiresAt) {
		return uiprotocol.CollabLocalViewOut{}, errors.New("本机预览已过期，已拒绝写入；请重新运行 teda collab enable。")
	}
	if !sameCollabPreview(preview.Out, local) || taskIDOf(local) != taskID {
		return uiprotocol.CollabLocalViewOut{}, errors.New("登记、配置修订、原任务或许可状态在确认前已变化，已拒绝写入；请重新预览确认。")
	}
	rec, err := currentViewPerm(binding.paths.Dir, local.Permission.Generation)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if local.Permission.Status == uiprotocol.CollabPermissionValid {
		if rec == nil || !rec.ExpiresAt.After(now) {
			return uiprotocol.CollabLocalViewOut{}, errors.New("查看许可在确认前已变化，已拒绝写入；请重新预览确认。")
		}
		return local, nil
	}
	next, err := viewperm.Next(rec, local.WorkspaceID, local.ProjectRef, local.ConfigRevision,
		taskIDOf(local), taskRevisionOf(local), now, preview.permissionTo)
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, errors.New("无法构造新的查看许可代次，已拒绝写入。")
	}
	fresh, err := localCollabPreviewWithTask(binding, taskID, time.Now())
	if err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if !sameCollabPreview(local, fresh) || taskIDOf(fresh) != taskID {
		return uiprotocol.CollabLocalViewOut{}, errors.New("原任务、修订、登记身份或许可在写入前已变化，已拒绝写入；请重新预览确认。")
	}
	now = time.Now()
	if _, err := recheckLockedPreview(preview.root, preview, now); err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if err := confirmCollabWriteBoundary(preview, local, now); err != nil {
		return uiprotocol.CollabLocalViewOut{}, err
	}
	if err := viewperm.Save(binding.paths.Dir, next); err != nil {
		return uiprotocol.CollabLocalViewOut{}, errors.New("无法写入查看许可，已有许可保持不变。")
	}
	out := local
	out.Permission = uiprotocol.CollabPermissionOut{
		Status: uiprotocol.CollabPermissionValid, Generation: next.Generation,
		ExpiresAt: next.ExpiresAt.Format(time.RFC3339),
	}
	return out, nil
}

var errHostCollabExpiredSaved = errors.New("宿主现任协作授权代次已到期，已拒绝查看；只读视图不会续期或复活它。")

// validateHostCollabForWrite 拒绝宿主显式关闭（enabled=false）、已撤权或旧代次写入查看许可。
// 配置中的空间、主机标识与当前受信登记的空间、工程必须一致，校验通过后才定位现存账本。
func validateHostCollabForWrite(binding *managedBinding) error {
	return validateHostCollab(binding, time.Time{})
}

// validateHostCollab 用一次 collab.json 读取同时校验配置与账本授权；savedNow 非零时只对已保存任务查看
// 启用现任授权到期检查，普通写入调用保持原行为，collab.json 不存在时仍按既有契约放行。
func validateHostCollab(binding *managedBinding, savedNow time.Time) error {
	if len(binding.cfg.Workspaces) != 1 {
		return errors.New("受管配置必须且只能登记当前工程，已拒绝。")
	}
	dir := binding.paths.Dir
	raw, exists, err := readHostCollabConfig(dir)
	if err != nil {
		if errors.Is(err, errHostCollabRead) {
			return errors.New("无法读取宿主协作配置，已拒绝写入查看许可。")
		}
		return errors.New("宿主协作配置不受信，已拒绝写入查看许可。")
	}
	if !exists {
		return nil
	}
	var cfg hostCollabWriteConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return errors.New("宿主协作配置不合法，已拒绝写入查看许可。")
	}
	if !cfg.Enabled {
		return errors.New("宿主已在 collab.json 中显式停用协作（enabled=false），已拒绝写入查看许可。")
	}
	if !hostCollabIDPattern.MatchString(cfg.SpaceID) || !hostCollabIDPattern.MatchString(cfg.HostID) {
		return errors.New("宿主协作配置的空间或主机标识不合法，已拒绝写入查看许可。")
	}
	if cfg.WorkspaceID != binding.paths.WorkspaceID || cfg.ProjectRef != binding.cfg.Workspaces[0].Ref {
		return errors.New("宿主协作配置与当前登记的空间或工程不一致，已拒绝写入查看许可。")
	}
	if !savedNow.IsZero() && !cfg.ExpiresAt.After(savedNow) {
		return errHostCollabExpiredSaved
	}
	store, err := ledger.ReadExisting(filepath.Join(dir, "collab-ledger", cfg.SpaceID), cfg.SpaceID)
	if errors.Is(err, ledger.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("现存协作账本不受信或已损坏，已拒绝写入查看许可。")
	}
	defer store.Close()
	current, err := store.View(context.Background())
	if err != nil {
		return errors.New("无法读取现存协作账本，已拒绝写入查看许可。")
	}
	var snap struct {
		Pool json.RawMessage `json:"pool,omitempty"`
	}
	if err := json.Unmarshal(current, &snap); err != nil {
		return errors.New("协作账本快照不合法，已拒绝写入查看许可。")
	}
	var state *pool.State
	if len(snap.Pool) == 0 {
		state, err = pool.NewState(pool.Config{Mode: pool.ModeV10})
		if err != nil {
			return errors.New("协作账本状态不合法，已拒绝写入查看许可。")
		}
	} else {
		state, err = pool.RestoreState(snap.Pool)
		if err != nil {
			return errors.New("协作账本状态不合法，已拒绝写入查看许可。")
		}
	}
	for _, auth := range state.Auths {
		if auth == nil || string(auth.SpaceID) != cfg.SpaceID || string(auth.ProjectID) != cfg.ProjectRef {
			continue
		}
		switch {
		case auth.Revoked:
			return errors.New("宿主协作授权已撤权，已拒绝写入查看许可。")
		case auth.Generation > cfg.Generation:
			return errors.New("宿主协作配置代次早于账本记录，已拒绝写入查看许可。")
		case auth.Generation == cfg.Generation && !auth.ExpiresAt.Equal(cfg.ExpiresAt):
			return errors.New("宿主协作配置与账本授权记录不一致，已拒绝写入查看许可。")
		}
	}
	for _, h := range state.Hosts {
		if h != nil && string(h.SpaceID) == cfg.SpaceID && string(h.ProjectID) == cfg.ProjectRef &&
			string(h.HostID) == cfg.HostID && h.Revoked {
			return errors.New("宿主已撤权，已拒绝写入查看许可。")
		}
	}
	return nil
}

func currentViewPerm(dir string, previewGeneration uint64) (*viewperm.Record, error) {
	rec, err := viewperm.Load(dir)
	if errors.Is(err, viewperm.ErrNotExist) {
		if previewGeneration != 0 {
			return nil, errors.New("查看许可在确认前已变化，已拒绝写入；请重新预览确认。")
		}
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("查看许可文件不受信或已损坏，已拒绝写入；请检查受管私有目录权限。")
	}
	if rec.Generation != previewGeneration {
		return nil, errors.New("查看许可代次在确认前已变化，已拒绝写入；请重新预览确认。")
	}
	return &rec, nil
}

func sameCollabPreview(a, b uiprotocol.CollabLocalViewOut) bool {
	if a.WorkspaceID != b.WorkspaceID || a.ProjectRef != b.ProjectRef || a.ConfigRevision != b.ConfigRevision ||
		a.Permission.Status != b.Permission.Status || a.Permission.Generation != b.Permission.Generation {
		return false
	}
	return a.Permission.ExpiresAt == b.Permission.ExpiresAt &&
		taskIDOf(a) == taskIDOf(b) && taskRevisionOf(a) == taskRevisionOf(b)
}

func taskIDOf(out uiprotocol.CollabLocalViewOut) string {
	if out.Task == nil {
		return ""
	}
	return out.Task.TaskID
}

func taskRevisionOf(out uiprotocol.CollabLocalViewOut) uint64 {
	if out.Task == nil {
		return 0
	}
	return out.Task.Revision
}

func localProjectLabel(label, ref string) string {
	clean := strings.TrimSpace(label)
	if clean == "" || strings.ContainsAny(clean, `/\`) || clean == "." || clean == ".." {
		clean = ref
	}
	if clean == "" {
		clean = "workspace"
	}
	return clean
}

func writeCollabPreview(out io.Writer, preview *CollabViewPreview) {
	p := preview.Out
	fmt.Fprintf(out, "项目：%s（%s）\n", p.ProjectLabel, p.ProjectRef)
	fmt.Fprintf(out, "私有身份：workspace_id=%s project_ref=%s config_revision=%s\n", p.WorkspaceID, p.ProjectRef, p.ConfigRevision)
	if p.Task != nil {
		fmt.Fprintf(out, "原任务：%s（修订 %d）\n", p.Task.TaskID, p.Task.Revision)
	}
	fmt.Fprintln(out, "范围：仅本机只读查看（无远程写 API，不授予执行权限）")
	if p.Permission.Status == uiprotocol.CollabPermissionValid && p.Permission.ExpiresAt != "" {
		fmt.Fprintf(out, "查看许可：有效（代次 %d，到期 %s）\n", p.Permission.Generation, p.Permission.ExpiresAt)
	} else {
		fmt.Fprintf(out, "查看许可：%s；确认后新代次有效至 %s\n", p.Permission.Status, preview.permissionTo.Format(time.RFC3339))
	}
	if p.Observation != nil {
		fmt.Fprintf(out, "宿主观测：%s", p.Observation.Status)
		if p.Observation.Reason != "" {
			fmt.Fprintf(out, "（%s）", p.Observation.Reason)
		}
		fmt.Fprintln(out)
		if p.Observation.Authorization.ExpiresAt != "" {
			fmt.Fprintf(out, "宿主授权到期：%s\n", p.Observation.Authorization.ExpiresAt)
		}
	}
	fmt.Fprintln(out, "费用：0（本机只读查看不扣费、不发起模型请求）")
	fmt.Fprintln(out, "跨机：关闭（仅限当前本机）")
	fmt.Fprint(out, "确认开启本机只读查看？按 y 确认，n/Esc 拒绝，? 查看提示：")
}

func promptCollabConfirm(in io.Reader, out io.Writer) (bool, error) {
	reader := bufio.NewReader(in)
	f, ok := in.(*os.File)
	if !ok || !term.IsTerminal(f.Fd()) {
		return false, errors.New("确认输入必须来自本机终端，已拒绝。")
	}
	old, err := term.MakeRaw(f.Fd())
	if err != nil {
		return false, errors.New("无法切换到终端单键确认模式，已拒绝。")
	}
	defer func() { _ = term.Restore(f.Fd(), old) }()
	for {
		b, err := reader.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			return false, errors.New("无法读取确认输入，已拒绝。")
		}
		switch b {
		case 'y', 'Y':
			fmt.Fprintln(out)
			return true, nil
		case 'n', 'N', 0x1b, 0x04:
			fmt.Fprintln(out)
			return false, nil
		case '?':
			fmt.Fprintln(out)
			fmt.Fprintln(out, "提示：y 确认并写入本机只读查看许可；n 或 Esc 拒绝；输入 ? 不会确认。")
			fmt.Fprint(out, "确认开启本机只读查看？按 y 确认，n/Esc 拒绝，? 查看提示：")
		default:
		}
	}
}
