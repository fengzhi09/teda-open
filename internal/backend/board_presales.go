package backend

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/suiterun"
	"teda/internal/uiprotocol"
)

const presalesScoreSubject = "suite:teda/customer-service:2:score"

var (
	presalesWorkflow = suiterun.NewPresalesService()

	presalesDigitCountRe = regexp.MustCompile(`([1-9][0-9]?)[ \t]*(?:款|件)`)
	presalesZHCountMap   = []struct {
		token string
		limit int
	}{
		{"一款", 1}, {"一件", 1},
		{"两款", 2}, {"两件", 2}, {"二款", 2}, {"二件", 2},
		{"三款", 3}, {"三件", 3},
	}
	presalesStandardOccasions = []string{"通勤", "约会", "休闲", "宴会"}
	presalesStandardPrefTags  = []string{"纯色", "碎花", "有口袋", "长袖"}

	// 显式单件金额上限提取正则（无歧义定点提取，精确到分，绝不猜）。
	presalesBudgetNumberRe    = regexp.MustCompile(`(?i)(?:[￥¥$€]|CNY|RMB|USD|HKD|EUR|人民币|美元|港币|欧元)?\s*-?\d+(?:\.\d+)?(?:\.\d+)*\s*(?:元|块|CNY|RMB|USD|HKD|EUR|人民币|美元|港币|欧元)?`)
	presalesBudgetSuffixCapRe = regexp.MustCompile(`(?i)(?:(￥|¥|\$|€|CNY|RMB|USD|HKD|EUR|人民币|美元|港币|欧元)\s*)?(\d+(?:\.\d{1,2})?)\s*(元|块|CNY|RMB|USD|HKD|EUR|人民币|美元|港币|欧元)?\s*(?:以内|以下|及以下|封顶|上限)`)
	presalesBudgetPrefixCapRe = regexp.MustCompile(`(?i)(?:单件预算|每件预算|单款预算|每款预算|单价上限|单价不超过|单价不高于|预算上限|预算不超过|预算不高于|预算最多|不超(?:过)?|不高于|最多|上限)\s*(?:为|是|在)?\s*(?:(￥|¥|\$|€|CNY|RMB|USD|HKD|EUR|人民币|美元|港币|欧元)\s*)?(\d+(?:\.\d{1,2})?)\s*(元|块|CNY|RMB|USD|HKD|EUR|人民币|美元|港币|欧元)?`)
	presalesBudgetBadDecRe    = regexp.MustCompile(`\d+\.\d{3,}|\d+\.\.\d+`)
	presalesBudgetNegNumRe    = regexp.MustCompile(`(?:^|[^\d])-\d+(?:\.\d+)?\s*(?:元|块|CNY|RMB|USD|HKD|EUR)`)
	presalesBudgetRangeRe     = regexp.MustCompile(`\d+(?:\.\d+)?\s*(?:元|块)?\s*(?:到|至|~|～|-|—)\s*\d+(?:\.\d+)?`)
	presalesBudgetDenyRe      = regexp.MustCompile(`(?:不限预算|预算不限|没有预算|无预算|不设预算|无上限|不限金额|金额不限|不要\s*\d+(?:\.\d+)?\s*(?:元|块)?\s*(?:以内|以下)|不是\s*\d+(?:\.\d+)?\s*(?:元|块)?\s*(?:以内|以下))`)
	presalesBudgetVagueRe     = regexp.MustCompile(`\d+(?:\.\d+)?\s*(?:元|块|CNY|RMB|USD|HKD|EUR)?\s*(?:左右|大概|大约|上下|以上|起|起步|超过|高于)`)
	presalesBudgetTotalRe     = regexp.MustCompile(`(?:总共|一共|合计|总价|总预算|打包|加起来|全套|整套|两件共|两款共|三件共|三款共|共\s*\d)`)
	presalesBudgetChangeRe    = regexp.MustCompile(`(?:改成|改为|换成|改为不超过|改成不超过|改为最多|改成最多)`)
)

// boardInFlight 防止同一工作区同一目标并发触发多个 start_work。
var boardInFlight = struct {
	mu   sync.Mutex
	busy map[string]struct{}
}{
	busy: make(map[string]struct{}),
}

func acquireBoardWorkLock(key string) (release func(), ok bool) {
	boardInFlight.mu.Lock()
	defer boardInFlight.mu.Unlock()
	if _, exists := boardInFlight.busy[key]; exists {
		return nil, false
	}
	boardInFlight.busy[key] = struct{}{}
	return func() {
		boardInFlight.mu.Lock()
		delete(boardInFlight.busy, key)
		boardInFlight.mu.Unlock()
	}, true
}

func (s *Service) boardBuiltinsResourceDir() string {
	return filepath.Join(s.boardStateBaseDir(), "builtins-resources")
}

// openAuthorizedPresalesDeps 通过受控 builtins.Catalog 与本地单店资料服务为当前工作区打开女装售前套件依赖，
// 每次执行实时核验授权、停用、已发布单店资料版本、时效与磁盘摘要，不缓存、不绕过撤权、不回退到演示资料。
func (s *Service) openAuthorizedPresalesDeps(ctx context.Context) (*builtins.Catalog, presales.Deps, error) {
	cat, deps, _, err := s.openAuthorizedPresalesContext(ctx, "", "")
	return cat, deps, err
}

// presalesRunOutcome 是客服套件一次执行或重放后的完整只读结果：业务终态、最新目标、资料来源快照与实时复核结果。
type presalesRunOutcome struct {
	outcome       suiterun.Outcome
	goal          goalbook.Goal
	materials     uiprotocol.GoalsStartMaterialsOut
	deliveryCheck *uiprotocol.PresalesDeliveryCheckOut
}

