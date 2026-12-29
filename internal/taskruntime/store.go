package taskruntime

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"teda/internal/budget"
	"teda/internal/codingsop"
	"teda/internal/filelock"
	"teda/internal/roleprompt"
	"teda/internal/runmodel"
)

// SchemaVersion 是状态文件的存储版本。版本不符一律拒绝恢复，不静默清空。
const SchemaVersion = 1

// ErrStateVersion identifies a persisted state version the runtime cannot open.
var ErrStateVersion = errors.New("incompatible task state schema version")

const (
	stateFile = "state.json"
	lockFile  = "lock"
)

// Stage 是任务的封闭阶段。Active 阶段占用唯一活跃 run 名额；Terminal 阶段允许 Retry。
type Stage string

const (
	StageStarting         Stage = "starting"
	StageRunning          Stage = "running"
	StageCancelRequested  Stage = "cancel_requested"
	StagePauseRequested   Stage = "pause_requested"
	StagePaused           Stage = "paused" // 不占活跃名额；重启后保持可读，只有 Resume 才再派发
	StageFreezing         Stage = "freezing"
	StageVerifying        Stage = "verifying"
	StagePendingReview    Stage = "pending_review" // 既有机器检查通过但补充要求暂缺声明式断言；不占活跃名额，重启保持可读
	StageReconciling      Stage = "reconciling"
	StageSucceeded        Stage = "succeeded"
	StageFailed           Stage = "failed"
	StageVerificationFail Stage = "verification_failed"
	StageCanceled         Stage = "canceled"
)

// Known 报告阶段是否属于封闭集合。
func (s Stage) Known() bool {
	switch s {
	case StageStarting, StageRunning, StageCancelRequested, StagePauseRequested, StagePaused, StageFreezing, StageVerifying, StagePendingReview, StageReconciling,
		StageSucceeded, StageFailed, StageVerificationFail, StageCanceled:
		return true
	}
	return false
}

// Active 报告阶段是否仍占用活跃 run 名额。
func (s Stage) Active() bool {
	return s.Known() && !s.Terminal()
}

// Terminal 报告阶段是否已结束。
func (s Stage) Terminal() bool {
	switch s {
	case StageSucceeded, StageFailed, StageVerificationFail, StageCanceled:
		return true
	}
	return false
}

// FailureKind 区分运行失败与验收失败等原因。
type FailureKind string

const (
	FailurePrepareError             FailureKind = "prepare_error"
	FailureRunError                 FailureKind = "run_error"
	FailureRunFailed                FailureKind = "run_failed"
	FailureRunStopped               FailureKind = "run_stopped"
	FailureDeadline                 FailureKind = "deadline_exceeded"
	FailureInterrupted              FailureKind = "interrupted_by_restart"
	FailurePromptSnapshot           FailureKind = "coding_prompt_snapshot_unavailable"
	FailureStopUnconfirmed          FailureKind = "stop_unconfirmed"
	FailureEventBudget              FailureKind = "event_budget_exhausted"
	FailureStaleOutcome             FailureKind = "stale_outcome"
	FailureRequirementMissing       FailureKind = "confirmed_requirement_missing"
	FailureRecallChanged            FailureKind = "recall_changed"
	FailureRequiredCheckSkipped     FailureKind = "required_check_skipped"
	FailureFreezeError              FailureKind = "freeze_error"
	FailureCheckError               FailureKind = "check_error"
	FailureVerificationInconclusive FailureKind = "verification_inconclusive"
	FailureVerificationRejected     FailureKind = "verification_rejected"
	FailureCheckpointError          FailureKind = "checkpoint_error"
	FailureUnsupported              FailureKind = "capability_unavailable"
	FailureSOPDenied                FailureKind = "sop_denied"
	FailureSOPBlocked               FailureKind = "sop_blocked"
	FailureNoChangeNeeded           FailureKind = "no_change_needed"
	FailureBudgetTimeLimit          FailureKind = "budget_time_limit"
	FailureHumanReviewRejected      FailureKind = "human_review_rejected"
	FailureStorageError             FailureKind = "storage_unavailable"
)

// Failure 是终态失败原因，绑定产生它的 run。
type Failure struct {
	Kind   FailureKind    `json:"kind"`
	Reason string         `json:"reason"`
	Run    runmodel.RunID `json:"run"`
	At     time.Time      `json:"at"`
}

// 运行时自身的事件种类；执行器事件沿用 runmodel.EventKind 原值。
const (
	EventStageChanged         = "stage_changed"
	EventFailed               = "failed"
	EventPermissionRequested  = "permission_requested"
	EventPermissionResolved   = "permission_resolved"
	EventRecovered            = "recovered"
	EventSOPStep              = "sop_step"
	EventBudgetPolicyUpdated  = "budget_policy_updated"
	EventBudgetAlert          = "budget_alert"
	EventBudgetResolved       = "budget_resolved"
	EventSteerStaged          = "steer_staged"
	EventSteerEdited          = "steer_edited"
	EventSteerCanceled        = "steer_canceled"
	EventSteerApplied         = "steer_applied"
	EventSteerInterrupted     = "steer_interrupted"
	EventSteerReviewRequested = "steer_review_requested"
	EventSteerReviewResolved  = "steer_review_resolved"
)

