package browser

import (
	"context"
	"crypto/rand"
	"encoding/base64"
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

// 确保 Driver 严格满足 internal/interaction.Driver 契约。
var _ interaction.Driver = (*Driver)(nil)

type inflightAction struct {
	claimID    string
	receiptID  string
	proposalID string
	goalID     string
	cancel     context.CancelFunc
	done       chan struct{}
}

type goalSession struct {
	goalID    string
	worker    *goalWorker
	contexts  map[string]string     // context_id -> site_origin
	lastStats map[string]blockStats // context_id -> 上次已记账的拦截统计快照
	lastCtxID string
}

// Driver 实现 TEDA 受控基础浏览器操作（BU）驱动。
type Driver struct {
	cfg        Config
	instanceID string

	mu               sync.Mutex
	closed           bool
	availChecked     bool
	routeWSBlocked   bool
	avail            Availability
	sessions         map[string]*goalSession // goal_id -> session
	contextOwners    map[string]string       // context_id -> goal_id
	retiredContexts  map[string]string       // 已释放的 context_id -> 原 goal_id（防复用失效引用或跨目标重用）
	inflight         map[string]*inflightAction
	canceledClaims   map[string]string
	dispatchedClaims map[string]bool
	completedClaims  map[string]interaction.ExecuteResult
	contextSeq       atomic.Int64
	receiptSeq       atomic.Int64
	observationSeq   atomic.Int64
	metrics          Metrics
	preWorkerHook    func(goalID string, w *goalWorker) // 仅用于包内测试观测进程状态
}

// New 创建受控浏览器驱动实例。本方法不立即启动浏览器进程，也不接触用户浏览器。
func New(cfg Config) (*Driver, error) {
	norm := cfg.normalized()
	for _, rawOrigin := range norm.AllowedOrigins {
		if _, _, err := NormalizeOrigin(rawOrigin); err != nil {
			return nil, fmt.Errorf("配置 AllowedOrigins 非法(%q): %w", rawOrigin, err)
		}
	}
	return &Driver{
		cfg:              norm,
		instanceID:       "bu-" + randomHex(8),
		sessions:         make(map[string]*goalSession),
		contextOwners:    make(map[string]string),
		retiredContexts:  make(map[string]string),
		inflight:         make(map[string]*inflightAction),
		canceledClaims:   make(map[string]string),
		dispatchedClaims: make(map[string]bool),
		completedClaims:  make(map[string]interaction.ExecuteResult),
	}, nil
}

// Descriptor 返回驱动静态描述符与支持能力。
func (d *Driver) Descriptor() interaction.DriverDescriptor {
	return interaction.DriverDescriptor{
		ID:         d.cfg.DriverID,
		Kind:       interaction.DriverBrowser,
		Version:    DriverVersion,
		InstanceID: d.instanceID,
		Title:      "受控浏览器驱动 (Playwright Chromium)",
		Summary:    "按目标隔离临时浏览器上下文，支持获准同源观察、局部截图与受控测试页基础交互",
		Actions: []interaction.ActionKind{
			interaction.ActionRead,
			interaction.ActionScreenshot,
			interaction.ActionClick,
			interaction.ActionInput,
			interaction.ActionNavigate,
			interaction.ActionVerify,
		},
		Scopes: []interaction.Scope{
			interaction.ScopeObserve,
			interaction.ScopeScreenshot,
			interaction.ScopeInteract,
		},
	}
}

// Availability 返回（并缓存）当前宿主可用性与前置条件检测结论。
// 仅在宿主可用或已实测确认缺失 BrowserContext.route_web_socket 时命中缓存；
// Chromium 缺失或瞬时探测/启动失败不会永久锁死驱动，后续恢复时会自动重新探测验证能力。
func (d *Driver) Availability(ctx context.Context) Availability {
	d.mu.Lock()
	if d.availChecked || d.routeWSBlocked {
		a := d.avail
		d.mu.Unlock()
		return a
	}
	d.mu.Unlock()

	probed := Probe(ctx, d.cfg)

	d.mu.Lock()
	if d.routeWSBlocked {
		a := d.avail
		d.mu.Unlock()
		return a
	}
	d.avail = probed
	d.availChecked = probed.Available
	d.mu.Unlock()
	return probed
}

// Metrics 返回启动、动作、停止耗时与安全拦截统计快照。
func (d *Driver) Metrics() Metrics {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := d.metrics
	m.ActiveGoals = len(d.sessions)
	return m
}

// ReleaseGoal 主动释放单一目标的专属临时浏览器上下文与受限子进程组。
func (d *Driver) ReleaseGoal(goalID string) error {
	start := d.cfg.Now()
	d.mu.Lock()
	sess, ok := d.sessions[goalID]
	if ok {
		delete(d.sessions, goalID)
		for cid := range sess.contexts {
			delete(d.contextOwners, cid)
			d.retiredContexts[cid] = goalID
		}
	}
	var matchingActions []*inflightAction
	for _, act := range d.inflight {
		if act.goalID == goalID {
			matchingActions = append(matchingActions, act)
			if act.claimID != "" {
				d.canceledClaims[act.claimID] = "目标浏览器上下文已释放"
			}
		}
	}
	d.mu.Unlock()

	for _, act := range matchingActions {
		act.cancel()
	}

	var err error
	if ok && sess.worker != nil {
		if len(matchingActions) > 0 {
			err = sess.worker.forceKillAndCleanup()
		} else {
			err = sess.worker.shutdownGracefully(d.cfg.StopTimeout)
		}
	}
	if len(matchingActions) > 0 {
		waitTimer := time.NewTimer(d.cfg.StopTimeout)
		defer waitTimer.Stop()
		for _, act := range matchingActions {
			select {
			case <-act.done:
			case <-waitTimer.C:
			}
		}
	}
	if ok && sess.worker != nil {
		d.recordStopDuration(d.cfg.Now().Sub(start))
	}
	return err
}

// Close 关闭驱动并彻底清场所有由本驱动启动的专属浏览器进程组与临时目录，绝不接触宿主浏览器。
func (d *Driver) Close() error {
	start := d.cfg.Now()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	sessions := make([]*goalSession, 0, len(d.sessions))
	for gid, sess := range d.sessions {
		sessions = append(sessions, sess)
		for cid := range sess.contexts {
			d.retiredContexts[cid] = gid
		}
		delete(d.sessions, gid)
	}
	d.contextOwners = make(map[string]string)
	for _, act := range d.inflight {
		act.cancel()
	}
	d.mu.Unlock()

	var firstErr error
	for _, sess := range sessions {
		if sess.worker != nil {
			if err := sess.worker.shutdownGracefully(d.cfg.StopTimeout); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	d.recordStopDuration(d.cfg.Now().Sub(start))
	return firstErr
}

// Observe 对目标站点与可选控件执行无副作用只读观察与身份定位。
func (d *Driver) Observe(ctx context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	if strings.TrimSpace(req.GoalID) == "" {
		return interaction.ObserveResult{}, fmt.Errorf("%w: goal_id 不能为空", interaction.ErrInvalidInput)
	}
	origin, normURL, err := ValidateTarget(req.Target, d.cfg)
	if err != nil {
		d.recordPolicyBlock(err)
		return interaction.ObserveResult{}, err
	}
	if err := ValidateControl(req.Control, false); err != nil {
		d.recordPolicyBlock(err)
		return interaction.ObserveResult{}, err
	}

	sess, contextID, hasExplicitCtx, err := d.acquireSession(ctx, req.GoalID, req.Target.ContextID, origin, req.Target.ObservationRef.Revision != "", true)
	if err != nil {
		return interaction.ObserveResult{}, err
	}

	timeoutMS := int(d.cfg.DefaultActionTimeout.Milliseconds())
	params := map[string]any{
		"context_id":        contextID,
		"site_origin":       origin,
		"url":               normURL,
		"control":           controlMap(req.Control),
		"timeout_ms":        timeoutMS,
		"max_bytes":         4096,
		"create_if_missing": !hasExplicitCtx || req.Target.ObservationRef.Revision == "",
	}

	opCtx, cancel := d.withTimeout(ctx, 0)
	defer cancel()

	resp, err := sess.worker.call(opCtx, "observe", params)
	if err != nil {
		d.cleanupDeadSession(req.GoalID, sess.worker)
		return interaction.ObserveResult{}, d.wrapTransportError(err)
	}
	if !resp.OK {
		if resp.Stats != nil {
			d.recordWorkerStats(req.GoalID, contextID, *resp.Stats, resp.ContextDiscarded)
		}
		d.handleWorkerUnavailable(req.GoalID, sess.worker, resp)
		return interaction.ObserveResult{}, d.mapWorkerError(resp)
	}

	snap, err := decodeSnapshot(resp.Result["snapshot"])
	if err != nil {
		return interaction.ObserveResult{}, err
	}
	d.bindContext(req.GoalID, sess.worker, contextID, origin)
	d.recordWorkerStats(req.GoalID, contextID, snap.Stats, false)

	obsRef := d.buildObservationRef(snap)
	currentTarget := interaction.TargetRef{
		Kind:           interaction.TargetSite,
		ContextID:      contextID,
		SiteOrigin:     origin,
		URL:            snap.URL,
		ObservationRef: obsRef,
	}
	currentControl := req.Control
	if snap.ControlInfo != nil {
		currentControl = interaction.ControlRef{
			ControlID: snap.ControlInfo.ControlID,
			Role:      snap.ControlInfo.Role,
			Locator:   snap.ControlInfo.Locator,
			Label:     snap.ControlInfo.Label,
			Sensitive: snap.ControlInfo.Sensitive,
		}
	}

	evidence := d.buildObservationEvidence(snap, obsRef, "")
	summary := fmt.Sprintf("观察站点 %s（标题：%s，目标匹配=%v，控件匹配=%v）",
		origin, truncateText(snap.Title, 64), snap.TargetMatched, snap.ControlMatched)
	if snap.Stats.BlockedRequests > 0 {
		summary += fmt.Sprintf("，已拦截越界请求=%d", snap.Stats.BlockedRequests)
	}

	return interaction.ObserveResult{
		TargetMatched:    snap.TargetMatched,
		ControlMatched:   snap.ControlMatched,
		Focused:          snap.Focused,
		Obscured:         snap.Obscured,
		ControlSensitive: snap.ControlSensitive,
		DriftReason:      snap.DriftReason,
		CurrentTarget:    currentTarget,
		CurrentControl:   currentControl,
		Summary:          summary,
		Evidence:         &evidence,
	}, nil
}

// Execute 执行一次已批准的受控浏览器动作，校验身份、前后观察与安全边界，断线绝不自动重做。
func (d *Driver) Execute(ctx context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	start := d.cfg.Now()
	if strings.TrimSpace(req.GoalID) == "" {
		return notAppliedResult("goal_id 不能为空"), fmt.Errorf("%w: goal_id 不能为空", interaction.ErrInvalidInput)
	}
	if !req.Action.Known() {
		return notAppliedResult("不支持的动作类型"), fmt.Errorf("%w: 未知动作 %q", interaction.ErrCapabilityUnsupported, req.Action)
	}

	claimKey := req.ClaimID
	if claimKey == "" {
		claimKey = req.ReceiptID
	}

	// 校验重复回执、在途领取或已取消状态（防取消后继续派发、并发重放或断线后静默重做）。
	if claimKey != "" {
		if res, err, done := d.checkClaimState(claimKey); done {
			return res, err
		}
	}

	origin, normURL, err := ValidateTarget(req.Target, d.cfg)
	if err != nil {
		d.recordPolicyBlock(err)
		return notAppliedResult(err.Error()), err
	}
	controlRequired := (req.Action == interaction.ActionClick || req.Action == interaction.ActionInput)
	if err := ValidateControl(req.Control, controlRequired); err != nil {
		d.recordPolicyBlock(err)
		return notAppliedResult(err.Error()), err
	}
	if err := ValidateActionParams(req.Action, req.Params, origin, d.cfg); err != nil {
		d.recordPolicyBlock(err)
		return notAppliedResult(err.Error()), err
	}

	// 交互动作（点击/输入）必须基于已有目标上下文；读取/导航/截图可在无显式观察修订时建立隔离会话。
	allowCreate := (req.Action == interaction.ActionNavigate || req.Action == interaction.ActionRead || req.Action == interaction.ActionScreenshot)
	hasObsRef := strings.TrimSpace(req.Target.ObservationRef.Revision) != ""
	sess, contextID, hasExplicitCtx, err := d.acquireSession(ctx, req.GoalID, req.Target.ContextID, origin, hasObsRef, allowCreate)
	if err != nil {
		return notAppliedResult(err.Error()), err
	}

	// 验证上下文已存在性：如果动作不允许新建（Click/Input）或绑定了历史观察修订，上下文必须已存在。
	if (!allowCreate || hasObsRef) && !d.hasContext(req.GoalID, contextID) {
		return notAppliedResult("目标上下文已关闭或不存在"), fmt.Errorf("%w: 上下文 %s 已失效", interaction.ErrContextDrifted, contextID)
	}

	// 若动作是 ActionVerify，直接转给只读 Verify 逻辑。
	if req.Action == interaction.ActionVerify {
		vr, verr := d.Verify(ctx, interaction.VerifyRequest{
			GoalID:       req.GoalID,
			GoalRevision: req.GoalRevision,
			ProjectID:    req.ProjectID,
			ReceiptID:    req.ReceiptID,
			Target:       req.Target,
			Control:      req.Control,
			Expected:     req.Expected,
		})
		if verr != nil {
			return notAppliedResult(verr.Error()), verr
		}
		res := interaction.ExecuteResult{
			DriverReceiptID: d.nextReceiptID(),
			Applied:         vr.Verified && vr.AppliedObserved,
			NotApplied:      vr.Verified && vr.NotAppliedObserved,
			Summary:         vr.Summary,
		}
		if vr.Evidence != nil {
			res.Evidence = []interaction.EvidencePayload{*vr.Evidence}
		}
		if claimKey != "" {
			d.mu.Lock()
			d.completedClaims[claimKey] = res
			d.mu.Unlock()
		}
		d.recordActionDuration(d.cfg.Now().Sub(start))
		return res, nil
	}

	opCtx, cancel := d.withTimeout(ctx, req.Params.TimeoutMS)
	defer cancel()

	// 原子登记在途动作并二次复核取消/重复状态，消除 Cancel 与 acquireSession 之间的并发竞态。
	act, earlyRes, earlyErr := d.tryBeginInflight(claimKey, req.ReceiptID, req.ProposalID, req.GoalID, cancel)
	if earlyErr != nil || act == nil {
		return earlyRes, earlyErr
	}
	defer d.unregisterInflight(act)

	timeoutMS := int(d.effectiveTimeout(req.Params.TimeoutMS).Milliseconds())
	obsParam := map[string]any{
		"observation_id": req.Target.ObservationRef.ObservationID,
		"revision":       req.Target.ObservationRef.Revision,
		"digest":         req.Target.ObservationRef.Digest,
	}

	var op string
	params := map[string]any{
		"context_id":           contextID,
		"site_origin":          origin,
		"url":                  normURL,
		"control":              controlMap(req.Control),
		"timeout_ms":           timeoutMS,
		"observation_ref":      obsParam,
		"has_explicit_context": hasObsRef || !allowCreate || (hasExplicitCtx && d.hasContext(req.GoalID, contextID)),
	}

	switch req.Action {
	case interaction.ActionNavigate:
		op = "navigate"
		params["url"] = req.Params.URL
	case interaction.ActionRead:
		op = "read"
		params["attribute"] = req.Params.Attribute
		params["max_bytes"] = effectiveMaxBytes(req.Params.MaxBytes)
	case interaction.ActionScreenshot:
		op = "screenshot"
		if req.Params.Region != nil {
			params["region"] = map[string]any{
				"x":      req.Params.Region.X,
				"y":      req.Params.Region.Y,
				"width":  req.Params.Region.Width,
				"height": req.Params.Region.Height,
			}
		}
	case interaction.ActionInput:
		op = "input"
		params["text"] = req.Params.Text
		params["clear_first"] = req.Params.ClearFirst
	case interaction.ActionClick:
		op = "click"
	default:
		return notAppliedResult("不支持的动作"), fmt.Errorf("%w: %s", interaction.ErrCapabilityUnsupported, req.Action)
	}

	resp, err := sess.worker.call(opCtx, op, params)
	if err != nil {
		d.recordActionDuration(d.cfg.Now().Sub(start))
		d.cleanupDeadSession(req.GoalID, sess.worker)
		// 关键安全不变式：指令发出后若取消/超时/断线，严禁伪造 NotApplied=true，更严禁自动重做！
		wrapped := d.wrapTransportError(err)
		if d.isClaimCanceled(claimKey) {
			return interaction.ExecuteResult{
				DriverReceiptID: d.nextReceiptID(),
				Applied:         false,
				NotApplied:      false,
				Summary:         "动作已被主动中断，结果未知，不自动重做",
			}, fmt.Errorf("%w: %v", interaction.ErrGoalStopped, err)
		}
		return interaction.ExecuteResult{
			DriverReceiptID: d.nextReceiptID(),
			Applied:         false,
			NotApplied:      false,
			Summary:         "驱动通信中断或超时，结果未知，需先只读核对，禁止自动重做",
		}, wrapped
	}

	if !resp.OK {
		if resp.Stats != nil {
			d.recordWorkerStats(req.GoalID, contextID, *resp.Stats, resp.ContextDiscarded)
		}
		if d.handleWorkerUnavailable(req.GoalID, sess.worker, resp) {
			// 驱动能力不可用时未实际执行动作，不计入 ActionCount。
		} else {
			d.recordActionDuration(d.cfg.Now().Sub(start))
		}
		mappedErr := d.mapWorkerError(resp)
		// 仅当 worker 明确在副作用发生前拒绝（resp.NotApplied=true）时才标记 NotApplied=true。
		return interaction.ExecuteResult{
			DriverReceiptID: d.nextReceiptID(),
			Applied:         false,
			NotApplied:      resp.NotApplied,
			Summary:         resp.Error,
		}, mappedErr
	}

	d.recordActionDuration(d.cfg.Now().Sub(start))
	d.bindContext(req.GoalID, sess.worker, contextID, origin)
	snap, err := decodeSnapshot(resp.Result["snapshot"])
	if err != nil {
		return interaction.ExecuteResult{}, err
	}
	d.recordWorkerStats(req.GoalID, contextID, snap.Stats, false)
	obsRef := d.buildObservationRef(snap)

	res := interaction.ExecuteResult{
		DriverReceiptID: d.nextReceiptID(),
		Applied:         true,
	}

	switch req.Action {
	case interaction.ActionNavigate:
		ev := d.buildObservationEvidence(snap, obsRef, "")
		res.Evidence = []interaction.EvidencePayload{ev}
		res.Summary = fmt.Sprintf("已在获准来源 %s 导航至 %s", origin, snap.URL)
	case interaction.ActionRead:
		content, _ := resp.Result["content"].(string)
		ev := d.buildObservationEvidence(snap, obsRef, content)
		res.Evidence = []interaction.EvidencePayload{ev}
		res.Summary = fmt.Sprintf("已只读获取 %s 页面/控件内容（%d 字节）", origin, len(content))
	case interaction.ActionScreenshot:
		b64, _ := resp.Result["png_base64"].(string)
		scopeKind, _ := resp.Result["scope_kind"].(string)
		pngData, decErr := base64.StdEncoding.DecodeString(b64)
		if decErr != nil {
			return interaction.ExecuteResult{}, fmt.Errorf("解码局部截图数据失败: %w", decErr)
		}
		shotEv := interaction.EvidencePayload{
			Kind:           interaction.EvidenceScreenshot,
			MediaType:      "image/png",
			Data:           pngData,
			Summary:        fmt.Sprintf("受控局部截图（范围=%s，大小=%d 字节）", scopeKind, len(pngData)),
			ObservationRef: obsRef,
			CapturedAt:     d.cfg.Now(),
		}
		obsEv := d.buildObservationEvidence(snap, obsRef, "")
		res.Evidence = []interaction.EvidencePayload{shotEv, obsEv}
		res.Summary = fmt.Sprintf("已完成获准站点局部截图（%s，%d 字节）", scopeKind, len(pngData))
	case interaction.ActionInput:
		matched, _ := resp.Result["value_matched"].(bool)
		valHash, _ := resp.Result["actual_value_hash"].(string)
		ev := d.buildObservationEvidence(snap, obsRef, "")
		res.Evidence = []interaction.EvidencePayload{ev}
		res.Summary = fmt.Sprintf("已向控件 %s 写入非敏感文本（后置回读一致=%v，值哈希=%s）",
			controlDisplayName(req.Control), matched, truncateText(valHash, 12))
	case interaction.ActionClick:
		ev := d.buildObservationEvidence(snap, obsRef, "")
		res.Evidence = []interaction.EvidencePayload{ev}
		res.Summary = fmt.Sprintf("已点击受控测试控件 %s 并完成后置观察", controlDisplayName(req.Control))
	}

	if claimKey != "" {
		d.mu.Lock()
		d.completedClaims[claimKey] = res
		d.mu.Unlock()
	}
	return res, nil
}

// Verify 对目标页面与控件状态执行纯只读预期核验，绝不产生副作用或重放动作。
func (d *Driver) Verify(ctx context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	if strings.TrimSpace(req.GoalID) == "" {
		return interaction.VerifyResult{}, fmt.Errorf("%w: goal_id 不能为空", interaction.ErrInvalidInput)
	}
	origin, _, err := ValidateTarget(req.Target, d.cfg)
	if err != nil {
		d.recordPolicyBlock(err)
		return interaction.VerifyResult{}, err
	}
	if err := ValidateControl(req.Control, false); err != nil {
		d.recordPolicyBlock(err)
		return interaction.VerifyResult{}, err
	}

	sess, contextID, _, err := d.acquireSession(ctx, req.GoalID, req.Target.ContextID, origin, false, false)
	if err != nil {
		if errors.Is(err, interaction.ErrContextDrifted) {
			return interaction.VerifyResult{
				Verified: false,
				Summary:  err.Error(),
			}, nil
		}
		return interaction.VerifyResult{}, err
	}

	assertionsPayload := make([]map[string]any, 0, len(req.Expected.Assertions))
	for _, a := range req.Expected.Assertions {
		assertionsPayload = append(assertionsPayload, map[string]any{
			"id":             a.ID,
			"kind":           a.Kind,
			"control_id":     a.ControlID,
			"expected_value": a.ExpectedValue,
		})
	}

	opCtx, cancel := d.withTimeout(ctx, 0)
	defer cancel()

	resp, err := sess.worker.call(opCtx, "verify", map[string]any{
		"context_id":  contextID,
		"site_origin": origin,
		"control":     controlMap(req.Control),
		"assertions":  assertionsPayload,
		"timeout_ms":  int(d.cfg.DefaultActionTimeout.Milliseconds()),
	})
	if err != nil {
		d.cleanupDeadSession(req.GoalID, sess.worker)
		return interaction.VerifyResult{}, d.wrapTransportError(err)
	}
	if !resp.OK {
		if resp.Stats != nil {
			d.recordWorkerStats(req.GoalID, contextID, *resp.Stats, resp.ContextDiscarded)
		}
		d.handleWorkerUnavailable(req.GoalID, sess.worker, resp)
		return interaction.VerifyResult{}, d.mapWorkerError(resp)
	}

	snap, err := decodeSnapshot(resp.Result["snapshot"])
	if err != nil {
		return interaction.VerifyResult{}, err
	}
	d.recordWorkerStats(req.GoalID, contextID, snap.Stats, false)
	obsRef := d.buildObservationRef(snap)
	ev := d.buildObservationEvidence(snap, obsRef, "")

	rawAssertions, err := decodeAssertions(resp.Result["assertions"])
	if err != nil {
		return interaction.VerifyResult{}, err
	}
	now := d.cfg.Now()
	assertions := make([]interaction.AssertionResult, 0, len(rawAssertions))
	passedCount := 0
	for _, a := range rawAssertions {
		if a.Passed {
			passedCount++
		}
		assertions = append(assertions, interaction.AssertionResult{
			ID:          a.ID,
			Kind:        a.Kind,
			ControlID:   a.ControlID,
			Passed:      a.Passed,
			Summary:     a.Summary,
			ActualHash:  a.ActualHash,
			EvaluatedAt: now,
		})
	}

	if !snap.TargetMatched {
		summary := fmt.Sprintf("只读核验失败：目标未匹配（%s）", snap.DriftReason)
		return interaction.VerifyResult{
			Verified:           false,
			AppliedObserved:    false,
			NotAppliedObserved: false,
			Summary:            summary,
			Assertions:         assertions,
			Evidence:           &ev,
		}, nil
	}

	allPassed := len(assertions) == 0 || passedCount == len(assertions)
	nonePassed := len(assertions) > 0 && passedCount == 0
	summary := fmt.Sprintf("只读核验完成：断言 %d/%d 通过（目标匹配=%v）", passedCount, len(assertions), snap.TargetMatched)

	return interaction.VerifyResult{
		Verified:           true,
		AppliedObserved:    allPassed,
		NotAppliedObserved: nonePassed,
		Summary:            summary,
		Assertions:         assertions,
		Evidence:           &ev,
	}, nil
}

// Cancel 主动停止正在执行的受控动作并彻底清场目标受限工作进程组。
func (d *Driver) Cancel(_ context.Context, req interaction.CancelRequest) (interaction.CancelResult, error) {
	start := d.cfg.Now()
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "收到主动取消请求"
	}
	claimKey := req.ClaimID
	if claimKey == "" {
		claimKey = req.ReceiptID
	}

	d.mu.Lock()
	if claimKey != "" {
		d.canceledClaims[claimKey] = reason
	}
	var matchingActions []*inflightAction
	goalIDs := make(map[string]struct{})
	if req.GoalID != "" {
		goalIDs[req.GoalID] = struct{}{}
	}
	for _, act := range d.inflight {
		if (req.ClaimID != "" && act.claimID == req.ClaimID) ||
			(req.ReceiptID != "" && act.receiptID == req.ReceiptID) ||
			(req.ProposalID != "" && act.proposalID == req.ProposalID) ||
			(req.ClaimID == "" && req.ReceiptID == "" && req.ProposalID == "" && req.GoalID != "" && act.goalID == req.GoalID) {
			matchingActions = append(matchingActions, act)
			if act.claimID != "" {
				d.canceledClaims[act.claimID] = reason
			}
			if act.goalID != "" {
				goalIDs[act.goalID] = struct{}{}
			}
		}
	}

	var targetSessions []*goalSession
	for gid := range goalIDs {
		if sess, ok := d.sessions[gid]; ok {
			targetSessions = append(targetSessions, sess)
			delete(d.sessions, gid)
			for cid := range sess.contexts {
				delete(d.contextOwners, cid)
				d.retiredContexts[cid] = gid
			}
		}
	}
	d.mu.Unlock()

	for _, act := range matchingActions {
		act.cancel()
	}

	stopped := true
	for _, targetSession := range targetSessions {
		if targetSession != nil && targetSession.worker != nil {
			if err := targetSession.worker.forceKillAndCleanup(); err != nil {
				stopped = false
			}
		}
	}

	// 所有在途动作共用同一截止时间，超时后不再等待其他动作。
	waitTimer := time.NewTimer(d.cfg.StopTimeout)
	defer waitTimer.Stop()
waitActions:
	for _, act := range matchingActions {
		select {
		case <-act.done:
		case <-waitTimer.C:
			stopped = false
			break waitActions
		}
	}

	d.recordStopDuration(d.cfg.Now().Sub(start))

	detail := "已确认停止受控动作并清理专属浏览器进程"
	if !stopped {
		detail = "已发出停止信号，尚未确认动作停止、进程退出或临时目录清理完成"
	}
	return interaction.CancelResult{
		Acknowledged: true,
		Stopped:      stopped,
		Detail:       detail,
	}, nil
}

// --- 内部会话管理、指标与错误处理 ---

func (d *Driver) acquireSession(ctx context.Context, goalID, requestedCtxID, origin string, hasObsRef, allowCreate bool) (*goalSession, string, bool, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, "", false, interaction.ErrClosed
	}

	hasExplicit := strings.TrimSpace(requestedCtxID) != ""
	if hasExplicit {
		if owner, exists := d.contextOwners[requestedCtxID]; exists && owner != goalID {
			d.mu.Unlock()
			return nil, "", true, fmt.Errorf("%w: 上下文 %s 属于其他目标，禁止跨目标访问", interaction.ErrCrossGoal, requestedCtxID)
		}
		if prevOwner, retired := d.retiredContexts[requestedCtxID]; retired {
			d.mu.Unlock()
			if prevOwner != goalID {
				return nil, "", true, fmt.Errorf("%w: 上下文 %s 曾属于其他目标，禁止跨目标复用", interaction.ErrCrossGoal, requestedCtxID)
			}
			return nil, "", true, fmt.Errorf("%w: 目标上下文 %s 已关闭或释放，原观察引用失效", interaction.ErrContextDrifted, requestedCtxID)
		}
	}

	sess, exists := d.sessions[goalID]
	if exists && sess.worker != nil && sess.worker.alive() {
		ctxID := requestedCtxID
		if !hasExplicit {
			if sess.lastCtxID != "" && sess.contexts[sess.lastCtxID] == origin {
				ctxID = sess.lastCtxID
			} else if allowCreate && !hasObsRef {
				ctxID = d.nextContextID(goalID)
			} else {
				d.mu.Unlock()
				return nil, "", false, fmt.Errorf("%w: 目标 %s 尚未建立对应站点上下文", interaction.ErrContextDrifted, goalID)
			}
		} else {
			if boundOrigin, ok := sess.contexts[ctxID]; ok && boundOrigin != origin {
				d.mu.Unlock()
				err := fmt.Errorf("%w: 上下文 %s 已绑定 %s，拒绝切换到 %s", interaction.ErrTargetOutOfScope, ctxID, boundOrigin, origin)
				d.recordPolicyBlock(err)
				return nil, "", true, err
			}
			if _, ok := sess.contexts[ctxID]; !ok && (!allowCreate || hasObsRef) {
				d.mu.Unlock()
				return nil, "", true, fmt.Errorf("%w: 目标上下文 %s 不存在或已关闭", interaction.ErrContextDrifted, ctxID)
			}
		}
		d.mu.Unlock()
		return sess, ctxID, hasExplicit, nil
	}

	// 会话不存在或原进程已失效。
	if exists {
		delete(d.sessions, goalID)
		for cid := range sess.contexts {
			delete(d.contextOwners, cid)
			d.retiredContexts[cid] = goalID
		}
	}
	if !allowCreate || hasObsRef {
		d.mu.Unlock()
		if avail := d.Availability(ctx); !avail.Available {
			return nil, "", hasExplicit, fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, avail.Reason)
		}
		if hasExplicit || hasObsRef {
			return nil, "", hasExplicit, fmt.Errorf("%w: 目标上下文 %s 已关闭或未初始化，原观察引用失效", interaction.ErrContextDrifted, requestedCtxID)
		}
		return nil, "", false, fmt.Errorf("%w: 目标 %s 尚无活跃浏览器上下文，请先执行 Observe 或 Navigate", interaction.ErrContextDrifted, goalID)
	}
	d.mu.Unlock()

	avail := d.Availability(ctx)
	if !avail.Available {
		return nil, "", false, fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, avail.Reason)
	}

	startTime := d.cfg.Now()
	worker, ready, err := startGoalWorker(ctx, goalID, d.cfg, avail)
	if err != nil {
		// 仅当 worker 明确回报 route_web_socket_unavailable，或声称 ready=true 却未确认
		// route_web_socket_supported 时，才将驱动标记为缺少 WebSocket 拦截能力；
		// Chromium 缺失或瞬时启动异常绝不得永久误标为 route_web_socket_unavailable。
		isRouteWSUnavailable := ready.ErrorCode == "route_web_socket_unavailable" ||
			(ready.Ready && !ready.RouteWebSocketSupported)
		if errors.Is(err, interaction.ErrDriverUnavailable) && isRouteWSUnavailable {
			reason := strings.TrimSpace(ready.Error)
			if reason == "" {
				reason = err.Error()
			}
			d.markRouteWebSocketUnavailable(reason)
		} else {
			d.invalidateAvailability()
		}
		return nil, "", false, err
	}
	d.recordStartDuration(d.cfg.Now().Sub(startTime))

	ctxID := strings.TrimSpace(requestedCtxID)
	if ctxID == "" {
		ctxID = d.nextContextID(goalID)
	}
	newSess := &goalSession{
		goalID:    goalID,
		worker:    worker,
		contexts:  make(map[string]string),
		lastStats: make(map[string]blockStats),
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = worker.forceKillAndCleanup()
		return nil, "", false, interaction.ErrClosed
	}
	if d.routeWSBlocked {
		reason := d.avail.Reason
		d.mu.Unlock()
		_ = worker.forceKillAndCleanup()
		return nil, "", false, fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, reason)
	}
	if hasExplicit {
		if owner, exists := d.contextOwners[ctxID]; exists && owner != goalID {
			d.mu.Unlock()
			_ = worker.forceKillAndCleanup()
			return nil, "", true, fmt.Errorf("%w: 上下文 %s 属于其他目标，禁止跨目标访问", interaction.ErrCrossGoal, ctxID)
		}
		if prevOwner, retired := d.retiredContexts[ctxID]; retired {
			d.mu.Unlock()
			_ = worker.forceKillAndCleanup()
			if prevOwner != goalID {
				return nil, "", true, fmt.Errorf("%w: 上下文 %s 曾属于其他目标，禁止跨目标复用", interaction.ErrCrossGoal, ctxID)
			}
			return nil, "", true, fmt.Errorf("%w: 目标上下文 %s 已关闭或释放，原观察引用失效", interaction.ErrContextDrifted, ctxID)
		}
	}
	// 如果并发调用已为同一 goalID 创建了会话，则复用已有会话并关闭本次多余进程。
	if existing, race := d.sessions[goalID]; race && existing.worker != nil && existing.worker.alive() {
		var resolvedCtxID string
		var raceErr error
		if hasExplicit {
			if boundOrigin, ok := existing.contexts[ctxID]; ok && boundOrigin != origin {
				raceErr = fmt.Errorf("%w: 上下文 %s 已绑定 %s，拒绝切换到 %s", interaction.ErrTargetOutOfScope, ctxID, boundOrigin, origin)
			} else {
				resolvedCtxID = ctxID
			}
		} else if existing.lastCtxID != "" && existing.contexts[existing.lastCtxID] == origin {
			resolvedCtxID = existing.lastCtxID
		} else {
			resolvedCtxID = d.nextContextID(goalID)
		}
		d.mu.Unlock()
		_ = worker.forceKillAndCleanup()
		if raceErr != nil {
			d.recordPolicyBlock(raceErr)
			return nil, "", hasExplicit, raceErr
		}
		return existing, resolvedCtxID, hasExplicit, nil
	}
	d.sessions[goalID] = newSess
	hook := d.preWorkerHook
	d.mu.Unlock()

	if hook != nil {
		hook(goalID, worker)
	}
	return newSess, ctxID, hasExplicit, nil
}

