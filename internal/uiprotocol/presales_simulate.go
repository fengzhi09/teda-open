package uiprotocol

const FuncPresalesSimulate = "ui.presales.simulate"

// PresalesSimulateArgs 只包含当前模拟买家本批原话，无收件地址、授权令牌和工具参数。
type PresalesSimulateArgs struct {
	baseArgs
	ExpectedBackendInstanceID string   `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string   `json:"expected_workspace_id"`
	GoalID                    string   `json:"goal_id"`
	CommandID                 string   `json:"command_id"`
	Confirmed                 bool     `json:"confirmed"`
	Messages                  []string `json:"messages"`
}

// PresalesSimulateOut 的可发送标记只说明模拟草稿通过核对，不代表发送授权或送达。
type PresalesSimulateOut struct {
	Base
	WorkspaceID string             `json:"workspace_id"`
	GoalID      string             `json:"goal_id"`
	CommandID   string             `json:"command_id"`
	Draft       string             `json:"draft"`
	CanSend     bool               `json:"can_send"`
	Reason      string             `json:"reason"`
	Model       string             `json:"model"`
	ElapsedMS   int64              `json:"elapsed_ms"`
	Profession  *ProfessionVersion `json:"profession,omitempty"`
	TotalTokens int                `json:"total_tokens,omitempty"`
}
