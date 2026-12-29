// Package taskruntime 是 TEDA 的持久任务内核：唯一推进任务阶段，持久化 task、run、command 去重、
// 授权代次、权限请求与事件序号。它只接收后台已解析 profile 与目录授权的受信 TaskSpec，
// 通过 runmodel.Executor / Preparer / Verifier 端口驱动执行与验收，不含 ACP、HTTP 或 TUI 逻辑。
//
// 并发模型：单进程单 writer，状态目录由 OS 文件锁独占；一次只允许一个活跃 run（含验收与对账），
// 其余提交返回 ErrBusy。执行在后台 run 寿命 context 中进行，Submit 返回后继续。
package taskruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"teda/internal/resource"
	"teda/internal/roleprompt"
	"teda/internal/runmodel"
	"teda/internal/verification"
)

var (
	ErrInvalid         = errors.New("taskruntime: invalid argument")
	ErrConflict        = errors.New("taskruntime: command id reused with different arguments")
	ErrNotFound        = errors.New("taskruntime: task not found")
	ErrRevision        = errors.New("taskruntime: revision mismatch")
	ErrBusy            = errors.New("taskruntime: another run is active")
	ErrStage           = errors.New("taskruntime: stage does not allow this operation")
	ErrLocked          = errors.New("taskruntime: state dir is locked by another writer")
	ErrCorrupt         = errors.New("taskruntime: state file corrupt or incompatible")
	ErrClosed          = errors.New("taskruntime: runtime is closed")
	ErrUnavailable     = errors.New("taskruntime: capability unavailable")
	ErrLimit           = errors.New("taskruntime: budget exceeded")
	ErrStopUnconfirmed = errors.New("taskruntime: stop not confirmed")
	ErrPermission      = errors.New("taskruntime: permission request resolved without allow")
	ErrStorage         = errors.New("taskruntime: state or event storage unavailable")
)

// Config 构造内核。Dir 是状态目录：必须位于所有授权 source/read/test roots 之外，
// 权限 0700，不能是符号链接；不满足即拒绝启动。
type Config struct {
	Dir               string
	Executor          runmodel.Executor
	Preparer          runmodel.Preparer
	Verifier          runmodel.Verifier
	PermissionTimeout time.Duration // 默认 5m
	ReviewTTL         time.Duration // 待人工复核审批有效期，默认 24h
	StopGrace         time.Duration // 停止确认与对账的单次上限，默认 30s
	VerifyTimeout     time.Duration // Freeze/Check 单次上限，默认 10m
	EventBudget       int           // 每 task 显式事件次数上限；0 表示不设默认次数上限
	MaxEventText      int           // 单条事件文本上限，默认 2048
	MaxTasks          int           // 默认 1000
	// TreeBudget 是扫描、冻结与候选核验共用的单棵树预算；零值字段取既有默认值。
	TreeBudget    runmodel.TreeBudget
	MaxStateBytes int              // 状态文件上限，默认 16MiB
	MaxGoalBytes  int              // 目标文本上限，默认 8192
	MaxPending    int              // 每 run 并发权限请求上限，默认 16
	CodingSOP     *CodingSOPConfig // 可选：编码套件 DAG 路径的宿主适配器
	// ProtectedProjectRoots 是受信配置登记的受保护原工程根；尚无已验证隔离投影时，
	// 涉及这些根的新派工在提交入口拒绝，不制作副本也不启动执行。
	ProtectedProjectRoots []string
	// ProtectedProjects 是每个受保护原工程的只读源清单规则；缺失规则或配置不可靠时拒绝投影与基线读取。
	ProtectedProjects []ProtectedProjectRule
	// ResolvePricing 可选：为一次运行提供用户选定的参考计价模型与单价修订。
	// 只用于核算参考金额，不切换实际模型，不产生扣款，也不限制执行。
	ResolvePricing func(runmodel.RunSpec) (UsagePricing, error)
	Now            func() time.Time
}

// ContainerPrefix 是执行容器名的固定前缀，由 execution 包按同一约定命名。
const ContainerPrefix = "teda-l2-"

// Runtime 是持久任务内核。所有方法可并发调用。
type Runtime struct {
	cfg              Config
	exec             runmodel.Executor
	prep             runmodel.Preparer
	ver              runmodel.Verifier
	dir              string
	lock             *os.File
	mu               sync.Mutex
	st               *persisted
	eventLog         *eventLog
	pendingPrune     []eventPruneVictim
	storageFault     error
	storageFaultTask string
	storageFaultRun  runmodel.RunID
	workers          map[string]*runWorker
	waiters          map[string]chan struct{}
	closing          bool
	closeCh          chan struct{}
	// wakeQueue 是 mutate 回调登记、待状态提交后发出的唤醒键。只在 rt.mu 内访问。
	wakeQueue []string
	wg        sync.WaitGroup
	lastError error
	// beforeDecide 仅测试使用：在等待者被唤醒后、读取决定前调用；生产中恒为 nil。
	beforeDecide func()

	codingFeedbackMu    sync.RWMutex
	codingFeedback      CodingFeedbackHostResolver
	codingFeedbackCtx   context.Context
	stopCodingFeedback  context.CancelFunc
	codingFeedbackSlots chan struct{}

	terminalMu sync.RWMutex
	onTerminal func(TaskView)

	steerApplyMu          sync.Mutex
	steerHookMu           sync.RWMutex
	onSteerApply          SteerApplyHook
	resolveRecovery       RecoveryResolver
	resolvePlanningAnswer PlanningAnswerResolver
	reviewedPlanGuard     func(context.Context, runmodel.RunSpec) error
}

type runWorker struct {
	cancel                 context.CancelFunc
	stopCh                 chan struct{}
	budgetCh               chan struct{}
	budgetStopCh           chan struct{}
	budgetStopOnce         sync.Once
	budgetStopMu           sync.Mutex
	budgetStopReason       string
	budgetPhaseMu          sync.Mutex
	budgetPhase            string
	lastStreamProgress     atomic.Int64
	lastStreamActivity     atomic.Pointer[ActivityView]
	launched               bool
	deadlineHit            atomic.Bool
	stopOnce               sync.Once
	resolveRetryExperience RetryExperienceResolver
}

func (w *runWorker) recordStreamActivity(kind string, run runmodel.RunID, epoch uint64, phase string, at time.Time) {
	if w == nil || at.IsZero() {
		return
	}
	w.lastStreamProgress.Store(at.UnixNano())
	if kind == "" || run == "" {
		return
	}
	w.lastStreamActivity.Store(&ActivityView{
		Kind:       kind,
		Run:        string(run),
		GrantEpoch: epoch,
		Phase:      phase,
		At:         at,
	})
}

// ActivityView 是绑定当前运行与授权代次的最近一次可信可见活动摘要（不含命令/参数/原文）。
type ActivityView struct {
	Kind       string    `json:"kind"`
	Run        string    `json:"run"`
	GrantEpoch uint64    `json:"grant_epoch"`
	Phase      string    `json:"phase,omitempty"`
	At         time.Time `json:"at"`
}

