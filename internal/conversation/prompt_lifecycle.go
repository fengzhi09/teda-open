package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/acp-go-sdk"
)

// peerClient 把 SDK 回调显式绑定到发起连接的 acpPeer，确保旧 peer 的迟到通知绝不会混入新 peer。
type peerClient struct {
	c *Conversation
	p *acpPeer
}

func (pc *peerClient) RequestPermission(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return pc.c.RequestPermission(ctx, req)
}

func (pc *peerClient) HandleExtensionMethod(ctx context.Context, method string, params json.RawMessage) (any, error) {
	return pc.c.HandleExtensionMethod(ctx, method, params)
}

func (pc *peerClient) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	seq, _ := readerSeqFromContext(ctx)
	return pc.c.handleSessionUpdate(pc.p, n, seq)
}

// handle 是 Client 回调的 MethodHandler 入口，与 SDK ClientSideConnection 的分发等价（本宿主只实现
// session/update、request_permission 与扩展方法），但它运行在启动前安装了读取线程准入钩子的连接上。
func (pc *peerClient) handle(ctx context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
	switch {
	case method == acp.ClientMethodSessionUpdate:
		var n acp.SessionNotification
		if err := json.Unmarshal(params, &n); err != nil {
			return nil, acp.NewInvalidParams(map[string]any{"error": err.Error()})
		}
		if err := n.Validate(); err != nil {
			return nil, acp.NewInvalidParams(map[string]any{"error": err.Error()})
		}
		return nil, requestErrorOf(pc.SessionUpdate(ctx, n))
	case method == acp.ClientMethodSessionRequestPermission:
		var req acp.RequestPermissionRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, acp.NewInvalidParams(map[string]any{"error": err.Error()})
		}
		if err := req.Validate(); err != nil {
			return nil, acp.NewInvalidParams(map[string]any{"error": err.Error()})
		}
		resp, err := pc.RequestPermission(ctx, req)
		if err != nil {
			return nil, requestErrorOf(err)
		}
		return resp, nil
	case strings.HasPrefix(method, "_"):
		resp, err := pc.HandleExtensionMethod(ctx, method, params)
		if err != nil {
			return nil, requestErrorOf(err)
		}
		return resp, nil
	default:
		return nil, acp.NewMethodNotFound(method)
	}
}

func requestErrorOf(err error) *acp.RequestError {
	if err == nil {
		return nil
	}
	var re *acp.RequestError
	if errors.As(err, &re) {
		return re
	}
	return acp.NewInternalError(map[string]any{"error": err.Error()})
}

// readerSeqKey 携带 SDK 读取线程按帧顺序准入通知时分配的顺序号（见 newPeerConnection）。
type readerSeqKey struct{}

func readerSeqFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	seq, ok := ctx.Value(readerSeqKey{}).(uint64)
	return seq, ok
}

// newPeerConnection 创建宿主侧 ACP 连接。它在启动前安装读取线程准入钩子：每条入站通知按线上顺序获得
// 递增顺序号并随 ctx 交给 SessionUpdate，输入窗口据此丢弃“在本请求窗口安装之前就已到达”的数据，
// 而不依赖通知 worker 的分发时机，也不需要任何等待。
func newPeerConnection(pc *peerClient, peerInput io.Writer, peerOutput io.Reader) (*acp.Connection, error) {
	conn, err := acp.NewUnstartedConnection(pc.handle, peerInput, peerOutput, sdkLimits)
	if err != nil {
		return nil, err
	}
	conn.SetInboundAdmission(func(ctx context.Context, _ string, _ json.RawMessage, kind acp.InboundKind) (context.Context, *acp.RequestError) {
		if kind != acp.InboundNotification {
			return ctx, nil
		}
		return context.WithValue(ctx, readerSeqKey{}, pc.p.readerSeq.Add(1)), nil
	})
	conn.Start()
	return conn, nil
}