// CodingSOPSummary 记录编码套件 DAG 的运行进度、绑定摘要与三项独立验收结果。
type CodingSOPSummary struct {
	ReleaseRef     string                            `json:"release_ref"`
	GoalID         string                            `json:"goal_id,omitempty"`
	GoalRevision   string                            `json:"goal_revision"`
	Status         codingsop.RunStatus               `json:"status"`
	Summary        string                            `json:"summary,omitempty"`
	PlanDigest     string                            `json:"plan_digest,omitempty"`
	GrantID        string                            `json:"grant_id,omitempty"`
	SnapshotDigest string                            `json:"snapshot_digest,omitempty"`
	PatchDigest    string                            `json:"patch_digest,omitempty"`
	ChangedPaths   []string                          `json:"changed_paths,omitempty"`
	Nodes          []codingsop.NodeTrace             `json:"nodes,omitempty"`
	Checks         map[string]*codingsop.CheckReport `json:"checks,omitempty"`
	Deliverable    bool                              `json:"deliverable"`
	AutoMerged     bool                              `json:"auto_merged"`
}

type taskRecord struct {
	ID       string            `json:"id"`
	Revision uint64            `json:"revision"`
	Stage    Stage             `json:"stage"`
	Spec     runmodel.TaskSpec `json:"spec"`
	GoalID   string            `json:"goal_id,omitempty"`
	// Ledger 是本任务唯一的用量账本：按运行与阶段记录 Attempt、未知证据与墙钟区间。
	// 预算参考额只做核算记录，不产生扣款，也不限制执行。
	Ledger          *budget.Ledger               `json:"ledger,omitempty"`
	GrantEpoch      uint64                       `json:"grant_epoch"`
	Attempts        int                          `json:"attempts"`
	CreatedAt       time.Time                    `json:"created_at"`
	UpdatedAt       time.Time                    `json:"updated_at"`
	Active          *runRecord                   `json:"active,omitempty"`
	LastRun         *runRecord                   `json:"last_run,omitempty"`
	Pending         []pendingRecord              `json:"pending,omitempty"`
	Candidate       *runmodel.Candidate          `json:"candidate,omitempty"`
	Verification    *runmodel.VerificationResult `json:"verification,omitempty"`
	CodingSOP       *CodingSOPSummary            `json:"coding_sop,omitempty"`
	Failure         *Failure                     `json:"failure,omitempty"`
	Events          []eventRecord                `json:"events"`
	EventArchive    *eventArchiveSummary         `json:"event_archive,omitempty"`
	UsedPermissions []string                     `json:"used_permissions,omitempty"`
	UsageSeen       []string                     `json:"usage_seen,omitempty"`
	UsageReceipts   map[string]string            `json:"usage_receipts,omitempty"`
	// Checkpoint 是最近一次暂停冻结的检查点；Resume 以它新建 run，paused 以外阶段仅作证据。
	Checkpoint *runmodel.Checkpoint `json:"checkpoint,omitempty"`
	// Budget 保存任务的 opt-in 参考费用/时间策略、待处理提醒与审计历史，默认 nil 不施加任何额外限制。
	Budget *budgetState `json:"budget,omitempty"`
	// Steer 保存任务运行中/暂停期的补充要求与执行档位调整记录及重规划保留证据。
	Steer *steerState `json:"steer,omitempty"`
	// AcceptanceReview 绑定当前/最近一次冻结候选的待人工复核或补断言复验记录。
	AcceptanceReview *runmodel.SteerAcceptanceReview `json:"acceptance_review,omitempty"`
	// CandidateContentDigest 是冻结候选目录的防篡改内容摘要，仅用于内核内部核验。
	CandidateContentDigest string `json:"candidate_content_digest,omitempty"`
	// LastActivity 记录最近一次可信可见执行活动（绑定 run/epoch，不含命令或原文）。
	LastActivity *ActivityView `json:"last_activity,omitempty"`
}

type runRecord struct {
	Spec           runmodel.RunSpec         `json:"spec"`
	Identity       runmodel.RunIdentity     `json:"identity"`
	Started        time.Time                `json:"started"`
	Prepared       bool                     `json:"prepared"`
	TaskDir        string                   `json:"task_dir,omitempty"`
	Subagents      []runmodel.SubagentState `json:"subagents,omitempty"`
	DispatchStatus runmodel.DispatchStatus  `json:"dispatch_status,omitempty"`

	CheckpointInputs []string                  `json:"checkpoint_inputs,omitempty"`
	Recovery         *RecoveryContext          `json:"recovery_context,omitempty"`
	CodingPrompts    *roleprompt.CodingBinding `json:"coding_prompts,omitempty"`
	RetryExperience  *RetryExperienceReport    `json:"retry_experience,omitempty"`
}

type pendingRecord struct {
	Request  runmodel.PermissionRequest   `json:"request"`
	Decision *runmodel.PermissionDecision `json:"decision,omitempty"`
	Reason   string                       `json:"reason,omitempty"`
	At       time.Time                    `json:"at"`
}

type eventRecord EventView

