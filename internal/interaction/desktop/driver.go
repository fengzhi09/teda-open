package desktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"teda/internal/interaction"
)

var (
	_ interaction.Driver = (*Driver)(nil)

	pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
)

type bindingEntry struct {
	binding       WindowBinding
	obsSeq        uint64
	lastObs       interaction.ObservationRef
	revokedScopes map[interaction.Scope]string
}

type executedClaimRecord struct {
	driverReceiptID string
	applied         bool
	notApplied      bool
	summary         string
}

type inFlightExec struct {
	id            string
	claimID       string
	receiptID     string
	proposalID    string
	goalID        string
	contextID     string
	requiredScope interaction.Scope
	cancel        context.CancelFunc
	dispatched    atomic.Bool
	done          chan struct{}
}

// Driver 实现 interaction.Driver 契约，并为受信宿主提供窗口绑定、授权聚焦、撤权与进程回收接口。
type Driver struct {
	descriptor         interaction.DriverDescriptor
	platform           PlatformInfo
	backend            Backend
	ownsBackend        bool
	commandTimeout     time.Duration
	maxTextBytes       int
	maxReadBytes       int
	maxScreenshotBytes int
	now                func() time.Time

	mu                sync.Mutex
	closed            bool
	bindings          map[string]*bindingEntry // contextID -> bindingEntry
	revokedGoals      map[string]string        // goalID -> reason
	canceledClaims    map[string]string        // claimID -> reason
	canceledProposals map[string]string        // proposalID -> reason
	executedClaims    map[string]executedClaimRecord
	inFlight          map[string]*inFlightExec

	seq atomic.Uint64
}

// NewDriver 构造受限原生桌面驱动实例。
// 当未显式配置有效显示会话或当前平台不受支持时，构造仍可成功以便只读查询 Descriptor/Status，
// 但任何实际观察与动作都将明确返回 interaction.ErrDriverUnavailable，且不启动子进程。
func NewDriver(cfg Config) (*Driver, error) {
	driverID := strings.TrimSpace(cfg.DriverID)
	if driverID == "" {
		driverID = DefaultDriverID
	}
	version := strings.TrimSpace(cfg.DriverVersion)
	if version == "" {
		version = DefaultDriverVersion
	}
	instanceID := strings.TrimSpace(cfg.InstanceID)
	if instanceID == "" {
		instanceID = "desk-" + randomHex(8)
	}
	timeout := cfg.CommandTimeout
	if timeout <= 0 {
		timeout = DefaultCommandTimeout
	}
	if timeout > MaxCommandTimeout {
		timeout = MaxCommandTimeout
	}
	maxText := cfg.MaxTextBytes
	if maxText <= 0 {
		maxText = DefaultMaxTextBytes
	}
	maxRead := cfg.MaxReadBytes
	if maxRead <= 0 {
		maxRead = DefaultMaxReadBytes
	}
	maxShot := cfg.MaxScreenshotBytes
	if maxShot <= 0 {
		maxShot = DefaultMaxScreenshotBytes
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	backend := cfg.Backend
	ownsBackend := false
	if backend == nil {
		var err error
		backend, err = newPlatformBackend(cfg)
		if err != nil {
			return nil, err
		}
		ownsBackend = true
	}

	desc := interaction.DriverDescriptor{
		ID:         driverID,
		Kind:       interaction.DriverDesktop,
		Version:    version,
		InstanceID: instanceID,
		Title:      "Linux 原生桌面受限驱动 (X11/AT-SPI)",
		Summary:    "仅限获授权单窗口的局部观察、局部截图、安全控件点击与非敏感草稿输入（首验 linux/arm64 隔离 X11/AT-SPI，不宣称支持其他平台或 Wayland）",
		Actions: []interaction.ActionKind{
			interaction.ActionRead,
			interaction.ActionScreenshot,
			interaction.ActionClick,
			interaction.ActionInput,
			interaction.ActionVerify,
		},
		Scopes: []interaction.Scope{
			interaction.ScopeObserve,
			interaction.ScopeScreenshot,
			interaction.ScopeInteract,
		},
	}

	return &Driver{
		descriptor:         desc,
		platform:           CurrentPlatformInfo(),
		backend:            backend,
		ownsBackend:        ownsBackend,
		commandTimeout:     timeout,
		maxTextBytes:       maxText,
		maxReadBytes:       maxRead,
		maxScreenshotBytes: maxShot,
		now:                nowFn,
		bindings:           make(map[string]*bindingEntry),
		revokedGoals:       make(map[string]string),
		canceledClaims:     make(map[string]string),
		canceledProposals:  make(map[string]string),
		executedClaims:     make(map[string]executedClaimRecord),
		inFlight:           make(map[string]*inFlightExec),
	}, nil
}

// Descriptor 返回驱动静态描述、版本、实例号与封闭能力集合。
func (d *Driver) Descriptor() interaction.DriverDescriptor {
	desc := d.descriptor
	desc.Actions = append([]interaction.ActionKind(nil), d.descriptor.Actions...)
	desc.Scopes = append([]interaction.Scope(nil), d.descriptor.Scopes...)
	return desc
}

// PlatformInfo 返回当前平台支持状态与明确限制说明。
func (d *Driver) PlatformInfo() PlatformInfo {
	info := d.platform
	info.Limitations = append([]string(nil), d.platform.Limitations...)
	return info
}

// Probe 探测底层受限显示会话与 AT-SPI 可访问性服务是否可用。
func (d *Driver) Probe(ctx context.Context) (SessionInfo, error) {
	if d.isClosed() {
		return SessionInfo{Available: false, Reason: interaction.ErrClosed.Error()}, interaction.ErrClosed
	}
	return d.backend.Probe(ctx)
}

// Status 返回面向前端、MCP 工具发现与运维的驱动状态视图。
func (d *Driver) Status(ctx context.Context) interaction.DriverStatus {
	if d.isClosed() {
		return interaction.DriverStatus{
			Descriptor: d.Descriptor(),
			Enabled:    false,
			Available:  false,
		}
	}
	info, err := d.backend.Probe(ctx)
	return interaction.DriverStatus{
		Descriptor: d.Descriptor(),
		Enabled:    true,
		Available:  err == nil && info.Available,
	}
}

// WorkerPID 若使用 Linux 独立受限子进程，返回其当前存活 PID（无存活进程或非本机后端返回 0）。
func (d *Driver) WorkerPID() int {
	type pidProvider interface {
		WorkerPID() int
	}
	if p, ok := d.backend.(pidProvider); ok {
		return p.WorkerPID()
	}
	return 0
}

// Close 中止在途操作并回收受限子进程与隔离资源。
func (d *Driver) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	active := make([]*inFlightExec, 0, len(d.inFlight))
	for _, inf := range d.inFlight {
		active = append(active, inf)
	}
	d.mu.Unlock()

	for _, inf := range active {
		inf.cancel()
	}
	var err error
	if d.backend != nil {
		_ = d.backend.AbortInFlight()
		if d.ownsBackend {
			err = d.backend.Close()
		}
	}
	for _, inf := range active {
		select {
		case <-inf.done:
		case <-time.After(2 * time.Second):
		}
	}
	return err
}

