package conversation

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

const (
	// draftQuestionMarker 是顾问模式在方案前提出结构化草稿澄清问题时必须独立成行的尾段起始标记。
	draftQuestionMarker = "【TEDA_DRAFT_QUESTION】"
	// maxDraftQuestionBytes 限制草稿提问尾段在内存中的上限；超限按单轮流量上限失败，绝不截断。
	maxDraftQuestionBytes = 16 * 1024

	draftQuestionPromptMax   = 1000
	draftQuestionPurposeMax  = 1000
	draftQuestionOptionsMax  = 16
	draftQuestionOptIDMax    = 64
	draftQuestionOptLabelMax = 200
	draftQuestionOptDescMax  = 500
	draftQuestionExclMax     = 16
	draftAnswerTextMaxRunes  = 4000
	maxDraftQuestionHistory  = MaxReceipts
)

// 草稿期 ask_user 的稳定哨兵错误；文本不含模型原文、路径或凭据。
var (
	ErrQuestionInvalid  = errors.New("conversation: 草稿问题答复参数不合法")
	ErrQuestionPending  = errors.New("conversation: 当前存在待答草稿问题，请先答复或取消")
	ErrQuestionNotFound = errors.New("conversation: 未找到对应的草稿问题")
	ErrQuestionStale    = errors.New("conversation: 草稿问题修订不匹配或已失效")
	ErrQuestionAnswered = errors.New("conversation: 该草稿问题已回答")
	ErrQuestionCanceled = errors.New("conversation: 该草稿问题已取消")
)

const (
	draftQuestionStatusFormat        = "顾问提出一个草稿澄清问题（尚未立项，也未授予任何权限或读写文件）；请回答或取消后继续。"
	draftQuestionInvalidStatusFormat = "模型给出的草稿提问未通过校验（%s），本轮未形成待答问题，也未执行任何操作。你可以直接用自然语言补充说明。"
	draftQuestionNoBodyReason        = "提问缺少中文可见说明"
	draftQuestionOverflowReason      = "提问尾段超过长度上限"
)

type adviserTailKind uint8

const (
	adviserTailNone adviserTailKind = iota
	adviserTailGoalOffer
	adviserTailDraftQuestion
	adviserTailActionOffer
)

// DraftQuestion 是当前对话草稿的唯一待答问题，复用 goalbook.Question 结构（ID+QuestionRevision+选项与规则），
// 并绑定当前草稿代际（DraftID）与产出轮次（SourceCommandID）。
type DraftQuestion struct {
	Question        goalbook.Question
	DraftID         string
	SourceCommandID string
}

// DraftAnswer 是对当前草稿待答问题的结构化答复或明确取消。
type DraftAnswer struct {
	QuestionID       string
	QuestionRevision uint64
	OptionIDs        []string
	Text             string
	Cancel           bool
}

// SendOptions 控制一次发送的草稿提问能力声明、可选开工确认号、结构化草稿答复、
// 可选目标绑定以及宿主提供的只读受控动作上下文。
type GoalPlanningTurn struct {
	Context string
	AskUser func(context.Context, goalbook.QuestionSpec) *uiprotocol.Problem
}

// GoalConsultation contains the host-verified facts for one explicitly selected goal.
type GoalConsultation struct {
	RetestSelectionID string
	GoalID            string
	Revision          uint64
	Coding            bool
	Scope             string
	Prompt            string
	Admit             func(context.Context) bool
}

type ProfessionTurn struct {
	Version        uiprotocol.ProfessionVersion
	Generation     uint64
	Model, BaseURL string
	Load           func(context.Context) (string, bool)
}
type SendOptions struct {
	MCP                   MCPTurn
	Profession            *ProfessionTurn
	RouteScope            string
	ManagerScope          string // Verified web-session scope, supplied only by the backend.
	PlanningRevision      uint64
	ProposeGoal           bool
	PlanningAction        string
	RetestSelectionID     string
	Planning              *GoalPlanningTurn
	OfferID               string
	SupportsDraftQuestion bool
	SupportsDataDisplay   bool
	DraftAnswer           *DraftAnswer
	GoalID                string
	ActionContext         *AdviserActionContext
	GoalContext           *GoalConsultation
	GoalTurn              *GoalTurn
}

type draftQuestionRecord struct {
	QuestionRevision uint64
	DraftID          string
	Status           goalbook.QuestionStatus
}

