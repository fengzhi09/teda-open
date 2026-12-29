// Package l2config 负责 L2 共享后台的受信启动配置：登记 Agent 档位、工程、只读参考与固定验收器，
// 并在内存中把宿主现有凭据映射成容器环境。本包不保存、不输出任何凭据值。
package l2config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"teda/internal/backend"
	"teda/internal/execution"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/verification"
)

//go:embed launcher.mjs
var launcherFS embed.FS

// 固定取值。
const (
	// DefaultImage 是 P2 构建并经 P3 认证验证的固定镜像 ID（linux/arm64），本机构建，未推送。
	DefaultImage = "teda-l2@sha256:a52c9840a255a9f91c0f2a4578265b5175210c94262db1b04eb5ef69496a762c"
	// BootEnv 是每个档位都带的非秘密启动描述，容器内固定 launcher 据它写 tmpfs 配置。
	BootEnv = "TEDA_L2_BOOT"

	AgentMcode = "mcode"
	AgentCodex = "codex"
	AgentPi    = "pi"

	// NetworkBridge 表示显式授权 Docker bridge；它不是域名白名单。
	NetworkBridge = "bridge"
	NetworkNone   = "none"

	mcodeCLI = "/opt/l2/node_modules/@minimax-ai/code/cli.js"
	piCLI    = "pi"
	codexCLI = "/opt/l2/node_modules/@agentclientprotocol/codex-acp/dist/index.js"

	verifierCheckScript = "/checks/check.js"
)

