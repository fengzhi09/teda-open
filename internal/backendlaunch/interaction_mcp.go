package backendlaunch

// 受信受控动作 MCP（teda-mcp）启动器与生命周期管理。
//
// 本文件面向宿主内受信调用方提供按需租约换取、0700/0600 私有临时桥接文件落盘、
// 同级 teda-mcp 子进程启动（默认受信 stdio，支持已有 Streamable HTTP 及双通道组合，
// 不开放第二协议）以及撤权、停止特定子进程、撤销租约与清理凭据的完整闭环。
//
// 安全边界：
//   - 原生后台凭据仅从现有 0600 connection.json 读取并用于调用 /internal/interaction-mcp/issue
//     与 /internal/interaction-mcp/revoke，绝不写入临时文件、命令行参数或子进程环境；
//   - 专用桥接租约令牌与模型 MCP 令牌均仅经子进程环境变量传递，不落盘、不入 argv、不进日志；
//   - 默认目的为只读发现（AllowPropose=false），提案能力必须附带与目标/修订/run/step/实例
//     一致的受信授权证明，且绝不暴露授权、批准或租约签发接口给模型或工具；
//   - 退出、父进程信号、上下文取消、子进程异常退出或启动失败均立即撤销服务端租约、
//     仅终止本会话创建的特定子进程并删除私有临时目录，重启不可恢复旧授权。

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/feedback"
	"teda/internal/interactionbridge"
	"teda/internal/l3model"
	"teda/internal/resourceapi"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	// InteractionMCPBinaryEnv 允许受信宿主显式指定 teda-mcp 可执行文件的绝对路径。
	InteractionMCPBinaryEnv = "TEDA_MCP_BINARY"
	// InteractionMCPTokenEnv 是传递给 teda-mcp 的模型 MCP 凭据环境变量名。
	InteractionMCPTokenEnv = resourceapi.DefaultTokenEnv
	// InteractionBridgeTokenEnv 是传递给 teda-mcp 的受控动作专用桥接租约环境变量名。
	InteractionBridgeTokenEnv = interactionbridge.DefaultTokenEnv

	// DefaultInteractionMCPReadyTimeout 是等待 teda-mcp serve 报告就绪的期限。
	DefaultInteractionMCPReadyTimeout = 15 * time.Second
	// DefaultInteractionMCPStopTimeout 是优雅关闭子进程后等待其自行退出的期限。
	DefaultInteractionMCPStopTimeout = 5 * time.Second
	// DefaultInteractionMCPRevokeTimeout 是退出或撤权时撤销服务端桥接租约的期限。
	DefaultInteractionMCPRevokeTimeout = 5 * time.Second

	interactionGoalBindingFile = "goal-binding.json"
	interactionBridgeConnFile  = "interaction-bridge.json"
)

// InteractionMCPTransport 是受控动作 MCP 子进程的传输模式（仅复用已有协议，不开放第二协议）。
type InteractionMCPTransport string

const (
	// InteractionMCPTransportStdio 启动同级 teda-mcp stdio（默认与主要模式）。
	InteractionMCPTransportStdio InteractionMCPTransport = "stdio"
	// InteractionMCPTransportHTTP 启动同级 teda-mcp serve（仅本机回环既有 Streamable HTTP）。
	InteractionMCPTransportHTTP InteractionMCPTransport = "http"
	// InteractionMCPTransportStdioAndHTTP 在同一租约与原子生命周期下同时启动 stdio 与既有 HTTP 组合。
	InteractionMCPTransportStdioAndHTTP InteractionMCPTransport = "stdio+http"
)

// InteractionMCPPurpose 描述受信宿主为目标工具访问声明的受控目的。
type InteractionMCPPurpose string

const (
	// InteractionMCPPurposeDiscover 默认目的：仅只读发现驱动与能力说明（AllowPropose=false, AllowReceipt=false）。
	InteractionMCPPurposeDiscover InteractionMCPPurpose = "discover"
	// InteractionMCPPurposeReceipt 只读发现与脱敏回执查询（AllowPropose=false, AllowReceipt=true）。
	InteractionMCPPurposeReceipt InteractionMCPPurpose = "receipt"
	// InteractionMCPPurposePropose 发现、结构化提案预览与脱敏回执查询（AllowPropose=true, AllowReceipt=true）；
	// 必须提供经核验的受信提案授权并绑定真实 run/step，绝不授予自动批准或执行权限。
	InteractionMCPPurposePropose InteractionMCPPurpose = "propose"
)

// InteractionProposalAuthKind 枚举允许签发提案能力（AllowPropose）的受信授权来源类型。
type InteractionProposalAuthKind string

const (
	// InteractionAuthGrant 表示已通过后台实时核验该目标存在有效的 ui.interaction.grant 授权。
	InteractionAuthGrant InteractionProposalAuthKind = "grant"
	// InteractionAuthUserGoalConfirm 表示用户已在受信前端明确确认该持久目标执行（仅提案预览，绝不自动批准动作）。
	InteractionAuthUserGoalConfirm InteractionProposalAuthKind = "user_goal_confirm"
)

// InteractionProposalAuthorization 是宿主为 InteractionMCPPurposePropose 提供的受信授权证明。
// 仅限宿主进程内受信代码构造，绝不来自模型输出、网页内容或 MCP 工具入参。
type InteractionProposalAuthorization struct {
	Kind              InteractionProposalAuthKind
	AuthorizedBy      string
	GrantID           string
	CommandID         string
	BackendInstanceID string
	WorkspaceID       string
	GoalID            string
	GoalRevision      uint64
	RunID             string
	StepID            string
	AuthorizedAt      time.Time
	ExpiresAt         time.Time
}

// InteractionMCPOptions 描述一次受控动作 teda-mcp 会话启动所需的全部受信事实。
type InteractionMCPOptions struct {
	// NativeConnectionPath 是现有 0600 后台原生 connection.json 路径；
	// 与 NativeBackendURL/NativeBackendToken、NativeClient 三选一。
	NativeConnectionPath string
	// NativeBackendURL 与 NativeBackendToken 是显式回环后台连接凭据（如 --backend URL / TEDA_BACKEND_URL + TEDA_BACKEND_TOKEN）；
	// 仅留在宿主内存中向后台签发与撤销窄桥接租约，绝不落盘、不入 argv、不进子进程环境，也不在日志/Format 中暴露。
	NativeBackendURL   string
	NativeBackendToken string
	// NativeClient 是受信当前进程已固定实例的私有回环后台客户端（如默认自动模式私起后台）；
	// 仅经 uiclient.Client.PostNativeBridgeJSON 签发与撤销窄桥接租约，原生令牌绝不离开 Client，
	// 不复制给顾问或子进程、不落盘、不入 argv 或 UI。
	NativeClient *uiclient.Client
	// ExpectedBackendInstanceID 是已核实的后台实例标识，必须与 connection.json 及后台返回严格一致（必填）。
	ExpectedBackendInstanceID string
	// WorkspaceDir 是规范化的工程根目录（当使用显式 WorkspaceID 时可为空，但推荐传入）。
	WorkspaceDir string
	// WorkspaceID 是已核实的后台固定工作空间标识（必填）。
	WorkspaceID string
	// StateDir 可选：目标簿与 builtins 状态目录；为空时沿用与后台一致的默认位置。
	StateDir string

	// GoalID / GoalRevision / SpecRevision / SuiteID / SuiteRevision 绑定已授权的真实持久目标。
	GoalID          string
	GoalRevision    uint64
	SpecRevision    uint64
	SuiteID         string
	SuiteRevision   string
	PackageRevision int
	InvocationID    string

	// RunID / StepID 绑定真实目标运行与步骤；Purpose 为 Propose 时二者必填。
	RunID    string
	StepID   string
	ClientID string
	StoreID  string
	BrandID  string
	TeamID   string

	// Purpose 默认只读发现（InteractionMCPPurposeDiscover）。
	Purpose InteractionMCPPurpose
	// ProposalAuth 仅在 Purpose 为 InteractionMCPPurposePropose 时必填。
	ProposalAuth *InteractionProposalAuthorization
	// AllowedDrivers 可选驱动 ID 白名单。
	AllowedDrivers []string
	// TTL 可选租约有效期；受 MaxLeaseTTL 与 ProposalAuth.ExpiresAt 共同封顶。
	TTL time.Duration

	// Transport 默认 InteractionMCPTransportStdio（受信 stdio 为主），支持 HTTP 及双通道组合。
	Transport InteractionMCPTransport
	// Binary 可选显式绝对路径；为空时检查 TEDA_MCP_BINARY，否则使用同级 teda-mcp。
	Binary string
	// TempRoot 可选私有临时目录父目录；为空时使用 os.TempDir()。
	TempRoot string

	ReadyTimeout  time.Duration
	StopTimeout   time.Duration
	RevokeTimeout time.Duration

	// LifecycleContext 可选：父上下文取消时立即停止子进程、撤销租约并清理临时凭据。
	LifecycleContext context.Context
	// WatchSignals 为 true 时注册父进程信号监听（SIGINT/SIGTERM/SIGHUP），收到信号立即回收会话。
	WatchSignals bool
	// OnClosed 可选：会话完成清理后触发一次回调（reason 不含凭据）。
	OnClosed func(reason string)
}

