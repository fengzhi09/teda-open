package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"strings"
	"testing"
	"time"

	"teda/internal/interaction"
)

func hostCaller() interaction.Caller {
	return interaction.Caller{Role: interaction.CallerHost, Subject: "host-selector", ClientID: "tui"}
}

func userCaller() interaction.Caller {
	return interaction.Caller{Role: interaction.CallerUser, Subject: "user-1", ClientID: "web"}
}

func allScopes() []interaction.Scope {
	return []interaction.Scope{
		interaction.ScopeObserve,
		interaction.ScopeScreenshot,
		interaction.ScopeInteract,
	}
}

func TestSessionUnavailableAndPlatformHonesty(t *testing.T) {
	ctx := context.Background()

	// 1. 未配置显示会话：明确不可用，绝不隐式读取真实桌面
	drv, err := NewDriver(Config{})
	if err != nil {
		t.Fatalf("NewDriver(empty) error: %v", err)
	}
	defer drv.Close()

	desc := drv.Descriptor()
	if desc.Kind != interaction.DriverDesktop {
		t.Fatalf("unexpected driver kind: %s", desc.Kind)
	}
	for _, a := range desc.Actions {
		if a == interaction.ActionNavigate {
			t.Fatalf("desktop driver must not advertise navigate")
		}
	}
	st := drv.Status(ctx)
	if st.Available {
		t.Fatalf("expected unavailable when display session not configured")
	}
	if _, err := drv.Probe(ctx); !errors.Is(err, interaction.ErrDriverUnavailable) {
		t.Fatalf("expected ErrDriverUnavailable, got %v", err)
	}
	if drv.WorkerPID() != 0 {
		t.Fatalf("must not spawn worker when session config is invalid")
	}

	// 2. Wayland 会话：明确拒绝且不宣称支持
	waylandDrv, err := NewDriver(Config{
		Session: SessionConfig{SessionType: "wayland", Display: "wayland-0"},
	})
	if err != nil {
		t.Fatalf("NewDriver(wayland) error: %v", err)
	}
	defer waylandDrv.Close()
	if _, err := waylandDrv.Probe(ctx); !errors.Is(err, interaction.ErrDriverUnavailable) {
		t.Fatalf("expected ErrDriverUnavailable for wayland, got %v", err)
	}

	// 3. 缺少 DBus/AT-SPI 地址：拒绝无控件识别能力运行
	noBusDrv, err := NewDriver(Config{
		Session: SessionConfig{SessionType: "x11", Display: ":99"},
	})
	if err != nil {
		t.Fatalf("NewDriver(no bus) error: %v", err)
	}
	defer noBusDrv.Close()
	if _, err := noBusDrv.Probe(ctx); !errors.Is(err, interaction.ErrDriverUnavailable) {
		t.Fatalf("expected ErrDriverUnavailable when DBus/AT-SPI missing, got %v", err)
	}

	// 4. 平台信息必须诚实标明首验架构，不宣称其他平台
	pinfo := drv.PlatformInfo()
	if pinfo.ValidatedPlatform != ValidatedPlatform {
		t.Fatalf("expected validated platform %s, got %s", ValidatedPlatform, pinfo.ValidatedPlatform)
	}
}

