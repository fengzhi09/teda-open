package backend

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/recall"
	"teda/internal/selection"
	"teda/internal/suiterun"
	"teda/internal/uiprotocol"
)

const (
	presalesSuiteRevision    = "2"
	presalesSuiteRevisionInt = 2
	presalesAuthorizedStore  = "A"
)

type suiteStepHook struct {
	onResult       func(suiteID, stepEntryID string, res selection.StagedResult, err error)
	overrideStepID func(suiteID, stepEntryID string) string
	overrideScope  func(suiteID, stepEntryID string, scope map[string]string) map[string]string
	beforeCheck    func(ctx context.Context, suiteID string, expected recall.SnapshotRevision) error
}

var (
	testSuiteStepHookMu sync.RWMutex
	testSuiteStepHook   *suiteStepHook
)

func setTestSuiteStepHook(h *suiteStepHook) {
	testSuiteStepHookMu.Lock()
	testSuiteStepHook = h
	testSuiteStepHookMu.Unlock()
}

func getTestSuiteStepHook() *suiteStepHook {
	testSuiteStepHookMu.RLock()
	h := testSuiteStepHook
	testSuiteStepHookMu.RUnlock()
	return h
}

type suiteStepSpec struct {
	suiteID      string
	rev          int
	revStr       string
	capEntryID   string
	purpose      string
	allowedSteps []string
	grantScope   map[string]string
}

func (s suiteStepSpec) allowedEntryIDs() []string {
	ids := make([]string, 0, 1+len(s.allowedSteps))
	ids = append(ids, s.capEntryID)
	ids = append(ids, s.allowedSteps...)
	slices.Sort(ids)
	return ids
}

var (
	codingSuiteSpec = suiteStepSpec{
		suiteID:      codingSuiteID,
		rev:          codingSuiteRevisionInt,
		revStr:       codingSuiteRevision,
		capEntryID:   selection.EntryCodingSuite,
		purpose:      "coding",
		allowedSteps: []string{selection.EntryCodingExecuteDAG, selection.EntryCodingVerifyDAG},
	}
	presalesSuiteSpec = suiteStepSpec{
		suiteID:    uiprotocol.SuiteCustomerServiceID,
		rev:        presalesSuiteRevisionInt,
		revStr:     presalesSuiteRevision,
		capEntryID: selection.EntryPresalesSuite,
		purpose:    "presales",
		allowedSteps: []string{
			selection.EntryPresalesClarify,
			selection.EntryPresalesEvidenceA,
			selection.EntryPresalesDraft,
		},
		grantScope: map[string]string{"store": presalesAuthorizedStore},
	}
)

type authorizedSuiteMeta struct {
	workspaceID string
	spec        suiteStepSpec
	allowedIDs  []string
	rev         recall.SnapshotRevision
}

type suiteStepCheck struct {
	entryID     string
	scope       map[string]string
	measurement string
}

// verifyCodingSuiteStepBinding 通过 selection.SelectStaged 核验编码套件实时授权与固定执行 DAG 节点归属。
func (s *Service) verifyCodingSuiteStepBinding(ctx context.Context, cat *builtins.Catalog) *uiprotocol.Problem {
	return s.verifySuiteStepChecks(ctx, cat, codingSuiteSpec, func() ([]suiteStepCheck, *uiprotocol.Problem) {
		return []suiteStepCheck{{entryID: selection.EntryCodingExecuteDAG}}, nil
	})
}

// verifyCodingMeasurementStep selects the existing independent verifier step using only the
// measured method and the workbench's current authorization. Selection itself is read-only.
func (s *Service) verifyCodingMeasurementStep(ctx context.Context, method string) *uiprotocol.Problem {
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return problem(uiprotocol.CodeDependencyUnavailable, "无法打开预置套件目录以核验独立验收入口。", false)
	}
	defer cat.Close()
	return s.verifySuiteStepChecks(ctx, cat, codingSuiteSpec, func() ([]suiteStepCheck, *uiprotocol.Problem) {
		return []suiteStepCheck{{entryID: selection.EntryCodingVerifyDAG, measurement: method}}, nil
	})
}

