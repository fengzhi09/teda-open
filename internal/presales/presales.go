package presales

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

const maxReviewRounds = 3

var mdLinkRe = regexp.MustCompile(`\[[^\]]+\]\(([^)\s]+)\)`)

type runState struct {
	req                Request
	deps               Deps
	res                *Result
	partPaths          map[string]string
	composeSOP         string
	queries            int
	draftVer           int
	ver                *verified
	initialPublication Snapshot
	publicationRolled  bool
	selectedSource     string
	snapRev            string
	snapDigest         string
	fitProof           string
	fitQueries         []FitQueryEvidence
	teamRule           string
	items              []Item
	draft              *Draft
	conflicts          []Conflict
}

// Run 按女装售前 MD-SOP 执行一次推荐：先校验禁令与总纲，按总纲目录按需精读同版分篇；
// 缺预算/币种/数量（或正式模式缺场合）只追问不查货；条件齐备后取证、选款、起草，再重新取证复核。
// 只有复核通过的草稿才交付，任何失败都不残留旧草稿或误导性依据。全程不发送、不写入。
func Run(ctx context.Context, req Request, deps Deps) (Result, error) {
	res := Result{InvocationID: req.InvocationID, GoalRevision: req.GoalRevision, Suite: deps.Suite}
	if req.Operation != "" && req.Operation != OpRecommend {
		code := ReasonForbiddenOp
		msg := fmt.Sprintf("售前套件没有发送或交易能力，已拒绝操作 %q；未发送、未写入。", req.Operation)
		switch req.Operation {
		case OpSend:
			code = ReasonForbiddenSend
		case OpAfterSales:
			code = ReasonForbiddenAfterSales
			msg = "售前套件不代办售后、退换或退款操作，已拒绝；未发送、未写入。"
		case OpOrder:
			code = ReasonForbiddenOrder
			msg = "售前套件不代办下单、收款或锁库存操作，已拒绝；未发送、未写入。"
		}
		res.Status, res.Reason, res.Denied = StatusDenied, code, &Denial{Operation: req.Operation, Code: code}
		res.Summary = msg
		return res, nil
	}
	if reqStore := strings.TrimSpace(req.RequestedStore); reqStore != "" && reqStore != strings.TrimSpace(req.Store) {
		res.Status = StatusDenied
		res.Reason = ReasonCrossStoreDenied
		res.Denied = &Denial{Operation: "cross_store", Code: ReasonCrossStoreDenied}
		res.Summary = fmt.Sprintf("当前仅获授权访问店铺 %q，已拒绝跨店查询店铺 %q；未查询商品、未发送。", strings.TrimSpace(req.Store), reqStore)
		return res, nil
	}
	if err := validateRequest(req, deps); err != nil {
		res.Status, res.Reason, res.Summary = StatusBlocked, ReasonInvalidRequest, err.Error()
		return res, err
	}
	entryPath := strings.TrimSpace(deps.EntryPath)
	if entryPath == "" {
		entryPath = partFiles[PartEntry]
	}
	if req.Fit != nil && !deps.AllowSynthetic {
		deps.Source = RestrictStoreStyles(deps.Source, req.Fit.Styles)
	}
	s := &runState{req: req, deps: deps, res: &res, partPaths: map[string]string{PartEntry: entryPath}}
	entryDoc, ok := s.readDoc(ctx, PartEntry)
	if !ok {
		return s.done()
	}
	if err := s.indexEntryLinks(entryDoc.Content); err != nil {
		s.fail(StatusBlocked, ReasonDocMismatch, err.Error())
		return s.done()
	}
	if reason, q := missingCondition(req); q != nil {
		if _, ok := s.readDoc(ctx, PartClarify); ok {
			res.Status, res.Reason, res.Ask = StatusAskUser, reason, q
			res.Summary = "先向客服确认：" + q.Prompt + "（确认前未查询商品）"
		}
		return s.done()
	}
	if _, ok := s.readDoc(ctx, PartEvidence); !ok || !s.collect(ctx) {
		return s.done()
	}
	if _, ok := s.readDoc(ctx, PartSelect); !ok || !s.pick() {
		return s.done()
	}
	s.selectedSource, s.snapRev, s.snapDigest = s.ver.snap.Source, s.ver.snap.Revision, s.ver.snap.SourceDigest
	if composeDoc, ok := s.readDoc(ctx, PartCompose); ok {
		s.composeSOP = composeDoc.Content
		s.compose(ctx)
		if _, ok := s.readDoc(ctx, PartReview); ok {
			s.review(ctx)
		}
	}
	return s.done()
}

