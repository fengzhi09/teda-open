package uiprotocol

import "encoding/json"

const (
	GoalsStartStreamMediaType = "application/x-ndjson"
	GoalsStartEventOpening    = "opening"
	GoalsStartEventResult     = "result"
	GoalsStartEventError      = "error"
)

// GoalsStartOpening 是同一已确认启动请求中的待审短草稿。
type GoalsStartOpening struct {
	InstanceID       string `json:"instance_id"`
	WorkspaceID      string `json:"workspace_id"`
	CommandID        string `json:"command_id"`
	GoalID           string `json:"goal_id"`
	GoalSpecRevision uint64 `json:"goal_spec_revision"`
	Draft            string `json:"draft"`
}

// GoalsStartOpeningEvent 是 NDJSON 流中的首句事件。
type GoalsStartOpeningEvent struct {
	Type string `json:"type"`
	GoalsStartOpening
}

// GoalsStartResultEvent 包含现有 ui.goals.start 的完整成功响应。
type GoalsStartResultEvent struct {
	Type   string          `json:"type"`
	Result json.RawMessage `json:"result"`
}

// GoalsStartErrorEvent 包含现有 ui.goals.start 的完整错误响应。
type GoalsStartErrorEvent struct {
	Type  string        `json:"type"`
	Error ErrorResponse `json:"error"`
}
