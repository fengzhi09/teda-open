// Package execution 驱动 BoxLite 微虚机和显式的 Docker ACP 档位。
// 实现 runmodel.Executor。本包只做有界委托：不验证产物，不推断子 Agent，不读取宿主全局凭据。
package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/roleprompt"
	"teda/internal/runmodel"
)

// CredentialResolver 由可信宿主实现，按运行档位返回凭据环境变量。只允许返回
// RuntimeProfile.CredentialEnvNames 列出的键；值不会进入 argv、事件、日志或错误文本。
type CredentialResolver func(context.Context, runmodel.RuntimeProfile) (map[string]string, error)

// Config 是 Executor 的构造参数。Env 只放非秘密固定项；凭据只能经 CredentialResolver 注入。
type Config struct {
	BoxLite             *BoxLiteConfig
	WorkspaceID         string // 固定后台工作空间，供检查活动 MCP 授权时匹配
	DockerBinary        string
	DockerMcodeProfiles map[string]runmodel.RuntimeProfile // 受信宿主登记的原生 mcode 删除保护脚本所需档位
	CredentialResolver  CredentialResolver
	Env                 map[string]string

	MemoryBytes int64 // 容器内存上限，同时作为 memory-swap，禁止交换
	CPUs        float64
	PidsLimit   int64
	TmpfsBytes  int64  // /tmp 与任务独占 HOME 各自的 tmpfs 上限
	UID, GID    int    // 0 表示自动：宿主 uid/gid，无有效 uid 时固定 1000
	NetworkName string // Runtime.Network=true 时显式授权的 Docker 网络名，空为 bridge

	FrameLimit            int           // 单帧字节上限
	TotalByteLimit        int64         // 单次运行 ACP 流总字节上限
	NotificationTextLimit int64         // 投射到事件的通知文本总字节上限
	EventTextLimit        int           // 单条事件文本上限
	MaxConcurrentRequests int           // Agent 发起的并发客户端请求上限
	MaxObservedSubagents  int           // 单个 run 内观察的 ACP 子会话数量上限，超出后拒绝并记录一次诊断
	PermissionTimeout     time.Duration // 单次权限等候上限
	PermissionPolicy      PermissionPolicy
	HandshakeTimeout      time.Duration // initialize/session-new/模型选择上限
	CommandTimeout        time.Duration // docker inspect/rm 等短命令上限
	StopTimeout           time.Duration // 停止写入者后等待进程退出的上限

	// ProviderExtensions 是可选的 "_" 扩展方法表，默认空。New 校验并复制，之后的 slice 变化不影响 Executor。
	ProviderExtensions []ProviderExtension

	// MCPServers 是可选的静态受权 MCP 服务基线；New 时做防御性过滤与深拷贝快照。
	MCPServers []acp.McpServer
	// MCPServerResolver 是可选的动态 MCP 解析回调，在每次新建非 plan ACP 会话前实时调用，
	// 参数为 (ctx, Config.WorkspaceID, 目标 goalID)，保证撤权后新会话立即不再注入旧服务。
	MCPServerResolver func(ctx context.Context, workspaceID, goalID string) []acp.McpServer
}

// 执行层保护限额的默认值。0 表示取默认值；负值与超过技术上限的值一律拒绝，避免把配置错误
// 静默变成默认行为或造成内存风险。上限只用于拒绝明显不安全的值，不是产品配额。
const (
	defaultFrameLimit            = 1 << 20
	defaultTotalByteLimit        = 64 << 20
	defaultNotificationTextLimit = 1 << 20
	defaultEventTextLimit        = 4096
	defaultMaxConcurrentRequests = 16
	defaultPermissionTimeout     = 10 * time.Minute
	defaultHandshakeTimeout      = 2 * time.Minute
	defaultCommandTimeout        = 60 * time.Second
	defaultStopTimeout           = 30 * time.Second

	maxFrameLimitBytes            = 64 << 20
	maxTotalByteLimitBytes        = 1 << 40
	maxNotificationTextLimitBytes = 1 << 30
	maxEventTextLimitBytes        = 16 << 20
	maxConcurrentRequestsLimit    = 1024
	maxObservedSubagentsLimit     = 4096
)

// 受信配置键名只用于诊断提示：execution 不读取 YAML，键名与 l2config.Config 保持一致，
// 命中限额时错误文本直接指出可调键，避免用户只能看到裸数字。
const (
	diagKeyFrameLimit            = "acp_frame_limit"
	diagKeyTotalByteLimit        = "acp_total_byte_limit"
	diagKeyNotificationTextLimit = "acp_notification_text_limit"
	diagKeyEventTextLimit        = "acp_event_text_limit"
	diagKeyMaxObservedSubagents  = "max_observed_subagents"
	diagKeyPermissionTimeout     = "permission_timeout_seconds"
	diagKeyHandshakeTimeout      = "handshake_timeout_seconds"
)