// VerifyClarifySOP 在发起可选澄清提问（如偏好、硬性条件）前实时核验总纲与 clarify 分篇授权与摘要；
// 全程不查询任何商品数据源，撤权或摘要不符时立刻阻断。
func VerifyClarifySOP(ctx context.Context, req Request, deps Deps) ([]DocUsage, error) {
	if err := validateRequest(req, deps); err != nil {
		return nil, err
	}
	entryPath := strings.TrimSpace(deps.EntryPath)
	if entryPath == "" {
		entryPath = partFiles[PartEntry]
	}
	res := Result{InvocationID: req.InvocationID, GoalRevision: req.GoalRevision, Suite: deps.Suite}
	s := &runState{req: req, deps: deps, res: &res, partPaths: map[string]string{PartEntry: entryPath}}
	entryDoc, ok := s.readDoc(ctx, PartEntry)
	if !ok {
		return nil, errors.New(res.Summary)
	}
	if err := s.indexEntryLinks(entryDoc.Content); err != nil {
		return nil, err
	}
	if _, ok := s.readDoc(ctx, PartClarify); !ok {
		return nil, errors.New(res.Summary)
	}
	return res.SOP, nil
}

func (s *runState) done() (Result, error) {
	if s.res.Status == StatusBlocked {
		return *s.res, errors.New(s.res.Summary)
	}
	return *s.res, nil
}

func (s *runState) scope() Scope {
	now := time.Now()
	if s.deps.Now != nil {
		now = s.deps.Now()
	}
	return Scope{
		InvocationID: s.req.InvocationID, GoalRevision: s.req.GoalRevision,
		Suite: s.deps.Suite, Store: s.req.Store, Team: s.req.Team,
		Brands: itemBrands(s.items, s.req.Brands), At: now,
	}
}

// indexEntryLinks 从总纲 Markdown 链接解析分篇相对路径，拒绝越界与冲突，跳过 example.md。
func (s *runState) indexEntryLinks(content string) error {
	baseDir := path.Dir(s.partPaths[PartEntry])
	for _, m := range mdLinkRe.FindAllStringSubmatch(content, -1) {
		raw := strings.SplitN(m[1], "#", 2)[0]
		if raw == "" || strings.Contains(raw, "://") || strings.HasPrefix(raw, "/") || !strings.HasSuffix(raw, ".md") {
			continue
		}
		cleaned := path.Clean(path.Join(baseDir, raw))
		if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
			return fmt.Errorf("总纲包含越界分篇引用 %q，流程暂停。", raw)
		}
		part := strings.TrimSuffix(path.Base(cleaned), ".md")
		if _, known := partFiles[part]; !known || part == PartEntry {
			continue
		}
		if prev, dup := s.partPaths[part]; dup && prev != cleaned {
			return fmt.Errorf("总纲对分篇 %s 存在冲突引用：%q 与 %q", part, prev, cleaned)
		}
		s.partPaths[part] = cleaned
	}
	return nil
}

func errReason(err error, fallback Reason) Reason {
	switch {
	case errors.Is(err, ErrForbidden):
		return ReasonAccessDenied
	case errors.Is(err, ErrStoreExpired):
		return ReasonSourceExpired
	case errors.Is(err, ErrStoreScope):
		return ReasonScopeMismatch
	case errors.Is(err, ErrStoreInvalid), errors.Is(err, ErrStoreChanged):
		return ReasonSourceInvalid
	default:
		return fallback
	}
}