// TaskView 是给 backend 映射的内部视图，不是网络 DTO。
type TaskView struct {
	ID                 string                          `json:"id"`
	Revision           uint64                          `json:"revision"`
	Stage              Stage                           `json:"stage"`
	Goal               string                          `json:"goal"`
	GoalID             string                          `json:"goal_id"`
	GoalMode           runmodel.GoalMode               `json:"goal_mode"`
	GrantEpoch         uint64                          `json:"grant_epoch"`
	Attempts           int                             `json:"attempts"`
	ExecutionDeadline  time.Duration                   `json:"-"`
	SourceReadOnly     []string                        `json:"-"`
	SourceRoot         string                          `json:"source_root"`
	ProfileRef         string                          `json:"profile_ref,omitempty"`
	ProfileDigest      string                          `json:"profile_digest,omitempty"`
	RuntimeModel       string                          `json:"runtime_model,omitempty"`
	RuntimeNetwork     bool                            `json:"runtime_network,omitempty"`
	RuntimeImage       string                          `json:"runtime_image,omitempty"`
	VerifierRef        string                          `json:"verifier_ref,omitempty"`
	VerifierDigest     string                          `json:"verifier_digest,omitempty"`
	VerifierImage      string                          `json:"verifier_image,omitempty"`
	AllowedPaths       []string                        `json:"allowed_paths,omitempty"`
	IsCodingSOP        bool                            `json:"is_coding_sop,omitempty"`
	CodingGoalID       string                          `json:"coding_goal_id,omitempty"`
	CodingSuiteTarget  resource.SuiteTarget            `json:"coding_suite_target,omitzero"`
	CodingInvocationID string                          `json:"coding_invocation_id,omitempty"`
	CodingGoalRevision string                          `json:"coding_goal_revision,omitempty"`
	ActiveRun          *RunView                        `json:"active_run,omitempty"`
	LastRun            *RunView                        `json:"last_run,omitempty"`
	Pending            []PermissionView                `json:"pending"`
	Candidate          *runmodel.Candidate             `json:"candidate,omitempty"`
	Checkpoint         *runmodel.Checkpoint            `json:"checkpoint,omitempty"`
	Verification       *runmodel.VerificationResult    `json:"verification,omitempty"`
	CodingSOP          *CodingSOPSummary               `json:"coding_sop,omitempty"`
	Failure            *Failure                        `json:"failure,omitempty"`
	Usage              *UsageView                      `json:"usage,omitempty"`
	Budget             *BudgetView                     `json:"budget,omitempty"`
	Steer              *SteerView                      `json:"steer,omitempty"`
	AcceptanceReview   *runmodel.SteerAcceptanceReview `json:"acceptance_review,omitempty"`
	ReviewExpired      bool                            `json:"review_expired,omitempty"`
	RecoveryContext    *RecoveryContext                `json:"recovery_context,omitempty"`
	LatestActivity     *ActivityView                   `json:"latest_activity,omitempty"`
	CreatedAt          time.Time                       `json:"created_at"`
	UpdatedAt          time.Time                       `json:"updated_at"`

	CodingEvidencePolicyDigest string                     `json:"coding_evidence_policy_digest,omitempty"`
	PlanningAnswer             runmodel.PlanningAnswerRef `json:"-"`
}

// RunView 是一次 run 的身份与档位摘要。
type RunView struct {
	Run            runmodel.RunID          `json:"run"`
	Attempt        int                     `json:"attempt"`
	GrantEpoch     uint64                  `json:"grant_epoch"`
	Command        runmodel.CommandID      `json:"command"`
	Dispatch       runmodel.DispatchID     `json:"dispatch_id,omitempty"`
	DispatchStatus runmodel.DispatchStatus `json:"dispatch_status,omitempty"`
	Container      string                  `json:"container"`
	Session        string                  `json:"session,omitempty"`
	ProfileRef     string                  `json:"profile_ref"`
	ProfileDigest  string                  `json:"profile_digest"`
	VerifierDigest string                  `json:"verifier_digest"`

	// RegisteredVerifierDigest 是验收档位的原登记摘要；档位未单独登记时沿用 VerifierDigest。
	RegisteredVerifierDigest    string `json:"registered_verifier_digest,omitempty"`
	GoalAssertionCount          int    `json:"-"`
	InvalidGoalAssertionBinding bool   `json:"-"`
	SteerAssertionCount         int    `json:"-"`
	SteerAssertionDigest        string `json:"-"`

	Baseline       runmodel.ArtifactID      `json:"baseline,omitempty"`
	WorkspaceRoot  string                   `json:"workspace_root"`
	Prepared       bool                     `json:"prepared"`
	FromCheckpoint runmodel.ArtifactID      `json:"from_checkpoint,omitempty"` // 非空表示本次 run 由该检查点继续
	StartedAt      time.Time                `json:"started_at"`
	Subagents      []runmodel.SubagentState `json:"subagents,omitempty"`

	CodingPrompts   roleprompt.CodingBinding `json:"coding_prompts,omitzero"`
	RetryExperience *RetryExperienceReport   `json:"retry_experience,omitempty"`
}

// PermissionView 是一条权限请求及其结果。Ref 即请求的 CommandID，供 Respond 作为 permission_ref。
type PermissionView struct {
	Ref        string                       `json:"ref"`
	Run        runmodel.RunID               `json:"run"`
	GrantEpoch uint64                       `json:"grant_epoch"`
	Argv       []string                     `json:"argv"`
	Purpose    string                       `json:"purpose"`
	Tool       *runmodel.ToolReceipt        `json:"tool,omitempty"`
	Decision   *runmodel.PermissionDecision `json:"decision,omitempty"`
	Reason     string                       `json:"reason,omitempty"`
	At         time.Time                    `json:"at"`
}

// TaskSummary 是列表项。
type TaskSummary struct {
	ID        string    `json:"id"`
	Revision  uint64    `json:"revision"`
	Stage     Stage     `json:"stage"`
	Goal      string    `json:"goal"`
	GoalID    string    `json:"goal_id"`
	Attempts  int       `json:"attempts"`
	UpdatedAt time.Time `json:"updated_at"`
}

// EventView 是一条持久事件。
type EventView struct {
	Lifecycle           *lifecycleMetadata        `json:"lifecycle,omitempty"`
	Seq                 uint64                    `json:"seq"`
	Run                 runmodel.RunID            `json:"run"`
	Epoch               uint64                    `json:"epoch"`
	Kind                string                    `json:"kind"`
	Text                string                    `json:"text"`
	At                  time.Time                 `json:"at"`
	Command             runmodel.CommandID        `json:"command,omitempty"`
	Tool                *runmodel.ToolReceipt     `json:"tool,omitempty"`
	Dispatch            *runmodel.DispatchReceipt `json:"dispatch,omitempty"`
	SupersededCodingRun *CodingCompletion         `json:"superseded_coding_run,omitempty"`
}

// EventPage 是分页结果。
type EventPage struct {
	Events            []EventView `json:"events"`
	NextSeq           uint64      `json:"next_seq"`
	HasMore           bool        `json:"has_more"`
	ArchivedEvents    uint64      `json:"archived_events,omitempty"`
	ArchivedBeforeSeq uint64      `json:"archived_before_seq,omitempty"`
}

var goalID = regexp.MustCompile(`^t-[0-9a-f]{16}$`)

// New 打开状态目录、取 OS 文件锁、加载状态并先对账残留 run，再接受新提交。
func New(cfg Config) (*Runtime, error) {
	if cfg.Dir == "" || cfg.Executor == nil || cfg.Preparer == nil || cfg.Verifier == nil {
		return nil, fmt.Errorf("%w: Dir, Executor, Preparer and Verifier are required", ErrInvalid)
	}
	if cfg.EventBudget < 0 {
		return nil, fmt.Errorf("%w: event budget must not be negative", ErrInvalid)
	}
	if err := cfg.TreeBudget.Validate(); err != nil {
		return nil, err
	}
	protectedRules, err := normalizeProtectedProjectRules(cfg.ProtectedProjects)
	if err != nil {
		return nil, err
	}
	rootInputs := append([]string(nil), cfg.ProtectedProjectRoots...)
	for _, rule := range protectedRules {
		rootInputs = append(rootInputs, rule.Root)
	}
	protectedRoots, err := normalizeProtectedProjectRoots(rootInputs)
	if err != nil {
		return nil, err
	}
	rt := &Runtime{cfg: cfg, exec: cfg.Executor, prep: cfg.Preparer, ver: cfg.Verifier,
		workers: map[string]*runWorker{}, waiters: map[string]chan struct{}{}, closeCh: make(chan struct{})}
	rt.cfg.PermissionTimeout = defaultDuration(cfg.PermissionTimeout, 5*time.Minute)
	rt.cfg.StopGrace = defaultDuration(cfg.StopGrace, 30*time.Second)
	rt.cfg.VerifyTimeout = defaultDuration(cfg.VerifyTimeout, 10*time.Minute)
	rt.cfg.MaxEventText = defaultInt(cfg.MaxEventText, 2048)
	rt.cfg.MaxTasks = defaultInt(cfg.MaxTasks, 1000)
	rt.cfg.TreeBudget = cfg.TreeBudget.WithDefaults()
	rt.cfg.MaxStateBytes = defaultInt(cfg.MaxStateBytes, 16<<20)
	rt.cfg.MaxGoalBytes = defaultInt(cfg.MaxGoalBytes, 8192)
	rt.cfg.MaxPending = defaultInt(cfg.MaxPending, 16)
	rt.cfg.ProtectedProjectRoots = protectedRoots
	rt.cfg.ProtectedProjects = protectedRules
	rt.cfg.Now = cfg.Now
	if rt.cfg.Now == nil {
		rt.cfg.Now = time.Now
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("%w: state dir: %v", ErrInvalid, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("taskruntime: create state dir: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: state dir must be a real directory, not a symlink", ErrInvalid)
	}
	if !dirPermPrivate(fi) {
		return nil, fmt.Errorf("%w: state dir must be 0700", ErrInvalid)
	}
	rt.dir = dir
	lockPath := filepath.Join(dir, lockFile)
	if lfi, err := os.Lstat(lockPath); err == nil && lfi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: lock file is a symlink", ErrInvalid)
	}
	lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("taskruntime: open lock: %w", err)
	}
	if err := lockExclusive(lock); err != nil {
		lock.Close()
		return nil, fmt.Errorf("%w: %s: %v", ErrLocked, lockPath, err)
	}
	rt.lock = lock
	st, fresh, oversized, err := loadState(dir, int64(rt.cfg.MaxStateBytes))
	if err != nil {
		unlockExclusive(lock)
		lock.Close()
		return nil, err
	}
	el, err := loadEventLog(dir, st, int64(rt.cfg.MaxStateBytes), rt.cfg.MaxEventText)
	if err != nil {
		unlockExclusive(lock)
		lock.Close()
		return nil, err
	}
	rt.st = st
	rt.eventLog = el
	if fresh {
		rt.mu.Lock()
		err = rt.persist(rt.st)
		rt.mu.Unlock()
		if err != nil {
			unlockExclusive(lock)
			lock.Close()
			return nil, err
		}
	} else if err := rt.migrateLegacyOnStartup(oversized); err != nil {
		unlockExclusive(lock)
		lock.Close()
		return nil, err
	}
	// 启动时只查原运行，保留仍在运行或无法核实的委托。
	var recovered []string
	rt.mu.Lock()
	for id, t := range rt.st.Tasks {
		if t.Active != nil {
			recovered = append(recovered, id)
		}
	}
	rt.mu.Unlock()
	for _, id := range recovered {
		if err := rt.mutate(func(s *persisted) error {
			t := s.Tasks[id]
			now := rt.now()
			t.Stage = StageReconciling
			rt.resolvePending(t, t.Active.Spec.Run, t.Active.Spec.GrantEpoch, "runtime restarted")
			rt.closeBudgetAlert(t, BudgetAlertInterrupted, "", "runtime restarted", now)
			if t.Budget != nil {
				t.Budget.CallBaselineAt = time.Time{}
				t.Budget.ContinueGrant = nil
			}
			reconcileRunSubagentsLocked(t.Active, false, runmodel.ObservedUnknown, "宿主重启，待对账所属执行容器与子运行状态", now)
			t.UpdatedAt = now
			return rt.appendEvent(s, t, t.Active.Spec.Run, t.GrantEpoch, EventRecovered, "runtime restarted; reconciling residual run before any dispatch", LifecycleReconciling)
		}); err != nil {
			unlockExclusive(lock)
			lock.Close()
			return nil, err
		}
		rt.launchReconcile(id)
	}
	return rt, nil
}