func (d *Driver) bindContext(goalID string, worker *goalWorker, contextID, origin string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if sess, ok := d.sessions[goalID]; ok && (worker == nil || sess.worker == worker) {
		sess.contexts[contextID] = origin
		sess.lastCtxID = contextID
		d.contextOwners[contextID] = goalID
	}
}

func (d *Driver) hasContext(goalID, contextID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	sess, ok := d.sessions[goalID]
	if !ok {
		return false
	}
	_, exists := sess.contexts[contextID]
	return exists
}

func (d *Driver) cleanupDeadSession(goalID string, dead *goalWorker) {
	d.mu.Lock()
	if sess, ok := d.sessions[goalID]; ok && sess.worker == dead {
		delete(d.sessions, goalID)
		for cid := range sess.contexts {
			delete(d.contextOwners, cid)
			d.retiredContexts[cid] = goalID
		}
	}
	if !d.routeWSBlocked {
		d.availChecked = false
	}
	d.mu.Unlock()
}

func (d *Driver) checkClaimState(claimKey string) (interaction.ExecuteResult, error, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return notAppliedResult("驱动已关闭"), interaction.ErrClosed, true
	}
	if reason, canceled := d.canceledClaims[claimKey]; canceled {
		return notAppliedResult("动作已取消: " + reason), fmt.Errorf("%w: %s", interaction.ErrGoalStopped, reason), true
	}
	if prev, done := d.completedClaims[claimKey]; done {
		return prev, nil, true
	}
	if _, active := d.inflight[claimKey]; active {
		return interaction.ExecuteResult{
			Applied:    false,
			NotApplied: false,
			Summary:    "相同 ClaimID 正在执行中，拒绝并发重复派发",
		}, fmt.Errorf("%w: claim %s 正在执行中", interaction.ErrAlreadyClaimed, claimKey), true
	}
	if d.dispatchedClaims[claimKey] {
		return interaction.ExecuteResult{
			Applied:    false,
			NotApplied: false,
			Summary:    "相同 ClaimID 已派发过（可能因断线/超时结果未知），严禁自动重放，请先只读核对",
		}, fmt.Errorf("%w: claim %s 已派发过，禁止重放", interaction.ErrAlreadyClaimed, claimKey), true
	}
	return interaction.ExecuteResult{}, nil, false
}

