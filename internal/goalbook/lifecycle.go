package goalbook

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"time"
)

type LifecycleRef struct {
	Kind         string `json:"kind"`
	ID           string `json:"id"`
	GoalRevision uint64 `json:"goal_revision"`
	State        string `json:"state"`
}

// LifecycleEvent 只投影受信事务的标识、修订和封闭状态。
type LifecycleEvent struct {
	Changes          []LifecycleRef   `json:"changes,omitempty"`
	Signals          []string         `json:"signals"`
	Seq              uint64           `json:"seq"`
	Kind             string           `json:"kind"`
	GoalID           string           `json:"goal_id"`
	GoalRevision     uint64           `json:"goal_revision"`
	OccurredAt       time.Time        `json:"occurred_at"`
	Status           GoalStatus       `json:"status"`
	TaskID           string           `json:"task_id,omitempty"`
	RunID            string           `json:"run_id,omitempty"`
	DeliveryID       string           `json:"delivery_id,omitempty"`
	QuestionID       string           `json:"question_id,omitempty"`
	QuestionStatus   QuestionStatus   `json:"question_status,omitempty"`
	ApprovalID       string           `json:"approval_id,omitempty"`
	ApprovalDecision ApprovalDecision `json:"approval_decision,omitempty"`
	DeliveryDecision string           `json:"delivery_decision,omitempty"`
}
type LifecyclePage struct {
	Events     []LifecycleEvent `json:"events"`
	NextSeq    uint64           `json:"next_seq"`
	ThroughSeq uint64           `json:"through_seq"`
	HasMore    bool             `json:"has_more"`
	HistoryGap bool             `json:"history_gap"`
}

// LifecyclePage 读取此 Store 工程的固定上界分页；授权由调用方在每页读取前检查。
func (s *Store) LifecyclePage(afterSeq, throughSeq uint64, limit int) (LifecyclePage, error) {
	out := LifecyclePage{Events: []LifecycleEvent{}, NextSeq: afterSeq}
	if limit < 1 || limit > 1000 {
		return out, fmt.Errorf("%w: lifecycle limit", ErrInvalidInput)
	}
	err := s.withLockedState(false, func(st *persisted) error {
		high := st.LifecycleThrough
		if throughSeq == 0 {
			throughSeq = high
		}
		if throughSeq > high || afterSeq > throughSeq {
			return fmt.Errorf("%w: lifecycle cursor", ErrInvalidInput)
		}
		out.ThroughSeq = throughSeq
		out.HistoryGap = st.LifecycleGap || (high == 0 && len(st.Goals) > 0)
		for _, e := range st.LifecycleEvents {
			if e.Seq <= afterSeq || e.Seq > throughSeq {
				continue
			}
			if len(out.Events) == limit {
				out.HasMore = true
				break
			}
			out.Events = append(out.Events, e)
			out.NextSeq = e.Seq
		}
		if !out.HasMore {
			out.NextSeq = throughSeq
		}
		return nil
	})
	return out, err
}

func (st *persisted) trackLifecycle(id string) {
	if st.lifecyclePrior == nil {
		st.lifecyclePrior = make(map[string]*Goal)
	}
	if _, tracked := st.lifecyclePrior[id]; !tracked {
		st.lifecyclePrior[id] = cloneValue(st.Goals[id])
	}
}

