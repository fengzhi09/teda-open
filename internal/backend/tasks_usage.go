package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/budget"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

// 任务用量投影与单价适配的运行边界。
const (
	// TaskUsagePriceSource 标明参考单价修订来自本机参考预算设置，不含任何宿主文件路径。
	TaskUsagePriceSource = "budget.settings"

	maxTaskUsageAttempts     = 32
	maxTaskUsageGoalTasks    = 32
	maxTaskUsageReasons      = 16
	maxTaskUsageTextBytes    = 240
	maxTaskUsagePricingCache = 256
)

var (
	usageAbsPathPattern  = regexp.MustCompile(`(?i)(^|[\s(\["'=,;：，:])(/(?:Users|home|root|tmp|var|private|etc|opt|srv|mnt|Volumes|Library|Applications|proc|sys|dev|usr|bin|sbin)(?:/[^\s"'<>),;：，]*)?|/(?:[^/\s"'<>),;：，]+/){2,}[^\s"'<>),;：，]*)`)
	usageHomePathPattern = regexp.MustCompile(`(^|[\s(\["'=,;：，:])~/[^\s"'<>),;：，]+`)
	usageWinPathPattern  = regexp.MustCompile(`(^|[\s(\["'=,;：，:])[A-Za-z]:[\\/][^\s"'<>),;：，]*`)
)

// ResolveTaskUsagePricing 把本机参考预算设置转换为单次运行的参考计价信息。
// 参考价只用于核算展示，不切换实际模型、不扣费、也不限制执行；
// 当参考模型与单价均未填写时返回零值，避免伪造零元价格或虚假修订。
func ResolveTaskUsagePricing(settings budget.Settings, effectiveAt time.Time) (taskruntime.UsagePricing, error) {
	if err := settings.Validate(); err != nil {
		return taskruntime.UsagePricing{}, err
	}
	model := strings.TrimSpace(settings.Model)
	if model == "" && settings.InputRate == 0 && settings.OutputRate == 0 {
		return taskruntime.UsagePricing{}, nil
	}
	if effectiveAt.IsZero() {
		effectiveAt = time.Now().UTC()
	} else {
		effectiveAt = effectiveAt.UTC()
	}
	revID := taskUsagePriceRevisionID(settings)
	price, err := budget.PriceRevisionFromSettings(settings, revID, TaskUsagePriceSource, effectiveAt)
	if err != nil {
		return taskruntime.UsagePricing{}, err
	}
	return taskruntime.UsagePricing{Model: model, Price: price}, nil
}

// NewTaskUsagePricingResolver 将现有 budget.Store 适配为 taskruntime.Config.ResolvePricing。
// 每次运行在首次登记阶段读取当时的参考单价设置并按 RunID 固定，避免运行中途改动配置回溯污染历史运行；
// 后续重试或新运行会重新读取最新设置。配置缺失或未填价时保持未知，不伪造零元，也不阻断执行。
func NewTaskUsagePricingResolver(store *budget.Store, now func() time.Time) func(runmodel.RunSpec) (taskruntime.UsagePricing, error) {
	if now == nil {
		now = time.Now
	}
	if store == nil {
		return func(runmodel.RunSpec) (taskruntime.UsagePricing, error) {
			return taskruntime.UsagePricing{}, nil
		}
	}
	var (
		mu    sync.Mutex
		byRun = make(map[runmodel.RunID]taskruntime.UsagePricing)
		order []runmodel.RunID
	)
	return func(spec runmodel.RunSpec) (taskruntime.UsagePricing, error) {
		if spec.Run != "" {
			mu.Lock()
			if pinned, ok := byRun[spec.Run]; ok {
				mu.Unlock()
				return pinned, nil
			}
			mu.Unlock()
		}
		settings, err := store.Get(context.Background())
		if err != nil {
			return taskruntime.UsagePricing{}, err
		}
		resolved, err := ResolveTaskUsagePricing(settings, now())
		if err != nil {
			return taskruntime.UsagePricing{}, err
		}
		if spec.Run != "" {
			mu.Lock()
			if pinned, ok := byRun[spec.Run]; ok {
				mu.Unlock()
				return pinned, nil
			}
			if len(order) >= maxTaskUsagePricingCache {
				evict := order[0]
				order = order[1:]
				delete(byRun, evict)
			}
			byRun[spec.Run] = resolved
			order = append(order, spec.Run)
			mu.Unlock()
		}
		return resolved, nil
	}
}