// verifyPresalesSuiteStepBinding 根据真实套件授权、已核对预算与显式店铺要求，通过 selection.SelectStaged 核验售前步骤归属与授权。
func (s *Service) verifyPresalesSuiteStepBinding(ctx context.Context, cat *builtins.Catalog, g goalbook.Goal) *uiprotocol.Problem {
	_, hasBudget := suiterun.ExtractValidBudgetFen(g)
	return s.verifyPresalesSuiteStepBindingForScope(ctx, cat, g, presalesAuthorizedStore, hasBudget, false)
}

// verifyPresalesSuiteStepBindingForScope 按当前真实授权店铺核验售前步骤归属与授权；
// 非默认店铺（如 S1、S2）按实际授权店铺构造最小快照并校验跨店拒绝，默认 A 店保留 B 店经 SelectStaged 拒绝路径。
func (s *Service) verifyPresalesSuiteStepBindingForScope(
	ctx context.Context,
	cat *builtins.Catalog,
	g goalbook.Goal,
	authorizedStore string,
	readyForEvidence bool,
	structuredFit bool,
) *uiprotocol.Problem {
	if g.Suite == nil || g.Suite.SuiteID != presalesSuiteSpec.suiteID || g.Suite.SuiteRevision != presalesSuiteSpec.revStr {
		return problem(uiprotocol.CodeInvalidState, "目标未绑定 teda/customer-service 修订 2，不能走售前客服套件流程。", false)
	}
	authStore := strings.TrimSpace(authorizedStore)
	if authStore == "" {
		authStore = presalesAuthorizedStore
	}
	spec := presalesSuiteSpec
	spec.grantScope = map[string]string{"store": authStore}
	return s.verifySuiteStepChecks(ctx, cat, spec, func() ([]suiteStepCheck, *uiprotocol.Problem) {
		storeScope := authStore
		if !structuredFit {
			resolved, denyMsg, ok := parsePresalesStoreScopeForAuthorized(g, authStore)
			if !ok {
				return nil, problem(uiprotocol.CodeAccessDenied, denyMsg, false)
			}
			storeScope = resolved
		}
		if !readyForEvidence {
			return []suiteStepCheck{{entryID: selection.EntryPresalesClarify}}, nil
		}
		evidenceEntryID := selection.EntryPresalesEvidenceA
		if authStore == presalesAuthorizedStore && storeScope == "B" {
			evidenceEntryID = selection.EntryPresalesEvidenceB
		}
		return []suiteStepCheck{
			{entryID: evidenceEntryID, scope: map[string]string{"store": storeScope}},
			{entryID: selection.EntryPresalesDraft},
		}, nil
	})
}