// captureLifecycle 与业务原子替换共用事务。旧快照来自同一把锁内已加载的目标。
func (st *persisted) captureLifecycle() {
	st.LifecycleEvents = slices.Clip(st.LifecycleEvents)
	ids := make([]string, 0, len(st.lifecyclePrior))
	for id := range st.lifecyclePrior {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		g := st.Goals[id]
		prior := st.lifecyclePrior[id]
		if g == nil || reflect.DeepEqual(g, prior) {
			continue
		}
		e := LifecycleEvent{Kind: "goal_changed", GoalID: id, GoalRevision: g.Revision, OccurredAt: g.UpdatedAt, Status: g.Status}
		if prior == nil {
			e.Kind = "goal_created"
		}
		e.Signals = append(e.Signals, e.Kind)
		if prior != nil && prior.Status != g.Status {
			e.Signals = append(e.Signals, "goal_"+string(g.Status))
		}
		if len(g.TaskLinks) > 0 && (prior == nil || !reflect.DeepEqual(g.TaskLinks, prior.TaskLinks)) {
			e.Kind = "task_linked"
			e.Signals = append(e.Signals, e.Kind)
			for i, link := range g.TaskLinks {
				if prior == nil || i >= len(prior.TaskLinks) || !reflect.DeepEqual(link, prior.TaskLinks[i]) {
					e.TaskID = link.TaskID
					break
				}
			}
		}
		if len(g.Runs) > 0 && (prior == nil || !reflect.DeepEqual(g.Runs, prior.Runs)) {
			e.Kind = "run_changed"
			e.Signals = append(e.Signals, e.Kind)
			for i, r := range g.Runs {
				if prior == nil || i >= len(prior.Runs) || !reflect.DeepEqual(r, prior.Runs[i]) {
					e.RunID = r.RunID
					if r.TaskID != "" {
						e.TaskID = r.TaskID
					}
					break
				}
			}
		}
		if len(g.Deliveries) > 0 && (prior == nil || !reflect.DeepEqual(g.Deliveries, prior.Deliveries)) {
			e.Kind = "delivery_changed"
			e.Signals = append(e.Signals, e.Kind)
			for i := range g.Deliveries {
				d := g.Deliveries[i]
				if prior != nil && i < len(prior.Deliveries) && reflect.DeepEqual(d, prior.Deliveries[i]) {
					continue
				}
				e.DeliveryID = d.ID
				if d.TaskID != "" {
					e.TaskID = d.TaskID
				}
				if d.Review != nil {
					e.DeliveryDecision = d.Review.Decision
					e.Signals = append(e.Signals, "delivery_"+d.Review.Decision)
				}
				break
			}
		}
		var q *Question
		if g.PendingQuestion != nil && (prior == nil || !reflect.DeepEqual(g.PendingQuestion, prior.PendingQuestion)) {
			q = g.PendingQuestion
		} else {
			for i := range g.QuestionHistory {
				if prior == nil || i >= len(prior.QuestionHistory) || !reflect.DeepEqual(g.QuestionHistory[i], prior.QuestionHistory[i]) {
					q = &g.QuestionHistory[i]
					break
				}
			}
		}
		if q != nil {
			e.Kind = "question_changed"
			e.Signals = append(e.Signals, e.Kind)
			e.QuestionID = q.ID
			e.QuestionStatus = q.Status
			e.Signals = append(e.Signals, "question_"+string(q.Status))
		}
		if len(g.Approvals) > 0 && (prior == nil || !reflect.DeepEqual(g.Approvals, prior.Approvals)) {
			e.Kind = "approval_changed"
			e.Signals = append(e.Signals, e.Kind)
			for i := range g.Approvals {
				a := g.Approvals[i]
				if prior != nil && i < len(prior.Approvals) && reflect.DeepEqual(a, prior.Approvals[i]) {
					continue
				}
				e.ApprovalID = a.ID
				e.ApprovalDecision = a.Decision
				e.Signals = append(e.Signals, "approval_"+string(a.Decision))
				break
			}
		}

		for i, d := range g.Deliveries {
			if prior != nil && i < len(prior.Deliveries) && reflect.DeepEqual(d, prior.Deliveries[i]) {
				continue
			}
			state := string(d.Status)
			if d.Review != nil {
				state = d.Review.Decision
			}
			e.Changes = append(e.Changes, LifecycleRef{"delivery", d.ID, d.GoalRevision, state})
		}
		for i, a := range g.Approvals {
			if prior != nil && i < len(prior.Approvals) && reflect.DeepEqual(a, prior.Approvals[i]) {
				continue
			}
			e.Changes = append(e.Changes, LifecycleRef{"approval", a.ID, a.GoalRevision, string(a.Decision)})
		}
		for i, q := range g.QuestionHistory {
			if prior != nil && i < len(prior.QuestionHistory) && reflect.DeepEqual(q, prior.QuestionHistory[i]) {
				continue
			}
			e.Changes = append(e.Changes, LifecycleRef{"question", q.ID, q.GoalRevision, string(q.Status)})
		}
		if g.PendingQuestion != nil && (prior == nil || !reflect.DeepEqual(g.PendingQuestion, prior.PendingQuestion)) {
			q := g.PendingQuestion
			e.Changes = append(e.Changes, LifecycleRef{"question", q.ID, q.GoalRevision, string(q.Status)})
		}
		if st.LifecycleThrough == math.MaxUint64 {
			st.LifecycleGap = true
			continue
		}
		if !validLifecycleEvent(e, g) {
			st.LifecycleGap = true
			continue
		}
		st.LifecycleThrough++
		e.Seq = st.LifecycleThrough
		st.LifecycleEvents = append(st.LifecycleEvents, e)
	}
	if len(st.LifecycleEvents) > lifecycleEventLimit {
		st.LifecycleEvents = append([]LifecycleEvent(nil), st.LifecycleEvents[len(st.LifecycleEvents)-lifecycleEventLimit:]...)
		st.LifecycleGap = true
	}
}