// Format 确保任何格式化动词都不会泄漏显式后台原生凭据。
func (o InteractionMCPOptions) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "backendlaunch.InteractionMCPOptions{Instance:%s Workspace:%s Goal:%s@%d Run:%s Step:%s Purpose:%s Transport:%s HasConnFile:%t HasExplicitURL:%t HasNativeClient:%t}",
		o.ExpectedBackendInstanceID, o.WorkspaceID, o.GoalID, o.GoalRevision, o.RunID, o.StepID, o.Purpose, o.Transport,
		strings.TrimSpace(o.NativeConnectionPath) != "", strings.TrimSpace(o.NativeBackendURL) != "", o.NativeClient != nil)
}

// GoString 确保 %#v 不泄漏显式后台原生凭据。
func (o InteractionMCPOptions) GoString() string { return fmt.Sprintf("%v", o) }

// InteractionMCPCommandSpec 是脱敏后的子进程启动命令描述（绝不含任何凭据或环境变量密钥）。
type InteractionMCPCommandSpec struct {
	Transport InteractionMCPTransport
	Binary    string
	Args      []string
}

// InteractionMCPMetadata 是脱敏后的受控动作 MCP 会话元数据快照（绝不含任何凭据）。
type InteractionMCPMetadata struct {
	LeaseID             string
	BackendInstanceID   string
	WorkspaceID         string
	WorkspaceDir        string
	StateDir            string
	GoalID              string
	GoalRevision        uint64
	SpecRevision        uint64
	SuiteID             string
	SuiteRevision       string
	RunID               string
	StepID              string
	Subject             string
	ClientID            string
	Purpose             InteractionMCPPurpose
	Transport           InteractionMCPTransport
	AllowPropose        bool
	AllowReceipt        bool
	AllowedDrivers      []string
	ExpiresAt           time.Time
	TempDir             string
	GoalBindingFilePath string
	BridgeFilePath      string
	StdioPID            int
	HTTPPID             int
	Closed              bool
	CloseReason         string
}

// Format 确保任何格式化动词绝不输出凭据。
func (m InteractionMCPMetadata) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "backendlaunch.InteractionMCPMetadata{Lease:%s Instance:%s Workspace:%s Goal:%s@%d Run:%s Step:%s Purpose:%s Transport:%s AllowPropose:%t Closed:%t}",
		m.LeaseID, m.BackendInstanceID, m.WorkspaceID, m.GoalID, m.GoalRevision, m.RunID, m.StepID, m.Purpose, m.Transport, m.AllowPropose, m.Closed)
}

// GoString 确保 %#v 绝不输出凭据。
func (m InteractionMCPMetadata) GoString() string { return fmt.Sprintf("%v", m) }

// interactionGoalBinding 与 suitemcp.ActiveBinding 的严格 JSON 契约保持完全一致，
// 避免 backendlaunch 反向依赖 suitemcp 或业务包。
type interactionGoalBinding struct {
	Workspace       string    `json:"workspace,omitempty"`
	WorkspaceID     string    `json:"workspace_id,omitempty"`
	GoalID          string    `json:"goal_id"`
	GoalRevision    uint64    `json:"goal_revision,omitempty"`
	SpecRevision    uint64    `json:"spec_revision,omitempty"`
	SuiteID         string    `json:"suite_id,omitempty"`
	SuiteRevision   string    `json:"suite_revision,omitempty"`
	PackageRevision int       `json:"package_revision,omitempty"`
	InvocationID    string    `json:"invocation_id,omitempty"`
	StoreID         string    `json:"store_id,omitempty"`
	BrandID         string    `json:"brand_id,omitempty"`
	TeamID          string    `json:"team_id,omitempty"`
	ExpiresAt       time.Time `json:"expires_at,omitempty"`
	Revoked         bool      `json:"revoked,omitempty"`
}

type managedMCPChild struct {
	transport   InteractionMCPTransport
	binary      string
	args        []string
	cmd         *exec.Cmd
	pid         int
	stdin       io.WriteCloser
	stdout      io.ReadCloser
	stderrBytes atomic.Int64
	exited      chan struct{}
	drained     chan struct{}
	waitMu      sync.Mutex
	waitErr     error
	stopOnce    sync.Once
	stopErr     error
}

// InteractionMCPSession 表示一次已启动、绑定单一目标与窄租约的 teda-mcp 受控会话。
// 关闭会撤销服务端桥接租约、仅停止本会话创建的特定子进程并删除全部私有临时文件与内存凭据。
type InteractionMCPSession struct {
	nativeConnPath string
	nativeURL      string
	meta           InteractionMCPMetadata
	goalBinding    interactionGoalBinding
	bridgeFile     interactionbridge.ConnectionFile
	stopTimeout    time.Duration
	revokeTimeout  time.Duration
	onClosed       func(reason string)

	stdioChild *managedMCPChild
	httpChild  *managedMCPChild
	readiness  *resourceapi.Readiness

	credMu        sync.RWMutex
	nativeClient  *uiclient.Client
	nativeToken   string
	bridgeToken   string
	stdioMCPToken string
	httpMCPToken  string
	stdioClaimed  bool
	closed        bool
	closeReason   string

	cancelWatch context.CancelFunc
	stopSignals func()

	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// generateInteractionMCPToken 生成 32 字节高熵不透明 MCP 令牌；测试可替换。
var generateInteractionMCPToken = func() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "mcp_t_" + hex.EncodeToString(buf), nil
}