func defaultDuration(v, d time.Duration) time.Duration {
	if v <= 0 {
		return d
	}
	return v
}

func defaultInt(v, d int) int {
	if v <= 0 {
		return d
	}
	return v
}

func (rt *Runtime) now() time.Time { return rt.cfg.Now() }

// SetTerminalObserver 注册或注销任务进入终态后的观察回调；回调在状态持久化并释放内部锁之后触发。
func (rt *Runtime) SetTerminalObserver(fn func(TaskView)) {
	rt.terminalMu.Lock()
	rt.onTerminal = fn
	rt.terminalMu.Unlock()
}

func (rt *Runtime) notifyTerminal(views []TaskView) {
	if len(views) == 0 {
		return
	}
	rt.terminalMu.RLock()
	fn := rt.onTerminal
	rt.terminalMu.RUnlock()
	if fn == nil {
		return
	}
	for _, v := range views {
		fn(v)
	}
}

// Submit 创建任务并立即派发第一个 run。commandID 回执在事务内校验：并发重放只建一个任务、只派发一次。
func (rt *Runtime) Submit(ctx context.Context, commandID string, spec runmodel.TaskSpec) (TaskView, error) {
	spec = normalizeSubmitSpec(spec)
	if sop := spec.CodingSOP; sop != nil && sop.ReviewedPlan != nil {
		review := sop.ReviewedPlan
		if review.CommandID != commandID || review.BoundSpecDigest != reviewedSpecDigest(spec) {
			return TaskView{}, fmt.Errorf("%w: reviewed plan does not bind the submitted command and spec", ErrConflict)
		}
		if err := validateReviewedPlan(spec, *review); err != nil {
			return TaskView{}, err
		}
		spec = cloneRunSpec(runmodel.RunSpec{Spec: spec}).Spec
	}
	if err := rt.validateSpec(spec); err != nil {
		return TaskView{}, err
	}
	if err := rt.checkRoots(spec); err != nil {
		return TaskView{}, err
	}
	view, fresh, err := rt.execute(ctx, commandID, "submit", []any{spec}, func(st *persisted) (string, error) {
		if err := rt.checkProtectedProjectDispatch(spec); err != nil {
			return "", err
		}
		if err := rt.checkDispatchLocked(""); err != nil {
			return "", err
		}
		if st.ActiveTask != "" {
			return "", ErrBusy
		}
		if len(st.Tasks) >= rt.cfg.MaxTasks {
			return "", fmt.Errorf("%w: task limit %d", ErrLimit, rt.cfg.MaxTasks)
		}
		id, err := newID("t")
		if err != nil {
			return "", err
		}
		runID, err := newID("r")
		if err != nil {
			return "", err
		}
		now := rt.now()
		t := &taskRecord{ID: id, Revision: 1, Stage: StageStarting, Spec: spec, GoalID: goalIDForSpec(spec, id), GrantEpoch: 1, Attempts: 1,
			CreatedAt: now, UpdatedAt: now, Pending: []pendingRecord{}}
		t.Active = rt.newRun(t, runID, commandID)
		if err := claimReviewedPlan(st, t.Active.Spec, now); err != nil {
			return "", err
		}
		if spec.Budget != nil {
			initTaskBudget(t, spec.Budget, t.Active.Spec.Run, now)
		}
		st.Tasks[id] = t
		st.ActiveTask = id
		return id, rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventStageChanged, "starting", LifecycleCreated)
	})
	if err != nil {
		return TaskView{}, err
	}
	if fresh {
		rt.launch(view.ID)
	}
	return view, nil
}

// ReplaySubmit only reads a previously persisted submission. A missing command cannot start a task.
func (rt *Runtime) ReplaySubmit(ctx context.Context, commandID string, spec runmodel.TaskSpec) (TaskView, error) {
	if err := validateCommandID(commandID); err != nil {
		return TaskView{}, err
	}
	view, replayed, err := rt.checkCommandReplay(ctx, commandID, argsDigest("submit", normalizeSubmitSpec(spec)))
	if err != nil {
		return TaskView{}, err
	}
	if !replayed {
		return TaskView{}, fmt.Errorf("%w: submission command %q has no runtime receipt", ErrConflict, commandID)
	}
	return view, nil
}

func normalizeSubmitSpec(spec runmodel.TaskSpec) runmodel.TaskSpec {
	if spec.Budget != nil {
		norm := normalizeBudgetPolicy(*spec.Budget)
		spec.Budget = &norm
	}
	return spec
}

func (rt *Runtime) newRun(t *taskRecord, runID, commandID string) *runRecord {
	spec := runmodel.RunSpec{Task: runmodel.TaskID(t.ID), Run: runmodel.RunID(runID), Attempt: t.Attempts,
		Command: runmodel.CommandID(commandID), GrantEpoch: t.GrantEpoch, Baseline: "pending", Spec: t.Spec}
	// 运行副本深拷贝验收档位的嵌套值，避免后续运行修改与原任务记录共享底层数据。
	spec.Spec.Verification = cloneVerifierProfile(t.Spec.Verification)
	if sop := spec.Spec.CodingSOP; sop != nil && sop.ReviewedPlan != nil && spec.Attempt != 1 {
		copy := *sop
		copy.ReviewedPlan = nil
		spec.Spec.CodingSOP = &copy
	}
	binding := roleprompt.CurrentCodingBinding()
	return &runRecord{Spec: spec, Started: rt.now(), CodingPrompts: &binding,
		Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + runID, Dispatch: runmodel.DispatchFor(spec.Task, spec.Run, "execute")}}
}

