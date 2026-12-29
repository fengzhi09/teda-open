package tui

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// presalesWorkflowClient 对齐 internal/uiclient/presales_workflow.go 提供的客服售前工作流专用客户端接口；
// *uiclient.Client 自动实现该接口，最小测试替身则平滑回退到 caller.Call。
type presalesWorkflowClient interface {
	GoalsPreview(ctx context.Context, args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, error)
	GoalsStart(ctx context.Context, args uiprotocol.GoalsStartArgs) (uiprotocol.GoalsStartOut, error)
	PresalesAnswerAndContinue(ctx context.Context, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, error)
	PresalesReopen(ctx context.Context, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, error)
	PresalesVerifyDelivery(ctx context.Context, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, error)
}

func startPWSlotCall[Out any](slot *context.CancelFunc, gen *int, timeout time.Duration, client caller,
	call func(ctx context.Context) (Out, error), wrap func(int, Out, error) tea.Msg) tea.Cmd {
	cancelSlot(slot)
	*gen++
	g := *gen
	if client == nil {
		var zero Out
		return func() tea.Msg {
			return wrap(g, zero, errors.New("当前未连接可用后台，无法执行客服售前请求"))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	*slot = cancel
	return func() tea.Msg {
		defer cancel()
		out, err := call(ctx)
		return wrap(g, out, err)
	}
}

// pwScreen 是客服售前草稿工作台（B16 T62）的内部子页面。
type pwScreen int

const (
	pwScreenForm pwScreen = iota
	pwScreenConfirm
	pwScreenActive
	pwScreenReopen
	pwScreenReopenConfirm
	pwScreenHelp
)

type pwPane int

const (
	pwPanePrimary pwPane = iota
	pwPaneSecondary
)

type pwTargetKind int

const (
	pwTargetNewTopic pwTargetKind = iota
	pwTargetExistingTopic
	pwTargetExistingGoal
)

type pwTargetOption struct {
	kind    pwTargetKind
	topicID string
	goalID  string
	label   string
}

// pwConfirmIntent 是一次明确确认在按下 y/Enter 时绑定的只读快照。
// 只读预览刷新期间保留该意图；刷新成功且与快照完全一致时才允许提交一次。
type pwConfirmIntent struct {
	draft     uiprotocol.GoalStartDraft
	demand    *uiprotocol.PresalesDemandArgs
	target    pwTargetOption
	forReopen bool
	goalRev   uint64
	preview   pwPreviewBinding
}

// pwPreviewBinding 只摘录与“已见方案、门店/版本、套件权限、顾客条件核验结果”相关的字段，
// 不包含时间戳、资源候选等易变展示信息，避免无谓判定为变化。
type pwPreviewBinding struct {
	HasPreview bool
	Materials  pwMaterialsBinding
	Manual     []pwManualBinding
	Demand     pwDemandBinding
}

// pwReopenConfirmBinding 是原目标重开确认页按下 y/Enter 时绑定的只读快照。
// 一旦草稿撤回/失效或目标修订变化，旧确认必须阻止提交；按 Esc 返回表单重新进入才会重新捕获。
type pwReopenConfirmBinding struct {
	GoalRevision    uint64
	DeliveryID      string
	DeliveryVersion int
	DeliveryStatus  string
	CheckDeliveryID string
	CheckValid      bool
	CheckWithdrawn  bool
	CheckReason     string
	CheckSummary    string
}

func capturePWReopenConfirmBinding(pw *presalesWorkflowState) pwReopenConfirmBinding {
	var b pwReopenConfirmBinding
	if pw == nil {
		return b
	}
	if pw.goal != nil {
		b.GoalRevision = pw.goal.Revision
		if d := pwLatestPresalesDeliveryFromGoal(*pw.goal); d != nil {
			b.DeliveryID, b.DeliveryVersion, b.DeliveryStatus = d.ID, d.Version, d.Status
		}
	}
	if dc := pwEffectiveDeliveryCheck(pw, pwLatestDelivery(pw)); dc != nil {
		b.CheckDeliveryID = dc.DeliveryID
		b.CheckValid = dc.Valid
		b.CheckWithdrawn = dc.Withdrawn
		b.CheckReason = dc.Reason
		b.CheckSummary = dc.Summary
	}
	return b
}

func (b pwReopenConfirmBinding) stale(pw *presalesWorkflowState) bool {
	if pw == nil {
		return false
	}
	return !reflect.DeepEqual(b, capturePWReopenConfirmBinding(pw))
}

type pwMaterialsBinding struct {
	Kind           string
	Revision       string
	Store          string
	Team           string
	SourceDigest   string
	Currency       string
	Synthetic      bool
	FormalImported bool
	Brands         []string
}

type pwManualBinding struct {
	SuiteID       string
	SuiteRevision string
	Status        string
}

type pwDemandBinding struct {
	RequestedStore string
	Currency       string
	BudgetFen      *int64
	Limit          int
	Occasion       string
	Preferences    []string
	Constraints    []string
	Missing        []string
}

func (b pwPreviewBinding) diffReason(other pwPreviewBinding) string {
	if b.HasPreview != other.HasPreview {
		return "只读预览可用状态已变化"
	}
	if !reflect.DeepEqual(b.Manual, other.Manual) {
		return "套件授权或修订状态已变化"
	}
	if !reflect.DeepEqual(b.Materials, other.Materials) {
		return "单店资料门店/版本/授权已变化"
	}
	if !reflect.DeepEqual(b.Demand, other.Demand) {
		return "顾客条件或缺项核验结果已变化"
	}
	return "只读核验结果已变化"
}

func capturePWPreviewBinding(out *uiprotocol.GoalsPreviewOut) pwPreviewBinding {
	if out == nil {
		return pwPreviewBinding{}
	}
	b := pwPreviewBinding{HasPreview: true}
	if mat := out.PresalesMaterials; mat != nil {
		b.Materials = pwMaterialsBinding{
			Kind:           mat.Kind,
			Revision:       mat.Revision,
			Store:          mat.Store,
			Team:           mat.Team,
			SourceDigest:   mat.SourceDigest,
			Currency:       mat.Currency,
			Synthetic:      mat.Synthetic,
			FormalImported: mat.FormalImported,
			Brands:         append([]string(nil), mat.Brands...),
		}
	}
	for _, opt := range out.ManualOptions {
		b.Manual = append(b.Manual, pwManualBinding{
			SuiteID:       opt.SuiteID,
			SuiteRevision: opt.SuiteRevision,
			Status:        opt.Status,
		})
	}
	if d := out.PresalesDemand; d != nil {
		db := pwDemandBinding{
			RequestedStore: d.RequestedStore,
			Currency:       d.Currency,
			Limit:          d.Limit,
			Occasion:       d.Occasion,
			Preferences:    append([]string(nil), d.Preferences...),
			Constraints:    append([]string(nil), d.Constraints...),
			Missing:        append([]string(nil), d.Missing...),
		}
		if d.BudgetFen != nil {
			v := *d.BudgetFen
			db.BudgetFen = &v
		}
		b.Demand = db
	}
	return b
}

func clonePWGoalStartDraft(src uiprotocol.GoalStartDraft) uiprotocol.GoalStartDraft {
	return uiprotocol.GoalStartDraft{
		Title:       src.Title,
		Objective:   src.Objective,
		Constraints: append([]string(nil), src.Constraints...),
		Acceptance:  append([]string(nil), src.Acceptance...),
	}
}

func clonePWDemandArgs(src *uiprotocol.PresalesDemandArgs) *uiprotocol.PresalesDemandArgs {
	if src == nil {
		return nil
	}
	cp := *src
	if src.InterpretObjective != nil {
		value := *src.InterpretObjective
		cp.InterpretObjective = &value
	}
	if src.Fit != nil {
		fit := *src.Fit
		fit.Styles = slices.Clone(fit.Styles)
		fit.FallbackColors = slices.Clone(fit.FallbackColors)
		cp.Fit = &fit
	}
	cp.Preferences = append([]string(nil), src.Preferences...)
	cp.Constraints = append([]string(nil), src.Constraints...)
	if src.BudgetFen != nil {
		v := *src.BudgetFen
		cp.BudgetFen = &v
	}
	return &cp
}

// 款号输入后追加适用的尺码查询字段。
const (
	pwFieldTarget = iota
	pwFieldTopicTitle
	pwFieldGoalTitle
	pwFieldObjective
	pwFieldBudget
	pwFieldCurrency
	pwFieldLimit
	pwFieldOccasion
	pwFieldPreferences
	pwFieldConstraints
	pwFieldRequestedStore
	pwFieldAcceptance
	pwFieldAskOptions
	pwFieldLanguage
	pwFieldFitStyle
)

// 原目标重开沿用同一组款号查询字段。
const (
	pwReopenFieldReason = iota
	pwReopenFieldBudget
	pwReopenFieldCurrency
	pwReopenFieldLimit
	pwReopenFieldOccasion
	pwReopenFieldPreferences
	pwReopenFieldConstraints
	pwReopenFieldWithdraw
	pwReopenFieldLanguage
	pwReopenFieldFitStyle
)

const pwLanguageScope = "本轮按原话提取条件。确认执行时仅提交当前目标的合成顾客原话给已登记的本机模型。模型未就绪可配置后重试，或切回手工录入。草稿须由客服复核。"

const defaultPresalesAcceptance = "仅推荐本店在售有货款，严格遵守单件预算上限，附带来源依据且不自动外发"

type pwFormField struct {
	label      string
	isSelector bool
	input      textinput.Model
}

type pwQAState struct {
	goalID       string
	goalRev      uint64
	question     uiprotocol.BoardQuestion
	optCursor    int
	selected     map[string]bool
	useCustom    bool
	focus        int // 0=主选择/分值框，1=自定义输入框或评语框
	textInput    textinput.Model
	scoreInput   textinput.Model
	commentInput textinput.Model
}

func (q *pwQAState) active() bool {
	return strings.TrimSpace(q.question.ID) != ""
}

func (q *pwQAState) blur() {
	q.textInput.Blur()
	q.scoreInput.Blur()
	q.commentInput.Blur()
}

func (q *pwQAState) activeInput() *textinput.Model {
	if !q.active() {
		return nil
	}
	switch q.question.Kind {
	case "text":
		return &q.textInput
	case "score":
		if q.focus == 1 {
			return &q.commentInput
		}
		return &q.scoreInput
	case "single", "multi":
		if q.focus == 1 && q.question.AllowCustom {
			return &q.textInput
		}
	}
	return nil
}

// presalesWorkflowState 管理 B16 T62 单店客服售前草稿工作台的全部受控状态。
// 全程只走真实 JSON 协议（ui.goals.preview / ui.goals.start / ui.board.get / ui.board.apply），
// 与主对话草稿 m.chat.input 严格隔离，绝不触碰宿主机路径或 T61 资料管理实现。
type presalesWorkflowState struct {
	screen         pwScreen
	returnMode     viewMode
	boardReturnScr boardScreen
	helpBackTo     pwScreen
	pane           pwPane

	// 表单与目标归属
	targetOpts      []pwTargetOption
	targetIdx       int
	fields          []pwFormField
	fieldIdx        int
	formScroll      int
	askMode         int // 0=都不追问, 1=追问偏好, 2=追问硬性条件, 3=均追问
	previewDirty    bool
	openConfirmNext bool

	// 实时只读预览与用量投影
	preview        *uiprotocol.GoalsPreviewOut
	previewLoading bool
	previewErr     string
	previewGen     int
	previewCancel  context.CancelFunc

	boardLoading bool
	boardGen     int
	boardCancel  context.CancelFunc
	boardSummary uiprotocol.BoardSummary
	topics       []uiprotocol.BoardTopic
	goals        []uiprotocol.BoardGoal

	// 发起与执行状态（绝不自动重派）
	starting       bool
	startGen       int
	startCancel    context.CancelFunc
	startDraft     uiprotocol.GoalStartDraft
	startDemand    *uiprotocol.PresalesDemandArgs
	startTarget    pwTargetOption
	startForReopen bool
	startGoalRev   uint64
	// startGoal 保存确认页展示时绑定的已有目标只读快照（含目标身份与修订）。
	// 任何提交都必须使用该展示值；看板刷新后若目标消失或修订推进，只能丢弃旧意图并要求重新确认，
	// 绝不在提交瞬间静默重绑最新修订，也不回退到可能已失效的缓存目标。
	startGoal     *uiprotocol.BoardGoal
	startConfirmY int
	// pendingConfirm 保存用户在只读预览刷新期间按 y/Enter 的唯一一次明确确认意图。
	// 它绑定当时已见的方案、门店/版本、目标归属、预算与套件授权；仅当刷新成功且绑定完全一致时才提交一次。
	pendingConfirm  *pwConfirmIntent
	uncertainCmdID  string
	uncertainAction string

	// 当前已绑定的客服目标与实时核验结果
	goalID        string
	topicID       string
	goal          *uiprotocol.BoardGoal
	lastPresales  *uiprotocol.GoalsStartPresalesOut
	deliveryCheck *uiprotocol.PresalesDeliveryCheckOut
	qa            pwQAState
	qaFocused     bool
	activeScroll  int
	qaScroll      int
	previewScroll int

	// 看板/工作台复核、回答与重开写操作槽位
	applying     bool
	applyAction  string
	applyGen     int
	applyCancel  context.CancelFunc
	verifying    bool
	verifyGen    int
	verifyCancel context.CancelFunc

	// 原目标重开表单
	reopenFields             []pwFormField
	reopenIdx                int
	reopenScroll             int
	reopenWithdraw           bool
	interpretObjective       bool
	reopenInterpretObjective bool
	reopenConfirmArgs        *uiprotocol.BoardApplyArgs
	reopenConfirmBinding     *pwReopenConfirmBinding
	reopenConfirmLines       []string
	reopenConfirmY           int

	// 看板详情页独立静默复核槽位（不打断看板既有状态）
	boardVerifyGen    int
	boardVerifyCancel context.CancelFunc

	// 可见期间自动只读轮询槽位（跟随跨端看板修订与撤权，绝不代答或重派）
	pollArmed            bool
	pollLoading          bool
	pollGen              int
	pollCancel           context.CancelFunc
	pollIntervalOverride time.Duration // 仅测试注入短轮询间隔，生产保持 0 走 pwLivePollInterval
	pollErr              string

	notice         string
	backendChanged bool
}

const (
	// pwLivePollInterval 是售前工作台与客服目标详情页可见期间的低频只读同步间隔，
	// 用于自动感知跨端看板修订与店铺授权撤销（绝不代答或重派）。
	pwLivePollInterval = 1500 * time.Millisecond
)

type pwPreviewMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	goalID       string
	openConfirm  bool
	silent       bool
	out          uiprotocol.GoalsPreviewOut
	err          error
}

type pwBoardSyncMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	goalID       string
	manual       bool
	silent       bool
	out          uiprotocol.BoardOut
	err          error
}

type pwStartMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	commandID    string
	out          uiprotocol.GoalsStartOut
	err          error
}

type pwApplyMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	commandID    string
	action       string
	goalID       string
	questionID   string
	questionKind string
	isCancel     bool
	isVerify     bool
	autoVerify   bool
	out          uiprotocol.BoardOut
	err          error
}

type pwBoardVerifyMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	expectedWS   string
	goalID       string
	explicit     bool
	silent       bool
	out          uiprotocol.BoardOut
	err          error
}

type pwPollMsg struct {
	pollGen      int
	boundGen     int
	expectedInst string
	expectedWS   string
	goalID       string
	forBoardDet  bool
}

func newPresalesWorkflowState() presalesWorkflowState {
	st := presalesWorkflowState{
		screen:     pwScreenForm,
		returnMode: modeChat,
		targetOpts: []pwTargetOption{{kind: pwTargetNewTopic, label: "新建议题并新建目标"}},
	}
	st.initFormFields("", "", "", "", "", "", "", "", "", "", defaultPresalesAcceptance)
	return st
}

var pwFitLabels = []string{"已确认净胸围（厘米）", "已确认净腰围（厘米）", "顾客首选颜色", "已同意缺货时换色", "购买总件数", "点名询问尺码", "每款件数（各款等量时填写）"}

func prefillPWFit(fields []pwFormField, styleIndex int, fit *uiprotocol.PresalesFitDemand) []pwFormField {
	if fit == nil {
		return fields
	}
	fields[styleIndex].input.SetValue(strings.Join(fit.Styles, "、"))
	fields = updatePWFitFields(fields, styleIndex)
	if len(fields) == styleIndex+1 {
		return fields
	}
	number := func(n int) string {
		if n == 0 {
			return ""
		}
		return strconv.Itoa(n)
	}
	for i, value := range []string{number(fit.ChestCM), number(fit.WaistCM),
		fit.PrimaryColor, strings.Join(fit.FallbackColors, "、"), number(fit.Quantity), fit.AskedSize, number(fit.EachStyleQuantity)} {
		fields[styleIndex+1+i].input.SetValue(value)
	}
	return fields
}

func updatePWFitFields(fields []pwFormField, styleIndex int) []pwFormField {
	base := styleIndex + 1
	if strings.TrimSpace(fields[styleIndex].input.Value()) == "" {
		return fields[:base]
	}
	if len(fields) == base {
		for _, label := range pwFitLabels {
			fields = append(fields, pwFormField{label: label, input: newBoardInput("留空待确认", 120)})
		}
	}
	return fields
}

func pwFitSummary(fit *uiprotocol.PresalesFitDemand) []string {
	measurement := func(n int, unit string) string {
		if n == 0 {
			return "待确认"
		}
		return strconv.Itoa(n) + unit
	}
	summary := []string{
		fmt.Sprintf("款号 %s · 净胸围 %s · 净腰围 %s · 购买总件数 %s",
			emptyDash(strings.Join(fit.Styles, "、")), measurement(fit.ChestCM, " 厘米"),
			measurement(fit.WaistCM, " 厘米"), measurement(fit.Quantity, " 件")),
		fmt.Sprintf("首选 %s · 缺货时可考虑 %s · 点名询问尺码 %s",
			emptyDash(fit.PrimaryColor), emptyDash(strings.Join(fit.FallbackColors, "、")), emptyDash(fit.AskedSize)),
	}
	if fit.EachStyleQuantity > 0 || len(fit.Styles) > 1 {
		summary = append(summary, "每款件数 "+measurement(fit.EachStyleQuantity, " 件"))
	}
	return summary
}

func readPWFit(fields []pwFormField, styleIndex int) (*uiprotocol.PresalesFitDemand, string) {
	if styleIndex >= len(fields) || strings.TrimSpace(fields[styleIndex].input.Value()) == "" {
		return nil, ""
	}
	styles := splitBoardList(strings.ReplaceAll(fields[styleIndex].input.Value(), "、", ","))
	if len(styles) == 0 {
		return nil, "请填写顾客明确提到的款号。"
	}
	fields = updatePWFitFields(fields, styleIndex)
	value := func(i int) string { return strings.TrimSpace(fields[styleIndex+1+i].input.Value()) }
	fit := &uiprotocol.PresalesFitDemand{
		Styles: styles, PrimaryColor: value(2), FallbackColors: splitBoardList(strings.ReplaceAll(value(3), "、", ",")), AskedSize: value(5),
	}
	for _, input := range []struct {
		index, max int
		target     *int
	}{{0, 300, &fit.ChestCM}, {1, 300, &fit.WaistCM}, {4, 100, &fit.Quantity}, {6, 100, &fit.EachStyleQuantity}} {
		raw := value(input.index)
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > input.max || strings.HasPrefix(raw, "+") {
			return nil, fmt.Sprintf("%s必须是 1 到 %d 之间的整数。", pwFitLabels[input.index], input.max)
		}
		*input.target = n
	}
	if total := len(styles) * fit.EachStyleQuantity; total > 100 || (total > 0 && fit.Quantity > 0 && total != fit.Quantity) {
		return nil, "购买总件数须等于款数乘以每款件数，且最多 100 件。"
	}
	return fit, ""
}

