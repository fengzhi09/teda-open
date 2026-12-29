package uiprotocol

import (
	"slices"
	"time"
)

// 受控动作与套件交付核验的显式模式枚举。
const (
	// InteractionDeliveryModeCodingPreview 表示编程交付独立副本商品卡预览与冻结补丁的只读核验。
	InteractionDeliveryModeCodingPreview = "coding_preview"
	// InteractionDeliveryModePresalesPractice 表示获准单店有效客服草稿填入指定已绑定练习窗口（仅填充、不发送、证据不记正文）。
	InteractionDeliveryModePresalesPractice = "presales_practice"
)

// 交付独立外部验证状态枚举（与原套件交付状态严格分离，不覆盖原交付验收历史）。
const (
	InteractionDeliveryVerifyNotVerified     = "not_verified"
	InteractionDeliveryVerifyPendingApproval = "pending_approval"
	InteractionDeliveryVerifyRunning         = "running"
	InteractionDeliveryVerifyVerified        = "verified"
	InteractionDeliveryVerifyMismatch        = "mismatch"
	InteractionDeliveryVerifyFailed          = "failed"
	InteractionDeliveryVerifyBlocked         = "blocked"
	InteractionDeliveryVerifyNeedsReconcile  = "needs_reconcile"
	InteractionDeliveryVerifyStale           = "stale"
)

// InteractionDeliveryModes 是全部支持的显式交付核验模式。
var InteractionDeliveryModes = []string{
	InteractionDeliveryModeCodingPreview,
	InteractionDeliveryModePresalesPractice,
}

// IsInteractionDeliveryMode 报告模式字符串是否属于支持的交付核验模式集合。
func IsInteractionDeliveryMode(mode string) bool {
	return slices.Contains(InteractionDeliveryModes, mode)
}

// InteractionDeliveryVerifyRequest 是客户端（TUI/Web/工具）发起的显式交付核验请求。
// 客户端只能声明核验模式与可选的期望交付护栏；交付 ID/版本/摘要、冻结补丁、独立副本预览 URL 与客服对客正文
// 全部由服务端从真实目标实时解析并绑定，禁止界面伪造绑定或注入核验内容。
type InteractionDeliveryVerifyRequest struct {
	Mode            string `json:"mode"`
	DeliveryID      string `json:"delivery_id,omitempty"`
	DeliveryVersion int    `json:"delivery_version,omitempty"`
	// PreviewPath 仅用于 coding_preview：可选指定独立副本内的相对商品卡 HTML 路径（禁止绝对路径、.. 或任意 URL）。
	PreviewPath string `json:"preview_path,omitempty"`
}

// InteractionDeliveryBinding 是服务端从真实目标解析并持久冻结到提案、批准摘要与回执中的交付绑定。
// 绝不包含客服对客草稿正文、内部依据、宿主机路径或任何凭据。
type InteractionDeliveryBinding struct {
	Mode            string `json:"mode"`
	DeliveryID      string `json:"delivery_id"`
	DeliveryVersion int    `json:"delivery_version"`
	DeliveryKind    string `json:"delivery_kind"`
	SuiteID         string `json:"suite_id,omitempty"`
	SuiteRevision   string `json:"suite_revision,omitempty"`
	GoalID          string `json:"goal_id"`
	WorkspaceID     string `json:"workspace_id"`
	TaskID          string `json:"task_id,omitempty"`
	SourceRunID     string `json:"source_run_id,omitempty"`
	CandidateID     string `json:"candidate_id,omitempty"`
	ApplyID         string `json:"apply_id,omitempty"`
	ContentDigest   string `json:"content_digest"`
	PatchDigest     string `json:"patch_digest,omitempty"`
	VerifierDigest  string `json:"verifier_digest,omitempty"`
	PreviewDigest   string `json:"preview_digest,omitempty"`
	PreviewPath     string `json:"preview_path,omitempty"`
	PreviewURL      string `json:"preview_url,omitempty"`
	SourceRevision  string `json:"source_revision,omitempty"`
	Store           string `json:"store,omitempty"`
	PracticeWindow  bool   `json:"practice_window,omitempty"`
	Summary         string `json:"summary,omitempty"`
}

// InteractionDeliveryVerification 为 TUI 与 Web 同步提供按交付版本聚合的只读状态视图，
// 清晰区分原套件交付态与独立外部验证态；证据不一致时显式标记 Mismatch，绝不覆盖原套件历史或增加套件调用计数。
type InteractionDeliveryVerification struct {
	// --- 原交付权威信息（只读投影自 goalbook.Delivery）---
	DeliveryID      string `json:"delivery_id"`
	DeliveryVersion int    `json:"delivery_version"`
	DeliveryKind    string `json:"delivery_kind"`
	DeliveryStatus  string `json:"delivery_status"`
	DeliverySummary string `json:"delivery_summary,omitempty"`
	SuiteID         string `json:"suite_id,omitempty"`
	TaskID          string `json:"task_id,omitempty"`
	SourceRunID     string `json:"source_run_id,omitempty"`
	CandidateID     string `json:"candidate_id,omitempty"`
	PatchDigest     string `json:"patch_digest,omitempty"`
	Store           string `json:"store,omitempty"`
	IsLatest        bool   `json:"is_latest"`

	// --- 独立外部验证信息（来自受控动作引擎提案/回执）---
	Mode                  string     `json:"mode,omitempty"`
	VerificationStatus    string     `json:"verification_status"`
	EffectStatus          string     `json:"effect_status,omitempty"`
	Mismatch              bool       `json:"mismatch,omitempty"`
	MismatchReason        string     `json:"mismatch_reason,omitempty"`
	Summary               string     `json:"summary,omitempty"`
	LatestProposalID      string     `json:"latest_proposal_id,omitempty"`
	LatestProposalStatus  string     `json:"latest_proposal_status,omitempty"`
	LatestReceiptID       string     `json:"latest_receipt_id,omitempty"`
	LatestReceiptStatus   string     `json:"latest_receipt_status,omitempty"`
	EvidenceIDs           []string   `json:"evidence_ids,omitempty"`
	CheckedAt             *time.Time `json:"checked_at,omitempty"`
	PreservesSuiteHistory bool       `json:"preserves_suite_history"`
	SuiteCallCountDelta   int        `json:"suite_call_count_delta"`
}
