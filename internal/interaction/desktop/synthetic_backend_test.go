package desktop

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"sync"
	"sync/atomic"

	"teda/internal/interaction"
)

type syntheticWindow struct {
	snap       WindowSnapshot
	onClick    func(w *syntheticWindow, ctrlID string)
	clickCount int
	inputCount int
}

type syntheticBackend struct {
	mu              sync.Mutex
	available       bool
	unavailReason   string
	atspiAvailable  bool
	windows         map[string]*syntheticWindow
	focusedWindowID string
	blockInput      chan struct{}
	inputStarted    chan struct{}
	abortCount      atomic.Int32
	closed          bool
	corruptReadback bool
}

func newSyntheticBackend() *syntheticBackend {
	return &syntheticBackend{
		available:      true,
		atspiAvailable: true,
		windows:        make(map[string]*syntheticWindow),
	}
}

func (s *syntheticBackend) addWindow(w *syntheticWindow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	norm, _ := NormalizeWindowID(w.snap.WindowID)
	w.snap.WindowID = norm
	s.windows[norm] = w
}

func (s *syntheticBackend) setFocus(windowID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if windowID == "" {
		s.focusedWindowID = ""
		return
	}
	norm, _ := NormalizeWindowID(windowID)
	s.focusedWindowID = norm
}

func (s *syntheticBackend) setObscured(windowID string, obscured bool, by ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	norm, _ := NormalizeWindowID(windowID)
	if w, ok := s.windows[norm]; ok {
		w.snap.Obscured = obscured
		w.snap.ObscuringWindows = append([]string(nil), by...)
	}
}

func (s *syntheticBackend) removeWindow(windowID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	norm, _ := NormalizeWindowID(windowID)
	delete(s.windows, norm)
	if s.focusedWindowID == norm {
		s.focusedWindowID = ""
	}
}

func (s *syntheticBackend) getControlText(windowID, controlID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	norm, _ := NormalizeWindowID(windowID)
	w, ok := s.windows[norm]
	if !ok {
		return ""
	}
	for _, c := range w.snap.Controls {
		if c.ControlID == controlID {
			return c.Text
		}
	}
	return ""
}

func (s *syntheticBackend) snapshotLocked(wid string) WindowSnapshot {
	w, ok := s.windows[wid]
	if !ok {
		return WindowSnapshot{Exists: false, WindowID: wid, ATSPIAvailable: s.atspiAvailable}
	}
	snap := w.snap
	snap.Exists = true
	snap.ATSPIAvailable = s.atspiAvailable
	snap.ATSPIMatched = s.atspiAvailable
	snap.Focused = (s.focusedWindowID == wid)
	snap.FocusedByOther = (s.focusedWindowID != "" && s.focusedWindowID != wid)
	snap.FocusedWindowID = s.focusedWindowID
	snap.Controls = append([]ControlSnapshot(nil), w.snap.Controls...)
	return snap
}

func (s *syntheticBackend) Probe(_ context.Context) (SessionInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.available || !s.atspiAvailable {
		reason := s.unavailReason
		if reason == "" {
			reason = "合成显示会话或 AT-SPI 不可用"
		}
		return SessionInfo{
			Available:      false,
			SessionType:    "x11",
			ATSPIAvailable: s.atspiAvailable,
			Reason:         reason,
		}, fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, reason)
	}
	return SessionInfo{
		Available:      true,
		SessionType:    "x11",
		Display:        ":99",
		ATSPIAvailable: true,
	}, nil
}

func (s *syntheticBackend) InspectWindow(_ context.Context, req InspectWindowRequest) (WindowSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.available {
		return WindowSnapshot{}, fmt.Errorf("%w: %s", interaction.ErrDriverUnavailable, s.unavailReason)
	}
	norm, err := NormalizeWindowID(req.WindowID)
	if err != nil {
		return WindowSnapshot{}, err
	}
	return SanitizeWindowSnapshot(s.snapshotLocked(norm)), nil
}