// activePrompt 是一次 session/prompt 的输入窗口：只接收该 peer、该 session 在应答到达之前发出的数据。
// ACP 的 session/update 不带请求 ID，因此窗口以（peer、session、读取顺序、本次应答）为界：
//   - 窗口安装时记录读取线程已准入的通知顺序号 admitSeq；更早到达的数据不可能属于本次请求，一律丢弃，
//     无论 SDK 通知 worker 何时才分发它们；
//   - 应答到达时由 ObserveResponse 关闭窗口（closed），SDK 保证应答之后到达的通知在窗口关闭后才分发，一律丢弃；
//   - 窗口随本次请求结束或放弃被摘除，之后到达的数据没有在途窗口，同样丢弃；
//   - 窗口安装之后、应答之前到达的数据只能归属到“当前 prompt”，无法再区分是模型输出还是同会话上的旧数据，
//     受限工作循环必须按严格协议校验，校验不通过绝不执行、绝不自动重发。
type activePrompt struct {
	peer     *acpPeer
	sid      string
	overSig  *cancelSignal
	admitSeq uint64
	closed   bool
	// reqID 是关闭窗口的 JSON-RPC 应答 ID，仅用于核对窗口由本次请求的应答关闭。
	reqID string
}

// promptOptions 为共享请求取消生命周期提供可测试的上下文与短时限参数；零值沿用包级默认时限。
type promptOptions struct {
	waitCtx     context.Context
	cancel      *cancelSignal
	ackTimeout  time.Duration
	joinTimeout time.Duration
}

// promptOutcome 是一次 session/prompt 结束后宿主实际观察到的事实。
// 明确区分“对端确认已停（stopped）”“对端完整结束（completed）”与“停止未确认/连接不可用（dead/aborted/connDead）”：
// 本地等待上限到期或主动断开绝不冒充远端已停；只要停止未确认，dead 为真且该 peer 在返回前已被关闭回收、绝不复用。
type promptOutcome struct {
	resp              acp.PromptResponse
	err               error
	cancelSent        bool   // 宿主为本次在途请求发出过一次 session/cancel
	cancelWanted      bool   // 本轮用户取消信号已经触发（可能早于或晚于应答）
	timedOut          bool   // 等待上限先于应答触发
	over              bool   // 本次请求期间触发了单轮/单步流量上限
	notDispatched     bool   // 等待上下文在派发前已结束，请求未发出
	aborted           bool   // 宿主已放弃等待、断开连接并终止该 peer
	connDead          bool   // 底层 ACP 连接已断开
	dead              bool   // 该 peer 不得再复用，且返回前已关闭回收
	procStopConfirmed bool   // dead 时受管进程组/Job 是否已确认彻底退出
	procStopDetail    string // 进程组回收脱敏说明
}

// stopped 报告对端是否明确以 stopReason=cancelled 结束了本次请求。
func (o promptOutcome) stopped() bool {
	return !o.aborted && o.err == nil && o.resp.StopReason == acp.StopReasonCancelled
}

// completed 报告对端是否以 stopReason=end_turn 正常结束了本次请求。
func (o promptOutcome) completed() bool {
	return !o.aborted && o.err == nil && o.resp.StopReason == acp.StopReasonEndTurn
}

// promptResult 是单次 PreparedRequest 派发与等待 goroutine 的唯一产出；容量为 1 保证无接收者时也能立即退出。
type promptResult struct {
	resp acp.PromptResponse
	err  error
}

type promptTrigger uint8

const (
	triggerNone promptTrigger = iota
	triggerTimeout
	triggerWaitCancel
	triggerUserCancel
	triggerOverflow
)

// promptCall 绑定一个具体的 acpPeer、session 与 PreparedRequest。
// Dispatch 与 Wait 只绑定会话生命期 c.ctx，不直接绑定 turn/work 超时上下文，
// 因此超时或用户取消时不会提前抛弃本地待收应答，仍可发一次 session/cancel 并等待对端回执。
type promptCall struct {
	peer       *acpPeer
	req        *acp.PreparedRequest[acp.PromptResponse]
	ctx        context.Context
	stop       context.CancelFunc
	dispatched chan struct{}
	res        chan promptResult
	cancelOnce sync.Once
	cancelSent bool
}