func (d *Driver) tryBeginInflight(claimKey, receiptID, proposalID, goalID string, cancel context.CancelFunc) (*inflightAction, interaction.ExecuteResult, error) {
	key := claimKey
	if key == "" {
		key = fmt.Sprintf("anon-%d", d.receiptSeq.Add(1))
	}
	act := &inflightAction{
		claimID:    claimKey,
		receiptID:  receiptID,
		proposalID: proposalID,
		goalID:     goalID,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, notAppliedResult("驱动已关闭"), interaction.ErrClosed
	}
	if claimKey != "" {
		if reason, canceled := d.canceledClaims[claimKey]; canceled {
			return nil, notAppliedResult("动作已取消: " + reason), fmt.Errorf("%w: %s", interaction.ErrGoalStopped, reason)
		}
		if prev, done := d.completedClaims[claimKey]; done {
			return nil, prev, nil
		}
		if _, active := d.inflight[claimKey]; active {
			return nil, interaction.ExecuteResult{
				Applied:    false,
				NotApplied: false,
				Summary:    "相同 ClaimID 正在执行中，拒绝并发重复派发",
			}, fmt.Errorf("%w: claim %s 正在执行中", interaction.ErrAlreadyClaimed, claimKey)
		}
		if d.dispatchedClaims[claimKey] {
			return nil, interaction.ExecuteResult{
				Applied:    false,
				NotApplied: false,
				Summary:    "相同 ClaimID 已派发过，禁止重复执行",
			}, fmt.Errorf("%w: claim %s 已派发过，禁止重放", interaction.ErrAlreadyClaimed, claimKey)
		}
		d.dispatchedClaims[claimKey] = true
	}
	d.inflight[key] = act
	return act, interaction.ExecuteResult{}, nil
}

