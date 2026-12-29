package interaction

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type syntheticTargetState struct {
	URL            string
	SiteOrigin     string
	AppID          string
	ProcessID      int
	WindowID       string
	WindowTitle    string
	Focused        bool
	Obscured       bool
	Revision       string
	Controls       map[string]string
	SensitiveCtrls map[string]bool
	LastScreenshot []byte
}

// syntheticDriver 是线程安全、按 GoalID 隔离的合成测试驱动，
// 可模拟浏览器（BU）与桌面窗口（CU）的全部受控动作、观察漂移、断线、超时、取消与重复回执。
type syntheticDriver struct {
	mu     sync.Mutex
	desc   DriverDescriptor
	states map[string]*syntheticTargetState

	observeCalls atomic.Int64
	executeCalls atomic.Int64
	verifyCalls  atomic.Int64
	cancelCalls  atomic.Int64

	executedReqs []ExecuteRequest
	cancelReqs   []CancelRequest

	onObserve func(ctx context.Context, req ObserveRequest, st *syntheticTargetState) (ObserveResult, bool, error)
	onExecute func(ctx context.Context, req ExecuteRequest, st *syntheticTargetState) (ExecuteResult, bool, error)
	onVerify  func(ctx context.Context, req VerifyRequest, st *syntheticTargetState) (VerifyResult, bool, error)
	onCancel  func(ctx context.Context, req CancelRequest) (CancelResult, bool, error)
}

func newSyntheticBrowserDriver(id, version, instanceID string) *syntheticDriver {
	return &syntheticDriver{
		desc: DriverDescriptor{
			ID:         id,
			Kind:       DriverBrowser,
			Version:    version,
			InstanceID: instanceID,
			Title:      "合成浏览器驱动",
			Summary:    "用于离线单元测试的合成浏览器交互适配器",
			Actions: []ActionKind{
				ActionRead,
				ActionScreenshot,
				ActionClick,
				ActionInput,
				ActionNavigate,
				ActionVerify,
			},
			Scopes: []Scope{ScopeObserve, ScopeScreenshot, ScopeInteract},
		},
		states: make(map[string]*syntheticTargetState),
	}
}

func newSyntheticDesktopDriver(id, version, instanceID string) *syntheticDriver {
	return &syntheticDriver{
		desc: DriverDescriptor{
			ID:         id,
			Kind:       DriverDesktop,
			Version:    version,
			InstanceID: instanceID,
			Title:      "合成桌面窗口驱动",
			Summary:    "用于离线单元测试的合成原生窗口交互适配器",
			Actions: []ActionKind{
				ActionRead,
				ActionScreenshot,
				ActionClick,
				ActionInput,
				ActionVerify,
			},
			Scopes: []Scope{ScopeObserve, ScopeScreenshot, ScopeInteract},
		},
		states: make(map[string]*syntheticTargetState),
	}
}

func (d *syntheticDriver) Descriptor() DriverDescriptor {
	d.mu.Lock()
	defer d.mu.Unlock()
	return cloneDescriptor(d.desc)
}

func (d *syntheticDriver) SetGoalState(goalID string, st *syntheticTargetState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st.Controls == nil {
		st.Controls = make(map[string]string)
	}
	if st.SensitiveCtrls == nil {
		st.SensitiveCtrls = make(map[string]bool)
	}
	d.states[goalID] = st
}

func (d *syntheticDriver) getOrInitStateLocked(goalID string, target TargetRef) *syntheticTargetState {
	st, ok := d.states[goalID]
	if ok {
		return st
	}
	st = &syntheticTargetState{
		URL:            target.URL,
		SiteOrigin:     target.SiteOrigin,
		AppID:          target.AppID,
		ProcessID:      target.ProcessID,
		WindowID:       target.WindowID,
		WindowTitle:    target.WindowTitle,
		Focused:        true,
		Obscured:       false,
		Revision:       target.ObservationRef.Revision,
		Controls:       make(map[string]string),
		SensitiveCtrls: make(map[string]bool),
	}
	d.states[goalID] = st
	return st
}

