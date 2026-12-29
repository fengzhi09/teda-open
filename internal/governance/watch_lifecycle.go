package governance

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	lifecyclePageSize   = 64
	lifecyclePageBudget = 4
	lifecycleRetention  = 128
)

type WatchLifecycle struct {
	SourceBinding       string                                 `json:"source_binding,omitempty"`
	RetiredGrants       []string                               `json:"retired_grants,omitempty"`
	RebindRequired      bool                                   `json:"rebind_required,omitempty"`
	BoundAfter          *time.Time                             `json:"bound_after,omitempty"`
	Reminders           []WatchOptimizationReminder            `json:"reminders,omitempty"`
	State               string                                 `json:"state"`
	AfterSeq            uint64                                 `json:"after_seq"`
	ThroughSeq          *uint64                                `json:"through_seq,omitempty"`
	HistoryGap          bool                                   `json:"history_gap"`
	SnapshotReady       bool                                   `json:"snapshot_ready,omitempty"`
	SnapshotThrough     uint64                                 `json:"snapshot_through,omitempty"`
	BaselineTruncated   bool                                   `json:"baseline_truncated,omitempty"`
	PriorRecentCount    int                                    `json:"prior_recent_count,omitempty"`
	RecoveredCategories map[string]bool                        `json:"recovered_categories,omitempty"`
	RecoveryThrough     uint64                                 `json:"recovery_through,omitempty"`
	RecoveryBaseline    []uiprotocol.ObservationEvent          `json:"recovery_baseline,omitempty"`
	Baseline            []uiprotocol.ObservationEvent          `json:"baseline,omitempty"`
	Recent              []uiprotocol.ObservationEvent          `json:"recent,omitempty"`
	Summary             map[string]uiprotocol.ObservationEvent `json:"summary,omitempty"`
}

func (s Store) observeLifecycle(ctx context.Context, r Reader, cfg WatchConfig, status *WatchStatus) error {
	if status.Lifecycle == nil {
		status.Lifecycle = make(map[uiprotocol.ObservationSource]*WatchLifecycle)
	}
	sourceTimeout := cfg.Timeout / 2
	if cfg.ObserveFeedback {
		sourceTimeout = cfg.Timeout / 3
	}
	for _, source := range []uiprotocol.ObservationSource{uiprotocol.ObservationTaskRuntime, uiprotocol.ObservationGoalbook, uiprotocol.ObservationFeedback} {
		state := status.Lifecycle[source]
		if state == nil {
			state = &WatchLifecycle{}
			status.Lifecycle[source] = state
		}
		switch {
		case source == uiprotocol.ObservationFeedback && !cfg.ObserveFeedback:
			state.State = "not_authorized"
		case r.Client.InstanceID() != r.Instance:
			state.State = "unverified_backend"
		case source == uiprotocol.ObservationFeedback && state.RebindRequired:
			state.State = "rebind_required"
			if cfg.RebindFeedback {
				readCtx, cancel := context.WithTimeout(ctx, sourceTimeout)
				rebindFeedback(readCtx, r, status, state)
				cancel()
			}
		default:
			readCtx, cancel := context.WithTimeout(ctx, sourceTimeout)
			state.State = scanLifecycle(readCtx, r, status, source, state)
			cancel()
		}
	}
	runtime := status.Lifecycle[uiprotocol.ObservationTaskRuntime]
	runtime.Reminders = watchOptimizationReminders(status, runtime)
	return s.saveWatch(status)
}

func rebindFeedback(ctx context.Context, r Reader, status *WatchStatus, state *WatchLifecycle) {
	cutoff := time.Now().UTC()
	args := uiprotocol.ObservationListArgs{ExpectedBackendInstanceID: r.Instance, WorkspaceID: r.Workspace,
		WorkspaceRef: status.Scope.Project, ProjectBinding: status.ProjectBinding, Source: uiprotocol.ObservationFeedback, BindOnly: true}
	page, outcome := lifecyclePage(ctx, r, args)
	if outcome == "feedback_access_denied" {
		retireFeedbackGrant(state)
	}
	if outcome != "" || page.HasMore || len(page.Events) != 0 || page.NextSeq != page.ThroughSeq ||
		slices.Contains(state.RetiredGrants, feedbackGrantID(page.SourceBinding)) {
		return
	}
	*state = WatchLifecycle{SourceBinding: page.SourceBinding, RetiredGrants: state.RetiredGrants,
		BoundAfter: &cutoff, State: "incomplete", HistoryGap: true, AfterSeq: page.ThroughSeq}
}

