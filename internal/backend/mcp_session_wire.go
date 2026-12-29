package backend

// L3 基础对话与 L2 执行原生 ACP 会话的受权 MCP 注入桥（B1）。
//
// 安全边界：
//   - 只注入受信宿主预登记的本机受控端点（Config.MCPSessionServers 或 RegisterMCPSessionServer），
//     HTTP 请求、模型输出与工具入参均不能登记端点或签发授权；
//   - 每次 session/new 前实时核验当前工作区归属、目标激活状态与有效未撤权授权记录
//     （会话级授权、桥接租约 interactionMCPStore 或已打开动作引擎的活跃 Grant），撤权/过期立即排除；
//   - 绝不注入原生后台凭据 TEDA_BACKEND_TOKEN 或 URL 内嵌凭据；审计摘要只记名称、传输类型与原因码，
//     不记 URL、命令路径、参数、请求头或环境变量值；
//   - 未授权、已撤权、跨工作区不匹配、服务关闭时一律返回非 nil 空切片 []acp.McpServer{}。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/execution"
	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/interactionbridge"
)

const (
	mcpSessionWireMaxAudit       = 64
	mcpSessionWireMaxApprovals   = 256
	defaultMCPSessionApprovalTTL = 10 * time.Minute
	maxMCPSessionApprovalTTL     = 2 * time.Hour

	mcpSessionReasonInjected          = "injected"
	mcpSessionReasonUnauthorized      = "unauthorized"
	mcpSessionReasonRevoked           = "revoked"
	mcpSessionReasonExpired           = "expired"
	mcpSessionReasonWorkspaceMismatch = "workspace_mismatch"
	mcpSessionReasonGoalScopeMismatch = "goal_scope_mismatch"
	mcpSessionReasonGoalNotFound      = "goal_not_found"
	mcpSessionReasonGoalNotActive     = "goal_not_active"
	mcpSessionReasonInvalidEndpoint   = "invalid_endpoint"
	mcpSessionReasonClosed            = "service_closed"
	mcpSessionReasonRoleDeniedBUMCP   = "role_denied_bu_mcp"
)

// MCPSessionServerSpec 是受信宿主为本工作区预登记的本机受控 MCP 端点候选。
// LeaseID 或 GrantID 非空时把该候选钉死在指定租约/授权上（撤该租约/授权即排除）；
// 二者均空时，任一覆盖当前作用域的有效会话授权、桥接租约或引擎 Grant 均可授权注入。
type MCPSessionServerSpec struct {
	Name            string            `json:"name"`
	WorkspaceID     string            `json:"workspace_id,omitempty"`
	GoalID          string            `json:"goal_id,omitempty"`
	LeaseID         string            `json:"lease_id,omitempty"`
	GrantID         string            `json:"grant_id,omitempty"`
	URL             string            `json:"url,omitempty"`
	Command         string            `json:"command,omitempty"`
	Args            []string          `json:"args,omitempty"`
	Env             []acp.EnvVariable `json:"env,omitempty"`
	Headers         []acp.HttpHeader  `json:"headers,omitempty"`
	AllowedBotRoles []string          `json:"allowed_bot_roles,omitempty"`
}

// Format 防止 fmt 打印候选结构时泄漏命令参数、请求头或环境变量值。
func (s MCPSessionServerSpec) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "MCPSessionServerSpec{Name:%s WorkspaceID:%s GoalID:%s HasHTTP:%t HasStdio:%t}", s.Name, s.WorkspaceID, s.GoalID, s.URL != "", s.Command != "")
}

// GoString 保证 %#v 同样不输出敏感字段。
func (s MCPSessionServerSpec) GoString() string { return s.FormatString() }

// FormatString 返回不含敏感字段的文本摘要。
func (s MCPSessionServerSpec) FormatString() string {
	return fmt.Sprintf("MCPSessionServerSpec{Name:%s WorkspaceID:%s GoalID:%s}", s.Name, s.WorkspaceID, s.GoalID)
}