func (st *presalesWorkflowState) initFormFields(
	topicTitle, goalTitle, objective, budget, currency, limit, occasion, prefs, cons, reqStore, acceptance string,
) {
	makeInput := func(placeholder, val string, charLimit int) textinput.Model {
		in := newBoardInput(placeholder, charLimit)
		if val != "" {
			in.SetValue(val)
		}
		return in
	}
	st.fields = []pwFormField{
		{label: "目标归属", isSelector: true},
		{label: "议题标题", input: makeInput("新建议题时必填，如 S1 女装售前接待", topicTitle, 120)},
		{label: "目标标题", input: makeInput("必填，如 S1 顾客选裙咨询", goalTitle, 120)},
		{label: "顾客原话", input: makeInput("必填，如 顾客想看本店适合通勤的连衣裙（可粘贴已核对的转写）", objective, 4096)},
		{label: "单件预算", input: makeInput("如 300 或 300.01（留空首轮澄清）", budget, 32)},
		{label: "币种代码", input: makeInput("如 CNY（留空沿用店铺默认）", currency, 12)},
		{label: "推荐款数", input: makeInput("如 1 或 2（最多2款，留空澄清）", limit, 8)},
		{label: "使用场合", input: makeInput("通勤 / 约会 / 休闲 / 宴会（留空澄清）", occasion, 40)},
		{label: "排序偏好", input: makeInput("可选，逗号分隔，如 纯色，有口袋", prefs, 120)},
		{label: "硬性条件", input: makeInput("可选，逗号分隔，如 有口袋", cons, 120)},
		{label: "指定店铺", input: makeInput("留空默认本店；填他店安全拦截跨店", reqStore, 40)},
		{label: "验收条件", input: makeInput("可选，逗号分隔", acceptance, 240)},
		{label: "追问选项", isSelector: true},
		{label: "本机理解原话", isSelector: true},
		{label: "顾客指定款号", input: makeInput("可选，多款用逗号分隔", "", 120)},
	}
	st.interpretObjective = false
	st.fieldIdx = pwFieldGoalTitle
	if topicTitle == "" && st.currentTarget().kind == pwTargetNewTopic {
		st.fieldIdx = pwFieldTopicTitle
	}
	st.formScroll = 0
}

func (st *presalesWorkflowState) initReopenFields(d *uiprotocol.PresalesDemandOut) {
	budget, currency, limit, occasion, prefs, cons := "", "", "", "", "", ""
	if d != nil {
		if d.BudgetFen != nil && *d.BudgetFen > 0 {
			budget = formatFenPlain(*d.BudgetFen)
		}
		currency = strings.TrimSpace(d.Currency)
		if d.Limit > 0 {
			limit = strconv.Itoa(d.Limit)
		}
		occasion = strings.TrimSpace(d.Occasion)
		prefs = strings.Join(d.Preferences, "，")
		cons = strings.Join(d.Constraints, "，")
	}
	makeInput := func(placeholder, val string, charLimit int) textinput.Model {
		in := newBoardInput(placeholder, charLimit)
		if val != "" {
			in.SetValue(val)
		}
		return in
	}
	st.reopenFields = []pwFormField{
		{label: "重开原因", input: makeInput("如 顾客放宽预算至 300.01 元或改看宴会裙", "", 160)},
		{label: "单件预算", input: makeInput("如 300 或 300.01（留空则澄清）", budget, 32)},
		{label: "币种代码", input: makeInput("如 CNY（留空沿用店铺默认）", currency, 12)},
		{label: "推荐款数", input: makeInput("如 1 或 2（留空则澄清）", limit, 8)},
		{label: "使用场合", input: makeInput("通勤 / 约会 / 休闲 / 宴会", occasion, 40)},
		{label: "排序偏好", input: makeInput("可选，逗号分隔，如 纯色，有口袋", prefs, 120)},
		{label: "硬性条件", input: makeInput("可选，逗号分隔，如 有口袋", cons, 120)},
		{label: "撤回旧稿", isSelector: true},
		{label: "本机理解原话", isSelector: true},
		{label: "顾客指定款号", input: makeInput("可选，多款用逗号分隔", "", 120)},
	}
	if d != nil && d.Fit != nil {
		st.reopenFields = prefillPWFit(st.reopenFields, pwReopenFieldFitStyle, d.Fit)
	}
	st.reopenIdx = pwReopenFieldBudget
	st.reopenScroll = 0
	st.reopenWithdraw = false
	st.reopenInterpretObjective = false
}

func (st *presalesWorkflowState) blurAllInputs() {
	for i := range st.fields {
		st.fields[i].input.Blur()
	}
	for i := range st.reopenFields {
		st.reopenFields[i].input.Blur()
	}
	st.qa.blur()
}

func (st *presalesWorkflowState) focusActiveField() {
	st.blurAllInputs()
	switch st.screen {
	case pwScreenForm:
		if st.fieldIdx >= 0 && st.fieldIdx < len(st.fields) && !st.fields[st.fieldIdx].isSelector && st.formFieldEditable(st.fieldIdx) {
			st.fields[st.fieldIdx].input.Focus()
		}
	case pwScreenReopen:
		if st.reopenIdx >= 0 && st.reopenIdx < len(st.reopenFields) && !st.reopenFields[st.reopenIdx].isSelector {
			st.reopenFields[st.reopenIdx].input.Focus()
		}
	case pwScreenActive:
		if st.qaFocused {
			if in := st.qa.activeInput(); in != nil {
				in.Focus()
			}
		}
	}
}

func (st *presalesWorkflowState) formFieldEditable(idx int) bool {
	if idx < 0 || idx >= len(st.fields) {
		return false
	}
	t := st.currentTarget()
	switch idx {
	case pwFieldTopicTitle:
		return t.kind == pwTargetNewTopic
	case pwFieldGoalTitle, pwFieldObjective, pwFieldAcceptance:
		return t.kind != pwTargetExistingGoal
	default:
		return true
	}
}

func (st *presalesWorkflowState) currentTarget() pwTargetOption {
	if len(st.targetOpts) == 0 {
		return pwTargetOption{kind: pwTargetNewTopic, label: "新建议题并新建目标"}
	}
	return st.targetOpts[clampInt(st.targetIdx, 0, len(st.targetOpts)-1)]
}

func (st *presalesWorkflowState) fieldVal(idx int) string {
	if idx < 0 || idx >= len(st.fields) || st.fields[idx].isSelector {
		return ""
	}
	return strings.TrimSpace(st.fields[idx].input.Value())
}

func (st *presalesWorkflowState) reopenVal(idx int) string {
	if idx < 0 || idx >= len(st.reopenFields) || st.reopenFields[idx].isSelector {
		return ""
	}
	return strings.TrimSpace(st.reopenFields[idx].input.Value())
}

func (m *model) cancelPresalesWorkflow() {
	pw := &m.presalesWF
	cancelSlot(&pw.previewCancel)
	cancelSlot(&pw.boardCancel)
	cancelSlot(&pw.startCancel)
	cancelSlot(&pw.applyCancel)
	cancelSlot(&pw.verifyCancel)
	cancelSlot(&pw.boardVerifyCancel)
	cancelSlot(&pw.pollCancel)
	pw.previewGen++
	pw.boardGen++
	pw.startGen++
	pw.applyGen++
	pw.verifyGen++
	pw.boardVerifyGen++
	pw.pollGen++
	pw.previewLoading = false
	pw.boardLoading = false
	pw.starting = false
	pw.applying = false
	pw.verifying = false
	pw.pollArmed = false
	pw.pollLoading = false
	pw.pollErr = ""
	pw.pendingConfirm = nil
}

func (m *model) stopPWPoll() {
	pw := &m.presalesWF
	cancelSlot(&pw.pollCancel)
	pw.pollGen++
	pw.pollArmed = false
	pw.pollLoading = false
}

func (m *model) cancelPWPendingReadsForWrite() {
	pw := &m.presalesWF
	cancelSlot(&pw.boardCancel)
	pw.boardGen++
	pw.boardLoading = false
	pw.pollLoading = false
	m.stopPWPoll()
}

func batchPWCmds(cmds ...tea.Cmd) tea.Cmd {
	filtered := make([]tea.Cmd, 0, len(cmds))
	for _, c := range cmds {
		if c != nil {
			filtered = append(filtered, c)
		}
	}
	switch len(filtered) {
	case 0:
		return nil
	case 1:
		return filtered[0]
	default:
		return tea.Batch(filtered...)
	}
}

func (pw *presalesWorkflowState) effectivePollInterval() time.Duration {
	if pw != nil && pw.pollIntervalOverride > 0 {
		return pw.pollIntervalOverride
	}
	return pwLivePollInterval
}

// shouldPollPresalesWorkflow 判断当前界面是否处于售前草稿可见期间，需要自动低频只读跟随跨端看板修订与撤权。
func (m *model) shouldPollPresalesWorkflow() (active bool, goalID string, forBoardDetail bool) {
	if m.closing {
		return false, "", false
	}
	pw := &m.presalesWF
	if m.mode == modePresalesWorkflow {
		if pw.backendChanged {
			return false, "", false
		}
		switch pw.screen {
		case pwScreenActive, pwScreenReopen, pwScreenReopenConfirm:
			gid := strings.TrimSpace(pw.goalID)
			return gid != "", gid, false
		case pwScreenConfirm:
			return true, strings.TrimSpace(pw.goalID), false
		case pwScreenForm:
			return true, "", false
		case pwScreenHelp:
			if pw.helpBackTo == pwScreenActive && strings.TrimSpace(pw.goalID) != "" {
				return true, strings.TrimSpace(pw.goalID), false
			}
			return false, "", false
		}
		return false, "", false
	}
	if m.mode == modeBoard && m.board.screen == boardScreenDetail && !m.board.backendChanged {
		if g, ok := m.selectedBoardGoal(); ok && g.Suite != nil && g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID {
			return true, strings.TrimSpace(g.ID), true
		}
	}
	return false, "", false
}

// schedulePWPoll 安排下一轮严格只读同步定时器（始终保持单链，且退出/切换/后端变更时立即取消）。
func (m *model) schedulePWPoll() tea.Cmd {
	pw := &m.presalesWF
	active, goalID, forBoardDet := m.shouldPollPresalesWorkflow()
	if !active {
		m.stopPWPoll()
		return nil
	}
	_, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	cancelSlot(&pw.pollCancel)
	ctx, cancel := context.WithCancel(context.Background())
	pw.pollCancel = cancel
	pw.pollGen++
	pw.pollArmed = true
	pollGen := pw.pollGen
	interval := pw.effectivePollInterval()
	return func() tea.Msg {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return pwPollMsg{
				pollGen:      pollGen,
				boundGen:     boundGen,
				expectedInst: expectedInst,
				expectedWS:   expectedWS,
				goalID:       goalID,
				forBoardDet:  forBoardDet,
			}
		}
	}
}

func (m *model) handlePWPollMsg(msg pwPollMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	active, curGoalID, forBoardDet := m.shouldPollPresalesWorkflow()
	if !active {
		pw.pollArmed = false
		return m, nil
	}
	if msg.pollGen != pw.pollGen || msg.boundGen != m.boardBackendGen() || msg.forBoardDet != forBoardDet {
		return m, nil
	}
	if msg.goalID != curGoalID {
		return m, nil
	}
	_, _, curInst, curWS, _ := m.boardBackend()
	if (msg.expectedInst != "" && curInst != "" && msg.expectedInst != curInst) ||
		(msg.expectedWS != "" && curWS != "" && msg.expectedWS != curWS) {
		pw.pollArmed = false
		return m, nil
	}
	pw.pollArmed = false

	// 有写命令或读请求在途时本轮不重叠发请求，只续约下一次 tick（绝不代答或重派写操作）。
	if pw.starting || pw.applying || pw.verifying || pw.boardLoading || pw.pollLoading || pw.previewLoading {
		return m, m.schedulePWPoll()
	}

	if forBoardDet {
		return m, m.startBoardDetailPresalesSilentSync(curGoalID)
	}

	switch pw.screen {
	case pwScreenActive, pwScreenReopen, pwScreenReopenConfirm, pwScreenHelp:
		if curGoalID != "" {
			return m, m.startPWSilentBoardSync(curGoalID)
		}
		return m, m.schedulePWPoll()
	case pwScreenConfirm:
		if curGoalID != "" {
			return m, batchPWCmds(m.startPWSilentBoardSync(curGoalID), m.startPWSilentPreview())
		}
		return m, m.startPWSilentPreview()
	case pwScreenForm:
		return m, m.startPWSilentPreview()
	default:
		return m, m.schedulePWPoll()
	}
}

func (m *model) invalidatePresalesWorkflowState() {
	m.cancelPresalesWorkflow()
	pw := &m.presalesWF
	pw.preview = nil
	pw.previewErr = ""
	pw.topics = nil
	pw.goals = nil
	pw.goal = nil
	pw.goalID = ""
	pw.topicID = ""
	pw.lastPresales = nil
	pw.deliveryCheck = nil
	pw.qa = pwQAState{}
	pw.qaFocused = false
	pw.uncertainCmdID = ""
	pw.uncertainAction = ""
	pw.startForReopen = false
	pw.startGoalRev = 0
	pw.startGoal = nil
	pw.backendChanged = false
	pw.rebuildTargetOptions("", "")
}

// openPresalesWorkflowFromChat 从主对话按 F8 进入客服售前草稿工作台。
// 绝不清空或修改普通草稿 m.chat.input；若已有绑定的活跃客服目标则直接打开其工作台，
// 否则以主对话草稿只读预填新建表单（不创建任何议题或目标），并异步执行只读预览与看板同步。
func (m *model) openPresalesWorkflowFromChat() tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	m.cancelPresalesWorkflow()
	m.closeChatMenu("")
	m.chat.question.clearSensitive()
	m.chat.question.blurInputs()
	m.chat.input.Blur()
	m.exitChatOutputFocus()

	pw := &m.presalesWF
	pw.returnMode = modeChat
	pw.boardReturnScr = boardScreenMain
	pw.backendChanged = false
	pw.uncertainCmdID = ""
	pw.uncertainAction = ""
	pw.openConfirmNext = false
	pw.pane = pwPanePrimary
	m.mode = modePresalesWorkflow
	m.err = nil

	if m.board.loaded {
		pw.topics = append([]uiprotocol.BoardTopic(nil), m.board.data.Topics...)
		pw.goals = append([]uiprotocol.BoardGoal(nil), m.board.data.Goals...)
		pw.boardSummary = m.board.data.Summary
	}

	// 若主对话当前已绑定客服目标，优先直接进入该目标的实时复核/待答/重开工作台（随时可按 n 新建）。
	if run := m.chat.goal.run; run != nil && isPresalesGoalRun(run) && !run.backendChanged && run.goalID() != "" {
		g := boardGoalFromStartReceipt(run.result)
		if run.boardGoal != nil {
			g = *cloneBoardGoal(run.boardGoal)
		}
		pw.mountActiveGoal(g, run.result.Presales, true)
		pw.focusActiveField()
		pw.notice = fmt.Sprintf("已进入已绑定客服目标 %s（主对话草稿已保留）；正在实时核实最新状态与交付草稿…", SafeText(g.ID))
		return m.startPWActiveRefresh(g, true)
	}

	// 零目标或尚未绑定客服目标：用普通草稿（或主对话待确认的客服方案/提议）只读预填表单（原草稿保持不动，确认发起前绝不创建）。
	pw.goalID = ""
	pw.goal = nil
	pw.deliveryCheck = nil
	pw.lastPresales = nil
	pw.qa = pwQAState{}
	pw.qaFocused = false
	draft := strings.TrimSpace(m.chat.input.Value())
	if draft == "" && m.chat.goal.plan != nil && isPresalesGoalPlan(m.chat.goal.plan) {
		pw.prepareFormFromGoalPlan(m.chat.goal.plan)
	} else {
		pw.prepareFormForNewOrTarget(draft, "", "")
	}
	pw.focusActiveField()
	pw.notice = "客服售前草稿工作台（只读预览，未创建议题或目标，主对话草稿已保留）；按 Enter 核对并发起。"
	return tea.Batch(textinput.Blink, m.startPWBoardSync("", false), m.startPWPreview(false))
}

// openPresalesWorkflowFromBoard 从看板主视图或详情页按 F8 进入客服售前草稿工作台。
// 支持三种入口：无议题无目标、停在已有议题上、停在已有客服目标上。
func (m *model) openPresalesWorkflowFromBoard(backTo boardScreen) tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	m.cancelPresalesWorkflow()
	m.blurBoardInputs()
	m.board.qa.clearSensitive()

	pw := &m.presalesWF
	pw.returnMode = modeBoard
	if backTo != boardScreenDetail {
		backTo = boardScreenMain
	}
	pw.boardReturnScr = backTo
	pw.backendChanged = false
	pw.uncertainCmdID = ""
	pw.uncertainAction = ""
	pw.openConfirmNext = false
	pw.pane = pwPanePrimary
	m.mode = modePresalesWorkflow
	m.err = nil

	if m.board.loaded {
		pw.topics = append([]uiprotocol.BoardTopic(nil), m.board.data.Topics...)
		pw.goals = append([]uiprotocol.BoardGoal(nil), m.board.data.Goals...)
		pw.boardSummary = m.board.data.Summary
	}

	if g, ok := m.selectedBoardGoal(); ok && g.Suite != nil && g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID {
		if g.PendingQuestion != nil || len(g.Deliveries) > 0 || len(g.Scores) > 0 || g.PresalesDemand != nil {
			pw.mountActiveGoal(g, nil, true)
			pw.focusActiveField()
			pw.notice = fmt.Sprintf("已进入客服目标 %s（r%d）；正在实时核实最新状态与交付草稿…", SafeText(g.ID), g.Revision)
			return m.startPWActiveRefresh(g, true)
		}
		pw.goalID = ""
		pw.goal = nil
		pw.deliveryCheck = nil
		pw.lastPresales = nil
		pw.qa = pwQAState{}
		pw.qaFocused = false
		pw.prepareFormForNewOrTarget("", g.TopicID, g.ID)
		pw.focusActiveField()
		pw.notice = fmt.Sprintf("已选中已有客服目标 %s（r%d），核对详情后按 Enter 确认任务。", SafeText(g.ID), g.Revision)
		return tea.Batch(textinput.Blink, m.startPWBoardSync("", false), m.startPWPreview(false))
	}

	pw.goalID = ""
	pw.goal = nil
	pw.deliveryCheck = nil
	pw.lastPresales = nil
	pw.qa = pwQAState{}
	pw.qaFocused = false
	preferTopic := ""
	if t, ok := m.selectedBoardTopic(); ok {
		preferTopic = t.ID
	}
	pw.prepareFormForNewOrTarget(m.board.chatDraft, preferTopic, "")
	pw.focusActiveField()
	if preferTopic != "" {
		pw.notice = fmt.Sprintf("已预选已有议题 %s（查看详情，确认执行后才创建目标）；可按 ←→ 切换归属。", SafeText(preferTopic))
	} else {
		pw.notice = "客服售前草稿工作台（未建主题或目标均可直接进入，只读预览，确认后才创建）。"
	}
	return tea.Batch(textinput.Blink, m.startPWBoardSync("", false), m.startPWPreview(false))
}

// openBoardPresalesReopen 允许从看板主视图/详情页按 o 直接打开当前客服目标的原目标重开表单。
func (m *model) openBoardPresalesReopen(backTo boardScreen) tea.Cmd {
	g, ok := m.requireBoardGoal("按 o 重新打开客服目标")
	if !ok {
		return nil
	}
	if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		m.board.notice = "仅女装售前客服套件目标支持原目标条件重开；请先选中客服目标。"
		return nil
	}
	m.syncBoardBackendFromActiveRun()
	m.cancelPresalesWorkflow()
	m.blurBoardInputs()
	m.board.qa.clearSensitive()

	pw := &m.presalesWF
	pw.returnMode = modeBoard
	if backTo != boardScreenDetail {
		backTo = boardScreenMain
	}
	pw.boardReturnScr = backTo
	pw.backendChanged = false
	pw.uncertainCmdID = ""
	pw.uncertainAction = ""
	if m.board.loaded {
		pw.topics = append([]uiprotocol.BoardTopic(nil), m.board.data.Topics...)
		pw.goals = append([]uiprotocol.BoardGoal(nil), m.board.data.Goals...)
		pw.boardSummary = m.board.data.Summary
	}
	pw.mountActiveGoal(g, nil, false)
	pw.screen = pwScreenReopen
	pw.initReopenFields(g.PresalesDemand)
	pw.focusActiveField()
	pw.notice = fmt.Sprintf("原目标重开 %s（r%d，保留历史交付、依据与评分）；修改条件后按 Enter 确认。", SafeText(g.ID), g.Revision)
	m.mode = modePresalesWorkflow
	m.err = nil
	return tea.Batch(textinput.Blink, m.startPWPreview(false), m.startPWSilentBoardSync(g.ID))
}

