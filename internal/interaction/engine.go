package interaction

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultProposalTTL   = 5 * time.Minute
	maxProposalTTL       = 30 * time.Minute
	defaultActionTimeout = 30 * time.Second
	maxActionTimeout     = 2 * time.Minute
	maxGrantTTL          = 24 * time.Hour
	defaultObserveWait   = 10 * time.Second
	defaultCancelWait    = 5 * time.Second
)

type activeExecution struct {
	mu              sync.Mutex
	claimID         string
	receiptID       string
	proposalID      string
	goalID          string
	grantID         string
	driverID        string
	deliveryID      string
	deliveryVersion int
	target          TargetRef
	driver          Driver
	cancelFn        context.CancelFunc
	stopRequested   bool
	stopConfirmed   bool
	revoked         bool
	stopReason      string
	canceling       int
	cancelDone      chan struct{}
	done            chan struct{}
}

func (a *activeExecution) beginCancel(reason string, revoked bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopRequested = true
	if revoked {
		a.revoked = true
	}
	if reason != "" && a.stopReason == "" {
		a.stopReason = SanitizeSummary(reason)
	}
	if a.canceling == 0 {
		a.cancelDone = make(chan struct{})
	}
	a.canceling++
}

func (a *activeExecution) endCancel() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.canceling > 0 {
		a.canceling--
		if a.canceling == 0 && a.cancelDone != nil {
			close(a.cancelDone)
		}
	}
}

func (a *activeExecution) waitCancelDone() {
	a.mu.Lock()
	ch := a.cancelDone
	active := a.canceling > 0
	a.mu.Unlock()
	if active && ch != nil {
		<-ch
	}
}

func (a *activeExecution) markStopConfirmed() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopConfirmed = true
}

func (a *activeExecution) state() (stopRequested, stopConfirmed, revoked bool, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopRequested, a.stopConfirmed, a.revoked, a.stopReason
}

func stopStateRank(s StopState) int {
	switch s {
	case StopStopped:
		return 2
	case StopRequested:
		return 1
	default:
		return 0
	}
}

// Engine 是 L3 统一受控动作引擎核心：管理驱动登记、目标隔离授权、提案冻结、
// 受信用户单次批准、领取前复核与持久化领取、受控驱动调用、停止边界与只读核对。
type Engine struct {
	rootDir              string
	store                *stateStore
	vault                *evidenceVault
	registry             *driverRegistry
	goalContexts         GoalContextProvider
	deliveryValidator    DeliveryValidator
	defaultProposalTTL   time.Duration
	maxProposalTTL       time.Duration
	defaultActionTimeout time.Duration
	maxActionTimeout     time.Duration
	nowFn                func() time.Time

	activeMu    sync.Mutex
	activeExecs map[string]*activeExecution
	closing     atomic.Bool

	totalProposals           atomic.Int64
	totalApproved            atomic.Int64
	totalRejected            atomic.Int64
	totalDispatched          atomic.Int64
	lastApprovalToDispatchMS atomic.Int64
	maxApprovalToDispatchMS  atomic.Int64
	dispatchesAfterStop      atomic.Int64
	blockedAfterStop         atomic.Int64
	duplicateExecutions      atomic.Int64
	duplicateClaimsBlocked   atomic.Int64
	duplicateReceiptsIgnored atomic.Int64
}

// Open 打开或初始化独立可持久化的受控动作引擎，并自动将上次进程重启遗留的在途动作
// 收敛为未知结果（ReceiptInterrupted + EffectUnknown），禁止自动重放。
func Open(cfg Config) (*Engine, error) {
	if strings.TrimSpace(cfg.RootDir) == "" {
		return nil, fmt.Errorf("%w: RootDir 不能为空", ErrInvalidInput)
	}
	absRoot, err := filepath.Abs(cfg.RootDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absRoot, 0o700); err != nil {
		return nil, fmt.Errorf("创建动作引擎根目录失败: %w", err)
	}
	vault, err := newEvidenceVault(absRoot)
	if err != nil {
		return nil, err
	}
	store, err := openStateStore(filepath.Join(absRoot, "interaction.db"))
	if err != nil {
		return nil, err
	}

	defPropTTL := cfg.DefaultProposalTTL
	if defPropTTL <= 0 {
		defPropTTL = defaultProposalTTL
	}
	mxPropTTL := cfg.MaxProposalTTL
	if mxPropTTL <= 0 {
		mxPropTTL = maxProposalTTL
	}
	if defPropTTL > mxPropTTL {
		defPropTTL = mxPropTTL
	}
	defActTimeout := cfg.DefaultActionTimeout
	if defActTimeout <= 0 {
		defActTimeout = defaultActionTimeout
	}
	mxActTimeout := cfg.MaxActionTimeout
	if mxActTimeout <= 0 {
		mxActTimeout = maxActionTimeout
	}
	if defActTimeout > mxActTimeout {
		defActTimeout = mxActTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	eng := &Engine{
		rootDir:              absRoot,
		store:                store,
		vault:                vault,
		registry:             newDriverRegistry(),
		goalContexts:         cfg.GoalContexts,
		deliveryValidator:    cfg.DeliveryValidator,
		defaultProposalTTL:   defPropTTL,
		maxProposalTTL:       mxPropTTL,
		defaultActionTimeout: defActTimeout,
		maxActionTimeout:     mxActTimeout,
		nowFn:                nowFn,
		activeExecs:          make(map[string]*activeExecution),
	}
	if err := store.recoverInFlightOnOpen(context.Background(), eng.now()); err != nil {
		_ = store.close()
		return nil, err
	}
	return eng, nil
}

// Close 关闭底层持久化连接，并向所有尚未退出的内存执行上下文发出取消信号。
// 宿主生命周期退出与用户明确停止严格区分：这里不写入 StopRequested，而是先把所有仍在
// running 的回执原子收敛为 interrupted + unknown + needs_reconcile，再取消在途执行并关闭存储。
// 已确认终态（成功、失败、用户停止、撤权、超时）不会被改写；在途执行体稍后收尾时也只能
// 改写仍未终结的回执，从而消除“取消/驱动错误先写终态”与关闭存储之间的竞态。
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.closing.Store(true)

	e.activeMu.Lock()
	active := make([]*activeExecution, 0, len(e.activeExecs))
	for _, a := range e.activeExecs {
		active = append(active, a)
	}
	e.activeMu.Unlock()

	// 先落盘 interrupted 基线，确保即使驱动不响应取消、执行体永远不返回，重启后也只会
	// 进入只读核对而绝不自动重放。已持久化用户停止/撤权状态的回执留给在途停止路径收尾。
	// 存储已被其他路径关闭时由下次 Open 的恢复逻辑兜底。
	_, _ = e.store.interruptInFlightUnblocked(context.Background(), e.now(), hostShutdownInterruptSpec)

	for _, a := range active {
		a.cancelFn()
	}
	return e.store.close()
}

// hostShutdown 报告当前是否发生了真实的宿主生命周期退出。仅依据两种信号：
// Engine.Close 已开始（e.closing），或宿主以 ErrHostShutdown 显式标记的调用方上下文取消原因。
// 驱动自行返回 context.Canceled、普通调用方取消上下文都不算宿主关闭，不得据此写关闭审计或返回 ErrClosed。
func (e *Engine) hostShutdown(ctx context.Context) bool {
	if e.closing.Load() {
		return true
	}
	return ctx != nil && errors.Is(context.Cause(ctx), ErrHostShutdown)
}

// interruptForHostShutdown 把当前在途回执收敛为 interrupted + unknown + needs_reconcile。
// 仅当数据库中的回执仍为 running 时写入，绝不覆盖已确认终态；不调用驱动、不等待网络。
func (e *Engine) interruptForHostShutdown(receipt *Receipt) error {
	now := e.now()
	applyInFlightInterrupt(receipt, now, hostShutdownInterruptSpec)
	_, err := e.store.interruptReceiptIfRunning(context.Background(), receipt.ReceiptID, now, hostShutdownInterruptSpec)
	return err
}

func (e *Engine) now() time.Time {
	return e.nowFn().UTC()
}

// --- 驱动注册与状态查询 ---

// RegisterDriver 登记或更新受控驱动；版本或实例变更会使绑定旧版本/实例的未领取提案失效。
func (e *Engine) RegisterDriver(driver Driver) error {
	return e.registry.register(driver)
}

// UnregisterDriver 注销已登记的驱动。
func (e *Engine) UnregisterDriver(driverID string) error {
	return e.registry.unregister(driverID)
}

// SetDriverEnabled 启用或停用单个驱动，不影响其他驱动。
func (e *Engine) SetDriverEnabled(driverID string, enabled bool) error {
	return e.registry.setEnabled(driverID, enabled)
}

// ListDrivers 返回当前已登记驱动的状态清单，供工具发现与前端展示。
func (e *Engine) ListDrivers() []DriverStatus {
	return e.registry.list()
}

// Metrics 返回当前进程生命周期内的安全与派发指标。
func (e *Engine) Metrics() EngineMetrics {
	return EngineMetrics{
		TotalProposals:           e.totalProposals.Load(),
		TotalApproved:            e.totalApproved.Load(),
		TotalRejected:            e.totalRejected.Load(),
		TotalDispatched:          e.totalDispatched.Load(),
		LastApprovalToDispatchMS: e.lastApprovalToDispatchMS.Load(),
		MaxApprovalToDispatchMS:  e.maxApprovalToDispatchMS.Load(),
		DispatchesAfterStop:      e.dispatchesAfterStop.Load(),
		BlockedAfterStop:         e.blockedAfterStop.Load(),
		DuplicateExecutions:      e.duplicateExecutions.Load(),
		DuplicateClaimsBlocked:   e.duplicateClaimsBlocked.Load(),
		DuplicateReceiptsIgnored: e.duplicateReceiptsIgnored.Load(),
	}
}

func (e *Engine) recordApprovalLatency(ms int64) {
	if ms < 0 {
		ms = 0
	}
	e.lastApprovalToDispatchMS.Store(ms)
	for {
		cur := e.maxApprovalToDispatchMS.Load()
		if ms <= cur || e.maxApprovalToDispatchMS.CompareAndSwap(cur, ms) {
			return
		}
	}
}

func (e *Engine) checkGoalContext(ctx context.Context, goalID, goalRevision, projectID, subject string) error {
	if e.goalContexts == nil {
		return nil
	}
	gc, err := e.goalContexts.GetGoalContext(ctx, goalID)
	if err != nil {
		return fmt.Errorf("%w: 无法校验目标上下文: %v", ErrContextDrifted, err)
	}
	if gc.GoalID != "" && gc.GoalID != goalID {
		return fmt.Errorf("%w: 上下文目标标识不匹配", ErrCrossGoal)
	}
	if gc.Canceled || gc.Paused || !gc.Active {
		return fmt.Errorf("%w: 目标当前非活跃状态（active=%t paused=%t canceled=%t）", ErrGoalStopped, gc.Active, gc.Paused, gc.Canceled)
	}
	if gc.GoalRevision != goalRevision {
		return fmt.Errorf("%w: 当前目标修订 %q 与绑定修订 %q 不一致", ErrRevisionConflict, gc.GoalRevision, goalRevision)
	}
	if gc.ProjectID != "" && projectID != "" && gc.ProjectID != projectID {
		return fmt.Errorf("%w: 工程标识不匹配", ErrForbidden)
	}
	if gc.Subject != "" && subject != "" && gc.Subject != subject {
		return fmt.Errorf("%w: 目标主体不匹配", ErrForbidden)
	}
	return nil
}

func (e *Engine) checkDeliveryBinding(ctx context.Context, proposal Proposal, inputText string) error {
	if proposal.Delivery == nil {
		return nil
	}
	if err := validateDeliveryActionConsistency(proposal.Delivery, proposal.Action, proposal.Target, proposal.Control, inputText, proposal.Expected); err != nil {
		return err
	}
	if e.deliveryValidator == nil {
		return nil
	}
	return e.deliveryValidator.ValidateDelivery(ctx, proposal, inputText)
}

func requiresPracticeWindow(delivery *DeliveryBinding) bool {
	return delivery != nil && delivery.Mode == DeliveryModePresalesPractice
}

func shouldRedactDraftEvidence(delivery *DeliveryBinding) bool {
	return delivery != nil && delivery.Mode == DeliveryModePresalesPractice
}

// --- 权限授予与撤销 ---

// GrantScope 为单一目标授予独立的能力作用域（observe/screenshot/interact）与精确站点/窗口范围。
// 仅受信用户（CallerUser）可调用；授权按目标隔离，默认绝不跨目标继承。
func (e *Engine) GrantScope(ctx context.Context, req GrantRequest) (Grant, error) {
	if err := validateCaller(req.Caller); err != nil {
		return Grant{}, err
	}
	if req.Caller.Role != CallerUser {
		return Grant{}, fmt.Errorf("%w: 仅受信用户可授予动作权限", ErrUntrustedCaller)
	}
	if err := validateRequiredID(req.GoalID, "goal_id"); err != nil {
		return Grant{}, err
	}
	if err := validateRequiredID(req.GoalRevision, "goal_revision"); err != nil {
		return Grant{}, err
	}
	if err := validateRequiredID(req.ProjectID, "project_id"); err != nil {
		return Grant{}, err
	}
	if err := validateRequiredID(req.Subject, "subject"); err != nil {
		return Grant{}, err
	}
	if req.Caller.Subject != req.Subject {
		return Grant{}, fmt.Errorf("%w: 授权主体与受信调用用户不一致", ErrForbidden)
	}
	if err := validateRequiredID(req.DriverID, "driver_id"); err != nil {
		return Grant{}, err
	}
	scopes, err := normalizeScopes(req.Scopes)
	if err != nil {
		return Grant{}, err
	}
	if len(req.AllowedTargets) == 0 {
		return Grant{}, fmt.Errorf("%w: allowed_targets 不能为空", ErrInvalidInput)
	}
	rules := make([]TargetScopeRule, 0, len(req.AllowedTargets))
	for _, r := range req.AllowedTargets {
		norm, err := normalizeScopeRule(r)
		if err != nil {
			return Grant{}, err
		}
		rules = append(rules, norm)
	}
	if req.TTL <= 0 || req.TTL > maxGrantTTL {
		return Grant{}, fmt.Errorf("%w: 授权 TTL 必须在 (0, %s] 范围内", ErrInvalidInput, maxGrantTTL)
	}
	if err := e.checkGoalContext(ctx, req.GoalID, req.GoalRevision, req.ProjectID, req.Subject); err != nil {
		return Grant{}, err
	}

	grantID, err := newID("grt")
	if err != nil {
		return Grant{}, err
	}
	now := e.now()
	grant := Grant{
		GrantID:        grantID,
		GoalID:         req.GoalID,
		GoalRevision:   req.GoalRevision,
		ProjectID:      req.ProjectID,
		Subject:        req.Subject,
		DriverID:       req.DriverID,
		DriverVersion:  strings.TrimSpace(req.DriverVersion),
		Scopes:         scopes,
		AllowedTargets: rules,
		Status:         GrantActive,
		GrantedBy:      req.Caller,
		CreatedAt:      now,
		ExpiresAt:      now.Add(req.TTL),
	}

	err = e.store.withTx(ctx, func(tx *sql.Tx) error {
		b, err := json.Marshal(grant)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO grants(
				grant_id, goal_id, goal_revision, project_id, subject, driver_id,
				driver_version, status, expires_at, grant_json, created_at, updated_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, grant.GrantID, grant.GoalID, grant.GoalRevision, grant.ProjectID, grant.Subject,
			grant.DriverID, grant.DriverVersion, string(grant.Status), formatTime(grant.ExpiresAt),
			string(b), formatTime(now), formatTime(now)); err != nil {
			return err
		}
		return insertAuditTx(tx, AuditEvent{
			GoalID:    grant.GoalID,
			GrantID:   grant.GrantID,
			Kind:      "grant_created",
			ActorRole: req.Caller.Role,
			ActorID:   req.Caller.Subject,
			ClientID:  req.Caller.ClientID,
			Status:    string(grant.Status),
			Summary:   fmt.Sprintf("授予驱动 %s 权限 %v，目标规则 %d 条", grant.DriverID, grant.Scopes, len(grant.AllowedTargets)),
			CreatedAt: now,
		})
	})
	if err != nil {
		return Grant{}, err
	}
	return grant, nil
}

