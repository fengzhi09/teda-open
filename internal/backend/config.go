// Package backend 是独立 JSON 后台的唯一状态所有者：来源登记、快照、游标与授权都在这里。
package backend

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/knowledge"
	"teda/internal/suitebilling"
	"teda/internal/voice"

	"teda/internal/budget"
	"teda/internal/conversation"
	"teda/internal/decision"
	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/l3model"
	"teda/internal/presales"
	"teda/internal/session"
	"teda/internal/sessioncatalog"
)

// 预算与上限。
const (
	// MaxSnapshots 是同一主体同时保留的快照数上限。
	MaxSnapshots = 2
	// MaxSnapshotBytes 是保留快照冻结字节的合计上限。
	MaxSnapshotBytes int64 = 512 << 20
	// MaxSources 是登记来源的总数上限。
	MaxSources = 4000
	// DefaultPageLimit 与 MaxPageLimit 是分页条数的默认值与上限。
	DefaultPageLimit = 50
	MaxPageLimit     = 200
	// MaxPageBytes 是单页 JSON 的字节上限。
	MaxPageBytes = 512 << 10
	// MaxCursors 是同时保留的游标上限；CursorTTL 是游标有效期。
	MaxCursors = 256
	CursorTTL  = 10 * time.Minute
)

// McodeOpener 是 mcode 只读打开通道；默认实现是 sessioncatalog.McodeApp。
type McodeOpener interface {
	Open(ctx context.Context, cwd, id string) (*session.Snapshot, error)
}

// Config 是受信启动配置。HTTP 请求不能改变其中任何一项。
type Config struct {
	Workspace string
	// WorkspaceID 可选：显式固定的工作空间身份（与已登记编码工程解耦）；为空时沿用按 Workspace 真实路径哈希。
	WorkspaceID string
	// WorkspaceLabel 可选：脱敏显示名；为空时沿用 Workspace 目录名。
	WorkspaceLabel string
	// WorkspaceMode 可选：受信配置解析的工作空间模式。
	WorkspaceMode string
	// LegacyWorkspaceProbes 旧多工程配置未显式指定工作空间时，各已登记工程对应的旧看板只读核对项。
	LegacyWorkspaceProbes []LegacyWorkspaceProbe
	ReadRoots             []string
	AllowFiles            []string
	SkillRoots            []string
	Token                 string
	// Providers 可注入合成来源；为空时使用本机默认来源。
	Providers []sessioncatalog.Provider
	// Mcode 可注入合成只读通道；为空时使用本机默认通道。
	Mcode McodeOpener
	// CatalogTimeout 是列举来源的截止时间。
	CatalogTimeout int
	Logger         *slog.Logger
	// Tasks 是可选的 L2 任务运行时与受信登记表；为 nil 时本后台只提供读取与诊断。
	Tasks *TasksConfig
	// StateDir 是可选的本地状态根目录；为空时回退到 TEDA_STATE_DIR 或用户本地数据目录。
	StateDir string
	// BudgetSettingsPath 是可选的预算设置文件；为空时使用用户配置目录下的 teda/budget.json。
	BudgetSettingsPath string
	// TaskBudgetPrefsPath 是可选的受管后台任务全局预算偏好文件；为空时与 BudgetSettingsPath 或 StateDir 隔离存放。
	TaskBudgetPrefsPath string
	// TaskBudgetCheckInterval 是后台主动预算检查的轮询间隔；<=0 使用默认值，仅在有活跃带策略任务时生效。
	TaskBudgetCheckInterval time.Duration
	// BoardOptions 可注入 goalbook 选项（如测试时钟）。
	BoardOptions []goalbook.Option
	// BoardWorkStarter 是目标内启动业务动作的窄衔接点；为 nil 时不做假启动。
	BoardWorkStarter BoardWorkStarter
	// ChatGoalAdviser 启用默认对话的正式顾问提议模式；开启后私有与共享后台都只做只读咨询与
	// 正式目标提议投影（ChatOut.GoalOffer），不接受聊天入口开工确认。
	ChatGoalAdviser bool
	// ChatTurnTimeout 是可选的聊天单轮显式时限，统一作用于独立推理模型与 ACP 基础 Agent；
	// 0 表示不设默认硬截断，仅由上下文与主动取消控制；负数无效。
	ChatTurnTimeout time.Duration
	// DeliveryRetestTimeout 是独立副本交付复测的专用等待上限；<=0 使用内置默认值（15 分钟）。
	// 复测实际执行与请求生命周期解耦，超过等待上限只返回可重试的“仍在执行”，不会取消检查或固化失败。
	DeliveryRetestTimeout time.Duration
	// AdviserSandbox 可选：宿主装配的顾问/基础 Agent 可信操作系统沙箱与边界策略；
	// 非 nil 时在后台启动阶段立即经 ConfigureChatSandbox 接入对话宿主，HTTP 请求不能修改。
	AdviserSandbox *conversation.AdviserSandboxConfig
	// L3 可选：宿主显式注入的 L3 独立模型或固定顾问配置；为空时按 XDG 与受信 TEDA_L3_* 环境变量解析。
	L3 *l3model.Config
	// L3ConfigPath 可选：显式指定 L3 配置文件路径，供测试与受信启动入口隔离配置。
	L3ConfigPath string
	// InteractionDrivers 为受信宿主注入的初始受控动作驱动列表；为空时仍可查询能力与历史记录。
	InteractionDrivers []interaction.Driver
	// Interaction 是受控动作引擎的可选高级启动配置（驱动、有效期、超时与时钟）。
	Interaction *InteractionConfig
	// MCPSessionServers 是受信宿主为本工作区预登记的本机受控 MCP 端点候选；HTTP 请求不能修改。
	// 仅当会话创建时存在有效且未撤权的授权记录才注入，默认无授权时保持空列表。
	MCPSessionServers []MCPSessionServerSpec
	// Presales 是单店客服资料服务的可选受信启动配置（受控资料根目录、解析上限与时钟）；HTTP 请求不能修改。
	Presales *PresalesConfig
	// PresalesSuiteRegistration 兼容原有的单条受信宿主登记。
	PresalesSuiteRegistration *PresalesSuiteRegistration
	// PresalesSuiteRegistrations 由受信宿主按发行和业务范围登记固定售前委托。
	PresalesSuiteRegistrations []PresalesSuiteRegistration
	// SuiteBilling 是由受信宿主持有的本机账本。留空时旧版路径继续显示本机估算。
	SuiteBilling *suitebilling.Store
	// TrustedSecret 是可选的本机受信凭据接收管道启动配置；默认关闭，仅由部署者在本地显式启用，
	// HTTP、MCP、模型与网页会话均无权开启、修改或指定接收方。
	TrustedSecret *TrustedSecretHostConfig
	// CollabConfigPath 可选：受信宿主注入的协作配置文件，固定为受信私有目录下的 collab.json。
	// 为空表示未启用协作岗位视图，后台拒绝 ui.collab.get；HTTP、MCP、模型与网页会话均不能指定或修改。
	CollabConfigPath string
}

