package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// drainPW 排空售前工作台、看板、T61 资料管理与主对话目标流转产生的异步命令回执，
// 便于以真实按键序列驱动全链路回归。
func drainPW(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		switch msg := c().(type) {
		case nil:
		case tea.BatchMsg:
			for i := len(msg) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{msg[i]}, queue...)
			}
		case pwPreviewMsg, pwBoardSyncMsg, pwStartMsg, pwApplyMsg, pwBoardVerifyMsg,
			boardLoadMsg, boardApplyMsg, chatMsg, chatMenuMsg,
			presalesStatusMsg, presalesCurrentMsg, presalesPreflightMsg,
			presalesPublishMsg, presalesSelectMsg, presalesRevokeMsg,
			goalPlanMsg, goalStartMsg:
			next, more := m.Update(msg)
			*m = *next.(*model)
			if more != nil {
				queue = append(queue, more)
			}
		default:
		}
	}
}

func pressPWKey(t *testing.T, m *model, msg tea.KeyPressMsg) {
	t.Helper()
	_, cmd := m.Update(msg)
	drainPW(t, m, cmd)
}

// publishFormalPresalesFixture 经真实 ui.presales.preflight + ui.presales.publish 发布正式单店资料。
func publishFormalPresalesFixture(
	t *testing.T,
	h *presalesRealHarness,
	subDir, store, team, brand string,
	rev int,
	products []map[string]any,
) uiprotocol.PresalesPublishOut {
	t.Helper()
	now := h.clk.Now()
	dir := filepath.Join(h.managedProj, filepath.FromSlash(subDir))
	writePresalesTestFixture(t, dir, store, team, brand, rev, now.Add(-1*time.Hour), now.Add(48*time.Hour), products)

	ctx := context.Background()
	pf, err := h.cli.PresalesPreflight(ctx, uiprotocol.PresalesPreflightArgs{
		RootRef: "project:shop-proj",
		SubDir:  subDir,
		Store:   store,
		Team:    team,
		Brands:  []string{brand},
	})
	if err != nil {
		t.Fatalf("PresalesPreflight(%s v%d): %v", store, rev, err)
	}
	pub, err := h.cli.PresalesPublish(ctx, uiprotocol.PresalesPublishArgs{
		CommandID:           fmt.Sprintf("pub-%s-v%d", store, rev),
		ExpectedWorkspaceID: pf.Preflight.WorkspaceID,
		ExpectedSubject:     pf.Preflight.Subject,
		Confirmed:           true,
		RootRef:             "project:shop-proj",
		SubDir:              subDir,
		Store:               store,
		Team:                team,
		Brands:              []string{brand},
		Revision:            pf.Preflight.Revision,
		SourceDigest:        pf.Preflight.SourceDigest,
		PreflightDigest:     pf.Preflight.PreflightDigest,
	})
	if err != nil {
		t.Fatalf("PresalesPublish(%s v%d): %v", store, rev, err)
	}
	return pub
}

// drainPWReturnPoll 排空交互命令链但不消费 pwPollMsg，并把末尾挂起的自动轮询 Cmd 返回给调用方按需推进。
func drainPWReturnPoll(t *testing.T, m *model, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	var pollCmd tea.Cmd
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		msg := c()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			for i := len(batch) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{batch[i]}, queue...)
			}
			continue
		}
		if pm, isPoll := msg.(pwPollMsg); isPoll {
			captured := pm
			pollCmd = func() tea.Msg { return captured }
			continue
		}
		switch msg.(type) {
		case pwPreviewMsg, pwBoardSyncMsg, pwStartMsg, pwApplyMsg, pwBoardVerifyMsg,
			boardLoadMsg, boardApplyMsg, chatMsg, chatMenuMsg,
			presalesStatusMsg, presalesCurrentMsg, presalesPreflightMsg,
			presalesPublishMsg, presalesSelectMsg, presalesRevokeMsg,
			goalPlanMsg, goalStartMsg:
			next, more := m.Update(msg)
			*m = *next.(*model)
			if more != nil {
				queue = append(queue, more)
			}
		}
	}
	return pollCmd
}