func (s *syntheticBackend) CaptureWindow(_ context.Context, req CaptureWindowRequest) (CapturedImage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.available {
		return CapturedImage{}, interaction.ErrDriverUnavailable
	}
	norm, _ := NormalizeWindowID(req.WindowID)
	snap := s.snapshotLocked(norm)
	if !snap.Exists || !snap.Viewable {
		return CapturedImage{}, interaction.ErrContextDrifted
	}
	if snap.Obscured {
		return CapturedImage{}, fmt.Errorf("%w: 窗口被遮挡", interaction.ErrContextDrifted)
	}
	w, h := snap.Bounds.Width, snap.Bounds.Height
	if req.Region != nil {
		w, h = req.Region.Width, req.Region.Height
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 24, G: 120, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return CapturedImage{}, err
	}
	return CapturedImage{
		MediaType: "image/png",
		PNG:       buf.Bytes(),
		Width:     w,
		Height:    h,
	}, nil
}

func (s *syntheticBackend) FocusWindow(_ context.Context, req FocusWindowRequest) (WindowSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.available {
		return WindowSnapshot{}, interaction.ErrDriverUnavailable
	}
	norm, _ := NormalizeWindowID(req.WindowID)
	snap := s.snapshotLocked(norm)
	if !snap.Exists || !snap.Viewable {
		return WindowSnapshot{}, interaction.ErrContextDrifted
	}
	if snap.Obscured {
		return WindowSnapshot{}, fmt.Errorf("%w: 目标窗口被遮挡", interaction.ErrContextDrifted)
	}
	if snap.FocusedByOther {
		return WindowSnapshot{}, fmt.Errorf("%w: 另一窗口持有焦点，拒绝抢焦", interaction.ErrContextDrifted)
	}
	s.focusedWindowID = norm
	return SanitizeWindowSnapshot(s.snapshotLocked(norm)), nil
}

func (s *syntheticBackend) ClickControl(_ context.Context, req ClickControlRequest) (BackendActionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.available {
		return BackendActionResult{NotApplied: true}, interaction.ErrDriverUnavailable
	}
	norm, _ := NormalizeWindowID(req.WindowID)
	w, ok := s.windows[norm]
	if !ok || !w.snap.Viewable {
		return BackendActionResult{NotApplied: true, DriftCode: "window_not_found", Detail: "窗口不存在"}, nil
	}
	if w.snap.Obscured {
		return BackendActionResult{NotApplied: true, DriftCode: "obscured", Detail: "窗口被遮挡"}, nil
	}
	if s.focusedWindowID != norm {
		return BackendActionResult{NotApplied: true, DriftCode: "unfocused", Detail: "窗口失焦"}, nil
	}
	for i := range w.snap.Controls {
		if w.snap.Controls[i].ControlID == req.ControlID {
			w.clickCount++
			if w.onClick != nil {
				w.onClick(w, req.ControlID)
			}
			return BackendActionResult{Applied: true, Method: "synthetic.action.click", Detail: "点击成功"}, nil
		}
	}
	return BackendActionResult{NotApplied: true, DriftCode: "drifted", Detail: "控件不存在"}, nil
}

