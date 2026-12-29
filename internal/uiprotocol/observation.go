package uiprotocol

import "time"

const FuncObservationList = "ui.observation.list"

type ObservationSource string

const (
	ObservationTaskRuntime ObservationSource = "task_runtime"
	ObservationGoalbook    ObservationSource = "goalbook"
	ObservationFeedback    ObservationSource = "feedback"
)

// ObservationListArgs scopes one read to a managed project and one source.
type ObservationListArgs struct {
	RequestID                 string            `json:"request_id"`
	APIVersion                string            `json:"api_version"`
	ExpectedBackendInstanceID string            `json:"expected_backend_instance_id"`
	WorkspaceID               string            `json:"workspace_id"`
	WorkspaceRef              string            `json:"workspace_ref"`
	ProjectBinding            string            `json:"project_binding"`
	Source                    ObservationSource `json:"source"`
	// SourceBinding 绑定反馈授权与库。前半段是稳定授权摘要，后半段是本次来源摘要。
	SourceBinding string  `json:"source_binding,omitempty"`
	BindOnly      bool    `json:"bind_only,omitempty"`
	Cursor        string  `json:"cursor,omitempty"`
	Limit         int     `json:"limit,omitempty"`
	Snapshot      bool    `json:"snapshot,omitempty"`
	Advance       bool    `json:"advance,omitempty"`
	AfterSeq      uint64  `json:"after_seq,omitempty"`
	ThroughSeq    *uint64 `json:"through_seq,omitempty"`
}

// ObservationListOut returns a page at a fixed source watermark.
type ObservationListOut struct {
	Base
	WorkspaceID    string             `json:"workspace_id"`
	WorkspaceRef   string             `json:"workspace_ref"`
	ProjectBinding string             `json:"project_binding"`
	Source         ObservationSource  `json:"source"`
	SourceBinding  string             `json:"source_binding,omitempty"`
	Events         []ObservationEvent `json:"events"`
	NextCursor     string             `json:"next_cursor"`
	NextSeq        uint64             `json:"next_seq"`
	ThroughSeq     uint64             `json:"through_seq"`
	HasMore        bool               `json:"has_more"`
	HistoryGap     bool               `json:"history_gap"`
}

type ObservationEvent struct {
	Seq              uint64           `json:"seq"`
	OccurredAt       time.Time        `json:"occurred_at"`
	Action           string           `json:"action"`
	State            string           `json:"state,omitempty"`
	Reason           string           `json:"reason,omitempty"`
	Revision         uint64           `json:"revision,omitempty"`
	GoalID           string           `json:"goal_id,omitempty"`
	TaskID           string           `json:"task_id,omitempty"`
	RunID            string           `json:"run_id,omitempty"`
	DeliveryID       string           `json:"delivery_id,omitempty"`
	QuestionID       string           `json:"question_id,omitempty"`
	QuestionState    string           `json:"question_state,omitempty"`
	ApprovalID       string           `json:"approval_id,omitempty"`
	ApprovalDecision string           `json:"approval_decision,omitempty"`
	DeliveryDecision string           `json:"delivery_decision,omitempty"`
	WaitingApproval  bool             `json:"waiting_approval,omitempty"`
	WaitingBudget    bool             `json:"waiting_budget,omitempty"`
	Signals          []string         `json:"signals,omitempty"`
	Changes          []ObservationRef `json:"changes,omitempty"`
}

type ObservationRef struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
	State    string `json:"state"`
}
