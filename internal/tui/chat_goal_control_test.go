package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func stepControlCmd(m *model, cmd tea.Cmd) (*model, tea.Cmd) {
	var follow tea.Cmd
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
		if cmd, queue = queue[0], queue[1:]; cmd == nil {
			continue
		}
		switch msg := cmd().(type) {
		case nil:
		case tea.BatchMsg:
			for i := len(msg) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{msg[i]}, queue...)
			}
		default:
			next, more := m.Update(msg)
			m = next.(*model)
			switch msg.(type) {
			case chatMsg, goalPlanMsg, goalStartMsg, goalTaskPollMsg, goalPermRespondMsg, goalControlMsg, goalControlReconcileMsg:
				follow = more
			}
		}
	}
	return m, follow
}

func drainControlCmds(m *model, cmd tea.Cmd, maxSteps int) *model {
	for i := 0; i < maxSteps && cmd != nil; i++ {
		m, cmd = stepControlCmd(m, cmd)
	}
	return m
}

func startGoalForControl(
	t *testing.T,
	execRoutes map[string]route,
	execCaps uiprotocol.CapabilitiesOut,
	initialTask uiprotocol.TaskDetailOut,
	adv *advisorFake,
) (*model, *fakeBackend, *fakeBackend) {
	t.Helper()
	origInterval := goalTaskPollInterval
	goalTaskPollInterval = time.Millisecond
	t.Cleanup(func() { goalTaskPollInterval = origInterval })

	offer := sampleGoalOffer("offer-ctrl")
	if adv == nil {
		adv = &advisorFake{
			replyFn: func(req uiprotocol.ChatSendArgs) (string, *uiprotocol.ChatGoalOffer) {
				if strings.Contains(req.Text, "发起长任务") {
					return "已整理正式编码目标提议", &offer
				}
				return "顾问答复：" + req.Text, nil
			},
		}
	}
	if execCaps.InstanceID == "" {
		execCaps.InstanceID = "inst-exec-ctrl"
	}
	if initialTask.InstanceID == "" {
		initialTask.InstanceID = execCaps.InstanceID
	}
	if initialTask.TaskID == "" {
		initialTask.TaskID = "task-ctrl-1"
	}
	execClient, execFB := newNamedBackend(t, execCaps.InstanceID, execRoutes)
	host := &fakeGoalHost{
		startFn: func(ctx context.Context, plan GoalPlan, cmdID string) (GoalStarted, error) {
			return GoalStarted{
				Client: execClient,
				Caps:   execCaps,
				Result: uiprotocol.GoalsStartOut{
					CommandID:        cmdID,
					TopicID:          "topic-ctrl",
					TopicCreated:     true,
					GoalID:           "goal-ctrl",
					GoalRevision:     1,
					GoalSpecRevision: 1,
					GoalCreated:      true,
					SuiteID:          "teda/coding",
					SuiteRevision:    "v1",
					TaskID:           initialTask.TaskID,
					Task:             cloneTaskDetail(&initialTask),
				},
			}, nil
		},
	}
	m, advisorFB := newGoalChatTestModel(t, host, adv)

	m.chat.input.SetValue("发起长任务")
	next, c := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = drainControlCmds(next.(*model), c, 8)

	m.chat.input.SetValue("按方案开始")
	next, startCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, pollCmd := stepControlCmd(next.(*model), startCmd)
	if pollCmd != nil {
		m, _ = stepControlCmd(m, pollCmd)
	}
	return m, execFB, advisorFB
}