// BindWindow 由受信宿主在用户选窗后将单一非敏感原生窗口绑定到目标隔离上下文。
func (d *Driver) BindWindow(ctx context.Context, req BindWindowRequest) (WindowBinding, error) {
	if d.isClosed() {
		return WindowBinding{}, interaction.ErrClosed
	}
	if req.SelectedBy.Role != interaction.CallerUser && req.SelectedBy.Role != interaction.CallerHost {
		return WindowBinding{}, fmt.Errorf("%w: 仅受信用户或宿主可绑定原生窗口（禁止工具调用方自行选窗）", interaction.ErrUntrustedCaller)
	}
	if strings.TrimSpace(req.SelectedBy.Subject) == "" {
		return WindowBinding{}, fmt.Errorf("%w: 选窗主体 Subject 不能为空", interaction.ErrInvalidInput)
	}
	goalID := strings.TrimSpace(req.GoalID)
	contextID := strings.TrimSpace(req.ContextID)
	if goalID == "" || contextID == "" {
		return WindowBinding{}, fmt.Errorf("%w: GoalID 与 ContextID 均不能为空", interaction.ErrInvalidInput)
	}
	normWID, err := NormalizeWindowID(req.WindowID)
	if err != nil {
		return WindowBinding{}, err
	}
	scopes, err := ValidateGrantedScopes(req.GrantedScopes)
	if err != nil {
		return WindowBinding{}, err
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return WindowBinding{}, interaction.ErrClosed
	}
	if reason, revoked := d.revokedGoals[goalID]; revoked {
		d.mu.Unlock()
		return WindowBinding{}, fmt.Errorf("%w: 目标授权已撤销 (%s)", interaction.ErrPermissionRevoked, reason)
	}
	if existing, ok := d.bindings[contextID]; ok && existing.binding.GoalID != goalID {
		d.mu.Unlock()
		return WindowBinding{}, fmt.Errorf("%w: 上下文 %q 已被其他目标绑定", interaction.ErrCrossGoal, contextID)
	}
	for _, entry := range d.bindings {
		if !entry.binding.Revoked && entry.binding.WindowID == normWID && entry.binding.GoalID != goalID {
			d.mu.Unlock()
			return WindowBinding{}, fmt.Errorf("%w: 原生窗口 %s 已被其他目标绑定，禁止跨目标共享", interaction.ErrCrossGoal, normWID)
		}
	}
	d.mu.Unlock()

	if _, err := d.backend.Probe(ctx); err != nil {
		return WindowBinding{}, err
	}
	snap, err := d.backend.InspectWindow(ctx, InspectWindowRequest{
		WindowID:        normWID,
		ExpectedPID:     req.ExpectedPID,
		IncludeControls: true,
		MaxReadBytes:    d.maxReadBytes,
	})
	if err != nil {
		return WindowBinding{}, err
	}
	snap = SanitizeWindowSnapshot(snap)
	if !snap.Exists || !snap.Viewable {
		return WindowBinding{}, fmt.Errorf("%w: 目标原生窗口 %s 不存在或不可见", interaction.ErrTargetOutOfScope, normWID)
	}
	if !snap.ATSPIAvailable {
		return WindowBinding{}, fmt.Errorf("%w: AT-SPI 可访问性服务不可用，无法可靠校验安全控件", interaction.ErrDriverUnavailable)
	}
	if snap.AmbiguousWindow {
		return WindowBinding{}, fmt.Errorf("%w: 同进程存在同名同位置歧义窗口，拒绝绑定", interaction.ErrContextDrifted)
	}
	if snap.ProcessID <= 0 {
		return WindowBinding{}, fmt.Errorf("%w: 无法核实目标窗口所属进程 PID，拒绝绑定", interaction.ErrTargetOutOfScope)
	}
	if strings.TrimSpace(snap.AppID) == "" {
		return WindowBinding{}, fmt.Errorf("%w: 无法核实目标窗口应用标识 AppID，拒绝绑定", interaction.ErrTargetOutOfScope)
	}
	if denied, reason := CheckDeniedApp(snap.AppID, snap.WMClass, snap.ProcessComm, snap.WindowTitle); denied {
		return WindowBinding{}, fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, reason)
	}
	if req.ExpectedPID > 0 && snap.ProcessID != req.ExpectedPID {
		return WindowBinding{}, fmt.Errorf("%w: 窗口实际进程 PID (%d) 与预期 (%d) 不一致", interaction.ErrTargetOutOfScope, snap.ProcessID, req.ExpectedPID)
	}
	if strings.TrimSpace(req.ExpectedAppID) != "" && !strings.EqualFold(snap.AppID, strings.TrimSpace(req.ExpectedAppID)) {
		return WindowBinding{}, fmt.Errorf("%w: 窗口实际应用 (%s) 与预期 (%s) 不一致", interaction.ErrTargetOutOfScope, snap.AppID, req.ExpectedAppID)
	}
	if req.ExpectedTitle != "" && snap.WindowTitle != req.ExpectedTitle {
		return WindowBinding{}, fmt.Errorf("%w: 窗口实际标题与预期不一致", interaction.ErrTargetOutOfScope)
	}

	var allowedControls []string
	if len(req.AllowedControls) > 0 {
		seen := make(map[string]bool, len(req.AllowedControls))
		for _, cid := range req.AllowedControls {
			cid = strings.TrimSpace(cid)
			if cid == "" || seen[cid] {
				continue
			}
			ctrl, matched, reason := MatchControl(interaction.ControlRef{ControlID: cid}, snap.Controls)
			if !matched {
				return WindowBinding{}, fmt.Errorf("%w: 指定白名单控件 %q 不存在: %s", interaction.ErrInvalidInput, cid, reason)
			}
			sens, unknown, sReason := ClassifyControlSensitivity(interaction.ControlRef{ControlID: cid}, ctrl)
			if sens {
				return WindowBinding{}, fmt.Errorf("%w: 禁止将敏感控件 %q 加入白名单: %s", interaction.ErrSensitiveTargetRejected, cid, sReason)
			}
			if unknown {
				return WindowBinding{}, fmt.Errorf("%w: 禁止将未知角色控件 %q 加入白名单: %s", interaction.ErrInvalidInput, cid, sReason)
			}
			seen[cid] = true
			allowedControls = append(allowedControls, ctrl.ControlID)
		}
	}

	now := d.now().UTC()
	obsRef := interaction.ObservationRef{
		ObservationID: fmt.Sprintf("obs-%s-%d", randomHex(4), 1),
		Revision:      "obs-1",
		Digest:        ComputeObservationDigest(snap),
		ObservedAt:    now,
	}

	binding := WindowBinding{
		BindingID:          "bind-" + randomHex(8),
		GoalID:             goalID,
		ContextID:          contextID,
		AppID:              snap.AppID,
		ProcessID:          snap.ProcessID,
		ProcessStartTicks:  snap.ProcessStartTicks,
		ProcessComm:        snap.ProcessComm,
		WindowID:           snap.WindowID,
		WindowTitle:        snap.WindowTitle,
		GrantedScopes:      scopes,
		AllowedControls:    allowedControls,
		AllowFocus:         req.AllowFocus,
		SelectedBy:         req.SelectedBy,
		InitialObservation: obsRef,
		BoundAt:            now,
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return WindowBinding{}, interaction.ErrClosed
	}
	if reason, revoked := d.revokedGoals[goalID]; revoked {
		return WindowBinding{}, fmt.Errorf("%w: 目标授权已撤销 (%s)", interaction.ErrPermissionRevoked, reason)
	}
	obsSeq := uint64(1)
	if existing, ok := d.bindings[contextID]; ok {
		if existing.binding.GoalID != goalID {
			return WindowBinding{}, fmt.Errorf("%w: 上下文 %q 已被其他目标绑定", interaction.ErrCrossGoal, contextID)
		}
		if !existing.binding.Revoked &&
			existing.binding.WindowID == binding.WindowID &&
			existing.binding.ProcessID == binding.ProcessID &&
			existing.binding.ProcessStartTicks == binding.ProcessStartTicks {
			if existing.lastObs.Digest == obsRef.Digest && existing.lastObs.Revision != "" {
				obsSeq = existing.obsSeq
				obsRef = existing.lastObs
				obsRef.ObservedAt = now
			} else {
				obsSeq = existing.obsSeq + 1
				obsRef = interaction.ObservationRef{
					ObservationID: fmt.Sprintf("obs-%s-%d", randomHex(4), obsSeq),
					Revision:      fmt.Sprintf("obs-%d", obsSeq),
					Digest:        obsRef.Digest,
					ObservedAt:    now,
				}
			}
			binding.InitialObservation = obsRef
		}
	}
	d.bindings[contextID] = &bindingEntry{
		binding:       cloneBinding(binding),
		obsSeq:        obsSeq,
		lastObs:       obsRef,
		revokedScopes: make(map[interaction.Scope]string),
	}
	return cloneBinding(binding), nil
}

// ListBindings 仅列出指定目标已建立的窗口绑定（严禁枚举未绑定或跨目标窗口）。
func (d *Driver) ListBindings(goalID string) []WindowBinding {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]WindowBinding, 0)
	for _, entry := range d.bindings {
		if entry.binding.GoalID == goalID {
			out = append(out, cloneBinding(entry.binding))
		}
	}
	return out
}

// CurrentObservation 返回指定目标与上下文在当前进程中的最新只读观察引用；未绑定、跨目标或已撤销返回 false。
func (d *Driver) CurrentObservation(goalID, contextID string) (interaction.ObservationRef, bool) {
	goalID = strings.TrimSpace(goalID)
	contextID = strings.TrimSpace(contextID)
	if goalID == "" || contextID == "" {
		return interaction.ObservationRef{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return interaction.ObservationRef{}, false
	}
	entry, ok := d.bindings[contextID]
	if !ok || entry.binding.GoalID != goalID || entry.binding.Revoked {
		return interaction.ObservationRef{}, false
	}
	return entry.lastObs, true
}

// VerifyBindingLive 对单个已绑定原生窗口执行零副作用的实时进程/窗口身份与观察新鲜度核验。
// 仅核验指定单个窗口，绝不枚举其他窗口、不改变焦点、不推进观察修订也不产生 UI 副作用。
func (d *Driver) VerifyBindingLive(ctx context.Context, req VerifyBindingRequest) (WindowBinding, WindowSnapshot, interaction.ObservationRef, error) {
	if d.isClosed() {
		return WindowBinding{}, WindowSnapshot{}, interaction.ObservationRef{}, interaction.ErrClosed
	}
	binding, lastObs, err := d.resolveAuthorizedBinding(req.GoalID, req.Target, req.RequiredScope)
	if err != nil {
		return WindowBinding{}, WindowSnapshot{}, interaction.ObservationRef{}, err
	}
	includeControls := req.IncludeControls || strings.TrimSpace(req.Target.ObservationRef.Digest) != ""
	inspectCtx, cancel := d.deriveExecContext(ctx, 0)
	defer cancel()

	snap, err := d.backend.InspectWindow(inspectCtx, InspectWindowRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		IncludeControls:    includeControls,
		MaxReadBytes:       d.maxReadBytes,
	})
	if err != nil {
		return binding, WindowSnapshot{}, lastObs, err
	}
	snap = SanitizeWindowSnapshot(snap)
	if matched, drift, sensitiveApp := d.checkLiveIdentity(binding, snap); !matched {
		if sensitiveApp {
			return binding, snap, lastObs, fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, drift)
		}
		return binding, snap, lastObs, fmt.Errorf("%w: %s", interaction.ErrContextDrifted, drift)
	}
	if err := checkObservationFreshness(req.Target.ObservationRef, lastObs, snap, includeControls); err != nil {
		return binding, snap, lastObs, err
	}
	return binding, snap, lastObs, nil
}

// RevokeBinding 撤销单个目标窗口绑定并立即中止该绑定下的全部在途操作。
func (d *Driver) RevokeBinding(goalID, contextID, reason string) error {
	goalID = strings.TrimSpace(goalID)
	contextID = strings.TrimSpace(contextID)
	if goalID == "" || contextID == "" {
		return fmt.Errorf("%w: GoalID 与 ContextID 不能为空", interaction.ErrInvalidInput)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "宿主已撤销窗口绑定授权"
	}

	d.mu.Lock()
	entry, ok := d.bindings[contextID]
	if !ok {
		d.mu.Unlock()
		return interaction.ErrNotFound
	}
	if entry.binding.GoalID != goalID {
		d.mu.Unlock()
		return interaction.ErrCrossGoal
	}
	now := d.now().UTC()
	entry.binding.Revoked = true
	entry.binding.RevokedAt = &now
	entry.binding.RevokedReason = reason

	toCancel := d.collectInFlightLocked(func(inf *inFlightExec) bool {
		return inf.goalID == goalID && inf.contextID == contextID
	})
	d.mu.Unlock()

	d.abortInFlightList(toCancel)
	return nil
}

