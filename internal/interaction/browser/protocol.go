package browser

// workerReady 是 Python 工作进程启动就绪后输出的首行握手消息。
type workerReady struct {
	Ready                   bool   `json:"ready"`
	PID                     int    `json:"pid"`
	BrowserPID              int    `json:"browser_pid,omitempty"`
	PlaywrightVersion       string `json:"playwright_version,omitempty"`
	ChromiumVersion         string `json:"chromium_version,omitempty"`
	RouteWebSocketSupported bool   `json:"route_web_socket_supported,omitempty"`
	ErrorCode               string `json:"error_code,omitempty"`
	Error                   string `json:"error,omitempty"`
}

// rpcRequest 是 Go 发往受限 Python Worker 的封闭 NDJSON 指令。
type rpcRequest struct {
	ID     string         `json:"id"`
	Op     string         `json:"op"`
	Params map[string]any `json:"params,omitempty"`
}

// rpcResponse 是受限 Python Worker 返回的 NDJSON 响应。
type rpcResponse struct {
	ID               string         `json:"id"`
	OK               bool           `json:"ok"`
	ErrorCode        string         `json:"error_code,omitempty"`
	Error            string         `json:"error,omitempty"`
	NotApplied       bool           `json:"not_applied,omitempty"`
	PolicyBlock      bool           `json:"policy_block,omitempty"`
	ContextDiscarded bool           `json:"context_discarded,omitempty"`
	Stats            *blockStats    `json:"stats,omitempty"`
	Result           map[string]any `json:"result,omitempty"`
}

// blockStats 汇总单个上下文内的实时安全拦截统计。
type blockStats struct {
	Epoch               int      `json:"epoch,omitempty"`
	BlockedRequests     int      `json:"blocked_requests"`
	BlockedPopups       int      `json:"blocked_popups"`
	BlockedDialogs      int      `json:"blocked_dialogs"`
	BlockedDownloads    int      `json:"blocked_downloads"`
	BlockedFilechoosers int      `json:"blocked_filechoosers"`
	BlockedSubmits      int      `json:"blocked_submits,omitempty"`
	BlockedOrigins      []string `json:"blocked_origins,omitempty"`
	LastBlockReason     string   `json:"last_block_reason,omitempty"`
}

// pageSnapshot 是 Worker 返回的结构化脱敏页面与控件观察状态。
type pageSnapshot struct {
	ContextID        string         `json:"context_id"`
	SiteOrigin       string         `json:"site_origin"`
	URL              string         `json:"url"`
	Title            string         `json:"title"`
	Revision         string         `json:"revision"`
	Digest           string         `json:"digest"`
	TargetMatched    bool           `json:"target_matched"`
	ControlMatched   bool           `json:"control_matched"`
	Focused          bool           `json:"focused"`
	Obscured         bool           `json:"obscured"`
	ControlSensitive bool           `json:"control_sensitive"`
	DriftReason      string         `json:"drift_reason,omitempty"`
	TextExcerpt      string         `json:"text_excerpt,omitempty"`
	ControlInfo      *controlDetail `json:"control_info,omitempty"`
	Stats            blockStats     `json:"stats"`
	StorageClean     bool           `json:"storage_clean"`
	ObservedAtUnixMS int64          `json:"observed_at_unix_ms"`
}

type controlDetail struct {
	ControlID string `json:"control_id,omitempty"`
	Role      string `json:"role,omitempty"`
	Locator   string `json:"locator,omitempty"`
	Label     string `json:"label,omitempty"`
	Tag       string `json:"tag,omitempty"`
	InputType string `json:"input_type,omitempty"`
	Sensitive bool   `json:"sensitive,omitempty"`
	Visible   bool   `json:"visible,omitempty"`
	Enabled   bool   `json:"enabled,omitempty"`
	Obscured  bool   `json:"obscured,omitempty"`
	Checked   bool   `json:"checked,omitempty"`
	Text      string `json:"text,omitempty"`
	Value     string `json:"value,omitempty"`
}

type workerAssertionResult struct {
	ID         string `json:"id,omitempty"`
	Kind       string `json:"kind"`
	ControlID  string `json:"control_id,omitempty"`
	Passed     bool   `json:"passed"`
	Summary    string `json:"summary,omitempty"`
	ActualHash string `json:"actual_hash,omitempty"`
}
