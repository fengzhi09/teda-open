package governance

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"teda/internal/experience"
	"teda/internal/filelock"
	"teda/internal/roleprompt"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	watchFile          = ".watch-state.json"
	watchLock          = ".watch.lock"
	skillCandidatesDir = ".experience-candidates"
)

type WatchScope struct {
	Workspace string `json:"workspace"`
	Project   string `json:"project"`
	Target    string `json:"target"`
	PromptDir string `json:"prompt_dir"`
	Model     string `json:"model_digest"`
}

type WatchConfig struct {
	WatchScope
	ObserveFeedback bool
	RebindFeedback  bool
	MaxCalls        int
	BatchSize       int
	BatchWait       time.Duration
	Timeout         time.Duration
}

type WatchTask struct {
	Completion         uiprotocol.TaskCompletionOut `json:"completion"`
	Instance           string                       `json:"observed_instance"`
	ExperienceInstance string                       `json:"experience_instance,omitempty"`
	Batch              string                       `json:"governance_job,omitempty"`
	Observation        State                        `json:"observation_state,omitempty"`
	ObservationReason  string                       `json:"observation_reason,omitempty"`
	Experience         State                        `json:"experience_state"`
	Reason             string                       `json:"experience_reason,omitempty"`
	Evidence           string                       `json:"source_digest,omitempty"`
	Candidate          *experience.CandidateFiles   `json:"candidate,omitempty"`
	Withdrawal         *Approval                    `json:"withdrawal,omitempty"`
}

type WatchBatch struct {
	Sources []string `json:"sources"`
	State   State    `json:"state"`
	Reason  string   `json:"reason,omitempty"`
}

type WatchStatus struct {
	Scope          WatchScope                                       `json:"scope"`
	ProjectBinding string                                           `json:"project_binding"`
	ActivatedAt    time.Time                                        `json:"activated_at"`
	ScannedThrough time.Time                                        `json:"scanned_through"`
	ModelCalls     int                                              `json:"model_calls_reserved"`
	MaxCalls       int                                              `json:"max_model_calls"`
	Tasks          map[string]*WatchTask                            `json:"tasks"`
	Batches        map[string]*WatchBatch                           `json:"batches"`
	Lifecycle      map[uiprotocol.ObservationSource]*WatchLifecycle `json:"lifecycle,omitempty"`
}

const (
	PrivateCandidate State = "private_candidate"
	Withdrawn        State = "withdrawn"
	Skipped          State = "skipped"
)

func (s Store) WatchStatus() (*WatchStatus, error) {
	path := filepath.Join(s.dir, watchFile)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("监测状态必须为私有文件")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var status WatchStatus
	if json.Unmarshal(raw, &status) != nil || status.ActivatedAt.IsZero() || status.ScannedThrough.Before(status.ActivatedAt) ||
		status.Tasks == nil || status.Batches == nil || status.ModelCalls < 0 {
		return nil, errors.New("监测状态不完整")
	}
	return &status, nil
}

func (s Store) saveWatch(status *WatchStatus) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	return s.write(watchFile, raw)
}

