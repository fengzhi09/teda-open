package taskruntime

import (
	"context"
	"fmt"

	"teda/internal/runmodel"
)

// pauseRun 在写入者停止并确认后调用：把当前工作副本冻结为检查点，提交后任务进入 paused 并释放活跃名额。
// 它不运行成功验收，也不保留活跃 run；Resume 才会以新 run 继续检查点。
func (rt *Runtime) pauseRun(taskID string, spec runmodel.RunSpec) {
	cp, ok := rt.ver.(runmodel.Checkpointer)
	if !ok {
		rt.finish(taskID, spec.Run, StageFailed, failure(FailureCheckpointError, "verifier cannot freeze checkpoints"), "pause unsupported; run ended")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), rt.cfg.VerifyTimeout)
	defer cancel()
	ckpt, err := cp.Checkpoint(ctx, spec)
	if err != nil {
		rt.finish(taskID, spec.Run, StageFailed, failure(FailureCheckpointError, err.Error()), "checkpoint failed; run ended without pause")
		return
	}
	if ckpt.ID == "" || ckpt.TreeDigest == "" || ckpt.Task != spec.Task || ckpt.Run != spec.Run || ckpt.Baseline != spec.Baseline {
		rt.finish(taskID, spec.Run, StageFailed, failure(FailureCheckpointError, fmt.Sprintf("checkpoint %+v does not bind to run %s baseline %s", ckpt, spec.Run, spec.Baseline)), "checkpoint rejected")
		return
	}
	err = rt.mutate(func(st *persisted) error {
		t := st.Tasks[taskID]
		if t == nil || t.Active == nil || t.Active.Spec.Run != spec.Run {
			return errStaleRun
		}
		if t.Stage == StageCancelRequested {
			return errStaleRun
		}
		if t.Stage != StagePauseRequested {
			return fmt.Errorf("%w: task is %s, not %s", ErrStage, t.Stage, StagePauseRequested)
		}
		t.Checkpoint = &ckpt
		t.Stage = StagePaused
		t.Candidate, t.Verification, t.Failure = nil, nil, nil
		now := rt.now()
		rt.resolvePending(t, spec.Run, spec.GrantEpoch, "run paused")
		rt.finishBudgetRun(t, spec.Run, StagePaused, now)
		t.UpdatedAt = now
		if err := rt.appendEvent(st, t, spec.Run, t.GrantEpoch, EventStageChanged, "writer stopped and confirmed; work frozen as checkpoint "+string(ckpt.ID)+"; paused (no acceptance run)"); err != nil {
			return err
		}
		if err := rt.finishUsageRun(t, spec.Run); err != nil {
			return err
		}
		last := *t.Active
		t.LastRun = &last
		t.Active = nil
		if st.ActiveTask == taskID {
			st.ActiveTask = ""
		}
		return nil
	})
	if err != nil {
		if stage, _ := rt.stageOf(taskID); stage == StageCancelRequested {
			rt.finish(taskID, spec.Run, StageCanceled, nil, "canceled before checkpoint commit")
			return
		}
		rt.finish(taskID, spec.Run, StageFailed, failure(FailureCheckpointError, "commit paused state: "+err.Error()), "pause not committed")
	}
}

// stopRequested 报告任务当前是否持有已提交的取消或暂停意图。
func (rt *Runtime) stopRequested(taskID string) bool {
	stage, _ := rt.stageOf(taskID)
	return stage == StageCancelRequested || stage == StagePauseRequested
}