func (s *Service) verifySuiteStepChecks(
	ctx context.Context,
	cat *builtins.Catalog,
	spec suiteStepSpec,
	resolveSteps func() ([]suiteStepCheck, *uiprotocol.Problem),
) *uiprotocol.Problem {
	meta, prob := loadAuthorizedSuiteMeta(ctx, cat, s.boardWorkspaceID(), spec)
	if prob != nil {
		return prob
	}
	steps, prob := resolveSteps()
	if prob != nil {
		return prob
	}

	hook := getTestSuiteStepHook()
	snap := buildMinimalSuiteStepSnapshot(meta)
	checkRev := func(checkCtx context.Context, expected recall.SnapshotRevision) (recall.SnapshotRevision, error) {
		if checkCtx.Err() != nil {
			return recall.SnapshotRevision{}, recall.ErrCancelled
		}
		if hook != nil && hook.beforeCheck != nil {
			if err := hook.beforeCheck(checkCtx, meta.spec.suiteID, expected); err != nil {
				return recall.SnapshotRevision{}, err
			}
		}
		live, prob := loadAuthorizedSuiteMeta(checkCtx, cat, meta.workspaceID, meta.spec)
		if prob != nil {
			return recall.SnapshotRevision{}, fmt.Errorf("%w: %s", recall.ErrAccessDenied, prob.Message)
		}
		// The optional measurement tag set is request-local and immutable. Recheck
		// the catalog, authorization and taxonomy from the durable source.
		live.rev.TagRevision = expected.TagRevision
		if live.rev != expected {
			return live.rev, fmt.Errorf("%w: 套件 %s 授权或目录修订已变化", recall.ErrSnapshotStale, meta.spec.suiteID)
		}
		return live.rev, nil
	}

	sel, tax, err := selection.NewDualSceneSelector(
		recall.Options{CheckRevision: checkRev},
		selection.Options{CheckRevision: checkRev},
	)
	if err != nil {
		return problem(uiprotocol.CodeDependencyUnavailable, "无法初始化套件步骤校验器。", true)
	}

	capReq := selection.Request{
		RequestID:     "cap:" + meta.spec.suiteID,
		Stage:         "capability",
		Mode:          selection.ModeSingle,
		Snapshot:      snap,
		ManualEntryID: meta.spec.capEntryID,
		KindFilter:    []string{selection.SuiteKind},
		Query:         recall.Query{Purpose: meta.spec.purpose, SubjectID: meta.workspaceID},
	}

	for _, st := range steps {
		stepID, stepScope := st.entryID, maps.Clone(st.scope)
		if hook != nil {
			if hook.overrideStepID != nil {
				stepID = hook.overrideStepID(meta.spec.suiteID, stepID)
			}
			if hook.overrideScope != nil {
				stepScope = hook.overrideScope(meta.spec.suiteID, stepID, stepScope)
			}
		}
		stepReq := selection.Request{
			RequestID:    "step:" + stepID,
			Stage:        "step",
			Mode:         selection.ModeSingle,
			Snapshot:     snap,
			FixedEntryID: stepID,
			Query:        recall.Query{Purpose: meta.spec.purpose, SubjectID: meta.workspaceID, Scope: stepScope},
		}
		if st.measurement != "" {
			tags, err := recall.NewTagSet("suite", meta.spec.suiteID, tax)
			if err == nil {
				err = tags.ApplyFacts(tax, []recall.TagInput{{
					Dimension: string(recall.W5HHowToMeasure), Values: []string{st.measurement},
				}}, "backend_registry", time.Now(), false)
			}
			if err != nil {
				return problem(uiprotocol.CodeInvalidState, "登记的独立验收方式未通过词表核验。", false)
			}
			stepReq.FixedEntryID = ""
			stepReq.KindFilter = []string{"step"}
			stepReq.Query.Tags = tags
			stepReq.Query.DisableBackfill = true
		}
		res, selErr := sel.SelectStaged(ctx, selection.StagedRequest{Capability: capReq, Step: stepReq})
		if hook != nil && hook.onResult != nil {
			hook.onResult(meta.spec.suiteID, stepID, res, selErr)
		}
		if prob := stagedStepProblem(meta.spec.suiteID, stepID, res, selErr); prob != nil {
			return prob
		}
	}
	return nil
}

func loadAuthorizedSuiteMeta(
	ctx context.Context,
	cat *builtins.Catalog,
	workspaceID string,
	spec suiteStepSpec,
) (authorizedSuiteMeta, *uiprotocol.Problem) {
	docs, err := cat.ListDocs(ctx, spec.suiteID)
	if err != nil {
		return authorizedSuiteMeta{}, problem(uiprotocol.CodeAccessDenied, fmt.Sprintf("预置套件 %s 未获授权或已停用。", spec.suiteID), false)
	}
	idx := slices.IndexFunc(docs, func(d builtins.SuiteDocs) bool {
		return d.SuiteID == spec.suiteID && d.Revision == spec.rev
	})
	if idx < 0 {
		return authorizedSuiteMeta{}, problem(uiprotocol.CodeAccessDenied, fmt.Sprintf("预置套件 %s 修订 %d 未获授权或已停用。", spec.suiteID, spec.rev), false)
	}

	allowedIDs := spec.allowedEntryIDs()
	suiteTag := spec.suiteID + "@" + spec.revStr
	rev := recall.SnapshotRevision{
		CatalogRevision:  shortHash("cat-", suiteTag+"|"+docs[idx].ManifestDigest, 8),
		AuthRevision:     shortHash("auth-", workspaceID+"|"+suiteTag+"|"+strings.Join(allowedIDs, ","), 8),
		TaxonomyRevision: selection.DualSceneTaxonomyRevision,
	}
	return authorizedSuiteMeta{workspaceID: workspaceID, spec: spec, allowedIDs: allowedIDs, rev: rev}, nil
}