func TestSyntheticHappyPathObserveFocusScreenshotInputClickVerify(t *testing.T) {
	ctx := context.Background()
	sb := newSyntheticBackend()
	win1 := makeDraftSyntheticWindow("0x400003", 1001, 50001, "TEDA Synthetic Draft")
	win2 := makeDraftSyntheticWindow("0x600003", 1002, 50002, "Second Window")
	sb.addWindow(win1)
	sb.addWindow(win2)

	drv, err := NewDriver(Config{Backend: sb})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	// 工具调用方不得自行选窗绑定
	if _, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:        "goal-1",
		ContextID:     "ctx-1",
		WindowID:      "0x400003",
		GrantedScopes: allScopes(),
		SelectedBy:    interaction.Caller{Role: interaction.CallerTool, Subject: "mcp-tool"},
	}); !errors.Is(err, interaction.ErrUntrustedCaller) {
		t.Fatalf("expected ErrUntrustedCaller for tool caller, got %v", err)
	}

	// 权限不明（空作用域）必须拒绝
	if _, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:     "goal-1",
		ContextID:  "ctx-1",
		WindowID:   "0x400003",
		SelectedBy: userCaller(),
	}); !errors.Is(err, interaction.ErrScopeDenied) {
		t.Fatalf("expected ErrScopeDenied for empty scopes, got %v", err)
	}

	// 受信选窗绑定窗口 1
	binding, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:        "goal-1",
		ContextID:     "ctx-1",
		WindowID:      "0x400003",
		GrantedScopes: allScopes(),
		AllowFocus:    true,
		SelectedBy:    userCaller(),
	})
	if err != nil {
		t.Fatalf("BindWindow: %v", err)
	}

	// 初始无任何窗口持焦，授权范围内聚焦目标窗口
	focusObs, err := drv.FocusWindow(ctx, FocusRequest{
		GoalID: "goal-1",
		Target: binding.TargetRef(),
	})
	if err != nil {
		t.Fatalf("FocusWindow: %v", err)
	}
	if !focusObs.Focused || !focusObs.TargetMatched {
		t.Fatalf("expected focused matched window, got %+v", focusObs)
	}

	// 观察目标窗口与输入控件，确认密码框正文绝不泄露到观察证据
	obs, err := drv.Observe(ctx, interaction.ObserveRequest{
		GoalID:  "goal-1",
		Target:  focusObs.CurrentTarget,
		Control: interaction.ControlRef{ControlID: "atspi:0/1:text"},
	})
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !obs.TargetMatched || !obs.ControlMatched || !obs.Focused || obs.Obscured || obs.ControlSensitive {
		t.Fatalf("unexpected observe result: %+v", obs)
	}
	if obs.Evidence == nil || strings.Contains(string(obs.Evidence.Data), "MUST-NEVER-LEAK") {
		t.Fatalf("password text leaked into observation evidence!")
	}

	// 局部截图（窗口内子区域）
	shotRes, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID:    "claim-shot-1",
		ProposalID: "prop-shot-1",
		GoalID:     "goal-1",
		Target:     obs.CurrentTarget,
		Action:     interaction.ActionScreenshot,
		Params: interaction.ActionParams{
			Region: &interaction.Region{X: 10, Y: 10, Width: 200, Height: 100},
		},
	})
	if err != nil {
		t.Fatalf("Execute(screenshot): %v", err)
	}
	if !shotRes.Applied || len(shotRes.Evidence) != 1 || shotRes.Evidence[0].Kind != interaction.EvidenceScreenshot {
		t.Fatalf("unexpected screenshot result: %+v", shotRes)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(shotRes.Evidence[0].Data))
	if err != nil || cfg.Width != 200 || cfg.Height != 100 {
		t.Fatalf("invalid cropped PNG: err=%v, %dx%d", err, cfg.Width, cfg.Height)
	}

	// 定向输入非敏感草稿（附前后重读核验）
	draft := "客户草稿-库存核对-2026"
	inRes, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID:    "claim-in-1",
		ProposalID: "prop-in-1",
		GoalID:     "goal-1",
		Target:     obs.CurrentTarget,
		Control:    interaction.ControlRef{ControlID: "atspi:0/1:text", Role: "text"},
		Action:     interaction.ActionInput,
		Params:     interaction.ActionParams{Text: draft, ClearFirst: true},
		Expected: interaction.ExpectedOutcome{
			Summary: "草稿框内容应与输入一致",
			Assertions: []interaction.OutcomeAssertion{
				{ID: "a1", Kind: "control_text_equals", ControlID: "atspi:0/1:text", ExpectedValue: draft},
			},
		},
	})
	if err != nil {
		t.Fatalf("Execute(input): %v", err)
	}
	if !inRes.Applied || len(inRes.Evidence) != 2 {
		t.Fatalf("expected before+after evidence, got %+v", inRes)
	}

	// 同一 ClaimID 严禁重复执行
	if dupRes, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID:    "claim-in-1",
		ProposalID: "prop-in-1",
		GoalID:     "goal-1",
		Target:     obs.CurrentTarget,
		Control:    interaction.ControlRef{ControlID: "atspi:0/1:text", Role: "text"},
		Action:     interaction.ActionInput,
		Params:     interaction.ActionParams{Text: "again"},
	}); !errors.Is(err, interaction.ErrAlreadyClaimed) || !dupRes.NotApplied {
		t.Fatalf("expected ErrAlreadyClaimed with NotApplied=true, got res=%+v err=%v", dupRes, err)
	}

	// 重新观察以获取最新观察修订，再点击 Apply 按钮
	obsAfterIn, err := drv.Observe(ctx, interaction.ObserveRequest{
		GoalID:  "goal-1",
		Target:  binding.TargetRef(),
		Control: interaction.ControlRef{ControlID: "atspi:0/3:push-button"},
	})
	if err != nil {
		t.Fatalf("Observe after input: %v", err)
	}
	clickRes, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID:    "claim-click-1",
		ProposalID: "prop-click-1",
		GoalID:     "goal-1",
		Target:     obsAfterIn.CurrentTarget,
		Control:    interaction.ControlRef{ControlID: "atspi:0/3:push-button", Role: "push-button"},
		Action:     interaction.ActionClick,
		Expected: interaction.ExpectedOutcome{
			Summary: "状态标签应显示 applied",
			Assertions: []interaction.OutcomeAssertion{
				{ID: "s1", Kind: "control_text_equals", ControlID: "atspi:0/0:label", ExpectedValue: "applied:" + draft},
			},
		},
	})
	if err != nil {
		t.Fatalf("Execute(click): %v", err)
	}
	if !clickRes.Applied {
		t.Fatalf("expected click applied")
	}

	// 只读 Verify 核验结果，且第二窗口完全不受影响
	ver, err := drv.Verify(ctx, interaction.VerifyRequest{
		GoalID: "goal-1",
		Target: binding.TargetRef(),
		Expected: interaction.ExpectedOutcome{
			Assertions: []interaction.OutcomeAssertion{
				{ID: "v1", Kind: "control_text_equals", ControlID: "atspi:0/1:text", ExpectedValue: draft},
				{ID: "v2", Kind: "control_text_equals", ControlID: "atspi:0/0:label", ExpectedValue: "applied:" + draft},
				{ID: "v3", Kind: "window_focused", ExpectedValue: "true"},
			},
		},
	})
	if err != nil || !ver.Verified || !ver.AppliedObserved {
		t.Fatalf("Verify failed: res=%+v err=%v", ver, err)
	}
	if got2 := sb.getControlText("0x600003", "atspi:0/1:text"); got2 != "" {
		t.Fatalf("second window must remain untouched, got %q", got2)
	}
}