func (d *syntheticDriver) ExecutedRequests() []ExecuteRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.executedReqs)
}

func (d *syntheticDriver) CancelRequests() []CancelRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.cancelReqs)
}

func (d *syntheticDriver) Observe(ctx context.Context, req ObserveRequest) (ObserveResult, error) {
	d.observeCalls.Add(1)
	d.mu.Lock()
	st := d.getOrInitStateLocked(req.GoalID, req.Target)
	hook := d.onObserve
	d.mu.Unlock()

	if hook != nil {
		res, handled, err := hook(ctx, req, st)
		if handled || err != nil {
			return res, err
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	curTarget := req.Target
	if req.Target.Kind == TargetSite {
		curTarget.SiteOrigin = st.SiteOrigin
		curTarget.URL = st.URL
	} else {
		curTarget.AppID = st.AppID
		curTarget.ProcessID = st.ProcessID
		curTarget.WindowID = st.WindowID
		curTarget.WindowTitle = st.WindowTitle
	}
	curTarget.ObservationRef = ObservationRef{
		ObservationID: "obs_" + req.GoalID + "_" + st.Revision,
		Revision:      st.Revision,
		ObservedAt:    time.Now().UTC(),
	}

	ctrlMatched := true
	ctrlSensitive := false
	if req.Control.ControlID != "" {
		if st.SensitiveCtrls[req.Control.ControlID] {
			ctrlSensitive = true
		}
		if _, exists := st.Controls[req.Control.ControlID]; !exists && len(st.Controls) > 0 {
			ctrlMatched = false
		}
	}

	return ObserveResult{
		TargetMatched:    true,
		ControlMatched:   ctrlMatched,
		Focused:          st.Focused,
		Obscured:         st.Obscured,
		ControlSensitive: ctrlSensitive,
		CurrentTarget:    curTarget,
		CurrentControl:   req.Control,
		Summary:          fmt.Sprintf("已观察目标 %s (rev=%s)", req.GoalID, st.Revision),
		Evidence: &EvidencePayload{
			Kind:           EvidenceObservation,
			MediaType:      "application/json",
			Data:           []byte(fmt.Sprintf(`{"goal":%q,"rev":%q}`, req.GoalID, st.Revision)),
			Summary:        fmt.Sprintf("前置观察快照 rev=%s", st.Revision),
			ObservationRef: curTarget.ObservationRef,
			CapturedAt:     time.Now().UTC(),
		},
	}, nil
}

func (d *syntheticDriver) Execute(ctx context.Context, req ExecuteRequest) (ExecuteResult, error) {
	d.executeCalls.Add(1)
	d.mu.Lock()
	d.executedReqs = append(d.executedReqs, req)
	st := d.getOrInitStateLocked(req.GoalID, req.Target)
	hook := d.onExecute
	d.mu.Unlock()

	if hook != nil {
		res, handled, err := hook(ctx, req, st)
		if handled || err != nil {
			return res, err
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	res := ExecuteResult{
		DriverReceiptID: "drvrcp_" + req.ClaimID,
		Applied:         true,
	}

	switch req.Action {
	case ActionInput:
		if req.Params.ClearFirst {
			st.Controls[req.Control.ControlID] = req.Params.Text
		} else {
			st.Controls[req.Control.ControlID] = st.Controls[req.Control.ControlID] + req.Params.Text
		}
		res.Summary = fmt.Sprintf("已向控件 %s 写入文本（%d 字符）", req.Control.ControlID, len([]rune(req.Params.Text)))
	case ActionClick:
		if req.Control.ControlID == "verify-btn" {
			qty := strings.TrimSpace(st.Controls["qty-input"])
			if qty == "5" {
				st.Controls["result-box"] = "ok"
			} else {
				st.Controls["result-box"] = "low"
			}
		} else {
			st.Controls[req.Control.ControlID+"_clicked"] = "true"
		}
		res.Summary = fmt.Sprintf("已点击控件 %s", req.Control.ControlID)
	case ActionNavigate:
		st.URL = req.Params.URL
		res.Summary = fmt.Sprintf("已导航至 %s", req.Params.URL)
	case ActionRead:
		val := st.Controls[req.Control.ControlID]
		res.Summary = fmt.Sprintf("读取控件 %s 完成", req.Control.ControlID)
		res.Evidence = []EvidencePayload{{
			Kind:      EvidenceObservation,
			MediaType: "text/plain",
			Data:      []byte(val),
			Summary:   fmt.Sprintf("读取控件 %s 快照", req.Control.ControlID),
		}}
	case ActionScreenshot:
		img := st.LastScreenshot
		if len(img) == 0 {
			img = []byte("PNG-SYNTHETIC-SECRET-PIXELS-" + req.GoalID)
		}
		res.Summary = "局部截图采集完成"
		res.Evidence = []EvidencePayload{{
			Kind:      EvidenceScreenshot,
			MediaType: "image/png",
			Data:      slices.Clone(img),
			Summary:   "目标局部截图",
		}}
	case ActionVerify:
		res.Summary = "只读核验执行完成"
	}
	return res, nil
}

func (d *syntheticDriver) Verify(ctx context.Context, req VerifyRequest) (VerifyResult, error) {
	d.verifyCalls.Add(1)
	d.mu.Lock()
	st := d.getOrInitStateLocked(req.GoalID, req.Target)
	hook := d.onVerify
	d.mu.Unlock()

	if hook != nil {
		res, handled, err := hook(ctx, req, st)
		if handled || err != nil {
			return res, err
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now().UTC()
	var results []AssertionResult
	allOK := true
	for _, a := range req.Expected.Assertions {
		passed := false
		actual := ""
		switch a.Kind {
		case "control_text_equals":
			actual = st.Controls[a.ControlID]
			passed = actual == a.ExpectedValue
		case "control_text_contains":
			actual = st.Controls[a.ControlID]
			passed = strings.Contains(actual, a.ExpectedValue)
		case "url_prefix":
			actual = st.URL
			passed = strings.HasPrefix(st.URL, a.ExpectedValue)
		default:
			passed = true
		}
		if !passed {
			allOK = false
		}
		results = append(results, AssertionResult{
			ID:          a.ID,
			Kind:        a.Kind,
			ControlID:   a.ControlID,
			Passed:      passed,
			Summary:     fmt.Sprintf("断言 %s passed=%t", a.Kind, passed),
			ActualHash:  sha256Hex([]byte(actual))[:12],
			EvaluatedAt: now,
		})
	}
	return VerifyResult{
		Verified:           true,
		AppliedObserved:    allOK,
		NotAppliedObserved: !allOK,
		Summary:            fmt.Sprintf("只读核验完成（断言 %d 条，全部通过=%t）", len(results), allOK),
		Assertions:         results,
		Evidence: &EvidencePayload{
			Kind:       EvidenceObservation,
			MediaType:  "application/json",
			Data:       []byte(fmt.Sprintf(`{"url":%q,"controls_count":%d}`, st.URL, len(st.Controls))),
			Summary:    "执行后只读观察证据",
			CapturedAt: now,
		},
	}, nil
}

func (d *syntheticDriver) Cancel(ctx context.Context, req CancelRequest) (CancelResult, error) {
	d.cancelCalls.Add(1)
	d.mu.Lock()
	d.cancelReqs = append(d.cancelReqs, req)
	hook := d.onCancel
	d.mu.Unlock()

	if hook != nil {
		res, handled, err := hook(ctx, req)
		if handled || err != nil {
			return res, err
		}
	}
	return CancelResult{
		Acknowledged: true,
		Stopped:      true,
		Detail:       "合成驱动已确认停止",
	}, nil
}

type staticGoalContextProvider struct {
	mu   sync.RWMutex
	ctxs map[string]GoalContext
}

func (p *staticGoalContextProvider) Set(gc GoalContext) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ctxs[gc.GoalID] = gc
}

func (p *staticGoalContextProvider) GetGoalContext(_ context.Context, goalID string) (GoalContext, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	gc, ok := p.ctxs[goalID]
	if !ok {
		return GoalContext{}, ErrNotFound
	}
	return gc, nil
}