func (s *Service) runBuiltinPresales(
	ctx context.Context,
	st *goalbook.Store,
	goalID string,
	args uiprotocol.BoardApplyArgs,
	cmdID string,
) (uiprotocol.BoardOut, *uiprotocol.Problem) {
	res, prob := s.runPresalesOutcome(ctx, st, goalID, args, cmdID)
	if prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	// 看板 start_work 保留既有语义：无匹配/待补资料按 InvalidState 返回，不冒充可交付草稿。
	if prob := presalesOutcomeProblem(res.outcome); prob != nil {
		return uiprotocol.BoardOut{}, prob
	}
	presalesOut := s.buildPresalesOutcomeDTO(res)
	receipt := &uiprotocol.BoardReceipt{
		CommandID: cmdID,
		Operation: uiprotocol.BoardActionStartWork,
		TargetID:  res.goal.ID,
		ResultID:  res.outcome.ResultID,
		Revision:  res.outcome.Revision,
		Replayed:  res.outcome.Replayed,
		Summary:   res.outcome.Summary,
	}
	return s.projectBoardWithPresales(ctx, st, "", "", true, receipt, &presalesOut, res.deliveryCheck)
}

// runPresalesOutcome 复用同一目标锁、实时授权、命令回执与交付语义执行客服套件。
// 它只返回业务终态，不把“待补资料/无匹配”折叠成错误，供 ui.goals.start 结构化展示缺口。
func (s *Service) runPresalesOutcome(
	ctx context.Context,
	st *goalbook.Store,
	goalID string,
	args uiprotocol.BoardApplyArgs,
	cmdID string,
) (presalesRunOutcome, *uiprotocol.Problem) {
	release, ok := acquireBoardWorkLock(s.boardWorkspaceID() + ":" + goalID)
	if !ok {
		return presalesRunOutcome{}, problem(uiprotocol.CodeConflict, "该目标正在执行中，请稍后刷新查看结果。", true)
	}
	defer release()

	parsedIncoming, prob := parsePresalesDemandArgs(args.Presales)
	if prob != nil {
		return presalesRunOutcome{}, prob
	}

	target, prob := loadBoardStartTarget(st, goalID, cmdID, args.WorkKind)
	if prob != nil {
		return presalesRunOutcome{}, prob
	}
	g := target.goal
	if g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		return presalesRunOutcome{}, problem(uiprotocol.CodeInvalidState, "目标当前选用的套件已变化，请刷新后重试。", false)
	}

	// 无论首次执行还是旧命令重放，都先实时核验预置客服套件与同工程单店资料授权、版本、时效与磁盘完整性，
	// 防止撤权、过期或资料损坏后沿旧命令重放或静默回退到演示。
	prior, prob := presalesRunForReplay(g, target.rec)
	if prob != nil {
		return presalesRunOutcome{}, prob
	}
	business, prob := s.openPresalesBusinessContext(ctx, g.ID, prior)
	if prob != nil {
		if target.hasRec {
			_, _ = s.verifyPresalesGoalDelivery(ctx, st, g.ID, "", "auto-verify-blocked:"+g.ID+":"+cmdID, 0, false)
		}
		return presalesRunOutcome{}, prob
	}
	cat, deps, matRef := business.cat, business.deps, business.material
	defer func() { _ = cat.Close() }()

	materials := s.inspectPresalesMaterialsWithRef(ctx, deps, &matRef)
	runGoal, prob := preparePresalesGoal(st, g, args.ExpectedRevision, cmdID, target.rec, target.hasRec)
	if prob != nil {
		return presalesRunOutcome{}, prob
	}

	effectiveDemand := s.resolveGoalPresalesDemand(g, parsedIncoming)
	var explicitDemand *presales.CustomerDemand
	if effectiveDemand.provided {
		cp := effectiveDemand.demand.Clone()
		explicitDemand = &cp
	}
	runOpts, authStore := buildPresalesRunOptions(
		matRef, deps, explicitDemand,
		effectiveDemand.expectedRev, effectiveDemand.expectedDigest,
		effectiveDemand.askPreferences, effectiveDemand.askConstraints,
	)
	s.preparePresalesBilling(&runOpts, g.ID, business)
	if prob := validatePresalesDemandPolicy(effectiveDemand, authStore); prob != nil {
		return presalesRunOutcome{}, prob
	}
	s.configurePresalesLanguage(runGoal, effectiveDemand, &runOpts, &deps)
	deps.Source = enrichPresalesSourceMetadata(deps.Source, matRef)

	scopedGoal := presalesScopeGoal(runGoal, effectiveDemand)
	var stepProb *uiprotocol.Problem
	if runOpts.InterpretObjective {
		runOpts.VerifyEvidence = func(pctx context.Context) error {
			stepProb = s.verifyPresalesSuiteStepBindingForScope(pctx, cat, scopedGoal, authStore, true, false)
			if stepProb != nil {
				return presales.ErrForbidden
			}
			return nil
		}
	}
	readyForEvidence := !runOpts.InterpretObjective && presalesGoalReadyForEvidence(runGoal, runOpts)
	if prob := s.verifyPresalesSuiteStepBindingForScope(ctx, cat, scopedGoal, authStore, readyForEvidence, effectiveDemand.demand.Fit != nil && !runOpts.InterpretObjective); prob != nil {
		return presalesRunOutcome{}, prob
	}

	ctx = s.bindPresalesOpening(ctx, st, business, runGoal, scopedGoal, effectiveDemand, cmdID, target.hasRec)

	if parsedIncoming.provided && !target.hasRec {
		if prob := s.savePresalesGoalDemand(g.ID, g.SpecRevision, effectiveDemand); prob != nil {
			return presalesRunOutcome{}, prob
		}
	}

	outcome, err := presalesWorkflow.Execute(ctx, st, runGoal, cmdID, runOpts, func(context.Context) (presales.Deps, func() error, error) {
		return deps, nil, nil
	})
	if err != nil {
		if stepProb != nil {
			return presalesRunOutcome{}, stepProb
		}
		s.reconcilePresalesCall(ctx, st, g.ID, outcome, nil)
		return presalesRunOutcome{}, presalesRunProblem(ctx, err)
	}
	latest, err := st.GetGoal(g.ID)
	if err != nil {
		return presalesRunOutcome{}, boardProblem(err)
	}

	var deliveryCheck *uiprotocol.PresalesDeliveryCheckOut
	if outcome.Status == presales.StatusDraft {
		dlvID := outcome.DeliveryID
		if dlvID == "" {
			dlvID = outcome.ResultID
		}
		if dlvID != "" {
			chk, vProb := s.verifyPresalesGoalDelivery(ctx, st, latest.ID, dlvID,
				"auto-verify-display:"+latest.ID+":"+dlvID+":v"+strconv.Itoa(outcome.DeliveryVersion), 0, false)
			if vProb != nil {
				s.reconcilePresalesCall(ctx, st, latest.ID, outcome, nil)
				return presalesRunOutcome{}, vProb
			}
			deliveryCheck = chk
			if chk != nil && chk.Withdrawn {
				if refreshed, rErr := st.GetGoal(latest.ID); rErr == nil {
					latest = refreshed
				}
			}
		}
	}
	if prob := s.reconcilePresalesCall(ctx, st, latest.ID, outcome, deliveryCheck); prob != nil {
		return presalesRunOutcome{}, prob
	}
	return presalesRunOutcome{outcome: outcome, goal: latest, materials: materials, deliveryCheck: deliveryCheck}, nil
}

