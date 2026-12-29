package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"teda/internal/filelock"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

const (
	maxTaskBudgetPrefsBytes        = 16 << 10
	maxTaskBudgetAlertHistory      = 32
	maxTaskBudgetEvents            = 32
	maxTaskBudgetDurationMs        = math.MaxInt64 / int64(time.Millisecond)
	defaultTaskBudgetCheckInterval = 250 * time.Millisecond
)

var (
	taskBudgetAlertIDPattern = regexp.MustCompile(`^ba-[0-9a-f]{16}$`)
	taskBudgetRunIDPattern   = regexp.MustCompile(`^r-[0-9a-f]{16}$`)
)

// taskBudgetPrefsStore 将受管后台任务的全局默认偏好（含全局小额免提醒）持久化在独立 JSON 文件中，
// 与单轮对话预算（budget.json）严格分清。跨进程与进程内更新均受互斥锁、文件锁、乐观修订与原子替换保护。
type taskBudgetPrefsStore struct {
	mu   sync.Mutex
	path string
}

func resolveTaskBudgetPrefsPath(cfg Config) (string, error) {
	if p := strings.TrimSpace(cfg.TaskBudgetPrefsPath); p != "" {
		return filepath.Abs(p)
	}
	if p := strings.TrimSpace(cfg.BudgetSettingsPath); p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		return filepath.Join(filepath.Dir(abs), "task_budget_prefs.json"), nil
	}
	if d := strings.TrimSpace(cfg.StateDir); d != "" {
		abs, err := filepath.Abs(d)
		if err != nil {
			return "", err
		}
		return filepath.Join(abs, "task_budget_prefs.json"), nil
	}
	root, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "teda", "task_budget_prefs.json"), nil
}

func openTaskBudgetPrefsStore(cfg Config) (*taskBudgetPrefsStore, error) {
	p, err := resolveTaskBudgetPrefsPath(cfg)
	if err != nil {
		return nil, err
	}
	return &taskBudgetPrefsStore{path: p}, nil
}

func defaultTaskBudgetPrefs() uiprotocol.TaskBudgetPrefs {
	return uiprotocol.TaskBudgetPrefs{}
}

func validateTaskBudgetPrefs(p uiprotocol.TaskBudgetPrefs) *uiprotocol.Problem {
	if p.Currency != "" && p.Currency != "USD" && p.Currency != "CNY" {
		return taskInvalid("任务预算偏好币种仅支持 USD 或 CNY。")
	}
	if p.SmallAmountExempt && !p.CostEnabled {
		return taskInvalid("开启全局小额免提醒（small_amount_exempt）必须同时开启参考费用提醒（cost_enabled）。")
	}
	if p.CostEnabled && p.Currency == "" {
		return taskInvalid("开启参考费用提醒必须指定币种 USD 或 CNY。")
	}
	if p.SmallAmountLimitMicros < 0 {
		return taskInvalid("全局小额免提醒阈值不能为负数。")
	}
	if p.CallTimeoutMs < 0 || p.IdleTimeoutMs < 0 || p.MaxCumulativeMs < 0 {
		return taskInvalid("任务预算偏好时长不能为负数。")
	}
	if p.CallTimeoutMs > maxTaskBudgetDurationMs || p.IdleTimeoutMs > maxTaskBudgetDurationMs || p.MaxCumulativeMs > maxTaskBudgetDurationMs {
		return problem(uiprotocol.CodeBudgetExceeded, "任务预算偏好时长超出支持范围。", false)
	}
	return nil
}

func (s *taskBudgetPrefsStore) Get(ctx context.Context) (uiprotocol.TaskBudgetPrefs, *uiprotocol.Problem) {
	if err := ctx.Err(); err != nil {
		return uiprotocol.TaskBudgetPrefs{}, mapError(ctx, err, "读取任务预算偏好已取消。")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prefs, prob := s.readLocked()
	if prob != nil {
		return uiprotocol.TaskBudgetPrefs{}, prob
	}
	return prefs, nil
}

func (s *taskBudgetPrefsStore) Update(ctx context.Context, next uiprotocol.TaskBudgetPrefs) (uiprotocol.TaskBudgetPrefs, *uiprotocol.Problem) {
	if prob := validateTaskBudgetPrefs(next); prob != nil {
		return uiprotocol.TaskBudgetPrefs{}, prob
	}
	if err := ctx.Err(); err != nil {
		return uiprotocol.TaskBudgetPrefs{}, mapError(ctx, err, "更新任务预算偏好已取消。")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return uiprotocol.TaskBudgetPrefs{}, mapError(ctx, err, "任务预算偏好目录不可写。")
	}
	lock, err := filelock.AcquireExclusive(ctx, s.path+".lock")
	if err != nil {
		return uiprotocol.TaskBudgetPrefs{}, mapError(ctx, err, "任务预算偏好锁不可用。")
	}
	defer lock.Close()

	current, prob := s.readLocked()
	if prob != nil {
		return uiprotocol.TaskBudgetPrefs{}, prob
	}
	if next.Revision != current.Revision {
		return uiprotocol.TaskBudgetPrefs{}, problem(uiprotocol.CodeRevisionMismatch, "受管任务预算偏好已变化，请刷新后重试。", false)
	}
	if next == current {
		return current, nil
	}
	if current.Revision == math.MaxUint64 {
		return uiprotocol.TaskBudgetPrefs{}, problem(uiprotocol.CodeBudgetExceeded, "受管任务预算偏好修订超出范围。", false)
	}
	next.Revision++
	if err := s.writeLocked(ctx, next); err != nil {
		return uiprotocol.TaskBudgetPrefs{}, mapError(ctx, err, "保存受管任务预算偏好失败。")
	}
	return next, nil
}

func (s *taskBudgetPrefsStore) readLocked() (uiprotocol.TaskBudgetPrefs, *uiprotocol.Problem) {
	info, err := os.Lstat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return defaultTaskBudgetPrefs(), nil
	}
	if err != nil {
		return uiprotocol.TaskBudgetPrefs{}, problem(uiprotocol.CodeDependencyUnavailable, "受管任务预算偏好文件不可读。", true)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > maxTaskBudgetPrefsBytes {
		return uiprotocol.TaskBudgetPrefs{}, problem(uiprotocol.CodeInternal, "受管任务预算偏好文件异常或已损坏。", false)
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return uiprotocol.TaskBudgetPrefs{}, problem(uiprotocol.CodeDependencyUnavailable, "受管任务预算偏好文件不可读。", true)
	}
	var prefs uiprotocol.TaskBudgetPrefs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&prefs); err != nil {
		return uiprotocol.TaskBudgetPrefs{}, problem(uiprotocol.CodeInternal, "受管任务预算偏好文件格式损坏。", false)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return uiprotocol.TaskBudgetPrefs{}, problem(uiprotocol.CodeInternal, "受管任务预算偏好文件存在多余内容。", false)
	}
	if prob := validateTaskBudgetPrefs(prefs); prob != nil {
		return uiprotocol.TaskBudgetPrefs{}, problem(uiprotocol.CodeInternal, "受管任务预算偏好文件内容不合法。", false)
	}
	return prefs, nil
}

func (s *taskBudgetPrefsStore) writeLocked(ctx context.Context, prefs uiprotocol.TaskBudgetPrefs) error {
	raw, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	file, err := os.CreateTemp(filepath.Dir(s.path), ".task-budget-prefs-*.tmp")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp)
	if _, err = file.Write(raw); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(temp, s.path); err != nil {
		return err
	}
	return filelock.SyncDir(filepath.Dir(s.path))
}

// taskBudgetMonitor 在后台主动对已启用预算策略的活跃受管任务推动 CheckBudget，
// 绝不依赖 UI 轮询；无追踪任务时零定时器空转，任务进入终态/暂停/对账后立即停止追踪。
type taskBudgetMonitor struct {
	svc      *Service
	interval time.Duration

	mu         sync.Mutex
	tracked    map[string]struct{}
	taskChecks map[string]int64
	closed     bool

	checks atomic.Int64
	wakeCh chan struct{}
	stopCh chan struct{}
	wg     sync.WaitGroup
}

