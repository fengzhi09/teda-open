package conversation

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"teda/internal/interaction"
	"teda/internal/interaction/browser"
	"teda/internal/interaction/desktop"
)

const (
	// actionOfferMarker 是顾问模式在自然语言回复末尾提出受控动作提议时必须独立成行的尾段起始标记。
	actionOfferMarker = "【TEDA_ACTION_OFFER】"
	// maxActionOfferBytes 限制受控动作提议尾段在内存中的上限；超限按单轮流量上限失败，绝不截断。
	maxActionOfferBytes = 16 * 1024

	actionOfferReqMax         = 1000
	actionOfferTitleMax       = 200
	actionOfferAppIDMax       = 160
	actionOfferWinTitleMax    = 256
	actionOfferControlIDMax   = 128
	actionOfferRoleMax        = 64
	actionOfferLocatorMax     = 256
	actionOfferLabelMax       = 256
	actionOfferAttrMax        = 64
	actionOfferTextMax        = 4096
	actionOfferURLMax         = 2048
	actionOfferSummaryMax     = 320
	actionOfferAssertionsMax  = 16
	actionOfferAssertIDMax    = 64
	actionOfferAssertValueMax = 512
	actionOfferMaxBytesLimit  = 1 << 20
	actionOfferRegionMaxDim   = 16384
)

const (
	actionOfferStatusFormat = "已形成受控动作提议（尚未授权，也未访问任何地址、接触窗口或执行操作）。\n" +
		"可在界面核对目标、动作、控件、预期影响与前置条件，经你单独确认后才会提交提案与批准；也可以继续补充，新的回答会替换本提议。"
	actionOfferInvalidStatusFormat = "模型给出的受控动作提议未通过校验（%s），本轮未形成提议，也未执行任何操作。请补充或澄清后再试。"
	actionOfferNoBodyReason        = "提议缺少中文可见说明"
	actionOfferOverflowReason      = "提议尾段超过长度上限"
)

// AdviserActionDriverSnapshot 保存宿主当前已登记驱动的只读快照；
// 内部标识（ID/Version/InstanceID）仅供后台修订核验，绝不暴露给模型提示词。
type AdviserActionDriverSnapshot struct {
	ID         string
	Kind       string
	Version    string
	InstanceID string
	Title      string
	Summary    string
	Actions    []string
	Scopes     []string
	Enabled    bool
	Available  bool
}

// AdviserActionGrantSnapshot 保存当前活动目标有效授权的只读快照；
// 授权 ID、目标 ID/修订与原生窗口 ID 仅供后台校验与修订防复用，绝不暴露给模型提示词。
type AdviserActionGrantSnapshot struct {
	GrantID        string
	GoalID         string
	GoalRevision   uint64
	DriverID       string
	DriverVersion  string
	Scopes         []string
	AllowedTargets []interaction.TargetScopeRule
	Status         string
	ExpiresAtUnix  int64
}

// AdviserActionContext 保存宿主在本轮发起前捕获的受控动作工具、目标与授权快照。
// 给模型的提示词只取脱敏业务摘要，绝不泄露 host 身份、驱动编号/实例、目标 ID/修订、授权 ID 或原生窗口 ID。
type AdviserActionContext struct {
	WorkspaceID       string
	WorkspaceReadOnly bool
	ReadOnlyReason    string
	ExplicitGoalID    string
	ActiveGoalCount   int
	GoalSelected      bool
	GoalID            string
	GoalRevision      uint64
	GoalTitle         string
	Drivers           []AdviserActionDriverSnapshot
	Grants            []AdviserActionGrantSnapshot
	DriverGapSummary  string
}

// ActionOffer 是顾问模式下通过严格纯校验的受控动作提议。
// 仅保留模型合法提出的需求、页面/窗口提示、动作、控件、非敏感参数与预期影响，
// 以及宿主签发标识和发起轮次的只读上下文快照；绝不含模型自报的 host 身份、工具编号、授权、目标标识、窗口 ID 或时限。
type ActionOffer struct {
	OfferID     string
	CommandID   string
	Requirement string
	Title       string
	Target      interaction.TargetRef
	Control     interaction.ControlRef
	Action      interaction.ActionKind
	Params      interaction.ActionParams
	Expected    interaction.ExpectedOutcome
	Context     *AdviserActionContext
}

