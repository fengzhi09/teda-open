package backend

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/collab/ledger"
	"teda/internal/collab/pool"
	"teda/internal/collab/viewperm"
	"teda/internal/uiprotocol"
)

// errCollabHostDisabled 表示宿主在 collab.json 中显式写下了 enabled=false：这是明确停用，不是尚未配置。
var errCollabHostDisabled = errors.New("协作配置已显式停用")

// collabLocalView 是 ui.collab.local_view 的处理函数，只对本机原生命令开放，全程不写任何文件。
// 它先按受信登记表核对后台身份、登记工程与原任务，再核对宿主进程落盘的查看许可。宿主授权被拒、已撤或已到期
// 无论许可是否有效都如实报告或拒绝，不会被折叠成正常开启的空视图；只有许可有效时才给出岗位数据。
func (s *Service) collabLocalView(ctx context.Context, args uiprotocol.CollabLocalViewArgs) (uiprotocol.CollabLocalViewOut, *uiprotocol.Problem) {
	out := uiprotocol.CollabLocalViewOut{}
	if clientChannelOf(ctx) != "native" {
		return out, problem(uiprotocol.CodeAccessDenied, "本机协作只读视图只对本机原生命令开放。", false)
	}
	denied := func(message string) (uiprotocol.CollabLocalViewOut, *uiprotocol.Problem) {
		return out, problem(uiprotocol.CodeAccessDenied, message, false)
	}
	now := time.Now()
	if strings.TrimSpace(s.cfg.CollabConfigPath) == "" || s.tasks == nil || s.workspaceIdentity().ReadOnly {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台没有可核对的受管私有登记，本机协作只读视图不可用。", false)
	}
	host, err := readCollabHostConfig(s.cfg.CollabConfigPath, now)
	if err != nil && !errors.Is(err, errCollabDisabled) {
		if errors.Is(err, errCollabHostDisabled) {
			return denied("宿主协作配置已显式停用（enabled=false），已拒绝开启或查看。")
		}
		return out, collabProblem(ctx, err)
	}
	project, prob := s.collabLocalProject(host)
	if prob != nil {
		return out, prob
	}
	out.WorkspaceID, out.ProjectRef = s.WorkspaceID(), project.Ref
	out.ProjectLabel, out.ConfigRevision = s.tasks.workspaceDisplayLabel(project), s.tasks.configRevision
	if args.TaskID != "" {
		bound, bindProb := s.collabBindTask(ctx, args.TaskID, project.Ref)
		if bindProb != nil {
			return out, bindProb
		}
		out.Task = bound
	}
	rec, err := viewperm.Load(filepath.Dir(s.cfg.CollabConfigPath))
	var taskRevision uint64
	if out.Task != nil {
		taskRevision = out.Task.Revision
	}
	switch {
	case errors.Is(err, viewperm.ErrNotExist):
		out.Permission.Status = uiprotocol.CollabPermissionAbsent
	case err != nil:
		return denied("查看许可文件不受信或已损坏，已拒绝查看；请本机用户重新运行 teda collab enable。")
	case !rec.Bound(out.WorkspaceID, out.ProjectRef, out.ConfigRevision, args.TaskID, taskRevision):
		out.Permission.Status = uiprotocol.CollabPermissionStale
	case !rec.ExpiresAt.After(now):
		out.Permission.Status = uiprotocol.CollabPermissionExpired
	default:
		out.Permission.Status = uiprotocol.CollabPermissionValid
	}
	if err == nil {
		out.Permission.Generation, out.Permission.ExpiresAt = rec.Generation, stamp(rec.ExpiresAt)
	}
	observation, prob := s.collabObservation(ctx, host, project.Ref, now)
	if prob != nil {
		return out, prob
	}
	if out.Permission.Status != uiprotocol.CollabPermissionValid {
		// 许可无效时不给出岗位数据，只保留观测状态与原因。
		observation.Roles = []uiprotocol.CollabRoleOut{}
		if observation.Reason == "" {
			observation.Reason = "查看许可尚未有效：不显示岗位数据，当前为空视图。"
		}
	}
	out.Observation = observation
	return out, nil
}

