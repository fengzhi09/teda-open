package backend

import (
	"context"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const deliveryDeadlineStockBase = "module.exports = function stockStatus(n) { return 'ok'; };\n"
const deliveryDeadlineStockFixed = "module.exports = function stockStatus(n) { return n < 5 ? 'low' : 'ok'; };\n"

func newDeliveryDeadlineFixture(t *testing.T, timeout time.Duration) (*deliveryBackendFixture, goalbook.Goal, uiprotocol.TaskDetailOut) {
	t.Helper()
	fx := newDeliveryBackendFixture(
		t,
		"stock.js",
		map[string]string{"stock.js": deliveryDeadlineStockBase},
		"n < 5",
		nil,
		func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
			return os.WriteFile(spec.Spec.Workspace.Root+"/stock.js", []byte(deliveryDeadlineStockFixed), 0o600)
		},
		func(cfg *Config) { cfg.DeliveryRetestTimeout = timeout },
	)
	g, done := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "复测慢检查", "验证慢检查与请求解耦", "sec-deadline", taskruntime.StageSucceeded)
	return fx, g, done
}

func holdDeliveryGate(t *testing.T, fx *deliveryBackendFixture) {
	t.Helper()
	hold := fx.dockerGatePrefix + ".hold"
	entered := fx.dockerGatePrefix + ".entered"
	_ = os.Remove(entered)
	if err := os.WriteFile(hold, []byte("hold"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(hold)
		_ = os.Remove(entered)
	})
}

func waitDeliveryGateEntered(t *testing.T, fx *deliveryBackendFixture) {
	t.Helper()
	entered := fx.dockerGatePrefix + ".entered"
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(entered); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("复测未在期限内进入独立检查")
}

func releaseDeliveryGate(t *testing.T, fx *deliveryBackendFixture) {
	t.Helper()
	if err := os.Remove(fx.dockerGatePrefix + ".hold"); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// waitDeliveryRetestVerified 反复重查直到复测完成并返回结果；lookupOnly 显式声明重查意图：
// true 只读查回执，false 保持首次触发语义（无回执时由服务端启动或加入复测）。
func waitDeliveryRetestVerified(t *testing.T, fx *deliveryBackendFixture, taskID, run string, timeout time.Duration, lookupOnly bool) uiprotocol.TaskDeliveryRetestOut {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		out, err := fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{TaskID: taskID, ExpectedRun: run, LookupOnly: lookupOnly})
		if err == nil {
			if out.Verdict != string(runmodel.VerdictVerified) {
				t.Fatalf("复测结论应为 verified，得到 %+v", out)
			}
			return out
		}
		if !uiclient.IsDeliveryPending(err) {
			t.Fatalf("复测重查出现非等待错误：%v", err)
		}
		lastErr = err
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("复测未在 %v 内完成：%v", timeout, lastErr)
	return uiprotocol.TaskDeliveryRetestOut{}
}

// requireDeliveryReplay 断言相同命令重查取得同一持久回执；lookupOnly 语义同 waitDeliveryRetestVerified。
func requireDeliveryReplay(t *testing.T, fx *deliveryBackendFixture, taskID, run, reportDigest string, lookupOnly bool) {
	t.Helper()
	out, err := fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{TaskID: taskID, ExpectedRun: run, LookupOnly: lookupOnly})
	if err != nil {
		t.Fatalf("回执重放失败：%v", err)
	}
	if !out.ReusedFrozenCopy || out.ReportDigest != reportDigest {
		t.Fatalf("重查应取得同一持久回执：got=%+v want_report=%s", out, reportDigest)
	}
}

// TestDeliveryRetestDeadlineConfiguration 覆盖独立等待上限的默认值、显式配置与作用域：
// 复测默认上限必须覆盖 200s 验收预算，其他 RPC 仍沿用各自截止，不做全局放宽。
func TestDeliveryRetestDeadlineConfiguration(t *testing.T) {
	def := &Service{}
	if got := def.deadlineFor(uiprotocol.FuncTasksDeliveryRetest); got <= 200*time.Second {
		t.Fatalf("复测默认等待上限必须覆盖 200s 验收预算，得到 %v", got)
	}
	if got := def.deadlineFor(uiprotocol.FuncTasksReconcile); got != 60*time.Second {
		t.Fatalf("其他 RPC 截止不应被复测放宽：got %v", got)
	}
	custom := &Service{cfg: Config{DeliveryRetestTimeout: 250 * time.Millisecond}}
	if got := custom.deadlineFor(uiprotocol.FuncTasksDeliveryRetest); got != 250*time.Millisecond {
		t.Fatalf("复测等待上限应可独立配置：got %v", got)
	}
}

