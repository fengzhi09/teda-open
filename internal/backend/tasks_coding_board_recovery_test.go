package backend

import (
	"context"
	"sync"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func waitCodingTaskListStage(t *testing.T, cli *uiclient.Client, taskID string, wantStage string) uiprotocol.TaskSummaryOut {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var list uiprotocol.TasksListOut
		if err := cli.Call(context.Background(), uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{}, &list); err != nil {
			t.Fatalf("ui.tasks.list: %v", err)
		}
		for _, item := range list.Tasks {
			if item.TaskID == taskID && item.Stage == wantStage {
				return item
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	var list uiprotocol.TasksListOut
	_ = cli.Call(context.Background(), uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{}, &list)
	t.Fatalf("timeout waiting for task %s to reach stage %q via ui.tasks.list, list=%+v", taskID, wantStage, list.Tasks)
	return uiprotocol.TaskSummaryOut{}
}

func waitCodingTaskListTerminal(t *testing.T, cli *uiclient.Client, taskID string) uiprotocol.TaskSummaryOut {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var list uiprotocol.TasksListOut
		if err := cli.Call(context.Background(), uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{}, &list); err != nil {
			t.Fatalf("ui.tasks.list: %v", err)
		}
		for _, item := range list.Tasks {
			if item.TaskID == taskID && taskruntime.Stage(item.Stage).Terminal() {
				return item
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for task %s to reach terminal stage via ui.tasks.list", taskID)
	return uiprotocol.TaskSummaryOut{}
}

// submitBoundCoding 经真实 ui.tasks.submit 提交绑定目标板的编码任务。
func submitBoundCoding(t *testing.T, cli *uiclient.Client, svc *Service, g goalbook.Goal, cmd string) string {
	t.Helper()
	var out uiprotocol.TaskDetailOut
	err := cli.Call(context.Background(), uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		CommandID:                 cmd,
		Goal:                      codingGoalText(g),
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                "p-coding",
		WorkspaceRef:              "ws-main",
		VerifierRef:               "v-coding",
		ExpectedBackendInstanceID: svc.instanceID,
		BoardGoalID:               g.ID,
		BoardGoalRevision:         g.Revision,
	}, &out)
	if err != nil {
		t.Fatalf("ui.tasks.submit: %v", err)
	}
	if out.TaskID == "" {
		t.Fatal("ui.tasks.submit returned empty task_id")
	}
	return out.TaskID
}

// waitOpenCodingPermission 只读运行时视图等待待批准权限，全程不调用 ui.tasks.get 与 ui.board.get。
func waitOpenCodingPermission(t *testing.T, svc *Service, taskID string) uiprotocol.BoardTaskApprovalRef {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, err := svc.tasks.cfg.Runtime.Get(context.Background(), taskID)
		if err == nil {
			if p, ok := firstOpenPermission(v); ok {
				return uiprotocol.BoardTaskApprovalRef{
					Run: string(p.Run), GrantEpoch: p.GrantEpoch, PermissionRef: p.Ref,
					Purpose: p.Purpose, TaskRevision: v.Revision,
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task %s did not request permission", taskID)
	return uiprotocol.BoardTaskApprovalRef{}
}

// approveCodingPermission 按看板或只读视图给出的审批引用人工放行一次。
func approveCodingPermission(t *testing.T, cli *uiclient.Client, svc *Service, taskID, cmd string, ref uiprotocol.BoardTaskApprovalRef) {
	t.Helper()
	var out uiprotocol.TaskDetailOut
	err := cli.Call(context.Background(), uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		CommandID:                 cmd,
		TaskID:                    taskID,
		Run:                       ref.Run,
		GrantEpoch:                ref.GrantEpoch,
		PermissionRef:             ref.PermissionRef,
		OptionID:                  uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision:          ref.TaskRevision,
		ExpectedBackendInstanceID: svc.instanceID,
	}, &out)
	if err != nil {
		t.Fatalf("ui.tasks.respond allow: %v", err)
	}
}

// disableCodingBoardSync 模拟终态回调缺席（尚未注册或后台正在关闭），写回只能由 ui.board.get 自行完成。
func disableCodingBoardSync(svc *Service) {
	svc.codingSyncMu.Lock()
	svc.codingSyncClosed = true
	svc.codingSyncMu.Unlock()
}

func storeGoal(t *testing.T, svc *Service, goalID string) goalbook.Goal {
	t.Helper()
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore: %+v", prob)
	}
	g, err := st.GetGoal(goalID)
	if err != nil {
		t.Fatalf("GetGoal: %v", err)
	}
	return g
}

// requireCodingDelivered 断言看板目标只含该任务的一份成功运行、一份交付与给定成功计量，且当前任务已收口。
func requireCodingDelivered(t *testing.T, board uiprotocol.BoardOut, goalID, taskID string, wantCalls int) uiprotocol.BoardTaskRef {
	t.Helper()
	bg := findBoardGoal(t, board.Goals, goalID)
	if len(bg.Runs) != 1 || bg.Runs[0].TaskID != taskID || bg.Runs[0].Status != "succeeded" {
		t.Fatalf("goal %s runs=%+v, want one succeeded run of %s", goalID, bg.Runs, taskID)
	}
	if len(bg.Deliveries) != 1 || bg.Deliveries[0].Kind != "coding_patch" || bg.Deliveries[0].TaskID != taskID {
		t.Fatalf("goal %s deliveries=%+v, want one coding_patch delivery of %s", goalID, bg.Deliveries, taskID)
	}
	if board.Summary.SuccessfulCalls != wantCalls {
		t.Fatalf("SuccessfulCalls=%d want %d", board.Summary.SuccessfulCalls, wantCalls)
	}
	ct := bg.CurrentTask
	if ct == nil || ct.TaskID != taskID || ct.Status != "succeeded" || ct.StatusLabel != "已成功" {
		t.Fatalf("goal %s current_task=%+v, want succeeded %s", goalID, ct, taskID)
	}
	if ct.ReconcileReason != "" || ct.PendingApproval != nil {
		t.Fatalf("delivered task must not stay pending: %+v", ct)
	}
	return *ct
}

func setCodingAccess(t *testing.T, svc *Service, grant bool) {
	t.Helper()
	ctx := context.Background()
	cat, err := builtins.Open(ctx, svc.boardBuiltinsResourceDir(), svc.boardWorkspaceID())
	if err != nil {
		t.Fatalf("open builtins: %v", err)
	}
	defer func() { _ = cat.Close() }()
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: svc.boardWorkspaceID()}
	req := resource.GrantRequest{
		WorkspaceID: svc.boardWorkspaceID(), Source: builtins.SourceBuiltin, PackageID: builtins.PackageCodingID,
	}
	if grant {
		_, err = cat.Service().GrantAccess(ctx, admin, req)
	} else {
		_, err = cat.Service().RevokeAccess(ctx, admin, req)
	}
	if err != nil {
		t.Fatalf("set coding access grant=%v: %v", grant, err)
	}
}

// fetchBoardsConcurrently 并发调用 ui.board.get，返回全部结果供主协程断言。
func fetchBoardsConcurrently(t *testing.T, cli *uiclient.Client, n int) []uiprotocol.BoardOut {
	t.Helper()
	type result struct {
		board uiprotocol.BoardOut
		err   error
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out uiprotocol.BoardOut
			err := cli.Call(context.Background(), uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{IncludeClosed: true}, &out)
			results <- result{board: out, err: err}
		}()
	}
	wg.Wait()
	close(results)
	boards := make([]uiprotocol.BoardOut, 0, n)
	for r := range results {
		if r.err != nil {
			t.Fatalf("concurrent ui.board.get: %v", r.err)
		}
		boards = append(boards, r.board)
	}
	return boards
}

// TestT50BoardPendingApprovalVisibleWithoutTaskGet 验证等待批准阶段只读看板即可见待批准与可用的审批引用，
// 看板读取不触发执行、不代替人工批准，按该引用放行后仍只需 ui.board.get 即收口。
func TestT50BoardPendingApprovalVisibleWithoutTaskGet(t *testing.T) {
	svc, cli, exec, _ := newCodingTaskTestEnv(t, writeFixedMain)
	_, g := createCodingBoardGoal(t, svc, "待批准看板目标", "等待批准时看板直接可见")
	taskID := submitBoundCoding(t, cli, svc, g, "cmd-t50-pending-submit")
	open := waitOpenCodingPermission(t, svc, taskID)

	for i := 0; i < 2; i++ {
		board := getBoardOut(t, cli)
		bg := findBoardGoal(t, board.Goals, g.ID)
		ct := bg.CurrentTask
		if ct == nil || ct.TaskID != taskID || ct.Status != "pending_approval" || ct.StatusLabel != "待批准" {
			t.Fatalf("pending approval not visible on board: %+v", ct)
		}
		if ct.ReconcileReason != "" || ct.PendingApproval == nil {
			t.Fatalf("pending task must carry approval ref without reconcile reason: %+v", ct)
		}
		if got := ct.PendingApproval; *got != open {
			t.Fatalf("board approval ref=%+v want %+v", got, open)
		}
		if len(bg.Runs) != 0 || len(bg.Deliveries) != 0 || board.Summary.SuccessfulCalls != 0 {
			t.Fatalf("pending task must not be counted: runs=%+v deliveries=%+v calls=%d", bg.Runs, bg.Deliveries, board.Summary.SuccessfulCalls)
		}
		if still := waitOpenCodingPermission(t, svc, taskID); still != open {
			t.Fatalf("board read changed the pending permission: %+v -> %+v", open, still)
		}
	}
	if execs, _ := exec.counts(); execs != 0 {
		t.Fatalf("reading board must not approve or start execution, execs=%d", execs)
	}

	approveCodingPermission(t, cli, svc, taskID, "cmd-t50-pending-approve", open)
	waitCodingTaskListStage(t, cli, taskID, string(taskruntime.StageSucceeded))
	requireCodingDelivered(t, getBoardOut(t, cli), g.ID, taskID, 1)
}

// TestT50BoardGetAloneSyncsOnceWithoutTerminalObserver 验证终态回调缺席时，
// 并发与重复的 ui.board.get 自行补齐写回，且始终只有一份交付、一次计量，不改写目标。
func TestT50BoardGetAloneSyncsOnceWithoutTerminalObserver(t *testing.T) {
	svc, cli, _, _ := newCodingTaskTestEnv(t, writeFixedMain)
	_, g := createCodingBoardGoal(t, svc, "看板自补写回目标", "终态回调缺席时看板自行写回")
	taskID := submitBoundCoding(t, cli, svc, g, "cmd-t50-self-sync-submit")
	open := waitOpenCodingPermission(t, svc, taskID)
	disableCodingBoardSync(svc)
	approveCodingPermission(t, cli, svc, taskID, "cmd-t50-self-sync-approve", open)
	waitCodingTaskListStage(t, cli, taskID, string(taskruntime.StageSucceeded))

	for _, board := range fetchBoardsConcurrently(t, cli, 8) {
		requireCodingDelivered(t, board, g.ID, taskID, 1)
	}
	goal := storeGoal(t, svc, g.ID)
	if len(goal.Runs) != 1 || len(goal.Deliveries) != 1 || goal.Runs[0].Status != "succeeded" {
		t.Fatalf("store must hold exactly one run and delivery: runs=%+v deliveries=%+v", goal.Runs, goal.Deliveries)
	}
	if ct := requireCodingDelivered(t, getBoardOut(t, cli), g.ID, taskID, 1); ct.RunID != goal.Runs[0].RunID {
		t.Fatalf("current_task run %q does not match persisted run %q", ct.RunID, goal.Runs[0].RunID)
	}
	if again := storeGoal(t, svc, g.ID); again.Revision != goal.Revision {
		t.Fatalf("repeated board.get rewrote goal: revision %d -> %d", goal.Revision, again.Revision)
	}
}