func newTaskBudgetMonitor(svc *Service, interval time.Duration) *taskBudgetMonitor {
	if interval <= 0 {
		interval = defaultTaskBudgetCheckInterval
	}
	return &taskBudgetMonitor{
		svc:        svc,
		interval:   interval,
		tracked:    make(map[string]struct{}),
		taskChecks: make(map[string]int64),
		wakeCh:     make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
}

func (m *taskBudgetMonitor) start() {
	m.wg.Add(1)
	go m.loop()
}

func (m *taskBudgetMonitor) stop() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	clear(m.tracked)
	close(m.stopCh)
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *taskBudgetMonitor) track(taskID string) {
	if m == nil || taskID == "" {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	_, exists := m.tracked[taskID]
	m.tracked[taskID] = struct{}{}
	m.mu.Unlock()
	if !exists {
		select {
		case m.wakeCh <- struct{}{}:
		default:
		}
	}
}

func (m *taskBudgetMonitor) untrack(taskID string) {
	if m == nil || taskID == "" {
		return
	}
	m.mu.Lock()
	delete(m.tracked, taskID)
	m.mu.Unlock()
}

func (m *taskBudgetMonitor) snapshotTracked() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.tracked) == 0 {
		return nil
	}
	ids := make([]string, 0, len(m.tracked))
	for id := range m.tracked {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (m *taskBudgetMonitor) recordCheck(taskID string) {
	m.checks.Add(1)
	m.mu.Lock()
	m.taskChecks[taskID]++
	m.mu.Unlock()
}

func (m *taskBudgetMonitor) loop() {
	defer m.wg.Done()
	for {
		ids := m.snapshotTracked()
		if len(ids) == 0 {
			select {
			case <-m.stopCh:
				return
			case <-m.wakeCh:
				continue
			}
		}

		timer := time.NewTimer(m.interval)
		select {
		case <-m.stopCh:
			timer.Stop()
			return
		case <-m.wakeCh:
			timer.Stop()
		case <-timer.C:
		}

		ids = m.snapshotTracked()
		if len(ids) == 0 {
			continue
		}
		rt := m.svc.tasks.cfg.Runtime
		if rt == nil {
			return
		}
		for _, id := range ids {
			select {
			case <-m.stopCh:
				return
			default:
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			view, err := rt.CheckBudget(ctx, id)
			cancel()
			m.recordCheck(id)
			if err != nil || !m.svc.shouldTrackTaskBudget(view) {
				m.untrack(id)
			}
		}
	}
}

// initTaskBudgetMonitor 启动受管任务预算后台追踪器，并登记统一的任务终态回调。
func (s *Service) initTaskBudgetMonitor() {
	if s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return
	}
	s.taskBudgetMonitor = newTaskBudgetMonitor(s, s.cfg.TaskBudgetCheckInterval)
	s.taskBudgetMonitor.start()
	s.tasks.cfg.Runtime.SetTerminalObserver(s.onTaskTerminal)

	// 启动时补查当前授权工作区内已有且仍活跃、带预算策略的任务；终态、暂停与对账任务绝不纳入追踪。
	summaries, err := s.tasks.cfg.Runtime.List(context.Background(), taskMaxEventPage)
	if err != nil {
		return
	}
	for _, item := range summaries {
		if !item.Stage.Active() || item.Stage == taskruntime.StageReconciling ||
			item.Stage == taskruntime.StagePaused || item.Stage == taskruntime.StagePendingReview ||
			item.Stage == taskruntime.StageCancelRequested || item.Stage == taskruntime.StagePauseRequested {
			continue
		}
		view, getErr := s.tasks.cfg.Runtime.Get(context.Background(), item.ID)
		if getErr != nil {
			continue
		}
		s.syncTaskBudgetTracking(view)
	}
}

func (s *Service) stopTaskBudgetMonitor() {
	if s.tasks != nil && s.tasks.cfg.Runtime != nil {
		s.tasks.cfg.Runtime.SetTerminalObserver(nil)
	}
	if s.taskBudgetMonitor != nil {
		s.taskBudgetMonitor.stop()
	}
}

// onTaskTerminal 统一响应任务终态：立即停止预算追踪，并在可写工作空间内同步编码目标簿。
func (s *Service) onTaskTerminal(view taskruntime.TaskView) {
	if s.taskBudgetMonitor != nil {
		s.taskBudgetMonitor.untrack(view.ID)
	}
	if !s.workspaceIdentity().ReadOnly {
		s.onCodingTaskTerminal(view)
	}
}

func (s *Service) shouldTrackTaskBudget(view taskruntime.TaskView) bool {
	if s == nil || s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return false
	}
	if !s.taskBelongsToWorkspace(view) {
		return false
	}
	if view.ActiveRun == nil || !view.Stage.Active() {
		return false
	}
	if view.Stage == taskruntime.StageCancelRequested ||
		view.Stage == taskruntime.StagePauseRequested ||
		view.Stage == taskruntime.StageReconciling {
		return false
	}
	if view.Budget == nil {
		return false
	}
	if pol := activePolicyForView(view); pol != nil && pol.Enabled && pol.HasLimits() {
		return true
	}
	if view.Budget.NextPolicy != nil && view.Budget.NextPolicy.Enabled && view.Budget.NextPolicy.HasLimits() {
		return true
	}
	return false
}

func (s *Service) syncTaskBudgetTracking(view taskruntime.TaskView) {
	if s == nil || s.taskBudgetMonitor == nil || view.ID == "" {
		return
	}
	if s.shouldTrackTaskBudget(view) {
		s.taskBudgetMonitor.track(view.ID)
	} else {
		s.taskBudgetMonitor.untrack(view.ID)
	}
}

func (s *Service) trackedBudgetTasks() []string {
	if s == nil || s.taskBudgetMonitor == nil {
		return nil
	}
	return s.taskBudgetMonitor.snapshotTracked()
}

func (s *Service) budgetMonitorCheckCount() int64 {
	if s == nil || s.taskBudgetMonitor == nil {
		return 0
	}
	return s.taskBudgetMonitor.checks.Load()
}

func (s *Service) budgetMonitorTaskCheckCount(taskID string) int64 {
	if s == nil || s.taskBudgetMonitor == nil {
		return 0
	}
	s.taskBudgetMonitor.mu.Lock()
	defer s.taskBudgetMonitor.mu.Unlock()
	return s.taskBudgetMonitor.taskChecks[taskID]
}

// --- 策略转换与发起前继承 ---

func taskBudgetPolicyFromProtocol(p uiprotocol.TaskBudgetPolicy) (runmodel.BudgetPolicy, *uiprotocol.Problem) {
	scope := runmodel.BudgetBindScope(strings.TrimSpace(p.Scope))
	if scope != "" && !scope.Known() {
		return runmodel.BudgetPolicy{}, taskInvalid("预算绑定范围仅支持 task、run 或 next_step。")
	}
	if p.CallTimeoutMs < 0 || p.IdleTimeoutMs < 0 || p.MaxCumulativeMs < 0 {
		return runmodel.BudgetPolicy{}, taskInvalid("预算时间阈值不能为负数。")
	}
	if p.CallTimeoutMs > maxTaskBudgetDurationMs || p.IdleTimeoutMs > maxTaskBudgetDurationMs || p.MaxCumulativeMs > maxTaskBudgetDurationMs {
		return runmodel.BudgetPolicy{}, problem(uiprotocol.CodeBudgetExceeded, "预算时间阈值超出支持范围。", false)
	}
	var deadline *time.Time
	if rawDL := strings.TrimSpace(p.Deadline); rawDL != "" {
		parsed, err := time.Parse(time.RFC3339Nano, rawDL)
		if err != nil || parsed.IsZero() {
			return runmodel.BudgetPolicy{}, taskInvalid("deadline 必须为有效的 RFC3339 时间。")
		}
		utc := parsed.UTC()
		deadline = &utc
	}
	out := runmodel.BudgetPolicy{
		Enabled:                 p.Enabled,
		Scope:                   scope,
		CostEnabled:             p.CostEnabled,
		Currency:                strings.TrimSpace(p.Currency),
		CostLimitMicros:         p.CostLimitMicros,
		CallTimeout:             time.Duration(p.CallTimeoutMs) * time.Millisecond,
		IdleTimeout:             time.Duration(p.IdleTimeoutMs) * time.Millisecond,
		MaxCumulative:           time.Duration(p.MaxCumulativeMs) * time.Millisecond,
		Deadline:                deadline,
		StopInFlightOnTimeLimit: p.StopInFlightOnTimeLimit,
	}
	if err := out.Validate(); err != nil {
		return runmodel.BudgetPolicy{}, taskInvalid("预算策略参数不合法：仅支持 USD/CNY、非负金额与非负时长，开启费用提醒时必须指定币种。")
	}
	return out, nil
}

