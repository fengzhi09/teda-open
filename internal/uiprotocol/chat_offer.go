package uiprotocol

import "encoding/json"

// 顾问提议模式（backend.Config 开关开启）下，ui.chat.send/get/cancel 的当前视图输出可携带 ChatOut.GoalOffer：
// 它是模型给出的正式目标提议经后台严格校验后的只读投影，尚未创建目标，也未启动任何执行。
// 提议只能在受信界面展示并由用户再次授权后，经 ui.goals.preview / ui.goals.start 核实与启动；
// 旧视图（修订 1）绝不带出 goal_offer，对话转录与历史也绝不包含提议的原始 JSON。

// ChatGoalAssertionKind 是提议可携带的结构化可检查数据的枚举；其余取值一律拒绝。
const (
	// ChatGoalAssertionFileContains 要求相对路径文本文件包含 text。
	ChatGoalAssertionFileContains = "file_contains"
	// ChatGoalAssertionFileNotContains 要求相对路径文本文件不包含 text。
	ChatGoalAssertionFileNotContains = "file_not_contains"
	// ChatGoalAssertionJSONEquals 要求相对路径 JSON 文件在 json_path 处的值与 value 完全相等。
	ChatGoalAssertionJSONEquals = "json_equals"
	// ChatGoalAssertionFileRefs 要求相对路径 JSON 文件在 json_path（非空）处指向相对文件路径字符串数组，
	// 且每项都指向候选内的普通文件；text 与 value 必须省略。
	ChatGoalAssertionFileRefs = "file_refs"
	// ChatGoalAssertionJSExportEquals 要求相对路径 JS 模块导出名为 text 的单个函数，以 value.args 调用后
	// 的返回值与 value.expected 做 JSON 深比较；不得携带 json_path。该断言只在隔离验收容器内的固定子进程中
	// 执行，对话、终端与网页预览只展示数据，绝不运行项目代码。
	ChatGoalAssertionJSExportEquals = "js_export_equals"
)

// ChatGoalAssertion 是提议中一条受信界面展示、用户再次授权后才由验收器核对的结构化可检查数据。
// 只允许工程内干净相对路径；绝不包含命令、宿主路径、凭据或执行配置。
type ChatGoalAssertion struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
	Path string `json:"path"`
	// Text 供 file_contains 与 file_not_contains 表示逐字文本，供 js_export_equals 表示单个导出名；
	// json_equals 与 file_refs 必须省略。
	Text string `json:"text,omitempty"`
	// JSONPath 供 json_equals 与 file_refs 使用（均须非空）：从 JSON 文件根开始逐段取值，每段为对象键名。
	JSONPath []string `json:"json_path,omitempty"`
	// Value 供 json_equals 表示任意单个 JSON 值，供 js_export_equals 表示 {"args":[...],"expected":...}；
	// 其余类型必须省略。由后台保留原文，js_export_equals 的数值不经浮点转换。
	Value json.RawMessage `json:"value,omitempty"`
}

// ChatGoalOffer 是顾问模式下对一个正式目标的完整提议：不可猜的提议编号、目标草稿、实施步骤、
// 维度建议与可选验收数据。执行身份、套件和权限须经 ui.goals.preview 与 ui.goals.start 单独核对。
type ChatGoalOffer struct {
	// OfferID 绑定原会话、产出它的轮次与后台实例；新轮次、取消、失败或关闭都会使其失效，不可重放。
	OfferID string `json:"offer_id"`
	// CommandID 是产出该提议的 ui.chat.send 轮次编号。
	CommandID string `json:"command_id"`
	// ConversationRef 与 AgentRef 由后台从同一会话快照的受信字段投影填入，绝不可从模型输出解析。
	ConversationRef string `json:"conversation_ref,omitempty"`
	AgentRef        string `json:"agent_ref,omitempty"`
	// SourceGoalID and SourceGoalRevision come from a current, host-verified goal binding.
	SourceGoalID       string         `json:"source_goal_id,omitempty"`
	RetestSelectionID  string         `json:"retest_selection_id,omitempty"`
	SourceGoalRevision uint64         `json:"source_goal_revision,omitempty"`
	Draft              GoalStartDraft `json:"draft"`
	Steps              []string       `json:"steps,omitempty"`
	// TargetFiles is the proposed file list, checked against the assertion paths.
	TargetFiles []string `json:"target_files,omitempty"`
	// Dimensions 为模型给出的维度建议，可为零值；由用户核对，不是自动绑定。
	Dimensions BoardDimensions     `json:"dimensions"`
	Assertions []ChatGoalAssertion `json:"assertions,omitempty"`
	// Presales 为售前客服提议可选携带的结构化顾客需求（不含店铺授权与资料事实字段）。
	Presales *PresalesDemandArgs `json:"presales,omitempty"`
}