type commandRecord struct {
	Op         string `json:"op"`
	ArgsDigest string `json:"args_digest"`
	Task       string `json:"task"`
	Revision   uint64 `json:"revision"`
}

type persisted struct {
	SchemaVersion int                          `json:"schema_version"`
	NextSeq       uint64                       `json:"next_seq"`
	ActiveTask    string                       `json:"active_task,omitempty"`
	Tasks         map[string]*taskRecord       `json:"tasks"`
	Commands      map[string]*commandRecord    `json:"commands"`
	ReviewedPlans map[string]reviewedPlanClaim `json:"reviewed_plans,omitempty"`
}

var (
	idPattern    = regexp.MustCompile(`^(t|r)-[0-9a-f]{16}$`)
	commandChars = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

func newID(prefix string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("taskruntime: generate id: %w", err)
	}
	return prefix + "-" + hex.EncodeToString(b[:]), nil
}

func argsDigest(parts ...any) string {
	h := sha256.New()
	for _, p := range parts {
		b, err := json.Marshal(p)
		if err != nil {
			panic("taskruntime: marshal digest part: " + err.Error())
		}
		h.Write(b)
		var ln [8]byte
		n := len(b)
		for i := 0; i < 8; i++ {
			ln[i] = byte(n >> (8 * i))
		}
		h.Write(ln[:])
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func freshState() *persisted {
	return &persisted{SchemaVersion: SchemaVersion, NextSeq: 1, Tasks: map[string]*taskRecord{}, Commands: map[string]*commandRecord{}}
}

// cloneState 深拷贝当前状态，使写失败时内存状态与磁盘都保持旧值（失败不发副作用）。
func cloneState(st *persisted) (*persisted, error) {
	b, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	var c persisted
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	return &c, nil
}

// CheckPersistedState validates existing state without creating files or acquiring a runtime lease.
func CheckPersistedState(dir string) error {
	_, _, _, err := loadState(dir, math.MaxInt64-1)
	return err
}

// loadState 读取状态文件。不存在时返回全新状态；损坏或版本不符返回 ErrCorrupt。
// 当文件大小超过 maxBytes 时仍按其实际大小尝试解析与结构校验，标记 oversized=true，
// 交由 New 在持有目录锁期间判定是否属于可迁移旧版内联流式记录；若非可迁移旧记录则无副作用拒绝。
func loadState(dir string, maxBytes int64) (*persisted, bool, bool, error) {
	p := filepath.Join(dir, stateFile)
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return freshState(), true, false, nil
	}
	if err != nil {
		return nil, false, false, wrapStorageErr("stat state", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, false, false, fmt.Errorf("%w: state file is not a regular file", ErrCorrupt)
	}
	oversized := fi.Size() > maxBytes
	limit := maxBytes
	if oversized {
		limit = fi.Size()
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, false, false, wrapStorageErr("open state", err)
	}
	defer f.Close()
	st, err := decodeState(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false, false, err
	}
	return st, false, oversized, nil
}

// decodeState 沿用同一套 JSON、格式版本与结构校验解码已读取的状态。
// 损坏状态中的异常结构不得让调用方 panic，统一折叠为 ErrCorrupt。
func decodeState(r io.Reader) (st *persisted, err error) {
	defer func() {
		if recover() != nil {
			st, err = nil, fmt.Errorf("%w: invalid state structure", ErrCorrupt)
		}
	}()
	var parsed persisted
	dec := json.NewDecoder(r)
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%w: trailing data", ErrCorrupt)
	}
	if parsed.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%w: %w %d, want %d", ErrCorrupt, ErrStateVersion, parsed.SchemaVersion, SchemaVersion)
	}
	if err := validateState(&parsed); err != nil {
		return nil, err
	}
	return &parsed, nil
}