func taskBudgetPolicyToProtocol(p *runmodel.BudgetPolicy) *uiprotocol.TaskBudgetPolicy {
	if p == nil {
		return nil
	}
	out := &uiprotocol.TaskBudgetPolicy{
		Enabled:                 p.Enabled,
		Scope:                   string(p.Scope),
		CostEnabled:             p.CostEnabled,
		Currency:                p.Currency,
		CostLimitMicros:         p.CostLimitMicros,
		CallTimeoutMs:           durationMs(p.CallTimeout),
		IdleTimeoutMs:           durationMs(p.IdleTimeout),
		MaxCumulativeMs:         durationMs(p.MaxCumulative),
		StopInFlightOnTimeLimit: p.StopInFlightOnTimeLimit,
	}
	if p.Deadline != nil && !p.Deadline.IsZero() {
		out.Deadline = stamp(p.Deadline.UTC())
	}
	return out
}

func policyFromTaskBudgetPrefs(prefs uiprotocol.TaskBudgetPrefs) *runmodel.BudgetPolicy {
	if !prefs.Enabled {
		return nil
	}
	limit := int64(0)
	if prefs.SmallAmountExempt {
		limit = prefs.SmallAmountLimitMicros
	}
	return &runmodel.BudgetPolicy{
		Enabled:                 true,
		Scope:                   runmodel.BudgetBindTask,
		CostEnabled:             prefs.CostEnabled,
		Currency:                prefs.Currency,
		CostLimitMicros:         limit,
		CallTimeout:             time.Duration(prefs.CallTimeoutMs) * time.Millisecond,
		IdleTimeout:             time.Duration(prefs.IdleTimeoutMs) * time.Millisecond,
		MaxCumulative:           time.Duration(prefs.MaxCumulativeMs) * time.Millisecond,
		StopInFlightOnTimeLimit: prefs.StopInFlightOnTimeLimit,
	}
}

func (s *Service) resolveStartBudgetPolicy(ctx context.Context, override *uiprotocol.TaskBudgetPolicy) (*runmodel.BudgetPolicy, *uiprotocol.Problem) {
	if override != nil {
		pol, prob := taskBudgetPolicyFromProtocol(*override)
		if prob != nil {
			return nil, prob
		}
		return &pol, nil
	}
	if s.taskBudgetPrefs == nil {
		return nil, nil
	}
	prefs, prob := s.taskBudgetPrefs.Get(ctx)
	if prob != nil {
		return nil, prob
	}
	return policyFromTaskBudgetPrefs(prefs), nil
}

// --- 归属校验与投影 ---

func taskCanonicalGoalID(view taskruntime.TaskView) string {
	if view.CodingSOP != nil && strings.TrimSpace(view.CodingSOP.GoalID) != "" {
		return strings.TrimSpace(view.CodingSOP.GoalID)
	}
	if g := strings.TrimSpace(view.GoalID); g != "" {
		return g
	}
	return view.ID
}