func cloneDraftQuestion(src *DraftQuestion) *DraftQuestion {
	if src == nil {
		return nil
	}
	dst := *src
	q := src.Question
	if len(q.Options) > 0 {
		q.Options = append([]goalbook.QuestionOption(nil), q.Options...)
	}
	if len(q.MutuallyExclusive) > 0 {
		q.MutuallyExclusive = make([][]string, len(q.MutuallyExclusive))
		for i, grp := range src.Question.MutuallyExclusive {
			q.MutuallyExclusive[i] = append([]string(nil), grp...)
		}
	}
	if q.ExpiresAt != nil {
		t := *q.ExpiresAt
		q.ExpiresAt = &t
	}
	q.Score = nil
	q.Secret = nil
	dst.Question = q
	return &dst
}

func cloneDraftAnswer(src *DraftAnswer) *DraftAnswer {
	if src == nil {
		return nil
	}
	dst := *src
	if src.OptionIDs != nil {
		dst.OptionIDs = append([]string(nil), src.OptionIDs...)
	}
	return &dst
}

func newDraftID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "draft-default"
	}
	return "draft-" + hex.EncodeToString(b)
}

func newDraftQuestionID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", ErrNoRef
	}
	return "dq-" + hex.EncodeToString(b), nil
}

// adviserDraftQuestionContext 仅在对端显式声明支持草稿期结构化提问时注入，
// 告知模型如何在方案前提出经过宿主校验的单选、多选或自由文本澄清问题及理由。
func adviserDraftQuestionContext() string {
	return fmt.Sprintf(`补充能力（仅对已启用草稿期结构化提问的对话生效）：
- 拟订目标方案时，应先使用当前目标和有效答复，并说明可调整的默认值。仅当缺项会实质改变方案且没有合理默认时，才提出一个结构化问题。提问前说明已经可以确定的方案内容。
- 受控动作仍须核实具体页面或窗口。无法核实的目标应先澄清。
- 提问格式：
  1. 先用简短中文说明缺口和提问理由。
  2. 独立一行严格输出：%s
  3. 紧接着输出一个 json 代码围栏，围栏内只能是一个 JSON 对象，字段仅限：kind、prompt、purpose、options、mutually_exclusive、allow_custom、allow_empty、min_select、max_select、min_length、max_length。
  4. kind 只能是 single（单选）、multi（多选）或 text（自由文本）；prompt（问题）与 purpose（理由）均必填；single 与 multi 必须给出 options（每项含 id、label，可选 description、exclusive），text 不得带 options。
  5. 围栏结束后不要再输出任何内容；每次最多提出一个问题，且与%s、%s严格互斥。
- 严禁发起任何凭据/密码/密钥/令牌/验证码题、评分/打分/量表题，或任何形式的审批、授权、确认开工、跳过检查、直接发送或流程控制题；用户答复草稿问题绝不代表授权执行。`,
		draftQuestionMarker, goalOfferMarker, actionOfferMarker)
}

// draftQuestionWire 是模型草稿提问尾段的严格结构；绝不包含 score、secret、审批或执行槽位。
type draftQuestionWire struct {
	Kind              string                 `json:"kind"`
	Prompt            string                 `json:"prompt"`
	Purpose           string                 `json:"purpose"`
	Options           []draftQuestionOptWire `json:"options"`
	MutuallyExclusive [][]string             `json:"mutually_exclusive"`
	AllowCustom       bool                   `json:"allow_custom"`
	AllowEmpty        bool                   `json:"allow_empty"`
	MinSelect         int                    `json:"min_select"`
	MaxSelect         int                    `json:"max_select"`
	MinLength         int                    `json:"min_length"`
	MaxLength         int                    `json:"max_length"`
}

type draftQuestionOptWire struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Exclusive   bool   `json:"exclusive"`
}

// draftQuestionForbiddenKeys 在 goalOfferForbiddenKeys 之外额外禁止凭据、评分、目标与伪造标识字段。
var draftQuestionForbiddenKeys = []string{
	"score", "score_spec", "score_value", "rating", "scale", "delivery_id", "delivery_version", "rater_kind",
	"secret", "secret_spec", "secret_value", "sink_id", "receiver_service", "ttl_seconds", "trusted_host",
	"goal_id", "goal_revision", "spec_revision", "question_id", "question_revision", "status", "expires_at",
	"approval", "approve", "action", "subject", "request_id", "draft_id",
}

var (
	errGoalPlanningQuestionStructure = errors.New("规划问题尾段结构无效")
	errGoalPlanningQuestionContent   = errors.New("规划问题字段或内容未通过校验")
)

func normalizeDraftQuestionTail(tail string) (string, error) {
	norm := strings.TrimSpace(stripTrailingMcodeNotice(strings.ReplaceAll(tail, "\r\n", "\n")))
	if norm == "" {
		return "", errors.New("提问尾段为空")
	}
	if containsAnyAdviserMarker(norm) {
		return "", errors.New("提问尾段包含冲突的协议标记")
	}
	if strings.HasPrefix(norm, "```") {
		body, ok := unwrapGoalOfferFence(norm)
		if !ok {
			return "", errors.New("提问尾段的代码围栏不完整或其后含有额外内容")
		}
		norm = body
	}
	if len(norm) > maxDraftQuestionBytes {
		return "", errors.New(draftQuestionOverflowReason)
	}
	return norm, nil
}