func sigFired(sig *cancelSignal) bool {
	return sig != nil && sig.fired()
}

func (c *Conversation) installActivePrompt(p *acpPeer, overSig *cancelSignal) *activePrompt {
	// 先读取顺序号再安装窗口：读取线程若已把某条通知准入并计数，它必然早于本次请求，窗口安装后会被丢弃。
	active := &activePrompt{peer: p, sid: p.sid, overSig: overSig, admitSeq: p.readerSeq.Load()}
	c.mu.Lock()
	c.active = active
	c.mu.Unlock()
	return active
}

// markPromptResponded 关闭本请求的输入窗口。它作为 PreparedRequest 的 ObserveResponse 运行：
// SDK 先等应答之前入队的全部通知分发完毕，再调用观察器，最后才允许分发应答之后到达的通知，
// 所以关闭之后到达的 session/update 不再属于本次请求的应答，一律丢弃，不需要任何等待或排空。
func (c *Conversation) markPromptResponded(active *activePrompt, reqID string) {
	c.mu.Lock()
	if active != nil {
		active.closed = true
		active.reqID = reqID
	}
	c.mu.Unlock()
}

func (c *Conversation) clearActivePrompt(active *activePrompt, over *bool) {
	c.mu.Lock()
	if c.active == active {
		c.active = nil
	}
	if over != nil && c.over {
		*over = true
	}
	c.mu.Unlock()
}

// startPrompt 在 p 的 session 上准备并异步派发一条 session/prompt；active 是本次请求的输入窗口。
func (p *acpPeer) startPrompt(text string, active *activePrompt) *promptCall {
	parent := context.Background()
	if p.c != nil && p.c.ctx != nil {
		parent = p.c.ctx
	}
	ctx, stop := context.WithCancel(parent)
	call := &promptCall{
		peer:       p,
		ctx:        ctx,
		stop:       stop,
		dispatched: make(chan struct{}),
		res:        make(chan promptResult, 1),
	}
	req, err := acp.PrepareRequest[acp.PromptResponse](p.conn, acp.AgentMethodSessionPrompt, acp.PromptRequest{
		SessionId: acp.SessionId(p.sid),
		Prompt:    []acp.ContentBlock{{Text: &acp.ContentBlockText{Type: "text", Text: text}}},
	})
	if err != nil {
		stop()
		call.res <- promptResult{err: err}
		return call
	}
	call.req = req
	if p.c != nil {
		// 观察器在应答解码后、任何后续通知分发前运行：用它关闭本次请求的输入窗口。
		_ = req.ObserveResponse(func(_ context.Context, resp acp.RPCResponse) error {
			p.c.markPromptResponded(active, string(resp.RequestID))
			return nil
		})
	}
	go func() {
		resp, err := call.run()
		call.res <- promptResult{resp: resp, err: err}
	}()
	return call
}

// run 先完成单次派发再等待应答。若派发阶段失败且请求可能已经写入传输层，则立即断开该 peer，
// 防止状态未知的请求残留在后续复用的连接上。
func (c *promptCall) run() (acp.PromptResponse, error) {
	err := c.req.Dispatch(c.ctx, acp.DispatchOptions{
		Abort: func(error) error {
			c.peer.abort()
			return nil
		},
	})
	if err != nil {
		c.req.Abandon()
		if acp.RequestMayHaveBeenSubmitted(err) {
			c.peer.abort()
		}
		return acp.PromptResponse{}, err
	}
	close(c.dispatched)
	return c.req.Wait(c.ctx)
}

// sendCancel 向原 peer 的原 session 至多发送一次 session/cancel。
func (c *promptCall) sendCancel(timeout time.Duration) {
	c.cancelOnce.Do(func() {
		c.cancelSent = true
		c.peer.cancelTurnWithTimeout(timeout)
	})
}

