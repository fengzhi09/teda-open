package governance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"teda/internal/experience"
	"teda/internal/filelock"
	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

// DoMaintenance locks the watch ledger before the job so upkeep and observation
// share the same budget, state, and lock order.
func (s Store) DoMaintenance(ctx context.Context, id string, modelCall bool, work func(*Job, func(context.Context) error) (*Job, error)) (*Job, error) {
	lock, err := filelock.AcquireExclusive(ctx, filepath.Join(s.dir, watchLock))
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	return s.Do(ctx, id, func(job *Job) (*Job, error) {
		if job == nil || job.Project == "" {
			return work(job, nil)
		}
		status, err := s.WatchStatus()
		if err != nil {
			return nil, err
		}
		scope := status.Scope
		batch := status.Batches[id]
		if batch == nil || scope.Workspace != job.Workspace || scope.Project != job.Project ||
			scope.Target != job.Target || scope.Model != job.Model || scope.PromptDir != job.PromptDir {
			return nil, errors.New("治理任务与监测授权不符")
		}
		var beforeCall func(context.Context) error
		if modelCall {
			beforeCall = func(callCtx context.Context) error {
				return s.reserveModelCall(callCtx, status)
			}
		}
		result, err := work(job, beforeCall)
		if err == nil {
			batch.State, batch.Reason = result.State, result.Reason
			err = s.saveWatch(status)
		}
		return result, err
	})
}