// TestDeliveryRetestLookupOnly 覆盖只读核对：尚无回执时连续两次查询均以未找到拒绝且不启动复测；
// 正常执行一次后查询取得同一摘要，容器执行总次数只增加一次。
func TestDeliveryRetestLookupOnly(t *testing.T) {
	fx, _, done := newDeliveryDeadlineFixture(t, 400*time.Millisecond)
	before := fx.dockerRunCount(t)
	lookup := uiprotocol.TaskDeliveryRetestArgs{
		TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run, LookupOnly: true,
	}

	for i := 0; i < 2; i++ {
		_, err := fx.cli.VerifyTaskDelivery(context.Background(), lookup)
		requireDeliveryClientErr(t, err, http.StatusNotFound, uiprotocol.CodeNotFound)
		if got := fx.dockerRunCount(t); got != before {
			t.Fatalf("只读核对不得启动复测：before=%d after=%d", before, got)
		}
	}

	executed := waitDeliveryRetestVerified(t, fx, done.TaskID, done.Runs[0].Run, 5*time.Second, false)
	if got := fx.dockerRunCount(t); got != before+1 {
		t.Fatalf("正常复测只能执行一次：before=%d after=%d", before, got)
	}
	found, err := fx.cli.VerifyTaskDelivery(context.Background(), lookup)
	if err != nil {
		t.Fatalf("已有回执时只读核对必须成功：%v", err)
	}
	if found.ReportDigest != executed.ReportDigest {
		t.Fatalf("只读核对必须取得相同摘要：executed=%v lookup=%v", executed.ReportDigest, found.ReportDigest)
	}
	if got := fx.dockerRunCount(t); got != before+1 {
		t.Fatalf("只读核对不得重复执行：before=%d after=%d", before, got)
	}
}

// TestDeliveryRetestSlowCheckSurvivesRequestDeadlineAndReplaysReceipt 覆盖慢检查超过请求等待上限：
// 请求返回可重试的 DeliveryPending，后台检查继续完成并落盘回执；相同命令重查取得同一结果且不重复执行。
func TestDeliveryRetestSlowCheckSurvivesRequestDeadlineAndReplaysReceipt(t *testing.T) {
	fx, _, done := newDeliveryDeadlineFixture(t, 400*time.Millisecond)
	holdDeliveryGate(t, fx)
	before := fx.dockerRunCount(t)

	firstDone := make(chan error, 1)
	go func() {
		_, err := fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{
			TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run,
		})
		firstDone <- err
	}()
	waitDeliveryGateEntered(t, fx)

	select {
	case err := <-firstDone:
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeDeliveryPending)
		var uerr *uiclient.Error
		if !errors.As(err, &uerr) || !uerr.Retryable {
			t.Fatalf("复测等待上限必须返回可重试状态：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("复测请求未在独立等待上限后返回")
	}

	// 首次请求已放弃等待而后台检查仍在途：只读核对只回报在途，不加入等待也不重复执行。
	_, err := fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{
		TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run, LookupOnly: true,
	})
	requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeDeliveryPending)

	releaseDeliveryGate(t, fx)
	replay := waitDeliveryRetestVerified(t, fx, done.TaskID, done.Runs[0].Run, 5*time.Second, false)
	requireDeliveryReplay(t, fx, done.TaskID, done.Runs[0].Run, replay.ReportDigest, false)
	if got := fx.dockerRunCount(t); got != before+1 {
		t.Fatalf("慢复测只能执行一次：before=%d after=%d", before, got)
	}
}

// TestDeliveryRetestClientDisconnectDoesNotCancelExecution 覆盖真实客户端断线：
// 客户端先超时断开，服务端检查继续执行；门未放开时只读核对只回报等待状态，
// 断线后最终按原命令以 LookupOnly 重查取得原结果，不重新派发。
func TestDeliveryRetestClientDisconnectDoesNotCancelExecution(t *testing.T) {
	fx, _, done := newDeliveryDeadlineFixture(t, 2*time.Second)
	holdDeliveryGate(t, fx)
	before := fx.dockerRunCount(t)

	shortCli, err := uiclient.New(uiclient.Config{
		URL: fx.web.origin, Token: fx.token, InstanceID: fx.svc.InstanceID(), Timeout: 250 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := shortCli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{
			TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run,
		})
		firstDone <- err
	}()
	waitDeliveryGateEntered(t, fx)

	select {
	case err := <-firstDone:
		requireDeliveryClientErr(t, err, 0, uiclient.CodeTimeout)
	case <-time.After(5 * time.Second):
		t.Fatal("短超时客户端未按期断开")
	}

	// 原客户端已真实断开而门仍保持：只读核对只回报后台在途，不加入等待、不重复执行。
	_, err = fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{
		TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run, LookupOnly: true,
	})
	requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeDeliveryPending)

	releaseDeliveryGate(t, fx)
	replay := waitDeliveryRetestVerified(t, fx, done.TaskID, done.Runs[0].Run, 5*time.Second, true)
	requireDeliveryReplay(t, fx, done.TaskID, done.Runs[0].Run, replay.ReportDigest, true)
	if got := fx.dockerRunCount(t); got != before+1 {
		t.Fatalf("断线不得取消或重复执行检查：before=%d after=%d", before, got)
	}
}

