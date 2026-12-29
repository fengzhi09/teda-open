package backend

import (
	"context"
	"errors"
	"slices"

	"teda/internal/feedback"
	"teda/internal/uiprotocol"
)

func (s *Service) readFeedbackObservation(ctx context.Context, out *uiprotocol.ObservationListOut, args uiprotocol.ObservationListArgs, root string, after uint64, through *uint64, limit int) *uiprotocol.Problem {
	roots := slices.Clone(s.roots)
	for _, workspace := range s.tasks.cfg.Workspaces {
		roots = append(roots, workspace.Root)
		for _, readable := range workspace.ReadOnly {
			roots = append(roots, readable.Path)
		}
	}
	identity := feedback.HostIdentity{WorkspaceID: out.WorkspaceID, ProjectID: out.WorkspaceRef, ProjectRoot: root, ReadRoots: roots}
	if args.BindOnly {
		limit = 0
	}
	page, err := feedback.PageHostWindow(ctx, identity, args.SourceBinding, after, through, limit)
	switch {
	case errors.Is(err, feedback.ErrDenied), errors.Is(err, feedback.ErrDisabled) && args.SourceBinding != "":
		return problem(uiprotocol.CodeAccessDenied, "此工程未获准读取反馈。", false)
	case errors.Is(err, feedback.ErrNotReady), errors.Is(err, feedback.ErrDisabled):
		return problem(uiprotocol.CodeCapabilityUnavailable, "此工程的反馈库尚不可读。", false)
	case errors.Is(err, feedback.ErrSourceChanged):
		return problem(uiprotocol.CodeConflict, "反馈授权或来源已变化，请重新绑定。", false)
	case errors.Is(err, feedback.ErrWindow):
		return problem(uiprotocol.CodeCursorStale, "反馈序号或来源绑定无效。", false)
	case err != nil:
		return problem(uiprotocol.CodeDependencyUnavailable, "反馈来源暂不可读。", true)
	}
	out.SourceBinding = page.Binding
	out.NextSeq, out.ThroughSeq, out.HasMore = page.NextSeq, page.ThroughSeq, page.HasMore
	for _, receipt := range page.Receipts {
		out.Events = append(out.Events, projectFeedbackObservation(receipt))
	}
	return nil
}

func projectFeedbackObservation(receipt feedback.Receipt) uiprotocol.ObservationEvent {
	fact := receipt.Fact
	event := uiprotocol.ObservationEvent{Seq: uint64(receipt.Sequence), OccurredAt: fact.At}
	var taskID, runID string
	switch {
	case fact.Handling != nil:
		event.Action = "handling"
		taskID, runID = fact.Handling.TaskID, fact.Handling.RunID
	case fact.Decision != nil:
		event.Action = "decision"
	case fact.Ask != nil:
		event.Action, event.State = "ask", fact.Ask.Phase
	case fact.Transfer != nil:
		event.Action = "transfer"
		taskID, runID = fact.Transfer.Receiver.TaskID, fact.Transfer.Receiver.RunID
	case fact.Disposition != nil:
		event.Action, event.State = "disposition", fact.Disposition.Outcome
	case fact.Delegation != nil:
		event.Action = "delegation"
		taskID, runID = fact.Delegation.TaskID, fact.Delegation.RunID
	}
	if taskIDPattern.MatchString(taskID) {
		event.TaskID = taskID
	}
	if taskRunIDPattern.MatchString(runID) {
		event.RunID = runID
	}
	return event
}