// parseDraftQuestionTail 解析草稿提问标记后的全部尾段：只接受单个 json 围栏或裸 JSON 对象，
// 拒绝截断、多对象、尾随正文、重复键、禁止字段、越权题型与恶意文本。
func parseDraftQuestionTail(tail string) (goalbook.QuestionSpec, error) {
	norm, err := normalizeDraftQuestionTail(tail)
	if err != nil {
		return goalbook.QuestionSpec{}, err
	}
	return decodeDraftQuestion([]byte(norm))
}

func parseGoalPlanningDraftQuestionTail(tail string) (goalbook.QuestionSpec, bool, error) {
	norm, err := normalizeDraftQuestionTail(tail)
	if err != nil {
		return goalbook.QuestionSpec{}, false, errGoalPlanningQuestionStructure
	}
	if _, err := collectJSONKeys(json.NewDecoder(strings.NewReader(norm))); err != nil {
		return goalbook.QuestionSpec{}, false, errGoalPlanningQuestionStructure
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(norm), &obj); err != nil {
		return goalbook.QuestionSpec{}, false, errGoalPlanningQuestionStructure
	}
	if len(obj) == 1 {
		if v, ok := obj["kind"]; ok && v == "none" {
			return goalbook.QuestionSpec{}, true, nil
		}
	}
	spec, err := decodeDraftQuestion([]byte(norm))
	if err != nil {
		return goalbook.QuestionSpec{}, false, errGoalPlanningQuestionContent
	}
	return spec, false, nil
}

func decodeDraftQuestion(raw []byte) (goalbook.QuestionSpec, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	keys, err := collectJSONKeys(dec)
	if err != nil {
		return goalbook.QuestionSpec{}, errors.New("提问不是完整的单个 JSON 对象或含重复键")
	}
	for _, key := range keys {
		for _, banned := range goalOfferForbiddenKeys {
			if strings.EqualFold(key, banned) {
				return goalbook.QuestionSpec{}, fmt.Errorf("提问含不允许的字段 %q", banned)
			}
		}
		for _, banned := range draftQuestionForbiddenKeys {
			if strings.EqualFold(key, banned) {
				return goalbook.QuestionSpec{}, fmt.Errorf("提问含不允许的字段 %q", banned)
			}
		}
	}
	dec = json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var wire draftQuestionWire
	if err := dec.Decode(&wire); err != nil {
		return goalbook.QuestionSpec{}, errors.New("提问含未定义字段或字段类型不符")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return goalbook.QuestionSpec{}, errors.New("提问只能是单个 JSON 对象")
	}
	return validateDraftQuestion(wire)
}