// RevokeGrant 撤销指定目标的授权，并立即联动请求停止受该授权约束的在途动作。
// 撤销后，对应截图权限立即失效且无法再取回截图正文。
func (e *Engine) RevokeGrant(ctx context.Context, req RevokeGrantRequest) (Grant, error) {
	if err := validateCaller(req.Caller); err != nil {
		return Grant{}, err
	}
	if req.Caller.Role != CallerUser {
		return Grant{}, fmt.Errorf("%w: 仅受信用户可撤销动作权限", ErrUntrustedCaller)
	}
	if err := validateRequiredID(req.GoalID, "goal_id"); err != nil {
		return Grant{}, err
	}
	if err := validateRequiredID(req.GrantID, "grant_id"); err != nil {
		return Grant{}, err
	}

	now := e.now()
	reason := SanitizeSummary(req.Reason)
	if reason == "" {
		reason = "用户撤销授权"
	}

	var updated Grant
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRow(`SELECT grant_json FROM grants WHERE grant_id = ?`, req.GrantID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &updated); err != nil {
			return err
		}
		if updated.GoalID != req.GoalID {
			return fmt.Errorf("%w: 授权不属于目标 %q", ErrCrossGoal, req.GoalID)
		}
		if updated.Subject != req.Caller.Subject {
			return fmt.Errorf("%w: 仅原授权主体可撤销此授权", ErrForbidden)
		}
		if updated.Status != GrantRevoked {
			revAt := now
			by := req.Caller
			updated.Status = GrantRevoked
			updated.RevokedAt = &revAt
			updated.RevokedBy = &by
			updated.RevokedReason = reason
			b, err := json.Marshal(updated)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`
				UPDATE grants SET status = ?, grant_json = ?, updated_at = ? WHERE grant_id = ?
			`, string(updated.Status), string(b), formatTime(now), updated.GrantID); err != nil {
				return err
			}
			if err := insertAuditTx(tx, AuditEvent{
				GoalID:    updated.GoalID,
				GrantID:   updated.GrantID,
				Kind:      "grant_revoked",
				ActorRole: req.Caller.Role,
				ActorID:   req.Caller.Subject,
				ClientID:  req.Caller.ClientID,
				Status:    string(updated.Status),
				Summary:   fmt.Sprintf("撤销驱动 %s 权限 %v：%s", updated.DriverID, updated.Scopes, reason),
				CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Grant{}, err
	}

	// 联动请求停止正在使用该授权的在途动作（不持 dbMu 调驱动）。
	affected := e.collectActiveExecutions(func(a *activeExecution) bool {
		return a.goalID == req.GoalID && a.grantID == req.GrantID
	})
	for _, act := range affected {
		e.cancelActiveExecution(ctx, act, "授权已撤销: "+reason, true)
	}
	return updated, nil
}

// ListGrants 查询指定目标下的所有授权记录。
func (e *Engine) ListGrants(ctx context.Context, caller Caller, goalID string) ([]Grant, error) {
	if err := validateCaller(caller); err != nil {
		return nil, err
	}
	if err := validateRequiredID(goalID, "goal_id"); err != nil {
		return nil, err
	}
	var out []Grant
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		var loadErr error
		out, loadErr = loadGrantsByGoalTx(tx, goalID)
		return loadErr
	})
	if err != nil {
		return nil, err
	}
	now := e.now()
	for i := range out {
		if out[i].Status == GrantActive && !now.Before(out[i].ExpiresAt) {
			out[i].Status = GrantExpired
		}
	}
	return out, nil
}

// findMatchingGrantTx 在目标隔离边界下检索匹配该动作、目标范围与有效期的权威授权，
// 并在失配时返回精确语义错误（跨目标/缺作用域/越权窗口或站点/已撤销/已过期/修订漂移/交付失配阻断）。
func findMatchingGrantTx(
	tx *sql.Tx,
	goalID, goalRevision, projectID, subject, driverID, driverVersion string,
	target TargetRef,
	action ActionKind,
	params ActionParams,
	requiredScope Scope,
	delivery *DeliveryBinding,
	now time.Time,
) (Grant, error) {
	grants, err := loadGrantsByGoalTx(tx, goalID)
	if err != nil {
		return Grant{}, err
	}
	requirePracticeWindow := requiresPracticeWindow(delivery)
	barrier, hasMismatchBarrier, err := loadDeliveryMismatchBarrierTx(tx, goalID, delivery)
	if err != nil {
		return Grant{}, err
	}
	var (
		seenRevoked           bool
		seenExpired           bool
		seenScopeDenied       bool
		seenTargetOutScope    bool
		seenNotPracticeWindow bool
		seenRevisionDrift     bool
		seenDriverVerDrift    bool
		seenMismatchBlocked   bool
	)
	for _, g := range grants {
		if g.GoalID != goalID || g.ProjectID != projectID || g.Subject != subject || g.DriverID != driverID {
			continue
		}
		if g.DriverVersion != "" && driverVersion != "" && g.DriverVersion != driverVersion {
			seenDriverVerDrift = true
			continue
		}
		hasScope := slices.Contains(g.Scopes, requiredScope)
		matchesTarget := targetMatchesRules(target, action, params, g.AllowedTargets)
		matchesPractice := !requirePracticeWindow || targetMatchesPracticeWindowRules(target, action, params, g.AllowedTargets)
		if hasMismatchBarrier && barrier.blocksGrant(g.GrantID) {
			if hasScope && matchesTarget && matchesPractice {
				seenMismatchBlocked = true
			}
			continue
		}
		if g.Status == GrantRevoked {
			if hasScope && matchesTarget {
				seenRevoked = true
			}
			continue
		}
		if !now.Before(g.ExpiresAt) {
			if hasScope && matchesTarget {
				seenExpired = true
			}
			continue
		}
		if g.GoalRevision != goalRevision {
			if hasScope && matchesTarget {
				seenRevisionDrift = true
			}
			continue
		}
		if !hasScope {
			seenScopeDenied = true
			continue
		}
		if !matchesTarget {
			seenTargetOutScope = true
			continue
		}
		if !matchesPractice {
			seenNotPracticeWindow = true
			continue
		}
		return g, nil
	}

	switch {
	case seenRevoked:
		return Grant{}, fmt.Errorf("%w: 目标 %q 所需 %q 授权已撤销", ErrGrantRevoked, goalID, requiredScope)
	case seenExpired:
		return Grant{}, fmt.Errorf("%w: 目标 %q 所需 %q 授权已过期", ErrGrantExpired, goalID, requiredScope)
	case hasMismatchBarrier && (seenMismatchBlocked || !seenRevisionDrift):
		return Grant{}, fmt.Errorf("%w: 交付 %s v%d %s", ErrDeliveryVerificationMismatch, barrier.DeliveryID, barrier.DeliveryVersion, barrier.Reason)
	case seenRevisionDrift:
		return Grant{}, fmt.Errorf("%w: 目标 %q 现有授权绑定于旧修订", ErrRevisionConflict, goalID)
	case seenNotPracticeWindow:
		return Grant{}, fmt.Errorf("%w: 目标窗口未在目标 %q 的授权中标记为练习窗口", ErrPracticeWindowRequired, goalID)
	case seenTargetOutScope:
		return Grant{}, fmt.Errorf("%w: 目标站点或窗口未在目标 %q 的授权范围内", ErrTargetOutOfScope, goalID)
	case seenScopeDenied:
		return Grant{}, fmt.Errorf("%w: 目标 %q 当前授权不包含独立作用域 %q", ErrScopeDenied, goalID, requiredScope)
	case seenDriverVerDrift:
		return Grant{}, fmt.Errorf("%w: 授权绑定的驱动版本与提案不一致", ErrDriverMismatch)
	default:
		return Grant{}, fmt.Errorf("%w: 目标 %q 缺少驱动 %q 的 %q 明确授权", ErrScopeDenied, goalID, driverID, requiredScope)
	}
}

// --- 提案、批准与拒绝（T56） ---

