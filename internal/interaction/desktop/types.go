// Package desktop 实现 TEDA B11 T48 Linux arm64 受限原生桌面操作驱动。
//
// 本包仅通过受限的独立 X11/AT-SPI 进程对受信宿主已绑定的单一非敏感原生窗口执行观察、
// 局部截图、授权聚焦、安全控件点击与非敏感草稿输入及前后重读验证。
//
// 严禁访问、枚举或操作未授权真实桌面；严禁全屏截图、读取剪贴板、操作密码框/终端、
// 凭据注入、跨窗口/跨目标操作或宣称支持未验证平台（如 macOS、Windows、Wayland）。
package desktop

import (
	"context"
	"time"

	"teda/internal/interaction"
)

const (
	// DefaultDriverID 是 Linux X11/AT-SPI 受限桌面驱动的默认标识。
	DefaultDriverID = "desktop-linux-x11"
	// DefaultDriverVersion 是当前驱动契约版本。
	DefaultDriverVersion = "0.6.0"
	// ValidatedPlatform 标明首验通过的目标平台架构，不外推宣称其他平台或真实用户桌面已验收。
	ValidatedPlatform = "linux/arm64"

	// DefaultCommandTimeout 是单次受限子进程操作的默认超时。
	DefaultCommandTimeout = 10 * time.Second
	// MaxCommandTimeout 是单次受限子进程操作的超时上限。
	MaxCommandTimeout = 60 * time.Second

	// DefaultMaxTextBytes 是非敏感草稿输入的最大字节上限。
	DefaultMaxTextBytes = 16 * 1024
	// DefaultMaxReadBytes 是只读回读片段的最大字节上限。
	DefaultMaxReadBytes = 64 * 1024
	// DefaultMaxScreenshotBytes 是单窗口局部截图的最大 PNG 字节上限。
	DefaultMaxScreenshotBytes = 8 * 1024 * 1024
)

// PlatformInfo 如实描述当前运行平台对受限原生桌面驱动的支持状态与边界。
type PlatformInfo struct {
	GOOS              string   `json:"goos"`
	GOARCH            string   `json:"goarch"`
	ValidatedPlatform string   `json:"validated_platform"`
	Supported         bool     `json:"supported"`
	BackendKind       string   `json:"backend_kind"`
	Limitations       []string `json:"limitations,omitempty"`
	Reason            string   `json:"reason,omitempty"`
}

// SessionConfig 显式配置受限显示会话。
// 驱动绝不隐式读取进程环境中的 DISPLAY/DBUS_SESSION_BUS_ADDRESS 以避免误触真实用户桌面。
type SessionConfig struct {
	// SessionType 必须为 "x11"；"wayland" 或空值均明确判为不可用。
	SessionType string `json:"session_type"`
	// Display 为显式 X11 显示名（如 ":99"）。
	Display string `json:"display"`
	// DBusAddress 为独立 DBus 会话总线地址（如 "unix:path=/tmp/.../session.bus"）。
	DBusAddress string `json:"dbus_address,omitempty"`
	// ATSPIBusAddress 为独立 AT-SPI 可访问性总线地址；配置后优先使用。
	ATSPIBusAddress string `json:"atspi_bus_address,omitempty"`
	// XAuthority 为可选 X11 认证文件路径。
	XAuthority string `json:"xauthority,omitempty"`
	// Isolated 标识该会话是否为完全隔离的 Xvfb + 独立 DBus 测试/实验会话。
	Isolated bool `json:"isolated"`
	// WorkDir 为受限子进程的隔离临时目录（用于 HOME/XDG_RUNTIME_DIR）。
	WorkDir string `json:"work_dir,omitempty"`
}

// ExplicitX11Session 构造显式 X11/AT-SPI 显示会话配置。
func ExplicitX11Session(display, dbusAddr, atspiAddr string, isolated bool) SessionConfig {
	return SessionConfig{
		SessionType:     "x11",
		Display:         display,
		DBusAddress:     dbusAddr,
		ATSPIBusAddress: atspiAddr,
		Isolated:        isolated,
	}
}

// Config 配置受限原生桌面驱动实例。
type Config struct {
	DriverID           string
	DriverVersion      string
	InstanceID         string
	Session            SessionConfig
	PythonExecutable   string
	CommandTimeout     time.Duration
	MaxTextBytes       int
	MaxReadBytes       int
	MaxScreenshotBytes int
	// Backend 可选注入受限后端（如单元测试合成后端）；为 nil 时按运行平台初始化。
	Backend Backend
	Now     func() time.Time
}