func (c Config) withDefaults() (Config, error) {
	if c.DockerBinary == "" {
		c.DockerBinary = "docker"
	}
	if c.MemoryBytes <= 0 {
		c.MemoryBytes = 2 << 30
	}
	if c.CPUs <= 0 {
		c.CPUs = 2
	}
	if c.PidsLimit <= 0 {
		c.PidsLimit = 256
	}
	if c.TmpfsBytes <= 0 {
		c.TmpfsBytes = 256 << 20
	}
	if c.UID <= 0 {
		if c.UID = os.Getuid(); c.UID <= 0 {
			c.UID = 1000
		}
	}
	if c.GID <= 0 {
		if c.GID = os.Getgid(); c.GID <= 0 {
			c.GID = 1000
		}
	}
	if c.NetworkName == "" {
		c.NetworkName = "bridge"
	}
	if err := validateNetworkName(c.NetworkName); err != nil {
		return c, err
	}
	var err error
	if c.FrameLimit, err = intLimit(c.FrameLimit, defaultFrameLimit, maxFrameLimitBytes, "FrameLimit", diagKeyFrameLimit); err != nil {
		return c, err
	}
	if c.TotalByteLimit, err = int64Limit(c.TotalByteLimit, defaultTotalByteLimit, maxTotalByteLimitBytes, "TotalByteLimit", diagKeyTotalByteLimit); err != nil {
		return c, err
	}
	if c.NotificationTextLimit, err = int64Limit(c.NotificationTextLimit, defaultNotificationTextLimit, maxNotificationTextLimitBytes, "NotificationTextLimit", diagKeyNotificationTextLimit); err != nil {
		return c, err
	}
	if c.EventTextLimit, err = intLimit(c.EventTextLimit, defaultEventTextLimit, maxEventTextLimitBytes, "EventTextLimit", diagKeyEventTextLimit); err != nil {
		return c, err
	}
	if c.MaxConcurrentRequests, err = intLimit(c.MaxConcurrentRequests, defaultMaxConcurrentRequests, maxConcurrentRequestsLimit, "MaxConcurrentRequests", ""); err != nil {
		return c, err
	}
	if c.MaxObservedSubagents, err = intLimit(c.MaxObservedSubagents, defaultMaxObservedSubagents, maxObservedSubagentsLimit, "MaxObservedSubagents", diagKeyMaxObservedSubagents); err != nil {
		return c, err
	}
	if c.PermissionTimeout, err = durationLimit(c.PermissionTimeout, defaultPermissionTimeout, "PermissionTimeout", diagKeyPermissionTimeout); err != nil {
		return c, err
	}
	if c.PermissionPolicy, err = c.PermissionPolicy.Normalize(); err != nil {
		return c, err
	}
	if c.HandshakeTimeout, err = durationLimit(c.HandshakeTimeout, defaultHandshakeTimeout, "HandshakeTimeout", diagKeyHandshakeTimeout); err != nil {
		return c, err
	}
	if c.CommandTimeout, err = durationLimit(c.CommandTimeout, defaultCommandTimeout, "CommandTimeout", ""); err != nil {
		return c, err
	}
	if c.StopTimeout, err = durationLimit(c.StopTimeout, defaultStopTimeout, "StopTimeout", ""); err != nil {
		return c, err
	}
	extensions, err := snapshotProviderExtensions(c.ProviderExtensions)
	if err != nil {
		return c, err
	}
	c.ProviderExtensions = extensions
	c.MCPServers = sanitizeSessionMCPServers(c.MCPServers)
	for k, v := range c.Env {
		if !envNamePat.MatchString(k) {
			return c, fmt.Errorf("%w: Config.Env key %q is not a valid environment name", runmodel.ErrInvalid, k)
		}
		if k == "HOME" || k == "TMPDIR" {
			return c, fmt.Errorf("%w: Config.Env[%s] is reserved for the container tmpfs mounts", runmodel.ErrInvalid, k)
		}
		if strings.ContainsAny(v, "\x00\r\n") {
			return c, fmt.Errorf("%w: Config.Env[%s] contains control characters", runmodel.ErrInvalid, k)
		}
	}
	return c, nil
}

// intLimit 校验 int 型限额：0 取默认值，负值与超过技术上限的值拒绝。
func intLimit(value, def, max int, name, key string) (int, error) {
	if value < 0 || value > max {
		return 0, fmt.Errorf("%w: Config.%s (%s) must be between 0 and %d", runmodel.ErrInvalid, name, limitKeyLabel(key), max)
	}
	if value == 0 {
		return def, nil
	}
	return value, nil
}

// int64Limit 与 intLimit 相同，供字节总量等 int64 字段使用。
func int64Limit(value, def, max int64, name, key string) (int64, error) {
	if value < 0 || value > max {
		return 0, fmt.Errorf("%w: Config.%s (%s) must be between 0 and %d", runmodel.ErrInvalid, name, limitKeyLabel(key), max)
	}
	if value == 0 {
		return def, nil
	}
	return value, nil
}

// durationLimit 校验时限：0 取默认值，负值拒绝；time.Duration 本身已限制溢出范围。
func durationLimit(value, def time.Duration, name, key string) (time.Duration, error) {
	if value < 0 {
		return 0, fmt.Errorf("%w: Config.%s (%s) must not be negative", runmodel.ErrInvalid, name, limitKeyLabel(key))
	}
	if value == 0 {
		return def, nil
	}
	return value, nil
}

func limitKeyLabel(key string) string {
	if key == "" {
		return "internal"
	}
	return key
}

// validateNetworkName 只接受 Docker 自定义网络名。host 与 container:<name> 会继承宿主或其他容器的
// 网络栈，直接拒绝；bridge 等自定义网络不提供域名级出站限制，本包不声称实现。
func validateNetworkName(name string) error {
	if name == "host" || name == "none" || strings.HasPrefix(name, "container:") || !networkNamePat.MatchString(name) {
		return fmt.Errorf("%w: Config.NetworkName %q must be a Docker user-defined network name, not host, none or container:<name>", runmodel.ErrInvalid, truncate(name, 64))
	}
	return nil
}