// PresalesStoreRoot 是宿主在启动配置中显式登记的一个受控本地单店资料根目录；HTTP 请求不能修改。
type PresalesStoreRoot struct {
	Ref   string
	Label string
	Path  string
}

// PresalesConfig 是单店客服资料服务的受信启动配置。
type PresalesConfig struct {
	// StoreRoots 为宿主显式授权的本地单店资料根目录列表（可选；留空时仍默认支持当前受管工程与受信工作空间）。
	StoreRoots []PresalesStoreRoot
	// Limits 控制单店资料读取与解析上限；零值使用 presales 默认上限。
	Limits presales.StoreLimits
	// Now 为可选时钟注入，供确定性测试验证资料时效与实时重检。
	Now func() time.Time
}

// Service 是后台实例。
type Service struct {
	professionJobs   professionJobs
	voice            *voice.Recognizer
	cfg              Config
	instanceID       string
	goalReviewKey    [32]byte
	boardActivityKey [32]byte
	codingPRKey      [32]byte
	codingPRCommands map[string]codingPRCommand // guarded by mu
	label            string
	logger           *slog.Logger

	mu                    sync.Mutex
	sources               map[string]*source
	sourceIndex           map[string]string
	scopes                map[string]*os.Root
	resourceSnapshotMu    sync.Mutex
	resourceSnapshots     []resourceSnapshot
	resourceSnapshotBytes int64
	snapshots             map[string]*snapshotEntry
	cursors               map[string]*cursorState
	held                  int64
	opening               int
	closed                bool

	observationSnapshots map[string]observationSnapshot

	semantic        *SemanticRuntime
	knowledge       *KnowledgeRuntime
	retryExperience *knowledge.CodingRetryCatalog
	tasks           *taskService
	// chat 拥有全部基础 Agent 子进程；chatCancel 结束其根上下文。
	chat       *conversation.Owner
	chatCancel context.CancelFunc
	// mcpSessionWire 持有本工作区受控 MCP 会话端点候选、会话级授权与脱敏审计摘要。
	mcpSessionInitOnce sync.Once
	mcpSessionWire     *mcpSessionWireStore
	history            *chatHistoryStore
	historyMu          sync.Mutex
	historyLast        map[string]chatHistoryRecord

	goalRoutes         goalRouteRuntime
	decision           *decision.Engine
	decisionTestCaller decisionCaller
	board              *goalbook.Store
	presalesOpenings   map[*presalesOpeningWatch]struct{} // guarded by presalesWriteLocks
	removalMu          sync.RWMutex
	trustedSecret      *trustedSecretHost
	budget             *budgetRuntime
	taskBudgetPrefs    *taskBudgetPrefsStore
	taskBudgetMonitor  *taskBudgetMonitor

	codingSyncMu     sync.Mutex
	codingSyncClosed bool
	codingSyncWg     sync.WaitGroup

	// 独立构建收据只读状态缓存；仅用于状态查询避免反复读取整包，下载仍全量复算。
	candidateReceiptMu sync.Mutex
	candidateReceipts  map[string]candidateReceiptCacheEntry

	// 独立副本复测后台任务的生命周期：与请求 ctx 解耦，服务关闭时统一取消并等待。
	deliveryJobMu     sync.Mutex
	deliveryJobClosed bool
	deliveryJobCtx    context.Context
	deliveryJobCancel context.CancelFunc
	deliveryJobWg     sync.WaitGroup

	interactionMu     sync.Mutex
	interactionEng    *interaction.Engine
	interactionCtx    context.Context
	interactionCancel context.CancelFunc
	interactionWg     sync.WaitGroup
	interactionClosed bool
	interactionCmds   *interactionCommandCache

	allowHandles []*os.File
	roots        []string
	skillRoots   []string
}