func TestScopeRevocationAndCancelNoRedo(t *testing.T) {
	ctx := context.Background()
	sb := newSyntheticBackend()
	win1 := makeDraftSyntheticWindow("0x400003", 1001, 50001, "TEDA Cancel Test")
	sb.addWindow(win1)
	sb.setFocus("0x400003")

	drv, err := NewDriver(Config{Backend: sb})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	binding, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:        "goal-c",
		ContextID:     "ctx-c",
		WindowID:      "0x400003",
		GrantedScopes: allScopes(),
		SelectedBy:    userCaller(),
	})
	if err != nil {
		t.Fatalf("BindWindow: %v", err)
	}

	// 1. 预先取消某提案后，后续执行严禁重做
	cancelRes, err := drv.Cancel(ctx, interaction.CancelRequest{
		ClaimID:    "claim-canceled",
		ProposalID: "prop-canceled",
		GoalID:     "goal-c",
		Target:     binding.TargetRef(),
		Reason:     "用户主动停止",
	})
	if err != nil || !cancelRes.Acknowledged || !cancelRes.Stopped {
		t.Fatalf("unexpected Cancel result: %+v err=%v", cancelRes, err)
	}
	if res, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID:    "claim-canceled",
		ProposalID: "prop-canceled",
		GoalID:     "goal-c",
		Target:     binding.TargetRef(),
		Control:    interaction.ControlRef{ControlID: "atspi:0/1:text"},
		Action:     interaction.ActionInput,
		Params:     interaction.ActionParams{Text: "never-redo"},
	}); !errors.Is(err, interaction.ErrProposalCanceled) || !res.NotApplied {
		t.Fatalf("canceled claim must not execute: res=%+v err=%v", res, err)
	}

	// 2. 在途执行期间调用 Cancel：中止底层操作，不伪造 NotApplied，并阻止同一提案重做
	sb.mu.Lock()
	sb.blockInput = make(chan struct{})
	sb.inputStarted = make(chan struct{}, 1)
	sb.mu.Unlock()

	errCh := make(chan error, 1)
	resCh := make(chan interaction.ExecuteResult, 1)
	go func() {
		r, e := drv.Execute(ctx, interaction.ExecuteRequest{
			ClaimID:    "claim-inflight",
			ProposalID: "prop-inflight",
			GoalID:     "goal-c",
			Target:     binding.TargetRef(),
			Control:    interaction.ControlRef{ControlID: "atspi:0/1:text"},
			Action:     interaction.ActionInput,
			Params:     interaction.ActionParams{Text: "inflight"},
		})
		resCh <- r
		errCh <- e
	}()

	select {
	case <-sb.inputStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight input did not start")
	}

	cRes, err := drv.Cancel(ctx, interaction.CancelRequest{
		ClaimID:    "claim-inflight",
		ProposalID: "prop-inflight",
		GoalID:     "goal-c",
		Target:     binding.TargetRef(),
		Reason:     "运行中紧急停止",
	})
	if err != nil || !cRes.Acknowledged || !cRes.Stopped {
		t.Fatalf("Cancel in-flight failed: res=%+v err=%v", cRes, err)
	}
	if sb.abortCount.Load() == 0 {
		t.Fatalf("expected backend AbortInFlight to be called")
	}
	inFlightRes := <-resCh
	inFlightErr := <-errCh
	if !errors.Is(inFlightErr, interaction.ErrProposalCanceled) {
		t.Fatalf("expected ErrProposalCanceled, got %v", inFlightErr)
	}
	if inFlightRes.Applied || inFlightRes.NotApplied {
		t.Fatalf("in-flight canceled action must report unknown effect (Applied=false, NotApplied=false), got %+v", inFlightRes)
	}

	// 同一提案换新 ClaimID 也禁止重做
	sb.mu.Lock()
	sb.blockInput = nil
	sb.mu.Unlock()
	if res, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID:    "claim-retry-after-cancel",
		ProposalID: "prop-inflight",
		GoalID:     "goal-c",
		Target:     binding.TargetRef(),
		Control:    interaction.ControlRef{ControlID: "atspi:0/1:text"},
		Action:     interaction.ActionInput,
		Params:     interaction.ActionParams{Text: "retry"},
	}); !errors.Is(err, interaction.ErrProposalCanceled) || !res.NotApplied {
		t.Fatalf("canceled proposal must not be retried: res=%+v err=%v", res, err)
	}

	// 3. 单独撤销截图权限：观察仍可用，截图立即拒绝
	if err := drv.RevokeScope("goal-c", "ctx-c", interaction.ScopeScreenshot, "收回截图权限"); err != nil {
		t.Fatalf("RevokeScope: %v", err)
	}
	if _, err := drv.Observe(ctx, interaction.ObserveRequest{
		GoalID: "goal-c",
		Target: binding.TargetRef(),
	}); err != nil {
		t.Fatalf("Observe should still succeed after revoking only screenshot: %v", err)
	}
	if res, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID: "c-shot-revoked",
		GoalID:  "goal-c",
		Target:  binding.TargetRef(),
		Action:  interaction.ActionScreenshot,
	}); !errors.Is(err, interaction.ErrPermissionRevoked) || !res.NotApplied {
		t.Fatalf("expected ErrPermissionRevoked for screenshot, got res=%+v err=%v", res, err)
	}

	// 4. 撤销整项目标绑定：全部操作拒绝
	if err := drv.RevokeGoal("goal-c", "用户撤权"); err != nil {
		t.Fatalf("RevokeGoal: %v", err)
	}
	if _, err := drv.Observe(ctx, interaction.ObserveRequest{
		GoalID: "goal-c",
		Target: binding.TargetRef(),
	}); !errors.Is(err, interaction.ErrPermissionRevoked) {
		t.Fatalf("expected ErrPermissionRevoked after RevokeGoal, got %v", err)
	}
}