func (d *Driver) unregisterInflight(act *inflightAction) {
	if act == nil {
		return
	}
	close(act.done)
	d.mu.Lock()
	for k, v := range d.inflight {
		if v == act {
			delete(d.inflight, k)
			break
		}
	}
	d.mu.Unlock()
}

func (d *Driver) isClaimCanceled(claimKey string) bool {
	if claimKey == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.canceledClaims[claimKey]
	return ok
}

func (d *Driver) effectiveTimeout(requestedMS int) time.Duration {
	if requestedMS > 0 {
		dur := time.Duration(requestedMS) * time.Millisecond
		if dur > 2*time.Minute {
			return 2 * time.Minute
		}
		return dur
	}
	return d.cfg.DefaultActionTimeout
}

func (d *Driver) withTimeout(ctx context.Context, requestedMS int) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	dur := d.effectiveTimeout(requestedMS)
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem < dur {
			return context.WithCancel(ctx)
		}
	}
	return context.WithTimeout(ctx, dur)
}

func (d *Driver) nextContextID(goalID string) string {
	return fmt.Sprintf("ctx-%s-%d", sanitizeIDFragment(goalID), d.contextSeq.Add(1))
}

func (d *Driver) nextReceiptID() string {
	return fmt.Sprintf("bu-rcpt-%d", d.receiptSeq.Add(1))
}