// RevokeScope 撤销指定窗口绑定的单个独立权限作用域（如 screenshot 或 interact），并中止受影响的在途操作。
func (d *Driver) RevokeScope(goalID, contextID string, scope interaction.Scope, reason string) error {
	goalID = strings.TrimSpace(goalID)
	contextID = strings.TrimSpace(contextID)
	if goalID == "" || contextID == "" || !scope.Known() {
		return interaction.ErrInvalidInput
	}
	if strings.TrimSpace(reason) == "" {
		reason = fmt.Sprintf("权限作用域 %s 已撤销", scope)
	}

	d.mu.Lock()
	entry, ok := d.bindings[contextID]
	if !ok {
		d.mu.Unlock()
		return interaction.ErrNotFound
	}
	if entry.binding.GoalID != goalID {
		d.mu.Unlock()
		return interaction.ErrCrossGoal
	}
	entry.revokedScopes[scope] = reason
	filtered := make([]interaction.Scope, 0, len(entry.binding.GrantedScopes))
	for _, s := range entry.binding.GrantedScopes {
		if s != scope {
			filtered = append(filtered, s)
		}
	}
	entry.binding.GrantedScopes = filtered

	toCancel := d.collectInFlightLocked(func(inf *inFlightExec) bool {
		return inf.goalID == goalID && inf.contextID == contextID && inf.requiredScope == scope
	})
	d.mu.Unlock()

	d.abortInFlightList(toCancel)
	return nil
}

// RevokeGoal 撤销整项目标下的全部桌面授权并立即中止所有在途动作。
func (d *Driver) RevokeGoal(goalID, reason string) error {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" {
		return interaction.ErrInvalidInput
	}
	if strings.TrimSpace(reason) == "" {
		reason = "目标桌面授权已撤销"
	}

	d.mu.Lock()
	now := d.now().UTC()
	d.revokedGoals[goalID] = reason
	for _, entry := range d.bindings {
		if entry.binding.GoalID == goalID {
			entry.binding.Revoked = true
			entry.binding.RevokedAt = &now
			entry.binding.RevokedReason = reason
		}
	}
	toCancel := d.collectInFlightLocked(func(inf *inFlightExec) bool {
		return inf.goalID == goalID
	})
	d.mu.Unlock()

	d.abortInFlightList(toCancel)
	return nil
}

// FocusWindow 在授权范围内聚焦已绑定的目标窗口。
// 若其他应用窗口当前持有焦点或目标窗口被遮挡，明确拒绝抢焦并返回 ErrContextDrifted。
func (d *Driver) FocusWindow(ctx context.Context, req FocusRequest) (interaction.ObserveResult, error) {
	if d.isClosed() {
		return interaction.ObserveResult{}, interaction.ErrClosed
	}
	binding, _, err := d.resolveAuthorizedBinding(req.GoalID, req.Target, interaction.ScopeInteract)
	if err != nil {
		return interaction.ObserveResult{}, err
	}
	if !binding.AllowFocus {
		return interaction.ObserveResult{}, fmt.Errorf("%w: 当前窗口绑定未授权聚焦操作", interaction.ErrScopeDenied)
	}

	snap, err := d.backend.InspectWindow(ctx, InspectWindowRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		IncludeControls:    false,
	})
	if err != nil {
		return interaction.ObserveResult{}, err
	}
	snap = SanitizeWindowSnapshot(snap)
	if matched, drift, sensitive := d.checkLiveIdentity(binding, snap); !matched {
		res := interaction.ObserveResult{
			TargetMatched: false,
			Focused:       snap.Focused,
			Obscured:      snap.Obscured,
			DriftReason:   drift,
			CurrentTarget: snapshotToTargetRef(binding.ContextID, snap, interaction.ObservationRef{}),
			Summary:       drift,
		}
		if sensitive {
			return res, fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, drift)
		}
		return res, fmt.Errorf("%w: %s", interaction.ErrContextDrifted, drift)
	}
	if snap.Obscured {
		drift := fmt.Sprintf("目标窗口被上方窗口 (%s) 遮挡，拒绝聚焦", strings.Join(snap.ObscuringWindows, ","))
		return interaction.ObserveResult{
			TargetMatched: true,
			Focused:       snap.Focused,
			Obscured:      true,
			DriftReason:   drift,
			CurrentTarget: snapshotToTargetRef(binding.ContextID, snap, interaction.ObservationRef{}),
			Summary:       drift,
		}, fmt.Errorf("%w: %s", interaction.ErrContextDrifted, drift)
	}
	if snap.FocusedByOther {
		drift := fmt.Sprintf("另一窗口 (%s) 当前持有焦点，拒绝抢焦", snap.FocusedWindowID)
		return interaction.ObserveResult{
			TargetMatched: true,
			Focused:       false,
			Obscured:      snap.Obscured,
			DriftReason:   drift,
			CurrentTarget: snapshotToTargetRef(binding.ContextID, snap, interaction.ObservationRef{}),
			Summary:       drift,
		}, fmt.Errorf("%w: %s", interaction.ErrContextDrifted, drift)
	}

	focusedSnap, err := d.backend.FocusWindow(ctx, FocusWindowRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
	})
	if err != nil {
		return interaction.ObserveResult{}, err
	}
	focusedSnap = SanitizeWindowSnapshot(focusedSnap)
	if !focusedSnap.Focused {
		return interaction.ObserveResult{
			TargetMatched: true,
			Focused:       false,
			Obscured:      focusedSnap.Obscured,
			DriftReason:   "聚焦后重读核验未获得焦点",
		}, fmt.Errorf("%w: 聚焦后重读核验未获得焦点", interaction.ErrContextDrifted)
	}

	obsRef := d.advanceObservation(binding.ContextID, focusedSnap)
	ev := d.buildObservationEvidence(binding, focusedSnap, nil, obsRef, "授权聚焦目标窗口并完成重读核验")
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		Obscured:       focusedSnap.Obscured,
		CurrentTarget:  snapshotToTargetRef(binding.ContextID, focusedSnap, obsRef),
		Summary:        fmt.Sprintf("已聚焦获授权窗口 %s (%s)", focusedSnap.WindowID, focusedSnap.AppID),
		Evidence:       &ev,
	}, nil
}

// Observe 对已绑定单一目标原生窗口执行无副作用的只读定位、焦点/遮挡检测与控件安全检查。
func (d *Driver) Observe(ctx context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	if d.isClosed() {
		return interaction.ObserveResult{}, interaction.ErrClosed
	}
	binding, _, err := d.resolveAuthorizedBinding(req.GoalID, req.Target, interaction.ScopeObserve)
	if err != nil {
		return interaction.ObserveResult{}, err
	}

	snap, err := d.backend.InspectWindow(ctx, InspectWindowRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		IncludeControls:    true,
		MaxReadBytes:       d.maxReadBytes,
	})
	if err != nil {
		return interaction.ObserveResult{}, err
	}
	snap = SanitizeWindowSnapshot(snap)

	res := interaction.ObserveResult{
		Focused:  snap.Focused,
		Obscured: snap.Obscured,
	}

	matched, drift, sensitiveApp := d.checkLiveIdentity(binding, snap)
	if !matched {
		res.TargetMatched = false
		res.ControlMatched = false
		res.DriftReason = drift
		res.CurrentTarget = snapshotToTargetRef(binding.ContextID, snap, interaction.ObservationRef{})
		res.Summary = drift
		if sensitiveApp {
			return res, fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, drift)
		}
		return res, nil
	}
	res.TargetMatched = true

	var matchedCtrl *ControlSnapshot
	if hasControlQuery(req.Control) {
		ctrl, ok, reason := MatchControl(req.Control, snap.Controls)
		if !ok {
			res.ControlMatched = false
			res.DriftReason = appendDrift(res.DriftReason, reason)
		} else {
			matchedCtrl = &ctrl
			res.ControlMatched = true
			res.CurrentControl = controlToRef(ctrl)
			sens, unknown, sReason := ClassifyControlSensitivity(req.Control, ctrl)
			if sens {
				res.ControlSensitive = true
				res.CurrentControl.Sensitive = true
				res.DriftReason = appendDrift(res.DriftReason, sReason)
			} else if unknown {
				res.ControlMatched = false
				res.DriftReason = appendDrift(res.DriftReason, sReason)
			} else if !ControlWithinWindow(ctrl.Bounds, snap.Bounds) {
				res.ControlMatched = false
				res.DriftReason = appendDrift(res.DriftReason, "目标控件几何边界越出目标窗口")
			} else if !controlAllowedByBinding(binding, ctrl.ControlID) {
				res.ControlMatched = false
				res.DriftReason = appendDrift(res.DriftReason, "目标控件不在受信绑定的安全控件白名单内")
			}
		}
	} else {
		res.ControlMatched = true
	}

	if snap.Obscured {
		res.DriftReason = appendDrift(res.DriftReason, fmt.Sprintf("目标窗口被上方窗口 (%s) 遮挡", strings.Join(snap.ObscuringWindows, ",")))
	}
	if !snap.Focused {
		if snap.FocusedByOther {
			res.DriftReason = appendDrift(res.DriftReason, fmt.Sprintf("目标窗口已失焦（当前焦点窗口为 %s）", snap.FocusedWindowID))
		} else {
			res.DriftReason = appendDrift(res.DriftReason, "目标窗口当前未持有焦点")
		}
	}

	obsRef := d.advanceObservation(binding.ContextID, snap)
	res.CurrentTarget = snapshotToTargetRef(binding.ContextID, snap, obsRef)
	if res.DriftReason != "" {
		res.Summary = fmt.Sprintf("观察窗口 %s 存在状态漂移：%s", snap.WindowID, res.DriftReason)
	} else {
		res.Summary = fmt.Sprintf("已定位目标窗口 %s (%s)，共识别 %d 个无障碍节点", snap.WindowID, snap.AppID, len(snap.Controls))
	}
	ev := d.buildObservationEvidence(binding, snap, matchedCtrl, obsRef, res.Summary)
	res.Evidence = &ev
	return res, nil
}