// runPWOnePollStep 真实驱动一次售前工作台/详情页的定时只读轮询（pwPollMsg -> 静默只读 GET/preview -> 返回下一轮 pollCmd）。
func runPWOnePollStep(t *testing.T, m *model, pollCmd tea.Cmd) tea.Cmd {
	t.Helper()
	if pollCmd == nil {
		t.Fatal("预期存在已挂起的自动轮询命令，实际为 nil")
	}
	var nextPoll tea.Cmd
	pollConsumed := false
	for queue := []tea.Cmd{pollCmd}; len(queue) > 0; {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		msg := c()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			for i := len(batch) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{batch[i]}, queue...)
			}
			continue
		}
		if pm, isPoll := msg.(pwPollMsg); isPoll {
			if pollConsumed {
				captured := pm
				nextPoll = func() tea.Msg { return captured }
				continue
			}
			pollConsumed = true
		}
		next, more := m.Update(msg)
		*m = *next.(*model)
		if more != nil {
			queue = append(queue, more)
		}
	}
	return nextPoll
}

// pwGatedCaller 包装真实客户端，仅人为延迟/失败 ui.goals.preview，用于复现“预览刷新中按 y 被丢弃”的竞态。
// 其余调用原样转发，保证仍走真实 JSON 协议与真实后台校验。
type pwGatedCaller struct {
	caller
	mu             sync.Mutex
	previewBlock   chan struct{}
	previewEntered chan struct{}
	previewOnce    sync.Once
	previewErr     error
	previewCalls   atomic.Int32
	startCalls     atomic.Int32
	startArgs      []uiprotocol.GoalsStartArgs
	boardErr       error
}