// New 校验启动配置并登记受信单文件授权。allow-file 在启动时打开并核验普通文件，句柄由后台持有。
func New(cfg Config) (*Service, error) {
	if strings.TrimSpace(cfg.Workspace) == "" {
		return nil, errors.New("必须指定 workspace")
	}
	ws, err := resolveReadableDir(cfg.Workspace, "workspace")
	if err != nil {
		return nil, err
	}
	cfg.Workspace = ws
	if strings.TrimSpace(cfg.WorkspaceID) != "" {
		if !validWorkspaceID(cfg.WorkspaceID) {
			return nil, errors.New("workspace_id 不合法")
		}
		cfg.WorkspaceID = strings.TrimSpace(cfg.WorkspaceID)
	}
	workspaceID := cfg.WorkspaceID
	if workspaceID == "" {
		workspaceID = workspaceIDForPath(ws)
	}
	if err := cfg.validatePresalesRegistrations(workspaceID); err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(cfg.Token)) < 12 || len(cfg.Token) > 24 {
		return nil, errors.New("TEDA_BACKEND_TOKEN 必须是 12 到 24 个字符")
	}
	if cfg.ChatTurnTimeout < 0 {
		return nil, errors.New("ChatTurnTimeout 不能为负")
	}
	if cfg.DeliveryRetestTimeout < 0 {
		return nil, errors.New("DeliveryRetestTimeout 不能为负")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	budgetStore, err := budget.Open(cfg.BudgetSettingsPath)
	if err != nil {
		return nil, err
	}
	taskBudgetPrefs, err := openTaskBudgetPrefsStore(cfg)
	if err != nil {
		return nil, err
	}
	svc := &Service{
		voice:           voice.NewRecognizer(),
		cfg:             cfg,
		instanceID:      "b-" + randomHex(8),
		label:           sanitizeDisplayLabel(cfg.WorkspaceLabel, filepath.Base(ws)),
		logger:          logger,
		sources:         map[string]*source{},
		sourceIndex:     map[string]string{},
		scopes:          map[string]*os.Root{},
		snapshots:       map[string]*snapshotEntry{},
		cursors:         map[string]*cursorState{},
		budget:          newBudgetRuntime(budgetStore),
		taskBudgetPrefs: taskBudgetPrefs,
	}
	_, _ = rand.Read(svc.goalReviewKey[:])
	_, _ = rand.Read(svc.boardActivityKey[:])
	_, _ = rand.Read(svc.codingPRKey[:])
	svc.deliveryJobCtx, svc.deliveryJobCancel = context.WithCancel(context.Background())
	svc.historyLast = map[string]chatHistoryRecord{}
	var historyErr error
	svc.history, historyErr = newChatHistoryStore(ws)
	if historyErr != nil {
		logger.Warn("TEDA 对话历史不可用", "reason", "workspace_or_data_directory_invalid")
	}
	svc.roots = append(svc.roots, ws)
	if svc.roots, err = appendReadableDirs(svc.roots, cfg.ReadRoots, "read-root"); err != nil {
		return nil, err
	}
	if svc.skillRoots, err = appendReadableDirs(svc.skillRoots, cfg.SkillRoots, "skill-root"); err != nil {
		return nil, err
	}
	if err := validatePresalesConfig(cfg.Presales); err != nil {
		return nil, err
	}
	for _, path := range cfg.AllowFiles {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, errors.New("allow-file 无法解析")
		}
		handle, err := os.Open(abs)
		if err != nil {
			return nil, errors.New("allow-file 无法打开")
		}
		st, err := handle.Stat()
		if err != nil || !st.Mode().IsRegular() {
			handle.Close()
			return nil, errors.New("allow-file 必须是普通文件")
		}
		svc.allowHandles = append(svc.allowHandles, handle)
		svc.registerAllowFile(handle, abs, st.Size())
	}
	for _, path := range append(append([]string{}, svc.roots...), svc.skillRoots...) {
		scope, err := os.OpenRoot(path)
		if err != nil {
			svc.Close()
			return nil, errors.New("授权根无法打开")
		}
		if old := svc.scopes[path]; old != nil {
			scope.Close()
		} else {
			svc.scopes[path] = scope
		}
	}
	svc.tasks = newTaskService(cfg.Tasks)
	svc.tasks.instanceID = svc.instanceID
	svc.initCodingBoardSync()
	svc.initTaskBudgetMonitor()
	svc.initTaskSteerHook()
	if err := svc.initInteractionRuntime(); err != nil {
		svc.Close()
		return nil, err
	}
	svc.semantic = NewSemanticRuntime(svc)
	svc.knowledge = NewKnowledgeRuntime()
	if svc.tasks.cfg.Runtime != nil {
		retryCatalog, err := loadRetryExperienceCatalog()
		if err != nil {
			svc.Close()
			return nil, err
		}
		svc.retryExperience = retryCatalog
	}
	if svc.tasks.cfg.Runtime != nil {
		svc.tasks.cfg.Runtime.SetRecoveryResolver(svc.resolveTaskRecovery)
		svc.tasks.cfg.Runtime.SetPlanningAnswerResolver(svc.resolveTaskPlanningAnswer)
		svc.tasks.cfg.Runtime.SetReviewedPlanGuard(svc.guardReviewedCodingRun)
	}
	svc.decision = &decision.Engine{}
	chatRoot, chatCancel := context.WithCancel(context.Background())
	svc.chatCancel = chatCancel
	svc.chat = conversation.NewOwner(chatRoot)
	if cfg.ChatGoalAdviser {
		svc.chat.EnableGoalAdviser(svc.label)
	}
	svc.chat.SetTurnTimeout(cfg.ChatTurnTimeout)
	svc.initMCPSessionWire(cfg.MCPSessionServers)
	if cfg.AdviserSandbox != nil || cfg.SuiteBilling != nil {
		var sandbox conversation.AdviserSandboxConfig
		if cfg.AdviserSandbox != nil {
			sandbox = *cfg.AdviserSandbox
		}
		svc.ConfigureChatSandbox(mergeTrustedBackendAdviserSandbox(sandbox, svc.cfg))
	}
	l3Cfg, err := l3model.Load(l3model.LoadOptions{
		Explicit:   cfg.L3,
		ConfigPath: cfg.L3ConfigPath,
	})
	if err != nil {
		svc.Close()
		return nil, err
	}
	if err := svc.chat.ConfigureL3(l3Cfg); err != nil {
		svc.Close()
		return nil, err
	}
	if cfg.TrustedSecret != nil {
		if len(cfg.AllowFiles) > 0 {
			svc.Close()
			return nil, errors.New("单文件只读检查模式（allow-file）禁止启用受信凭据宿主管道")
		}
		tsHost, err := startTrustedSecretHost(svc, *cfg.TrustedSecret)
		if err != nil {
			svc.Close()
			return nil, err
		}
		svc.trustedSecret = tsHost
	}
	return svc, nil
}