// TestDeliveryRetestRevokedDuringCheckRejectsResultWithoutReexecution 覆盖长检查期间真实撤权：
// 目标被取消后，即使检查完成也不把结果交还请求；重查按撤权拒绝且不重新执行。
func TestDeliveryRetestRevokedDuringCheckRejectsResultWithoutReexecution(t *testing.T) {
	fx, g, done := newDeliveryDeadlineFixture(t, 0)
	holdDeliveryGate(t, fx)
	before := fx.dockerRunCount(t)

	firstDone := make(chan error, 1)
	go func() {
		_, err := fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{
			TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run,
		})
		firstDone <- err
	}()
	waitDeliveryGateEntered(t, fx)

	st, prob := fx.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob.Message)
	}
	if _, _, err := st.CancelGoal(goalbook.TransitionInput{GoalID: g.ID, Reason: "复测期间撤权"}); err != nil {
		t.Fatalf("取消目标失败：%v", err)
	}
	releaseDeliveryGate(t, fx)

	select {
	case err := <-firstDone:
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
	case <-time.After(5 * time.Second):
		t.Fatal("撤权后的首个复测请求未返回")
	}
	_, err := fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{
		TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run,
	})
	requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
	if got := fx.dockerRunCount(t); got != before+1 {
		t.Fatalf("撤权后不得重新执行检查：before=%d after=%d", before, got)
	}
}

// TestDeliveryRetestWrongDigestDoesNotJoinInFlightJob 覆盖在途任务的错摘要竞态：
// 错误补丁摘要不得加入在途任务或读取其回执，原任务继续完成且只执行一次。
func TestDeliveryRetestWrongDigestDoesNotJoinInFlightJob(t *testing.T) {
	fx, _, done := newDeliveryDeadlineFixture(t, 0)
	holdDeliveryGate(t, fx)
	before := fx.dockerRunCount(t)

	firstDone := make(chan error, 1)
	go func() {
		_, err := fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{
			TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run,
		})
		firstDone <- err
	}()
	waitDeliveryGateEntered(t, fx)

	_, err := fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{
		TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run, ExpectedPatchDigest: string(repeatHex64('0')),
	})
	requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)

	releaseDeliveryGate(t, fx)
	if err := <-firstDone; err != nil {
		t.Fatalf("原复测应成功：%v", err)
	}
	replay := waitDeliveryRetestVerified(t, fx, done.TaskID, done.Runs[0].Run, 5*time.Second, false)
	requireDeliveryReplay(t, fx, done.TaskID, done.Runs[0].Run, replay.ReportDigest, false)
	if got := fx.dockerRunCount(t); got != before+1 {
		t.Fatalf("错摘要不得触发额外执行：before=%d after=%d", before, got)
	}
}

func repeatHex64(ch byte) []byte {
	b := make([]byte, 64)
	for i := range b {
		b[i] = ch
	}
	return b
}

// TestDeliveryRetestServiceCloseCancelsBackgroundJob 覆盖服务关闭语义：
// 关闭服务会取消并等待在途复测后台任务，不会悬挂关闭流程，也不会把被取消的检查固化为成功回执。
func TestDeliveryRetestServiceCloseCancelsBackgroundJob(t *testing.T) {
	fx, _, done := newDeliveryDeadlineFixture(t, 0)
	holdDeliveryGate(t, fx)
	before := fx.dockerRunCount(t)

	firstDone := make(chan error, 1)
	go func() {
		_, err := fx.cli.VerifyTaskDelivery(context.Background(), uiprotocol.TaskDeliveryRetestArgs{
			TaskID: done.TaskID, ExpectedRun: done.Runs[0].Run,
		})
		firstDone <- err
	}()
	waitDeliveryGateEntered(t, fx)

	closed := make(chan struct{})
	go func() {
		fx.svc.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("服务关闭被在途复测悬挂")
	}
	// 已手动关闭，阻止 fixture 清理重复 Close。
	fx.web.svc = nil

	select {
	case err := <-firstDone:
		if err == nil {
			t.Fatal("服务关闭后在途复测不应返回成功结果")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("服务关闭后在途请求未返回")
	}
	if got := fx.dockerRunCount(t); got != before+1 {
		t.Fatalf("服务关闭不应重复执行检查：before=%d after=%d", before, got)
	}
}