func validateState(st *persisted) error {
	if st.NextSeq < 1 || st.Tasks == nil || st.Commands == nil {
		return fmt.Errorf("%w: missing tables", ErrCorrupt)
	}
	if st.ActiveTask != "" {
		t := st.Tasks[st.ActiveTask]
		if t == nil || !t.Stage.Active() || t.Active == nil {
			return fmt.Errorf("%w: active task %q inconsistent", ErrCorrupt, st.ActiveTask)
		}
	}
	for id, t := range st.Tasks {
		if t == nil {
			return fmt.Errorf("%w: task %q missing", ErrCorrupt, id)
		}
		if t.ID != id || !idPattern.MatchString(id) || !t.Stage.Known() {
			return fmt.Errorf("%w: task %q invalid", ErrCorrupt, id)
		}
		var last uint64
		for _, e := range t.Events {
			if e.Seq <= last || e.Seq >= st.NextSeq {
				return fmt.Errorf("%w: task %q event seq out of order", ErrCorrupt, id)
			}
			last = e.Seq
		}
		if t.EventArchive != nil {
			if t.EventArchive.PrunedBytes < 0 || t.EventArchive.PrunedBeforeSeq >= st.NextSeq {
				return fmt.Errorf("%w: task %q event archive summary invalid", ErrCorrupt, id)
			}
		}
		if t.Active != nil && t.Active.Spec.Task != runmodel.TaskID(id) {
			return fmt.Errorf("%w: task %q active run mismatch", ErrCorrupt, id)
		}
		if t.GoalID == "" {
			t.GoalID = goalIDForSpec(t.Spec, id)
		}
		if !validGoalID(t.GoalID) {
			return fmt.Errorf("%w: task %q goal id invalid", ErrCorrupt, id)
		}
		if t.Ledger != nil {
			for _, a := range t.Ledger.Attempts() {
				if a.GoalID != t.GoalID || !idPattern.MatchString(a.RunID) {
					return fmt.Errorf("%w: task %q usage attempt %q not bound to its goal or run", ErrCorrupt, id, a.ID)
				}
			}
		}
		// paused 必须持有检查点、不占活跃名额且保留上一 run；检查点在其他阶段仅作证据。
		if t.Stage == StagePaused && (t.Checkpoint == nil || t.Active != nil || t.LastRun == nil) {
			return fmt.Errorf("%w: task %q paused state inconsistent", ErrCorrupt, id)
		}
		// pending_review 必须持有冻结候选、机器验收结果、绑定复核记录且不占活跃名额。
		if t.Stage == StagePendingReview && (t.Candidate == nil || t.Verification == nil || t.Active != nil || t.LastRun == nil || t.AcceptanceReview == nil || t.AcceptanceReview.Status != runmodel.SteerReviewPending) {
			return fmt.Errorf("%w: task %q pending_review state inconsistent", ErrCorrupt, id)
		}
		if err := runmodel.ValidateSteerAcceptanceReview(t.AcceptanceReview); err != nil {
			return fmt.Errorf("%w: task %q invalid acceptance_review: %v", ErrCorrupt, id, err)
		}
		// 活跃 run 若从检查点继续，必须逐字段等于任务记录里的检查点，且基线就是该检查点的原基线。
		if t.Active != nil && t.Active.Spec.Checkpoint.ID != "" && (t.Checkpoint == nil || t.Active.Spec.Checkpoint != *t.Checkpoint || t.Active.Spec.Baseline != t.Checkpoint.Baseline) {
			return fmt.Errorf("%w: task %q active run checkpoint not bound to task record", ErrCorrupt, id)
		}
		if err := validateBudgetState(id, t); err != nil {
			return err
		}
		if err := validateSteerState(id, t); err != nil {
			return err
		}
		if err := validateRunSubagents(id, t.GoalID, t.Active); err != nil {
			return err
		}
		if err := validateRunSubagents(id, t.GoalID, t.LastRun); err != nil {
			return err
		}
	}
	return nil
}

func applyPruneVictimsToState(st *persisted, victims []eventPruneVictim) {
	for _, v := range victims {
		vt := st.Tasks[v.taskID]
		if vt == nil {
			continue
		}
		if vt.EventArchive == nil {
			vt.EventArchive = &eventArchiveSummary{}
		}
		vt.EventArchive.PrunedEvents += v.count
		vt.EventArchive.PrunedBytes += v.size
		if v.maxSeq > vt.EventArchive.PrunedBeforeSeq {
			vt.EventArchive.PrunedBeforeSeq = v.maxSeq
		}
	}
}

func (rt *Runtime) takePendingPruneLocked() []eventPruneVictim {
	if len(rt.pendingPrune) == 0 {
		return nil
	}
	victims := rt.pendingPrune
	rt.pendingPrune = nil
	return victims
}

func (rt *Runtime) writeStateBytes(b []byte) error {
	tmp := filepath.Join(rt.dir, stateFile+".tmp")
	if fi, err := os.Lstat(tmp); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: temp state file is a symlink", ErrCorrupt)
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return wrapStorageErr("write state", err)
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return wrapStorageErr("write state", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return wrapStorageErr("sync state", err)
	}
	if err := f.Close(); err != nil {
		return wrapStorageErr("close state", err)
	}
	if err := os.Rename(tmp, filepath.Join(rt.dir, stateFile)); err != nil {
		return wrapStorageErr("rename state", err)
	}
	if err := filelock.SyncDir(rt.dir); err != nil {
		return wrapStorageErr("sync state dir", err)
	}
	return nil
}