// Execute 执行一次已批准的受控桌面动作，全程强制执行前重定位、焦点/遮挡校验、敏感拦截与前后重读核验。
func (d *Driver) Execute(ctx context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	if d.isClosed() {
		return interaction.ExecuteResult{NotApplied: true}, interaction.ErrClosed
	}
	if strings.TrimSpace(req.GoalID) == "" {
		return interaction.ExecuteResult{NotApplied: true}, fmt.Errorf("%w: GoalID 不能为空", interaction.ErrInvalidInput)
	}
	if !req.Action.Known() {
		return interaction.ExecuteResult{NotApplied: true}, fmt.Errorf("%w: 未知动作 %q", interaction.ErrInvalidInput, req.Action)
	}
	if req.Action == interaction.ActionNavigate {
		return interaction.ExecuteResult{NotApplied: true}, fmt.Errorf("%w: 原生桌面驱动不支持导航动作 navigate", interaction.ErrCapabilityUnsupported)
	}
	requiredScope, ok := req.Action.RequiredScope()
	if !ok {
		return interaction.ExecuteResult{NotApplied: true}, fmt.Errorf("%w: 不支持的动作 %q", interaction.ErrCapabilityUnsupported, req.Action)
	}

	// 取消后绝不重做，且同一 ClaimID 绝不重复执行。
	claimID := strings.TrimSpace(req.ClaimID)
	proposalID := strings.TrimSpace(req.ProposalID)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return interaction.ExecuteResult{NotApplied: true}, interaction.ErrClosed
	}
	if claimID != "" {
		if reason, canceled := d.canceledClaims[claimID]; canceled {
			d.mu.Unlock()
			return interaction.ExecuteResult{
				Applied:    false,
				NotApplied: true,
				Summary:    fmt.Sprintf("动作领取 %s 已取消，禁止重做 (%s)", claimID, reason),
			}, fmt.Errorf("%w: %s", interaction.ErrProposalCanceled, reason)
		}
		if _, done := d.executedClaims[claimID]; done {
			d.mu.Unlock()
			return interaction.ExecuteResult{
				Applied:    false,
				NotApplied: true,
				Summary:    fmt.Sprintf("动作领取 %s 已执行过，拒绝重复派发", claimID),
			}, interaction.ErrAlreadyClaimed
		}
	}
	if proposalID != "" {
		if reason, canceled := d.canceledProposals[proposalID]; canceled {
			d.mu.Unlock()
			return interaction.ExecuteResult{
				Applied:    false,
				NotApplied: true,
				Summary:    fmt.Sprintf("动作提案 %s 已取消，禁止重做 (%s)", proposalID, reason),
			}, fmt.Errorf("%w: %s", interaction.ErrProposalCanceled, reason)
		}
	}
	d.mu.Unlock()

	// 参数级安全拦截（执行前零副作用拒绝）。
	if err := d.validateExecuteParams(req); err != nil {
		return interaction.ExecuteResult{NotApplied: true, Summary: err.Error()}, err
	}

	binding, lastObs, err := d.resolveAuthorizedBinding(req.GoalID, req.Target, requiredScope)
	if err != nil {
		return interaction.ExecuteResult{NotApplied: true, Summary: err.Error()}, err
	}

	// 登记在途执行句柄，确保 Cancel/撤权可实时中断。
	execCtx, cancelExec := d.deriveExecContext(ctx, req.Params.TimeoutMS)
	inf := &inFlightExec{
		id:            fmt.Sprintf("inf-%d", d.seq.Add(1)),
		claimID:       claimID,
		receiptID:     strings.TrimSpace(req.ReceiptID),
		proposalID:    proposalID,
		goalID:        binding.GoalID,
		contextID:     binding.ContextID,
		requiredScope: requiredScope,
		cancel:        cancelExec,
		done:          make(chan struct{}),
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		cancelExec()
		return interaction.ExecuteResult{NotApplied: true}, interaction.ErrClosed
	}
	if reason, canceled := d.isCanceledLocked(claimID, proposalID); canceled {
		d.mu.Unlock()
		cancelExec()
		return interaction.ExecuteResult{NotApplied: true, Summary: "动作在登记前已取消"}, fmt.Errorf("%w: %s", interaction.ErrProposalCanceled, reason)
	}
	d.inFlight[inf.id] = inf
	d.mu.Unlock()

	defer func() {
		cancelExec()
		d.mu.Lock()
		delete(d.inFlight, inf.id)
		d.mu.Unlock()
		close(inf.done)
	}()

	// 执行前实时重观察并重定位窗口与控件身份。
	beforeSnap, err := d.backend.InspectWindow(execCtx, InspectWindowRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		IncludeControls:    req.Action != interaction.ActionScreenshot,
		MaxReadBytes:       d.maxReadBytes,
	})
	if err != nil {
		if d.wasCanceledOrRevoked(binding.GoalID, binding.ContextID, requiredScope, claimID, proposalID, execCtx) != nil {
			cerr := d.wasCanceledOrRevoked(binding.GoalID, binding.ContextID, requiredScope, claimID, proposalID, execCtx)
			return interaction.ExecuteResult{NotApplied: true, Summary: "动作在执行前已取消或撤权"}, cerr
		}
		return interaction.ExecuteResult{NotApplied: true, Summary: err.Error()}, err
	}
	beforeSnap = SanitizeWindowSnapshot(beforeSnap)

	if matched, drift, sensitiveApp := d.checkLiveIdentity(binding, beforeSnap); !matched {
		if sensitiveApp {
			return interaction.ExecuteResult{NotApplied: true, Summary: drift}, fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, drift)
		}
		return interaction.ExecuteResult{NotApplied: true, Summary: drift}, fmt.Errorf("%w: %s", interaction.ErrContextDrifted, drift)
	}

	// 校验前置观察修订与摘要，拒绝使用过期/失效的观察引用继续操作。
	if err := checkObservationFreshness(req.Target.ObservationRef, lastObs, beforeSnap, req.Action != interaction.ActionScreenshot); err != nil {
		return interaction.ExecuteResult{NotApplied: true, Summary: err.Error()}, err
	}

	// 遮挡检测：局部截图与所有写交互在窗口被遮挡时均严禁执行。
	if beforeSnap.Obscured && (req.Action == interaction.ActionScreenshot || req.Action == interaction.ActionClick || req.Action == interaction.ActionInput) {
		msg := fmt.Sprintf("目标窗口被上方窗口 (%s) 遮挡，拒绝执行 %s", strings.Join(beforeSnap.ObscuringWindows, ","), req.Action)
		return interaction.ExecuteResult{NotApplied: true, Summary: msg}, fmt.Errorf("%w: %s", interaction.ErrContextDrifted, msg)
	}

	// 焦点检测：点击与输入必须在目标窗口当前持焦时执行，严禁失焦抢焦。
	if !beforeSnap.Focused && (req.Action == interaction.ActionClick || req.Action == interaction.ActionInput) {
		msg := "目标窗口当前失焦或被其他窗口抢焦，拒绝抢焦注入"
		if beforeSnap.FocusedByOther {
			msg = fmt.Sprintf("目标窗口已失焦（当前焦点窗口为 %s），拒绝抢焦注入", beforeSnap.FocusedWindowID)
		}
		return interaction.ExecuteResult{NotApplied: true, Summary: msg}, fmt.Errorf("%w: %s", interaction.ErrContextDrifted, msg)
	}

	// 控件匹配与安全角色核验。
	var beforeCtrl *ControlSnapshot
	if req.Action == interaction.ActionClick || req.Action == interaction.ActionInput || hasControlQuery(req.Control) {
		ctrl, matched, reason := MatchControl(req.Control, beforeSnap.Controls)
		if !matched {
			return interaction.ExecuteResult{NotApplied: true, Summary: reason}, fmt.Errorf("%w: %s", interaction.ErrContextDrifted, reason)
		}
		if err := ValidateControlForAction(req.Action, req.Control, ctrl); err != nil {
			return interaction.ExecuteResult{NotApplied: true, Summary: err.Error()}, err
		}
		if !ControlWithinWindow(ctrl.Bounds, beforeSnap.Bounds) {
			return interaction.ExecuteResult{NotApplied: true, Summary: "目标控件几何位置越出目标窗口"}, fmt.Errorf("%w: 目标控件几何位置越出目标窗口", interaction.ErrContextDrifted)
		}
		if !controlAllowedByBinding(binding, ctrl.ControlID) {
			return interaction.ExecuteResult{NotApplied: true, Summary: "目标控件不在绑定白名单内"}, fmt.Errorf("%w: 目标控件 %s 不在受信绑定的控件白名单内", interaction.ErrTargetOutOfScope, ctrl.ControlID)
		}
		beforeCtrl = &ctrl
	}

	// 派发前最后一次检查取消与撤权，确保零漏发。
	if err := d.wasCanceledOrRevoked(binding.GoalID, binding.ContextID, requiredScope, claimID, proposalID, execCtx); err != nil {
		return interaction.ExecuteResult{NotApplied: true, Summary: "派发前检测到取消或撤权，未执行动作"}, err
	}

	driverReceiptID := "drcpt-" + randomHex(8)

	switch req.Action {
	case interaction.ActionRead:
		return d.executeRead(binding, beforeSnap, beforeCtrl, req, driverReceiptID)
	case interaction.ActionVerify:
		return d.executeVerifyAction(binding, beforeSnap, req, driverReceiptID)
	case interaction.ActionScreenshot:
		return d.executeScreenshot(execCtx, inf, binding, beforeSnap, req, driverReceiptID)
	case interaction.ActionClick:
		return d.executeClick(execCtx, inf, binding, beforeSnap, *beforeCtrl, req, driverReceiptID)
	case interaction.ActionInput:
		return d.executeInput(execCtx, inf, binding, beforeSnap, *beforeCtrl, req, driverReceiptID)
	default:
		return interaction.ExecuteResult{NotApplied: true}, interaction.ErrCapabilityUnsupported
	}
}

