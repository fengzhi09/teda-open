package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"teda/internal/builtins"
	"teda/internal/decision"
	"teda/internal/goalbook"
	"teda/internal/localrecall"
	"teda/internal/recall"
	"teda/internal/selection"
	"teda/internal/uiprotocol"
)

type boardSuggestHook struct {
	localRecallDir   string
	semantic         recall.SemanticSearcher
	bm25             recall.BM25Searcher
	resourceSemantic recall.SemanticSearcher
	resourceBM25     recall.BM25Searcher
	beforePostCheck  func(ctx context.Context)
	onResult         func(selection.SelectionResult)
}

var boardSuggestHooks = struct {
	mu sync.RWMutex
	m  map[string]*boardSuggestHook
}{
	m: map[string]*boardSuggestHook{},
}

func (s *Service) suggestHook() *boardSuggestHook {
	boardSuggestHooks.mu.RLock()
	defer boardSuggestHooks.mu.RUnlock()
	return boardSuggestHooks.m[s.instanceID]
}

type liveSuiteEntry struct {
	info uiprotocol.BoardSuiteInfo
	docs builtins.SuiteDocs
}

type liveSuiteSnapshot struct {
	builtinRevisions map[string]int
	entriesByID      map[string]liveSuiteEntry
	entryIDs         []string
	catalogRev       string
	authRev          string
}

type authorizedLocalDecisionProposer struct {
	svc *Service
}

func (p authorizedLocalDecisionProposer) Propose(ctx context.Context, in decision.Input) (decision.Result, error) {
	res, err := p.svc.proposeDecision(ctx, in)
	if err != nil {
		if decision.IsLocalGeneralModel(res.Provider, res.Model) {
			return decision.Result{Provider: res.Provider, Model: res.Model}, err
		}
		return decision.Result{}, err
	}
	if !decision.IsLocalGeneralModel(res.Provider, res.Model) {
		return decision.Result{}, errors.New("已拦截未授权决策模型或非本机提供方")
	}
	return res, nil
}

var suiteSelectionEntryIDs = map[string]string{
	uiprotocol.SuiteCodingID:          selection.EntryCodingSuite,
	uiprotocol.SuiteCustomerServiceID: selection.EntryPresalesSuite,
}

type boardDimEntry struct {
	key          string
	summaryLabel string
	tagReason    string
	value        string
}

var (
	allowedBoardStages = map[string]string{
		"presales":   "presales",
		"aftersales": "aftersales",
	}
	allowedBoardDomainObjects = map[string]string{
		"skirt": "skirt",
		"裙子":    "skirt",
		"dress": "dress",
	}
)

func boardDimsEmpty(d uiprotocol.BoardDimensions) bool {
	return d.Deliverable == "" && d.Intent == "" && d.Stage == "" && d.DomainObject == ""
}

func activeBoardDimEntries(d uiprotocol.BoardDimensions) []boardDimEntry {
	all := []boardDimEntry{
		{key: "deliverable", summaryLabel: "用户指定交付物", tagReason: "用户纠正交付物维度", value: d.Deliverable},
		{key: "intent", summaryLabel: "用户指定意图", tagReason: "用户纠正意图维度", value: d.Intent},
		{key: "stage", summaryLabel: "用户指定阶段", tagReason: "用户纠正阶段维度", value: d.Stage},
		{key: "domain_object", summaryLabel: "用户指定对象", tagReason: "用户纠正对象维度", value: d.DomainObject},
	}
	out := make([]boardDimEntry, 0, len(all))
	for _, it := range all {
		if it.value != "" {
			out = append(out, it)
		}
	}
	return out
}

func toGoalbookDimensions(d uiprotocol.BoardDimensions) *goalbook.Dimensions {
	if boardDimsEmpty(d) {
		return nil
	}
	return &goalbook.Dimensions{
		Deliverable:  d.Deliverable,
		Intent:       d.Intent,
		Stage:        d.Stage,
		DomainObject: d.DomainObject,
	}
}

func fromGoalbookDimensions(d *goalbook.Dimensions) *uiprotocol.BoardDimensions {
	if d == nil || d.IsEmpty() {
		return nil
	}
	return &uiprotocol.BoardDimensions{
		Deliverable:  d.Deliverable,
		Intent:       d.Intent,
		Stage:        d.Stage,
		DomainObject: d.DomainObject,
	}
}

func formatBoardDimsSummary(d uiprotocol.BoardDimensions) string {
	entries := activeBoardDimEntries(d)
	if len(entries) == 0 {
		return ""
	}
	parts := make([]string, len(entries))
	for i, it := range entries {
		parts[i] = it.key + "=" + it.value
	}
	return strings.Join(parts, "、")
}