// CurrentActionOffer 返回指定会话当前仍有效的受控动作提议（副本）：
// 编号与最新轮次必须匹配，且未被新轮次、取消、失败或关闭作废。
func (o *Owner) CurrentActionOffer(convRef, offerID string) (ActionOffer, bool) {
	o.mu.Lock()
	c := o.convs[convRef]
	o.mu.Unlock()
	if c == nil || strings.TrimSpace(offerID) == "" {
		return ActionOffer{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actionOffer == nil || c.stage != StageIdle ||
		c.actionOffer.OfferID != offerID || c.actionOffer.CommandID != c.lastID {
		return ActionOffer{}, false
	}
	return *cloneActionOffer(c.actionOffer), true
}

// CurrentActionOfferSnapshot 原子核验指定会话与轮次当前仍有效的受控动作提议，
// 并在同一把会话锁下返回一致快照，避免先核验后读快照的竞态窗口。
// commandID 非空时要求与提议轮次及最新轮次完全一致；为空时仅要求提议属于当前最新轮次且会话空闲。
func (o *Owner) CurrentActionOfferSnapshot(convRef, commandID, offerID string) (Snapshot, bool) {
	o.mu.Lock()
	c := o.convs[convRef]
	o.mu.Unlock()
	if c == nil || strings.TrimSpace(offerID) == "" {
		return Snapshot{}, false
	}
	cmdID := strings.TrimSpace(commandID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actionOffer == nil || c.stage != StageIdle ||
		c.actionOffer.OfferID != offerID || c.actionOffer.CommandID != c.lastID {
		return Snapshot{}, false
	}
	if cmdID != "" && c.actionOffer.CommandID != cmdID {
		return Snapshot{}, false
	}
	return c.snapshotLocked(), true
}

// ConsumeActionOffer 原子核验并一次性消费指定会话与轮次的受控动作提议；消费后立即清空，防止重放复用。
func (o *Owner) ConsumeActionOffer(convRef, commandID, offerID string) (ActionOffer, bool) {
	o.mu.Lock()
	c := o.convs[convRef]
	o.mu.Unlock()
	if c == nil || strings.TrimSpace(offerID) == "" || strings.TrimSpace(commandID) == "" {
		return ActionOffer{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.actionOffer == nil || c.stage != StageIdle || c.actionOffer.OfferID != offerID ||
		c.actionOffer.CommandID != commandID || c.lastID != commandID {
		return ActionOffer{}, false
	}
	out := *cloneActionOffer(c.actionOffer)
	c.actionOffer = nil
	return out, true
}

func cloneAdviserActionContext(src *AdviserActionContext) *AdviserActionContext {
	if src == nil {
		return nil
	}
	dst := *src
	if len(src.Drivers) > 0 {
		dst.Drivers = make([]AdviserActionDriverSnapshot, len(src.Drivers))
		for i, d := range src.Drivers {
			cp := d
			if len(d.Actions) > 0 {
				cp.Actions = append([]string(nil), d.Actions...)
			}
			if len(d.Scopes) > 0 {
				cp.Scopes = append([]string(nil), d.Scopes...)
			}
			dst.Drivers[i] = cp
		}
	}
	if len(src.Grants) > 0 {
		dst.Grants = make([]AdviserActionGrantSnapshot, len(src.Grants))
		for i, g := range src.Grants {
			cp := g
			if len(g.Scopes) > 0 {
				cp.Scopes = append([]string(nil), g.Scopes...)
			}
			if len(g.AllowedTargets) > 0 {
				cp.AllowedTargets = append([]interaction.TargetScopeRule(nil), g.AllowedTargets...)
			}
			dst.Grants[i] = cp
		}
	}
	return &dst
}

func cloneActionOffer(src *ActionOffer) *ActionOffer {
	if src == nil {
		return nil
	}
	dst := *src
	if src.Params.Region != nil {
		r := *src.Params.Region
		dst.Params.Region = &r
	}
	if len(src.Expected.Assertions) > 0 {
		dst.Expected.Assertions = append([]interaction.OutcomeAssertion(nil), src.Expected.Assertions...)
	}
	dst.Context = cloneAdviserActionContext(src.Context)
	return &dst
}

func newActionOfferID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", ErrNoRef
	}
	return "action-offer-" + hex.EncodeToString(b), nil
}

func containsAnyAdviserMarker(s string) bool {
	return strings.Contains(s, goalOfferMarker) ||
		strings.Contains(s, draftQuestionMarker) ||
		strings.Contains(s, actionOfferMarker) ||
		strings.Contains(s, workOfferMarker)
}

// adviserActionOfferContext 指导顾问在用户请求受控浏览器或桌面窗口操作时给出可校验的结构化动作提议，
// 与正式目标提议和草稿提问互斥，且严禁自报宿主身份、工具编号、授权、目标/窗口标识或时限。
// supportsDraftQuestion 为 false 时绝不提及草稿提问尾标，保持未声明草稿提问客户端的提示词隔离。
func adviserActionOfferContext(supportsDraftQuestion bool) string {
	mutexClause := fmt.Sprintf("%s 与 %s 严格互斥，绝不可混用。", actionOfferMarker, goalOfferMarker)
	clarifyClause := "请直接用中文自然语言向用户发起澄清提问。"
	if supportsDraftQuestion {
		mutexClause = fmt.Sprintf("%s 与 %s、%s 严格互斥，绝不可混用。", actionOfferMarker, goalOfferMarker, draftQuestionMarker)
		clarifyClause = fmt.Sprintf("请优先用 %s 提出结构化澄清问题（题面与理由仅客观描述候选页面或窗口，不要出现“授权/批准/审批”等字样），或用中文自然语言向用户澄清。", draftQuestionMarker)
	}
	return fmt.Sprintf(`受控动作直接提案能力（仅在用户请求浏览器页面操作或桌面窗口操作时使用，不影响普通问答、编程与客服）：
- 当用户直接说类似“帮我去这个页面读库存”“在页面填入数量并点击”“查看当前授权窗口标题”等需要浏览器（BU）或桌面窗口（CU）执行的具体交互需求时：
  1. 不要让用户从头填表、手写配置或手工执行命令；优先输出结构化受控动作提议。
  2. 先用简短中文说明拟执行的需求、目标页面或窗口、控件、动作及预期影响，并明确说明这只是只读提议，尚未授权、不会自动访问地址也不会自动批准或执行。
  3. 独立一行严格输出：%s
  4. 紧接着输出一个 json 代码围栏，围栏内只能是一个 JSON 对象，顶层字段仅限：requirement、title、target、action、control、params、expected。
     * requirement（必填）：简明描述用户需求；title（可选）：简短标题（空工程尚无活动目标时供界面起草目标）。
     * target（必填）：
       - 网页站点：{"kind":"site","url":"https://..."}（可选同源 site_origin；严禁携带用户名密码、token、api_key 等凭据或非 http/https 协议）。
       - 桌面窗口：{"kind":"window","app_id":"...","window_title":"..."}（仅作应用与标题提示，严禁编造或填写 window_id、process_id、context_id，更不能把模糊窗口标题当作窗口 ID）。
     * action（必填，封闭枚举）：read、screenshot、click、input、navigate、verify（窗口目标不支持 navigate）。
     * control（click/input 必填 control_id；read/verify 可按需填 control_id/role/locator/label）：严禁指向密码框、密钥/令牌/验证码或终端控件，locator 严禁含脚本表达式。
     * params（可选，仅非敏感参数）：text（仅 input）、clear_first（仅 input）、url（仅同源 navigate）、attribute（仅 read/verify，禁止剪贴板）、region（仅 screenshot/read 的局部 {x,y,width,height}）、max_bytes。
     * expected（必填）：{"summary":"预期影响与核对说明","assertions":[{"id":"...","kind":"...","control_id":"...","expected_value":"..."}]}（assertions 可省略）。
  5. 围栏结束后不要再输出任何内容；每次最多输出一种尾段，%s
- 澄清原则：如果用户未给出页面地址且当前无唯一已授权站点，或存在多个已授权窗口/无法可靠唯一确定目标窗口，绝不要猜测网址或把模糊标题当作窗口 ID，%s
- 严格禁区：
  * 绝不输出任何宿主身份、驱动/工具编号或版本、授权/权限/批准字段、目标/运行/步骤/提案/窗口/上下文 ID、时限/超时字段（如 subject、driver_id、driver_version、grant_id、approved、goal_id、goal_revision、run_id、step_id、window_id、process_id、context_id、ttl_seconds、timeout_ms 等）。
  * 绝不输出密码、令牌、密钥、URL 中凭据参数、全屏截图请求、敏感明文、任意代码或命令脚本。
  * 即使空工程尚无活动目标，也可按需求直接输出 %s（无需绑定编程套件或预置演示客服），由宿主补充可供界面建立持久议题与目标的草稿及运行信息。`,
		actionOfferMarker, mutexClause, clarifyClause, actionOfferMarker)
}

// formatAdviserActionContext 将宿主实时受控动作能力与当前范围快照格式化为脱敏提示词片段。
// 绝不输出任何内部 ID（goal_id/goal_revision/driver_id/driver_version/driver_instance_id/grant_id/window_id/process_id/context_id/workspace_id）、
// 宿主磁盘路径或凭据。
func formatAdviserActionContext(ctx *AdviserActionContext) string {
	if ctx == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("[宿主实时受控动作工具明细（只读参考，严禁在尾段 JSON 中自报任何内部 ID、驱动编号、授权或时限）]\n")
	if ctx.WorkspaceReadOnly {
		b.WriteString("- 当前工作区处于只读降级模式，不提供受控动作执行能力")
		if s := interaction.SanitizeSummary(ctx.ReadOnlyReason); s != "" {
			b.WriteString("（")
			b.WriteString(s)
			b.WriteString("）")
		}
		b.WriteString("。\n")
		return b.String()
	}

	// 1. 可用驱动能力摘要（只公开类别、状态、动作和作用域，不公开 driver_id/version/instance_id）。
	if len(ctx.Drivers) == 0 {
		b.WriteString("- 受控动作驱动：当前未登记可用浏览器或桌面驱动")
		if s := interaction.SanitizeSummary(ctx.DriverGapSummary); s != "" {
			b.WriteString("（")
			b.WriteString(s)
			b.WriteString("）")
		}
		b.WriteString("。\n")
	} else {
		b.WriteString("- 受控动作驱动：\n")
		for _, d := range ctx.Drivers {
			status := "不可用"
			switch {
			case !d.Enabled:
				status = "已停用"
			case d.Available:
				status = "已就绪"
			}
			label := interaction.SanitizeSummary(d.Title)
			if label == "" {
				label = d.Kind
			}
			b.WriteString(fmt.Sprintf("  * %s（类别 %s，%s）：动作 [%s]，作用域 [%s]\n",
				label, d.Kind, status, strings.Join(d.Actions, ", "), strings.Join(d.Scopes, ", ")))
		}
	}

	// 2. 活动目标状态摘要（不暴露 goal_id 或 revision）。
	switch {
	case ctx.GoalSelected:
		title := interaction.SanitizeSummary(ctx.GoalTitle)
		if title == "" {
			title = "当前活动目标"
		}
		b.WriteString(fmt.Sprintf("- 活动目标状态：已确定唯一活动目标「%s」。\n", title))
	case ctx.ActiveGoalCount == 0:
		b.WriteString("- 活动目标状态：当前空工程尚无活动目标；如用户请求受控动作，仍可直接提出结构化动作提议（无需绑定编程套件或预置演示客服），宿主会补充目标草稿与运行信息交界面确认创建。\n")
	default:
		b.WriteString(fmt.Sprintf("- 活动目标状态：当前工作区存在 %d 个活动目标且尚未选定具体目标；切勿假定已授权或跨目标借用权限。\n", ctx.ActiveGoalCount))
	}

	// 3. 当前活动目标已授权的站点与桌面窗口摘要（绝不输出 window_id/process_id/grant_id）。
	type siteSummary struct {
		origin string
		prefix string
		scopes []string
	}
	type winSummary struct {
		appID       string
		titlePrefix string
		scopes      []string
	}
	var sites []siteSummary
	var windows []winSummary
	for _, g := range ctx.Grants {
		if g.Status != string(interaction.GrantActive) {
			continue
		}
		for _, r := range g.AllowedTargets {
			switch r.Kind {
			case interaction.TargetSite:
				sites = append(sites, siteSummary{
					origin: interaction.SanitizeSummary(r.SiteOrigin),
					prefix: interaction.SanitizeSummary(r.PathPrefix),
					scopes: g.Scopes,
				})
			case interaction.TargetWindow:
				windows = append(windows, winSummary{
					appID:       interaction.SanitizeSummary(r.AppID),
					titlePrefix: interaction.SanitizeSummary(r.WindowTitlePrefix),
					scopes:      g.Scopes,
				})
			}
		}
	}

	if ctx.GoalSelected {
		if len(sites) == 0 && len(windows) == 0 {
			b.WriteString("- 当前活动目标授权范围：暂无有效站点或桌面窗口授权（可先形成动作提议供界面引导授权，但严禁伪称已授权）。\n")
		} else {
			b.WriteString("- 当前活动目标已授权范围：\n")
			if len(sites) > 0 {
				b.WriteString(fmt.Sprintf("  * 已授权站点（共 %d 项）：\n", len(sites)))
				for i, st := range sites {
					if st.prefix != "" {
						b.WriteString(fmt.Sprintf("    %d. 来源 %s，路径前缀 %s（作用域：%s）\n", i+1, st.origin, st.prefix, strings.Join(st.scopes, ", ")))
					} else {
						b.WriteString(fmt.Sprintf("    %d. 来源 %s（作用域：%s）\n", i+1, st.origin, strings.Join(st.scopes, ", ")))
					}
				}
			}
			if len(windows) > 0 {
				b.WriteString(fmt.Sprintf("  * 已授权桌面窗口（共 %d 项；标题仅作提示，严禁当作窗口 ID）：\n", len(windows)))
				for i, w := range windows {
					if w.titlePrefix != "" {
						b.WriteString(fmt.Sprintf("    %d. 应用 %s，标题提示「%s」（作用域：%s）\n", i+1, w.appID, w.titlePrefix, strings.Join(w.scopes, ", ")))
					} else {
						b.WriteString(fmt.Sprintf("    %d. 应用 %s（作用域：%s）\n", i+1, w.appID, strings.Join(w.scopes, ", ")))
					}
				}
				if len(windows) > 1 {
					b.WriteString("    （存在多个已授权窗口：若用户未指明具体窗口，必须发起澄清，严禁猜测或以模糊标题冒充窗口 ID。）\n")
				}
			}
		}
	}
	return b.String()
}

// actionOfferWire 是模型受控动作尾段的严格允许结构；不含宿主身份、工具编号、授权、目标/窗口 ID 或时限。
type actionOfferWire struct {
	Requirement string                  `json:"requirement"`
	Title       string                  `json:"title"`
	Target      actionOfferTargetWire   `json:"target"`
	Action      string                  `json:"action"`
	Control     actionOfferControlWire  `json:"control"`
	Params      actionOfferParamsWire   `json:"params"`
	Expected    actionOfferExpectedWire `json:"expected"`
}

type actionOfferTargetWire struct {
	Kind        string `json:"kind"`
	SiteOrigin  string `json:"site_origin"`
	URL         string `json:"url"`
	AppID       string `json:"app_id"`
	WindowTitle string `json:"window_title"`
}

type actionOfferControlWire struct {
	ControlID string `json:"control_id"`
	Role      string `json:"role"`
	Locator   string `json:"locator"`
	Label     string `json:"label"`
}

type actionOfferParamsWire struct {
	Text       string                 `json:"text"`
	ClearFirst bool                   `json:"clear_first"`
	URL        string                 `json:"url"`
	Attribute  string                 `json:"attribute"`
	Region     *actionOfferRegionWire `json:"region"`
	MaxBytes   int                    `json:"max_bytes"`
}

type actionOfferRegionWire struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

type actionOfferExpectedWire struct {
	Summary    string                     `json:"summary"`
	Assertions []actionOfferAssertionWire `json:"assertions"`
}

type actionOfferAssertionWire struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	ControlID     string `json:"control_id"`
	ExpectedValue string `json:"expected_value"`
}

// actionOfferForbiddenKeys 全面拦截模型试图自报的宿主身份、工具编号、授权、目标/窗口标识、时限、代码或敏感标志。
var actionOfferForbiddenKeys = []string{
	// host 身份与工作空间/实例
	"subject", "caller", "caller_role", "actor", "actor_role", "actor_id", "client_id",
	"project_id", "workspace_id", "workspace_ref", "workspace", "instance_id",
	"backend_instance_id", "expected_backend_instance_id", "expected_workspace_id",
	"conversation_ref", "agent_ref", "agent", "trusted_host",
	// 工具/驱动编号与套件档位
	"driver_id", "driver_version", "driver_instance_id", "driver", "driver_kind",
	"tool_id", "tool_version", "tool_ref", "tool", "tools",
	"suite_id", "suite_revision", "suite", "profile_ref", "profile", "verifier_ref", "verifier",
	// 授权、审批、作用域与自动执行
	"grant_id", "grant", "grants", "granted_by", "matched_grant_id",
	"approved", "approval_id", "approval", "approve", "authorized", "authorize",
	"permission", "permissions", "scopes", "scope", "allowed_scope", "required_scope",
	"allowed_targets", "confirmed", "auto_approve", "execute", "exec", "dispatched",
	"ready_to_propose", "readiness", "status", "suggested_func", "preconditions",
	// 目标、运行、提案与窗口原生标识
	"goal_id", "goal_revision", "expected_goal_revision", "spec_revision", "topic_id",
	"run_id", "step_id", "proposal_id", "offer_id", "offer_revision", "work_offer_id",
	"command_id", "claim_id", "receipt_id", "evidence_id",
	"context_id", "window_id", "process_id", "pid", "hwnd", "xid",
	"observation_id", "observation_ref", "presentation_digest", "params_digest",
	"params_summary", "impact_preview", "goal_draft", "grant_hint", "goal_candidates",
	// 时限与超时
	"ttl", "ttl_seconds", "timeout", "timeout_ms", "deadline", "deadline_seconds",
	"expires_at", "expires", "duration",
	// 任意代码、脚本、命令与敏感/全屏标志
	"code", "script", "shell", "cmd", "command", "argv", "args", "env", "cwd",
	"eval", "js", "javascript", "python", "bash", "sh", "sql",
	"sensitive", "full_screen", "fullscreen",
	"token", "secret", "password", "passwd", "api_key", "cookie", "authorization",
}

var (
	actionSensitiveQuerySubstrs = []string{
		"password", "passwd", "pwd", "secret", "token", "access_token", "refresh_token",
		"id_token", "api_key", "apikey", "auth", "authorization", "session", "session_id",
		"sid", "cookie", "credential", "credentials", "private_key", "client_secret",
	}
	actionSensitiveControlRoles = map[string]bool{
		"password":      true,
		"password-text": true,
		"secret":        true,
		"passphrase":    true,
		"credential":    true,
		"otp":           true,
		"pin":           true,
		"terminal":      true,
	}
	actionSensitiveControlKeywords = []string{
		"password", "passwd", "passphrase", "secret", "apikey", "api_key", "api-key",
		"access_token", "access-token", "auth_token", "auth-token", "private_key", "private-key",
		"credential", "pincode", "pin_code", "pin-code", "totp", "otp", "cvv",
		"密码", "口令", "密钥", "秘钥", "私钥", "凭据", "凭证", "令牌", "动态码", "验证码",
	}
	actionSiteAssertionKinds = map[string]bool{
		"url_prefix":            true,
		"control_text_equals":   true,
		"control_text_contains": true,
		"control_value_equals":  true,
		"control_state":         true,
	}
	actionWindowAssertionKinds = map[string]bool{
		"window_title_equals":    true,
		"window_title_contains":  true,
		"window_focused":         true,
		"control_text_equals":    true,
		"control_text_contains":  true,
		"control_label_equals":   true,
		"control_label_contains": true,
		"control_state":          true,
	}
	actionAttrPattern   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
	actionAssertIDPat   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)
	actionJWTPattern    = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	actionCodePatterns  = []*regexp.Regexp{
		regexp.MustCompile(`(?i)<\s*/?\s*script\b`),
		regexp.MustCompile(`(?i)\b(javascript|vbscript)\s*:`),
		regexp.MustCompile(`(?i)\bdata\s*:\s*(text/html|application/)`),
		regexp.MustCompile(`(?i)\b(eval|exec|Function)\s*\(`),
		regexp.MustCompile(`(?i)\b(document|window)\s*\.\s*[A-Za-z_]`),
		regexp.MustCompile(`(?i)\b(os\.system|subprocess\.|child_process|require\s*\(|import\s+os\b|import\s+subprocess\b)`),
		regexp.MustCompile(`(?i)\b(bash|sh|zsh|powershell|cmd\.exe)\s+(-c|/c)\b`),
		regexp.MustCompile(`(?i)\brm\s+-rf\b`),
		regexp.MustCompile(`(?i)(^|\s)#!/(usr/|bin/)`),
		regexp.MustCompile(`\$\([^)]+\)`),
	}
)

// parseActionOfferTail 严格解析受控动作提议标记后的尾段：只接受单个 json 围栏或裸 JSON 对象，
// 拒绝冲突尾段标记、截断、多对象、尾随正文、重复键、禁止或未知字段、敏感明文、URL 令牌与任意代码。
func parseActionOfferTail(tail string) (ActionOffer, error) {
	norm := strings.TrimSpace(stripTrailingMcodeNotice(strings.ReplaceAll(tail, "\r\n", "\n")))
	if norm == "" {
		return ActionOffer{}, errors.New("动作提议尾段为空")
	}
	if containsAnyAdviserMarker(norm) {
		return ActionOffer{}, errors.New("动作提议尾段包含冲突的协议标记")
	}
	if strings.HasPrefix(norm, "```") {
		body, ok := unwrapGoalOfferFence(norm)
		if !ok {
			return ActionOffer{}, errors.New("动作提议尾段的代码围栏不完整或其后含有额外内容")
		}
		norm = body
	}
	if len(norm) > maxActionOfferBytes {
		return ActionOffer{}, errors.New(actionOfferOverflowReason)
	}
	return decodeActionOffer([]byte(norm))
}

func decodeActionOffer(raw []byte) (ActionOffer, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	keys, err := collectJSONKeys(dec)
	if err != nil {
		return ActionOffer{}, errors.New("动作提议不是完整的单个 JSON 对象或含重复字段")
	}
	for _, key := range keys {
		for _, banned := range actionOfferForbiddenKeys {
			if strings.EqualFold(key, banned) {
				return ActionOffer{}, fmt.Errorf("动作提议含不允许的字段 %q", banned)
			}
		}
	}
	dec = json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var wire actionOfferWire
	if err := dec.Decode(&wire); err != nil {
		return ActionOffer{}, errors.New("动作提议含未定义字段或字段类型不符")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ActionOffer{}, errors.New("动作提议只能是单个 JSON 对象")
	}
	return validateActionOffer(wire)
}

func validateActionOffer(wire actionOfferWire) (ActionOffer, error) {
	req := strings.TrimSpace(wire.Requirement)
	if req == "" || len(req) > actionOfferReqMax {
		return ActionOffer{}, errors.New("requirement 缺失或过长")
	}
	if err := rejectActionText(req); err != nil {
		return ActionOffer{}, fmt.Errorf("requirement %v", err)
	}

	title := strings.TrimSpace(wire.Title)
	if len(title) > actionOfferTitleMax {
		return ActionOffer{}, errors.New("title 过长")
	}
	if title != "" {
		if err := rejectActionText(title); err != nil {
			return ActionOffer{}, fmt.Errorf("title %v", err)
		}
	}

	action := interaction.ActionKind(strings.ToLower(strings.TrimSpace(wire.Action)))
	if !action.Known() {
		return ActionOffer{}, errors.New("action 必须属于受控封闭动作集合")
	}
	if _, ok := action.RequiredScope(); !ok {
		return ActionOffer{}, errors.New("action 缺少对应作用域")
	}

	targetKind := interaction.TargetKind(strings.ToLower(strings.TrimSpace(wire.Target.Kind)))
	if !targetKind.Known() {
		return ActionOffer{}, errors.New("target.kind 仅支持 site 或 window")
	}

	var normTarget interaction.TargetRef
	switch targetKind {
	case interaction.TargetSite:
		if strings.TrimSpace(wire.Target.AppID) != "" || strings.TrimSpace(wire.Target.WindowTitle) != "" {
			return ActionOffer{}, errors.New("site 目标不得携带窗口字段")
		}
		origin, normURL, err := validateActionSiteTarget(wire.Target.SiteOrigin, wire.Target.URL)
		if err != nil {
			return ActionOffer{}, err
		}
		normTarget = interaction.TargetRef{
			Kind:       interaction.TargetSite,
			SiteOrigin: origin,
			URL:        normURL,
		}
	case interaction.TargetWindow:
		if strings.TrimSpace(wire.Target.URL) != "" || strings.TrimSpace(wire.Target.SiteOrigin) != "" {
			return ActionOffer{}, errors.New("window 目标不得携带站点 URL 字段")
		}
		if action == interaction.ActionNavigate {
			return ActionOffer{}, errors.New("navigate 动作仅适用于 site 目标")
		}
		appID := strings.TrimSpace(wire.Target.AppID)
		winTitle := strings.TrimSpace(wire.Target.WindowTitle)
		if appID == "*" || strings.Contains(appID, "*") {
			return ActionOffer{}, errors.New("target.app_id 禁止通配符")
		}
		if len(appID) > actionOfferAppIDMax {
			return ActionOffer{}, errors.New("target.app_id 过长")
		}
		if appID != "" {
			if err := rejectActionText(appID); err != nil {
				return ActionOffer{}, fmt.Errorf("target.app_id %v", err)
			}
			if strings.ContainsAny(appID, "/\\;|`$\n\r\t") {
				return ActionOffer{}, errors.New("target.app_id 含非法字符")
			}
		}
		if len(winTitle) > actionOfferWinTitleMax {
			return ActionOffer{}, errors.New("target.window_title 过长")
		}
		if winTitle != "" {
			if err := rejectActionText(winTitle); err != nil {
				return ActionOffer{}, fmt.Errorf("target.window_title %v", err)
			}
		}
		if denied, _ := desktop.CheckDeniedApp(appID, "", "", winTitle); denied {
			return ActionOffer{}, errors.New("拒绝操作终端、Shell、密码管理器或认证窗口")
		}
		// 严禁将模型提供的标题或任何提示填入 WindowID；WindowID 仅能由后台从已授权精确绑定规则解析。
		normTarget = interaction.TargetRef{
			Kind:        interaction.TargetWindow,
			AppID:       appID,
			WindowTitle: interaction.SanitizeSummary(winTitle),
		}
	}

	ctrl, err := validateActionControl(wire.Control, action)
	if err != nil {
		return ActionOffer{}, err
	}

	params, err := validateActionParams(action, normTarget, wire.Params)
	if err != nil {
		return ActionOffer{}, err
	}

	expected, err := validateActionExpected(targetKind, wire.Expected)
	if err != nil {
		return ActionOffer{}, err
	}

	return ActionOffer{
		Requirement: req,
		Title:       title,
		Target:      normTarget,
		Control:     ctrl,
		Action:      action,
		Params:      params,
		Expected:    expected,
	}, nil
}

func validateActionSiteTarget(rawOrigin, rawURL string) (string, string, error) {
	rawOrigin = strings.TrimSpace(rawOrigin)
	rawURL = strings.TrimSpace(rawURL)
	if rawOrigin == "" && rawURL == "" {
		return "", "", errors.New("site 目标必须指定 url 或 site_origin")
	}
	var originFromSite, originFromURL, normURL string
	if rawOrigin != "" {
		o, u, err := validateActionURL(rawOrigin)
		if err != nil {
			return "", "", fmt.Errorf("target.site_origin %v", err)
		}
		if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return "", "", errors.New("target.site_origin 不得包含路径、查询参数或片段")
		}
		originFromSite = o
	}
	if rawURL != "" {
		o, u, err := validateActionURL(rawURL)
		if err != nil {
			return "", "", fmt.Errorf("target.url %v", err)
		}
		originFromURL = o
		normURL = canonicalActionURL(o, u)
	}
	if originFromSite != "" && originFromURL != "" && originFromSite != originFromURL {
		return "", "", errors.New("target.site_origin 与 target.url 来源不一致")
	}
	origin := originFromURL
	if origin == "" {
		origin = originFromSite
	}
	if normURL == "" {
		normURL = origin + "/"
	}
	return origin, normURL, nil
}