func scanLifecycle(ctx context.Context, r Reader, status *WatchStatus, source uiprotocol.ObservationSource, state *WatchLifecycle) string {
	args := uiprotocol.ObservationListArgs{ExpectedBackendInstanceID: r.Instance, WorkspaceID: r.Workspace,
		WorkspaceRef: status.Scope.Project, ProjectBinding: status.ProjectBinding, Source: source, SourceBinding: state.SourceBinding, Limit: lifecyclePageSize}
	if source == uiprotocol.ObservationTaskRuntime && !state.SnapshotReady {
		if outcome := captureLifecycleBaseline(ctx, r, args, state); outcome != "" {
			return outcome
		}
	}
	args.AfterSeq, args.ThroughSeq = state.AfterSeq, state.ThroughSeq
	for range lifecyclePageBudget {
		page, outcome := lifecyclePage(ctx, r, args)
		if outcome == "cursor_stale" {
			if args.Cursor != "" {
				args.Cursor = ""
				continue
			}
			if source != uiprotocol.ObservationFeedback && (args.AfterSeq != 0 || args.ThroughSeq != nil) {
				return resyncLifecycle(ctx, r, args, state)
			}
		}
		if outcome != "" {
			if source == uiprotocol.ObservationFeedback && (outcome == "source_changed" || (outcome == "feedback_access_denied" || outcome == "cursor_stale") && state.SourceBinding != "") {
				state.RebindRequired = true
				if outcome == "feedback_access_denied" {
					retireFeedbackGrant(state)
				}
				state.Recent, state.Summary = nil, nil
				return "rebind_required"
			}
			if outcome == "feedback_access_denied" {
				return "not_authorized"
			}
			return outcome
		}
		priorCount := max(0, min(state.PriorRecentCount, len(state.Recent)))
		if !validLifecycleRange(args, page) || !validLifecycleRevisions(state.Recent[priorCount:], page.Events, state.BoundAfter) {
			return "invalid_page"
		}
		for _, event := range page.Events {
			if event.OccurredAt.Before(status.ActivatedAt) || state.BoundAfter != nil && event.OccurredAt.Before(*state.BoundAfter) {
				continue
			}
			state.Recent = append(state.Recent, event)
			summarizeLifecycle(state, event)
		}
		if len(state.Recent) > lifecycleRetention {
			dropped := len(state.Recent) - lifecycleRetention
			state.Recent = slices.Clone(state.Recent[dropped:])
			state.PriorRecentCount = max(0, state.PriorRecentCount-dropped)
		}
		state.SourceBinding, args.SourceBinding = page.SourceBinding, page.SourceBinding
		state.HistoryGap = state.HistoryGap || page.HistoryGap
		state.AfterSeq, state.ThroughSeq = page.NextSeq, nil
		if !page.HasMore {
			if state.HistoryGap || state.BaselineTruncated {
				return "incomplete"
			}
			return "current"
		}
		state.ThroughSeq = &page.ThroughSeq
		args.Cursor, args.AfterSeq, args.ThroughSeq = page.NextCursor, page.NextSeq, state.ThroughSeq
	}
	return "paging"
}

// resyncLifecycle 确认同一工程的新水位，保留已保存事实并从当前水位之后续读。
func resyncLifecycle(ctx context.Context, r Reader, args uiprotocol.ObservationListArgs, state *WatchLifecycle) string {
	args.Cursor, args.AfterSeq, args.ThroughSeq = "", 0, nil
	cutoff := time.Now().UTC()
	var through uint64
	if args.Source == uiprotocol.ObservationTaskRuntime {
		var current WatchLifecycle
		if outcome := captureLifecycleBaseline(ctx, r, args, &current); outcome != "" {
			return outcome
		}
		state.RecoveryBaseline = current.Baseline
		state.RecoveryThrough = current.SnapshotThrough
		state.BaselineTruncated = state.BaselineTruncated || current.BaselineTruncated
		through = current.SnapshotThrough
	} else {
		args.Limit = 1
		page, outcome := lifecyclePage(ctx, r, args)
		if outcome != "" {
			return outcome
		}
		if !validLifecycleRange(args, page) {
			return "invalid_page"
		}
		through = page.ThroughSeq
	}
	state.AfterSeq, state.ThroughSeq, state.BoundAfter = through, nil, &cutoff
	state.HistoryGap = true
	state.PriorRecentCount = len(state.Recent)
	state.RecoveredCategories = nil
	if args.Source == uiprotocol.ObservationTaskRuntime {
		for _, event := range state.RecoveryBaseline {
			summarizeLifecycle(state, event)
		}
	}
	return "incomplete"
}