// Executor 是通过可替换隔离传输层驱动 ACP v1 L2 的 runmodel.Executor。
// 零值不可用，须经 New 构造。
type Executor struct {
	cfg       Config
	transport sandboxTransport
	ext       *providerExtensions

	mu   sync.Mutex
	live map[string]*runState
	// stopping 记录 Stop 已受理、尚未确认结束的运行句柄。Execute 登记时发现同名记录即以 stopped 返回，
	// 避免 Stop 观察到“无运行”后创建流程才启动的竞态。
	stopping map[string]bool
	// lastSubagents 按启动身份句柄（Container）有界缓存最近运行的子运行核对快照，供紧随其后的 Stop/Reconcile
	// 在严格校验 RunIdentity 后复用；跨进程重启后由 taskruntime 的持久状态承接对账。
	lastSubagents map[string]trackedSubagents
	lastOrder     []string

	mcpMu       sync.RWMutex
	mcpResolver func(ctx context.Context, workspaceID, goalID string) []acp.McpServer
}

const maxTrackedSubagentRuns = 256

type trackedSubagents struct {
	id        runmodel.RunIdentity
	subagents []runmodel.SubagentState
}

type runState struct {
	id        runmodel.RunIdentity
	cancel    context.CancelCauseFunc
	done      chan struct{}
	subagents *subagentIndex
	mcpTurn   atomic.Pointer[l2MCPTurn]
}

// New 校验 Config 并构造 Docker Executor（保留 Docker 原行为）。
func New(cfg Config) (*Executor, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	ext, err := newProviderExtensions(cfg.ProviderExtensions)
	if err != nil {
		return nil, err
	}
	return &Executor{
		cfg:         cfg,
		transport:   newDockerTransport(cfg),
		ext:         ext,
		live:        map[string]*runState{},
		stopping:    map[string]bool{},
		mcpResolver: cfg.MCPServerResolver,
	}, nil
}

// SetMCPServerResolver 动态设置每次 session/new 前调用的 MCP 服务解析回调；传 nil 清除实例级回调。
// 未设置实例级回调时，Executor 回退到当前 Config.WorkspaceID 经 RegisterWorkspaceMCPServerResolver 登记的回调。
func (e *Executor) SetMCPServerResolver(fn func(ctx context.Context, workspaceID, goalID string) []acp.McpServer) {
	if e == nil {
		return
	}
	e.mcpMu.Lock()
	e.mcpResolver = fn
	e.mcpMu.Unlock()
}

// resolveSessionMCPServers 在创建 ACP 会话的当下合并静态快照与实时解析结果，并统一过滤深拷贝。
func (e *Executor) resolveSessionMCPServers(ctx context.Context, spec runmodel.RunSpec) []acp.McpServer {
	if e == nil {
		return []acp.McpServer{}
	}
	base := sanitizeSessionMCPServers(e.cfg.MCPServers)
	wsID := strings.TrimSpace(e.cfg.WorkspaceID)
	goalID := strings.TrimSpace(spec.Spec.GoalID)
	if goalID == "" && spec.Spec.CodingSOP != nil {
		goalID = strings.TrimSpace(spec.Spec.CodingSOP.GoalID)
	}
	e.mcpMu.RLock()
	fn := e.mcpResolver
	e.mcpMu.RUnlock()
	if fn != nil {
		base = append(base, fn(ctx, wsID, goalID)...)
	} else {
		base = append(base, ResolveWorkspaceMCPServers(ctx, wsID, goalID)...)
	}
	return sanitizeSessionMCPServers(base)
}

func sameRunIdentity(a, b runmodel.RunIdentity) bool {
	if a.Task != b.Task || a.Run != b.Run || a.GrantEpoch != b.GrantEpoch || a.Container != b.Container {
		return false
	}
	if a.Dispatch != "" && b.Dispatch != "" && a.Dispatch != b.Dispatch {
		return false
	}
	if a.Session != "" && b.Session != "" && a.Session != b.Session {
		return false
	}
	return true
}

func (e *Executor) rememberSubagents(id runmodel.RunIdentity, list []runmodel.SubagentState) {
	if id.Container == "" || len(list) == 0 {
		return
	}
	snap := runmodel.CloneSubagents(list)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastSubagents == nil {
		e.lastSubagents = make(map[string]trackedSubagents)
	}
	if _, exists := e.lastSubagents[id.Container]; !exists {
		if len(e.lastOrder) >= maxTrackedSubagentRuns {
			oldest := e.lastOrder[0]
			e.lastOrder = e.lastOrder[1:]
			delete(e.lastSubagents, oldest)
		}
		e.lastOrder = append(e.lastOrder, id.Container)
	}
	e.lastSubagents[id.Container] = trackedSubagents{id: id, subagents: snap}
}

func (e *Executor) subagentsForIdentity(id runmodel.RunIdentity) []runmodel.SubagentState {
	if id.Container == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if st := e.live[id.Container]; st != nil {
		if !sameRunIdentity(st.id, id) {
			return nil
		}
		if st.subagents != nil {
			return st.subagents.snapshotForIdentity(id)
		}
		return nil
	}
	entry, ok := e.lastSubagents[id.Container]
	if !ok || !sameRunIdentity(entry.id, id) {
		return nil
	}
	return runmodel.CloneSubagents(entry.subagents)
}