func (s *Service) validateTaskBudgetOwnership(
	view taskruntime.TaskView,
	expectedWorkspaceID, expectedWorkspaceRef, expectedGoalID string,
) (*TaskWorkspace, string, *uiprotocol.Problem) {
	if expWSID := strings.TrimSpace(expectedWorkspaceID); expWSID != "" && s.workspaceIdentity().WorkspaceID != expWSID {
		return nil, "", problem(uiprotocol.CodeAccessDenied, "当前工作空间身份与 expected_workspace_id 不一致，拒绝跨工作空间操作。", false)
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	if ws == nil {
		return nil, "", problem(uiprotocol.CodeAccessDenied, "任务不属于当前授权工作区，拒绝访问或修改预算。", false)
	}
	if expWSRef := strings.TrimSpace(expectedWorkspaceRef); expWSRef != "" && ws.Ref != expWSRef {
		return nil, "", problem(uiprotocol.CodeAccessDenied, "任务所属工程与 expected_workspace_ref 不一致，拒绝跨工程操作。", false)
	}
	goalID := taskCanonicalGoalID(view)
	if expGoal := strings.TrimSpace(expectedGoalID); expGoal != "" && goalID != expGoal {
		return nil, "", problem(uiprotocol.CodeAccessDenied, "任务所属目标与 expected_goal_id 不一致，拒绝跨目标操作。", false)
	}
	return ws, goalID, nil
}

func activePolicyForView(view taskruntime.TaskView) *runmodel.BudgetPolicy {
	if view.Budget == nil || view.Budget.Policy == nil {
		return nil
	}
	if view.Budget.PolicyScope == runmodel.BudgetBindRun {
		if view.ActiveRun == nil || view.ActiveRun.Run != view.Budget.BoundRun {
			return nil
		}
	}
	return view.Budget.Policy
}

func taskBudgetPriorityAction(stage taskruntime.Stage) string {
	switch stage {
	case taskruntime.StageReconciling:
		return uiprotocol.TaskBudgetPriorityReconcile
	case taskruntime.StageCancelRequested:
		return uiprotocol.TaskBudgetPriorityStopPending
	case taskruntime.StagePauseRequested:
		return uiprotocol.TaskBudgetPriorityPausePending
	default:
		return uiprotocol.TaskBudgetPriorityNone
	}
}

func computeTaskBudgetAllowedScopes(view taskruntime.TaskView, bv taskruntime.BudgetView) []string {
	if taskBudgetPriorityAction(view.Stage) != uiprotocol.TaskBudgetPriorityNone {
		return nil
	}
	if bv.PendingAlert != nil {
		return []string{uiprotocol.TaskBudgetScopeNextStep}
	}
	if view.ActiveRun != nil && view.Stage.Active() {
		return []string{uiprotocol.TaskBudgetScopeTask, uiprotocol.TaskBudgetScopeRun, uiprotocol.TaskBudgetScopeNextStep}
	}
	return []string{uiprotocol.TaskBudgetScopeTask, uiprotocol.TaskBudgetScopeNextStep}
}

func computeTaskBudgetAllowedActions(view taskruntime.TaskView, bv taskruntime.BudgetView, checkpointPause bool) []string {
	if taskBudgetPriorityAction(view.Stage) != uiprotocol.TaskBudgetPriorityNone {
		return nil
	}
	if view.ActiveRun == nil || !view.Stage.Active() || bv.PendingAlert == nil {
		return nil
	}
	actions := []string{
		uiprotocol.TaskBudgetActionContinue,
		uiprotocol.TaskBudgetActionExtend,
	}
	if checkpointPause && (view.Stage == taskruntime.StageStarting || view.Stage == taskruntime.StageRunning ||
		view.Stage == taskruntime.StageFreezing || view.Stage == taskruntime.StageVerifying) {
		actions = append(actions, uiprotocol.TaskBudgetActionPause)
	}
	actions = append(actions, uiprotocol.TaskBudgetActionStop)
	return actions
}

func preStartAllowedActions(checkpointPause bool) []string {
	actions := []string{
		uiprotocol.TaskBudgetActionContinue,
		uiprotocol.TaskBudgetActionExtend,
	}
	if checkpointPause {
		actions = append(actions, uiprotocol.TaskBudgetActionPause)
	}
	actions = append(actions, uiprotocol.TaskBudgetActionStop)
	return actions
}

// projectTaskBudget 将当前授权工作区内任务的 TaskView.Budget 投影为 ui.tasks.get / 命令回执的兼容可选字段。
// 未登记工作区或未配置任务预算策略时返回 nil；所有文本严格沿用 tasks_usage.go 脱敏规则。
func (s *Service) projectTaskBudget(ctx context.Context, view taskruntime.TaskView) *uiprotocol.TaskBudgetOut {
	if s == nil || s.tasks == nil || s.tasks.cfg.Runtime == nil || view.Budget == nil {
		return nil
	}
	if s.tasks.workspaceForRoot(view.SourceRoot) == nil {
		return nil
	}
	return s.projectTaskBudgetView(view, *view.Budget)
}

func (s *Service) projectTaskBudgetView(view taskruntime.TaskView, bv taskruntime.BudgetView) *uiprotocol.TaskBudgetOut {
	sourceRoot := view.SourceRoot
	wsRoot := s.cfg.Workspace
	caps := s.tasks.capabilities()
	allowedScopes := computeTaskBudgetAllowedScopes(view, bv)
	allowedActions := computeTaskBudgetAllowedActions(view, bv, caps.CheckpointPause)

	out := &uiprotocol.TaskBudgetOut{
		ReferenceOnly:    true,
		AutoCharge:       false,
		PolicyRevision:   bv.PolicyRevision,
		Policy:           taskBudgetPolicyToProtocol(bv.Policy),
		PolicyScope:      string(bv.PolicyScope),
		BoundRun:         string(bv.BoundRun),
		PolicySetAt:      stamp(bv.PolicySetAt),
		NextPolicy:       taskBudgetPolicyToProtocol(bv.NextPolicy),
		NextPolicySetAt:  stamp(bv.NextPolicySetAt),
		LastProgressAt:   stamp(bv.LastProgressAt),
		IdleElapsedMs:    durationMs(bv.IdleElapsed),
		CallElapsedMs:    durationMs(bv.CallElapsed),
		CumulativeWallMs: durationMs(bv.CumulativeWall),
		WaitingUser:      bv.WaitingUser,
		PriorityAction:   taskBudgetPriorityAction(view.Stage),
		AllowedScopes:    allowedScopes,
		AllowedActions:   allowedActions,
	}
	if bv.PendingAlert != nil {
		pa := projectTaskBudgetAlert(*bv.PendingAlert, view.Revision, allowedActions, sourceRoot, wsRoot)
		out.PendingAlert = &pa
	}
	history := bv.AlertHistory
	if len(history) > maxTaskBudgetAlertHistory {
		out.AlertHistoryOmitted = len(history) - maxTaskBudgetAlertHistory
		history = history[out.AlertHistoryOmitted:]
	}
	if len(history) > 0 {
		out.AlertHistory = make([]uiprotocol.TaskBudgetAlertOut, 0, len(history))
		for _, h := range history {
			out.AlertHistory = append(out.AlertHistory, projectTaskBudgetAlert(h, 0, nil, sourceRoot, wsRoot))
		}
	}
	return out
}

func projectTaskBudgetAlert(
	a taskruntime.BudgetAlertView,
	taskRev uint64,
	allowedActions []string,
	sourceRoot, wsRoot string,
) uiprotocol.TaskBudgetAlertOut {
	triggers := make([]uiprotocol.TaskBudgetTriggerOut, 0, len(a.Triggers))
	for _, tr := range a.Triggers {
		triggers = append(triggers, uiprotocol.TaskBudgetTriggerOut{
			Kind:     string(tr.Kind),
			Category: string(tr.Category),
			Summary:  sanitizeUsageText(tr.Summary, sourceRoot, wsRoot),
		})
	}
	byCur, _, _, _, _ := projectUsageCurrencies(a.ByCurrency, sourceRoot, wsRoot)
	foreignCur, _, _, _, _ := projectUsageCurrencies(a.ForeignCurrencies, sourceRoot, wsRoot)

	var unkIDs []string
	if len(a.UnknownAttemptIDs) > 0 {
		unkIDs = make([]string, 0, min(len(a.UnknownAttemptIDs), maxTaskUsageAttempts))
		for _, id := range a.UnknownAttemptIDs {
			if clean := sanitizeUsageText(id, sourceRoot, wsRoot); clean != "" && len(unkIDs) < maxTaskUsageAttempts {
				unkIDs = append(unkIDs, clean)
			}
		}
	}
	var unkReasons []string
	if len(a.UnknownReasons) > 0 {
		seen := make(map[string]struct{}, len(a.UnknownReasons))
		for _, r := range a.UnknownReasons {
			clean := sanitizeUsageText(r, sourceRoot, wsRoot)
			if clean == "" {
				continue
			}
			if _, ok := seen[clean]; ok {
				continue
			}
			seen[clean] = struct{}{}
			if len(unkReasons) < maxTaskUsageReasons {
				unkReasons = append(unkReasons, clean)
			}
		}
		sort.Strings(unkReasons)
	}

	out := uiprotocol.TaskBudgetAlertOut{
		ID:                a.ID,
		Run:               string(a.Run),
		Step:              sanitizeUsageText(a.Step, sourceRoot, wsRoot),
		GrantEpoch:        a.GrantEpoch,
		PolicyRevision:    a.PolicyRevision,
		TaskRevision:      taskRev,
		Status:            string(a.Status),
		Blocking:          a.Blocking,
		Triggers:          triggers,
		ByCurrency:        byCur,
		ForeignCurrencies: foreignCur,
		UnknownAttemptIDs: unkIDs,
		UnknownReasons:    unkReasons,
		CumulativeWallMs:  durationMs(a.CumulativeWall),
		IdleElapsedMs:     durationMs(a.IdleElapsed),
		CallElapsedMs:     durationMs(a.CallElapsed),
		CreatedAt:         stamp(a.CreatedAt),
		UpdatedAt:         stamp(a.UpdatedAt),
		ResolvedAction:    string(a.ResolvedAction),
		ResolvedReason:    sanitizeUsageText(a.ResolvedReason, sourceRoot, wsRoot),
		AllowedActions:    slices.Clone(allowedActions),
	}
	if a.ResolvedAt != nil && !a.ResolvedAt.IsZero() {
		out.ResolvedAt = stamp(*a.ResolvedAt)
	}
	return out
}

func (s *Service) currentPricingProjection(ctx context.Context) (*uiprotocol.TaskUsagePriceOut, string, *uiprotocol.Problem) {
	if s.budget == nil || s.budget.store == nil {
		return nil, "", nil
	}
	s.budget.mu.Lock()
	settings, err := s.budget.store.Get(ctx)
	now := s.budget.now()
	s.budget.mu.Unlock()
	if err != nil {
		return nil, "", budgetProblem(ctx, err)
	}
	resolved, err := ResolveTaskUsagePricing(settings, now)
	if err != nil {
		return nil, "", budgetProblem(ctx, err)
	}
	pricingModel := sanitizeUsageText(resolved.Model, "", s.cfg.Workspace)
	if isZeroPriceRevision(resolved.Price) {
		return nil, pricingModel, nil
	}
	priceOut := &uiprotocol.TaskUsagePriceOut{
		ID:          sanitizeUsageText(resolved.Price.ID, "", s.cfg.Workspace),
		Currency:    resolved.Price.Currency,
		InputRate:   resolved.Price.InputRate,
		OutputRate:  resolved.Price.OutputRate,
		Source:      sanitizeUsageText(resolved.Price.Source, "", s.cfg.Workspace),
		EffectiveAt: stamp(resolved.Price.EffectiveAt),
		Known:       resolved.Price.Known(),
	}
	return priceOut, pricingModel, nil
}

func (s *Service) enrichTaskDetail(ctx context.Context, view taskruntime.TaskView, includeUsage bool) uiprotocol.TaskDetailOut {
	out := s.tasks.detail(view)
	if responseViewOf(ctx) != viewLegacy {
		if includeUsage {
			out.Usage = s.projectTaskUsage(ctx, view)
		}
		out.Budget = s.projectTaskBudget(ctx, view)
		out.Steer = s.projectTaskSteer(view)
	}
	return taskDetailForView(ctx, out)
}

// --- RPC 处理函数 ---

func (s *Service) taskBudgetPrefsGet(ctx context.Context, _ uiprotocol.TaskBudgetPrefsGetArgs) (uiprotocol.TaskBudgetPrefsOut, *uiprotocol.Problem) {
	prefs, prob := s.taskBudgetPrefs.Get(ctx)
	if prob != nil {
		return uiprotocol.TaskBudgetPrefsOut{}, prob
	}
	priceOut, pricingModel, prob := s.currentPricingProjection(ctx)
	if prob != nil {
		return uiprotocol.TaskBudgetPrefsOut{}, prob
	}
	return uiprotocol.TaskBudgetPrefsOut{
		ReferenceOnly:          true,
		AutoCharge:             false,
		SeparateFromSingleTurn: true,
		Prefs:                  prefs,
		Pricing:                priceOut,
		PricingModel:           pricingModel,
		Gaps:                   collectPrefsGaps(prefs, priceOut, s.tasks.capabilities().CheckpointPause),
	}, nil
}

func (s *Service) taskBudgetPrefsSet(ctx context.Context, args uiprotocol.TaskBudgetPrefsSetArgs) (uiprotocol.TaskBudgetPrefsOut, *uiprotocol.Problem) {
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.TaskBudgetPrefsOut{}, prob
	}
	prefs, prob := s.taskBudgetPrefs.Update(ctx, args.Prefs)
	if prob != nil {
		return uiprotocol.TaskBudgetPrefsOut{}, prob
	}
	priceOut, pricingModel, prob := s.currentPricingProjection(ctx)
	if prob != nil {
		return uiprotocol.TaskBudgetPrefsOut{}, prob
	}
	return uiprotocol.TaskBudgetPrefsOut{
		ReferenceOnly:          true,
		AutoCharge:             false,
		SeparateFromSingleTurn: true,
		Prefs:                  prefs,
		Pricing:                priceOut,
		PricingModel:           pricingModel,
		Gaps:                   collectPrefsGaps(prefs, priceOut, s.tasks.capabilities().CheckpointPause),
	}, nil
}