// MCPSessionApprovalRequest 是受信宿主为一个已登记候选签发的会话注入授权请求。
// GoalID 为空表示工作区级授权（可覆盖本工作区内任意 goalID，包括未绑定目标的普通对话）；
// GoalID 非空时仅授权该目标下的会话。EndpointName 必须与候选 Name 一致。
type MCPSessionApprovalRequest struct {
	EndpointName string
	WorkspaceID  string
	GoalID       string
	TTL          time.Duration
}

// MCPSessionWireAuditItem 是单个候选端点的脱敏判定结果（不含 URL、命令路径、参数、Env 或 Headers 值）。
type MCPSessionWireAuditItem struct {
	Name      string `json:"name"`
	Transport string `json:"transport,omitempty"`
	Injected  bool   `json:"injected"`
	Reason    string `json:"reason"`
}

// MCPCapabilityIndexEntry 是渐进披露的单行能力索引，只含名称、传输类型和摘要，
// 不携带工具 schema、命令参数、环境变量或请求头。
type MCPCapabilityIndexEntry struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Summary   string `json:"summary"`
}

// BuildProgressiveMCPIndex 从候选端点生成轻量索引，详情由调用方按需加载。
func BuildProgressiveMCPIndex(specs []MCPSessionServerSpec) []MCPCapabilityIndexEntry {
	out := make([]MCPCapabilityIndexEntry, 0, len(specs))
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		name := strings.TrimSpace(spec.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		transport := mcpSessionSpecTransport(spec)
		var summary string
		switch transport {
		case "stdio":
			summary = "本机 stdio MCP 工具服务（按需加载工具详情）"
		case "http":
			summary = "本机 HTTP MCP 工具服务（按需加载工具详情）"
		default:
			transport = "unknown"
			summary = "MCP 工具服务（按需加载工具详情）"
		}
		out = append(out, MCPCapabilityIndexEntry{Name: name, Transport: transport, Summary: summary})
	}
	return out
}

// MCPSessionWireAudit 是一次 resolveAuthorizedMCPServers 的结构化脱敏审计摘要，便于测试与用户核对。
type MCPSessionWireAudit struct {
	WorkspaceID string                    `json:"workspace_id"`
	GoalID      string                    `json:"goal_id,omitempty"`
	Outcome     string                    `json:"outcome"`
	Injected    []string                  `json:"injected"`
	Items       []MCPSessionWireAuditItem `json:"items"`
	ResolvedAt  time.Time                 `json:"resolved_at"`
}

type mcpSessionApprovalRecord struct {
	id          string
	endpoint    string
	workspaceID string
	goalID      string
	createdAt   time.Time
	expiresAt   time.Time
	revoked     bool
}

type mcpSessionWireStore struct {
	mu         sync.Mutex
	closed     bool
	specs      []MCPSessionServerSpec
	approvals  []mcpSessionApprovalRecord
	audits     []MCPSessionWireAudit
	unregister []func()
}

func (st *mcpSessionWireStore) recordAudit(a MCPSessionWireAudit) {
	if st == nil {
		return
	}
	a.Injected = append([]string{}, a.Injected...)
	a.Items = append([]MCPSessionWireAuditItem{}, a.Items...)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return
	}
	st.audits = append(st.audits, a)
	if len(st.audits) > mcpSessionWireMaxAudit {
		copy(st.audits, st.audits[len(st.audits)-mcpSessionWireMaxAudit:])
		st.audits = st.audits[:mcpSessionWireMaxAudit]
	}
}

func (s *Service) mcpSessionStore() *mcpSessionWireStore {
	s.mcpSessionInitOnce.Do(func() {
		if s.mcpSessionWire == nil {
			s.mcpSessionWire = &mcpSessionWireStore{}
		}
	})
	return s.mcpSessionWire
}

