package uiprotocol

// UnavailableCapability 记录一个已登记但当前不提供的能力。
type UnavailableCapability struct {
	FuncName string `json:"func_name"`
	Reason   string `json:"reason"`
}

// CapabilitiesOut 是 ui.capabilities.get 的输出。
type CapabilitiesOut struct {
	Base
	Semantic          SemanticCapabilities     `json:"semantic"`
	Knowledge         KnowledgeCapabilities    `json:"knowledge"`
	WorkspaceLabel    string                   `json:"workspace_label"`
	Workspace         *WorkspaceIdentityOut    `json:"workspace,omitempty"`
	Resources         []string                 `json:"resources"`
	Functions         []string                 `json:"functions"`
	InitialSourceRefs []string                 `json:"initial_source_refs"`
	Unavailable       []UnavailableCapability  `json:"unavailable"`
	Notes             []string                 `json:"notes"`
	Tasks             TasksCapabilities        `json:"tasks"`
	Chat              ChatCapabilities         `json:"chat"`
	BSPWorkbenches    []BSPWorkbench           `json:"bsp_workbenches,omitempty"`
	Board             BoardCapabilities        `json:"board"`
	Interaction       *InteractionCapabilities `json:"interaction,omitempty"`
	Presales          *PresalesCapabilities    `json:"presales,omitempty"`
}

// SourceItem 是一个来源候选。source_ref 只能用于本实例的后续调用，label 仅用于显示。
type SourceItem struct {
	SourceRef    string   `json:"source_ref"`
	Resource     string   `json:"resource"`
	Provider     string   `json:"provider"`
	NativeID     string   `json:"native_id"`
	Title        string   `json:"title"`
	Label        string   `json:"label"`
	Capabilities []string `json:"capabilities"`
	Openable     bool     `json:"openable"`
}

// ProviderStatus 是一个来源提供方的列举状态。
type ProviderStatus struct {
	Provider string `json:"provider"`
	Status   string `json:"status"`
	Message  string `json:"message"`
	Partial  bool   `json:"partial"`
}

// SourcesListOut 是 ui.sources.list 的输出。
type SourcesListOut struct {
	Base
	Items         []SourceItem     `json:"items"`
	Providers     []ProviderStatus `json:"providers"`
	Partial       bool             `json:"partial"`
	PartialReason string           `json:"partial_reason"`
	NextCursor    string           `json:"next_cursor"`
}

// Ref 是一条证据引用。line 是来源原始定位，不是 UI 页码。
// CallIDRedacted 为真表示 call_id 已按结构凭据规则遮蔽，后台只能按 line 与 turn 精确匹配。
type Ref struct {
	Line           int    `json:"line"`
	Turn           int    `json:"turn"`
	CallID         string `json:"call_id"`
	CallIDRedacted bool   `json:"call_id_redacted,omitempty"`
}