func buildPresalesRunOptions(
	matRef PresalesMaterialRef,
	deps presales.Deps,
	explicitDemand *presales.CustomerDemand,
	expectedRev string,
	expectedDigest string,
	askPreferences bool,
	askConstraints bool,
) (suiterun.PresalesOptions, string) {
	opts := suiterun.PresalesOptions{
		Demand:         explicitDemand,
		AskPreferences: askPreferences,
		AskConstraints: askConstraints,
	}
	if matRef.Mode == uiprotocol.PresalesModeFormal && matRef.Available && matRef.FormalImported && !deps.AllowSynthetic {
		expRev := strings.TrimSpace(expectedRev)
		expDig := strings.TrimSpace(expectedDigest)
		confirmedPreview := expRev == strconv.Itoa(matRef.Revision) && expDig != "" && expDig == matRef.SourceDigest
		opts.AllowStockRefresh = confirmedPreview || (expRev == "" && expDig == "")
		if expRev == "" && matRef.Revision > 0 {
			expRev = strconv.Itoa(matRef.Revision)
		}
		if expDig == "" {
			expDig = strings.TrimSpace(matRef.SourceDigest)
		}
		store := strings.TrimSpace(matRef.Store)
		opts.Scope = &presales.AuthorizedScope{
			Store:            store,
			Team:             strings.TrimSpace(matRef.Team),
			Brands:           slices.Clone(matRef.Brands),
			DefaultCurrency:  strings.TrimSpace(matRef.Currency),
			ExpectedRevision: expRev,
			ExpectedDigest:   expDig,
			SyntheticDemo:    false,
		}
		return opts, store
	}
	if matRef.Mode == uiprotocol.PresalesModeDemo && matRef.Available && matRef.Synthetic && deps.AllowSynthetic {
		if explicitDemand != nil || askPreferences || askConstraints || strings.TrimSpace(expectedRev) != "" || strings.TrimSpace(expectedDigest) != "" {
			opts.Scope = &presales.AuthorizedScope{
				Store:            presalesAuthorizedStore,
				Team:             "T1",
				DefaultCurrency:  "CNY",
				ExpectedRevision: strings.TrimSpace(expectedRev),
				ExpectedDigest:   strings.TrimSpace(expectedDigest),
				SyntheticDemo:    true,
			}
		}
		return opts, presalesAuthorizedStore
	}
	return opts, presalesAuthorizedStore
}

func presalesGoalReadyForEvidence(g goalbook.Goal, opts suiterun.PresalesOptions) bool {
	if opts.Demand != nil && opts.Demand.Fit != nil {
		answers := suiterun.ExtractPresalesConditions(g)
		demand := presales.MergeCustomerDemand(opts.Demand, &answers.Demand, nil)
		if len(demand.Fit.Missing()) > 0 || demand.BudgetFen == nil || demand.Limit <= 0 {
			return false
		}
	}
	if _, hasBudget := suiterun.ExtractValidBudgetFen(g); hasBudget {
		return true
	}
	if opts.Demand != nil && opts.Demand.BudgetFen != nil {
		return true
	}
	qState := suiterun.ExtractPresalesConditions(g)
	if qState.Demand.BudgetFen != nil {
		return true
	}
	words := strings.TrimSpace(g.Objective)
	if words == "" {
		words = strings.TrimSpace(g.Title)
	}
	if fen, _, _, ok := extractExplicitUnitBudgetCap(words, ""); ok && fen > 0 {
		return true
	}
	return false
}