// NewTaskUsagePricingResolverFromPath 打开指定路径的参考预算存储（为空时使用默认用户配置路径），
// 返回可直接注入 taskruntime.Config.ResolvePricing 的适配器。
func NewTaskUsagePricingResolverFromPath(path string, now func() time.Time) (func(runmodel.RunSpec) (taskruntime.UsagePricing, error), error) {
	store, err := budget.Open(path)
	if err != nil {
		return nil, err
	}
	return NewTaskUsagePricingResolver(store, now), nil
}

func taskUsagePriceRevisionID(settings budget.Settings) string {
	payload := fmt.Sprintf("r=%d|m=%s|c=%s|in=%d|out=%d",
		settings.Revision, strings.TrimSpace(settings.Model), settings.Currency, settings.InputRate, settings.OutputRate)
	sum := sha256.Sum256([]byte(payload))
	return "budget-r" + strconv.FormatUint(settings.Revision, 10) + "-" + hex.EncodeToString(sum[:4])
}

// projectTaskUsage 在当前工作区授权边界内，把 taskruntime.Usage 与 taskruntime.GoalUsage
// 投影为 ui.tasks.get 的兼容可选参考用量。未登记或不属于当前工作区的任务一律返回 nil，避免跨工程泄漏。
func (s *Service) projectTaskUsage(ctx context.Context, view taskruntime.TaskView) *uiprotocol.TaskUsageOut {
	if s == nil || s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return nil
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	if ws == nil {
		return nil
	}
	rt := s.tasks.cfg.Runtime
	usage, err := rt.Usage(ctx, view.ID)
	if err != nil {
		return nil
	}
	goalID := strings.TrimSpace(usage.GoalID)
	if goalID == "" {
		goalID = strings.TrimSpace(view.GoalID)
	}
	if goalID == "" {
		goalID = view.ID
	}
	usage.GoalID = goalID

	var goalUsagePtr *taskruntime.GoalUsageView
	if gu, ok := s.scopedGoalUsage(ctx, ws, view, usage, goalID); ok {
		goalUsagePtr = &gu
	}
	return projectTaskUsageView(usage, goalUsagePtr, view.SourceRoot, s.cfg.Workspace)
}

// scopedGoalUsage 调用 taskruntime.GoalUsage 并严格校验目标下的全部任务归属于同一授权工程；
// 若运行时内混有未登记或其他工程的同 GoalID 任务，则剔除异工程记录后仅就同工程任务重算汇总。
func (s *Service) scopedGoalUsage(
	ctx context.Context,
	ws *TaskWorkspace,
	currentView taskruntime.TaskView,
	currentUsage taskruntime.UsageView,
	goalID string,
) (taskruntime.GoalUsageView, bool) {
	rt := s.tasks.cfg.Runtime
	gu, err := rt.GoalUsage(ctx, goalID)
	if err != nil {
		return taskruntime.GoalUsageView{}, false
	}
	if len(gu.Tasks) == 0 || (len(gu.Tasks) == 1 && gu.Tasks[0] == currentView.ID) {
		return gu, true
	}

	allSameProject := true
	allowed := make([]taskruntime.UsageView, 0, len(gu.Tasks))
	for _, tid := range gu.Tasks {
		if tid == currentView.ID {
			allowed = append(allowed, currentUsage)
			continue
		}
		other, getErr := rt.Get(ctx, tid)
		if getErr != nil {
			allSameProject = false
			continue
		}
		otherWS := s.tasks.workspaceForRoot(other.SourceRoot)
		if otherWS == nil || otherWS.Ref != ws.Ref || strings.TrimSpace(other.GoalID) != goalID {
			allSameProject = false
			continue
		}
		if other.Usage != nil {
			allowed = append(allowed, *other.Usage)
		} else if u, uErr := rt.Usage(ctx, tid); uErr == nil {
			allowed = append(allowed, u)
		}
	}
	if allSameProject {
		return gu, true
	}
	return rebuildScopedGoalUsage(goalID, allowed), true
}