// validateBoardDimensions 统一按双场景词表和看板允许集合校验并归一化四个维度：
// deliverable/intent 仅接受词表精确节点 ID，stage 仅允许 presales/aftersales，
// domain_object 仅允许 skirt（含别名“裙子”）与 dress，其余未知或非法取值一律拒绝。
func validateBoardDimensions(raw uiprotocol.BoardDimensions) (uiprotocol.BoardDimensions, *uiprotocol.Problem) {
	out := uiprotocol.BoardDimensions{
		Deliverable:  strings.TrimSpace(raw.Deliverable),
		Intent:       strings.TrimSpace(raw.Intent),
		Stage:        strings.TrimSpace(raw.Stage),
		DomainObject: strings.TrimSpace(raw.DomainObject),
	}
	if boardDimsEmpty(out) {
		return uiprotocol.BoardDimensions{}, nil
	}
	tax, err := selection.DefaultTaxonomy()
	if err != nil {
		return uiprotocol.BoardDimensions{}, problem(uiprotocol.CodeInternal, "本地维度词表初始化失败。", false)
	}
	exactDims := []struct {
		name, example string
		val           *string
	}{
		{"deliverable", "code_patch、reviewable_reply", &out.Deliverable},
		{"intent", "modify_code、pick_style", &out.Intent},
	}
	for _, d := range exactDims {
		if *d.val == "" {
			continue
		}
		canonical, err := tax.Resolve(d.name, *d.val)
		if err != nil || canonical != *d.val {
			return uiprotocol.BoardDimensions{}, problem(uiprotocol.CodeInvalidArgument,
				fmt.Sprintf("%s 必须使用词表精确标识（如 %s），拒绝未知值或非精确别名。", d.name, d.example), false)
		}
		*d.val = canonical
	}
	if out.Stage != "" {
		mapped, ok := allowedBoardStages[out.Stage]
		if !ok {
			return uiprotocol.BoardDimensions{}, problem(uiprotocol.CodeInvalidArgument,
				"stage 仅允许空值、presales 或 aftersales，拒绝未知或非法取值。", false)
		}
		canonical, err := tax.Resolve("stage", mapped)
		if err != nil || canonical != mapped {
			return uiprotocol.BoardDimensions{}, problem(uiprotocol.CodeInvalidArgument,
				"stage 仅允许空值、presales 或 aftersales，拒绝未知或非法取值。", false)
		}
		out.Stage = canonical
	}
	if out.DomainObject != "" {
		mapped, ok := allowedBoardDomainObjects[out.DomainObject]
		if !ok {
			return uiprotocol.BoardDimensions{}, problem(uiprotocol.CodeInvalidArgument,
				"domain_object 仅允许空值、skirt（含别名“裙子”）或 dress，拒绝未知或非法取值。", false)
		}
		canonical, err := tax.Resolve("domain_object", out.DomainObject)
		if err != nil || canonical != mapped {
			return uiprotocol.BoardDimensions{}, problem(uiprotocol.CodeInvalidArgument,
				"domain_object 仅允许空值、skirt（含别名“裙子”）或 dress，拒绝未知或非法取值。", false)
		}
		out.DomainObject = canonical
	}
	return out, nil
}

// resolveBoardGetDimOverride 合并兼容旧 deliverable/intent 字段与新 dimensions 指针：
// 未传任何覆盖时返回 nil（由调用方读取目标绑定内已确认维度）；
// 显式传非 nil 空对象时返回非 nil 空值，表示清空本次查询维度。
func resolveBoardGetDimOverride(args uiprotocol.BoardGetArgs) (*uiprotocol.BoardDimensions, *uiprotocol.Problem) {
	legacyD := strings.TrimSpace(args.Deliverable)
	legacyI := strings.TrimSpace(args.Intent)
	if args.Dimensions == nil && legacyD == "" && legacyI == "" {
		return nil, nil
	}
	var merged uiprotocol.BoardDimensions
	if args.Dimensions != nil {
		merged = *args.Dimensions
		if legacyD != "" {
			if d := strings.TrimSpace(merged.Deliverable); d != "" && d != legacyD {
				return nil, problem(uiprotocol.CodeInvalidArgument, "dimensions.deliverable 与 deliverable 取值冲突。", false)
			}
			merged.Deliverable = legacyD
		}
		if legacyI != "" {
			if i := strings.TrimSpace(merged.Intent); i != "" && i != legacyI {
				return nil, problem(uiprotocol.CodeInvalidArgument, "dimensions.intent 与 intent 取值冲突。", false)
			}
			merged.Intent = legacyI
		}
	} else {
		merged = uiprotocol.BoardDimensions{Deliverable: legacyD, Intent: legacyI}
	}
	norm, prob := validateBoardDimensions(merged)
	if prob != nil {
		return nil, prob
	}
	return &norm, nil
}