func validateActionURL(raw string) (string, *url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > actionOfferURLMax {
		return "", nil, errors.New("为空或过长")
	}
	if err := rejectActionText(raw); err != nil {
		return "", nil, err
	}
	if strings.ContainsAny(raw, " \t\r\n`<>\"'") {
		return "", nil, errors.New("含非法空白或脚本字符")
	}
	origin, u, err := browser.NormalizeOrigin(raw)
	if err != nil {
		return "", nil, errors.New("不合法或包含受禁协议/凭据/元数据地址")
	}
	if strings.Contains(u.EscapedPath(), "..") || strings.Contains(u.Path, "..") {
		return "", nil, errors.New("路径禁止包含上级目录段")
	}
	if actionJWTPattern.MatchString(raw) {
		return "", nil, errors.New("疑似包含令牌凭据")
	}
	for k, vals := range u.Query() {
		lk := strings.ToLower(strings.TrimSpace(k))
		for _, sub := range actionSensitiveQuerySubstrs {
			if strings.Contains(lk, sub) {
				return "", nil, errors.New("查询参数疑似包含凭据或令牌")
			}
		}
		for _, v := range vals {
			if err := rejectActionText(v); err != nil {
				return "", nil, errors.New("查询值疑似包含凭据或非法内容")
			}
		}
	}
	if u.Fragment != "" {
		if err := rejectActionText(u.Fragment); err != nil {
			return "", nil, errors.New("片段疑似包含凭据或非法内容")
		}
		lf := strings.ToLower(u.Fragment)
		for _, sub := range actionSensitiveQuerySubstrs {
			if strings.Contains(lf, sub+"=") || strings.Contains(lf, sub+":") {
				return "", nil, errors.New("片段疑似包含凭据或令牌")
			}
		}
	}
	return origin, u, nil
}