func rebuildScopedGoalUsage(goalID string, views []taskruntime.UsageView) taskruntime.GoalUsageView {
	out := taskruntime.GoalUsageView{GoalID: goalID, Tasks: make([]string, 0, len(views))}
	combined := budget.NewLedger()
	runs := make(map[string]struct{})
	var wallNow time.Time
	for _, v := range views {
		if len(v.Attempts) == 0 {
			continue
		}
		out.Tasks = append(out.Tasks, v.TaskID)
		for _, av := range v.Attempts {
			runs[string(av.Run)] = struct{}{}
			attID := av.ID
			if attID == "" {
				attID = "u-" + string(av.Run) + "-" + av.Phase
			}
			att := budget.Attempt{
				ID:              attID,
				GoalID:          goalID,
				RunID:           string(av.Run),
				PhaseID:         av.Phase,
				ParentAttemptID: av.ParentAttemptID,
				Covers:          append([]string(nil), av.Covers...),
				Provider:        av.Provider,
				Model:           av.Model,
				Price:           av.Price,
				Usage:           av.Usage,
				ContextTokens:   cloneInt64Ptr(av.ContextTokens),
				WindowTokens:    cloneInt64Ptr(av.WindowTokens),
				StartedAt:       av.StartedAt,
				EndedAt:         cloneTimePtr(av.EndedAt),
			}
			if err := combined.Add(att); err != nil {
				continue
			}
			out.Phases++
			if av.EndedAt == nil {
				candidateNow := av.StartedAt.Add(max(av.WallClock, 0))
				if candidateNow.After(wallNow) {
					wallNow = candidateNow
				}
			}
		}
	}
	allAtts := combined.Attempts()
	presentIDs := make(map[string]struct{}, len(allAtts))
	for _, a := range allAtts {
		presentIDs[a.ID] = struct{}{}
	}
	coveredIDs := make(map[string]struct{})
	for _, a := range allAtts {
		for _, cid := range a.Covers {
			if _, ok := presentIDs[cid]; ok {
				coveredIDs[cid] = struct{}{}
			}
		}
	}
	for _, a := range allAtts {
		if _, isCov := coveredIDs[a.ID]; !isCov && (!a.Usage.Input.Known || !a.Usage.Output.Known) {
			out.UnknownPhases++
		}
	}
	sort.Strings(out.Tasks)
	out.Runs = len(runs)
	filter := budget.Filter{GoalID: goalID}
	if s, err := combined.Summary(filter); err == nil {
		out.Summary = s
	}
	if wallNow.IsZero() {
		wallNow = time.Now()
	}
	if d, err := combined.WallClock(wallNow, filter); err == nil {
		out.WallClock = d
	}
	return out
}

func projectTaskUsageView(
	usage taskruntime.UsageView,
	goalUsage *taskruntime.GoalUsageView,
	sourceRoot, wsRoot string,
) *uiprotocol.TaskUsageOut {
	byCurrency, knownAttempts, unknownAttempts, allComplete, reasons := projectUsageCurrencies(usage.Summary.ByCurrency, sourceRoot, wsRoot)
	unknownPhases := max(usage.UnknownPhases, unknownAttempts)
	status := usageStatus(usage.Phases, knownAttempts, unknownAttempts, allComplete)

	if len(reasons) == 0 && (status == uiprotocol.TaskUsageStatusUnknown || status == uiprotocol.TaskUsageStatusPartial) {
		reasons = collectAttemptUnknownReasons(usage.Attempts, sourceRoot, wsRoot)
	}

	out := &uiprotocol.TaskUsageOut{
		TaskID:          usage.TaskID,
		GoalID:          sanitizeUsageID(usage.GoalID, usage.TaskID, sourceRoot, wsRoot),
		Status:          status,
		ReferenceOnly:   true,
		Runs:            usage.Runs,
		Phases:          usage.Phases,
		UnknownPhases:   unknownPhases,
		WallClockMs:     durationMs(usage.WallClock),
		BillableCount:   usage.Summary.BillableCount,
		CoveredAttempts: usage.Summary.CoveredAttempts,
		ByCurrency:      byCurrency,
		UnknownReasons:  reasons,
		Context:         latestUsageContext(usage.Attempts, sourceRoot, wsRoot),
	}

	attempts := usage.Attempts
	if len(attempts) > maxTaskUsageAttempts {
		out.AttemptsOmitted = len(attempts) - maxTaskUsageAttempts
		attempts = attempts[out.AttemptsOmitted:]
	}
	if len(attempts) > 0 {
		out.Attempts = make([]uiprotocol.TaskUsageAttemptOut, 0, len(attempts))
		for _, av := range attempts {
			out.Attempts = append(out.Attempts, projectUsageAttempt(av, sourceRoot, wsRoot))
		}
	}

	if goalUsage != nil {
		out.Goal = projectGoalUsageView(*goalUsage, out.GoalID, sourceRoot, wsRoot)
	}
	return out
}