const lifecycleEventLimit = 2048

func (st *persisted) loadLifecycle(events, through, gap json.RawMessage) {
	var bad bool
	if through != nil && (json.Unmarshal(through, &st.LifecycleThrough) != nil || string(through) == "null") {
		st.LifecycleThrough = 0
		bad = true
	}
	if gap != nil && (json.Unmarshal(gap, &st.LifecycleGap) != nil || string(gap) == "null") {
		bad = true
	}
	if events != nil && (json.Unmarshal(events, &st.LifecycleEvents) != nil || string(events) == "null") {
		bad = true
	}
	if bad || !st.validLifecycleHistory() {
		st.LifecycleEvents = nil
		st.LifecycleGap = true
	}
	if st.LifecycleThrough == 0 && len(st.Goals) > 0 {
		st.LifecycleGap = true
	}
}

func (st *persisted) validLifecycleHistory() bool {
	n := uint64(len(st.LifecycleEvents))
	if n > lifecycleEventLimit || n > st.LifecycleThrough || (!st.LifecycleGap && n != st.LifecycleThrough) {
		return false
	}
	first := st.LifecycleThrough - n + 1
	revisions := make(map[string]uint64)
	for i, e := range st.LifecycleEvents {
		if e.Seq != first+uint64(i) || e.GoalRevision < revisions[e.GoalID] || !validLifecycleEvent(e, st.goalHistory(e.GoalID)) {
			return false
		}
		revisions[e.GoalID] = e.GoalRevision
	}
	return true
}

func validLifecycleEvent(e LifecycleEvent, g *Goal) bool {
	if g == nil || e.GoalID != g.ID || e.GoalRevision == 0 || e.GoalRevision > g.Revision || !e.Status.Known() {
		return false
	}
	if e.GoalRevision == g.Revision && (e.Status != g.Status || !e.OccurredAt.Equal(g.UpdatedAt)) {
		return false
	}
	if e.TaskID != "" && (!idPattern.MatchString(e.TaskID) || !slices.ContainsFunc(g.TaskLinks, func(l TaskLink) bool { return l.TaskID == e.TaskID })) {
		return false
	}
	if e.RunID != "" && (!idPattern.MatchString(e.RunID) || findRunIndex(g, e.RunID) < 0) {
		return false
	}

	if e.DeliveryDecision != "" && e.DeliveryDecision != DeliveryAccepted && e.DeliveryDecision != DeliveryReturned {
		return false
	}
	qStatus := string(e.QuestionStatus)
	aDecision := string(e.ApprovalDecision)
	if !validLifecycleRef(g, e.GoalRevision, LifecycleRef{Kind: "delivery", ID: e.DeliveryID, State: e.DeliveryDecision}) ||
		!validLifecycleRef(g, e.GoalRevision, LifecycleRef{Kind: "question", ID: e.QuestionID, State: qStatus}) ||
		!validLifecycleRef(g, e.GoalRevision, LifecycleRef{Kind: "approval", ID: e.ApprovalID, State: aDecision}) {
		return false
	}
	for _, ref := range e.Changes {
		if ref.GoalRevision == 0 || ref.ID == "" || ref.State == "" || !validLifecycleRef(g, e.GoalRevision, ref) {
			return false
		}
	}
	return validLifecycleSignals(e)
}