func canonicalActionURL(origin string, u *url.URL) string {
	cleanPath := u.Path
	if cleanPath == "" {
		cleanPath = "/"
	} else {
		cleanPath = path.Clean(cleanPath)
		if !strings.HasPrefix(cleanPath, "/") {
			cleanPath = "/" + cleanPath
		}
	}
	out := origin + cleanPath
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

func validateActionControl(wire actionOfferControlWire, action interaction.ActionKind) (interaction.ControlRef, error) {
	ctrl := interaction.ControlRef{
		ControlID: strings.TrimSpace(wire.ControlID),
		Role:      strings.TrimSpace(wire.Role),
		Locator:   strings.TrimSpace(wire.Locator),
		Label:     strings.TrimSpace(wire.Label),
	}
	if len(ctrl.ControlID) > actionOfferControlIDMax || len(ctrl.Role) > actionOfferRoleMax ||
		len(ctrl.Locator) > actionOfferLocatorMax || len(ctrl.Label) > actionOfferLabelMax {
		return interaction.ControlRef{}, errors.New("control 字段过长")
	}
	if err := browser.ValidateControl(ctrl, false); err != nil {
		return interaction.ControlRef{}, errors.New("control 含非法字符或脚本表达式")
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"control_id", ctrl.ControlID},
		{"role", ctrl.Role},
		{"locator", ctrl.Locator},
		{"label", ctrl.Label},
	} {
		if field.value == "" {
			continue
		}
		if err := rejectActionText(field.value); err != nil {
			return interaction.ControlRef{}, fmt.Errorf("control.%s %v", field.name, err)
		}
	}
	if ctrl.ControlID != "" && strings.ContainsAny(ctrl.ControlID, ";|`$\t") {
		return interaction.ControlRef{}, errors.New("control.control_id 含非法元字符")
	}
	if ctrl.Locator != "" && strings.ContainsAny(ctrl.Locator, ";|`$") {
		return interaction.ControlRef{}, errors.New("control.locator 含非法元字符")
	}
	if normRole := desktop.NormalizeRole(ctrl.Role); normRole != "" {
		if actionSensitiveControlRoles[normRole] {
			return interaction.ControlRef{}, errors.New("禁止操作密码框、敏感控件或终端控件")
		}
	}
	for _, field := range []string{ctrl.ControlID, ctrl.Role, ctrl.Locator, ctrl.Label} {
		low := strings.ToLower(field)
		if low == "" {
			continue
		}
		for _, kw := range actionSensitiveControlKeywords {
			if strings.Contains(low, kw) {
				return interaction.ControlRef{}, errors.New("禁止操作密码、凭据或敏感控件")
			}
		}
	}
	if (action == interaction.ActionInput || action == interaction.ActionClick) && ctrl.ControlID == "" {
		return interaction.ControlRef{}, fmt.Errorf("%s 动作必须绑定明确 control_id", action)
	}
	ctrl.Locator = interaction.SanitizeSummary(ctrl.Locator)
	ctrl.Label = interaction.SanitizeSummary(ctrl.Label)
	return ctrl, nil
}