// await 驱动单次请求的等待、首次取消、确认回执与超时放弃回收生命周期。
func (c *promptCall) await(opts promptOptions, active *activePrompt) promptOutcome {
	ackTimeout := opts.ackTimeout
	if ackTimeout <= 0 {
		ackTimeout = cancelAckTimeout
	}
	join := opts.joinTimeout
	if join <= 0 {
		join = joinTimeout
	}
	var convDone <-chan struct{}
	if c.peer.c != nil && c.peer.c.ctx != nil {
		convDone = c.peer.c.ctx.Done()
	}
	convClosed := func() bool {
		return c.peer.c != nil && c.peer.c.ctx != nil && c.peer.c.ctx.Err() != nil
	}
	var waitDone <-chan struct{}
	if opts.waitCtx != nil {
		waitDone = opts.waitCtx.Done()
	}
	var sigDone <-chan struct{}
	if opts.cancel != nil {
		sigDone = opts.cancel.done
	}
	var overDone <-chan struct{}
	if active != nil && active.overSig != nil {
		overDone = active.overSig.done
	}

	trigger := triggerNone
	var r promptResult
	settled := false
	select {
	case r = <-c.res:
		settled = true
	case <-waitDone:
		if convClosed() {
			return c.abandon(promptOutcome{cancelWanted: sigFired(opts.cancel)}, active, join)
		}
		if errors.Is(opts.waitCtx.Err(), context.DeadlineExceeded) {
			trigger = triggerTimeout
		} else {
			trigger = triggerWaitCancel
		}
	case <-sigDone:
		if convClosed() {
			return c.abandon(promptOutcome{cancelWanted: true}, active, join)
		}
		trigger = triggerUserCancel
	case <-overDone:
		if convClosed() {
			return c.abandon(promptOutcome{cancelWanted: sigFired(opts.cancel), over: true}, active, join)
		}
		trigger = triggerOverflow
	case <-convDone:
		return c.abandon(promptOutcome{cancelWanted: sigFired(opts.cancel)}, active, join)
	}

	if !settled {
		select {
		case r = <-c.res:
			// 应答与取消/超时同时就绪：本请求已结束，不再向对端发取消，也不把已完成结果记成超时或取消。
			settled = true
			trigger = triggerNone
		default:
		}
	}

	out := promptOutcome{
		timedOut: trigger == triggerTimeout,
		over:     trigger == triggerOverflow,
	}

	if !settled {
		ackTimer := time.NewTimer(ackTimeout)
		defer ackTimer.Stop()

		// 确保 session/prompt 已写入连接后再发 session/cancel，避免取消通知抢在请求前到达对端。
		select {
		case <-c.dispatched:
			select {
			case r = <-c.res:
				settled = true
			default:
			}
		case r = <-c.res:
			settled = true
		case <-ackTimer.C:
			select {
			case r = <-c.res:
				settled = true
			default:
				out.cancelWanted = sigFired(opts.cancel)
				return c.abandon(out, active, join)
			}
		case <-convDone:
			out.cancelWanted = sigFired(opts.cancel)
			return c.abandon(out, active, join)
		}

		if !settled {
			c.sendCancel(ackTimeout)
			select {
			case r = <-c.res:
			case <-ackTimer.C:
				select {
				case r = <-c.res:
				default:
					out.cancelWanted = sigFired(opts.cancel)
					return c.abandon(out, active, join)
				}
			case <-convDone:
				out.cancelWanted = sigFired(opts.cancel)
				return c.abandon(out, active, join)
			}
		}
	}

	out.resp, out.err = r.resp, r.err
	out.cancelSent = c.cancelSent
	out.cancelWanted = sigFired(opts.cancel)
	c.release()
	return out
}