// BindWindowRequest 由受信宿主在用户选窗后发起，将目标上下文精确绑定到指定原生窗口身份。
type BindWindowRequest struct {
	GoalID          string              `json:"goal_id"`
	ContextID       string              `json:"context_id"`
	WindowID        string              `json:"window_id"`
	ExpectedAppID   string              `json:"expected_app_id,omitempty"`
	ExpectedPID     int                 `json:"expected_pid,omitempty"`
	ExpectedTitle   string              `json:"expected_title,omitempty"`
	GrantedScopes   []interaction.Scope `json:"granted_scopes"`
	AllowedControls []string            `json:"allowed_controls,omitempty"`
	AllowFocus      bool                `json:"allow_focus"`
	SelectedBy      interaction.Caller  `json:"selected_by"`
}

// WindowBinding 记录已通过受信宿主校验并冻结的原生窗口身份绑定。
type WindowBinding struct {
	BindingID          string                     `json:"binding_id"`
	GoalID             string                     `json:"goal_id"`
	ContextID          string                     `json:"context_id"`
	AppID              string                     `json:"app_id"`
	ProcessID          int                        `json:"process_id"`
	ProcessStartTicks  uint64                     `json:"process_start_ticks"`
	ProcessComm        string                     `json:"process_comm,omitempty"`
	WindowID           string                     `json:"window_id"`
	WindowTitle        string                     `json:"window_title,omitempty"`
	GrantedScopes      []interaction.Scope        `json:"granted_scopes"`
	AllowedControls    []string                   `json:"allowed_controls,omitempty"`
	AllowFocus         bool                       `json:"allow_focus"`
	SelectedBy         interaction.Caller         `json:"selected_by"`
	InitialObservation interaction.ObservationRef `json:"initial_observation"`
	BoundAt            time.Time                  `json:"bound_at"`
	Revoked            bool                       `json:"revoked"`
	RevokedAt          *time.Time                 `json:"revoked_at,omitempty"`
	RevokedReason      string                     `json:"revoked_reason,omitempty"`
}

// TargetRef 返回该绑定对应的标准 interaction.TargetRef。
func (b WindowBinding) TargetRef() interaction.TargetRef {
	return interaction.TargetRef{
		Kind:           interaction.TargetWindow,
		ContextID:      b.ContextID,
		AppID:          b.AppID,
		ProcessID:      b.ProcessID,
		WindowID:       b.WindowID,
		WindowTitle:    b.WindowTitle,
		ObservationRef: b.InitialObservation,
	}
}

// FocusRequest 请求在授权范围内聚焦已绑定的目标窗口。
// 若另一窗口当前持有焦点或目标窗口被遮挡，驱动将明确拒绝抢焦。
type FocusRequest struct {
	GoalID       string                `json:"goal_id"`
	GoalRevision string                `json:"goal_revision,omitempty"`
	ProjectID    string                `json:"project_id,omitempty"`
	Target       interaction.TargetRef `json:"target"`
}

// VerifyBindingRequest 请求驱动对单个已绑定原生窗口执行零副作用的实时身份与观察新鲜度核验。
type VerifyBindingRequest struct {
	GoalID          string                `json:"goal_id"`
	Target          interaction.TargetRef `json:"target"`
	RequiredScope   interaction.Scope     `json:"required_scope"`
	IncludeControls bool                  `json:"include_controls,omitempty"`
}

// SessionInfo 描述底层显示与可访问性会话探测结果。
type SessionInfo struct {
	Available      bool   `json:"available"`
	SessionType    string `json:"session_type"`
	Display        string `json:"display,omitempty"`
	ATSPIAvailable bool   `json:"atspi_available"`
	Reason         string `json:"reason,omitempty"`
}

// ControlSnapshot 描述单个原生控件的可访问性实时快照（绝不含密码框或终端正文）。
type ControlSnapshot struct {
	ControlID       string             `json:"control_id"`
	Role            string             `json:"role"`
	RawRole         string             `json:"raw_role,omitempty"`
	Locator         string             `json:"locator,omitempty"`
	Label           string             `json:"label,omitempty"`
	Description     string             `json:"description,omitempty"`
	Sensitive       bool               `json:"sensitive"`
	SensitiveReason string             `json:"sensitive_reason,omitempty"`
	Editable        bool               `json:"editable"`
	Enabled         bool               `json:"enabled"`
	Showing         bool               `json:"showing"`
	Visible         bool               `json:"visible"`
	Focused         bool               `json:"focused"`
	Checked         bool               `json:"checked"`
	ReadOnly        bool               `json:"read_only"`
	SupportsText    bool               `json:"supports_text"`
	SupportsEdit    bool               `json:"supports_edit"`
	SupportsAction  bool               `json:"supports_action"`
	Actions         []string           `json:"actions,omitempty"`
	States          []string           `json:"states,omitempty"`
	Bounds          interaction.Region `json:"bounds"`
	Text            string             `json:"text,omitempty"`
}