func (rt *Runtime) validateSpec(spec runmodel.TaskSpec) error {
	if err := spec.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	// 没有已验证的原生 Goal 适配器：在 Prepare 与模型执行之前拒绝，不靠 UI 隐藏。
	if spec.GoalMode == runmodel.GoalNativeRequired {
		return fmt.Errorf("%w: goal mode %s has no verified native Goal adapter; use %s", ErrUnavailable, runmodel.GoalNativeRequired, runmodel.GoalHost)
	}
	if len(spec.Goal) > rt.cfg.MaxGoalBytes {
		return fmt.Errorf("%w: goal exceeds %d bytes", ErrLimit, rt.cfg.MaxGoalBytes)
	}
	return nil
}

func validateCommandID(id string) error {
	if !commandChars.MatchString(id) {
		return fmt.Errorf("%w: command id must match %s", ErrInvalid, commandChars.String())
	}
	return nil
}

var errReplayed = errors.New("taskruntime: command replayed")

// execute 在一个事务内完成命令回执校验与状态变更。重放同 ID 同参数返回原任务的当前视图（fresh=false）；
// 参数不同返回 ErrConflict；只有全新命令才运行 fn 并记录回执（fresh=true），launch/signal 等副作用因此只发生一次。
func (rt *Runtime) execute(ctx context.Context, commandID, op string, args []any, fn func(st *persisted) (string, error)) (TaskView, bool, error) {
	if err := validateCommandID(commandID); err != nil {
		return TaskView{}, false, err
	}
	digest := argsDigest(append([]any{op}, args...)...)
	var taskID string
	replayed := false
	err := rt.mutate(func(st *persisted) error {
		if rec := st.Commands[commandID]; rec != nil {
			if rec.ArgsDigest != digest {
				return fmt.Errorf("%w: command %s was %s with other arguments", ErrConflict, commandID, rec.Op)
			}
			taskID, replayed = rec.Task, true
			return errReplayed
		}
		id, err := fn(st)
		if err != nil {
			return err
		}
		st.Commands[commandID] = &commandRecord{Op: op, ArgsDigest: digest, Task: id}
		taskID = id
		return nil
	})
	if errors.Is(err, errReplayed) {
		err = nil
	}
	if err != nil {
		return TaskView{}, false, err
	}
	view, err := rt.Get(ctx, taskID)
	return view, !replayed, err
}

// StorageError 返回运行时当前尚未解除的持久化存储故障（无故障返回 nil）。
func (rt *Runtime) StorageError() error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.storageFault
}

// checkDispatchLocked 在持有 rt.mu 时核对原结果和事件存储。
func (rt *Runtime) checkDispatchLocked(taskID string) error {
	if err := checkPreviousDispatch(rt.st.Tasks[taskID]); err != nil {
		return err
	}
	if rt.storageFault != nil {
		return fmt.Errorf("%w: previous run settlement failed to persist; reconcile after storage recovers before dispatching: %v", ErrStorage, rt.storageFault)
	}
	if rt.eventLog != nil {
		if err := rt.eventLog.checkWritable(taskID); err != nil {
			return err
		}
	}
	return nil
}

func (rt *Runtime) recordStorageFault(taskID string, run runmodel.RunID, err error) {
	if err == nil || !errors.Is(err, ErrStorage) {
		return
	}
	rt.mu.Lock()
	rt.lastError = err
	if rt.storageFault == nil {
		rt.storageFault = err
		rt.storageFaultTask = taskID
		rt.storageFaultRun = run
	}
	rt.mu.Unlock()
}

func (rt *Runtime) clearStorageFaultLocked(taskID string) {
	if rt.storageFault != nil && (rt.storageFaultTask == "" || rt.storageFaultTask == taskID) {
		rt.storageFault = nil
		rt.storageFaultTask = ""
		rt.storageFaultRun = ""
	}
}

// Get 返回任务视图。
func (rt *Runtime) Get(ctx context.Context, taskID string) (TaskView, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		return TaskView{}, ErrNotFound
	}
	snap := snapshotWorkerTiming(rt.workers[taskID])
	view := toViewWithTiming(t, rt.now(), snap)
	if rt.storageFault != nil && rt.storageFaultTask == taskID && view.Failure == nil {
		f := failure(FailureStorageError, "storage unavailable; settlement pending reconciliation: "+rt.storageFault.Error())
		f.Run = rt.storageFaultRun
		f.At = rt.now()
		view.Failure = f
	}
	return view, nil
}