func (d *Driver) executeRead(
	binding WindowBinding,
	snap WindowSnapshot,
	ctrl *ControlSnapshot,
	req interaction.ExecuteRequest,
	driverReceiptID string,
) (interaction.ExecuteResult, error) {
	obsRef := d.advanceObservation(binding.ContextID, snap)
	maxBytes := req.Params.MaxBytes
	if maxBytes <= 0 || maxBytes > d.maxReadBytes {
		maxBytes = d.maxReadBytes
	}

	type readPayload struct {
		ContextID      string                   `json:"context_id,omitempty"`
		WindowID       string                   `json:"window_id"`
		AppID          string                   `json:"app_id"`
		ProcessID      int                      `json:"process_id"`
		WindowTitle    string                   `json:"window_title"`
		Focused        bool                     `json:"focused"`
		Obscured       bool                     `json:"obscured"`
		ControlID      string                   `json:"control_id,omitempty"`
		ControlRole    string                   `json:"control_role,omitempty"`
		ControlLocator string                   `json:"control_locator,omitempty"`
		ControlLabel   string                   `json:"control_label,omitempty"`
		Text           string                   `json:"text,omitempty"`
		TextLength     int                      `json:"text_length,omitempty"`
		TextSHA256     string                   `json:"text_sha256,omitempty"`
		States         []string                 `json:"states,omitempty"`
		SafeControls   []interaction.ControlRef `json:"safe_controls,omitempty"`
	}
	p := readPayload{
		ContextID:   binding.ContextID,
		WindowID:    snap.WindowID,
		AppID:       snap.AppID,
		ProcessID:   snap.ProcessID,
		WindowTitle: snap.WindowTitle,
		Focused:     snap.Focused,
		Obscured:    snap.Obscured,
	}
	summary := fmt.Sprintf("只读观察窗口 %s (%s)", snap.WindowID, snap.AppID)
	if ctrl != nil {
		txt := truncateUTF8(ctrl.Text, maxBytes)
		p.ControlID = ctrl.ControlID
		p.ControlRole = ctrl.Role
		if !ctrl.Sensitive {
			p.ControlLocator = ctrl.Locator
			p.SafeControls = []interaction.ControlRef{controlToRef(*ctrl)}
		}
		p.ControlLabel = ctrl.Label
		p.Text = txt
		p.TextLength = len(txt)
		p.TextSHA256 = SHA256Hex([]byte(txt))
		p.States = append([]string(nil), ctrl.States...)
		summary = fmt.Sprintf("只读读取控件 %s (%s)，文本长度 %d", ctrl.ControlID, ctrl.Role, len(txt))
	} else {
		p.SafeControls = collectSafeControlRefs(binding, snap)
		summary = fmt.Sprintf("只读观察窗口 %s (%s)，识别 %d 个安全控件引用", snap.WindowID, snap.AppID, len(p.SafeControls))
	}
	raw, _ := json.Marshal(p)
	ev := interaction.EvidencePayload{
		Kind:           interaction.EvidenceObservation,
		MediaType:      "application/json",
		Data:           raw,
		Summary:        summary,
		ObservationRef: obsRef,
		CapturedAt:     d.now().UTC(),
	}
	d.recordClaimExecuted(req.ClaimID, driverReceiptID, true, false, summary)
	return interaction.ExecuteResult{
		DriverReceiptID: driverReceiptID,
		Applied:         true,
		Summary:         summary,
		Evidence:        []interaction.EvidencePayload{ev},
	}, nil
}

func (d *Driver) executeVerifyAction(
	binding WindowBinding,
	snap WindowSnapshot,
	req interaction.ExecuteRequest,
	driverReceiptID string,
) (interaction.ExecuteResult, error) {
	obsRef := d.advanceObservation(binding.ContextID, snap)
	assertions, allPassed := EvaluateAssertions(snap, req.Control, req.Expected.Assertions, d.now().UTC())
	summary := fmt.Sprintf("只读核验完成，通过=%t（断言数 %d）", allPassed, len(assertions))
	ev := d.buildObservationEvidence(binding, snap, nil, obsRef, summary)
	d.recordClaimExecuted(req.ClaimID, driverReceiptID, true, false, summary)
	res := interaction.ExecuteResult{
		DriverReceiptID: driverReceiptID,
		Applied:         true,
		Summary:         summary,
		Evidence:        []interaction.EvidencePayload{ev},
	}
	if !allPassed {
		return res, fmt.Errorf("%w: 只读预期断言未全部通过", interaction.ErrContextDrifted)
	}
	return res, nil
}

func (d *Driver) executeScreenshot(
	execCtx context.Context,
	inf *inFlightExec,
	binding WindowBinding,
	beforeSnap WindowSnapshot,
	req interaction.ExecuteRequest,
	driverReceiptID string,
) (interaction.ExecuteResult, error) {
	if err := ValidateRegionInWindow(req.Params.Region, beforeSnap.Bounds); err != nil {
		return interaction.ExecuteResult{NotApplied: true, Summary: err.Error()}, err
	}
	maxBytes := req.Params.MaxBytes
	if maxBytes <= 0 || maxBytes > d.maxScreenshotBytes {
		maxBytes = d.maxScreenshotBytes
	}

	inf.dispatched.Store(true)
	img, err := d.backend.CaptureWindow(execCtx, CaptureWindowRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		Region:             req.Params.Region,
		MaxBytes:           maxBytes,
	})
	if err != nil {
		if cerr := d.wasCanceledOrRevoked(binding.GoalID, binding.ContextID, interaction.ScopeScreenshot, req.ClaimID, req.ProposalID, execCtx); cerr != nil {
			return interaction.ExecuteResult{NotApplied: true, Summary: "窗口局部截图已取消或撤权"}, cerr
		}
		return interaction.ExecuteResult{NotApplied: true, Summary: err.Error()}, err
	}
	if len(img.PNG) < len(pngMagic) || !bytes.Equal(img.PNG[:len(pngMagic)], pngMagic) {
		return interaction.ExecuteResult{NotApplied: true, Summary: "局部截图返回非法 PNG 数据"}, fmt.Errorf("%w: 局部截图 PNG 头无效", interaction.ErrDriverDisconnected)
	}
	if len(img.PNG) > maxBytes {
		return interaction.ExecuteResult{NotApplied: true, Summary: "局部截图超过字节上限"}, fmt.Errorf("%w: 局部截图超出上限 (%d > %d)", interaction.ErrInvalidInput, len(img.PNG), maxBytes)
	}

	obsRef := d.currentObservation(binding.ContextID)
	summary := fmt.Sprintf("窗口 %s 局部截图完成 (%dx%d, %d 字节)", beforeSnap.WindowID, img.Width, img.Height, len(img.PNG))
	ev := interaction.EvidencePayload{
		Kind:           interaction.EvidenceScreenshot,
		MediaType:      "image/png",
		Data:           img.PNG,
		Summary:        summary,
		ObservationRef: obsRef,
		CapturedAt:     d.now().UTC(),
	}
	d.recordClaimExecuted(req.ClaimID, driverReceiptID, true, false, summary)
	return interaction.ExecuteResult{
		DriverReceiptID: driverReceiptID,
		Applied:         true,
		Summary:         summary,
		Evidence:        []interaction.EvidencePayload{ev},
	}, nil
}

func (d *Driver) executeClick(
	execCtx context.Context,
	inf *inFlightExec,
	binding WindowBinding,
	beforeSnap WindowSnapshot,
	beforeCtrl ControlSnapshot,
	req interaction.ExecuteRequest,
	driverReceiptID string,
) (interaction.ExecuteResult, error) {
	beforeObs := d.buildObservationEvidence(binding, beforeSnap, &beforeCtrl, d.currentObservation(binding.ContextID), "点击前重定位快照")

	inf.dispatched.Store(true)
	actRes, err := d.backend.ClickControl(execCtx, ClickControlRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		ControlID:          beforeCtrl.ControlID,
		ExpectedRole:       beforeCtrl.Role,
	})
	if err != nil {
		// 已经下发后端，若发生取消/断线，不能谎称 NotApplied=true。
		if cerr := d.wasCanceledOrRevoked(binding.GoalID, binding.ContextID, interaction.ScopeInteract, req.ClaimID, req.ProposalID, execCtx); cerr != nil {
			d.recordClaimExecuted(req.ClaimID, driverReceiptID, false, false, "点击执行期间被取消或撤权，需只读核对")
			return interaction.ExecuteResult{
				DriverReceiptID: driverReceiptID,
				Applied:         false,
				NotApplied:      false,
				Summary:         "点击已派发但执行期间被中止，效果未知，禁止盲目重放",
				Evidence:        []interaction.EvidencePayload{beforeObs},
			}, cerr
		}
		d.recordClaimExecuted(req.ClaimID, driverReceiptID, false, false, "点击执行通信中断，需只读核对")
		return interaction.ExecuteResult{
			DriverReceiptID: driverReceiptID,
			Applied:         false,
			NotApplied:      false,
			Summary:         err.Error(),
			Evidence:        []interaction.EvidencePayload{beforeObs},
		}, err
	}
	if !actRes.Applied {
		mapped := mapBackendDrift(actRes.DriftCode, actRes.Detail)
		return interaction.ExecuteResult{
			DriverReceiptID: driverReceiptID,
			Applied:         false,
			NotApplied:      actRes.NotApplied,
			Summary:         actRes.Detail,
			Evidence:        []interaction.EvidencePayload{beforeObs},
		}, mapped
	}

	// 执行后重读验证。
	afterSnap, err := d.backend.InspectWindow(execCtx, InspectWindowRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		IncludeControls:    true,
		MaxReadBytes:       d.maxReadBytes,
	})
	if err != nil {
		summary := fmt.Sprintf("点击已派发（%s），但执行后重读失败：%v", actRes.Method, err)
		d.recordClaimExecuted(req.ClaimID, driverReceiptID, true, false, summary)
		return interaction.ExecuteResult{
			DriverReceiptID: driverReceiptID,
			Applied:         true,
			Summary:         summary,
			Evidence:        []interaction.EvidencePayload{beforeObs},
		}, err
	}
	afterSnap = SanitizeWindowSnapshot(afterSnap)
	afterObsRef := d.advanceObservation(binding.ContextID, afterSnap)

	var afterCtrlPtr *ControlSnapshot
	if c, ok, _ := MatchControl(interaction.ControlRef{ControlID: beforeCtrl.ControlID}, afterSnap.Controls); ok {
		afterCtrlPtr = &c
	}
	assertions, allPassed := EvaluateAssertions(afterSnap, req.Control, req.Expected.Assertions, d.now().UTC())
	summary := fmt.Sprintf("已定向点击控件 %s (%s)，完成执行后重读", beforeCtrl.ControlID, beforeCtrl.Role)
	if len(assertions) > 0 && !allPassed {
		summary = fmt.Sprintf("已定向点击控件 %s，但执行后预期断言未全部通过", beforeCtrl.ControlID)
	}
	afterObs := d.buildObservationEvidence(binding, afterSnap, afterCtrlPtr, afterObsRef, summary)
	d.recordClaimExecuted(req.ClaimID, driverReceiptID, true, false, summary)

	res := interaction.ExecuteResult{
		DriverReceiptID: driverReceiptID,
		Applied:         true,
		Summary:         summary,
		Evidence:        []interaction.EvidencePayload{beforeObs, afterObs},
	}
	if len(assertions) > 0 && !allPassed {
		return res, fmt.Errorf("%w: 点击后重读核验未满足全部预期断言", interaction.ErrContextDrifted)
	}
	return res, nil
}