func (pw *presalesWorkflowState) rebuildTargetOptions(preferTopicID, preferGoalID string) {
	opts := []pwTargetOption{{kind: pwTargetNewTopic, label: "新建议题并新建目标"}}
	for _, t := range pw.topics {
		opts = append(opts, pwTargetOption{
			kind:    pwTargetExistingTopic,
			topicID: t.ID,
			label:   fmt.Sprintf("已有议题：%s（%s）", clip(SafeText(t.Title), 28), SafeText(t.ID)),
		})
	}
	for _, g := range pw.goals {
		if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
			continue
		}
		if isGoalClosedOrPausedStatus(g.Status) {
			continue
		}
		opts = append(opts, pwTargetOption{
			kind:    pwTargetExistingGoal,
			topicID: g.TopicID,
			goalID:  g.ID,
			label:   fmt.Sprintf("已有客服目标：%s（%s r%d）", clip(SafeText(g.Title), 24), SafeText(g.ID), g.Revision),
		})
	}
	cur := pw.currentTarget()
	pw.targetOpts = opts
	pw.targetIdx = 0

	if preferGoalID != "" {
		if idx := slices.IndexFunc(opts, func(o pwTargetOption) bool { return o.kind == pwTargetExistingGoal && o.goalID == preferGoalID }); idx >= 0 {
			pw.targetIdx = idx
			return
		}
	}
	if preferTopicID != "" {
		if idx := slices.IndexFunc(opts, func(o pwTargetOption) bool { return o.kind == pwTargetExistingTopic && o.topicID == preferTopicID }); idx >= 0 {
			pw.targetIdx = idx
			return
		}
	}
	// 保持用户已选归属不因刷新丢失
	if idx := slices.IndexFunc(opts, func(o pwTargetOption) bool {
		return o.kind == cur.kind && o.topicID == cur.topicID && o.goalID == cur.goalID
	}); idx >= 0 {
		pw.targetIdx = idx
	}
}

func (pw *presalesWorkflowState) prepareFormForNewOrTarget(draftText, preferTopicID, preferGoalID string) {
	pw.screen = pwScreenForm
	pw.rebuildTargetOptions(preferTopicID, preferGoalID)

	target := pw.currentTarget()
	if target.kind == pwTargetExistingGoal {
		if g, ok := findVal(pw.goals, func(it uiprotocol.BoardGoal) bool { return it.ID == target.goalID }); ok {
			pw.prefillFormFromGoal(g)
			return
		}
	}

	title := clip(strings.TrimSpace(draftText), 40)
	obj := strings.TrimSpace(draftText)
	topicTitle := ""
	if title != "" {
		topicTitle = "售前接待：" + clip(title, 24)
	}
	pw.initFormFields(topicTitle, title, obj, "", "", "", "", "", "", "", defaultPresalesAcceptance)
	if target.kind != pwTargetNewTopic {
		pw.fieldIdx = pwFieldGoalTitle
	}
	pw.previewDirty = true
}

func (pw *presalesWorkflowState) prepareFormFromGoalPlan(plan *GoalPlan) {
	pw.screen = pwScreenForm
	pw.rebuildTargetOptions("", "")
	draft := goalPlanDraft(plan)
	topicTitle := ""
	if draft.Title != "" {
		topicTitle = "售前接待：" + clip(draft.Title, 24)
	}
	budget, currency, limit, occasion, prefs, cons, reqStore := "", "", "", "", "", "", ""
	if d := plan.Preview.PresalesDemand; d != nil {
		if d.BudgetFen != nil && *d.BudgetFen > 0 {
			budget = formatFenPlain(*d.BudgetFen)
		}
		currency = strings.TrimSpace(d.Currency)
		if d.Limit > 0 {
			limit = strconv.Itoa(d.Limit)
		}
		occasion = strings.TrimSpace(d.Occasion)
		prefs = strings.Join(d.Preferences, "，")
		cons = strings.Join(d.Constraints, "，")
		reqStore = strings.TrimSpace(d.RequestedStore)
	}
	if d := plan.StartArgs.Presales; d != nil {
		if budget == "" {
			if d.BudgetFen != nil && *d.BudgetFen > 0 {
				budget = formatFenPlain(*d.BudgetFen)
			} else if strings.TrimSpace(d.BudgetText) != "" {
				budget = strings.TrimSpace(d.BudgetText)
			}
		}
		if currency == "" {
			currency = strings.TrimSpace(d.Currency)
		}
		if limit == "" && d.Limit > 0 {
			limit = strconv.Itoa(d.Limit)
		}
		if occasion == "" {
			occasion = strings.TrimSpace(d.Occasion)
		}
		if prefs == "" && len(d.Preferences) > 0 {
			prefs = strings.Join(d.Preferences, "，")
		}
		if cons == "" && len(d.Constraints) > 0 {
			cons = strings.Join(d.Constraints, "，")
		}
		if reqStore == "" {
			reqStore = strings.TrimSpace(d.RequestedStore)
		}
	}
	acc := strings.Join(draft.Acceptance, "，")
	if acc == "" {
		acc = defaultPresalesAcceptance
	}
	pw.initFormFields(topicTitle, draft.Title, draft.Objective, budget, currency, limit, occasion, prefs, cons, reqStore, acc)
	if d := plan.StartArgs.Presales; d != nil && d.Fit != nil {
		pw.fields = prefillPWFit(pw.fields, pwFieldFitStyle, d.Fit)
	} else if d := plan.Preview.PresalesDemand; d != nil {
		pw.fields = prefillPWFit(pw.fields, pwFieldFitStyle, d.Fit)
	}
	if pw.currentTarget().kind != pwTargetNewTopic {
		pw.fieldIdx = pwFieldGoalTitle
	}
	pw.previewDirty = true
}

func (pw *presalesWorkflowState) prefillFormFromGoal(g uiprotocol.BoardGoal) {
	budget, currency, limit, occasion, prefs, cons, reqStore := "", "", "", "", "", "", ""
	if d := g.PresalesDemand; d != nil {
		if d.BudgetFen != nil && *d.BudgetFen > 0 {
			budget = formatFenPlain(*d.BudgetFen)
		}
		currency = strings.TrimSpace(d.Currency)
		if d.Limit > 0 {
			limit = strconv.Itoa(d.Limit)
		}
		occasion = strings.TrimSpace(d.Occasion)
		prefs = strings.Join(d.Preferences, "，")
		cons = strings.Join(d.Constraints, "，")
		reqStore = strings.TrimSpace(d.RequestedStore)
	}
	pw.initFormFields("", g.Title, g.Objective, budget, currency, limit, occasion, prefs, cons, reqStore, strings.Join(g.Acceptance, "，"))
	if g.PresalesDemand != nil {
		pw.fields = prefillPWFit(pw.fields, pwFieldFitStyle, g.PresalesDemand.Fit)
	}
	pw.fieldIdx = pwFieldBudget
	pw.previewDirty = true
}

func (pw *presalesWorkflowState) mountActiveGoal(g uiprotocol.BoardGoal, presalesOut *uiprotocol.GoalsStartPresalesOut, focusQA bool) {
	cp := cloneBoardGoal(&g)
	pw.screen = pwScreenActive
	pw.goalID = cp.ID
	pw.topicID = cp.TopicID
	pw.goal = cp
	if presalesOut != nil {
		po := *presalesOut
		pw.lastPresales = &po
		if po.DeliveryCheck != nil {
			dc := *po.DeliveryCheck
			pw.deliveryCheck = &dc
		}
	}
	pw.reconcileDeliveryCheckFromGoal(*cp)
	pw.syncActiveQuestionFromGoal(*cp, focusQA, false)
}

func (pw *presalesWorkflowState) syncActiveQuestionFromGoal(g uiprotocol.BoardGoal, focusQA bool, preserveOnSilent bool) bool {
	if g.PendingQuestion == nil || isGoalClosedOrPausedStatus(g.Status) {
		had := pw.qa.active() || pw.qaFocused
		pw.qa.blur()
		pw.qa = pwQAState{}
		pw.qaFocused = false
		return had
	}
	pq := *g.PendingQuestion
	// 同目标同题同 QuestionRevision（即使 Goal.Revision 因撤回/跨端更新递增）：
	// 严格保留用户未发草稿（选项/输入/分值/评语）、焦点与滚动位置！
	if pw.qa.active() && pw.qa.goalID == g.ID &&
		pw.qa.question.ID == pq.ID && pw.qa.question.QuestionRevision == pq.QuestionRevision {
		pw.qa.goalRev = g.Revision
		pw.qa.question.GoalRevision = g.Revision
		pw.qa.question.Prompt = pq.Prompt
		pw.qa.question.Purpose = pq.Purpose
		pw.qa.question.KindLabel = pq.KindLabel
		return false
	}
	prevFocused := pw.qaFocused
	pw.qa.blur()
	pw.qa = pwQAState{
		goalID:       g.ID,
		goalRev:      g.Revision,
		question:     cloneBoardQuestion(&pq),
		selected:     map[string]bool{},
		textInput:    newBoardInput("输入答复内容（如 300 或 300.01）", max(pq.MaxLength, 400)),
		scoreInput:   newScoreQAInput(pq.Score),
		commentInput: newCommentQAInput(),
	}
	if preserveOnSilent {
		pw.qaFocused = prevFocused && pw.screen == pwScreenActive
	} else {
		pw.qaFocused = focusQA
	}
	pw.qaScroll = 0
	return true
}

func (m *model) returnFromPresalesWorkflow(notice string) tea.Cmd {
	pw := &m.presalesWF
	pw.blurAllInputs()
	m.cancelPresalesWorkflow()

	// 若工作台已绑定或更新了客服目标，回写看板缓存并绑定主对话目标上下文（绝不修改 m.chat.input 普通草稿）。
	var syncCmd tea.Cmd
	if pw.goal != nil && pw.goal.ID != "" {
		m.syncPWGoalToBoardAndChat(*pw.goal, pw.lastPresales)
	}

	if pw.returnMode == modeBoard {
		m.mode = modeBoard
		m.board.screen = pw.boardReturnScr
		if notice != "" {
			m.board.notice = notice
		}
		if pw.goal != nil && pw.goal.ID != "" {
			m.board.selectedKind = "goal"
			m.board.selectedGoalID = pw.goal.ID
			m.board.selectedTopicID = pw.goal.TopicID
			if idx := findBoardItem(m.board.items, "goal", pw.goal.ID); idx >= 0 {
				m.setBoardCursor(idx)
			}
		}
		return m.startBoardLoad()
	}

	m.mode = modeChat
	m.err = nil
	if notice != "" {
		m.chat.notice = notice
	}
	if m.chatQuestionFocused() {
		m.chat.input.Blur()
		m.focusChatQuestionInnerInput()
	} else {
		m.chat.input.Focus()
	}
	return syncCmd
}

func (m *model) syncPWGoalToBoardAndChat(g uiprotocol.BoardGoal, presalesOut *uiprotocol.GoalsStartPresalesOut) {
	if idx := slices.IndexFunc(m.board.data.Goals, func(it uiprotocol.BoardGoal) bool { return it.ID == g.ID }); idx >= 0 {
		m.board.data.Goals[idx] = *cloneBoardGoal(&g)
	} else if m.board.loaded {
		m.board.data.Goals = append(m.board.data.Goals, *cloneBoardGoal(&g))
		m.rebuildBoardItems(nil)
	}
	if run := m.chat.goal.run; run != nil && run.goalID() == g.ID {
		run.boardGoal = cloneBoardGoal(&g)
		if g.Revision > run.boardGoalRev {
			run.boardGoalRev = g.Revision
		}
		if presalesOut != nil {
			po := *presalesOut
			run.result.Presales = &po
		}
		m.syncGoalQuestionFromBoardGoal(run, g, "board_return")
	}
}

// buildPWFormDraftAndDemand 从当前表单构造目标草稿与结构化顾客条件。
// forPreview=true 时允许空白题名使用只读预览占位（不回写输入框），确保空表单也能实时展示单店资料与缺项。
func (m *model) buildPWFormDraftAndDemand(forPreview bool) (uiprotocol.GoalStartDraft, *uiprotocol.PresalesDemandArgs, string) {
	pw := &m.presalesWF
	target := pw.currentTarget()

	var draft uiprotocol.GoalStartDraft
	if target.kind == pwTargetExistingGoal {
		if g, ok := findVal(pw.goals, func(it uiprotocol.BoardGoal) bool { return it.ID == target.goalID }); ok {
			draft = uiprotocol.GoalStartDraft{
				Title:       strings.TrimSpace(g.Title),
				Objective:   strings.TrimSpace(g.Objective),
				Constraints: append([]string(nil), g.Constraints...),
				Acceptance:  append([]string(nil), g.Acceptance...),
			}
		}
	}
	if draft.Title == "" && draft.Objective == "" {
		draft = uiprotocol.GoalStartDraft{
			Title:      pw.fieldVal(pwFieldGoalTitle),
			Objective:  pw.fieldVal(pwFieldObjective),
			Acceptance: splitBoardList(pw.fieldVal(pwFieldAcceptance)),
		}
	}
	if !forPreview {
		if target.kind == pwTargetNewTopic && pw.fieldVal(pwFieldTopicTitle) == "" {
			return draft, nil, "新建议题时议题标题不能为空（或将“目标归属”切换为已有议题/已有目标）。"
		}
		if draft.Title == "" {
			return draft, nil, "目标标题不能为空。"
		}
		if draft.Objective == "" {
			return draft, nil, "顾客原话/目标说明不能为空。"
		}
	} else if draft.Title == "" && draft.Objective == "" {
		draft = uiprotocol.GoalStartDraft{
			Title:     "售前草稿条件预览",
			Objective: "按当前授权单店资料核实顾客条件与缺项",
		}
	}

	if pw.interpretObjective {
		if !forPreview && (len(draft.Objective) == 0 || len(draft.Objective) > 4096) {
			return draft, nil, "请录入有效的合成顾客原话（最多 4096 字节）。"
		}
		on := true
		demand := &uiprotocol.PresalesDemandArgs{InterpretObjective: &on}
		if !forPreview && pw.preview != nil && pw.preview.PresalesMaterials != nil {
			demand.ExpectedSourceRevision = strings.TrimSpace(pw.preview.PresalesMaterials.Revision)
			demand.ExpectedSourceDigest = strings.TrimSpace(pw.preview.PresalesMaterials.SourceDigest)
		}
		return draft, demand, ""
	}

	limit := 0
	if rawLimit := pw.fieldVal(pwFieldLimit); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 || n > 10 {
			if !forPreview {
				return draft, nil, "推荐款数须为正整数（如 1 或 2，最终最多推荐 2 款且不凑数）。"
			}
		} else {
			limit = n
		}
	}

	fit, fitError := readPWFit(pw.fields, pwFieldFitStyle)
	if fitError != "" {
		return draft, nil, fitError
	}
	demand := &uiprotocol.PresalesDemandArgs{
		Fit:            fit,
		RequestedStore: pw.fieldVal(pwFieldRequestedStore),
		Currency:       strings.ToUpper(pw.fieldVal(pwFieldCurrency)),
		BudgetText:     pw.fieldVal(pwFieldBudget),
		Limit:          limit,
		Occasion:       pw.fieldVal(pwFieldOccasion),
		Preferences:    splitBoardList(pw.fieldVal(pwFieldPreferences)),
		Constraints:    splitBoardList(pw.fieldVal(pwFieldConstraints)),
		AskPreferences: pw.askMode == 1 || pw.askMode == 3,
		AskConstraints: pw.askMode == 2 || pw.askMode == 3,
	}
	if target.kind == pwTargetExistingGoal {
		off := false
		demand.InterpretObjective = &off
	}
	if !forPreview && pw.preview != nil && pw.preview.PresalesMaterials != nil && pw.preview.PresalesMaterials.FormalImported {
		if rev := strings.TrimSpace(pw.preview.PresalesMaterials.Revision); rev != "" {
			demand.ExpectedSourceRevision = rev
		}
		if dig := strings.TrimSpace(pw.preview.PresalesMaterials.SourceDigest); dig != "" {
			demand.ExpectedSourceDigest = dig
		}
	}
	return draft, demand, ""
}

// startPWPreview 执行严格只读的 ui.goals.preview：核查单店资料状态、缺口与顾客条件缺项，不创建任何对象。
func (m *model) startPWPreview(openConfirmAfter bool) tea.Cmd {
	return m.startPWPreviewWithMode(openConfirmAfter, false)
}

func (m *model) startPWSilentPreview() tea.Cmd {
	pw := &m.presalesWF
	if pw.backendChanged || pw.starting || pw.applying || pw.previewLoading {
		return nil
	}
	if pw.screen == pwScreenConfirm && pw.startForReopen && pw.goal != nil {
		return m.startPWPreviewForReopenedGoalWithMode(*pw.goal, false, true)
	}
	return m.startPWPreviewWithMode(false, true)
}

func (m *model) startPWPreviewWithMode(openConfirmAfter, silent bool) tea.Cmd {
	pw := &m.presalesWF
	draft, demand, errMsg := m.buildPWFormDraftAndDemand(!openConfirmAfter)
	if errMsg != "" {
		if !silent {
			pw.notice = errMsg
		}
		return nil
	}
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	pw.previewLoading = true
	if !silent {
		pw.previewErr = ""
		pw.openConfirmNext = openConfirmAfter
		if openConfirmAfter {
			pw.notice = "正在只读核实单店资料与顾客条件，随后进入任务确认页…"
		}
	}
	goalID := strings.TrimSpace(pw.goalID)
	args := uiprotocol.GoalsPreviewArgs{
		ExpectedBackendInstanceID: expectedInst,
		Draft:                     draft,
		Presales:                  demand,
	}
	return startPWSlotCall(&pw.previewCancel, &pw.previewGen, callTimeout, client,
		func(ctx context.Context) (uiprotocol.GoalsPreviewOut, error) {
			if pwc, ok := client.(presalesWorkflowClient); ok {
				return pwc.GoalsPreview(ctx, args)
			}
			var out uiprotocol.GoalsPreviewOut
			err := client.Call(ctx, uiprotocol.FuncGoalsPreview, args, &out)
			return out, err
		},
		func(gen int, out uiprotocol.GoalsPreviewOut, err error) tea.Msg {
			return pwPreviewMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				goalID: goalID, openConfirm: openConfirmAfter, silent: silent, out: out, err: err,
			}
		})
}

func (m *model) startPWPreviewForReopenedGoal(g uiprotocol.BoardGoal, openConfirmAfter bool) tea.Cmd {
	return m.startPWPreviewForReopenedGoalWithMode(g, openConfirmAfter, false)
}

func (m *model) startPWPreviewForReopenedGoalWithMode(g uiprotocol.BoardGoal, openConfirmAfter, silent bool) tea.Cmd {
	pw := &m.presalesWF
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	pw.previewLoading = true
	if !silent {
		pw.previewErr = ""
		pw.openConfirmNext = openConfirmAfter
	}
	goalID := strings.TrimSpace(g.ID)
	args := uiprotocol.GoalsPreviewArgs{
		ExpectedBackendInstanceID: expectedInst,
		Draft: uiprotocol.GoalStartDraft{
			Title:       strings.TrimSpace(g.Title),
			Objective:   strings.TrimSpace(g.Objective),
			Constraints: append([]string(nil), g.Constraints...),
			Acceptance:  append([]string(nil), g.Acceptance...),
		},
		Presales: demandArgsFromOut(g.PresalesDemand),
	}
	return startPWSlotCall(&pw.previewCancel, &pw.previewGen, callTimeout, client,
		func(ctx context.Context) (uiprotocol.GoalsPreviewOut, error) {
			if pwc, ok := client.(presalesWorkflowClient); ok {
				return pwc.GoalsPreview(ctx, args)
			}
			var out uiprotocol.GoalsPreviewOut
			err := client.Call(ctx, uiprotocol.FuncGoalsPreview, args, &out)
			return out, err
		},
		func(gen int, out uiprotocol.GoalsPreviewOut, err error) tea.Msg {
			return pwPreviewMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				goalID: goalID, openConfirm: openConfirmAfter, silent: silent, out: out, err: err,
			}
		})
}