func validateActionParams(action interaction.ActionKind, target interaction.TargetRef, wire actionOfferParamsWire) (interaction.ActionParams, error) {
	if wire.MaxBytes < 0 || wire.MaxBytes > actionOfferMaxBytesLimit {
		return interaction.ActionParams{}, errors.New("params.max_bytes 超出范围")
	}
	var region *interaction.Region
	if wire.Region != nil {
		if action != interaction.ActionScreenshot && action != interaction.ActionRead {
			return interaction.ActionParams{}, errors.New("仅 screenshot 或 read 动作允许指定 region")
		}
		r := wire.Region
		if r.X < 0 || r.Y < 0 || r.Width <= 0 || r.Height <= 0 ||
			r.Width > actionOfferRegionMaxDim || r.Height > actionOfferRegionMaxDim {
			return interaction.ActionParams{}, errors.New("params.region 坐标或尺寸非法")
		}
		region = &interaction.Region{X: r.X, Y: r.Y, Width: r.Width, Height: r.Height}
	}
	if wire.ClearFirst && action != interaction.ActionInput {
		return interaction.ActionParams{}, errors.New("仅 input 动作允许设置 clear_first")
	}

	params := interaction.ActionParams{
		ClearFirst: wire.ClearFirst,
		Attribute:  strings.TrimSpace(wire.Attribute),
		Region:     region,
		MaxBytes:   wire.MaxBytes,
	}

	switch action {
	case interaction.ActionInput:
		if strings.TrimSpace(wire.URL) != "" || params.Attribute != "" {
			return interaction.ActionParams{}, errors.New("input 动作不允许携带 url 或 attribute")
		}
		if wire.Text == "" {
			return interaction.ActionParams{}, errors.New("input 动作缺少 text")
		}
		if len(wire.Text) > actionOfferTextMax {
			return interaction.ActionParams{}, errors.New("input 的 text 过长")
		}
		if err := desktop.ValidateInputText(wire.Text, false, actionOfferTextMax); err != nil {
			return interaction.ActionParams{}, errors.New("input 的 text 含敏感凭据或非法控制字符")
		}
		if err := rejectActionText(wire.Text); err != nil {
			return interaction.ActionParams{}, fmt.Errorf("params.text %v", err)
		}
		params.Text = wire.Text
	case interaction.ActionClick:
		if wire.Text != "" || strings.TrimSpace(wire.URL) != "" || params.Attribute != "" {
			return interaction.ActionParams{}, errors.New("click 动作不允许携带 text、url 或 attribute")
		}
	case interaction.ActionNavigate:
		if target.Kind != interaction.TargetSite {
			return interaction.ActionParams{}, errors.New("navigate 动作仅适用于站点目标")
		}
		if wire.Text != "" || params.Attribute != "" {
			return interaction.ActionParams{}, errors.New("navigate 动作不允许携带 text 或 attribute")
		}
		navOrigin, navU, err := validateActionURL(wire.URL)
		if err != nil {
			return interaction.ActionParams{}, fmt.Errorf("params.url %v", err)
		}
		if navOrigin != target.SiteOrigin {
			return interaction.ActionParams{}, errors.New("navigate 的 params.url 必须与 target.site_origin 同源")
		}
		params.URL = canonicalActionURL(navOrigin, navU)
	case interaction.ActionScreenshot:
		if wire.Text != "" || strings.TrimSpace(wire.URL) != "" || params.Attribute != "" {
			return interaction.ActionParams{}, errors.New("screenshot 动作不允许携带 text、url 或 attribute")
		}
	case interaction.ActionRead, interaction.ActionVerify:
		if wire.Text != "" || strings.TrimSpace(wire.URL) != "" {
			return interaction.ActionParams{}, errors.New("只读动作不允许携带 text 或 url")
		}
		if params.Attribute != "" {
			if len(params.Attribute) > actionOfferAttrMax || !actionAttrPattern.MatchString(params.Attribute) {
				return interaction.ActionParams{}, errors.New("params.attribute 格式不合法")
			}
			if err := desktop.ValidateReadAttribute(params.Attribute); err != nil {
				return interaction.ActionParams{}, errors.New("禁止读取剪贴板或受限属性")
			}
		}
	}

	if target.Kind == interaction.TargetSite {
		// 复用 browser 纯策略校验（视口由实际执行期复核，此处仅校验属性白名单、凭据与同源边界）。
		cfg := browser.Config{ViewportWidth: actionOfferRegionMaxDim, ViewportHeight: actionOfferRegionMaxDim}
		if err := browser.ValidateActionParams(action, params, target.SiteOrigin, cfg); err != nil {
			return interaction.ActionParams{}, errors.New("动作参数未通过浏览器安全策略校验")
		}
	}
	return params, nil
}