// InstanceID 返回本实例标识；重启后改变，旧引用随之失效。
func (s *Service) InstanceID() string { return s.instanceID }

// Authenticate 校验本机凭据。所有凭据映射到同一固定主体：本机用户与启动 workspace 根。
func (s *Service) Authenticate(presented string) bool {
	if presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(s.cfg.Token)) == 1
}

// Close 释放全部受信句柄与快照状态。
func (s *Service) Close() {
	s.closeMCPSessionWire()
	if s.voice != nil {
		s.voice.Close()
	}
	if s.semantic != nil {
		s.semantic.Close()
	}
	if s.chat != nil {
		s.flushChatHistory()
		// 等待子进程退出可能较慢，期间不能持有 s.mu。
		report := s.chat.CloseWithReport()
		if !report.Confirmed && s.logger != nil {
			s.logger.Warn("TEDA 顾问/基础 Agent 进程组停止未确认", "unconfirmed", len(report.Unconfirmed), "summary", report.Summary)
		}
		s.chatCancel()
	}
	if s.decisionTestCaller != nil {
		s.decisionTestCaller.Close()
	}
	if s.decision != nil {
		s.decision.Close()
	}
	if s.trustedSecret != nil {
		s.trustedSecret.Close()
	}
	s.stopInteraction()
	s.stopTaskSteerHook()
	if s.tasks != nil && s.tasks.cfg.Runtime != nil {
		s.tasks.cfg.Runtime.SetRecoveryResolver(nil)
		s.tasks.cfg.Runtime.SetPlanningAnswerResolver(nil)
		s.tasks.cfg.Runtime.SetReviewedPlanGuard(nil)
	}
	s.stopTaskBudgetMonitor()
	s.stopCodingBoardSync()
	s.stopDeliveryJobs()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.observationSnapshots = nil
	if s.board != nil {
		_ = s.board.Close()
		s.board = nil
	}
	for _, scope := range s.scopes {
		scope.Close()
	}
	s.scopes = map[string]*os.Root{}
	s.closeWebResourceSnapshots()
	for _, handle := range s.allowHandles {
		handle.Close()
	}
	s.allowHandles = nil
	s.sources = map[string]*source{}
	s.sourceIndex = map[string]string{}
	s.snapshots = map[string]*snapshotEntry{}
	s.cursors = map[string]*cursorState{}
	s.held = 0
}