// buildMinimalSuiteStepSnapshot 仅装入当前真实获准的套件与已授权步骤入口，不注入未获准套件或跨店权限。
func buildMinimalSuiteStepSnapshot(meta authorizedSuiteMeta) recall.Snapshot {
	entries := make([]recall.Entry, 0, len(meta.allowedIDs))
	entryIDs := make([]string, 0, len(meta.allowedIDs))
	authStore := strings.TrimSpace(meta.spec.grantScope["store"])
	for _, e := range selection.DualSceneCatalog() {
		if e.Revision != meta.spec.revStr || !slices.Contains(meta.allowedIDs, e.ID) {
			continue
		}
		if e.ID == selection.EntryPresalesEvidenceA && authStore != "" && authStore != presalesAuthorizedStore {
			clonedScope := maps.Clone(e.Scope)
			if clonedScope == nil {
				clonedScope = map[string]string{}
			}
			clonedScope["store"] = authStore
			e.Scope = clonedScope
		}
		entries = append(entries, e)
		entryIDs = append(entryIDs, e.ID)
	}
	slices.Sort(entryIDs)

	return recall.Snapshot{
		ID:       fmt.Sprintf("suite-step:%s:%s@%s", meta.workspaceID, meta.spec.suiteID, meta.spec.revStr),
		Revision: meta.rev,
		Grant: recall.Grant{
			SubjectID:            meta.workspaceID,
			AllowedPurposes:      []string{meta.spec.purpose},
			AllowedEntryIDs:      entryIDs,
			Scope:                maps.Clone(meta.spec.grantScope),
			TrustSnapshotEntries: false,
		},
		Entries: entries,
	}
}

func stagedStepProblem(suiteID, stepID string, res selection.StagedResult, err error) *uiprotocol.Problem {
	if err == nil &&
		res.Capability.Outcome == selection.OutcomeSelected &&
		res.Step != nil &&
		res.Step.Outcome == selection.OutcomeSelected &&
		res.Step.Selected != nil &&
		res.Step.Selected.EntryID == stepID {
		return nil
	}
	if errors.Is(err, recall.ErrSnapshotStale) ||
		res.Capability.Outcome == selection.OutcomeStale ||
		(res.Step != nil && res.Step.Outcome == selection.OutcomeStale) {
		return problem(uiprotocol.CodeRevisionMismatch, fmt.Sprintf("套件 %s 授权或目录修订已变化，请刷新后重试。", suiteID), false)
	}
	if errors.Is(err, recall.ErrAccessDenied) ||
		errors.Is(err, selection.ErrStagedConflict) ||
		res.Capability.Outcome == selection.OutcomeDenied ||
		(res.Step != nil && res.Step.Outcome == selection.OutcomeDenied) {
		return problem(uiprotocol.CodeAccessDenied, fmt.Sprintf("套件 %s 步骤 %s 未获授权或归属不匹配，已拒绝执行。", suiteID, stepID), false)
	}
	return problem(uiprotocol.CodeInvalidState, fmt.Sprintf("套件 %s 步骤 %s 校验未通过。", suiteID, stepID), false)
}

const (
	storeJoinSepPattern = `[ \t]*(?:[/,&+]|、|和|与|或|及)[ \t]*`
	zhStoreNounPattern  = `(?:门店|店铺|店)`
)