// verifyManualSuiteSelection 核验手选套件的实时授权与硬性排除边界，绝不调用任何模型。
func (s *Service) verifyManualSuiteSelection(ctx context.Context, info uiprotocol.BoardSuiteInfo, dims uiprotocol.BoardDimensions) *uiprotocol.Problem {
	entryID, ok := suiteSelectionEntryIDs[info.SuiteID]
	if !ok {
		return problem(uiprotocol.CodeInvalidArgument, "仅支持选用预置套件 teda/coding(1) 或 teda/customer-service(2)。", false)
	}
	live, err := s.loadLiveSuites(ctx)
	if err != nil {
		return mapError(ctx, err, "预置套件目录读取失败。")
	}
	le, allowed := live.entriesByID[entryID]
	if !allowed || le.info.SuiteRevision != info.SuiteRevision {
		return problem(uiprotocol.CodeAccessDenied, "所选预置套件当前未获授权或已停用，已拒绝选用。", false)
	}
	if boardDimsEmpty(dims) {
		return nil
	}
	tax, err := selection.DefaultTaxonomy()
	if err != nil {
		return problem(uiprotocol.CodeInternal, "本地维度词表初始化失败。", false)
	}
	tags, prob := buildManualSuggestTagSet("select-check", tax, dims)
	if prob != nil {
		return prob
	}
	for _, e := range selection.DualSceneCatalog() {
		if e.ID != entryID || e.Revision != info.SuiteRevision {
			continue
		}
		excluded, err := recall.EntryHardExcluded(tax, e, tags)
		if err != nil {
			return problem(uiprotocol.CodeInvalidArgument, "维度标注不符合词表约束。", false)
		}
		if excluded {
			return problem(uiprotocol.CodeAccessDenied, "已确认维度与所选套件存在硬性排除冲突（如售后阶段不得选用售前套件），已拒绝选用。", false)
		}
		return nil
	}
	return problem(uiprotocol.CodeAccessDenied, "所选预置套件不在当前目录内，已拒绝选用。", false)
}

// formatSuiteSelectionReason 仅由服务端基于人工确认动作、已纠正维度与套件版本生成绑定依据，绝不采纳自由文本或模型决定。
func formatSuiteSelectionReason(info uiprotocol.BoardSuiteInfo, dims uiprotocol.BoardDimensions) string {
	base := fmt.Sprintf("人工确认选用 %s（%s，修订 %s），来源：用户手选确认", info.Name, info.SuiteID, info.SuiteRevision)
	if summary := formatBoardDimsSummary(dims); summary != "" {
		return base + "，已确认维度：" + summary
	}
	return base + "，已确认维度：无（手选默认/已重置）"
}

// suggestSubject 是套件推荐的只读主体：持久目标，或尚未落盘、没有任何授权可借用的目标草稿。
type suggestSubject struct {
	// id 用于请求与快照标识：持久目标为其 ID，草稿为其内容指纹。
	id       string
	revision uint64
	// queryText 与 stateSummary 仅来自本次输入，不读取其他目标。
	queryText    string
	stateSummary string
	// recheck 在返回前复核主体本身是否仍有效；草稿没有持久状态时为 nil。
	recheck func() error
}

func goalSuggestSubject(st *goalbook.Store, g goalbook.Goal) suggestSubject {
	return suggestSubject{
		id:           g.ID,
		revision:     g.Revision,
		queryText:    buildGoalQueryText(g),
		stateSummary: buildGoalStateSummary(g, uiprotocol.BoardDimensions{}),
		recheck: func() error {
			gNow, err := st.GetGoal(g.ID)
			if err != nil || gNow.Revision != g.Revision || gNow.Status != g.Status || isClosedGoalStatus(gNow.Status) {
				return fmt.Errorf("%w: 目标修订或状态已变化", recall.ErrSnapshotStale)
			}
			return nil
		},
	}
}

// suggestSuites 基于已启用且真实授权的 builtins.Catalog 计算目标只读套件推荐，不改选用状态、不审批不计费。
func (s *Service) suggestSuites(
	ctx context.Context,
	st *goalbook.Store,
	g goalbook.Goal,
	dims uiprotocol.BoardDimensions,
) (*uiprotocol.SuiteSuggestion, *uiprotocol.Problem) {
	return s.suggestSuitesFor(ctx, goalSuggestSubject(st, g), dims)
}