func (s *Service) taskBudgetGet(ctx context.Context, args uiprotocol.TaskBudgetGetArgs) (uiprotocol.TaskBudgetGetOut, *uiprotocol.Problem) {
	if strings.TrimSpace(args.TaskID) != "" {
		if strings.TrimSpace(args.ProfileRef) != "" || strings.TrimSpace(args.WorkspaceRef) != "" ||
			strings.TrimSpace(args.VerifierRef) != "" || strings.TrimSpace(args.GoalID) != "" || args.PolicyOverride != nil {
			return uiprotocol.TaskBudgetGetOut{}, taskInvalid("查询已有任务预算时不能同时提供发起前预览参数（profile_ref/workspace_ref/verifier_ref/goal_id/policy_override）。")
		}
		if prob := s.tasks.require(); prob != nil {
			return uiprotocol.TaskBudgetGetOut{}, prob
		}
		view, prob := s.tasks.loadTask(ctx, args.TaskID)
		if prob != nil {
			return uiprotocol.TaskBudgetGetOut{}, prob
		}
		ws, goalID, prob := s.validateTaskBudgetOwnership(view, args.ExpectedWorkspaceID, args.ExpectedWorkspaceRef, args.ExpectedGoalID)
		if prob != nil {
			return uiprotocol.TaskBudgetGetOut{}, prob
		}
		return s.buildTaskBudgetGetOutForTask(ctx, ws, goalID, view)
	}
	return s.buildTaskBudgetGetOutPreStart(ctx, args)
}

func (s *Service) taskBudgetCheck(ctx context.Context, args uiprotocol.TaskBudgetCheckArgs) (uiprotocol.TaskBudgetGetOut, *uiprotocol.Problem) {
	if prob := s.tasks.require(); prob != nil {
		return uiprotocol.TaskBudgetGetOut{}, prob
	}
	view, prob := s.tasks.loadTask(ctx, args.TaskID)
	if prob != nil {
		return uiprotocol.TaskBudgetGetOut{}, prob
	}
	ws, goalID, prob := s.validateTaskBudgetOwnership(view, args.ExpectedWorkspaceID, args.ExpectedWorkspaceRef, args.ExpectedGoalID)
	if prob != nil {
		return uiprotocol.TaskBudgetGetOut{}, prob
	}
	checked, err := s.tasks.cfg.Runtime.CheckBudget(ctx, args.TaskID)
	if err != nil {
		return uiprotocol.TaskBudgetGetOut{}, taskProblem(err)
	}
	s.syncTaskBudgetTracking(checked)
	return s.buildTaskBudgetGetOutForTask(ctx, ws, goalID, checked)
}

func (s *Service) taskBudgetPolicy(ctx context.Context, args uiprotocol.TaskBudgetPolicyArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	if prob := s.tasks.require(); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if prob := validTaskCommand(args.CommandID, args.TaskID); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if args.ExpectedRevision == 0 {
		return uiprotocol.TaskDetailOut{}, taskInvalid("expected_revision 必填。")
	}
	bind := runmodel.BudgetBindScope(strings.TrimSpace(args.Bind))
	if bind != "" && !bind.Known() {
		return uiprotocol.TaskDetailOut{}, taskInvalid("bind 仅支持 task、run 或 next_step。")
	}
	pol, prob := taskBudgetPolicyFromProtocol(args.Policy)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	effectiveBind := bind
	if effectiveBind == "" {
		if pol.Scope != "" {
			effectiveBind = pol.Scope
		} else {
			effectiveBind = runmodel.BudgetBindTask
		}
	}
	targetRun := strings.TrimSpace(args.TargetRun)
	if effectiveBind == runmodel.BudgetBindRun && targetRun == "" {
		return uiprotocol.TaskDetailOut{}, taskInvalid("bind 为 run 时必须指定 target_run。")
	}
	if targetRun != "" && !taskBudgetRunIDPattern.MatchString(targetRun) {
		return uiprotocol.TaskDetailOut{}, taskInvalid("target_run 不合法。")
	}

	view, prob := s.tasks.loadTask(ctx, args.TaskID)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if _, _, prob := s.validateTaskBudgetOwnership(view, args.ExpectedWorkspaceID, args.ExpectedWorkspaceRef, args.ExpectedGoalID); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}

	updated, err := s.tasks.cfg.Runtime.UpdateBudgetPolicy(ctx, args.CommandID, args.TaskID, args.ExpectedRevision, taskruntime.BudgetPolicyUpdate{
		Bind:      effectiveBind,
		TargetRun: runmodel.RunID(targetRun),
		Policy:    pol,
	})
	if err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	}
	s.syncTaskBudgetTracking(updated)
	return s.enrichTaskDetail(ctx, updated, true), nil
}

func (s *Service) taskBudgetResolve(ctx context.Context, args uiprotocol.TaskBudgetResolveArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	if prob := s.tasks.require(); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if prob := validTaskCommand(args.CommandID, args.TaskID); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if args.ExpectedRevision == 0 {
		return uiprotocol.TaskDetailOut{}, taskInvalid("expected_revision 必填。")
	}
	if !taskBudgetAlertIDPattern.MatchString(args.AlertID) {
		return uiprotocol.TaskDetailOut{}, taskInvalid("alert_id 不合法，必须为待处理预算告警编号（ba-...），不得借用业务 Permission 入口。")
	}
	runID := strings.TrimSpace(args.Run)
	if runID == "" || !taskBudgetRunIDPattern.MatchString(runID) {
		return uiprotocol.TaskDetailOut{}, taskInvalid("run 必填且必须为有效运行编号，用于严格绑定预算告警回执。")
	}
	if args.GrantEpoch == 0 {
		return uiprotocol.TaskDetailOut{}, taskInvalid("grant_epoch 必填，用于严格绑定预算告警回执。")
	}
	if args.PolicyRevision == 0 {
		return uiprotocol.TaskDetailOut{}, taskInvalid("policy_revision 必填，用于严格绑定预算告警回执。")
	}
	action := runmodel.BudgetAction(strings.TrimSpace(args.Action))
	if !action.Known() {
		return uiprotocol.TaskDetailOut{}, taskInvalid("action 仅支持 continue、extend、pause 或 stop。")
	}
	var extendPol *runmodel.BudgetPolicy
	if action == runmodel.BudgetActionExtend {
		if args.Policy == nil {
			return uiprotocol.TaskDetailOut{}, taskInvalid("extend 决定必须提供新的预算策略 policy。")
		}
		converted, prob := taskBudgetPolicyFromProtocol(*args.Policy)
		if prob != nil {
			return uiprotocol.TaskDetailOut{}, prob
		}
		extendPol = &converted
	} else if args.Policy != nil {
		return uiprotocol.TaskDetailOut{}, taskInvalid("只有 extend 决定允许携带 policy。")
	}
	// 停止是收缩性优先安全操作，不因旧实例标识而被拦截；继续、续额与暂停必须匹配当前后台实例。
	if action != runmodel.BudgetActionStop {
		if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
			return uiprotocol.TaskDetailOut{}, prob
		}
	}

	view, prob := s.tasks.loadTask(ctx, args.TaskID)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if _, _, prob := s.validateTaskBudgetOwnership(view, args.ExpectedWorkspaceID, args.ExpectedWorkspaceRef, args.ExpectedGoalID); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}

	// 绑定目标板的编码任务在放行继续/续额前实时核验目标是否仍有效；
	// 仅在修订与当前待处理告警匹配时检查，避免拦截同 command_id 的失联幂等重放。
	if isBoundCodingTask(view) &&
		(action == runmodel.BudgetActionContinue || action == runmodel.BudgetActionExtend) &&
		view.Revision == args.ExpectedRevision &&
		view.Budget != nil && view.Budget.PendingAlert != nil && view.Budget.PendingAlert.ID == args.AlertID {
		unlock := lockCodingGoal(s.boardWorkspaceID() + ":" + strings.TrimSpace(view.CodingSOP.GoalID))
		defer unlock()
		if prob := s.validateBoundCodingGoalActive(ctx, view); prob != nil {
			return uiprotocol.TaskDetailOut{}, prob
		}
	}

	updated, err := s.tasks.cfg.Runtime.ResolveBudgetAlert(ctx, args.CommandID, args.TaskID, args.ExpectedRevision, taskruntime.BudgetDecision{
		AlertID:        args.AlertID,
		Run:            runmodel.RunID(runID),
		GrantEpoch:     args.GrantEpoch,
		PolicyRevision: args.PolicyRevision,
		Action:         action,
		Policy:         extendPol,
	})
	if err != nil {
		return uiprotocol.TaskDetailOut{}, taskProblem(err)
	}
	s.syncTaskBudgetTracking(updated)
	return s.enrichTaskDetail(ctx, updated, true), nil
}