var (
	// 所有显式店铺正则均不消费左右 ASCII 词边界字符，交由字节边界校验，避免相邻片段互相吞字或误伤英文普通词。
	storeKeyPrefixRe        = regexp.MustCompile(`(?i)store(?:[_-]?id)?[ \t]*[:=][ \t]*`)
	storeSingleTokenRe      = regexp.MustCompile(`^[A-Za-z0-9_*-]+(?:[.~][A-Za-z0-9_*-]+)*`)
	storeListSepRe          = regexp.MustCompile(`^[ \t]*(?:[/&+]|、|和|与|或|及)[ \t]*`)
	storeCommaSepRe         = regexp.MustCompile(`^[ \t]*,[ \t]*`)
	storeQuantifierPrefixRe = regexp.MustCompile(`^(?:款|件|条|套|个|元|块|折|版|字|型|级|类|码)`)
	storeASCIIValueTokRe    = regexp.MustCompile(`[A-Za-z0-9_*-]+(?:[.~][A-Za-z0-9_*-]+)*`)
	storeSepIDRe            = regexp.MustCompile(`(?i)store[-_]([A-Za-z]|[0-9]{1,2})`)
	storeWordPhraseRe       = regexp.MustCompile(`[Ss][Tt][Oo][Rr][Ee][ \t]+([A-Za-z](?:[ \t]*(?:[/,&+]|、|和|与|或|及|[Aa][Nn][Dd]|[Oo][Rr])[ \t]*[A-Za-z])+|(?:[A-Z]|[b-z])|#?[0-9]{1,2})`)
	storePrefixWordRe       = regexp.MustCompile(`([B-Hb-hJ-Zj-z][ \t]+|[A-Za-z]-)[Ss][Tt][Oo][Rr][Ee]`)
	zhLetterStoreRe         = regexp.MustCompile(`([A-Za-z](?:` + storeJoinSepPattern + `[A-Za-z])*)[ \t]*(?:号)?` + zhStoreNounPattern)
	zhAlnumStoreRe          = regexp.MustCompile(`([A-Za-z][A-Za-z0-9_-]*[0-9][A-Za-z0-9_-]*)[ \t]*(?:号)?` + zhStoreNounPattern)
	zhABPairStoreRe         = regexp.MustCompile(`(?i)(?:AB|BA)[ \t]*(?:两[ \t]*家?)?` + zhStoreNounPattern)
	zhLabelColonPrefixRe    = regexp.MustCompile(`(?:店铺|门店)[ \t]*[:=][ \t]*`)
	zhSelfStorePrefixRe     = regexp.MustCompile(`^(?:本店|当前` + zhStoreNounPattern + `)`)
	zhLabelBareStoreRe      = regexp.MustCompile(`(?:店铺|门店)[ \t]*([A-Za-z](?:` + storeJoinSepPattern + `[A-Za-z])*|[A-Za-z][0-9]+|[0-9]{1,2}[ \t]*号)`)
	zhNumberedStoreRe       = regexp.MustCompile(`(?:第[ \t]*)?(?:[0-9]{1,2}|[一二三四五六七八九十甲乙丙丁])[ \t]*(?:号)?[ \t]*(?:门店|店铺|分店|店)`)
	zhAmbiguousStoreRe      = regexp.MustCompile(
		`跨` + zhStoreNounPattern +
			`|(?:多|两|双|各|全部|所有|其他|其它|别的|别家|另一|另1|外|他|隔壁|友|某|任意|任一|哪|随便哪)(?:家|个)?(?:门店|店铺|分店|店)` +
			`|非本店|(?:分店|总店|旗舰店)`,
	)
)

// resolvePresalesStoreScope 从目标正文、标题与已有约束中识别显式店铺要求，避免拿固定 A 店透传跨店用户输入。
// 未显式指定店铺或仅指定 A 店时返回 ("A", true)；仅显式指定 B 店时返回 ("B", true) 交由 SelectStaged 按授权拒绝；
// 多店冲突、其他未授权店铺或无法确定的显式店铺要求返回 ("", false)。
func resolvePresalesStoreScope(g goalbook.Goal) (string, bool) {
	store, _, ok := parsePresalesStoreScope(g)
	return store, ok
}

func parsePresalesStoreScope(g goalbook.Goal) (string, string, bool) {
	return parsePresalesStoreScopeForAuthorized(g, presalesAuthorizedStore)
}