// List 返回任务摘要，按更新时间倒序，最多 limit 条（0 取 200，上限 500）。
func (rt *Runtime) List(ctx context.Context, limit int) ([]TaskSummary, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	limit = defaultInt(limit, 200)
	if limit > 500 {
		limit = 500
	}
	out := make([]TaskSummary, 0, len(rt.st.Tasks))
	for _, t := range rt.st.Tasks {
		out = append(out, TaskSummary{ID: t.ID, Revision: t.Revision, Stage: t.Stage, Goal: t.Spec.Goal, GoalID: t.GoalID, Attempts: t.Attempts, UpdatedAt: t.UpdatedAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (rt *Runtime) HasUnfinishedTask(goalID string, linkedTaskIDs []string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, task := range rt.st.Tasks {
		bound := task.GoalID
		if bound == "" && task.Spec.CodingSOP != nil {
			bound = task.Spec.CodingSOP.GoalID
		}
		if !task.Stage.Terminal() && (goalID == "" || bound == goalID ||
			(bound == "" && slices.Contains(linkedTaskIDs, task.ID))) {
			return true
		}
	}
	return false
}

// Events 返回 seq 大于 afterSeq 的事件，limit 默认 200、上限 500。
// 按需合并必要事件与紧凑分段事件日志，读取过程持 pruneMu 读锁保护快照一致性，不将整段历史常驻内存。
func (rt *Runtime) Events(ctx context.Context, taskID string, afterSeq uint64, limit int) (EventPage, error) {
	limit = defaultInt(limit, 200)
	if limit > 500 {
		limit = 500
	}
	if rt.eventLog != nil {
		rt.eventLog.pruneMu.RLock()
		defer rt.eventLog.pruneMu.RUnlock()
	}
	rt.mu.Lock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		rt.mu.Unlock()
		return EventPage{}, ErrNotFound
	}
	var essential []eventRecord
	for _, e := range t.Events {
		if e.Seq > afterSeq {
			essential = append(essential, e)
		}
	}
	var (
		snaps          []eventSegmentSnap
		archivedEvents uint64
		archivedBefore uint64
	)
	if rt.eventLog != nil {
		snaps = rt.eventLog.snapshotTask(taskID, afterSeq)
	}
	if t.EventArchive != nil {
		archivedEvents = t.EventArchive.PrunedEvents
		archivedBefore = t.EventArchive.PrunedBeforeSeq
	}
	rt.mu.Unlock()

	if rt.eventLog == nil || len(snaps) == 0 {
		page := EventPage{
			Events:            []EventView{},
			NextSeq:           afterSeq,
			ArchivedEvents:    archivedEvents,
			ArchivedBeforeSeq: archivedBefore,
		}
		for _, e := range essential {
			if len(page.Events) == limit {
				page.HasMore = true
				break
			}
			page.Events = append(page.Events, eventView(e))
			page.NextSeq = e.Seq
		}
		return page, nil
	}
	events, nextSeq, hasMore, err := rt.eventLog.readPage(essential, snaps, afterSeq, limit)
	if err != nil {
		return EventPage{}, err
	}
	return EventPage{
		Events:            events,
		NextSeq:           nextSeq,
		HasMore:           hasMore,
		ArchivedEvents:    archivedEvents,
		ArchivedBeforeSeq: archivedBefore,
	}, nil
}

// EssentialEvents 仅返回 seq 大于 afterSeq 的必要运行时证据事件（阶段、权限、取消、停止核对、恢复、
// 预算策略/提醒/解决、SOP 步骤、干预/复核与失败），不扫描大量流式输出事件，确保长任务投影完整且 O(必要事件数)。
func (rt *Runtime) EssentialEvents(ctx context.Context, taskID string, afterSeq uint64, limit int) (EventPage, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		return EventPage{}, ErrNotFound
	}
	limit = defaultInt(limit, 200)
	if limit > 500 {
		limit = 500
	}
	page := EventPage{Events: []EventView{}, NextSeq: afterSeq}
	if t.EventArchive != nil {
		page.ArchivedEvents = t.EventArchive.PrunedEvents
		page.ArchivedBeforeSeq = t.EventArchive.PrunedBeforeSeq
	}
	for _, e := range t.Events {
		if e.Seq <= afterSeq || isExecutorStreamEvent(e.Kind) {
			continue
		}
		if len(page.Events) == limit {
			page.HasMore = true
			break
		}
		page.Events = append(page.Events, eventView(e))
		page.NextSeq = e.Seq
	}
	return page, nil
}

// Respond 回复权限请求。commandID 是本次回复的幂等键，decision.Command 是 permission_ref。
// grant/run/revision 不匹配一律拒绝；等候中的请求因此解除阻塞。
// 当任务处于 pending_review 阶段时，复用同一待复核审批模型处理人工核准或驳回。
func (rt *Runtime) Respond(ctx context.Context, commandID, taskID string, expectedRevision uint64, decision runmodel.PermissionDecision) (TaskView, error) {
	if decision.Command == "" {
		return TaskView{}, fmt.Errorf("%w: permission_ref (decision.Command) must be set", ErrInvalid)
	}
	var tamperErr string
	if decision.Allow {
		var checkTaskDir, checkWSRoot, checkDigest string
		rt.mu.Lock()
		if t := rt.st.Tasks[taskID]; t != nil && t.Stage == StagePendingReview && t.LastRun != nil && t.CandidateContentDigest != "" {
			checkTaskDir = t.LastRun.TaskDir
			checkWSRoot = t.LastRun.Spec.Spec.Workspace.Root
			checkDigest = t.CandidateContentDigest
		}
		rt.mu.Unlock()
		if checkDigest != "" {
			if err := verifyFrozenCandidateIntegrity(ctx, checkTaskDir, checkWSRoot, checkDigest, rt.cfg.TreeBudget); err != nil {
				tamperErr = err.Error()
			}
		}
	}
	view, _, err := rt.execute(ctx, commandID, "respond", []any{taskID, expectedRevision, decision}, func(st *persisted) (string, error) {
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Stage == StagePendingReview {
			if err := rt.respondPendingReviewInTx(st, t, commandID, expectedRevision, decision, tamperErr); err != nil {
				return "", err
			}
			return taskID, nil
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if t.Active == nil || !t.Stage.Active() {
			return "", ErrStage
		}
		if decision.Run != t.Active.Spec.Run || decision.GrantEpoch != t.GrantEpoch {
			return "", fmt.Errorf("%w: decision bound to run %s epoch %d, current run %s epoch %d", ErrRevision, decision.Run, decision.GrantEpoch, t.Active.Spec.Run, t.GrantEpoch)
		}
		if decision.Allow {
			if err := rt.checkReviewedPlanTime(t.Active.Spec); err != nil {
				return "", err
			}
		}
		idx := -1
		for i := range t.Pending {
			if string(t.Pending[i].Request.Command) == string(decision.Command) {
				idx = i
			}
		}
		if idx < 0 {
			return "", fmt.Errorf("%w: unknown permission_ref %s", ErrNotFound, decision.Command)
		}
		p := &t.Pending[idx]
		if p.Decision != nil || p.Reason != "" {
			return "", fmt.Errorf("%w: permission %s already resolved (%s)", ErrStage, decision.Command, p.Reason)
		}
		if !decision.Matches(p.Request) {
			return "", fmt.Errorf("%w: decision does not match request", ErrRevision)
		}
		d := decision
		p.Decision = &d
		now := rt.now()
		touchBudgetProgress(t, now)
		t.Revision++
		t.UpdatedAt = now
		rt.queueWake(string(decision.Command))
		reason := LifecycleReasonApprovalDenied
		if decision.Allow {
			reason = LifecycleReasonApprovalAllowed
		}
		return rt.appendPermissionEvent(st, t, p.Request, EventPermissionResolved, fmt.Sprintf("permission %s %s", decision.Command, map[bool]string{true: "allowed", false: "denied"}[decision.Allow]), reason)
	})
	if err == nil {
		rt.pokeBudgetWorker(taskID)
	}
	return view, err
}

// Cancel 先持久化停止意图并失效权限代次，再通知后台停止。确认清理前阶段保持 cancel_requested。
func (rt *Runtime) Cancel(ctx context.Context, commandID, taskID string, expectedRevision uint64) (TaskView, error) {
	view, fresh, err := rt.execute(ctx, commandID, "cancel", []any{taskID, expectedRevision}, func(st *persisted) (string, error) {
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if t.Stage == StagePaused {
			// 暂停后取消：放弃检查点并终止任务，不派发、不恢复；同时关闭任何待生效调整（停止优先）。
			now := rt.now()
			t.Stage, t.Checkpoint = StageCanceled, nil
			t.GrantEpoch++
			t.Revision++
			t.UpdatedAt = now
			rt.closePendingSteer(t, runmodel.SteerStatusCanceled, "paused task canceled", now)
			return taskID, rt.appendEvent(st, t, currentRunIDOf(t), t.GrantEpoch, EventStageChanged, "paused task canceled; checkpoint discarded")
		}
		if t.Stage == StageReconciling && t.Active != nil && t.Failure != nil && t.Failure.Kind == FailurePromptSnapshot {
			// 该故障仅在未派发或写入者确认已停后设置。
			t.GrantEpoch++
			t.Revision++
			rt.closePendingSteer(t, runmodel.SteerStatusCanceled, "canceled during prompt snapshot reconciliation", rt.now())
			return taskID, rt.endRun(st, taskID, t.Active.Spec.Run, StageCanceled, nil, "已取消待核对提示词快照的运行")
		}
		if t.Stage == StagePendingReview {
			// 待人工复核期取消：撤销待决复核审批并终止任务，不放行交付。
			now := rt.now()
			var runID runmodel.RunID
			if t.LastRun != nil {
				runID = t.LastRun.Spec.Run
				rt.resolvePending(t, runID, t.GrantEpoch, "canceled")
			}
			if t.AcceptanceReview != nil && t.AcceptanceReview.Status == runmodel.SteerReviewPending {
				ts := now
				t.AcceptanceReview.Status = runmodel.SteerReviewSuperseded
				t.AcceptanceReview.Reason = "task canceled during pending review"
				t.AcceptanceReview.DecidedAt = &ts
			}
			t.Stage = StageCanceled
			t.GrantEpoch++
			t.Revision++
			t.UpdatedAt = now
			_ = rt.appendEvent(st, t, runID, t.GrantEpoch, EventSteerReviewResolved, "pending review canceled by user")
			return taskID, rt.appendEvent(st, t, runID, t.GrantEpoch, EventStageChanged, "pending review task canceled")
		}
		if t.Active == nil || !t.Stage.Active() {
			return "", ErrStage
		}
		if t.Stage != StageCancelRequested {
			now := rt.now()
			t.Stage = StageCancelRequested
			t.GrantEpoch++
			t.Revision++
			t.UpdatedAt = now
			rt.resolvePending(t, t.Active.Spec.Run, t.Active.Spec.GrantEpoch, "canceled")
			rt.closeBudgetAlert(t, BudgetAlertStopped, runmodel.CommandID(commandID), "canceled", now)
			rt.closePendingSteer(t, runmodel.SteerStatusCanceled, "canceled", now)
			if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventStageChanged, "cancel requested; permissions revoked, stopping executor"); err != nil {
				return "", err
			}
		}
		return taskID, nil
	})
	if err == nil && fresh {
		rt.signalStop(taskID)
	}
	return view, err
}

// Retry 在终态任务上创建新 run_id 与 attempt。reconciling（停止未确认）禁止重试。
func (rt *Runtime) Retry(ctx context.Context, commandID, taskID string, expectedRevision uint64) (TaskView, error) {
	return rt.RetryWithExperience(ctx, commandID, taskID, expectedRevision, nil)
}

func (rt *Runtime) RetryWithExperience(ctx context.Context, commandID, taskID string, expectedRevision uint64, resolve RetryExperienceResolver) (TaskView, error) {
	var useExperience bool
	view, fresh, err := rt.execute(ctx, commandID, "retry", []any{taskID, expectedRevision}, func(st *persisted) (string, error) {
		if err := rt.checkDispatchLocked(taskID); err != nil {
			return "", err
		}
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if err := rt.checkProtectedProjectDispatch(t.Spec); err != nil {
			return "", err
		}
		if t.Stage == StageReconciling {
			return "", fmt.Errorf("%w: run %s stop unconfirmed; reconcile before retry", ErrStage, t.Active.Spec.Run)
		}
		if t.Stage == StagePaused {
			return "", fmt.Errorf("%w: task is paused; Resume continues from checkpoint, Retry would discard it", ErrStage)
		}
		if t.Stage == StagePendingReview {
			return "", fmt.Errorf("%w: task is pending human review; reverify assertions, approve, reject, or cancel first", ErrStage)
		}
		if !t.Stage.Terminal() {
			return "", ErrStage
		}
		if st.ActiveTask != "" {
			return "", ErrBusy
		}
		runID, err := newID("r")
		if err != nil {
			return "", err
		}
		now := rt.now()
		var superseded *CodingCompletion
		if isCodingSOPTask(t) {
			superseded = terminalCodingCompletion(t)
			archiveRunEvidence(t, t.LastRun, nil, t.Candidate, t.Verification, t.CodingSOP, now, priorEvidenceCodingRetry)
		}
		useExperience = resolve != nil && isCodingSOPTask(t) && t.Spec.CodingSOP.GoalID != "" &&
			(t.Stage == StageFailed || t.Stage == StageVerificationFail)
		resetSteerAcceptanceForRetry(t)
		t.Attempts++
		t.Stage = StageStarting
		t.Revision++
		t.UpdatedAt = now
		t.Candidate, t.Verification, t.CodingSOP, t.Failure, t.Pending = nil, nil, nil, nil, []pendingRecord{}
		t.Active = rt.newRun(t, runID, commandID)
		if useExperience {
			sop := *t.Active.Spec.Spec.CodingSOP
			sop.PlanJSON, sop.Approval = "", nil
			t.Active.Spec.Spec.CodingSOP = &sop
		}
		if t.Budget != nil {
			t.Budget.IdleBaselineAt = now
			t.Budget.CallBaselineAt = time.Time{}
		}
		st.ActiveTask = taskID
		if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventStageChanged, fmt.Sprintf("retry attempt %d starting", t.Attempts), LifecycleRetried); err != nil {
			return "", err
		}
		if superseded != nil {
			event := &t.Events[len(t.Events)-1]
			superseded.SupersededAt = event.At
			event.SupersededCodingRun = superseded
		}
		return taskID, nil
	})
	if err == nil && fresh {
		if !useExperience {
			resolve = nil
		}
		rt.launchWorker(taskID, nil, resolve)
	}
	return view, err
}

// Update 修改目标。无活跃 run 时追加为新 revision 并递增授权代次，之后需 Retry 才会执行；
// 活跃 run 期间拒绝，避免偷偷修改已派发的 Spec。
func (rt *Runtime) Update(ctx context.Context, commandID, taskID string, expectedRevision uint64, goal string) (TaskView, error) {
	view, _, err := rt.execute(ctx, commandID, "update", []any{taskID, expectedRevision, goal}, func(st *persisted) (string, error) {
		return taskID, rt.changeGoal(st, taskID, expectedRevision, func(cur string) string {
			if goal == "" {
				return cur
			}
			return goal
		})
	})
	return view, err
}

// AppendGoal 在事务内以当前 goal 为基础追加 addition。回执绑定 op/task/revision/addition 这些不可变输入，
// 同 commandID 重放返回当前视图；用户新 commandID 追加同样文字是一次新操作，不按文本去重。
func (rt *Runtime) AppendGoal(ctx context.Context, commandID, taskID string, expectedRevision uint64, addition string) (TaskView, error) {
	view, _, err := rt.execute(ctx, commandID, "append", []any{taskID, expectedRevision, addition}, func(st *persisted) (string, error) {
		return taskID, rt.changeGoal(st, taskID, expectedRevision, func(cur string) string { return cur + "\n" + addition })
	})
	return view, err
}

// changeGoal 是 Update 与 AppendGoal 共用的事务体：目标只能在终态或 paused 时变更，
// 每次变更是新 revision 并递增授权代次。
func (rt *Runtime) changeGoal(st *persisted, taskID string, expectedRevision uint64, next func(string) string) error {
	t := st.Tasks[taskID]
	if t == nil {
		return ErrNotFound
	}
	if t.Revision != expectedRevision {
		return fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
	}
	if !t.Stage.Terminal() && t.Stage != StagePaused {
		return fmt.Errorf("%w: goal cannot change while run is %s", ErrBusy, t.Stage)
	}
	if t.Steer != nil && t.Steer.Pending != nil {
		return fmt.Errorf("%w: pending steer %s exists; edit or cancel it first", ErrConflict, t.Steer.Pending.ID)
	}
	t.Spec.Goal = next(t.Spec.Goal)
	if len(t.Spec.Goal) > rt.cfg.MaxGoalBytes {
		return fmt.Errorf("%w: goal exceeds %d bytes", ErrLimit, rt.cfg.MaxGoalBytes)
	}
	t.Revision++
	t.GrantEpoch++
	t.UpdatedAt = rt.now()
	text := "goal updated as new revision; retry to run"
	if t.Stage == StagePaused {
		text = "goal updated while paused; resume to run from checkpoint"
	}
	return rt.appendEvent(st, t, currentRunIDOf(t), t.GrantEpoch, EventStageChanged, text, LifecycleGoalRevised)
}

// Pause 请求宿主安全暂停：先持久化 pause_requested 并撤销权限代次，再通知执行器停止。
// 停止确认后把部分工作冻结为检查点并进入 paused；停止未确认保持 reconciling。这不是挂起原 ACP 会话。
func (rt *Runtime) Pause(ctx context.Context, commandID, taskID string, expectedRevision uint64) (TaskView, error) {
	if _, ok := rt.ver.(runmodel.Checkpointer); !ok {
		return TaskView{}, fmt.Errorf("%w: verifier cannot freeze checkpoints; pause is unsupported", ErrUnavailable)
	}
	view, fresh, err := rt.execute(ctx, commandID, "pause", []any{taskID, expectedRevision}, func(st *persisted) (string, error) {
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if t.Active == nil || !t.Stage.Active() {
			return "", fmt.Errorf("%w: pause requires an active run, task is %s", ErrStage, t.Stage)
		}
		if t.Stage != StagePauseRequested {
			if t.Stage != StageStarting && t.Stage != StageRunning && t.Stage != StageFreezing && t.Stage != StageVerifying {
				return "", fmt.Errorf("%w: cannot pause while %s", ErrStage, t.Stage)
			}
			now := rt.now()
			t.Stage = StagePauseRequested
			t.GrantEpoch++
			t.Revision++
			t.UpdatedAt = now
			rt.resolvePending(t, t.Active.Spec.Run, t.Active.Spec.GrantEpoch, "paused")
			rt.closeBudgetAlert(t, BudgetAlertPaused, runmodel.CommandID(commandID), "paused", now)
			if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventStageChanged, "pause requested; permissions revoked, stopping executor before checkpoint"); err != nil {
				return "", err
			}
		}
		return taskID, nil
	})
	if err == nil && fresh {
		rt.signalStop(taskID)
	}
	return view, err
}

