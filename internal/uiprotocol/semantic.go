package uiprotocol

// 语义诊断（模型分析）两阶段流程使用的稳定错误码。
const (
	// CodeConsentRequired 表示提交时没有取得明确同意。
	CodeConsentRequired = "ConsentRequired"
	// CodePlanStale 表示 plan_ref 不存在、已消费、已过期或模型配置已变化。
	CodePlanStale = "PlanStale"
	// CodePlanMismatch 表示 plan_digest、displayed_refs 或范围与准备时不一致。
	CodePlanMismatch = "PlanMismatch"
	// CodeModelRejected 表示模型结论没有通过输出校验。
	CodeModelRejected = "ModelRejected"
)

// DiagnosisPrepareArgs 是 ui.diagnosis.prepare 的入参。
type DiagnosisPrepareArgs struct {
	baseArgs
	SnapshotRef string `json:"snapshot_ref"`
	Turn        int    `json:"turn"`
}

// DiagnosisSubmitArgs 是 ui.diagnosis.submit 的入参。
// displayed_refs 必须是准备时实际展示给用户的那一组引用，consent 必须为 true。
type DiagnosisSubmitArgs struct {
	baseArgs
	PlanRef       string `json:"plan_ref"`
	PlanDigest    string `json:"plan_digest"`
	DisplayedRefs []Ref  `json:"displayed_refs"`
	Consent       bool   `json:"consent"`
}

// SemanticDestination 是一次模型调用的安全目的地说明，不含路径、查询与凭据。
type SemanticDestination struct {
	Host        string `json:"host"`
	Model       string `json:"model"`
	ConfigStamp string `json:"config_stamp"`
}

// PlanScope 是本次计划覆盖的范围摘要。
type PlanScope struct {
	SnapshotRef   string `json:"snapshot_ref"`
	ContentDigest string `json:"content_digest"`
	Turn          int    `json:"turn"`
	LineKind      string `json:"line_kind"`
	RefCount      int    `json:"ref_count"`
	RequestBytes  int    `json:"request_bytes"`
}

// DiagnosisPrepareOut 是 ui.diagnosis.prepare 的输出。
type DiagnosisPrepareOut struct {
	Base
	PlanRef          string              `json:"plan_ref"`
	PlanDigest       string              `json:"plan_digest"`
	Destination      SemanticDestination `json:"destination"`
	DisplayedRefs    []Ref               `json:"displayed_refs"`
	Scope            PlanScope           `json:"scope"`
	ScopeSummary     string              `json:"scope_summary"`
	ExpiresInSeconds int                 `json:"expires_in_seconds"`
}

// DiagnosisSubmitOut 是 ui.diagnosis.submit 的输出。
type DiagnosisSubmitOut struct {
	Base
	PlanRef     string    `json:"plan_ref"`
	SnapshotRef string    `json:"snapshot_ref"`
	Turn        int       `json:"turn"`
	Findings    []Finding `json:"findings"`
	Summary     string    `json:"summary"`
	SentRefs    []Ref     `json:"sent_refs"`
}

// SemanticCapabilities 说明模型分析运行时当前的可用性，不含任何凭据。
type SemanticCapabilities struct {
	Base
	ModelConfigured bool `json:"model_configured"`
	MaxPlans        int  `json:"max_plans"`
	PlanTTLSeconds  int  `json:"plan_ttl_seconds"`
}