func reconcileSubagentSnapshot(list []runmodel.SubagentState, confirmed bool, containerState runmodel.ObservedState, detail string, now time.Time) []runmodel.SubagentState {
	if len(list) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	out := runmodel.CloneSubagents(list)
	cleanDetail := sanitizeSubagentLabel(detail, 320)
	for i := range out {
		out[i].ContainerState = containerState
		out[i].UpdatedAt = now
		if confirmed {
			out[i].ReconcileState = runmodel.SubagentReconcileTerminated
			switch out[i].CancelState {
			case runmodel.SubagentCancelConfirmed:
				out[i].ReconcileDetail = "子会话已确认取消且执行容器已回收终止"
			case runmodel.SubagentCancelRequested:
				out[i].ReconcileDetail = "已发送子会话取消通知（无协议回执），所属执行容器已确认回收终止"
			case runmodel.SubagentCancelSendFailed:
				out[i].ReconcileDetail = "子会话取消通知发送失败，但所属执行容器已确认回收终止"
			case runmodel.SubagentCancelSkippedUnsupported:
				out[i].ReconcileDetail = "子运行仅观察/不支持单独取消，已随执行容器回收确认终止"
			case runmodel.SubagentCancelSkippedTerminated:
				out[i].ReconcileDetail = "子运行停止前已处于 idle，所属执行容器已确认回收"
			default:
				if out[i].Lifecycle.Terminated() {
					out[i].ReconcileDetail = "子运行已报告 idle 且所属执行容器已确认回收"
				} else {
					out[i].ReconcileDetail = "所属执行容器已确认回收终止"
				}
			}
			continue
		}
		out[i].ReconcileState = runmodel.SubagentReconcileUnconfirmed
		prefix := "所属执行容器回收未确认，保留未确认状态并阻止重发"
		switch out[i].CancelState {
		case runmodel.SubagentCancelSendFailed:
			prefix = "子会话取消通知发送失败且执行容器回收未确认，阻止重发"
		case runmodel.SubagentCancelRequested:
			prefix = "已发子会话取消但无回执且执行容器回收未确认，阻止重发"
		case runmodel.SubagentCancelSkippedUnsupported:
			prefix = "子运行不支持单独取消且执行容器回收未确认，阻止重发"
		case runmodel.SubagentCancelSkippedTerminated:
			prefix = "子运行上次报告 idle，但所属执行容器回收未确认，阻止重发"
		}
		if cleanDetail != "" {
			out[i].ReconcileDetail = sanitizeSubagentLabel(prefix+"（"+cleanDetail+"）", 512)
		} else {
			out[i].ReconcileDetail = prefix
		}
	}
	return out
}

func effectiveRunDeadline(runCtx context.Context, spec runmodel.RunSpec) *time.Time {
	var dl *time.Time
	if t, ok := runCtx.Deadline(); ok {
		u := t.UTC()
		dl = &u
	}
	if spec.Spec.Budget != nil && spec.Spec.Budget.Enabled && spec.Spec.Budget.Deadline != nil && !spec.Spec.Budget.Deadline.IsZero() {
		bd := spec.Spec.Budget.Deadline.UTC()
		if dl == nil || bd.Before(*dl) {
			dl = &bd
		}
	}
	return dl
}

func (e *Executor) noteNeverStartedIfIdle(spec runmodel.RunSpec) {
	if e == nil || e.transport == nil || spec.Task == "" {
		return
	}
	name, err := containerName(spec.Run)
	if err != nil {
		return
	}
	e.mu.Lock()
	_, busy := e.live[name]
	e.mu.Unlock()
	if busy {
		return
	}
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: name}
	e.transport.noteNeverStarted(spec, id)
}

func (e *Executor) beginStop(id runmodel.RunIdentity) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if st := e.live[id.Container]; st != nil && !sameRunIdentity(st.id, id) {
		return false
	}
	e.stopping[id.Container] = true
	return true
}

func (e *Executor) register(name string, st *runState) (ok, stopping bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, busy := e.live[name]; busy {
		return false, false
	}
	e.live[name] = st
	return true, e.stopping[name]
}

func (e *Executor) unregister(name string, st *runState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.live[name] == st {
		delete(e.live, name)
	}
}

func (e *Executor) lookup(name string) (*runState, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st, stopping := e.live[name], e.stopping[name]
	return st, stopping
}

func (e *Executor) markStopping(name string, v bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if v {
		e.stopping[name] = true
	} else {
		delete(e.stopping, name)
	}
}

type redactor struct{ values []string }

var sensitiveKeyPat = regexp.MustCompile(`(?i)(key|token|secret|passw|pwd|auth|credential|cookie|session|private|sign|cert)`)

func newRedactor(secrets map[string]string) *redactor {
	r := &redactor{}
	for k, v := range secrets {
		r.addNamed(k, v)
	}
	sort.Slice(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
	return r
}

// addNamed 收集需要遮蔽的文本：name 是承载值 v 的环境变量名。凭据值若是 JSON，整段之外还要遮蔽其中的
// 敏感叶子，因为 agent 可能只回显某个字段而不是整段凭据。敏感键之下的叶子继承敏感性；非敏感键下的
// 普通值保持可读。名字命中敏感模式时（如 *_SECRETS、*_AUTH、*_TOKEN），v 内没有键的数组元素也
// 继承敏感性，否则 agent 单独回显其中的短 token 会原样进入事件文本。
func (r *redactor) addNamed(name, v string) {
	if v == "" {
		return
	}
	r.values = append(r.values, v)
	r.walkJSON(v, name, false, 0, true)
}

func (r *redactor) walkJSON(text, key string, inherited bool, depth int, envScope bool) {
	trimmed := strings.TrimSpace(text)
	if depth > 4 || len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') || !json.Valid([]byte(trimmed)) {
		return
	}
	var node any
	if json.Unmarshal([]byte(trimmed), &node) != nil {
		return
	}
	r.walk(node, key, inherited, depth, envScope)
}