// LaunchInteractionMCP 按需使用现有 0600 原生 connection.json 换取窄桥接租约，
// 生成私有 0700/0600 临时桥接与绑定文件，并以仅经环境变量传递的分离凭据启动同级 teda-mcp。
// 任意阶段失败都会立即停止已创建的子进程、撤销已签发租约并删除私有临时文件。
func LaunchInteractionMCP(ctx context.Context, opt InteractionMCPOptions) (*InteractionMCPSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("启动受控动作 MCP 已中止：%w", err)
	}

	norm, err := normalizeAndValidateInteractionMCPOptions(opt)
	if err != nil {
		return nil, err
	}

	binary, err := resolveInteractionMCPBinary(norm.Binary)
	if err != nil {
		return nil, err
	}

	// 1. 先核验 0600 原生 connection.json、受信当前进程私有客户端或显式回环后台连接凭据与预期实例一致，再向后台换取窄桥接租约。
	var nativeConn interactionbridge.NativeConnection
	switch {
	case norm.NativeConnectionPath != "":
		nativeConn, err = interactionbridge.ReadNativeConnectionFile(norm.NativeConnectionPath)
		if err != nil {
			return nil, fmt.Errorf("读取本机 0600 原生后台连接文件失败：%w", err)
		}
		if nativeConn.BackendInstanceID != norm.ExpectedBackendInstanceID {
			return nil, errors.New("预期后台实例与 0600 原生连接文件不一致，拒绝签发受控动作桥接租约")
		}
	case norm.NativeClient != nil:
		nativeConn = interactionbridge.NativeConnection{
			URL:               norm.NativeBackendURL,
			BackendInstanceID: norm.ExpectedBackendInstanceID,
		}
	default:
		nativeConn = interactionbridge.NativeConnection{
			URL:               norm.NativeBackendURL,
			Token:             norm.NativeBackendToken,
			BackendInstanceID: norm.ExpectedBackendInstanceID,
		}
	}

	leaseReq := interactionbridge.IssueLeaseRequest{
		ExpectedBackendInstanceID: norm.ExpectedBackendInstanceID,
		WorkspaceID:               norm.WorkspaceID,
		GoalID:                    norm.GoalID,
		GoalRevision:              norm.GoalRevision,
		RunID:                     norm.RunID,
		StepID:                    norm.StepID,
		ClientID:                  norm.ClientID,
		AllowPropose:              norm.Purpose == InteractionMCPPurposePropose,
		AllowReceipt:              norm.Purpose == InteractionMCPPurposePropose || norm.Purpose == InteractionMCPPurposeReceipt,
		AllowedDrivers:            slices.Clone(norm.AllowedDrivers),
		TTLSeconds:                norm.ttlSeconds,
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 服务端可能已签发但尚未返回租约编号。独立限时内结算本次请求，
	// 使父上下文取消后仍能精确撤销本次租约。
	issueCtx, cancelIssue := context.WithTimeout(context.WithoutCancel(ctx), norm.ReadyTimeout)
	var lease interactionbridge.IssueLeaseResponse
	if norm.NativeClient != nil {
		lease, err = issueLeaseViaNativeClient(issueCtx, norm.NativeClient, leaseReq)
	} else {
		lease, err = interactionbridge.IssueLease(issueCtx, nativeConn.URL, nativeConn.Token, leaseReq)
	}
	cancelIssue()
	if err != nil {
		return nil, fmt.Errorf("签发受控动作桥接租约失败：%w", err)
	}

	// 租约签发成功后，任意后续失败必须回滚撤销租约、清理临时目录并停止已起子进程。
	committed := false
	revokeIssued := func() {
		rCtx, rCancel := context.WithTimeout(context.Background(), norm.RevokeTimeout)
		defer rCancel()
		req := interactionbridge.RevokeLeaseRequest{
			ExpectedBackendInstanceID: lease.BackendInstanceID,
			LeaseID:                   lease.LeaseID,
		}
		if norm.NativeConnectionPath != "" {
			_, _ = interactionbridge.RevokeLeaseFromConnectionFile(rCtx, norm.NativeConnectionPath, req)
			return
		}
		if norm.NativeClient != nil {
			_, _ = revokeLeaseViaNativeClient(rCtx, norm.NativeClient, req)
			return
		}
		_, _ = interactionbridge.RevokeLease(rCtx, nativeConn.URL, nativeConn.Token, req)
	}
	var tempDir string
	var stdioChild, httpChild *managedMCPChild
	defer func() {
		if committed {
			return
		}
		revokeIssued()
		if stdioChild != nil {
			_ = stdioChild.stop(norm.StopTimeout)
		}
		if httpChild != nil {
			_ = httpChild.stop(norm.StopTimeout)
		}
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
	}()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := verifyIssuedLeaseMatchesRequest(lease, norm); err != nil {
		return nil, err
	}

	// 2. 创建当前用户私有 0700 临时目录，并写入不含明文令牌的 0600 桥接文件与目标绑定文件。
	tempDir, err = createPrivateInteractionTempDir(norm.TempRoot)
	if err != nil {
		return nil, err
	}

	bridgeConn := lease.ToConnectionFile(nativeConn.URL, InteractionBridgeTokenEnv)
	bridgeConn.Token = "" // 纵深防御：绝不将桥接令牌明文写入磁盘
	bridgePath := filepath.Join(tempDir, interactionBridgeConnFile)
	if err := interactionbridge.WriteConnectionFile(bridgePath, bridgeConn); err != nil {
		return nil, fmt.Errorf("写入私有受控动作桥接文件失败：%w", err)
	}

	binding := interactionGoalBinding{
		Workspace:       norm.WorkspaceDir,
		WorkspaceID:     lease.WorkspaceID,
		GoalID:          lease.GoalID,
		GoalRevision:    lease.GoalRevision,
		SpecRevision:    norm.SpecRevision,
		SuiteID:         norm.SuiteID,
		SuiteRevision:   norm.SuiteRevision,
		PackageRevision: norm.PackageRevision,
		InvocationID:    norm.InvocationID,
		StoreID:         norm.StoreID,
		BrandID:         norm.BrandID,
		TeamID:          norm.TeamID,
		ExpiresAt:       lease.ExpiresAt,
		Revoked:         false,
	}
	bindingPath := filepath.Join(tempDir, interactionGoalBindingFile)
	if err := interactionbridge.WritePrivateJSONFile(bindingPath, binding); err != nil {
		return nil, fmt.Errorf("写入私有目标绑定文件失败：%w", err)
	}

	// 3. 为每个子进程生成独立的模型 MCP 令牌，严格与原生凭据及桥接租约令牌分离。
	var stdioMCPToken, httpMCPToken string
	if norm.Transport == InteractionMCPTransportStdio || norm.Transport == InteractionMCPTransportStdioAndHTTP {
		stdioMCPToken, err = generateDistinctMCPToken(norm.NativeClient, nativeConn.Token, lease.Token, "")
		if err != nil {
			return nil, err
		}
	}
	if norm.Transport == InteractionMCPTransportHTTP || norm.Transport == InteractionMCPTransportStdioAndHTTP {
		httpMCPToken, err = generateDistinctMCPToken(norm.NativeClient, nativeConn.Token, lease.Token, stdioMCPToken)
		if err != nil {
			return nil, err
		}
	}

	// 4. 启动同级 teda-mcp 子进程（先 HTTP 后 stdio 或按需启动，所有凭据仅经环境变量传递）。
	var readiness *resourceapi.Readiness
	if norm.Transport == InteractionMCPTransportHTTP || norm.Transport == InteractionMCPTransportStdioAndHTTP {
		args := buildInteractionMCPArgs(InteractionMCPTransportHTTP, norm, bindingPath, bridgePath)
		if err := ensureNoSecretInArgs(args, norm.NativeClient, nativeConn.Token, lease.Token, httpMCPToken); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		httpChild, readiness, err = startHTTPInteractionMCPChild(ctx, binary, args, norm.WorkspaceDir, httpMCPToken, lease.Token, norm.NativeClient, nativeConn.Token, norm.ReadyTimeout)
		if err != nil {
			return nil, err
		}
	}
	if norm.Transport == InteractionMCPTransportStdio || norm.Transport == InteractionMCPTransportStdioAndHTTP {
		args := buildInteractionMCPArgs(InteractionMCPTransportStdio, norm, bindingPath, bridgePath)
		if err := ensureNoSecretInArgs(args, norm.NativeClient, nativeConn.Token, lease.Token, stdioMCPToken); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stdioChild, err = startStdioInteractionMCPChild(binary, args, norm.WorkspaceDir, stdioMCPToken, lease.Token)
		if err != nil {
			return nil, err
		}
	}

	meta := InteractionMCPMetadata{
		LeaseID:             lease.LeaseID,
		BackendInstanceID:   lease.BackendInstanceID,
		WorkspaceID:         lease.WorkspaceID,
		WorkspaceDir:        norm.WorkspaceDir,
		StateDir:            norm.StateDir,
		GoalID:              lease.GoalID,
		GoalRevision:        lease.GoalRevision,
		SpecRevision:        norm.SpecRevision,
		SuiteID:             norm.SuiteID,
		SuiteRevision:       norm.SuiteRevision,
		RunID:               lease.RunID,
		StepID:              lease.StepID,
		Subject:             lease.Subject,
		ClientID:            lease.ClientID,
		Purpose:             norm.Purpose,
		Transport:           norm.Transport,
		AllowPropose:        lease.AllowPropose,
		AllowReceipt:        lease.AllowReceipt,
		AllowedDrivers:      slices.Clone(lease.AllowedDrivers),
		ExpiresAt:           lease.ExpiresAt,
		TempDir:             tempDir,
		GoalBindingFilePath: bindingPath,
		BridgeFilePath:      bridgePath,
	}
	if stdioChild != nil {
		meta.StdioPID = stdioChild.pid
	}
	if httpChild != nil {
		meta.HTTPPID = httpChild.pid
	}

	watchCtx, cancelWatch := context.WithCancel(context.Background())
	sess := &InteractionMCPSession{
		nativeConnPath: norm.NativeConnectionPath,
		nativeURL:      norm.NativeBackendURL,
		meta:           meta,
		goalBinding:    binding,
		bridgeFile:     bridgeConn,
		stopTimeout:    norm.StopTimeout,
		revokeTimeout:  norm.RevokeTimeout,
		onClosed:       opt.OnClosed,
		stdioChild:     stdioChild,
		httpChild:      httpChild,
		readiness:      readiness,
		nativeClient:   norm.NativeClient,
		nativeToken:    norm.NativeBackendToken,
		bridgeToken:    lease.Token,
		stdioMCPToken:  stdioMCPToken,
		httpMCPToken:   httpMCPToken,
		cancelWatch:    cancelWatch,
		done:           make(chan struct{}),
	}

	if err := ctx.Err(); err != nil {
		cancelWatch()
		return nil, err
	}
	// 启动子进程意外退出、父上下文取消及可选父进程信号看护。
	sess.startWatchers(watchCtx, opt.LifecycleContext, opt.WatchSignals)
	committed = true
	return sess, nil
}