func (d *Driver) buildObservationRef(snap pageSnapshot) interaction.ObservationRef {
	ts := d.cfg.Now()
	if snap.ObservedAtUnixMS > 0 {
		ts = time.UnixMilli(snap.ObservedAtUnixMS)
	}
	return interaction.ObservationRef{
		ObservationID: fmt.Sprintf("obs-%d", d.observationSeq.Add(1)),
		Revision:      snap.Revision,
		Digest:        snap.Digest,
		ObservedAt:    ts,
	}
}

func (d *Driver) buildObservationEvidence(snap pageSnapshot, obsRef interaction.ObservationRef, readContent string) interaction.EvidencePayload {
	doc := map[string]any{
		"context_id":    snap.ContextID,
		"site_origin":   snap.SiteOrigin,
		"url":           snap.URL,
		"title":         snap.Title,
		"revision":      snap.Revision,
		"digest":        snap.Digest,
		"text_excerpt":  snap.TextExcerpt,
		"storage_clean": snap.StorageClean,
		"stats":         snap.Stats,
	}
	if snap.ControlInfo != nil {
		doc["control"] = snap.ControlInfo
	}
	if readContent != "" {
		doc["read_content"] = readContent
	}
	raw, _ := json.Marshal(doc)
	return interaction.EvidencePayload{
		Kind:           interaction.EvidenceObservation,
		MediaType:      "application/json",
		Data:           raw,
		Summary:        fmt.Sprintf("页面观察快照(%s，revision=%s)", snap.SiteOrigin, snap.Revision),
		ObservationRef: obsRef,
		CapturedAt:     obsRef.ObservedAt,
	}
}