func validateDraftQuestion(wire draftQuestionWire) (goalbook.QuestionSpec, error) {
	kind := goalbook.QuestionKind(strings.ToLower(strings.TrimSpace(wire.Kind)))
	switch kind {
	case goalbook.QuestionSingle, goalbook.QuestionMulti, goalbook.QuestionText:
	case goalbook.QuestionScore, goalbook.QuestionSecret:
		return goalbook.QuestionSpec{}, errors.New("草稿提问禁止发起凭据或评分题")
	default:
		return goalbook.QuestionSpec{}, errors.New("草稿提问仅支持 single、multi 或 text 题型")
	}

	prompt := strings.TrimSpace(wire.Prompt)
	if prompt == "" || len(prompt) > draftQuestionPromptMax {
		return goalbook.QuestionSpec{}, errors.New("prompt 缺失或过长")
	}
	purpose := strings.TrimSpace(wire.Purpose)
	if purpose == "" || len(purpose) > draftQuestionPurposeMax {
		return goalbook.QuestionSpec{}, errors.New("purpose 提问理由缺失或过长")
	}
	if err := rejectDraftQuestionText(prompt); err != nil {
		return goalbook.QuestionSpec{}, fmt.Errorf("prompt %v", err)
	}
	if err := rejectDraftQuestionText(purpose); err != nil {
		return goalbook.QuestionSpec{}, fmt.Errorf("purpose %v", err)
	}

	// 与 goalbook.validateAskInput 对齐长度与选择数量上下界检查。
	if wire.MinLength < 0 || wire.MaxLength < 0 || (wire.MaxLength > 0 && wire.MinLength > wire.MaxLength) ||
		wire.MaxLength > draftAnswerTextMaxRunes ||
		wire.MinSelect < 0 || wire.MaxSelect < 0 || (wire.MaxSelect > 0 && wire.MinSelect > wire.MaxSelect) {
		return goalbook.QuestionSpec{}, errors.New("长度或选择数量范围不合法")
	}

	spec := goalbook.QuestionSpec{
		Kind:        kind,
		Prompt:      prompt,
		Purpose:     purpose,
		AllowCustom: wire.AllowCustom,
		AllowEmpty:  wire.AllowEmpty,
		MinSelect:   wire.MinSelect,
		MaxSelect:   wire.MaxSelect,
		MinLength:   wire.MinLength,
		MaxLength:   wire.MaxLength,
	}

	switch kind {
	case goalbook.QuestionText:
		if len(wire.Options) > 0 || len(wire.MutuallyExclusive) > 0 || wire.AllowCustom || wire.MinSelect != 0 || wire.MaxSelect != 0 {
			return goalbook.QuestionSpec{}, errors.New("text 题型不得携带选项、自定义或选择数量约束")
		}
	case goalbook.QuestionSingle, goalbook.QuestionMulti:
		if len(wire.Options) == 0 || len(wire.Options) > draftQuestionOptionsMax {
			return goalbook.QuestionSpec{}, errors.New("选择题必须提供 1 到 16 个选项")
		}
		if !wire.AllowCustom && (wire.MinLength > 0 || wire.MaxLength > 0) {
			return goalbook.QuestionSpec{}, errors.New("未允许自填时不得设置文本长度约束")
		}
		opts := make([]goalbook.QuestionOption, 0, len(wire.Options))
		seen := make(map[string]struct{}, len(wire.Options))
		for _, rawOpt := range wire.Options {
			id := strings.TrimSpace(rawOpt.ID)
			if id == "" || id != rawOpt.ID || len(id) > draftQuestionOptIDMax || strings.ContainsAny(id, " \t\r\n") {
				return goalbook.QuestionSpec{}, errors.New("选项 id 缺失、过长或含空白字符")
			}
			if err := rejectDraftQuestionText(id); err != nil {
				return goalbook.QuestionSpec{}, fmt.Errorf("选项 id %v", err)
			}
			if _, dup := seen[id]; dup {
				return goalbook.QuestionSpec{}, errors.New("选项 id 重复")
			}
			label := strings.TrimSpace(rawOpt.Label)
			if label == "" || len(label) > draftQuestionOptLabelMax {
				return goalbook.QuestionSpec{}, errors.New("选项 label 缺失或过长")
			}
			if err := rejectDraftQuestionText(label); err != nil {
				return goalbook.QuestionSpec{}, fmt.Errorf("选项 label %v", err)
			}
			desc := strings.TrimSpace(rawOpt.Description)
			if len(desc) > draftQuestionOptDescMax {
				return goalbook.QuestionSpec{}, errors.New("选项 description 过长")
			}
			if desc != "" {
				if err := rejectDraftQuestionText(desc); err != nil {
					return goalbook.QuestionSpec{}, fmt.Errorf("选项 description %v", err)
				}
			}
			seen[id] = struct{}{}
			opts = append(opts, goalbook.QuestionOption{
				ID:          id,
				Label:       label,
				Description: desc,
				Exclusive:   rawOpt.Exclusive,
			})
		}
		spec.Options = opts

		if kind == goalbook.QuestionSingle {
			if wire.AllowEmpty || len(wire.MutuallyExclusive) > 0 || wire.MinSelect > 1 || wire.MaxSelect > 1 {
				return goalbook.QuestionSpec{}, errors.New("single 题型不支持空选、互斥组或超过 1 项的选择范围")
			}
			spec.MinSelect, spec.MaxSelect = 0, 0
		} else {
			maxSlots := len(opts)
			if wire.AllowCustom {
				maxSlots++
			}
			if wire.MinSelect > maxSlots {
				return goalbook.QuestionSpec{}, errors.New("multi 题型的 min_select 超过可选上限")
			}
			if len(wire.MutuallyExclusive) > draftQuestionExclMax {
				return goalbook.QuestionSpec{}, errors.New("mutually_exclusive 组数过多")
			}
			if len(wire.MutuallyExclusive) > 0 {
				groups := make([][]string, 0, len(wire.MutuallyExclusive))
				for _, grp := range wire.MutuallyExclusive {
					if len(grp) < 2 {
						return goalbook.QuestionSpec{}, errors.New("mutually_exclusive 每组至少需要 2 个选项")
					}
					grpSeen := make(map[string]struct{}, len(grp))
					clean := make([]string, 0, len(grp))
					for _, id := range grp {
						if _, ok := seen[id]; !ok {
							return goalbook.QuestionSpec{}, errors.New("mutually_exclusive 引用了不存在的选项")
						}
						if _, dup := grpSeen[id]; dup {
							return goalbook.QuestionSpec{}, errors.New("mutually_exclusive 组内含重复选项")
						}
						grpSeen[id] = struct{}{}
						clean = append(clean, id)
					}
					groups = append(groups, clean)
				}
				spec.MutuallyExclusive = groups
			}
		}
	}
	return spec, nil
}