// Format 确保任何格式化动词都不泄漏凭据。
func (s *InteractionMCPSession) Format(f fmt.State, _ rune) {
	if s == nil {
		fmt.Fprint(f, "backendlaunch.InteractionMCPSession{<nil>}")
		return
	}
	fmt.Fprintf(f, "backendlaunch.InteractionMCPSession{%v}", s.Snapshot())
}

// GoString 确保 %#v 不泄漏凭据。
func (s *InteractionMCPSession) GoString() string { return fmt.Sprintf("%v", s) }

// Snapshot 返回脱敏后的会话元数据副本（不含任何凭据）。
func (s *InteractionMCPSession) Snapshot() InteractionMCPMetadata {
	if s == nil {
		return InteractionMCPMetadata{Closed: true}
	}
	s.credMu.RLock()
	out := s.meta
	out.Closed = s.closed
	out.CloseReason = s.closeReason
	s.credMu.RUnlock()
	out.AllowedDrivers = slices.Clone(out.AllowedDrivers)
	return out
}

// CommandSpecs 返回所有子进程的脱敏命令行（绝不含任何凭据）。
func (s *InteractionMCPSession) CommandSpecs() []InteractionMCPCommandSpec {
	if s == nil {
		return nil
	}
	var specs []InteractionMCPCommandSpec
	if s.stdioChild != nil {
		specs = append(specs, InteractionMCPCommandSpec{
			Transport: s.stdioChild.transport,
			Binary:    s.stdioChild.binary,
			Args:      slices.Clone(s.stdioChild.args),
		})
	}
	if s.httpChild != nil {
		specs = append(specs, InteractionMCPCommandSpec{
			Transport: s.httpChild.transport,
			Binary:    s.httpChild.binary,
			Args:      slices.Clone(s.httpChild.args),
		})
	}
	return specs
}

// StdioPipes 返回已启动 teda-mcp stdio 子进程的 stdout/stdin 管道（单一消费方认领）。
func (s *InteractionMCPSession) StdioPipes() (io.ReadCloser, io.WriteCloser, error) {
	if s == nil {
		return nil, nil, errors.New("受控动作 MCP 会话未初始化")
	}
	s.credMu.Lock()
	defer s.credMu.Unlock()
	if s.closed {
		return nil, nil, errors.New("受控动作 MCP 会话已关闭")
	}
	if s.stdioChild == nil || s.stdioChild.stdout == nil || s.stdioChild.stdin == nil {
		return nil, nil, errors.New("当前受控动作 MCP 会话未启用 stdio 通道")
	}
	if s.stdioClaimed {
		return nil, nil, errors.New("stdio 通道已被认领，禁止并发复用同一字节流")
	}
	s.stdioClaimed = true
	return s.stdioChild.stdout, s.stdioChild.stdin, nil
}

// StdioTransport 返回可直连官方 mcp.Client 的受信 IOTransport（底层对接已启动的 teda-mcp stdio 子进程）。
func (s *InteractionMCPSession) StdioTransport() (*mcp.IOTransport, error) {
	r, w, err := s.StdioPipes()
	if err != nil {
		return nil, err
	}
	return &mcp.IOTransport{Reader: r, Writer: w}, nil
}

// Readiness 返回已有 HTTP 模式下的本机回环就绪信息（不含凭据）。
func (s *InteractionMCPSession) Readiness() (resourceapi.Readiness, bool) {
	if s == nil || s.readiness == nil {
		return resourceapi.Readiness{}, false
	}
	return *s.readiness, true
}

// HTTPClient 返回仅直连本会话 loopback 地址、禁用代理与重定向、并在会话关闭后立即失效的受认证 HTTP 客户端。
func (s *InteractionMCPSession) HTTPClient(timeout time.Duration) (*http.Client, error) {
	if s == nil {
		return nil, errors.New("受控动作 MCP 会话未初始化")
	}
	s.credMu.RLock()
	closed := s.closed
	hasTok := s.httpMCPToken != ""
	s.credMu.RUnlock()
	if closed || !hasTok {
		return nil, errors.New("受控动作 MCP 会话已关闭，HTTP 凭据已清理")
	}
	if s.readiness == nil || s.readiness.Address == "" {
		return nil, errors.New("当前受控动作 MCP 会话未启用 HTTP 通道")
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	expectedAddr := s.readiness.Address
	dialer := &net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}
	baseTransport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != expectedAddr {
				return nil, errors.New("拒绝连接非本会话绑定的回环地址")
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, errors.New("非法的回环目标地址")
			}
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				return nil, errors.New("拒绝连接非回环地址")
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		},
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &interactionMCPBearerRT{
			session:      s,
			expectedHost: expectedAddr,
			base:         baseTransport,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return interactionbridge.ErrRedirectRefused
		},
	}, nil
}

// HTTPTransport 返回对接本会话既有 Streamable HTTP `/mcp` 的官方客户端传输（不开放第二协议）。
func (s *InteractionMCPSession) HTTPTransport(timeout time.Duration) (*mcp.StreamableClientTransport, error) {
	hc, err := s.HTTPClient(timeout)
	if err != nil {
		return nil, err
	}
	ready, ok := s.Readiness()
	if !ok {
		return nil, errors.New("当前受控动作 MCP 会话未启用 HTTP 通道")
	}
	return &mcp.StreamableClientTransport{
		Endpoint:   ready.MCPURL,
		HTTPClient: hc,
		MaxRetries: -1,
	}, nil
}

// Done 在会话完成子进程停止、租约撤销与临时文件清理后关闭。
func (s *InteractionMCPSession) Done() <-chan struct{} {
	if s == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.done
}

// Closed 返回会话是否已关闭或正在关闭清理。
func (s *InteractionMCPSession) Closed() bool {
	if s == nil {
		return true
	}
	s.credMu.RLock()
	defer s.credMu.RUnlock()
	return s.closed
}

// CloseReason 返回触发会话关闭的脱敏原因码。
func (s *InteractionMCPSession) CloseReason() string {
	if s == nil {
		return ""
	}
	s.credMu.RLock()
	defer s.credMu.RUnlock()
	return s.closeReason
}

// StderrBytes 返回本会话各子进程写入 stderr 的脱敏字节计数（绝不保留内容）。
func (s *InteractionMCPSession) StderrBytes() int64 {
	if s == nil {
		return 0
	}
	var total int64
	if s.stdioChild != nil {
		total += s.stdioChild.stderrBytes.Load()
	}
	if s.httpChild != nil {
		total += s.httpChild.stderrBytes.Load()
	}
	return total
}

// Close 停止本会话创建的特定子进程、撤销服务端桥接租约并清理临时凭据。可重复调用。
func (s *InteractionMCPSession) Close(ctx context.Context) error {
	return s.CloseWithReason(ctx, "closed")
}

// CloseWithReason 以脱敏原因码停止特定子进程、撤销服务端桥接租约并清理临时文件与内存凭据。可重复调用。
func (s *InteractionMCPSession) CloseWithReason(ctx context.Context, reason string) error {
	if s == nil {
		return nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = "closed"
	}
	s.closeOnce.Do(func() {
		s.credMu.Lock()
		s.closed = true
		s.closeReason = reason
		s.bridgeToken = ""
		s.stdioMCPToken = ""
		s.httpMCPToken = ""
		s.credMu.Unlock()

		if s.cancelWatch != nil {
			s.cancelWatch()
		}
		if s.stopSignals != nil {
			s.stopSignals()
		}

		// 1. 先在磁盘标记桥接与目标绑定文件撤销，确保在途调用立即失败关闭。
		s.markLocalFilesRevoked()

		// 2. 向后台撤销本会话专用桥接租约（有界超时，避免父进程退出挂死）。
		var errs []error
		if err := s.revokeServerLease(ctx); err != nil {
			errs = append(errs, err)
		}

		// 3. 仅停止本会话创建的特定子进程，绝不按名称、端口或进程组误杀其他进程。
		if s.stdioChild != nil {
			if err := s.stdioChild.stop(s.stopTimeout); err != nil {
				errs = append(errs, err)
			}
		}
		if s.httpChild != nil {
			if err := s.httpChild.stop(s.stopTimeout); err != nil {
				errs = append(errs, err)
			}
		}

		// 4. 删除整个 0700 私有临时目录及其中桥接/绑定文件，确保重启不可恢复旧授权。
		if s.meta.TempDir != "" {
			if err := os.RemoveAll(s.meta.TempDir); err != nil {
				errs = append(errs, errors.New("清理受控动作临时凭据目录失败"))
			}
		}

		s.closeErr = errors.Join(errs...)
		close(s.done)
		if s.onClosed != nil {
			s.onClosed(reason)
		}
	})
	return s.closeErr
}