func parsePresalesStoreScopeForAuthorized(g goalbook.Goal, authorizedStore string) (string, string, bool) {
	authRaw := strings.TrimSpace(authorizedStore)
	if authRaw == "" {
		authRaw = presalesAuthorizedStore
	}
	authUpper := strings.ToUpper(authRaw)
	var (
		stores    []string
		ambiguous bool
	)
	for _, line := range collectPresalesScopeLines(g) {
		lineStores, lineAmbig := scanPresalesStoreLine(normalizeStoreScanText(line))
		if lineAmbig {
			ambiguous = true
		}
		for _, st := range lineStores {
			if st != "" && !slices.Contains(stores, st) {
				stores = append(stores, st)
			}
		}
	}
	if ambiguous {
		return "", "目标包含无法确认为当前授权本店的显式店铺要求，已拒绝执行。", false
	}
	if len(stores) == 0 {
		return authRaw, "", true
	}
	if len(stores) > 1 {
		return "", "目标同时请求多个店铺，超出当前授权本店范围，已拒绝执行。", false
	}
	if stores[0] == authUpper {
		return authRaw, "", true
	}
	if authUpper == presalesAuthorizedStore && stores[0] == "B" {
		return "B", "", true
	}
	return "", "目标请求的店铺超出当前授权本店范围，已拒绝执行。", false
}

func collectPresalesScopeLines(g goalbook.Goal) []string {
	raw := make([]string, 0, 2+len(g.Constraints)+len(g.Acceptance)+len(g.Refs))
	raw = append(raw, g.Title, g.Objective)
	raw = append(raw, g.Constraints...)
	raw = append(raw, g.Acceptance...)
	for _, ref := range g.Refs {
		if sc := strings.TrimSpace(ref.Scope); sc != "" {
			raw = append(raw, sc)
		}
	}
	lines := make([]string, 0, len(raw))
	for _, item := range raw {
		for _, part := range strings.Split(item, "\n") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				lines = append(lines, trimmed)
			}
		}
	}
	return lines
}

// normalizeStoreScanText 将全角 ASCII 字符与全角空格归一化为半角，保留换行与中文顿号语义。
func normalizeStoreScanText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= '！' && r <= '～':
			b.WriteRune(r - 0xFEE0)
		case r == '\u3000':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIWordByte(b byte) bool {
	return isASCIILetter(b) || (b >= '0' && b <= '9') || b == '_'
}

func hasLeftASCIIBoundary(s string, idx int) bool {
	return idx == 0 || !isASCIIWordByte(s[idx-1])
}

func hasRightASCIIBoundary(s string, idx int) bool {
	return idx == len(s) || !isASCIIWordByte(s[idx])
}

func parseStoreKeyValues(rest string) ([]string, bool) {
	first := storeSingleTokenRe.FindString(rest)
	if first == "" {
		return nil, false
	}
	tokens := []string{first}
	cur := rest[len(first):]
	for {
		if sep := storeListSepRe.FindString(cur); sep != "" {
			next := cur[len(sep):]
			tok := storeSingleTokenRe.FindString(next)
			if tok == "" {
				break
			}
			tokens = append(tokens, tok)
			cur = next[len(tok):]
			continue
		}
		if sep := storeCommaSepRe.FindString(cur); sep != "" {
			next := cur[len(sep):]
			tok := storeSingleTokenRe.FindString(next)
			if len(tok) == 1 && isASCIILetter(tok[0]) && !storeQuantifierPrefixRe.MatchString(next[1:]) {
				tokens = append(tokens, tok)
				cur = next[1:]
				continue
			}
		}
		break
	}
	return tokens, true
}