func (s *syntheticBackend) InputText(ctx context.Context, req InputTextRequest) (BackendActionResult, error) {
	s.mu.Lock()
	blockCh := s.blockInput
	startedCh := s.inputStarted
	s.mu.Unlock()

	if blockCh != nil {
		if startedCh != nil {
			select {
			case startedCh <- struct{}{}:
			default:
			}
		}
		select {
		case <-blockCh:
		case <-ctx.Done():
			return BackendActionResult{}, ctx.Err()
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.available {
		return BackendActionResult{NotApplied: true}, interaction.ErrDriverUnavailable
	}
	norm, _ := NormalizeWindowID(req.WindowID)
	w, ok := s.windows[norm]
	if !ok || !w.snap.Viewable {
		return BackendActionResult{NotApplied: true, DriftCode: "window_not_found", Detail: "窗口不存在"}, nil
	}
	if w.snap.Obscured {
		return BackendActionResult{NotApplied: true, DriftCode: "obscured", Detail: "窗口被遮挡"}, nil
	}
	if s.focusedWindowID != norm {
		return BackendActionResult{NotApplied: true, DriftCode: "unfocused", Detail: "窗口失焦"}, nil
	}
	for i := range w.snap.Controls {
		if w.snap.Controls[i].ControlID == req.ControlID {
			w.inputCount++
			if s.corruptReadback {
				w.snap.Controls[i].Text = "corrupted-value"
			} else if req.ClearFirst {
				w.snap.Controls[i].Text = req.Text
			} else {
				w.snap.Controls[i].Text += req.Text
			}
			return BackendActionResult{
				Applied:  true,
				Method:   "synthetic.editable_text",
				Detail:   "写入成功",
				ReadBack: w.snap.Controls[i].Text,
			}, nil
		}
	}
	return BackendActionResult{NotApplied: true, DriftCode: "drifted", Detail: "控件不存在"}, nil
}

func (s *syntheticBackend) AbortInFlight() error {
	s.abortCount.Add(1)
	return nil
}

func (s *syntheticBackend) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func makeDraftSyntheticWindow(wid string, pid int, startTicks uint64, title string) *syntheticWindow {
	return &syntheticWindow{
		snap: WindowSnapshot{
			Exists:            true,
			Viewable:          true,
			WindowID:          wid,
			AppID:             "TedaDraftApp",
			WMClass:           "teda-draft-app:TedaDraftApp",
			WindowTitle:       title,
			ProcessID:         pid,
			ProcessStartTicks: startTicks,
			ProcessComm:       "teda-draft-app",
			Bounds:            interaction.Region{X: 40, Y: 40, Width: 420, Height: 260},
			Controls: []ControlSnapshot{
				{
					ControlID:    "atspi:0/0:label",
					Role:         "label",
					Locator:      "atspi:path=0/0;role=label;name=status-label",
					Label:        "status-label",
					Enabled:      true,
					Showing:      true,
					Visible:      true,
					SupportsText: true,
					Bounds:       interaction.Region{X: 10, Y: 10, Width: 380, Height: 24},
					Text:         "ready",
				},
				{
					ControlID:    "atspi:0/1:text",
					Role:         "text",
					Locator:      "atspi:path=0/1;role=text;name=draft-input",
					Label:        "draft-input",
					Editable:     true,
					Enabled:      true,
					Showing:      true,
					Visible:      true,
					SupportsText: true,
					SupportsEdit: true,
					Bounds:       interaction.Region{X: 10, Y: 44, Width: 380, Height: 34},
					Text:         "",
				},
				{
					ControlID:    "atspi:0/2:password-text",
					Role:         "password-text",
					Locator:      "atspi:path=0/2;role=password-text",
					Label:        "secret-password",
					Sensitive:    true,
					Editable:     true,
					Enabled:      true,
					Showing:      true,
					Visible:      true,
					SupportsEdit: true,
					Bounds:       interaction.Region{X: 10, Y: 88, Width: 380, Height: 34},
					Text:         "MUST-NEVER-LEAK",
				},
				{
					ControlID:      "atspi:0/3:push-button",
					Role:           "push-button",
					Locator:        "atspi:path=0/3;role=push-button;name=apply-button",
					Label:          "apply-button",
					Enabled:        true,
					Showing:        true,
					Visible:        true,
					SupportsAction: true,
					Actions:        []string{"click"},
					Bounds:         interaction.Region{X: 10, Y: 132, Width: 140, Height: 34},
				},
				{
					ControlID: "atspi:0/4:unknown",
					Role:      "unknown",
					Locator:   "atspi:path=0/4;role=unknown",
					Label:     "mystery-widget",
					Enabled:   true,
					Showing:   true,
					Visible:   true,
					Bounds:    interaction.Region{X: 10, Y: 176, Width: 140, Height: 30},
				},
			},
		},
		onClick: func(w *syntheticWindow, ctrlID string) {
			if ctrlID == "atspi:0/3:push-button" {
				draft := ""
				for _, c := range w.snap.Controls {
					if c.ControlID == "atspi:0/1:text" {
						draft = c.Text
					}
				}
				for i := range w.snap.Controls {
					if w.snap.Controls[i].ControlID == "atspi:0/0:label" {
						w.snap.Controls[i].Text = "applied:" + draft
					}
				}
			}
		},
	}
}