// suggestSuitesFor 对同一只读主体执行完整的授权目录、召回、选用与返回前复核流程。
// 持久目标与草稿预览共用此入口，因此候选、来源与理由口径一致；草稿主体不触碰目标簿。
func (s *Service) suggestSuitesFor(
	ctx context.Context,
	subj suggestSubject,
	dims uiprotocol.BoardDimensions,
) (*uiprotocol.SuiteSuggestion, *uiprotocol.Problem) {
	if s.isClosed() {
		return nil, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}
	hook := s.suggestHook()

	initialLive, err := s.loadLiveSuites(ctx)
	if err != nil {
		return nil, mapError(ctx, err, "预置套件目录读取失败。")
	}

	checkLive := func(checkCtx context.Context, expected recall.SnapshotRevision) (recall.SnapshotRevision, error) {
		if hook != nil && hook.beforePostCheck != nil {
			hook.beforePostCheck(checkCtx)
		}
		if err := checkCtx.Err(); err != nil {
			return recall.SnapshotRevision{}, err
		}
		if s.isClosed() {
			return recall.SnapshotRevision{}, recall.ErrCancelled
		}
		curLive, err := s.loadLiveSuites(checkCtx)
		if err != nil {
			return recall.SnapshotRevision{}, err
		}
		if len(curLive.entryIDs) == 0 || slices.ContainsFunc(initialLive.entryIDs, func(prevID string) bool {
			_, stillOK := curLive.entriesByID[prevID]
			return !stillOK
		}) {
			return recall.SnapshotRevision{}, fmt.Errorf("%w: 预置套件未获授权、已撤销或已停用", recall.ErrAccessDenied)
		}
		if curLive.authRev != expected.AuthRevision || curLive.catalogRev != expected.CatalogRevision {
			return recall.SnapshotRevision{}, fmt.Errorf("%w: 预置套件目录或授权修订已变化", recall.ErrSnapshotStale)
		}
		if subj.recheck != nil {
			if err := subj.recheck(); err != nil {
				return recall.SnapshotRevision{}, err
			}
		}
		return expected, nil
	}

	semSearcher, cleanupSem := s.buildBoardSemanticSearcher(hook)
	defer cleanupSem()

	recallOpts := recall.Options{Semantic: semSearcher, CheckRevision: checkLive}
	if hook != nil && hook.bm25 != nil {
		recallOpts.BM25Runner = hook.bm25
	}
	selOpts := selection.Options{
		General:       authorizedLocalDecisionProposer{svc: s},
		CheckRevision: checkLive,
	}
	sel, tax, err := selection.NewDualSceneSelector(recallOpts, selOpts)
	if err != nil {
		return nil, problem(uiprotocol.CodeInternal, "本地套件选用器初始化失败。", false)
	}

	tags, prob := buildManualSuggestTagSet(subj.id, tax, dims)
	if prob != nil {
		return nil, prob
	}

	req := selection.Request{
		RequestID:    fmt.Sprintf("board-suggest-%s-%d", subj.id, subj.revision),
		Stage:        "suite_suggest",
		Mode:         selection.ModeSingle,
		Snapshot:     buildAuthorizedSuiteSnapshot(s.boardWorkspaceID(), subj.id, subj.revision, initialLive, dims),
		KindFilter:   []string{"suite"},
		StateSummary: mergeSubjectStateSummary(subj.stateSummary, dims),
		Query: recall.Query{
			SubjectID: s.boardWorkspaceID(),
			Purpose:   "general",
			Text:      subj.queryText,
			Tags:      tags,
		},
	}

	selRes, selErr := sel.Select(ctx, req)
	if hook != nil && hook.onResult != nil {
		hook.onResult(selRes)
	}
	if prob := suggestGuardProblem(ctx, selRes.Outcome, selErr, false); prob != nil {
		return nil, prob
	}
	// 返回前统一复查一次实时授权、目录修订与目标修订，覆盖未进入 finalizeSelection 的分支。
	if _, err := checkLive(ctx, selRes.SnapshotRevision); err != nil {
		return nil, suggestGuardProblem(ctx, "", err, true)
	}
	sug, prob := projectSuiteSuggestion(subj, dims, initialLive, selRes)
	if prob != nil {
		return nil, prob
	}
	resources, prob := s.suggestContextResources(ctx, resourceSuggestInput{
		subject:    subj,
		queryScope: subjectQueryScope(subj),
		dims:       dims,
		live:       initialLive,
		hook:       hook,
		checkLive: func(checkCtx context.Context) error {
			_, err := checkLive(checkCtx, selRes.SnapshotRevision)
			return err
		},
	})
	if prob != nil {
		return nil, prob
	}
	if _, err := checkLive(ctx, selRes.SnapshotRevision); err != nil {
		return nil, suggestGuardProblem(ctx, "", err, true)
	}
	sug.Resources = resources
	return sug, nil
}

// mergeSubjectStateSummary 把主体摘要与本次参与的维度合并；目标主体不重复追加维度行。
func mergeSubjectStateSummary(base string, dims uiprotocol.BoardDimensions) string {
	if len(activeBoardDimEntries(dims)) == 0 {
		return base
	}
	lines := []string{}
	if base != "" {
		lines = append(lines, base)
	}
	for _, item := range activeBoardDimEntries(dims) {
		lines = append(lines, item.summaryLabel+"："+item.value)
	}
	return strings.Join(lines, "\n")
}

func buildManualSuggestTagSet(goalID string, tax *recall.Taxonomy, dims uiprotocol.BoardDimensions) (*recall.TagSet, *uiprotocol.Problem) {
	active := activeBoardDimEntries(dims)
	if len(active) == 0 {
		return nil, nil
	}
	ts, err := recall.NewTagSet("goal", goalID, tax)
	if err != nil {
		return nil, problem(uiprotocol.CodeInvalidArgument, "维度标注参数不合法。", false)
	}
	edits := make([]recall.TagInput, 0, len(active))
	for _, item := range active {
		edits = append(edits, recall.TagInput{Dimension: item.key, Values: []string{item.value}, Reason: item.tagReason})
	}
	if err := ts.Revise(tax, recall.TagRevisionRequest{
		ExpectedRevision: ts.Revision,
		Actor:            "user",
		Reason:           "用户纠正维度",
		Edits:            edits,
	}, false); err != nil {
		return nil, problem(uiprotocol.CodeInvalidArgument, "维度标注不符合词表约束。", false)
	}
	return ts, nil
}