func (cfg WatchConfig) Validate() error {
	if !idPattern.MatchString(cfg.Workspace) || !idPattern.MatchString(cfg.Project) || !filepath.IsAbs(cfg.PromptDir) ||
		(cfg.Target != roleprompt.CodingPlan && cfg.Target != roleprompt.CodingExecute) || !isDigest(cfg.Model) ||
		cfg.RebindFeedback && !cfg.ObserveFeedback || cfg.MaxCalls <= 0 || cfg.BatchSize < 2 || cfg.BatchSize > 8 || cfg.BatchWait <= 0 || cfg.Timeout <= 0 {
		return errors.New("监测需要明确工程、受信提示词、治理角色和正数模型调用预算")
	}
	for _, role := range append(slices.Clone(roles), cfg.Target, "l2-summary", "l3-experience") {
		if _, err := LoadPrompt(cfg.PromptDir, role); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) Poll(ctx context.Context, r Reader, cfg WatchConfig, model Model, summarizer experience.Model) (*WatchStatus, error) {
	if r.Client == nil || r.Workspace != cfg.Workspace || r.Instance == "" || cfg.Model != model.Binding() {
		return nil, errors.New("监测后台身份、授权工作区或模型不符")
	}
	lock, err := filelock.AcquireExclusive(ctx, filepath.Join(s.dir, watchLock))
	if err != nil {
		return nil, err
	}
	defer lock.Close()

	now := time.Now().UTC()
	status, err := s.WatchStatus()
	if errors.Is(err, os.ErrNotExist) {
		status = &WatchStatus{Scope: cfg.WatchScope, ActivatedAt: now, ScannedThrough: now,
			Tasks: map[string]*WatchTask{}, Batches: map[string]*WatchBatch{}}
	} else if err != nil {
		return nil, err
	}
	if status.Scope != cfg.WatchScope || cfg.MaxCalls < status.ModelCalls {
		return nil, errors.New("已登记监测的工程、角色、模型或已使用预算发生冲突")
	}
	dirty := status.ProjectBinding == "" || status.MaxCalls != cfg.MaxCalls
	status.MaxCalls = cfg.MaxCalls
	scanCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	err = s.scanCompletions(scanCtx, r, status, dirty)
	cancel()
	if err != nil {
		// Completion scan may have staged unverified updates in memory.
		if saved, readErr := s.WatchStatus(); readErr == nil && saved.Lifecycle != nil {
			for _, source := range saved.Lifecycle {
				if source != nil && source.State != "not_authorized" && !source.RebindRequired {
					source.State = lifecycleCompletionFailure(err)
					source.Reminders = nil
				}
			}
			return saved, errors.Join(err, s.saveWatch(saved))
		}
		return status, err
	}
	observationErr := s.observeLifecycle(ctx, r, cfg, status)
	if err := s.observeCompletions(ctx, r, cfg, status, model); err != nil {
		return status, err
	}
	return status, errors.Join(observationErr, s.proposeExperiences(ctx, r, cfg, status, model.Config, summarizer))
}

var errWatchProjectScope = errors.New("后台未确认同一工程范围的完成任务列表")
var errWatchModelBudget = errors.New("监测模型调用预算已用完。获准增额后，用同一监测范围和新的 --max-model-calls 运行 watch --once")

func lifecycleCompletionFailure(err error) string {
	if errors.Is(err, errWatchProjectScope) {
		return "scope_unverified"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "read_timeout"
	}
	var backend *uiclient.Error
	if errors.As(err, &backend) {
		switch backend.Code {
		case uiprotocol.CodeTimeout:
			return "read_timeout"
		case uiprotocol.CodeAccessDenied, uiprotocol.CodeUnauthenticated, uiprotocol.CodeRegistrationChanged, uiprotocol.CodeBackendChanged:
			return "scope_unverified"
		}
	}
	return "read_failed"
}

func (s Store) scanCompletions(ctx context.Context, r Reader, status *WatchStatus, dirty bool) error {
	end := time.Now().UTC()
	if end.Before(status.ScannedThrough) {
		return errors.New("监测时钟早于已保存的完成回执游标")
	}
	args := uiprotocol.TasksListArgs{WorkspaceRef: status.Scope.Project, Limit: 100,
		CompletedAfter: status.ScannedThrough.Format(time.RFC3339Nano), CompletedThrough: end.Format(time.RFC3339Nano)}
	lastAt := status.ScannedThrough
	var lastID, lastRun, nextCursor, legacyCursor string
	for {
		var page uiprotocol.TasksListOut
		if err := r.Client.Call(ctx, uiprotocol.FuncTasksList, args, &page); err != nil {
			return err
		}
		if page.WorkspaceRef != args.WorkspaceRef || !isDigest(page.ProjectBinding) || len(page.Tasks) != 0 ||
			len(page.Completions) > args.Limit || status.ProjectBinding != "" && page.ProjectBinding != status.ProjectBinding {
			return errWatchProjectScope
		}
		status.ProjectBinding = page.ProjectBinding
		for _, c := range page.Completions {
			completed, completeErr := time.Parse(time.RFC3339Nano, c.CompletedAt)
			scanAt := c.CompletedAt
			if c.SupersededAt != "" {
				scanAt = c.SupersededAt
			}
			at, err := time.Parse(time.RFC3339Nano, scanAt)
			order := cmp.Or(at.Compare(lastAt), strings.Compare(c.TaskID, lastID), strings.Compare(c.Run, lastRun))
			if completeErr != nil || err != nil || completed.After(at) || order <= 0 || at.After(end) ||
				!idPattern.MatchString(c.TaskID) || !idPattern.MatchString(c.Run) || c.Revision == 0 ||
				!slices.Contains([]string{"succeeded", "failed", "verification_failed", "canceled"}, c.Stage) {
				return errors.New("后台完成回执身份、阶段或游标不符")
			}
			lastAt, lastID, lastRun = at, c.TaskID, c.Run
			legacyCursor = scanAt + "|" + c.TaskID
			nextCursor = legacyCursor + "|" + c.Run
			if !completed.Before(status.ActivatedAt) {
				dirty = recordWatchCompletion(status, r.Instance, c) || dirty
			} else if c.SupersededAt != "" {
				dirty = true
			}
		}
		if !page.HasMore {
			status.ScannedThrough = end
			return s.saveWatch(status)
		}
		if len(page.Completions) == 0 || page.NextCursor != nextCursor && page.NextCursor != legacyCursor {
			return errors.New("后台完成任务列表缺少有效的下一页游标")
		}
		if dirty {
			if err := s.saveWatch(status); err != nil {
				return err
			}
		}
		args.Cursor = page.NextCursor
	}
}

const supersededReason = "source_run_superseded"

func recordWatchCompletion(status *WatchStatus, instance string, completion uiprotocol.TaskCompletionOut) bool {
	key := completion.TaskID + "/" + completion.Run
	work := status.Tasks[key]
	if work == nil {
		work = &WatchTask{Completion: completion, Instance: instance, Experience: Queued}
		if completion.Stage != "succeeded" {
			work.Experience, work.Reason = Skipped, "source_not_succeeded"
		}
		status.Tasks[key] = work
	} else if completion.SupersededAt == "" || work.ObservationReason == supersededReason {
		return false
	}
	if completion.SupersededAt != "" {
		work.Completion.SupersededAt = completion.SupersededAt
		work.Observation, work.ObservationReason = Unknown, supersededReason
		if work.Experience == Queued || work.Experience == Running || work.Experience == Skipped {
			work.Experience, work.Reason = Unknown, supersededReason
		}
	}
	return true
}

func (w *WatchStatus) orderedTasks(matches func(*WatchTask) bool) []string {
	var keys []string
	for key, task := range w.Tasks {
		if matches(task) {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b string) int {
		at, _ := time.Parse(time.RFC3339Nano, w.Tasks[a].Completion.CompletedAt)
		bt, _ := time.Parse(time.RFC3339Nano, w.Tasks[b].Completion.CompletedAt)
		return cmp.Or(at.Compare(bt), strings.Compare(a, b))
	})
	return keys
}

func (s Store) reserveModelCall(ctx context.Context, w *WatchStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.ModelCalls >= w.MaxCalls {
		return errWatchModelBudget
	}
	w.ModelCalls++
	return s.saveWatch(w)
}

func (w *WatchTask) source() SourceVersion {
	c := w.Completion
	return SourceVersion{TaskID: c.TaskID, Run: c.Run, Revision: c.Revision, GrantEpoch: c.GrantEpoch, FirstEventSeq: c.FirstEventSeq}
}

func (w *WatchTask) isIncident() bool {
	return w.Completion.Stage == "failed" || w.Completion.Stage == "verification_failed"
}