func TestInputReadbackMismatchAndStaleObservation(t *testing.T) {
	ctx := context.Background()
	sb := newSyntheticBackend()
	win1 := makeDraftSyntheticWindow("0x400003", 1001, 50001, "TEDA Readback Test")
	sb.addWindow(win1)
	sb.setFocus("0x400003")

	drv, err := NewDriver(Config{Backend: sb})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	binding, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:        "goal-r",
		ContextID:     "ctx-r",
		WindowID:      "0x400003",
		GrantedScopes: allScopes(),
		SelectedBy:    hostCaller(),
	})
	if err != nil {
		t.Fatalf("BindWindow: %v", err)
	}

	// 1. 模拟输入后回读不一致：明确报错且 Applied=true（不盲重放）
	sb.corruptReadback = true
	obs1, err := drv.Observe(ctx, interaction.ObserveRequest{
		GoalID: "goal-r",
		Target: binding.TargetRef(),
	})
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	res, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID: "c-mismatch",
		GoalID:  "goal-r",
		Target:  obs1.CurrentTarget,
		Control: interaction.ControlRef{ControlID: "atspi:0/1:text"},
		Action:  interaction.ActionInput,
		Params:  interaction.ActionParams{Text: "expected-draft", ClearFirst: true},
	})
	if !errors.Is(err, interaction.ErrContextDrifted) || !res.Applied {
		t.Fatalf("expected ErrContextDrifted with Applied=true on readback mismatch, got res=%+v err=%v", res, err)
	}

	// 2. 尝试复用过期的 obs1 引用执行下一个动作：必须因观察修订过期而拒发
	sb.corruptReadback = false
	if staleRes, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID: "c-stale-obs",
		GoalID:  "goal-r",
		Target:  obs1.CurrentTarget,
		Control: interaction.ControlRef{ControlID: "atspi:0/1:text"},
		Action:  interaction.ActionInput,
		Params:  interaction.ActionParams{Text: "stale"},
	}); !errors.Is(err, interaction.ErrContextDrifted) || !staleRes.NotApplied {
		t.Fatalf("expected ErrContextDrifted with NotApplied=true for stale observation, got res=%+v err=%v", staleRes, err)
	}
}