func (s *Service) initMCPSessionWire(initial []MCPSessionServerSpec) {
	if s == nil {
		return
	}
	store := s.mcpSessionStore()
	specs := make([]MCPSessionServerSpec, 0, len(initial))
	seen := make(map[string]bool, len(initial))
	for _, raw := range initial {
		cp := cloneMCPSessionSpec(raw)
		cp.Name = strings.TrimSpace(cp.Name)
		if cp.Name == "" || seen[cp.Name] {
			continue
		}
		seen[cp.Name] = true
		specs = append(specs, cp)
	}
	wsID := s.boardWorkspaceID()
	store.mu.Lock()
	if !store.closed {
		store.specs = specs
		store.unregister = append(store.unregister, execution.RegisterWorkspaceMCPServerResolver(wsID, s.resolveAuthorizedMCPServers))
	}
	store.mu.Unlock()

	if s.chat != nil {
		s.chat.SetWorkspaceID(wsID)
		s.chat.SetMCPServerResolver(s.resolveAuthorizedMCPServers)
	}
}

func (s *Service) closeMCPSessionWire() {
	if s == nil {
		return
	}
	store := s.mcpSessionStore()
	store.mu.Lock()
	if store.closed {
		store.mu.Unlock()
		return
	}
	store.closed = true
	store.approvals = nil
	uns := store.unregister
	store.unregister = nil
	store.mu.Unlock()
	for _, fn := range uns {
		if fn != nil {
			fn()
		}
	}
	if s.chat != nil {
		s.chat.SetMCPServerResolver(nil)
	}
}

// SetMCPSessionServers 由受信宿主整体替换本工作区的候选 MCP 端点列表（深拷贝，按名称去重）。
func (s *Service) SetMCPSessionServers(specs []MCPSessionServerSpec) {
	if s == nil {
		return
	}
	store := s.mcpSessionStore()
	cp := make([]MCPSessionServerSpec, 0, len(specs))
	seen := make(map[string]bool, len(specs))
	for _, raw := range specs {
		item := cloneMCPSessionSpec(raw)
		item.Name = strings.TrimSpace(item.Name)
		if item.Name == "" || seen[item.Name] {
			continue
		}
		seen[item.Name] = true
		cp = append(cp, item)
	}
	store.mu.Lock()
	if !store.closed {
		store.specs = cp
	}
	store.mu.Unlock()
}

// RegisterMCPSessionServer 由受信宿主登记（或按同名替换）一个候选 MCP 端点；不授予任何注入权限。
func (s *Service) RegisterMCPSessionServer(spec MCPSessionServerSpec) error {
	if s == nil {
		return errors.New("backend: nil service")
	}
	cp := cloneMCPSessionSpec(spec)
	cp.Name = strings.TrimSpace(cp.Name)
	if _, err := buildMCPSessionACPServer(cp, s.cfg.Token); err != nil {
		return err
	}
	store := s.mcpSessionStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed {
		return errors.New("backend: service is closed")
	}
	for i := range store.specs {
		if store.specs[i].Name == cp.Name {
			store.specs[i] = cp
			return nil
		}
	}
	store.specs = append(store.specs, cp)
	return nil
}