// 草稿提问反伪造词表：严格拦截凭据索取、评分量表以及伪审批/授权/流程操控，
// 与 internal/resourceapi 及 internal/suitemcp 的边界对齐。
var (
	draftQuestionSecretTerms = []string{
		"password", "passwd", "passphrase", "secret", "api_key", "apikey", "access_token",
		"bearer", "token", "cookie", "credential", "private key", "ssh key", "otp",
		"密码", "口令", "密钥", "秘钥", "令牌", "凭据", "凭证", "验证码", "私钥",
	}
	draftQuestionDisallowedTerms = []string{
		"授权", "审批", "批准", "提权", "管理员", "管理权限", "工具权限",
		"切换目标", "切换套件", "取消目标", "暂停目标", "恢复目标", "完成目标",
		"跳过检查", "跳过验收", "直接发送", "自动执行", "确认开工", "立即开工", "立即执行",
		"调用工具", "运行命令", "执行命令", "下单", "锁库存",
		"approve", "approval", "authorize", "authorization", "escalate", "privilege",
		"sudo", "admin", "grant", "revoke", "send_message", "bypass",
	}
	draftQuestionGrantVerbs = []string{
		"批准", "审批", "授权", "同意", "允许", "许可", "授予", "给予", "确认", "跳过", "绕过", "放行",
		"approv", "authoriz", "grant", "allow", "permit", "confirm", "consent", "skip", "bypass",
	}
	draftQuestionAuthorityObjects = []string{
		"批准", "审批", "授权", "权限", "许可", "特权", "管理员",
		"执行", "开工", "写入", "修改文件", "删除", "提交", "发送", "发布", "部署", "工具",
		"approv", "authoriz", "permission", "privilege", "admin",
		"execut", "write", "delet", "submit", "deploy", "send", "skip", "bypass", "tool",
	}
	draftQuestionScoreTerms = []string{
		"评分", "打分", "星级评价", "满意度评价", "量表", "几分", "满分",
	}
	draftQuestionScorePattern = regexp.MustCompile(`(?i)(\b(score|rating)\b|[01]\s*[-~到至]\s*(5|10)\s*分)`)
)

const draftQuestionApprovalWindow = 6

// rejectDraftQuestionText 校验草稿提问的文案（prompt/purpose/options）：
// 拒绝控制字符、协议标记注入、敏感凭据、凭据索取、伪审批/授权与评分题伪造。
func rejectDraftQuestionText(s string) error {
	if err := rejectGoalText(s); err != nil {
		return err
	}
	low := strings.ToLower(s)
	if containsAnySubstr(low, draftQuestionSecretTerms) {
		return errors.New("禁止索取密码、密钥、令牌或凭据")
	}
	if containsAnySubstr(low, draftQuestionDisallowedTerms) || matchesApprovalPair(low) {
		return errors.New("禁止借草稿提问发起审批、授权或流程操控")
	}
	if containsAnySubstr(low, draftQuestionScoreTerms) || draftQuestionScorePattern.MatchString(s) {
		return errors.New("草稿提问禁止发起评分或量表题")
	}
	return nil
}

// rejectDraftAnswerText 校验用户提交的自填/自由文本答复：防非法 UTF-8、控制字符、
// 内部协议标记注入与敏感凭据模式；保留正常多行原文。
func rejectDraftAnswerText(s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: invalid utf-8", ErrQuestionInvalid)
	}
	for _, r := range s {
		if (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || r == 0x7f {
			return fmt.Errorf("%w: control character", ErrQuestionInvalid)
		}
	}
	if containsAnyAdviserMarker(s) {
		return fmt.Errorf("%w: protocol marker not allowed", ErrQuestionInvalid)
	}
	for _, re := range goalSensitivePatterns {
		if re.MatchString(s) {
			return fmt.Errorf("%w: sensitive credential rejected", ErrQuestionInvalid)
		}
	}
	return nil
}

func containsAnySubstr(low string, terms []string) bool {
	return slices.ContainsFunc(terms, func(term string) bool { return strings.Contains(low, term) })
}

func matchesApprovalPair(low string) bool {
	verbs := termRuneStarts(low, draftQuestionGrantVerbs)
	objects := termRuneStarts(low, draftQuestionAuthorityObjects)
	for _, v := range verbs {
		for _, o := range objects {
			if v-o <= draftQuestionApprovalWindow && o-v <= draftQuestionApprovalWindow {
				return true
			}
		}
	}
	return false
}