func (g *pwGatedCaller) Call(ctx context.Context, funcName string, args, out any) error {
	switch funcName {
	case uiprotocol.FuncGoalsPreview:
		g.previewCalls.Add(1)
		g.mu.Lock()
		block := g.previewBlock
		entered := g.previewEntered
		err := g.previewErr
		g.mu.Unlock()
		if block != nil {
			g.previewOnce.Do(func() {
				if entered != nil {
					close(entered)
				}
			})
			select {
			case <-block:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err != nil {
			return err
		}
	case uiprotocol.FuncGoalsStart:
		g.startCalls.Add(1)
		if a, ok := args.(uiprotocol.GoalsStartArgs); ok {
			g.mu.Lock()
			g.startArgs = append(g.startArgs, a)
			g.mu.Unlock()
		}
	case uiprotocol.FuncBoardGet:
		g.mu.Lock()
		err := g.boardErr
		g.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return g.caller.Call(ctx, funcName, args, out)
}

func (g *pwGatedCaller) recordedStartArgs() []uiprotocol.GoalsStartArgs {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]uiprotocol.GoalsStartArgs(nil), g.startArgs...)
}

func (g *pwGatedCaller) setBoardErr(err error) {
	g.mu.Lock()
	g.boardErr = err
	g.mu.Unlock()
}

func (g *pwGatedCaller) blockNextPreview(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.previewBlock = make(chan struct{})
	g.previewEntered = make(chan struct{})
	g.previewOnce = sync.Once{}
	g.previewErr = err
}

func (g *pwGatedCaller) releasePreview() {
	g.mu.Lock()
	ch := g.previewBlock
	g.previewBlock = nil
	g.previewErr = nil
	g.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (g *pwGatedCaller) waitPreviewEntered(t *testing.T) {
	t.Helper()
	g.mu.Lock()
	entered := g.previewEntered
	g.mu.Unlock()
	if entered == nil {
		return
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("等待中的 ui.goals.preview 未进入闸门")
	}
}

// runPWGatedPollToPreview 执行一次已挂起的轮询消息，并返回尚未执行的只读预览命令；
// 此时 previewLoading 已为 true，可真实模拟“预览刷新中按 y”。
func runPWGatedPollToPreview(t *testing.T, m *model, pollCmd tea.Cmd) tea.Cmd {
	t.Helper()
	if pollCmd == nil {
		t.Fatal("预期存在已挂起的轮询命令")
	}
	pm, ok := pollCmd().(pwPollMsg)
	if !ok {
		t.Fatalf("轮询命令应产生 pwPollMsg，实际 %T", pm)
	}
	next, more := m.Update(pm)
	*m = *next.(*model)
	if more == nil {
		t.Fatal("轮询后应产生只读预览命令")
	}
	if !m.presalesWF.previewLoading {
		t.Fatal("只读预览命令返回后 previewLoading 应为 true")
	}
	return more
}

// startPWGatedPreview 在后台执行尚未执行的只读预览命令，模拟真实终端异步回执。
func startPWGatedPreview(previewCmd tea.Cmd) <-chan tea.Msg {
	ch := make(chan tea.Msg, 1)
	go func() { ch <- previewCmd() }()
	return ch
}

// newPWExistingGoalConfirmFixture 用真实终端按键先创建一个客服目标（看板路径，不绑定主对话目标运行态），
// 再回主对话按 F8 进入普通发起表单，把“目标归属”切到该已有目标并进入确认页。
// 该确认页 startForReopen=false，正是“普通发起选择已有目标”的路径。
func newPWExistingGoalConfirmFixture(t *testing.T, h *presalesRealHarness, gate *pwGatedCaller) (*model, string) {
	t.Helper()
	m := newChatModel(gate, h.caps)
	m.presalesWF.pollIntervalOverride = 10 * time.Millisecond
	m.width, m.height = 120, 36

	// 1. 另一端（网页）在后台创建议题与一个干净的客服目标（active、无待答问题、无交付）。
	var topicOut uiprotocol.BoardOut
	if err := h.peerCli.Call(context.Background(), uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: h.caps.InstanceID,
		CommandID:                 "peer-create-topic-existing-goal",
		Action:                    uiprotocol.BoardActionCreateTopic,
		Title:                     "已有目标绑定议题",
	}, &topicOut); err != nil || topicOut.Receipt == nil {
		t.Fatalf("peer create_topic: out=%+v err=%v", topicOut, err)
	}
	topicID := topicOut.Receipt.TargetID
	var goalOut uiprotocol.BoardOut
	if err := h.peerCli.Call(context.Background(), uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: h.caps.InstanceID,
		CommandID:                 "peer-create-goal-existing-goal",
		Action:                    uiprotocol.BoardActionCreateGoal,
		TopicID:                   topicID,
		Title:                     "已有目标绑定目标",
		Objective:                 "顾客想挑一条本店通勤连衣裙",
		SuiteID:                   uiprotocol.SuiteCustomerServiceID,
		SuiteRevision:             uiprotocol.SuiteCustomerServiceRev,
		Acceptance:                []string{defaultPresalesAcceptance},
	}, &goalOut); err != nil || goalOut.Receipt == nil {
		t.Fatalf("peer create_goal: out=%+v err=%v", goalOut, err)
	}
	goalID := goalOut.Receipt.TargetID

	// 2. 打开看板加载该目标后回主对话，确保 F8 进入普通表单而不是目标活跃页。
	pressPWKey(t, m, tea.KeyPressMsg{Code: tea.KeyF2})
	if m.mode != modeBoard {
		t.Fatalf("F2 应进入看板：mode=%d", m.mode)
	}
	if _, ok := findVal(m.board.data.Goals, func(it uiprotocol.BoardGoal) bool { return it.ID == goalID }); !ok {
		t.Fatalf("看板应加载到已有客服目标 %s", goalID)
	}
	pressPWKey(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.mode != modeChat {
		t.Fatalf("应回主对话：mode=%d", m.mode)
	}

	// 3. 主对话 F8 进入普通表单，目标归属切到已有客服目标。
	pressPWKey(t, m, tea.KeyPressMsg{Code: tea.KeyF8})
	if m.mode != modePresalesWorkflow || m.presalesWF.screen != pwScreenForm {
		t.Fatalf("主对话 F8 应进入普通表单：mode=%d screen=%d notice=%q", m.mode, m.presalesWF.screen, m.presalesWF.notice)
	}
	pw := &m.presalesWF
	pw.fieldIdx = pwFieldTarget
	pw.focusActiveField()
	for range len(pw.targetOpts) + 1 {
		if pw.currentTarget().kind == pwTargetExistingGoal && pw.currentTarget().goalID == goalID {
			break
		}
		pressPWKey(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
	}
	if pw.currentTarget().kind != pwTargetExistingGoal || pw.currentTarget().goalID != goalID {
		t.Fatalf("应把目标归属切到已有客服目标 %s：target=%+v", goalID, pw.currentTarget())
	}
	if pw.startForReopen {
		t.Fatal("普通发起路径不应标记为重开")
	}

	// 4. Enter 只读预览后进入确认页。
	pressPWKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if pw.screen != pwScreenConfirm {
		t.Fatalf("Enter 预览后应进入确认页：screen=%d notice=%q", pw.screen, pw.notice)
	}
	if pw.startForReopen || pw.startTarget.kind != pwTargetExistingGoal || pw.startTarget.goalID != goalID {
		t.Fatalf("确认页应为已有目标普通发起：forReopen=%v target=%+v", pw.startForReopen, pw.startTarget)
	}
	if pw.startGoalRev == 0 || pw.startGoal == nil || pw.startGoal.ID != goalID {
		t.Fatalf("确认页必须记录展示目标身份与修订：rev=%d goal=%+v", pw.startGoalRev, pw.startGoal)
	}
	return m, goalID
}

// newPWExistingGoalConfirmHarness 启动隔离真实后台、发布正式资料并构造“已有目标普通发起确认页”。
func newPWExistingGoalConfirmHarness(t *testing.T) (*presalesRealHarness, *pwGatedCaller, *model, string) {
	t.Helper()
	t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	h := startPresalesRealHarness(t, t0, nil)
	publishFormalPresalesFixture(t, h, "stores/s1-v1", "S1", "T1", "素雅甲", 1, []map[string]any{
		{
			"receipt": "S1-R1-70", "store": "S1", "sku": "S1-COMMUTE-300",
			"name": "S1 通勤直筒裙", "brand": "素雅甲", "guide": "G1",
			"tags": []string{"通勤", "纯色"}, "on_sale": true, "currency": "CNY",
			"price_fen": 30000, "stock": 4, "source": "pos-S1-v1",
			"collected_at": t0.Add(-1 * time.Hour).Format(time.RFC3339),
		},
	})
	gate := &pwGatedCaller{caller: h.cli}
	m, _ := newPWExistingGoalConfirmFixture(t, h, gate)
	return h, gate, m, m.presalesWF.startGoal.ID
}

// bumpExistingGoalRevision 通过另一端在网页/后台追加备注推进已有目标修订。
func bumpExistingGoalRevision(t *testing.T, h *presalesRealHarness, goalID string, expectedRevision uint64) {
	t.Helper()
	var out uiprotocol.BoardOut
	if err := h.peerCli.Call(context.Background(), uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: h.caps.InstanceID,
		CommandID:                 "peer-bump-existing-goal-" + goalID + "-" + fmt.Sprint(expectedRevision),
		Action:                    uiprotocol.BoardActionAppendGoal,
		GoalID:                    goalID,
		ExpectedRevision:          expectedRevision,
		Note:                      "网页端追加备注推进修订",
	}, &out); err != nil {
		t.Fatalf("peer append_goal: %v", err)
	}
}