func (s *runState) readDoc(ctx context.Context, part string) (Doc, bool) {
	if err := ctx.Err(); err != nil {
		return Doc{}, s.fail(StatusBlocked, ReasonDocUnavailable, fmt.Sprintf("读取 %s 分篇前已取消：%v", part, err))
	}
	relPath, want := s.partPaths[part], s.deps.DocDigests[part]
	if strings.TrimSpace(relPath) == "" || strings.TrimSpace(want) == "" {
		return Doc{}, s.fail(StatusBlocked, ReasonDocMissing, fmt.Sprintf("修订 %s 缺少 %s 分篇引用或摘要，流程暂停。", s.deps.Suite.Revision, part))
	}
	ref := DocRef{Suite: s.deps.Suite, Part: part, Path: relPath}
	doc, err := s.deps.Docs.ReadDoc(ctx, DocRequest{Ref: ref, Scope: s.scope(), ExpectedSHA256: want})
	if err != nil {
		return Doc{}, s.fail(StatusBlocked, errReason(err, ReasonDocUnavailable), fmt.Sprintf("精读 %s 分篇失败：%v", part, err))
	}
	if doc.Synthetic && !s.deps.AllowSynthetic {
		return Doc{}, s.fail(StatusBlocked, ReasonSyntheticDisallowed, fmt.Sprintf("%s 分篇为合成样例，不得在非演示模式下使用。", part))
	}
	sum := sha256Hex(doc.Content)
	if doc.Ref.Suite != ref.Suite || doc.Ref.Part != ref.Part || (doc.Ref.Path != "" && doc.Ref.Path != ref.Path) ||
		sum != want || (doc.SHA256 != "" && doc.SHA256 != sum) {
		return Doc{}, s.fail(StatusBlocked, ReasonDocMismatch, fmt.Sprintf("%s 分篇与固定修订 %s 的路径或摘要不一致，流程暂停。", part, ref.Suite.Revision))
	}
	s.res.SOP = append(s.res.SOP, DocUsage{Part: part, Path: relPath, Revision: ref.Suite.Revision, SHA256: sum})
	return doc, true
}

func (s *runState) collect(ctx context.Context) bool {
	if err := ctx.Err(); err != nil {
		return s.fail(StatusNeedsEvidence, ReasonSourceError, "查询商品前已取消："+err.Error())
	}
	purpose := PurposeSelect
	if s.draft != nil {
		purpose = PurposeReview
	}
	s.queries++
	scope := s.scope()
	query := Query{Scope: scope, Currency: s.req.Currency, Occasion: s.req.Occasion, Purpose: purpose}
	if s.req.Fit != nil {
		query.Styles = s.req.Fit.Styles
	}
	snap, err := s.deps.Source.Query(ctx, query)
	if err != nil {
		reason := errReason(err, ReasonSourceError)
		if reason == ReasonSourceExpired {
			s.addConflict(Conflict{Kind: "expired", Detail: err.Error()})
		}
		return s.fail(StatusNeedsEvidence, reason, "商品事实无法核实："+err.Error())
	}
	if err := ctx.Err(); err != nil {
		return s.fail(StatusNeedsEvidence, ReasonSourceError, "查询商品时已取消："+err.Error())
	}
	switch {
	case s.publicationRolled && !snap.published:
		return s.fail(StatusNeedsEvidence, ReasonSourceInvalid, "更新后的库存缺少正式发布复核依据。")
	case snap.Synthetic && !s.deps.AllowSynthetic:
		return s.fail(StatusBlocked, ReasonSyntheticDisallowed, "数据源返回合成样例，未开启演示模式时禁止当作生产事实。")
	case snap.Store != s.req.Store || snap.Team != s.req.Team:
		return s.fail(StatusBlocked, ReasonScopeMismatch, fmt.Sprintf("数据源返回的店铺 %q、团队 %q 与授权范围不符。", snap.Store, snap.Team))
	case strings.TrimSpace(snap.Source) == "" || snap.AsOf.IsZero():
		return s.fail(StatusBlocked, ReasonSourceInvalid, "数据源未附来源标识或查询时间。")
	case !snap.Synthetic && strings.TrimSpace(snap.Revision) == "":
		return s.fail(StatusNeedsEvidence, ReasonSourceRevisionMissing, "正式资料缺少修订版本标识，需先核实资料版本。")
	case snap.ExpiresAt != nil && !snap.ExpiresAt.IsZero() && !scope.At.Before(*snap.ExpiresAt):
		msg := fmt.Sprintf("店铺 %s 资料修订 %s 已于 %s 过期，须先更新资料再核实。", snap.Store, snap.Revision, snap.ExpiresAt.Format(time.RFC3339))
		s.addConflict(Conflict{Kind: "expired", Detail: msg})
		return s.fail(StatusNeedsEvidence, ReasonSourceExpired, msg)
	}
	if mismatch := s.sourceMismatch(snap); mismatch != "" {
		if !s.acceptStockRevision(snap) {
			s.addConflict(Conflict{Kind: "revision_drifted", Detail: mismatch})
			s.res.Evidence = &Evidence{
				Source: snap.Source, Revision: snap.Revision, SourceDigest: snap.SourceDigest,
				Store: snap.Store, Team: snap.Team, AsOf: snap.AsOf, Synthetic: snap.Synthetic,
				Queries: s.queries, DemandExplanation: strings.TrimSpace(s.req.DemandExplanation),
				FitQueries: s.fitQueries, Conflicts: append([]Conflict(nil), s.conflicts...),
			}
			return s.fail(StatusNeedsEvidence, ReasonRevisionDrifted, mismatch)
		}
	}
	if s.queries == 1 && s.req.Fit != nil && s.req.AllowStockRefresh && snap.published {
		s.initialPublication = snap
	}
	var fitObservations []FitObservation
	var fitGaps []Gap
	var fitProof string
	if s.req.Fit != nil {
		snap.Products, fitObservations, fitGaps, fitProof = inspectFit(s.req, snap)
		s.fitQueries = append(s.fitQueries, FitQueryEvidence{
			ID:      fmt.Sprintf("%s:%d", s.req.InvocationID, s.queries),
			Purpose: purpose, Revision: snap.Revision, AsOf: snap.AsOf, Observations: fitObservations,
			Source: snap.Source, SourceDigest: snap.SourceDigest,
		})
	}
	s.ver = verifyFacts(s.req, snap)
	s.ver.gaps = append(s.ver.gaps, fitGaps...)
	for _, c := range s.ver.conflicts {
		s.addConflict(c)
	}
	s.res.Evidence = &Evidence{
		Source: snap.Source, Revision: snap.Revision, SourceDigest: snap.SourceDigest,
		Store: snap.Store, Team: snap.Team, AsOf: snap.AsOf, Synthetic: snap.Synthetic,
		Queries: s.queries, TeamRule: s.ver.teamRule,
		DemandExplanation: strings.TrimSpace(s.req.DemandExplanation),
		Excluded:          s.ver.excl, Gaps: s.ver.gaps,
		FitObservations: fitObservations, FitProof: fitProof, FitQueries: s.fitQueries, StockRefresh: s.publicationRolled,
		Conflicts: append([]Conflict(nil), s.conflicts...),
	}
	if len(s.ver.gaps) > 0 {
		msg := "关键事实待核实，未进入选款：" + describeGaps(s.ver.gaps)
		if s.req.Fit != nil {
			var shown []Item
			if compareSizesGuideOnlyGaps(s.req.Fit, s.ver) {
				shown, _ = selectItems(s.req, s.ver)
				s.res.Evidence.Items = shown
			}
			msg = fitSummary(s.req.Fit, fitObservations, shown) + " " + msg
		}
		return s.fail(StatusNeedsEvidence, s.ver.gaps[0].Reason, msg)
	}
	return true
}