// enrichPresalesSourceMetadata 在正式单店数据源返回同修订快照但未填 SourceDigest/ExpiresAt 时，
// 补齐同次实时核验得到的 SourceDigest 与 ExpiresAt（不同修订绝不混用），确保交付证据与漂移校验完整对齐。
func enrichPresalesSourceMetadata(src presales.DataSource, ref PresalesMaterialRef) presales.DataSource {
	if src == nil || !ref.FormalImported || ref.Revision <= 0 || strings.TrimSpace(ref.SourceDigest) == "" {
		return src
	}
	wantRev := strconv.Itoa(ref.Revision)
	wantDigest := strings.TrimSpace(ref.SourceDigest)
	wantExp := ref.ExpiresAt
	return presales.DataSourceFunc(func(ctx context.Context, q presales.Query) (presales.Snapshot, error) {
		snap, err := src.Query(ctx, q)
		if err != nil {
			return snap, err
		}
		if strings.TrimSpace(snap.Revision) == wantRev {
			if strings.TrimSpace(snap.SourceDigest) == "" {
				snap.SourceDigest = wantDigest
			}
			if snap.ExpiresAt == nil && !wantExp.IsZero() {
				exp := wantExp
				snap.ExpiresAt = &exp
			}
		}
		return snap, nil
	})
}

// presalesGoalTextDemandInterpreter 仅在调用方未传入结构化 CustomerDemand 时，
// 从目标正文显式写明的款数、单一标准场合与标准偏好标签构造经校验的 CustomerDemand；
// 绝不猜测预算、绝不补造未提及的默认场合/款数/偏好，也绝不放宽店铺授权。
func presalesGoalTextDemandInterpreter(_ context.Context, in presales.DemandInput) (presales.CustomerDemand, error) {
	words := strings.TrimSpace(in.CustomerWords)
	if words == "" {
		return presales.CustomerDemand{}, nil
	}
	var out presales.CustomerDemand

	// 1. 仅提取正文显式出现的单一正整数款数（如“两款”“2款”“一款”），未提及时保持 0 交由 ask_user 澄清。
	var limits []int
	for _, m := range presalesDigitCountRe.FindAllStringSubmatch(words, -1) {
		if v, err := strconv.Atoi(m[1]); err == nil && v > 0 && v <= presales.MaxCustomerLimit && !slices.Contains(limits, v) {
			limits = append(limits, v)
		}
	}
	for _, item := range presalesZHCountMap {
		if strings.Contains(words, item.token) && !slices.Contains(limits, item.limit) {
			limits = append(limits, item.limit)
		}
	}
	if len(limits) == 1 {
		out.Limit = limits[0]
	} else if len(limits) > 1 {
		out.Ambiguities = append(out.Ambiguities, "limit")
	}

	// 2. 仅提取正文显式出现的单一标准场合；未提及或出现多个场合时留空，交由 ask_user 澄清。
	occasions := in.AllowedOccasions
	if len(occasions) == 0 {
		occasions = presalesStandardOccasions
	}
	var matchedOcc []string
	for _, occ := range occasions {
		occ = strings.TrimSpace(occ)
		if occ != "" && strings.Contains(words, occ) && !slices.Contains(matchedOcc, occ) {
			matchedOcc = append(matchedOcc, occ)
		}
	}
	if len(matchedOcc) == 1 {
		out.Occasion = matchedOcc[0]
	} else if len(matchedOcc) > 1 {
		out.Ambiguities = append(out.Ambiguities, "occasion")
	}

	// 3. 仅提取正文显式出现的标准偏好标签（用于排序，不替代硬性筛选）。
	tags := in.AllowedTags
	if len(tags) == 0 {
		tags = presalesStandardPrefTags
	}
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag != "" && strings.Contains(words, tag) && !slices.Contains(out.Preferences, tag) {
			out.Preferences = append(out.Preferences, tag)
		}
	}

	// 4. 仅提取正文显式且无歧义的单件金额上限（精确到分）；无上限、总价混淆、冲突/改变、否定或非法小数绝不猜。
	if budgetFen, cur, ambiguous, ok := extractExplicitUnitBudgetCap(words, strings.TrimSpace(in.CurrencyHint)); ambiguous {
		if !slices.Contains(out.Ambiguities, "budget") {
			out.Ambiguities = append(out.Ambiguities, "budget")
		}
	} else if ok && budgetFen > 0 {
		v := budgetFen
		out.BudgetFen = &v
		if cur != "" {
			out.Currency = cur
		}
	}

	if out.BudgetFen != nil || out.Limit > 0 || out.Occasion != "" || len(out.Preferences) > 0 {
		out.Explanation = "按目标正文显式提及的条件解析，未提及的必要条件仍通过问答确认。"
	}
	return out, nil
}