// migrateLegacyOnStartup 在启动阶段完成两类旧记录收敛：
//  1. 旧版 state.json 因历史内联流式事件已超过 MaxStateBytes：先做零写盘干跑，确认迁出后能落回限额再落盘；
//     否则无副作用拒绝（ErrCorrupt），绝不破坏用户原始数据。
//  2. 上一次迁移已把部分或全部分段写入 events/ 但尚未提交 state.json 即崩溃：幂等核对内容、补写缺口段、
//     同步提交归档摘要（若分段总量超过 MaxStateBytes）并原子提交 state.json。
func (rt *Runtime) migrateLegacyOnStartup(oversized bool) error {
	var victims []eventPruneVictim
	rt.mu.Lock()
	hasDup := rt.eventLog != nil && rt.eventLog.hasMigrationDuplicates()
	if !oversized && !hasDup {
		rt.mu.Unlock()
		return nil
	}
	if rt.eventLog == nil {
		rt.mu.Unlock()
		if oversized {
			return fmt.Errorf("%w: state file exceeds limit %d", ErrCorrupt, rt.cfg.MaxStateBytes)
		}
		return nil
	}
	next, err := cloneState(rt.st)
	if err != nil {
		rt.mu.Unlock()
		return err
	}
	plans, err := rt.eventLog.planLegacyMigrationLocked(next)
	if err != nil {
		rt.mu.Unlock()
		return err
	}
	if oversized {
		if len(plans) == 0 {
			rt.mu.Unlock()
			return fmt.Errorf("%w: state file exceeds limit %d and has no migratable legacy stream events", ErrCorrupt, rt.cfg.MaxStateBytes)
		}
		// 零写盘干跑：如果剥离全部可迁移旧流式事件后仍超 MaxStateBytes，直接拒绝且不写任何段文件。
		preview, err := cloneState(next)
		if err != nil {
			rt.mu.Unlock()
			return err
		}
		for _, p := range plans {
			if pt := preview.Tasks[p.taskID]; pt != nil {
				pt.Events = p.kept
			}
		}
		preview.SchemaVersion = SchemaVersion
		pb, err := json.Marshal(preview)
		if err != nil {
			rt.mu.Unlock()
			return fmt.Errorf("taskruntime: encode state: %w", err)
		}
		if len(pb) > rt.cfg.MaxStateBytes {
			rt.mu.Unlock()
			return fmt.Errorf("%w: state file %d bytes after legacy migration still exceeds limit %d", ErrCorrupt, len(pb), rt.cfg.MaxStateBytes)
		}
	}
	if len(plans) == 0 {
		rt.mu.Unlock()
		return nil
	}
	rb, err := rt.eventLog.applyLegacyMigrationPlansLocked(next, plans)
	if err != nil {
		rt.mu.Unlock()
		return err
	}
	if rt.eventLog.totalBytes > rt.eventLog.maxBytes {
		victims = rt.eventLog.selectPruneVictimsLocked(next.ActiveTask)
		applyPruneVictimsToState(next, victims)
	}
	if err := validateState(next); err != nil {
		rb.revert()
		rt.mu.Unlock()
		return err
	}
	next.SchemaVersion = SchemaVersion
	b, err := json.Marshal(next)
	if err != nil {
		rb.revert()
		rt.mu.Unlock()
		return fmt.Errorf("taskruntime: encode state: %w", err)
	}
	if len(b) > rt.cfg.MaxStateBytes {
		rb.revert()
		rt.mu.Unlock()
		if oversized {
			return fmt.Errorf("%w: state file %d bytes exceeds limit %d", ErrCorrupt, len(b), rt.cfg.MaxStateBytes)
		}
		return fmt.Errorf("%w: state %d bytes exceeds limit %d", ErrLimit, len(b), rt.cfg.MaxStateBytes)
	}
	if err := rt.writeStateBytes(b); err != nil {
		rb.revert()
		rt.mu.Unlock()
		return err
	}
	rt.st = next
	rt.eventLog.detachVictimsLocked(victims)
	hardLimit := rt.eventLog.maxBytes + rt.eventLog.segTargetBytes + rt.eventLog.maxLineBytes
	tooLarge := rt.eventLog.totalBytes > hardLimit && rt.eventLog.totalBytes > rt.eventLog.maxBytes*2
	totalAfter := rt.eventLog.totalBytes
	maxBytes := rt.eventLog.maxBytes
	rt.mu.Unlock()
	rt.eventLog.removeVictimsFiles(victims)
	if tooLarge {
		return fmt.Errorf("%w: event log %d bytes exceeds capacity limit %d", ErrCorrupt, totalAfter, maxBytes)
	}
	return nil
}

// persist 以同目录临时文件 + Sync + Rename + 目录 Sync 原子替换状态文件。任何失败都返回错误。
func (rt *Runtime) persist(st *persisted) error {
	if rt.eventLog != nil {
		if err := rt.eventLog.syncDirty(); err != nil {
			return err
		}
	}
	st.SchemaVersion = SchemaVersion
	b, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("taskruntime: encode state: %w", err)
	}
	var (
		rb      *legacyMigrationRollback
		victims []eventPruneVictim
	)
	if len(b) > rt.cfg.MaxStateBytes && rt.eventLog != nil {
		plans, perr := rt.eventLog.planLegacyMigrationLocked(st)
		if perr != nil {
			return perr
		}
		if len(plans) > 0 {
			rb, err = rt.eventLog.applyLegacyMigrationPlansLocked(st, plans)
			if err != nil {
				return err
			}
			if rt.eventLog.totalBytes > rt.eventLog.maxBytes {
				victims = rt.eventLog.selectPruneVictimsLocked(st.ActiveTask)
				applyPruneVictimsToState(st, victims)
			}
			b, err = json.Marshal(st)
			if err != nil {
				rb.revert()
				return fmt.Errorf("taskruntime: encode state: %w", err)
			}
		}
	}
	if len(b) > rt.cfg.MaxStateBytes {
		rb.revert()
		return fmt.Errorf("%w: state %d bytes exceeds limit %d", ErrLimit, len(b), rt.cfg.MaxStateBytes)
	}
	if err := rt.writeStateBytes(b); err != nil {
		rb.revert()
		return err
	}
	if len(victims) > 0 && rt.eventLog != nil {
		rt.eventLog.detachVictimsLocked(victims)
		rt.pendingPrune = append(rt.pendingPrune, victims...)
	}
	return nil
}