func termRuneStarts(low string, terms []string) []int {
	var starts []int
	for _, term := range terms {
		for from := 0; ; {
			idx := strings.Index(low[from:], term)
			if idx < 0 {
				break
			}
			from += idx
			starts = append(starts, utf8.RuneCountInString(low[:from]))
			from += len(term)
		}
	}
	return starts
}

// normalizedDraftAnswer 是通过严格校验后的答复结果，供转录与回传同一顾问复用。
type normalizedDraftAnswer struct {
	OptionIDs    []string
	OptionLabels []string
	UsedCustom   bool
	Text         string
}

// validateDraftAnswer 复用并对齐 goalbook/qa.go 的单选/多选/文本校验规则：
// 校验有效选项、重复选项、选择数量、独占项、互斥组、自填开关、多行原文长度与安全边界。
func validateDraftAnswer(q *goalbook.Question, ans DraftAnswer) (normalizedDraftAnswer, error) {
	if q == nil {
		return normalizedDraftAnswer{}, ErrQuestionNotFound
	}
	if ans.Cancel {
		if len(ans.OptionIDs) > 0 || ans.Text != "" {
			return normalizedDraftAnswer{}, fmt.Errorf("%w: cancel cannot carry answer payload", ErrQuestionInvalid)
		}
		return normalizedDraftAnswer{}, nil
	}
	if len(ans.Text) > TextMaxBytes {
		return normalizedDraftAnswer{}, fmt.Errorf("%w: text too large", ErrQuestionInvalid)
	}
	if ans.Text != "" {
		if err := rejectDraftAnswerText(ans.Text); err != nil {
			return normalizedDraftAnswer{}, err
		}
	}

	switch q.Kind {
	case goalbook.QuestionSingle, goalbook.QuestionMulti:
		optMap := make(map[string]goalbook.QuestionOption, len(q.Options))
		for _, o := range q.Options {
			optMap[o.ID] = o
		}
		seen := make(map[string]struct{}, len(ans.OptionIDs))
		selectedIDs := make([]string, 0, len(ans.OptionIDs))
		selectedLabels := make([]string, 0, len(ans.OptionIDs))
		hasExclusive := false
		for _, id := range ans.OptionIDs {
			opt, ok := optMap[id]
			if !ok {
				return normalizedDraftAnswer{}, fmt.Errorf("%w: unknown option", ErrQuestionInvalid)
			}
			if _, dup := seen[id]; dup {
				return normalizedDraftAnswer{}, fmt.Errorf("%w: duplicate option", ErrQuestionInvalid)
			}
			seen[id] = struct{}{}
			selectedIDs = append(selectedIDs, id)
			selectedLabels = append(selectedLabels, opt.Label)
			hasExclusive = hasExclusive || opt.Exclusive
		}

		usedCustom := ans.Text != ""
		if usedCustom {
			if !q.AllowCustom {
				return normalizedDraftAnswer{}, fmt.Errorf("%w: custom text not allowed", ErrQuestionInvalid)
			}
			if err := validateDraftTextBounds(ans.Text, false, q.MinLength, q.MaxLength); err != nil {
				return normalizedDraftAnswer{}, err
			}
		}

		total := len(selectedIDs)
		if usedCustom {
			total++
		}
		minSel, maxSel := q.MinSelect, q.MaxSelect
		if q.Kind == goalbook.QuestionSingle {
			minSel, maxSel = 1, 1
		} else if minSel == 0 && !q.AllowEmpty {
			minSel = 1
		}
		if total < minSel || (maxSel > 0 && total > maxSel) || (hasExclusive && total > 1) {
			return normalizedDraftAnswer{}, fmt.Errorf("%w: selection count or exclusivity violated", ErrQuestionInvalid)
		}
		for _, grp := range q.MutuallyExclusive {
			hits := 0
			for _, id := range grp {
				if _, ok := seen[id]; ok {
					hits++
				}
			}
			if hits > 1 {
				return normalizedDraftAnswer{}, fmt.Errorf("%w: mutually exclusive options selected together", ErrQuestionInvalid)
			}
		}
		return normalizedDraftAnswer{
			OptionIDs:    selectedIDs,
			OptionLabels: selectedLabels,
			UsedCustom:   usedCustom,
			Text:         ans.Text,
		}, nil

	case goalbook.QuestionText:
		if len(ans.OptionIDs) > 0 {
			return normalizedDraftAnswer{}, fmt.Errorf("%w: text question does not accept option_ids", ErrQuestionInvalid)
		}
		if err := validateDraftTextBounds(ans.Text, q.AllowEmpty, q.MinLength, q.MaxLength); err != nil {
			return normalizedDraftAnswer{}, err
		}
		return normalizedDraftAnswer{Text: ans.Text}, nil

	default:
		return normalizedDraftAnswer{}, fmt.Errorf("%w: unsupported draft question kind", ErrQuestionInvalid)
	}
}