func validateActionExpected(targetKind interaction.TargetKind, wire actionOfferExpectedWire) (interaction.ExpectedOutcome, error) {
	summary := strings.TrimSpace(wire.Summary)
	if summary == "" || utf8.RuneCountInString(summary) > actionOfferSummaryMax {
		return interaction.ExpectedOutcome{}, errors.New("expected.summary 缺失或过长")
	}
	if err := rejectActionText(summary); err != nil {
		return interaction.ExpectedOutcome{}, fmt.Errorf("expected.summary %v", err)
	}
	out := interaction.ExpectedOutcome{
		Summary: interaction.SanitizeSummary(summary),
	}
	if len(wire.Assertions) > actionOfferAssertionsMax {
		return interaction.ExpectedOutcome{}, errors.New("expected.assertions 过多")
	}
	allowedKinds := actionSiteAssertionKinds
	if targetKind == interaction.TargetWindow {
		allowedKinds = actionWindowAssertionKinds
	}
	for _, a := range wire.Assertions {
		id := strings.TrimSpace(a.ID)
		if id != "" && (len(id) > actionOfferAssertIDMax || !actionAssertIDPat.MatchString(id)) {
			return interaction.ExpectedOutcome{}, errors.New("expected.assertions 的 id 格式不合法")
		}
		kind := strings.ToLower(strings.TrimSpace(a.Kind))
		if !allowedKinds[kind] {
			return interaction.ExpectedOutcome{}, errors.New("expected.assertions 的 kind 不受该目标类型支持")
		}
		ctrlID := strings.TrimSpace(a.ControlID)
		if ctrlID != "" {
			if len(ctrlID) > actionOfferControlIDMax || strings.ContainsAny(ctrlID, "\x00\r\n\"'\\;|`$\t") {
				return interaction.ExpectedOutcome{}, errors.New("expected.assertions 的 control_id 含非法字符")
			}
			lowCtrl := strings.ToLower(ctrlID)
			for _, kw := range actionSensitiveControlKeywords {
				if strings.Contains(lowCtrl, kw) {
					return interaction.ExpectedOutcome{}, errors.New("expected.assertions 不得引用敏感控件")
				}
			}
		}
		val := strings.TrimSpace(a.ExpectedValue)
		if val == "" || len(val) > actionOfferAssertValueMax {
			return interaction.ExpectedOutcome{}, errors.New("expected.assertions 的 expected_value 缺失或过长")
		}
		if err := rejectActionText(val); err != nil {
			return interaction.ExpectedOutcome{}, fmt.Errorf("expected.assertions.expected_value %v", err)
		}
		if kind == "url_prefix" {
			if _, _, err := validateActionURL(val); err != nil {
				return interaction.ExpectedOutcome{}, errors.New("url_prefix 断言值必须是无凭据的 http/https 地址")
			}
		}
		out.Assertions = append(out.Assertions, interaction.OutcomeAssertion{
			ID:            id,
			Kind:          kind,
			ControlID:     ctrlID,
			ExpectedValue: interaction.SanitizeSummary(val),
		})
	}
	return out, nil
}