// extractExplicitUnitBudgetCap 对正文中的显式单件金额上限作无歧义定点提取，精确到分。
// 遇到无上限、范围、总价与单件混淆、冲突/改变、否定、非法小数或 0/负值时绝不猜测，直接返回 ok=false（歧义时 ambiguous=true）。
func extractExplicitUnitBudgetCap(words, currencyHint string) (fen int64, currency string, ambiguous bool, ok bool) {
	text := strings.TrimSpace(words)
	if text == "" {
		return 0, "", false, false
	}
	if presalesBudgetDenyRe.MatchString(text) {
		return 0, "", false, false
	}
	if presalesBudgetBadDecRe.MatchString(text) || presalesBudgetNegNumRe.MatchString(text) {
		return 0, "", true, false
	}
	if presalesBudgetTotalRe.MatchString(text) {
		return 0, "", true, false
	}
	if presalesBudgetRangeRe.MatchString(text) || presalesBudgetChangeRe.MatchString(text) {
		return 0, "", true, false
	}
	if presalesBudgetVagueRe.MatchString(text) {
		return 0, "", false, false
	}

	type capMatch struct {
		fen int64
		cur string
	}
	var matches []capMatch
	collect := func(re *regexp.Regexp) {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if len(m) < 4 {
				continue
			}
			prefCur := normalizePresalesCurrencyToken(m[1])
			numStr := strings.TrimSpace(m[2])
			sufCur := normalizePresalesCurrencyToken(m[3])
			cur := prefCur
			if cur == "" {
				cur = sufCur
			} else if sufCur != "" && sufCur != cur {
				ambiguous = true
				return
			}
			if cur == "" {
				cur = normalizePresalesCurrencyToken(currencyHint)
			}
			if cur == "" {
				// 既无正文币种也无合法币种提示，不猜币种。
				continue
			}
			v, valid := parseExactMoneyFen(numStr)
			if !valid || v <= 0 || v > presales.MaxCustomerBudgetFen {
				ambiguous = true
				return
			}
			item := capMatch{fen: v, cur: cur}
			if !slices.Contains(matches, item) {
				matches = append(matches, item)
			}
		}
	}
	collect(presalesBudgetSuffixCapRe)
	if ambiguous {
		return 0, "", true, false
	}
	collect(presalesBudgetPrefixCapRe)
	if ambiguous {
		return 0, "", true, false
	}
	if len(matches) == 0 {
		return 0, "", false, false
	}
	if len(matches) > 1 {
		return 0, "", true, false
	}
	return matches[0].fen, matches[0].cur, false, true
}

func normalizePresalesCurrencyToken(tok string) string {
	switch strings.ToUpper(strings.TrimSpace(tok)) {
	case "元", "块", "人民币", "RMB", "CNY", "¥", "￥":
		return "CNY"
	case "美元", "USD", "$":
		return "USD"
	case "港币", "HKD":
		return "HKD"
	case "欧元", "EUR", "€":
		return "EUR"
	default:
		return ""
	}
}

func parseExactMoneyFen(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, false
	}
	yuan, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || yuan < 0 || yuan > presales.MaxCustomerBudgetFen/100 {
		return 0, false
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if len(f) == 0 || len(f) > 2 {
			return 0, false
		}
		if len(f) == 1 {
			f += "0"
		}
		fv, err := strconv.ParseInt(f, 10, 64)
		if err != nil || fv < 0 || fv > 99 {
			return 0, false
		}
		frac = fv
	}
	total := yuan*100 + frac
	if total <= 0 || total > presales.MaxCustomerBudgetFen {
		return 0, false
	}
	return total, true
}

func lookupGoalQuestion(g goalbook.Goal, qID string) (*goalbook.Question, bool) {
	if g.PendingQuestion != nil && g.PendingQuestion.ID == qID {
		return g.PendingQuestion, true
	}
	for i := len(g.QuestionHistory) - 1; i >= 0; i-- {
		if g.QuestionHistory[i].ID == qID {
			q := g.QuestionHistory[i]
			return &q, false
		}
	}
	return nil, false
}

// normalizePresalesAnswerInput 兼容纯文本客户端对支持自填的客服单选澄清题提交 Text 的写法，
// 并确保首次提交与按同一 command_id 重放得到完全一致的 AnswerInput 载荷。
func normalizePresalesAnswerInput(
	q *goalbook.Question,
	selectedIDs *[]string,
	useCustom *bool,
	customText *string,
	text *string,
	canceled bool,
) {
	if canceled || q == nil || q.Continuation != nil || !suiterun.IsPresalesClarifySubject(q.Subject) {
		return
	}
	if q.Kind == goalbook.QuestionSingle && q.AllowCustom &&
		len(*selectedIDs) == 0 && !*useCustom && *customText == "" && strings.TrimSpace(*text) != "" {
		*useCustom = true
		*customText = strings.TrimSpace(*text)
		*text = ""
	}
}