// --- 完整查询输出构造 ---

func (s *Service) buildTaskBudgetGetOutForTask(
	ctx context.Context,
	ws *TaskWorkspace,
	goalID string,
	view taskruntime.TaskView,
) (uiprotocol.TaskBudgetGetOut, *uiprotocol.Problem) {
	rt := s.tasks.cfg.Runtime
	bv, err := rt.Budget(ctx, view.ID)
	if err != nil {
		return uiprotocol.TaskBudgetGetOut{}, taskProblem(err)
	}
	usage := s.projectTaskUsage(ctx, view)
	prefs, prob := s.taskBudgetPrefs.Get(ctx)
	if prob != nil {
		return uiprotocol.TaskBudgetGetOut{}, prob
	}
	priceOut, pricingModel, prob := s.currentPricingProjection(ctx)
	if prob != nil {
		return uiprotocol.TaskBudgetGetOut{}, prob
	}
	budgetOut := s.projectTaskBudgetView(view, bv)
	// 若任务尚未写入 budgetState，墙钟时长优先采用已核实的 Usage 墙钟。
	if budgetOut.CumulativeWallMs == 0 && usage != nil && usage.WallClockMs > 0 {
		budgetOut.CumulativeWallMs = usage.WallClockMs
	}

	effective := taskBudgetPolicyToProtocol(activePolicyForView(view))
	policySource := uiprotocol.TaskBudgetPolicySourceNone
	if effective != nil {
		switch bv.PolicyScope {
		case runmodel.BudgetBindRun:
			policySource = uiprotocol.TaskBudgetPolicySourceRun
		default:
			policySource = uiprotocol.TaskBudgetPolicySourceTask
		}
	}

	modelOut, effectivePrice := s.projectTaskBudgetModelForTask(view, usage, priceOut, pricingModel)
	refs := s.projectTaskBudgetRefsForTask(ws, goalID, view)
	events := s.projectTaskBudgetEvents(ctx, view)
	gaps := collectTaskBudgetGapsForTask(view, bv, budgetOut, usage, modelOut, effectivePrice, s.tasks.capabilities().CheckpointPause, s.cfg.Workspace)

	var goalUsage *uiprotocol.TaskGoalUsageOut
	if usage != nil {
		goalUsage = usage.Goal
	}
	return uiprotocol.TaskBudgetGetOut{
		Mode:                   uiprotocol.TaskBudgetQueryModeTask,
		ReferenceOnly:          true,
		AutoCharge:             false,
		SeparateFromSingleTurn: true,
		TaskID:                 view.ID,
		Revision:               view.Revision,
		Stage:                  string(view.Stage),
		GrantEpoch:             view.GrantEpoch,
		PolicySource:           policySource,
		EffectivePolicy:        effective,
		Budget:                 budgetOut,
		Usage:                  usage,
		GoalUsage:              goalUsage,
		Model:                  modelOut,
		Refs:                   refs,
		Pricing:                effectivePrice,
		GlobalPrefs:            prefs,
		PriorityAction:         budgetOut.PriorityAction,
		AllowedScopes:          budgetOut.AllowedScopes,
		AllowedActions:         budgetOut.AllowedActions,
		Events:                 events,
		Gaps:                   gaps,
		Capabilities:           s.tasks.capabilities(),
	}, nil
}

func (s *Service) buildTaskBudgetGetOutPreStart(ctx context.Context, args uiprotocol.TaskBudgetGetArgs) (uiprotocol.TaskBudgetGetOut, *uiprotocol.Problem) {
	wsIdentity := s.workspaceIdentity()
	if expWSID := strings.TrimSpace(args.ExpectedWorkspaceID); expWSID != "" && wsIdentity.WorkspaceID != expWSID {
		return uiprotocol.TaskBudgetGetOut{}, problem(uiprotocol.CodeAccessDenied, "当前工作空间身份与 expected_workspace_id 不一致，拒绝跨工作空间查询。", false)
	}
	wsRef := strings.TrimSpace(args.WorkspaceRef)
	expWSRef := strings.TrimSpace(args.ExpectedWorkspaceRef)
	if wsRef == "" && expWSRef != "" {
		wsRef = expWSRef
	}
	if expWSRef != "" && wsRef != expWSRef {
		return uiprotocol.TaskBudgetGetOut{}, problem(uiprotocol.CodeAccessDenied, "workspace_ref 与 expected_workspace_ref 不一致，拒绝跨工程查询。", false)
	}
	var ws *TaskWorkspace
	if wsRef != "" {
		ws = s.tasks.workspaces[wsRef]
		if ws == nil {
			return uiprotocol.TaskBudgetGetOut{}, taskInvalid("workspace_ref 未登记。")
		}
	}
	profRef := strings.TrimSpace(args.ProfileRef)
	var prof *TaskProfile
	if profRef != "" {
		prof = s.tasks.profiles[profRef]
		if prof == nil {
			return uiprotocol.TaskBudgetGetOut{}, taskInvalid("profile_ref 未登记。")
		}
	}
	verRef := strings.TrimSpace(args.VerifierRef)
	var ver *TaskVerifier
	if verRef != "" {
		ver = s.tasks.verifiers[verRef]
		if ver == nil {
			return uiprotocol.TaskBudgetGetOut{}, taskInvalid("verifier_ref 未登记。")
		}
		if ws != nil && !s.tasks.isBound(ws.Ref, ver.Ref) {
			return uiprotocol.TaskBudgetGetOut{}, taskInvalid("verifier_ref 未绑定到指定的 workspace_ref，拒绝错配组合。")
		}
	}
	goalID := strings.TrimSpace(args.GoalID)
	if expGoal := strings.TrimSpace(args.ExpectedGoalID); expGoal != "" {
		if goalID != "" && goalID != expGoal {
			return uiprotocol.TaskBudgetGetOut{}, problem(uiprotocol.CodeAccessDenied, "goal_id 与 expected_goal_id 不一致，拒绝跨目标查询。", false)
		}
		goalID = expGoal
	}

	prefs, prob := s.taskBudgetPrefs.Get(ctx)
	if prob != nil {
		return uiprotocol.TaskBudgetGetOut{}, prob
	}
	priceOut, pricingModel, prob := s.currentPricingProjection(ctx)
	if prob != nil {
		return uiprotocol.TaskBudgetGetOut{}, prob
	}

	var effectiveRunPol *runmodel.BudgetPolicy
	policySource := uiprotocol.TaskBudgetPolicySourceNone
	if args.PolicyOverride != nil {
		converted, convProb := taskBudgetPolicyFromProtocol(*args.PolicyOverride)
		if convProb != nil {
			return uiprotocol.TaskBudgetGetOut{}, convProb
		}
		effectiveRunPol = &converted
		policySource = uiprotocol.TaskBudgetPolicySourceOverride
	} else if inherited := policyFromTaskBudgetPrefs(prefs); inherited != nil {
		effectiveRunPol = inherited
		policySource = uiprotocol.TaskBudgetPolicySourceInheritedPrefs
	}

	caps := s.tasks.capabilities()
	allowedScopes := []string{uiprotocol.TaskBudgetScopeTask, uiprotocol.TaskBudgetScopeRun, uiprotocol.TaskBudgetScopeNextStep}
	allowedActions := preStartAllowedActions(caps.CheckpointPause)

	modelOut := uiprotocol.TaskBudgetModelOut{
		PricingModel: pricingModel,
	}
	if prof != nil {
		modelOut.ProfileRef = prof.Ref
		modelOut.ProfileLabel = sanitizeUsageText(prof.Label, "", s.cfg.Workspace)
		modelOut.ProfileDigest = prof.Runtime.Digest
		modelOut.Agent = sanitizeUsageText(prof.Agent, "", s.cfg.Workspace)
		modelOut.RequestedModel = sanitizeUsageText(prof.Model, "", s.cfg.Workspace)
		modelOut.ModelRef = sanitizeUsageText(prof.ModelRef, "", s.cfg.Workspace)
		modelOut.Available = prof.Available
		modelOut.UnavailableReason = sanitizeUsageText(prof.UnavailableReason, "", s.cfg.Workspace)
	}

	refs := uiprotocol.TaskBudgetRefsOut{
		WorkspaceID:    wsIdentity.WorkspaceID,
		GoalID:         sanitizeUsageText(goalID, "", s.cfg.Workspace),
		ConfigRevision: wsIdentity.ConfigRevision,
	}
	if ws != nil {
		refs.WorkspaceRef = ws.Ref
		refs.WorkspaceLabel = s.tasks.workspaceDisplayLabel(ws)
	}
	if ver != nil {
		refs.VerifierRef = ver.Ref
		refs.VerifierDigest = ver.Profile.Digest
	}

	var goalUsage *uiprotocol.TaskGoalUsageOut
	if goalID != "" && ws != nil && s.tasks.cfg.Runtime != nil {
		if gu, ok := s.scopedGoalUsageForWorkspace(ctx, ws, goalID); ok {
			goalUsage = projectGoalUsageView(gu, goalID, ws.Root, s.cfg.Workspace)
		}
	}

	effectiveProto := taskBudgetPolicyToProtocol(effectiveRunPol)
	var budgetOut *uiprotocol.TaskBudgetOut
	if effectiveProto != nil {
		budgetOut = &uiprotocol.TaskBudgetOut{
			ReferenceOnly:  true,
			AutoCharge:     false,
			Policy:         effectiveProto,
			PolicyScope:    effectiveProto.Scope,
			AllowedScopes:  allowedScopes,
			AllowedActions: allowedActions,
		}
	}
	gaps := collectPreStartBudgetGaps(prof, ws, ver, effectiveProto, priceOut, modelOut, goalUsage, caps)

	return uiprotocol.TaskBudgetGetOut{
		Mode:                   uiprotocol.TaskBudgetQueryModePreStart,
		ReferenceOnly:          true,
		AutoCharge:             false,
		SeparateFromSingleTurn: true,
		PolicySource:           policySource,
		EffectivePolicy:        effectiveProto,
		Budget:                 budgetOut,
		GoalUsage:              goalUsage,
		Model:                  modelOut,
		Refs:                   refs,
		Pricing:                priceOut,
		GlobalPrefs:            prefs,
		AllowedScopes:          allowedScopes,
		AllowedActions:         allowedActions,
		Gaps:                   gaps,
		Capabilities:           caps,
	}, nil
}