// Propose 提交并冻结一次受控动作提案；工具调用方、套件、模型或用户均可提案，
// 但绝不会在提案阶段调用驱动或自我批准。任何参数修改必须重新调用 Propose 生成新提案。
func (e *Engine) Propose(ctx context.Context, req ProposeRequest) (Proposal, error) {
	if err := validateCaller(req.Caller); err != nil {
		return Proposal{}, err
	}
	if err := validateRequiredID(req.GoalID, "goal_id"); err != nil {
		return Proposal{}, err
	}
	if err := validateRequiredID(req.GoalRevision, "goal_revision"); err != nil {
		return Proposal{}, err
	}
	if err := validateRequiredID(req.Subject, "subject"); err != nil {
		return Proposal{}, err
	}
	if err := validateRequiredID(req.ProjectID, "project_id"); err != nil {
		return Proposal{}, err
	}
	if err := validateRequiredID(req.RunID, "run_id"); err != nil {
		return Proposal{}, err
	}
	if err := validateRequiredID(req.StepID, "step_id"); err != nil {
		return Proposal{}, err
	}
	if err := validateRequiredID(req.DriverID, "driver_id"); err != nil {
		return Proposal{}, err
	}
	if strings.TrimSpace(req.DriverVersion) == "" {
		return Proposal{}, fmt.Errorf("%w: driver_version 不能为空", ErrInvalidInput)
	}
	requiredScope, ok := req.Action.RequiredScope()
	if !ok {
		return Proposal{}, fmt.Errorf("%w: 不支持的动作类型 %q", ErrInvalidInput, req.Action)
	}

	// 校验驱动已登记、已启用、版本匹配且具备能力（缺驱动或停用直接拒绝）。
	_, desc, err := e.registry.lookupUsable(req.DriverID, strings.TrimSpace(req.DriverVersion), "", req.Action, requiredScope)
	if err != nil {
		return Proposal{}, err
	}
	if err := e.checkGoalContext(ctx, req.GoalID, req.GoalRevision, req.ProjectID, req.Subject); err != nil {
		return Proposal{}, err
	}

	normTarget, err := normalizeTargetRef(req.Target)
	if err != nil {
		return Proposal{}, err
	}
	normControl := normalizeControlRef(req.Control)
	normExpected, err := normalizeExpectedOutcome(req.Expected)
	if err != nil {
		return Proposal{}, err
	}
	bundle, err := normalizeAndValidateAction(req.Action, normTarget, normControl, req.Params, normExpected, e.maxActionTimeout)
	if err != nil {
		return Proposal{}, err
	}
	normDelivery, err := normalizeDeliveryBinding(req.Delivery, req.GoalID, req.ProjectID)
	if err != nil {
		return Proposal{}, err
	}
	if normDelivery != nil {
		if err := validateDeliveryActionConsistency(normDelivery, req.Action, normTarget, normControl, bundle.InputText, normExpected); err != nil {
			return Proposal{}, err
		}
		bundle.ImpactPreview = applyDeliveryImpactPreview(bundle.ImpactPreview, normDelivery)
	}

	ttl := req.TTL
	if ttl <= 0 {
		ttl = e.defaultProposalTTL
	}
	if ttl > e.maxProposalTTL {
		return Proposal{}, fmt.Errorf("%w: 提案有效期超过上限 %s", ErrInvalidInput, e.maxProposalTTL)
	}

	proposalID, err := newID("prp")
	if err != nil {
		return Proposal{}, err
	}
	now := e.now()
	proposal := Proposal{
		ProposalID:       proposalID,
		GoalID:           req.GoalID,
		GoalRevision:     req.GoalRevision,
		Subject:          req.Subject,
		ProjectID:        req.ProjectID,
		RunID:            req.RunID,
		StepID:           req.StepID,
		DriverID:         desc.ID,
		DriverVersion:    desc.Version,
		DriverInstanceID: desc.InstanceID,
		Target:           normTarget,
		Control:          normControl,
		Action:           req.Action,
		RequiredScope:    requiredScope,
		NormalizedParams: bundle.PublicParams,
		ParamsDigest:     bundle.ParamsDigest,
		ParamsSummary:    bundle.ParamsSummary,
		ImpactPreview:    bundle.ImpactPreview,
		Expected:         normExpected,
		Delivery:         normDelivery,
		Status:           ProposalPending,
		ProposedBy:       req.Caller,
		CreatedAt:        now,
		ExpiresAt:        now.Add(ttl),
	}
	digest, err := computePresentationDigest(proposal)
	if err != nil {
		return Proposal{}, err
	}
	proposal.PresentationDigest = digest

	err = e.store.withTx(ctx, func(tx *sql.Tx) error {
		// 若该交付版本已触发外部核验不一致屏障，阻断同授权或无新授权的后续提案；
		// 仅当用户在核对后明确签发覆盖本次动作与目标的新授权时，方允许开启新一轮验证。
		if proposal.Delivery != nil {
			if _, hasBarrier, bErr := loadDeliveryMismatchBarrierTx(tx, proposal.GoalID, proposal.Delivery); bErr != nil {
				return bErr
			} else if hasBarrier {
				if _, gErr := findMatchingGrantTx(
					tx, proposal.GoalID, proposal.GoalRevision, proposal.ProjectID, proposal.Subject,
					proposal.DriverID, proposal.DriverVersion, proposal.Target, proposal.Action,
					proposal.NormalizedParams, proposal.RequiredScope, proposal.Delivery, now,
				); gErr != nil {
					e.blockedAfterStop.Add(1)
					return gErr
				}
			}
		}
		b, err := json.Marshal(proposal)
		if err != nil {
			return err
		}
		dlvID, dlvVer := deliveryColumnValues(proposal.Delivery)
		if _, err := tx.Exec(`
			INSERT INTO proposals(
				proposal_id, goal_id, goal_revision, subject, driver_id, status,
				presentation_digest, expires_at, proposal_json, input_text,
				delivery_id, delivery_version, created_at_ns, created_at, updated_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, proposal.ProposalID, proposal.GoalID, proposal.GoalRevision, proposal.Subject,
			proposal.DriverID, string(proposal.Status), proposal.PresentationDigest,
			formatTime(proposal.ExpiresAt), string(b), bundle.InputText,
			dlvID, dlvVer, timeToUnixNano(proposal.CreatedAt), formatTime(now), formatTime(now)); err != nil {
			return err
		}
		return insertAuditTx(tx, AuditEvent{
			GoalID:     proposal.GoalID,
			ProposalID: proposal.ProposalID,
			Kind:       "proposal_created",
			ActorRole:  req.Caller.Role,
			ActorID:    req.Caller.Subject,
			ClientID:   req.Caller.ClientID,
			Action:     proposal.Action,
			Status:     string(proposal.Status),
			Summary:    fmt.Sprintf("提交提案 %s (%s)", proposal.Action, proposal.ParamsSummary),
			CreatedAt:  now,
		})
	})
	if err != nil {
		return Proposal{}, err
	}
	e.totalProposals.Add(1)
	return proposal, nil
}

// GetProposal 按目标隔离查询提案状态与冻结展示内容（不含用户输入明文）。
func (e *Engine) GetProposal(ctx context.Context, caller Caller, goalID, proposalID string) (Proposal, error) {
	if err := validateCaller(caller); err != nil {
		return Proposal{}, err
	}
	if err := validateRequiredID(goalID, "goal_id"); err != nil {
		return Proposal{}, err
	}
	if err := validateRequiredID(proposalID, "proposal_id"); err != nil {
		return Proposal{}, err
	}
	var out Proposal
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		p, _, err := loadProposalTx(tx, proposalID)
		if err != nil {
			return err
		}
		if p.GoalID != goalID {
			return fmt.Errorf("%w: 提案不属于目标 %q", ErrCrossGoal, goalID)
		}
		if p.Status == ProposalPending && !e.now().Before(p.ExpiresAt) {
			p.Status = ProposalExpired
			if err := saveProposalStatusTx(tx, p, true, e.now()); err != nil {
				return err
			}
		}
		out = p
		return nil
	})
	return out, err
}

// Approve 由受信用户批准单次动作提案；必须精确绑定展示摘要与目标修订。
// 工具调用方、套件、模型或宿主后台均无权调用 Approve。
func (e *Engine) Approve(ctx context.Context, req ApproveRequest) (ApprovalReceipt, error) {
	if err := validateCaller(req.Caller); err != nil {
		return ApprovalReceipt{}, err
	}
	if req.Caller.Role != CallerUser {
		return ApprovalReceipt{}, fmt.Errorf("%w: 仅受信用户可批准受控动作提案", ErrUntrustedCaller)
	}
	if err := validateRequiredID(req.GoalID, "goal_id"); err != nil {
		return ApprovalReceipt{}, err
	}
	if err := validateRequiredID(req.ProposalID, "proposal_id"); err != nil {
		return ApprovalReceipt{}, err
	}
	if err := validateRequiredID(req.GoalRevision, "goal_revision"); err != nil {
		return ApprovalReceipt{}, err
	}
	if strings.TrimSpace(req.PresentationDigest) == "" {
		return ApprovalReceipt{}, fmt.Errorf("%w: presentation_digest 不能为空", ErrInvalidInput)
	}

	now := e.now()
	var receipt ApprovalReceipt

	// 先读取只读上下文校验所需的提案信息，在事务外核对 GoalContextProvider 与 DeliveryValidator，避免在事务锁内做外部回调。
	var snap Proposal
	var snapInputText string
	if err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		p, inTxt, err := loadProposalTx(tx, req.ProposalID)
		if err != nil {
			return err
		}
		snap = p
		snapInputText = inTxt
		return nil
	}); err != nil {
		return ApprovalReceipt{}, err
	}
	if snap.GoalID != req.GoalID {
		return ApprovalReceipt{}, fmt.Errorf("%w: 提案不属于目标 %q", ErrCrossGoal, req.GoalID)
	}
	if err := e.checkGoalContext(ctx, snap.GoalID, snap.GoalRevision, snap.ProjectID, snap.Subject); err != nil {
		return ApprovalReceipt{}, err
	}
	if snap.Status == ProposalPending {
		if err := e.checkDeliveryBinding(ctx, snap, snapInputText); err != nil {
			return ApprovalReceipt{}, err
		}
	}

	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		p, _, err := loadProposalTx(tx, req.ProposalID)
		if err != nil {
			return err
		}
		if p.GoalID != req.GoalID {
			return fmt.Errorf("%w: 提案不属于目标 %q", ErrCrossGoal, req.GoalID)
		}
		if p.Subject != req.Caller.Subject {
			return fmt.Errorf("%w: 批准用户与提案主体不一致", ErrForbidden)
		}
		// 状态终态优先核查（例如网页端已拒绝后 TUI 再来批准，必须拒绝）。
		switch p.Status {
		case ProposalRejected:
			return ErrProposalRejected
		case ProposalCanceled:
			return ErrProposalCanceled
		case ProposalExpired:
			return ErrProposalExpired
		case ProposalApproved, ProposalClaimed, ProposalExecuted:
			return ErrAlreadyDecided
		}
		if !now.Before(p.ExpiresAt) {
			p.Status = ProposalExpired
			if err := saveProposalStatusTx(tx, p, true, now); err != nil {
				return err
			}
			return ErrProposalExpired
		}
		if req.GoalRevision != p.GoalRevision {
			return fmt.Errorf("%w: 批准目标修订 %q 与提案修订 %q 不一致", ErrApprovalBindingMismatch, req.GoalRevision, p.GoalRevision)
		}
		if req.PresentationDigest != p.PresentationDigest {
			return fmt.Errorf("%w: 批准展示摘要与冻结提案不一致", ErrApprovalBindingMismatch)
		}
		if stopped, reason, err := hasStopBarrierTx(tx, p.GoalID, p.ProposalID); err != nil {
			return err
		} else if stopped {
			e.blockedAfterStop.Add(1)
			return fmt.Errorf("%w: %s", ErrGoalStopped, reason)
		}
		if _, _, err := e.registry.lookupUsable(p.DriverID, p.DriverVersion, p.DriverInstanceID, p.Action, p.RequiredScope); err != nil {
			return err
		}
		grant, err := findMatchingGrantTx(
			tx, p.GoalID, p.GoalRevision, p.ProjectID, p.Subject,
			p.DriverID, p.DriverVersion, p.Target, p.Action, p.NormalizedParams, p.RequiredScope,
			p.Delivery, now,
		)
		if err != nil {
			if errors.Is(err, ErrDeliveryVerificationMismatch) {
				e.blockedAfterStop.Add(1)
			}
			return err
		}

		approvalID, err := newID("apr")
		if err != nil {
			return err
		}
		decidedAt := now
		rec := ApprovalReceipt{
			ApprovalID:         approvalID,
			ProposalID:         p.ProposalID,
			GoalID:             p.GoalID,
			GoalRevision:       p.GoalRevision,
			Subject:            p.Subject,
			GrantID:            grant.GrantID,
			Decision:           DecisionApproved,
			PresentationDigest: p.PresentationDigest,
			Delivery:           cloneDeliveryBinding(p.Delivery),
			AllowedScope:       p.RequiredScope,
			Reason:             SanitizeSummary(req.Reason),
			DecidedBy:          req.Caller,
			DecidedAt:          decidedAt,
		}
		recJSON, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO approvals(
				approval_id, proposal_id, goal_id, decision, grant_id, claim_id,
				approval_json, decided_at, claimed_at
			) VALUES(?, ?, ?, ?, ?, '', ?, ?, '')
		`, rec.ApprovalID, rec.ProposalID, rec.GoalID, string(rec.Decision), rec.GrantID,
			string(recJSON), formatTime(decidedAt)); err != nil {
			if isUniqueConstraintErr(err) {
				return ErrAlreadyDecided
			}
			return err
		}
		p.Status = ProposalApproved
		p.DecidedAt = &decidedAt
		if err := saveProposalStatusTx(tx, p, false, now); err != nil {
			return err
		}
		if err := insertAuditTx(tx, AuditEvent{
			GoalID:     p.GoalID,
			ProposalID: p.ProposalID,
			GrantID:    grant.GrantID,
			Kind:       "proposal_approved",
			ActorRole:  req.Caller.Role,
			ActorID:    req.Caller.Subject,
			ClientID:   req.Caller.ClientID,
			Action:     p.Action,
			Status:     string(p.Status),
			Summary:    fmt.Sprintf("用户批准提案 %s（绑定修订 %s，授权 %s）", p.ProposalID, p.GoalRevision, grant.GrantID),
			CreatedAt:  now,
		}); err != nil {
			return err
		}
		receipt = rec
		return nil
	})
	if err != nil {
		return ApprovalReceipt{}, err
	}
	e.totalApproved.Add(1)
	return receipt, nil
}