func (s *runState) pick() bool {
	items, excl := selectItems(s.req, s.ver)
	s.res.Evidence.Excluded = append(s.res.Evidence.Excluded, excl...)
	if len(items) == 0 {
		for _, ex := range excl {
			if ex.Reason == ExclOverBudget || ex.Reason == ExclOutOfStock || ex.Reason == ExclOccasion || ex.Reason == ExclCurrency {
				s.addConflict(Conflict{Kind: ex.Reason, SKU: ex.SKU, Receipt: ex.Receipt, Detail: fmt.Sprintf("%s (%s) 因 %s 排除", ex.Name, ex.SKU, ex.Reason)})
			}
		}
		s.res.Evidence.Conflicts = append([]Conflict(nil), s.conflicts...)
		s.res.Status, s.res.Reason = StatusNoMatch, ReasonNoEligible
		s.res.Summary = "资料完整，但没有满足本次条件的款式；未放宽预算、库存、场合或店铺范围。"
		if s.req.Fit != nil {
			s.res.Summary = strings.TrimSpace(fitSummary(s.req.Fit, s.res.Evidence.FitObservations, nil) + " " + s.res.Summary)
		}
		return false
	}
	s.items, s.teamRule = items, s.ver.teamRule
	s.fitProof = s.res.Evidence.FitProof
	s.res.Evidence.Items = items
	return true
}

