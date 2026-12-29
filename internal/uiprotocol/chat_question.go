package uiprotocol

// 草稿期结构化提问协议（ChatOut.DraftQuestion 与 ChatSendArgs.DraftAnswer）：
// 仅在默认顾问提议模式（ChatGoalAdviser）且对端显式声明 supports_draft_question=true 的当前视图生效；
// 旧视图（修订 1）或未声明 supports_draft_question 的客户端绝不收到 draft_question，也不被要求结构化回答。
// 草稿问题复用 BoardQuestion（ID、QuestionRevision、Options、Purpose 等结构），GoalID 为空且 GoalRevision 为 0，
// 仅限 single、multi、text 三类普通业务澄清；严禁凭据（secret）、评分（score）或伪审批。

// ChatDraftAnswer 是对当前草稿待答问题（ChatOut.DraftQuestion）的结构化答复或取消载荷。
// 必须与 ChatSendArgs.Text 及 WorkOfferID 互斥（不可混用），且仅限原会话与当前有效草稿问题。
// 回答任何草稿问题仅用于需求澄清，绝不授予工具权限、文件写入、对外发送或目标立项确认。
type ChatDraftAnswer struct {
	QuestionID       string   `json:"question_id"`
	QuestionRevision uint64   `json:"question_revision"`
	OptionIDs        []string `json:"option_ids,omitempty"`
	Text             string   `json:"text,omitempty"`
	Cancel           bool     `json:"cancel,omitempty"`
}