// stopDeliveryJobs 在关闭看板与运行时前取消并等待全部独立副本复测后台任务，
// 避免检查进程或回执导出的写入越过服务关闭边界。
func (s *Service) stopDeliveryJobs() {
	s.deliveryJobMu.Lock()
	s.deliveryJobClosed = true
	s.deliveryJobMu.Unlock()
	if s.deliveryJobCancel != nil {
		s.deliveryJobCancel()
	}
	s.professionJobs.close()
	s.deliveryJobWg.Wait()
}

// OpenHandles 返回当前仍持有的受信文件句柄数，供关闭与测试核验。
func (s *Service) OpenHandles() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.allowHandles)
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("随机数不可用：%v", err))
	}
	return hex.EncodeToString(buf)
}

func resolveReadableDir(path, label string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", errors.New(label + " 无法解析")
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return "", errors.New(label + " 必须是可读目录")
	}
	return abs, nil
}

func appendReadableDirs(dst, paths []string, label string) ([]string, error) {
	for _, root := range paths {
		abs, err := resolveReadableDir(root, label)
		if err != nil {
			return nil, err
		}
		dst = appendUnique(dst, abs)
	}
	return dst, nil
}

func appendUnique(list []string, value string) []string {
	if slices.Contains(list, value) {
		return list
	}
	return append(list, value)
}

func lockedLookup[K comparable, V any](mu *sync.Mutex, m map[K]V, key K) (V, bool) {
	mu.Lock()
	defer mu.Unlock()
	v, ok := m[key]
	return v, ok
}