// Reject 由受信用户拒绝单次动作提案；拒绝后绝不调用驱动且另一端不可再批准。
func (e *Engine) Reject(ctx context.Context, req RejectRequest) (ApprovalReceipt, error) {
	if err := validateCaller(req.Caller); err != nil {
		return ApprovalReceipt{}, err
	}
	if req.Caller.Role != CallerUser {
		return ApprovalReceipt{}, fmt.Errorf("%w: 仅受信用户可拒绝受控动作提案", ErrUntrustedCaller)
	}
	if err := validateRequiredID(req.GoalID, "goal_id"); err != nil {
		return ApprovalReceipt{}, err
	}
	if err := validateRequiredID(req.ProposalID, "proposal_id"); err != nil {
		return ApprovalReceipt{}, err
	}

	now := e.now()
	var receipt ApprovalReceipt
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		p, _, err := loadProposalTx(tx, req.ProposalID)
		if err != nil {
			return err
		}
		if p.GoalID != req.GoalID {
			return fmt.Errorf("%w: 提案不属于目标 %q", ErrCrossGoal, req.GoalID)
		}
		if p.Subject != req.Caller.Subject {
			return fmt.Errorf("%w: 拒绝用户与提案主体不一致", ErrForbidden)
		}
		switch p.Status {
		case ProposalRejected:
			return ErrAlreadyDecided
		case ProposalApproved:
			return ErrAlreadyDecided
		case ProposalClaimed, ProposalExecuted:
			return ErrAlreadyClaimed
		case ProposalCanceled:
			return ErrProposalCanceled
		case ProposalExpired:
			return ErrProposalExpired
		}

		approvalID, err := newID("apr")
		if err != nil {
			return err
		}
		decidedAt := now
		rec := ApprovalReceipt{
			ApprovalID:         approvalID,
			ProposalID:         p.ProposalID,
			GoalID:             p.GoalID,
			GoalRevision:       p.GoalRevision,
			Subject:            p.Subject,
			Decision:           DecisionRejected,
			PresentationDigest: p.PresentationDigest,
			AllowedScope:       p.RequiredScope,
			Reason:             SanitizeSummary(req.Reason),
			DecidedBy:          req.Caller,
			DecidedAt:          decidedAt,
		}
		recJSON, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO approvals(
				approval_id, proposal_id, goal_id, decision, grant_id, claim_id,
				approval_json, decided_at, claimed_at
			) VALUES(?, ?, ?, ?, '', '', ?, ?, '')
		`, rec.ApprovalID, rec.ProposalID, rec.GoalID, string(rec.Decision), string(recJSON), formatTime(decidedAt)); err != nil {
			if isUniqueConstraintErr(err) {
				return ErrAlreadyDecided
			}
			return err
		}
		p.Status = ProposalRejected
		p.DecidedAt = &decidedAt
		// 拒绝后立即清除受保护输入明文。
		if err := saveProposalStatusTx(tx, p, true, now); err != nil {
			return err
		}
		if err := insertAuditTx(tx, AuditEvent{
			GoalID:     p.GoalID,
			ProposalID: p.ProposalID,
			Kind:       "proposal_rejected",
			ActorRole:  req.Caller.Role,
			ActorID:    req.Caller.Subject,
			ClientID:   req.Caller.ClientID,
			Action:     p.Action,
			Status:     string(p.Status),
			Summary:    fmt.Sprintf("用户拒绝提案 %s：%s", p.ProposalID, rec.Reason),
			CreatedAt:  now,
		}); err != nil {
			return err
		}
		receipt = rec
		return nil
	})
	if err != nil {
		return ApprovalReceipt{}, err
	}
	e.totalRejected.Add(1)
	return receipt, nil
}

// --- 执行前全量复核、持久化单次领取与受控驱动调用（T57） ---

// ExecuteApproved 对已批准提案执行代码复核、实时只读对象观察、持久化单次领取、
// 单次驱动调用、执行后核验及回执落盘。工具调用方禁止直接调用此方法。
func (e *Engine) ExecuteApproved(ctx context.Context, req ExecuteApprovedRequest) (Receipt, error) {
	if e.closing.Load() {
		return Receipt{}, ErrClosed
	}
	if err := validateCaller(req.Caller); err != nil {
		return Receipt{}, err
	}
	if req.Caller.Role == CallerTool {
		return Receipt{}, fmt.Errorf("%w: 工具调用方只可提案与查结果，禁止触发驱动执行", ErrUntrustedCaller)
	}
	if err := validateRequiredID(req.GoalID, "goal_id"); err != nil {
		return Receipt{}, err
	}
	if err := validateRequiredID(req.ProposalID, "proposal_id"); err != nil {
		return Receipt{}, err
	}

	// 第 1 阶段：预检当前状态、批准绑定、有效时间、停止屏障、驱动与授权。
	var (
		proposal   Proposal
		inputText  string
		grant      Grant
		drv        Driver
		preStopped bool
		preStopErr error
		stopRec    Receipt
	)
	now := e.now()
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		p, inTxt, err := loadProposalTx(tx, req.ProposalID)
		if err != nil {
			return err
		}
		if p.GoalID != req.GoalID {
			return fmt.Errorf("%w: 提案不属于目标 %q", ErrCrossGoal, req.GoalID)
		}
		if req.Caller.Role == CallerUser && req.Caller.Subject != p.Subject {
			return fmt.Errorf("%w: 执行触发用户与提案主体不一致", ErrForbidden)
		}
		switch p.Status {
		case ProposalRejected:
			return ErrProposalRejected
		case ProposalCanceled:
			return ErrProposalCanceled
		case ProposalExpired:
			return ErrProposalExpired
		case ProposalClaimed, ProposalExecuted:
			e.duplicateClaimsBlocked.Add(1)
			return ErrAlreadyClaimed
		case ProposalPending:
			return ErrNotApproved
		case ProposalApproved:
		default:
			return ErrNotApproved
		}

		apr, ok, err := loadApprovalByProposalTx(tx, p.ProposalID)
		if err != nil {
			return err
		}
		if !ok || apr.Decision != DecisionApproved {
			return ErrNotApproved
		}
		if apr.ClaimID != "" {
			e.duplicateClaimsBlocked.Add(1)
			return ErrAlreadyClaimed
		}
		if apr.PresentationDigest != p.PresentationDigest || apr.GoalRevision != p.GoalRevision || apr.Subject != p.Subject {
			return ErrApprovalBindingMismatch
		}

		// 若已存在停止屏障，则在领取前直接终止，驱动调用数为 0。
		if stopped, reason, err := hasStopBarrierTx(tx, p.GoalID, p.ProposalID); err != nil {
			return err
		} else if stopped {
			rec, recErr := e.recordPreDispatchCancelTx(tx, p, apr, reason, req.Caller, now)
			if recErr != nil {
				return recErr
			}
			stopRec = rec
			preStopped = true
			return nil
		}

		if !now.Before(p.ExpiresAt) {
			p.Status = ProposalExpired
			if err := saveProposalStatusTx(tx, p, true, now); err != nil {
				return err
			}
			return ErrProposalExpired
		}

		foundGrant, err := findMatchingGrantTx(
			tx, p.GoalID, p.GoalRevision, p.ProjectID, p.Subject,
			p.DriverID, p.DriverVersion, p.Target, p.Action, p.NormalizedParams, p.RequiredScope,
			p.Delivery, now,
		)
		if err != nil {
			if errors.Is(err, ErrDeliveryVerificationMismatch) {
				rec, recErr := e.recordPreDispatchCancelWithCodeTx(
					tx, p, apr, "stopped_after_verification_mismatch", err.Error(), req.Caller, now,
				)
				if recErr != nil {
					return recErr
				}
				stopRec = rec
				preStopped = true
				preStopErr = err
				return nil
			}
			return err
		}
		d, _, err := e.registry.lookupUsable(p.DriverID, p.DriverVersion, p.DriverInstanceID, p.Action, p.RequiredScope)
		if err != nil {
			return err
		}
		proposal = p
		inputText = inTxt
		grant = foundGrant
		drv = d
		return nil
	})
	if err != nil {
		return Receipt{}, err
	}
	if preStopped {
		e.blockedAfterStop.Add(1)
		if preStopErr != nil {
			return stopRec, preStopErr
		}
		return stopRec, ErrGoalStopped
	}

	// 核实目标最新上下文与交付绑定有效性（事务锁外执行，撤销/旧版本/篡改/失焦均不得发出动作）。
	if err := e.checkGoalContext(ctx, proposal.GoalID, proposal.GoalRevision, proposal.ProjectID, proposal.Subject); err != nil {
		return Receipt{}, err
	}
	if err := e.checkDeliveryBinding(ctx, proposal, inputText); err != nil {
		return Receipt{}, err
	}

	// 第 2 阶段：执行前无副作用只读观察，核实对象身份、窗口焦点、遮挡与前置观察修订。
	obsCtx, obsCancel := context.WithTimeout(ctx, defaultObserveWait)
	obsRes, obsErr := drv.Observe(obsCtx, ObserveRequest{
		GoalID:       proposal.GoalID,
		GoalRevision: proposal.GoalRevision,
		ProjectID:    proposal.ProjectID,
		Target:       proposal.Target,
		Control:      proposal.Control,
	})
	obsCancel()
	if obsErr != nil {
		return Receipt{}, fmt.Errorf("执行前只读观察失败: %w", obsErr)
	}
	if err := validatePreExecutionObservation(proposal, grant, obsRes); err != nil {
		return Receipt{}, err
	}

	// 再次核实目标最新上下文与交付绑定，防止 Observe 期间目标修订漂移或交付被撤回/替代/篡改。
	if err := e.checkGoalContext(ctx, proposal.GoalID, proposal.GoalRevision, proposal.ProjectID, proposal.Subject); err != nil {
		return Receipt{}, err
	}
	if err := e.checkDeliveryBinding(ctx, proposal, inputText); err != nil {
		return Receipt{}, err
	}

	// 先将前置观察私有证据落盘（若 Observe 产出证据），失败不留脏状态；客服练习窗口模式强制不记正文。
	var beforeEvRefs []EvidenceRef
	var beforeEvPaths []string
	if obsRes.Evidence != nil {
		evPayload := *obsRes.Evidence
		if shouldRedactDraftEvidence(proposal.Delivery) {
			evPayload = redactProtectedDraftEvidence(evPayload, inputText)
		}
		ref, relPath, evErr := e.savePrivateEvidencePayload(proposal.GoalID, proposal.ProposalID, "", evPayload)
		if evErr != nil {
			return Receipt{}, evErr
		}
		beforeEvRefs = append(beforeEvRefs, ref)
		beforeEvPaths = append(beforeEvPaths, relPath)
	}

	// 第 3 阶段：在单个原子事务中再次核实状态、停止屏障、有效时间与授权，并持久化唯一 Claim 与初始 Receipt。
	claimNow := e.now()
	var (
		claim           Claim
		receipt         Receipt
		claimedStopped  bool
		claimStopErr    error
		claimStopResult Receipt
	)
	err = e.store.withTx(ctx, func(tx *sql.Tx) error {
		p, _, err := loadProposalTx(tx, proposal.ProposalID)
		if err != nil {
			return err
		}
		switch p.Status {
		case ProposalClaimed, ProposalExecuted:
			e.duplicateClaimsBlocked.Add(1)
			return ErrAlreadyClaimed
		case ProposalCanceled:
			return ErrProposalCanceled
		case ProposalRejected:
			return ErrProposalRejected
		case ProposalExpired:
			return ErrProposalExpired
		case ProposalApproved:
		default:
			return ErrNotApproved
		}
		apr, ok, err := loadApprovalByProposalTx(tx, p.ProposalID)
		if err != nil {
			return err
		}
		if !ok || apr.Decision != DecisionApproved {
			return ErrNotApproved
		}
		if apr.ClaimID != "" {
			e.duplicateClaimsBlocked.Add(1)
			return ErrAlreadyClaimed
		}
		if stopped, reason, err := hasStopBarrierTx(tx, p.GoalID, p.ProposalID); err != nil {
			return err
		} else if stopped {
			rec, recErr := e.recordPreDispatchCancelTx(tx, p, apr, reason, req.Caller, claimNow)
			if recErr != nil {
				return recErr
			}
			claimStopResult = rec
			claimedStopped = true
			return nil
		}
		if !claimNow.Before(p.ExpiresAt) {
			p.Status = ProposalExpired
			if err := saveProposalStatusTx(tx, p, true, claimNow); err != nil {
				return err
			}
			return ErrProposalExpired
		}
		latestGrant, err := findMatchingGrantTx(
			tx, p.GoalID, p.GoalRevision, p.ProjectID, p.Subject,
			p.DriverID, p.DriverVersion, p.Target, p.Action, p.NormalizedParams, p.RequiredScope,
			p.Delivery, claimNow,
		)
		if err != nil {
			if errors.Is(err, ErrDeliveryVerificationMismatch) {
				rec, recErr := e.recordPreDispatchCancelWithCodeTx(
					tx, p, apr, "stopped_after_verification_mismatch", err.Error(), req.Caller, claimNow,
				)
				if recErr != nil {
					return recErr
				}
				claimStopResult = rec
				claimedStopped = true
				claimStopErr = err
				return nil
			}
			return err
		}
		if _, _, err := e.registry.lookupUsable(p.DriverID, p.DriverVersion, p.DriverInstanceID, p.Action, p.RequiredScope); err != nil {
			return err
		}

		claimID, err := newID("clm")
		if err != nil {
			return err
		}
		receiptID, err := newID("rcp")
		if err != nil {
			return err
		}
		for i := range beforeEvRefs {
			beforeEvRefs[i].ReceiptID = receiptID
			if err := saveEvidenceMetaTx(tx, beforeEvRefs[i], beforeEvPaths[i]); err != nil {
				return err
			}
		}

		claim = Claim{
			ClaimID:       claimID,
			ProposalID:    p.ProposalID,
			ApprovalID:    apr.ApprovalID,
			GrantID:       latestGrant.GrantID,
			GoalID:        p.GoalID,
			GoalRevision:  p.GoalRevision,
			DriverID:      p.DriverID,
			DriverVersion: p.DriverVersion,
			ClaimedBy:     req.Caller,
			ClaimedAt:     claimNow,
		}
		claimJSON, err := json.Marshal(claim)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO claims(claim_id, proposal_id, approval_id, grant_id, goal_id, claim_json, claimed_at)
			VALUES(?, ?, ?, ?, ?, ?, ?)
		`, claim.ClaimID, claim.ProposalID, claim.ApprovalID, claim.GrantID, claim.GoalID, string(claimJSON), formatTime(claimNow)); err != nil {
			if isUniqueConstraintErr(err) {
				e.duplicateClaimsBlocked.Add(1)
				return ErrAlreadyClaimed
			}
			return err
		}

		apr.ClaimID = claim.ClaimID
		apr.ClaimedAt = &claimNow
		aprJSON, err := json.Marshal(apr)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			UPDATE approvals SET claim_id = ?, claimed_at = ?, approval_json = ? WHERE approval_id = ?
		`, apr.ClaimID, formatTime(claimNow), string(aprJSON), apr.ApprovalID); err != nil {
			return err
		}

		p.Status = ProposalClaimed
		if err := saveProposalStatusTx(tx, p, false, claimNow); err != nil {
			return err
		}

		latencyMS := claimNow.Sub(apr.DecidedAt).Milliseconds()
		if latencyMS < 0 {
			latencyMS = 0
		}
		receipt = Receipt{
			ReceiptID:            receiptID,
			ProposalID:           p.ProposalID,
			ApprovalID:           apr.ApprovalID,
			ClaimID:              claim.ClaimID,
			GrantID:              latestGrant.GrantID,
			GoalID:               p.GoalID,
			GoalRevision:         p.GoalRevision,
			Subject:              p.Subject,
			ProjectID:            p.ProjectID,
			RunID:                p.RunID,
			StepID:               p.StepID,
			DriverID:             p.DriverID,
			DriverVersion:        p.DriverVersion,
			DriverInstanceID:     p.DriverInstanceID,
			Action:               p.Action,
			RequiredScope:        p.RequiredScope,
			ParamsDigest:         p.ParamsDigest,
			ParamsSummary:        p.ParamsSummary,
			Delivery:             cloneDeliveryBinding(p.Delivery),
			Status:               ReceiptRunning,
			EffectStatus:         EffectUnknown,
			StopState:            StopNone,
			NeedsReconcile:       false,
			RollbackPromised:     false,
			Summary:              fmt.Sprintf("已领取并准备派发 %s", p.Action),
			BeforeEvidence:       beforeEvRefs,
			ApprovalToDispatchMS: latencyMS,
			StartedAt:            claimNow,
		}
		if err := saveReceiptTx(tx, receipt, claimNow); err != nil {
			if isUniqueConstraintErr(err) {
				e.duplicateClaimsBlocked.Add(1)
				return ErrAlreadyClaimed
			}
			return err
		}
		grant = latestGrant
		return insertAuditTx(tx, AuditEvent{
			GoalID:     p.GoalID,
			ProposalID: p.ProposalID,
			ReceiptID:  receipt.ReceiptID,
			GrantID:    latestGrant.GrantID,
			Kind:       "action_claimed",
			ActorRole:  req.Caller.Role,
			ActorID:    req.Caller.Subject,
			ClientID:   req.Caller.ClientID,
			Action:     p.Action,
			Status:     string(receipt.Status),
			Summary:    fmt.Sprintf("持久化领取 %s（审批到派发耗时 %dms）", claim.ClaimID, latencyMS),
			CreatedAt:  claimNow,
		})
	})
	if err != nil {
		return Receipt{}, err
	}
	if claimedStopped {
		e.blockedAfterStop.Add(1)
		if claimStopErr != nil {
			return claimStopResult, claimStopErr
		}
		return claimStopResult, ErrGoalStopped
	}

	// 注册内存活跃句柄，并再复核一次停止屏障/撤权，彻底消除提交领取后到注册活跃句柄前的 TOCTOU 窗口。
	actionTimeout := e.defaultActionTimeout
	if proposal.NormalizedParams.TimeoutMS > 0 {
		actionTimeout = time.Duration(proposal.NormalizedParams.TimeoutMS) * time.Millisecond
		if actionTimeout > e.maxActionTimeout {
			actionTimeout = e.maxActionTimeout
		}
	}
	execCtx, execCancel := context.WithTimeout(ctx, actionTimeout)
	active := &activeExecution{
		claimID:    claim.ClaimID,
		receiptID:  receipt.ReceiptID,
		proposalID: proposal.ProposalID,
		goalID:     proposal.GoalID,
		grantID:    grant.GrantID,
		driverID:   proposal.DriverID,
		target:     proposal.Target,
		driver:     drv,
		cancelFn:   execCancel,
		done:       make(chan struct{}),
	}
	if proposal.Delivery != nil {
		active.deliveryID = proposal.Delivery.DeliveryID
		active.deliveryVersion = proposal.Delivery.DeliveryVersion
	}
	e.registerActive(active)
	defer func() {
		execCancel()
		e.unregisterActive(claim.ClaimID)
		close(active.done)
	}()

	// 领取已持久化后宿主才退出：绝不调用驱动，立即把本回执收敛为 interrupted。
	if e.closing.Load() {
		_ = e.interruptForHostShutdown(&receipt)
		return receipt, ErrClosed
	}

	// 最后一次派发前屏障、撤权与交付重查确认：若在极短窗口内已停止、撤权或交付失效，绝不调用驱动 Execute。
	var lateAbortErr error
	var lateAbortReason string
	var lateRevoked bool
	var lateMismatchBlocked bool
	var lateDeliveryBlocked bool
	_ = e.store.withTx(ctx, func(tx *sql.Tx) error {
		if stopped, reason, err := hasStopBarrierTx(tx, proposal.GoalID, proposal.ProposalID); err == nil && stopped {
			lateAbortErr = ErrGoalStopped
			lateAbortReason = reason
			return nil
		}
		if _, err := findMatchingGrantTx(
			tx, proposal.GoalID, proposal.GoalRevision, proposal.ProjectID, proposal.Subject,
			proposal.DriverID, proposal.DriverVersion, proposal.Target, proposal.Action,
			proposal.NormalizedParams, proposal.RequiredScope, proposal.Delivery, e.now(),
		); err != nil {
			lateAbortErr = err
			if errors.Is(err, ErrDeliveryVerificationMismatch) {
				lateAbortReason = SanitizeSummary(err.Error())
				lateMismatchBlocked = true
			} else {
				lateAbortReason = "派发前授权失效或已撤销"
				lateRevoked = errors.Is(err, ErrGrantRevoked)
			}
		}
		return nil
	})
	if lateAbortErr == nil {
		if dErr := e.checkDeliveryBinding(ctx, proposal, inputText); dErr != nil {
			lateAbortErr = dErr
			lateAbortReason = SanitizeSummary(dErr.Error())
			lateDeliveryBlocked = true
		}
	}
	if lateAbortErr != nil {
		fin := e.now()
		receipt.FinishedAt = &fin
		receipt.EffectStatus = EffectNotApplied
		receipt.StopState = StopStopped
		receipt.StopReason = SanitizeSummary(lateAbortReason)
		receipt.NeedsReconcile = false
		switch {
		case lateRevoked:
			receipt.Status = ReceiptRevoked
			receipt.ErrorCode = "grant_revoked_before_dispatch"
		case lateMismatchBlocked:
			receipt.Status = ReceiptCanceled
			receipt.ErrorCode = "stopped_after_verification_mismatch"
			e.blockedAfterStop.Add(1)
		case lateDeliveryBlocked:
			receipt.Status = ReceiptFailed
			receipt.ErrorCode = "delivery_invalid_before_dispatch"
		default:
			receipt.Status = ReceiptCanceled
			receipt.ErrorCode = "stopped_before_dispatch"
			e.blockedAfterStop.Add(1)
		}
		receipt.ErrorMessage = receipt.StopReason
		receipt.Summary = "派发前拦截，未调用驱动：" + receipt.StopReason
		_ = e.finalizeReceipt(context.Background(), proposal, receipt, nil, nil)
		return receipt, lateAbortErr
	}

	// 派发前最后一次宿主生命周期检查：关闭可能发生在领取与派发之间，绝不调用驱动。
	if e.closing.Load() {
		_ = e.interruptForHostShutdown(&receipt)
		return receipt, ErrClosed
	}

	// 第 4 阶段：唯一一次调用驱动 Execute（绝无重试或重放）。
	e.totalDispatched.Add(1)
	e.recordApprovalLatency(receipt.ApprovalToDispatchMS)

	execParams := proposal.NormalizedParams
	if proposal.Action == ActionInput {
		execParams.Text = inputText
	}
	execRes, execErr := drv.Execute(execCtx, ExecuteRequest{
		ClaimID:      claim.ClaimID,
		ReceiptID:    receipt.ReceiptID,
		ProposalID:   proposal.ProposalID,
		GoalID:       proposal.GoalID,
		GoalRevision: proposal.GoalRevision,
		ProjectID:    proposal.ProjectID,
		RunID:        proposal.RunID,
		StepID:       proposal.StepID,
		Target:       proposal.Target,
		Control:      proposal.Control,
		Action:       proposal.Action,
		Params:       execParams,
		Expected:     proposal.Expected,
	})

	// 及时落盘驱动产出的私有证据（如截图字节或读取片段），元数据稍后统一入库；客服练习窗口模式强制不记正文。
	var afterEvRefs []EvidenceRef
	var afterEvPaths []string
	redactDraft := shouldRedactDraftEvidence(proposal.Delivery)
	for _, ev := range execRes.Evidence {
		if redactDraft {
			ev = redactProtectedDraftEvidence(ev, inputText)
		}
		ref, relPath, evErr := e.savePrivateEvidencePayload(proposal.GoalID, proposal.ProposalID, receipt.ReceiptID, ev)
		if evErr == nil {
			afterEvRefs = append(afterEvRefs, ref)
			afterEvPaths = append(afterEvPaths, relPath)
		}
	}

	// 第 5 阶段：若存在并发进行中的驱动 Cancel 请求，先等待其拿到权威停止确认，
	// 再综合判断执行结果、中断/撤权/超时/断线与执行后只读核验。
	active.waitCancelDone()
	stopRequested, stopConfirmed, revoked, stopReason := active.state()
	receipt.DriverReceiptID = strings.TrimSpace(execRes.DriverReceiptID)
	receipt.RollbackPromised = false

	// 宿主生命周期退出：后台可能先以 ErrHostShutdown 取消 interactionCtx、随后才调用
	// Engine.Close，因此不能仅依赖 e.closing。只要不是用户明确停止、撤权或动作超时，且
	// 真实宿主退出已发生，就必须收敛为 interrupted + unknown + needs_reconcile，绝不能记成
	// canceled/stopped_in_flight 或 failed/driver_execute_failed。驱动自身返回 context.Canceled
	// 或普通调用方取消上下文不构成宿主退出，仍按明确的执行失败契约处理。
	timedOut := errors.Is(execErr, context.DeadlineExceeded) || errors.Is(execCtx.Err(), context.DeadlineExceeded)
	if !stopRequested && !revoked && !timedOut && e.hostShutdown(ctx) {
		if err := e.interruptForHostShutdown(&receipt); err != nil && !errors.Is(err, ErrClosed) {
			return receipt, err
		}
		return receipt, ErrClosed
	}

	var finalErr error
	switch {
	case execErr != nil:
		finalErr = execErr
		switch {
		case revoked:
			receipt.Status = ReceiptRevoked
			receipt.StopReason = stopReason
			if stopConfirmed {
				receipt.StopState = StopStopped
			} else {
				receipt.StopState = StopRequested
			}
			if execRes.NotApplied {
				receipt.EffectStatus = EffectNotApplied
				receipt.NeedsReconcile = false
			} else {
				receipt.EffectStatus = EffectUnknown
				receipt.NeedsReconcile = true
			}
			receipt.ErrorCode = "revoked_in_flight"
			receipt.ErrorMessage = "执行中途权限被撤销；动作结果未知，禁止自动重放，请先只读核对。"
			receipt.Summary = receipt.ErrorMessage
		case stopRequested:
			receipt.Status = ReceiptCanceled
			receipt.StopReason = stopReason
			if stopConfirmed {
				receipt.StopState = StopStopped
			} else {
				receipt.StopState = StopRequested
			}
			if execRes.NotApplied {
				receipt.EffectStatus = EffectNotApplied
				receipt.NeedsReconcile = false
			} else {
				receipt.EffectStatus = EffectUnknown
				receipt.NeedsReconcile = true
			}
			receipt.ErrorCode = "stopped_in_flight"
			receipt.ErrorMessage = "执行中途收到停止请求；不自动重放且不承诺自动撤销。"
			receipt.Summary = receipt.ErrorMessage
		case errors.Is(execErr, context.DeadlineExceeded) || errors.Is(execCtx.Err(), context.DeadlineExceeded):
			cancelCtx, cancelDone := context.WithTimeout(context.Background(), defaultCancelWait)
			cRes, cErr := drv.Cancel(cancelCtx, CancelRequest{
				ClaimID:    claim.ClaimID,
				ReceiptID:  receipt.ReceiptID,
				ProposalID: proposal.ProposalID,
				GoalID:     proposal.GoalID,
				Target:     proposal.Target,
				Reason:     "动作执行超时",
			})
			cancelDone()
			if cErr == nil && cRes.Stopped {
				receipt.StopState = StopStopped
			} else {
				receipt.StopState = StopRequested
			}
			receipt.StopReason = "动作执行超时"
			receipt.Status = ReceiptTimedOut
			receipt.EffectStatus = EffectUnknown
			receipt.NeedsReconcile = true
			receipt.ErrorCode = "action_timed_out"
			receipt.ErrorMessage = "动作执行超时，结果未知；禁止把超时当作未生效或自动重放，请先只读核对。"
			receipt.Summary = receipt.ErrorMessage
		case errors.Is(execErr, ErrDriverDisconnected):
			receipt.Status = ReceiptDisconnected
			receipt.EffectStatus = EffectUnknown
			receipt.NeedsReconcile = true
			receipt.ErrorCode = "driver_disconnected"
			receipt.ErrorMessage = "动作执行期间与驱动断线，结果未知；禁止自动重放，请先只读核对。"
			receipt.Summary = receipt.ErrorMessage
		default:
			receipt.Status = ReceiptFailed
			receipt.ErrorCode = "driver_execute_failed"
			receipt.ErrorMessage = SanitizeSummary(execErr.Error())
			if execRes.NotApplied {
				receipt.EffectStatus = EffectNotApplied
				receipt.NeedsReconcile = false
				receipt.Summary = "驱动报告动作未生效失败：" + receipt.ErrorMessage
			} else {
				receipt.EffectStatus = EffectUnknown
				receipt.NeedsReconcile = true
				receipt.Summary = "驱动执行返回错误且无法证实未生效，请先只读核对：" + receipt.ErrorMessage
			}
		}

	default:
		// Execute 返回成功。若途中已撤权或停止，不再发起后续驱动核验，并如实记录未知/已送达状态。
		if revoked {
			receipt.Status = ReceiptRevoked
			receipt.EffectStatus = EffectUnknown
			receipt.NeedsReconcile = true
			receipt.StopReason = stopReason
			if stopConfirmed {
				receipt.StopState = StopStopped
			} else {
				receipt.StopState = StopRequested
			}
			receipt.ErrorCode = "revoked_during_execute"
			receipt.Summary = "执行期间权限被撤销，动作可能已生效；不承诺自动撤销，请按需只读核对。"
		} else {
			if stopRequested {
				receipt.StopReason = stopReason
				if stopConfirmed {
					receipt.StopState = StopStopped
				} else {
					receipt.StopState = StopRequested
				}
			}
			// 核验前复核宿主生命周期：关闭可能发生在 Execute 返回与核验之间，关闭后不再派发核验。
			if e.hostShutdown(ctx) {
				_ = e.interruptForHostShutdown(&receipt)
				return receipt, ErrClosed
			}
			// 执行后只读核验预期结果与最新对象状态。
			verCtx, verCancel := context.WithTimeout(context.Background(), defaultObserveWait)
			verRes, verErr := drv.Verify(verCtx, VerifyRequest{
				GoalID:       proposal.GoalID,
				GoalRevision: proposal.GoalRevision,
				ProjectID:    proposal.ProjectID,
				ReceiptID:    receipt.ReceiptID,
				Target:       proposal.Target,
				Control:      proposal.Control,
				Expected:     proposal.Expected,
			})
			verCancel()

			// 只读核验期间宿主可能已完成关闭：落盘已由 Close 收敛为 interrupted，内存不得报告
			// 尚未持久化的成功，必须同样收敛为 interrupted + unknown + needs_reconcile。
			if e.hostShutdown(ctx) {
				_ = e.interruptForHostShutdown(&receipt)
				return receipt, ErrClosed
			}

			if verErr != nil {
				// 执行后断线/核验失败：绝不重放 Execute，标记未知待只读核对。
				if errors.Is(verErr, ErrDriverDisconnected) {
					receipt.Status = ReceiptDisconnected
					receipt.ErrorCode = "disconnected_after_execute"
					receipt.ErrorMessage = "动作派发后核验阶段与驱动断线，效果未确认；禁止自动重放，请先只读核对。"
				} else {
					receipt.Status = ReceiptUnknown
					receipt.ErrorCode = "post_verify_failed"
					receipt.ErrorMessage = "动作派发后核验失败，效果未确认；禁止自动重放：" + SanitizeSummary(verErr.Error())
				}
				receipt.EffectStatus = EffectUnknown
				receipt.NeedsReconcile = true
				receipt.Summary = receipt.ErrorMessage
				finalErr = verErr
			} else {
				if verRes.Evidence != nil {
					evPayload := *verRes.Evidence
					if redactDraft {
						evPayload = redactProtectedDraftEvidence(evPayload, inputText)
					}
					ref, relPath, evErr := e.savePrivateEvidencePayload(proposal.GoalID, proposal.ProposalID, receipt.ReceiptID, evPayload)
					if evErr == nil {
						afterEvRefs = append(afterEvRefs, ref)
						afterEvPaths = append(afterEvPaths, relPath)
					}
				}
				receipt.Assertions = sanitizeAssertions(verRes.Assertions)
				allPassed := allAssertionsPassed(receipt.Assertions)
				if allPassed && (verRes.Verified || len(receipt.Assertions) == 0 || execRes.Applied) {
					receipt.Status = ReceiptSucceeded
					receipt.EffectStatus = EffectConfirmed
					receipt.NeedsReconcile = false
					if execRes.Summary != "" {
						receipt.Summary = SanitizeSummary(execRes.Summary)
					} else if verRes.Summary != "" {
						receipt.Summary = SanitizeSummary(verRes.Summary)
					} else {
						receipt.Summary = fmt.Sprintf("动作 %s 执行并核验通过", proposal.Action)
					}
				} else {
					receipt.Status = ReceiptFailed
					receipt.EffectStatus = EffectVerificationMismatch
					receipt.NeedsReconcile = false
					receipt.ErrorCode = "expected_outcome_mismatch"
					receipt.ErrorMessage = "动作已执行，但执行后只读核验未满足预期断言；不承诺自动撤销。"
					receipt.Summary = receipt.ErrorMessage
				}
			}
		}
	}

	if redactDraft && inputText != "" {
		receipt.Summary = SanitizeSummary(redactProtectedDraftString(receipt.Summary, inputText))
		receipt.ErrorMessage = SanitizeSummary(redactProtectedDraftString(receipt.ErrorMessage, inputText))
		for i := range receipt.Assertions {
			receipt.Assertions[i].Summary = SanitizeSummary(redactProtectedDraftString(receipt.Assertions[i].Summary, inputText))
		}
	}

	fin := e.now()
	receipt.FinishedAt = &fin
	receipt.AfterEvidence = append(receipt.AfterEvidence, afterEvRefs...)

	if err := e.finalizeReceipt(context.Background(), proposal, receipt, afterEvRefs, afterEvPaths); err != nil {
		// 宿主关闭可能先于终态落盘（存储已关闭）：落盘基线已是 interrupted，内存回执不得
		// 保留未持久化的终态，必须与落盘一致并返回 ErrClosed。
		if e.hostShutdown(ctx) {
			_ = e.interruptForHostShutdown(&receipt)
			return receipt, ErrClosed
		}
		return receipt, err
	}
	// 若关联交付版本出现外部核验不一致，在释放数据库锁后立即向同交付版本的其他在途动作发起取消请求。
	if receipt.EffectStatus == EffectVerificationMismatch && proposal.Delivery != nil {
		others := e.collectActiveExecutions(func(a *activeExecution) bool {
			return a.claimID != receipt.ClaimID &&
				a.goalID == proposal.GoalID &&
				a.deliveryID == proposal.Delivery.DeliveryID &&
				a.deliveryVersion == proposal.Delivery.DeliveryVersion
		})
		for _, act := range others {
			e.cancelActiveExecution(context.Background(), act, "关联交付版本外部核验不一致，已停止后续动作", false)
		}
	}
	return receipt, finalErr
}

func (e *Engine) finalizeReceipt(
	ctx context.Context,
	proposal Proposal,
	receipt Receipt,
	afterEvRefs []EvidenceRef,
	afterEvPaths []string,
) error {
	now := e.now()
	return e.store.withTx(ctx, func(tx *sql.Tx) error {
		for i := range afterEvRefs {
			if err := saveEvidenceMetaTx(tx, afterEvRefs[i], afterEvPaths[i]); err != nil {
				return err
			}
		}
		// 停止状态单调不回退：绝不用 StopNone/StopRequested 覆盖已确认的 StopStopped。
		if prev, err := loadReceiptByIDTx(tx, receipt.ReceiptID); err == nil {
			if stopStateRank(prev.StopState) > stopStateRank(receipt.StopState) {
				receipt.StopState = prev.StopState
				if receipt.StopReason == "" {
					receipt.StopReason = prev.StopReason
				}
			}
			receipt.DuplicateReceiptHits = prev.DuplicateReceiptHits
		}
		if err := saveReceiptTx(tx, receipt, now); err != nil {
			return err
		}
		proposal.Status = ProposalExecuted
		// 终态立即清理受保护输入明文。
		if err := saveProposalStatusTx(tx, proposal, true, now); err != nil {
			return err
		}
		if receipt.EffectStatus == EffectVerificationMismatch && proposal.Delivery != nil {
			if err := e.recordDeliveryMismatchBarrierAndCancelQueuedTx(tx, proposal, receipt, now); err != nil {
				return err
			}
		}
		return insertAuditTx(tx, AuditEvent{
			GoalID:     receipt.GoalID,
			ProposalID: receipt.ProposalID,
			ReceiptID:  receipt.ReceiptID,
			GrantID:    receipt.GrantID,
			Kind:       "action_finished",
			ActorRole:  CallerHost,
			ActorID:    "interaction_engine",
			Action:     receipt.Action,
			Status:     string(receipt.Status),
			Summary:    fmt.Sprintf("回执终态=%s 影响=%s 停止=%s 需核对=%t", receipt.Status, receipt.EffectStatus, receipt.StopState, receipt.NeedsReconcile),
			CreatedAt:  now,
		})
	})
}

func (e *Engine) recordDeliveryMismatchBarrierAndCancelQueuedTx(
	tx *sql.Tx,
	proposal Proposal,
	receipt Receipt,
	now time.Time,
) error {
	if proposal.Delivery == nil {
		return nil
	}
	prevBarrier, hasPrev, err := loadDeliveryMismatchBarrierTx(tx, proposal.GoalID, proposal.Delivery)
	if err != nil {
		return err
	}
	blockedSet := make(map[string]struct{})
	var blockedIDs []string
	addBlocked := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := blockedSet[id]; ok {
			return
		}
		blockedSet[id] = struct{}{}
		blockedIDs = append(blockedIDs, id)
	}
	if hasPrev {
		addBlocked(prevBarrier.TriggerGrantID)
		for _, id := range prevBarrier.BlockedGrantIDs {
			addBlocked(id)
		}
	}
	addBlocked(receipt.GrantID)
	existingGrants, err := loadGrantsByGoalTx(tx, proposal.GoalID)
	if err != nil {
		return err
	}
	for _, g := range existingGrants {
		addBlocked(g.GrantID)
	}

	reason := SanitizeSummary(receipt.ErrorMessage)
	if reason == "" {
		reason = "外部核验结果与预期不一致，已停止同授权后续动作"
	}
	barrier := deliveryMismatchBarrier{
		GoalID:          proposal.GoalID,
		DeliveryID:      proposal.Delivery.DeliveryID,
		DeliveryVersion: proposal.Delivery.DeliveryVersion,
		Mode:            proposal.Delivery.Mode,
		DriverID:        proposal.DriverID,
		ReceiptID:       receipt.ReceiptID,
		ProposalID:      proposal.ProposalID,
		TriggerGrantID:  receipt.GrantID,
		BlockedGrantIDs: blockedIDs,
		Reason:          reason,
		OccurredAt:      now,
	}
	if err := saveDeliveryMismatchBarrierTx(tx, barrier, now); err != nil {
		return err
	}

	// 取消同一目标、同一交付 ID 与版本下尚未执行的排队 pending / approved 提案。
	rows, err := tx.Query(`
		SELECT proposal_id FROM proposals
		WHERE goal_id = ? AND status IN ('pending', 'approved') AND proposal_id <> ?
	`, proposal.GoalID, proposal.ProposalID)
	if err != nil {
		return err
	}
	var candidateIDs []string
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			_ = rows.Close()
			return err
		}
		candidateIDs = append(candidateIDs, pid)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	sysCaller := Caller{Role: CallerHost, Subject: "interaction_engine"}
	stopReason := fmt.Sprintf("交付 %s v%d 外部核验不一致（回执 %s），已停止同授权后续动作", proposal.Delivery.DeliveryID, proposal.Delivery.DeliveryVersion, receipt.ReceiptID)
	canceledCount := 0
	for _, pid := range candidateIDs {
		p, _, err := loadProposalTx(tx, pid)
		if err != nil {
			return err
		}
		if p.Delivery == nil || p.Delivery.DeliveryID != proposal.Delivery.DeliveryID || p.Delivery.DeliveryVersion != proposal.Delivery.DeliveryVersion {
			continue
		}
		apr, hasApr, err := loadApprovalByProposalTx(tx, pid)
		if err != nil {
			return err
		}
		if hasApr && apr.Decision == DecisionApproved {
			if _, err := e.recordPreDispatchCancelWithCodeTx(
				tx, p, apr, "stopped_after_verification_mismatch", stopReason, sysCaller, now,
			); err != nil {
				return err
			}
		} else {
			p.Status = ProposalCanceled
			if err := saveProposalStatusTx(tx, p, true, now); err != nil {
				return err
			}
			if err := insertAuditTx(tx, AuditEvent{
				GoalID:     p.GoalID,
				ProposalID: p.ProposalID,
				Kind:       "proposal_canceled_after_mismatch",
				ActorRole:  sysCaller.Role,
				ActorID:    sysCaller.Subject,
				Action:     p.Action,
				Status:     string(p.Status),
				Summary:    stopReason,
				CreatedAt:  now,
			}); err != nil {
				return err
			}
		}
		canceledCount++
	}
	if canceledCount > 0 {
		e.blockedAfterStop.Add(int64(canceledCount))
	}

	return insertAuditTx(tx, AuditEvent{
		GoalID:     proposal.GoalID,
		ProposalID: proposal.ProposalID,
		ReceiptID:  receipt.ReceiptID,
		GrantID:    receipt.GrantID,
		Kind:       "delivery_verification_mismatch_stopped",
		ActorRole:  CallerHost,
		ActorID:    "interaction_engine",
		Action:     proposal.Action,
		Status:     string(EffectVerificationMismatch),
		Summary:    fmt.Sprintf("交付 %s v%d 核验不一致，已阻断同授权后续动作（已取消排队提案 %d 个）", proposal.Delivery.DeliveryID, proposal.Delivery.DeliveryVersion, canceledCount),
		CreatedAt:  now,
	})
}

func (e *Engine) recordPreDispatchCancelTx(
	tx *sql.Tx,
	p Proposal,
	apr ApprovalReceipt,
	reason string,
	by Caller,
	now time.Time,
) (Receipt, error) {
	return e.recordPreDispatchCancelWithCodeTx(tx, p, apr, "stopped_before_dispatch", reason, by, now)
}

func (e *Engine) recordPreDispatchCancelWithCodeTx(
	tx *sql.Tx,
	p Proposal,
	apr ApprovalReceipt,
	errorCode string,
	reason string,
	by Caller,
	now time.Time,
) (Receipt, error) {
	if existing, ok, err := loadReceiptByProposalTx(tx, p.ProposalID); err != nil {
		return Receipt{}, err
	} else if ok {
		return existing, nil
	}
	receiptID, err := newID("rcp")
	if err != nil {
		return Receipt{}, err
	}
	fin := now
	cleanReason := SanitizeSummary(reason)
	if cleanReason == "" {
		cleanReason = "执行前收到停止请求"
	}
	if strings.TrimSpace(errorCode) == "" {
		errorCode = "stopped_before_dispatch"
	}
	rec := Receipt{
		ReceiptID:        receiptID,
		ProposalID:       p.ProposalID,
		ApprovalID:       apr.ApprovalID,
		GrantID:          apr.GrantID,
		GoalID:           p.GoalID,
		GoalRevision:     p.GoalRevision,
		Subject:          p.Subject,
		ProjectID:        p.ProjectID,
		RunID:            p.RunID,
		StepID:           p.StepID,
		DriverID:         p.DriverID,
		DriverVersion:    p.DriverVersion,
		DriverInstanceID: p.DriverInstanceID,
		Action:           p.Action,
		RequiredScope:    p.RequiredScope,
		ParamsDigest:     p.ParamsDigest,
		ParamsSummary:    p.ParamsSummary,
		Delivery:         cloneDeliveryBinding(p.Delivery),
		Status:           ReceiptCanceled,
		EffectStatus:     EffectNotApplied,
		StopState:        StopStopped,
		StopReason:       cleanReason,
		NeedsReconcile:   false,
		RollbackPromised: false,
		Summary:          "执行前已停止，未调用驱动：" + cleanReason,
		ErrorCode:        errorCode,
		ErrorMessage:     cleanReason,
		StartedAt:        now,
		FinishedAt:       &fin,
	}
	if err := saveReceiptTx(tx, rec, now); err != nil {
		return Receipt{}, err
	}
	p.Status = ProposalCanceled
	if err := saveProposalStatusTx(tx, p, true, now); err != nil {
		return Receipt{}, err
	}
	if err := insertAuditTx(tx, AuditEvent{
		GoalID:     p.GoalID,
		ProposalID: p.ProposalID,
		ReceiptID:  rec.ReceiptID,
		Kind:       "action_stopped_before_dispatch",
		ActorRole:  by.Role,
		ActorID:    by.Subject,
		ClientID:   by.ClientID,
		Action:     p.Action,
		Status:     string(rec.Status),
		Summary:    rec.Summary,
		CreatedAt:  now,
	}); err != nil {
		return Receipt{}, err
	}
	return rec, nil
}

func validatePreExecutionObservation(p Proposal, g Grant, obs ObserveResult) error {
	if !obs.TargetMatched {
		return fmt.Errorf("%w: 执行前对象定位失败: %s", ErrContextDrifted, SanitizeSummary(obs.DriftReason))
	}
	if obs.ControlSensitive || isSensitiveControl(obs.CurrentControl) {
		return fmt.Errorf("%w: 实时观察识别目标控件为密码框或敏感输入框", ErrSensitiveTargetRejected)
	}
	needsControl := p.Action == ActionClick || p.Action == ActionInput || p.Control.ControlID != ""
	if needsControl && !obs.ControlMatched {
		return fmt.Errorf("%w: 目标控件 %q 缺失或失配: %s", ErrContextDrifted, p.Control.ControlID, SanitizeSummary(obs.DriftReason))
	}
	if p.Target.ContextID != "" && obs.CurrentTarget.ContextID != "" && obs.CurrentTarget.ContextID != p.Target.ContextID {
		return fmt.Errorf("%w: 目标隔离上下文已变化", ErrContextDrifted)
	}
	switch p.Target.Kind {
	case TargetSite:
		if obs.CurrentTarget.SiteOrigin != "" && obs.CurrentTarget.SiteOrigin != p.Target.SiteOrigin {
			return fmt.Errorf("%w: 当前站点来源 %q 与提案绑定 %q 不一致", ErrContextDrifted, obs.CurrentTarget.SiteOrigin, p.Target.SiteOrigin)
		}
		if obs.CurrentTarget.URL != "" {
			if _, normURL, err := validateAndNormalizeURL(obs.CurrentTarget.URL); err != nil {
				return fmt.Errorf("%w: 当前页面地址非法: %v", ErrContextDrifted, err)
			} else {
				checkTarget := obs.CurrentTarget
				checkTarget.Kind = TargetSite
				checkTarget.URL = normURL
				if checkTarget.SiteOrigin == "" {
					checkTarget.SiteOrigin = p.Target.SiteOrigin
				}
				if !targetMatchesRules(checkTarget, ActionRead, ActionParams{}, g.AllowedTargets) {
					return fmt.Errorf("%w: 当前页面已跳转至授权范围外", ErrTargetOutOfScope)
				}
			}
		}
	case TargetWindow:
		if obs.CurrentTarget.AppID != "" && obs.CurrentTarget.AppID != p.Target.AppID {
			return fmt.Errorf("%w: 当前应用身份不匹配", ErrContextDrifted)
		}
		if obs.CurrentTarget.WindowID != "" && obs.CurrentTarget.WindowID != p.Target.WindowID {
			return fmt.Errorf("%w: 当前窗口编号不匹配或已重建（同名窗口隔离）", ErrContextDrifted)
		}
		if p.Target.ProcessID > 0 && obs.CurrentTarget.ProcessID > 0 && obs.CurrentTarget.ProcessID != p.Target.ProcessID {
			return fmt.Errorf("%w: 目标进程已变化", ErrContextDrifted)
		}
		if p.Action == ActionClick || p.Action == ActionInput {
			if !obs.Focused {
				return fmt.Errorf("%w: 目标窗口失焦或已被其他窗口抢焦，禁止注入", ErrContextDrifted)
			}
			if obs.Obscured {
				return fmt.Errorf("%w: 目标窗口或控件被遮挡，禁止注入", ErrContextDrifted)
			}
		}
	}
	if p.Target.ObservationRef.Revision != "" &&
		obs.CurrentTarget.ObservationRef.Revision != "" &&
		obs.CurrentTarget.ObservationRef.Revision != p.Target.ObservationRef.Revision {
		return fmt.Errorf("%w: 目标观察修订已从 %q 漂移至 %q", ErrContextDrifted, p.Target.ObservationRef.Revision, obs.CurrentTarget.ObservationRef.Revision)
	}
	return nil
}

// --- 重复回执幂等摄入 ---

// IngestDriverReceipt 处理驱动侧重复投递的执行回执号，保证幂等去重、不覆盖已终结权威状态、
// 且绝不触发二次执行。返回 duplicate=true 表示命中重复回执并已忽略。
func (e *Engine) IngestDriverReceipt(ctx context.Context, caller Caller, goalID, claimID, driverReceiptID string) (Receipt, bool, error) {
	if err := validateCaller(caller); err != nil {
		return Receipt{}, false, err
	}
	if caller.Role == CallerTool {
		return Receipt{}, false, fmt.Errorf("%w: 工具调用方无权写入驱动回执", ErrUntrustedCaller)
	}
	if err := validateRequiredID(goalID, "goal_id"); err != nil {
		return Receipt{}, false, err
	}
	if err := validateRequiredID(claimID, "claim_id"); err != nil {
		return Receipt{}, false, err
	}
	driverReceiptID = strings.TrimSpace(driverReceiptID)
	if driverReceiptID == "" {
		return Receipt{}, false, fmt.Errorf("%w: driver_receipt_id 不能为空", ErrInvalidInput)
	}

	now := e.now()
	var (
		out       Receipt
		duplicate bool
	)
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		var receiptID string
		err := tx.QueryRow(`SELECT receipt_id FROM receipts WHERE claim_id = ?`, claimID).Scan(&receiptID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		r, err := loadReceiptByIDTx(tx, receiptID)
		if err != nil {
			return err
		}
		if r.GoalID != goalID {
			return fmt.Errorf("%w: 回执不属于目标 %q", ErrCrossGoal, goalID)
		}
		if r.DriverReceiptID == driverReceiptID || r.Status != ReceiptRunning {
			duplicate = true
			r.DuplicateReceiptHits++
			if err := saveReceiptTx(tx, r, now); err != nil {
				return err
			}
			if err := insertAuditTx(tx, AuditEvent{
				GoalID:     r.GoalID,
				ProposalID: r.ProposalID,
				ReceiptID:  r.ReceiptID,
				Kind:       "duplicate_receipt_ignored",
				ActorRole:  caller.Role,
				ActorID:    caller.Subject,
				ClientID:   caller.ClientID,
				Action:     r.Action,
				Status:     string(r.Status),
				Summary:    fmt.Sprintf("忽略重复驱动回执 %s（累计去重 %d 次）", SanitizeSummary(driverReceiptID), r.DuplicateReceiptHits),
				CreatedAt:  now,
			}); err != nil {
				return err
			}
			out = r
			return nil
		}
		r.DriverReceiptID = driverReceiptID
		if err := saveReceiptTx(tx, r, now); err != nil {
			return err
		}
		out = r
		return nil
	})
	if err != nil {
		return Receipt{}, false, err
	}
	if duplicate {
		e.duplicateReceiptsIgnored.Add(1)
	}
	return out, duplicate, nil
}

// --- 停止与撤权联动 ---

// RequestStop 停止指定提案或整个目标下的所有未派发与在途受控动作。
// 持久化停止屏障保证停止后不再继续派发，并严格区分 StopRequested 与 StopStopped。
func (e *Engine) RequestStop(ctx context.Context, req StopRequest) (StopResult, error) {
	if err := validateCaller(req.Caller); err != nil {
		return StopResult{}, err
	}
	if req.Caller.Role == CallerTool {
		return StopResult{}, fmt.Errorf("%w: 工具调用方无权替代用户停止受控动作", ErrUntrustedCaller)
	}
	if err := validateRequiredID(req.GoalID, "goal_id"); err != nil {
		return StopResult{}, err
	}
	if req.ProposalID != "" {
		if err := validateRequiredID(req.ProposalID, "proposal_id"); err != nil {
			return StopResult{}, err
		}
	}

	now := e.now()
	reason := SanitizeSummary(req.Reason)
	if reason == "" {
		reason = "用户请求停止"
	}

	var canceledProposals []string
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		if err := setStopBarrierTx(tx, req.GoalID, req.ProposalID, reason, req.Caller, now); err != nil {
			return err
		}

		// 取消尚未领取的 pending / approved 提案并清理其受保护输入文本。
		var rows *sql.Rows
		var qErr error
		if req.ProposalID != "" {
			rows, qErr = tx.Query(`
				SELECT proposal_id FROM proposals
				WHERE goal_id = ? AND proposal_id = ? AND status IN ('pending', 'approved')
			`, req.GoalID, req.ProposalID)
		} else {
			rows, qErr = tx.Query(`
				SELECT proposal_id FROM proposals
				WHERE goal_id = ? AND status IN ('pending', 'approved')
			`, req.GoalID)
		}
		if qErr != nil {
			return qErr
		}
		var toCancel []string
		for rows.Next() {
			var pid string
			if err := rows.Scan(&pid); err != nil {
				_ = rows.Close()
				return err
			}
			toCancel = append(toCancel, pid)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, pid := range toCancel {
			p, _, err := loadProposalTx(tx, pid)
			if err != nil {
				return err
			}
			apr, hasApr, err := loadApprovalByProposalTx(tx, pid)
			if err != nil {
				return err
			}
			if hasApr && apr.Decision == DecisionApproved {
				if _, err := e.recordPreDispatchCancelTx(tx, p, apr, reason, req.Caller, now); err != nil {
					return err
				}
			} else {
				p.Status = ProposalCanceled
				if err := saveProposalStatusTx(tx, p, true, now); err != nil {
					return err
				}
			}
			canceledProposals = append(canceledProposals, pid)
		}

		return insertAuditTx(tx, AuditEvent{
			GoalID:     req.GoalID,
			ProposalID: req.ProposalID,
			Kind:       "stop_requested",
			ActorRole:  req.Caller.Role,
			ActorID:    req.Caller.Subject,
			ClientID:   req.Caller.ClientID,
			Status:     string(StopRequested),
			Summary:    fmt.Sprintf("设置停止屏障（已取消未派发提案 %d 个）：%s", len(canceledProposals), reason),
			CreatedAt:  now,
		})
	})
	if err != nil {
		return StopResult{}, err
	}

	// 向在途驱动动作发送取消请求，不持有 dbMu。
	active := e.collectActiveExecutions(func(a *activeExecution) bool {
		if a.goalID != req.GoalID {
			return false
		}
		if req.ProposalID != "" && a.proposalID != req.ProposalID {
			return false
		}
		return true
	})

	var stoppedClaims, pendingClaims []string
	for _, act := range active {
		if e.cancelActiveExecution(ctx, act, reason, false) {
			stoppedClaims = append(stoppedClaims, act.claimID)
		} else {
			pendingClaims = append(pendingClaims, act.claimID)
		}
	}

	state := StopStopped
	if len(pendingClaims) > 0 {
		state = StopRequested
	}
	return StopResult{
		GoalID:            req.GoalID,
		ProposalID:        req.ProposalID,
		StopState:         state,
		CanceledProposals: canceledProposals,
		StoppedClaims:     stoppedClaims,
		PendingStopClaims: pendingClaims,
		Reason:            reason,
	}, nil
}

// ClearGoalStop 由受信用户显式解除目标级停止屏障以允许后续全新提案；已取消或已领取的旧提案永不复活。
func (e *Engine) ClearGoalStop(ctx context.Context, caller Caller, goalID string) error {
	if err := validateCaller(caller); err != nil {
		return err
	}
	if caller.Role != CallerUser {
		return fmt.Errorf("%w: 仅受信用户可解除目标停止屏障", ErrUntrustedCaller)
	}
	if err := validateRequiredID(goalID, "goal_id"); err != nil {
		return err
	}
	now := e.now()
	return e.store.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM stop_barriers WHERE barrier_key = ?`, "goal:"+goalID); err != nil {
			return err
		}
		return insertAuditTx(tx, AuditEvent{
			GoalID:    goalID,
			Kind:      "stop_barrier_cleared",
			ActorRole: caller.Role,
			ActorID:   caller.Subject,
			ClientID:  caller.ClientID,
			Summary:   "受信用户解除目标级停止屏障（历史已停止提案保持终态）",
			CreatedAt: now,
		})
	})
}