// WindowSnapshot 描述单个指定原生窗口的实时 X11 与 AT-SPI 快照。
type WindowSnapshot struct {
	Exists            bool               `json:"exists"`
	Viewable          bool               `json:"viewable"`
	WindowID          string             `json:"window_id"`
	AppID             string             `json:"app_id,omitempty"`
	WMClass           string             `json:"wm_class,omitempty"`
	WindowTitle       string             `json:"window_title,omitempty"`
	ProcessID         int                `json:"process_id"`
	ProcessStartTicks uint64             `json:"process_start_ticks"`
	ProcessComm       string             `json:"process_comm,omitempty"`
	Bounds            interaction.Region `json:"bounds"`
	Focused           bool               `json:"focused"`
	FocusedByOther    bool               `json:"focused_by_other"`
	FocusedWindowID   string             `json:"focused_window_id,omitempty"`
	Obscured          bool               `json:"obscured"`
	ObscuringWindows  []string           `json:"obscuring_windows,omitempty"`
	ATSPIAvailable    bool               `json:"atspi_available"`
	ATSPIMatched      bool               `json:"atspi_matched"`
	AmbiguousWindow   bool               `json:"ambiguous_window"`
	Controls          []ControlSnapshot  `json:"controls,omitempty"`
}

// InspectWindowRequest 请求底层后端仅检查指定单个窗口。
type InspectWindowRequest struct {
	WindowID           string `json:"window_id"`
	ExpectedPID        int    `json:"expected_pid,omitempty"`
	ExpectedStartTicks uint64 `json:"expected_start_ticks,omitempty"`
	IncludeControls    bool   `json:"include_controls"`
	MaxReadBytes       int    `json:"max_read_bytes,omitempty"`
}

// CaptureWindowRequest 请求底层后端截取指定窗口（或其内部局部区域）的 PNG 图像。
type CaptureWindowRequest struct {
	WindowID           string              `json:"window_id"`
	ExpectedPID        int                 `json:"expected_pid,omitempty"`
	ExpectedStartTicks uint64              `json:"expected_start_ticks,omitempty"`
	Region             *interaction.Region `json:"region,omitempty"`
	MaxBytes           int                 `json:"max_bytes,omitempty"`
}

// CapturedImage 表示窗口局部截图结果。
type CapturedImage struct {
	MediaType string `json:"media_type"`
	PNG       []byte `json:"png"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

// FocusWindowRequest 请求底层后端聚焦指定窗口（仅当无其他窗口持有焦点且未遮挡时允许）。
type FocusWindowRequest struct {
	WindowID           string `json:"window_id"`
	ExpectedPID        int    `json:"expected_pid,omitempty"`
	ExpectedStartTicks uint64 `json:"expected_start_ticks,omitempty"`
}

// ClickControlRequest 请求底层后端对指定窗口内的特定安全控件执行定向点击。
type ClickControlRequest struct {
	WindowID           string `json:"window_id"`
	ExpectedPID        int    `json:"expected_pid,omitempty"`
	ExpectedStartTicks uint64 `json:"expected_start_ticks,omitempty"`
	ControlID          string `json:"control_id"`
	ExpectedRole       string `json:"expected_role"`
}

// InputTextRequest 请求底层后端向指定窗口内的特定非敏感可编辑控件写入草稿。
type InputTextRequest struct {
	WindowID           string `json:"window_id"`
	ExpectedPID        int    `json:"expected_pid,omitempty"`
	ExpectedStartTicks uint64 `json:"expected_start_ticks,omitempty"`
	ControlID          string `json:"control_id"`
	ExpectedRole       string `json:"expected_role"`
	Text               string `json:"text"`
	ClearFirst         bool   `json:"clear_first"`
}

// BackendActionResult 返回底层定向控件动作的执行结论。
type BackendActionResult struct {
	Applied    bool   `json:"applied"`
	NotApplied bool   `json:"not_applied,omitempty"`
	Method     string `json:"method,omitempty"`
	Detail     string `json:"detail,omitempty"`
	ReadBack   string `json:"read_back,omitempty"`
	DriftCode  string `json:"drift_code,omitempty"`
}

// Backend 抽象受限底层窗口与控件访问实现（本机 X11/AT-SPI 独立子进程或测试合成后端）。
type Backend interface {
	Probe(ctx context.Context) (SessionInfo, error)
	InspectWindow(ctx context.Context, req InspectWindowRequest) (WindowSnapshot, error)
	CaptureWindow(ctx context.Context, req CaptureWindowRequest) (CapturedImage, error)
	FocusWindow(ctx context.Context, req FocusWindowRequest) (WindowSnapshot, error)
	ClickControl(ctx context.Context, req ClickControlRequest) (BackendActionResult, error)
	InputText(ctx context.Context, req InputTextRequest) (BackendActionResult, error)
	AbortInFlight() error
	Close() error
}