func projectGoalUsageView(gu taskruntime.GoalUsageView, fallbackGoalID, sourceRoot, wsRoot string) *uiprotocol.TaskGoalUsageOut {
	byCurrency, knownAttempts, unknownAttempts, allComplete, reasons := projectUsageCurrencies(gu.Summary.ByCurrency, sourceRoot, wsRoot)
	unknownPhases := max(gu.UnknownPhases, unknownAttempts)
	status := usageStatus(gu.Phases, knownAttempts, unknownAttempts, allComplete)

	taskIDs := gu.Tasks
	omitted := 0
	if len(taskIDs) > maxTaskUsageGoalTasks {
		omitted = len(taskIDs) - maxTaskUsageGoalTasks
		taskIDs = taskIDs[:maxTaskUsageGoalTasks]
	}
	var outIDs []string
	if len(taskIDs) > 0 {
		outIDs = append([]string(nil), taskIDs...)
	}

	return &uiprotocol.TaskGoalUsageOut{
		GoalID:          sanitizeUsageID(gu.GoalID, fallbackGoalID, sourceRoot, wsRoot),
		Status:          status,
		TaskCount:       len(gu.Tasks),
		TaskIDs:         outIDs,
		TasksOmitted:    omitted,
		Runs:            gu.Runs,
		Phases:          gu.Phases,
		UnknownPhases:   unknownPhases,
		WallClockMs:     durationMs(gu.WallClock),
		BillableCount:   gu.Summary.BillableCount,
		CoveredAttempts: gu.Summary.CoveredAttempts,
		ByCurrency:      byCurrency,
		UnknownReasons:  reasons,
	}
}

func projectUsageAttempt(av taskruntime.AttemptUsageView, sourceRoot, wsRoot string) uiprotocol.TaskUsageAttemptOut {
	out := uiprotocol.TaskUsageAttemptOut{
		Run:     string(av.Run),
		Attempt: av.Attempt,
		Phase:   sanitizeUsageText(av.Phase, sourceRoot, wsRoot),
		Model: uiprotocol.TaskUsageModelOut{
			Provider:  sanitizeUsageText(av.Provider, sourceRoot, wsRoot),
			Requested: sanitizeUsageText(av.Model.Requested, sourceRoot, wsRoot),
			Actual:    sanitizeUsageText(av.Model.Actual, sourceRoot, wsRoot),
			Pricing:   sanitizeUsageText(av.Model.Pricing, sourceRoot, wsRoot),
		},
		Input:         projectUsageTokens(av.Usage.Input, sourceRoot, wsRoot),
		Output:        projectUsageTokens(av.Usage.Output, sourceRoot, wsRoot),
		ContextTokens: cloneInt64Ptr(av.ContextTokens),
		WindowTokens:  cloneInt64Ptr(av.WindowTokens),
		Reference:     projectUsageAmount(av.Reference, sourceRoot, wsRoot),
		StartedAt:     stamp(av.StartedAt),
		WallClockMs:   durationMs(av.WallClock),
	}
	if av.EndedAt != nil {
		out.EndedAt = stamp(*av.EndedAt)
	}
	if !isZeroPriceRevision(av.Price) {
		out.Price = &uiprotocol.TaskUsagePriceOut{
			ID:          sanitizeUsageText(av.Price.ID, sourceRoot, wsRoot),
			Currency:    av.Price.Currency,
			InputRate:   av.Price.InputRate,
			OutputRate:  av.Price.OutputRate,
			Source:      sanitizeUsageText(av.Price.Source, sourceRoot, wsRoot),
			EffectiveAt: stamp(av.Price.EffectiveAt),
			Known:       av.Price.Known(),
		}
	}
	return out
}