// Resume 从检查点新建 run_id 与 attempt 执行当前目标（含暂停期间 Update 或普通待生效调整的目标与模型）。
// 它是宿主检查点继续，不是恢复原 ACP 会话；只有 paused 可继续，其他阶段用 Retry。
// 若存在需要重规划的编码套件待生效调整，Resume 明确拒绝（不得将重派发当作恢复）。
func (rt *Runtime) Resume(ctx context.Context, commandID, taskID string, expectedRevision uint64) (TaskView, error) {
	if err := validateCommandID(commandID); err != nil {
		return TaskView{}, err
	}
	digest := argsDigest("resume", taskID, expectedRevision)
	if view, replayed, err := rt.checkCommandReplay(ctx, commandID, digest); err != nil || replayed {
		return view, err
	}
	var (
		needHook      bool
		hookCtx       SteerApplyContext
		pendingSID    string
		promptBinding *roleprompt.CodingBinding
	)
	rt.mu.Lock()
	if err := checkPreviousDispatch(rt.st.Tasks[taskID]); err != nil {
		rt.mu.Unlock()
		return TaskView{}, err
	}
	if t := rt.st.Tasks[taskID]; t != nil {
		if err := rt.checkProtectedProjectDispatch(t.Spec); err != nil {
			rt.mu.Unlock()
			return TaskView{}, err
		}
	}
	if t := rt.st.Tasks[taskID]; t != nil && t.Revision == expectedRevision && t.Stage == StagePaused && t.Checkpoint != nil {
		if t.LastRun != nil && t.LastRun.Spec.Run == t.Checkpoint.Run {
			promptBinding = t.LastRun.CodingPrompts
		}
		if t.Steer != nil && t.Steer.Pending != nil {
			if t.Steer.Pending.RequiresReplan {
				sid := t.Steer.Pending.ID
				rt.mu.Unlock()
				return TaskView{}, fmt.Errorf("%w: pending steer %s requires replanning; dispatch as new run via replan_dispatch instead of Resume", ErrStage, sid)
			}
			p := t.Steer.Pending
			needHook = true
			pendingSID = p.ID
			hookCtx = SteerApplyContext{
				TaskID:        t.ID,
				SteerID:       p.ID,
				GoalID:        t.GoalID,
				CodingGoalID:  codingGoalIDOf(t),
				SourceRoot:    t.Spec.Workspace.Root,
				BeforeGoal:    t.Spec.Goal,
				Addition:      p.Addition,
				AfterGoal:     p.AfterGoal,
				BeforeRuntime: cloneRuntimeProfile(t.Spec.Runtime),
				TargetRuntime: cloneRuntimeProfilePtr(p.TargetRuntime),
				IsCodingSOP:   isCodingSOPTask(t),
			}
		}
		if promptBinding == nil {
			rt.mu.Unlock()
			return TaskView{}, roleprompt.ErrCodingSnapshotUnavailable
		}
	}
	rt.mu.Unlock()
	var prompts roleprompt.CodingSnapshot
	if promptBinding != nil {
		var err error
		prompts, err = roleprompt.RestoreCoding(promptBinding)
		if err != nil {
			return TaskView{}, err
		}
	}

	if needHook {
		if _, err := rt.invokeSteerApplyHook(ctx, hookCtx); err != nil {
			return TaskView{}, err
		}
	}

	view, fresh, err := rt.execute(ctx, commandID, "resume", []any{taskID, expectedRevision}, func(st *persisted) (string, error) {
		if err := rt.checkDispatchLocked(taskID); err != nil {
			return "", err
		}
		t := st.Tasks[taskID]
		if t == nil {
			return "", ErrNotFound
		}
		if t.Revision != expectedRevision {
			return "", fmt.Errorf("%w: have %d", ErrRevision, t.Revision)
		}
		if err := rt.checkProtectedProjectDispatch(t.Spec); err != nil {
			return "", err
		}
		if t.Stage != StagePaused || t.Checkpoint == nil {
			return "", fmt.Errorf("%w: resume requires a paused task, task is %s; use Retry for finished tasks", ErrStage, t.Stage)
		}
		if promptBinding == nil || t.LastRun == nil || t.LastRun.Spec.Run != t.Checkpoint.Run ||
			t.LastRun.CodingPrompts == nil || *t.LastRun.CodingPrompts != *promptBinding {
			return "", roleprompt.ErrCodingSnapshotUnavailable
		}

		if st.ActiveTask != "" {
			return "", ErrBusy
		}
		if t.Steer != nil && t.Steer.Pending != nil {
			if t.Steer.Pending.RequiresReplan {
				return "", fmt.Errorf("%w: pending steer %s requires replanning; dispatch as new run via replan_dispatch instead of Resume", ErrStage, t.Steer.Pending.ID)
			}
			if needHook && t.Steer.Pending.ID != pendingSID {
				return "", fmt.Errorf("%w: pending steer changed concurrently", ErrRevision)
			}
		}
		runID, err := newID("r")
		if err != nil {
			return "", err
		}
		now := rt.now()
		var appliedSteer *steerRecord
		if isCodingSOPTask(t) {
			archiveRunEvidence(t, t.LastRun, t.Checkpoint, t.Candidate, t.Verification, t.CodingSOP, now, "coding_resume")
		}
		if t.Steer != nil && t.Steer.Pending != nil {
			p := *t.Steer.Pending
			t.Steer.Pending = nil
			archiveRunEvidence(t, t.LastRun, t.Checkpoint, t.Candidate, t.Verification, t.CodingSOP, now, "resume_steer_applied")
			t.Spec.Goal = p.AfterGoal
			if p.TargetRuntime != nil {
				t.Spec.Runtime = cloneRuntimeProfile(*p.TargetRuntime)
			}
			t.Spec.SteerAcceptance = mergeSteerAcceptance(t.Spec.SteerAcceptance, p, "", runmodel.RunID(runID), t.Revision+1, now)
			t.GrantEpoch++
			appliedSteer = &p
		}

		resetSteerAcceptanceForRetry(t)
		t.Attempts++
		t.Stage = StageStarting
		t.Revision++
		t.UpdatedAt = now
		t.Candidate, t.Verification, t.CodingSOP, t.Failure, t.Pending = nil, nil, nil, nil, []pendingRecord{}
		t.Active = rt.newRun(t, runID, commandID)
		t.Active.CodingPrompts = promptBinding
		t.Active.Spec.Checkpoint = *t.Checkpoint
		t.Active.Spec.Baseline = t.Checkpoint.Baseline
		if t.Budget != nil {
			t.Budget.IdleBaselineAt = now
			t.Budget.CallBaselineAt = time.Time{}
		}
		st.ActiveTask = taskID
		if appliedSteer != nil {
			ts := now
			appliedSteer.Status = runmodel.SteerStatusApplied
			appliedSteer.AppliedRun = t.Active.Spec.Run
			appliedSteer.AppliedRevision = t.Revision
			appliedSteer.AppliedGrantEpoch = t.GrantEpoch
			appliedSteer.SafePoint = "paused_resume_checkpoint"
			appliedSteer.DispatchKind = runmodel.SteerDispatchContinueFromCheckpoint
			appliedSteer.InvalidatedOldApprovals = true
			appliedSteer.PreservedCheckpointID = t.Checkpoint.ID
			appliedSteer.UpdatedAt = now
			appliedSteer.AppliedAt = &ts
			t.Steer.History = appendSteerHistory(t.Steer.History, *appliedSteer)
			if err := rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventSteerApplied, fmt.Sprintf("steer %s applied on resume run %s from checkpoint %s", appliedSteer.ID, runID, t.Checkpoint.ID)); err != nil {
				return "", err
			}
		}
		if err := t.startCodingRecovery(t.LastRun, t.Checkpoint, appliedSteer); err != nil {
			return "", err
		}
		return taskID, rt.appendEvent(st, t, t.Active.Spec.Run, t.GrantEpoch, EventStageChanged, fmt.Sprintf("resume attempt %d from checkpoint %s as new run", t.Attempts, t.Checkpoint.ID), LifecycleResumed)
	})
	if err != nil {
		return TaskView{}, err
	}
	if fresh {
		rt.launchWithPrompts(taskID, &prompts)
	}
	return view, nil
}