func (s *Service) scopedGoalUsageForWorkspace(ctx context.Context, ws *TaskWorkspace, goalID string) (taskruntime.GoalUsageView, bool) {
	rt := s.tasks.cfg.Runtime
	gu, err := rt.GoalUsage(ctx, goalID)
	if err != nil || len(gu.Tasks) == 0 {
		return taskruntime.GoalUsageView{}, false
	}
	allSame := true
	allowed := make([]taskruntime.UsageView, 0, len(gu.Tasks))
	for _, tid := range gu.Tasks {
		v, getErr := rt.Get(ctx, tid)
		if getErr != nil {
			allSame = false
			continue
		}
		otherWS := s.tasks.workspaceForRoot(v.SourceRoot)
		if otherWS == nil || otherWS.Ref != ws.Ref || taskCanonicalGoalID(v) != goalID {
			allSame = false
			continue
		}
		if v.Usage != nil {
			allowed = append(allowed, *v.Usage)
		} else if u, uErr := rt.Usage(ctx, tid); uErr == nil {
			allowed = append(allowed, u)
		}
	}
	if len(allowed) == 0 {
		return taskruntime.GoalUsageView{}, false
	}
	if allSame {
		return gu, true
	}
	return rebuildScopedGoalUsage(goalID, allowed), true
}

func (s *Service) projectTaskBudgetModelForTask(
	view taskruntime.TaskView,
	usage *uiprotocol.TaskUsageOut,
	fallbackPrice *uiprotocol.TaskUsagePriceOut,
	fallbackPricingModel string,
) (uiprotocol.TaskBudgetModelOut, *uiprotocol.TaskUsagePriceOut) {
	out := uiprotocol.TaskBudgetModelOut{
		PricingModel: fallbackPricingModel,
	}
	run := activeOrLastRun(view)
	if run != nil {
		out.ProfileRef = run.ProfileRef
		out.ProfileDigest = run.ProfileDigest
		if p := s.tasks.profiles[run.ProfileRef]; p != nil {
			out.ProfileLabel = sanitizeUsageText(p.Label, view.SourceRoot, s.cfg.Workspace)
			out.Agent = sanitizeUsageText(p.Agent, view.SourceRoot, s.cfg.Workspace)
			out.RequestedModel = sanitizeUsageText(p.Model, view.SourceRoot, s.cfg.Workspace)
			out.ModelRef = sanitizeUsageText(p.ModelRef, view.SourceRoot, s.cfg.Workspace)
			out.Available = p.Available
			out.UnavailableReason = sanitizeUsageText(p.UnavailableReason, view.SourceRoot, s.cfg.Workspace)
		}
	}
	effectivePrice := fallbackPrice
	if usage != nil && len(usage.Attempts) > 0 {
		latest := usage.Attempts[len(usage.Attempts)-1]
		if latest.Model.Provider != "" {
			out.Provider = latest.Model.Provider
		}
		if latest.Model.Requested != "" {
			out.RequestedModel = latest.Model.Requested
		}
		if latest.Model.Actual != "" {
			out.ActualModel = latest.Model.Actual
		}
		if latest.Model.Pricing != "" {
			out.PricingModel = latest.Model.Pricing
		}
		if latest.Price != nil {
			cp := *latest.Price
			effectivePrice = &cp
		}
	}
	return out, effectivePrice
}

func (s *Service) projectTaskBudgetRefsForTask(ws *TaskWorkspace, goalID string, view taskruntime.TaskView) uiprotocol.TaskBudgetRefsOut {
	wsIdentity := s.workspaceIdentity()
	refs := uiprotocol.TaskBudgetRefsOut{
		WorkspaceID:    wsIdentity.WorkspaceID,
		WorkspaceRef:   ws.Ref,
		WorkspaceLabel: s.tasks.workspaceDisplayLabel(ws),
		GoalID:         sanitizeUsageID(goalID, view.ID, view.SourceRoot, s.cfg.Workspace),
		TaskID:         view.ID,
		ConfigRevision: wsIdentity.ConfigRevision,
	}
	if view.ActiveRun != nil {
		refs.ActiveRun = string(view.ActiveRun.Run)
	}
	if view.LastRun != nil {
		refs.LastRun = string(view.LastRun.Run)
	}
	if run := activeOrLastRun(view); run != nil && run.VerifierDigest != "" {
		refs.VerifierDigest = run.VerifierDigest
		// 目标断言运行的摘要为绑定摘要；验收器归属按稳定的原登记摘要核对。
		registered := strings.TrimSpace(run.RegisteredVerifierDigest)
		if registered == "" {
			registered = strings.TrimSpace(run.VerifierDigest)
		}
		for _, vRef := range s.tasks.boundVerifiers[ws.Ref] {
			if ver := s.tasks.verifiers[vRef]; ver != nil && verifierRegisteredDigest(ver.Profile) == registered {
				refs.VerifierRef = vRef
				break
			}
		}
	}
	return refs
}