func projectUsageTokens(tok budget.Tokens, sourceRoot, wsRoot string) uiprotocol.TaskUsageTokensOut {
	out := uiprotocol.TaskUsageTokensOut{
		Known:  tok.Known && tok.Kind == budget.EvidenceReceipt,
		Kind:   string(tok.Kind),
		Source: sanitizeUsageText(tok.Source, sourceRoot, wsRoot),
	}
	if out.Known {
		out.Count = int64Ptr(tok.Count)
	} else {
		out.Reason = sanitizeUsageText(tok.Reason, sourceRoot, wsRoot)
	}
	return out
}

func projectUsageAmount(a budget.ExactAmount, sourceRoot, wsRoot string) uiprotocol.TaskUsageAmountOut {
	if !a.Known {
		return uiprotocol.TaskUsageAmountOut{
			Known:    false,
			Currency: a.Currency,
			Reason:   sanitizeUsageText(a.Reason, sourceRoot, wsRoot),
		}
	}
	out := uiprotocol.TaskUsageAmountOut{
		Known:    true,
		Currency: a.Currency,
		Micros:   int64Ptr(a.Micros),
	}
	if a.NanoMicros > 0 {
		out.NanoMicros = int64Ptr(a.NanoMicros)
	}
	if ceil, ok, err := a.CeilMicros(); err == nil && ok {
		out.CeilMicros = int64Ptr(ceil)
	}
	return out
}

func projectUsageCurrencies(
	totals []budget.CurrencyTotal,
	sourceRoot, wsRoot string,
) (out []uiprotocol.TaskUsageCurrencyOut, knownAttempts, unknownAttempts int, allComplete bool, reasons []string) {
	if len(totals) == 0 {
		return nil, 0, 0, true, nil
	}
	out = make([]uiprotocol.TaskUsageCurrencyOut, 0, len(totals))
	allComplete = true
	reasonSet := make(map[string]struct{})
	for _, ct := range totals {
		knownAttempts += ct.KnownAttempts
		unknownAttempts += ct.UnknownAttempts
		if !ct.Complete {
			allComplete = false
		}
		item := uiprotocol.TaskUsageCurrencyOut{
			Currency:        ct.Currency,
			Attempts:        ct.Attempts,
			KnownAttempts:   ct.KnownAttempts,
			UnknownAttempts: ct.UnknownAttempts,
			Complete:        ct.Complete,
		}
		// 仅在存在至少一条已知记录时输出已知金额与 Token 小计；全未知币种绝不输出零值。
		if ct.KnownAttempts > 0 {
			item.KnownMicros = int64Ptr(ct.KnownMicros)
			if ct.KnownNanoMicros > 0 {
				item.KnownNanoMicros = int64Ptr(ct.KnownNanoMicros)
			}
			if ceil, err := ct.CeilKnownMicros(); err == nil {
				item.CeilKnownMicros = int64Ptr(ceil)
			}
			item.InputTokens = int64Ptr(ct.InputTokens)
			item.OutputTokens = int64Ptr(ct.OutputTokens)
		}
		if len(ct.Reasons) > 0 {
			itemReasons := make([]string, 0, min(len(ct.Reasons), maxTaskUsageReasons))
			localSeen := make(map[string]struct{}, len(ct.Reasons))
			for _, r := range ct.Reasons {
				clean := sanitizeUsageText(r, sourceRoot, wsRoot)
				if clean == "" {
					continue
				}
				reasonSet[clean] = struct{}{}
				if _, dup := localSeen[clean]; dup {
					continue
				}
				localSeen[clean] = struct{}{}
				if len(itemReasons) < maxTaskUsageReasons {
					itemReasons = append(itemReasons, clean)
				}
			}
			sort.Strings(itemReasons)
			item.Reasons = itemReasons
		}
		out = append(out, item)
	}
	if len(reasonSet) > 0 {
		reasons = make([]string, 0, len(reasonSet))
		for r := range reasonSet {
			reasons = append(reasons, r)
		}
		sort.Strings(reasons)
		if len(reasons) > maxTaskUsageReasons {
			reasons = reasons[:maxTaskUsageReasons]
		}
	}
	return out, knownAttempts, unknownAttempts, allComplete, reasons
}

