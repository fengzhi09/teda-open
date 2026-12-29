package uiprotocol

// PresalesStartReadArgs 是 ui.presales.start.read 的严格入参：只按命令和可选精确目标读取启动状态，
// 不接受正文、主体自报或执行选项。
type PresalesStartReadArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id"`
	CommandID                 string `json:"command_id"`
	GoalID                    string `json:"goal_id,omitempty"`
}

// PresalesStartReadOut 是 ui.presales.start.read 的唯一只读 DTO；不含模型原文或业务正文。
type PresalesStartReadOut struct {
	Base
	WorkspaceID      string `json:"workspace_id"`
	CommandID        string `json:"command_id"`
	State            string `json:"state"`
	GoalID           string `json:"goal_id,omitempty"`
	GoalRevision     uint64 `json:"goal_revision,omitempty"`
	GoalSpecRevision uint64 `json:"goal_spec_revision,omitempty"`
	ResultID         string `json:"result_id,omitempty"`
}

// 售前启动只读状态；未获受理、明确未派发、不确定与在途必须分开。
const (
	PresalesStartStateNotAccepted  = "not_accepted"
	PresalesStartStateUndispatched = "undispatched"
	PresalesStartStateUncertain    = "uncertain"
	PresalesStartStateInFlight     = "in_flight"
	PresalesStartStateCompleted    = "completed"
	PresalesStartStateTimeout      = "timeout"
	PresalesStartStateCanceled     = "canceled"
	PresalesStartStateFailed       = "failed"
)
