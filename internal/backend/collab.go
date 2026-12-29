package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"teda/internal/collab/fileowner"
	"teda/internal/collab/ledger"
	"teda/internal/collab/meet"
	"teda/internal/collab/pool"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

// 协作岗位视图的受信边界只有宿主：collab.json 由宿主维护，并只经受信启动注入 backend.Config，
// 是协作空间、登记工程、本机主机、现任代次、允许的岗位与实例以及宿主实际观察到的心跳的唯一来源。
// 请求不能指定其中任何一项，也不能指定该文件的位置。后台先核对它与当前后台身份精确一致，
// 再把其中记录回放到与空间绑定的账本，最后用 pool.ListRoles 生成视图。
const (
	// collabConfigMaxBytes 是 collab.json 的字节上限。
	collabConfigMaxBytes = 32 << 10
	// collabLedgerDirName 是 collab.json 同目录下存放空间账本的子目录名；每个协作空间占一个子目录。
	collabLedgerDirName = "collab-ledger"
	// collabMaxRoles 与 collabMaxInstances 限制单份配置登记的岗位定义与实例数量。
	collabMaxRoles     = 64
	collabMaxInstances = 16
	// collabMaxCapacity 限制单个实例声明的容量。
	collabMaxCapacity = 64
)

// collabIDPattern 约束协作空间、主机、岗位与实例标识：字母或数字开头，只含字母、数字、点、下划线与连字符。
// 协作空间标识同时用作账本子目录名，因此不得含路径分隔符。
var collabIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// 协作错误类别。对外统一折叠为稳定错误码，消息不回显路径、配置内容或底层错误文本。
var (
	errCollabDisabled        = errors.New("协作配置缺失或未启用")
	errCollabConfigUnsafe    = errors.New("协作配置文件或其所在目录不受信")
	errCollabConfigMalformed = errors.New("协作配置内容无效")
	errCollabSpaceMismatch   = errors.New("协作配置与账本不属于同一协作空间")
	errCollabRecordConflict  = errors.New("协作配置与账本记录冲突")
)

// collabRoleRef 是一个岗位定义：岗位标识与修订。
type collabRoleRef struct {
	RoleID   string `json:"role_id"`
	Revision uint64 `json:"revision"`
}