// envScope 表示 key 是承载整段值的环境变量名：名字敏感时只有没有键的数组元素继承敏感性，
// 对象成员按自己的键重新判定。JSON 内部的敏感键（如 "token"）则让全部后代继承。
func (r *redactor) walk(node any, key string, inherited bool, depth int, envScope bool) {
	sensitive := inherited || (key != "" && sensitiveKeyPat.MatchString(key))
	childInherited := sensitive && !envScope
	switch n := node.(type) {
	case map[string]any:
		for k, child := range n {
			r.walk(child, k, childInherited, depth, false)
		}
	case []any:
		for _, child := range n {
			r.walk(child, key, sensitive, depth, envScope)
		}
	case string:
		if n != "" && (sensitive || len(n) >= 24) {
			r.values = append(r.values, n)
		}
		r.walkJSON(n, key, childInherited, depth+1, false)
	case float64, bool:
		if sensitive {
			raw, _ := json.Marshal(n)
			r.values = append(r.values, string(raw))
		}
	}
}

func (r *redactor) redact(s string) string {
	if r == nil {
		return s
	}
	for _, v := range r.values {
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	return s
}

type redactedError struct {
	err error
	msg string
}

func (e redactedError) Error() string { return e.msg }
func (e redactedError) Unwrap() error { return e.err }

func (r *redactor) redactErr(err error) error {
	if err == nil || r == nil {
		return err
	}
	msg := r.redact(err.Error())
	if msg == err.Error() {
		return err
	}
	return redactedError{err: err, msg: msg}
}

func (e *Executor) resolveCredentials(ctx context.Context, profile runmodel.RuntimeProfile) (map[string]string, error) {
	if len(profile.CredentialEnvNames) == 0 {
		return nil, nil
	}
	if e.cfg.CredentialResolver == nil {
		return nil, fmt.Errorf("%w: profile %s lists credentials but Config.CredentialResolver is nil", ErrCapabilityUnavailable, profile.Ref)
	}
	for _, n := range profile.CredentialEnvNames {
		if _, fixed := e.cfg.Env[n]; fixed || n == "HOME" || n == "TMPDIR" {
			return nil, fmt.Errorf("%w: Config.Env carries credential name %q; credentials only travel through CredentialResolver", runmodel.ErrInvalid, n)
		}
	}
	vals, err := e.cfg.CredentialResolver(ctx, profile)
	if err != nil {
		return nil, fmt.Errorf("execution: credential resolver failed: %w", err)
	}
	allowed := map[string]bool{}
	for _, n := range profile.CredentialEnvNames {
		allowed[n] = true
	}
	out := make(map[string]string, len(vals))
	for k, v := range vals {
		if !allowed[k] {
			return nil, fmt.Errorf("%w: resolver returned %q which CredentialEnvNames does not list", runmodel.ErrInvalid, k)
		}
		if !envNamePat.MatchString(k) || strings.ContainsAny(v, "\x00\r\n") {
			return nil, fmt.Errorf("%w: credential %q is not an injectable environment entry", runmodel.ErrInvalid, k)
		}
		out[k] = v
	}
	return out, nil
}

func buildPrompt(ctx context.Context, spec runmodel.RunSpec) string {
	network := "Network: none."
	if spec.Spec.Runtime.Network {
		network = "Network: an explicitly authorized Docker bridge; treat it as untrusted egress."
	}
	return buildScopedPrompt(ctx, spec, workspaceMount, inputMountRoot, network)
}

func buildScopedPrompt(ctx context.Context, spec runmodel.RunSpec, work, inputs, network string) string {
	var b strings.Builder
	b.WriteString(roleprompt.WithCodingGuide(ctx, roleprompt.CodingExecute, "You are the delegated coding agent for one TEDA task turn.\n"))
	fmt.Fprintf(&b, "Write only inside %s, the task's private execution copy and current working directory. Modify only approved files. Never look for or modify the original project.\n", work)
	switch count := len(spec.Spec.Workspace.ReadOnly); {
	case count == 0:
		b.WriteString("No additional read-only reference snapshots are assigned.\n")
	case inputs != "":
		b.WriteString("Assigned read-only reference snapshots (use only confirmed access):\n")
		for i := range count {
			fmt.Fprintf(&b, "- %s/%d\n", inputs, i)
		}
	default:
		b.WriteString("Read-only snapshots are separate from your working directory. Use them only through an explicitly granted resource entry.\n")
	}
	b.WriteString(network + "\n")
	b.WriteString("Goal mode: host. TEDA records the goal and delegates this single bounded turn; no native goal lifecycle is requested. Finish the goal, then end your turn.\n\nGoal:\n")
	b.WriteString(truncate(strings.TrimSpace(spec.Spec.Goal), 64<<10))
	b.WriteString("\n")
	return b.String()
}

type execOptions struct {
	planMode  bool
	rawPrompt string
}

// Execute 启动受控隔离环境、完成 ACP 握手、模型选择并发送一次 prompt。
// ctx 来自后台任务寿命：取消或超时会走 session/cancel、有界停止与底层清理确认。
func (e *Executor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	return e.execute(ctx, spec, obs, execOptions{})
}

func (e *Executor) execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer, opts execOptions) (runmodel.ExecutionOutcome, error) {
	out := runmodel.ExecutionOutcome{}
	if e == nil || e.transport == nil {
		return out, errors.New("execution: executor is not initialized")
	}
	if obs == nil {
		return out, errors.New("execution: observer is required")
	}
	if err := spec.Validate(); err != nil {
		return out, err
	}
	name, err := containerName(spec.Run)
	if err != nil {
		return out, err
	}
	usagePhase := "execute"
	if opts.planMode {
		usagePhase = "plan"
	}
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: name,
		Dispatch: runmodel.DispatchFor(spec.Task, spec.Run, usagePhase)}
	out.Identity = id

	// 本构建只实现 host 目标模式。没有原生的创建、状态与清理生命周期，就不能凭能力声明放行，
	// 所以 native_required 在任何隔离进程和 prompt 之前明确失败。
	if spec.Spec.GoalMode == runmodel.GoalNativeRequired {
		e.transport.noteNeverStarted(spec, id)
		out.Status, out.EndReason, out.Detail = runmodel.StatusFailed, "error", ErrCapabilityUnavailable.Error()+": only GoalHost is implemented; native goal create/status/cleanup lifecycle is unavailable in this build"
		return out, ErrCapabilityUnavailable
	}

	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(errors.New("execution: execute returned"))
	if spec.Spec.Deadline > 0 {
		var dcancel context.CancelFunc
		runCtx, dcancel = context.WithDeadlineCause(runCtx, time.Now().Add(spec.Spec.Deadline), errors.New("execution: task deadline exceeded"))
		defer dcancel()
	}
	deadlineAt := effectiveRunDeadline(runCtx, spec)
	subagents := newSubagentIndexWithBinding(e.cfg.MaxObservedSubagents, runBindingFromSpec(spec, id.Container, deadlineAt), nil)
	st := &runState{id: id, cancel: cancel, done: make(chan struct{}), subagents: subagents}
	ok, stopping := e.register(name, st)
	if !ok {
		cancel(errors.New("execution: duplicate run"))
		return out, fmt.Errorf("execution: run %q already executes in this process", spec.Run)
	}
	defer func() {
		e.unregister(name, st)
		close(st.done)
	}()
	if stopping {
		e.transport.noteNeverStarted(spec, id)
		cancel(errors.New("execution: stop requested"))
		out.Status, out.EndReason, out.Detail = runmodel.StatusStopped, "stop", "stop requested before the container was created; observed=absent"
		return out, nil
	}
	// 登记之后的任何失败都发生在隔离进程创建前后，先按 failed 收口，再由正常路径改写。
	out.Status, out.EndReason = runmodel.StatusFailed, "error"

	if strings.HasPrefix(spec.Spec.Runtime.Image, BoxLiteImagePrefix) {
		return e.executeBoxLite(runCtx, spec, obs, out, opts, st, deadlineAt)
	}
	prep, err := e.transport.prepare(runCtx, spec, id, opts.planMode)
	if err != nil {
		e.transport.noteNeverStarted(spec, id)
		cancel(err)
		return out, err
	}
	creds, err := e.resolveCredentials(runCtx, spec.Spec.Runtime)
	if err != nil {
		e.transport.noteNeverStarted(spec, id)
		cancel(err)
		return out, err
	}
	red := newRedactor(creds)
	subagents.ensureBinding(spec, id.Container, deadlineAt, red.redact)

	proc, err := e.transport.start(runCtx, prep, creds)
	if err != nil {
		e.transport.noteNeverStarted(spec, id)
		err = red.redactErr(err)
		cancel(err)
		out.Detail = red.redact("error=" + err.Error())
		return out, err
	}
	textLimit := e.cfg.EventTextLimit
	ext := e.ext
	if opts.planMode {
		// 规划响应以纯 JSON 流式返回，抬高单块限额避免截断单个大块，同时启用严格预算失败。
		if planEventTextLimit > textLimit {
			textLimit = planEventTextLimit
		}
		if e.cfg.FrameLimit > 0 && textLimit > e.cfg.FrameLimit {
			textLimit = e.cfg.FrameLimit
		}
		ext = &providerExtensions{}
	}
	proj := &projector{spec: spec, obs: obs, redact: red.redact, textLimit: textLimit,
		totalLimit: e.cfg.NotificationTextLimit, strictBudget: opts.planMode, phase: usagePhase, subagents: subagents}
	proj.onError = func(err error) { cancel(fmt.Errorf("execution: observer rejected event: %w", err)) }
	// 回调对象必须先于连接完整构造：SDK 构造成功后立即开始读取并分发。
	broker := &permissionBroker{spec: spec, obs: obs, timeout: e.cfg.PermissionTimeout,
		redact: red.redact, subagents: subagents, denyAll: opts.planMode, policy: e.cfg.PermissionPolicy,
		diag: func(text string) { proj.emit(runmodel.EventNativeSubagent, "", 0, text) }}
	client := &policyClient{broker: broker, proj: proj, ext: ext, run: extRun{spec: spec, subagents: subagents, ctx: runCtx}}
	conn, err := newACPConn(client, proc.stdin(), proc.stdout(), e.cfg)
	if err != nil {
		cancel(fmt.Errorf("execution: acp connection: %w", err))
		_, confirmed, cleanupDetail := proc.teardown(context.WithoutCancel(runCtx), id, nil, e.cfg.StopTimeout, true)
		if !confirmed {
			return out, fmt.Errorf("%s: %w", red.redact(cleanupDetail), ErrCleanupUnconfirmed)
		}
		return out, red.redactErr(err)
	}

	proj.emitDispatch(runmodel.EventRunStarted, 0, proc.startEventText(id, spec), runmodel.DispatchAccepted)

	endMCPObservation := st.beginL2MCPObservation(runCtx, opts.planMode, nil)
	stopReason, runErr := e.drive(runCtx, conn, broker, proj, spec, proc, opts)
	endMCPObservation()
	if broker.sessionID == "" {
		broker.sessionID = subagents.rootSession()
	}
	id.Session = broker.sessionID
	grace := e.cfg.StopTimeout
	canceled := runCtx.Err() != nil
	if canceled {
		cancelCtx := context.WithoutCancel(runCtx)
		// 严格按目标、任务、父运行、授权代次、启动身份与受控根会话核对后，
		// 按深到浅顺序逐个取消确认可控且未终止的后代；未证实归属、不支持取消或已终止的绝不乱发取消。
		if targets, ok := subagents.beginCancelForIdentity(id, time.Now()); ok {
			for _, childSessionID := range targets {
				sendErr := conn.cancelSession(cancelCtx, childSessionID)
				subagents.recordCancelResult(id, childSessionID, sendErr, time.Now())
			}
		}
		if broker.sessionID != "" {
			_ = conn.cancelSession(cancelCtx, broker.sessionID)
		}
		grace = 5 * time.Second
	}
	// drive 与受控取消通知返回后封口，避免连接关闭和容器回收期间泄漏迟到的子会话通知。
	proj.finish()
	exitCode, confirmed, cleanupDetail := proc.teardown(context.WithoutCancel(runCtx), id, conn, grace, canceled)

	containerState := runmodel.ObservedUnknown
	if confirmed {
		containerState = proc.confirmedState()
	}
	if reconciled := subagents.reconcileContainer(id, confirmed, containerState, cleanupDetail, time.Now()); len(reconciled) > 0 {
		out.Subagents = reconciled
		e.rememberSubagents(id, reconciled)
	}

	cause := context.Cause(runCtx)
	switch {
	case opts.planMode && runCtx.Err() != nil:
		out.Status, out.EndReason = runmodel.StatusStopped, "stop"
	case runErr == nil && stopReason == "end_turn":
		out.Status, out.EndReason = runmodel.StatusClaimedComplete, "end_turn"
	case runErr == nil && stopReason == "cancelled":
		out.Status, out.EndReason = runmodel.StatusStopped, "cancelled"
	case runErr == nil:
		out.Status, out.EndReason = runmodel.StatusFailed, stopReason
	case runCtx.Err() != nil:
		out.Status, out.EndReason = runmodel.StatusStopped, "stop"
	case errors.Is(runErr, ErrClosed):
		out.Status, out.EndReason = runmodel.StatusFailed, "exit"
	default:
		out.Status, out.EndReason = runmodel.StatusFailed, "error"
	}
	out.ExitCode = exitCode
	out.Identity.Session = broker.sessionID
	out.Detail = strings.TrimSpace(fmt.Sprintf("%s|session=%s|agent=%s|stderr=%s",
		endDetail(runErr, cause), broker.sessionID, broker.agentName, truncate(strings.TrimSpace(proc.stderr()), 400)))
	if warnings := conn.warnings(); warnings > 0 {
		out.Detail += fmt.Sprintf("|sdk_warnings=%d", warnings)
	}
	if permissionDiag := broker.diagnostic(); permissionDiag != "" {
		out.Detail += "|" + permissionDiag
	}
	if !confirmed {
		out.Status = runmodel.StatusFailed
		out.Detail = cleanupDetail + "|" + out.Detail
		out.Detail = red.redact(out.Detail)
		proj.emitDispatch(runmodel.EventRunEnded, exitCode, fmt.Sprintf("status=%s end_reason=%s cleanup=unconfirmed", out.Status, out.EndReason), runmodel.DispatchUnknown)
		return out, ErrCleanupUnconfirmed
	}
	out.Detail = red.redact(out.Detail)
	dispatchStatus := runmodel.DispatchUnknown
	if runErr == nil && (stopReason == "end_turn" || stopReason == "cancelled") {
		dispatchStatus = runmodel.DispatchReported
	}
	proj.emitDispatch(runmodel.EventRunEnded, exitCode, fmt.Sprintf("status=%s end_reason=%s cleanup=confirmed", out.Status, out.EndReason), dispatchStatus)
	if runErr != nil && out.Status == runmodel.StatusFailed {
		return out, red.redactErr(runErr)
	}
	return out, nil
}