func (s *Service) projectTaskBudgetEvents(ctx context.Context, view taskruntime.TaskView) []uiprotocol.TaskEventOut {
	var filtered []uiprotocol.TaskEventOut
	var afterSeq uint64
	for {
		page, err := s.tasks.cfg.Runtime.EssentialEvents(ctx, view.ID, afterSeq, taskMaxEventPage)
		if err != nil || len(page.Events) == 0 {
			break
		}
		for _, e := range page.Events {
			switch e.Kind {
			case taskruntime.EventBudgetPolicyUpdated,
				taskruntime.EventBudgetAlert,
				taskruntime.EventBudgetResolved,
				taskruntime.EventStageChanged,
				taskruntime.EventRecovered,
				taskruntime.EventFailed:
				filtered = append(filtered, uiprotocol.TaskEventOut{
					Seq:   e.Seq,
					Run:   string(e.Run),
					Epoch: e.Epoch,
					Kind:  e.Kind,
					Text:  sanitizeUsageText(e.Text, view.SourceRoot, s.cfg.Workspace),
					At:    stamp(e.At),
				})
			}
		}
		if !page.HasMore || page.NextSeq <= afterSeq {
			break
		}
		afterSeq = page.NextSeq
	}
	if len(filtered) > maxTaskBudgetEvents {
		filtered = filtered[len(filtered)-maxTaskBudgetEvents:]
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func collectPrefsGaps(prefs uiprotocol.TaskBudgetPrefs, price *uiprotocol.TaskUsagePriceOut, checkpointPause bool) []string {
	var gaps []string
	if price == nil || !price.Known {
		gaps = append(gaps, "未配置参考计价模型或输入/输出单价，参考费用将标记为未知且不得按零价自动免提醒。")
	} else if prefs.CostEnabled && prefs.Currency != "" && price.Currency != "" && price.Currency != prefs.Currency {
		gaps = append(gaps, "当前参考单价币种（"+price.Currency+"）与受管任务预算偏好币种（"+prefs.Currency+"）不同，按原始币种分列且不自动换汇。")
	}
	if !checkpointPause {
		gaps = append(gaps, "当前后台未提供检查点暂停能力，预算提醒中不开放暂停选项。")
	}
	return gaps
}

func isTaskBudgetTimingActiveStage(stage taskruntime.Stage) bool {
	switch stage {
	case taskruntime.StageStarting, taskruntime.StageRunning, taskruntime.StageFreezing, taskruntime.StageVerifying:
		return true
	default:
		return false
	}
}

func collectTaskBudgetGapsForTask(
	view taskruntime.TaskView,
	bv taskruntime.BudgetView,
	budgetOut *uiprotocol.TaskBudgetOut,
	usage *uiprotocol.TaskUsageOut,
	model uiprotocol.TaskBudgetModelOut,
	price *uiprotocol.TaskUsagePriceOut,
	checkpointPause bool,
	wsRoot string,
) []string {
	var gaps []string
	if view.Stage == taskruntime.StageReconciling {
		gaps = append(gaps, "任务处于停止/恢复待对账状态，停止与对账优先，请先执行 ui.tasks.reconcile 核对原运行。")
	}
	if view.ActiveRun != nil && isTaskBudgetTimingActiveStage(view.Stage) {
		cleanPhase := sanitizeUsageText(bv.CallPhase, view.SourceRoot, wsRoot)
		switch bv.CallScope {
		case taskruntime.CallTimingScopeL2Call:
			if cleanPhase != "" {
				gaps = append(gaps, "当前在途单次调用计时粒度为受管 L2 调用阶段（"+cleanPhase+"），不倒推内部单次模型请求耗时。")
			} else {
				gaps = append(gaps, "当前在途单次调用计时粒度为受管 L2 调用阶段，不倒推内部单次模型请求耗时。")
			}
		case taskruntime.CallTimingScopeStep:
			if cleanPhase != "" {
				gaps = append(gaps, "当前在途单次调用计时粒度为步骤级别（"+cleanPhase+"），不代表单次模型请求耗时。")
			} else {
				gaps = append(gaps, "当前在途单次调用计时粒度为步骤级别，不代表单次模型请求耗时。")
			}
		default:
			if !bv.WaitingUser && bv.CallElapsed == 0 {
				gaps = append(gaps, "当前无在途受管调用或缺少可证明起点，单次调用已用时保持未知，不以累计耗时替代。")
			}
		}
	}
	if price == nil || !price.Known {
		gaps = append(gaps, "未配置参考计价模型或输入/输出单价，参考费用将标记为未知且不得按零价自动免提醒。")
	} else if budgetOut != nil && budgetOut.Policy != nil && budgetOut.Policy.Enabled && budgetOut.Policy.CostEnabled &&
		budgetOut.Policy.Currency != "" && price.Currency != "" && price.Currency != budgetOut.Policy.Currency {
		gaps = append(gaps, "当前参考单价币种（"+price.Currency+"）与任务预算策略币种（"+budgetOut.Policy.Currency+"）不同，按原始币种分列且不自动换汇。")
	}
	if model.ProfileRef != "" && !model.Available {
		gaps = append(gaps, "任务引用的执行档位未登记或当前不可用。")
	}
	if view.ActiveRun != nil && view.Stage.Active() && model.ActualModel == "" {
		gaps = append(gaps, "尚未收到执行器返回的实际模型回执，当前仅展示请求模型与档位引用。")
	}
	if model.PricingModel != "" {
		refModel := model.ActualModel
		if refModel == "" {
			refModel = model.RequestedModel
		}
		if refModel != "" && refModel != model.PricingModel {
			gaps = append(gaps, "计价参照模型与运行模型名称不同，参考金额仅按公开参考单价估算，不代表实际账单。")
		}
	}
	if usage != nil && (usage.Status == uiprotocol.TaskUsageStatusUnknown || usage.Status == uiprotocol.TaskUsageStatusPartial || usage.UnknownPhases > 0) {
		gaps = append(gaps, "存在未知用量或缺失回执的阶段，参考金额未包含未知项且不按零价补齐。")
	}
	if usage != nil && len(usage.ByCurrency) > 1 {
		gaps = append(gaps, "存在多种币种参考费用，按原始币种分列且不自动换汇。")
	}
	if !checkpointPause {
		gaps = append(gaps, "当前后台未提供检查点暂停能力，预算提醒中不开放暂停选项。")
	}
	return gaps
}

func collectPreStartBudgetGaps(
	prof *TaskProfile,
	ws *TaskWorkspace,
	ver *TaskVerifier,
	pol *uiprotocol.TaskBudgetPolicy,
	price *uiprotocol.TaskUsagePriceOut,
	model uiprotocol.TaskBudgetModelOut,
	goalUsage *uiprotocol.TaskGoalUsageOut,
	caps uiprotocol.TasksCapabilities,
) []string {
	var gaps []string
	if !caps.ExecutionAvailable {
		gaps = append(gaps, "当前后台未启动 L2 任务运行时，发起前仅可查看预算偏好与参考单价。")
	}
	if prof == nil {
		gaps = append(gaps, "尚未指定 profile_ref，无法核对执行档位与请求模型。")
	} else if !prof.Available {
		gaps = append(gaps, "所选执行档位当前不可用。")
	}
	if ws == nil {
		gaps = append(gaps, "尚未指定 workspace_ref，无法核对目标历史累计参考费用。")
	}
	if ver == nil && ws != nil {
		gaps = append(gaps, "尚未指定 verifier_ref。")
	}
	if price == nil || !price.Known {
		gaps = append(gaps, "未配置参考计价模型或输入/输出单价，开启费用提醒时未知费用不会按零价自动免提醒。")
	} else if pol != nil && pol.Enabled && pol.CostEnabled && pol.Currency != "" && price.Currency != "" && price.Currency != pol.Currency {
		gaps = append(gaps, "当前参考单价币种（"+price.Currency+"）与即将生效的预算策略币种（"+pol.Currency+"）不同，按原始币种分列且不自动换汇。")
	}
	if model.PricingModel != "" && model.RequestedModel != "" && model.PricingModel != model.RequestedModel {
		gaps = append(gaps, "计价参照模型与所选档位请求模型名称不同，参考金额仅作估算且不自动收费。")
	}
	if goalUsage != nil && (goalUsage.Status == uiprotocol.TaskUsageStatusUnknown || goalUsage.Status == uiprotocol.TaskUsageStatusPartial || goalUsage.UnknownPhases > 0) {
		gaps = append(gaps, "该目标已有历史任务存在未知用量，累计参考费用未包含未知项。")
	}
	if !caps.CheckpointPause {
		gaps = append(gaps, "当前后台未提供检查点暂停能力，任务触发预算提醒时将不提供暂停选项。")
	}
	return gaps
}