// mutate 在锁内克隆、修改并持久化状态；持久化失败时内存状态不变。
// 回调内请求的唤醒只在落盘提交成功后发出；任何失败都丢弃，等待者继续阻塞而不是读到未提交的决定。
func (rt *Runtime) mutate(fn func(st *persisted) error) error {
	rt.mu.Lock()
	if rt.closing {
		rt.mu.Unlock()
		return ErrClosed
	}
	next, err := cloneState(rt.st)
	if err != nil {
		rt.mu.Unlock()
		return err
	}
	if err := fn(next); err != nil {
		rt.wakeQueue = rt.wakeQueue[:0]
		rt.mu.Unlock()
		return err
	}
	if err := validateState(next); err != nil {
		rt.wakeQueue = rt.wakeQueue[:0]
		rt.mu.Unlock()
		return err
	}
	if err := rt.persist(next); err != nil {
		rt.wakeQueue = rt.wakeQueue[:0]
		rt.mu.Unlock()
		return err
	}
	var newlyTerminal []TaskView
	for id, t := range next.Tasks {
		if t == nil || !t.Stage.Terminal() {
			continue
		}
		prev := rt.st.Tasks[id]
		if prev == nil || !prev.Stage.Terminal() {
			newlyTerminal = append(newlyTerminal, toView(t, rt.now()))
		}
	}
	rt.st = next
	if rt.storageFault != nil && rt.storageFaultTask != "" {
		if t := next.Tasks[rt.storageFaultTask]; t == nil || t.Active == nil {
			rt.clearStorageFaultLocked(rt.storageFaultTask)
		}
	}
	victims := rt.takePendingPruneLocked()
	rt.flushWake()
	rt.mu.Unlock()
	if rt.eventLog != nil {
		rt.eventLog.removeVictimsFiles(victims)
	}
	rt.notifyTerminal(newlyTerminal)
	return nil
}

// flushWake 假定调用方已持有 rt.mu 且新状态已提交。
func (rt *Runtime) flushWake() {
	for _, key := range rt.wakeQueue {
		rt.wake(key)
	}
	rt.wakeQueue = rt.wakeQueue[:0]
}

func (st *persisted) nextSeq() uint64 {
	s := st.NextSeq
	st.NextSeq++
	return s
}

// taskEventTotalLocked 返回任务历史累计事件总数（必要事件 + 分段日志事件 + 已归档淘汰事件），
// 用于在用户显式配置 EventBudget > 0 时准确执行事件次数上限策略。
func (rt *Runtime) taskEventTotalLocked(t *taskRecord) uint64 {
	total := uint64(len(t.Events))
	if t.EventArchive != nil {
		total += t.EventArchive.PrunedEvents
	}
	if rt.eventLog != nil {
		total += rt.eventLog.taskEventCount(t.ID)
	}
	return total
}

func (rt *Runtime) checkExplicitEventBudgetLocked(t *taskRecord) error {
	if rt.cfg.EventBudget > 0 && rt.taskEventTotalLocked(t) >= uint64(rt.cfg.EventBudget) {
		return fmt.Errorf("%w: event budget %d exhausted for task %s", ErrLimit, rt.cfg.EventBudget, t.ID)
	}
	return nil
}

// appendEvent 追加运行时关键事件；运行时事件不受执行器显式事件预算限制，否则预算耗尽后无法持久化终态。
func (rt *Runtime) appendEvent(st *persisted, t *taskRecord, run runmodel.RunID, epoch uint64, kind, text string, actions ...LifecycleAction) error {
	if isExecutorStreamEvent(kind) {
		return rt.appendExecutorEvent(st, t, run, epoch, kind, text)
	}
	var action LifecycleAction
	if len(actions) != 0 {
		action = actions[0]
	}
	t.Events = append(t.Events, eventRecord{Seq: st.nextSeq(), Run: run, Epoch: epoch, Kind: kind, Text: truncate(text, rt.cfg.MaxEventText), At: rt.now(), Lifecycle: newLifecycleMetadata(t, kind, action)})
	return nil
}

// appendExecutorEvent 在用户显式配置 EventBudget > 0 时受事件次数预算约束，默认 EventBudget == 0 不设次数上限。
func (rt *Runtime) appendExecutorEvent(st *persisted, t *taskRecord, run runmodel.RunID, epoch uint64, kind, text string) error {
	if err := rt.checkExplicitEventBudgetLocked(t); err != nil {
		return err
	}
	t.Events = append(t.Events, eventRecord{Seq: st.nextSeq(), Run: run, Epoch: epoch, Kind: kind, Text: truncate(text, rt.cfg.MaxEventText), At: rt.now(), Lifecycle: newLifecycleMetadata(t, kind, "")})
	return nil
}