func validatePresalesClarifyAnswer(
	q *goalbook.Question,
	selectedIDs []string,
	useCustom bool,
	customText string,
	text string,
	skipped bool,
	canceled bool,
) *uiprotocol.Problem {
	if canceled || skipped || q == nil || q.Continuation != nil || !suiterun.IsPresalesClarifySubject(q.Subject) {
		return nil
	}
	if err := suiterun.ValidatePresalesFitAnswer(q.Subject, text); err != nil {
		return problem(uiprotocol.CodeInvalidArgument, err.Error(), false)
	}
	singleValue := func() string {
		if useCustom && strings.TrimSpace(customText) != "" {
			return strings.TrimSpace(customText)
		}
		if len(selectedIDs) == 1 {
			return strings.TrimSpace(selectedIDs[0])
		}
		return strings.TrimSpace(text)
	}
	switch q.Subject {
	case suiterun.PresalesBudgetSubject:
		if raw := strings.TrimSpace(text); raw != "" {
			if _, _, err := suiterun.ParseBudgetFenWithCurrency(raw); err != nil {
				return problem(uiprotocol.CodeInvalidArgument, err.Error(), false)
			}
			return nil
		}
		if useCustom {
			if _, _, err := suiterun.ParseBudgetFenWithCurrency(strings.TrimSpace(customText)); err != nil {
				return problem(uiprotocol.CodeInvalidArgument, err.Error(), false)
			}
			return nil
		}
		if len(selectedIDs) == 1 {
			id := strings.TrimSpace(selectedIDs[0])
			if _, err := suiterun.ParseBudgetFen(id + "分"); err == nil {
				return nil
			}
			if _, _, err := suiterun.ParseBudgetFenWithCurrency(id); err == nil {
				return nil
			}
		}
		return problem(uiprotocol.CodeInvalidArgument, suiterun.ErrInvalidBudget.Error(), false)
	case suiterun.PresalesCurrencySubject:
		if _, err := suiterun.ParseCurrencyAnswer(singleValue()); err != nil {
			return problem(uiprotocol.CodeInvalidArgument, err.Error(), false)
		}
	case suiterun.PresalesLimitSubject:
		if _, err := suiterun.ParseLimitAnswer(singleValue()); err != nil {
			return problem(uiprotocol.CodeInvalidArgument, err.Error(), false)
		}
	case suiterun.PresalesOccasionSubject:
		raw := singleValue()
		if raw == "" {
			return problem(uiprotocol.CodeInvalidArgument, "请填写有效的使用场合。", false)
		}
		if _, err := presales.ValidateCustomerDemand(presales.CustomerDemand{Occasion: raw}); err != nil {
			return problem(uiprotocol.CodeInvalidArgument, "使用场合格式不合法或超出长度上限。", false)
		}
	case suiterun.PresalesPreferenceSubject:
		var prefs []string
		for _, id := range selectedIDs {
			id = strings.TrimSpace(id)
			if id != "" && id != "__none__" {
				prefs = append(prefs, id)
			}
		}
		if useCustom && strings.TrimSpace(customText) != "" {
			prefs = append(prefs, strings.TrimSpace(customText))
		}
		if _, err := presales.ValidateCustomerDemand(presales.CustomerDemand{Preferences: prefs}); err != nil {
			return problem(uiprotocol.CodeInvalidArgument, "款式偏好格式不合法或超出数量上限。", false)
		}
	case suiterun.PresalesConstraintSubject:
		if strings.TrimSpace(text) != "" {
			if _, err := presales.ValidateCustomerDemand(presales.CustomerDemand{Constraints: []string{strings.TrimSpace(text)}}); err != nil {
				return problem(uiprotocol.CodeInvalidArgument, "硬性条件格式不合法或超出长度上限。", false)
			}
		}
	}
	return nil
}

func preparePresalesGoal(
	st *goalbook.Store,
	g goalbook.Goal,
	expectedRev uint64,
	cmdID string,
	rec goalbook.CommandReceipt,
	hasRec bool,
) (goalbook.Goal, *uiprotocol.Problem) {
	if !hasRec {
		if prob := guardNewStartWork(g, expectedRev); prob != nil {
			return goalbook.Goal{}, prob
		}
		return g, nil
	}

	var (
		refTime   time.Time
		originRev uint64
	)
	switch rec.Operation {
	case "ask_question":
		if g.PendingQuestion == nil {
			return goalbook.Goal{}, problem(uiprotocol.CodeConflict, "该命令关联的客服澄清问答已结束，请使用新的 command_id 重新启动。", false)
		}
		if g.PendingQuestion.ID != rec.ResultID {
			return goalbook.Goal{}, errBoardPendingQuestion()
		}
		if !suiterun.IsPresalesClarifySubject(g.PendingQuestion.Subject) {
			return goalbook.Goal{}, errBoardCmdConflict()
		}
		if g.PendingQuestion.SpecRevision != g.SpecRevision {
			return goalbook.Goal{}, problem(uiprotocol.CodeRevisionMismatch, "目标规格或内容已变更，不得沿旧命令重放，请刷新后使用新 command_id。", false)
		}
		refTime, originRev = g.PendingQuestion.CreatedAt, rec.Revision
		if originRev > 0 {
			originRev--
		}

	case "start_run":
		idx := slices.IndexFunc(g.Runs, func(r goalbook.RunRecord) bool { return r.RunID == rec.ResultID })
		if idx < 0 {
			return g, nil
		}
		run := g.Runs[idx]
		if run.Kind != uiprotocol.SuiteCustomerServiceID || run.Agent != "presales" {
			return goalbook.Goal{}, errBoardCmdConflict()
		}
		if q := g.PendingQuestion; q != nil {
			scoreRec, scoreErr := st.GetReceipt(cmdID + ":score")
			isOwnScore := q.Kind == goalbook.QuestionScore && q.Subject == presalesScoreSubject &&
				scoreErr == nil && scoreRec.Operation == "ask_question" && scoreRec.TargetID == g.ID && scoreRec.ResultID == q.ID
			if !isOwnScore {
				return goalbook.Goal{}, errBoardPendingQuestion()
			}
		}
		refTime, originRev = run.StartedAt, run.GoalRevision

	default:
		return goalbook.Goal{}, errBoardCmdConflict()
	}

	if !refTime.IsZero() && slices.ContainsFunc(g.Notes, func(n goalbook.NoteEntry) bool { return n.CreatedAt.After(refTime) }) {
		return goalbook.Goal{}, problem(uiprotocol.CodeRevisionMismatch, "目标内容已变更，不得沿旧命令重放，请刷新后使用新 command_id。", false)
	}
	if expectedRev == 0 || expectedRev == originRev {
		cp := g
		cp.Revision = originRev
		return cp, nil
	}
	if expectedRev == g.Revision {
		// 客户端携带刷新后的新修订复用旧 command_id，交由 suiterun 报告幂等冲突。
		return g, nil
	}
	return goalbook.Goal{}, errBoardRevisionMismatch()
}

