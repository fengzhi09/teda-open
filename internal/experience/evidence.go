// Package experience extracts bounded execution evidence, proposes techniques
// with the configured roles, and verifies evidence for a separate human release.
package experience

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"teda/internal/knowledge"
	"teda/internal/uiprotocol"
)

type TaskReader interface {
	Call(context.Context, string, any, any) error
}

type receipt struct {
	Seq      uint64 `json:"seq"`
	Kind     string `json:"kind"`
	Status   string `json:"status"`
	Dispatch string `json:"dispatch"`
	Call     string `json:"call,omitempty"`
}

type step struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	ElapsedMS int64  `json:"elapsed_ms"`
}

type Evidence struct {
	Task               string                          `json:"task"`
	Run                string                          `json:"run"`
	Goal               string                          `json:"goal"`
	GoalRevision       string                          `json:"goal_revision"`
	TaskRevision       uint64                          `json:"task_revision"`
	Stage              string                          `json:"stage"`
	Release            string                          `json:"release"`
	GrantEpoch         uint64                          `json:"grant_epoch"`
	HistoricalAttempts int                             `json:"historical_attempts"`
	UnresolvedPrevious bool                            `json:"unresolved_previous,omitempty"`
	Attempt            int                             `json:"attempt"`
	Dispatch           string                          `json:"dispatch,omitempty"`
	DispatchStatus     string                          `json:"dispatch_status,omitempty"`
	VerifierDigest     string                          `json:"verifier_digest,omitempty"`
	SnapshotDigest     string                          `json:"snapshot_digest,omitempty"`
	PatchDigest        string                          `json:"patch_digest,omitempty"`
	MachineVerified    bool                            `json:"machine_verified"`
	Checks             map[string]string               `json:"checks"`
	Tags               map[string][]string             `json:"tags"`
	Guides             uiprotocol.TaskCodingPromptsOut `json:"guides"`
	Steps              []step                          `json:"steps"`
	Receipts           []receipt                       `json:"receipts"`
	Gaps               []string                        `json:"gaps,omitempty"`
}

const reportUnconfirmed = "independent_verification_report_unconfirmed"

var (
	taskRef    = regexp.MustCompile(`^t-[0-9a-f]{16}$`)
	runRef     = regexp.MustCompile(`^r-[0-9a-f]{16}$`)
	receiptRef = regexp.MustCompile(`^(dispatch|call)-[0-9a-f]{64}$`)
)