func (d *Driver) executeInput(
	execCtx context.Context,
	inf *inFlightExec,
	binding WindowBinding,
	beforeSnap WindowSnapshot,
	beforeCtrl ControlSnapshot,
	req interaction.ExecuteRequest,
	driverReceiptID string,
) (interaction.ExecuteResult, error) {
	beforeObs := d.buildObservationEvidence(binding, beforeSnap, &beforeCtrl, d.currentObservation(binding.ContextID), "输入前重定位快照")

	expectedText := req.Params.Text
	if !req.Params.ClearFirst {
		expectedText = beforeCtrl.Text + req.Params.Text
	}

	inf.dispatched.Store(true)
	actRes, err := d.backend.InputText(execCtx, InputTextRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		ControlID:          beforeCtrl.ControlID,
		ExpectedRole:       beforeCtrl.Role,
		Text:               req.Params.Text,
		ClearFirst:         req.Params.ClearFirst,
	})
	if err != nil {
		if cerr := d.wasCanceledOrRevoked(binding.GoalID, binding.ContextID, interaction.ScopeInteract, req.ClaimID, req.ProposalID, execCtx); cerr != nil {
			d.recordClaimExecuted(req.ClaimID, driverReceiptID, false, false, "输入执行期间被取消或撤权，需只读核对")
			return interaction.ExecuteResult{
				DriverReceiptID: driverReceiptID,
				Applied:         false,
				NotApplied:      false,
				Summary:         "草稿输入已派发但执行期间被中止，效果未知，禁止盲目重放",
				Evidence:        []interaction.EvidencePayload{beforeObs},
			}, cerr
		}
		d.recordClaimExecuted(req.ClaimID, driverReceiptID, false, false, "输入执行通信中断，需只读核对")
		return interaction.ExecuteResult{
			DriverReceiptID: driverReceiptID,
			Applied:         false,
			NotApplied:      false,
			Summary:         err.Error(),
			Evidence:        []interaction.EvidencePayload{beforeObs},
		}, err
	}
	if !actRes.Applied {
		mapped := mapBackendDrift(actRes.DriftCode, actRes.Detail)
		return interaction.ExecuteResult{
			DriverReceiptID: driverReceiptID,
			Applied:         false,
			NotApplied:      actRes.NotApplied,
			Summary:         actRes.Detail,
			Evidence:        []interaction.EvidencePayload{beforeObs},
		}, mapped
	}

	// 输入后必须重读目标控件并校验草稿一致性。
	afterSnap, err := d.backend.InspectWindow(execCtx, InspectWindowRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		IncludeControls:    true,
		MaxReadBytes:       d.maxReadBytes,
	})
	if err != nil {
		summary := fmt.Sprintf("草稿已派发（%s），但输入后重读失败：%v", actRes.Method, err)
		d.recordClaimExecuted(req.ClaimID, driverReceiptID, true, false, summary)
		return interaction.ExecuteResult{
			DriverReceiptID: driverReceiptID,
			Applied:         true,
			Summary:         summary,
			Evidence:        []interaction.EvidencePayload{beforeObs},
		}, err
	}
	afterSnap = SanitizeWindowSnapshot(afterSnap)
	afterObsRef := d.advanceObservation(binding.ContextID, afterSnap)

	afterCtrl, ok, reason := MatchControl(interaction.ControlRef{ControlID: beforeCtrl.ControlID}, afterSnap.Controls)
	if !ok {
		summary := fmt.Sprintf("输入后重读无法定位控件 %s: %s", beforeCtrl.ControlID, reason)
		afterObs := d.buildObservationEvidence(binding, afterSnap, nil, afterObsRef, summary)
		d.recordClaimExecuted(req.ClaimID, driverReceiptID, true, false, summary)
		return interaction.ExecuteResult{
			DriverReceiptID: driverReceiptID,
			Applied:         true,
			Summary:         summary,
			Evidence:        []interaction.EvidencePayload{beforeObs, afterObs},
		}, fmt.Errorf("%w: %s", interaction.ErrContextDrifted, summary)
	}

	readbackMatched := afterCtrl.Text == expectedText
	assertions, assertionsPassed := EvaluateAssertions(afterSnap, req.Control, req.Expected.Assertions, d.now().UTC())

	var summary string
	var verifyErr error
	if !readbackMatched {
		summary = fmt.Sprintf("草稿输入后重读不一致（实测长度 %d，预期长度 %d）", len(afterCtrl.Text), len(expectedText))
		verifyErr = fmt.Errorf("%w: %s", interaction.ErrContextDrifted, summary)
	} else if len(assertions) > 0 && !assertionsPassed {
		summary = fmt.Sprintf("草稿回读一致，但附带预期断言未全部通过")
		verifyErr = fmt.Errorf("%w: %s", interaction.ErrContextDrifted, summary)
	} else {
		summary = fmt.Sprintf("定向控件 %s 草稿输入完成且回读一致（长度 %d，SHA256=%s）",
			afterCtrl.ControlID, len(afterCtrl.Text), SHA256Hex([]byte(afterCtrl.Text))[:12])
	}

	afterObs := d.buildObservationEvidence(binding, afterSnap, &afterCtrl, afterObsRef, summary)
	d.recordClaimExecuted(req.ClaimID, driverReceiptID, true, false, summary)
	return interaction.ExecuteResult{
		DriverReceiptID: driverReceiptID,
		Applied:         true,
		Summary:         summary,
		Evidence:        []interaction.EvidencePayload{beforeObs, afterObs},
	}, verifyErr
}

// Verify 对目标窗口执行纯只读核验，检查预期断言是否达成，绝不产生任何 UI 副作用。
func (d *Driver) Verify(ctx context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	if d.isClosed() {
		return interaction.VerifyResult{}, interaction.ErrClosed
	}
	binding, _, err := d.resolveAuthorizedBinding(req.GoalID, req.Target, interaction.ScopeObserve)
	if err != nil {
		return interaction.VerifyResult{}, err
	}

	snap, err := d.backend.InspectWindow(ctx, InspectWindowRequest{
		WindowID:           binding.WindowID,
		ExpectedPID:        binding.ProcessID,
		ExpectedStartTicks: binding.ProcessStartTicks,
		IncludeControls:    true,
		MaxReadBytes:       d.maxReadBytes,
	})
	if err != nil {
		return interaction.VerifyResult{}, err
	}
	snap = SanitizeWindowSnapshot(snap)

	matched, drift, sensitiveApp := d.checkLiveIdentity(binding, snap)
	if !matched {
		res := interaction.VerifyResult{
			Verified:           false,
			AppliedObserved:    false,
			NotAppliedObserved: false,
			Summary:            fmt.Sprintf("只读核验发现目标失配：%s", drift),
		}
		if sensitiveApp {
			return res, fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, drift)
		}
		return res, nil
	}

	obsRef := d.advanceObservation(binding.ContextID, snap)
	assertions, allPassed := EvaluateAssertions(snap, req.Control, req.Expected.Assertions, d.now().UTC())

	var matchedCtrl *ControlSnapshot
	if hasControlQuery(req.Control) {
		if c, ok, _ := MatchControl(req.Control, snap.Controls); ok {
			matchedCtrl = &c
		}
	}

	res := interaction.VerifyResult{
		Verified:   true,
		Assertions: assertions,
	}
	if len(assertions) == 0 {
		res.AppliedObserved = snap.Exists && snap.Viewable
		res.Summary = fmt.Sprintf("目标窗口 %s 只读核验通过（无结构化断言）", snap.WindowID)
	} else if allPassed {
		res.AppliedObserved = true
		res.Summary = fmt.Sprintf("目标窗口 %s 全部 %d 项预期断言核验通过", snap.WindowID, len(assertions))
	} else {
		res.NotAppliedObserved = true
		res.Summary = fmt.Sprintf("目标窗口 %s 存在未通过的预期断言（共 %d 项）", snap.WindowID, len(assertions))
	}

	ev := d.buildObservationEvidence(binding, snap, matchedCtrl, obsRef, res.Summary)
	res.Evidence = &ev
	return res, nil
}