func networkName(cfg Config, spec runmodel.RunSpec) string {
	if !spec.Spec.Runtime.Network {
		return "none"
	}
	return cfg.NetworkName + " (egress is not restricted)"
}

func modelLabel(model string) string {
	if model == "" {
		return "profile-default"
	}
	return model
}

func endDetail(err error, cause error) string {
	switch {
	case err != nil:
		return "error=" + err.Error()
	case cause != nil:
		return "cause=" + cause.Error()
	default:
		return "completed"
	}
}

// diagnoseHandshake 把握手阶段因自身期限到达而失败的原因与可调键写进错误；运行被取消时不冒充握手超时。
func diagnoseHandshake(hctx context.Context, err error, timeout time.Duration) error {
	if hctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("execution: handshake timed out after %s (config: %s): %w", timeout, diagKeyHandshakeTimeout, err)
	}
	return err
}

func (e *Executor) drive(runCtx context.Context, conn *acpConn, broker *permissionBroker, proj *projector, spec runmodel.RunSpec, proc transportProc, opts execOptions) (string, error) {
	hctx, cancel := context.WithTimeout(runCtx, e.cfg.HandshakeTimeout)
	defer cancel()
	var (
		agentName string
		err       error
	)
	if opts.planMode {
		agentName, err = conn.initializeWithCaps(hctx, acp.ClientCapabilities{})
	} else {
		agentName, err = conn.initialize(hctx)
	}
	if err != nil {
		return "", diagnoseHandshake(hctx, err, e.cfg.HandshakeTimeout)
	}
	broker.agentName = agentName
	// 根会话 ID 只来自 session/new 响应，经 SDK 的响应 hook 在后续通知分发前发布并回放握手期间
	// 缓冲的通知；不从不受信的首帧猜 root。
	var mcpServers []acp.McpServer
	if !opts.planMode {
		mcpServers = e.resolveSessionMCPServers(runCtx, spec)
	}
	sess, err := conn.newSession(hctx, proc.sessionCwd(), proj.publishRoot, mcpServers)
	if err != nil {
		return "", diagnoseHandshake(hctx, err, e.cfg.HandshakeTimeout)
	}
	broker.sessionID = sess.ID
	model, err := selectModel(hctx, conn, sess, spec.Spec.Runtime.Model)
	if err != nil {
		return "", diagnoseHandshake(hctx, err, e.cfg.HandshakeTimeout)
	}
	if opts.planMode {
		return conn.prompt(runCtx, sess.ID, opts.rawPrompt)
	}
	proj.emit(runmodel.EventAssistantText, "", 0, fmt.Sprintf("session established: agent=%s model=%s", agentName, model))
	return conn.prompt(runCtx, sess.ID, proc.prompt(runCtx, spec))
}

