package uiprotocol

import (
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// 总看板宿主草稿的输入入口与操作。
const (
	WebProjectDraftEntryBoard        = "board"
	WebProjectDraftEntryBoardNoGoal  = "board_no_goal"
	WebProjectDraftEntryBoardPending = "board_pending"

	WebProjectDraftOpRead    = "read"
	WebProjectDraftOpUpsert  = "upsert"
	WebProjectDraftOpDelete  = "delete"
	WebProjectDraftOpFreeze  = "freeze"
	WebProjectDraftOpRestore = "restore"
	WebProjectDraftOpRelease = "release"
	WebProjectDraftOpConsume = "consume"

	WebProjectDraftOpArmSend    = "arm_send"
	WebProjectDraftOpSendStatus = "send_status"
	WebProjectDraftOpRetrySend  = "retry_send"

	WebProjectDraftStateDraft = "draft"
	WebProjectDraftStateEmpty = "empty"

	WebProjectDraftSendUnknown   = "unknown"
	WebProjectDraftSendAccepted  = "accepted"
	WebProjectDraftSendRetryable = "retryable"

	WebProjectDraftMaxTextBytes = 32 << 10
)

var errWebProjectDraftRequest = errors.New("invalid web project draft request")

// WebProjectDraftRequest 是 Web 宿主短期内存草稿的读写请求。正文只走请求体，不进入 URL。
type WebProjectDraftRequest struct {
	InstanceID   string  `json:"instance_id"`
	WorkspaceID  string  `json:"workspace_id"`
	TabLocator   string  `json:"tab_locator"`
	Entry        string  `json:"entry"`
	AdvisorID    string  `json:"advisor_id"`
	GoalID       string  `json:"goal_id"`
	GoalRevision uint64  `json:"goal_revision"`
	Op           string  `json:"op"`
	CommandID    string  `json:"command_id,omitempty"`
	EditVersion  uint64  `json:"edit_version,omitempty"`
	Text         *string `json:"text,omitempty"`

	// arm_send 的原发送快照与路由绑定；原 ui.chat.send 参数只短期留在宿主内存，不写浏览器持久存储。
	InitialGoalID       string          `json:"initial_goal_id,omitempty"`
	InitialGoalRevision uint64          `json:"initial_goal_revision,omitempty"`
	TargetGoalID        string          `json:"target_goal_id,omitempty"`
	TargetGoalRevision  uint64          `json:"target_goal_revision,omitempty"`
	RouteRef            string          `json:"route_ref,omitempty"`
	ChatSend            json.RawMessage `json:"chat_send,omitempty"`
}

func DecodeWebProjectDraftRequest(raw []byte) (WebProjectDraftRequest, error) {
	if !utf8.Valid(raw) {
		return WebProjectDraftRequest{}, errWebProjectDraftRequest
	}
	var out WebProjectDraftRequest
	if err := DecodeStrict(raw, &out); err != nil {
		return WebProjectDraftRequest{}, errWebProjectDraftRequest
	}
	return out, nil
}

// WebProjectDraftOut 只包含已核验范围内的事实与只读读回结果，不包含任何授权凭据。
type WebProjectDraftOut struct {
	InstanceID    string                   `json:"instance_id"`
	WorkspaceID   string                   `json:"workspace_id"`
	Entry         string                   `json:"entry"`
	AdvisorID     string                   `json:"advisor_id"`
	GoalID        string                   `json:"goal_id"`
	GoalRevision  uint64                   `json:"goal_revision"`
	State         string                   `json:"state"`
	HasDraft      bool                     `json:"has_draft"`
	Text          string                   `json:"text,omitempty"`
	EditVersion   uint64                   `json:"edit_version"`
	UpdatedAt     string                   `json:"updated_at,omitempty"`
	ExpiresAt     string                   `json:"expires_at,omitempty"`
	CommandID     string                   `json:"command_id,omitempty"`
	RouteWindowID string                   `json:"route_window_id,omitempty"`
	Question      *WebProjectDraftQuestion `json:"question,omitempty"`
	Send          *WebProjectDraftSendOut  `json:"send,omitempty"`
}

// WebProjectDraftSendOut 只投影原命令的受理或待核对状态，不含正文、授权引用或原发送参数。
type WebProjectDraftSendOut struct {
	CommandID    string `json:"command_id"`
	GoalID       string `json:"goal_id,omitempty"`
	GoalRevision uint64 `json:"goal_revision,omitempty"`
	State        string `json:"state"`
	Retryable    bool   `json:"retryable,omitempty"`
}

// WebProjectDraftQuestion 只包含由原路由命令核验后的待补答投影。
type WebProjectDraftQuestion struct {
	Action     string            `json:"action"`
	QuestionID string            `json:"question_id"`
	Prompt     string            `json:"prompt"`
	Options    []GoalRouteOption `json:"options"`
}