// Cancel 停止正在执行的指定动作，并永久登记取消标记确保取消后绝不重做。
func (d *Driver) Cancel(ctx context.Context, req interaction.CancelRequest) (interaction.CancelResult, error) {
	claimID := strings.TrimSpace(req.ClaimID)
	proposalID := strings.TrimSpace(req.ProposalID)
	receiptID := strings.TrimSpace(req.ReceiptID)
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "用户或宿主请求取消"
	}

	d.mu.Lock()
	if claimID != "" {
		d.canceledClaims[claimID] = reason
	}
	if proposalID != "" {
		d.canceledProposals[proposalID] = reason
	}
	toCancel := d.collectInFlightLocked(func(inf *inFlightExec) bool {
		if claimID != "" && inf.claimID == claimID {
			return true
		}
		if proposalID != "" && inf.proposalID == proposalID {
			return true
		}
		if receiptID != "" && inf.receiptID == receiptID {
			return true
		}
		return false
	})
	d.mu.Unlock()

	if len(toCancel) == 0 {
		return interaction.CancelResult{
			Acknowledged: true,
			Stopped:      true,
			Detail:       "已登记取消标记，后续不会派发或重做该动作",
		}, nil
	}

	for _, inf := range toCancel {
		inf.cancel()
	}
	_ = d.backend.AbortInFlight()

	waitLimit := 2 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem > 0 && rem < waitLimit {
			waitLimit = rem
		}
	}
	timer := time.NewTimer(waitLimit)
	defer timer.Stop()

	allStopped := true
	for _, inf := range toCancel {
		select {
		case <-inf.done:
		case <-timer.C:
			allStopped = false
		case <-ctx.Done():
			allStopped = false
		}
		if !allStopped {
			break
		}
	}
	if !allStopped {
		return interaction.CancelResult{
			Acknowledged: true,
			Stopped:      false,
			Detail:       "已下发取消与子进程中止信号，但尚未在超时前确认完全退出",
		}, nil
	}
	return interaction.CancelResult{
		Acknowledged: true,
		Stopped:      true,
		Detail:       "在途动作已中止并完成子进程回收，已登记取消标记防止重做",
	}, nil
}

// --- 内部辅助方法 ---

func (d *Driver) isClosed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed
}

func (d *Driver) resolveAuthorizedBinding(goalID string, target interaction.TargetRef, needScope interaction.Scope) (WindowBinding, interaction.ObservationRef, error) {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" {
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: GoalID 不能为空", interaction.ErrInvalidInput)
	}
	if target.Kind != interaction.TargetWindow {
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 桌面驱动仅接受 window 类型目标，实际为 %q", interaction.ErrInvalidInput, target.Kind)
	}
	contextID := strings.TrimSpace(target.ContextID)
	if contextID == "" {
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: Target.ContextID 不能为空", interaction.ErrInvalidInput)
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return WindowBinding{}, interaction.ObservationRef{}, interaction.ErrClosed
	}
	if reason, revoked := d.revokedGoals[goalID]; revoked {
		d.mu.Unlock()
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 目标桌面授权已撤销 (%s)", interaction.ErrPermissionRevoked, reason)
	}
	entry, ok := d.bindings[contextID]
	if !ok {
		d.mu.Unlock()
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 目标上下文 %q 尚未经受信宿主选窗绑定", interaction.ErrTargetOutOfScope, contextID)
	}
	if entry.binding.GoalID != goalID {
		d.mu.Unlock()
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 禁止跨目标访问窗口上下文 %q", interaction.ErrCrossGoal, contextID)
	}
	if entry.binding.Revoked {
		reason := entry.binding.RevokedReason
		d.mu.Unlock()
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 窗口绑定授权已撤销 (%s)", interaction.ErrPermissionRevoked, reason)
	}
	if reason, revoked := entry.revokedScopes[needScope]; revoked {
		d.mu.Unlock()
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 所需权限作用域 %s 已撤销 (%s)", interaction.ErrPermissionRevoked, needScope, reason)
	}
	if !hasScope(entry.binding.GrantedScopes, needScope) {
		d.mu.Unlock()
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 当前绑定未授予所需权限作用域 %s", interaction.ErrScopeDenied, needScope)
	}
	b := cloneBinding(entry.binding)
	obs := entry.lastObs
	d.mu.Unlock()

	// 严禁同名窗口替换或越界指定不同窗口/进程/应用。
	if strings.TrimSpace(target.WindowID) != "" {
		normWID, err := NormalizeWindowID(target.WindowID)
		if err != nil {
			return WindowBinding{}, interaction.ObservationRef{}, err
		}
		if normWID != b.WindowID {
			return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 请求窗口 ID (%s) 与绑定窗口 (%s) 不一致，拒绝同名或跨窗口替换",
				interaction.ErrTargetOutOfScope, normWID, b.WindowID)
		}
	}
	if target.ProcessID > 0 && target.ProcessID != b.ProcessID {
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 请求进程 PID (%d) 与绑定进程 (%d) 不一致",
			interaction.ErrTargetOutOfScope, target.ProcessID, b.ProcessID)
	}
	if strings.TrimSpace(target.AppID) != "" && !strings.EqualFold(strings.TrimSpace(target.AppID), b.AppID) {
		return WindowBinding{}, interaction.ObservationRef{}, fmt.Errorf("%w: 请求应用 (%s) 与绑定应用 (%s) 不一致",
			interaction.ErrTargetOutOfScope, target.AppID, b.AppID)
	}
	return b, obs, nil
}

func (d *Driver) checkLiveIdentity(binding WindowBinding, snap WindowSnapshot) (matched bool, drift string, sensitive bool) {
	if !snap.Exists {
		return false, fmt.Sprintf("目标原生窗口 %s 已关闭或已重建", binding.WindowID), false
	}
	if !snap.Viewable {
		return false, fmt.Sprintf("目标原生窗口 %s 当前不可见或已最小化", binding.WindowID), false
	}
	if snap.WindowID != binding.WindowID {
		return false, fmt.Sprintf("目标原生窗口 ID 漂移 (%s != %s)", snap.WindowID, binding.WindowID), false
	}
	if snap.ProcessID != binding.ProcessID {
		return false, fmt.Sprintf("窗口所属进程 PID 已变化 (%d != %d)，疑似窗口替换或重建", snap.ProcessID, binding.ProcessID), false
	}
	if binding.ProcessStartTicks > 0 && snap.ProcessStartTicks != binding.ProcessStartTicks {
		return false, "窗口所属进程启动时间已变化，疑似 PID 复用或进程重建", false
	}
	if !strings.EqualFold(snap.AppID, binding.AppID) {
		return false, fmt.Sprintf("窗口应用标识已变化 (%s != %s)", snap.AppID, binding.AppID), false
	}
	if denied, reason := CheckDeniedApp(snap.AppID, snap.WMClass, snap.ProcessComm, snap.WindowTitle); denied {
		return false, reason, true
	}
	if snap.AmbiguousWindow {
		return false, "同进程存在同名同位置歧义窗口，无法唯一归属", false
	}
	return true, "", false
}

func checkObservationFreshness(reqObs, lastObs interaction.ObservationRef, liveSnap WindowSnapshot, checkFullDigest bool) error {
	if strings.TrimSpace(reqObs.Revision) != "" && strings.TrimSpace(lastObs.Revision) != "" {
		if reqObs.Revision != lastObs.Revision {
			return fmt.Errorf("%w: 前置观察修订已过期（请求=%s，当前=%s），请重新观察后再执行",
				interaction.ErrContextDrifted, reqObs.Revision, lastObs.Revision)
		}
	}
	if checkFullDigest && strings.TrimSpace(reqObs.Digest) != "" {
		liveDigest := ComputeObservationDigest(liveSnap)
		if reqObs.Digest != liveDigest {
			return fmt.Errorf("%w: 目标窗口状态自前置观察以来已发生变化，原观察引用已失效", interaction.ErrContextDrifted)
		}
	}
	return nil
}

func (d *Driver) validateExecuteParams(req interaction.ExecuteRequest) error {
	if req.Params.FullScreen {
		return fmt.Errorf("%w: 禁止整屏截图", interaction.ErrSensitiveTargetRejected)
	}
	if req.Params.Sensitive || req.Control.Sensitive {
		return fmt.Errorf("%w: 拒绝操作敏感控件或敏感明文", interaction.ErrSensitiveTargetRejected)
	}
	switch req.Action {
	case interaction.ActionInput:
		if !hasControlQuery(req.Control) {
			return fmt.Errorf("%w: 桌面输入必须指定定向安全控件，禁止盲打或全局键盘注入", interaction.ErrInvalidInput)
		}
		if err := ValidateInputText(req.Params.Text, req.Params.Sensitive, d.maxTextBytes); err != nil {
			return err
		}
	case interaction.ActionClick:
		if !hasControlQuery(req.Control) {
			return fmt.Errorf("%w: 桌面点击必须指定定向安全控件，禁止盲点任意屏幕坐标", interaction.ErrInvalidInput)
		}
	case interaction.ActionRead:
		if err := ValidateReadAttribute(req.Params.Attribute); err != nil {
			return err
		}
	case interaction.ActionScreenshot:
		if req.Params.Region != nil {
			if req.Params.Region.Width <= 0 || req.Params.Region.Height <= 0 || req.Params.Region.X < 0 || req.Params.Region.Y < 0 {
				return fmt.Errorf("%w: 局部截图区域参数非法", interaction.ErrInvalidInput)
			}
		}
	}
	return nil
}

func (d *Driver) deriveExecContext(parent context.Context, timeoutMS int) (context.Context, context.CancelFunc) {
	timeout := d.commandTimeout
	if timeoutMS > 0 {
		reqTimeout := time.Duration(timeoutMS) * time.Millisecond
		if reqTimeout < timeout {
			timeout = reqTimeout
		}
	}
	if deadline, ok := parent.Deadline(); ok {
		if rem := time.Until(deadline); rem < timeout {
			return context.WithCancel(parent)
		}
	}
	return context.WithTimeout(parent, timeout)
}

func (d *Driver) advanceObservation(contextID string, snap WindowSnapshot) interaction.ObservationRef {
	now := d.now().UTC()
	digest := ComputeObservationDigest(snap)

	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.bindings[contextID]
	if !ok {
		return interaction.ObservationRef{
			ObservationID: "obs-" + randomHex(6),
			Revision:      "obs-0",
			Digest:        digest,
			ObservedAt:    now,
		}
	}
	// 状态未变时保持修订号不变，状态变化时递增修订号以使旧观察引用显式失效。
	if entry.lastObs.Digest == digest && entry.lastObs.Revision != "" {
		ref := entry.lastObs
		ref.ObservedAt = now
		entry.lastObs = ref
		return ref
	}
	entry.obsSeq++
	ref := interaction.ObservationRef{
		ObservationID: fmt.Sprintf("obs-%s-%d", randomHex(4), entry.obsSeq),
		Revision:      fmt.Sprintf("obs-%d", entry.obsSeq),
		Digest:        digest,
		ObservedAt:    now,
	}
	entry.lastObs = ref
	return ref
}