// Reconcile 核对原委托。活跃任务可清理残留，结果待核对的已结束任务只读取原执行记录。
func (rt *Runtime) Reconcile(ctx context.Context, taskID string) (TaskView, error) {
	rt.mu.Lock()
	t := rt.st.Tasks[taskID]
	if t == nil {
		rt.mu.Unlock()
		return TaskView{}, ErrNotFound
	}
	if t.Active == nil && t.LastRun != nil && checkPreviousDispatch(t) != nil {
		run := *t.LastRun
		rt.mu.Unlock()
		return rt.lookupSettledDispatch(ctx, taskID, run)
	}
	storagePending := rt.storageFault != nil && rt.storageFaultTask == taskID
	if (t.Stage != StageReconciling && !storagePending) || t.Active == nil {
		rt.mu.Unlock()
		return TaskView{}, ErrStage
	}
	rt.mu.Unlock()
	if err := rt.reconcileTask(ctx, taskID, true); err != nil {
		return TaskView{}, err
	}
	return rt.Get(ctx, taskID)
}

// Close 持久化所有活跃任务的停止意图、撤销待决权限，并在 ctx 内等待后台 worker 清理；
// 超时则返回错误且不释放锁，避免留下活 writer 被第二个进程接管。
func (rt *Runtime) Close(ctx context.Context) error {
	rt.mu.Lock()
	if rt.closing {
		rt.mu.Unlock()
		return nil
	}
	if rt.st.ActiveTask != "" {
		id := rt.st.ActiveTask
		next, err := cloneState(rt.st)
		if err != nil {
			rt.mu.Unlock()
			return err
		}
		t := next.Tasks[id]
		if t.Stage != StageCancelRequested && t.Stage != StageReconciling {
			now := rt.now()
			t.Stage = StageCancelRequested
			t.GrantEpoch++
			t.Revision++
			t.UpdatedAt = now
			rt.resolvePending(t, t.Active.Spec.Run, t.Active.Spec.GrantEpoch, "runtime closing")
			rt.closeBudgetAlert(t, BudgetAlertInterrupted, "", "runtime closing", now)
			rt.closePendingSteer(t, runmodel.SteerStatusInterrupted, "runtime closing", now)
			if err := rt.appendEvent(next, t, t.Active.Spec.Run, t.GrantEpoch, EventStageChanged, "runtime closing; stop requested"); err != nil {
				rt.mu.Unlock()
				return err
			}
		}
		if err := rt.persist(next); err != nil {
			rt.mu.Unlock()
			rt.wakeQueue = rt.wakeQueue[:0]
			return err
		}
		rt.st = next
		rt.flushWake()
	}
	rt.closing = true
	close(rt.closeCh)
	rt.SetCodingFeedbackHostResolver(nil)
	workers := make([]*runWorker, 0, len(rt.workers))
	for _, w := range rt.workers {
		workers = append(workers, w)
	}
	victims := rt.takePendingPruneLocked()
	rt.mu.Unlock()
	if rt.eventLog != nil {
		rt.eventLog.removeVictimsFiles(victims)
	}
	for _, w := range workers {
		rt.signalWorker(w)
	}
	done := make(chan struct{})
	go func() { rt.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		return fmt.Errorf("taskruntime: close timed out with %d worker(s) still running; lock retained: %w", len(workers), ErrStopUnconfirmed)
	}
	if rt.eventLog != nil {
		rt.eventLog.pruneMu.Lock()
		rt.eventLog.pruneMu.Unlock()
	}
	if err := unlockExclusive(rt.lock); err != nil {
		return fmt.Errorf("taskruntime: release lock: %w", err)
	}
	return rt.lock.Close()
}