func suggestGuardProblem(ctx context.Context, outcome selection.Outcome, err error, postCheck bool) *uiprotocol.Problem {
	if outcome == selection.OutcomeDenied || errors.Is(err, recall.ErrAccessDenied) {
		msg := "预置套件未获授权或已停用，已拒绝生成推荐。"
		if postCheck {
			msg = "返回前复核发现预置套件已撤权或停用，推荐结果已拦截。"
		}
		return problem(uiprotocol.CodeAccessDenied, msg, false)
	}
	if outcome == selection.OutcomeStale || errors.Is(err, recall.ErrSnapshotStale) {
		msg := "目标或预置套件目录修订已变化，旧推荐结果已丢弃，请刷新后重试。"
		if postCheck {
			msg = "返回前复核发现目标或套件目录修订已变化，旧推荐结果已丢弃，请刷新后重试。"
		}
		return problem(uiprotocol.CodeRevisionMismatch, msg, false)
	}
	if postCheck && err != nil {
		return mapError(ctx, err, "套件推荐复核失败。")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return mapError(ctx, err, "套件推荐已取消或超时。")
	}
	return nil
}

func (s *Service) loadLiveSuites(ctx context.Context) (liveSuiteSnapshot, error) {
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return liveSuiteSnapshot{}, err
	}
	defer func() { _ = cat.Close() }()

	listed, err := cat.ListDocs(ctx, "")
	if err != nil {
		return liveSuiteSnapshot{}, err
	}
	snap := liveSuiteSnapshot{entriesByID: make(map[string]liveSuiteEntry, len(listed)), builtinRevisions: make(map[string]int, len(listed))}
	for _, sd := range listed {
		snap.builtinRevisions[sd.SuiteID] = sd.Revision
		info, ok := lookupBuiltinSuite(sd.SuiteID, strconv.Itoa(sd.Revision))
		if !ok {
			continue
		}
		entryID, ok := suiteSelectionEntryIDs[sd.SuiteID]
		if !ok {
			continue
		}
		snap.entriesByID[entryID] = liveSuiteEntry{info: info, docs: sd}
		snap.entryIDs = append(snap.entryIDs, entryID)
	}
	slices.Sort(snap.entryIDs)

	snap.authRev = shortHash("auth-", s.boardWorkspaceID()+"|"+strings.Join(snap.entryIDs, ","), 8)

	var catBuf strings.Builder
	for _, entryID := range snap.entryIDs {
		le := snap.entriesByID[entryID]
		tags := slices.Clone(le.docs.Tags)
		slices.Sort(tags)
		fmt.Fprintf(&catBuf, "%s@%s|%s|%s;", le.info.SuiteID, le.info.SuiteRevision, le.docs.ManifestDigest, strings.Join(tags, ","))
	}
	snap.catalogRev = shortHash("cat-", catBuf.String(), 8)
	return snap, nil
}

func buildAuthorizedSuiteSnapshot(wsID, subjectID string, revision uint64, live liveSuiteSnapshot, dims uiprotocol.BoardDimensions) recall.Snapshot {
	entries := make([]recall.Entry, 0, len(live.entryIDs))
	for _, e := range selection.DualSceneCatalog() {
		le, ok := live.entriesByID[e.ID]
		if e.Kind != "suite" || !ok || e.Revision != le.info.SuiteRevision {
			continue
		}
		e.Rules = projectSuiteRules(e.ID, e.Rules, dims)
		entries = append(entries, e)
	}
	return recall.Snapshot{
		ID: fmt.Sprintf("board-suggest:%s:%s:%d", wsID, subjectID, revision),
		Revision: recall.SnapshotRevision{
			CatalogRevision:  live.catalogRev,
			AuthRevision:     live.authRev,
			TaxonomyRevision: selection.DualSceneTaxonomyRevision,
		},
		Grant: recall.Grant{
			SubjectID:            wsID,
			AllowedPurposes:      []string{"general"},
			AllowedEntryIDs:      slices.Clone(live.entryIDs),
			TrustSnapshotEntries: false,
		},
		Entries: entries,
	}
}

// projectSuiteRules 将套件规则投影到本次参与建议的维度集合；
// 为女装售前套件补全 domain_object=womenswear 通则，并始终保留硬性排除规则避免补查绕过。
func projectSuiteRules(entryID string, rules []recall.ApplicabilityRule, dims uiprotocol.BoardDimensions) []recall.ApplicabilityRule {
	active := activeBoardDimEntries(dims)
	if len(active) == 0 {
		return slices.Clone(rules)
	}
	out := make([]recall.ApplicabilityRule, 0, len(rules))
	for _, r := range rules {
		conds := make(map[string]recall.DimensionCondition, len(active))
		for _, item := range active {
			if c, ok := r.Conditions[item.key]; ok {
				conds[item.key] = recall.DimensionCondition{Values: slices.Clone(c.Values), CoverDescendants: c.CoverDescendants}
			} else if entryID == selection.EntryPresalesSuite && item.key == "domain_object" {
				conds[item.key] = recall.DimensionCondition{Values: []string{"womenswear"}, CoverDescendants: true}
			}
		}
		if len(conds) == 0 && len(r.Excludes) == 0 {
			continue
		}
		out = append(out, recall.ApplicabilityRule{
			ID:         r.ID,
			Conditions: conds,
			Excludes:   maps.Clone(r.Excludes),
		})
	}
	return out
}

