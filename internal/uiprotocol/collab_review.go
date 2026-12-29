package uiprotocol

// FuncCollabReview 是协作复核的只读入口：调用方不带身份、路径、窗口或阈值，范围全部来自受信宿主配置。
const FuncCollabReview = "ui.collab.review"

// CollabReviewArgs 为空，调用者不能指定任何范围。
type CollabReviewArgs struct {
	baseArgs
}

// CollabReviewOut 只含固定码：本切片没有复核结论，授权后 status 只会是 not_ready，
// gaps 固定含 daily_seals_unavailable，反馈库尚未就绪时另加 feedback_not_ready；
// 不含指标、样本、原数据、文件地址或建议。
type CollabReviewOut struct {
	Base
	Status string   `json:"status"`
	Gaps   []string `json:"gaps"`
}

const (
	CollabReviewStatusNotReady           = "not_ready"
	CollabReviewGapDailySealsUnavailable = "daily_seals_unavailable"
	CollabReviewGapFeedbackNotReady      = "feedback_not_ready"
)