func (s *InteractionMCPSession) markLocalFilesRevoked() {
	if s.meta.BridgeFilePath != "" {
		revBridge := s.bridgeFile
		revBridge.Token = ""
		revBridge.Revoked = true
		_ = interactionbridge.WriteConnectionFile(s.meta.BridgeFilePath, revBridge)
	}
	if s.meta.GoalBindingFilePath != "" {
		revBind := s.goalBinding
		revBind.Revoked = true
		_ = interactionbridge.WritePrivateJSONFile(s.meta.GoalBindingFilePath, revBind)
	}
}

func (s *InteractionMCPSession) revokeServerLease(ctx context.Context) error {
	s.credMu.Lock()
	nativeCli := s.nativeClient
	s.nativeClient = nil
	nativeTok := s.nativeToken
	s.nativeToken = ""
	s.credMu.Unlock()

	if s.meta.LeaseID == "" {
		return nil
	}
	if s.nativeConnPath == "" && nativeCli == nil && (s.nativeURL == "" || nativeTok == "") {
		return nil
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	rCtx, cancel := context.WithTimeout(baseCtx, s.revokeTimeout)
	defer cancel()
	req := interactionbridge.RevokeLeaseRequest{
		ExpectedBackendInstanceID: s.meta.BackendInstanceID,
		LeaseID:                   s.meta.LeaseID,
	}
	if s.nativeConnPath != "" {
		_, err := interactionbridge.RevokeLeaseFromConnectionFile(rCtx, s.nativeConnPath, req)
		return err
	}
	if nativeCli != nil {
		_, err := revokeLeaseViaNativeClient(rCtx, nativeCli, req)
		return err
	}
	_, err := interactionbridge.RevokeLease(rCtx, s.nativeURL, nativeTok, req)
	return err
}

func (s *InteractionMCPSession) startWatchers(watchCtx, lifecycleCtx context.Context, watchSignals bool) {
	if lifecycleCtx != nil {
		go func() {
			select {
			case <-lifecycleCtx.Done():
				_ = s.CloseWithReason(context.Background(), "parent_context_canceled")
			case <-watchCtx.Done():
			}
		}()
	}
	if watchSignals {
		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, interactionMCPSignals()...)
		var stopOnce sync.Once
		s.stopSignals = func() {
			stopOnce.Do(func() {
				signal.Stop(sigCh)
			})
		}
		go func() {
			select {
			case <-sigCh:
				_ = s.CloseWithReason(context.Background(), "parent_signal")
			case <-watchCtx.Done():
			}
		}()
	}
	for _, ch := range []*managedMCPChild{s.stdioChild, s.httpChild} {
		if ch == nil {
			continue
		}
		child := ch
		go func() {
			select {
			case <-child.exited:
				_ = s.CloseWithReason(context.Background(), "child_exited")
			case <-watchCtx.Done():
			}
		}()
	}
}

// --- HTTP Bearer 认证传输（严格回环 + 凭据关闭即失效） ---

type interactionMCPBearerRT struct {
	session      *InteractionMCPSession
	expectedHost string
	base         *http.Transport
}

func (rt *interactionMCPBearerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil || req.URL.Scheme != "http" || req.URL.Host != rt.expectedHost {
		return nil, errors.New("受控动作 MCP HTTP 请求目标超出本会话回环绑定地址")
	}
	rt.session.credMu.RLock()
	closed := rt.session.closed
	tok := rt.session.httpMCPToken
	rt.session.credMu.RUnlock()
	if closed || tok == "" {
		return nil, errors.New("受控动作 MCP 会话已关闭，已拒绝发送请求")
	}
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+tok)
	return rt.base.RoundTrip(clone)
}

// --- 校验、规范化与子进程管理 ---

type normalizedInteractionMCPOptions struct {
	InteractionMCPOptions
	ttlSeconds int
}