func TestAllowlistPIDReuseAmbiguousControlAndVerifyAssertions(t *testing.T) {
	ctx := context.Background()
	sb := newSyntheticBackend()
	win1 := makeDraftSyntheticWindow("0x400003", 1001, 50001, "TEDA Allowlist Test")
	// 添加两个同名标签控件测试歧义匹配拦截
	win1.snap.Controls = append(win1.snap.Controls,
		ControlSnapshot{
			ControlID: "atspi:0/5:push-button", Role: "push-button", Label: "dup-btn",
			Enabled: true, Showing: true, Visible: true, SupportsAction: true, Actions: []string{"click"},
			Bounds: interaction.Region{X: 10, Y: 210, Width: 80, Height: 24},
		},
		ControlSnapshot{
			ControlID: "atspi:0/6:push-button", Role: "push-button", Label: "dup-btn",
			Enabled: true, Showing: true, Visible: true, SupportsAction: true, Actions: []string{"click"},
			Bounds: interaction.Region{X: 100, Y: 210, Width: 80, Height: 24},
		},
	)
	sb.addWindow(win1)
	sb.setFocus("0x400003")

	drv, err := NewDriver(Config{Backend: sb})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	// 1. 禁止将密码框加入白名单
	if _, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:          "goal-a",
		ContextID:       "ctx-a",
		WindowID:        "0x400003",
		GrantedScopes:   allScopes(),
		AllowedControls: []string{"atspi:0/2:password-text"},
		SelectedBy:      userCaller(),
	}); !errors.Is(err, interaction.ErrSensitiveTargetRejected) {
		t.Fatalf("expected ErrSensitiveTargetRejected for password allowlist, got %v", err)
	}

	// 2. 绑定仅允许 draft-input 与 status-label 的白名单
	binding, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:          "goal-a",
		ContextID:       "ctx-a",
		WindowID:        "0x400003",
		GrantedScopes:   allScopes(),
		AllowedControls: []string{"atspi:0/0:label", "atspi:0/1:text"},
		SelectedBy:      userCaller(),
	})
	if err != nil {
		t.Fatalf("BindWindow: %v", err)
	}

	// 3. 禁止另一目标重复绑定同一活跃窗口
	if _, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:        "goal-b",
		ContextID:     "ctx-b",
		WindowID:      "0x400003",
		GrantedScopes: allScopes(),
		SelectedBy:    userCaller(),
	}); !errors.Is(err, interaction.ErrCrossGoal) {
		t.Fatalf("expected ErrCrossGoal for shared native window, got %v", err)
	}

	// 4. 白名单之外的按钮被拒绝
	if res, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID: "c-unlisted",
		GoalID:  "goal-a",
		Target:  binding.TargetRef(),
		Control: interaction.ControlRef{ControlID: "atspi:0/3:push-button"},
		Action:  interaction.ActionClick,
	}); !errors.Is(err, interaction.ErrTargetOutOfScope) || !res.NotApplied {
		t.Fatalf("expected ErrTargetOutOfScope for unlisted control, got res=%+v err=%v", res, err)
	}

	// 5. 歧义控件匹配（按重复 Label 查询）必须拒绝
	if res, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID: "c-ambig",
		GoalID:  "goal-a",
		Target:  binding.TargetRef(),
		Control: interaction.ControlRef{Label: "dup-btn"},
		Action:  interaction.ActionClick,
	}); !errors.Is(err, interaction.ErrContextDrifted) || !res.NotApplied {
		t.Fatalf("expected ErrContextDrifted for ambiguous label, got res=%+v err=%v", res, err)
	}

	// 6. ActionRead 读取安全控件并拒绝密码控件
	readRes, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID: "c-read-ok",
		GoalID:  "goal-a",
		Target:  binding.TargetRef(),
		Control: interaction.ControlRef{ControlID: "atspi:0/0:label"},
		Action:  interaction.ActionRead,
	})
	if err != nil || !readRes.Applied || len(readRes.Evidence) != 1 || !strings.Contains(string(readRes.Evidence[0].Data), `"ready"`) {
		t.Fatalf("ActionRead safe label failed: res=%+v err=%v", readRes, err)
	}
	if pwRes, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID: "c-read-pw",
		GoalID:  "goal-a",
		Target:  binding.TargetRef(),
		Control: interaction.ControlRef{ControlID: "atspi:0/2:password-text"},
		Action:  interaction.ActionRead,
	}); !errors.Is(err, interaction.ErrSensitiveTargetRejected) || !pwRes.NotApplied {
		t.Fatalf("ActionRead password must be rejected: res=%+v err=%v", pwRes, err)
	}

	// 7. Verify 多类断言（含未满足断言返回 NotAppliedObserved=true）
	ver, err := drv.Verify(ctx, interaction.VerifyRequest{
		GoalID: "goal-a",
		Target: binding.TargetRef(),
		Expected: interaction.ExpectedOutcome{
			Assertions: []interaction.OutcomeAssertion{
				{ID: "a1", Kind: "window_title_equals", ExpectedValue: "TEDA Allowlist Test"},
				{ID: "a2", Kind: "control_state", ControlID: "atspi:0/1:text", ExpectedValue: "editable"},
				{ID: "a3", Kind: "control_state", ControlID: "atspi:0/1:text", ExpectedValue: "!checked"},
				{ID: "a4", Kind: "control_text_contains", ControlID: "atspi:0/0:label", ExpectedValue: "not-yet"},
			},
		},
	})
	if err != nil || !ver.Verified || ver.AppliedObserved || !ver.NotAppliedObserved {
		t.Fatalf("unexpected Verify mismatch result: %+v err=%v", ver, err)
	}

	// 8. 进程启动时间变化（PID 复用攻击）立即检测并拒绝
	sb.mu.Lock()
	win1.snap.ProcessStartTicks = 99999
	sb.mu.Unlock()
	obsReuse, err := drv.Observe(ctx, interaction.ObserveRequest{
		GoalID: "goal-a",
		Target: binding.TargetRef(),
	})
	if err != nil || obsReuse.TargetMatched {
		t.Fatalf("PID reuse must fail TargetMatched: res=%+v err=%v", obsReuse, err)
	}
}