// ReadEvidence projects fixed metadata only. Prompts, Goal prose, agent
// transcript, paths, tool arguments and arbitrary event text stay at the source.
func ReadEvidence(ctx context.Context, cli TaskReader, task string) (Evidence, error) {
	if !taskRef.MatchString(task) {
		return Evidence{}, errors.New("任务引用格式不合法")
	}
	args := uiprotocol.TasksGetArgs{TaskID: task}
	var d uiprotocol.TaskDetailOut
	if err := cli.Call(ctx, uiprotocol.FuncTasksGet, args, &d); err != nil {
		return Evidence{}, err
	}
	if d.TaskID != task || d.CodingSOP == nil || d.CodingSOP.GoalID == "" || d.CodingSOP.GoalRevision == "" ||
		!slices.Contains([]string{"succeeded", "failed", "verification_failed", "canceled"}, d.Stage) {
		return Evidence{}, errors.New("需要同一目标下已结束且带执行身份的编码委托")
	}

	r, ok := terminalCodingRun(d)
	if !ok {
		return Evidence{}, errors.New("找不到与最终产物或任务结果绑定的运行")
	}
	sop := d.CodingSOP
	e := Evidence{Task: task, Run: r.Run, TaskRevision: d.Revision, Goal: sop.GoalID, GoalRevision: sop.GoalRevision, Stage: d.Stage,
		Release: sop.ReleaseRef, GrantEpoch: r.GrantEpoch, Attempt: r.Attempt, VerifierDigest: r.VerifierDigest,
		SnapshotDigest: sop.SnapshotDigest, PatchDigest: sop.PatchDigest, Guides: r.CodingPrompts, Checks: map[string]string{},
	}
	e.HistoricalAttempts = max(0, d.Attempts-1, r.Attempt-1)
	e.UnresolvedPrevious = e.HistoricalAttempts > 0 && !r.PriorDelegationsReported
	if e.UnresolvedPrevious {
		e.Gaps = append(e.Gaps, "prior_delegations_unconfirmed")
	}
	if receiptRef.MatchString(r.Dispatch) {
		e.Dispatch = r.Dispatch
		e.DispatchStatus = r.DispatchStatus
	}
	for _, n := range sop.Nodes {
		e.Steps = append(e.Steps, step{ID: n.ID, Status: n.Status, ElapsedMS: n.DurationMs})
	}
	for _, check := range sop.Checks {
		if check.SnapshotDigest == sop.SnapshotDigest && check.PatchDigest == sop.PatchDigest {
			e.Checks[check.Kind] = check.Status
		}
	}
	ver := d.Verification
	machinePassed := d.Stage == "succeeded" && sop.Deliverable && sop.PatchDigest != "" && sop.SnapshotDigest != "" &&
		r.GrantEpoch != 0 && r.GrantEpoch == d.GrantEpoch && e.DispatchStatus == "reported" &&
		ver != nil && ver.ReportRef != "" && ver.VerifierDigest == r.VerifierDigest &&
		ver.Verdict == "verified" && ver.MachinePassed != nil && *ver.MachinePassed &&
		e.Checks["behavior"] == "pass" && e.Checks["spec"] == "pass" && e.Checks["standards"] == "pass"

	var board uiprotocol.BoardOut
	if err := cli.Call(ctx, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{GoalID: e.Goal, IncludeClosed: true}, &board); err != nil {
		return Evidence{}, err
	}
	pos := slices.IndexFunc(board.Goals, func(g uiprotocol.BoardGoal) bool { return g.ID == e.Goal })
	if pos < 0 || !sameGoalSpecRevision(e.GoalRevision, board.Goals[pos].SpecRevision) {
		return Evidence{}, errors.New("源目标修订已变化或不在当前工作区")
	}
	goal := board.Goals[pos]
	if goal.Suite != nil && goal.Suite.Dimensions != nil {
		e.Tags = boardTags(*goal.Suite.Dimensions)
	}
	if len(e.Tags) == 0 {
		e.Gaps = append(e.Gaps, "confirmed_dimensions_missing")
	}
	if e.DispatchStatus != "reported" {
		e.Gaps = append(e.Gaps, "delegation_result_missing")
	}
	if err := readReceipts(ctx, cli, &e); err != nil {
		return Evidence{}, err
	}
	var current uiprotocol.TaskDetailOut
	args.VerifyReport = ver != nil || d.Stage == "succeeded" || d.Stage == "verification_failed"
	if err := cli.Call(ctx, uiprotocol.FuncTasksGet, args, &current); err != nil {
		return Evidence{}, err
	}
	latestRun, stable := terminalCodingRun(current)
	if current.TaskID != e.Task || current.Revision != e.TaskRevision || current.GrantEpoch != d.GrantEpoch ||
		!stable || latestRun.Run != e.Run || latestRun.GrantEpoch != e.GrantEpoch {
		return Evidence{}, errors.New("读取期间任务发生变化，请按当前运行重新取证")
	}
	reportMatched := current.Verification != nil && current.Verification.ReportDigestMatched
	if args.VerifyReport && !reportMatched {
		e.Gaps = append(e.Gaps, reportUnconfirmed)
	}
	e.MachineVerified = machinePassed && reportMatched
	if !e.MachineVerified {
		e.Gaps = append(e.Gaps, "independent_machine_verification_missing")
	}
	return e, nil
}

func boardTags(d uiprotocol.BoardDimensions) map[string][]string {
	all := map[string]string{"deliverable": d.Deliverable, "intent": d.Intent, "stage": d.Stage, "domain_object": d.DomainObject}
	out := make(map[string][]string, len(all))
	for k, v := range all {
		if v != "" {
			out[k] = []string{v}
		}
	}
	return out
}

