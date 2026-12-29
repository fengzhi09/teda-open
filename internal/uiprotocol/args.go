package uiprotocol

// baseArgs 是每个新函数入参的公共字段。api_version 必填，request_id 用于请求关联。
type baseArgs struct {
	APIVersion string `json:"api_version"`
	RequestID  string `json:"request_id"`
}

// CapabilitiesArgs 是 ui.capabilities.get 的入参。
type CapabilitiesArgs struct{ baseArgs }

// SourcesListArgs 是 ui.sources.list 的入参。
type SourcesListArgs struct {
	baseArgs
	Resource string `json:"resource"`
	Query    string `json:"query"`
	Limit    int    `json:"limit"`
	Cursor   string `json:"cursor"`
}

// SessionOpenArgs 是 ui.session.open 的入参，只接受 source_ref。
type SessionOpenArgs struct {
	baseArgs
	SourceRef string `json:"source_ref"`
}

// SessionTimelineArgs 是 ui.session.timeline 的入参。
type SessionTimelineArgs struct {
	baseArgs
	SnapshotRef string `json:"snapshot_ref"`
	Turn        int    `json:"turn"`
	Query       string `json:"query"`
	Cursor      string `json:"cursor"`
	Limit       int    `json:"limit"`
	// AnchorLine 让后台在整份冻结时间线中定位该原始行号，并返回包含它的页。
	AnchorLine int `json:"anchor_line"`
}

// SessionEvidenceArgs 是 ui.session.evidence 的入参。
type SessionEvidenceArgs struct {
	baseArgs
	SnapshotRef string `json:"snapshot_ref"`
	Line        int    `json:"line"`
	Turn        int    `json:"turn"`
	CallID      string `json:"call_id"`
	// CallIDRedacted 表示 call_id 来自已遮蔽的 DTO，此时只按 line 与 turn 精确匹配。
	CallIDRedacted bool `json:"call_id_redacted"`
}

// ContentViewArgs 是 ui.content.view 的入参。
type ContentViewArgs struct {
	baseArgs
	SourceRef string `json:"source_ref"`
}

// DiagnosisLocalArgs 是 ui.diagnosis.local 的入参。
type DiagnosisLocalArgs struct {
	baseArgs
	SnapshotRef string `json:"snapshot_ref"`
	Turn        int    `json:"turn"`
}

// SessionReleaseArgs 是 ui.session.release 的入参。
type SessionReleaseArgs struct {
	baseArgs
	SnapshotRef string `json:"snapshot_ref"`
}

// Version 返回入参中的 api_version；入参缺失该字段时为空串。
func (a baseArgs) Version() string { return a.APIVersion }

// ID 返回入参中的 request_id。
func (a baseArgs) ID() string { return a.RequestID }