// emitExecutorEvent 持久化执行器进度事件：
//   - EventRunStarted 作为运行启动证据写入 state.json（同时遵守显式 EventBudget）。
//   - 高频流式事件（assistant_text/command_started/command_finished/native_subagent）紧凑增量追加到
//     分段事件日志，避免每次事件全量重写 state.json 或撑爆内存，并在触及 MaxStateBytes 时滚动归档淘汰
//     最老已封存旧段，保留全部必要事件与单调序号。
func (rt *Runtime) emitExecutorEvent(o *runObserver, ev runmodel.ProgressEvent, text string) error {
	if !isExecutorStreamEvent(string(ev.Kind)) {
		return rt.mutate(func(st *persisted) error {
			if rt.storageFault != nil {
				return rt.storageFault
			}
			t := st.Tasks[o.taskID]
			if t == nil || t.Active == nil || t.Active.Spec.Run != o.run {
				return fmt.Errorf("%w: run %s is no longer active", ErrStage, o.run)
			}
			if ev.Dispatch != nil {
				if t.Stage == StageReconciling {
					return fmt.Errorf("%w: delegation must be reconciled against its original execution record", ErrStage)
				}
				if t.Active.Identity.Dispatch != ev.Dispatch.ID || t.Active.Spec.GrantEpoch != o.epoch {
					return fmt.Errorf("%w: dispatch event does not match active delegation", ErrRevision)
				}
				prior := t.Active.DispatchStatus
				if prior == ev.Dispatch.Status {
					return nil
				}
				if prior != "" && (prior != runmodel.DispatchAccepted || ev.Dispatch.Status == runmodel.DispatchAccepted) {
					return fmt.Errorf("%w: dispatch result is already settled", ErrStage)
				}
			}
			now := rt.now()
			touchBudgetProgress(t, now)
			t.LastActivity = &ActivityView{
				Kind:       string(ev.Kind),
				Run:        string(o.run),
				GrantEpoch: o.epoch,
				Phase:      o.phase,
				At:         now,
			}
			if o.w != nil {
				o.w.recordStreamActivity(string(ev.Kind), o.run, o.epoch, o.phase, now)
			}
			if err := rt.appendExecutorEvent(st, t, o.run, o.epoch, string(ev.Kind), text); err != nil {
				return err
			}
			rec := &t.Events[len(t.Events)-1]
			rec.Command, rec.Tool = ev.Command, ev.Tool
			if ev.Dispatch != nil {
				receipt := *ev.Dispatch
				rec.Dispatch = &receipt
				if rec.Lifecycle != nil {
					rec.Lifecycle.Reason = lifecycleDispatchReason(receipt.Status)
				}
				rec.Command = t.Active.Spec.Command
				t.Active.DispatchStatus = receipt.Status
				markRecoveryUsed(t.Active, receipt)
			}
			return nil
		})
	}

	var (
		victims []eventPruneVictim
		retErr  error
	)
	rt.mu.Lock()
	if rt.closing {
		rt.mu.Unlock()
		return ErrClosed
	}
	if rt.storageFault != nil {
		err := rt.storageFault
		rt.mu.Unlock()
		return err
	}
	t := rt.st.Tasks[o.taskID]
	if t == nil || t.Active == nil || t.Active.Spec.Run != o.run {
		rt.mu.Unlock()
		return fmt.Errorf("%w: run %s is no longer active", ErrStage, o.run)
	}
	if err := rt.checkExplicitEventBudgetLocked(t); err != nil {
		rt.mu.Unlock()
		return err
	}

	now := rt.now()
	act := &ActivityView{
		Kind:       string(ev.Kind),
		Run:        string(o.run),
		GrantEpoch: o.epoch,
		Phase:      o.phase,
		At:         now,
	}
	seq := rt.st.NextSeq
	rec := eventRecord{
		Seq:     seq,
		Run:     o.run,
		Epoch:   o.epoch,
		Kind:    string(ev.Kind),
		Text:    truncate(text, rt.cfg.MaxEventText),
		At:      now,
		Command: ev.Command,
		Tool:    ev.Tool,
	}

	if ev.Kind == runmodel.EventNativeSubagent && ev.Subagent != nil {
		if o.epoch != t.Active.Spec.GrantEpoch {
			rt.mu.Unlock()
			return fmt.Errorf("%w: subagent event epoch %d mismatches active run epoch %d", ErrRevision, o.epoch, t.Active.Spec.GrantEpoch)
		}
		next, err := cloneState(rt.st)
		if err != nil {
			rt.mu.Unlock()
			return err
		}
		nt := next.Tasks[o.taskID]
		if err := upsertRunSubagentLocked(nt, nt.Active, *ev.Subagent); err != nil {
			rt.mu.Unlock()
			return err
		}
		touchBudgetProgress(nt, now)
		nt.LastActivity = act
		next.NextSeq = seq + 1
		if err := validateState(next); err != nil {
			rt.mu.Unlock()
			return err
		}
		needPrune, err := rt.eventLog.append(o.taskID, rec)
		if err != nil {
			rt.mu.Unlock()
			return err
		}
		if err := rt.persist(next); err != nil {
			// 单条事件已落分段日志，推进内存 NextSeq 防止后续序号复用。
			rt.st.NextSeq = seq + 1
			rt.mu.Unlock()
			return err
		}
		rt.st = next
		if o.w != nil {
			o.w.recordStreamActivity(string(ev.Kind), o.run, o.epoch, o.phase, now)
		}
		if needPrune {
			victims, retErr = rt.preparePruneLocked()
		}
		victims = append(victims, rt.takePendingPruneLocked()...)
		rt.mu.Unlock()
		rt.eventLog.removeVictimsFiles(victims)
		return retErr
	}

	needPrune, err := rt.eventLog.append(o.taskID, rec)
	if err != nil {
		rt.mu.Unlock()
		return err
	}
	rt.st.NextSeq = seq + 1
	touchBudgetProgress(t, now)
	t.LastActivity = act
	if o.w != nil {
		o.w.recordStreamActivity(string(ev.Kind), o.run, o.epoch, o.phase, now)
	}
	if needPrune {
		victims, retErr = rt.preparePruneLocked()
	}
	rt.mu.Unlock()
	rt.eventLog.removeVictimsFiles(victims)
	return retErr
}

