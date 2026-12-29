package resourceapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ToolAskL2 = "ask_l2"
	ToolAskL3 = "ask_l3"
	ToolAskL4 = "ask_l4"
)

// AskInitiation 记录通过身份绑定及解码的一次 MCP 提问调用。
// TargetRef 表示请求中的目标选择，尚未授予访问权。宿主提供稳定密钥时，摘要可在重启后继续关联。
// 调用者重试时须沿用 command_id。省略时网关为调用生成独立标识。
type AskInitiation struct {
	Tool        string    `json:"tool"`
	WorkspaceID string    `json:"workspace_id"`
	From        string    `json:"from"`
	TargetRef   string    `json:"target_ref"`
	CommandID   string    `json:"command_id"`
	OccurredAt  time.Time `json:"occurred_at"`
}

// AskActivity 关联同一逻辑提问的观察阶段。
type AskActivity struct {
	AskInitiation
	Phase string
}

// CrossLayerAskInput 指定询问的目标及普通业务问题。省略 From 时使用绑定主体。
type CrossLayerAskInput struct {
	From     string       `json:"from,omitempty"`
	To       string       `json:"to"`
	QAndOpts AskUserInput `json:"q_and_opts"`
}

// AskRouteResolver 按 Binding、固定目标层和请求的目标选择符核验咨询权限。
// 返回 nil 即拒绝。只在已授权时返回绑定到该目标的普通咨询处理器。
type AskRouteResolver func(ctx context.Context, from Binding, layer, to string) (AskDispatch, error)

// AskDispatch 向已核验的目标咨询。CommandID 是网关生成的有域摘要。
type AskDispatch func(ctx context.Context, in AskUserInput) (*AskUserOutput, error)

func (d *Dispatcher) askUserRoute() boundRoute {
	route := bind(d, FuncAskUser, nil, d.AskUser, nil)
	tool := newTool(ToolAskUser, "提出普通业务澄清问题（如补齐预算、场合或修改范围）。严禁索取密码、密钥、令牌、凭据或替代审批。")
	attachMCP(&route, tool,
		func(ctx context.Context, _ *mcp.CallToolRequest, b Binding, in AskUserInput, _ *hintDeduper) (*mcp.CallToolResult, *AskUserOutput, error) {
			event := d.newAskInitiation(b, ToolAskUser, "", in.CommandID)
			_ = d.observeAskInitiation(ctx, event)
			out, err := d.AskUser(ctx, b, in)
			return nil, out, err
		})
	return route.inCatalog(catalogConsultations)
}

func (d *Dispatcher) crossLayerAskRoutes() []boundRoute {
	var routes []boundRoute
	for _, target := range [...]struct{ tool, layer string }{{ToolAskL2, "L2"}, {ToolAskL3, "L3"}, {ToolAskL4, "L4"}} {
		tool := newTool(target.tool, "向获准的 "+target.layer+" 目标提出普通业务咨询。仅限咨询，不执行写入或审批。")
		var route boundRoute
		attachMCP(&route, tool,
			func(ctx context.Context, _ *mcp.CallToolRequest, b Binding, in CrossLayerAskInput, _ *hintDeduper) (*mcp.CallToolResult, *AskUserOutput, error) {
				out, err := d.askLayer(ctx, b, target.tool, target.layer, in)
				return nil, out, err
			})
		routes = append(routes, route.inCatalog(catalogConsultations))
	}
	return routes
}

func (d *Dispatcher) askLayer(ctx context.Context, b Binding, tool, layer string, in CrossLayerAskInput) (out *AskUserOutput, err error) {
	to := strings.TrimSpace(in.To)
	event := d.newAskInitiation(b, tool, to, in.QAndOpts.CommandID)
	if err := d.observeAskInitiation(ctx, event); err != nil {
		return nil, NewProblem("AccessDenied", "当前承接未获咨询采集授权。")
	}
	in.QAndOpts.CommandID = event.CommandID
	var timedOut bool
	defer func() {
		if out != nil && !out.ConsultationSentAt.IsZero() {
			d.recordAskPhase(ctx, event, "sent", out.ConsultationSentAt)
		}
		if out != nil && !out.ConsultationAnsweredAt.IsZero() {
			d.recordAskPhase(ctx, event, "answered", out.ConsultationAnsweredAt)
		}
		if err != nil {
			phase := "denied"
			if timedOut || ctx.Err() != nil {
				phase = "timeout"
			}
			d.recordAskPhase(ctx, event, phase, time.Now().UTC())
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, wrapError(err)
	}
	if in.From != "" && in.From != b.SubjectID {
		return nil, NewProblem("AccessDenied", "from 与受信调用主体不一致。")
	}
	if to == "" || len(to) > 256 {
		return nil, NewProblem("InvalidQuery", "to 须为 1 至 256 字节的目标标识。")
	}
	if err := validatePlainAsk(in.QAndOpts); err != nil {
		return nil, err
	}
	dispatch, err := d.resolveAskRoute(ctx, b.Clone(), layer, to)
	if err := ctx.Err(); err != nil {
		return nil, wrapError(err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		timedOut = true
		return nil, wrapError(err)
	}
	if err != nil || dispatch == nil {
		return nil, NewProblem("AccessDenied", "当前绑定未获准咨询该目标。")
	}
	out, err = dispatch(ctx, in.QAndOpts)
	timedOut = errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
	return out, wrapError(err)
}

func (d *Dispatcher) observesAsk() bool {
	return d.askObserver != nil || d.recordAskActivity != nil
}

func (d *Dispatcher) newAskInitiation(b Binding, tool, to, commandID string) AskInitiation {
	if !d.observesAsk() {
		return AskInitiation{}
	}
	targetRef := d.askDigest("target", b.Caller.WorkspaceID, b.Caller.StoreID, b.Caller.BrandID, b.Caller.TeamID, tool, to)
	if commandID == "" {
		commandID = rand.Text()
	}
	commandID = d.askDigest("command", targetRef, b.SubjectID, b.GoalID, commandID)
	return AskInitiation{
		Tool: tool, WorkspaceID: b.Caller.WorkspaceID, From: b.SubjectID,
		TargetRef: targetRef, CommandID: commandID, OccurredAt: time.Now().UTC(),
	}
}

func (d *Dispatcher) observeAskInitiation(ctx context.Context, event AskInitiation) error {
	if d.askObserver != nil {
		d.askObserver(event)
	}
	return d.recordAskPhase(ctx, event, "entry", event.OccurredAt)
}

func (d *Dispatcher) recordAskPhase(ctx context.Context, event AskInitiation, phase string, at time.Time) error {
	if d.recordAskActivity == nil {
		return nil
	}
	event.OccurredAt = at
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := d.recordAskActivity(ctx, AskActivity{AskInitiation: event, Phase: phase}); err != nil {
		d.logger.Warn("提问指标记录失败", "phase", phase)
		return err
	}
	return nil
}

func (d *Dispatcher) askDigest(domain string, values ...string) string {
	mac := hmac.New(sha256.New, d.askObservationKey[:])
	fmt.Fprintln(mac, domain)
	for _, value := range values {
		fmt.Fprintf(mac, "%q\n", value)
	}
	return hex.EncodeToString(mac.Sum(nil))
}