func normalizeAndValidateInteractionMCPOptions(opt InteractionMCPOptions) (normalizedInteractionMCPOptions, error) {
	out := normalizedInteractionMCPOptions{InteractionMCPOptions: opt}
	out.NativeConnectionPath = strings.TrimSpace(opt.NativeConnectionPath)
	out.NativeBackendURL = strings.TrimSpace(opt.NativeBackendURL)
	out.NativeBackendToken = strings.TrimSpace(opt.NativeBackendToken)

	hasConnFile := out.NativeConnectionPath != ""
	hasExplicit := out.NativeBackendURL != "" || out.NativeBackendToken != ""
	hasClient := out.NativeClient != nil
	sourceCount := 0
	if hasConnFile {
		sourceCount++
	}
	if hasExplicit {
		sourceCount++
	}
	if hasClient {
		sourceCount++
	}
	if sourceCount > 1 {
		return out, errors.New("NativeConnectionPath、显式 NativeBackendURL/NativeBackendToken 与 NativeClient 不能同时指定，请仅提供单一来源")
	}
	if sourceCount == 0 {
		return out, errors.New("缺少 0600 原生后台连接文件路径（NativeConnectionPath）、受信私有后台客户端或显式回环后台连接凭据")
	}
	if hasConnFile {
		if !filepath.IsAbs(out.NativeConnectionPath) {
			abs, err := filepath.Abs(out.NativeConnectionPath)
			if err != nil {
				return out, errors.New("原生后台连接文件路径非法")
			}
			out.NativeConnectionPath = abs
		}
	} else if hasClient {
		baseURL, err := out.NativeClient.BaseURL()
		if err != nil {
			return out, fmt.Errorf("私有后台客户端地址非法：%w", err)
		}
		u, err := interactionbridge.ValidateLoopbackURL(baseURL)
		if err != nil {
			return out, fmt.Errorf("私有后台回环地址非法：%w", err)
		}
		out.NativeBackendURL = u.Scheme + "://" + u.Host
	} else {
		u, err := interactionbridge.ValidateLoopbackURL(out.NativeBackendURL)
		if err != nil {
			return out, fmt.Errorf("显式后台回环地址非法：%w", err)
		}
		out.NativeBackendURL = u.Scheme + "://" + u.Host
		if out.NativeBackendToken == "" {
			return out, errors.New("显式后台连接缺少原生后台凭据（NativeBackendToken）")
		}
		for _, r := range out.NativeBackendToken {
			if unicode.IsControl(r) || unicode.IsSpace(r) {
				return out, errors.New("显式后台原生凭据包含非法空白或控制字符")
			}
		}
	}

	var err error
	if out.ExpectedBackendInstanceID, err = validateInteractionSafeID(opt.ExpectedBackendInstanceID, "expected_backend_instance_id"); err != nil {
		return out, err
	}
	if hasClient {
		if pinned := strings.TrimSpace(out.NativeClient.InstanceID()); pinned != "" && pinned != out.ExpectedBackendInstanceID {
			return out, errors.New("私有后台客户端固定实例与预期后台实例不一致，拒绝签发受控动作桥接租约")
		}
	}
	if out.WorkspaceID, err = validateInteractionSafeID(opt.WorkspaceID, "workspace_id"); err != nil {
		return out, err
	}
	if out.GoalID, err = validateInteractionSafeID(opt.GoalID, "goal_id"); err != nil {
		return out, err
	}
	if out.GoalRevision == 0 {
		return out, errors.New("goal_revision 必须大于 0")
	}
	rawSuiteID := strings.TrimSpace(opt.SuiteID)
	rawSuiteRev := strings.TrimSpace(opt.SuiteRevision)
	if rawSuiteID == "" && rawSuiteRev == "" {
		if opt.PackageRevision != 0 {
			return out, errors.New("未绑定套件时 package_revision 必须为 0")
		}
		out.SuiteID = ""
		out.SuiteRevision = ""
		out.PackageRevision = 0
	} else {
		if out.SuiteID, err = validateInteractionSuiteID(rawSuiteID); err != nil {
			return out, err
		}
		out.SuiteRevision = rawSuiteRev
		pkgRev, convErr := strconv.Atoi(out.SuiteRevision)
		if convErr != nil || pkgRev <= 0 {
			return out, errors.New("suite_revision 必须为正整数")
		}
		if out.PackageRevision == 0 {
			out.PackageRevision = pkgRev
		} else if out.PackageRevision != pkgRev {
			return out, errors.New("package_revision 与 suite_revision 不一致")
		}
	}

	if ws := strings.TrimSpace(opt.WorkspaceDir); ws != "" {
		realWS, err := canonicalRoot(ws)
		if err != nil {
			return out, fmt.Errorf("工作区目录非法：%w", err)
		}
		out.WorkspaceDir = realWS
	}
	if sd := strings.TrimSpace(opt.StateDir); sd != "" {
		absSD, err := filepath.Abs(sd)
		if err != nil {
			return out, errors.New("state_dir 路径非法")
		}
		out.StateDir = filepath.Clean(absSD)
	}

	if out.InvocationID != "" {
		if out.InvocationID, err = validateInteractionSafeID(opt.InvocationID, "invocation_id"); err != nil {
			return out, err
		}
	}
	out.ClientID = strings.TrimSpace(opt.ClientID)
	if out.ClientID == "" {
		out.ClientID = "teda-mcp"
	} else if out.ClientID, err = validateInteractionSafeID(out.ClientID, "client_id"); err != nil {
		return out, err
	}

	if opt.RunID != "" {
		if out.RunID, err = validateInteractionSafeID(opt.RunID, "run_id"); err != nil {
			return out, err
		}
	}
	if opt.StepID != "" {
		if out.RunID == "" {
			return out, errors.New("提供 step_id 时必须同时绑定真实的 run_id")
		}
		if out.StepID, err = validateInteractionSafeID(opt.StepID, "step_id"); err != nil {
			return out, err
		}
	}

	// 默认传输：受信 stdio 为主；仅接受既有 stdio、http 或双通道组合，绝不开放第二协议。
	if out.Transport == "" {
		out.Transport = InteractionMCPTransportStdio
	}
	switch out.Transport {
	case InteractionMCPTransportStdio, InteractionMCPTransportHTTP, InteractionMCPTransportStdioAndHTTP:
	default:
		return out, fmt.Errorf("不支持的受控动作 MCP 传输模式 %q（仅支持 stdio、http 或 stdio+http）", out.Transport)
	}

	// 默认目的：只读发现（AllowPropose=false）。
	if out.Purpose == "" {
		out.Purpose = InteractionMCPPurposeDiscover
	}
	switch out.Purpose {
	case InteractionMCPPurposeDiscover, InteractionMCPPurposeReceipt:
		// 只读模式绝不授予提案能力。
	case InteractionMCPPurposePropose:
		if out.RunID == "" || out.StepID == "" {
			return out, errors.New("授予受控动作提案能力必须绑定真实的 run_id 与 step_id")
		}
		if err := validateProposalAuthorization(opt.ProposalAuth, out); err != nil {
			return out, err
		}
	default:
		return out, fmt.Errorf("不支持的受控动作 MCP 目的 %q", out.Purpose)
	}

	if len(opt.AllowedDrivers) > 0 {
		drivers := make([]string, 0, len(opt.AllowedDrivers))
		for _, raw := range opt.AllowedDrivers {
			id, dErr := validateInteractionSafeID(raw, "allowed_drivers")
			if dErr != nil {
				return out, dErr
			}
			if !slices.Contains(drivers, id) {
				drivers = append(drivers, id)
			}
		}
		slices.Sort(drivers)
		out.AllowedDrivers = drivers
	}

	ttl := opt.TTL
	if ttl < 0 {
		return out, errors.New("受控动作桥接租约 TTL 不能为负数")
	}
	if ttl > interactionbridge.MaxLeaseTTL {
		return out, errors.New("受控动作桥接租约 TTL 超出允许上限")
	}
	if opt.ProposalAuth != nil && !opt.ProposalAuth.ExpiresAt.IsZero() {
		rem := time.Until(opt.ProposalAuth.ExpiresAt)
		if rem <= 0 {
			return out, errors.New("受控动作提案授权已过期，拒绝签发桥接租约")
		}
		if ttl == 0 || rem < ttl {
			ttl = rem
		}
	}
	if ttl > 0 {
		sec := int(ttl / time.Second)
		if sec <= 0 {
			sec = 1
		}
		if time.Duration(sec)*time.Second > interactionbridge.MaxLeaseTTL {
			sec = int(interactionbridge.MaxLeaseTTL / time.Second)
		}
		out.ttlSeconds = sec
	}

	out.ReadyTimeout = durationOr(opt.ReadyTimeout, DefaultInteractionMCPReadyTimeout)
	out.StopTimeout = durationOr(opt.StopTimeout, DefaultInteractionMCPStopTimeout)
	out.RevokeTimeout = durationOr(opt.RevokeTimeout, DefaultInteractionMCPRevokeTimeout)
	return out, nil
}

func validateProposalAuthorization(auth *InteractionProposalAuthorization, opt normalizedInteractionMCPOptions) error {
	if auth == nil {
		return errors.New("授予受控动作提案能力需要受信授权证明（默认仅开放只读发现）")
	}
	switch auth.Kind {
	case InteractionAuthGrant:
		if _, err := validateInteractionSafeID(auth.GrantID, "grant_id"); err != nil {
			return errors.New("基于 Grant 的提案授权必须提供有效的 grant_id")
		}
	case InteractionAuthUserGoalConfirm:
		if _, err := validateInteractionSafeID(auth.CommandID, "command_id"); err != nil {
			return errors.New("基于用户确认启动的提案授权必须提供有效的 command_id")
		}
	default:
		return errors.New("受控动作提案授权类型不受支持，已拒绝提权")
	}
	if _, err := validateInteractionSafeID(auth.AuthorizedBy, "authorized_by"); err != nil {
		return errors.New("受控动作提案授权缺少受信发起方标识（authorized_by）")
	}
	if strings.TrimSpace(auth.BackendInstanceID) != opt.ExpectedBackendInstanceID {
		return errors.New("提案授权绑定的后台实例与当前目标实例不一致，已拒绝")
	}
	if strings.TrimSpace(auth.WorkspaceID) != opt.WorkspaceID {
		return errors.New("提案授权绑定的工作空间与当前目标工作空间不一致，已拒绝")
	}
	if strings.TrimSpace(auth.GoalID) != opt.GoalID || auth.GoalRevision != opt.GoalRevision {
		return errors.New("提案授权绑定的目标或目标修订与当前请求不一致，已拒绝")
	}
	if strings.TrimSpace(auth.RunID) != opt.RunID || strings.TrimSpace(auth.StepID) != opt.StepID {
		return errors.New("提案授权绑定的 run/step 与当前请求不一致，已拒绝")
	}
	if !auth.ExpiresAt.IsZero() && !time.Now().Before(auth.ExpiresAt) {
		return errors.New("受控动作提案授权已过期，已拒绝")
	}
	return nil
}

func verifyIssuedLeaseMatchesRequest(lease interactionbridge.IssueLeaseResponse, norm normalizedInteractionMCPOptions) error {
	wantPropose := norm.Purpose == InteractionMCPPurposePropose
	wantReceipt := norm.Purpose == InteractionMCPPurposePropose || norm.Purpose == InteractionMCPPurposeReceipt
	if lease.BackendInstanceID != norm.ExpectedBackendInstanceID {
		return errors.New("后台签发租约的实例标识与预期不一致")
	}
	if lease.WorkspaceID != norm.WorkspaceID || lease.ProjectID != norm.WorkspaceID {
		return errors.New("后台签发租约的工作空间与预期不一致")
	}
	if lease.GoalID != norm.GoalID || lease.GoalRevision != norm.GoalRevision {
		return errors.New("后台签发租约的目标或修订与预期不一致")
	}
	if lease.RunID != norm.RunID || lease.StepID != norm.StepID {
		return errors.New("后台签发租约的 run/step 与请求绑定不一致")
	}
	if lease.AllowPropose != wantPropose || lease.AllowReceipt != wantReceipt {
		return errors.New("后台签发租约的能力范围与请求目的不一致")
	}
	if strings.TrimSpace(lease.Subject) == "" {
		return errors.New("后台签发租约缺少受信主体标识")
	}
	if len(norm.AllowedDrivers) > 0 && !slices.Equal(lease.AllowedDrivers, norm.AllowedDrivers) {
		return errors.New("后台签发租约的驱动白名单与请求不一致")
	}
	return nil
}