func validateIdentity(id runmodel.RunIdentity) error {
	name, err := containerName(id.Run)
	if err != nil {
		return err
	}
	if id.Container != name || id.Task == "" {
		return fmt.Errorf("%w: identity container must be %s and task must be set", runmodel.ErrInvalid, name)
	}
	return nil
}

// Stop 幂等地终止运行。只有底层容器或沙箱进程组确认结束才返回 Stopped=true；归属不明或清理未确认时返回 false。
func (e *Executor) Stop(ctx context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	receipt := runmodel.StopReceipt{Identity: id, At: time.Now()}
	if e == nil || e.transport == nil {
		return receipt, errors.New("execution: executor is not initialized")
	}
	if err := validateIdentity(id); err != nil {
		return receipt, err
	}
	if !e.beginStop(id) {
		receipt.Reason = "running process identity differs; observed=unknown"
		return receipt, e.transport.identityMismatchError(id)
	}
	defer e.markStopping(id.Container, false)

	waitRun := func() error {
		for {
			st, _ := e.lookup(id.Container)
			if st == nil {
				return nil
			}
			if !sameRunIdentity(st.id, id) {
				receipt.Reason = "running process identity differs; observed=unknown"
				return e.transport.identityMismatchError(id)
			}
			st.cancel(errors.New("execution: stop requested"))
			select {
			case <-st.done:
			case <-time.After(e.cfg.StopTimeout):
				receipt.Reason = "run is still stopping; observed=unknown"
				if st.subagents != nil {
					receipt.Subagents = st.subagents.snapshotUnconfirmedForIdentity(id, runmodel.ObservedUnknown, receipt.Reason, time.Now())
				}
				return errStopPending
			case <-ctx.Done():
				receipt.Reason = "stop context ended while the run was stopping; observed=unknown"
				if st.subagents != nil {
					receipt.Subagents = st.subagents.snapshotUnconfirmedForIdentity(id, runmodel.ObservedUnknown, receipt.Reason, time.Now())
				}
				return ctx.Err()
			}
		}
	}
	if err := waitRun(); err != nil {
		if errors.Is(err, errStopPending) {
			return receipt, nil
		}
		return receipt, err
	}
	// 标记在 Stop 返回前一直保留：期间登记的 Execute 会看到标记并以 stopped 返回，不会创建进程或容器。
	if c := e.cfg.BoxLite; c != nil && c.owns(id) {
		seen, err := c.observe(id)
		receipt.Stopped = seen.State == runmodel.ObservedTerminated
		receipt.Reason = seen.Detail
		return receipt, err
	}
	receipt, err := e.transport.stop(ctx, id)
	if !errors.Is(err, ErrNotOwned) {
		if tracked := e.subagentsForIdentity(id); len(tracked) > 0 {
			if err == nil && receipt.Stopped {
				cState := runmodel.ObservedTerminated
				if tracked[0].ContainerState == runmodel.ObservedMissing || strings.Contains(receipt.Reason, "absent") {
					cState = runmodel.ObservedMissing
				}
				reconciled := reconcileSubagentSnapshot(tracked, true, cState, receipt.Reason, time.Now())
				receipt.Subagents = reconciled
				e.rememberSubagents(id, reconciled)
			} else {
				reconciled := reconcileSubagentSnapshot(tracked, false, runmodel.ObservedUnknown, receipt.Reason, time.Now())
				receipt.Subagents = reconciled
				e.rememberSubagents(id, reconciled)
			}
		}
	}
	return receipt, err
}