// RelatedEntry 是关联记录的只读展示信息，不含完整正文。
type RelatedEntry struct {
	Ref     Ref    `json:"ref"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Summary string `json:"summary"`
	Status  string `json:"status"`
}

// Entry 是时间线上的一条记录，不含完整正文。
type Entry struct {
	CreatedAt   string         `json:"created_at,omitempty"` // 首次写入时的 UTC 时间。旧记录未知时省略。
	EntryID     string         `json:"entry_id"`
	Ref         Ref            `json:"ref"`
	Kind        string         `json:"kind"`
	Name        string         `json:"name"`
	Summary     string         `json:"summary"`
	Status      string         `json:"status"`
	SourceType  string         `json:"source_type"`
	HasBody     bool           `json:"has_body"`
	RelatedRefs []Ref          `json:"related_refs"`
	Related     []RelatedEntry `json:"related"`
}

// Gap 是一条来源资料缺口。
type Gap struct {
	Line    int    `json:"line"`
	Message string `json:"message"`
}

// Page 描述一次分页结果。Complete 只说明本页之后没有更多条目，不代表来源完整。
type Page struct {
	Entries    []Entry `json:"entries"`
	NextCursor string  `json:"next_cursor"`
	Complete   bool    `json:"complete"`
}

// SessionOpenOut 是 ui.session.open 的输出。
type SessionOpenOut struct {
	Base
	SnapshotRef   string     `json:"snapshot_ref"`
	ContentDigest string     `json:"content_digest"`
	LineKind      string     `json:"line_kind"`
	Bytes         int64      `json:"bytes"`
	Lines         int        `json:"lines"`
	Turns         int        `json:"turns"`
	TurnNumbers   []int      `json:"turn_numbers"`
	Source        SourceItem `json:"source"`
	GapCount      int        `json:"gap_count"`
	GapsPartial   bool       `json:"gaps_partial"`
	Gaps          []Gap      `json:"gaps"`
	Page          Page       `json:"page"`
}

// SessionTimelineOut 是 ui.session.timeline 的输出。
type SessionTimelineOut struct {
	Base
	SnapshotRef     string `json:"snapshot_ref"`
	Page            Page   `json:"page"`
	SourcePartial   bool   `json:"source_partial"`
	SourceGapsCount int    `json:"source_gaps_count"`
	// SelectedRef 在按 anchor_line 定位时返回被定位的引用；未定位时省略。
	SelectedRef *Ref `json:"selected_ref,omitempty"`
}

// Locator 是证据在来源中的原始定位。
type Locator struct {
	Resource string `json:"resource"`
	Provider string `json:"provider"`
	NativeID string `json:"native_id"`
	LineKind string `json:"line_kind"`
	Line     int    `json:"line"`
}

// SessionEvidenceOut 是 ui.session.evidence 的输出。
type SessionEvidenceOut struct {
	Base
	SnapshotRef   string  `json:"snapshot_ref"`
	Ref           Ref     `json:"ref"`
	Locator       Locator `json:"locator"`
	Kind          string  `json:"kind"`
	Name          string  `json:"name"`
	Summary       string  `json:"summary"`
	Body          string  `json:"body"`
	Partial       bool    `json:"partial"`
	PartialReason string  `json:"partial_reason"`
	Status        string  `json:"status"`
	SourceType    string  `json:"source_type"`
	ExitCode      *int    `json:"exit_code"`
	NoOutput      bool    `json:"no_output"`
	// RecoveryAvailable 说明该事件记录了恢复信息；RecoveryHint 只给不含宿主路径的只读说明。
	RecoveryAvailable bool           `json:"recovery_available"`
	RecoveryHint      string         `json:"recovery_hint"`
	Related           []RelatedEntry `json:"related"`
}

// ContentViewOut 是 ui.content.view 的输出。
type ContentViewOut struct {
	Base
	SourceRef     string `json:"source_ref"`
	Label         string `json:"label"`
	SizeBytes     int64  `json:"size_bytes"`
	Lines         int    `json:"lines"`
	Body          string `json:"body"`
	Partial       bool   `json:"partial"`
	PartialReason string `json:"partial_reason"`
}

// Finding 是一条诊断结论。
type Finding struct {
	Level  string `json:"level"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Refs   []Ref  `json:"refs"`
}

// DiagnosisLocalOut 是 ui.diagnosis.local 的输出。
type DiagnosisLocalOut struct {
	Base
	SnapshotRef   string    `json:"snapshot_ref"`
	SourceRef     string    `json:"source_ref"`
	ContentDigest string    `json:"content_digest"`
	Turn          int       `json:"turn"`
	Findings      []Finding `json:"findings"`
	Summary       string    `json:"summary"`
}

// SessionReleaseOut 是 ui.session.release 的输出。status 取 released 或 not_found。
type SessionReleaseOut struct {
	Base
	SnapshotRef string `json:"snapshot_ref"`
	Status      string `json:"status"`
}
