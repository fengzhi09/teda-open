package uiprotocol

import "time"

// PresalesReplyReadArgs 是 ui.presales.reply.read 的严格入参。
// 只按当前目标、交付与资料版本读取同版正式原件，不接受路径、正文或额外选项。
type PresalesReplyReadArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id"`
	GoalID                    string `json:"goal_id"`
	GoalRevision              uint64 `json:"goal_revision"`
	GoalSpecRevision          uint64 `json:"goal_spec_revision"`
	DeliveryID                string `json:"delivery_id"`
	DeliveryVersion           int    `json:"delivery_version"`
	SourceRevision            string `json:"source_revision"`
	SourceDigest              string `json:"source_digest"`
	CommandID                 string `json:"command_id,omitempty"`
}

// PresalesReplyReadOut 是 ui.presales.reply.read 的只读输出，包含原始交付草稿正文。
type PresalesReplyReadOut struct {
	Base
	WorkspaceID      string    `json:"workspace_id"`
	CommandID        string    `json:"command_id"`
	GoalID           string    `json:"goal_id"`
	GoalRevision     uint64    `json:"goal_revision"`
	GoalSpecRevision uint64    `json:"goal_spec_revision"`
	DeliveryID       string    `json:"delivery_id"`
	DeliveryVersion  int       `json:"delivery_version"`
	SourceRevision   string    `json:"source_revision"`
	SourceDigest     string    `json:"source_digest"`
	ExpiresAt        time.Time `json:"expires_at"`
	Draft            string    `json:"draft"`
}