func presalesRunProblem(ctx context.Context, err error) *uiprotocol.Problem {
	var billingErr *presalesBillingError
	if errors.As(err, &billingErr) {
		if billingErr.prob != nil {
			return billingErr.prob
		}
		return suiteBillingProblem(billingErr.err)
	}
	if errors.Is(err, presales.ErrStoreExpired) {
		return problem(uiprotocol.CodeInvalidState, "已发布的单店客服资料已超过有效期，不能继续执行，也不会回退到演示资料；请重新预检并发布新版本。", false)
	}
	if errors.Is(err, presales.ErrStoreScope) {
		return problem(uiprotocol.CodeAccessDenied, "店铺、团队或授权模式范围不符，已拒绝执行（不会回退到演示资料）。", false)
	}
	if errors.Is(err, presales.ErrForbidden) {
		return problem(uiprotocol.CodeAccessDenied, "预置客服套件或单店资料未获授权、已被撤权或已停用，无法执行。", false)
	}
	if errors.Is(err, errPresalesLanguageBudget) {
		return problem(uiprotocol.CodeBudgetExceeded, errPresalesLanguageBudget.Error(), false)
	}
	if errors.Is(err, errPresalesLanguageUnavailable) {
		return problem(uiprotocol.CodeDependencyUnavailable, errPresalesLanguageUnavailable.Error(), false)
	}
	var evidenceProblem presalesLanguageEvidenceProblem
	if errors.As(err, &evidenceProblem) {
		return problem(uiprotocol.CodeInvalidArgument, evidenceProblem.Error(), false)
	}
	if errors.Is(err, errPresalesLanguageUnclear) {
		return problem(uiprotocol.CodeInvalidArgument, errPresalesLanguageUnclear.Error(), false)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return problem(uiprotocol.CodeTimeout, "售前理解未在时限内完成；可直接重试同一请求。", true)
	}
	if errors.Is(err, context.Canceled) {
		return problem(uiprotocol.CodeCanceled, "请求已取消。", true)
	}
	if errors.Is(err, presales.ErrInvalidDemand) {
		return problem(uiprotocol.CodeInvalidArgument, "顾客条件或需求解释未通过类型与约束校验，请检查预算、币种、款数、场合与条件后重试。", false)
	}
	if errors.Is(err, suiterun.ErrInvalidBudget) {
		return problem(uiprotocol.CodeInvalidArgument, err.Error(), false)
	}
	if errors.Is(err, presales.ErrStoreInvalid) {
		return problem(uiprotocol.CodeInvalidArgument, "单店客服资料格式不合法或校验未通过。", false)
	}
	if errors.Is(err, presales.ErrStoreChanged) {
		return problem(uiprotocol.CodeConflict, "单店客服资料在执行期间发生变化，请刷新后重试。", false)
	}
	if errors.Is(err, presales.ErrUnavailable) {
		return problem(uiprotocol.CodeDependencyUnavailable, "单店客服资料未就绪、文件损坏或未显式选择演示模式，无法执行（不会回退到演示资料）。", false)
	}
	if errors.Is(err, suiterun.ErrRunOutcomeUnknown) {
		return problem(uiprotocol.CodeConflict, suiterun.ErrRunOutcomeUnknown.Error(), false)
	}
	if p, ok := boardKnownProblem(err); ok {
		return p
	}
	return mapError(ctx, err, "售前客服套件执行失败。")
}

func presalesOutcomeProblem(outcome suiterun.Outcome) *uiprotocol.Problem {
	msgOr := func(fallback string) string {
		if s := strings.TrimSpace(outcome.Summary); s != "" {
			return s
		}
		return fallback
	}
	if outcome.Denied || outcome.Status == presales.StatusDenied {
		return problem(uiprotocol.CodeAccessDenied, msgOr("预置客服套件已拒绝该操作。"), false)
	}
	switch outcome.Status {
	case presales.StatusDraft, presales.StatusAskUser:
		return nil
	case presales.StatusNoMatch, presales.StatusNeedsEvidence:
		return problem(uiprotocol.CodeInvalidState, msgOr("当前条件下未生成可交付的售前回复草稿。"), false)
	default:
		return problem(uiprotocol.CodeDependencyUnavailable, msgOr("售前客服套件执行受阻，未生成有效草稿。"), false)
	}
}

// presalesStartOutcomeProblem 只拦截拒绝、结果未知与阻断；
// “待补资料/无匹配”在 ui.goals.start 中作为结构化结果返回，让界面能展示实际缺口，而不是伪装成可交付草稿。
func presalesStartOutcomeProblem(outcome suiterun.Outcome) *uiprotocol.Problem {
	msgOr := func(fallback string) string {
		if s := strings.TrimSpace(outcome.Summary); s != "" {
			return s
		}
		return fallback
	}
	if outcome.Denied || outcome.Status == presales.StatusDenied {
		return problem(uiprotocol.CodeAccessDenied, msgOr("预置客服套件已拒绝该操作。"), false)
	}
	switch outcome.Status {
	case presales.StatusDraft, presales.StatusAskUser, presales.StatusNoMatch, presales.StatusNeedsEvidence:
		return nil
	default:
		return problem(uiprotocol.CodeDependencyUnavailable, msgOr("售前客服套件执行受阻，未生成有效草稿。"), false)
	}
}

// validatePresalesDraftScope 在创建 Topic/Goal 前核对草稿中的显式店铺要求，
// 越权店铺不得先落盘再在执行阶段被拒绝；未提店铺时沿用当前授权本店。
func validatePresalesDraftScope(draft uiprotocol.GoalStartDraft) *uiprotocol.Problem {
	return validatePresalesDraftScopeForAuthorized(draft, presalesAuthorizedStore)
}