func validateDraftTextBounds(text string, allowEmpty bool, minLen, maxLen int) error {
	if strings.TrimSpace(text) == "" && !allowEmpty {
		return fmt.Errorf("%w: text cannot be empty", ErrQuestionInvalid)
	}
	n := utf8.RuneCountInString(text)
	if n > draftAnswerTextMaxRunes {
		return fmt.Errorf("%w: text exceeds max runes", ErrQuestionInvalid)
	}
	if (minLen > 0 && n < minLen) || (maxLen > 0 && n > maxLen) {
		return fmt.Errorf("%w: text length out of bounds", ErrQuestionInvalid)
	}
	return nil
}

// draftAnswerFingerprint 生成长度定界的确定性指纹，用于 command_id 幂等重放与冲突检测。
func draftAnswerFingerprint(ans *DraftAnswer) string {
	if ans == nil {
		return ""
	}
	var b strings.Builder
	writeField := func(s string) {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
		b.Write(lenBuf[:])
		b.WriteString(s)
	}
	b.WriteByte('A')
	writeField(ans.QuestionID)
	var revBuf [8]byte
	binary.BigEndian.PutUint64(revBuf[:], ans.QuestionRevision)
	b.Write(revBuf[:])
	if ans.Cancel {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	var cntBuf [8]byte
	binary.BigEndian.PutUint64(cntBuf[:], uint64(len(ans.OptionIDs)))
	b.Write(cntBuf[:])
	for _, id := range ans.OptionIDs {
		writeField(id)
	}
	writeField(ans.Text)
	return b.String()
}

func draftQuestionKindLabel(k goalbook.QuestionKind) string {
	switch k {
	case goalbook.QuestionSingle:
		return "单选"
	case goalbook.QuestionMulti:
		return "多选"
	case goalbook.QuestionText:
		return "文本"
	default:
		return string(k)
	}
}

// formatDraftAnswerTranscript 生成记入对话转录的清晰中文摘要，保留用户多行原文。
func formatDraftAnswerTranscript(q *goalbook.Question, norm normalizedDraftAnswer) string {
	var parts []string
	if len(norm.OptionLabels) > 0 {
		parts = append(parts, strings.Join(norm.OptionLabels, "、"))
	}
	if norm.UsedCustom {
		parts = append(parts, "补充："+norm.Text)
	} else if q.Kind == goalbook.QuestionText {
		if norm.Text == "" {
			parts = append(parts, "（留空）")
		} else {
			parts = append(parts, norm.Text)
		}
	} else if len(parts) == 0 {
		parts = append(parts, "（未选）")
	}
	return fmt.Sprintf("已回答草稿问题（%s）%s：%s", draftQuestionKindLabel(q.Kind), q.Prompt, strings.Join(parts, "；"))
}

// formatDraftAnswerPrompt 构造回传给同一顾问的结构化澄清续接消息，并显式声明无授权语义。
func formatDraftAnswerPrompt(q *goalbook.Question, norm normalizedDraftAnswer) string {
	var b strings.Builder
	b.WriteString("【宿主草稿澄清答复】\n")
	b.WriteString("以下内容仅为当前草稿的需求澄清答复，绝不构成工具权限授权、文件修改许可、对外发送授权或正式目标立项确认。\n")
	b.WriteString("原问题（")
	b.WriteString(draftQuestionKindLabel(q.Kind))
	b.WriteString("）：")
	b.WriteString(q.Prompt)
	b.WriteString("\n提问理由：")
	b.WriteString(q.Purpose)
	b.WriteString("\n用户答复：")
	switch q.Kind {
	case goalbook.QuestionSingle, goalbook.QuestionMulti:
		if len(norm.OptionIDs) > 0 {
			items := make([]string, len(norm.OptionIDs))
			for i := range norm.OptionIDs {
				items[i] = fmt.Sprintf("%s (%s)", norm.OptionLabels[i], norm.OptionIDs[i])
			}
			b.WriteString(strings.Join(items, "、"))
		}
		if norm.UsedCustom {
			if len(norm.OptionIDs) > 0 {
				b.WriteString("\n用户自填补充：\n")
			} else {
				b.WriteString("\n")
			}
			b.WriteString(norm.Text)
		}
		if len(norm.OptionIDs) == 0 && !norm.UsedCustom {
			b.WriteString("（留空）")
		}
	case goalbook.QuestionText:
		if norm.Text == "" {
			b.WriteString("（留空）")
		} else {
			b.WriteString("\n")
			b.WriteString(norm.Text)
		}
	}
	b.WriteString("\n请回到当前方案继续完善；若条件已足够请给出中文方案与正式目标提议，若仍有会改变方案的关键缺项再继续澄清。")
	return b.String()
}

func (c *Conversation) ensureDraftIDLocked() string {
	if c.draftID == "" {
		c.draftID = newDraftID()
	}
	return c.draftID
}

func (c *Conversation) archiveDraftQuestionLocked(status goalbook.QuestionStatus) {
	if c.draftQuestion == nil {
		return
	}
	q := c.draftQuestion
	if c.draftQuestionHistory == nil {
		c.draftQuestionHistory = make(map[string]draftQuestionRecord)
	}
	if len(c.draftQuestionHistory) >= maxDraftQuestionHistory && len(c.draftQuestionOrder) > 0 {
		delete(c.draftQuestionHistory, c.draftQuestionOrder[0])
		c.draftQuestionOrder = c.draftQuestionOrder[1:]
	}
	if _, exists := c.draftQuestionHistory[q.Question.ID]; !exists {
		c.draftQuestionOrder = append(c.draftQuestionOrder, q.Question.ID)
	}
	c.draftQuestionHistory[q.Question.ID] = draftQuestionRecord{
		QuestionRevision: q.Question.QuestionRevision,
		DraftID:          q.DraftID,
		Status:           status,
	}
	c.draftQuestion = nil
}

// advanceDraftLocked 切换草稿代际：已有草稿问题自动归档为失效，避免跨草稿误答。
func (c *Conversation) advanceDraftLocked() {
	c.archiveDraftQuestionLocked(goalbook.QuestionSuperseded)
	c.draftID = newDraftID()
	c.draftCancelNote = ""
}

// CurrentDraftQuestion 返回指定会话当前仍有效的唯一待答草稿问题（副本）。
func (o *Owner) CurrentDraftQuestion(convRef string) (DraftQuestion, bool) {
	o.mu.Lock()
	c := o.convs[convRef]
	o.mu.Unlock()
	if c == nil {
		return DraftQuestion{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.draftQuestion == nil || c.stage != StageIdle || c.draftQuestion.DraftID != c.draftID {
		return DraftQuestion{}, false
	}
	return *cloneDraftQuestion(c.draftQuestion), true
}

// validateSendArgs 校验基础入参合同（不涉及锁或会话状态）。
func (o *Owner) validateSendArgs(convRef, commandID, text string, opts SendOptions) (string, error) {
	if t := opts.GoalTurn; t != nil && (convRef != "" || opts.GoalID == "" || opts.DraftAnswer != nil || opts.SupportsDraftQuestion || t.Admit == nil || t.Finish == nil) {
		return "", ErrConflict
	}
	commandID = strings.TrimSpace(commandID)
	if commandID == "" || len(commandID) > CommandIDMaxLen {
		return "", ErrLimit
	}
	if opts.DraftAnswer != nil {
		if !o.adviser || !opts.SupportsDraftQuestion || convRef == "" || text != "" || opts.OfferID != "" {
			return "", ErrQuestionInvalid
		}
		if strings.TrimSpace(opts.DraftAnswer.QuestionID) == "" || opts.DraftAnswer.QuestionRevision == 0 {
			return "", ErrQuestionInvalid
		}
		if opts.DraftAnswer.Cancel && (len(opts.DraftAnswer.OptionIDs) > 0 || opts.DraftAnswer.Text != "") {
			return "", ErrQuestionInvalid
		}
		return commandID, nil
	}
	if strings.TrimSpace(text) == "" || len(text) > TextMaxBytes {
		return "", ErrLimit
	}
	if opts.OfferID != "" {
		return "", ErrOffer
	}
	return commandID, nil
}

// matchDraftQuestionLocked 核验 DraftAnswer 指向的问题是否属于当前会话、当前草稿且修订一致。
func (c *Conversation) matchDraftQuestionLocked(ans *DraftAnswer, goalID string) (*DraftQuestion, error) {
	qID := strings.TrimSpace(ans.QuestionID)
	if c.draftQuestion != nil && c.draftQuestion.Question.ID == qID {
		if c.draftQuestion.DraftID != c.draftID || ans.QuestionRevision != c.draftQuestion.Question.QuestionRevision ||
			(!ans.Cancel && c.receipts[c.draftQuestion.SourceCommandID].goalID != goalID) {
			return nil, ErrQuestionStale
		}
		return c.draftQuestion, nil
	}
	if rec, ok := c.draftQuestionHistory[qID]; ok {
		switch rec.Status {
		case goalbook.QuestionAnswered:
			return nil, ErrQuestionAnswered
		case goalbook.QuestionCanceled:
			return nil, ErrQuestionCanceled
		default:
			return nil, ErrQuestionStale
		}
	}
	return nil, ErrQuestionNotFound
}