func validateInteractionSafeID(raw, label string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%s 不能为空", label)
	}
	if len(s) > 160 || s == "." || s == ".." || strings.Contains(s, "..") {
		return "", fmt.Errorf("%s 格式非法或超出长度上限", label)
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return "", fmt.Errorf("%s 包含非法字符", label)
		}
	}
	return s, nil
}

func validateInteractionSuiteID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 160 || strings.Contains(s, "..") || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") {
		return "", errors.New("suite_id 格式非法")
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '\\' {
			return "", errors.New("suite_id 包含非法字符")
		}
	}
	return s, nil
}

func resolveInteractionMCPBinary(explicit string) (string, error) {
	chosen := strings.TrimSpace(explicit)
	if chosen == "" {
		chosen = strings.TrimSpace(os.Getenv(InteractionMCPBinaryEnv))
	}
	if chosen != "" {
		if !filepath.IsAbs(chosen) {
			return "", errors.New("TEDA_MCP_BINARY 必须是 teda-mcp 可执行文件的绝对路径")
		}
		return checkInteractionMCPBinary(chosen)
	}
	self, err := os.Executable()
	if err != nil {
		return "", errors.New("无法定位当前可执行文件以查找同级 teda-mcp")
	}
	return checkInteractionMCPBinary(siblingPath(self, "teda-mcp"))
}

func checkInteractionMCPBinary(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil || !checkInteractionMCPExecutable(info) {
		return "", errors.New("找不到可执行文件：需要已安装的同级 teda-mcp，或用 TEDA_MCP_BINARY 指定绝对路径")
	}
	return path, nil
}

func createPrivateInteractionTempDir(tempRoot string) (string, error) {
	base := strings.TrimSpace(tempRoot)
	if base != "" {
		if !filepath.IsAbs(base) {
			return "", errors.New("TempRoot 必须是绝对路径")
		}
		if err := os.MkdirAll(base, 0o700); err != nil {
			return "", errors.New("无法创建受控动作临时根目录")
		}
		info, err := os.Lstat(base)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("受控动作临时根目录必须是真实目录，不能是符号链接")
		}
	}
	dir, err := os.MkdirTemp(base, "teda-imcp-*")
	if err != nil {
		return "", errors.New("无法创建私有临时凭据目录")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", errors.New("无法收紧私有临时凭据目录为 0700")
	}
	if err := checkPrivateDir(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func generateDistinctMCPToken(nativeClient *uiclient.Client, forbidden ...string) (string, error) {
	for range 8 {
		tok, err := generateInteractionMCPToken()
		if err != nil {
			return "", errors.New("无法生成模型 MCP 专用凭据")
		}
		tok = strings.TrimSpace(tok)
		if len(tok) < 16 {
			return "", errors.New("生成的模型 MCP 凭据长度不合法")
		}
		clash := nativeClient != nil && nativeClient.MatchesToken(tok)
		for _, other := range forbidden {
			if other != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(other)) == 1 {
				clash = true
				break
			}
		}
		if !clash {
			return tok, nil
		}
	}
	return "", errors.New("无法生成与后台及桥接凭据严格分离的模型 MCP 凭据")
}

func buildInteractionMCPArgs(transport InteractionMCPTransport, norm normalizedInteractionMCPOptions, bindingPath, bridgePath string) []string {
	sub := "stdio"
	if transport == InteractionMCPTransportHTTP {
		sub = "serve"
	}
	args := []string{sub}
	if transport == InteractionMCPTransportHTTP {
		args = append(args, "--listen", "127.0.0.1:0")
	}
	if norm.WorkspaceDir != "" {
		args = append(args, "--workspace-dir", norm.WorkspaceDir)
	}
	args = append(args, "--workspace-id", norm.WorkspaceID)
	if norm.StateDir != "" {
		args = append(args, "--state-dir", norm.StateDir)
	}
	args = append(args,
		"--goal-binding", bindingPath,
		"--interaction-connection", bridgePath,
		"--token-env", InteractionMCPTokenEnv,
		"--interaction-token-env", InteractionBridgeTokenEnv,
	)
	return args
}

func ensureNoSecretInArgs(args []string, nativeClient *uiclient.Client, secrets ...string) error {
	for _, arg := range args {
		if nativeClient != nil && nativeClient.ContainsToken(arg) {
			return errors.New("安全拦截：受控动作 MCP 命令行参数严禁包含凭据")
		}
		for _, sec := range secrets {
			if sec != "" && strings.Contains(arg, sec) {
				return errors.New("安全拦截：受控动作 MCP 命令行参数严禁包含凭据")
			}
		}
	}
	return nil
}

func buildInteractionMCPEnv(mcpToken, bridgeToken string) []string {
	dropKeys := []string{TokenEnv, InteractionMCPTokenEnv, InteractionBridgeTokenEnv, feedback.HostConfigEnv}
	if keyEnv := strings.TrimSpace(os.Getenv(l3model.EnvModelKeyEnv)); keyEnv != "" {
		dropKeys = append(dropKeys, keyEnv)
	}
	if cfg, err := l3model.Load(l3model.LoadOptions{}); err == nil {
		if keyEnv := strings.TrimSpace(cfg.Model.APIKeyEnv); keyEnv != "" {
			dropKeys = append(dropKeys, keyEnv)
		}
	}
	env := withoutEnvFold(os.Environ(), dropKeys...)
	filtered := make([]string, 0, len(env)+2)
	for _, item := range env {
		name, _, ok := strings.Cut(item, "=")
		if !ok || l3model.IsSecretEnvKey(name) || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(name)), "TEDA_ADVISER_") {
			continue
		}
		filtered = append(filtered, item)
	}
	filtered = append(filtered,
		InteractionMCPTokenEnv+"="+mcpToken,
		InteractionBridgeTokenEnv+"="+bridgeToken,
	)
	return filtered
}

func withoutEnvFold(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
	for _, item := range env {
		name, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		skip := false
		for _, key := range keys {
			if strings.EqualFold(name, key) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, item)
		}
	}
	return out
}

func startStdioInteractionMCPChild(binary string, args []string, workDir, mcpToken, bridgeToken string) (*managedMCPChild, error) {
	cmd := exec.Command(binary, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = buildInteractionMCPEnv(mcpToken, bridgeToken)

	child := &managedMCPChild{
		transport: InteractionMCPTransportStdio,
		binary:    binary,
		args:      slices.Clone(args),
		cmd:       cmd,
		exited:    make(chan struct{}),
		drained:   make(chan struct{}),
	}
	close(child.drained)
	// stderr 仅统计字节数不落日志，彻底阻断路径或异常输出泄漏。
	cmd.Stderr = countWriter{n: &child.stderrBytes}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, errors.New("无法建立受控动作 MCP stdio 输入管道")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, errors.New("无法建立受控动作 MCP stdio 输出管道")
	}
	child.stdin = stdin
	child.stdout = stdout

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, errors.New("无法启动受控动作 teda-mcp stdio 子进程")
	}
	child.pid = cmd.Process.Pid
	go func() {
		wErr := cmd.Wait()
		child.waitMu.Lock()
		child.waitErr = wErr
		child.waitMu.Unlock()
		close(child.exited)
	}()
	return child, nil
}