func validatePresalesDraftScopeForAuthorized(draft uiprotocol.GoalStartDraft, authorizedStore string) *uiprotocol.Problem {
	authStore := strings.TrimSpace(authorizedStore)
	if authStore == "" {
		authStore = presalesAuthorizedStore
	}
	scopeGoal := goalbook.Goal{
		Title:       draft.Title,
		Objective:   draft.Objective,
		Constraints: draft.Constraints,
		Acceptance:  draft.Acceptance,
	}
	resolvedStore, denyMsg, ok := parsePresalesStoreScopeForAuthorized(scopeGoal, authStore)
	if !ok {
		return problem(uiprotocol.CodeAccessDenied, denyMsg, false)
	}
	if !strings.EqualFold(resolvedStore, authStore) {
		return problem(uiprotocol.CodeAccessDenied, "目标请求的店铺超出当前授权本店范围，已拒绝执行。", false)
	}
	return nil
}

func (s *Service) resolveAuthorizedPresalesStoreForDraft(ctx context.Context, goalID string) string {
	if s == nil {
		return presalesAuthorizedStore
	}
	if goalID != "" {
		if state, prob := s.loadPresalesGoalDemandStateReadOnly(); prob == nil {
			if source := state.Sources[goalID]; source.Store != "" {
				return source.Store
			}
		}
	}
	ref, err := s.ResolvePresalesMaterialRef(ctx)
	if err == nil && ref.Mode == uiprotocol.PresalesModeFormal && ref.Available && strings.TrimSpace(ref.Store) != "" {
		return strings.TrimSpace(ref.Store)
	}
	return presalesAuthorizedStore
}

// PresalesMaterialsInspector 只读探测客服套件当前资料来源、修订与缺口；不查询商品、不写入。
// 默认实现识别内置合成演示资料；T61 接入正式商品与话术导入后替换该实现，ui.goals.start 调用方无需改动。
type PresalesMaterialsInspector interface {
	Inspect(ctx context.Context, deps presales.Deps) uiprotocol.GoalsStartMaterialsOut
}

type demoPresalesMaterialsInspector struct{}

func (demoPresalesMaterialsInspector) Inspect(_ context.Context, deps presales.Deps) uiprotocol.GoalsStartMaterialsOut {
	if deps.Source == nil {
		return uiprotocol.GoalsStartMaterialsOut{
			Kind: uiprotocol.GoalsStartMaterialsNone, KindLabel: "无可用资料",
			Gaps: []string{"未识别到已登记的商品资料与话术；未查询任何商品，不会生成草稿。"},
		}
	}
	if deps.AllowSynthetic {
		return uiprotocol.GoalsStartMaterialsOut{
			Kind: uiprotocol.GoalsStartMaterialsDemo, KindLabel: "合成演示资料",
			Source: builtins.SyntheticDemoSourceID, Revision: deps.Suite.Revision,
			Synthetic: true, FormalImported: false,
			Gaps: []string{
				"正式商品资料与话术导入尚未接入（T61）；当前仅合成演示资料，草稿只用于人工审核演练，不得作为真实对客资料。",
				"正式资料修订未登记，历史证据只对应合成演示修订。",
			},
		}
	}
	return uiprotocol.GoalsStartMaterialsOut{
		Kind: uiprotocol.GoalsStartMaterialsNone, KindLabel: "无可用资料",
		Gaps: []string{"未识别到已登记的正式商品资料与话术；未查询任何商品，不会生成草稿。"},
	}
}

var (
	presalesMaterialsInspectorMu sync.RWMutex
	presalesMaterialsInspector   PresalesMaterialsInspector = demoPresalesMaterialsInspector{}
	presalesMaterialsCustomSet   bool
)

// SetPresalesMaterialsInspector 供后续 T61/T62 正式资料导入替换默认演示资料识别；传 nil 恢复默认。
func SetPresalesMaterialsInspector(inspector PresalesMaterialsInspector) {
	presalesMaterialsInspectorMu.Lock()
	defer presalesMaterialsInspectorMu.Unlock()
	if inspector == nil {
		presalesMaterialsInspector = demoPresalesMaterialsInspector{}
		presalesMaterialsCustomSet = false
		return
	}
	presalesMaterialsInspector = inspector
	presalesMaterialsCustomSet = true
}

func getPresalesMaterialsInspector() (PresalesMaterialsInspector, bool) {
	presalesMaterialsInspectorMu.RLock()
	defer presalesMaterialsInspectorMu.RUnlock()
	return presalesMaterialsInspector, presalesMaterialsCustomSet
}

func (s *Service) inspectPresalesMaterials(ctx context.Context, deps presales.Deps) uiprotocol.GoalsStartMaterialsOut {
	return s.inspectPresalesMaterialsWithRef(ctx, deps, nil)
}

func (s *Service) inspectPresalesMaterialsWithRef(ctx context.Context, deps presales.Deps, ref *PresalesMaterialRef) uiprotocol.GoalsStartMaterialsOut {
	if inspector, custom := getPresalesMaterialsInspector(); custom && inspector != nil {
		out := inspector.Inspect(ctx, deps)
		if out.Kind == "" {
			out.Kind = uiprotocol.GoalsStartMaterialsNone
		}
		if out.KindLabel == "" {
			out.KindLabel = "无可用资料"
		}
		return out
	}
	if deps.Source == nil {
		return demoPresalesMaterialsInspector{}.Inspect(ctx, deps)
	}
	if ref != nil {
		return materialsOutFromRef(*ref)
	}
	if !deps.AllowSynthetic && s != nil && strings.TrimSpace(s.cfg.Workspace) != "" {
		if liveRef, err := s.ResolvePresalesMaterialRef(ctx); err == nil && liveRef.FormalImported && liveRef.Available {
			return materialsOutFromRef(liveRef)
		}
	}
	return demoPresalesMaterialsInspector{}.Inspect(ctx, deps)
}