func (d *Driver) handleWorkerUnavailable(goalID string, worker *goalWorker, resp rpcResponse) bool {
	switch resp.ErrorCode {
	case "route_web_socket_unavailable", "driver_unavailable", "chromium_missing", "driver_startup_failed":
	default:
		return false
	}
	if worker != nil {
		_ = worker.forceKillAndCleanup()
		d.cleanupDeadSession(goalID, worker)
	}
	if resp.ErrorCode == "route_web_socket_unavailable" {
		d.markRouteWebSocketUnavailable(resp.Error)
	} else {
		d.invalidateAvailability()
	}
	return true
}

func (d *Driver) invalidateAvailability() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.routeWSBlocked {
		d.availChecked = false
	}
}

func (d *Driver) markRouteWebSocketUnavailable(reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.routeWSBlocked = true
	d.availChecked = true
	d.avail.Available = false
	d.avail.RouteWebSocketSupported = false
	hasPrereq := false
	for _, p := range d.avail.MissingPrereqs {
		if p == "BrowserContext.route_web_socket" {
			hasPrereq = true
			break
		}
	}
	if !hasPrereq {
		d.avail.MissingPrereqs = append(d.avail.MissingPrereqs, "BrowserContext.route_web_socket")
	}
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		d.avail.Reason = trimmed
	} else if d.avail.Reason == "" {
		d.avail.Reason = "Playwright 不支持 BrowserContext.route_web_socket，驱动不可用"
	}
}