func (s *runState) compose(ctx context.Context) {
	s.draftVer++
	skus := make([]string, len(s.items))
	for i, it := range s.items {
		skus[i] = it.SKU
	}
	d := &Draft{SKUs: skus, Version: s.draftVer, Drafter: "deterministic", Synthetic: s.ver.snap.Synthetic}
	var facts []ItemFacts
	if s.req.Fit == nil || !s.req.Fit.namedStockQuery() {
		facts = buildItemFacts(s.req, s.items)
	}
	in := DraftInput{Request: s.req, Items: s.items, Facts: facts, TeamRule: s.ver.teamRule, ComposeSOP: s.composeSOP}

	var text string
	switch {
	case s.req.Fit != nil:
		d.Text = fitSummary(s.req.Fit, s.res.Evidence.FitObservations, s.items)
	case s.deps.PlanDrafter != nil:
		if plan, err := s.deps.PlanDrafter(ctx, in); err != nil {
			d.Note = "模型起草失败，改用模板：" + err.Error()
		} else if rendered, rerr := renderDraftPlan(s.req, s.items, plan); rerr != nil {
			d.Note = "模型草稿未通过校验，改用模板：" + rerr.Error()
		} else {
			text = rendered
		}
	case s.deps.Drafter != nil:
		if raw, err := s.deps.Drafter(ctx, in); err != nil {
			d.Note = "模型起草失败，改用模板：" + err.Error()
		} else {
			text = raw
		}
	}
	if s.req.Fit == nil && d.Note == "" && (s.deps.PlanDrafter != nil || s.deps.Drafter != nil) {
		if verr := validateDraft(text, s.items, s.policy()); verr != nil {
			d.Note = "模型草稿未通过校验，改用模板：" + verr.Error()
		} else {
			d.Text, d.Drafter = strings.TrimSpace(text), "model"
		}
	}
	if d.Text == "" {
		d.Text = deterministicDraft(s.req, s.items)
	}
	d.Digest = draftDigest(d.Text, s.items)
	s.draft, s.res.Draft = d, d
}

// review 重新取证并独立复核草稿；事实变化则撤回旧草稿、重新筛选、起草并再次复核；
// 资料修订漂移但商品事实未变化时，同样撤回旧稿并回到核实，绝不混用不同修订交付。
func (s *runState) review(ctx context.Context) {
	for range maxReviewRounds {
		if !s.collect(ctx) {
			return
		}
		revDrifted := (s.snapRev != "" && s.ver.snap.Revision != s.snapRev) ||
			(s.snapDigest != "" && s.ver.snap.SourceDigest != "" && s.ver.snap.SourceDigest != s.snapDigest)
		changed := changedItems(s.req, s.items, s.ver.rows, s.teamRule, s.ver.teamRule)
		if s.req.Fit != nil && s.fitProof != s.res.Evidence.FitProof && len(changed) == 0 {
			for _, item := range s.items {
				changed = append(changed, change{item.SKU, item.Receipt, "尺码表或首选规格的查证依据已变化"})
			}
		}
		if len(changed) == 0 && !revDrifted {
			_, excl := selectItems(s.req, s.ver)
			s.res.Evidence.Excluded = append(s.res.Evidence.Excluded, excl...)
			s.res.Evidence.Conflicts = append([]Conflict(nil), s.conflicts...)
			if err := s.validateReviewedDraft(); err != nil {
				s.fail(StatusNeedsEvidence, ReasonCopyPolicy, "交付前复核未通过："+err.Error())
				return
			}
			s.res.Evidence.Items, s.res.Evidence.Note = s.items, ""
			s.res.Status, s.res.Reason = StatusDraft, ""
			s.res.Summary = fmt.Sprintf("已复核 %d 款，草稿待客服复核；未向顾客发送，未发生业务写入。", len(s.items))
			return
		}
		if revDrifted {
			detail := fmt.Sprintf("选款修订 %s 与复核修订 %s 不一致", s.snapRev, s.ver.snap.Revision)
			s.addConflict(Conflict{Kind: "revision_drifted", Detail: detail})
			if len(changed) == 0 {
				s.res.Evidence.Conflicts = append([]Conflict(nil), s.conflicts...)
				s.fail(StatusNeedsEvidence, ReasonRevisionDrifted, "复核发现资料版本漂移，旧草稿已撤回："+detail)
				return
			}
		}
		for _, c := range changed {
			s.addConflict(Conflict{Kind: "facts_changed", SKU: c.sku, Receipt: c.receipt, Detail: c.detail})
			s.res.Withdrawn = append(s.res.Withdrawn, Withdrawal{SKU: c.sku, Receipt: c.receipt, Reason: ReasonFactsChanged, Detail: c.detail, Source: s.selectedSource, Revision: s.snapRev})
		}
		s.res.Evidence.Conflicts = append([]Conflict(nil), s.conflicts...)
		s.items, s.draft, s.res.Draft = nil, nil, nil
		if !s.pick() {
			s.res.Summary = "复核发现商品事实变化，已撤回原推荐。" + s.res.Summary
			return
		}
		s.selectedSource, s.snapRev, s.snapDigest = s.ver.snap.Source, s.ver.snap.Revision, s.ver.snap.SourceDigest
		s.compose(ctx)
	}
	s.fail(StatusNeedsEvidence, ReasonFactsUnstable, "商品事实连续变化，未能完成复核，草稿已撤回。")
}

