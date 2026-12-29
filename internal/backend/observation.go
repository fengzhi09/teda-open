package backend

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func (s *Service) observationList(ctx context.Context, args uiprotocol.ObservationListArgs) (uiprotocol.ObservationListOut, *uiprotocol.Problem) {
	var out uiprotocol.ObservationListOut
	denied := func() *uiprotocol.Problem {
		return problem(uiprotocol.CodeAccessDenied, "未获准观察此工作空间和工程。", false)
	}
	if clientChannelOf(ctx) != "native" || len(s.cfg.AllowFiles) != 0 || args.WorkspaceID != s.boardWorkspaceID() {
		return out, denied()
	}
	if args.ExpectedBackendInstanceID == "" || args.ExpectedBackendInstanceID != s.instanceID {
		return out, problem(uiprotocol.CodeBackendChanged, "后台实例已变化，请重新连接。", false)
	}
	if s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "后台没有可观察的任务登记。", false)
	}
	workspace := s.tasks.workspaces[args.WorkspaceRef]
	if workspace == nil || args.ProjectBinding == "" {
		return out, denied()
	}
	root := s.tasks.registeredObservationRoot(workspace)
	if root == "" {
		return out, problem(uiprotocol.CodeRegistrationChanged, "工程登记路径已变化或有多个登记使用同一真实路径。", false)
	}
	if !constantTimeEqual(args.ProjectBinding, projectBinding(root)) {
		return out, denied()
	}

	limit := args.Limit
	if limit == 0 {
		limit = taskDefaultPage
	}
	if limit < 1 || limit > taskMaxPage {
		return out, taskInvalid("观察页大小必须在 1 到 200 之间。")
	}
	out = uiprotocol.ObservationListOut{
		WorkspaceID: s.boardWorkspaceID(), WorkspaceRef: workspace.Ref, ProjectBinding: args.ProjectBinding,
		Source: args.Source, Events: []uiprotocol.ObservationEvent{},
	}
	if args.Source != uiprotocol.ObservationFeedback && (args.SourceBinding != "" || args.BindOnly) {
		return out, taskInvalid("只有反馈来源使用独立来源绑定。")
	}
	if args.BindOnly && (args.Cursor != "" || args.AfterSeq != 0 || args.ThroughSeq != nil || args.Advance || args.Snapshot || args.SourceBinding != "") {
		return out, taskInvalid("反馈绑定查询不读取历史页。")
	}
	aliasHistory := s.tasks.workspaceAliases[workspace.Ref].info != nil
	if args.Snapshot {
		out.HistoryGap = aliasHistory
		return s.observationSnapshot(out, args, root, limit)
	}
	after, through, prob := s.observationRange(args)
	if prob != nil {
		return out, prob
	}
	var err error
	switch args.Source {
	case uiprotocol.ObservationTaskRuntime:
		err = s.readTaskObservation(&out, root, after, through, limit)
	case uiprotocol.ObservationGoalbook:
		err = s.readGoalObservation(ctx, &out, root, after, through, limit)
	case uiprotocol.ObservationFeedback:
		if prob := s.readFeedbackObservation(ctx, &out, args, root, after, through, limit); prob != nil {
			return out, prob
		}
		args.SourceBinding = out.SourceBinding
	default:
		return out, taskInvalid("观察来源无效。")
	}
	if err != nil {
		if errors.Is(err, goalbook.ErrInvalidInput) || errors.Is(err, taskruntime.ErrInvalid) {
			return out, problem(uiprotocol.CodeCursorStale, "观察序号不在可读范围。", false)
		}
		return out, problem(uiprotocol.CodeDependencyUnavailable, "观察来源暂不可读。", true)
	}
	out.HistoryGap = out.HistoryGap || aliasHistory && args.Source == uiprotocol.ObservationTaskRuntime
	out.NextCursor = s.encodeObservationCursor(args, observationCursor{out.NextSeq, out.ThroughSeq})
	return out, nil
}

func (t *taskService) registeredObservationRoot(workspace *TaskWorkspace) string {
	root := filepath.Clean(workspace.Root)
	if !filepath.IsAbs(root) || cleanRealPath(root) != root || !t.workspaceAliasCurrent(workspace) {
		return ""
	}
	// 运行时按真实根匹配，登记别名不能重复认领同一组事件。
	count := 0
	for _, item := range t.cfg.Workspaces {
		if item.Root == root {
			count++
		}
	}
	if count != 1 {
		return ""
	}
	return root
}

func (s *Service) readTaskObservation(out *uiprotocol.ObservationListOut, root string, after uint64, through *uint64, limit int) error {
	runtime := s.tasks.cfg.Runtime
	if through != nil && *through == 0 {
		return nil
	}
	page, err := runtime.LifecyclePage(root, after, observationThrough(through), limit)
	if err != nil {
		return err
	}
	out.NextSeq, out.ThroughSeq, out.HasMore, out.HistoryGap = page.NextSeq, page.ThroughSeq, page.HasMore, page.HistoryGap
	for _, item := range page.Events {
		appendTaskObservation(out, item)
	}
	return nil
}