// ApproveMCPSessionServer 为已登记候选签发一条限时、可立即撤销的会话注入授权，返回授权编号。
func (s *Service) ApproveMCPSessionServer(req MCPSessionApprovalRequest) (string, error) {
	if s == nil {
		return "", errors.New("backend: nil service")
	}
	name := strings.TrimSpace(req.EndpointName)
	wsID := strings.TrimSpace(req.WorkspaceID)
	if wsID == "" {
		wsID = s.boardWorkspaceID()
	}
	if wsID == "" || wsID != s.boardWorkspaceID() {
		return "", errors.New("backend: approval workspace does not match current workspace")
	}
	if req.TTL < 0 {
		return "", errors.New("backend: approval TTL must not be negative")
	}

	store := s.mcpSessionStore()
	store.mu.Lock()
	if store.closed {
		store.mu.Unlock()
		return "", errors.New("backend: service is closed")
	}
	var target *MCPSessionServerSpec
	for i := range store.specs {
		if store.specs[i].Name == name {
			cp := cloneMCPSessionSpec(store.specs[i])
			target = &cp
			break
		}
	}
	store.mu.Unlock()
	if s.isClosed() {
		return "", errors.New("backend: service is closed")
	}
	if target == nil {
		return "", errors.New("backend: MCP session endpoint is not registered")
	}
	if target.WorkspaceID != "" && target.WorkspaceID != wsID {
		return "", errors.New("backend: endpoint workspace does not match approval workspace")
	}

	goalID := strings.TrimSpace(req.GoalID)
	if target.GoalID != "" && target.GoalID != goalID {
		return "", errors.New("backend: approval goal does not match endpoint goal binding")
	}
	if goalID != "" {
		if _, bErr := validateBridgeID(goalID, "goal_id"); bErr != nil {
			return "", errors.New("backend: invalid goal_id for approval")
		}
		goal, prob := s.lookupInteractionGoal(goalID)
		if prob != nil {
			return "", errors.New("backend: goal not found in current workspace")
		}
		if goal.Status != goalbook.GoalActive || goal.DeletedAt != nil {
			return "", errors.New("backend: goal is not active")
		}
	}

	ttl := req.TTL
	if ttl == 0 {
		ttl = defaultMCPSessionApprovalTTL
	}
	if ttl > maxMCPSessionApprovalTTL {
		ttl = maxMCPSessionApprovalTTL
	}
	now := s.mcpSessionNow()
	rec := mcpSessionApprovalRecord{
		id: "mcps-" + randomHex(8), endpoint: name, workspaceID: wsID, goalID: goalID,
		createdAt: now, expiresAt: now.Add(ttl).UTC(),
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed {
		return "", errors.New("backend: service is closed")
	}
	if len(store.approvals) >= mcpSessionWireMaxApprovals {
		copy(store.approvals, store.approvals[1:])
		store.approvals = store.approvals[:mcpSessionWireMaxApprovals-1]
	}
	store.approvals = append(store.approvals, rec)
	return rec.id, nil
}

// RevokeMCPSessionServer 立即撤销指定会话注入授权；下一次 resolveAuthorizedMCPServers 立即排除。
func (s *Service) RevokeMCPSessionServer(approvalID string) bool {
	if s == nil || strings.TrimSpace(approvalID) == "" {
		return false
	}
	store := s.mcpSessionStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	id := strings.TrimSpace(approvalID)
	for i := range store.approvals {
		if store.approvals[i].id == id && !store.approvals[i].revoked {
			store.approvals[i].revoked = true
			return true
		}
	}
	return false
}

// RevokeMCPSessionServerGoal 立即撤销当前工作区内绑定到指定目标的全部会话注入授权（goalID 不能为空）。
func (s *Service) RevokeMCPSessionServerGoal(goalID string) int {
	if s == nil || strings.TrimSpace(goalID) == "" {
		return 0
	}
	gid := strings.TrimSpace(goalID)
	wsID := s.boardWorkspaceID()
	store := s.mcpSessionStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	n := 0
	for i := range store.approvals {
		rec := &store.approvals[i]
		if !rec.revoked && rec.goalID == gid && rec.workspaceID == wsID {
			rec.revoked = true
			n++
		}
	}
	return n
}

func (s *Service) mcpSessionWireAuditSnapshot() []MCPSessionWireAudit {
	if s == nil {
		return nil
	}
	store := s.mcpSessionStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	out := make([]MCPSessionWireAudit, len(store.audits))
	for i, a := range store.audits {
		a.Injected = append([]string{}, a.Injected...)
		a.Items = append([]MCPSessionWireAuditItem{}, a.Items...)
		out[i] = a
	}
	return out
}

func (s *Service) mcpSessionNow() time.Time {
	if s != nil && s.cfg.Interaction != nil && s.cfg.Interaction.Now != nil {
		return s.cfg.Interaction.Now().UTC()
	}
	return time.Now().UTC()
}

// resolveAuthorizedMCPServers 实时解析当前工作区（及可选目标）已核准且未撤权的本机受控 MCP 服务列表。
// 任何路径都返回非 nil 切片；默认无外部 MCP 授权或跨工作区/已撤权时返回空切片 []acp.McpServer{}。
// 无角色上下文时，bu-mcp 或带 AllowedBotRoles 的端点按 role_denied_bu_mcp 拒绝，保护 L4/L3 会话不越权挂载。
func (s *Service) resolveAuthorizedMCPServers(ctx context.Context, workspaceID, goalID string) []acp.McpServer {
	return s.resolveAuthorizedMCPServersWithRole(ctx, workspaceID, goalID, "")
}

// ResolveAuthorizedMCPServersForRole 按指定 Bot 角色解析已授权 MCP 服务：
// bu-mcp 或带非空 AllowedBotRoles 的候选仅对名单内角色开放；l4_router、l3_adviser 及名单外角色一律拒绝并记 role_denied_bu_mcp。
func (s *Service) ResolveAuthorizedMCPServersForRole(ctx context.Context, workspaceID, goalID, botRole string) []acp.McpServer {
	return s.resolveAuthorizedMCPServersWithRole(ctx, workspaceID, goalID, strings.TrimSpace(botRole))
}

func mcpSessionRoleAllowed(spec MCPSessionServerSpec, botRole string) bool {
	isBU := strings.TrimSpace(spec.Name) == "bu-mcp"
	roles := spec.AllowedBotRoles
	if !isBU && len(roles) == 0 {
		return true
	}
	if botRole == "" || botRole == "l4_router" || botRole == "l3_adviser" {
		return false
	}
	if len(roles) == 0 {
		switch botRole {
		case "verifier", "observer", "presales":
			return true
		default:
			return false
		}
	}
	for _, r := range roles {
		if strings.TrimSpace(r) == botRole {
			return true
		}
	}
	return false
}

func (s *Service) resolveAuthorizedMCPServersWithRole(ctx context.Context, workspaceID, goalID, botRole string) []acp.McpServer {
	out := make([]acp.McpServer, 0)
	if s == nil {
		return out
	}
	store := s.mcpSessionStore()
	wsID := strings.TrimSpace(workspaceID)
	gid := strings.TrimSpace(goalID)
	now := s.mcpSessionNow()
	audit := MCPSessionWireAudit{
		WorkspaceID: wsID, GoalID: gid, Outcome: mcpSessionReasonInjected,
		Injected: []string{}, Items: []MCPSessionWireAuditItem{}, ResolvedAt: now,
	}
	defer func() { store.recordAudit(audit) }()

	store.mu.Lock()
	closed := store.closed
	specs := make([]MCPSessionServerSpec, len(store.specs))
	for i := range store.specs {
		specs[i] = cloneMCPSessionSpec(store.specs[i])
	}
	approvals := append([]mcpSessionApprovalRecord(nil), store.approvals...)
	store.mu.Unlock()

	if closed || s.isClosed() || ctx.Err() != nil {
		audit.Outcome = mcpSessionReasonClosed
		return out
	}
	curWS := s.boardWorkspaceID()
	if wsID == "" || wsID != curWS {
		audit.Outcome = mcpSessionReasonWorkspaceMismatch
		return out
	}
	if len(specs) == 0 {
		audit.Outcome = mcpSessionReasonUnauthorized
		return out
	}

	goalFound, goalActive, goalRevStr := false, false, ""
	if gid != "" {
		if _, bErr := validateBridgeID(gid, "goal_id"); bErr == nil {
			if goal, prob := s.lookupInteractionGoal(gid); prob == nil && goal.ID != "" {
				goalFound = true
				goalActive = goal.Status == goalbook.GoalActive && goal.DeletedAt == nil
				goalRevStr = strconv.FormatUint(goal.Revision, 10)
			}
		}
	}

	leases := s.mcpSessionMatchingLeases(wsID)
	grants := s.mcpSessionMatchingGrants(ctx, gid, goalRevStr)
	subject := s.interactionSubject()
	injectedNames := make(map[string]bool, len(specs))

	for _, spec := range specs {
		item := MCPSessionWireAuditItem{Name: strings.TrimSpace(spec.Name), Transport: mcpSessionSpecTransport(spec)}
		srv, buildErr := buildMCPSessionACPServer(spec, s.cfg.Token)
		reason := mcpSessionReasonInjected
		switch {
		case !mcpSessionRoleAllowed(spec, botRole):
			reason = mcpSessionReasonRoleDeniedBUMCP
		case buildErr != nil:
			reason = mcpSessionReasonInvalidEndpoint
		case strings.TrimSpace(spec.WorkspaceID) != "" && strings.TrimSpace(spec.WorkspaceID) != wsID:
			reason = mcpSessionReasonWorkspaceMismatch
		case strings.TrimSpace(spec.GoalID) != "" && strings.TrimSpace(spec.GoalID) != gid:
			reason = mcpSessionReasonGoalScopeMismatch
		case gid != "" && !goalFound:
			reason = mcpSessionReasonGoalNotFound
		case gid != "" && !goalActive:
			reason = mcpSessionReasonGoalNotActive
		default:
			ok, authReason := checkMCPSessionLiveAuth(spec, wsID, gid, goalRevStr, subject, s.instanceID, now, approvals, leases, grants)
			if !ok {
				reason = authReason
			}
		}
		if reason == mcpSessionReasonInjected {
			name := mcpSessionACPServerName(srv)
			if name != "" && !injectedNames[name] {
				injectedNames[name] = true
				out = append(out, srv)
				item.Injected = true
				item.Reason = mcpSessionReasonInjected
				audit.Injected = append(audit.Injected, name)
			} else {
				item.Reason = mcpSessionReasonInvalidEndpoint
			}
		} else {
			item.Reason = reason
		}
		audit.Items = append(audit.Items, item)
	}
	return out
}

func leaseLiveStatus(rec interactionMCPLeaseRecord, now time.Time, instanceID string) (bool, string) {
	switch {
	case rec.revoked:
		return false, mcpSessionReasonRevoked
	case !now.Before(rec.expiresAt):
		return false, mcpSessionReasonExpired
	case rec.instanceID != instanceID:
		return false, mcpSessionReasonUnauthorized
	default:
		return true, mcpSessionReasonInjected
	}
}

func grantLiveStatus(g interaction.Grant, now time.Time) (bool, string) {
	switch {
	case g.RevokedAt != nil || g.Status == interaction.GrantRevoked:
		return false, mcpSessionReasonRevoked
	case g.Status == interaction.GrantExpired || !now.Before(g.ExpiresAt):
		return false, mcpSessionReasonExpired
	case g.Status == interaction.GrantActive:
		return true, mcpSessionReasonInjected
	default:
		return false, mcpSessionReasonUnauthorized
	}
}

func checkMCPSessionLiveAuth(
	spec MCPSessionServerSpec,
	wsID, gid, goalRevStr, subject, instanceID string,
	now time.Time,
	approvals []mcpSessionApprovalRecord,
	leases []interactionMCPLeaseRecord,
	grants []interaction.Grant,
) (bool, string) {
	leaseID := strings.TrimSpace(spec.LeaseID)
	grantID := strings.TrimSpace(spec.GrantID)

	// 显式钉死租约：仅以该租约的实时状态为准。
	if leaseID != "" {
		lastReason := mcpSessionReasonUnauthorized
		for _, rec := range leases {
			if rec.leaseID != leaseID || rec.workspaceID != wsID || rec.goalID != gid {
				continue
			}
			ok, reason := leaseLiveStatus(rec, now, instanceID)
			lastReason = reason
			if ok {
				return true, mcpSessionReasonInjected
			}
		}
		return false, lastReason
	}

	// 显式钉死引擎 Grant：仅以该 Grant 的实时状态为准。
	if grantID != "" {
		lastReason := mcpSessionReasonUnauthorized
		for _, g := range grants {
			if g.GrantID != grantID || g.ProjectID != wsID || g.GoalID != gid || goalRevStr == "" ||
				g.GoalRevision != goalRevStr || g.Subject != subject || len(g.Scopes) == 0 {
				continue
			}
			ok, reason := grantLiveStatus(g, now)
			lastReason = reason
			if ok {
				return true, mcpSessionReasonInjected
			}
		}
		return false, lastReason
	}

	// 未钉死具体记录：任一覆盖 (workspaceID, goalID) 的有效会话授权、桥接租约或活跃 Grant 均可。
	// 全部失效时，优先报告该端点最近的会话授权状态，其次报告最近的租约/Grant 状态。
	sawApproval := false
	approvalReason := mcpSessionReasonUnauthorized
	for _, rec := range approvals {
		if rec.endpoint != strings.TrimSpace(spec.Name) || rec.workspaceID != wsID ||
			(rec.goalID != gid && !(rec.goalID == "" && gid != "")) {
			continue
		}
		sawApproval = true
		if rec.revoked {
			approvalReason = mcpSessionReasonRevoked
		} else if !now.Before(rec.expiresAt) {
			approvalReason = mcpSessionReasonExpired
		} else {
			return true, mcpSessionReasonInjected
		}
	}
	if sawApproval {
		return false, approvalReason
	}

	leaseGrantReason := mcpSessionReasonUnauthorized
	if gid != "" {
		for _, rec := range leases {
			if rec.workspaceID != wsID || rec.goalID != gid {
				continue
			}
			ok, reason := leaseLiveStatus(rec, now, instanceID)
			leaseGrantReason = reason
			if ok {
				return true, mcpSessionReasonInjected
			}
		}
		for _, g := range grants {
			if g.ProjectID != wsID || g.GoalID != gid || g.GoalRevision != goalRevStr || g.Subject != subject || len(g.Scopes) == 0 {
				continue
			}
			ok, reason := grantLiveStatus(g, now)
			leaseGrantReason = reason
			if ok {
				return true, mcpSessionReasonInjected
			}
		}
	}
	return false, leaseGrantReason
}

func (s *Service) mcpSessionMatchingLeases(wsID string) []interactionMCPLeaseRecord {
	st := s.interactionMCPStore()
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]interactionMCPLeaseRecord, 0, len(st.leases))
	for _, rec := range st.leases {
		if rec.workspaceID == wsID {
			out = append(out, rec)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].createdAt.Equal(out[j].createdAt) {
			return out[i].createdAt.Before(out[j].createdAt)
		}
		return out[i].leaseID < out[j].leaseID
	})
	return out
}