func startHTTPInteractionMCPChild(
	ctx context.Context,
	binary string,
	args []string,
	workDir string,
	mcpToken string,
	bridgeToken string,
	nativeClient *uiclient.Client,
	nativeToken string,
	readyTimeout time.Duration,
) (*managedMCPChild, *resourceapi.Readiness, error) {
	cmd := exec.Command(binary, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = buildInteractionMCPEnv(mcpToken, bridgeToken)

	child := &managedMCPChild{
		transport: InteractionMCPTransportHTTP,
		binary:    binary,
		args:      slices.Clone(args),
		cmd:       cmd,
		exited:    make(chan struct{}),
		drained:   make(chan struct{}),
	}
	cmd.Stderr = countWriter{n: &child.stderrBytes}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, errors.New("无法建立受控动作 MCP HTTP 就绪管道")
	}
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		return nil, nil, errors.New("无法启动受控动作 teda-mcp serve 子进程")
	}
	child.pid = cmd.Process.Pid
	go func() {
		wErr := cmd.Wait()
		child.waitMu.Lock()
		child.waitErr = wErr
		child.waitMu.Unlock()
		close(child.exited)
	}()

	readyCh := make(chan string, 1)
	go func() {
		defer close(child.drained)
		reader := bufio.NewReaderSize(stdout, maxReadinessBytes)
		line, rErr := reader.ReadSlice('\n')
		if rErr == nil {
			readyCh <- string(line)
		} else {
			readyCh <- ""
		}
		_, _ = io.Copy(io.Discard, reader)
		_, _ = io.Copy(io.Discard, stdout)
		_ = stdout.Close()
	}()

	timer := time.NewTimer(readyTimeout)
	defer timer.Stop()
	var line string
	select {
	case <-ctx.Done():
		_ = child.stop(DefaultInteractionMCPStopTimeout)
		return nil, nil, fmt.Errorf("等待受控动作 teda-mcp HTTP 就绪已中止：%w", ctx.Err())
	case <-timer.C:
		_ = child.stop(DefaultInteractionMCPStopTimeout)
		return nil, nil, errors.New("受控动作 teda-mcp HTTP 未在期限内报告就绪")
	case line = <-readyCh:
		if strings.TrimSpace(line) == "" {
			_ = child.stop(DefaultInteractionMCPStopTimeout)
			return nil, nil, errors.New("受控动作 teda-mcp HTTP 未按合同输出就绪信息")
		}
	}

	ready, err := parseInteractionMCPReadiness(line, nativeClient, nativeToken, bridgeToken, mcpToken)
	if err != nil {
		_ = child.stop(DefaultInteractionMCPStopTimeout)
		return nil, nil, err
	}
	return child, &ready, nil
}

func parseInteractionMCPReadiness(line string, nativeClient *uiclient.Client, secrets ...string) (resourceapi.Readiness, error) {
	if nativeClient != nil && nativeClient.ContainsToken(line) {
		return resourceapi.Readiness{}, errors.New("受控动作 teda-mcp 就绪输出包含凭据，已拒绝")
	}
	for _, sec := range secrets {
		if sec != "" && strings.Contains(line, sec) {
			return resourceapi.Readiness{}, errors.New("受控动作 teda-mcp 就绪输出包含凭据，已拒绝")
		}
	}
	var ready resourceapi.Readiness
	if err := uiprotocol.DecodeStrict([]byte(strings.TrimSpace(line)), &ready); err != nil {
		return resourceapi.Readiness{}, errors.New("受控动作 teda-mcp 就绪信息不符合合同")
	}
	if ready.Service != resourceapi.ServerName {
		return resourceapi.Readiness{}, errors.New("受控动作 teda-mcp 就绪服务标识不符")
	}
	host, port, err := net.SplitHostPort(ready.Address)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() {
		return resourceapi.Readiness{}, errors.New("受控动作 teda-mcp 就绪地址必须为本机回环字面 IP")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return resourceapi.Readiness{}, errors.New("受控动作 teda-mcp 就绪端口非法")
	}
	for _, pair := range []struct {
		raw, wantPath string
	}{
		{ready.MCPURL, "/mcp"},
		{ready.HTTPURL, "/api/func_routes"},
		{ready.HealthURL, "/healthz"},
	} {
		u, uErr := url.Parse(pair.raw)
		if uErr != nil || u.Scheme != "http" || u.Host != ready.Address || u.Path != pair.wantPath ||
			u.User != nil || u.Opaque != "" || u.RawPath != "" || u.RawQuery != "" ||
			u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
			return resourceapi.Readiness{}, errors.New("受控动作 teda-mcp 就绪入口地址不符合合同")
		}
	}
	return ready, nil
}

func (c *managedMCPChild) stop(stopTimeout time.Duration) error {
	if c == nil {
		return nil
	}
	c.stopOnce.Do(func() {
		if c.stdin != nil {
			_ = c.stdin.Close()
		}
		select {
		case <-c.exited:
			// 子进程已退出并完成 Wait 回收，不再向已回收 PID 发送信号。
		default:
			if c.cmd != nil && c.cmd.Process != nil {
				_ = signalInteractionMCPTerminate(c.cmd.Process)
			}
			if !awaitSignal(c.exited, stopTimeout) {
				select {
				case <-c.exited:
				default:
					if c.cmd != nil && c.cmd.Process != nil {
						_ = c.cmd.Process.Kill()
					}
				}
				if !awaitSignal(c.exited, killWait) {
					c.stopErr = errors.New("受控动作 teda-mcp 子进程无法终止")
					return
				}
			}
		}
		awaitSignal(c.drained, killWait)
		if c.stdout != nil {
			_ = c.stdout.Close()
		}
	})
	return c.stopErr
}

func issueLeaseViaNativeClient(
	ctx context.Context,
	client *uiclient.Client,
	req interactionbridge.IssueLeaseRequest,
) (interactionbridge.IssueLeaseResponse, error) {
	if client == nil {
		return interactionbridge.IssueLeaseResponse{}, errors.New("缺少私有原生后台客户端")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return interactionbridge.IssueLeaseResponse{}, errors.New("桥接租约请求序列化失败")
	}
	status, body, err := client.PostNativeBridgeJSON(ctx, interactionbridge.PathIssue, payload)
	if err != nil {
		return interactionbridge.IssueLeaseResponse{}, err
	}
	if status != http.StatusOK {
		return interactionbridge.IssueLeaseResponse{}, mapNativeBridgeClientError(status, body)
	}
	var out interactionbridge.IssueLeaseResponse
	if err := uiprotocol.DecodeStrict(body, &out); err != nil {
		return interactionbridge.IssueLeaseResponse{}, errors.New("后台返回的桥接租约响应不符合严格协议格式")
	}
	if strings.TrimSpace(out.Token) == "" || strings.TrimSpace(out.LeaseID) == "" {
		return interactionbridge.IssueLeaseResponse{}, errors.New("后台返回的桥接租约不完整")
	}
	if client.MatchesToken(out.Token) {
		return interactionbridge.IssueLeaseResponse{}, errors.New("后台返回的桥接令牌与原生凭据未分离，已拒绝使用")
	}
	if strings.TrimSpace(req.ExpectedBackendInstanceID) != "" && out.BackendInstanceID != req.ExpectedBackendInstanceID {
		return interactionbridge.IssueLeaseResponse{}, errors.New("后台返回实例标识与预期不一致")
	}
	return out, nil
}

func revokeLeaseViaNativeClient(
	ctx context.Context,
	client *uiclient.Client,
	req interactionbridge.RevokeLeaseRequest,
) (interactionbridge.RevokeLeaseResponse, error) {
	if client == nil {
		return interactionbridge.RevokeLeaseResponse{}, errors.New("缺少私有原生后台客户端")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return interactionbridge.RevokeLeaseResponse{}, errors.New("桥接租约撤销请求序列化失败")
	}
	status, body, err := client.PostNativeBridgeJSON(ctx, interactionbridge.PathRevoke, payload)
	if err != nil {
		return interactionbridge.RevokeLeaseResponse{}, err
	}
	if status != http.StatusOK {
		return interactionbridge.RevokeLeaseResponse{}, mapNativeBridgeClientError(status, body)
	}
	var out interactionbridge.RevokeLeaseResponse
	if err := uiprotocol.DecodeStrict(body, &out); err != nil {
		return interactionbridge.RevokeLeaseResponse{}, errors.New("后台返回的桥接租约撤销响应不符合严格协议格式")
	}
	return out, nil
}

func mapNativeBridgeClientError(status int, body []byte) error {
	var er interactionbridge.ErrorResponse
	if err := uiprotocol.DecodeStrict(body, &er); err == nil && strings.TrimSpace(er.Message) != "" {
		return errors.New(strings.TrimSpace(er.Message))
	}
	switch status {
	case http.StatusUnauthorized:
		return errors.New("本机原生后台凭据无效或已被拒绝")
	case http.StatusForbidden:
		return errors.New("受控动作桥接租约请求被后台拒绝")
	case http.StatusConflict:
		return errors.New("后台实例或目标修订已变化，旧桥接绑定已失效")
	case http.StatusNotFound:
		return errors.New("目标记录或受控动作桥接路由不存在")
	default:
		return fmt.Errorf("本机后台受控动作桥接返回状态 %d", status)
	}
}