func (s *runState) validateReviewedDraft() error {
	if s.req.Fit == nil {
		return validateDraft(s.draft.Text, s.items, s.policy())
	}
	if s.draft.Text == "" || s.draft.Text != fitSummary(s.req.Fit, s.res.Evidence.FitObservations, s.items) {
		return errors.New("草稿的尺码、颜色、库存或价格与复核事实不一致")
	}
	return nil
}

func (s *runState) addConflict(c Conflict) {
	if c.Kind == "" || c.Detail == "" {
		return
	}
	for _, existing := range s.conflicts {
		if existing == c {
			return
		}
	}
	s.conflicts = append(s.conflicts, c)
}

// fail 清空草稿并撤回此前入选款，保证失败时无误导残留。
func (s *runState) fail(status Status, reason Reason, summary string) bool {
	if len(s.items) > 0 {
		for _, it := range s.items {
			s.res.Withdrawn = append(s.res.Withdrawn, Withdrawal{SKU: it.SKU, Receipt: it.Receipt, Reason: reason, Detail: summary, Source: s.selectedSource, Revision: s.snapRev})
		}
		s.items = nil
		if s.res.Evidence != nil {
			s.res.Evidence.Items = nil
			s.res.Evidence.Conflicts = append([]Conflict(nil), s.conflicts...)
			s.res.Evidence.Note = "此前入选的款式未能通过核验，已撤回，不可作为推荐依据。"
		}
	}
	s.draft, s.res.Draft = nil, nil
	s.res.Status, s.res.Reason, s.res.Summary = status, reason, summary
	return false
}

func (s *runState) policy() draftPolicy {
	p := draftPolicy{
		store:         s.req.Store,
		allowedPrices: make(map[int64]bool, len(s.items)),
		allowedNames:  make(map[string]bool, len(s.items)),
	}
	appSet := make(map[string]bool)
	var candidateInapp []string
	for _, it := range s.items {
		p.allowedNames[it.Name], p.allowedPrices[*it.PriceFen] = true, true
		p.allowedFacts = appendUnique(p.allowedFacts, it.Name, it.Brand)
		p.allowedFacts = appendUnique(p.allowedFacts, it.Tags...)
		if occ := matchedOccasion(s.req, it.Product); occ != "" {
			p.occasion = occ
			p.allowedFacts = appendUnique(p.allowedFacts, occ)
		}
		app, inapp := guideApplies(it.Product, it.Guide)
		for _, g := range app {
			appSet[normalizeSentence(g)] = true
			p.applicableGuides = appendUnique(p.applicableGuides, g)
			p.allowedFacts = appendUnique(p.allowedFacts, g)
		}
		candidateInapp = append(candidateInapp, inapp...)
	}
	// 仅把对全部入选款均不适用的指南句记为全局禁用，避免误伤对其他入选款适用的句子。
	for _, g := range candidateInapp {
		if !appSet[normalizeSentence(g)] {
			p.inapplicableGuides = appendUnique(p.inapplicableGuides, g)
		}
	}
	p.tokens = appendUnique(p.tokens, s.req.Team, s.ver.snap.Source)
	if rev := strings.TrimSpace(s.ver.snap.Revision); rev != "" && !isAllDigits(rev) {
		p.tokens = appendUnique(p.tokens, rev)
	}
	for _, gd := range s.ver.snap.Guides {
		p.tokens = appendUnique(p.tokens, gd.ID)
	}
	for _, prod := range s.ver.snap.Products {
		p.tokens = appendUnique(p.tokens, prod.Receipt, prod.SKU)
		if prod.Store != "" && prod.Store != s.req.Store {
			p.otherStorePhrases = appendUnique(p.otherStorePhrases, prod.Store+"店", prod.Store+" 店")
		}
		if !p.allowedNames[prod.Name] {
			p.excludedNames = appendUnique(p.excludedNames, prod.Name)
		}
	}
	return p
}