func (d *Driver) mapWorkerError(resp rpcResponse) error {
	code := resp.ErrorCode
	message := resp.Error
	countPolicy := resp.PolicyBlock || (resp.Stats == nil && resp.NotApplied)
	switch code {
	case "route_web_socket_unavailable", "driver_unavailable", "chromium_missing", "driver_startup_failed":
		return fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, message)
	case "target_out_of_scope":
		if countPolicy {
			d.mu.Lock()
			d.metrics.BlockedPolicyRequests++
			d.metrics.BlockedRequests++
			d.mu.Unlock()
		} else if resp.Stats == nil {
			d.mu.Lock()
			d.metrics.BlockedNetworkRequests++
			d.metrics.BlockedRequests++
			d.mu.Unlock()
		}
		return fmt.Errorf("%w: %s", interaction.ErrTargetOutOfScope, message)
	case "sensitive_target":
		d.mu.Lock()
		d.metrics.BlockedSensitive++
		d.mu.Unlock()
		return fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, message)
	case "popup_blocked":
		if resp.PolicyBlock || resp.Stats == nil {
			d.mu.Lock()
			d.metrics.BlockedPopups++
			d.mu.Unlock()
		}
		return fmt.Errorf("%w: %s", interaction.ErrForbidden, message)
	case "download_blocked":
		if resp.PolicyBlock || resp.Stats == nil {
			d.mu.Lock()
			d.metrics.BlockedDownloads++
			d.mu.Unlock()
		}
		return fmt.Errorf("%w: %s", interaction.ErrForbidden, message)
	case "upload_blocked":
		if resp.PolicyBlock || resp.Stats == nil {
			d.mu.Lock()
			d.metrics.BlockedUploads++
			d.mu.Unlock()
		}
		return fmt.Errorf("%w: %s", interaction.ErrForbidden, message)
	case "blocked_submit":
		if resp.PolicyBlock || resp.Stats == nil {
			d.mu.Lock()
			d.metrics.BlockedSubmits++
			d.mu.Unlock()
		}
		return fmt.Errorf("%w: %s", interaction.ErrForbidden, message)
	case "context_drifted":
		return fmt.Errorf("%w: %s", interaction.ErrContextDrifted, message)
	case "invalid_input":
		return fmt.Errorf("%w: %s", interaction.ErrInvalidInput, message)
	case "timeout":
		return fmt.Errorf("%w: %s", context.DeadlineExceeded, message)
	default:
		return fmt.Errorf("browser worker 错误(%s): %s", code, message)
	}
}