// preparePruneLocked 先将待淘汰旧段的归档摘要原子写入 state.json，再从内存索引摘除旧段，
// 由调用方释放 Runtime.mu 后持 pruneMu 写锁物理删文件。调用方须已持有 Runtime.mu。
func (rt *Runtime) preparePruneLocked() ([]eventPruneVictim, error) {
	if rt.eventLog == nil {
		return nil, nil
	}
	victims := rt.eventLog.selectPruneVictimsLocked(rt.st.ActiveTask)
	if len(victims) == 0 {
		return nil, nil
	}
	next, err := cloneState(rt.st)
	if err != nil {
		return nil, err
	}
	applyPruneVictimsToState(next, victims)
	if err := validateState(next); err != nil {
		return nil, err
	}
	if err := rt.persist(next); err != nil {
		return nil, err
	}
	rt.st = next
	rt.eventLog.detachVictimsLocked(victims)
	victims = append(victims, rt.takePendingPruneLocked()...)
	return victims, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 3 {
		return s[:n]
	}
	return s[:n-3] + "..."
}

// resolvePending 把 run 结束或撤权后仍未回复的权限请求标记为已解除，并唤醒等待者。
func (rt *Runtime) resolvePending(t *taskRecord, run runmodel.RunID, epoch uint64, reason string) {
	for i := range t.Pending {
		p := &t.Pending[i]
		if p.Decision != nil || p.Reason != "" {
			continue
		}
		if p.Request.Run != run || p.Request.GrantEpoch != epoch {
			continue
		}
		p.Reason = reason
		rt.queueWake(string(p.Request.Command))
	}
}

// maxPermissionHistory 是每 task 保留的权限请求记录上限（含已解除），避免长会话把状态文件无界撑大。
const maxPermissionHistory = 256

// openPermissions 统计仍未决的请求数与记录总数；MaxPending 只约束未决数，已解除的记录仅作审计。
func openPermissions(t *taskRecord) (open, total int) {
	for i := range t.Pending {
		if t.Pending[i].Decision == nil && t.Pending[i].Reason == "" {
			open++
		}
	}
	return open, len(t.Pending)
}

// queueWake 登记一个待提交后发出的唤醒；假定调用方已持有 rt.mu。
func (rt *Runtime) queueWake(key string) {
	for _, k := range rt.wakeQueue {
		if k == key {
			return
		}
	}
	rt.wakeQueue = append(rt.wakeQueue, key)
}

// dirPermPrivate 报告目录权限是否只对属主开放。Windows 的 mode 位不代表 ACL（目录恒显示 0777），
// 按位判断会让目标平台永远 ErrInvalid，因此只做真实目录与符号链接校验；ACL 校验尚未实现也未实测。
func dirPermPrivate(fi os.FileInfo) bool {
	if runtime.GOOS == "windows" {
		return true
	}
	return fi.Mode().Perm()&0o077 == 0
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// checkRoots 拒绝状态目录与授权目录重叠、授权目录互相重叠。
func (rt *Runtime) checkRoots(spec runmodel.TaskSpec) error {
	stateDir := rt.dir
	roots := []struct{ name, path string }{{"workspace", spec.Workspace.Root}}
	for i, r := range spec.Workspace.ReadOnly {
		roots = append(roots, struct{ name, path string }{fmt.Sprintf("read_only[%d]", i), r})
	}
	if spec.Verification.ReadRoot != "" {
		roots = append(roots, struct{ name, path string }{"verifier_read_root", spec.Verification.ReadRoot})
	}
	abs := make([]string, len(roots))
	for i, r := range roots {
		a, err := filepath.Abs(r.path)
		if err != nil {
			return fmt.Errorf("%w: %s: %v", ErrInvalid, r.name, err)
		}
		abs[i] = filepath.Clean(a)
		if within(abs[i], stateDir) || within(stateDir, abs[i]) {
			return fmt.Errorf("%w: state dir overlaps %s %s", ErrInvalid, r.name, abs[i])
		}
	}
	for i := range roots {
		for j := i + 1; j < len(roots); j++ {
			if within(abs[i], abs[j]) || within(abs[j], abs[i]) {
				return fmt.Errorf("%w: %s overlaps %s", ErrInvalid, roots[i].name, roots[j].name)
			}
		}
	}
	return nil
}
