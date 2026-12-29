package backend

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/collab/ledger"
	"teda/internal/collab/pool"
	"teda/internal/uiprotocol"
)

// collabFuncPrefix 是协作函数名共有的前缀：现有 ui.collab.get 与 ui.collab.local_view 都在它之下，
// 以后新增的协作函数自动落入同一边界，不另维护名单。
const collabFuncPrefix = "ui.collab."

// isCollabFunction 报告函数名是否属于协作函数。协作函数只对本机原生命令开放：HTTP 层据此拒绝带浏览器标记的请求，
// 处理函数与 collabReadBinding 再各自复核客户端通道，不依赖 HTTP 层已经拒绝。
func isCollabFunction(funcName string) bool {
	return strings.HasPrefix(funcName, collabFuncPrefix)
}

// collabReadBinding 核对一次聚合只读（如 L5 周期治理）所依赖的协作绑定，只对本机原生命令开放。
// 调用方在聚合读之前和之后各调用一次：任一次返回 Problem，或两次得到的配置与登记工程不一致，都必须丢弃本次读取结果，
// 不得沿用前一次的绑定。全部通过时返回当前受信宿主配置，以及它按受信登记表绑定的当前登记工程；请求不能指定其中任何一项。
//
// 依次拒绝：客户端通道不是 native；协作配置缺失、未显式启用、不受信或取值无效；没有任务服务可核对登记工程；
// 配置的 workspace_id 与后台实际工作空间不一致，或 project_ref 不是真实根仍有效的当前登记工程；配置的现任代次已到期；
// 现存账本缺失或不可读，账本中的授权代次或到期时间与配置不一致，授权已撤，或主机已停单。
// 非 native 通道与未登记工程在打开账本之前拒绝；本函数只查受信登记表，不加载任务。
//
// 全程只读：账本只用 ledger.ReadExisting 与 View 打开，缺失即报告不可用；绝不创建、写入、回放宿主配置或心跳，
// 也不换发授权或登记岗位。配置回放只在 ui.collab.get 的写事务内进行。
func (s *Service) collabReadBinding(ctx context.Context) (collabConfig, *TaskWorkspace, *uiprotocol.Problem) {
	if clientChannelOf(ctx) != "native" {
		return collabConfig{}, nil, problem(uiprotocol.CodeAccessDenied, "协作只读绑定只对本机原生命令开放。", false)
	}
	now := time.Now()
	cfg, err := loadCollabConfig(s.cfg.CollabConfigPath)
	if err == nil {
		err = validateCollabConfig(cfg, now)
	}
	if err != nil {
		return collabConfig{}, nil, collabProblem(ctx, err)
	}
	// 与 ui.collab.get 相同：配置必须与后台实际的工作空间、以及任务服务受信登记表中的工程精确一致，不按工作路径推断任何授权。
	if s.tasks == nil {
		return collabConfig{}, nil, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台没有任务服务，无法核对协作配置登记的工程，已拒绝。", false)
	}
	project := s.collabProject(cfg.ProjectRef)
	if cfg.WorkspaceID != s.WorkspaceID() || project == nil {
		message := fmt.Sprintf("协作配置的 workspace_id（当前后台为 %s）或登记工程与当前后台不一致，已拒绝。", s.WorkspaceID())
		return collabConfig{}, nil, problem(uiprotocol.CodeAccessDenied, message, false)
	}
	if !cfg.ExpiresAt.After(now) {
		return collabConfig{}, nil, collabProblem(ctx, pool.ErrAuthorizationExpired)
	}
	state, prob := s.collabExistingPool(ctx, cfg.SpaceID)
	if prob != nil {
		return collabConfig{}, nil, prob
	}
	// 现任授权按账本读取返回后的时间复核：collabExistingPool 可能排队，沿用打开账本前的 now 会放过
	// 排队期间已跨过有效期的请求。
	if prob := validateCollabReadAuth(ctx, state, cfg, project.Ref, time.Now()); prob != nil {
		return collabConfig{}, nil, prob
	}
	return cfg, project, nil
}

// collabExistingPool 只读打开配置所属空间的现存账本并还原 pool 状态。账本目录或数据库文件不存在时报告不可用，不新建；
// 其余打开、读取与还原失败沿用只读投影的同一套折叠，不修复也不重建。
func (s *Service) collabExistingPool(ctx context.Context, spaceID string) (*pool.State, *uiprotocol.Problem) {
	store, err := ledger.ReadExisting(filepath.Join(filepath.Dir(s.cfg.CollabConfigPath), collabLedgerDirName, spaceID), spaceID)
	if errors.Is(err, ledger.ErrNotExist) {
		return nil, problem(uiprotocol.CodeCapabilityUnavailable, "协作账本尚未建立：没有可核对的现任授权记录，聚合只读不可用。", false)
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
	return state, nil
}

// validateCollabReadAuth 核对现存账本中的授权与当前配置一致。账本只能累加授权，只读路径不换发：
// 现任代次尚未写入账本时如实报告不可用。拒绝顺序与只读投影一致，授权已撤、配置代次旧于账本、主机已停单
// 优先于其余判断，不被折叠成其他结果。
func validateCollabReadAuth(ctx context.Context, state *pool.State, cfg collabConfig, projectRef string, now time.Time) *uiprotocol.Problem {
	creds := pool.Credentials{
		SpaceID: pool.SpaceID(cfg.SpaceID), ProjectID: pool.ProjectID(projectRef), HostID: pool.HostID(cfg.HostID),
		Generation: cfg.Generation,
	}
	if collabForeignRecord(state, creds.SpaceID) {
		return collabProblem(ctx, errCollabSpaceMismatch)
	}
	auth := collabLedgerAuth(state, creds)
	if auth != nil {
		switch {
		case auth.Revoked:
			return collabProblem(ctx, pool.ErrAuthorizationRevoked)
		case auth.Generation > creds.Generation:
			return collabProblem(ctx, pool.ErrStaleGeneration)
		}
	}
	for _, host := range state.Hosts {
		if host.SpaceID == creds.SpaceID && host.ProjectID == creds.ProjectID && host.HostID == creds.HostID && host.Revoked {
			return collabProblem(ctx, pool.ErrHostRevoked)
		}
	}
	switch {
	case auth == nil || auth.Generation < creds.Generation:
		return problem(uiprotocol.CodeCapabilityUnavailable, "协作账本中还没有该现任代次的授权记录：现任授权无法核对，聚合只读不可用。", false)
	case !auth.ExpiresAt.Equal(cfg.ExpiresAt):
		// 同一代次再次出现：到期时间必须与账本记录完全一致，否则视为伪造。
		return collabProblem(ctx, errCollabRecordConflict)
	case !auth.ExpiresAt.After(now):
		return collabProblem(ctx, pool.ErrAuthorizationExpired)
	}
	// 现成核权：ListRoles 经 pool 的主机认证再核一次代次、撤权、到期与主机停单；岗位视图只用于核权，不外传。
	if _, err := state.ListRoles(creds, now); err != nil {
		return collabProblem(ctx, err)
	}
	return nil
}