func (s *Service) buildBoardSemanticSearcher(hook *boardSuggestHook) (recall.SemanticSearcher, func()) {
	if hook != nil && hook.semantic != nil {
		return hook.semantic, func() {}
	}
	return s.buildLocalQ8SemanticSearcher(hook)
}

func (s *Service) buildResourceSemanticSearcher(hook *boardSuggestHook) (recall.SemanticSearcher, func()) {
	if hook != nil && hook.resourceSemantic != nil {
		return hook.resourceSemantic, func() {}
	}
	return s.buildLocalQ8SemanticSearcher(hook)
}

func (s *Service) buildLocalQ8SemanticSearcher(hook *boardSuggestHook) (recall.SemanticSearcher, func()) {
	dataDir := localrecall.DefaultDataDir()
	if hook != nil && strings.TrimSpace(hook.localRecallDir) != "" {
		dataDir = hook.localRecallDir
	}
	var (
		mu  sync.Mutex
		mgr *localrecall.Manager
	)
	cleanup := func() {
		mu.Lock()
		m := mgr
		mgr = nil
		mu.Unlock()
		if m != nil {
			_ = m.Close()
		}
	}
	searcher := func(ctx context.Context, snap recall.Snapshot, queryText, instruction string, limit int) (recall.SemanticResponse, error) {
		installed, enabled := readLocalRecallModelState(dataDir)
		if !installed || !enabled {
			return recall.SemanticResponse{}, fmt.Errorf("%w: 本地 Q8 语义模型未安装或已关闭", recall.ErrModelUnavailable)
		}
		mu.Lock()
		if mgr == nil {
			opened, err := localrecall.Open(localrecall.Config{DataDir: dataDir})
			if err != nil {
				mu.Unlock()
				return recall.SemanticResponse{}, err
			}
			mgr = opened
		}
		m := mgr
		mu.Unlock()
		return m.Search(ctx, snap, queryText, instruction, limit)
	}
	return searcher, cleanup
}

func readLocalRecallModelState(dataDir string) (bool, bool) {
	if strings.TrimSpace(dataDir) == "" {
		return false, false
	}
	var st struct {
		Installed bool `json:"installed"`
		Enabled   bool `json:"enabled"`
	}
	if raw, err := os.ReadFile(filepath.Join(dataDir, "model-state.json")); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	return st.Installed, st.Enabled
}

