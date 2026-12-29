package uiprotocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTaskSubagentProjectionRoundTripAndLegacyOmit(t *testing.T) {
	detail := TaskDetailOut{
		Base:           Base{APIVersion: APIVersion, RequestID: "r-sub-1", InstanceID: "b-1"},
		TaskID:         "t-0123456789abcdef",
		Revision:       4,
		Stage:          "reconciling",
		Goal:           "受控子运行核对",
		GoalMode:       TaskGoalHost,
		GrantEpoch:     2,
		Attempts:       1,
		ProfileRef:     "p1",
		Model:          "m1",
		WorkspaceRef:   "demo",
		WorkspaceLabel: "demo",
		CreatedAt:      "2026-12-14T10:00:00Z",
		UpdatedAt:      "2026-12-14T10:01:00Z",
		Runs: []TaskRunOut{
			{
				Run:       "r-0123456789abcdef",
				Attempt:   1,
				GrantEpoch: 2,
				Command:   "c-1",
				Container: "teda-l2-r-0123456789abcdef",
				Session:   "root-sess",
				StartedAt: "2026-12-14T10:00:00Z",
				Subagents: []TaskSubagentOut{
					{
						GoalID:              "g-1",
						TaskID:              "t-0123456789abcdef",
						ParentRun:           "r-0123456789abcdef",
						GrantEpoch:          2,
						LaunchIdentity:      "teda-l2-r-0123456789abcdef",
						RootSession:         "root-sess",
						SessionID:           "child-1",
						ParentSessionID:     "root-sess",
						Depth:               1,
						Title:               "检查字段",
						Lifecycle:           SubagentLifecycleRunning,
						Observable:          true,
						Cancelable:          true,
						ControlMode:         SubagentControlCancelable,
						CancelScope:         SubagentCancelScopeSessionAndContainer,
						InheritedDeadlineAt: "2026-12-14T10:15:00Z",
						InheritedBudgetRef:  "g-1",
						CancelState:         SubagentCancelStateRequested,
						CancelAttempts:      1,
						CancelRequestedAt:   "2026-12-14T10:00:55Z",
						ReconcileState:      SubagentReconcileStateUnconfirmed,
						ContainerState:      "running",
						ReconcileDetail:     "已发子会话取消但无回执且执行容器未确认停止，阻止重发",
						FirstSeenAt:         "2026-12-14T10:00:05Z",
						UpdatedAt:           "2026-12-14T10:01:00Z",
					},
					{
						GoalID:          "g-1",
						TaskID:          "t-0123456789abcdef",
						ParentRun:       "r-0123456789abcdef",
						GrantEpoch:      2,
						LaunchIdentity:  "teda-l2-r-0123456789abcdef",
						RootSession:     "root-sess",
						SessionID:       "child-2",
						ParentSessionID: "root-sess",
						Depth:           1,
						Title:           "只读分析",
						Lifecycle:       SubagentLifecycleRunning,
						Observable:      true,
						Cancelable:      false,
						ControlMode:     SubagentControlObservedOnly,
						CancelScope:     SubagentCancelScopeRunContainerOnly,
						CancelState:     SubagentCancelStateSkippedUnsupported,
						ReconcileState:  SubagentReconcileStateUnconfirmed,
						ContainerState:  "running",
						FirstSeenAt:     "2026-12-14T10:00:08Z",
						UpdatedAt:       "2026-12-14T10:01:00Z",
					},
				},
				SubagentSummary: &TaskSubagentSummaryOut{
					Total:            2,
					Cancelable:       1,
					ObservedOnly:     1,
					CancelRequested:  1,
					Unconfirmed:      2,
					BlocksRedispatch: true,
					ControlNote:      "存在 2 个未确认子运行",
				},
			},
		},
		Pending:   []TaskPermissionOut{},
		Artifacts: []TaskArtifactOut{},
	}
	detail.Subagents = detail.Runs[0].Subagents
	detail.SubagentSummary = detail.Runs[0].SubagentSummary

	raw, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("marshal detail: %v", err)
	}
	var decoded TaskDetailOut
	if err := DecodeStrict(raw, &decoded); err != nil {
		t.Fatalf("DecodeStrict detail: %v\n%s", err, raw)
	}
	if len(decoded.Subagents) != 2 || decoded.SubagentSummary == nil || !decoded.SubagentSummary.BlocksRedispatch || decoded.SubagentSummary.ObservedOnly != 1 {
		t.Fatalf("detail subagents round-trip mismatch: %+v %+v", decoded.Subagents, decoded.SubagentSummary)
	}
	if decoded.Runs[0].Session != "root-sess" || len(decoded.Runs[0].Subagents) != 2 {
		t.Fatalf("run subagents round-trip mismatch: %+v", decoded.Runs[0])
	}

	// 旧视图不含修订 2 子运行与 session 键
	legacy := detail
	legacy.Subagents = nil
	legacy.SubagentSummary = nil
	legacyRun := detail.Runs[0]
	legacyRun.Session = ""
	legacyRun.Subagents = nil
	legacyRun.SubagentSummary = nil
	legacy.Runs = []TaskRunOut{legacyRun}
	legacyRaw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	for _, forbidden := range []string{`"subagents"`, `"subagent_summary"`, `"session"`} {
		if strings.Contains(string(legacyRaw), forbidden) {
			t.Fatalf("legacy TaskDetailOut leaked %s: %s", forbidden, legacyRaw)
		}
	}

	// BoardTaskRef 携带 SubagentSummary 严格往返
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	board := BoardOut{
		Base: Base{APIVersion: APIVersion, RequestID: "r-b-1", InstanceID: "b-1"},
		Goals: []BoardGoal{
			{
				ID: "g-1", TopicID: "tp-1", Revision: 1, SpecRevision: 1, Title: "目标", Status: "active", StatusLabel: "进行中",
				CurrentTask: &BoardTaskRef{
					TaskID: "t-0123456789abcdef", RunID: "r-0123456789abcdef", GoalRevision: 1, Stage: "reconciling",
					Status: "needs_reconcile", StatusLabel: "待核对", ReconcileReason: "存在 2 个未确认子运行",
					SubagentSummary: detail.SubagentSummary, LinkedAt: now,
				},
				UpdatedAt: now,
			},
		},
	}
	bRaw, err := json.Marshal(board)
	if err != nil {
		t.Fatalf("marshal board: %v", err)
	}
	var bGot BoardOut
	if err := DecodeStrict(bRaw, &bGot); err != nil {
		t.Fatalf("DecodeStrict board: %v\n%s", err, bRaw)
	}
	if bGot.Goals[0].CurrentTask == nil || bGot.Goals[0].CurrentTask.SubagentSummary == nil || !bGot.Goals[0].CurrentTask.SubagentSummary.BlocksRedispatch {
		t.Fatalf("BoardTaskRef.SubagentSummary round-trip mismatch: %+v", bGot.Goals[0].CurrentTask)
	}
}