func (m *model) applyPWPreviewMsg(msg pwPreviewMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	if msg.gen != pw.previewGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	pw.previewLoading = false
	pw.previewCancel = nil
	// 本轮只读刷新无论结果如何，都只消费一次已保留的确认意图；绝不在失败或变化后自动重试或补发。
	pending := pw.pendingConfirm
	pw.pendingConfirm = nil
	if msg.silent && m.mode != modePresalesWorkflow {
		return m, nil
	}
	if msg.goalID != "" && msg.goalID != strings.TrimSpace(pw.goalID) {
		if pending != nil {
			pw.notice = "目标绑定已变化，已丢弃本次保留的确认（未发起）；请核对后重新按 y 确认。"
		}
		return m, m.schedulePWPoll()
	}
	openConfirm := !msg.silent && msg.openConfirm && pw.openConfirmNext
	if !msg.silent {
		pw.openConfirmNext = false
	}

	if msg.err != nil {
		if backendChanged(msg.err) {
			reason := "后台实例已变化（可能已重启），已中止预览且禁止沿旧实例发起；请重新连接核对。"
			if pending != nil {
				reason += " 本次保留的确认意图已丢弃，请重新连接后重新确认。"
			}
			m.markPWBackendChanged(reason)
			return m, nil
		}
		if pending != nil {
			pw.previewErr = SafeText(msg.err.Error())
			pw.notice = "只读核验失败，已丢弃本次保留的确认（未发起）：" + pw.previewErr + "；请按 Ctrl+R 重新核实后再按 y 确认。"
			return m, m.schedulePWPoll()
		}
		if msg.silent {
			pw.pollErr = SafeText(msg.err.Error())
			return m, m.schedulePWPoll()
		}
		pw.previewErr = SafeText(msg.err.Error())
		pw.notice = "只读预览未通过：" + pw.previewErr + "（未创建任何议题或目标，表单输入已保留）"
		return m, m.schedulePWPoll()
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		if pending != nil {
			reason += " 本次保留的确认意图已丢弃，请重新确认。"
		}
		m.markPWBackendChanged(reason)
		return m, nil
	}

	prevUsable := pw.preview != nil && pw.preview.PresalesMaterials != nil && pw.preview.PresalesMaterials.FormalImported
	out := msg.out
	pw.preview = &out
	pw.previewErr = ""
	pw.pollErr = ""
	if !msg.silent {
		pw.previewDirty = false
	}
	if msg.silent && prevUsable && out.PresalesMaterials != nil && !out.PresalesMaterials.FormalImported && !out.PresalesMaterials.Synthetic {
		pw.markCachedMaterialsInvalid("access_denied")
		pw.notice = "已自动同步：当前正式单店资料授权已撤销或不可用，已禁止沿用与发起（未发输入、焦点与滚动位置已保留）。"
	}
	if pending != nil {
		// 只读刷新完成：只有当前快照与保留意图完全一致才提交这一次；任何变化/失效/离开确认页都丢弃并明确要求重新确认。
		if pw.screen != pwScreenConfirm {
			pw.notice = "已离开确认页，本次保留的确认已丢弃（未发起）；请核对后重新按 y 确认。"
			return m, m.schedulePWPoll()
		}
		if blocked, reason := pw.materialsStartBlocked(); blocked {
			pw.notice = "只读核验未通过，已丢弃本次保留的确认（未发起）：" + reason + "；请处理后重新按 y 确认。"
			return m, m.schedulePWPoll()
		}
		if same, why := pw.pwConfirmIntentMatches(pending); !same {
			pw.notice = "只读核验结果已变化（" + why + "），已丢弃本次保留的确认（未发起）；请核对后重新按 y 确认。"
			return m, m.schedulePWPoll()
		}
		if cmd := m.startPWStart(); cmd != nil {
			return m, cmd
		}
		return m, m.schedulePWPoll()
	}
	if openConfirm {
		if pw.startForReopen && pw.goal != nil {
			pw.prepareConfirmForExistingGoal(*pw.goal)
		} else {
			pw.prepareConfirmFromForm(m)
		}
		return m, m.schedulePWPoll()
	}
	if !msg.silent && pw.screen == pwScreenForm && pw.notice == "" {
		pw.notice = "已更新单店资料与顾客条件只读预览（零查货、未创建目标）。"
	}
	return m, m.schedulePWPoll()
}

func (pw *presalesWorkflowState) prepareConfirmFromForm(m *model) {
	draft, demand, errMsg := m.buildPWFormDraftAndDemand(false)
	if errMsg != "" {
		pw.notice = errMsg
		return
	}
	pw.blurAllInputs()
	pw.startDraft = draft
	pw.startDemand = demand
	pw.startTarget = pw.currentTarget()
	pw.startForReopen = false
	pw.startGoalRev = 0
	pw.startGoal = nil
	if pw.startTarget.kind == pwTargetExistingGoal {
		// 普通发起选择已有客服目标：确认页展示什么目标身份与修订，提交就必须用什么。
		// 展示时目标已不存在/不可用则不进入确认，保留表单与焦点要求重新选择。
		g, ok := pw.pwCurrentStartGoal()
		if !ok {
			pw.screen = pwScreenForm
			pw.focusActiveField()
			pw.notice = "目标归属的已有客服目标已不存在或不可用，未进入确认；请按 Ctrl+R 刷新后重新选择目标归属（表单输入与焦点已保留）。"
			return
		}
		pw.startGoalRev = g.Revision
		pw.startGoal = cloneBoardGoal(&g)
	}
	pw.startConfirmY = 0
	pw.pendingConfirm = nil
	pw.screen = pwScreenConfirm
	if blocked, reason := pw.materialsStartBlocked(); blocked {
		pw.notice = reason
	} else {
		pw.notice = "请核对店铺、团队、目录有效状态、条件、范围、用量与验收条件；按 y/Enter 确认执行，Esc 返回修改。"
	}
}

func (pw *presalesWorkflowState) prepareConfirmForExistingGoal(g uiprotocol.BoardGoal) {
	pw.blurAllInputs()
	pw.startDraft = uiprotocol.GoalStartDraft{
		Title:       strings.TrimSpace(g.Title),
		Objective:   strings.TrimSpace(g.Objective),
		Constraints: append([]string(nil), g.Constraints...),
		Acceptance:  append([]string(nil), g.Acceptance...),
	}
	var demand *uiprotocol.PresalesDemandArgs
	if pw.preview != nil && pw.preview.PresalesMaterials != nil && pw.preview.PresalesMaterials.FormalImported {
		d := demandArgsFromOut(g.PresalesDemand)
		if g.PresalesDemand != nil && g.PresalesDemand.InterpretObjective {
			on := true
			d = &uiprotocol.PresalesDemandArgs{InterpretObjective: &on}
		}
		if d == nil {
			d = &uiprotocol.PresalesDemandArgs{}
		}
		if rev := strings.TrimSpace(pw.preview.PresalesMaterials.Revision); rev != "" {
			d.ExpectedSourceRevision = rev
		}
		if dig := strings.TrimSpace(pw.preview.PresalesMaterials.SourceDigest); dig != "" {
			d.ExpectedSourceDigest = dig
		}
		demand = d
	}
	pw.startDemand = demand
	pw.startTarget = pwTargetOption{
		kind:    pwTargetExistingGoal,
		topicID: g.TopicID,
		goalID:  g.ID,
		label:   fmt.Sprintf("原目标续跑：%s（%s r%d）", clip(SafeText(g.Title), 28), SafeText(g.ID), g.Revision),
	}
	pw.startForReopen = true
	pw.startGoalRev = g.Revision
	pw.startGoal = cloneBoardGoal(&g)
	pw.startConfirmY = 0
	pw.pendingConfirm = nil
	pw.screen = pwScreenConfirm
	if blocked, reason := pw.materialsStartBlocked(); blocked {
		pw.notice = reason
	} else {
		pw.notice = fmt.Sprintf("请核对原目标 %s（r%d）与最新单店资料修订；按 y/Enter 确认执行以生成新版草稿。", SafeText(g.ID), g.Revision)
	}
}

// materialsStartBlocked 判断当前预览是否显示正式单店资料不可用且未显式处于演示模式。
// 严禁静默切入或用演示替换真实门店。
func (pw *presalesWorkflowState) materialsStartBlocked() (bool, string) {
	if pw.backendChanged {
		return true, "后台实例已变化，禁止沿旧实例发起；请重新连接核对。"
	}
	if pw.previewLoading {
		return true, "正在刷新只读预览，请等待核验完成后再确认执行。"
	}
	if pw.previewErr != "" {
		return true, "只读预览未通过，暂不可发起：" + pw.previewErr + "；请按 Ctrl+R 重新核实或按 Esc 返回。"
	}
	if pw.preview == nil {
		return false, ""
	}
	for _, opt := range pw.preview.ManualOptions {
		if opt.SuiteID != uiprotocol.SuiteCustomerServiceID {
			continue
		}
		if opt.Status == uiprotocol.GoalsPreviewNeedsAuthorization || opt.Status == uiprotocol.GoalsPreviewNotOffered {
			return true, "客服套件当前未获授权或不可选用（禁止用演示替换真实），未创建目标：" + SafeText(firstNonEmpty(opt.Reason, opt.StatusLabel))
		}
		if opt.Status == uiprotocol.GoalsPreviewNeedsConfig {
			return true, "当前正式单店资料不可用（未发布/已过期/已撤权），禁止用演示替换真实门店，未创建目标：" + SafeText(firstNonEmpty(opt.Reason, "请先发布授权单店资料"))
		}
	}
	if mat := pw.preview.PresalesMaterials; mat != nil && !mat.FormalImported && !mat.Synthetic {
		gap := ""
		if len(mat.Gaps) > 0 {
			gap = "：" + SafeText(mat.Gaps[0])
		}
		return true, "当前正式单店资料不可用，禁止用演示替换真实门店，未创建目标" + gap
	}
	return false, ""
}

// pwCurrentStartGoal 返回确认页当前绑定的已有目标最新快照（可能被静默看板同步推进）。
// 普通发起路径只信看板列表，且已关闭/暂停目标视同不存在，绝不回退 pw.goal 缓存，
// 避免被删除或取消的目标借旧缓存“复活”后沿旧确认发起。
// 重开路径允许以当前加载的原目标快照为准（从详情页进入时该目标可能不在列表中）。
func (pw *presalesWorkflowState) pwCurrentStartGoal() (uiprotocol.BoardGoal, bool) {
	if pw.startTarget.kind != pwTargetExistingGoal {
		return uiprotocol.BoardGoal{}, false
	}
	id := strings.TrimSpace(pw.startTarget.goalID)
	if g, ok := findVal(pw.goals, func(it uiprotocol.BoardGoal) bool { return it.ID == id }); ok {
		if !pw.startForReopen && isGoalClosedOrPausedStatus(g.Status) {
			return uiprotocol.BoardGoal{}, false
		}
		return g, true
	}
	if pw.startForReopen && pw.goal != nil && strings.TrimSpace(pw.goal.ID) == id {
		return *pw.goal, true
	}
	return uiprotocol.BoardGoal{}, false
}

// pwStartGoalForSubmit 返回确认页展示时绑定的已有目标快照。
// 任何提交（包括无等待直接提交）都必须使用展示值；没有展示快照时拒绝发起，
// 绝不在提交瞬间重新读取看板最新修订或回退缓存。
func (pw *presalesWorkflowState) pwStartGoalForSubmit() (uiprotocol.BoardGoal, bool) {
	if pw.startTarget.kind != pwTargetExistingGoal {
		return uiprotocol.BoardGoal{}, false
	}
	if pw.startGoal == nil || strings.TrimSpace(pw.startGoal.ID) != strings.TrimSpace(pw.startTarget.goalID) {
		return uiprotocol.BoardGoal{}, false
	}
	cp := *pw.startGoal
	return cp, true
}

// pwBindConfirmIntent 把本次明确确认绑定到用户此刻已见的方案与输入。
// 非重开路径按当前表单重建草稿与顾客条件（含已见资料修订/摘要）；重开路径校验目标修订未漂移并沿用已见资料修订。
func (m *model) pwBindConfirmIntent() (*pwConfirmIntent, string) {
	pw := &m.presalesWF
	if pw.startTarget.kind == pwTargetExistingGoal {
		g, ok := pw.pwCurrentStartGoal()
		if !ok {
			if pw.startForReopen {
				return nil, "未找到待启动的已有目标，本次确认未发起；请按 Ctrl+R 刷新后重新确认。"
			}
			return nil, "目标归属的已有客服目标已不存在或不可用，本次确认未发起；请按 Ctrl+R 刷新后重新选择目标归属（表单输入与焦点已保留）。"
		}
		if pw.startGoalRev == 0 {
			return nil, "目标归属修订未绑定，本次确认未发起；请按 Esc 返回后重新进入确认。"
		}
		if g.Revision != pw.startGoalRev {
			return nil, fmt.Sprintf("目标归属的原目标修订已变化（r%d→r%d），本次确认未发起；请按 Esc 返回后重新进入确认。", pw.startGoalRev, g.Revision)
		}
	}
	if pw.startForReopen {
		if pw.startDemand == nil {
			pw.startDemand = &uiprotocol.PresalesDemandArgs{}
		}
		if pw.preview != nil && pw.preview.PresalesMaterials != nil && pw.preview.PresalesMaterials.FormalImported {
			if rev := strings.TrimSpace(pw.preview.PresalesMaterials.Revision); rev != "" {
				pw.startDemand.ExpectedSourceRevision = rev
			}
			if dig := strings.TrimSpace(pw.preview.PresalesMaterials.SourceDigest); dig != "" {
				pw.startDemand.ExpectedSourceDigest = dig
			}
		}
	} else {
		draft, demand, errMsg := m.buildPWFormDraftAndDemand(false)
		if errMsg != "" {
			return nil, errMsg
		}
		pw.startDraft = draft
		pw.startDemand = demand
	}
	it := pw.pwCaptureConfirmIntent()
	if pw.startTarget.kind == pwTargetExistingGoal {
		// 绑定确认页展示的目标修订（而非提交瞬间的看板最新值），
		// 刷新后比对当前修订即可发现漂移并丢弃旧意图。
		it.goalRev = pw.startGoalRev
	}
	return it, ""
}

func (pw *presalesWorkflowState) pwCaptureConfirmIntent() *pwConfirmIntent {
	goalRev := uint64(0)
	if pw.startTarget.kind == pwTargetExistingGoal {
		if g, ok := pw.pwCurrentStartGoal(); ok {
			goalRev = g.Revision
		}
	}
	return &pwConfirmIntent{
		draft:     clonePWGoalStartDraft(pw.startDraft),
		demand:    clonePWDemandArgs(pw.startDemand),
		target:    pw.startTarget,
		forReopen: pw.startForReopen,
		goalRev:   goalRev,
		preview:   capturePWPreviewBinding(pw.preview),
	}
}

// pwConfirmIntentMatches 刷新完成后比对保留意图与当前只读快照；任何变化都返回明确原因。
func (pw *presalesWorkflowState) pwConfirmIntentMatches(it *pwConfirmIntent) (bool, string) {
	if it == nil {
		return true, ""
	}
	cur := pw.pwCaptureConfirmIntent()
	if it.forReopen != cur.forReopen {
		return false, "目标归属类型已变化"
	}
	if it.target.kind == pwTargetExistingGoal {
		if _, ok := pw.pwCurrentStartGoal(); !ok {
			return false, "原目标已不存在或不可用"
		}
	}
	if it.goalRev != cur.goalRev {
		return false, fmt.Sprintf("原目标修订已从 r%d 变为 r%d", it.goalRev, cur.goalRev)
	}
	if !reflect.DeepEqual(it.target, cur.target) {
		return false, "目标归属已变化"
	}
	if !reflect.DeepEqual(it.draft, cur.draft) {
		return false, "目标草稿内容已变化"
	}
	if !reflect.DeepEqual(it.demand, cur.demand) {
		return false, "顾客条件、预算或预期资料修订已变化"
	}
	if !reflect.DeepEqual(it.preview, cur.preview) {
		return false, it.preview.diffReason(cur.preview)
	}
	return true, ""
}

// confirmPWStart 处理确认页的一次明确 y/Enter。
// 只读预览刷新中不丢弃这次输入：绑定当前已见快照并等待；刷新成功且完全一致才提交一次，任何变化/错误即丢弃并提示重新确认。
func (m *model) confirmPWStart() tea.Cmd {
	pw := &m.presalesWF
	if pw.starting || pw.applying {
		pw.notice = "正在向后台提交，请稍候（不会重复发起）。"
		return nil
	}
	if blocked, reason := pw.materialsStartBlocked(); blocked {
		if pw.previewLoading && pw.preview != nil {
			if pw.pendingConfirm != nil {
				pw.notice = "本次确认已保留，正在等待只读预览核验完成；核验一致后才会发起一次（不会重复提交）。"
				return nil
			}
			intent, errMsg := m.pwBindConfirmIntent()
			if errMsg != "" {
				pw.notice = "无法保留本次确认：" + errMsg
				return nil
			}
			pw.pendingConfirm = intent
			pw.notice = "已保留本次明确确认（绑定当前已见的方案/门店/版本/目标/预算/权限）：只读预览刷新中，核验通过且内容一致后才会发起一次；n/Esc 取消并需重新确认。"
			return nil
		}
		pw.pendingConfirm = nil
		pw.notice = reason
		return nil
	}
	intent, errMsg := m.pwBindConfirmIntent()
	if errMsg != "" {
		pw.pendingConfirm = nil
		pw.notice = errMsg
		return nil
	}
	_ = intent
	pw.pendingConfirm = nil
	return m.startPWStart()
}

// startPWBoardSync 严格只读调用 ui.board.get：同步议题列表、用量计数或单个目标最新状态（含后台实时交付复核），绝不重派任何写命令。
func (m *model) startPWBoardSync(goalID string, manual bool) tea.Cmd {
	return m.startPWBoardSyncWithMode(goalID, manual, false)
}

func (m *model) startPWSilentBoardSync(goalID string) tea.Cmd {
	return m.startPWBoardSyncWithMode(goalID, false, true)
}

func (m *model) startPWBoardSyncWithMode(goalID string, manual, silent bool) tea.Cmd {
	pw := &m.presalesWF
	if pw.backendChanged {
		if manual {
			pw.notice = "后台实例已变化，旧实例刷新已禁止；请退出后重新连接核对。"
		}
		return nil
	}
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	if silent {
		pw.pollLoading = true
	} else {
		pw.boardLoading = true
		pw.pollLoading = false
	}
	if manual {
		pw.notice = "正在只读刷新最新状态（不重派原命令、保留输入与绑定状态）…"
	}
	gid := strings.TrimSpace(goalID)
	args := uiprotocol.BoardGetArgs{
		GoalID:        gid,
		IncludeClosed: true,
	}
	return startPWSlotCall(&pw.boardCancel, &pw.boardGen, callTimeout, client,
		func(ctx context.Context) (uiprotocol.BoardOut, error) {
			var out uiprotocol.BoardOut
			err := client.Call(ctx, uiprotocol.FuncBoardGet, args, &out)
			return out, err
		},
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			return pwBoardSyncMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				goalID: gid, manual: manual, silent: silent, out: out, err: err,
			}
		})
}