// rejectActionText 综合复用 goalText、browser 与 desktop 纯校验，拒绝敏感明文、令牌、协议标记与任意代码注入。
func rejectActionText(s string) error {
	if err := rejectGoalText(s); err != nil {
		return err
	}
	if err := browser.CheckCredentialText(s); err != nil {
		return errors.New("疑似含凭据或密钥")
	}
	if actionJWTPattern.MatchString(s) {
		return errors.New("疑似含凭据或令牌")
	}
	if err := rejectActionCode(s); err != nil {
		return err
	}
	// 复用 desktop 凭据赋值前缀检测（拦截中文 密码=/口令=/密钥= 等明文赋值）。
	if err := desktop.ValidateInputText(s, false, max(len(s), 1)); err != nil {
		return errors.New("疑似含敏感凭据或非法控制字符")
	}
	return nil
}

func rejectActionCode(s string) error {
	for _, re := range actionCodePatterns {
		if re.MatchString(s) {
			return errors.New("禁止携带任意脚本或代码执行指令")
		}
	}
	return nil
}

// finishActionOfferLocked 在顾问模式一轮结束后结算受控动作提议；失败时绝不泄漏尾段原文。
func (c *Conversation) finishActionOfferLocked(raw string, visible int, actCtx *AdviserActionContext) {
	reason := ""
	offer, err := parseActionOfferTail(raw)
	switch {
	case visible == 0 && err == nil:
		reason = actionOfferNoBodyReason
	case err != nil:
		reason = err.Error()
	}
	if reason == "" {
		oid, idErr := newActionOfferID()
		if idErr != nil {
			reason = "无法生成提议编号"
		} else {
			offer.OfferID = oid
			offer.CommandID = c.lastID
			offer.Context = cloneAdviserActionContext(actCtx)
			c.actionOffer = &offer
			c.appendLocked("status", actionOfferStatusFormat, false)
		}
	}
	if reason != "" {
		c.appendLocked("status", fmt.Sprintf(actionOfferInvalidStatusFormat, reason), false)
	}
}

func sortedStringsCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	slices.Sort(out)
	return out
}