func (d *Driver) wrapTransportError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, interaction.ErrDriverDisconnected) {
		return err
	}
	return fmt.Errorf("%w: %v", interaction.ErrDriverDisconnected, err)
}

func (d *Driver) recordPolicyBlock(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case errors.Is(err, interaction.ErrTargetOutOfScope):
		d.metrics.BlockedPolicyRequests++
		d.metrics.BlockedRequests++
	case errors.Is(err, interaction.ErrSensitiveTargetRejected):
		d.metrics.BlockedSensitive++
	case errors.Is(err, interaction.ErrCredentialLeakBlocked):
		d.metrics.BlockedCredentials++
	}
}

func (d *Driver) recordWorkerStats(goalID, contextID string, stats blockStats, discarded bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var prev blockStats
	if sess, ok := d.sessions[goalID]; ok {
		if sess.lastStats == nil {
			sess.lastStats = make(map[string]blockStats)
		}
		if existing, found := sess.lastStats[contextID]; found &&
			(existing.Epoch == 0 || stats.Epoch == 0 || existing.Epoch == stats.Epoch) {
			prev = existing
		}
		if discarded {
			delete(sess.lastStats, contextID)
		} else {
			sess.lastStats[contextID] = stats
		}
	}
	if delta := stats.BlockedRequests - prev.BlockedRequests; delta > 0 {
		d.metrics.BlockedNetworkRequests += int64(delta)
		d.metrics.BlockedRequests += int64(delta)
	}
	if delta := (stats.BlockedPopups + stats.BlockedDialogs) - (prev.BlockedPopups + prev.BlockedDialogs); delta > 0 {
		d.metrics.BlockedPopups += int64(delta)
	}
	if delta := stats.BlockedDownloads - prev.BlockedDownloads; delta > 0 {
		d.metrics.BlockedDownloads += int64(delta)
	}
	if delta := stats.BlockedFilechoosers - prev.BlockedFilechoosers; delta > 0 {
		d.metrics.BlockedUploads += int64(delta)
	}
	if delta := stats.BlockedSubmits - prev.BlockedSubmits; delta > 0 {
		d.metrics.BlockedSubmits += int64(delta)
	}
}

func (d *Driver) recordStartDuration(dur time.Duration) {
	ms := dur.Milliseconds()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.metrics.StartCount++
	d.metrics.LastStartMS = ms
	if ms > d.metrics.MaxStartMS {
		d.metrics.MaxStartMS = ms
	}
}

func (d *Driver) recordActionDuration(dur time.Duration) {
	ms := dur.Milliseconds()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.metrics.ActionCount++
	d.metrics.LastActionMS = ms
	if ms > d.metrics.MaxActionMS {
		d.metrics.MaxActionMS = ms
	}
}

func (d *Driver) recordStopDuration(dur time.Duration) {
	ms := dur.Milliseconds()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.metrics.StopCount++
	d.metrics.LastStopMS = ms
	if ms > d.metrics.MaxStopMS {
		d.metrics.MaxStopMS = ms
	}
}

func notAppliedResult(summary string) interaction.ExecuteResult {
	return interaction.ExecuteResult{
		Applied:    false,
		NotApplied: true,
		Summary:    summary,
	}
}

func controlMap(ctrl interaction.ControlRef) map[string]any {
	if ctrl.ControlID == "" && ctrl.Locator == "" && ctrl.Role == "" && ctrl.Label == "" {
		return nil
	}
	return map[string]any{
		"control_id": ctrl.ControlID,
		"role":       ctrl.Role,
		"locator":    ctrl.Locator,
		"label":      ctrl.Label,
		"sensitive":  ctrl.Sensitive,
	}
}

func controlDisplayName(ctrl interaction.ControlRef) string {
	if ctrl.Label != "" {
		return ctrl.Label
	}
	if ctrl.ControlID != "" {
		return ctrl.ControlID
	}
	return ctrl.Locator
}

func decodeSnapshot(raw any) (pageSnapshot, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return pageSnapshot{}, fmt.Errorf("序列化页面快照失败: %w", err)
	}
	var snap pageSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return pageSnapshot{}, fmt.Errorf("解析页面快照失败: %w", err)
	}
	return snap, nil
}

func decodeAssertions(raw any) ([]workerAssertionResult, error) {
	if raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("序列化断言结果失败: %w", err)
	}
	var out []workerAssertionResult
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("解析断言结果失败: %w", err)
	}
	return out, nil
}

func sanitizeIDFragment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 24 {
			break
		}
	}
	if b.Len() == 0 {
		return "goal"
	}
	return b.String()
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