func lifecyclePage(ctx context.Context, r Reader, args uiprotocol.ObservationListArgs) (uiprotocol.ObservationListOut, string) {
	var page uiprotocol.ObservationListOut
	request := args
	if request.Cursor != "" {
		request.AfterSeq, request.ThroughSeq = 0, nil
	}
	if err := r.Client.Call(ctx, uiprotocol.FuncObservationList, request, &page); err != nil {
		var problem *uiclient.Error
		if errors.As(err, &problem) {
			if args.Source == uiprotocol.ObservationFeedback {
				switch problem.Code {
				case uiprotocol.CodeAccessDenied:
					return page, "feedback_access_denied"
				case uiprotocol.CodeConflict:
					return page, "source_changed"
				}
			}
			switch problem.Code {
			case uiprotocol.CodeUnknownFunction, uiprotocol.CodeVersionUnsupported, uiprotocol.CodeCapabilityUnavailable:
				return page, "unavailable"
			case uiprotocol.CodeCursorStale:
				return page, "cursor_stale"
			case uiprotocol.CodeRegistrationChanged:
				return page, "scope_unverified"
			case uiprotocol.CodeTimeout:
				return page, "read_timeout"
			case uiprotocol.CodeAccessDenied, uiprotocol.CodeUnauthenticated, uiprotocol.CodeBackendChanged:
				return page, "not_authorized"
			}
		}
		return page, "read_failed"
	}
	if page.WorkspaceID != args.WorkspaceID || page.WorkspaceRef != args.WorkspaceRef || page.ProjectBinding != args.ProjectBinding {
		return page, "scope_unverified"
	}
	if !validObservationBinding(args, page) || page.Source != args.Source || page.Events == nil || len(page.Events) > args.Limit ||
		page.HasMore && (page.NextCursor == "" || page.NextCursor == args.Cursor || len(page.Events) == 0 && (args.Snapshot || !page.HistoryGap)) ||
		len(page.NextCursor) > 4096 || strings.ContainsAny(page.NextCursor, " \t\n\r") {
		return page, "invalid_page"
	}
	for _, event := range page.Events {
		if !validLifecycleEvent(args.Source, args.Snapshot, event) {
			return page, "invalid_page"
		}
	}
	return page, ""
}

func validObservationBinding(args uiprotocol.ObservationListArgs, page uiprotocol.ObservationListOut) bool {
	if args.Source != uiprotocol.ObservationFeedback {
		return page.SourceBinding == ""
	}
	if len(page.SourceBinding) != 128 || args.SourceBinding != "" && page.SourceBinding != args.SourceBinding {
		return false
	}
	_, err := hex.DecodeString(page.SourceBinding)
	return err == nil
}

func feedbackGrantID(binding string) string {
	if len(binding) != 128 {
		return ""
	}
	return binding[:64]
}

func retireFeedbackGrant(state *WatchLifecycle) {
	if grant := feedbackGrantID(state.SourceBinding); grant != "" && !slices.Contains(state.RetiredGrants, grant) {
		state.RetiredGrants = append(state.RetiredGrants, grant)
	}
}

func validLifecycleRevisions(previous, events []uiprotocol.ObservationEvent, since *time.Time) bool {
	revisions := make(map[string]uint64, len(previous))
	for _, batch := range [][]uiprotocol.ObservationEvent{previous, events} {
		for _, event := range batch {
			if since != nil && event.OccurredAt.Before(*since) {
				continue
			}
			id := event.GoalID
			if id == "" {
				id = event.TaskID
			}
			if event.Revision == 0 || id == "" {
				continue
			}
			if event.Revision < revisions[id] {
				return false
			}
			revisions[id] = event.Revision
		}
	}
	return true
}

func validLifecycleRange(args uiprotocol.ObservationListArgs, page uiprotocol.ObservationListOut) bool {
	if page.NextSeq < args.AfterSeq || page.NextSeq > page.ThroughSeq ||
		args.ThroughSeq != nil && page.ThroughSeq != *args.ThroughSeq {
		return false
	}
	previous := args.AfterSeq
	for _, event := range page.Events {
		if event.Seq <= previous || event.Seq > page.NextSeq {
			return false
		}
		previous = event.Seq
	}
	if page.HasMore {
		return (page.NextSeq == previous || page.HistoryGap) && page.NextSeq > args.AfterSeq && page.NextSeq < page.ThroughSeq
	}
	return page.NextSeq == page.ThroughSeq
}