func (m *model) applyPWBoardSyncMsg(msg pwBoardSyncMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	if msg.gen != pw.boardGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	pw.boardLoading = false
	pw.pollLoading = false
	pw.boardCancel = nil
	if msg.silent && m.mode != modePresalesWorkflow {
		return m, nil
	}
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markPWBackendChanged("后台实例已变化（可能已重启），已撤回旧页面可用态并禁止沿旧实例提交；原输入与绑定信息已保留。")
			return m, nil
		}
		if msg.silent {
			pw.pollErr = SafeText(msg.err.Error())
			return m, m.schedulePWPoll()
		}
		if msg.manual {
			pw.notice = "只读刷新失败：" + SafeText(msg.err.Error()) + "（未重派任何命令，输入与绑定状态已保留）"
		}
		return m, m.schedulePWPoll()
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		m.markPWBackendChanged(reason)
		return m, nil
	}

	pw.pollErr = ""
	pw.boardSummary = msg.out.Summary
	if msg.goalID == "" {
		pw.topics = append([]uiprotocol.BoardTopic(nil), msg.out.Topics...)
		pw.goals = append([]uiprotocol.BoardGoal(nil), msg.out.Goals...)
		pw.rebuildTargetOptions("", "")
		if m.board.loaded || len(m.board.data.Goals) == 0 {
			m.board.loaded = true
			m.board.data = msg.out
			m.rebuildBoardItems(nil)
		}
	} else {
		// 目标隔离：旧目标的迟到同步消息绝不覆盖当前已切换的目标状态。
		if strings.TrimSpace(pw.goalID) != msg.goalID {
			return m, m.schedulePWPoll()
		}
		if g, ok := findVal(msg.out.Goals, func(it uiprotocol.BoardGoal) bool { return it.ID == msg.goalID }); ok {
			// 单调修订保护：滞后修订的迟到消息绝不覆盖当前更新的目标状态。
			if pw.goal != nil && pw.goal.ID == g.ID && g.Revision > 0 && pw.goal.Revision > 0 && g.Revision < pw.goal.Revision {
				return m, m.schedulePWPoll()
			}
			prevWithdrawn := pw.isCurrentDeliveryWithdrawn()
			prevHadQA := pw.qa.active()
			prevQID := pw.qa.question.ID
			prevQRev := pw.qa.question.QuestionRevision
			prevQAFocused := pw.qaFocused

			pw.upsertGoal(g)
			pw.goal = cloneBoardGoal(&g)
			pw.reconcileDeliveryCheckFromGoal(g)
			if pw.lastPresales != nil {
				pw.reconcileLastPresalesFromGoal(g)
			}
			focusQA := prevQAFocused && pw.screen == pwScreenActive
			if !msg.silent {
				focusQA = prevQAFocused || (pw.screen == pwScreenActive && !prevHadQA)
			}
			questionChanged := pw.syncActiveQuestionFromGoal(g, focusQA, msg.silent)
			if pw.screen == pwScreenActive && (questionChanged || !msg.silent) {
				pw.focusActiveField()
			}
			m.syncPWGoalToBoardAndChat(g, pw.lastPresales)

			nowWithdrawn := pw.isCurrentDeliveryWithdrawn()
			if !msg.silent && pw.uncertainCmdID != "" {
				pw.uncertainCmdID = ""
				pw.uncertainAction = ""
				pw.notice = fmt.Sprintf("已只读核对目标 %s（r%d），未重复派发命令；状态已更新。", SafeText(g.ID), g.Revision)
				return m, m.schedulePWPoll()
			}
			if !prevWithdrawn && nowWithdrawn {
				dc := pwEffectiveDeliveryCheck(pw, pwLatestDelivery(pw))
				reasonCode, reasonText := pwWithdrawnReasonInfo(pwLatestDelivery(pw), dc)
				pw.notice = fmt.Sprintf("已自动同步：草稿已撤回（%s），旧正文与举证已隐藏且不可沿用或评分；未代答、未重派。", pwReasonDisplay(reasonCode, reasonText))
				return m, m.schedulePWPoll()
			}
			if msg.silent {
				switch {
				case pw.screen == pwScreenReopenConfirm && pw.reopenConfirmArgs != nil && g.Revision != pw.reopenConfirmArgs.ExpectedRevision:
					pw.notice = fmt.Sprintf("已自动同步：目标修订已由 r%d 更新为 r%d，旧确认已失效；按 Esc 返回重开表单核对（输入已保留）。",
						pw.reopenConfirmArgs.ExpectedRevision, g.Revision)
				case prevHadQA && !pw.qa.active():
					pw.notice = fmt.Sprintf("已自动同步：目标 %s（r%d）的待答问题已由另一端处理，未重派；已保留草稿与滚动位置。",
						SafeText(g.ID), g.Revision)
				case pw.qa.active() && (pw.qa.question.ID != prevQID || pw.qa.question.QuestionRevision != prevQRev):
					pw.notice = fmt.Sprintf("已自动同步：目标 %s（r%d）待答问题已更新，未代答、未重派。", SafeText(g.ID), g.Revision)
				}
				return m, m.schedulePWPoll()
			}
			if nowWithdrawn {
				dc := pwEffectiveDeliveryCheck(pw, pwLatestDelivery(pw))
				reasonCode, reasonText := pwWithdrawnReasonInfo(pwLatestDelivery(pw), dc)
				pw.notice = fmt.Sprintf("实时复核发现草稿已撤回（%s），旧正文与举证已隐藏且不可沿用；可按 r 原目标重开。", pwReasonDisplay(reasonCode, reasonText))
				return m, m.schedulePWPoll()
			}
		}
	}
	if msg.manual {
		pw.notice = fmt.Sprintf("已只读刷新（不重派命令，保留输入与绑定状态；本地统计 持有 %d 套 / 成功 %d 次）。",
			pw.boardSummary.HeldSuites, pw.boardSummary.SuccessfulCalls)
	}
	return m, m.schedulePWPoll()
}

func (pw *presalesWorkflowState) upsertGoal(g uiprotocol.BoardGoal) {
	cp := *cloneBoardGoal(&g)
	if idx := slices.IndexFunc(pw.goals, func(it uiprotocol.BoardGoal) bool { return it.ID == cp.ID }); idx >= 0 {
		pw.goals[idx] = cp
	} else {
		pw.goals = append(pw.goals, cp)
	}
}

func (pw *presalesWorkflowState) reconcileLastPresalesFromGoal(g uiprotocol.BoardGoal) {
	if pw.lastPresales == nil {
		return
	}
	if g.PendingQuestion != nil {
		pq := cloneBoardQuestion(g.PendingQuestion)
		pw.lastPresales.PendingQuestion = &pq
	} else {
		pw.lastPresales.PendingQuestion = nil
	}
	if g.PresalesDemand != nil {
		d := *g.PresalesDemand
		pw.lastPresales.Demand = &d
	}
	if g.PresalesCheck != nil {
		dc := *g.PresalesCheck
		pw.lastPresales.DeliveryCheck = &dc
		if !dc.Valid || dc.Withdrawn {
			pw.lastPresales.ReviewRequired = false
		}
	} else if pw.deliveryCheck != nil {
		dc := *pw.deliveryCheck
		pw.lastPresales.DeliveryCheck = &dc
		if !dc.Valid || dc.Withdrawn {
			pw.lastPresales.ReviewRequired = false
		}
	}
	if latest := pwLatestPresalesDeliveryFromGoal(g); latest != nil {
		pw.lastPresales.Delivery = cloneBoardDeliveryPtr(latest)
		if latest.Status == "withdrawn" || latest.Status == "superseded" {
			pw.lastPresales.ReviewRequired = false
		}
	}
}

// startPWStart 仅在用户在明确发起确认页（pwScreenConfirm）主动确认后调用 ui.goals.start。
func (m *model) startPWStart() tea.Cmd {
	pw := &m.presalesWF
	if pw.starting || pw.applying {
		pw.notice = "正在向后台提交，请稍候（不会重复发起）。"
		return nil
	}
	if blocked, reason := pw.materialsStartBlocked(); blocked {
		pw.notice = reason
		return nil
	}
	cmdID := newCommandID()
	if cmdID == "" {
		pw.notice = "无法生成命令标识，未发起；请稍后重试。"
		return nil
	}
	m.cancelPWPendingReadsForWrite()
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	args := uiprotocol.GoalsStartArgs{
		CommandID:                 cmdID,
		ExpectedBackendInstanceID: expectedInst,
		ExpectedWorkspaceID:       expectedWS,
		Confirmed:                 true,
		Draft:                     pw.startDraft,
		SuiteID:                   uiprotocol.SuiteCustomerServiceID,
		SuiteRevision:             uiprotocol.SuiteCustomerServiceRev,
		Presales:                  pw.startDemand,
	}
	switch pw.startTarget.kind {
	case pwTargetNewTopic:
		args.TopicTitle = pw.fieldVal(pwFieldTopicTitle)
	case pwTargetExistingTopic:
		args.TopicID = pw.startTarget.topicID
	case pwTargetExistingGoal:
		// 提交只使用确认页展示时绑定的目标快照（身份与修订），绝不重新读取看板最新值。
		g, ok := pw.pwStartGoalForSubmit()
		if !ok {
			pw.notice = "未找到确认页展示的已有目标，本次未发起；请按 Ctrl+R 刷新后重新确认。"
			return nil
		}
		if pw.startGoalRev != 0 && g.Revision != pw.startGoalRev {
			pw.notice = fmt.Sprintf("目标归属的原目标修订已变化（r%d→r%d），本次未发起；请按 Esc 返回后重新进入确认。", pw.startGoalRev, g.Revision)
			return nil
		}
		args.TopicID = g.TopicID
		args.GoalID = g.ID
		args.ExpectedGoalRevision = g.Revision
		args.Draft = uiprotocol.GoalStartDraft{
			Title:       strings.TrimSpace(g.Title),
			Objective:   strings.TrimSpace(g.Objective),
			Constraints: append([]string(nil), g.Constraints...),
			Acceptance:  append([]string(nil), g.Acceptance...),
		}
	}

	pw.starting = true
	pw.pendingConfirm = nil
	pw.uncertainCmdID = ""
	pw.uncertainAction = ""
	pw.notice = "已明确确认，正在发起客服售前草稿目标（禁止自动外发）…"
	return startPWSlotCall(&pw.startCancel, &pw.startGen, goalStartTimeout, client,
		func(ctx context.Context) (uiprotocol.GoalsStartOut, error) {
			if pwc, ok := client.(presalesWorkflowClient); ok {
				return pwc.GoalsStart(ctx, args)
			}
			var out uiprotocol.GoalsStartOut
			err := client.Call(ctx, uiprotocol.FuncGoalsStart, args, &out)
			return out, err
		},
		func(gen int, out uiprotocol.GoalsStartOut, err error) tea.Msg {
			return pwStartMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				commandID: cmdID, out: out, err: err,
			}
		})
}

func (m *model) applyPWStartMsg(msg pwStartMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	if msg.gen != pw.startGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	pw.starting = false
	pw.startCancel = nil
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markPWBackendChanged("后台实例已变化（可能已重启），未重发命令；表单输入已保留，请重新连接核对。")
			return m, nil
		}
		code, _, hasCode := uiErrCode(msg.err)
		if hasCode && (code == uiprotocol.CodeAccessDenied || code == uiprotocol.CodeInvalidArgument ||
			code == uiprotocol.CodeDependencyUnavailable || code == uiprotocol.CodeInvalidState ||
			code == uiprotocol.CodeRevisionMismatch || code == uiprotocol.CodeConflict) {
			pw.notice = "未发起目标（已安全拒绝，输入已保留）：" + SafeText(msg.err.Error())
			return m, m.schedulePWPoll()
		}
		pw.uncertainCmdID = msg.commandID
		pw.uncertainAction = "发起目标"
		pw.notice = fmt.Sprintf("发起结果未确认（操作 %s，未自动重发）：%s；请按 Ctrl+R 只读核对看板。", SafeText(msg.commandID), SafeText(msg.err.Error()))
		return m, m.schedulePWPoll()
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		m.markPWBackendChanged(reason)
		return m, nil
	}

	// 启动成功：立即绑定该原目标进入 pwScreenActive，并同步完整目标投影（保留主对话普通草稿 m.chat.input）。
	g := boardGoalFromStartReceipt(msg.out)
	if g.Title == "" {
		g.Title = pw.startDraft.Title
	}
	if g.Objective == "" {
		g.Objective = pw.startDraft.Objective
	}
	if len(g.Acceptance) == 0 {
		g.Acceptance = append([]string(nil), pw.startDraft.Acceptance...)
	}
	pw.upsertGoal(g)
	pw.mountActiveGoal(g, msg.out.Presales, true)
	pw.startForReopen = false
	pw.activeScroll = 0
	pw.focusActiveField()
	if pw.returnMode == modeChat && (m.chat.goal.run == nil || isPresalesGoalRun(m.chat.goal.run)) {
		bindClient, bindCaps, _, _, _ := m.boardBackend()
		_ = m.BindChatGoalQuestionFromStartReceipt(ChatGoalQuestionBinding{
			Client: bindClient,
			Caps:   bindCaps,
			Result: msg.out,
			Goal:   cloneBoardGoal(&g),
		})
	}
	m.syncPWGoalToBoardAndChat(g, msg.out.Presales)

	if msg.out.Presales != nil {
		switch msg.out.Presales.Status {
		case uiprotocol.GoalsStartPresalesStatusAskUser:
			pw.notice = fmt.Sprintf("目标 %s（r%d）缺少必要条件，请就地答复并原地续跑（主对话草稿已保留）。", SafeText(g.ID), g.Revision)
		case uiprotocol.GoalsStartPresalesStatusDraft:
			pw.notice = fmt.Sprintf("已生成待人工复核草稿（目标 %s r%d，未外发、禁止自动外发）；可核对依据并评分或重开。", SafeText(g.ID), g.Revision)
		case uiprotocol.GoalsStartPresalesStatusNoMatch:
			pw.notice = fmt.Sprintf("无合资格匹配商品（绝不凑数，目标 %s r%d）；可按 r 原目标重开调整条件。", SafeText(g.ID), g.Revision)
		case uiprotocol.GoalsStartPresalesStatusNeedsMaterials:
			pw.notice = fmt.Sprintf("需重新核实单店资料（%s，目标 %s r%d）；可刷新预览或按 r 原目标重开。", pwReasonLabel(msg.out.Presales.Reason), SafeText(g.ID), g.Revision)
		default:
			pw.notice = firstNonEmpty(sanitizePresalesDisplayText(msg.out.Presales.Summary), "客服目标已更新。")
		}
	}
	return m, tea.Batch(textinput.Blink, m.startPWBoardSync(g.ID, false))
}

// startPWActiveRefresh 进入已绑定目标页时做只读刷新；若存在活跃待审草稿同时触发实时 verify_delivery 复核。
func (m *model) startPWActiveRefresh(g uiprotocol.BoardGoal, autoVerify bool) tea.Cmd {
	cmds := []tea.Cmd{textinput.Blink, m.startPWBoardSync(g.ID, false)}
	if autoVerify && hasActivePresalesDraft(g) {
		if vCmd := m.startPWVerifyDelivery(g.ID, "", true); vCmd != nil {
			cmds = append(cmds, vCmd)
		}
	}
	return tea.Batch(cmds...)
}

func hasActivePresalesDraft(g uiprotocol.BoardGoal) bool {
	for i := len(g.Deliveries) - 1; i >= 0; i-- {
		d := g.Deliveries[i]
		if d.Kind == "presales_draft" && (d.Status == "ready" || d.Status == "draft") {
			return true
		}
	}
	return false
}

// startPWVerifyDelivery 调用 ui.board.apply(verify_delivery) 实时复核待审草稿的价格、库存、修订、时效、店铺与授权。
func (m *model) startPWVerifyDelivery(goalID, deliveryID string, auto bool) tea.Cmd {
	pw := &m.presalesWF
	if strings.TrimSpace(goalID) == "" || pw.backendChanged {
		return nil
	}
	cmdID := newCommandID()
	if cmdID == "" {
		if !auto {
			pw.notice = "无法生成复核命令标识，请稍后重试。"
		}
		return nil
	}
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	pw.verifying = true
	if !auto {
		pw.notice = "正在实时复核待审草稿（价格、库存、修订、时效、单店范围与授权）…"
	}
	args := uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: expectedInst,
		CommandID:                 cmdID,
		Action:                    uiprotocol.BoardActionVerifyDelivery,
		GoalID:                    goalID,
		DeliveryID:                strings.TrimSpace(deliveryID),
	}
	return startPWSlotCall(&pw.verifyCancel, &pw.verifyGen, callTimeout, client,
		func(ctx context.Context) (uiprotocol.BoardOut, error) {
			if pwc, ok := client.(presalesWorkflowClient); ok {
				return pwc.PresalesVerifyDelivery(ctx, args)
			}
			var out uiprotocol.BoardOut
			err := client.Call(ctx, uiprotocol.FuncBoardApply, args, &out)
			return out, err
		},
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			return pwApplyMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				commandID: cmdID, action: uiprotocol.BoardActionVerifyDelivery, goalID: goalID,
				isVerify: true, autoVerify: auto, out: out, err: err,
			}
		})
}

func (m *model) startPWApply(args uiprotocol.BoardApplyArgs, questionKind string, isCancel bool, pendingNotice string) tea.Cmd {
	pw := &m.presalesWF
	if pw.backendChanged {
		pw.notice = "后台实例已变化，禁止沿旧实例提交；原输入与绑定状态已保留，请重新连接核对。"
		return nil
	}
	if pw.applying || pw.starting {
		pw.notice = "已有操作正在提交，请等待后台回执（绝不重复派发）。"
		return nil
	}
	cmdID := newCommandID()
	if cmdID == "" {
		pw.notice = "无法生成命令标识，未提交；请稍后重试。"
		return nil
	}
	m.cancelPWPendingReadsForWrite()
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	args.CommandID = cmdID
	args.ExpectedBackendInstanceID = expectedInst

	pw.applying = true
	pw.applyAction = args.Action
	pw.uncertainCmdID = ""
	pw.uncertainAction = ""
	pw.notice = pendingNotice
	goalID := args.GoalID
	qID := args.QuestionID
	action := args.Action
	return startPWSlotCall(&pw.applyCancel, &pw.applyGen, callTimeout, client,
		func(ctx context.Context) (uiprotocol.BoardOut, error) {
			if pwc, ok := client.(presalesWorkflowClient); ok {
				switch {
				case action == uiprotocol.BoardActionAnswerQuestion && args.ContinuePresales:
					return pwc.PresalesAnswerAndContinue(ctx, args)
				case action == uiprotocol.BoardActionReopenGoal:
					return pwc.PresalesReopen(ctx, args)
				case action == uiprotocol.BoardActionVerifyDelivery:
					return pwc.PresalesVerifyDelivery(ctx, args)
				}
			}
			var out uiprotocol.BoardOut
			err := client.Call(ctx, uiprotocol.FuncBoardApply, args, &out)
			return out, err
		},
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			return pwApplyMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				commandID: cmdID, action: action, goalID: goalID, questionID: qID,
				questionKind: questionKind, isCancel: isCancel, out: out, err: err,
			}
		})
}