func buildGoalQueryText(g goalbook.Goal) string {
	raw := make([]string, 0, 2+len(g.Constraints)+len(g.Acceptance))
	raw = append(raw, g.Title, g.Objective)
	raw = append(raw, g.Constraints...)
	raw = append(raw, g.Acceptance...)
	parts := raw[:0]
	for _, item := range raw {
		if t := strings.TrimSpace(item); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

func buildGoalStateSummary(g goalbook.Goal, dims uiprotocol.BoardDimensions) string {
	lines := []string{"目标标题：" + strings.TrimSpace(g.Title)}
	if obj := strings.TrimSpace(g.Objective); obj != "" {
		lines = append(lines, "目标正文："+obj)
	}
	for _, item := range activeBoardDimEntries(dims) {
		lines = append(lines, item.summaryLabel+"："+item.value)
	}
	return strings.Join(lines, "\n")
}

func projectSuiteSuggestion(
	subj suggestSubject,
	dims uiprotocol.BoardDimensions,
	live liveSuiteSnapshot,
	res selection.SelectionResult,
) (*uiprotocol.SuiteSuggestion, *uiprotocol.Problem) {
	cands := make([]uiprotocol.SuiteCandidate, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		le, ok := live.entriesByID[c.EntryID]
		if !ok {
			continue
		}
		sources, matchLevel, reason := formatCandidateEvidence(c)
		cands = append(cands, uiprotocol.SuiteCandidate{
			SuiteID:       le.info.SuiteID,
			SuiteRevision: le.info.SuiteRevision,
			Name:          le.info.Name,
			Sources:       sources,
			MatchLevel:    matchLevel,
			Reason:        reason,
		})
	}

	notes, degraded := formatChannelNotes(res)
	var sugDims *uiprotocol.BoardDimensions
	if !boardDimsEmpty(dims) {
		cp := dims
		sugDims = &cp
	}
	sug := &uiprotocol.SuiteSuggestion{
		GoalID:       subj.id,
		Revision:     subj.revision,
		Deliverable:  dims.Deliverable,
		Intent:       dims.Intent,
		Dimensions:   sugDims,
		Degraded:     degraded,
		ChannelNotes: notes,
		Candidates:   cands,
	}

	switch res.Outcome {
	case selection.OutcomeSelected:
		if res.Selected == nil {
			return nil, problem(uiprotocol.CodeInternal, "套件推荐结果异常。", false)
		}
		le, ok := live.entriesByID[res.Selected.EntryID]
		if !ok {
			return nil, problem(uiprotocol.CodeAccessDenied, "推荐的套件不在当前工作区授权范围内，已拦截。", false)
		}
		sug.Status = "recommended"
		sug.DecidedBy = res.DecidedBy
		sug.Recommended = le.info.SuiteID
		sug.RecommendedRev = le.info.SuiteRevision
		sug.Reason = formatSelectedReason(le, res, degraded, !boardDimsEmpty(dims))

	case selection.OutcomeManualChoice:
		sug.Status = "manual_choice"
		sug.DecidedBy = "manual_required"
		sug.NeedsClarify = true
		sug.Degraded = degraded || hasRejectedGeneralProposal(res)
		sug.ClarifyPrompt = "现有候选存在歧义且未自动定案，请查看候选依据后按 u 手选套件或纠正 deliverable/intent/stage/domain_object 维度。"
		sug.Reason = formatManualReason(res, sug.Degraded)

	case selection.OutcomeClarify:
		sug.Status = "empty_no_match"
		sug.DecidedBy = "recall_empty"
		sug.NeedsClarify = true
		sug.ClarifyPrompt = "当前授权套件中没有匹配项。请补充目标说明、调整分类或手动选择套件。"
		sug.Reason = sug.ClarifyPrompt
		if degraded {
			sug.Reason += "（本地 Q8 语义模型未就绪，本次仅经维度树与 BM25 检索）"
		}

	case selection.OutcomeUnavailable:
		sug.Status = "unavailable"
		sug.DecidedBy = "recall_fault"
		sug.Unavailable = true
		sug.Degraded = true
		sug.Reason = "补查通道发生故障或超时且无可用候选，已与无匹配区分；请稍后重试或直接按 u 手选套件。"

	default:
		return nil, problem(uiprotocol.CodeInternal, "未知套件推荐状态。", false)
	}
	return sug, nil
}

func formatCandidateEvidence(c recall.Candidate) (sources []string, matchLevel string, reason string) {
	parts := make([]string, 0, len(c.Sources))
	add := func(srcLabel, level, detail string) {
		sources = appendUnique(sources, srcLabel)
		if matchLevel == "" {
			matchLevel = level
		}
		parts = append(parts, detail)
	}
	for _, src := range c.Sources {
		switch src.Kind {
		case recall.SourceTree:
			lvl, detail := formatDimensionPaths(src.DimensionPaths)
			add("维度树", lvl, detail)
		case recall.SourceSemanticDomain:
			add("职业微调语义", "专业语义补查", fmt.Sprintf("职业微调语义补查（第 %d 名，分值 %.2f）", src.Rank, src.RawScore))
		case recall.SourceBM25:
			detail := fmt.Sprintf("BM25 关键词补查（分值 %.2f）", src.RawScore)
			if len(src.MatchedTerms) > 0 {
				detail = fmt.Sprintf("BM25 关键词补查（命中词：%s，分值 %.2f）", strings.Join(src.MatchedTerms, "、"), src.RawScore)
			}
			add("BM25", "关键词补查", detail)
		case recall.SourceSemanticGeneral:
			add("通用 Q8 离线语义", "离线语义补查", fmt.Sprintf("通用 Q8 离线语义补查（仅候选发现，第 %d 名，余弦 %.2f）", src.Rank, src.RawScore))
		}
	}
	if len(parts) == 0 {
		return sources, matchLevel, "已获授权候选"
	}
	return sources, matchLevel, strings.Join(parts, "；")
}

func formatDimensionPaths(paths []recall.DimensionMatchPath) (level string, detail string) {
	if len(paths) == 0 {
		return "精确命中", "维度树规则匹配"
	}
	hasAncestor, hasManual := false, false
	items := make([]string, 0, len(paths))
	for _, p := range paths {
		if p.Origin == recall.OriginManual {
			hasManual = true
		}
		if p.Level == recall.MatchLevelGeneralAncestor {
			hasAncestor = true
			items = append(items, fmt.Sprintf("%s=%s（上级通则 %s）", p.Dimension, p.QueryValue, strings.Join(p.Path, "->")))
		} else {
			items = append(items, fmt.Sprintf("%s=%s（精确命中）", p.Dimension, p.MatchedNode))
		}
	}
	level, prefix := "精确命中", "维度树"
	if hasAncestor {
		level = "上级通则"
	}
	if hasManual {
		prefix = "维度树（人工纠正）"
	}
	return level, prefix + "：" + strings.Join(items, "、")
}

func formatChannelNotes(res selection.SelectionResult) ([]string, bool) {
	notes := make([]string, 0, len(res.RecallChannels)+2)
	degraded := res.RecallStatus == recall.StatusDegraded
	for _, ch := range res.RecallChannels {
		note, chDegraded := formatSingleChannelNote(ch)
		if note != "" {
			notes = append(notes, note)
		}
		degraded = degraded || chDegraded
	}
	if slices.ContainsFunc(res.Trace, func(tr selection.TraceStep) bool {
		return tr.Tier == selection.TierIndustryDecision && tr.Action == "skipped"
	}) {
		notes = append(notes, "行业决策模型：未安装，已跳过")
	}
	switch {
	case res.Stats.GeneralDecisionCalls == 0:
		notes = append(notes, "通用决策模型：未调用")
	case res.Outcome == selection.OutcomeSelected && res.DecidedTier == selection.TierGeneralDecision:
		notes = append(notes, "通用决策模型：未决歧义兜底建议（本机模型，未校准）")
	default:
		notes = append(notes, "通用决策模型：不可用、已拦截或主动弃选，已交人工选择")
	}
	return notes, degraded
}

func formatSingleChannelNote(ch recall.ChannelReport) (string, bool) {
	switch ch.Channel {
	case string(recall.SourceTree):
		return fmt.Sprintf("维度树：命中 %d 项", ch.ReturnedCount), false
	case "semantic", string(recall.SourceSemanticGeneral), string(recall.SourceSemanticDomain):
		switch ch.State {
		case recall.ChannelOK:
			if ch.Channel == string(recall.SourceSemanticDomain) {
				return fmt.Sprintf("职业微调语义补查：返回 %d 项", ch.ReturnedCount), false
			}
			return fmt.Sprintf("通用 Q8 离线语义补查：返回 %d 项（仅候选发现）", ch.ReturnedCount), false
		case recall.ChannelSkipped:
			return "本地 Q8 离线语义补查：已跳过", false
		case recall.ChannelModelMissing, recall.ChannelNotConfigured:
			return "本地 Q8 语义模型未安装或未启用，已降级仅用维度树与 BM25", true
		case recall.ChannelTimeout:
			return "本地 Q8 离线语义补查超时，已降级", true
		default:
			return "本地 Q8 离线语义补查故障，已降级", true
		}
	case string(recall.SourceBM25):
		switch ch.State {
		case recall.ChannelOK:
			return fmt.Sprintf("BM25 关键词补查：返回 %d 项", ch.ReturnedCount), false
		case recall.ChannelSkipped:
			return "BM25 关键词补查：已跳过", false
		case recall.ChannelTimeout:
			return "BM25 关键词补查超时", true
		default:
			return "BM25 关键词补查故障", true
		}
	default:
		return "", false
	}
}

var suggestTierLabels = map[int]string{
	selection.TierDimension:        "第 1 级维度树确定",
	selection.TierDomainRecall:     "第 2 级职业微调召回确定",
	selection.TierIndustryDecision: "第 3 级行业决策模型 确定",
	selection.TierBM25:             "第 4 级 BM25 关键词补查确定",
	selection.TierGeneralDecision:  "第 5 级本机通用决策模型在歧义候选中兜底建议（未校准，需人工确认）",
}

func formatSelectedReason(le liveSuiteEntry, res selection.SelectionResult, degraded, manualDims bool) string {
	tierDesc := suggestTierLabels[res.DecidedTier]
	if res.DecidedTier == selection.TierDimension && manualDims {
		tierDesc = "第 1 级维度树（人工纠正维度优先）确定"
	} else if tierDesc == "" {
		tierDesc = "规则确定"
	}
	msg := fmt.Sprintf("由%s推荐 %s（%s，修订 %s）", tierDesc, le.info.Name, le.info.SuiteID, le.info.SuiteRevision)
	if degraded {
		msg += "；本地 Q8 未就绪或单路异常，本次处于降级模式"
	}
	return msg + "（仅建议，不改变当前选用状态）。"
}

func formatManualReason(res selection.SelectionResult, degraded bool) string {
	base := "高优先级来源未能唯一确定且候选存在歧义"
	if hasRejectedGeneralProposal(res) {
		last := res.Proposals[len(res.Proposals)-1]
		switch {
		case last.Status == selection.ProposalQuarantined:
			base += "，通用决策模型输出异常或未获授权已被拦截，已转人工选择"
		case last.Abstained:
			base += "，通用决策模型主动弃选，已转人工选择"
		default:
			base += "，通用决策模型当前不可用，已降级转人工选择"
		}
	} else {
		base += "，已保留获准候选交人工选择"
	}
	if degraded && !strings.Contains(base, "降级") {
		base += "（存在通道降级）"
	}
	return base + "（仅建议，不改变当前选用状态）。"
}

func hasRejectedGeneralProposal(res selection.SelectionResult) bool {
	return slices.ContainsFunc(res.Proposals, func(p selection.DecisionProposal) bool {
		return p.Tier == selection.TierGeneralDecision && p.Status != selection.ProposalAccepted
	})
}
