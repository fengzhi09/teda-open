package uiprotocol

// 知识代理的纯数据类型。定义与 JSON 标签原样迁自 internal/knowledge，内核以类型别名引用同一份定义，
// 所以 MCP 入口的反射 schema、嵌入的显式合同与这里的 DTO 永远是同一个形状。本包不导入任何业务内核。

// KnowledgeSource 描述证据的来源定位与两个摘要：整体原文摘要与片段摘要。
type KnowledgeSource struct {
	SnapshotRef     string `json:"snapshot_ref"`
	UpstreamVersion string `json:"upstream_version"`
	Locator         string `json:"locator"`
	ContentDigest   string `json:"content_digest"`
	SpanDigest      string `json:"span_digest"`
}

// KnowledgeValidation 记录原文支持、专业正确与任务适用三个验证维度。
type KnowledgeValidation struct {
	SourceFaithfulness      string `json:"source_faithfulness"`
	ProfessionalCorrectness string `json:"professional_correctness"`
	TaskApplicability       string `json:"task_applicability"`
	RecordRef               string `json:"record_ref"`
}

// KnowledgeSearchInput 与合同 SearchInput 字段一致。
type KnowledgeSearchInput struct {
	APIVersion         string              `json:"api_version"`
	TaskID             string              `json:"task_id"`
	Purpose            string              `json:"purpose"`
	Query              string              `json:"query"`
	RequiredDimensions map[string][]string `json:"required_dimensions,omitempty"`
	ObjectScope        map[string]string   `json:"object_scope,omitempty"`
	AsOf               *string             `json:"as_of,omitempty"`
	ExcludeIDs         []string            `json:"exclude_ids,omitempty"`
	Limit              *int                `json:"limit,omitempty"`
	Cursor             *string             `json:"cursor,omitempty"`
	MaxOutputBytes     *int                `json:"max_output_bytes,omitempty"`
}

// KnowledgeFetchInput 与合同 FetchInput 字段一致。
type KnowledgeFetchInput struct {
	APIVersion     string  `json:"api_version"`
	TaskID         string  `json:"task_id"`
	Purpose        string  `json:"purpose"`
	EvidenceRef    string  `json:"evidence_ref"`
	ExpectedDigest string  `json:"expected_digest"`
	MaxOutputBytes *int    `json:"max_output_bytes,omitempty"`
	QueryView      *string `json:"query_view,omitempty"`
}

// KnowledgeHit 是搜索命中项。
type KnowledgeHit struct {
	EvidenceRef       string              `json:"evidence_ref"`
	ContextItemID     string              `json:"context_item_id"`
	Revision          int                 `json:"revision"`
	Title             string              `json:"title"`
	Excerpt           string              `json:"excerpt"`
	ExcerptTruncated  bool                `json:"excerpt_truncated"`
	Source            KnowledgeSource     `json:"source"`
	MatchedDimensions []string            `json:"matched_dimensions"`
	Reason            string              `json:"reason"`
	Validation        KnowledgeValidation `json:"validation"`
	Eligibility       string              `json:"eligibility"`
}

// KnowledgeView 固定本次查询看到的发布、索引、授权、治理、任务绑定与发送政策修订。
type KnowledgeView struct {
	QueryView              string `json:"query_view"`
	ReleaseRef             string `json:"release_ref"`
	IndexRevision          string `json:"index_revision"`
	GovernanceRevision     int    `json:"governance_revision"`
	AuthorizationRevision  int    `json:"authorization_revision"`
	TaskBindingRevision    int    `json:"task_binding_revision"`
	CheckedAt              string `json:"checked_at"`
	DeliveryPolicyRevision int    `json:"delivery_policy_revision"`
}

// KnowledgeSearchOutput 与合同 SearchOutput 字段一致。
type KnowledgeSearchOutput struct {
	APIVersion     string         `json:"api_version"`
	RequestID      string         `json:"request_id"`
	Status         string         `json:"status"`
	View           KnowledgeView  `json:"view"`
	Items          []KnowledgeHit `json:"items"`
	NextCursor     *string        `json:"next_cursor"`
	PartialReasons []string       `json:"partial_reasons"`
	Limitations    []string       `json:"limitations"`
}

// KnowledgeFetchOutput 与合同 FetchOutput 字段一致。
type KnowledgeFetchOutput struct {
	APIVersion  string              `json:"api_version"`
	RequestID   string              `json:"request_id"`
	EvidenceRef string              `json:"evidence_ref"`
	Text        string              `json:"text"`
	MimeType    string              `json:"mime_type"`
	Source      KnowledgeSource     `json:"source"`
	Validation  KnowledgeValidation `json:"validation"`
	Eligibility string              `json:"eligibility"`
	CheckedAt   string              `json:"checked_at"`
}

// KnowledgeSearchArgs 是 ui.knowledge.search 的入参。任务与用途取自后台启动配置，前端无权指定。
type KnowledgeSearchArgs struct {
	baseArgs
	Query string `json:"query"`
}

// KnowledgeFetchArgs 是 ui.knowledge.fetch 的入参：把检索返回的命中与本次查询的视图原样回传，由后台重新核验。
type KnowledgeFetchArgs struct {
	baseArgs
	Hit  KnowledgeHit  `json:"hit"`
	View KnowledgeView `json:"view"`
}

// KnowledgeCapabilities 是知识代理可公开的状态：只有是否已配置、任务、用途与目标主机，不含凭据或完整地址。
type KnowledgeCapabilities struct {
	Configured   bool   `json:"configured"`
	TaskID       string `json:"task_id"`
	Purpose      string `json:"purpose"`
	EndpointHost string `json:"endpoint_host"`
}

// KnowledgeSearchOut 是 ui.knowledge.search 的输出。Result 是知识服务原样返回的检索结果；
// Result.RequestID 属于知识服务，与外层 Base.RequestID 的 UI 请求可以不同。Base 由总路由注入。
type KnowledgeSearchOut struct {
	Base
	Result KnowledgeSearchOutput `json:"result"`
}

// KnowledgeFetchOut 是 ui.knowledge.fetch 的输出。Result 是知识服务原样返回的精读结果，不回显前端提交的命中。Base 由总路由注入。
type KnowledgeFetchOut struct {
	Base
	Result KnowledgeFetchOutput `json:"result"`
}