func (d *Driver) currentObservation(contextID string) interaction.ObservationRef {
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry, ok := d.bindings[contextID]; ok {
		return entry.lastObs
	}
	return interaction.ObservationRef{}
}

func (d *Driver) recordClaimExecuted(claimID, driverReceiptID string, applied, notApplied bool, summary string) {
	claimID = strings.TrimSpace(claimID)
	if claimID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.executedClaims[claimID] = executedClaimRecord{
		driverReceiptID: driverReceiptID,
		applied:         applied,
		notApplied:      notApplied,
		summary:         summary,
	}
}

func (d *Driver) isCanceledLocked(claimID, proposalID string) (string, bool) {
	if claimID != "" {
		if r, ok := d.canceledClaims[claimID]; ok {
			return r, true
		}
	}
	if proposalID != "" {
		if r, ok := d.canceledProposals[proposalID]; ok {
			return r, true
		}
	}
	return "", false
}

func (d *Driver) wasCanceledOrRevoked(goalID, contextID string, scope interaction.Scope, claimID, proposalID string, ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return interaction.ErrClosed
	}
	if reason, canceled := d.isCanceledLocked(claimID, proposalID); canceled {
		d.mu.Unlock()
		return fmt.Errorf("%w: %s", interaction.ErrProposalCanceled, reason)
	}
	if reason, revoked := d.revokedGoals[goalID]; revoked {
		d.mu.Unlock()
		return fmt.Errorf("%w: %s", interaction.ErrPermissionRevoked, reason)
	}
	if entry, ok := d.bindings[contextID]; ok {
		if entry.binding.Revoked {
			reason := entry.binding.RevokedReason
			d.mu.Unlock()
			return fmt.Errorf("%w: %s", interaction.ErrPermissionRevoked, reason)
		}
		if reason, revoked := entry.revokedScopes[scope]; revoked {
			d.mu.Unlock()
			return fmt.Errorf("%w: %s", interaction.ErrPermissionRevoked, reason)
		}
	}
	d.mu.Unlock()

	if errors.Is(ctx.Err(), context.Canceled) {
		return interaction.ErrProposalCanceled
	}
	return nil
}

func (d *Driver) collectInFlightLocked(pred func(*inFlightExec) bool) []*inFlightExec {
	out := make([]*inFlightExec, 0)
	for _, inf := range d.inFlight {
		if pred(inf) {
			out = append(out, inf)
		}
	}
	return out
}

func (d *Driver) abortInFlightList(list []*inFlightExec) {
	if len(list) == 0 {
		return
	}
	for _, inf := range list {
		inf.cancel()
	}
	_ = d.backend.AbortInFlight()
	for _, inf := range list {
		select {
		case <-inf.done:
		case <-time.After(2 * time.Second):
		}
	}
}

func (d *Driver) buildObservationEvidence(
	binding WindowBinding,
	snap WindowSnapshot,
	focusCtrl *ControlSnapshot,
	obsRef interaction.ObservationRef,
	summary string,
) interaction.EvidencePayload {
	type safeCtrlSummary struct {
		ControlID      string             `json:"control_id"`
		Role           string             `json:"role"`
		Locator        string             `json:"locator,omitempty"`
		Label          string             `json:"label,omitempty"`
		Sensitive      bool               `json:"sensitive"`
		Editable       bool               `json:"editable"`
		Enabled        bool               `json:"enabled"`
		Checked        bool               `json:"checked"`
		SupportsAction bool               `json:"supports_action,omitempty"`
		SupportsEdit   bool               `json:"supports_edit,omitempty"`
		TextLength     int                `json:"text_length,omitempty"`
		TextSHA256     string             `json:"text_sha256,omitempty"`
		Bounds         interaction.Region `json:"bounds"`
	}
	ctrls := make([]safeCtrlSummary, 0, len(snap.Controls))
	for _, c := range snap.Controls {
		item := safeCtrlSummary{
			ControlID:      c.ControlID,
			Role:           c.Role,
			Label:          c.Label,
			Sensitive:      c.Sensitive,
			Editable:       c.Editable,
			Enabled:        c.Enabled,
			Checked:        c.Checked,
			SupportsAction: c.SupportsAction,
			SupportsEdit:   c.SupportsEdit,
			Bounds:         c.Bounds,
		}
		if !c.Sensitive {
			item.Locator = c.Locator
			if c.Text != "" {
				item.TextLength = len(c.Text)
				item.TextSHA256 = SHA256Hex([]byte(c.Text))
			}
		}
		ctrls = append(ctrls, item)
	}
	safeRefs := collectSafeControlRefs(binding, snap)
	doc := struct {
		BindingID        string                   `json:"binding_id"`
		ContextID        string                   `json:"context_id"`
		WindowID         string                   `json:"window_id"`
		AppID            string                   `json:"app_id"`
		ProcessID        int                      `json:"process_id"`
		WindowTitle      string                   `json:"window_title"`
		Viewable         bool                     `json:"viewable"`
		Focused          bool                     `json:"focused"`
		FocusedByOther   bool                     `json:"focused_by_other"`
		Obscured         bool                     `json:"obscured"`
		ObscuringWindows []string                 `json:"obscuring_windows,omitempty"`
		Bounds           interaction.Region       `json:"bounds"`
		TargetControlID  string                   `json:"target_control_id,omitempty"`
		Controls         []safeCtrlSummary        `json:"controls,omitempty"`
		SafeControls     []interaction.ControlRef `json:"safe_controls,omitempty"`
	}{
		BindingID:        binding.BindingID,
		ContextID:        binding.ContextID,
		WindowID:         snap.WindowID,
		AppID:            snap.AppID,
		ProcessID:        snap.ProcessID,
		WindowTitle:      snap.WindowTitle,
		Viewable:         snap.Viewable,
		Focused:          snap.Focused,
		FocusedByOther:   snap.FocusedByOther,
		Obscured:         snap.Obscured,
		ObscuringWindows: snap.ObscuringWindows,
		Bounds:           snap.Bounds,
		Controls:         ctrls,
		SafeControls:     safeRefs,
	}
	if focusCtrl != nil {
		doc.TargetControlID = focusCtrl.ControlID
	}
	raw, _ := json.Marshal(doc)
	return interaction.EvidencePayload{
		Kind:           interaction.EvidenceObservation,
		MediaType:      "application/json",
		Data:           raw,
		Summary:        summary,
		ObservationRef: obsRef,
		CapturedAt:     d.now().UTC(),
	}
}

func snapshotToTargetRef(contextID string, snap WindowSnapshot, obs interaction.ObservationRef) interaction.TargetRef {
	return interaction.TargetRef{
		Kind:           interaction.TargetWindow,
		ContextID:      contextID,
		AppID:          snap.AppID,
		ProcessID:      snap.ProcessID,
		WindowID:       snap.WindowID,
		WindowTitle:    snap.WindowTitle,
		ObservationRef: obs,
	}
}

func controlToRef(ctrl ControlSnapshot) interaction.ControlRef {
	return interaction.ControlRef{
		ControlID: ctrl.ControlID,
		Role:      ctrl.Role,
		Locator:   ctrl.Locator,
		Label:     ctrl.Label,
		Sensitive: ctrl.Sensitive,
	}
}

// collectSafeControlRefs 从已清理窗口快照中筛选出可安全公开的当前控件引用，
// 严格排除密码框、终端、敏感关键词、未知/非安全角色、越界控件以及白名单外控件。
func collectSafeControlRefs(binding WindowBinding, snap WindowSnapshot) []interaction.ControlRef {
	if len(snap.Controls) == 0 {
		return nil
	}
	out := make([]interaction.ControlRef, 0, len(snap.Controls))
	for _, c := range snap.Controls {
		if strings.TrimSpace(c.ControlID) == "" {
			continue
		}
		ref := controlToRef(c)
		if err := ValidateControlForAction(interaction.ActionRead, ref, c); err != nil {
			continue
		}
		if !ControlWithinWindow(c.Bounds, snap.Bounds) {
			continue
		}
		if !controlAllowedByBinding(binding, c.ControlID) {
			continue
		}
		ref.Sensitive = false
		out = append(out, ref)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func hasControlQuery(c interaction.ControlRef) bool {
	return strings.TrimSpace(c.ControlID) != "" ||
		strings.TrimSpace(c.Locator) != "" ||
		strings.TrimSpace(c.Label) != ""
}

func controlAllowedByBinding(b WindowBinding, controlID string) bool {
	if len(b.AllowedControls) == 0 {
		return true
	}
	for _, allowed := range b.AllowedControls {
		if allowed == controlID {
			return true
		}
	}
	return false
}

func mapBackendDrift(code, detail string) error {
	if strings.TrimSpace(detail) == "" {
		detail = "目标窗口或控件状态在执行前发生漂移"
	}
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "sensitive":
		return fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, detail)
	case "unavailable":
		return fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, detail)
	default:
		return fmt.Errorf("%w: %s", interaction.ErrContextDrifted, detail)
	}
}

func appendDrift(base, add string) string {
	add = strings.TrimSpace(add)
	if add == "" {
		return base
	}
	if base == "" {
		return add
	}
	return base + "；" + add
}

func cloneBinding(b WindowBinding) WindowBinding {
	out := b
	out.GrantedScopes = append([]interaction.Scope(nil), b.GrantedScopes...)
	out.AllowedControls = append([]string(nil), b.AllowedControls...)
	if b.RevokedAt != nil {
		t := *b.RevokedAt
		out.RevokedAt = &t
	}
	return out
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	b := []byte(s[:maxBytes])
	for len(b) > 0 && (b[len(b)-1]&0xc0) == 0x80 {
		b = b[:len(b)-1]
	}
	return string(b)
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