func appendTaskObservation(out *uiprotocol.ObservationListOut, item taskruntime.LifecycleEvent) {
	if !taskIDPattern.MatchString(item.TaskID) || (item.Run != "" && !taskRunIDPattern.MatchString(string(item.Run))) {
		out.HistoryGap = true
		return
	}
	out.Events = append(out.Events, taskLifecycleObservation(item))
}

func taskLifecycleObservation(item taskruntime.LifecycleEvent) uiprotocol.ObservationEvent {
	return uiprotocol.ObservationEvent{
		Seq: item.Seq, OccurredAt: item.At, Action: string(item.Action), State: string(item.Phase),
		Reason: string(item.Reason), Revision: item.Revision, TaskID: item.TaskID, RunID: string(item.Run),
		WaitingApproval: item.WaitingApproval, WaitingBudget: item.WaitingBudget,
	}
}

func (s *Service) readGoalObservation(ctx context.Context, out *uiprotocol.ObservationListOut, root string, after uint64, through *uint64, limit int) error {
	if through != nil && *through == 0 {
		return nil
	}
	// 只有按真实根派生的单工程目标簿才能为尚未关联任务的目标证明归属。
	unique := len(s.tasks.cfg.Workspaces) == 1 && cleanRealPath(s.cfg.Workspace) == root &&
		s.boardWorkspaceID() == workspaceIDForPath(root)
	type taskBinding struct{ taskID, goalID string }
	proofs := map[taskBinding]bool{}
	matches := func(taskID, goalID string) bool {
		binding := taskBinding{taskID, goalID}
		if known, ok := proofs[binding]; ok {
			return known
		}
		known := s.observationTaskMatchesGoal(ctx, taskID, goalID, root)
		proofs[binding] = known
		return known
	}
	belongs := func(goalID string, taskIDs []string) bool {
		if len(taskIDs) == 0 {
			return unique
		}
		for _, taskID := range taskIDs {
			if !matches(taskID, goalID) {
				return false
			}
		}
		return true
	}
	page, err := goalbook.ReadWorkspaceLifecycle(s.boardStateBaseDir(), s.boardWorkspaceID(), after, observationThrough(through), limit, belongs, s.cfg.BoardOptions...)
	if err != nil {
		return err
	}
	out.NextSeq, out.ThroughSeq, out.HasMore, out.HistoryGap = page.NextSeq, page.ThroughSeq, page.HasMore, page.HistoryGap
	for _, item := range page.Events {
		event, valid := projectGoalObservation(item)
		if !valid {
			out.HistoryGap = true
			continue
		}
		if item.TaskID != "" {
			if matches(item.TaskID, item.GoalID) {
				event.TaskID = item.TaskID
			} else {
				out.HistoryGap = true
			}
		}
		if event.TaskID == "" && taskRunIDPattern.MatchString(event.RunID) {
			event.RunID = ""
			out.HistoryGap = true
		}
		out.Events = append(out.Events, event)
	}
	return nil
}

func (s *Service) observationTaskMatchesGoal(ctx context.Context, taskID, goalID, root string) bool {
	if !taskIDPattern.MatchString(taskID) {
		return false
	}
	view, err := s.tasks.cfg.Runtime.Get(ctx, taskID)
	return err == nil && view.CodingGoalID == goalID && filepath.Clean(view.SourceRoot) == root
}

type observationCursor struct {
	After   uint64
	Through uint64
}

func observationThrough(through *uint64) uint64 {
	if through == nil {
		return 0
	}
	return *through
}

func (s *Service) observationRange(args uiprotocol.ObservationListArgs) (uint64, *uint64, *uiprotocol.Problem) {
	if args.Cursor != "" && (args.AfterSeq != 0 || args.ThroughSeq != nil) ||
		args.Advance && args.Cursor == "" ||
		args.ThroughSeq != nil && args.AfterSeq > *args.ThroughSeq {
		return 0, nil, taskInvalid("快照、游标和显式序号的组合无效。")
	}
	if args.Cursor == "" {
		return args.AfterSeq, args.ThroughSeq, nil
	}
	payload, sig, ok := strings.Cut(args.Cursor, ".")
	var cursor observationCursor
	if !ok || len(args.Cursor) > 256 || !constantTimeEqual(sig, s.signObservationCursor(args, payload)) {
		return 0, nil, problem(uiprotocol.CodeCursorStale, "观察游标已失效或不属于此来源。", false)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.After > cursor.Through {
		return 0, nil, taskInvalid("观察游标格式无效。")
	}
	if args.Advance {
		if cursor.After != cursor.Through {
			return 0, nil, taskInvalid("当前页组尚未读完。")
		}
		return cursor.After, nil, nil
	}
	return cursor.After, &cursor.Through, nil
}

func (s *Service) encodeObservationCursor(args uiprotocol.ObservationListArgs, cursor observationCursor) string {
	raw, _ := json.Marshal(cursor)
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return payload + "." + s.signObservationCursor(args, payload)
}

func (s *Service) signObservationCursor(args uiprotocol.ObservationListArgs, payload string) string {
	raw, _ := json.Marshal([]string{"observation-v1", s.instanceID, args.WorkspaceID, args.WorkspaceRef, args.ProjectBinding, string(args.Source), args.SourceBinding, payload})
	mac := hmac.New(sha256.New, []byte(s.cfg.Token))
	mac.Write(raw)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