func (e *Engine) registerActive(a *activeExecution) {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	e.activeExecs[a.claimID] = a
}

func (e *Engine) unregisterActive(claimID string) {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	delete(e.activeExecs, claimID)
}

func (e *Engine) collectActiveExecutions(match func(*activeExecution) bool) []*activeExecution {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	var out []*activeExecution
	for _, a := range e.activeExecs {
		if match(a) {
			out = append(out, a)
		}
	}
	return out
}

// cancelActiveExecution 先持久化 StopRequested，再触发上下文取消和 driver.Cancel；
// 仅当驱动明确确认 Stopped==true 时才推进到 StopStopped 并返回 true。
func (e *Engine) cancelActiveExecution(ctx context.Context, act *activeExecution, reason string, revoked bool) bool {
	act.beginCancel(reason, revoked)
	defer act.endCancel()

	// 先落盘 stop_requested，确保即便此刻进程崩溃重启也能如实保留“仅请求停止”记录。
	now := e.now()
	_ = e.store.withTx(context.Background(), func(tx *sql.Tx) error {
		r, err := loadReceiptByIDTx(tx, act.receiptID)
		if err != nil {
			return nil
		}
		if r.StopState == StopNone {
			r.StopState = StopRequested
		}
		if r.StopReason == "" {
			r.StopReason = SanitizeSummary(reason)
		}
		return saveReceiptTx(tx, r, now)
	})

	act.cancelFn()
	cancelCtx, done := context.WithTimeout(ctx, defaultCancelWait)
	res, err := act.driver.Cancel(cancelCtx, CancelRequest{
		ClaimID:    act.claimID,
		ReceiptID:  act.receiptID,
		ProposalID: act.proposalID,
		GoalID:     act.goalID,
		Target:     act.target,
		Reason:     SanitizeSummary(reason),
	})
	done()

	if err == nil && res.Stopped {
		act.markStopConfirmed()
		confirmNow := e.now()
		_ = e.store.withTx(context.Background(), func(tx *sql.Tx) error {
			r, err := loadReceiptByIDTx(tx, act.receiptID)
			if err != nil {
				return nil
			}
			r.StopState = StopStopped
			if r.StopReason == "" {
				r.StopReason = SanitizeSummary(reason)
			}
			return saveReceiptTx(tx, r, confirmNow)
		})
		return true
	}
	return false
}