// abandon 在对端未确认停止或会话关闭时放弃本地等待：
// 先摘除 activePrompt 挡住迟到通知，再释放请求槽、断开连接并终止该 peer 进程，最后有界等待调用 goroutine 退出。
func (c *promptCall) abandon(base promptOutcome, active *activePrompt, join time.Duration) promptOutcome {
	base.aborted = true
	base.dead = true
	base.cancelSent = c.cancelSent
	if c.peer.c != nil {
		c.peer.c.clearActivePrompt(active, &base.over)
	}
	if c.req != nil {
		c.req.Abandon()
	}
	c.stop()
	c.peer.abort()
	t := time.NewTimer(join)
	defer t.Stop()
	select {
	case r := <-c.res:
		base.resp, base.err = r.resp, r.err
	case <-t.C:
	}
	return base
}

func (c *promptCall) release() {
	c.stop()
	if c.req != nil {
		c.req.Abandon()
	}
}

// prompt 以默认时限执行一次共享的 session/prompt 取消等待与对端回收生命周期；普通对话与受限执行共用。
func (p *acpPeer) prompt(waitCtx context.Context, text string, sig *cancelSignal) promptOutcome {
	return p.promptWithOptions(text, promptOptions{
		waitCtx:     waitCtx,
		cancel:      sig,
		ackTimeout:  cancelAckTimeout,
		joinTimeout: joinTimeout,
	})
}

func (p *acpPeer) notDispatchedOutcome(err error, cancelWanted, timedOut bool) promptOutcome {
	out := promptOutcome{
		err:           err,
		cancelWanted:  cancelWanted,
		timedOut:      timedOut,
		notDispatched: true,
	}
	if p.conn != nil {
		select {
		case <-p.conn.Done():
			out.connDead = true
			out.dead = true
		default:
		}
	}
	if out.dead {
		r := p.close()
		out.procStopConfirmed = r.Confirmed
		out.procStopDetail = r.Detail
	}
	return out
}

// promptWithOptions 执行单次 prompt 生命周期，并在停止未确认或连接失效时立即关闭回收原 peer。
func (p *acpPeer) promptWithOptions(text string, opts promptOptions) promptOutcome {
	c := p.c
	if c != nil && c.ctx != nil && c.ctx.Err() != nil {
		r := p.close()
		return promptOutcome{cancelWanted: sigFired(opts.cancel), aborted: true, dead: true, procStopConfirmed: r.Confirmed, procStopDetail: r.Detail}
	}
	if sigFired(opts.cancel) {
		return p.notDispatchedOutcome(nil, true, false)
	}
	if opts.waitCtx != nil && opts.waitCtx.Err() != nil {
		return p.notDispatchedOutcome(opts.waitCtx.Err(), false, errors.Is(opts.waitCtx.Err(), context.DeadlineExceeded))
	}

	var active *activePrompt
	if c != nil {
		active = c.installActivePrompt(p, newCancelSignal())
	}
	call := p.startPrompt(text, active)
	out := call.await(opts, active)
	if c != nil {
		// 应答已由 ObserveResponse 关闭窗口；摘除窗口后到达的数据没有在途 prompt，同样被丢弃。
		// 这里不做任何等待：SDK 已保证应答之后的通知在窗口关闭后才分发。
		c.clearActivePrompt(active, &out.over)
	}

	if p.conn != nil {
		select {
		case <-p.conn.Done():
			out.connDead = true
		default:
		}
	}

	unconfirmed := out.aborted || out.connDead ||
		(out.err != nil && (out.cancelSent || out.cancelWanted || out.timedOut || out.over)) ||
		(out.over && !out.stopped()) ||
		(out.timedOut && !out.notDispatched && !out.stopped() && !out.completed()) ||
		(out.cancelSent && !out.stopped() && !out.completed())
	if unconfirmed {
		out.dead = true
	}
	if out.dead {
		r := p.close()
		out.procStopConfirmed = r.Confirmed
		out.procStopDetail = r.Detail
	}
	return out
}