var (
	pinnedImagePattern = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9._/-]*@)?sha256:[0-9a-f]{64}$`)
	bareDigestPattern  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	refPattern         = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	workspaceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// BoardWorkspaceConfig 显式固定共享后台的工作空间身份，与已登记的编码工程列表解耦。
// ID 用于稳定归属看板与授权，Label 为脱敏展示名，Root 为可选工作区目录。
type BoardWorkspaceConfig struct {
	ID    string `yaml:"id,omitempty"`
	Label string `yaml:"label,omitempty"`
	Root  string `yaml:"root,omitempty"`
}

// ResolvedWorkspace 是按受信配置解析出的固定工作空间身份；与编码工程列表严格分开。
type ResolvedWorkspace struct {
	ID           string
	Label        string
	Root         string
	Mode         string
	Explicit     bool
	LegacyProbes []backend.LegacyWorkspaceProbe
}

// ProfileConfig 是一个受信 Agent 档位在配置文件中的形态。
type ProfileConfig struct {
	Ref       string `yaml:"ref"`
	Agent     string `yaml:"agent"`
	Label     string `yaml:"label"`
	Model     string `yaml:"model"`
	ModelRef  string `yaml:"model_ref"`
	Provider  string `yaml:"provider"`
	Isolation string `yaml:"isolation,omitempty"`
	Image     string `yaml:"image"`
	Network   string `yaml:"network"`
	// CredentialStamp 是凭据源非秘密配置的不可逆指纹，由 init 写入；宿主供应商、端点或模型变化后不再匹配。
	CredentialStamp string `yaml:"credential_stamp"`
	// ProxyRoute 引用 proxy_routes 里的一条显式路由；Docker 下仅 Codex 可登记且须为 bridge。
	ProxyRoute string `yaml:"proxy_route"`
}

// ReadRootConfig 是一个只读参考目录。
type ReadRootConfig struct {
	Ref   string `yaml:"ref"`
	Label string `yaml:"label"`
	Path  string `yaml:"path"`
}

// WorkspaceConfig 是一个可写工程及其可选只读参考与显式绑定的验收器引用。
type WorkspaceConfig struct {
	RequiredEvidenceByVerifier map[string][]goalcheck.RequiredCheck `yaml:"required_evidence_by_verifier,omitempty"`
	EvidenceVerifiers          []verification.EvidenceVerifier      `yaml:"evidence_verifiers,omitempty"`
	Ref                        string                               `yaml:"ref"`
	Label                      string                               `yaml:"label"`
	Path                       string                               `yaml:"path"`
	ReadOnly                   []ReadRootConfig                     `yaml:"read_only"`
	VerifierRefs               []string                             `yaml:"verifier_refs,omitempty"`
	// ProtectedProjectVersion 可选：置 1 表示该原工程根受保护，尚无已验证隔离投影时拒绝涉及它的新派工。
	ProtectedProjectVersion int `yaml:"protected_project_version,omitempty"`
	// ProtectedProjectPaths 是保护版本下可选的、相对工程根的规范普通文件路径，精确排除在只读源清单之外。
	ProtectedProjectPaths []string `yaml:"protected_project_paths,omitempty"`
	// CandidateExport 显式启用该工程的固定 Android 候选导出绑定；为空时永远拒绝调用。
	CandidateExport *CandidateExportConfig `yaml:"candidate_export,omitempty"`
}

// CandidateExportConfig 固定登记验收器引用与摘要、不可变镜像摘要及可选只读工具链包根。
type CandidateExportConfig struct {
	VerifierRef    string `yaml:"verifier_ref"`
	VerifierDigest string `yaml:"verifier_digest"`
	Image          string `yaml:"image"`
	ToolchainRoot  string `yaml:"toolchain_root,omitempty"`
}

// CheckConfig 是固定验收的一项附加检查。
type CheckConfig struct {
	Name string   `yaml:"name"`
	Args []string `yaml:"args"`
}

// VerifierConfig 是固定验收档位在配置文件中的形态。
type VerifierConfig struct {
	Ref           string        `yaml:"ref"`
	Label         string        `yaml:"label"`
	WorkspaceRef  string        `yaml:"workspace_ref,omitempty"`
	WorkspaceRefs []string      `yaml:"workspace_refs,omitempty"`
	Image         string        `yaml:"image"`
	Argv          []string      `yaml:"argv"`
	ReadRoot      string        `yaml:"read_root"`
	AllowedPaths  []string      `yaml:"allowed_paths"`
	Checks        []CheckConfig `yaml:"checks"`
	// ExitOnly 为 true 时每项检查只以退出码判定；它参与验收档位摘要。
	ExitOnly bool `yaml:"exit_only"`
	// ManagedAssertions 仅由后台/宿主在系统自动首次创建固定断言验收器时写入，用户侧不得提交。
	// 它本身不构成授权：运行时仍须通过受管路径、固定 marker 与脚本内容的严格身份辨认。
	ManagedAssertions bool `yaml:"managed_assertions,omitempty"`
}

func (v VerifierConfig) declaredWorkspaceRefs() []string {
	if strings.TrimSpace(v.WorkspaceRef) != "" {
		return []string{strings.TrimSpace(v.WorkspaceRef)}
	}
	return v.WorkspaceRefs
}

// Config 是共享后台的受信启动配置。文件里只有引用、路径与固定参数，没有任何凭据。
type Config struct {
	Version   int                   `yaml:"version"`
	Workspace *BoardWorkspaceConfig `yaml:"workspace,omitempty"`
	Isolation string                `yaml:"isolation,omitempty"`
	BoxLite   *BoxLiteConfig        `yaml:"boxlite,omitempty"`
	// AdviserSandbox 可选：顾问/基础 Agent 的受信操作系统沙箱与边界配置（绝不套用 L2 权限或凭据）。
	AdviserSandbox *AdviserSandboxConfig `yaml:"adviser_sandbox,omitempty"`
	Image          string                `yaml:"image"`
	VerifierImage  string                `yaml:"verifier_image"`
	Network        string                `yaml:"network"`
	// DeadlineMaxSeconds 为可选的任务显式期限上限（秒）；0 表示不设后台上限。
	DeadlineMaxSeconds int `yaml:"deadline_max_seconds,omitempty"`
	// 复制预算：0 取内核默认（2000 个文件、单文件 4MiB、单树 64MiB）。这组键同时用于开工扫描、
	// 基线与候选复制、独立复测、回执重查及验收档位摘要；调高与调低都按配置生效。
	CopyMaxFiles      int   `yaml:"copy_max_files"`
	CopyMaxFileBytes  int64 `yaml:"copy_max_file_bytes"`
	CopyMaxTotalBytes int64 `yaml:"copy_max_total_bytes"`
	// EventBudget 为可选的每任务显式事件次数上限；0 表示不设默认次数上限。
	EventBudget int `yaml:"event_budget,omitempty"`
	// ACP 执行层保护限额。0 取默认值；这些值是防失控的技术保护，不是产品配额。
	// 调高 acp_total_byte_limit / acp_notification_text_limit 前应确认宿主内存与状态目录预算；
	// 调高 max_observed_subagents 会按每个子会话最多 32 条消息、每条 2KiB 保留正文增加内存。
	ACPFrameLimit            int   `yaml:"acp_frame_limit,omitempty"`
	ACPTotalByteLimit        int64 `yaml:"acp_total_byte_limit,omitempty"`
	ACPNotificationTextLimit int64 `yaml:"acp_notification_text_limit,omitempty"`
	ACPEventTextLimit        int   `yaml:"acp_event_text_limit,omitempty"`
	MaxObservedSubagents     int   `yaml:"max_observed_subagents,omitempty"`
	// PermissionTimeoutSeconds 是单次权限等候上限（秒）。执行器与任务运行时共用该值；
	// 0 时执行器取 10 分钟、任务运行时取自身默认 5 分钟。
	PermissionTimeoutSeconds int `yaml:"permission_timeout_seconds,omitempty"`
	// L2PermissionMode 控制隔离执行期内 L2/L1 工具调用（ACP session/request_permission）的授权模式。
	// 缺省或 auto/yolo/full：默认自动放行，仅命中黑名单拒绝；ask/manual：非黑名单仍交人工单次确认。
	L2PermissionMode string `yaml:"l2_permission_mode,omitempty"`
	// L2PermissionBlacklist 为附加的 L2/L1 工具黑名单规则（支持 tool:/kind:/cmd:/path: 或纯规则串）。
	L2PermissionBlacklist []string `yaml:"l2_permission_blacklist,omitempty"`
	// L2PermissionDisableDefaultBlacklist 置 true 时停用内置默认安全黑名单（默认 false，内置黑名单生效）。
	L2PermissionDisableDefaultBlacklist bool `yaml:"l2_permission_disable_default_blacklist,omitempty"`
	// HandshakeTimeoutSeconds 是 initialize/session-new/模型选择的上限（秒）；0 取 2 分钟。
	HandshakeTimeoutSeconds int               `yaml:"handshake_timeout_seconds,omitempty"`
	Profiles                []ProfileConfig   `yaml:"profiles"`
	Workspaces              []WorkspaceConfig `yaml:"workspaces"`
	Verifiers               []VerifierConfig  `yaml:"verifiers"`
	// ProxyRoutes 是显式登记的受控出网路由；为空时后台不启动任何代理 listener。
	ProxyRoutes []ProxyRouteConfig `yaml:"proxy_routes"`

	path       string
	base       string
	sourceHash [sha256.Size]byte
}

// Path 返回配置文件的绝对路径。
func (c *Config) Path() string { return c.path }

// SourceHash identifies the exact configuration read by Load.
func (c *Config) SourceHash() [sha256.Size]byte { return c.sourceHash }

// Base 返回应用私有目录，runtime、artifacts、checks 是其下的兄弟目录。
func (c *Config) Base() string { return c.base }

func configErr(message string) error { return errors.New("l2config: " + message) }

// Load 读取并严格校验受信配置。错误只说明类别，不回显文件内容。
func Load(path string) (*Config, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, configErr("配置路径无法解析")
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, configErr("无法读取配置文件")
	}
	if len(data) > 1<<20 {
		return nil, configErr("配置文件超过 1MiB")
	}
	cfg := &Config{path: abs, base: filepath.Dir(abs), sourceHash: sha256.Sum256(data)}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return nil, configErr("配置不是合法 YAML，或含未知字段")
	}
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// maxDeadlineSeconds 是 time.Duration（int64 纳秒）可安全表示的最大整秒数，防止乘法溢出。
const maxDeadlineSeconds = math.MaxInt64 / int64(time.Second)

// 执行层限额默认值与拒绝上限。默认值与 internal/execution 保持一致；上限只拒绝会造成
// 明显内存风险或溢出的值，不是产品配额。
const (
	defaultACPFrameLimit            = 1 << 20
	defaultACPTotalByteLimit        = 64 << 20
	defaultACPNotificationTextLimit = 1 << 20
	defaultACPEventTextLimit        = 4096
	defaultMaxObservedSubagents     = 64
	defaultPermissionTimeoutSeconds = 600
	defaultHandshakeTimeoutSeconds  = 120

	maxACPFrameLimit            = 64 << 20
	maxACPTotalByteLimit        = 1 << 40
	maxACPNotificationTextLimit = 1 << 30
	maxACPEventTextLimit        = 16 << 20
	maxConfigObservedSubagents  = 4096
)

func (c *Config) normalize() error {
	if c.Version != 1 {
		return configErr("version 必须为 1")
	}
	c.Isolation = strings.TrimSpace(c.Isolation)
	if !validIsolation(c.Isolation) {
		return configErr("isolation 只接受 boxlite 或 docker")
	}
	if c.Image == "" {
		c.Image = DefaultImage
	}
	if c.VerifierImage == "" {
		c.VerifierImage = c.Image
	}
	if c.Network == "" {
		c.Network = NetworkNone
	}
	switch {
	case !pinnedImagePattern.MatchString(c.Image), !pinnedImagePattern.MatchString(c.VerifierImage):
		return configErr("镜像必须固定为 sha256 摘要")
	case c.Network != NetworkBridge && c.Network != NetworkNone:
		return configErr("network 只接受 bridge 或 none")
	case c.DeadlineMaxSeconds < 0 || int64(c.DeadlineMaxSeconds) > maxDeadlineSeconds:
		return configErr("deadline_max_seconds 必须为非负整数且不能超出时长类型上限")
	case c.EventBudget < 0:
		return configErr("event_budget 必须为非负整数")
	case c.ACPFrameLimit < 0 || c.ACPFrameLimit > maxACPFrameLimit:
		return configErr("acp_frame_limit 必须为 0 到 67108864 之间的字节数")
	case c.ACPTotalByteLimit < 0 || c.ACPTotalByteLimit > maxACPTotalByteLimit:
		return configErr("acp_total_byte_limit 必须为 0 到 1099511627776 之间的字节数")
	case c.ACPNotificationTextLimit < 0 || c.ACPNotificationTextLimit > maxACPNotificationTextLimit:
		return configErr("acp_notification_text_limit 必须为 0 到 1073741824 之间的字节数")
	case c.ACPEventTextLimit < 0 || c.ACPEventTextLimit > maxACPEventTextLimit:
		return configErr("acp_event_text_limit 必须为 0 到 16777216 之间的字节数")
	case c.MaxObservedSubagents < 0 || c.MaxObservedSubagents > maxConfigObservedSubagents:
		return configErr("max_observed_subagents 必须为 0 到 4096 之间的整数")
	case c.PermissionTimeoutSeconds < 0 || int64(c.PermissionTimeoutSeconds) > maxDeadlineSeconds:
		return configErr("permission_timeout_seconds 必须为非负整数且不能超出时长类型上限")
	}
	if _, err := c.l2PermissionPolicy(); err != nil {
		return configErr("l2_permission_mode 或 l2_permission_blacklist 配置不合法（模式支持 auto/yolo/full 或 ask/manual）")
	}
	switch {
	case c.HandshakeTimeoutSeconds < 0 || int64(c.HandshakeTimeoutSeconds) > maxDeadlineSeconds:
		return configErr("handshake_timeout_seconds 必须为非负整数且不能超出时长类型上限")
	case c.CopyMaxFiles < 0 || c.CopyMaxFiles > 200000, c.CopyMaxFileBytes < 0 || c.CopyMaxFileBytes > 1<<30,
		c.CopyMaxTotalBytes < 0 || c.CopyMaxTotalBytes > 8<<30:
		return configErr("复制预算超出允许范围（copy_max_files≤200000、copy_max_file_bytes≤1GiB、copy_max_total_bytes≤8GiB）")
	}
	if c.Workspace != nil {
		c.Workspace.ID = strings.TrimSpace(c.Workspace.ID)
		c.Workspace.Label = strings.TrimSpace(c.Workspace.Label)
		c.Workspace.Root = strings.TrimSpace(c.Workspace.Root)
		if c.Workspace.ID == "" && c.Workspace.Root == "" {
			return configErr("workspace 必须至少指定 id 或 root")
		}
		if c.Workspace.ID != "" {
			if strings.Contains(c.Workspace.ID, "..") || !workspaceIDPattern.MatchString(c.Workspace.ID) {
				return configErr("workspace.id 不合法")
			}
		}
		if c.Workspace.Root != "" {
			if err := c.checkDir(c.Workspace.Root); err != nil {
				return err
			}
			if err := c.checkPrivate(c.Workspace.Root); err != nil {
				return err
			}
			if c.Workspace.ID == "" {
				c.Workspace.ID = WorkspaceIDForPath(c.Workspace.Root)
			}
		}
		if c.Workspace.Label == "" {
			if c.Workspace.Root != "" {
				c.Workspace.Label = filepath.Base(c.Workspace.Root)
			} else {
				c.Workspace.Label = c.Workspace.ID
			}
		}
	}
	routes := map[string]bool{}
	for _, rc := range c.ProxyRoutes {
		if _, err := normalizeProxyRoute(rc); err != nil {
			return err
		}
		if routes[rc.Ref] {
			return configErr("proxy_routes 的 ref 重复")
		}
		routes[rc.Ref] = true
	}
	seen := map[string]bool{}
	for i := range c.Profiles {
		p := &c.Profiles[i]
		p.Isolation = strings.TrimSpace(p.Isolation)
		if !validIsolation(p.Isolation) {
			return configErr("profile 的 isolation 只接受 boxlite 或 docker")
		}
		if p.Label == "" {
			p.Label = p.Ref
		}
		switch {
		case !refPattern.MatchString(p.Ref), seen["profile:"+p.Ref]:
			return configErr("profile 的 ref 不合法或重复")
		case p.Agent != AgentMcode && p.Agent != AgentCodex && p.Agent != AgentPi:
			return configErr("profile 的 agent 只接受 mcode、codex、pi（不支持 claude）")
		case p.Model == "" || p.ModelRef == "":
			return configErr("profile 必须显式写明 model 与 model_ref")
		case p.Agent == AgentMcode && ((p.Provider == "" && !isModelUnconfigured(p.Model, p.ModelRef)) || (p.Provider != "" && !refPattern.MatchString(p.Provider))):
			return configErr("mcode 档位必须写明 provider")
		case p.Network != "" && p.Network != NetworkBridge && p.Network != NetworkNone:
			return configErr("profile 的 network 只接受 bridge 或 none")
		}
		iso := c.ProfileIsolation(*p)
		switch iso {
		case IsolationBoxLite:
			if p.Agent != AgentMcode && p.Agent != AgentCodex {
				return configErr("boxlite 档位只接受 mcode 或 codex")
			}
			if p.Image != "" || p.ProxyRoute != "" ||
				(p.Network != "" && p.Network != NetworkNone) {
				return configErr("boxlite 档位的镜像和模型由宿主登记，来宾只能使用离线网络")
			}
		default:
			if p.Image != "" && !pinnedImagePattern.MatchString(p.Image) {
				return configErr("profile 的 image 必须固定为 sha256 摘要")
			}
			bridge, mode := profileNetwork(c, *p)
			if mode != NetworkBridge && mode != NetworkNone {
				return configErr("docker 档位的 network 只接受 bridge 或 none")
			}
			if p.ProxyRoute != "" {
				switch {
				case !routes[p.ProxyRoute]:
					return configErr("profile 的 proxy_route 必须先在 proxy_routes 登记")
				case p.Agent != AgentCodex:
					return configErr("只有 codex 档位可以登记 proxy_route")
				case !bridge:
					return configErr("登记 proxy_route 的档位必须使用 bridge 网络")
				}
			}
		}
		seen["profile:"+p.Ref] = true
	}
	seenPaths := map[string]bool{}
	for i := range c.Workspaces {
		w := &c.Workspaces[i]
		if w.Label == "" {
			w.Label = filepath.Base(w.Path)
		}
		if err := c.checkDir(w.Path); err != nil {
			return err
		}
		if w.ProtectedProjectVersion < 0 || w.ProtectedProjectVersion > 1 {
			return configErr("workspace 的 protected_project_version 只接受 1")
		}
		if len(w.ProtectedProjectPaths) > 0 && w.ProtectedProjectVersion == 0 {
			return configErr("workspace 的 protected_project_paths 仅在 protected_project_version 下允许")
		}
		if err := verification.ValidateSourceClonePolicy(verification.SourceClonePolicy{ExcludedFiles: w.ProtectedProjectPaths}); err != nil {
			return configErr("workspace 的 protected_project_paths 必须是干净、不重复的相对文件路径")
		}
		slices.Sort(w.ProtectedProjectPaths)
		if !refPattern.MatchString(w.Ref) || seen["workspace:"+w.Ref] {
			return configErr("workspace 的 ref 不合法或重复")
		}
		seen["workspace:"+w.Ref] = true
		canonPath := canonicalPath(w.Path)
		if seenPaths[canonPath] {
			return configErr("不同 workspace 不能重复登记同一目录")
		}
		seenPaths[canonPath] = true
		if err := c.checkPrivate(w.Path); err != nil {
			return err
		}
		seenWVer := map[string]bool{}
		for j, vRef := range w.VerifierRefs {
			vRef = strings.TrimSpace(vRef)
			w.VerifierRefs[j] = vRef
			if !refPattern.MatchString(vRef) || seenWVer[vRef] {
				return configErr("workspace 的 verifier_refs 含不合法或重复引用")
			}
			seenWVer[vRef] = true
		}
		for j := range w.ReadOnly {
			r := &w.ReadOnly[j]
			if r.Label == "" {
				r.Label = filepath.Base(r.Path)
			}
			if err := c.checkDir(r.Path); err != nil {
				return err
			}
			if !refPattern.MatchString(r.Ref) || seen["read:"+w.Ref+"/"+r.Ref] {
				return configErr("read_only 的 ref 不合法或重复")
			}
			seen["read:"+w.Ref+"/"+r.Ref] = true
			if err := c.checkPrivate(r.Path); err != nil {
				return err
			}
		}
	}
	for i := range c.Verifiers {
		v := &c.Verifiers[i]
		if v.Label == "" {
			v.Label = v.Ref
		}
		if v.Image == "" {
			v.Image = c.VerifierImage
		}
		v.WorkspaceRef = strings.TrimSpace(v.WorkspaceRef)
		if v.WorkspaceRef != "" && len(v.WorkspaceRefs) > 0 {
			return configErr("verifier 不能同时指定 workspace_ref 与 workspace_refs")
		}
		seenVWS := map[string]bool{}
		for j, wRef := range v.WorkspaceRefs {
			wRef = strings.TrimSpace(wRef)
			v.WorkspaceRefs[j] = wRef
			if !refPattern.MatchString(wRef) || seenVWS[wRef] {
				return configErr("verifier 的 workspace_refs 含不合法或重复引用")
			}
			seenVWS[wRef] = true
		}
		if v.WorkspaceRef != "" && !refPattern.MatchString(v.WorkspaceRef) {
			return configErr("verifier 的 workspace_ref 不合法")
		}
		switch {
		case !refPattern.MatchString(v.Ref), seen["verifier:"+v.Ref]:
			return configErr("verifier 的 ref 不合法或重复")
		case len(v.Argv) == 0:
			return configErr("verifier 必须固定 argv")
		case !pinnedImagePattern.MatchString(v.Image):
			return configErr("verifier 的 image 必须固定为 sha256 摘要")
		}
		seen["verifier:"+v.Ref] = true
		if err := c.checkDir(v.ReadRoot); err != nil {
			return err
		}
		// 旧版 init 的裸脚本路径依赖镜像 entrypoint；确认是测试树内普通文件后才规范为 node 加脚本的完整命令。
		argv, err := verification.NormalizeCheckArgv(v.Argv, v.ReadRoot)
		if err != nil {
			return configErr("verifier 的旧 argv [/checks/check.js] 在测试树内不是普通文件；请改为 argv: [node, /checks/check.js]，或用新目录重新运行 teda init")
		}
		v.Argv = argv
		if err := c.checkPrivate(v.ReadRoot); err != nil {
			return err
		}
		for _, p := range v.AllowedPaths {
			if p == "" || filepath.IsAbs(p) || p != filepath.ToSlash(filepath.Clean(p)) || strings.HasPrefix(p, "../") {
				return configErr("allowed_paths 只接受干净的相对路径")
			}
		}
		for _, ck := range v.Checks {
			if strings.TrimSpace(ck.Name) == "" {
				return configErr("verifier 的 check 必须有名称")
			}
		}
	}
	for i := range c.Workspaces {
		w := &c.Workspaces[i]
		if x := w.CandidateExport; x != nil {
			if !refPattern.MatchString(x.VerifierRef) || !slices.Contains(c.BoundVerifiers(w.Ref), x.VerifierRef) {
				return configErr("candidate_export 必须绑定当前工程已登记的验收器引用")
			}
			if !verification.IsSHA256Hex(x.VerifierDigest) {
				return configErr("candidate_export 的 verifier_digest 必须是 64 位小写十六进制摘要")
			}
			if !bareDigestPattern.MatchString(x.Image) {
				return configErr("candidate_export 的 image 必须是裸 sha256 镜像 ID（不含仓库引用）")
			}
			if x.ToolchainRoot != "" && (!filepath.IsAbs(x.ToolchainRoot) || filepath.Clean(x.ToolchainRoot) != x.ToolchainRoot || strings.ContainsAny(x.ToolchainRoot, " \t:,")) {
				return configErr("candidate_export 的 toolchain_root 必须是不含空白的干净绝对路径")
			}
			if err := c.checkPrivate(x.ToolchainRoot); x.ToolchainRoot != "" && err != nil {
				return err
			}
		}
	}
	if err := c.validateEvidenceVerifiers(); err != nil {
		return err
	}
	wsMap := make(map[string]WorkspaceConfig, len(c.Workspaces))
	for _, w := range c.Workspaces {
		wsMap[w.Ref] = w
	}
	verMap := make(map[string]VerifierConfig, len(c.Verifiers))
	for _, v := range c.Verifiers {
		verMap[v.Ref] = v
	}
	for _, w := range c.Workspaces {
		for _, vRef := range w.VerifierRefs {
			v, ok := verMap[vRef]
			if !ok {
				return configErr("workspace 引用的 verifier_ref 未登记")
			}
			vDeclared := v.declaredWorkspaceRefs()
			if len(vDeclared) > 0 && !slices.Contains(vDeclared, w.Ref) {
				return configErr("workspace 与 verifier 的绑定声明冲突")
			}
		}
	}
	for _, v := range c.Verifiers {
		for _, wRef := range v.declaredWorkspaceRefs() {
			w, ok := wsMap[wRef]
			if !ok {
				return configErr("verifier 引用的 workspace_ref 未登记")
			}
			if len(w.VerifierRefs) > 0 && !slices.Contains(w.VerifierRefs, v.Ref) {
				return configErr("workspace 与 verifier 的绑定声明冲突")
			}
		}
	}
	if err := validateAdviserSandboxConfig(c, routes); err != nil {
		return err
	}
	return nil
}

func (c *Config) validateEvidenceVerifiers() error {
	var exposed []string
	for _, w := range c.Workspaces {
		exposed = append(exposed, canonicalPath(w.Path))
		for _, root := range w.ReadOnly {
			exposed = append(exposed, canonicalPath(root.Path))
		}
	}
	for _, v := range c.Verifiers {
		exposed = append(exposed, canonicalPath(v.ReadRoot))
	}
	for wi := range c.Workspaces {
		w := &c.Workspaces[wi]
		seen := make(map[string]bool, len(w.EvidenceVerifiers))
		for i := range w.EvidenceVerifiers {
			verifier := &w.EvidenceVerifiers[i]
			if verifier.Validate() != nil || seen[verifier.Ref] || c.checkDir(verifier.ReceiptDir) != nil {
				return configErr("独立分项验收器登记无效、重复或回执目录不可读")
			}
			seen[verifier.Ref] = true
			verifier.ReceiptDir = canonicalPath(verifier.ReceiptDir)
			if slices.ContainsFunc(exposed, func(path string) bool { return overlaps(path, verifier.ReceiptDir) }) {
				return configErr("独立回执目录不能与工程、只读参考或测试树重叠")
			}
		}
		for ref, checks := range w.RequiredEvidenceByVerifier {
			if !slices.Contains(c.BoundVerifiers(w.Ref), ref) || len(checks) == 0 || goalcheck.ValidateRequiredChecks(checks) != nil {
				return configErr("域验收器的独立必验范围无效或未绑定本工程")
			}
			for _, check := range checks {
				if !slices.ContainsFunc(w.EvidenceVerifiers, func(v verification.EvidenceVerifier) bool { return v.Authorizes(check) }) {
					return configErr("必验分项不在本工程独立验收器的授权范围")
				}
			}
		}
	}
	return nil
}

func (c *Config) checkDir(path string) error {
	if !filepath.IsAbs(path) {
		return configErr("登记的路径必须是绝对路径")
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return configErr("登记的路径不是可读目录")
	}
	return nil
}

// checkPrivate 拒绝与后台私有状态目录互相包含的工程或测试树，内核在提交时也会再校验一次。
func (c *Config) checkPrivate(path string) error {
	for _, own := range []string{filepath.Join(c.base, "runtime"), filepath.Join(c.base, "artifacts")} {
		if overlaps(own, path) {
			return configErr("工程、只读参考与测试树不能与后台私有状态目录互相包含")
		}
	}
	return nil
}

func overlaps(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}

func canonicalPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil && real != "" {
		return filepath.Clean(real)
	}
	return filepath.Clean(abs)
}

// WorkspaceIDForPath 按与 backend/goalbook 逐字节一致的规则生成路径对应的工作空间标识。
func WorkspaceIDForPath(path string) string {
	sum := sha256.Sum256([]byte(canonicalPath(path)))
	return "ws-" + hex.EncodeToString(sum[:16])
}

// BoundVerifiers 返回已登记工程合法绑定的验收器引用列表（已排序去重）。
// 多工程配置绝不凭数组顺序或同名猜测绑定；旧单工程配置在双方均未声明显式绑定时沿用单工程归属。
func (c *Config) BoundVerifiers(wsRef string) []string {
	wsIdx := -1
	for i, w := range c.Workspaces {
		if w.Ref == wsRef {
			wsIdx = i
			break
		}
	}
	if wsIdx < 0 {
		return nil
	}
	w := c.Workspaces[wsIdx]
	seen := map[string]bool{}
	var out []string
	add := func(vRef string) {
		if seen[vRef] {
			return
		}
		seen[vRef] = true
		out = append(out, vRef)
	}
	for _, vRef := range w.VerifierRefs {
		add(vRef)
	}
	for _, v := range c.Verifiers {
		vDeclared := v.declaredWorkspaceRefs()
		if slices.Contains(vDeclared, wsRef) {
			add(v.Ref)
			continue
		}
		if len(c.Workspaces) == 1 && len(w.VerifierRefs) == 0 && len(vDeclared) == 0 {
			add(v.Ref)
		}
	}
	sort.Strings(out)
	return out
}

// BoundWorkspaces 返回验收器合法绑定的工程引用列表（已排序去重）。
func (c *Config) BoundWorkspaces(verRef string) []string {
	var out []string
	for _, w := range c.Workspaces {
		if slices.Contains(c.BoundVerifiers(w.Ref), verRef) {
			out = append(out, w.Ref)
		}
	}
	sort.Strings(out)
	return out
}

// ResolveWorkspace 按受信配置解析共享后台的固定工作空间身份：
// 1. 显式配置 workspace 时固定该身份，不受编码工程列表重排影响；
// 2. 旧单工程配置无 workspace 字段时沿用原单工程看板身份；
// 3. 无编码工程时使用应用私有目录下的独立工作区，仍可进看板建客服目标；
// 4. 旧多工程配置无 workspace 字段时不猜测归属，使用顺序无关的独立目录，并列出旧工程看板探测项供只读核对。
func (c *Config) ResolveWorkspace() ResolvedWorkspace {
	isolatedRoot := filepath.Join(c.base, "workspace")
	if c.Workspace != nil {
		root := c.Workspace.Root
		if root == "" {
			root = isolatedRoot
		}
		id := c.Workspace.ID
		if id == "" {
			id = WorkspaceIDForPath(root)
		}
		label := c.Workspace.Label
		if label == "" {
			label = filepath.Base(root)
		}
		return ResolvedWorkspace{
			ID:       id,
			Label:    label,
			Root:     root,
			Mode:     backend.WorkspaceModeExplicit,
			Explicit: true,
		}
	}
	switch len(c.Workspaces) {
	case 0:
		label := filepath.Base(c.base)
		if label == "" || label == "." || label == "/" {
			label = "workspace"
		}
		return ResolvedWorkspace{
			ID:    WorkspaceIDForPath(isolatedRoot),
			Label: label,
			Root:  isolatedRoot,
			Mode:  backend.WorkspaceModeDefaultIsolated,
		}
	case 1:
		w := c.Workspaces[0]
		label := w.Label
		if label == "" {
			label = filepath.Base(w.Path)
		}
		return ResolvedWorkspace{
			ID:    WorkspaceIDForPath(w.Path),
			Label: label,
			Root:  w.Path,
			Mode:  backend.WorkspaceModeSingleProject,
		}
	default:
		label := filepath.Base(c.base)
		if label == "" || label == "." || label == "/" {
			label = "workspace"
		}
		probes := make([]backend.LegacyWorkspaceProbe, 0, len(c.Workspaces))
		for _, w := range c.Workspaces {
			probes = append(probes, backend.LegacyWorkspaceProbe{
				WorkspaceID: WorkspaceIDForPath(w.Path),
				ProjectRef:  w.Ref,
				Label:       w.Label,
			})
		}
		sort.Slice(probes, func(i, j int) bool {
			if probes[i].WorkspaceID != probes[j].WorkspaceID {
				return probes[i].WorkspaceID < probes[j].WorkspaceID
			}
			return probes[i].ProjectRef < probes[j].ProjectRef
		})
		return ResolvedWorkspace{
			ID:           WorkspaceIDForPath(isolatedRoot),
			Label:        label,
			Root:         isolatedRoot,
			Mode:         backend.WorkspaceModeLegacyMultiProject,
			LegacyProbes: probes,
		}
	}
}

// ConfigRevision 返回与配置数组顺序无关的规范修订摘要；根路径、只读目录、验收器、绑定或工作空间变化均会改变该修订。
func (c *Config) ConfigRevision() string {
	h := sha256.New()
	ws := c.ResolveWorkspace()
	fmt.Fprintf(h, "workspace_id=%s\nworkspace_mode=%s\n", ws.ID, ws.Mode)
	for _, line := range registryLines(c) {
		fmt.Fprintf(h, "%s\n", line)
	}
	for _, root := range c.protectedProjectRoots() {
		fmt.Fprintf(h, "protected_project=v1|%s\n", root)
	}
	for _, rule := range c.protectedProjectRules() {
		fmt.Fprintf(h, "protected_project_rule=v1|%s|git=%t", rule.Root, rule.Policy.ExcludeGitMetadata)
		for _, rel := range rule.Policy.ExcludedFiles {
			fmt.Fprintf(h, "|%s", rel)
		}
		fmt.Fprintln(h)
	}
	return "cfg-" + hex.EncodeToString(h.Sum(nil)[:12])
}

// Opened 是已装配的任务运行时及其受信登记表。
type Opened struct {
	Config    *Config
	Workspace ResolvedWorkspace
	Tasks     backend.TasksConfig
	Runtime   *taskruntime.Runtime
	broker    *Broker
	executor  *execution.Executor
}

// Close 先有界停止任务运行时，再无论其结果如何都关闭全部代理 relay；重复调用安全。
// 运行时未确认停止时仍保留其锁与对账状态，relay 关闭不代表 writer 已停止。
func (o *Opened) Close(ctx context.Context) error {
	err := o.Runtime.Close(ctx)
	o.broker.Close()
	return err
}

// Open 装配共享后台：同一个 verification.Store 既是 Preparer 也是 Verifier，凭据只经内存解析器注入。
// 装配失败时关闭 broker，不留任何 listener。
func Open(cfg *Config) (*Opened, error) {
	broker := NewBroker()
	opened, err := openWith(cfg, broker)
	if err != nil {
		broker.Close()
		return nil, err
	}
	return opened, nil
}

// verifierProfile 把一条已登记验收档位投影为运行时档位。ManagedAssertions 只在固定资料身份核验
// 通过时为真：配置里的 managed_assertions 标记本身不授权，旧版私有自动资料则凭受管路径、固定 marker
// 与脚本内容严格辨认；自定义检查绝不猜测为自动资料。
func (c *Config) verifierProfile(v VerifierConfig) runmodel.VerifierProfile {
	profile := runmodel.VerifierProfile{
		Ref: v.Ref, Argv: v.Argv, Image: v.Image, ReadRoot: v.ReadRoot,
		AllowedPaths: v.AllowedPaths, ExitOnly: v.ExitOnly,
		ManagedAssertions: c.IsManagedAssertionVerifier(v),
	}
	for _, ck := range v.Checks {
		profile.Checks = append(profile.Checks, runmodel.VerifierCheck{Name: ck.Name, Args: ck.Args})
	}
	return profile
}

// protectedProjectRoots 返回受信配置中带受保护版本标记的原工程根（配置原路径及不同的规范路径、已排序）。
func (c *Config) protectedProjectRoots() []string {
	var roots []string
	for _, w := range c.Workspaces {
		if w.ProtectedProjectVersion > 0 {
			roots = append(roots, w.Path)
			if canon := canonicalPath(w.Path); canon != w.Path {
				roots = append(roots, canon)
			}
		}
	}
	sort.Strings(roots)
	return roots
}

// protectedProjectRules 返回受保护原工程的每工程只读源清单规则（规范根排序，排除精确文件并跳过 Git 元数据）。
func (c *Config) protectedProjectRules() []taskruntime.ProtectedProjectRule {
	rules := make([]taskruntime.ProtectedProjectRule, 0, len(c.Workspaces))
	for _, w := range c.Workspaces {
		if w.ProtectedProjectVersion <= 0 {
			continue
		}
		excluded := append([]string(nil), w.ProtectedProjectPaths...)
		slices.Sort(excluded)
		rules = append(rules, taskruntime.ProtectedProjectRule{
			Root:    canonicalPath(w.Path),
			Version: w.ProtectedProjectVersion,
			Policy: verification.SourceClonePolicy{
				ExcludedFiles:      excluded,
				ExcludeGitMetadata: true,
			},
		})
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].Root < rules[j].Root })
	return rules
}

// treeBudget 返回共享后台的有效单棵树预算，供扫描、复制、冻结与交付复测各阶段共用。
// 零值字段在 WithDefaults 中取既有默认值，小额配置同样生效。
func (c *Config) treeBudget() runmodel.TreeBudget {
	if c == nil {
		return runmodel.TreeBudget{}.WithDefaults()
	}
	return runmodel.TreeBudget{MaxFiles: c.CopyMaxFiles, MaxFileBytes: c.CopyMaxFileBytes, MaxTotalBytes: c.CopyMaxTotalBytes}.WithDefaults()
}

func openWith(cfg *Config, broker *Broker) (*Opened, error) {
	built, err := buildWith(context.Background(), cfg, broker, BuildOptions{})
	if err != nil {
		return nil, err
	}
	runtimeDir := filepath.Join(cfg.base, "runtime")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return nil, configErr("无法创建任务状态目录")
	}
	treeBudget := cfg.treeBudget()
	store, err := verification.New(verification.Config{Root: filepath.Join(cfg.base, "artifacts"),
		MaxFiles: cfg.CopyMaxFiles, MaxFileBytes: cfg.CopyMaxFileBytes, MaxTotalBytes: cfg.CopyMaxTotalBytes})
	if err != nil {
		return nil, configErr("无法创建产物目录")
	}
	resolvePricing, err := backend.NewTaskUsagePricingResolverFromPath("", nil)
	if err != nil {
		return nil, fmt.Errorf("参考预算设置无法打开：%w", err)
	}
	protectedRoots := cfg.protectedProjectRoots()
	protectedProjects := cfg.protectedProjectRules()
	rt, err := taskruntime.New(taskruntime.Config{
		ProtectedProjectRoots: protectedRoots,
		ProtectedProjects:     protectedProjects,
		Dir:                   runtimeDir, Executor: built.Executor, Preparer: store, Verifier: store,
		EventBudget: cfg.EventBudget, MaxStateBytes: 128 << 20, TreeBudget: treeBudget,
		// 权限等待与事件文本上限只在显式配置时覆盖内核默认，避免 0 值意外改变既有行为。
		PermissionTimeout: cfg.permissionTimeout(), MaxEventText: cfg.ACPEventTextLimit,
		ResolvePricing: resolvePricing,
	})
	if err != nil {
		return nil, fmt.Errorf("任务运行时无法启动：%w", err)
	}
	_, checkpoint := interface{}(store).(runmodel.Checkpointer)
	verifiers := make([]backend.TaskVerifier, 0, len(cfg.Verifiers))
	verifierDigests := make(map[string]string, len(cfg.Verifiers))
	for _, v := range cfg.Verifiers {
		profile := cfg.verifierProfile(v)
		digest, err := verification.ProfileDigestWithBudget(profile, v.Image, treeBudget)
		if err != nil {
			// taskruntime.New 已为残留 run 起了对账 worker 就返回；这里与 cmd 的退出路径一样有界停止，
			// 装配失败不因 worker 卡住而无限等待。
			stopCtx, stopCancel := context.WithTimeout(context.Background(), assemblyCloseGrace)
			_ = rt.Close(stopCtx)
			stopCancel()
			return nil, configErr("无法计算验收档位摘要，检查测试树是否可读")
		}
		profile.Digest = digest
		verifierDigests[v.Ref] = digest
		verifiers = append(verifiers, backend.TaskVerifier{
			Ref: v.Ref, Label: v.Label, Profile: profile,
			WorkspaceRefs: cfg.BoundWorkspaces(v.Ref),
		})
	}
	workspaces := make([]backend.TaskWorkspace, 0, len(cfg.Workspaces))
	for _, w := range cfg.Workspaces {
		item := backend.TaskWorkspace{
			Ref: w.Ref, Label: w.Label, Root: w.Path,
			VerifierRefs:               cfg.BoundVerifiers(w.Ref),
			EvidenceVerifiers:          w.EvidenceVerifiers,
			RequiredEvidenceByVerifier: w.RequiredEvidenceByVerifier,
		}
		for _, r := range w.ReadOnly {
			item.ReadOnly = append(item.ReadOnly, backend.TaskReadRoot{Ref: r.Ref, Label: r.Label, Path: r.Path})
		}
		if x := w.CandidateExport; x != nil {
			if registered, ok := verifierDigests[x.VerifierRef]; !ok || registered != x.VerifierDigest {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), assemblyCloseGrace)
				_ = rt.Close(stopCtx)
				stopCancel()
				return nil, configErr("candidate_export 的 verifier_digest 与已登记验收器实际计算摘要不符")
			}
			item.CandidateExport = &backend.TaskCandidateExportConfig{
				VerifierRef: x.VerifierRef, VerifierDigest: x.VerifierDigest, Image: x.Image, ToolchainRoot: x.ToolchainRoot,
			}
		}
		workspaces = append(workspaces, item)
	}
	permPolicy, _ := cfg.l2PermissionPolicy()
	return &Opened{
		Config:    cfg,
		Workspace: built.Workspace,
		Runtime:   rt,
		broker:    broker,
		executor:  built.Executor,
		Tasks: backend.TasksConfig{
			Runtime: rt, Artifacts: store, Profiles: built.Profiles, Workspaces: workspaces, Verifiers: verifiers,
			ProbeL2MCP:     built.Executor.ProbeL2MCP,
			ConfigRevision: cfg.ConfigRevision(),
			Reason:         "共享后台：界面退出后任务继续执行。", CheckpointPause: checkpoint,
			EventBudget: cfg.EventBudget, MaxDeadlineSeconds: cfg.DeadlineMaxSeconds,
			PermissionMode:           string(permPolicy.EffectiveMode()),
			PermissionBlacklistCount: permPolicy.EffectiveBlacklistCount(),
		},
	}, nil
}

// assemblyCloseGrace 是装配失败时停止刚建好的任务运行时的上限，与 cmd/teda-backend 的退出路径一致。
const assemblyCloseGrace = 45 * time.Second

func (c *Config) l2PermissionPolicy() (execution.PermissionPolicy, error) {
	return execution.PermissionPolicy{
		Mode:                    execution.PermissionMode(c.L2PermissionMode),
		Blacklist:               c.L2PermissionBlacklist,
		DisableDefaultBlacklist: c.L2PermissionDisableDefaultBlacklist,
	}.Normalize()
}

// executionConfig 把受信配置里的执行层限额投影到 execution.Config。CredentialResolver 由调用方注入，
// 本方法不读取任何凭据，也不把配置值写进事件或日志。0 值统一取 l2config 默认值，确保 Docker 与
// 执行器共享同一份已解析限额。
func (c *Config) executionConfig(resolver execution.CredentialResolver) execution.Config {
	permPolicy, _ := c.l2PermissionPolicy()
	return execution.Config{
		CredentialResolver:    resolver,
		Env:                   fixedEnv(),
		FrameLimit:            positiveInt(c.ACPFrameLimit, defaultACPFrameLimit),
		TotalByteLimit:        positiveInt64(c.ACPTotalByteLimit, defaultACPTotalByteLimit),
		NotificationTextLimit: positiveInt64(c.ACPNotificationTextLimit, defaultACPNotificationTextLimit),
		EventTextLimit:        positiveInt(c.ACPEventTextLimit, defaultACPEventTextLimit),
		MaxObservedSubagents:  positiveInt(c.MaxObservedSubagents, defaultMaxObservedSubagents),
		PermissionTimeout:     positiveSeconds(c.PermissionTimeoutSeconds, defaultPermissionTimeoutSeconds),
		PermissionPolicy:      permPolicy,
		HandshakeTimeout:      positiveSeconds(c.HandshakeTimeoutSeconds, defaultHandshakeTimeoutSeconds),
	}
}

// permissionTimeout 返回权限等候时长；0 保留任务运行时自身默认值，显式设置时两层一致。
func (c *Config) permissionTimeout() time.Duration {
	if c.PermissionTimeoutSeconds <= 0 {
		return 0
	}
	return time.Duration(c.PermissionTimeoutSeconds) * time.Second
}

func positiveInt(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

func positiveInt64(v, def int64) int64 {
	if v > 0 {
		return v
	}
	return def
}

func positiveSeconds(v, def int) time.Duration {
	if v > 0 {
		return time.Duration(v) * time.Second
	}
	return time.Duration(def) * time.Second
}

// fixedEnv 是所有运行共有的非秘密固定环境。凭据与按档位变化的配置不在这里。
func fixedEnv() map[string]string {
	return map[string]string{
		"MINIMAX_DATA_DIR": "/tmp/mdata",
		"XDG_CONFIG_HOME":  "/home/teda/.config",
		"XDG_CACHE_HOME":   "/home/teda/.cache",
		"XDG_DATA_HOME":    "/home/teda/.local/share",
		"XDG_STATE_HOME":   "/home/teda/.local/state",
		"CI":               "1",
		"NO_COLOR":         "1",
	}
}

func profileNetwork(cfg *Config, p ProfileConfig) (bool, string) {
	if cfg.ProfileIsolation(p) == IsolationBoxLite {
		return false, NetworkNone
	}
	mode := cfg.Network
	if p.Network != "" {
		mode = p.Network
	}
	return mode == NetworkBridge, mode
}

func profileImage(cfg *Config, p ProfileConfig) string {
	if p.Image != "" {
		return p.Image
	}
	return cfg.Image
}

// launcherArgv 返回固定启动器命令。脚本以单行形式进入 argv，其中没有任何秘密。
func launcherArgv() ([]string, error) {
	src, err := launcherFS.ReadFile("launcher.mjs")
	if err != nil {
		return nil, configErr("内置启动器缺失")
	}
	return []string{"node", "-e", strings.ReplaceAll(strings.ReplaceAll(string(src), "\r", ""), "\n", ";")}, nil
}

// 只有已核对过的默认镜像内的 mcode 0.8.2 需要生成可执行的回收保护脚本。
func needsMcodeShims(agent, image string) bool {
	return agent == AgentMcode && (image == DefaultImage || image == strings.TrimPrefix(DefaultImage, "teda-l2@"))
}

// profileDigest 覆盖实际档位配方与整份启动登记：provider、完整模型与协议别名、固定启动命令、
// 网络模式、凭据变量名、凭据源 stamp、公共 CA 模式、代理路由元数据，以及全部工程、只读参考与验收登记。
// 同 ref 下更换目的地、凭据源配置或路由会得到不同摘要；relay 的随机端口与随机认证不参与。
func profileDigest(p ProfileConfig, image string, argv []string, network bool, names, registry []string, route *proxyRoute) string {
	h := sha256.New()
	fmt.Fprintf(h, "agent=%s\nprovider=%s\nmodel=%s\nmodel_ref=%s\nimage=%s\nnetwork=%t\n", p.Agent, p.Provider, p.Model, p.ModelRef, image, network)
	if needsMcodeShims(p.Agent, image) {
		fmt.Fprintln(h, "mcode_rm_shim=private-tmpfs-v1")
	}
	fmt.Fprintf(h, "credential_stamp=%s\nca_mode=%s\n", p.CredentialStamp, profileCAMode(p.Agent))
	if route != nil {
		fmt.Fprintf(h, "proxy_route=%s|%s|%s|%s\n", route.ref, route.upstreamHost, route.bind, strings.Join(route.allowed, ","))
	}
	for _, a := range argv {
		fmt.Fprintf(h, "argv=%s\n", a)
	}
	for _, n := range names {
		fmt.Fprintf(h, "credential_env=%s\n", n)
	}
	for _, line := range registry {
		fmt.Fprintf(h, "registry=%s\n", line)
	}
	return hex.EncodeToString(h.Sum(nil))
}