func (m *model) applyPWApplyMsg(msg pwApplyMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	if msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	if msg.isVerify {
		if msg.gen != pw.verifyGen {
			return m, nil
		}
		pw.verifying = false
		pw.verifyCancel = nil
	} else {
		if msg.gen != pw.applyGen {
			return m, nil
		}
		pw.applying = false
		pw.applyCancel = nil
		pw.applyAction = ""
	}

	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markPWBackendChanged("后台实例已变化（可能已重启），已撤回旧页面可用态且未重派命令；输入与绑定状态已保留。")
			return m, nil
		}
		code, _, hasCode := uiErrCode(msg.err)
		if msg.isVerify {
			if msg.autoVerify && hasCode && code == uiprotocol.CodeNotFound {
				return m, m.schedulePWPoll()
			}
			pw.notice = "实时复核返回：" + SafeText(msg.err.Error())
			return m, m.schedulePWPoll()
		}
		if hasCode && code == uiprotocol.CodeInvalidArgument {
			// 非法预算或非法参数：保留当前问题与用户输入，允许原地修改重试。
			pw.notice = "输入未通过校验（原问题与输入已保留，请修改后重试）：" + SafeText(msg.err.Error())
			if msg.questionID == pw.qa.question.ID && pw.qa.question.Kind == "text" &&
				pw.goal != nil && pw.goal.PresalesDemand != nil && pw.goal.PresalesDemand.Fit != nil {
				pw.notice = "请按当前问题修改答复：" + SafeText(pw.qa.question.Prompt)
			}
			pw.focusActiveField()
			return m, m.schedulePWPoll()
		}
		if hasCode && (code == uiprotocol.CodeRevisionMismatch || code == uiprotocol.CodeConflict ||
			code == uiprotocol.CodeInvalidState || code == uiprotocol.CodeNotFound) {
			// 跨端竞争、草稿变价已撤回或问题已被另一端消费：绝不重派，仅做只读刷新并保留草稿与绑定。
			pw.notice = fmt.Sprintf("旧答复/旧修订已被安全拒绝（%s），未重派；正在只读同步最新状态并保留草稿与绑定…", SafeText(msg.err.Error()))
			return m, m.startPWBoardSync(msg.goalID, false)
		}
		if hasCode && code == uiprotocol.CodeAccessDenied {
			pw.notice = "操作被安全拒绝（未修改目标，输入已保留）：" + SafeText(msg.err.Error())
			return m, m.schedulePWPoll()
		}
		pw.uncertainCmdID = msg.commandID
		pw.uncertainAction = boardActionLabel(msg.action)
		pw.notice = fmt.Sprintf("%s结果未确认（操作 %s，未自动重发）：%s；请按 Ctrl+R 只读核对。",
			boardActionLabel(msg.action), SafeText(msg.commandID), SafeText(msg.err.Error()))
		return m, m.schedulePWPoll()
	}

	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		m.markPWBackendChanged(reason)
		return m, nil
	}

	// 目标隔离：如果已经切换到其他目标或离开该目标，旧目标的迟到复核/写回执不得覆盖当前视图。
	if msg.goalID != "" && strings.TrimSpace(pw.goalID) != msg.goalID {
		return m, m.schedulePWPoll()
	}

	pw.boardSummary = msg.out.Summary
	if len(msg.out.Topics) > 0 {
		pw.topics = append([]uiprotocol.BoardTopic(nil), msg.out.Topics...)
	}
	if len(msg.out.Goals) > 0 {
		pw.goals = append([]uiprotocol.BoardGoal(nil), msg.out.Goals...)
	}

	g, found := findVal(msg.out.Goals, func(it uiprotocol.BoardGoal) bool { return it.ID == msg.goalID })
	if !found && pw.goal != nil && pw.goal.ID == msg.goalID {
		g = *pw.goal
		found = true
	}

	if msg.isVerify {
		if found {
			// 单调修订保护：滞后修订的迟到复核回执不得覆盖更新状态。
			if pw.goal != nil && pw.goal.ID == g.ID && g.Revision > 0 && pw.goal.Revision > 0 && g.Revision < pw.goal.Revision {
				return m, m.schedulePWPoll()
			}
			pw.goal = cloneBoardGoal(&g)
			if msg.out.DeliveryCheck != nil {
				dc := *msg.out.DeliveryCheck
				pw.deliveryCheck = &dc
			}
			pw.reconcileDeliveryCheckFromGoal(g)
			pw.reconcileLastPresalesFromGoal(g)
			questionChanged := pw.syncActiveQuestionFromGoal(g, pw.qaFocused, true)
			if pw.screen == pwScreenActive && questionChanged {
				pw.focusActiveField()
			}
			m.syncPWGoalToBoardAndChat(g, pw.lastPresales)
		} else if msg.out.DeliveryCheck != nil {
			dc := *msg.out.DeliveryCheck
			pw.deliveryCheck = &dc
		}
		if dc := pwEffectiveDeliveryCheck(pw, pwLatestDelivery(pw)); dc != nil {
			if dc.Valid && !dc.Withdrawn {
				if !msg.autoVerify {
					pw.notice = fmt.Sprintf("实时复核通过（草稿 v%d 有效，修订 v%s，待人工复核、未外发）。", dc.DeliveryVersion, SafeText(dc.CurrentRevision))
				}
			} else {
				pw.notice = fmt.Sprintf("实时复核未通过，草稿已撤回（%s）：%s；旧正文与举证已隐藏，不可沿用或评分，按 r 可原目标重开。",
					pwReasonLabel(dc.Reason), sanitizePresalesDisplayText(firstNonEmpty(dc.Summary, "商品事实、修订或授权已失效")))
			}
		}
		return m, m.schedulePWPoll()
	}

	if msg.out.DeliveryCheck != nil {
		dc := *msg.out.DeliveryCheck
		pw.deliveryCheck = &dc
	}

	switch msg.action {
	case uiprotocol.BoardActionAnswerQuestion:
		if found {
			pw.mountActiveGoal(g, msg.out.Presales, true)
			m.syncPWGoalToBoardAndChat(g, msg.out.Presales)
		}
		pw.focusActiveField()
		switch {
		case msg.questionKind == "score":
			pw.notice = "已记录草稿评分（仅评价草稿帮助度，绝不触发发送或重跑）；可按 r 原目标重开或 v 实时复核。"
		case msg.out.Presales != nil && msg.out.Presales.Status == uiprotocol.GoalsStartPresalesStatusAskUser:
			pw.notice = fmt.Sprintf("已原地续跑原目标 %s（r%d），请继续答复下一项待确认条件。", SafeText(g.ID), g.Revision)
		case msg.out.Presales != nil && msg.out.Presales.Status == uiprotocol.GoalsStartPresalesStatusDraft:
			pw.notice = fmt.Sprintf("原目标 %s（r%d）已生成待人工复核草稿（未外发、禁止自动外发）；可审阅来源依据并评分。", SafeText(g.ID), g.Revision)
		case msg.out.Presales != nil && msg.out.Presales.Status == uiprotocol.GoalsStartPresalesStatusNoMatch:
			pw.notice = fmt.Sprintf("原目标 %s（r%d）无合资格匹配商品（不凑数）；按 r 可重开调整条件。", SafeText(g.ID), g.Revision)
		case msg.out.Presales != nil && msg.out.Presales.Status == uiprotocol.GoalsStartPresalesStatusNeedsMaterials:
			pw.notice = fmt.Sprintf("原目标 %s（r%d）需重新核实单店资料（%s）；可按 r 重开。", SafeText(g.ID), g.Revision, pwReasonLabel(msg.out.Presales.Reason))
		default:
			pw.notice = "已提交答复并在原目标更新状态（未外发）。"
		}
		return m, batchPWCmds(textinput.Blink, m.schedulePWPoll())

	case uiprotocol.BoardActionCancelQuestion:
		if found {
			pw.mountActiveGoal(g, nil, false)
			m.syncPWGoalToBoardAndChat(g, nil)
		}
		pw.focusActiveField()
		pw.notice = "已取消当前待答问题（未重跑、未外发，主对话草稿已保留）；可按 w 重新发起或 r 原目标重开。"
		return m, m.schedulePWPoll()

	case uiprotocol.BoardActionReopenGoal:
		pw.reopenConfirmArgs = nil
		pw.reopenConfirmBinding = nil
		pw.reopenConfirmLines = nil
		if found {
			pw.lastPresales = nil
			pw.mountActiveGoal(g, nil, false)
			m.syncPWGoalToBoardAndChat(g, nil)
		}
		pw.screen = pwScreenActive
		pw.activeScroll = 0
		pw.notice = fmt.Sprintf("已在原目标 %s（r%d）重开，保留全部历史交付、依据与评分；按 w 核对最新资料后确认执行以生成新版草稿。", SafeText(g.ID), g.Revision)
		return m, batchPWCmds(m.startPWPreviewForReopenedGoal(g, false), m.schedulePWPoll())
	}
	return m, m.schedulePWPoll()
}

func (m *model) markPWBackendChanged(reason string) {
	pw := &m.presalesWF
	m.stopPWPoll()
	if pw.pendingConfirm != nil {
		pw.pendingConfirm = nil
		reason = strings.TrimSpace(reason + " 本次保留的确认意图已丢弃，请重新连接后重新确认。")
	}
	pw.backendChanged = true
	pw.starting = false
	pw.applying = false
	pw.verifying = false
	pw.previewLoading = false
	pw.boardLoading = false
	if pw.lastPresales != nil {
		pw.lastPresales.ReviewRequired = false
	}
	if pw.deliveryCheck != nil {
		pw.deliveryCheck.Valid = false
		pw.deliveryCheck.Withdrawn = true
		pw.deliveryCheck.Reason = "backend_changed"
		pw.deliveryCheck.Summary = reason
	} else if pw.goal != nil && len(pw.goal.Deliveries) > 0 {
		last := pw.goal.Deliveries[len(pw.goal.Deliveries)-1]
		pw.deliveryCheck = &uiprotocol.PresalesDeliveryCheckOut{
			GoalID:          pw.goal.ID,
			DeliveryID:      last.ID,
			DeliveryVersion: last.Version,
			Valid:           false,
			Withdrawn:       true,
			Reason:          "backend_changed",
			Summary:         reason,
		}
	}
	pw.notice = reason
}

// startBoardDetailPresalesVerify 在看板按 Enter 进入客服目标详情页时执行静默只读 ui.board.get(GoalID)，
// 借助后台自动 verifyBoardPresalesDeliveries 即时核实并在变价/缺货/过期/换店/撤权时撤回失效草稿。
func (m *model) startBoardDetailPresalesVerify(g uiprotocol.BoardGoal) tea.Cmd {
	if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		return nil
	}
	return m.startBoardDetailPresalesSync(g.ID, false)
}

func (m *model) startBoardDetailPresalesSilentSync(goalID string) tea.Cmd {
	if strings.TrimSpace(goalID) == "" || m.board.backendChanged {
		return nil
	}
	return m.startBoardDetailPresalesSync(goalID, true)
}

func (m *model) startBoardDetailPresalesSync(goalID string, silent bool) tea.Cmd {
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	pw := &m.presalesWF
	gid := strings.TrimSpace(goalID)
	if silent {
		pw.pollLoading = true
	}
	args := uiprotocol.BoardGetArgs{GoalID: gid, IncludeClosed: true}
	return startPWSlotCall(&pw.boardVerifyCancel, &pw.boardVerifyGen, callTimeout, client,
		func(ctx context.Context) (uiprotocol.BoardOut, error) {
			var out uiprotocol.BoardOut
			err := client.Call(ctx, uiprotocol.FuncBoardGet, args, &out)
			return out, err
		},
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			return pwBoardVerifyMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				goalID: gid, explicit: false, silent: silent, out: out, err: err,
			}
		})
}

// triggerBoardPresalesVerify 在看板按 f 对选中客服目标执行显式实时 verify_delivery 复核。
func (m *model) triggerBoardPresalesVerify() tea.Cmd {
	g, ok := m.requireBoardGoal("按 f 实时复核客服草稿")
	if !ok {
		return nil
	}
	if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		m.board.notice = "仅女装售前客服套件目标支持实时交付草稿复核。"
		return nil
	}
	cmdID := newCommandID()
	if cmdID == "" {
		m.board.notice = "无法生成复核命令标识，请稍后重试。"
		return nil
	}
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	pw := &m.presalesWF
	m.board.notice = "正在实时复核交付草稿（核查价格、库存、修订、时效、店铺与授权）…"
	args := uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: expectedInst,
		CommandID:                 cmdID,
		Action:                    uiprotocol.BoardActionVerifyDelivery,
		GoalID:                    g.ID,
	}
	return startPWSlotCall(&pw.boardVerifyCancel, &pw.boardVerifyGen, callTimeout, client,
		func(ctx context.Context) (uiprotocol.BoardOut, error) {
			if pwc, ok := client.(presalesWorkflowClient); ok {
				return pwc.PresalesVerifyDelivery(ctx, args)
			}
			var out uiprotocol.BoardOut
			err := client.Call(ctx, uiprotocol.FuncBoardApply, args, &out)
			return out, err
		},
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			return pwBoardVerifyMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				goalID: g.ID, explicit: true, out: out, err: err,
			}
		})
}

func (m *model) applyPWBoardVerifyMsg(msg pwBoardVerifyMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	if msg.gen != pw.boardVerifyGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	pw.boardVerifyCancel = nil
	pw.pollLoading = false
	if msg.silent {
		if m.mode != modeBoard || m.board.screen != boardScreenDetail {
			return m, nil
		}
		if sel, ok := m.selectedBoardGoal(); !ok || sel.ID != msg.goalID {
			return m, nil
		}
	}
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.stopPWPoll()
			m.board.backendChanged = true
			m.board.notice = "后台实例已变化，旧交付草稿不可沿用；请退出后重新连接核对。"
			return m, nil
		}
		if msg.explicit {
			m.board.notice = "实时复核交付草稿失败：" + SafeText(msg.err.Error())
		}
		return m, m.schedulePWPoll()
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		m.stopPWPoll()
		m.board.backendChanged = true
		m.board.notice = reason
		return m, nil
	}
	// 单调修订保护：滞后修订的迟到回执不得覆盖看板中更新的目标状态。
	prevWithdrawn := false
	if existing, ok := m.boardGoalByID(msg.goalID); ok {
		if incoming, found := findVal(msg.out.Goals, func(it uiprotocol.BoardGoal) bool { return it.ID == msg.goalID }); found {
			if existing.Revision > 0 && incoming.Revision > 0 && incoming.Revision < existing.Revision {
				return m, m.schedulePWPoll()
			}
		}
		prevLatest := pwLatestPresalesDeliveryFromGoal(existing)
		prevWithdrawn = pwIsDeliveryWithdrawn(prevLatest, existing.PresalesCheck, m.board.backendChanged)
	}
	m.syncSingleBoardGoal(msg.out, msg.goalID)
	if g, ok := m.boardGoalByID(msg.goalID); ok {
		chk := msg.out.DeliveryCheck
		if chk == nil {
			chk = g.PresalesCheck
		}
		latest := pwLatestPresalesDeliveryFromGoal(g)
		chk = pwEnrichWithdrawnCheck(chk, latest)
		nowWithdrawn := pwIsDeliveryWithdrawn(latest, chk, m.board.backendChanged)
		if nowWithdrawn && (!msg.silent || !prevWithdrawn) {
			reasonCode, reasonText := pwWithdrawnReasonInfo(latest, chk)
			m.board.notice = fmt.Sprintf("实时复核：目标 %s 草稿已撤回（%s），旧正文与举证已隐藏且不可沿用；按 o 可原目标重开。",
				SafeText(g.ID), pwReasonDisplay(reasonCode, reasonText))
		} else if msg.explicit && chk != nil && chk.Valid && !nowWithdrawn {
			m.board.notice = fmt.Sprintf("实时复核通过：目标 %s 草稿 v%d 有效（修订 v%s，待人工复核、禁止自动外发）。",
				SafeText(g.ID), chk.DeliveryVersion, SafeText(chk.CurrentRevision))
		}
	}
	return m, m.schedulePWPoll()
}

// handlePresalesWorkflowKey 统一分派工作台各子页面的真实键盘输入。
func (m *model) handlePresalesWorkflowKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		return m, m.quit()
	}
	pw := &m.presalesWF
	switch pw.screen {
	case pwScreenHelp:
		return m.handlePWHelpKey(key)
	case pwScreenConfirm:
		return m.handlePWConfirmKey(key)
	case pwScreenReopen:
		return m.handlePWReopenKey(msg)
	case pwScreenReopenConfirm:
		return m.handlePWReopenConfirmKey(key)
	case pwScreenActive:
		return m.handlePWActiveKey(msg)
	default:
		return m.handlePWFormKey(msg)
	}
}

func (m *model) handlePresalesWorkflowPaste(msg tea.PasteMsg) tea.Cmd {
	pw := &m.presalesWF
	switch pw.screen {
	case pwScreenForm:
		if pw.fieldIdx >= 0 && pw.fieldIdx < len(pw.fields) && !pw.fields[pw.fieldIdx].isSelector && pw.formFieldEditable(pw.fieldIdx) {
			var cmd tea.Cmd
			pw.fields[pw.fieldIdx].input, cmd = pw.fields[pw.fieldIdx].input.Update(msg)
			if pw.fieldIdx == pwFieldFitStyle {
				pw.fields = updatePWFitFields(pw.fields, pwFieldFitStyle)
			}
			pw.previewDirty = true
			return cmd
		}
	case pwScreenReopen:
		if pw.reopenIdx >= 0 && pw.reopenIdx < len(pw.reopenFields) && !pw.reopenFields[pw.reopenIdx].isSelector {
			var cmd tea.Cmd
			pw.reopenFields[pw.reopenIdx].input, cmd = pw.reopenFields[pw.reopenIdx].input.Update(msg)
			if pw.reopenIdx == pwReopenFieldFitStyle {
				pw.reopenFields = updatePWFitFields(pw.reopenFields, pwReopenFieldFitStyle)
			}
			return cmd
		}
	case pwScreenActive:
		if pw.qaFocused {
			if in := pw.qa.activeInput(); in != nil {
				var cmd tea.Cmd
				*in, cmd = in.Update(msg)
				return cmd
			}
		}
	}
	return nil
}

func (m *model) handlePresalesWorkflowWheel(up bool) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	delta := chatWheelLines
	if up {
		delta = -chatWheelLines
	}
	switch pw.screen {
	case pwScreenForm:
		if pw.pane == pwPaneSecondary {
			pw.previewScroll = max(pw.previewScroll+delta, 0)
		} else {
			pw.formScroll = max(pw.formScroll+delta, 0)
		}
	case pwScreenConfirm:
		pw.startConfirmY = max(pw.startConfirmY+delta, 0)
	case pwScreenReopenConfirm:
		pw.reopenConfirmY = max(pw.reopenConfirmY+delta, 0)
	case pwScreenHelp:
		pw.activeScroll = max(pw.activeScroll+delta, 0)
	case pwScreenActive:
		pw.activeScroll = max(pw.activeScroll+delta, 0)
	}
	return m, nil
}

func (m *model) handlePWHelpKey(key string) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	switch key {
	case "esc", "f1", "enter", "q":
		pw.screen = pw.helpBackTo
		pw.focusActiveField()
		return m, textinput.Blink
	case "up", "k":
		pw.activeScroll = max(pw.activeScroll-1, 0)
	case "down", "j":
		pw.activeScroll++
	case "pgup":
		pw.activeScroll = max(pw.activeScroll-max(m.listHeight()-2, 1), 0)
	case "pgdown":
		pw.activeScroll += max(m.listHeight()-2, 1)
	}
	return m, nil
}

func (m *model) handlePWFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	key := msg.String()
	switch key {
	case "esc":
		return m, m.returnFromPresalesWorkflow("已返回，未创建任何议题或目标（主对话草稿已保留）。")
	case "f1":
		pw.blurAllInputs()
		pw.helpBackTo = pwScreenForm
		pw.screen = pwScreenHelp
		pw.activeScroll = 0
		return m, nil
	case "f2":
		pw.returnMode = modeBoard
		pw.boardReturnScr = boardScreenMain
		return m, m.returnFromPresalesWorkflow("已切换至议题与目标看板（未创建目标）。")
	case "ctrl+r":
		// 刷新严格只读：保留全部已录入表单条件，绝不创建或派发。
		return m, tea.Batch(m.startPWBoardSync("", true), m.startPWPreview(false))
	case "ctrl+p":
		return m, m.startPWPreview(false)
	case "f6":
		// 切分栏焦点（窄屏切表单/只读预览，宽屏切预览滚动焦点）
		pw.pane = 1 - pw.pane
		if pw.pane == pwPaneSecondary {
			pw.blurAllInputs()
			pw.notice = "当前聚焦只读预览区（↑↓/PgUp/PgDn 滚动；按 F6 返回表单编辑）。"
		} else {
			pw.focusActiveField()
			pw.notice = "已返回条件表单编辑区。"
		}
		return m, textinput.Blink
	}

	if pw.pane == pwPaneSecondary {
		switch key {
		case "up", "k":
			pw.previewScroll = max(pw.previewScroll-1, 0)
			return m, nil
		case "down", "j":
			pw.previewScroll++
			return m, nil
		case "pgup":
			pw.previewScroll = max(pw.previewScroll-max(m.listHeight()-2, 1), 0)
			return m, nil
		case "pgdown":
			pw.previewScroll += max(m.listHeight()-2, 1)
			return m, nil
		case "tab":
			pw.pane = pwPanePrimary
			pw.focusActiveField()
			return m, textinput.Blink
		case "enter":
			return m, m.startPWPreview(true)
		}
		return m, nil
	}

	switch key {
	case "pgup":
		pw.previewScroll = max(pw.previewScroll-max(m.listHeight()-3, 1), 0)
		return m, nil
	case "pgdown":
		pw.previewScroll += max(m.listHeight()-3, 1)
		return m, nil
	case "tab", "down":
		pw.moveFormField(1)
		return m, textinput.Blink
	case "shift+tab", "up":
		pw.moveFormField(-1)
		return m, textinput.Blink
	case "enter":
		if _, _, errMsg := m.buildPWFormDraftAndDemand(false); errMsg != "" {
			pw.notice = errMsg
			return m, nil
		}
		return m, m.startPWPreview(true)
	}

	// 选择器行（目标归属 / 追问选项）用 ← → 空格切换，不吃普通输入。
	if pw.fieldIdx == pwFieldTarget {
		switch key {
		case "left", "h":
			return m, m.stepPWTarget(-1)
		case "right", "l", "space", " ":
			return m, m.stepPWTarget(1)
		}
		return m, nil
	}
	if pw.fieldIdx == pwFieldLanguage {
		if key == "space" || key == " " || key == "left" || key == "right" {
			pw.interpretObjective = !pw.interpretObjective
			pw.previewDirty = true
			if pw.interpretObjective {
				pw.notice = pwLanguageScope
			}
		}
		return m, nil
	}
	if pw.fieldIdx == pwFieldAskOptions {
		switch key {
		case "left", "h":
			pw.askMode = (pw.askMode + 3) % 4
			pw.previewDirty = true
			return m, nil
		case "right", "l", "space", " ":
			pw.askMode = (pw.askMode + 1) % 4
			pw.previewDirty = true
			return m, nil
		}
		return m, nil
	}

	if pw.fieldIdx >= 0 && pw.fieldIdx < len(pw.fields) && !pw.fields[pw.fieldIdx].isSelector && pw.formFieldEditable(pw.fieldIdx) {
		var cmd tea.Cmd
		pw.fields[pw.fieldIdx].input, cmd = pw.fields[pw.fieldIdx].input.Update(msg)
		if pw.fieldIdx == pwFieldFitStyle {
			pw.fields = updatePWFitFields(pw.fields, pwFieldFitStyle)
		}
		pw.previewDirty = true
		return m, cmd
	}
	return m, nil
}