func captureLifecycleBaseline(ctx context.Context, r Reader, args uiprotocol.ObservationListArgs, state *WatchLifecycle) string {
	args.Snapshot = true
	var events []uiprotocol.ObservationEvent
	var through uint64
	var gap bool
	var lastTask string
	for i := range lifecyclePageBudget {
		page, outcome := lifecyclePage(ctx, r, args)
		if outcome != "" {
			return outcome
		}
		if i != 0 && page.ThroughSeq != through || page.NextSeq != page.ThroughSeq {
			return "invalid_page"
		}
		through = page.ThroughSeq
		for _, event := range page.Events {
			if event.TaskID <= lastTask {
				return "invalid_page"
			}
			lastTask = event.TaskID
			events = append(events, event)
		}
		gap = gap || page.HistoryGap
		if !page.HasMore || i+1 == lifecyclePageBudget {
			state.SnapshotReady, state.SnapshotThrough = true, through
			state.HistoryGap = state.HistoryGap || gap
			state.BaselineTruncated = page.HasMore || len(events) > lifecycleRetention
			state.Baseline = slices.Clone(events[:min(len(events), lifecycleRetention)])
			for _, event := range events {
				summarizeLifecycle(state, event)
			}
			return ""
		}
		args.Cursor = page.NextCursor
	}
	return "read_failed"
}

func summarizeLifecycle(state *WatchLifecycle, event uiprotocol.ObservationEvent) {
	if state.Summary == nil {
		state.Summary = make(map[string]uiprotocol.ObservationEvent)
	}
	add := func(category string) {
		old, found := state.Summary[category]
		recovered := state.BoundAfter != nil
		firstInRecovery := recovered && !state.RecoveredCategories[category]
		newStreamEvent := recovered && event.Seq != 0 && old.Seq == 0
		if !found || firstInRecovery || newStreamEvent || event.Seq != 0 && old.Seq != 0 && event.Seq > old.Seq ||
			(old.Seq == 0 || event.Seq == 0) && !event.OccurredAt.Before(old.OccurredAt) {
			state.Summary[category] = event
			if recovered {
				if state.RecoveredCategories == nil {
					state.RecoveredCategories = make(map[string]bool)
				}
				state.RecoveredCategories[category] = true
			}
		}
	}
	waitingRef := slices.ContainsFunc(event.Changes, func(ref uiprotocol.ObservationRef) bool {
		return (ref.Kind == "approval" || ref.Kind == "question") && ref.State == "pending"
	})
	decisionRef := slices.ContainsFunc(event.Changes, func(ref uiprotocol.ObservationRef) bool {
		switch ref.Kind {
		case "approval":
			return lifecycleValue(ref.State, "approved rejected canceled expired")
		case "question":
			return lifecycleValue(ref.State, "answered canceled expired superseded")
		case "delivery":
			return lifecycleValue(ref.State, deliveryDecisions)
		}
		return false
	})
	if waitingRef || event.WaitingApproval || event.WaitingBudget || event.QuestionState == "pending" || event.ApprovalDecision == "pending" ||
		lifecycleValue(event.Action, "approval_requested budget_alert awaiting_review paused") || event.Action == "ask" && lifecycleValue(event.State, "entry sent") {
		add("waiting")
	}
	if lifecycleValue(event.Action, "blocked timed_out intervention_blocked") || event.Action == "ask" && lifecycleValue(event.State, "denied timeout intervention") {
		add("blocked")
	}
	if lifecycleValue(event.State, "failed verification_failed") || event.Action == "failed" {
		add("failure")
	}
	if lifecycleValue(event.Action, "executing run_started resumed retried recovery_activity run_changed delegation") || event.State == "running" {
		add("execution")
	}
	if lifecycleValue(event.Action, "verifying review_requested review_resolved awaiting_review delivery_changed") ||
		lifecycleValue(event.State, "verifying pending_review") {
		add("verification")
	}
	if decisionRef || lifecycleValue(event.Action, "approval_resolved decision disposition transfer") ||
		event.DeliveryDecision != "" || lifecycleValue(event.ApprovalDecision, "approved rejected canceled expired") ||
		lifecycleValue(event.QuestionState, "answered canceled expired superseded") {
		add("decision")
	}
}

func lifecycleValue(value, allowed string) bool {
	return value != "" && !strings.ContainsRune(value, ' ') && strings.Contains(" "+allowed+" ", " "+value+" ")
}