func scanPresalesStoreLine(line string) ([]string, bool) {
	var (
		stores    []string
		ambiguous bool
	)
	addStore := func(raw string) {
		v := strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(raw, "#")))
		if v != "" && !slices.Contains(stores, v) {
			stores = append(stores, v)
		}
	}
	addLetters := func(raw string) {
		for i := 0; i < len(raw); i++ {
			if isASCIILetter(raw[i]) {
				addStore(raw[i : i+1])
			}
		}
	}
	consumeKeyValues := func(rest string, allowSelf bool) {
		if allowSelf && zhSelfStorePrefixRe.MatchString(rest) {
			return
		}
		tokens, ok := parseStoreKeyValues(rest)
		if !ok {
			ambiguous = true
			return
		}
		for _, tok := range tokens {
			addStore(tok)
		}
	}

	// 1. 英文键值 store:/store=/store_id: 与中文键值 店铺:/门店=
	for _, loc := range storeKeyPrefixRe.FindAllStringIndex(line, -1) {
		if hasLeftASCIIBoundary(line, loc[0]) {
			consumeKeyValues(line[loc[1]:], false)
		}
	}
	for _, loc := range zhLabelColonPrefixRe.FindAllStringIndex(line, -1) {
		consumeKeyValues(line[loc[1]:], true)
	}

	// 2. 英文连字符/下划线形式 store-B / store_b / store-2
	for _, loc := range storeSepIDRe.FindAllStringSubmatchIndex(line, -1) {
		if hasLeftASCIIBoundary(line, loc[0]) && hasRightASCIIBoundary(line, loc[1]) {
			addStore(line[loc[2]:loc[3]])
		}
	}

	// 3. 英文空格短语 Store B / store B / Store A and B / Store 2
	for _, loc := range storeWordPhraseRe.FindAllStringSubmatchIndex(line, -1) {
		if !hasLeftASCIIBoundary(line, loc[0]) || !hasRightASCIIBoundary(line, loc[1]) {
			continue
		}
		val := line[loc[2]:loc[3]]
		if strings.ContainsAny(val, "0123456789") {
			addStore(val)
			continue
		}
		for _, tok := range storeASCIIValueTokRe.FindAllString(val, -1) {
			if len(tok) == 1 {
				addStore(tok)
			}
		}
	}

	// 4. 英文前置形式 B store / B-store / A-store（避开普通冠词 "a store"、"I store" 与前一键值尾部拼接如 "appstore:B store"）
	for _, loc := range storePrefixWordRe.FindAllStringSubmatchIndex(line, -1) {
		if !hasLeftASCIIBoundary(line, loc[0]) || !hasRightASCIIBoundary(line, loc[1]) {
			continue
		}
		if loc[0] > 0 && (line[loc[0]-1] == ':' || line[loc[0]-1] == '=') {
			continue
		}
		addStore(line[loc[2] : loc[2]+1])
	}

	// 5. 中文前置字母 A店 / B店 / A、B店 / B和A店 / AB店、字母数字编号 S1店 / SHOP-01店 与中文无冒号标签 店铺B / 店铺B1 / 店铺2号
	for _, loc := range zhLetterStoreRe.FindAllStringSubmatchIndex(line, -1) {
		if hasLeftASCIIBoundary(line, loc[0]) {
			addLetters(line[loc[2]:loc[3]])
		}
	}
	for _, loc := range zhAlnumStoreRe.FindAllStringSubmatchIndex(line, -1) {
		if hasLeftASCIIBoundary(line, loc[0]) {
			addStore(line[loc[2]:loc[3]])
		}
	}
	for _, loc := range zhABPairStoreRe.FindAllStringIndex(line, -1) {
		if hasLeftASCIIBoundary(line, loc[0]) {
			addStore("A")
			addStore("B")
		}
	}
	for _, loc := range zhLabelBareStoreRe.FindAllStringSubmatchIndex(line, -1) {
		val := line[loc[2]:loc[3]]
		if strings.HasSuffix(val, "号") {
			ambiguous = true
			continue
		}
		if !hasRightASCIIBoundary(line, loc[1]) {
			continue
		}
		if strings.ContainsAny(val, "0123456789") {
			addStore(val)
			continue
		}
		addLetters(val)
	}

	// 6. 数字/中文序号店（排除“店庆”）与显式跨店/多店/未知店铺表述
	for _, loc := range zhNumberedStoreRe.FindAllStringIndex(line, -1) {
		if hasLeftASCIIBoundary(line, loc[0]) && !strings.HasPrefix(line[loc[1]:], "庆") {
			ambiguous = true
		}
	}
	if zhAmbiguousStoreRe.MatchString(line) {
		ambiguous = true
	}

	return stores, ambiguous
}