func (pw *presalesWorkflowState) moveFormField(delta int) {
	n := len(pw.fields)
	if n == 0 {
		return
	}
	next := pw.fieldIdx
	for range n {
		next = (next + delta + n) % n
		if pw.formFieldEditable(next) {
			pw.fieldIdx = next
			break
		}
	}
	pw.focusActiveField()
}

func (m *model) stepPWTarget(delta int) tea.Cmd {
	pw := &m.presalesWF
	if len(pw.targetOpts) <= 1 {
		pw.notice = "当前暂无其他已有议题或客服目标，将按“新建议题并新建目标”进入（确认执行后才创建目标）。"
		return nil
	}
	pw.targetIdx = (pw.targetIdx + delta + len(pw.targetOpts)) % len(pw.targetOpts)
	pw.interpretObjective = false
	pw.fields[pwFieldFitStyle].input.SetValue("")
	pw.fields = updatePWFitFields(pw.fields, pwFieldFitStyle)
	t := pw.currentTarget()
	if t.kind == pwTargetExistingGoal {
		if g, ok := findVal(pw.goals, func(it uiprotocol.BoardGoal) bool { return it.ID == t.goalID }); ok {
			pw.fields[pwFieldGoalTitle].input.SetValue(g.Title)
			pw.fields[pwFieldObjective].input.SetValue(g.Objective)
			pw.fields[pwFieldAcceptance].input.SetValue(strings.Join(g.Acceptance, "，"))
			if g.PresalesDemand != nil {
				pw.fields = prefillPWFit(pw.fields, pwFieldFitStyle, g.PresalesDemand.Fit)
			}
		}
	}
	pw.previewDirty = true
	pw.notice = "目标归属已切换为：" + t.label
	return m.startPWPreview(false)
}

func (m *model) handlePWConfirmKey(key string) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	switch key {
	case "esc", "n":
		if pw.starting {
			pw.notice = "正在向后台提交发起请求，请等待回执。"
			return m, nil
		}
		cancelledPending := pw.pendingConfirm != nil
		pw.pendingConfirm = nil
		if pw.startForReopen && pw.goal != nil {
			pw.screen = pwScreenActive
			pw.focusActiveField()
			if cancelledPending {
				pw.notice = "已取消本次保留的确认，未执行新版本生成；如仍需发起请重新进入确认并按 y。"
			} else {
				pw.notice = "已取消发起，未执行新版本生成。"
			}
			return m, nil
		}
		pw.screen = pwScreenForm
		pw.focusActiveField()
		if cancelledPending {
			pw.notice = "已取消本次保留的确认，未创建任何议题或目标（已录入条件均已保留）；如仍需发起请重新进入确认并按 y。"
		} else {
			pw.notice = "已取消发起，未创建任何议题或目标（已录入条件均已保留）。"
		}
		return m, textinput.Blink
	case "ctrl+r":
		if pw.starting {
			pw.notice = "正在提交，请稍候；刷新不会重复派发。"
			return m, nil
		}
		cancelledPending := pw.pendingConfirm != nil
		pw.pendingConfirm = nil
		var cmd tea.Cmd
		if pw.startForReopen && pw.goal != nil {
			cmd = tea.Batch(m.startPWBoardSync(pw.goal.ID, true), m.startPWPreviewForReopenedGoal(*pw.goal, false))
		} else {
			cmd = tea.Batch(m.startPWBoardSync("", true), m.startPWPreview(false))
		}
		if cancelledPending {
			// 必须在启动刷新之后覆盖其“正在刷新”提示，确保用户看到旧意图已被取消。
			pw.notice = "已取消本次保留的确认并执行只读刷新（未发起）；请核对刷新结果后重新按 y 确认。"
		}
		return m, cmd
	case "y", "enter":
		return m, m.confirmPWStart()
	case "up", "k":
		pw.startConfirmY = max(pw.startConfirmY-1, 0)
	case "down", "j":
		pw.startConfirmY++
	case "pgup":
		pw.startConfirmY = max(pw.startConfirmY-max(m.listHeight()-3, 1), 0)
	case "pgdown":
		pw.startConfirmY += max(m.listHeight()-3, 1)
	}
	return m, nil
}

func (m *model) handlePWActiveKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	key := msg.String()

	switch key {
	case "f1":
		pw.blurAllInputs()
		pw.helpBackTo = pwScreenActive
		pw.screen = pwScreenHelp
		pw.activeScroll = 0
		return m, nil
	case "ctrl+r":
		// 严格只读刷新：绝不重派旧答复或启动命令，保留输入与目标绑定。
		return m, m.startPWBoardSync(pw.goalID, true)
	case "f7":
		if pw.qa.active() {
			pw.qaFocused = !pw.qaFocused
			pw.focusActiveField()
			if pw.qaFocused {
				pw.notice = "已切回待答问题输入区（主对话普通草稿已保留）。"
			} else {
				pw.notice = "已切到交付草稿与来源依据滚动区（↑↓/PgUp/PgDn 滚动，按 v 实时复核，按 r 重开，按 F7 回待答）。"
			}
			return m, textinput.Blink
		}
	case "ctrl+v":
		return m, m.startPWVerifyDelivery(pw.goalID, "", false)
	}

	// 活跃待答问题（就地澄清预算/款数/场合/偏好/硬性条件，或 1-5 评分）
	if pw.qa.active() && pw.qaFocused {
		return m.handlePWActiveQAKey(msg)
	}

	switch key {
	case "esc":
		return m, m.returnFromPresalesWorkflow("已返回（当前客服目标绑定与主对话普通草稿均已保留）。")
	case "up", "k":
		pw.activeScroll = max(pw.activeScroll-1, 0)
	case "down", "j":
		pw.activeScroll++
	case "pgup":
		pw.activeScroll = max(pw.activeScroll-max(m.listHeight()-3, 1), 0)
	case "pgdown":
		pw.activeScroll += max(m.listHeight()-3, 1)
	case "v":
		return m, m.startPWVerifyDelivery(pw.goalID, "", false)
	case "a":
		if pw.qa.active() {
			pw.qaFocused = true
			pw.focusActiveField()
			return m, textinput.Blink
		}
		pw.notice = "当前目标没有待答问题。"
	case "r":
		if pw.goal == nil {
			pw.notice = "当前没有可重开的客服目标。"
			return m, nil
		}
		if pw.backendChanged {
			pw.notice = "后台实例已变化，请先重新连接核对后再重开。"
			return m, nil
		}
		pw.screen = pwScreenReopen
		pw.initReopenFields(pw.goal.PresalesDemand)
		pw.focusActiveField()
		pw.notice = fmt.Sprintf("原目标重开 %s（r%d，保留历史交付、依据与评分）；修改条件后按 Enter 确认。", SafeText(pw.goal.ID), pw.goal.Revision)
		return m, textinput.Blink
	case "w":
		if pw.goal == nil {
			return m, nil
		}
		if pw.qa.active() {
			pw.notice = "当前目标仍有待答问题，请先按 a / F7 完成答复（原目标原地续跑）。"
			return m, nil
		}
		if isGoalClosedOrPausedStatus(pw.goal.Status) {
			pw.notice = "当前目标状态不允许直接发起，请先按 r 重新打开原目标。"
			return m, nil
		}
		pw.startForReopen = true
		return m, m.startPWPreviewForReopenedGoal(*pw.goal, true)
	case "n":
		// 从当前目标切换回新建表单（取消旧目标在途同步与复核，不丢主对话普通草稿）
		preferTopic := pw.topicID
		cancelSlot(&pw.boardCancel)
		cancelSlot(&pw.verifyCancel)
		m.stopPWPoll()
		pw.boardGen++
		pw.verifyGen++
		pw.boardLoading = false
		pw.verifying = false
		pw.goalID = ""
		pw.goal = nil
		pw.deliveryCheck = nil
		pw.lastPresales = nil
		pw.qa.blur()
		pw.qa = pwQAState{}
		pw.qaFocused = false
		draft := strings.TrimSpace(m.chat.input.Value())
		pw.prepareFormForNewOrTarget(draft, preferTopic, "")
		pw.focusActiveField()
		pw.notice = "已切换到新建任务表单。确认执行后将创建新目标。"
		return m, tea.Batch(textinput.Blink, m.startPWPreview(false))
	}
	return m, nil
}

func (m *model) handlePWActiveQAKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	qa := &pw.qa
	key := msg.String()

	if pw.applying {
		pw.notice = "正在提交答复并在原目标原地续跑，请等待后台回执（不会重复派发）。"
		return m, nil
	}
	if pw.backendChanged {
		if key == "esc" {
			return m, m.returnFromPresalesWorkflow("后台实例已变化，已返回并保留草稿与绑定信息。")
		}
		pw.notice = "后台实例已变化，已禁止沿旧实例提交答复；请退出重新连接核对。"
		return m, nil
	}

	switch key {
	case "esc":
		// Esc 优先收起到目标详情滚动区（保留待答输入与普通草稿），再按 Esc 返回主界面。
		qa.blur()
		pw.qaFocused = false
		pw.notice = "已暂收起待答问题（未提交，可查看草稿/来源或按 a/F7 回到待答，再按 Esc 返回主界面）。"
		return m, nil
	case "pgup":
		pw.activeScroll = max(pw.activeScroll-max(m.listHeight()-4, 1), 0)
		return m, nil
	case "pgdown":
		pw.activeScroll += max(m.listHeight()-4, 1)
		return m, nil
	case "ctrl+x":
		args, _ := qaBuildCancelArgs(qa.goalID, qa.goalRev, qa.question, "用户在客服工作台取消待答问题")
		return m, m.startPWApply(args, qa.question.Kind, true, "正在取消待答问题（不重跑、不外发）…")
	}

	switch qa.question.Kind {
	case "single", "multi":
		multi := qa.question.Kind == "multi"
		switch key {
		case "up", "down":
			total := qaOptionCount(qa.question)
			if total > 0 {
				qa.optCursor = clampInt(qa.optCursor+stepDir(key == "up"), 0, total-1)
				if !multi && qa.question.AllowCustom && qa.optCursor == len(qa.question.Options) {
					qa.focus = 1
					qa.textInput.Focus()
				} else if !multi || (qa.focus == 1 && qa.optCursor != len(qa.question.Options)) {
					qa.focus = 0
					qa.textInput.Blur()
				}
			}
			return m, textinput.Blink
		case "tab":
			if qa.question.AllowCustom {
				if qa.focus == 1 {
					qa.focus = 0
					qa.textInput.Blur()
				} else {
					qa.optCursor = len(qa.question.Options)
					if multi {
						qa.useCustom = true
						qaClearExclusiveOptions(qa.question, qa.selected)
					}
					qa.focus = 1
					qa.textInput.Focus()
				}
			}
			return m, textinput.Blink
		case "space", " ":
			if multi && qa.focus == 0 {
				if focusCustom, setFocus := qaToggleMultiOption(qa.question, qa.optCursor, qa.selected, &qa.useCustom); setFocus {
					if focusCustom {
						qa.focus = 1
						qa.textInput.Focus()
					} else {
						qa.focus = 0
						qa.textInput.Blur()
					}
				}
				return m, textinput.Blink
			}
		case "enter":
			var (
				args        uiprotocol.BoardApplyArgs
				focusCustom bool
				errMsg      string
			)
			if multi {
				args, focusCustom, errMsg = qaBuildMultiArgs(qa.goalID, qa.goalRev, qa.question, qa.selected, qa.useCustom, qa.textInput.Value())
			} else {
				args, focusCustom, errMsg = qaBuildSingleArgs(qa.goalID, qa.goalRev, qa.question, qa.optCursor, qa.textInput.Value())
			}
			if errMsg != "" {
				pw.notice = errMsg
				if focusCustom {
					qa.focus = 1
					qa.textInput.Focus()
				}
				return m, textinput.Blink
			}
			args.ContinuePresales = true
			return m, m.startPWApply(args, qa.question.Kind, false, "正在提交答复并在原目标原地续跑…")
		}
		if qa.focus == 1 && qa.question.AllowCustom {
			var cmd tea.Cmd
			qa.textInput, cmd = qa.textInput.Update(msg)
			return m, cmd
		}
		return m, nil

	case "text":
		if key == "enter" {
			args, errMsg := qaBuildTextArgs(qa.goalID, qa.goalRev, qa.question, qa.textInput.Value())
			if errMsg != "" {
				pw.notice = errMsg
				return m, nil
			}
			args.ContinuePresales = true
			return m, m.startPWApply(args, "text", false, "正在提交答复并在原目标原地续跑…")
		}
		var cmd tea.Cmd
		qa.textInput, cmd = qa.textInput.Update(msg)
		return m, cmd

	case "score":
		// 若对应草稿已被撤回，阻止对失效草稿提交评分或跳过评分。
		if pw.isScoreQuestionBlocked() {
			pw.notice = "该草稿已撤回，旧正文与举证已隐藏，不可评分或沿用；请按 Esc 收起后按 r 原目标重开。"
			return m, nil
		}
		focusScore := func(f int) {
			qa.focus = f
			if f == 1 {
				qa.scoreInput.Blur()
				qa.commentInput.Focus()
			} else {
				qa.commentInput.Blur()
				qa.scoreInput.Focus()
			}
		}
		switch key {
		case "tab", "shift+tab":
			focusScore(1 - qa.focus)
			return m, textinput.Blink
		case "ctrl+k":
			args, _, errMsg := qaBuildScoreArgs(qa.goalID, qa.goalRev, qa.question, "", qa.commentInput.Value(), true)
			if errMsg != "" {
				pw.notice = errMsg
				return m, nil
			}
			args.ContinuePresales = true
			return m, m.startPWApply(args, "score", false, "正在提交跳过评分（绝不外发或重跑）…")
		case "enter":
			args, focusField, errMsg := qaBuildScoreArgs(qa.goalID, qa.goalRev, qa.question, qa.scoreInput.Value(), qa.commentInput.Value(), false)
			if errMsg != "" {
				pw.notice = errMsg
				focusScore(focusField)
				return m, textinput.Blink
			}
			args.ContinuePresales = true
			return m, m.startPWApply(args, "score", false, "正在记录草稿评分（不评价客服人员，绝不外发或重跑）…")
		}
		if in := qa.activeInput(); in != nil {
			var cmd tea.Cmd
			*in, cmd = in.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m *model) handlePWReopenKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	key := msg.String()
	switch key {
	case "esc":
		pw.blurAllInputs()
		pw.screen = pwScreenActive
		pw.focusActiveField()
		pw.notice = "已取消重开表单，原目标与历史记录未变动。"
		return m, nil
	case "tab", "down":
		if len(pw.reopenFields) > 0 {
			pw.reopenIdx = (pw.reopenIdx + 1) % len(pw.reopenFields)
			pw.focusActiveField()
		}
		return m, textinput.Blink
	case "shift+tab", "up":
		if len(pw.reopenFields) > 0 {
			pw.reopenIdx = (pw.reopenIdx - 1 + len(pw.reopenFields)) % len(pw.reopenFields)
			pw.focusActiveField()
		}
		return m, textinput.Blink
	case "enter":
		args, summary, errMsg := m.buildPWReopenConfirm()
		if errMsg != "" {
			pw.notice = errMsg
			return m, nil
		}
		pw.blurAllInputs()
		pw.reopenConfirmArgs = &args
		binding := capturePWReopenConfirmBinding(pw)
		pw.reopenConfirmBinding = &binding
		pw.reopenConfirmLines = summary
		pw.reopenConfirmY = 0
		pw.screen = pwScreenReopenConfirm
		pw.notice = "请核对原目标重开条件（保留历史交付、依据与评分）；按 y/Enter 确认重开，Esc 返回修改。"
		return m, nil
	}
	if pw.reopenIdx == pwReopenFieldLanguage {
		if key == "space" || key == " " || key == "left" || key == "right" {
			pw.reopenInterpretObjective = !pw.reopenInterpretObjective
			if pw.reopenInterpretObjective {
				pw.notice = pwLanguageScope
			}
		}
		return m, nil
	}
	if pw.reopenIdx == pwReopenFieldWithdraw {
		if key == "space" || key == " " || key == "left" || key == "right" {
			pw.reopenWithdraw = !pw.reopenWithdraw
		}
		return m, nil
	}
	if pw.reopenIdx >= 0 && pw.reopenIdx < len(pw.reopenFields) && !pw.reopenFields[pw.reopenIdx].isSelector {
		var cmd tea.Cmd
		pw.reopenFields[pw.reopenIdx].input, cmd = pw.reopenFields[pw.reopenIdx].input.Update(msg)
		if pw.reopenIdx == pwReopenFieldFitStyle {
			pw.reopenFields = updatePWFitFields(pw.reopenFields, pwReopenFieldFitStyle)
		}
		return m, cmd
	}
	return m, nil
}

func (m *model) buildPWReopenConfirm() (uiprotocol.BoardApplyArgs, []string, string) {
	pw := &m.presalesWF
	if pw.goal == nil {
		return uiprotocol.BoardApplyArgs{}, nil, "当前没有已绑定的目标可重开。"
	}
	if pw.reopenInterpretObjective {
		words := strings.TrimSpace(pw.goal.Objective)
		if len(words) == 0 || len(words) > 4096 {
			return uiprotocol.BoardApplyArgs{}, nil, "当前目标缺少有效的合成顾客原话（最多 4096 字节）。"
		}
		on := true
		reason := firstNonEmpty(pw.reopenVal(pwReopenFieldReason), "核对原目标顾客原话")
		args := uiprotocol.BoardApplyArgs{
			Action: uiprotocol.BoardActionReopenGoal, GoalID: pw.goal.ID, ExpectedRevision: pw.goal.Revision,
			Reason: reason, WithdrawActiveDraft: true,
			Presales: &uiprotocol.PresalesDemandArgs{InterpretObjective: &on},
		}
		return args, []string{
			"原目标：" + SafeText(pw.goal.Title),
			"顾客原话：" + SafeText(words),
			pwLanguageScope,
			"重开会撤回当前待审草稿并保留历史。按 w 核对资料并确认执行后才调用本机模型。",
		}, ""
	}
	limit := 0
	if rawLimit := pw.reopenVal(pwReopenFieldLimit); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 || n > 10 {
			return uiprotocol.BoardApplyArgs{}, nil, "推荐款数须为正整数（如 1 或 2）。"
		}
		limit = n
	}
	reason := firstNonEmpty(pw.reopenVal(pwReopenFieldReason), "顾客调整条件在原目标重开")
	fit, fitError := readPWFit(pw.reopenFields, pwReopenFieldFitStyle)
	if fitError != "" {
		return uiprotocol.BoardApplyArgs{}, nil, fitError
	}
	if fit == nil && pw.goal.PresalesDemand != nil && pw.goal.PresalesDemand.Fit != nil {
		return uiprotocol.BoardApplyArgs{}, nil, "原目标已记录款号，请填写修正后的明确款号。"
	}
	demand := &uiprotocol.PresalesDemandArgs{
		Fit:         fit,
		BudgetText:  pw.reopenVal(pwReopenFieldBudget),
		Currency:    strings.ToUpper(pw.reopenVal(pwReopenFieldCurrency)),
		Limit:       limit,
		Occasion:    pw.reopenVal(pwReopenFieldOccasion),
		Preferences: splitBoardList(pw.reopenVal(pwReopenFieldPreferences)),
		Constraints: splitBoardList(pw.reopenVal(pwReopenFieldConstraints)),
	}
	args := uiprotocol.BoardApplyArgs{
		Action:              uiprotocol.BoardActionReopenGoal,
		GoalID:              pw.goal.ID,
		ExpectedRevision:    pw.goal.Revision,
		Reason:              reason,
		WithdrawActiveDraft: pw.reopenWithdraw || fit != nil,
		Presales:            demand,
	}
	withdrawLabel := "否（保留现稿直至新版替代或失效撤回）"
	if args.WithdrawActiveDraft {
		withdrawLabel = "是（立即撤回当前待审旧稿）"
	}
	currencyLabel := emptyDash(demand.Currency)
	if demand.Currency == "" {
		if ic := pwInheritedCurrency(pw, pw.goal); ic != "" {
			currencyLabel = SafeText(ic) + "（沿用店铺默认）"
		}
	}
	lines := []string{
		fmt.Sprintf("原目标：%s（%s · 当前修订 r%d）", SafeText(pw.goal.Title), SafeText(pw.goal.ID), pw.goal.Revision),
		"重开原因：" + SafeText(reason),
		"新预算：" + emptyDash(demand.BudgetText) + " · 币种：" + currencyLabel + " · 款数：" + formatLimitLabel(demand.Limit),
		"新场合：" + emptyDash(demand.Occasion),
		"新排序偏好：" + emptyDash(strings.Join(demand.Preferences, "、")),
		"新硬性条件：" + emptyDash(strings.Join(demand.Constraints, "、")),
		"撤回当前待审旧稿：" + withdrawLabel,
		fmt.Sprintf("历史保留承诺：同一目标 ID 不变，完整保留全部 %d 版历史交付、来源依据与 %d 条评分。", len(pw.goal.Deliveries), len(pw.goal.Scores)),
		"边界：重开仅更新目标规格与条件，不会自动发送消息或自动调用查询；重开后请按 w 核对任务并确认执行，再生成新版草稿。",
	}
	if fit != nil {
		lines = append(lines, pwFitSummary(fit)...)
	}
	return args, lines, ""
}