// mcpSessionMatchingGrants 只读取已打开的交互引擎（不主动创建磁盘库），返回当前目标修订相关的 Grant。
func (s *Service) mcpSessionMatchingGrants(ctx context.Context, goalID, goalRevStr string) []interaction.Grant {
	if goalID == "" || goalRevStr == "" {
		return nil
	}
	s.interactionMu.Lock()
	eng, closed := s.interactionEng, s.interactionClosed
	s.interactionMu.Unlock()
	if eng == nil || closed {
		return nil
	}
	grants, err := eng.ListGrants(ctx, s.userInteractionCaller(ctx), goalID)
	if err != nil {
		return nil
	}
	out := make([]interaction.Grant, 0, len(grants))
	for _, g := range grants {
		if g.GoalRevision == goalRevStr {
			out = append(out, g)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].GrantID < out[j].GrantID
	})
	return out
}

func mcpSessionSpecTransport(spec MCPSessionServerSpec) string {
	if strings.TrimSpace(spec.URL) != "" && strings.TrimSpace(spec.Command) == "" {
		return "http"
	}
	if strings.TrimSpace(spec.Command) != "" && strings.TrimSpace(spec.URL) == "" {
		return "stdio"
	}
	return ""
}

func mcpSessionACPServerName(srv acp.McpServer) string {
	switch {
	case srv.Stdio != nil:
		return srv.Stdio.Name
	case srv.Http != nil:
		return srv.Http.Name
	case srv.Sse != nil:
		return srv.Sse.Name
	}
	return ""
}

