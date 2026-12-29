package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/runmodel"
)

// ErrClosed 表示 agent 侧先关闭了 ACP 流（进程退出或 stdout 结束）。
var ErrClosed = errors.New("execution: acp connection closed")

// sdkJoinTimeout 是 Close 之后等待 SDK 自有 goroutine 退出的上限。
const sdkJoinTimeout = 5 * time.Second

// sdkQueuedNotifications 是 SDK 入站通知队列容量。它必须明显大于 maxPendingFrames：发布前缓冲
// 按设计只保留 64 帧，但如果 SDK 队列先满，合法的子进度突发会被误判为过载并关闭连接。
// 4 倍余量让本地预根缓冲先到达自己的上限并按设计丢弃，同时仍受 MaxNotificationBytes 的
// 字节上限约束，保持有界内存。
const sdkQueuedNotifications = 4 * maxPendingFrames

// acpConn 是 SDK ClientSideConnection 的薄包装。连接、请求关联、队列、通知顺序与关闭都由 SDK
// 持有；本类型只保留 session.go 需要的类型化调用面，不实现任何 JSON-RPC 细节。
type acpConn struct {
	peer    *acp.ClientSideConnection
	log     *sdkLog
	eofGate *promptEOFGate
}

type promptTrackingWriter struct {
	w    io.Writer
	gate *promptEOFGate
}

func (w promptTrackingWriter) Write(p []byte) (int, error) {
	// 必须在写出给对端前登记 session/prompt 的请求 ID，确保与入站响应比对存在严格 happens-before。
	w.gate.noteOutboundFrame(p)
	return w.w.Write(p)
}

func (w promptTrackingWriter) Close() error {
	if closer, ok := w.w.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// newACPConn 把容器 stdin/stdout 交给 SDK。client 必须在调用前完整构造：SDK 构造成功后立即开始
// 读取，回调可能先于本函数返回到达。
func newACPConn(client *policyClient, stdin io.Writer, stdout io.ReadCloser, cfg Config) (*acpConn, error) {
	lg := newSDKLog()
	gate := newPromptEOFGate()
	sr := newStrictReader(stdout, cfg.FrameLimit, cfg.TotalByteLimit)
	sr.eofGate = gate
	peer, err := acp.NewClientSideConnectionWithOptions(client, promptTrackingWriter{w: stdin, gate: gate},
		sr, acp.ConnectionOptions{
			MaxFrameSize:           cfg.FrameLimit,
			MaxPendingRequests:     16,
			MaxHandlerConcurrency:  cfg.MaxConcurrentRequests,
			MaxQueuedRequests:      cfg.MaxConcurrentRequests,
			MaxQueuedNotifications: sdkQueuedNotifications,
			// 队列按字节有界，但须容纳数条接近单帧上限的通知同时排队，否则合法突发会被当作过载关闭。
			MaxNotificationBytes: 4 * cfg.FrameLimit,
			MaxQueuedWrites:      32,
			RejectBatch:          true,
			Logger:               slog.New(lg),
		})
	if err != nil {
		gate.release()
		return nil, fmt.Errorf("execution: acp connection: %w", err)
	}
	return &acpConn{peer: peer, log: lg, eofGate: gate}, nil
}

// policyClient 是 SDK 的标准 Client 回调：权限请求交给 permissionBroker，session/update 交给
// projector，"_" 扩展方法交给 Config 注册的 providerExtensions。host fs 与 terminal 接口刻意不实现，
// SDK 对这些方法返回 method-not-found。
type policyClient struct {
	broker *permissionBroker
	proj   *projector
	ext    *providerExtensions
	// run 是扩展调用的 run 绑定；未绑定（零值）时任何扩展调用都被拒绝。
	run extRun
}

func (c *policyClient) RequestPermission(ctx context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return c.broker.requestPermission(ctx, p)
}

func (c *policyClient) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	c.proj.sessionUpdate(n)
	return nil
}

func (c *policyClient) HandleExtensionMethod(ctx context.Context, method string, params json.RawMessage) (any, error) {
	return c.ext.handle(ctx, method, params, c.run)
}

// initialize 发送类型化 initialize，声明 v1 subagents 能力并校验协议主版本。
func (c *acpConn) initialize(ctx context.Context) (string, error) {
	return c.initializeWithCaps(ctx, acp.ClientCapabilities{Subagents: &acp.SubagentCapabilities{}})
}