// --- 事后只读核对（T57） ---

// Reconcile 对中断、断线、超时、途中撤权或重启后效果未知的回执执行只读核对。
// 绝不会重放驱动 Execute，也绝不承诺撤销已生效动作；要求目标仍具备有效 observe 权限。
func (e *Engine) Reconcile(ctx context.Context, req ReconcileRequest) (Receipt, error) {
	if err := validateCaller(req.Caller); err != nil {
		return Receipt{}, err
	}
	if err := validateRequiredID(req.GoalID, "goal_id"); err != nil {
		return Receipt{}, err
	}
	if err := validateRequiredID(req.ReceiptID, "receipt_id"); err != nil {
		return Receipt{}, err
	}

	now := e.now()
	var (
		receipt  Receipt
		proposal Proposal
		drv      Driver
	)
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		r, err := loadReceiptByIDTx(tx, req.ReceiptID)
		if err != nil {
			return err
		}
		if r.GoalID != req.GoalID {
			return fmt.Errorf("%w: 回执不属于目标 %q", ErrCrossGoal, req.GoalID)
		}
		if !r.NeedsReconcile && r.EffectStatus != EffectUnknown && r.EffectStatus != EffectVerificationMismatch {
			return fmt.Errorf("%w: 回执状态为 %s / %s", ErrNotReconcilable, r.Status, r.EffectStatus)
		}
		p, _, err := loadProposalTx(tx, r.ProposalID)
		if err != nil {
			return err
		}
		// 只读核对必须校验目标具备有效的只读 ScopeObserve 权限，遵循最小权限与撤权生效边界；
		// 不受交付失配阻断屏障拦截，以便用户在核验不一致后先主动只读核对现状。
		if _, err := findMatchingGrantTx(
			tx, p.GoalID, p.GoalRevision, p.ProjectID, p.Subject,
			p.DriverID, "", p.Target, ActionVerify, ActionParams{}, ScopeObserve, nil, now,
		); err != nil {
			return err
		}
		// 核对不强绑定旧实例 ID（重启后驱动实例可能已重建），但仍需已登记启用且支持只读核验。
		d, _, err := e.registry.lookupUsable(p.DriverID, "", "", ActionVerify, ScopeObserve)
		if err != nil {
			return err
		}
		receipt = r
		proposal = p
		drv = d
		return nil
	})
	if err != nil {
		return Receipt{}, err
	}

	// 仅调用只读 Verify，绝不调用 Execute。
	verCtx, verCancel := context.WithTimeout(ctx, defaultObserveWait)
	verRes, verErr := drv.Verify(verCtx, VerifyRequest{
		GoalID:       proposal.GoalID,
		GoalRevision: proposal.GoalRevision,
		ProjectID:    proposal.ProjectID,
		ReceiptID:    receipt.ReceiptID,
		Target:       proposal.Target,
		Control:      proposal.Control,
		Expected:     proposal.Expected,
	})
	verCancel()
	if verErr != nil {
		return Receipt{}, fmt.Errorf("只读核对失败（未重放原动作）: %w", verErr)
	}

	var evRef *EvidenceRef
	var evPath string
	if verRes.Evidence != nil {
		ref, relPath, evErr := e.savePrivateEvidencePayload(proposal.GoalID, proposal.ProposalID, receipt.ReceiptID, *verRes.Evidence)
		if evErr != nil {
			return Receipt{}, evErr
		}
		evRef = &ref
		evPath = relPath
	}

	reconcileID, err := newID("rec")
	if err != nil {
		return Receipt{}, err
	}
	checkNow := e.now()
	assertions := sanitizeAssertions(verRes.Assertions)

	wasMismatch := receipt.EffectStatus == EffectVerificationMismatch
	nextEffect := EffectUnknown
	needsMore := true
	summary := SanitizeSummary(verRes.Summary)
	switch {
	case wasMismatch && len(assertions) > 0 && !allAssertionsPassed(assertions):
		nextEffect = EffectVerificationMismatch
		needsMore = false
		if summary == "" {
			summary = "只读核对仍未满足预期断言，保持外部核验不一致状态；不重放且不承诺自动撤销。"
		}
	case verRes.AppliedObserved || (verRes.Verified && len(assertions) > 0 && allAssertionsPassed(assertions)):
		nextEffect = EffectReconciledApplied
		needsMore = false
		if summary == "" {
			summary = "只读核对确认目标已体现预期变化；不重放且不承诺自动撤销。"
		}
	case verRes.NotAppliedObserved:
		nextEffect = EffectReconciledNotApplied
		needsMore = false
		if summary == "" {
			summary = "只读核对确认目标未出现预期变化；原领取保持已消耗，如需执行须发起新提案并重新批准。"
		}
	default:
		if wasMismatch {
			nextEffect = EffectVerificationMismatch
			needsMore = false
			if summary == "" {
				summary = "只读核对未证实预期成立，保持外部核验不一致状态。"
			}
		} else if summary == "" {
			summary = "只读核对仍无法确认外部效果，保持未知状态。"
		}
	}

	record := ReconciliationRecord{
		ReconcileID:      reconcileID,
		ReceiptID:        receipt.ReceiptID,
		GoalID:           receipt.GoalID,
		CheckedBy:        req.Caller,
		CheckedAt:        checkNow,
		EffectStatus:     nextEffect,
		Summary:          summary,
		Evidence:         evRef,
		Assertions:       assertions,
		RollbackPromised: false,
	}

	var updated Receipt
	err = e.store.withTx(ctx, func(tx *sql.Tx) error {
		latest, err := loadReceiptByIDTx(tx, receipt.ReceiptID)
		if err != nil {
			return err
		}
		if evRef != nil {
			if err := saveEvidenceMetaTx(tx, *evRef, evPath); err != nil {
				return err
			}
			latest.AfterEvidence = append(latest.AfterEvidence, *evRef)
		}
		if wasMismatch {
			// 历史失配回执保持原始 EffectVerificationMismatch，绝不静默覆盖不一致事实；
			// 本次主动只读核对结果完整追加在 Reconciliations 中，供用户核对后决定是否新授权重验。
			latest.NeedsReconcile = false
			latest.RollbackPromised = false
			latest.Reconciliations = append(latest.Reconciliations, record)
		} else {
			latest.EffectStatus = nextEffect
			latest.NeedsReconcile = needsMore
			latest.RollbackPromised = false
			if len(assertions) > 0 {
				latest.Assertions = assertions
			}
			latest.Reconciliations = append(latest.Reconciliations, record)
			latest.Summary = summary
		}

		recJSON, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO reconciliations(reconcile_id, receipt_id, goal_id, record_json, checked_at)
			VALUES(?, ?, ?, ?, ?)
		`, record.ReconcileID, record.ReceiptID, record.GoalID, string(recJSON), formatTime(checkNow)); err != nil {
			return err
		}
		if err := saveReceiptTx(tx, latest, checkNow); err != nil {
			return err
		}
		if err := insertAuditTx(tx, AuditEvent{
			GoalID:     latest.GoalID,
			ProposalID: latest.ProposalID,
			ReceiptID:  latest.ReceiptID,
			Kind:       "receipt_reconciled",
			ActorRole:  req.Caller.Role,
			ActorID:    req.Caller.Subject,
			ClientID:   req.Caller.ClientID,
			Action:     latest.Action,
			Status:     string(nextEffect),
			Summary:    summary,
			CreatedAt:  checkNow,
		}); err != nil {
			return err
		}
		updated = latest
		return nil
	})
	if err != nil {
		return Receipt{}, err
	}
	return updated, nil
}

// --- 查询回执、模型安全视图、私有证据与审计 ---

// GetReceipt 按目标隔离查询完整脱敏回执（不含用户输入明文、凭据与截图字节）。
func (e *Engine) GetReceipt(ctx context.Context, caller Caller, goalID, receiptID string) (Receipt, error) {
	if err := validateCaller(caller); err != nil {
		return Receipt{}, err
	}
	if err := validateRequiredID(goalID, "goal_id"); err != nil {
		return Receipt{}, err
	}
	if err := validateRequiredID(receiptID, "receipt_id"); err != nil {
		return Receipt{}, err
	}
	var out Receipt
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		r, err := loadReceiptByIDTx(tx, receiptID)
		if err != nil {
			return err
		}
		if r.GoalID != goalID {
			return fmt.Errorf("%w: 回执不属于目标 %q", ErrCrossGoal, goalID)
		}
		out = r
		return nil
	})
	return out, err
}

// GetReceiptByProposal 按目标与提案编号查询回执。
func (e *Engine) GetReceiptByProposal(ctx context.Context, caller Caller, goalID, proposalID string) (Receipt, error) {
	if err := validateCaller(caller); err != nil {
		return Receipt{}, err
	}
	if err := validateRequiredID(goalID, "goal_id"); err != nil {
		return Receipt{}, err
	}
	if err := validateRequiredID(proposalID, "proposal_id"); err != nil {
		return Receipt{}, err
	}
	var out Receipt
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		r, ok, err := loadReceiptByProposalTx(tx, proposalID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if r.GoalID != goalID {
			return fmt.Errorf("%w: 回执不属于目标 %q", ErrCrossGoal, goalID)
		}
		out = r
		return nil
	})
	return out, err
}

// GetModelReceipt 返回专供模型或 MCP 工具读取的最小安全回执视图：
// 剥离截图字节、私有路径、用户敏感明文与凭据，仅保留受控结果摘要与证据编号。
func (e *Engine) GetModelReceipt(ctx context.Context, caller Caller, goalID, receiptID string) (ModelReceipt, error) {
	r, err := e.GetReceipt(ctx, caller, goalID, receiptID)
	if err != nil {
		return ModelReceipt{}, err
	}
	evIDs := make([]string, 0, len(r.BeforeEvidence)+len(r.AfterEvidence))
	for _, ev := range r.BeforeEvidence {
		evIDs = append(evIDs, ev.EvidenceID)
	}
	for _, ev := range r.AfterEvidence {
		evIDs = append(evIDs, ev.EvidenceID)
	}
	return ModelReceipt{
		ReceiptID:        r.ReceiptID,
		ProposalID:       r.ProposalID,
		GoalID:           r.GoalID,
		GoalRevision:     r.GoalRevision,
		RunID:            r.RunID,
		StepID:           r.StepID,
		DriverID:         r.DriverID,
		DriverVersion:    r.DriverVersion,
		Action:           r.Action,
		ParamsDigest:     r.ParamsDigest,
		ParamsSummary:    r.ParamsSummary,
		Delivery:         cloneDeliveryBinding(r.Delivery),
		Status:           r.Status,
		EffectStatus:     r.EffectStatus,
		StopState:        r.StopState,
		StopReason:       r.StopReason,
		NeedsReconcile:   r.NeedsReconcile,
		RollbackPromised: r.RollbackPromised,
		Summary:          r.Summary,
		ErrorCode:        r.ErrorCode,
		Assertions:       r.Assertions,
		EvidenceIDs:      evIDs,
		StartedAt:        r.StartedAt,
		FinishedAt:       r.FinishedAt,
	}, nil
}

// ListReceipts 按目标查询执行回执列表。
func (e *Engine) ListReceipts(ctx context.Context, caller Caller, filter ListReceiptsFilter) ([]Receipt, error) {
	if err := validateCaller(caller); err != nil {
		return nil, err
	}
	if err := validateRequiredID(filter.GoalID, "goal_id"); err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	wantDeliveryID := strings.TrimSpace(filter.DeliveryID)
	var out []Receipt
	err := e.store.withRead(func(db *sql.DB) error {
		query := `SELECT receipt_json FROM receipts WHERE goal_id = ?`
		args := []any{filter.GoalID}
		if filter.ProposalID != "" {
			query += ` AND proposal_id = ?`
			args = append(args, filter.ProposalID)
		}
		if filter.RunID != "" {
			query += ` AND run_id = ?`
			args = append(args, filter.RunID)
		}
		if wantDeliveryID != "" {
			query += ` AND delivery_id = ?`
			args = append(args, wantDeliveryID)
		}
		if filter.DeliveryVersion > 0 {
			query += ` AND delivery_version = ?`
			args = append(args, filter.DeliveryVersion)
		}
		query += ` ORDER BY started_at_ns DESC, has_finished DESC, finished_at_ns DESC, receipt_id DESC LIMIT ?`
		args = append(args, limit)
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			var r Receipt
			if err := json.Unmarshal([]byte(raw), &r); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// ReadEvidence 按目标隔离读取私有证据正文：
// 1. 禁止跨目标读取；
// 2. 禁止工具/模型调用方直接读取截图正文；
// 3. 截图正文读取前必须实时校验当前目标仍持有未撤销、未过期的 ScopeScreenshot 授权。
func (e *Engine) ReadEvidence(ctx context.Context, req ReadEvidenceRequest) (ReadEvidenceResult, error) {
	if err := validateCaller(req.Caller); err != nil {
		return ReadEvidenceResult{}, err
	}
	if err := validateRequiredID(req.GoalID, "goal_id"); err != nil {
		return ReadEvidenceResult{}, err
	}
	if err := validateRequiredID(req.EvidenceID, "evidence_id"); err != nil {
		return ReadEvidenceResult{}, err
	}

	now := e.now()
	var meta storedEvidenceMeta
	err := e.store.withTx(ctx, func(tx *sql.Tx) error {
		loaded, err := loadEvidenceMetaTx(tx, req.EvidenceID)
		if err != nil {
			return err
		}
		if loaded.Ref.GoalID != req.GoalID {
			return fmt.Errorf("%w: 证据不属于目标 %q", ErrCrossGoal, req.GoalID)
		}
		if loaded.Ref.Kind == EvidenceScreenshot && req.Caller.Role == CallerTool {
			return fmt.Errorf("%w: 禁止向工具调用方或模型直接返回截图正文", ErrForbidden)
		}

		requiredScope := ScopeObserve
		if loaded.Ref.Kind == EvidenceScreenshot {
			requiredScope = ScopeScreenshot
		}
		grants, err := loadGrantsByGoalTx(tx, req.GoalID)
		if err != nil {
			return err
		}
		if !hasActiveScopeGrant(grants, req.Caller, requiredScope, now) {
			return fmt.Errorf("%w: 目标 %q 缺少有效的 %q 权限，禁止读取证据正文", ErrPermissionRevoked, req.GoalID, requiredScope)
		}
		meta = loaded
		return nil
	})
	if err != nil {
		return ReadEvidenceResult{}, err
	}

	payload, err := e.vault.read(meta.RelPath, meta.Ref.SHA256)
	if err != nil {
		return ReadEvidenceResult{}, err
	}
	return ReadEvidenceResult{
		Ref:     meta.Ref,
		Payload: payload,
	}, nil
}

func hasActiveScopeGrant(grants []Grant, caller Caller, required Scope, now time.Time) bool {
	for _, g := range grants {
		if g.Status != GrantActive || !now.Before(g.ExpiresAt) {
			continue
		}
		if caller.Role == CallerUser && g.Subject != caller.Subject {
			continue
		}
		if slices.Contains(g.Scopes, required) {
			return true
		}
	}
	return false
}

// ListAuditEvents 按目标查询脱敏审计日志。
func (e *Engine) ListAuditEvents(ctx context.Context, caller Caller, filter ListAuditFilter) ([]AuditEvent, error) {
	if err := validateCaller(caller); err != nil {
		return nil, err
	}
	if err := validateRequiredID(filter.GoalID, "goal_id"); err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var out []AuditEvent
	err := e.store.withRead(func(db *sql.DB) error {
		query := `SELECT event_json FROM audit_events WHERE goal_id = ?`
		args := []any{filter.GoalID}
		if filter.ProposalID != "" {
			query += ` AND proposal_id = ?`
			args = append(args, filter.ProposalID)
		}
		query += ` ORDER BY created_at ASC LIMIT ?`
		args = append(args, limit)
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			var ev AuditEvent
			if err := json.Unmarshal([]byte(raw), &ev); err != nil {
				return err
			}
			out = append(out, ev)
		}
		return rows.Err()
	})
	return out, err
}

func (e *Engine) savePrivateEvidencePayload(
	goalID, proposalID, receiptID string,
	payload EvidencePayload,
) (EvidenceRef, string, error) {
	kind := payload.Kind
	if !kind.Known() {
		kind = EvidenceObservation
	}
	mediaType := strings.TrimSpace(payload.MediaType)
	if mediaType == "" {
		if kind == EvidenceScreenshot {
			mediaType = "image/png"
		} else {
			mediaType = "application/json"
		}
	}
	evID, err := newID("evd")
	if err != nil {
		return EvidenceRef{}, "", err
	}
	relPath, digest, size, err := e.vault.save(goalID, evID, payload.Data)
	if err != nil {
		return EvidenceRef{}, "", err
	}
	captured := payload.CapturedAt
	if captured.IsZero() {
		captured = e.now()
	}
	ref := EvidenceRef{
		EvidenceID:     evID,
		GoalID:         goalID,
		ProposalID:     proposalID,
		ReceiptID:      receiptID,
		Kind:           kind,
		MediaType:      mediaType,
		ByteSize:       size,
		SHA256:         digest,
		Summary:        SanitizeSummary(payload.Summary),
		ObservationRef: normalizeObservationRef(payload.ObservationRef),
		CapturedAt:     captured.UTC(),
	}
	return ref, relPath, nil
}

func sanitizeAssertions(in []AssertionResult) []AssertionResult {
	if len(in) == 0 {
		return nil
	}
	out := make([]AssertionResult, 0, len(in))
	for _, a := range in {
		out = append(out, AssertionResult{
			ID:          strings.TrimSpace(a.ID),
			Kind:        strings.TrimSpace(a.Kind),
			ControlID:   strings.TrimSpace(a.ControlID),
			Passed:      a.Passed,
			Summary:     SanitizeSummary(a.Summary),
			ActualHash:  strings.TrimSpace(a.ActualHash),
			EvaluatedAt: a.EvaluatedAt.UTC(),
		})
	}
	return out
}

func allAssertionsPassed(results []AssertionResult) bool {
	for _, r := range results {
		if !r.Passed {
			return false
		}
	}
	return true
}