func (m *model) handlePWReopenConfirmKey(key string) (tea.Model, tea.Cmd) {
	pw := &m.presalesWF
	switch key {
	case "esc", "n":
		if pw.applying {
			pw.notice = "正在提交重开请求，请稍候。"
			return m, nil
		}
		pw.screen = pwScreenReopen
		pw.focusActiveField()
		pw.notice = "已返回重开表单，未提交。"
		return m, textinput.Blink
	case "y", "enter":
		if pw.backendChanged {
			pw.notice = "后台实例已变化，禁止沿旧实例提交；表单输入已保留，请退出后重新连接核对。"
			return m, nil
		}
		if pw.reopenConfirmArgs == nil {
			pw.screen = pwScreenReopen
			return m, nil
		}
		if pw.goal != nil && pw.reopenConfirmArgs.ExpectedRevision > 0 && pw.goal.Revision != pw.reopenConfirmArgs.ExpectedRevision {
			pw.notice = fmt.Sprintf("目标修订已由 r%d 更新为 r%d，禁止沿旧修订提交；请按 Esc 返回重开表单核对后再确认。",
				pw.reopenConfirmArgs.ExpectedRevision, pw.goal.Revision)
			return m, nil
		}
		if pw.reopenConfirmBinding != nil && pw.reopenConfirmBinding.stale(pw) {
			pw.notice = "原确认所基于的草稿状态或核对结果已变化，禁止沿旧确认提交；请按 Esc 返回重开表单重新核对。"
			return m, nil
		}
		return m, m.startPWApply(*pw.reopenConfirmArgs, "", false, "正在原目标重开（保留历史交付、依据与评分）…")
	case "up", "k":
		pw.reopenConfirmY = max(pw.reopenConfirmY-1, 0)
	case "down", "j":
		pw.reopenConfirmY++
	case "pgup":
		pw.reopenConfirmY = max(pw.reopenConfirmY-max(m.listHeight()-3, 1), 0)
	case "pgdown":
		pw.reopenConfirmY += max(m.listHeight()-3, 1)
	}
	return m, nil
}

func pwLatestPresalesDeliveryFromGoal(g uiprotocol.BoardGoal) *uiprotocol.BoardDelivery {
	for i := len(g.Deliveries) - 1; i >= 0; i-- {
		if g.Deliveries[i].Kind == "presales_draft" {
			cp := g.Deliveries[i]
			return &cp
		}
	}
	if len(g.Deliveries) > 0 {
		cp := g.Deliveries[len(g.Deliveries)-1]
		return &cp
	}
	return nil
}

func pwLatestDelivery(pw *presalesWorkflowState) *uiprotocol.BoardDelivery {
	if pw == nil {
		return nil
	}
	if pw.goal != nil {
		if d := pwLatestPresalesDeliveryFromGoal(*pw.goal); d != nil {
			return d
		}
	}
	if pw.lastPresales != nil && pw.lastPresales.Delivery != nil {
		cp := *pw.lastPresales.Delivery
		return &cp
	}
	return nil
}

func pwIsDeliveryWithdrawn(d *uiprotocol.BoardDelivery, dc *uiprotocol.PresalesDeliveryCheckOut, backendChanged bool) bool {
	if backendChanged {
		return true
	}
	if d != nil && (d.Status == "withdrawn" || d.Status == "superseded") {
		return true
	}
	if dc != nil && (!dc.Valid || dc.Withdrawn) {
		if d == nil || dc.DeliveryID == "" || dc.DeliveryID == d.ID {
			return true
		}
	}
	return false
}

// pwReasonCodeFromWithdrawnReason 仅从显式持久化的撤回原因中识别已知原因码，
// 绝不从 SourceNote 推断撤回原因；无法识别时返回空，由展示层诚实显示原因正文。
func pwReasonCodeFromWithdrawnReason(reason string) string {
	s := strings.ToLower(strings.TrimSpace(reason))
	switch {
	case strings.Contains(s, "access_denied") || strings.Contains(s, "授权已撤销") ||
		strings.Contains(s, "无权访问") || strings.Contains(s, "撤权"):
		return "access_denied"
	case strings.Contains(s, "out_of_stock") || strings.Contains(s, "stock_changed") ||
		strings.Contains(s, "缺货") || strings.Contains(s, "库存"):
		return "out_of_stock"
	case strings.Contains(s, "price_changed") || strings.Contains(s, "变价"):
		return "price_changed"
	case strings.Contains(s, "off_sale") || strings.Contains(s, "下架"):
		return "off_sale"
	case strings.Contains(s, "source_expired") || strings.Contains(s, "expired") || strings.Contains(s, "过期"):
		return "source_expired"
	case strings.Contains(s, "revision_drifted") || strings.Contains(s, "digest_mismatch") || strings.Contains(s, "修订"):
		return "revision_drifted"
	case strings.Contains(s, "scope_mismatch") || strings.Contains(s, "cross_store") || strings.Contains(s, "跨店"):
		return "scope_mismatch"
	default:
		return ""
	}
}

// pwWithdrawnReasonInfo 返回已撤回交付的原因码与原因正文。
// 明确实时核对结果优先；无核对结果时只读 BoardDelivery.WithdrawnReason；
// 旧数据没有原因时诚实说明未记录，绝不把 SourceNote 当作撤回原因。
func pwWithdrawnReasonInfo(latest *uiprotocol.BoardDelivery, dc *uiprotocol.PresalesDeliveryCheckOut) (reasonCode, reasonText string) {
	if dc != nil {
		if strings.TrimSpace(dc.Reason) != "" {
			return strings.TrimSpace(dc.Reason), strings.TrimSpace(dc.Summary)
		}
		if strings.TrimSpace(dc.Summary) != "" {
			return "", strings.TrimSpace(dc.Summary)
		}
	}
	if latest != nil {
		if r := strings.TrimSpace(latest.WithdrawnReason); r != "" {
			return pwReasonCodeFromWithdrawnReason(r), r
		}
		return "", "旧数据未记录撤回原因。"
	}
	return "", "旧数据未记录撤回原因。"
}

// pwReasonDisplay 将原因码/原因正文转换为面向用户的说明；旧数据无原因时明确说“未记录”。
func pwReasonDisplay(reasonCode, reasonText string) string {
	if strings.TrimSpace(reasonCode) != "" {
		return pwReasonLabel(reasonCode)
	}
	if strings.TrimSpace(reasonText) != "" {
		return SafeText(reasonText)
	}
	return "未记录撤回原因"
}

// pwEnrichWithdrawnCheck 用持久化 WithdrawnReason 补全只读投影未带出的原因码，
// 令撤权后的缓存资料失效逻辑与展示一致；明确核对结果仍优先。
func pwEnrichWithdrawnCheck(dc *uiprotocol.PresalesDeliveryCheckOut, latest *uiprotocol.BoardDelivery) *uiprotocol.PresalesDeliveryCheckOut {
	if dc == nil || latest == nil || (latest.Status != "withdrawn" && latest.Status != "superseded") {
		return dc
	}
	if strings.TrimSpace(dc.Reason) != "" || strings.TrimSpace(latest.WithdrawnReason) == "" {
		return dc
	}
	cp := *dc
	cp.Reason = pwReasonCodeFromWithdrawnReason(latest.WithdrawnReason)
	if strings.TrimSpace(cp.Summary) == "" {
		cp.Summary = strings.TrimSpace(latest.WithdrawnReason)
	}
	return &cp
}

func isMaterialsInvalidatingReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "access_denied", "revoked", "unauthorized", "unavailable", "source_expired", "expired", "scope_mismatch", "cross_store", "revision_drifted", "digest_mismatch":
		return true
	default:
		return false
	}
}

// pwEffectiveDeliveryCheck 合并实时复核结果与最新交付状态，确保已撤回交付绝不被陈旧的 Valid=true 缓存掩盖。
func pwEffectiveDeliveryCheck(pw *presalesWorkflowState, latest *uiprotocol.BoardDelivery) *uiprotocol.PresalesDeliveryCheckOut {
	if pw == nil {
		return nil
	}
	var goalChk *uiprotocol.PresalesDeliveryCheckOut
	if pw.goal != nil && pw.goal.PresalesCheck != nil {
		cp := *pw.goal.PresalesCheck
		goalChk = &cp
	}
	var dc *uiprotocol.PresalesDeliveryCheckOut
	switch {
	case goalChk != nil && pw.deliveryCheck != nil:
		if goalChk.DeliveryID != "" && pw.deliveryCheck.DeliveryID != "" && goalChk.DeliveryID != pw.deliveryCheck.DeliveryID {
			if goalChk.DeliveryVersion >= pw.deliveryCheck.DeliveryVersion {
				dc = goalChk
			} else {
				cp := *pw.deliveryCheck
				dc = &cp
			}
		} else if (!goalChk.Valid || goalChk.Withdrawn) && pw.deliveryCheck.Valid && !pw.deliveryCheck.Withdrawn {
			dc = goalChk
		} else if pw.deliveryCheck.Revision > goalChk.Revision {
			cp := *pw.deliveryCheck
			dc = &cp
		} else {
			dc = goalChk
		}
	case goalChk != nil:
		dc = goalChk
	case pw.deliveryCheck != nil:
		cp := *pw.deliveryCheck
		dc = &cp
	case pw.lastPresales != nil && pw.lastPresales.DeliveryCheck != nil:
		cp := *pw.lastPresales.DeliveryCheck
		dc = &cp
	}

	if latest != nil && (latest.Status == "withdrawn" || latest.Status == "superseded") {
		if dc == nil || (dc.DeliveryID != "" && dc.DeliveryID != latest.ID) || (dc.Valid && !dc.Withdrawn) {
			reasonCode, reasonText := pwWithdrawnReasonInfo(latest, nil)
			rev := uint64(0)
			goalID := pw.goalID
			if pw.goal != nil {
				rev = pw.goal.Revision
				goalID = pw.goal.ID
			}
			return &uiprotocol.PresalesDeliveryCheckOut{
				GoalID:          goalID,
				DeliveryID:      latest.ID,
				DeliveryVersion: latest.Version,
				Valid:           false,
				Withdrawn:       true,
				Reason:          reasonCode,
				Summary:         sanitizePresalesDisplayText(firstNonEmpty(reasonText, "旧数据未记录撤回原因。")),
				PriorRevision:   latest.SourceRevision,
				Revision:        rev,
			}
		}
	}
	if latest != nil && dc != nil && dc.DeliveryID != "" && dc.DeliveryID != latest.ID && !pw.backendChanged {
		return nil
	}
	return pwEnrichWithdrawnCheck(dc, latest)
}

func (pw *presalesWorkflowState) reconcileDeliveryCheckFromGoal(g uiprotocol.BoardGoal) {
	latest := pwLatestPresalesDeliveryFromGoal(g)
	if g.PresalesCheck != nil {
		dc := *g.PresalesCheck
		if enriched := pwEnrichWithdrawnCheck(&dc, latest); enriched != nil {
			pw.deliveryCheck = enriched
		} else {
			pw.deliveryCheck = &dc
		}
	} else if latest == nil {
		pw.deliveryCheck = nil
	} else if latest.Status == "withdrawn" || latest.Status == "superseded" {
		if pw.deliveryCheck == nil || (pw.deliveryCheck.DeliveryID != "" && pw.deliveryCheck.DeliveryID != latest.ID) || (pw.deliveryCheck.Valid && !pw.deliveryCheck.Withdrawn) {
			reasonCode, reasonText := pwWithdrawnReasonInfo(latest, nil)
			pw.deliveryCheck = &uiprotocol.PresalesDeliveryCheckOut{
				GoalID:          g.ID,
				DeliveryID:      latest.ID,
				DeliveryVersion: latest.Version,
				Valid:           false,
				Withdrawn:       true,
				Reason:          reasonCode,
				Summary:         sanitizePresalesDisplayText(firstNonEmpty(reasonText, "旧数据未记录撤回原因。")),
				PriorRevision:   latest.SourceRevision,
				Revision:        g.Revision,
			}
		}
	} else if pw.deliveryCheck != nil && pw.deliveryCheck.DeliveryID != "" && pw.deliveryCheck.DeliveryID != latest.ID {
		pw.deliveryCheck = nil
	}

	if pw.deliveryCheck != nil && (!pw.deliveryCheck.Valid || pw.deliveryCheck.Withdrawn) && isMaterialsInvalidatingReason(pw.deliveryCheck.Reason) {
		pw.markCachedMaterialsInvalid(pw.deliveryCheck.Reason)
	}
}

func (pw *presalesWorkflowState) markCachedMaterialsInvalid(reason string) {
	label := pwReasonLabel(reason)
	if pw.lastPresales != nil && (pw.lastPresales.Materials.FormalImported || pw.lastPresales.Materials.Kind != "") {
		pw.lastPresales.Materials.FormalImported = false
		pw.lastPresales.Materials.Synthetic = false
		pw.lastPresales.Materials.Kind = uiprotocol.GoalsStartMaterialsNone
		pw.lastPresales.Materials.KindLabel = label
		pw.lastPresales.ReviewRequired = false
	}
	if pw.preview != nil && pw.preview.PresalesMaterials != nil && pw.preview.PresalesMaterials.FormalImported {
		pw.preview.PresalesMaterials.FormalImported = false
		pw.preview.PresalesMaterials.Synthetic = false
		pw.preview.PresalesMaterials.Kind = uiprotocol.GoalsStartMaterialsNone
		pw.preview.PresalesMaterials.KindLabel = label
		pw.previewDirty = true
	}
}

func (pw *presalesWorkflowState) isScoreQuestionBlocked() bool {
	if pw.isCurrentDeliveryWithdrawn() {
		return true
	}
	if pw.qa.active() && pw.qa.question.Kind == "score" && pw.qa.question.Score != nil && pw.goal != nil {
		targetID := strings.TrimSpace(pw.qa.question.Score.DeliveryID)
		if targetID != "" {
			for i := range pw.goal.Deliveries {
				d := pw.goal.Deliveries[i]
				if d.ID == targetID {
					dc := pwEffectiveDeliveryCheck(pw, &d)
					return pwIsDeliveryWithdrawn(&d, dc, pw.backendChanged)
				}
			}
		}
	}
	return false
}

func (pw *presalesWorkflowState) isCurrentDeliveryWithdrawn() bool {
	if pw.backendChanged {
		return true
	}
	latest := pwLatestDelivery(pw)
	dc := pwEffectiveDeliveryCheck(pw, latest)
	return pwIsDeliveryWithdrawn(latest, dc, pw.backendChanged)
}

// formatFenPlain 以精确十进制元格式化整数分（不含单位，用于表单预填回传 BudgetText）。
func formatFenPlain(fen int64) string {
	yuan := fen / 100
	rem := fen % 100
	if rem < 0 {
		rem = -rem
	}
	if rem == 0 {
		return fmt.Sprintf("%d", yuan)
	}
	if rem%10 == 0 {
		return fmt.Sprintf("%d.%d", yuan, rem/10)
	}
	return fmt.Sprintf("%d.%02d", yuan, rem)
}

// formatFenYuan 以精确整数分格式化单件预算（30000 -> "300 元"，30001 -> "300.01 元"），绝不用浮点舍入。
func formatFenYuan(fen int64, currency string) string {
	amount := formatFenPlain(fen)
	cur := strings.TrimSpace(currency)
	if cur == "" || strings.EqualFold(cur, "CNY") {
		return amount + " 元"
	}
	return cur + " " + amount
}

func formatLimitLabel(limit int) string {
	if limit <= 0 {
		return "（待澄清）"
	}
	return fmt.Sprintf("%d 款", limit)
}

func demandArgsFromOut(d *uiprotocol.PresalesDemandOut) *uiprotocol.PresalesDemandArgs {
	if d == nil {
		return nil
	}
	out := &uiprotocol.PresalesDemandArgs{
		Fit:            d.Fit,
		Operation:      d.Operation,
		RequestedStore: d.RequestedStore,
		Currency:       d.Currency,
		Limit:          d.Limit,
		Occasion:       d.Occasion,
		Preferences:    append([]string(nil), d.Preferences...),
		Constraints:    append([]string(nil), d.Constraints...),
		Explanation:    d.Explanation,
	}
	if d.BudgetFen != nil {
		v := *d.BudgetFen
		out.BudgetFen = &v
	}
	return out
}

func pwMissingFieldLabel(field string) string {
	switch strings.ToLower(strings.TrimSpace(field)) {
	case "styles":
		return "款号"
	case "chest_cm":
		return "净胸围"
	case "waist_cm":
		return "净腰围"
	case "primary_color":
		return "首选颜色"
	case "fit_quantity":
		return "购买件数"
	case "fit_each_quantity":
		return "每款件数"
	case "budget":
		return "单件预算"
	case "currency":
		return "币种"
	case "limit":
		return "推荐款数"
	case "occasion":
		return "使用场合"
	case "preferences":
		return "排序偏好"
	case "constraints":
		return "硬性条件"
	default:
		return SafeText(field)
	}
}

func pwReasonLabel(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "in_stock":
		return "当前可售"
	case "wrong_size_in_stock":
		return "其他尺码有货，尺码不符"
	case "stock_unknown":
		return "库存待核实"
	case "insufficient_stock":
		return "可售件数不足"
	case "fit_unresolved":
		return "净体围没有共同尺码"
	case "price_changed":
		return "商品变价"
	case "out_of_stock", "stock_changed":
		return "库存不足/缺货"
	case "off_sale":
		return "商品下架"
	case "source_expired", "expired":
		return "单店资料已过期"
	case "revision_drifted", "digest_mismatch":
		return "单店资料修订已变化"
	case "scope_mismatch", "cross_store":
		return "已切换店铺或跨店范围不符"
	case "access_denied", "revoked", "unauthorized":
		return "单店资料授权已撤销或无权访问"
	case "backend_changed":
		return "后台实例已重启或变化"
	case "no_match", "no_eligible_product":
		return "无合资格匹配商品"
	case "over_budget":
		return "超出预算"
	case "missing_budget":
		return "缺少单件预算"
	case "":
		return "事实或授权已失效"
	default:
		return SafeText(reason)
	}
}