func toView(t *taskRecord, now time.Time) TaskView {
	return toViewWithTiming(t, now, workerTimingSnapshot{})
}

func toViewWithStream(t *taskRecord, now time.Time, streamProgressUnixNano int64) TaskView {
	return toViewWithTiming(t, now, workerTimingSnapshot{streamProgressUnixNano: streamProgressUnixNano})
}

func toViewWithStreamActivity(t *taskRecord, now time.Time, streamProgressUnixNano int64, streamActivity *ActivityView) TaskView {
	return toViewWithTiming(t, now, workerTimingSnapshot{
		streamProgressUnixNano: streamProgressUnixNano,
		streamActivity:         streamActivity,
	})
}

func toViewWithTiming(t *taskRecord, now time.Time, snap workerTimingSnapshot) TaskView {
	allowed := t.Spec.Verification.AllowedPaths
	isCoding := isCodingSOPTask(t)
	codingGoal := codingGoalIDOf(t)
	codingRev := codingGoalRevOf(t)
	if isCoding && len(t.Spec.CodingSOP.AllowedPaths) > 0 {
		allowed = t.Spec.CodingSOP.AllowedPaths
	}
	v := TaskView{
		ID: t.ID, Revision: t.Revision, Stage: t.Stage, Goal: t.Spec.Goal, GoalID: t.GoalID, GoalMode: t.Spec.GoalMode,
		GrantEpoch: t.GrantEpoch, Attempts: t.Attempts, ExecutionDeadline: t.Spec.Deadline, SourceRoot: t.Spec.Workspace.Root, SourceReadOnly: slices.Clone(t.Spec.Workspace.ReadOnly),
		ProfileRef: t.Spec.Runtime.Ref, ProfileDigest: t.Spec.Runtime.Digest, RuntimeModel: t.Spec.Runtime.Model,
		RuntimeNetwork: t.Spec.Runtime.Network, RuntimeImage: t.Spec.Runtime.Image,
		VerifierRef: t.Spec.Verification.Ref, VerifierDigest: t.Spec.Verification.Digest, VerifierImage: t.Spec.Verification.Image,
		AllowedPaths: append([]string(nil), allowed...), IsCodingSOP: isCoding, CodingGoalID: codingGoal, CodingGoalRevision: codingRev,
		Candidate: t.Candidate, Checkpoint: t.Checkpoint, Verification: t.Verification, CodingSOP: cloneCodingSOPSummary(t.CodingSOP), Failure: t.Failure,
		Usage: usageView(t, now), Budget: budgetViewWithTiming(t, now, snap), Steer: steerView(t),
		AcceptanceReview: t.AcceptanceReview.Clone(),
		ReviewExpired:    t.AcceptanceReview != nil && t.AcceptanceReview.Status == runmodel.SteerReviewPending && t.AcceptanceReview.IsExpiredAt(now),
		LatestActivity:   latestActivityView(t, snap.streamActivity),
		CreatedAt:        t.CreatedAt, UpdatedAt: t.UpdatedAt, Pending: []PermissionView{},
	}
	if t.Spec.CodingSOP != nil {
		v.CodingInvocationID = t.Spec.CodingSOP.InvocationID
		v.PlanningAnswer = t.Spec.CodingSOP.PlanningAnswer
		v.CodingEvidencePolicyDigest = t.Spec.CodingSOP.EvidencePolicyDigest
		v.CodingSuiteTarget = t.Spec.CodingSOP.SuiteTarget
	}
	if t.Active != nil {
		r := runView(t.Active)
		v.ActiveRun = &r
		v.RecoveryContext = cloneRecovery(t.Active.Recovery)
	}
	if t.LastRun != nil {
		r := runView(t.LastRun)
		v.LastRun = &r
		if t.Active == nil {
			v.RecoveryContext = cloneRecovery(t.LastRun.Recovery)
		}
	}
	for _, p := range t.Pending {
		v.Pending = append(v.Pending, PermissionView{Ref: string(p.Request.Command), Run: p.Request.Run, GrantEpoch: p.Request.GrantEpoch,
			Argv: append([]string(nil), p.Request.Argv...), Purpose: p.Request.Purpose, Tool: copyToolReceipt(p.Request.Tool), Decision: p.Decision, Reason: p.Reason, At: p.At})
	}
	return v
}

func latestActivityView(t *taskRecord, streamActivity *ActivityView) *ActivityView {
	if t == nil {
		return nil
	}
	cur := t.Active
	if cur == nil {
		cur = t.LastRun
	}
	if cur == nil {
		return nil
	}
	runID := string(cur.Spec.Run)
	epoch := cur.Spec.GrantEpoch
	var best *ActivityView
	consider := func(act *ActivityView) {
		if act == nil || act.Kind == "" || act.At.IsZero() {
			return
		}
		if act.Run != runID || act.GrantEpoch != epoch {
			return
		}
		if best == nil || act.At.After(best.At) {
			cp := *act
			best = &cp
		}
	}
	consider(t.LastActivity)
	consider(streamActivity)
	return best
}

func runView(r *runRecord) RunView {
	// 档位摘要优先使用原登记摘要；旧版记录没有该字段时按原 Digest 投影，保持既有输出不变。
	registered := r.Spec.Spec.Verification.RegisteredDigest
	if registered == "" {
		registered = r.Spec.Spec.Verification.Digest
	}
	var prompts roleprompt.CodingBinding
	if r.CodingPrompts != nil {
		prompts = *r.CodingPrompts
	}
	var retry *RetryExperienceReport
	if r.RetryExperience != nil {
		copy := *r.RetryExperience
		copy.Refs = slices.Clone(copy.Refs)
		retry = &copy
	}
	view := RunView{CodingPrompts: prompts, RetryExperience: retry, Run: r.Spec.Run, Attempt: r.Spec.Attempt, GrantEpoch: r.Spec.GrantEpoch, Command: r.Spec.Command,
		Dispatch: r.Identity.Dispatch, DispatchStatus: r.DispatchStatus, Container: r.Identity.Container, Session: r.Identity.Session, ProfileRef: r.Spec.Spec.Runtime.Ref,
		ProfileDigest: r.Spec.Spec.Runtime.Digest, VerifierDigest: r.Spec.Spec.Verification.Digest,
		RegisteredVerifierDigest: registered,
		Baseline:                 r.Spec.Baseline, WorkspaceRoot: r.Spec.Spec.Workspace.Root, Prepared: r.Prepared, StartedAt: r.Started,
		FromCheckpoint: r.Spec.Checkpoint.ID, Subagents: runmodel.CloneSubagents(r.Subagents)}
	if r.Recovery != nil && r.Recovery.Status == "pending" {
		count, err := verification.BoundGoalAssertionCount(r.Spec.Spec.Verification)
		view.GoalAssertionCount, view.InvalidGoalAssertionBinding = count, err != nil
		if acceptance := r.Spec.Spec.SteerAcceptance; acceptance != nil && r.Spec.Spec.CodingSOP != nil &&
			acceptance.Status == runmodel.SteerAcceptanceBound && acceptance.GoalRevision == r.Spec.Spec.CodingSOP.GoalRevision &&
			runmodel.ValidateSteerAcceptanceSpec(acceptance) == nil {
			view.SteerAssertionDigest = acceptance.AssertionDigest
			view.SteerAssertionCount = len(acceptance.Assertions)
		}
	}
	return view
}