func sameGoalSpecRevision(bound string, spec uint64) bool {
	_, raw, ok := strings.Cut(bound, ":s")
	if !ok || !strings.HasPrefix(bound, "r") {
		return false
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	return err == nil && n != 0 && n == spec
}

func readReceipts(ctx context.Context, cli TaskReader, ev *Evidence) error {
	var after uint64
	for range 4 {
		var page uiprotocol.TasksEventsOut
		args := uiprotocol.TasksEventsArgs{TaskID: ev.Task, Limit: 200, AfterSeq: after}
		if err := cli.Call(ctx, uiprotocol.FuncTasksEvents, args, &page); err != nil {
			return err
		}
		if page.TaskID != ev.Task || page.Revision != ev.TaskRevision {
			return errors.New("执行事件与任务修订不一致")
		}
		if after == 0 && page.ArchivedEvents > 0 {
			ev.Gaps = append(ev.Gaps, "event_archive_omitted")
		}
		for _, event := range page.Events {
			if event.Run != ev.Run || event.Epoch != ev.GrantEpoch {
				continue
			}
			if event.Dispatch != nil && receiptRef.MatchString(event.Dispatch.ID) {
				ev.Receipts = append(ev.Receipts, receipt{Seq: event.Seq, Kind: event.Kind, Status: event.Dispatch.Status, Dispatch: event.Dispatch.ID})
			}
			if event.Tool != nil && receiptRef.MatchString(event.Tool.Dispatch) && receiptRef.MatchString(event.Tool.Call) {
				ev.Receipts = append(ev.Receipts, receipt{Seq: event.Seq, Kind: event.Kind, Status: event.Tool.Status, Dispatch: event.Tool.Dispatch, Call: event.Tool.Call})
			}
		}
		if !page.HasMore {
			return nil
		}
		if page.NextSeq <= after {
			return errors.New("执行事件分页缺少有效游标")
		}
		after = page.NextSeq
	}
	ev.Gaps = append(ev.Gaps, "event_page_limit")
	return nil
}

func (e Evidence) Digest() string {
	raw, _ := json.Marshal(e)
	return knowledge.Digest(raw)
}

func (e Evidence) validReferences() []string {
	refs := []string{e.Digest()}
	if e.SnapshotDigest != "" {
		refs = append(refs, e.SnapshotDigest)
	}
	if e.Dispatch != "" {
		refs = append(refs, e.Dispatch)
	}
	for _, r := range e.Receipts {
		refs = append(refs, r.Dispatch)
		if r.Call != "" {
			refs = append(refs, r.Call)
		}
	}
	return refs
}

func validateReferences(present, granted []string) error {
	if len(present) == 0 || len(present) > 16 {
		return errors.New("需提供有限且可核查的证据引用")
	}
	for _, ref := range present {
		if !slices.Contains(granted, ref) {
			return errors.New("模型提交了未登记的证据引用")
		}
	}
	return nil
}

func terminalCodingRun(d uiprotocol.TaskDetailOut) (uiprotocol.TaskRunOut, bool) {
	var resultRun string
	switch {
	case d.Stage == "succeeded":
		if d.CodingSOP == nil || d.CodingSOP.SnapshotDigest == "" || d.CodingSOP.PatchDigest == "" {
			return uiprotocol.TaskRunOut{}, false
		}
		for _, artifact := range d.Artifacts {
			if artifact.Kind == "patch" && artifact.SnapshotDigest == d.CodingSOP.SnapshotDigest &&
				artifact.PatchDigest == d.CodingSOP.PatchDigest {
				if resultRun != "" && artifact.Run != resultRun {
					return uiprotocol.TaskRunOut{}, false
				}
				resultRun = artifact.Run
			}
		}
		if resultRun == "" {
			return uiprotocol.TaskRunOut{}, false
		}
	case d.Failure != nil:
		resultRun = d.Failure.Run
	}
	var latest uiprotocol.TaskRunOut
	for _, r := range d.Runs {
		if runRef.MatchString(r.Run) && (resultRun == "" || resultRun == r.Run) && r.Attempt > latest.Attempt {
			latest = r
		}
	}
	return latest, latest.Run != ""
}

// ReadReuseTarget verifies an explicit cross-goal grant against the goalbook and
// the target task's current, independently bound Goal revision.
func ReadReuseTarget(ctx context.Context, cli TaskReader, task, goalID string) (*knowledge.ExperienceReuseTarget, error) {
	_, goal, err := readTargetGoal(ctx, cli, task, goalID)
	if err != nil {
		return nil, err
	}
	return &knowledge.ExperienceReuseTarget{GoalID: goal.ID, Dimensions: boardTags(*goal.Suite.Dimensions)}, nil
}

func ReadCodingRetryTarget(ctx context.Context, cli TaskReader, task, goalID string) (knowledge.CodingRetryTarget, error) {
	var caps uiprotocol.CapabilitiesOut
	if err := cli.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
		return knowledge.CodingRetryTarget{}, err
	}
	detail, goal, err := readTargetGoal(ctx, cli, task, goalID)
	if err != nil {
		return knowledge.CodingRetryTarget{}, err
	}
	if caps.Workspace == nil || caps.Workspace.ReadOnly || caps.Workspace.WorkspaceID == "" || detail.WorkspaceRef == "" {
		return knowledge.CodingRetryTarget{}, errors.New("经验登记需要私有受管工程的真实任务")
	}
	return knowledge.CodingRetryTarget{
		TaskID: task, WorkspaceID: caps.Workspace.WorkspaceID, WorkspaceRef: detail.WorkspaceRef,
		GoalID: goal.ID, GoalSpecRevision: goal.SpecRevision, Dimensions: boardTags(*goal.Suite.Dimensions),
	}, nil
}

func readTargetGoal(ctx context.Context, cli TaskReader, task, goalID string) (uiprotocol.TaskDetailOut, uiprotocol.BoardGoal, error) {
	var d uiprotocol.TaskDetailOut
	var g uiprotocol.BoardGoal
	if !taskRef.MatchString(task) || goalID == "" {
		return d, g, errors.New("跨目标授权需要实际任务和明确目标")
	}
	if err := cli.Call(ctx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: task}, &d); err != nil {
		return d, g, err
	}
	if d.TaskID != task || d.CodingSOP == nil || d.CodingSOP.GoalID != goalID {
		return d, g, errors.New("目标任务没有绑定此编码目标")
	}
	var board uiprotocol.BoardOut
	if err := cli.Call(ctx, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{GoalID: goalID, IncludeClosed: true}, &board); err != nil {
		return d, g, err
	}
	for _, goal := range board.Goals {
		if goal.ID == goalID && sameGoalSpecRevision(d.CodingSOP.GoalRevision, goal.SpecRevision) &&
			goal.Status != "canceled" && goal.Suite != nil && goal.Suite.Dimensions != nil && len(boardTags(*goal.Suite.Dimensions)) != 0 {
			return d, goal, nil
		}
	}
	return d, g, errors.New("目标当前修订没有可核对的确认标签")
}