func collectAttemptUnknownReasons(attempts []taskruntime.AttemptUsageView, sourceRoot, wsRoot string) []string {
	set := make(map[string]struct{})
	add := func(raw string) {
		if clean := sanitizeUsageText(raw, sourceRoot, wsRoot); clean != "" {
			set[clean] = struct{}{}
		}
	}
	for _, av := range attempts {
		if !av.Reference.Known {
			add(av.Reference.Reason)
		}
		if !av.Usage.Input.Known {
			add(av.Usage.Input.Reason)
		}
		if !av.Usage.Output.Known {
			add(av.Usage.Output.Reason)
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	if len(out) > maxTaskUsageReasons {
		out = out[:maxTaskUsageReasons]
	}
	return out
}

func latestUsageContext(attempts []taskruntime.AttemptUsageView, sourceRoot, wsRoot string) *uiprotocol.TaskUsageContextOut {
	// 优先取根运行阶段（ParentAttemptID == ""）的最新上下文窗口，避免子会话较小窗口覆盖父运行上下文显示。
	var fallback *uiprotocol.TaskUsageContextOut
	for i := len(attempts) - 1; i >= 0; i-- {
		av := attempts[i]
		if av.ContextTokens == nil && av.WindowTokens == nil {
			continue
		}
		ctxOut := &uiprotocol.TaskUsageContextOut{
			Run:           string(av.Run),
			Phase:         sanitizeUsageText(av.Phase, sourceRoot, wsRoot),
			ContextTokens: cloneInt64Ptr(av.ContextTokens),
			WindowTokens:  cloneInt64Ptr(av.WindowTokens),
		}
		if av.ParentAttemptID == "" {
			return ctxOut
		}
		if fallback == nil {
			fallback = ctxOut
		}
	}
	return fallback
}

func usageStatus(phases, knownAttempts, unknownAttempts int, allComplete bool) string {
	if phases <= 0 {
		return uiprotocol.TaskUsageStatusEmpty
	}
	if knownAttempts > 0 && unknownAttempts == 0 && allComplete {
		return uiprotocol.TaskUsageStatusKnown
	}
	if knownAttempts > 0 {
		return uiprotocol.TaskUsageStatusPartial
	}
	return uiprotocol.TaskUsageStatusUnknown
}

func isZeroPriceRevision(p budget.PriceRevision) bool {
	return p.ID == "" && p.Currency == "" && p.InputRate == 0 && p.OutputRate == 0 && p.Source == "" && p.EffectiveAt.IsZero()
}

func durationMs(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return d.Milliseconds()
}

func int64Ptr(v int64) *int64 { return &v }

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTimePtr(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func sanitizeUsageID(raw, fallback, sourceRoot, wsRoot string) string {
	clean := sanitizeUsageText(raw, sourceRoot, wsRoot)
	if clean == "" {
		return sanitizeUsageText(fallback, sourceRoot, wsRoot)
	}
	return clean
}

// sanitizeUsageText 脱敏用量展示文本：替换工程与宿主机路径、遮蔽凭据/密钥、移除控制序列并限长，
// 同时保留正常的协议与模型来源标识（如 acp:turn/usage、budget.settings、openai/gpt-4o）。
func sanitizeUsageText(raw, sourceRoot, wsRoot string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, root := range []string{sourceRoot, cleanRealPath(sourceRoot), wsRoot, cleanRealPath(wsRoot)} {
		root = strings.TrimSpace(root)
		if root != "" && root != "/" && root != "." {
			s = strings.ReplaceAll(s, root, "<workspace>")
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		home = strings.TrimSpace(home)
		if home != "" && home != "/" && home != "." {
			s = strings.ReplaceAll(s, home, "<home>")
		}
	}
	s = usageHomePathPattern.ReplaceAllString(s, "${1}<path>")
	s = usageWinPathPattern.ReplaceAllString(s, "${1}<path>")
	s = usageAbsPathPattern.ReplaceAllString(s, "${1}<path>")
	s, _ = safeClip(s, maxTaskUsageTextBytes)
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.TrimSpace(s)
}