func buildMCPSessionACPServer(spec MCPSessionServerSpec, nativeToken string) (acp.McpServer, error) {
	name := strings.TrimSpace(spec.Name)
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "\x00\r\n") {
		return acp.McpServer{}, errors.New("backend: invalid MCP server name")
	}
	rawURL := strings.TrimSpace(spec.URL)
	cmd := strings.TrimSpace(spec.Command)
	if (rawURL == "") == (cmd == "") {
		return acp.McpServer{}, errors.New("backend: MCP endpoint must set exactly one of URL or Command")
	}
	containsNative := func(vals ...string) bool {
		if nativeToken == "" {
			return false
		}
		for _, v := range vals {
			if v != "" && strings.Contains(v, nativeToken) {
				return true
			}
		}
		return false
	}

	if cmd != "" {
		if strings.ContainsAny(cmd, "\x00\r\n") {
			return acp.McpServer{}, errors.New("backend: invalid MCP stdio command")
		}
		for _, a := range spec.Args {
			if strings.ContainsRune(a, '\x00') || containsNative(a) {
				return acp.McpServer{}, errors.New("backend: invalid or sensitive MCP stdio argument")
			}
		}
		env := make([]acp.EnvVariable, 0, len(spec.Env))
		for _, e := range spec.Env {
			if e.Name == "" || strings.ContainsAny(e.Name, "=\x00\r\n") || strings.ContainsAny(e.Value, "\x00\r\n") {
				return acp.McpServer{}, errors.New("backend: invalid MCP stdio env")
			}
			if strings.EqualFold(e.Name, interactionbridge.BackendNativeTokenEnv) || containsNative(e.Value) {
				return acp.McpServer{}, errors.New("backend: native backend credential is forbidden in MCP env")
			}
			env = append(env, acp.EnvVariable{Name: e.Name, Value: e.Value})
		}
		return acp.McpServer{Stdio: &acp.McpServerStdio{
			Name: name, Command: cmd, Args: append([]string{}, spec.Args...), Env: env,
		}}, nil
	}

	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || strings.ContainsAny(rawURL, "\x00\r\n") {
		return acp.McpServer{}, errors.New("backend: invalid MCP HTTP URL")
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return acp.McpServer{}, errors.New("backend: non-loopback HTTP MCP endpoint requires https")
		}
	}
	if containsNative(rawURL) {
		return acp.McpServer{}, errors.New("backend: MCP URL must not embed native credential")
	}
	headers := make([]acp.HttpHeader, 0, len(spec.Headers))
	for _, h := range spec.Headers {
		if h.Name == "" || strings.ContainsAny(h.Name, ":\x00\r\n") || strings.ContainsAny(h.Value, "\x00\r\n") {
			return acp.McpServer{}, errors.New("backend: invalid MCP HTTP header")
		}
		if containsNative(h.Value) {
			return acp.McpServer{}, errors.New("backend: native backend credential is forbidden in MCP header")
		}
		headers = append(headers, acp.HttpHeader{Name: h.Name, Value: h.Value})
	}
	return acp.McpServer{Http: &acp.McpServerHttpInline{
		Name: name, Type: "http", Url: rawURL, Headers: headers,
	}}, nil
}

func cloneMCPSessionSpec(spec MCPSessionServerSpec) MCPSessionServerSpec {
	out := spec
	out.Args = append([]string(nil), spec.Args...)
	out.AllowedBotRoles = append([]string(nil), spec.AllowedBotRoles...)
	out.Env = make([]acp.EnvVariable, len(spec.Env))
	for i, e := range spec.Env {
		out.Env[i] = acp.EnvVariable{Name: e.Name, Value: e.Value}
	}
	out.Headers = make([]acp.HttpHeader, len(spec.Headers))
	for i, h := range spec.Headers {
		out.Headers[i] = acp.HttpHeader{Name: h.Name, Value: h.Value}
	}
	return out
}
