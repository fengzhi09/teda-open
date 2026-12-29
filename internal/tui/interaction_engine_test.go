package tui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/interaction"
)

// tuiRealTestDriver 是 TUI 联调真实后台引擎专用的隔离合成驱动，绝不触碰真实屏幕或外部进程。
type tuiRealTestDriver struct {
	desc interaction.DriverDescriptor

	mu           sync.Mutex
	lastExec     interaction.ExecuteRequest
	execHistory  []interaction.ExecuteRequest
	executeCalls atomic.Int32
	onExecStart  func(ctx context.Context, req interaction.ExecuteRequest)
}

func (d *tuiRealTestDriver) Descriptor() interaction.DriverDescriptor { return d.desc }

func (d *tuiRealTestDriver) Observe(_ context.Context, req interaction.ObserveRequest) (interaction.ObserveResult, error) {
	if d.desc.Kind == interaction.DriverDesktop {
		if req.Target.Kind != interaction.TargetWindow || strings.TrimSpace(req.Target.WindowID) == "" || strings.TrimSpace(req.Target.ContextID) == "" {
			return interaction.ObserveResult{}, fmt.Errorf("%w: 桌面驱动要求显式 WindowID 与 ContextID", interaction.ErrInvalidInput)
		}
	}
	return interaction.ObserveResult{
		TargetMatched:  true,
		ControlMatched: true,
		Focused:        true,
		CurrentTarget:  req.Target,
		CurrentControl: req.Control,
		Summary:        "前置只读观察一致",
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "text/plain; charset=utf-8",
			Data:      []byte("before-snapshot-ok"),
			Summary:   "执行前观察快照",
		},
	}, nil
}

func (d *tuiRealTestDriver) Execute(ctx context.Context, req interaction.ExecuteRequest) (interaction.ExecuteResult, error) {
	if d.desc.Kind == interaction.DriverDesktop {
		if req.Target.Kind != interaction.TargetWindow || strings.TrimSpace(req.Target.WindowID) == "" || strings.TrimSpace(req.Target.ContextID) == "" {
			return interaction.ExecuteResult{NotApplied: true}, fmt.Errorf("%w: 桌面驱动要求显式 WindowID 与 ContextID", interaction.ErrInvalidInput)
		}
	}
	d.mu.Lock()
	hook := d.onExecStart
	d.mu.Unlock()
	if hook != nil {
		hook(ctx, req)
	}
	d.executeCalls.Add(1)
	d.mu.Lock()
	d.lastExec = req
	d.execHistory = append(d.execHistory, req)
	d.mu.Unlock()
	return interaction.ExecuteResult{
		DriverReceiptID: "drv-rcp-" + req.ClaimID,
		Applied:         true,
		Summary:         fmt.Sprintf("%s 执行成功", req.Action),
		Evidence: []interaction.EvidencePayload{
			{
				Kind:      interaction.EvidenceObservation,
				MediaType: "text/plain; charset=utf-8",
				Data:      []byte(fmt.Sprintf("executed:%s:%s", req.Action, req.Control.ControlID)),
				Summary:   "执行后脱敏观察摘要",
			},
		},
	}, nil
}

func (d *tuiRealTestDriver) Verify(_ context.Context, req interaction.VerifyRequest) (interaction.VerifyResult, error) {
	return interaction.VerifyResult{
		Verified:        true,
		AppliedObserved: true,
		Summary:         "只读核验通过",
		Evidence: &interaction.EvidencePayload{
			Kind:      interaction.EvidenceObservation,
			MediaType: "text/plain; charset=utf-8",
			Data:      []byte("verify-ok"),
			Summary:   "核验快照",
		},
	}, nil
}

func (d *tuiRealTestDriver) Cancel(_ context.Context, _ interaction.CancelRequest) (interaction.CancelResult, error) {
	return interaction.CancelResult{Acknowledged: true, Stopped: true, Detail: "已停止"}, nil
}

func (d *tuiRealTestDriver) snapshotExec() (int32, interaction.ExecuteRequest) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.executeCalls.Load(), d.lastExec
}

// runInteractionOnePollStep 驱动一次真实只读轮询（pollCmd -> interactionPollMsg -> silent GET -> 返回下一次 pollCmd）。
func runInteractionOnePollStep(t *testing.T, m *model, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	queue := []tea.Cmd{}
	if cmd != nil {
		queue = append(queue, cmd)
	}
	var nextPoll tea.Cmd
	pollConsumed := false
	for steps := 0; len(queue) > 0 && steps < 32; steps++ {
		cur := queue[0]
		queue = queue[1:]
		if cur == nil {
			continue
		}
		msg := cur()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			queue = append(queue, batch...)
			continue
		}
		if _, isPoll := msg.(interactionPollMsg); isPoll {
			if pollConsumed {
				// 已消费过本轮 poll，捕获下一次轮询句柄留给调用方推进。
				nextPoll = func() tea.Msg { return msg }
				continue
			}
			pollConsumed = true
		}
		_, next := m.Update(msg)
		if next != nil {
			queue = append(queue, next)
		}
	}
	return nextPoll
}

// drainInteractionReturnPoll 执行交互命令链（不触发定时轮询），并将末尾挂起的只读 poll Cmd 返回给测试按需推进。
func drainInteractionReturnPoll(t *testing.T, m *model, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	queue := []tea.Cmd{}
	if cmd != nil {
		queue = append(queue, cmd)
	}
	var pollCmd tea.Cmd
	for steps := 0; len(queue) > 0 && steps < 32; steps++ {
		cur := queue[0]
		queue = queue[1:]
		if cur == nil {
			continue
		}
		msg := cur()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			queue = append(queue, batch...)
			continue
		}
		if _, isPoll := msg.(interactionPollMsg); isPoll {
			pollCmd = func() tea.Msg { return msg }
			continue
		}
		_, next := m.Update(msg)
		if next != nil {
			queue = append(queue, next)
		}
	}
	return pollCmd
}