// collabHeartbeat 是宿主实际观察到的一次心跳。后台按 at 与 expires_at 的原值回放，
// 到期时刻不随查看、回放或后台重启而顺延。
type collabHeartbeat struct {
	Seq       uint64    `json:"seq"`
	At        time.Time `json:"at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// collabInstance 是宿主允许的一个实例：稳定标识、容量、绑定的岗位修订以及宿主对它的观察。
// 没有 heartbeat 的实例视为宿主未观察，不可用。
type collabInstance struct {
	InstanceID string           `json:"instance_id"`
	Capacity   int              `json:"capacity"`
	Roles      []collabRoleRef  `json:"roles"`
	Heartbeat  *collabHeartbeat `json:"heartbeat,omitempty"`
}

// collabMeetingConfig 是受信宿主维护的开工会配置，是开工会规则与必需岗位的唯一来源，请求不能指定其中任何一项。
// governance_rules 与 bsp_rules 来源独立：前者始终参与判定，后者只在套件标识与修订同目标实际绑定的套件
// 精确一致时参与。required_roles 列出必须到会的岗位标识，修订取当前允许的岗位定义；
// host_agrees 与 budget_ok 是宿主对召开的意见与预算结论。meet.Rule 没有 JSON 标签，规则按导出字段名书写。
type collabMeetingConfig struct {
	Enabled         bool            `json:"enabled"`
	GovernanceRules []meet.Rule     `json:"governance_rules,omitempty"`
	BSPRules        []collabBSPRule `json:"bsp_rules,omitempty"`
	RequiredRoles   []string        `json:"required_roles,omitempty"`
	HostAgrees      bool            `json:"host_agrees"`
	BudgetOK        bool            `json:"budget_ok"`
}

// collabBSPRule 是业务套件（Business Suite Package，BSP）的一条开工会规则，只在目标实际绑定的套件
// 标识与修订都精确一致时参与判定。
type collabBSPRule struct {
	SuiteID       string    `json:"suite_id"`
	SuiteRevision string    `json:"suite_revision"`
	Rule          meet.Rule `json:"rule"`
}

// collabConfig 是受信宿主维护的 collab.json，只保留授权与岗位所需的最小字段，不含任何令牌。
// meeting 可选：缺省或未显式启用时后台拒绝 ui.collab.meet。
type collabConfig struct {
	Enabled       bool                   `json:"enabled"`
	WorkspaceID   string                 `json:"workspace_id"`
	ProjectRef    string                 `json:"project_ref"`
	SpaceID       string                 `json:"space_id"`
	HostID        string                 `json:"host_id"`
	Generation    uint64                 `json:"generation"`
	ExpiresAt     time.Time              `json:"expires_at"`
	Roles         []collabRoleRef        `json:"roles"`
	Instances     []collabInstance       `json:"instances"`
	HostHeartbeat *collabHeartbeat       `json:"host_heartbeat,omitempty"`
	Meeting       *collabMeetingConfig   `json:"meeting,omitempty"`
	ProjectPlan   *projectPlanPermission `json:"project_plan,omitempty"`
}

// collabGet 是 ui.collab.get 的处理函数，只对本机原生命令开放。任何校验失败都在打开账本前拒绝，
// 因此不会写入；现任代次过期时岗位移出视图，同样不读写账本。
func (s *Service) collabGet(ctx context.Context, args uiprotocol.CollabGetArgs) (out uiprotocol.CollabGetOut, prob *uiprotocol.Problem) {
	if clientChannelOf(ctx) != "native" {
		return out, problem(uiprotocol.CodeAccessDenied, "协作岗位视图只对本机原生命令开放。", false)
	}
	now := time.Now()
	cfg, err := loadCollabConfig(s.cfg.CollabConfigPath)
	if err == nil {
		err = validateCollabConfig(cfg, now)
	}
	if err != nil {
		return out, collabProblem(ctx, err)
	}
	out = uiprotocol.CollabGetOut{
		WorkspaceID: s.WorkspaceID(),
		SpaceID:     cfg.SpaceID,
		ProjectRef:  cfg.ProjectRef,
		HostID:      cfg.HostID,
		Authorization: uiprotocol.CollabAuthorizationOut{
			Generation: cfg.Generation,
			ExpiresAt:  stamp(cfg.ExpiresAt),
		},
		Roles: []uiprotocol.CollabRoleOut{},
	}
	// 配置必须与后台实际的工作空间、以及任务服务受信登记表中的工程精确一致；不按工作路径推断任何授权。
	// 没有任务服务就没有可核对的登记工程：在读任务和账本之前拒绝。
	if s.tasks == nil {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "当前后台没有任务服务，无法核对协作配置登记的工程，已拒绝。", false)
	}
	project := s.collabProject(cfg.ProjectRef)
	if cfg.WorkspaceID != out.WorkspaceID || project == nil {
		message := fmt.Sprintf("协作配置的 workspace_id（当前后台为 %s）或登记工程与当前后台不一致，已拒绝。", out.WorkspaceID)
		return out, problem(uiprotocol.CodeAccessDenied, message, false)
	}
	if args.TaskID != "" {
		bound, bindProb := s.collabBindTask(ctx, args.TaskID, cfg.ProjectRef)
		if bindProb != nil {
			return out, bindProb
		}
		out.Task = bound
	}
	if !cfg.ExpiresAt.After(now) {
		// 现任代次已到期：岗位移出视图，不回放记录，也不触碰账本。
		out.Authorization.Status = uiprotocol.CollabAuthorizationExpired
		return out, nil
	}
	roles, err := s.reconcileCollabPool(ctx, cfg, project.Ref, now)
	if err != nil {
		return out, collabProblem(ctx, err)
	}
	out.Authorization.Status = uiprotocol.CollabAuthorizationActive
	out.Roles = roles
	return out, nil
}

// collabProject 按 ref 取协作配置登记的工程，沿用方案评审把后台身份映射到登记工程的受信做法：
// 只承认任务服务受信登记表中的工程，真实登记路径非空，且自本次后台启动后指向它的软链没有被换目标。
// 不经 s.cfg.Workspace 推断工程：显式 workspace_id 未配 root 时它是私有看板目录，并非获准工程。
// 没有任务服务、工程未登记或登记已失效时返回 nil。
func (s *Service) collabProject(projectRef string) *TaskWorkspace {
	if s.tasks == nil {
		return nil
	}
	workspace := s.tasks.workspaces[projectRef]
	if workspace == nil || cleanRealPath(workspace.Root) == "" || !s.tasks.workspaceAliasCurrent(workspace) {
		return nil
	}
	return workspace
}

// collabBindTask 取真实任务，并要求它所属的登记工程与协作配置登记的工程是同一个。
func (s *Service) collabBindTask(ctx context.Context, taskID, projectRef string) (*uiprotocol.CollabTaskOut, *uiprotocol.Problem) {
	if prob := s.tasks.require(); prob != nil {
		return nil, prob
	}
	view, prob := s.tasks.loadTask(ctx, taskID)
	if prob != nil {
		return nil, prob
	}
	if project := s.tasks.workspaceForRoot(view.SourceRoot); project == nil || project.Ref != projectRef {
		return nil, problem(uiprotocol.CodeAccessDenied, "任务不属于协作配置登记的工程，已拒绝。", false)
	}
	return &uiprotocol.CollabTaskOut{TaskID: view.ID, Revision: view.Revision}, nil
}

// loadCollabConfig 读取受信启动注入的 collab.json。路径为空、文件不存在或未显式启用时返回 errCollabDisabled，
// 调用方据此拒绝且不创建账本。
func loadCollabConfig(path string) (collabConfig, error) {
	if strings.TrimSpace(path) == "" {
		return collabConfig{}, errCollabDisabled
	}
	cfg, err := readCollabConfigFile(path)
	if err != nil {
		return collabConfig{}, err
	}
	if !cfg.Enabled {
		return collabConfig{}, errCollabDisabled
	}
	return cfg, nil
}

// readCollabConfigFile 严格读取 collab.json：绝对路径；所在目录是当前用户所有的 0700 真实目录；
// 文件是当前用户所有的 0600 普通文件而非符号链接；长度不超过 collabConfigMaxBytes；
// JSON 不接受未知字段与尾随内容。不满足时返回 errCollabConfigUnsafe 或 errCollabConfigMalformed。
func readCollabConfigFile(path string) (collabConfig, error) {
	var cfg collabConfig
	if !filepath.IsAbs(path) {
		return cfg, errCollabConfigUnsafe
	}
	if err := checkCollabPrivateDir(filepath.Dir(path)); err != nil {
		return cfg, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, errCollabDisabled
	}
	if err != nil {
		return cfg, errCollabConfigUnsafe
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !fileowner.Current(info) {
		return cfg, errCollabConfigUnsafe
	}
	if info.Size() > collabConfigMaxBytes {
		return cfg, errCollabConfigMalformed
	}
	file, err := os.Open(path)
	if err != nil {
		return cfg, errCollabConfigUnsafe
	}
	defer file.Close()
	// 打开后核对句柄仍指向刚才检查过的文件，避免检查与打开之间文件被替换。
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return cfg, errCollabConfigUnsafe
	}
	raw, err := io.ReadAll(io.LimitReader(file, collabConfigMaxBytes+1))
	if err != nil {
		return cfg, errCollabConfigUnsafe
	}
	if len(raw) > collabConfigMaxBytes {
		return cfg, errCollabConfigMalformed
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, errCollabConfigMalformed
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return cfg, errCollabConfigMalformed
	}
	return cfg, nil
}

// checkCollabPrivateDir 要求 dir 是当前用户所有的 0700 真实目录；符号链接、权限过宽或属于其他用户时拒绝。
func checkCollabPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || !fileowner.Current(info) {
		return errCollabConfigUnsafe
	}
	return nil
}

// validateCollabConfig 核对配置取值：标识合法、无重复、实例岗位属于已允许的岗位定义、心跳记录自洽。
func validateCollabConfig(cfg collabConfig, now time.Time) error {
	if !collabIDPattern.MatchString(cfg.SpaceID) || !collabIDPattern.MatchString(cfg.HostID) {
		return errCollabConfigMalformed
	}
	if strings.TrimSpace(cfg.WorkspaceID) == "" || strings.TrimSpace(cfg.ProjectRef) == "" ||
		cfg.Generation == 0 || cfg.ExpiresAt.IsZero() {
		return errCollabConfigMalformed
	}
	if len(cfg.Roles) > collabMaxRoles || len(cfg.Instances) > collabMaxInstances {
		return errCollabConfigMalformed
	}
	allowed := make(map[collabRoleRef]bool, len(cfg.Roles))
	for _, role := range cfg.Roles {
		if !collabIDPattern.MatchString(role.RoleID) || role.Revision == 0 || allowed[role] {
			return errCollabConfigMalformed
		}
		allowed[role] = true
	}
	instances := make(map[string]bool, len(cfg.Instances))
	for _, inst := range cfg.Instances {
		if !collabIDPattern.MatchString(inst.InstanceID) || instances[inst.InstanceID] ||
			inst.Capacity <= 0 || inst.Capacity > collabMaxCapacity || len(inst.Roles) > collabMaxRoles {
			return errCollabConfigMalformed
		}
		instances[inst.InstanceID] = true
		for _, role := range inst.Roles {
			if !allowed[role] {
				return errCollabConfigMalformed
			}
		}
		if err := validateCollabHeartbeat(inst.Heartbeat, now); err != nil {
			return err
		}
	}
	if err := validateCollabHeartbeat(cfg.HostHeartbeat, now); err != nil {
		return err
	}
	return validateCollabMeeting(cfg)
}

// validateCollabMeeting 核对开工会配置：规则可判定，BSP 规则标明套件标识与修订，
// 必需岗位属于已允许的岗位定义且不重复。没有 meeting 时不做任何要求。
func validateCollabMeeting(cfg collabConfig) error {
	if cfg.Meeting == nil {
		return nil
	}
	allowed := make(map[string]bool, len(cfg.Roles))
	for _, role := range cfg.Roles {
		allowed[role.RoleID] = true
	}
	for _, role := range cfg.Meeting.RequiredRoles {
		if !allowed[role] {
			return errCollabConfigMalformed
		}
		delete(allowed, role)
	}
	for _, rule := range cfg.Meeting.GovernanceRules {
		if !validCollabMeetRule(rule) {
			return errCollabConfigMalformed
		}
	}
	for _, bsp := range cfg.Meeting.BSPRules {
		if strings.TrimSpace(bsp.SuiteID) == "" || strings.TrimSpace(bsp.SuiteRevision) == "" ||
			!validCollabMeetRule(bsp.Rule) {
			return errCollabConfigMalformed
		}
	}
	return nil
}

// validCollabMeetRule 报告开工会规则是否可判定：种类与召开级别是 meet 认可的取值，条款修订非空，
// 阶段是任务运行时的已知阶段，事件是开工会的限定事件。取值不合法的规则永远不会命中，因此按配置无效拒绝。
func validCollabMeetRule(rule meet.Rule) bool {
	return slices.Contains([]string{meet.RuleGovernance, meet.RuleIndustry, meet.RuleMeeting}, rule.Kind) &&
		slices.Contains([]string{meet.DecisionRequired, meet.DecisionRecommended, meet.DecisionNone}, rule.Requirement) &&
		strings.TrimSpace(rule.Revision) != "" &&
		taskruntime.Stage(rule.Stage).Known() &&
		(rule.Event == uiprotocol.CollabMeetEventStart || rule.Event == uiprotocol.CollabMeetEventRoutine)
}

// validateCollabHeartbeat 要求心跳记录自洽：序号从 1 起，观察时刻早于绝对到期时刻，且不晚于当前时间。
func validateCollabHeartbeat(record *collabHeartbeat, now time.Time) error {
	if record == nil {
		return nil
	}
	if record.Seq == 0 || record.At.IsZero() || !record.ExpiresAt.After(record.At) || record.At.After(now) {
		return errCollabConfigMalformed
	}
	return nil
}

// collabSnapshot 用于读取协作账本快照中的 pool 字段，pool 保存 pool.State 的 JSON。
// 后续步骤的其他协作状态另加同级字段，因此它只供读取：写回快照须经 mergeCollabSnapshot 合并，
// 用本结构体重新编码整个快照会丢弃其他模块的字段。
type collabSnapshot struct {
	Pool json.RawMessage `json:"pool,omitempty"`
}

// restoreCollabPool 还原账本中的 pool 状态；新账本的空快照建立 v1.0 单机状态。
func restoreCollabPool(current json.RawMessage) (*pool.State, error) {
	var snapshot collabSnapshot
	if err := json.Unmarshal(current, &snapshot); err != nil {
		return nil, err
	}
	if len(snapshot.Pool) == 0 {
		return pool.NewState(pool.Config{Mode: pool.ModeV10})
	}
	return pool.RestoreState(snapshot.Pool)
}

// mergeCollabSnapshot 返回把 key 对应的字段替换为 value 后的账本快照，其余键与值原样保留。
// 各模块只借此合并自己独占的键（pool 及后续的会议等），不得用只含本模块字段的结构体重新编码整个快照。
// current 必须是 JSON 对象：数组、标量或残缺内容一律返回错误，使事务回滚，不以新对象覆盖无法识别的内容。
func mergeCollabSnapshot(current json.RawMessage, key string, value json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(current, &fields); err != nil {
		return nil, err
	}
	// JSON null 可解码但不产生对象；与 restoreCollabPool 一致，视作新账本的空快照。
	if fields == nil {
		fields = make(map[string]json.RawMessage)
	}
	fields[key] = value
	return json.Marshal(fields)
}

// reconcileCollabPool 在账本写事务内把受信配置回放到 pool 状态并生成岗位视图。
// 账本目录是 collab.json 同目录下以协作空间标识命名的子目录，由 ledger 绑定到该空间；
// 任何一步失败都使事务回滚，已提交的快照保持不变。
func (s *Service) reconcileCollabPool(ctx context.Context, cfg collabConfig, projectRef string, now time.Time) ([]uiprotocol.CollabRoleOut, error) {
	dir := filepath.Join(filepath.Dir(s.cfg.CollabConfigPath), collabLedgerDirName, cfg.SpaceID)
	store, err := ledger.Open(dir, cfg.SpaceID)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	var views []pool.RoleView
	err = store.Update(ctx, func(current json.RawMessage) (json.RawMessage, error) {
		state, err := restoreCollabPool(current)
		if err != nil {
			return nil, err
		}
		creds, err := applyCollabConfig(state, cfg, projectRef, now)
		if err != nil {
			return nil, err
		}
		views, err = state.ListRoles(creds, now)
		if err != nil {
			return nil, err
		}
		// 账本只能累加授权：配置若已收窄岗位，账本中多出的授权不得被隐式继承。
		if err := rejectNarrowedCollabRoles(views, cfg.Roles); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return nil, err
		}
		// 只替换本模块独占的 pool 键，其他模块写入的同级字段保持原值。
		return mergeCollabSnapshot(current, "pool", raw)
	})
	if err != nil {
		return nil, err
	}
	roles := make([]uiprotocol.CollabRoleOut, 0, len(views))
	for _, view := range views {
		roles = append(roles, uiprotocol.CollabRoleOut{
			RoleID: string(view.RoleID), Revision: view.Revision,
			OnlineInstances: view.OnlineInstances, AvailableCapacity: view.AvailableCapacity,
		})
	}
	return roles, nil
}

// applyCollabConfig 把受信配置回放到 pool 状态：v1.0 单个本机物理主机，可建岗位，访问级别为 execute。
// 账本已含其他空间的记录、配置代次早于账本代次、账本授权已撤权、同代次改动到期时间、
// 实例定义与账本不一致或配置收窄实例时一律返回错误，由调用方回滚。
// 账本尚无授权，或配置代次严格高于账本时，在同一账本事务内经 pool.GrantAuthorization 换发授权。
func applyCollabConfig(state *pool.State, cfg collabConfig, projectRef string, now time.Time) (pool.Credentials, error) {
	creds := pool.Credentials{
		SpaceID: pool.SpaceID(cfg.SpaceID), ProjectID: pool.ProjectID(projectRef),
		HostID: pool.HostID(cfg.HostID), Generation: cfg.Generation,
	}
	if collabForeignRecord(state, creds.SpaceID) {
		return pool.Credentials{}, errCollabSpaceMismatch
	}
	binding := pool.TrustedBinding{
		SpaceID: creds.SpaceID, ProjectID: creds.ProjectID, HostID: creds.HostID,
		Kind: pool.HostKindRoleCapable, Access: pool.AccessExecute,
	}
	if err := state.RegisterTrustedBinding(now, binding); err != nil {
		return pool.Credentials{}, err
	}
	auth := collabLedgerAuth(state, creds)
	switch {
	case auth != nil && auth.Generation > creds.Generation:
		return pool.Credentials{}, pool.ErrStaleGeneration
	case auth != nil && auth.Revoked:
		return pool.Credentials{}, pool.ErrAuthorizationRevoked
	case auth != nil && auth.Generation == creds.Generation:
		// 同一代次重复提交：到期时间必须与账本记录完全一致，否则视为伪造。
		if !auth.ExpiresAt.Equal(cfg.ExpiresAt) {
			return pool.Credentials{}, errCollabRecordConflict
		}
	default:
		// 账本尚无授权，或配置是合法的更高代次：只在这里换发，旧代次的心跳与租约随之失效。
		grant := pool.Grant{
			SpaceID: creds.SpaceID, ProjectID: creds.ProjectID,
			Generation: creds.Generation, ExpiresAt: cfg.ExpiresAt,
		}
		if err := state.GrantAuthorization(now, grant); err != nil {
			return pool.Credentials{}, err
		}
	}
	for _, role := range cfg.Roles {
		ref := pool.RoleRef{RoleID: pool.RoleID(role.RoleID), Revision: role.Revision}
		if err := state.RegisterRole(creds, now, ref); err != nil {
			return pool.Credentials{}, err
		}
	}
	if err := applyCollabHeartbeat(cfg.HostHeartbeat, collabHostRecord(state, creds), creds.Generation,
		func(at time.Time, hb pool.Heartbeat) error {
			return state.HeartbeatHost(creds, at, hb)
		}); err != nil {
		return pool.Credentials{}, err
	}
	if err := applyCollabInstances(state, cfg, creds, now); err != nil {
		return pool.Credentials{}, err
	}
	return creds, nil
}

// collabLedgerRecord 是账本中一条主机或实例记录已有的心跳信息。
type collabLedgerRecord struct {
	seq       uint64
	gen       uint64
	expiresAt time.Time
}

// collabHostRecord 取账本中该主机的记录；尚无记录时各项为零值。
func collabHostRecord(state *pool.State, c pool.Credentials) collabLedgerRecord {
	for _, host := range state.Hosts {
		if host.SpaceID == c.SpaceID && host.ProjectID == c.ProjectID && host.HostID == c.HostID {
			return collabLedgerRecord{seq: host.LastHeartbeatSeq, gen: host.LastHeartbeatGen, expiresAt: host.HeartbeatExpiresAt}
		}
	}
	return collabLedgerRecord{}
}

// applyCollabInstances 登记配置中的实例并回放它们的心跳。已有实例的容量或岗位与配置不一致时由 pool 报冲突；
// 账本中已有、配置却不再声明的实例说明实例授权已收窄，拒绝以免沿用旧权限。
func applyCollabInstances(state *pool.State, cfg collabConfig, creds pool.Credentials, now time.Time) error {
	declared := make(map[pool.InstanceID]bool, len(cfg.Instances))
	for _, inst := range cfg.Instances {
		declared[pool.InstanceID(inst.InstanceID)] = true
		spec := pool.InstanceSpec{InstanceID: pool.InstanceID(inst.InstanceID), Capacity: inst.Capacity}
		for _, role := range inst.Roles {
			spec.Roles = append(spec.Roles, pool.RoleRef{RoleID: pool.RoleID(role.RoleID), Revision: role.Revision})
		}
		if err := state.RegisterInstance(creds, now, spec); err != nil {
			return err
		}
	}
	for _, inst := range state.Instances {
		if inst.SpaceID != creds.SpaceID || inst.ProjectID != creds.ProjectID || inst.HostID != creds.HostID {
			continue
		}
		if !declared[inst.InstanceID] {
			return errCollabRecordConflict
		}
		var record *collabHeartbeat
		for _, entry := range cfg.Instances {
			if entry.InstanceID == string(inst.InstanceID) {
				record = entry.Heartbeat
			}
		}
		saved := collabLedgerRecord{seq: inst.LastHeartbeatSeq, gen: inst.LastHeartbeatGen, expiresAt: inst.HeartbeatExpiresAt}
		instanceCreds := pool.InstanceCredentials{
			SpaceID: creds.SpaceID, ProjectID: creds.ProjectID, HostID: creds.HostID,
			InstanceID: inst.InstanceID, Generation: creds.Generation,
		}
		err := applyCollabHeartbeat(record, saved, creds.Generation, func(at time.Time, hb pool.Heartbeat) error {
			return state.HeartbeatInstance(instanceCreds, at, hb)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// applyCollabHeartbeat 按宿主记录原样回放一次心跳，没有记录时不做任何事。
// 记录属于现任代次时：序号与到期时刻都与账本一致视为重复提交，幂等跳过；序号倒退，
// 或新序号的到期时刻反而早于账本记录，均拒绝。记录的观察时刻作为 pool 的当时时间，
// 因此账本中的到期时刻恰为宿主记录的绝对时间。
func applyCollabHeartbeat(record *collabHeartbeat, saved collabLedgerRecord, generation uint64, beat func(time.Time, pool.Heartbeat) error) error {
	if record == nil {
		return nil
	}
	if saved.gen == generation {
		switch {
		case record.Seq == saved.seq:
			if !record.ExpiresAt.Equal(saved.expiresAt) {
				return errCollabRecordConflict
			}
			return nil
		case record.Seq < saved.seq:
			return pool.ErrStaleHeartbeat
		case saved.expiresAt.After(record.ExpiresAt):
			return errCollabRecordConflict
		}
	}
	return beat(record.At, pool.Heartbeat{Seq: record.Seq, TTL: record.ExpiresAt.Sub(record.At)})
}

// rejectNarrowedCollabRoles 拒绝配置已不再声明的岗位：pool 只能累加授权，账本中多出的授权不得被隐式继承。
func rejectNarrowedCollabRoles(views []pool.RoleView, roles []collabRoleRef) error {
	for _, view := range views {
		if !slices.Contains(roles, collabRoleRef{RoleID: string(view.RoleID), Revision: view.Revision}) {
			return errCollabRecordConflict
		}
	}
	return nil
}

// collabLedgerAuth 取账本中该空间与工程的现任授权代次记录；尚无记录时返回 nil。
func collabLedgerAuth(state *pool.State, c pool.Credentials) *pool.AuthState {
	for _, auth := range state.Auths {
		if auth.SpaceID == c.SpaceID && auth.ProjectID == c.ProjectID {
			return auth
		}
	}
	return nil
}

// collabForeignRecord 报告账本中是否存在属于其他协作空间的记录。
func collabForeignRecord(state *pool.State, space pool.SpaceID) bool {
	other := func(got pool.SpaceID) bool { return got != space }
	for _, host := range state.Hosts {
		if other(host.SpaceID) {
			return true
		}
	}
	for _, auth := range state.Auths {
		if other(auth.SpaceID) {
			return true
		}
	}
	for _, role := range state.Roles {
		if other(role.SpaceID) {
			return true
		}
	}
	for _, inst := range state.Instances {
		if other(inst.SpaceID) {
			return true
		}
	}
	for _, lease := range state.Leases {
		if other(lease.SpaceID) {
			return true
		}
	}
	return false
}

// collabProblem 把协作错误折叠为稳定错误体；消息不出现路径、配置内容与底层错误文本。
func collabProblem(ctx context.Context, err error) *uiprotocol.Problem {
	denied := func(message string) *uiprotocol.Problem {
		return problem(uiprotocol.CodeAccessDenied, message, false)
	}
	conflict := func(message string) *uiprotocol.Problem {
		return problem(uiprotocol.CodeConflict, message, false)
	}
	switch {
	case errors.Is(err, errCollabDisabled):
		return problem(uiprotocol.CodeCapabilityUnavailable, "当前后台未启用协作岗位视图：缺少受信协作配置 collab.json，或配置未显式启用。", false)
	case errors.Is(err, errCollabConfigUnsafe):
		return denied("协作配置不受信：须为当前用户所有的 0600 普通文件，且位于当前用户所有的 0700 目录。")
	case errors.Is(err, errCollabConfigMalformed), errors.Is(err, pool.ErrInvalidIdentity),
		errors.Is(err, pool.ErrInvalidRequest), errors.Is(err, pool.ErrInvalidValidity), errors.Is(err, pool.ErrRoleNotRegistered):
		return denied("协作配置内容无效：字段缺失、含未知字段或取值不合法。")
	case errors.Is(err, errCollabSpaceMismatch), errors.Is(err, ledger.ErrSpaceMismatch):
		return denied("协作配置与账本不属于同一协作空间，已拒绝。")
	case errors.Is(err, pool.ErrAuthorizationRevoked), errors.Is(err, pool.ErrHostRevoked), errors.Is(err, pool.ErrAuthorizationExpired):
		return denied("协作配置依赖的授权代次或主机已撤权或过期，已拒绝。")
	case errors.Is(err, pool.ErrStaleGeneration), errors.Is(err, pool.ErrStaleHeartbeat):
		return conflict("协作配置的代次或心跳序号早于账本记录，已拒绝。")
	case errors.Is(err, errCollabRecordConflict), errors.Is(err, pool.ErrInstanceConflict), errors.Is(err, pool.ErrHostBindingConflict):
		return conflict("协作配置与账本中的岗位、实例或心跳记录不一致，已拒绝。")
	default:
		return mapError(ctx, err, "协作账本暂不可用。")
	}
}