// collabLocalProject 取本机视图绑定的登记工程。给出宿主配置时沿用其中的 project_ref，并要求它与后台工作空间一致；
// 没有宿主配置时只接受恰好登记一个工程的后台，未登记或登记多个工程都拒绝猜测。
func (s *Service) collabLocalProject(host *collabConfig) (*TaskWorkspace, *uiprotocol.Problem) {
	ref := ""
	if host != nil {
		ref = host.ProjectRef
	} else if len(s.tasks.cfg.Workspaces) == 1 {
		ref = s.tasks.cfg.Workspaces[0].Ref
	} else {
		return nil, problem(uiprotocol.CodeAccessDenied, "当前后台没有登记唯一工程，无法确定本机协作只读视图绑定的工程，已拒绝。", false)
	}
	project := s.collabProject(ref)
	if project == nil || (host != nil && host.WorkspaceID != s.WorkspaceID()) {
		return nil, problem(uiprotocol.CodeAccessDenied, "协作配置的 workspace_id 或登记工程与当前后台不一致，已拒绝。", false)
	}
	return project, nil
}

// readCollabHostConfig 读取宿主 collab.json 并区分“尚未配置”与“显式停用”：文件不存在返回 errCollabDisabled，
// enabled=false 返回 errCollabHostDisabled；其余受信与取值校验与 ui.collab.get 完全一致。
func readCollabHostConfig(path string, now time.Time) (*collabConfig, error) {
	cfg, err := readCollabConfigFile(path)
	if err != nil {
		if errors.Is(err, errCollabDisabled) {
			return nil, errCollabDisabled
		}
		return nil, err
	}
	if !cfg.Enabled {
		return nil, errCollabHostDisabled
	}
	if err := validateCollabConfig(cfg, now); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// collabObservation 把现存账本只读投影为岗位视图。宿主没有配置、现任代次到期或账本尚未保存授权时如实说明原因并给出
// 空视图；配置被拒、授权已撤、代次或记录冲突沿用 ui.collab.get 的同一套校验并拒绝。回放只在刚还原的内存状态上进行，
// 账本以 mode=ro 打开，既不新建也不写入，因此不会续期或复活任何授权与心跳。
func (s *Service) collabObservation(ctx context.Context, host *collabConfig, projectRef string, now time.Time) (*uiprotocol.CollabObservationOut, *uiprotocol.Problem) {
	obs := &uiprotocol.CollabObservationOut{Roles: []uiprotocol.CollabRoleOut{}}
	if host == nil {
		obs.Status, obs.Reason = uiprotocol.CollabObservationNone, "宿主未提供受信协作配置 collab.json：没有可观测的岗位与实例，当前为空视图。"
		return obs, nil
	}
	obs.SpaceID, obs.HostID = host.SpaceID, host.HostID
	obs.Authorization = uiprotocol.CollabAuthorizationOut{Generation: host.Generation, ExpiresAt: stamp(host.ExpiresAt)}
	if !host.ExpiresAt.After(now) {
		obs.Status, obs.Authorization.Status = uiprotocol.CollabObservationExpired, uiprotocol.CollabAuthorizationExpired
		obs.Reason = "宿主现任授权代次已到期：岗位已移出视图，只读视图不会续期或复活它。"
		return obs, nil
	}
	store, err := ledger.ReadExisting(filepath.Join(filepath.Dir(s.cfg.CollabConfigPath), collabLedgerDirName, host.SpaceID), host.SpaceID)
	if errors.Is(err, ledger.ErrNotExist) {
		if !host.ExpiresAt.After(now) {
			obs.Status, obs.Authorization.Status = uiprotocol.CollabObservationExpired, uiprotocol.CollabAuthorizationExpired
			obs.Reason = "宿主现任授权代次已到期：岗位已移出视图，只读视图不会续期或复活它。"
			return obs, nil
		}
		obs.Status, obs.Reason = uiprotocol.CollabObservationNone, "协作账本尚未建立：后台还没有保存过宿主观测，当前为空视图。"
		return obs, nil
	}
	if err != nil {
		return nil, collabLedgerProblem(ctx, err)
	}
	defer store.Close()
	current, err := store.View(ctx)
	if err != nil {
		return nil, collabLedgerProblem(ctx, err)
	}
	state, err := restoreCollabPool(current)
	if err != nil {
		return nil, collabProblem(ctx, err)
	}
	creds := pool.Credentials{
		SpaceID: pool.SpaceID(host.SpaceID), ProjectID: pool.ProjectID(projectRef), HostID: pool.HostID(host.HostID),
		Generation: host.Generation,
	}
	if collabForeignRecord(state, creds.SpaceID) {
		return nil, collabProblem(ctx, errCollabSpaceMismatch)
	}
	auth := collabLedgerAuth(state, creds)
	// 拒绝顺序固定为：授权已撤、配置代次旧于账本、主机已撤；它们优先于到期与空视图，不能被折叠成正常结果。
	if auth != nil {
		switch {
		case auth.Revoked:
			return nil, collabProblem(ctx, pool.ErrAuthorizationRevoked)
		case auth.Generation > creds.Generation:
			return nil, collabProblem(ctx, pool.ErrStaleGeneration)
		}
	}
	for _, h := range state.Hosts {
		if h.SpaceID == creds.SpaceID && h.ProjectID == creds.ProjectID && h.HostID == creds.HostID && h.Revoked {
			return nil, collabProblem(ctx, pool.ErrHostRevoked)
		}
	}
	if auth != nil && auth.Generation == creds.Generation && !auth.ExpiresAt.Equal(host.ExpiresAt) {
		return nil, collabProblem(ctx, errCollabRecordConflict)
	}
	if !host.ExpiresAt.After(now) || (auth != nil && auth.Generation == creds.Generation && !auth.ExpiresAt.After(now)) {
		obs.Status, obs.Authorization.Status = uiprotocol.CollabObservationExpired, uiprotocol.CollabAuthorizationExpired
		obs.Reason = "宿主现任授权代次已到期：岗位已移出视图，只读视图不会续期或复活它。"
		return obs, nil
	}
	if auth == nil || auth.Generation < creds.Generation {
		// 配置代次尚未写入账本：只读投影绝不在这里换发或登记，明确给出空状态。
		obs.Status, obs.Reason = uiprotocol.CollabObservationNone, "协作账本中还没有该现任代次的授权记录：后台尚未保存宿主观测，当前为空视图。"
		return obs, nil
	}
	// 只读现有状态：岗位、授予与心跳都来自已持久化记录，不调用 applyCollabConfig 伪造新代次或观测。
	views, err := state.ListRoles(creds, now)
	if err == nil {
		err = rejectNarrowedCollabRoles(views, host.Roles)
	}
	if err != nil {
		return nil, collabProblem(ctx, err)
	}
	obs.Status, obs.Authorization.Status = uiprotocol.CollabObservationActive, uiprotocol.CollabAuthorizationActive
	for _, view := range views {
		obs.Roles = append(obs.Roles, uiprotocol.CollabRoleOut{
			RoleID: string(view.RoleID), Revision: view.Revision,
			OnlineInstances: view.OnlineInstances, AvailableCapacity: view.AvailableCapacity,
		})
	}
	obs.Reason = collabIdleReason(host, views)
	return obs, nil
}

// collabLedgerProblem 把只读打开或读取现存账本的失败折叠为稳定错误体；坏账本如实报告，不修复也不忽略。
func collabLedgerProblem(ctx context.Context, err error) *uiprotocol.Problem {
	if errors.Is(err, ledger.ErrUnsafeDir) || errors.Is(err, ledger.ErrFormat) || errors.Is(err, ledger.ErrCorrupt) {
		return problem(uiprotocol.CodeAccessDenied, "现存协作账本不合法：目录或文件不受信、格式不符或记录损坏，已拒绝；只读视图不修复也不重建账本。", false)
	}
	return collabProblem(ctx, err)
}

// collabIdleReason 说明有效授权下为什么没有在线实例或可执行容量；有在线实例时为空。
func collabIdleReason(host *collabConfig, views []pool.RoleView) string {
	for _, view := range views {
		if view.OnlineInstances > 0 {
			return ""
		}
	}
	switch {
	case len(host.Roles) == 0:
		return "宿主协作配置没有声明岗位。"
	case len(host.Instances) == 0:
		return "宿主协作配置没有声明实例，岗位没有可执行来源。"
	default:
		return "已声明实例的保存心跳均已到期：当前没有在线实例，不显示可执行容量。"
	}
}