// RebindWatchSource rechecks the original project and source receipts when the
// local backend has restarted. An ambiguous in-flight dispatch stays unknown.
func (s Store) RebindWatchSource(ctx context.Context, job *Job, reader *Reader) error {
	if job.Project == "" || job.Instance == reader.Instance {
		return nil
	}
	if job.State != Approved && job.State != AwaitingVerify {
		return errors.New("当前治理状态不能重新绑定后台")
	}
	status, err := s.WatchStatus()
	if err != nil {
		return err
	}
	if reader.Client == nil || reader.Workspace != job.Workspace || status.Scope.Workspace != job.Workspace ||
		status.Scope.Project != job.Project || !isDigest(status.ProjectBinding) || len(job.Sources) == 0 {
		return errWatchProjectScope
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	var page uiprotocol.TasksListOut
	if err := reader.Client.Call(ctx, uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{
		WorkspaceRef: job.Project, Limit: 1, CompletedAfter: at, CompletedThrough: at,
	}, &page); err != nil {
		return err
	}
	if page.WorkspaceRef != job.Project || page.ProjectBinding != status.ProjectBinding || len(page.Tasks) != 0 {
		return errWatchProjectScope
	}
	if err := reader.checkSources(ctx, job); err != nil {
		return err
	}
	reader.reboundJob = job.ID
	return nil
}

func (s Store) observeCompletions(ctx context.Context, r Reader, cfg WatchConfig, status *WatchStatus, model Model) error {
	for id, batch := range status.Batches {
		if batch.State != Queued && batch.State != Running {
			continue
		}
		if slices.ContainsFunc(batch.Sources, func(key string) bool { return status.Tasks[key].Completion.SupersededAt != "" }) {
			if err := s.retireWatchBatch(ctx, status, id, batch); err != nil {
				return err
			}
			continue
		}
		return s.runWatchBatch(ctx, r, cfg, status, id, batch, model)
	}
	tasks := status.orderedTasks(func(w *WatchTask) bool { return w.Batch == "" && w.Observation != Unknown })
	if len(tasks) == 0 {
		return nil
	}
	keys, seen := make([]string, 0, cfg.BatchSize), make(map[string]bool)
	for _, key := range tasks {
		id := status.Tasks[key].Completion.TaskID
		if !seen[id] {
			keys = append(keys, key)
			seen[id] = true
			if len(keys) == cfg.BatchSize {
				break
			}
		}
	}
	first, _ := time.Parse(time.RFC3339Nano, status.Tasks[keys[0]].Completion.CompletedAt)
	if len(keys) < cfg.BatchSize && time.Since(first) < cfg.BatchWait {
		return nil
	}
	id := "watch-" + Digest([]byte(cfg.Workspace + "\x00" + cfg.Project + "\x00" + strings.Join(keys, "\x00")))[:48]
	batch := &WatchBatch{Sources: keys, State: Queued}
	status.Batches[id] = batch
	for _, key := range keys {
		status.Tasks[key].Batch = id
	}
	if err := s.saveWatch(status); err != nil {
		return err
	}
	return s.runWatchBatch(ctx, r, cfg, status, id, batch, model)
}

func (s Store) retireWatchBatch(ctx context.Context, status *WatchStatus, id string, batch *WatchBatch) error {
	const supersededBeforeDispatch = "source_run_superseded_before_dispatch"
	release := false
	job, err := s.Do(ctx, id, func(j *Job) (*Job, error) {
		if j == nil {
			release = true
			return nil, nil
		}
		release = j.State == Queued || j.State == Unknown && j.Reason == supersededBeforeDispatch
		if j.State == Queued || j.State == Running {
			j.State, j.Reason = Unknown, supersededReason
			if release {
				j.Reason = supersededBeforeDispatch
			}
			return j, s.Save(j)
		}
		return j, nil
	})
	if err != nil {
		return err
	}
	batch.State, batch.Reason = Unknown, supersededReason
	if job != nil {
		batch.State, batch.Reason = job.State, job.Reason
	}
	if release {
		for _, key := range batch.Sources {
			task := status.Tasks[key]
			if task.Completion.SupersededAt == "" {
				task.Batch = ""
			}
		}
	}
	return s.saveWatch(status)
}

func (s Store) runWatchBatch(ctx context.Context, r Reader, cfg WatchConfig, status *WatchStatus, id string, batch *WatchBatch, model Model) error {
	job, err := s.Do(ctx, id, func(j *Job) (*Job, error) {
		req := Request{ID: id, Workspace: cfg.Workspace, Instance: r.Instance, Project: cfg.Project, PromptDir: cfg.PromptDir,
			Target: cfg.Target, Model: cfg.Model, Budget: cfg.Timeout}
		for _, key := range batch.Sources {
			task := status.Tasks[key]
			source := task.source()
			req.Expected = append(req.Expected, source)
			if task.isIncident() {
				req.Tasks = append(req.Tasks, source.TaskID)
			} else {
				req.Controls = append(req.Controls, source.TaskID)
			}
		}
		need := 0
		if len(req.Tasks) == 0 {
			req.Tasks, req.Controls = req.Controls, nil
		} else {
			need = 3
		}
		if len(req.Expected) > 1 {
			need++
		}
		if j != nil {
			if j.Workspace != req.Workspace || j.Project != req.Project || j.Target != req.Target || j.Model != req.Model ||
				j.PromptDir != req.PromptDir || !slices.Equal(j.Expected, req.Expected) ||
				!slices.Equal(j.Tasks, req.Tasks) || !slices.Equal(j.Controls, req.Controls) {
				return nil, errors.New("监测批次的治理任务与已登记的工作范围不符")
			}
			if j.State != Queued && j.State != Running {
				return j, nil
			}
			if j.State == Running {
				if j.ObservationDispatch != observationUnsent || len(j.Reports) != 0 {
					j.State, j.Reason = Unknown, "previous_dispatch_or_backend_unconfirmed"
					return j, s.Save(j)
				}
				j.State, j.Reason = Queued, ""
				j.Evidence, j.Sources = nil, nil
				if err := s.Save(j); err != nil {
					return nil, err
				}
			}
			j.Instance = r.Instance
		}
		if status.MaxCalls-status.ModelCalls < need {
			batch.Reason = "model_budget"
			return nil, s.saveWatch(status)
		}
		if j == nil {
			var err error
			j, err = Enqueue(req)
			if err != nil {
				return nil, err
			}
			if err := s.Save(j); err != nil {
				return nil, err
			}
		}
		if j.ObservationDispatch == "" && len(j.Reports) == 0 {
			j.ObservationDispatch = observationUnsent
		}
		model.BeforeCall = func(callCtx context.Context) error {
			if err := r.checkSources(callCtx, j); err != nil {
				return err
			}
			// 必须先记录派发可能性，才能预扣一次调用并访问模型。
			j.ObservationDispatch = observationDispatchPossible
			if err := s.Save(j); err != nil {
				return err
			}
			return s.reserveModelCall(callCtx, status)
		}
		return j, j.Work(ctx, s, r, model, nil, Reader{})
	})
	if err != nil || job == nil {
		return err
	}
	batch.State, batch.Reason = job.State, job.Reason
	return s.saveWatch(status)
}

type watchModel struct {
	experience.Model
	before func(context.Context) error
	secret string
}

func (m watchModel) StreamChat(ctx context.Context, messages []l3model.Message, delta func(string) error) (l3model.ChatResult, error) {
	if err := m.before(ctx); err != nil {
		return l3model.ChatResult{}, err
	}
	out, err := m.Model.StreamChat(ctx, messages, delta)
	if err == nil && m.secret != "" && strings.Contains(out.Content, m.secret) {
		return l3model.ChatResult{}, errors.New("经验模型响应含凭据")
	}
	return out, err
}

func (s Store) proposeExperiences(ctx context.Context, r Reader, cfg WatchConfig, status *WatchStatus, modelCfg l3model.ModelConfig, model experience.Model) error {
	tasks := status.orderedTasks(func(task *WatchTask) bool {
		return task.Experience == Queued || task.Experience == Running
	})
	if len(tasks) == 0 {
		return nil
	}
	if _, err := Open(filepath.Join(s.dir, skillCandidatesDir)); err != nil {
		return err
	}
	for _, key := range tasks[:min(len(tasks), cfg.BatchSize)] {
		task := status.Tasks[key]
		dir := s.skillCandidateDir(key)
		if task.Experience == Running {
			s.recoverProposal(dir, task)
		} else {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if status.MaxCalls-status.ModelCalls < 2 {
				break
			}
			if err := s.proposeExperience(ctx, r, cfg, status, key, task, dir, modelCfg, model); err != nil {
				return err
			}
		}
		if err := s.saveWatch(status); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) recoverProposal(dir string, task *WatchTask) {
	files, err := experience.ReadPrivateCandidate(dir, task.Evidence)
	if err == nil {
		task.Experience, task.Candidate = PrivateCandidate, &files
		return
	}
	task.Experience, task.Reason = Unknown, "previous_dispatch_unconfirmed"
}

func (s Store) proposeExperience(ctx context.Context, r Reader, cfg WatchConfig, status *WatchStatus, key string, task *WatchTask, dir string, modelCfg l3model.ModelConfig, model experience.Model) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	check := func(ctx context.Context, verifyReport bool) error {
		var d uiprotocol.TaskDetailOut
		args := uiprotocol.TasksGetArgs{TaskID: task.Completion.TaskID, VerifyReport: verifyReport}
		if err := r.Client.Call(ctx, uiprotocol.FuncTasksGet, args, &d); err != nil {
			return err
		}
		if !matchesSource(d, cfg.Project, task.source()) {
			return errors.New("经验来源任务的工程、运行、修订或授权代次已变化")
		}
		if verifyReport && (d.Verification == nil || !d.Verification.ReportDigestMatched) {
			return errors.New("经验来源的独立验收报告无法核对")
		}
		return nil
	}
	if err := check(ctx, false); err != nil {
		task.Experience, task.Reason = Unknown, "source_unconfirmed"
		return nil
	}
	ev, err := experience.ReadEvidence(ctx, r.Client, task.Completion.TaskID)
	if err != nil || ev.Run != task.Completion.Run || ev.TaskRevision != task.Completion.Revision {
		task.Experience, task.Reason = Unknown, "source_evidence_unavailable"
		return nil
	}
	if !ev.MachineVerified || len(ev.Gaps) != 0 || len(ev.Receipts) == 0 {
		task.Experience, task.Reason = Skipped, "source_evidence_incomplete"
		return nil
	}
	task.Experience, task.Evidence, task.ExperienceInstance = Running, ev.Digest(), r.Instance
	if err := s.saveWatch(status); err != nil {
		return err
	}
	boundModel := watchModel{Model: model, secret: modelCfg.APIKey, before: func(callCtx context.Context) error {
		if err := check(callCtx, true); err != nil {
			return err
		}
		return s.reserveModelCall(callCtx, status)
	}}
	proposal, err := experience.Propose(ctx, boundModel, modelCfg.Model, cfg.PromptDir, ev)
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		task.Experience, task.Reason = TimedOut, "deadline"
	case err != nil:
		task.Experience, task.Reason = Unknown, err.Error()
	case check(ctx, true) != nil:
		task.Experience, task.Reason = Unknown, "source_changed_before_candidate"
	default:
		proposal.WatchSource = status.skillSource(key, ev.Digest())
		files, err := experience.SavePrivateCandidate(dir, proposal, ev)
		if err != nil {
			if _, statErr := os.Lstat(dir); statErr == nil {
				s.recoverProposal(dir, task)
				return nil
			}
			return err
		}
		task.Experience, task.Candidate = PrivateCandidate, &files
	}
	return nil
}