func validLifecycleRef(g *Goal, revision uint64, ref LifecycleRef) bool {
	if ref.ID == "" {
		return ref.State == ""
	}
	if !idPattern.MatchString(ref.ID) || ref.GoalRevision > revision {
		return false
	}
	latest := revision == g.Revision
	matchesRevision := func(r uint64) bool { return r <= revision && (ref.GoalRevision == 0 || ref.GoalRevision == r) }
	switch ref.Kind {
	case "delivery":
		return slices.ContainsFunc(g.Deliveries, func(d Delivery) bool {
			if d.ID != ref.ID || !matchesRevision(d.GoalRevision) {
				return false
			}
			switch ref.State {
			case "":
				return ref.GoalRevision == 0
			case string(DeliveryDraft), string(DeliveryReady):
				return !latest || d.Review == nil && ref.State == string(d.Status)
			case string(DeliverySuperseded):
				return ref.GoalRevision != 0 && (d.Status == DeliverySuperseded || !latest && d.Status == DeliveryWithdrawn)
			case string(DeliveryWithdrawn):
				return ref.GoalRevision != 0 && d.Status == DeliveryWithdrawn
			case DeliveryAccepted, DeliveryReturned:
				return d.Review != nil && ref.State == d.Review.Decision
			default:
				return false
			}
		})
	case "question":
		matches := func(q Question) bool {
			return q.ID == ref.ID && matchesRevision(q.GoalRevision) &&
				(ref.State == string(QuestionPending) && (!latest || q.Status == QuestionPending) ||
					validTerminalQuestionState(q.Status) && ref.State == string(q.Status))
		}
		return (g.PendingQuestion != nil && matches(*g.PendingQuestion)) || slices.ContainsFunc(g.QuestionHistory, matches)
	case "approval":
		return slices.ContainsFunc(g.Approvals, func(a ApprovalRecord) bool {
			if a.ID != ref.ID || !matchesRevision(a.GoalRevision) {
				return false
			}
			switch ApprovalDecision(ref.State) {
			case ApprovalPending:
				return !latest || a.Decision == ApprovalPending
			case ApprovalApproved, ApprovalRejected, ApprovalCanceled, ApprovalExpired:
				return ref.State == string(a.Decision)
			default:
				return false
			}
		})
	default:
		return false
	}
}

func validTerminalQuestionState(state QuestionStatus) bool {
	switch state {
	case QuestionAnswered, QuestionCanceled, QuestionExpired, QuestionSuperseded:
		return true
	default:
		return false
	}
}

func validLifecycleSignals(e LifecycleEvent) bool {
	if len(e.Signals) == 0 || e.Signals[0] != "goal_changed" && (e.Signals[0] != "goal_created" || e.GoalRevision != 1) {
		return false
	}
	allowed := []string{e.Signals[0], "goal_" + string(e.Status), "task_linked", "run_changed", "delivery_changed", "question_changed", "approval_changed"}
	if e.QuestionStatus != "" {
		allowed = append(allowed, "question_"+string(e.QuestionStatus))
	}
	if e.ApprovalDecision != "" {
		allowed = append(allowed, "approval_"+string(e.ApprovalDecision))
	}
	if e.DeliveryDecision != "" {
		allowed = append(allowed, "delivery_"+e.DeliveryDecision)
	}
	lastKind := e.Signals[0]
	for i, signal := range e.Signals {
		if !slices.Contains(allowed, signal) || slices.Contains(e.Signals[:i], signal) {
			return false
		}
		switch signal {
		case "task_linked", "run_changed", "delivery_changed", "question_changed", "approval_changed":
			lastKind = signal
		}
	}
	return e.Kind == lastKind &&
		(!slices.Contains(e.Signals, "task_linked") || e.TaskID != "") &&
		(e.QuestionStatus == "" || slices.Contains(e.Signals, "question_"+string(e.QuestionStatus))) &&
		(e.ApprovalDecision == "" || slices.Contains(e.Signals, "approval_"+string(e.ApprovalDecision))) &&
		(e.DeliveryDecision == "" || slices.Contains(e.Signals, "delivery_"+e.DeliveryDecision)) &&
		(e.RunID != "") == slices.Contains(e.Signals, "run_changed") &&
		(e.DeliveryID != "") == slices.Contains(e.Signals, "delivery_changed") &&
		(e.QuestionID != "") == slices.Contains(e.Signals, "question_changed") &&
		(e.ApprovalID != "") == slices.Contains(e.Signals, "approval_changed")
}