func (c *acpConn) initializeWithCaps(ctx context.Context, caps acp.ClientCapabilities) (string, error) {
	// 声明 session.notices 让 agent 把运行时警告作为独立 notice 发送，不冒充 agent_message_chunk。
	if caps.Session == nil {
		caps.Session = &acp.ClientSessionCapabilities{Notices: &acp.NoticeCapabilities{}}
	} else if caps.Session.Notices == nil {
		session := *caps.Session
		session.Notices = &acp.NoticeCapabilities{}
		caps.Session = &session
	}
	resp, err := c.peer.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion:    acp.WireProtocolVersion,
		ClientCapabilities: caps,
	})
	if err != nil {
		return "", wrapRPC("initialize", err)
	}
	if resp.ProtocolVersion != acp.WireProtocolVersion {
		return "", fmt.Errorf("%w: agent protocol version %d, want %d", ErrProtocol, resp.ProtocolVersion, acp.WireProtocolVersion)
	}
	name := ""
	if resp.AgentInfo != nil {
		name = strings.TrimSpace(resp.AgentInfo.Name + " " + resp.AgentInfo.Version)
	}
	return name, nil
}

func (c *acpConn) prompt(ctx context.Context, sessionID, text string) (string, error) {
	defer c.eofGate.release()
	resp, err := c.peer.Prompt(ctx, acp.PromptRequest{
		SessionId: acp.SessionId(sessionID),
		Prompt:    []acp.ContentBlock{{Text: &acp.ContentBlockText{Type: "text", Text: text}}},
	})
	if err != nil {
		return "", wrapRPC("session/prompt", err)
	}
	if resp.StopReason == "" {
		return "", fmt.Errorf("%w: session/prompt returned empty stopReason", ErrProtocol)
	}
	return string(resp.StopReason), nil
}

// cancelSession 发送标准 session/cancel notification。它没有对端回执：
// 返回 nil 仅表示通知已写入 ACP 传输层，停止仍须结合子运行状态更新或执行容器/沙箱回收核对确认。
func (c *acpConn) cancelSession(ctx context.Context, sessionID string) error {
	if c == nil || c.peer == nil {
		return errors.New("execution: acp connection is unavailable")
	}
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w: sessionId is required for session/cancel", runmodel.ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.peer.Cancel(cctx, acp.CancelNotification{SessionId: acp.SessionId(sessionID)}); err != nil {
		return wrapRPC("session/cancel", err)
	}
	return nil
}

// close 关闭连接并有界 join SDK 自有 goroutine。SDK 的正常关闭原因映射为 nil；协议违规已在
// 请求路径上以 ErrProtocol 返回，这里不重复报告。
func (c *acpConn) close() error {
	c.eofGate.release()
	_ = c.peer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), sdkJoinTimeout)
	defer cancel()
	err := c.peer.Wait(ctx)
	switch {
	case err == nil, errors.Is(err, acp.ErrConnectionClosed), errors.Is(err, acp.ErrPeerClosed), errors.Is(err, ErrProtocol):
		return nil
	}
	return fmt.Errorf("execution: acp connection join failed: %w", err)
}

// wrapRPC 把 SDK 的请求错误映射到本包的结束状态：入站 guard 的协议违规保留 ErrProtocol，
// agent 先关闭映射为 ErrClosed，其余（JSON-RPC 错误响应等）原样带步骤名返回。
func wrapRPC(step string, err error) error {
	switch {
	case errors.Is(err, ErrProtocol), errors.Is(err, ErrClosed):
	case errors.Is(err, acp.ErrPeerClosed):
		err = fmt.Errorf("%w: %v", ErrClosed, err)
	}
	return fmt.Errorf("%s: %w", step, err)
}

// sdkLog 是交给 SDK 的 slog.Handler。SDK 的 handler 失败日志会带 method 与 err，err 文本可能
// 含解码细节，所以这里只保留级别、固定消息与方法名，正文与键一律不进入日志记录。
type sdkLog struct {
	mu      sync.Mutex
	entries []string
}

func newSDKLog() *sdkLog { return &sdkLog{} }

func (l *sdkLog) Enabled(context.Context, slog.Level) bool { return true }

func (l *sdkLog) Handle(_ context.Context, r slog.Record) error {
	method := ""
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "method" {
			method = truncate(a.Value.String(), 64)
		}
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.entries) < 16 {
		l.entries = append(l.entries, r.Level.String()+" "+truncate(r.Message, 64)+" method="+method)
	}
	return nil
}

func (l *sdkLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *sdkLog) WithGroup(string) slog.Handler      { return l }

// warnings 是 SDK 记录的告警条数（有界）。通知解码失败等只在这里留下元数据，供 run 结束时诊断。
func (c *acpConn) warnings() int { return len(c.log.snapshot()) }

func (l *sdkLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.entries...)
}