// evictBoundedMap 回收过期项；若仍达上限，按创建时间淘汰最旧项以腾出新条目位。
func evictBoundedMap[V any](m map[string]V, max int, ttl time.Duration, now time.Time, createdAt func(V) time.Time) {
	for k, v := range m {
		if now.Sub(createdAt(v)) > ttl {
			delete(m, k)
		}
	}
	for len(m) >= max {
		oldestKey := ""
		var oldest time.Time
		for k, v := range m {
			if t := createdAt(v); oldestKey == "" || t.Before(oldest) {
				oldestKey, oldest = k, t
			}
		}
		if oldestKey == "" {
			break
		}
		delete(m, oldestKey)
	}
}

// sessionResource 判定一个文件是否按会话轨迹处理。
func sessionResource(name string) bool {
	return strings.EqualFold(filepath.Ext(name), ".jsonl")
}

// isOverbroadLocalWorkRoot 拦截文件系统根目录、用户主目录本身（及其祖先目录）与系统级目录等过宽范围。
func isOverbroadLocalWorkRoot(ws string) bool {
	if strings.TrimSpace(ws) == "" {
		return true
	}
	cleaned := filepath.Clean(ws)
	canon := canonicalDir(cleaned)
	if isFilesystemRoot(cleaned) || isFilesystemRoot(canon) {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		homeClean := filepath.Clean(home)
		homeCanon := canonicalDir(homeClean)
		if isSameOrAncestorDir(cleaned, homeClean) || isSameOrAncestorDir(canon, homeCanon) {
			return true
		}
	}
	if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
		tmpClean := filepath.Clean(tmp)
		tmpCanon := canonicalDir(tmpClean)
		if cleaned == tmpClean || canon == tmpCanon {
			return true
		}
	}
	return isSystemTopDir(cleaned) || isSystemTopDir(canon)
}

func canonicalDir(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func isFilesystemRoot(path string) bool {
	return path == "" || filepath.Dir(path) == path
}

func isSameOrAncestorDir(dir, target string) bool {
	if dir == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(dir, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func isSystemTopDir(path string) bool {
	switch filepath.Clean(path) {
	case "/etc", "/usr", "/var", "/var/tmp", "/proc", "/sys", "/dev", "/bin", "/sbin", "/lib", "/lib64", "/boot", "/run", "/home", "/Users", "/root", "/private/tmp", "/private/var", "/private/etc":
		return true
	default:
		return false
	}
}

// mergeTrustedBackendAdviserSandbox 把后台已校验的受信项目根、只读根与私有状态目录并入顾问沙箱禁止路径，
// 防止任何启动入口遗漏项目根保护；不改变调用方显式配置的 Mode、Driver、Required 或工具边界策略。
func mergeTrustedBackendAdviserSandbox(sb conversation.AdviserSandboxConfig, cfg Config) conversation.AdviserSandboxConfig {
	ws := strings.TrimSpace(sb.WorkspaceRoot)
	if ws == "" && strings.TrimSpace(cfg.Workspace) != "" {
		ws = filepath.Clean(cfg.Workspace)
	}
	sb.WorkspaceRoot = ws

	seen := map[string]bool{}
	if ws != "" {
		seen[canonicalDir(ws)] = true
	}
	var denied []string
	addDeny := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		clean := filepath.Clean(abs)
		if isFilesystemRoot(clean) {
			return
		}
		canon := canonicalDir(clean)
		if seen[canon] {
			return
		}
		seen[canon] = true
		denied = append(denied, clean)
	}
	for _, p := range sb.ExtraDeniedPaths {
		addDeny(p)
	}
	if strings.TrimSpace(cfg.Workspace) != "" {
		addDeny(cfg.Workspace)
	}
	for _, p := range cfg.ReadRoots {
		addDeny(p)
	}
	for _, p := range cfg.SkillRoots {
		addDeny(p)
	}
	for _, p := range cfg.AllowFiles {
		addDeny(p)
	}
	if strings.TrimSpace(cfg.StateDir) != "" {
		addDeny(cfg.StateDir)
	}
	if cfg.Tasks != nil {
		for _, w := range cfg.Tasks.Workspaces {
			addDeny(w.Root)
			for _, r := range w.ReadOnly {
				addDeny(r.Path)
			}
		}
		for _, v := range cfg.Tasks.Verifiers {
			addDeny(v.Profile.ReadRoot)
		}
	}
	sb.ExtraDeniedPaths = denied
	return sb
}
