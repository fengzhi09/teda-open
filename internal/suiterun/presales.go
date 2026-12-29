package suiterun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

// PresalesDepsProvider 提供本次客服套件执行所需的受控依赖与可选关闭钩子。
type PresalesDepsProvider func(ctx context.Context) (deps presales.Deps, closeFn func() error, err error)

// PresalesOptions 控制单次客服执行或同业务重新尝试的可选参数。
type PresalesOptions struct {
	// InvocationID 标识同一业务请求；留空时默认使用 "presales:" + cmdID。
	// 同业务失败后使用新 cmdID 并绑定原 InvocationID，可保持命令幂等不可变且成功最多计 1 次。
	InvocationID string
	// Admit 是受信宿主的业务预留。只在正式范围校验通过且必要条件齐备时调用。
	Admit       func(context.Context, string, string) error
	SuiteTarget resource.SuiteTarget

	// Scope 是宿主实际授权的店铺、团队、品牌与预期资料修订边界。
	// 非 nil 且 SyntheticDemo=false 时进入正式单店条件流程：禁用固定 A 店通勤纯色模板，绝不静默回退演示数据。
	Scope *presales.AuthorizedScope

	// Demand 是显式传入的结构化顾客条件（预算/币种/数量/场合/偏好/硬性条件/需求解释/请求店铺/操作）。
	// 将与本目标 ask_user 已回答条件和可选模型语义解释按安全优先级合并并校验。
	Demand             *presales.CustomerDemand
	InterpretObjective bool
	VerifyEvidence     func(context.Context) error
	AllowStockRefresh  bool

	// AskPreferences 为 true 时，在必要条件齐备后若尚未确认偏好，则用多选题向客服确认偏好（可跳过）。
	AskPreferences bool

	// AskConstraints 为 true 时，在必要条件齐备后若尚未确认硬性条件，则用自由文本向客服确认（可留空跳过）。
	AskConstraints bool

	// ClarifyOptions 为单选/多选提问提供可替换的候选选项，留空则采用 SOP 默认候选项。
	ClarifyOptions *PresalesClarifyOptions
}

// Outcome 描述一次业务套件执行的可排查结果。
type Outcome struct {
	ResultID        string
	RunID           string
	InvocationID    string
	Revision        uint64
	Summary         string
	Status          presales.Status
	Reason          presales.Reason
	Denied          bool
	Replayed        bool
	Source          string
	SourceRevision  string
	SourceDigest    string
	Synthetic       bool
	QuestionID      string
	QuestionSubject string
	DeliveryID      string
	DeliveryVersion int
	Conflicts       []presales.Conflict
	FitQueries      []presales.FitQueryEvidence
	Demand          *presales.CustomerDemand
}

// ErrRunOutcomeUnknown 表示同命令关联的历史运行未收口且结果未知，不得沿旧命令重复执行。
var ErrRunOutcomeUnknown = errors.New("上次运行尚未收口且结果未知，系统未自动重试、未计入成功调用；请先核对当前目标的运行记录与交付记录，确认前禁止再次发起")

const (
	presalesDemoScope       = "合成演示：A 店通勤纯色裙，最多推荐 2 款、不凑数"
	presalesStartSummary    = "开始执行女装售前客服推荐（" + presalesDemoScope + "，不发消息/不交易）"
	presalesAskBudgetMsg    = "缺少单件预算，已发起客服预算问答（确认前未查询商品）。"
	presalesDefaultCustomer = "A 店 通勤纯色裙，最多推荐 2 款"
	presalesManifestKind    = "presales_manifest"
)

type goalLockEntry struct {
	ch   chan struct{}
	refs int
}

var presalesGoalLocks = struct {
	mu      sync.Mutex
	entries map[string]*goalLockEntry
}{
	entries: make(map[string]*goalLockEntry),
}