var errStopPending = errors.New("execution: run is still stopping")

// Reconcile 只读对账底层容器或沙箱进程状态，不推进任务状态。
func (e *Executor) Reconcile(ctx context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	obs := runmodel.Observation{Identity: id, At: time.Now()}
	if e == nil || e.transport == nil {
		obs.State, obs.Detail = runmodel.ObservedUnknown, "executor is not initialized"
		return obs, errors.New("execution: executor is not initialized")
	}
	if err := validateIdentity(id); err != nil {
		return obs, err
	}
	if c := e.cfg.BoxLite; c != nil && c.owns(id) {
		return c.observe(id)
	}
	obs, err := e.transport.reconcile(ctx, id)
	if !errors.Is(err, ErrNotOwned) {
		if tracked := e.subagentsForIdentity(id); len(tracked) > 0 {
			switch obs.State {
			case runmodel.ObservedMissing, runmodel.ObservedTerminated:
				reconciled := reconcileSubagentSnapshot(tracked, true, obs.State, obs.Detail, time.Now())
				obs.Subagents = reconciled
				e.rememberSubagents(id, reconciled)
			case runmodel.ObservedRunning:
				obs.Subagents = reconcileSubagentSnapshot(tracked, false, runmodel.ObservedRunning, obs.Detail, time.Now())
			default:
				obs.Subagents = reconcileSubagentSnapshot(tracked, false, runmodel.ObservedUnknown, obs.Detail, time.Now())
			}
		}
	}
	return obs, err
}