func TestVerifyBindingLiveAndSafeReadControls(t *testing.T) {
	sb := newSyntheticBackend()
	win := &syntheticWindow{snap: WindowSnapshot{
		Exists:            true,
		Viewable:          true,
		WindowID:          "0x700001",
		AppID:             "TedaDraftFixture",
		WMClass:           "teda-draft-fixture:TedaDraftFixture",
		WindowTitle:       "TEDA Safe Controls Test",
		ProcessID:         7788,
		ProcessStartTicks: 123456,
		ProcessComm:       "python3",
		Bounds:            interaction.Region{X: 0, Y: 0, Width: 500, Height: 300},
		Focused:           true,
		ATSPIAvailable:    true,
		ATSPIMatched:      true,
		Controls: []ControlSnapshot{
			{
				ControlID: "atspi:0/0:label", Role: "label", Locator: "atspi:path=0/0;role=label;name=status-label",
				Label: "status-label", Enabled: true, Showing: true, Visible: true, SupportsText: true,
				Bounds: interaction.Region{X: 10, Y: 10, Width: 200, Height: 24}, Text: "ready",
			},
			{
				ControlID: "atspi:0/1:text", Role: "text", Locator: "atspi:path=0/1;role=text;name=draft-input",
				Label: "draft-input", Editable: true, Enabled: true, Showing: true, Visible: true,
				SupportsText: true, SupportsEdit: true, SupportsAction: true,
				Bounds: interaction.Region{X: 10, Y: 40, Width: 260, Height: 30}, Text: "",
			},
			{
				ControlID: "atspi:0/2:password-text", Role: "password-text", Locator: "atspi:path=0/2;role=password-text",
				Label: "secret-password", Sensitive: true, Editable: true, Enabled: true, Showing: true, Visible: true,
				SupportsText: true, SupportsEdit: true,
				Bounds: interaction.Region{X: 10, Y: 80, Width: 260, Height: 30}, Text: "SUPER-SECRET-42",
			},
			{
				ControlID: "atspi:0/3:push-button", Role: "push-button", Locator: "atspi:path=0/3;role=push-button;name=apply-button",
				Label: "apply-button", Enabled: true, Showing: true, Visible: true, SupportsAction: true,
				Bounds: interaction.Region{X: 10, Y: 120, Width: 120, Height: 32},
			},
			{
				ControlID: "atspi:0/4:drawing-area", Role: "drawing-area", Locator: "atspi:path=0/4;role=drawing-area;name=mystery-widget",
				Label: "mystery-widget", Enabled: true, Showing: true, Visible: true,
				Bounds: interaction.Region{X: 10, Y: 160, Width: 120, Height: 24},
			},
		},
	}}
	sb.addWindow(win)
	sb.setFocus("0x700001")

	drv, err := NewDriver(Config{
		Session: ExplicitX11Session(":99", "unix:path=/tmp/fake.bus", "", true),
		Backend: sb,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	ctx := context.Background()
	binding, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:        "goal-live",
		ContextID:     "win:goal-live:0x700001",
		WindowID:      "0x700001",
		ExpectedAppID: "TedaDraftFixture",
		ExpectedPID:   7788,
		GrantedScopes: []interaction.Scope{interaction.ScopeObserve},
		SelectedBy:    userCaller(),
	})
	if err != nil {
		t.Fatalf("BindWindow: %v", err)
	}

	// 1. 窗口级 ActionRead 产出 context_id 与过滤后的 safe_controls，不含密码框与非安全画布控件，不泄露密码正文。
	readRes, err := drv.Execute(ctx, interaction.ExecuteRequest{
		ClaimID:    "clm-safe-read",
		ProposalID: "prp-safe-read",
		GoalID:     "goal-live",
		Target:     binding.TargetRef(),
		Action:     interaction.ActionRead,
	})
	if err != nil || !readRes.Applied || len(readRes.Evidence) != 1 {
		t.Fatalf("Execute(window read) failed: res=%+v err=%v", readRes, err)
	}
	rawEv := string(readRes.Evidence[0].Data)
	if strings.Contains(rawEv, "SUPER-SECRET-42") || strings.Contains(rawEv, "secret-password") || strings.Contains(rawEv, "mystery-widget") {
		t.Fatalf("window read leaked sensitive or unsafe control: %s", rawEv)
	}
	var parsed struct {
		ContextID    string                   `json:"context_id"`
		SafeControls []interaction.ControlRef `json:"safe_controls"`
	}
	if err := json.Unmarshal(readRes.Evidence[0].Data, &parsed); err != nil {
		t.Fatalf("unmarshal read evidence: %v", err)
	}
	if parsed.ContextID != binding.ContextID {
		t.Fatalf("expected context_id=%s, got %q", binding.ContextID, parsed.ContextID)
	}
	foundIDs := map[string]bool{}
	for _, c := range parsed.SafeControls {
		if c.Sensitive {
			t.Fatalf("safe_controls must never contain sensitive control: %+v", c)
		}
		foundIDs[c.ControlID] = true
	}
	for _, want := range []string{"atspi:0/0:label", "atspi:0/1:text", "atspi:0/3:push-button"} {
		if !foundIDs[want] {
			t.Fatalf("expected safe control %q in %+v", want, parsed.SafeControls)
		}
	}

	// 2. VerifyBindingLive 校验实时窗口、权限作用域与观察新鲜度且不推进观察修订。
	beforeObs, ok := drv.CurrentObservation("goal-live", binding.ContextID)
	if !ok || beforeObs.Revision == "" {
		t.Fatalf("expected active CurrentObservation")
	}
	_, liveSnap, liveObs, err := drv.VerifyBindingLive(ctx, VerifyBindingRequest{
		GoalID:        "goal-live",
		Target:        binding.TargetRef(),
		RequiredScope: interaction.ScopeObserve,
	})
	if err != nil || liveSnap.ProcessID != 7788 || liveObs.Revision != beforeObs.Revision {
		t.Fatalf("VerifyBindingLive(observe) unexpected: snap=%+v obs=%+v err=%v", liveSnap, liveObs, err)
	}
	if _, _, _, err := drv.VerifyBindingLive(ctx, VerifyBindingRequest{
		GoalID:        "goal-live",
		Target:        binding.TargetRef(),
		RequiredScope: interaction.ScopeInteract,
	}); !errors.Is(err, interaction.ErrScopeDenied) {
		t.Fatalf("expected ErrScopeDenied for ungranted interact scope, got %v", err)
	}

	// 追加 interact 作用域的 BindWindow 保留已有观察修订不回退。
	binding2, err := drv.BindWindow(ctx, BindWindowRequest{
		GoalID:        "goal-live",
		ContextID:     binding.ContextID,
		WindowID:      "0x700001",
		ExpectedAppID: "TedaDraftFixture",
		ExpectedPID:   7788,
		GrantedScopes: []interaction.Scope{interaction.ScopeObserve, interaction.ScopeInteract},
		SelectedBy:    userCaller(),
	})
	if err != nil || binding2.InitialObservation.Revision != beforeObs.Revision {
		t.Fatalf("re-bind adding scope should preserve observation revision %q: got %+v err=%v", beforeObs.Revision, binding2, err)
	}

	// 过时观察修订必须被 VerifyBindingLive 拒绝。
	staleTarget := binding.TargetRef()
	staleTarget.ObservationRef.Revision = "obs-999"
	if _, _, _, err := drv.VerifyBindingLive(ctx, VerifyBindingRequest{
		GoalID:        "goal-live",
		Target:        staleTarget,
		RequiredScope: interaction.ScopeObserve,
	}); !errors.Is(err, interaction.ErrContextDrifted) {
		t.Fatalf("expected ErrContextDrifted for stale observation revision, got %v", err)
	}

	// 进程启动时间变化（PID 复用）与窗口重建（移除旧 XID）均必须被 VerifyBindingLive 拒绝。
	sb.mu.Lock()
	win.snap.ProcessStartTicks = 999999
	sb.mu.Unlock()
	if _, _, _, err := drv.VerifyBindingLive(ctx, VerifyBindingRequest{
		GoalID:        "goal-live",
		Target:        binding.TargetRef(),
		RequiredScope: interaction.ScopeObserve,
	}); !errors.Is(err, interaction.ErrContextDrifted) {
		t.Fatalf("expected ErrContextDrifted after PID start ticks changed, got %v", err)
	}

	sb.removeWindow("0x700001")
	if _, _, _, err := drv.VerifyBindingLive(ctx, VerifyBindingRequest{
		GoalID:        "goal-live",
		Target:        binding.TargetRef(),
		RequiredScope: interaction.ScopeObserve,
	}); !errors.Is(err, interaction.ErrContextDrifted) {
		t.Fatalf("expected ErrContextDrifted after window destroyed/rebuilt, got %v", err)
	}
}