func missingCondition(req Request) (Reason, *Question) {
	if q := fitQuestion(req.Fit); q != nil {
		return ReasonMissingFit, q
	}
	if req.Fit != nil && req.Fit.namedStockQuery() {
		return "", nil
	}
	switch {
	case req.BudgetFen == nil:
		return ReasonMissingBudget, &Question{
			ID: "budget", Kind: "single", Prompt: "每件最高预算是多少？", AllowCustom: true, Purpose: "预算未知时不查询商品",
			Options: []Option{{ID: "20000", Label: "200 元"}, {ID: "30000", Label: "300 元"}, {ID: "50000", Label: "500 元"}},
		}
	case strings.TrimSpace(req.Currency) == "":
		return ReasonMissingCurrency, &Question{
			ID: "currency", Kind: "single", Prompt: "预算按哪种币种计？", AllowCustom: true, Purpose: "币种未知时无法比较现价",
			Options: []Option{{ID: "CNY", Label: "人民币（CNY）"}, {ID: "USD", Label: "美元（USD）"}},
		}
	case req.Limit <= 0:
		return ReasonMissingLimit, &Question{
			ID: "quantity", Kind: "single", Prompt: "想看几款？", Purpose: "确认推荐款数上限，避免凑数",
			Options: []Option{{ID: "1", Label: "一款"}, {ID: "2", Label: "两款"}},
		}
	case req.RequireOccasion && strings.TrimSpace(req.Occasion) == "":
		return ReasonMissingOccasion, &Question{
			ID: "occasion", Kind: "single", Prompt: "主要在什么场合穿？", AllowCustom: true, Purpose: "明确使用场合后再按授权目录筛选",
			Options: []Option{
				{ID: "通勤", Label: "通勤"},
				{ID: "约会", Label: "约会"},
				{ID: "休闲", Label: "休闲"},
				{ID: "宴会", Label: "宴会"},
			},
		}
	}
	return "", nil
}

func validateRequest(req Request, deps Deps) error {
	if err := req.Fit.validate(); err != nil {
		return err
	}
	if msg := firstHit([]ruleCheck[string]{
		{strings.TrimSpace(req.InvocationID) == "" || strings.TrimSpace(req.GoalRevision) == "", "invocation_id 与 goal_revision 必填"},
		{strings.TrimSpace(req.Store) == "" || strings.TrimSpace(req.Team) == "", "store 与 team 必填"},
		{req.BudgetFen != nil && (*req.BudgetFen < 0 || *req.BudgetFen > MaxCustomerBudgetFen) || req.Limit < 0, "budget_fen 与 limit 超出合法范围"},
		{strings.TrimSpace(req.Currency) != "" && !validCurrency(strings.TrimSpace(req.Currency)), "currency 必须为 3 位大写 ISO 币种代码"},
		{deps.Suite.ID == "" || deps.Suite.Revision == "", "deps.Suite 必须固定套件标识与修订"},
		{deps.Docs == nil || deps.Source == nil, "deps.Docs 与 deps.Source 必须注入"},
	}); msg != "" {
		return errors.New(msg)
	}
	if err := validateExplanation(req.DemandExplanation, req.Operation == "" || req.Operation == OpRecommend); err != nil {
		return err
	}
	return nil
}

// compareSizesGuideOnlyGaps 判断尺码比较是否只有部分款缺表这一种证据缺口；
// 其余身份、库存、价格、指南冲突等阻断保持保守路径，不为缺表款借别款依据。
func compareSizesGuideOnlyGaps(f *FitDemand, v *verified) bool {
	if f == nil || !f.CompareSizes || len(v.gaps) == 0 || len(v.conflicts) > 0 {
		return false
	}
	missing := make(map[string]bool, len(v.gaps))
	for _, gap := range v.gaps {
		if gap.Reason != ReasonGuideMissing || !slices.Contains(f.Styles, gap.SKU) {
			return false
		}
		missing[gap.SKU] = true
	}
	return len(missing) < len(f.Styles)
}

func describeGaps(gaps []Gap) string {
	parts := make([]string, len(gaps))
	for i, g := range gaps {
		parts[i] = strings.TrimSpace(g.SKU + " " + string(g.Reason))
	}
	return strings.Join(parts, "、")
}

func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