func acquirePresalesGoalLock(ctx context.Context, key string) (func(), error) {
	presalesGoalLocks.mu.Lock()
	entry := presalesGoalLocks.entries[key]
	if entry == nil {
		entry = &goalLockEntry{ch: make(chan struct{}, 1)}
		presalesGoalLocks.entries[key] = entry
	}
	entry.refs++
	presalesGoalLocks.mu.Unlock()

	releaseRef := func() {
		presalesGoalLocks.mu.Lock()
		if entry.refs--; entry.refs == 0 {
			delete(presalesGoalLocks.entries, key)
		}
		presalesGoalLocks.mu.Unlock()
	}
	select {
	case entry.ch <- struct{}{}:
		return func() { <-entry.ch; releaseRef() }, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

// RunPresales 按固定修订执行女装售前客服套件：
//  1. 缺必要条件时只经 SOP 澄清发起受信问答，不查商品、不计成功调用；
//  2. 条件齐备时登记 Run，执行取证/选款/起草/复核，原子落盘草稿与成功终态，再发起可跳过的 1-5 评分题；
//  3. 同一 command_id 重复确认严格复用既有终态、不再查货创建交付、不覆盖原终态；
//  4. 任何失败、取消、被拒或结果未知都不计入 SuccessfulCalls。
func RunPresales(ctx context.Context, st *goalbook.Store, g goalbook.Goal, cmdID string, provider PresalesDepsProvider) (Outcome, error) {
	return RunPresalesWithOptions(ctx, st, g, cmdID, PresalesOptions{}, provider)
}

// RunPresalesWithOptions 支持显式绑定原 InvocationID、正式单店 Scope 与结构化顾客条件执行。
func RunPresalesWithOptions(ctx context.Context, st *goalbook.Store, g goalbook.Goal, cmdID string, opts PresalesOptions, provider PresalesDepsProvider) (Outcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if provider == nil {
		return Outcome{}, errors.New("未配置客服套件依赖提供器")
	}
	cmdID = strings.TrimSpace(cmdID)
	if st == nil || strings.TrimSpace(g.ID) == "" || cmdID == "" {
		return Outcome{}, fmt.Errorf("%w: store, goal_id and command_id are required", goalbook.ErrInvalidInput)
	}
	unlock, err := acquirePresalesGoalLock(ctx, st.Dir()+"\x00"+g.ID)
	if err != nil {
		return Outcome{}, err
	}
	defer unlock()

	invID := strings.TrimSpace(opts.InvocationID)
	if invID == "" {
		invID = "presales:" + cmdID
	}

	structured := isStructuredPresalesMode(opts)
	if structured {
		return runStructuredPresales(ctx, st, g, cmdID, invID, opts, provider)
	}

	budgetFen, hasBudget := ExtractValidBudgetFen(g)
	ctxDigest := presalesContextDigest(g, invID, budgetFen, hasBudget)

	// 先查既有命令收据：严格区分命令重放与新命令，避免重放路径触发外部查询或覆盖原终态。
	if existingRec, recErr := st.GetReceipt(cmdID); recErr == nil {
		return replayPresalesCommand(st, g, cmdID, invID, ctxDigest, hasBudget, existingRec)
	} else if !errors.Is(recErr, goalbook.ErrNotFound) {
		return Outcome{}, recErr
	}

	stored, err := st.GetGoal(g.ID)
	if err != nil {
		return Outcome{}, err
	}
	if err := verifySnapshotMatchesStored(stored, g, budgetFen, hasBudget); err != nil {
		return Outcome{}, err
	}
	if hasBudget {
		if reused, ok, invErr := inspectInvocationHistory(st, stored, invID); invErr != nil || ok {
			return reused, invErr
		}
	}

	deps, closeFn, err := provider(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if closeFn != nil {
		defer closeFn()
	}
	// 正式非演示数据源未提供授权 Scope 时绝不静默套用 A 店通勤纯色演示模板。
	if !deps.AllowSynthetic {
		return Outcome{
			InvocationID: invID, Revision: stored.Revision,
			Status: presales.StatusBlocked, Reason: presales.ReasonScopeMismatch,
			Summary: "正式店铺资料模式必须提供实际授权的店铺与团队信息（PresalesOptions.Scope），禁止静默回退到合成演示模板。",
		}, fmt.Errorf("%w: 正式店铺资料模式必须提供授权 Scope，禁止回退演示模板", presales.ErrStoreScope)
	}

	req := buildPresalesRequest(g, invID, budgetFen)
	if !hasBudget {
		res, runErr := presales.Run(ctx, req, deps)
		if runErr != nil {
			return Outcome{}, runErr
		}
		if res.Status != presales.StatusAskUser || res.Ask == nil {
			return Outcome{}, fmt.Errorf("缺预算时未返回预期澄清问题，实际状态=%s", res.Status)
		}
		return askBudgetQuestion(st, g, cmdID, invID, ctxDigest, res.Ask.Purpose, false)
	}

	return executePresalesRun(ctx, st, g, cmdID, invID, ctxDigest, buildPresalesStartRun(g, cmdID, invID, ctxDigest), req, deps, nil, false)
}

func isStructuredPresalesMode(opts PresalesOptions) bool {
	return opts.Scope != nil || opts.Demand != nil || opts.AskPreferences || opts.AskConstraints || opts.ClarifyOptions != nil
}

func runStructuredPresales(
	ctx context.Context,
	st *goalbook.Store,
	g goalbook.Goal,
	cmdID, invID string,
	opts PresalesOptions,
	provider PresalesDepsProvider,
) (Outcome, error) {
	stored, err := st.GetGoal(g.ID)
	if err != nil {
		return Outcome{}, err
	}
	qState := ExtractPresalesConditions(g)
	storedState := ExtractPresalesConditions(stored)

	// 先核验既有命令重放（在调用 provider 之前尽量快速识别重放；正式运行仍由调用方注入已核权 provider）。
	if existingRec, recErr := st.GetReceipt(cmdID); recErr == nil {
		return replayStructuredPresalesCommand(st, stored, g, cmdID, invID, opts, qState, storedState, existingRec)
	} else if !errors.Is(recErr, goalbook.ErrNotFound) {
		return Outcome{}, recErr
	}

	if err := verifyStructuredSnapshotMatchesStored(stored, g, qState, storedState); err != nil {
		return Outcome{}, err
	}

	deps, closeFn, err := provider(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if closeFn != nil {
		defer closeFn()
	}

	authScope, err := resolveAuthorizedScope(opts.Scope, deps)
	if err != nil {
		return Outcome{
			InvocationID: invID, Revision: stored.Revision,
			Status: presales.StatusBlocked, Reason: presales.ReasonScopeMismatch,
			Summary: err.Error(),
		}, err
	}

	words := strings.TrimSpace(g.Objective)
	if words == "" && !opts.InterpretObjective {
		words = strings.TrimSpace(g.Title)
	}
	demandInput := presales.DemandInput{
		CustomerWords:      words,
		InterpretObjective: opts.InterpretObjective,
		AuthorizedStore:    authScope.Store,
		AuthorizedTeam:     authScope.Team,
		CurrencyHint:       authScope.DefaultCurrency,
	}
	if opts.ClarifyOptions != nil {
		for _, o := range opts.ClarifyOptions.OccasionOptions {
			demandInput.AllowedOccasions = append(demandInput.AllowedOccasions, o.ID)
		}
		for _, o := range opts.ClarifyOptions.PreferenceOptions {
			if o.ID != presalesNoneOptionID {
				demandInput.AllowedTags = append(demandInput.AllowedTags, o.ID)
			}
		}
	}

	demand, err := presales.ResolveCustomerDemand(ctx, authScope, opts.Demand, &qState.Demand, deps.DemandInterpreter, demandInput)
	if err != nil {
		return Outcome{
			InvocationID: invID, Revision: stored.Revision,
			Status: presales.StatusBlocked, Reason: presales.ReasonDemandInvalid,
			Summary: err.Error(),
		}, err
	}
	if demand.CustomerWords == "" && !opts.InterpretObjective {
		demand.CustomerWords = words
	}
	if demand.Currency == "" && authScope.DefaultCurrency != "" && !slices.Contains(demand.Ambiguities, "currency") {
		demand.Currency = authScope.DefaultCurrency
	}

	ctxDigest := presalesFullContextDigest(g, invID, authScope, demand, qState)
	req := buildScopedPresalesRequest(g, invID, authScope, demand)
	req.AllowStockRefresh = opts.AllowStockRefresh

	// 1. 明确受禁操作（发送/下单/售后）或显式跨店请求：直接登记运行并零查货拒绝，不发问、不查货、不交付。
	if (req.Operation != "" && req.Operation != presales.OpRecommend) ||
		(req.RequestedStore != "" && req.RequestedStore != req.Store) {
		if reused, ok, invErr := inspectInvocationHistory(st, stored, invID); invErr != nil || ok {
			return reused, invErr
		}
		startIn := buildScopedPresalesStartRun(g, cmdID, invID, ctxDigest, authScope, demand)
		return executePresalesRun(ctx, st, g, cmdID, invID, ctxDigest, startIn, req, deps, &demand, true)
	}

	// 2. 检查必要条件（预算/币种/数量/场合），经 presales.Run 校验总纲与 clarify.md 且零查货。
	if needsNecessaryClarify(req) {
		res, runErr := presales.Run(ctx, req, deps)
		if runErr != nil {
			return Outcome{
				InvocationID: invID, Revision: stored.Revision,
				Status: res.Status, Reason: res.Reason, Summary: res.Summary, Demand: &demand,
			}, runErr
		}
		if res.Status != presales.StatusAskUser || res.Ask == nil {
			return Outcome{}, fmt.Errorf("缺条件时未返回预期澄清问题，实际状态=%s", res.Status)
		}
		spec, msg, specErr := buildClarifyQuestionSpec(g, res.Reason, res.Ask, opts, true)
		if specErr != nil {
			return Outcome{}, specErr
		}
		return askClarifyQuestion(st, g, cmdID, invID, ctxDigest, spec, res.Reason, msg, &demand, false)
	}

	// 3. 检查可选澄清项（多选偏好 / 自由文本硬性条件），同样先校验总纲与 clarify.md，零查货。
	if opts.AskPreferences && len(demand.Preferences) == 0 && !qState.PreferencesAnswered {
		if _, err := presales.VerifyClarifySOP(ctx, req, deps); err != nil {
			return Outcome{
				InvocationID: invID, Revision: stored.Revision,
				Status: presales.StatusBlocked, Reason: presales.ReasonDocUnavailable, Summary: err.Error(), Demand: &demand,
			}, err
		}
		spec, msg := buildOptionalClarifyQuestionSpec(g, PresalesPreferenceSubject, opts)
		return askClarifyQuestion(st, g, cmdID, invID, ctxDigest, spec, "", msg, &demand, false)
	}
	if opts.AskConstraints && len(demand.Constraints) == 0 && !qState.ConstraintsAnswered {
		if _, err := presales.VerifyClarifySOP(ctx, req, deps); err != nil {
			return Outcome{
				InvocationID: invID, Revision: stored.Revision,
				Status: presales.StatusBlocked, Reason: presales.ReasonDocUnavailable, Summary: err.Error(), Demand: &demand,
			}, err
		}
		spec, msg := buildOptionalClarifyQuestionSpec(g, PresalesConstraintSubject, opts)
		return askClarifyQuestion(st, g, cmdID, invID, ctxDigest, spec, "", msg, &demand, false)
	}

	// 4. 条件齐备：校验 InvocationID 跨目标复用，登记 Run 并执行完整取证/选款/起草/复核。
	if reused, ok, invErr := inspectInvocationHistory(st, stored, invID); invErr != nil || ok {
		return reused, invErr
	}
	if opts.VerifyEvidence != nil {
		if err := opts.VerifyEvidence(ctx); err != nil {
			return Outcome{}, err
		}
	}
	if opts.Admit != nil && !authScope.SyntheticDemo {
		if err := opts.Admit(ctx, invID, ctxDigest); err != nil {
			return Outcome{}, err
		}
	}
	startIn := buildScopedPresalesStartRun(g, cmdID, invID, ctxDigest, authScope, demand)
	startIn.SuiteTarget = opts.SuiteTarget
	return executePresalesRun(ctx, st, g, cmdID, invID, ctxDigest, startIn, req, deps, &demand, true)
}

func resolveAuthorizedScope(scope *presales.AuthorizedScope, deps presales.Deps) (presales.AuthorizedScope, error) {
	if scope == nil {
		if !deps.AllowSynthetic {
			return presales.AuthorizedScope{}, fmt.Errorf("%w: 正式店铺资料模式必须提供实际授权的店铺与团队 Scope，禁止回退演示", presales.ErrStoreScope)
		}
		return presales.AuthorizedScope{
			Store: "A", Team: "T1", DefaultCurrency: "CNY", SyntheticDemo: true,
		}, nil
	}
	if err := scope.Validate(); err != nil {
		return presales.AuthorizedScope{}, err
	}
	if !scope.SyntheticDemo && deps.AllowSynthetic {
		return presales.AuthorizedScope{}, fmt.Errorf("%w: 正式授权店铺 %q 禁止接入合成演示数据源", presales.ErrStoreScope, scope.Store)
	}
	if scope.SyntheticDemo && !deps.AllowSynthetic {
		return presales.AuthorizedScope{}, fmt.Errorf("%w: 声明为演示模式但数据源未开启显式演示许可", presales.ErrStoreScope)
	}
	return *scope, nil
}

func needsNecessaryClarify(req presales.Request) bool {
	if len(req.Fit.Missing()) > 0 {
		return true
	}
	if req.Fit != nil && req.Fit.ReadOnlyStock && req.Fit.AskedSize != "" {
		return req.RequireOccasion && strings.TrimSpace(req.Occasion) == ""
	}
	return req.BudgetFen == nil || strings.TrimSpace(req.Currency) == "" || req.Limit <= 0 ||
		(req.RequireOccasion && strings.TrimSpace(req.Occasion) == "")
}

func executePresalesRun(
	ctx context.Context,
	st *goalbook.Store,
	g goalbook.Goal,
	cmdID, invID, ctxDigest string,
	startIn goalbook.StartRunInput,
	req presales.Request,
	deps presales.Deps,
	demand *presales.CustomerDemand,
	structured bool,
) (Outcome, error) {
	startedGoal, startRec, err := st.StartRun(startIn)
	if err != nil {
		return Outcome{}, err
	}
	if startRec.Replayed {
		if structured {
			return replayExistingRunStructured(startedGoal, g, cmdID, startRec)
		}
		return replayExistingRun(startedGoal, g, cmdID, startRec)
	}
	exec := &presalesExec{st: st, goalID: g.ID, cmdID: cmdID, invID: invID, runID: startRec.ResultID, rev: startedGoal.Revision, demand: demand}
	if startedGoal, err = exec.closeStaleRuns(startedGoal); err != nil {
		return Outcome{}, err
	}

	res, runErr := presales.Run(ctx, req, deps)
	if runErr != nil || res.Status != presales.StatusDraft || res.Draft == nil {
		return exec.exitFailed(ctx, startedGoal, res, runErr)
	}

	delivery := buildPresalesDelivery(exec.runID, invID, req, res)
	if res.Evidence != nil && len(res.Evidence.Gaps) == 0 {
		goalbook.SealPresalesDraft(&delivery)
	}
	finSummary := buildPresalesFinishSummary(req, res)
	if err := ctx.Err(); err != nil {
		res.Status, res.Reason, res.Summary = presales.StatusNeedsEvidence, presales.ReasonSourceError, "交付前已取消本次核实。"
		return exec.exitFailed(ctx, startedGoal, res, err)
	}
	finGoal, finRec, err := exec.finishRun(exec.runID, ":finish", "succeeded", finSummary, string(presales.StatusDraft), "", &delivery)
	if err != nil {
		const msg = "交付物与成功终态提交失败，已终止本次运行。"
		_, _, _ = exec.finishRun(exec.runID, ":finish-err", "failed", msg, string(presales.StatusBlocked), err.Error(), nil)
		return exec.outcome(exec.runID, presales.StatusBlocked, presales.ReasonSourceError, msg, res, "", 0, false), err
	}
	exec.rev = finGoal.Revision
	deliveryID := finRec.ResultID
	deliveryVersion := 1
	if d, ok := findLast(finGoal.Deliveries, func(d goalbook.Delivery) bool { return d.ID == deliveryID }); ok {
		deliveryVersion = d.Version
	}
	exec.askScore(res, deliveryID, deliveryVersion)
	return exec.outcome(deliveryID, presales.StatusDraft, "", finSummary, res, deliveryID, deliveryVersion, false), nil
}

// presalesExec 封装单次有预算运行的持久化写回、错误收口、撤稿与评分题发起。
type presalesExec struct {
	st     *goalbook.Store
	goalID string
	cmdID  string
	invID  string
	runID  string
	rev    uint64
	demand *presales.CustomerDemand
}

func (e *presalesExec) outcome(resultID string, status presales.Status, reason presales.Reason, summary string, res presales.Result, dlvID string, dlvVer int, replayed bool) Outcome {
	out := Outcome{
		ResultID: resultID, RunID: e.runID, InvocationID: e.invID, Revision: e.rev,
		Summary: summary, Status: status, Reason: reason,
		Denied: status == presales.StatusDenied, Replayed: replayed,
		DeliveryID: dlvID, DeliveryVersion: dlvVer,
	}
	if e.demand != nil {
		cp := e.demand.Clone()
		out.Demand = &cp
	}
	if res.Evidence != nil {
		out.Source = res.Evidence.Source
		out.SourceRevision = res.Evidence.Revision
		out.SourceDigest = res.Evidence.SourceDigest
		out.Synthetic = res.Evidence.Synthetic
		out.Conflicts = slices.Clone(res.Evidence.Conflicts)
		out.FitQueries = slices.Clone(res.Evidence.FitQueries)
	} else if res.Draft != nil {
		out.Synthetic = res.Draft.Synthetic
	}
	return out
}

func (e *presalesExec) finishRun(runID, cmdSuffix, status, summary, outcomeStatus, outcomeErr string, delivery *goalbook.Delivery) (goalbook.Goal, goalbook.CommandReceipt, error) {
	return e.st.FinishRun(goalbook.FinishRunInput{
		CommandMeta:    goalbook.CommandMeta{CommandID: e.cmdID + cmdSuffix, ExpectedRevision: e.rev},
		GoalID:         e.goalID,
		RunID:          runID,
		Status:         status,
		Summary:        summary,
		OutcomeStatus:  outcomeStatus,
		OutcomeError:   outcomeErr,
		Delivery:       delivery,
		SupersedePrior: delivery != nil,
	})
}

func (e *presalesExec) closeStaleRuns(g goalbook.Goal) (goalbook.Goal, error) {
	updated := g
	for _, r := range g.Runs {
		if r.RunID == e.runID || r.InvocationID != e.invID || r.Status != "running" {
			continue
		}
		closed, _, err := e.finishRun(r.RunID, ":close-unknown:"+r.RunID, "unknown",
			"先前同业务运行未收口，已标记为 unknown 并由独立新尝试接续。",
			string(presales.StatusBlocked), ErrRunOutcomeUnknown.Error(), nil)
		if err != nil {
			return updated, err
		}
		updated, e.rev = closed, closed.Revision
	}
	return updated, nil
}

func (e *presalesExec) exitFailed(ctx context.Context, started goalbook.Goal, res presales.Result, runErr error) (Outcome, error) {
	finishStatus := "failed"
	if errors.Is(runErr, context.Canceled) || ctx.Err() != nil {
		finishStatus = "canceled"
	} else if res.Status == presales.StatusDenied {
		finishStatus = "denied"
	}
	summary, errText := strings.TrimSpace(res.Summary), ""
	if runErr != nil {
		errText = runErr.Error()
		if summary == "" {
			summary = "售前客服执行未通过：" + errText
		}
	}
	if summary == "" {
		summary = "售前客服执行未生成合格草稿。"
	}
	finGoal, _, finErr := e.finishRun(e.runID, ":finish", finishStatus, summary, string(res.Status), errText, nil)
	prior := started
	if finErr == nil {
		e.rev, prior = finGoal.Revision, finGoal
	}
	if wErr := e.withdrawDrafts(prior, res.Status, res.Reason, summary); runErr == nil {
		runErr = wErr
	}
	if runErr == nil {
		runErr = finErr
	}
	return e.outcome(e.runID, res.Status, res.Reason, summary, res, "", 0, false), runErr
}

func (e *presalesExec) withdrawDrafts(prior goalbook.Goal, status presales.Status, reason presales.Reason, summary string) error {
	for i, d := range prior.Deliveries {
		if d.Kind != "presales_draft" || (d.Status != goalbook.DeliveryReady && d.Status != goalbook.DeliveryDraft) {
			continue
		}
		withdrawn, _, err := e.st.WithdrawDelivery(goalbook.WithdrawDeliveryInput{
			CommandMeta: goalbook.CommandMeta{CommandID: fmt.Sprintf("%s:withdraw:%d", e.cmdID, i), ExpectedRevision: e.rev},
			GoalID:      e.goalID,
			DeliveryID:  d.ID,
			Reason:      fmt.Sprintf("本次复核未通过（%s/%s），旧稿已撤回：%s", status, reason, summary),
		})
		if err != nil {
			return err
		}
		e.rev = withdrawn.Revision
	}
	return nil
}

func (e *presalesExec) askScore(res presales.Result, deliveryID string, deliveryVersion int) {
	sp := res.ScorePrompt()
	if sp == nil {
		return
	}
	spec := goalbook.QuestionSpec{
		Subject:   PresalesScoreSubject,
		RequestID: fmt.Sprintf("presales-score:%s:%s", e.goalID, deliveryID),
		Kind:      goalbook.QuestionScore,
		Prompt:    sp.Prompt,
		Purpose:   "收集对本次售前回复草稿的满意度评分（1-5 分，可跳过）",
		Score: &goalbook.ScoreSpec{
			Min: sp.Min, Max: sp.Max, Step: sp.Step, AllowSkip: sp.AllowSkip, Labels: sp.Labels,
			DeliveryID: deliveryID, DeliveryVersion: deliveryVersion, RaterKind: goalbook.RaterCustomerService,
		},
	}
	if scored, _, err := e.st.Ask(presalesAskInput(e.goalID, e.cmdID+":score", e.rev, "", spec)); err == nil {
		e.rev = scored.Revision
	}
}

func presalesAskInput(goalID, cmdID string, rev uint64, ctxDigest string, spec goalbook.QuestionSpec) goalbook.AskInput {
	return goalbook.AskInput{
		CommandMeta:   goalbook.CommandMeta{CommandID: cmdID, ExpectedRevision: rev},
		GoalID:        goalID,
		ContextDigest: ctxDigest,
		TrustedHost:   true,
		QuestionSpec:  spec,
	}
}

func askBudgetQuestion(st *goalbook.Store, g goalbook.Goal, cmdID, invID, ctxDigest, purpose string, checkAuth bool) (Outcome, error) {
	spec := goalbook.QuestionSpec{
		Subject:   PresalesBudgetSubject,
		RequestID: fmt.Sprintf("presales-budget:%s:%d", g.ID, g.SpecRevision),
		Kind:      goalbook.QuestionText,
		Prompt:    "请输入每件最高预算（人民币元，例如 300 或 299.50，预算未知前不查询商品）：",
		MinLength: 1, MaxLength: 32, Purpose: purpose,
	}
	return askClarifyQuestion(st, g, cmdID, invID, ctxDigest, spec, presales.ReasonMissingBudget, presalesAskBudgetMsg, nil, checkAuth)
}

func askClarifyQuestion(
	st *goalbook.Store,
	g goalbook.Goal,
	cmdID, invID, ctxDigest string,
	spec goalbook.QuestionSpec,
	reason presales.Reason,
	summary string,
	demand *presales.CustomerDemand,
	checkAuth bool,
) (Outcome, error) {
	updated, rec, err := st.Ask(presalesAskInput(g.ID, cmdID, g.Revision, ctxDigest, spec))
	if err != nil {
		return Outcome{}, err
	}
	if checkAuth && !sameGoalAuthContext(updated, g) {
		return Outcome{}, fmt.Errorf("%w: 目标规格或套件已变更，不得沿旧命令 %q 重放", goalbook.ErrConflict, cmdID)
	}
	out := Outcome{
		ResultID: rec.ResultID, InvocationID: invID, Revision: updated.Revision,
		Summary: summary, Status: presales.StatusAskUser, Reason: reason,
		QuestionID: rec.ResultID, QuestionSubject: spec.Subject,
		Replayed: checkAuth || rec.Replayed,
	}
	if demand != nil {
		cp := demand.Clone()
		out.Demand = &cp
	}
	return out, nil
}

func replayPresalesCommand(st *goalbook.Store, g goalbook.Goal, cmdID, invID, ctxDigest string, hasBudget bool, existingRec goalbook.CommandReceipt) (Outcome, error) {
	wantOp := "start_run"
	if !hasBudget {
		wantOp = "ask_question"
	}
	if existingRec.TargetID != g.ID || existingRec.Operation != wantOp {
		return Outcome{}, fmt.Errorf("%w: %q", goalbook.ErrIdempotencyMismatch, cmdID)
	}
	if !hasBudget {
		stored, err := st.GetGoal(g.ID)
		if err != nil {
			return Outcome{}, err
		}
		return askBudgetQuestion(st, g, cmdID, invID, ctxDigest, findQuestionPurpose(stored, existingRec.ResultID), true)
	}
	startedGoal, startRec, err := st.StartRun(buildPresalesStartRun(g, cmdID, invID, ctxDigest))
	if err != nil {
		return Outcome{}, err
	}
	return replayExistingRun(startedGoal, g, cmdID, startRec)
}

func replayStructuredPresalesCommand(
	st *goalbook.Store,
	stored, g goalbook.Goal,
	cmdID, invID string,
	opts PresalesOptions,
	qState, storedState PresalesConditionState,
	existingRec goalbook.CommandReceipt,
) (Outcome, error) {
	if existingRec.TargetID != g.ID {
		return Outcome{}, fmt.Errorf("%w: %q", goalbook.ErrIdempotencyMismatch, cmdID)
	}
	switch existingRec.Operation {
	case "ask_question":
		if stored.PendingQuestion == nil || stored.PendingQuestion.ID != existingRec.ResultID {
			return Outcome{}, fmt.Errorf("%w: 命令 %q 关联的澄清问题已结束，请使用新 command_id 续跑", goalbook.ErrIdempotencyMismatch, cmdID)
		}
		if !sameGoalAuthContext(stored, g) || stored.PendingQuestion.SpecRevision != stored.SpecRevision {
			return Outcome{}, fmt.Errorf("%w: 目标规格或套件已变更，不得沿旧命令 %q 重放", goalbook.ErrConflict, cmdID)
		}
		return Outcome{
			ResultID: existingRec.ResultID, InvocationID: invID, Revision: stored.Revision,
			Summary: "等待客服回答当前澄清问题（沿原命令重放）。", Status: presales.StatusAskUser,
			QuestionID: existingRec.ResultID, QuestionSubject: stored.PendingQuestion.Subject, Replayed: true,
		}, nil
	case "start_run":
		run, ok := findLast(stored.Runs, func(r goalbook.RunRecord) bool { return r.RunID == existingRec.ResultID })
		if !ok || run.SuiteTarget != opts.SuiteTarget {
			return Outcome{}, fmt.Errorf("%w: pinned suite changed for %q", goalbook.ErrConflict, cmdID)
		}
		if !sameGoalAuthContext(stored, g) || !sameConditionState(storedState, qState) {
			return Outcome{}, fmt.Errorf("%w: 目标规格、套件或顾客条件已变更，不得沿旧命令 %q 重放", goalbook.ErrConflict, cmdID)
		}
		return replayExistingRunStructured(stored, g, cmdID, existingRec)
	default:
		return Outcome{}, fmt.Errorf("%w: %q", goalbook.ErrIdempotencyMismatch, cmdID)
	}
}

func replayExistingRun(stored, reqGoal goalbook.Goal, cmdID string, startRec goalbook.CommandReceipt) (Outcome, error) {
	idx := slices.IndexFunc(stored.Runs, func(r goalbook.RunRecord) bool { return r.RunID == startRec.ResultID })
	if idx < 0 {
		return Outcome{}, fmt.Errorf("%w: missing run %q for command %q", goalbook.ErrCorrupt, startRec.ResultID, cmdID)
	}
	run := stored.Runs[idx]
	reqBudget, reqHas := ExtractValidBudgetFen(reqGoal)
	storedBudget, storedHas := ExtractValidBudgetFen(stored)
	if !sameGoalAuthContext(stored, reqGoal) || !runMatchesGoalAuth(stored, run) || reqHas != storedHas || !samePtr(reqBudget, storedBudget) {
		return Outcome{
			ResultID: run.RunID, RunID: run.RunID, InvocationID: run.InvocationID, Revision: stored.Revision,
			Summary: "目标规格、套件或预算已变更，拒绝沿旧命令授权重放。", Status: presales.StatusBlocked,
		}, fmt.Errorf("%w: 目标规格、套件或预算已变更，不得沿旧命令 %q 重放", goalbook.ErrConflict, cmdID)
	}
	return outcomeFromRunRecord(stored, run, true)
}

func replayExistingRunStructured(stored, reqGoal goalbook.Goal, cmdID string, startRec goalbook.CommandReceipt) (Outcome, error) {
	idx := slices.IndexFunc(stored.Runs, func(r goalbook.RunRecord) bool { return r.RunID == startRec.ResultID })
	if idx < 0 {
		return Outcome{}, fmt.Errorf("%w: missing run %q for command %q", goalbook.ErrCorrupt, startRec.ResultID, cmdID)
	}
	run := stored.Runs[idx]
	if !sameGoalAuthContext(stored, reqGoal) || !runMatchesGoalAuth(stored, run) {
		return Outcome{
			ResultID: run.RunID, RunID: run.RunID, InvocationID: run.InvocationID, Revision: stored.Revision,
			Summary: "目标规格或套件已变更，拒绝沿旧命令授权重放。", Status: presales.StatusBlocked,
		}, fmt.Errorf("%w: 目标规格或套件已变更，不得沿旧命令 %q 重放", goalbook.ErrConflict, cmdID)
	}
	return outcomeFromRunRecord(stored, run, true)
}

func outcomeFromRunRecord(stored goalbook.Goal, run goalbook.RunRecord, replayed bool) (Outcome, error) {
	out := Outcome{
		ResultID: run.RunID, RunID: run.RunID, InvocationID: run.InvocationID,
		Revision: stored.Revision, Summary: run.Summary, Replayed: replayed,
	}
	switch run.Status {
	case "succeeded":
		if dlv, ok := findLast(stored.Deliveries, func(d goalbook.Delivery) bool { return d.RunID == run.RunID }); ok {
			out.ResultID = dlv.ID
			out.DeliveryID = dlv.ID
			out.DeliveryVersion = dlv.Version
			out.SourceRevision = dlv.SourceRevision
			out.SourceDigest = dlv.SourceDigest
			if manifest, ok := parseDeliveryManifest(dlv); ok {
				out.FitQueries = manifest.FitQueries
			}
		}
		out.Status = presales.StatusDraft
		return out, nil
	case "running":
		out.Summary, out.Status = ErrRunOutcomeUnknown.Error()+"。", presales.StatusBlocked
		return out, ErrRunOutcomeUnknown
	default:
		out.Status = presales.Status(run.OutcomeStatus)
		if out.Status == "" {
			out.Status = presales.StatusBlocked
			if run.Status == "denied" {
				out.Status = presales.StatusDenied
			}
		}
		out.Denied = run.Status == "denied" || out.Status == presales.StatusDenied
		switch {
		case run.Status == "unknown":
			return out, ErrRunOutcomeUnknown
		case run.OutcomeError != "" && run.Status == "canceled":
			return out, fmt.Errorf("%w: %s", context.Canceled, run.OutcomeError)
		case run.OutcomeError != "":
			return out, errors.New(run.OutcomeError)
		case run.OutcomeStatus == "" && (run.Status == "failed" || run.Status == "canceled"):
			return out, fmt.Errorf("售前客服历史运行 %s 已以 %s 结束：%s", run.RunID, run.Status, run.Summary)
		}
		return out, nil
	}
}

func inspectInvocationHistory(st *goalbook.Store, stored goalbook.Goal, invID string) (Outcome, bool, error) {
	allGoals, err := st.ListGoals(goalbook.GoalFilter{})
	if err != nil {
		return Outcome{}, false, err
	}
	for _, other := range allGoals {
		if other.ID != stored.ID && slices.ContainsFunc(other.Runs, func(r goalbook.RunRecord) bool { return r.InvocationID == invID }) {
			return Outcome{}, false, fmt.Errorf("%w: invocation_id %q already bound to goal %q", goalbook.ErrIdempotencyMismatch, invID, other.ID)
		}
	}
	var succeeded *goalbook.RunRecord
	for i := range stored.Runs {
		if stored.Runs[i].InvocationID != invID {
			continue
		}
		if !runMatchesGoalAuth(stored, stored.Runs[i]) {
			return Outcome{}, false, fmt.Errorf("%w: 目标规格或套件已变更，不得沿旧业务标识 %q 重新尝试", goalbook.ErrConflict, invID)
		}
		if stored.Runs[i].Status == "succeeded" {
			succeeded = &stored.Runs[i]
		}
	}
	if succeeded != nil {
		out, err := outcomeFromRunRecord(stored, *succeeded, true)
		return out, true, err
	}
	return Outcome{}, false, nil
}

func verifySnapshotMatchesStored(stored, provided goalbook.Goal, providedBudget *int64, providedHas bool) error {
	storedBudget, storedHas := ExtractValidBudgetFen(stored)
	for _, chk := range []struct {
		bad bool
		msg string
	}{
		{provided.Revision > 0 && provided.Revision != stored.Revision, fmt.Sprintf("goal %q expected revision %d, current %d", stored.ID, provided.Revision, stored.Revision)},
		{!sameGoalAuthContext(stored, provided), "目标快照规格或套件与当前已持久状态不一致，请刷新后重试"},
		{strings.TrimSpace(provided.Title) != strings.TrimSpace(stored.Title) || strings.TrimSpace(provided.Objective) != strings.TrimSpace(stored.Objective), "目标快照内容与当前已持久状态不一致，请刷新后重试"},
		{storedHas != providedHas || !samePtr(storedBudget, providedBudget), "目标快照预算与当前已持久状态不一致，请刷新后重试"},
	} {
		if chk.bad {
			return fmt.Errorf("%w: %s", goalbook.ErrConflict, chk.msg)
		}
	}
	return nil
}

func verifyStructuredSnapshotMatchesStored(stored, provided goalbook.Goal, providedState, storedState PresalesConditionState) error {
	for _, chk := range []struct {
		bad bool
		msg string
	}{
		{provided.Revision > 0 && provided.Revision != stored.Revision, fmt.Sprintf("goal %q expected revision %d, current %d", stored.ID, provided.Revision, stored.Revision)},
		{!sameGoalAuthContext(stored, provided), "目标快照规格或套件与当前已持久状态不一致，请刷新后重试"},
		{strings.TrimSpace(provided.Title) != strings.TrimSpace(stored.Title) || strings.TrimSpace(provided.Objective) != strings.TrimSpace(stored.Objective), "目标快照内容与当前已持久状态不一致，请刷新后重试"},
		{!sameConditionState(storedState, providedState), "目标快照顾客条件与当前已持久状态不一致，请刷新后重试"},
	} {
		if chk.bad {
			return fmt.Errorf("%w: %s", goalbook.ErrConflict, chk.msg)
		}
	}
	return nil
}

func sameConditionState(a, b PresalesConditionState) bool {
	return a.PreferencesAnswered == b.PreferencesAnswered &&
		a.ConstraintsAnswered == b.ConstraintsAnswered &&
		a.Demand.Currency == b.Demand.Currency &&
		a.Demand.Limit == b.Demand.Limit &&
		a.Demand.Occasion == b.Demand.Occasion &&
		samePtr(a.Demand.BudgetFen, b.Demand.BudgetFen) &&
		slices.Equal(a.Demand.Preferences, b.Demand.Preferences) &&
		slices.Equal(a.Demand.Constraints, b.Demand.Constraints)
}

func sameGoalAuthContext(stored, provided goalbook.Goal) bool {
	return (provided.SpecRevision == 0 || stored.SpecRevision == provided.SpecRevision) && suiteKey(stored.Suite) == suiteKey(provided.Suite)
}

func runMatchesGoalAuth(stored goalbook.Goal, run goalbook.RunRecord) bool {
	return (run.SpecRevision == 0 || stored.SpecRevision == run.SpecRevision) &&
		(run.SuiteID == "" || suiteKey(stored.Suite) == [2]string{run.SuiteID, run.SuiteRevision})
}

func suiteKey(s *goalbook.SuiteBinding) [2]string {
	if s == nil {
		return [2]string{}
	}
	return [2]string{strings.TrimSpace(s.SuiteID), strings.TrimSpace(s.SuiteRevision)}
}

func samePtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func findLast[T any](items []T, match func(T) bool) (T, bool) {
	for i := len(items) - 1; i >= 0; i-- {
		if match(items[i]) {
			return items[i], true
		}
	}
	var zero T
	return zero, false
}

func presalesContextDigest(g goalbook.Goal, invID string, budgetFen *int64, hasBudget bool) string {
	sk := suiteKey(g.Suite)
	b, _ := json.Marshal(struct {
		GoalID        string `json:"goal_id"`
		GoalRevision  uint64 `json:"goal_revision"`
		SpecRevision  uint64 `json:"spec_revision"`
		Title         string `json:"title"`
		Objective     string `json:"objective"`
		SuiteID       string `json:"suite_id"`
		SuiteRevision string `json:"suite_revision"`
		HasBudget     bool   `json:"has_budget"`
		BudgetFen     *int64 `json:"budget_fen,omitempty"`
		InvocationID  string `json:"invocation_id"`
	}{
		g.ID, g.Revision, g.SpecRevision, strings.TrimSpace(g.Title), strings.TrimSpace(g.Objective),
		sk[0], sk[1], hasBudget, budgetFen, invID,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func presalesFullContextDigest(
	g goalbook.Goal,
	invID string,
	scope presales.AuthorizedScope,
	demand presales.CustomerDemand,
	qState PresalesConditionState,
) string {
	sk := suiteKey(g.Suite)
	b, _ := json.Marshal(struct {
		GoalID        string                   `json:"goal_id"`
		GoalRevision  uint64                   `json:"goal_revision"`
		SpecRevision  uint64                   `json:"spec_revision"`
		Title         string                   `json:"title"`
		Objective     string                   `json:"objective"`
		SuiteID       string                   `json:"suite_id"`
		SuiteRevision string                   `json:"suite_revision"`
		Scope         presales.AuthorizedScope `json:"scope"`
		Demand        presales.CustomerDemand  `json:"demand"`
		PrefsAnswered bool                     `json:"prefs_answered"`
		ConsAnswered  bool                     `json:"cons_answered"`
		InvocationID  string                   `json:"invocation_id"`
	}{
		g.ID, g.Revision, g.SpecRevision, strings.TrimSpace(g.Title), strings.TrimSpace(g.Objective),
		sk[0], sk[1], scope, demand, qState.PreferencesAnswered, qState.ConstraintsAnswered, invID,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func buildPresalesStartRun(g goalbook.Goal, cmdID, invID, ctxDigest string) goalbook.StartRunInput {
	return goalbook.StartRunInput{
		CommandMeta:   goalbook.CommandMeta{CommandID: cmdID, ExpectedRevision: g.Revision},
		GoalID:        g.ID,
		InvocationID:  invID,
		Agent:         "presales",
		Kind:          uiprotocol.SuiteCustomerServiceID,
		Summary:       presalesStartSummary,
		ContextDigest: ctxDigest,
	}
}

func buildScopedPresalesStartRun(
	g goalbook.Goal,
	cmdID, invID, ctxDigest string,
	scope presales.AuthorizedScope,
	demand presales.CustomerDemand,
) goalbook.StartRunInput {
	scopeLabel := describePresalesScope(scope, demand)
	return goalbook.StartRunInput{
		CommandMeta:   goalbook.CommandMeta{CommandID: cmdID, ExpectedRevision: g.Revision},
		GoalID:        g.ID,
		InvocationID:  invID,
		Agent:         "presales",
		Kind:          uiprotocol.SuiteCustomerServiceID,
		Summary:       fmt.Sprintf("开始执行女装售前客服推荐（%s，不发消息/不交易）", scopeLabel),
		ContextDigest: ctxDigest,
	}
}

func findQuestionPurpose(g goalbook.Goal, qID string) string {
	if g.PendingQuestion != nil && g.PendingQuestion.ID == qID {
		return g.PendingQuestion.Purpose
	}
	if q, ok := findLast(g.QuestionHistory, func(q goalbook.Question) bool { return q.ID == qID }); ok {
		return q.Purpose
	}
	return ""
}

func buildPresalesRequest(g goalbook.Goal, invID string, budgetFen *int64) presales.Request {
	words := strings.TrimSpace(g.Objective)
	if words == "" {
		words = strings.TrimSpace(g.Title)
	}
	if words == "" {
		words = presalesDefaultCustomer
	}
	return presales.Request{
		InvocationID: invID, GoalRevision: strconv.FormatUint(g.Revision, 10),
		Operation: presales.OpRecommend, Store: "A", Team: "T1", Currency: "CNY",
		BudgetFen: budgetFen, Limit: 2, Occasion: "通勤",
		CustomerWords: words, Preferences: []string{"纯色"},
	}
}

func buildScopedPresalesRequest(
	g goalbook.Goal,
	invID string,
	scope presales.AuthorizedScope,
	demand presales.CustomerDemand,
) presales.Request {
	op := strings.TrimSpace(demand.Operation)
	if op == "" {
		op = presales.OpRecommend
	}
	return presales.Request{
		InvocationID:           invID,
		GoalRevision:           strconv.FormatUint(g.Revision, 10),
		Operation:              op,
		Store:                  scope.Store,
		RequestedStore:         demand.RequestedStore,
		Team:                   scope.Team,
		Brands:                 slices.Clone(scope.Brands),
		Currency:               demand.Currency,
		BudgetFen:              demand.BudgetFen,
		Limit:                  demand.Limit,
		Occasion:               demand.Occasion,
		RequireOccasion:        demand.Fit == nil,
		StrictOccasion:         demand.Fit == nil || demand.Occasion != "",
		Fit:                    demand.Fit,
		CustomerWords:          demand.CustomerWords,
		DemandExplanation:      demand.Explanation,
		Preferences:            slices.Clone(demand.Preferences),
		Constraints:            slices.Clone(demand.Constraints),
		ExpectedSourceRevision: scope.ExpectedRevision,
		ExpectedSourceDigest:   scope.ExpectedDigest,
	}
}

func describePresalesScope(scope presales.AuthorizedScope, demand presales.CustomerDemand) string {
	prefix := fmt.Sprintf("店铺 %s（团队 %s）", scope.Store, scope.Team)
	if scope.SyntheticDemo {
		prefix = "合成演示：" + prefix
	}
	parts := []string{prefix}
	if demand.Occasion != "" {
		parts = append(parts, "场合 "+demand.Occasion)
	}
	if len(demand.Preferences) > 0 {
		parts = append(parts, "偏好 "+strings.Join(demand.Preferences, "、"))
	}
	if demand.BudgetFen != nil {
		parts = append(parts, "单件上限 "+FormatMoneyFen(demand.Currency, *demand.BudgetFen))
	}
	limit := demand.Limit
	if limit > presales.MaxRecommend {
		limit = presales.MaxRecommend
	}
	if limit > 0 {
		parts = append(parts, fmt.Sprintf("最多推荐 %d 款、不凑数", limit))
	}
	return strings.Join(parts, "，")
}

func buildPresalesFinishSummary(req presales.Request, res presales.Result) string {
	selectedCount := len(res.Draft.SKUs)
	isDemo := res.Draft.Synthetic || (res.Evidence != nil && res.Evidence.Synthetic)
	if isDemo && req.Store == "A" && req.Team == "T1" && req.Occasion == "通勤" && len(req.Preferences) == 1 && req.Preferences[0] == "纯色" && req.Limit == 2 {
		return fmt.Sprintf("已生成待复核售前回复草稿（本轮确认 %d 款合资格，%s，每款当前可售件数见内部依据，不发消息/不交易）。", selectedCount, presalesDemoScope)
	}
	scopeLabel := describePresalesScope(presales.AuthorizedScope{
		Store: req.Store, Team: req.Team, SyntheticDemo: isDemo,
	}, presales.CustomerDemand{
		Currency: req.Currency, BudgetFen: req.BudgetFen, Limit: req.Limit,
		Occasion: req.Occasion, Preferences: req.Preferences,
	})
	revNote := ""
	if res.Evidence != nil && strings.TrimSpace(res.Evidence.Revision) != "" {
		revNote = "，资料修订 " + res.Evidence.Revision
	}
	summary := fmt.Sprintf("已生成待复核售前回复草稿（本轮确认 %d 款合资格，%s%s，每款当前可售件数见内部依据，不发消息/不交易）。", selectedCount, scopeLabel, revNote)
	if res.Evidence != nil && res.Evidence.StockRefresh {
		return "已撤回售罄的首选推荐，并重新查证顾客允许的替代颜色。" + summary
	}
	return summary
}

type presalesManifestItem struct {
	SKU           string `json:"sku"`
	Receipt       string `json:"receipt"`
	Name          string `json:"name"`
	Brand         string `json:"brand"`
	Currency      string `json:"currency"`
	PriceFen      int64  `json:"price_fen"`
	Stock         int    `json:"stock"`
	GuideID       string `json:"guide_id"`
	GuideRevision string `json:"guide_revision,omitempty"`
	GuideText     string `json:"guide_text,omitempty"`
}

type presalesDeliveryManifest struct {
	FitQueries     []presales.FitQueryEvidence `json:"fit_queries,omitempty"`
	StockRefresh   bool                        `json:"stock_refresh,omitempty"`
	Withdrawn      []presales.Withdrawal       `json:"withdrawn,omitempty"`
	Fit            *presales.FitDemand         `json:"fit,omitempty"`
	FitProof       string                      `json:"fit_proof,omitempty"`
	Currency       string                      `json:"currency,omitempty"`
	BudgetFen      *int64                      `json:"budget_fen,omitempty"`
	Limit          int                         `json:"limit,omitempty"`
	Occasion       string                      `json:"occasion,omitempty"`
	Preferences    []string                    `json:"preferences,omitempty"`
	Constraints    []string                    `json:"constraints,omitempty"`
	Store          string                      `json:"store"`
	Team           string                      `json:"team"`
	Source         string                      `json:"source"`
	SourceRevision string                      `json:"source_revision,omitempty"`
	SourceDigest   string                      `json:"source_digest,omitempty"`
	Synthetic      bool                        `json:"synthetic,omitempty"`
	TeamRule       string                      `json:"team_rule,omitempty"`
	Items          []presalesManifestItem      `json:"items"`
}

func buildPresalesDelivery(runID, invID string, req presales.Request, res presales.Result) goalbook.Delivery {
	selectedCount := len(res.Draft.SKUs)
	isDemo := res.Draft.Synthetic || (res.Evidence != nil && res.Evidence.Synthetic)
	useClassicDemoText := isDemo && req.Store == "A" && req.Team == "T1" && req.Occasion == "通勤" &&
		len(req.Preferences) == 1 && req.Preferences[0] == "纯色" && req.Limit == 2

	scopeDesc := describePresalesScope(presales.AuthorizedScope{
		Store: req.Store, Team: req.Team, SyntheticDemo: isDemo,
	}, presales.CustomerDemand{
		Currency: req.Currency, BudgetFen: req.BudgetFen, Limit: req.Limit,
		Occasion: req.Occasion, Preferences: req.Preferences,
	})
	if useClassicDemoText {
		scopeDesc = presalesDemoScope
	}

	var evidence []goalbook.EvidenceItem
	var pending []string
	var conflicts []string
	var artifacts []goalbook.ArtifactRef

	if useClassicDemoText {
		pending = []string{
			fmt.Sprintf("当前为%s；本轮仅确认 %d 款合资格，每款可售件数仅为查询快照、不锁库，仅作客服复核草稿，不发消息、不建单、不交易。", presalesDemoScope, selectedCount),
			"请客服人工核实顾客尺码、实时现货及发货时效后再决定是否手动回复。",
		}
	} else {
		modePrefix := "当前依据已授权店铺正式资料"
		if isDemo {
			modePrefix = "当前为显式合成演示资料"
		}
		pending = []string{
			fmt.Sprintf("%s（%s）；本轮仅确认 %d 款合资格，每款可售件数仅为查询快照、不锁库，仅作客服复核草稿，不发消息、不建单、不交易。", modePrefix, scopeDesc, selectedCount),
			"请客服人工核实顾客尺码、实时现货及发货时效后再决定是否手动回复。",
		}
	}

	sourceNote := fmt.Sprintf("正式店铺资料 | %s（本轮 %d 款合资格）| 不发消息/不交易", scopeDesc, selectedCount)
	if useClassicDemoText {
		sourceNote = fmt.Sprintf("合成演示 | A 店通勤纯色裙（最多推荐 2 款、不凑数，本轮 %d 款合资格）| 不发消息/不交易", selectedCount)
	} else if isDemo {
		sourceNote = fmt.Sprintf("合成演示 | %s（本轮 %d 款合资格）| 不发消息/不交易", scopeDesc, selectedCount)
	}

	var sourceRev, sourceDigest string
	if ev := res.Evidence; ev != nil {
		sourceRev = ev.Revision
		sourceDigest = ev.SourceDigest
		add := func(refID, rev, snippet, note string) {
			evidence = append(evidence, goalbook.EvidenceItem{
				Source: ev.Source, RefID: refID, Revision: rev,
				Snippet: snippet, Verified: true, Note: note,
			})
		}
		manifest := presalesDeliveryManifest{
			Store:          req.Store,
			Team:           req.Team,
			Source:         ev.Source,
			SourceRevision: ev.Revision,
			SourceDigest:   ev.SourceDigest,
			Synthetic:      ev.Synthetic,
			TeamRule:       ev.TeamRule,
			Items:          make([]presalesManifestItem, 0, len(ev.Items)),
		}
		if req.Fit != nil {
			manifest.Fit, manifest.FitProof = req.Fit, ev.FitProof
			manifest.FitQueries, manifest.StockRefresh, manifest.Withdrawn = ev.FitQueries, ev.StockRefresh, res.Withdrawn
			manifest.Currency, manifest.BudgetFen, manifest.Limit = req.Currency, req.BudgetFen, req.Limit
			manifest.Occasion, manifest.Preferences, manifest.Constraints = req.Occasion, req.Preferences, req.Constraints
			for _, lookup := range ev.FitQueries {
				for _, o := range lookup.Observations {
					snippet := fmt.Sprintf("%s | %s | %s %s %s | %s | 尺码表 %s %s",
						lookup.Purpose, lookup.AsOf.Format(time.RFC3339Nano), o.Style, o.Color, o.Size, o.State, o.Guide, o.GuideRevision)
					if o.Band != nil {
						snippet += fmt.Sprintf(" | 净胸围 %d–%d 厘米，净腰围 %d–%d 厘米",
							o.Band.Chest[0], o.Band.Chest[1], o.Band.Waist[0], o.Band.Waist[1])
					}
					evidence = append(evidence, goalbook.EvidenceItem{
						Source: lookup.Source, RefID: o.Receipt, Revision: lookup.Revision,
						Snippet: snippet, Verified: true, Note: "查询 " + lookup.ID + " | 资料摘要 " + lookup.SourceDigest,
					})
				}
			}
		}
		for _, withdrawn := range res.Withdrawn {
			evidence = append(evidence, goalbook.EvidenceItem{
				Source: withdrawn.Source, RefID: withdrawn.Receipt, Revision: withdrawn.Revision,
				Snippet: withdrawn.Detail, Verified: true, Note: "撤回原候选 " + withdrawn.SKU,
			})
		}
		for _, it := range ev.Items {
			priceText, stockText := "", ""
			var priceFen int64
			var stock int
			if it.PriceFen != nil {
				priceFen = *it.PriceFen
				priceText = FormatMoneyFen(it.Currency, priceFen)
			}
			if it.Stock != nil {
				stock = *it.Stock
				stockText = fmt.Sprintf("该款当前可售 %d 件（查询快照，未锁库）", stock)
			}
			guideNote := it.Guide.ID
			if it.Guide.Revision != "" {
				guideNote += "@rev" + it.Guide.Revision
			}
			add(it.Receipt, ev.Revision, fmt.Sprintf("店铺 %s | %s (%s) | 现价 %s | %s | 品牌 %s | 指南 %s | 依据：%s",
				it.Store, it.Name, it.SKU, priceText, stockText, it.Brand, guideNote, it.Reason),
				"合资格入选款（内部依据，不对客直接展示回执号）")
			manifest.Items = append(manifest.Items, presalesManifestItem{
				SKU: it.SKU, Receipt: it.Receipt, Name: it.Name, Brand: it.Brand,
				Currency: it.Currency, PriceFen: priceFen, Stock: stock,
				GuideID: it.Guide.ID, GuideRevision: it.Guide.Revision, GuideText: it.Guide.Text,
			})
		}
		for _, ex := range ev.Excluded {
			add(ex.Receipt, ev.Revision, fmt.Sprintf("已排除 %s (%s)：%s", ex.Name, ex.SKU, ex.Reason), "内部排除记录")
		}
		if ev.TeamRule != "" {
			add("", ev.Revision, "客服组原则："+ev.TeamRule, "内部口径")
		}
		if strings.TrimSpace(ev.DemandExplanation) != "" {
			add("", ev.Revision, "需求解释："+ev.DemandExplanation, "经校验顾客需求解释")
		}
		for _, gap := range ev.Gaps {
			pending = append(pending, fmt.Sprintf("待核实：%s (%s)", gap.SKU, gap.Reason))
		}
		for _, c := range ev.Conflicts {
			conflicts = append(conflicts, fmt.Sprintf("%s: %s", c.Kind, c.Detail))
		}
		if ev.Source != "" {
			sourceNote += " | 数据源: " + ev.Source
		}
		if ev.Revision != "" {
			sourceNote += " | 资料修订: " + ev.Revision
		}
		if rawManifest, err := json.Marshal(manifest); err == nil {
			artifacts = append(artifacts, goalbook.ArtifactRef{
				Kind:    presalesManifestKind,
				Digest:  res.Draft.Digest,
				Summary: string(rawManifest),
			})
		}
	}

	binding, _ := builtins.InteractiveQuoteBinding()
	return goalbook.Delivery{
		InteractiveResource: binding,
		Kind:                "presales_draft", Status: goalbook.DeliveryReady,
		RunID: runID, InvocationID: invID,
		SourceRevision: sourceRev, SourceDigest: sourceDigest,
		Summary: res.Summary, Draft: res.Draft.Text,
		Evidence: evidence, PendingChecks: pending, Conflicts: conflicts,
		Artifacts: artifacts, SourceNote: sourceNote,
	}
}
