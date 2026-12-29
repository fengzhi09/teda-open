package selection

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"teda/internal/decision"
	"teda/internal/recall"
)

// Selector 实现协议 3.4 的分步选用与五级优先级决策层，复用 recall.Engine 与本机决策模型。
type Selector struct {
	tax    *recall.Taxonomy
	recall *recall.Engine
	opts   Options
}

func NewSelector(tax *recall.Taxonomy, re *recall.Engine, opts Options) (*Selector, error) {
	if tax == nil || re == nil {
		return nil, fmt.Errorf("%w: 词表与召回引擎不能为空", ErrInvalidRequest)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	applyDefaultMin(&opts.DomainMinScore, 0, defaultDomainRecallMinScore)
	applyDefaultMin(&opts.DomainMinMargin, 0, defaultDomainRecallMinMargin)
	applyDefaultMin(&opts.BM25MinScore, 0, defaultBM25MinScore)
	applyDefaultMin(&opts.BM25MinLeadRatio, 1, defaultBM25MinLeadRatio)
	applyDefaultMin(&opts.ChoiceMinProb, 0, defaultChoiceMinProb)
	applyDefaultMin(&opts.ChoiceMinMargin, 0, defaultChoiceMinMargin)
	applyDefaultMin(&opts.ChoiceAbstainLimit, 0, defaultChoiceAbstainMax)
	applyDefaultMin(&opts.TagSuggestMinProb, 0, defaultTagSuggestMinProb)
	return &Selector{tax: tax, recall: re, opts: opts}, nil
}

func applyDefaultMin(dst *float64, floor, fallback float64) {
	if *dst <= floor {
		*dst = fallback
	}
}

// Select 对授权快照执行单阶段选用：显式手选/固定步骤 -> 召回与权限检查 -> 五级优先级判别。
func (s *Selector) Select(ctx context.Context, req Request) (SelectionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	start := s.opts.Now()
	mode := req.Mode
	if mode == "" {
		mode = ModeSingle
	}
	res := SelectionResult{
		RequestID:        req.RequestID,
		Stage:            req.Stage,
		SnapshotRevision: req.Snapshot.Revision,
		CheckedAt:        start,
		Trace:            []TraceStep{},
	}
	defer func() { res.Stats.TotalDuration = s.opts.Now().Sub(start) }()

	if err := ctx.Err(); err != nil {
		res.Outcome = OutcomeUnavailable
		res.Summary = fmt.Sprintf("选用已取消或超时：%v", err)
		return res, fmt.Errorf("%w: %v", recall.ErrCancelled, err)
	}

	// 0 级：用户手选 > 代码图固定步骤；均只校验当前授权与修订，不调用模型，失败时直接阻断不降级。
	if id := strings.TrimSpace(req.ManualEntryID); id != "" {
		return s.resolveExplicit(ctx, req, res, id, "manual_selection", "用户手选")
	}
	if id := strings.TrimSpace(req.FixedEntryID); id != "" {
		return s.resolveExplicit(ctx, req, res, id, "fixed_step", "代码图固定步骤")
	}

	// 必要业务条件缺失且未显式手选/固定时，优先向用户澄清，避免越过澄清直接查商品或改文件。
	if len(req.MissingRequired) > 0 && mode == ModeSingle {
		if err := s.checkRevisions(ctx, req.Snapshot.Revision); err != nil {
			outcome, source := revisionFailureOutcome(err, "authorization", "revision_check")
			blockResult(&res, TierExplicit, source, nil, outcome, fmt.Sprintf("权限或修订复核未通过：%v", err))
			return res, err
		}
		if _, err := authorizeOriginalSnapshot(req.Snapshot, req.Query, start); err != nil {
			if errors.Is(err, recall.ErrAccessDenied) {
				blockResult(&res, TierExplicit, "authorization", nil, OutcomeDenied, fmt.Sprintf("权限拒绝：%v", err))
			} else {
				blockResult(&res, TierExplicit, "recall", nil, OutcomeUnavailable, fmt.Sprintf("快照校验失败：%v", err))
			}
			return res, err
		}
		prompt := fmt.Sprintf("缺少必要条件（%s），请先补充确认后再继续", strings.Join(req.MissingRequired, "、"))
		res.ClarifyPrompt = prompt
		blockResult(&res, TierExplicit, "required_conditions", nil, OutcomeClarify, prompt)
		return res, nil
	}

	// 保留原始完整快照交给 recall，在按种类筛选前统一完成原快照全量唯一性与权限收窄。
	q := req.Query
	if len(req.KindFilter) > 0 {
		q.Kinds = slices.Clone(req.KindFilter)
	}

	res.Stats.RecallCalls++
	rec, recErr := s.recall.Recall(ctx, req.Snapshot, q)
	res.RecallStatus = rec.Status
	res.RecallChannels = rec.Channels
	res.SnapshotRevision = rec.Revision
	res.Conflicts = slices.Clone(rec.Conflicts)
	res.Warnings = slices.Clone(rec.Warnings)
	res.Stats.BlockedUnauthorized = rec.BlockedUnauthorized
	for _, ch := range rec.Channels {
		if !ch.Invoked {
			continue
		}
		switch ch.Channel {
		case string(recall.SourceBM25):
			res.Stats.BM25Calls++
		case "semantic", string(recall.SourceSemanticGeneral), string(recall.SourceSemanticDomain):
			res.Stats.SemanticCalls++
		}
	}

	// 严格区分拒绝、过期、故障、参数错误与无匹配澄清；无候选时绝不调用决策模型单选。
	switch rec.Status {
	case recall.StatusAccessDenied:
		blockResult(&res, TierExplicit, "authorization", nil, OutcomeDenied, fmt.Sprintf("权限拒绝或已撤权，停止选用：%v", recErr))
		return res, recErr
	case recall.StatusSnapshotStale:
		blockResult(&res, TierExplicit, "revision_check", nil, OutcomeStale, fmt.Sprintf("授权或目录修订已变化，旧候选已丢弃：%v", recErr))
		return res, recErr
	case recall.StatusCancelled, recall.StatusUnavailable:
		res.Outcome, res.DecidedBy = OutcomeUnavailable, "recall"
		res.Summary = fmt.Sprintf("检索通道故障或超时且无可用候选，保留重试：%v", recErr)
		res.Trace = append(res.Trace, TraceStep{Tier: TierExplicit, Source: "recall", Action: "failed", Reason: res.Summary})
		return res, recErr
	case recall.StatusInvalidQuery:
		res.Outcome, res.DecidedBy = OutcomeUnavailable, "recall"
		res.Summary = fmt.Sprintf("查询参数无效：%v", recErr)
		return res, recErr
	}

	candidates := rec.Candidates
	res.Candidates = candidates
	if len(candidates) == 0 {
		res.Outcome, res.DecidedBy = OutcomeClarify, "recall_empty"
		res.ClarifyPrompt = "当前授权范围内未找到匹配入口，请补充目标、交付物或条件后重试"
		res.Summary = "查询成功但无匹配候选，已跳过决策模型单选并转入用户澄清"
		res.Trace = append(res.Trace, TraceStep{Tier: TierDimension, Source: "recall", Action: "skipped", Reason: "无可用候选，不发起模型选择题"})
		return res, nil
	}

	// 资料查找等列表模式：直接返回全部相关候选，不要求决策模型强选一项。
	if mode == ModeList {
		res.Outcome, res.DecidedBy = OutcomeListCandidates, "recall_list"
		res.Summary = fmt.Sprintf("列表模式直接返回 %d 条获准相关候选，无需决策模型单选", len(candidates))
		res.Trace = append(res.Trace, TraceStep{Tier: TierDimension, Source: "list_mode", Action: "adopted", CandidateIDs: candidateIDs(candidates), Reason: res.Summary})
		return res, nil
	}

	return s.decideByPriority(ctx, req, res, candidates)
}

// SelectStaged 执行“按交付物选套件（固定快照修订）-> 按步骤选套件内入口”两阶段选用。
// 第二阶段绑定第一阶段定案的套件与快照修订；调用方预置的作用域、快照或入口与之冲突时直接失败并要求重新选择，不替调用方改写意向。
func (s *Selector) SelectStaged(ctx context.Context, req StagedRequest) (StagedResult, error) {
	capReq := req.Capability
	if capReq.Stage == "" {
		capReq.Stage = "capability"
	}
	// 能力阶段只能定案套件，第二阶段才有可锁定的归属。
	if (len(capReq.KindFilter) > 0 && !slices.Equal(capReq.KindFilter, []string{SuiteKind})) ||
		(len(capReq.Query.Kinds) > 0 && !slices.Equal(capReq.Query.Kinds, []string{SuiteKind})) {
		return StagedResult{}, fmt.Errorf("%w: 能力阶段只能选用套件，KindFilter=%v", ErrInvalidRequest, capReq.KindFilter)
	}
	capReq.KindFilter = []string{SuiteKind}
	capReq.Query.Kinds = nil
	capRes, err := s.Select(ctx, capReq)
	out := StagedResult{Capability: capRes}
	if err != nil || capRes.Outcome != OutcomeSelected || capRes.Selected == nil {
		out.Summary = fmt.Sprintf("能力阶段未定案（%s），未进入步骤选用：%s", capRes.Outcome, capRes.Summary)
		return out, err
	}
	locked := capRes.Selected

	stepReq := req.Step
	if stepReq.Stage == "" {
		stepReq.Stage = "step"
	}
	scopeKey := strings.TrimSpace(req.ScopeKey)
	if scopeKey == "" {
		scopeKey = SuiteKind
	}
	stepReq.Query.Scope = maps.Clone(stepReq.Query.Scope)
	if stepReq.Query.Scope == nil {
		stepReq.Query.Scope = map[string]string{}
	}

	stepRes := SelectionResult{
		RequestID:        stepReq.RequestID,
		Stage:            stepReq.Stage,
		SnapshotRevision: capRes.SnapshotRevision,
		CheckedAt:        s.opts.Now(),
		Trace:            []TraceStep{},
	}
	out.Step = &stepRes
	lockTrace := TraceStep{
		Tier: TierExplicit, Source: "staged_lock", Action: "narrowed", CandidateIDs: []string{locked.EntryID},
		Reason: fmt.Sprintf("步骤阶段已锁定能力 %s@%s 及其快照修订，只在归属该能力的入口中选择", locked.EntryID, locked.Revision),
	}

	var stepErr error
	stepSnapOmitted := isZeroSnapshot(stepReq.Snapshot)
	switch preset, has := stepReq.Query.Scope[scopeKey]; {
	case has && preset != locked.EntryID:
		stepErr = stagedConflict(&stepRes, locked, OutcomeDenied, recall.ErrAccessDenied,
			"步骤阶段预置作用域 %s=%q 与已锁定能力 %q 冲突，未改写调用方意向，请重新选择步骤入口", scopeKey, preset, locked.EntryID)
	case !stepSnapOmitted && !sameSnapshotRevision(stepReq.Snapshot.Revision, capReq.Snapshot.Revision):
		stepErr = stagedConflict(&stepRes, locked, OutcomeStale, recall.ErrSnapshotStale,
			"步骤阶段快照修订 %+v 与能力阶段锁定修订 %+v 不一致，请重新选择", stepReq.Snapshot.Revision, capReq.Snapshot.Revision)
	default:
		if stepSnapOmitted {
			stepReq.Snapshot = capReq.Snapshot
		}
		if stepReq.Query.Purpose == "" {
			stepReq.Query.Purpose = capReq.Query.Purpose
		}
		if stepReq.Query.SubjectID == "" {
			stepReq.Query.SubjectID = capReq.Query.SubjectID
		}
		if !has {
			stepReq.Query.Scope[scopeKey] = locked.EntryID
		}
		stepRes, stepErr = s.Select(ctx, stepReq)
		stepRes.Trace = append([]TraceStep{lockTrace}, stepRes.Trace...)
		// 手选、固定与召回得到的入口一律复核归属：不属于已锁定能力的入口不得带出第二阶段。
		if stepErr == nil && stepRes.Selected != nil && stepRes.Selected.Scope[scopeKey] != locked.EntryID {
			stepErr = stagedConflict(&stepRes, locked, OutcomeDenied, recall.ErrAccessDenied,
				"步骤入口 %s@%s 未归属于已锁定能力 %s@%s，请重新选择", stepRes.Selected.EntryID, stepRes.Selected.Revision, locked.EntryID, locked.Revision)
		}
	}
	if stepErr != nil || stepRes.Outcome != OutcomeSelected || stepRes.Selected == nil {
		out.Summary = fmt.Sprintf("已固定能力 %s@%s；步骤阶段未定案（%s）：%s", locked.EntryID, locked.Revision, stepRes.Outcome, stepRes.Summary)
		return out, stepErr
	}
	out.Summary = fmt.Sprintf("两阶段选用完成：能力 %s@%s（%s）-> 步骤 %s@%s（%s）",
		locked.EntryID, locked.Revision, capRes.DecidedBy, stepRes.Selected.EntryID, stepRes.Selected.Revision, stepRes.DecidedBy)
	return out, nil
}

// sameSnapshotRevision 比较快照身份（目录、授权与词表修订）；TagRevision 由各阶段自己的标签产生，不参与比较。
func sameSnapshotRevision(a, b recall.SnapshotRevision) bool {
	return a.CatalogRevision == b.CatalogRevision && a.AuthRevision == b.AuthRevision && a.TaxonomyRevision == b.TaxonomyRevision
}

func isZeroSnapshot(s recall.Snapshot) bool {
	return s.ID == "" &&
		s.Revision == (recall.SnapshotRevision{}) &&
		len(s.Entries) == 0 &&
		s.Grant.SubjectID == "" &&
		len(s.Grant.AllowedPurposes) == 0 &&
		len(s.Grant.Scope) == 0 &&
		len(s.Grant.AllowedEntryIDs) == 0 &&
		!s.Grant.TrustSnapshotEntries &&
		!s.Grant.Revoked
}

// stagedConflict 把步骤阶段改写为阻断结果，并返回同时带领域冲突标记与底层原因的错误。
func stagedConflict(step *SelectionResult, locked *SelectedEntry, outcome Outcome, cause error, format string, a ...any) error {
	step.Selected = nil
	blockResult(step, TierExplicit, "staged_conflict", []string{locked.EntryID}, outcome, fmt.Sprintf(format, a...))
	return fmt.Errorf("%w: %w", ErrStagedConflict, cause)
}

// ApplyManualOverride 允许人工弃用模型或自动选用结果并纠正为授权快照内的另一入口，保留原提案审计。
func (s *Selector) ApplyManualOverride(ctx context.Context, prev SelectionResult, snap recall.Snapshot, q recall.Query, targetEntryID, actor, reason string) (SelectionResult, error) {
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(targetEntryID) == "" {
		return prev, fmt.Errorf("%w: 必须提供操作者与目标入口标识", ErrManualOverrideInvalid)
	}
	if err := s.checkRevisions(ctx, snap.Revision); err != nil {
		return prev, err
	}
	entry, err := s.verifyEligibleEntry(snap, q, targetEntryID, s.opts.Now())
	if err != nil {
		return prev, fmt.Errorf("%w: %w", ErrManualOverrideInvalid, err)
	}
	out := prev
	var prevID string
	if prev.Selected != nil {
		prevID = prev.Selected.EntryID
	}
	var discarded *DecisionProposal
	if len(prev.Proposals) > 0 {
		last := prev.Proposals[len(prev.Proposals)-1]
		last.Status = ProposalRejected
		discarded = &last
	}
	out.ManualOverride = &ManualOverride{
		Actor:             strings.TrimSpace(actor),
		Reason:            strings.TrimSpace(reason),
		PreviousOutcome:   prev.Outcome,
		PreviousEntryID:   prevID,
		OverriddenEntryID: entry.ID,
		OverriddenRev:     entry.Revision,
		At:                s.opts.Now(),
		DiscardedProposal: discarded,
	}
	out.Outcome = OutcomeSelected
	out.DecidedTier = TierExplicit
	out.DecidedBy = "manual_override"
	out.Selected = newSelectedEntry(entry, nil)
	out.Summary = fmt.Sprintf("已由人工（%s）弃用原决定并纠正为 %s@%s：%s", out.ManualOverride.Actor, entry.ID, entry.Revision, out.ManualOverride.Reason)
	out.Trace = append(out.Trace, TraceStep{
		Tier:         TierExplicit,
		Source:       "manual_override",
		Action:       "adopted",
		CandidateIDs: []string{entry.ID},
		Reason:       out.Summary,
	})
	return out, nil
}

// resolveExplicit 处理第 0 级用户手选和代码图固定步骤，严禁调用模型、越权降级或绕过硬性排除，且阻断时不回显目标 ID。
func (s *Selector) resolveExplicit(ctx context.Context, req Request, res SelectionResult, entryID, source, label string) (SelectionResult, error) {
	if err := s.checkRevisions(ctx, req.Snapshot.Revision); err != nil {
		outcome, _ := revisionFailureOutcome(err, source, source)
		summary := fmt.Sprintf("%s复核时修订已变更：%v", label, err)
		if outcome == OutcomeDenied {
			summary = fmt.Sprintf("%s复核时权限已撤销：%v", label, err)
		}
		blockResult(&res, TierExplicit, source, nil, outcome, summary)
		return res, err
	}
	entry, err := s.verifyEligibleEntry(req.Snapshot, req.Query, entryID, s.opts.Now())
	if err != nil {
		if errors.Is(err, recall.ErrInvalidQuery) {
			blockResult(&res, TierExplicit, source, nil, OutcomeUnavailable, fmt.Sprintf("%s快照或标签校验失败，已阻断且不降级：%v", label, err))
			return res, err
		}
		if errors.Is(err, recall.ErrHardExcluded) {
			blockResult(&res, TierExplicit, source, nil, OutcomeDenied, fmt.Sprintf("%s目标入口命中硬性排除条件，已阻断且不降级：%v", label, err))
			return res, err
		}
		res.Stats.BlockedUnauthorized++
		blockResult(&res, TierExplicit, source, nil, OutcomeDenied, fmt.Sprintf("%s目标入口未获当前授权或不可用，已阻断且不降级：%v", label, err))
		return res, err
	}
	if kinds := effectiveKinds(req); len(kinds) > 0 && !slices.Contains(kinds, entry.Kind) {
		summary := fmt.Sprintf("%s目标入口类型 %q 不符合当前阶段要求", label, entry.Kind)
		blockResult(&res, TierExplicit, source, nil, OutcomeDenied, summary)
		return res, fmt.Errorf("%w: %s", recall.ErrAccessDenied, summary)
	}
	res.Outcome = OutcomeSelected
	res.DecidedTier = TierExplicit
	res.DecidedBy = source
	res.Selected = newSelectedEntry(entry, nil)
	res.Summary = fmt.Sprintf("采用%s %s@%s，通过当前授权与硬排除复核，未调用任何模型", label, entry.ID, entry.Revision)
	res.Trace = append(res.Trace, TraceStep{Tier: TierExplicit, Source: source, Action: "adopted", CandidateIDs: []string{entry.ID}, Reason: res.Summary})
	return res, nil
}

// decideByPriority 严格按 1 维度 -> 2 职业微调召回 -> 3 行业微调决策模型 -> 4 BM25 -> 5 通用决策模型顺序决策。
func (s *Selector) decideByPriority(ctx context.Context, req Request, res SelectionResult, all []recall.Candidate) (SelectionResult, error) {
	pool := all

	// 第 1 级：维度标签。唯一无冲突命中即定案；多项命中则锁定高优先级候选集合，低优先级不得越界覆盖。
	treePool := filterTreeCandidates(pool)
	if len(treePool) == 1 && !hasConflictGroup(res.Conflicts) {
		chosen := treePool[0]
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierDimension, Source: string(recall.SourceTree), Action: "adopted",
			CandidateIDs: []string{chosen.EntryID}, Reason: describeTreeReason(chosen),
		})
		return s.finalizeSelection(ctx, req, res, chosen, TierDimension, string(recall.SourceTree),
			fmt.Sprintf("由第 1 级维度标签唯一选定 %s@%s（%s），未调用决策模型", chosen.EntryID, chosen.Revision, describeTreeReason(chosen)))
	}
	if len(treePool) > 1 {
		pool = treePool
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierDimension, Source: string(recall.SourceTree), Action: "narrowed",
			CandidateIDs: candidateIDs(treePool), Reason: fmt.Sprintf("维度树命中 %d 项存在歧义，候选范围锁定在维度树结果内，不允许树外低优先级覆盖", len(treePool)),
		})
	} else if len(treePool) == 1 {
		pool = treePool
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierDimension, Source: string(recall.SourceTree), Action: "narrowed",
			CandidateIDs: candidateIDs(treePool), Reason: "维度树命中但存在未决冲突，转后续级别核验",
		})
	} else {
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierDimension, Source: string(recall.SourceTree), Action: "skipped", Reason: "维度树未命中，进入第 2 级",
		})
	}

	// 第 2 级：已证明的职业/专业微调召回模型（通用 Q8 不享有此优先级）。
	domainHits := collectSourceHits(pool, func(ms recall.MatchSource) bool {
		return ms.Kind == recall.SourceSemanticDomain && ms.PriorityTier == recall.PriorityDomainRecallModel && strings.TrimSpace(ms.ModelID) != ""
	})
	if len(domainHits) > 0 {
		top := domainHits[0]
		decisive := top.src.RawScore >= s.opts.DomainMinScore && (len(domainHits) == 1 || top.src.RawScore-domainHits[1].src.RawScore >= s.opts.DomainMinMargin)
		if decisive {
			res.Trace = append(res.Trace, TraceStep{
				Tier: TierDomainRecall, Source: string(recall.SourceSemanticDomain), Action: "adopted",
				ModelID: top.src.ModelID, CandidateIDs: []string{top.cand.EntryID},
				Reason: fmt.Sprintf("已证明职业微调召回模型 %s 明确选定（分值 %.2f）", top.src.ModelID, top.src.RawScore),
			})
			return s.finalizeSelection(ctx, req, res, top.cand, TierDomainRecall, string(recall.SourceSemanticDomain),
				fmt.Sprintf("由第 2 级职业微调召回（%s）选定 %s@%s，未调用决策模型", top.src.ModelID, top.cand.EntryID, top.cand.Revision))
		}
		narrowed := candidatesOf(domainHits)
		pool = narrowed
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierDomainRecall, Source: string(recall.SourceSemanticDomain), Action: "narrowed",
			ModelID: top.src.ModelID, CandidateIDs: candidateIDs(narrowed),
			Reason: fmt.Sprintf("职业微调召回命中 %d 项但分差不足或分值偏弱，收窄候选并进入第 3 级", len(domainHits)),
		})
	} else {
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierDomainRecall, Source: string(recall.SourceSemanticDomain), Action: "skipped",
			Reason: "未命中已证明的职业微调召回模型（通用 Q8 仅用于发现候选），跳过第 2 级",
		})
	}

	// 第 3 级：确有安装的行业微调决策模型；未安装或不匹配行业则明确跳过，不拿通用版顶替。
	if reason, ok := industryModelReady(s.opts.Industry, req.RequireIndustry); !ok {
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierIndustryDecision, Source: "industry_decision", Action: "skipped", Reason: reason,
		})
	} else {
		res.Stats.IndustryDecisionCalls++
		prop, chosenID, err := s.proposeChoice(
			ctx, s.opts.Industry.Proposer, TierIndustryDecision, req.RequestID,
			buildChoiceState(req, pool), "按行业规则从给定获准候选中选择最合适的入口，无法确定请弃选。",
			pool, s.opts.Industry.Synthetic, s.opts.Industry.ModelID,
		)
		res.Stats.IndustryDecisionTime += prop.Latency
		res.Proposals = append(res.Proposals, prop)
		if err == nil && chosenID != "" {
			if chosen, ok := findCandidate(pool, chosenID); ok {
				res.Trace = append(res.Trace, TraceStep{
					Tier: TierIndustryDecision, Source: "industry_decision", Action: "adopted",
					ModelID: prop.ModelID, CandidateIDs: []string{chosen.EntryID}, Latency: prop.Latency, Reason: prop.Reason,
				})
				return s.finalizeSelection(ctx, req, res, chosen, TierIndustryDecision, "industry_decision",
					fmt.Sprintf("由第 3 级行业微调决策模型（%s）选定 %s@%s：%s", prop.ModelID, chosen.EntryID, chosen.Revision, prop.Reason))
			}
		}
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierIndustryDecision, Source: "industry_decision", Action: "rejected",
			ModelID: prop.ModelID, CandidateIDs: candidateIDs(pool), Latency: prop.Latency, Reason: prop.Reason,
		})
	}

	// 第 4 级：BM25 关键词匹配。只在依据明确且领先时采纳，绝不按第一条强选。
	bmHits := collectSourceHits(pool, func(ms recall.MatchSource) bool { return ms.Kind == recall.SourceBM25 })
	if len(bmHits) > 0 {
		top := bmHits[0]
		decisive := top.src.RawScore >= s.opts.BM25MinScore && (len(bmHits) == 1 || top.src.RawScore >= bmHits[1].src.RawScore*s.opts.BM25MinLeadRatio)
		if decisive {
			res.Trace = append(res.Trace, TraceStep{
				Tier: TierBM25, Source: string(recall.SourceBM25), Action: "adopted",
				CandidateIDs: []string{top.cand.EntryID},
				Reason:       fmt.Sprintf("BM25 关键词依据充分（命中词 %v，分值 %.2f）", top.src.MatchedTerms, top.src.RawScore),
			})
			return s.finalizeSelection(ctx, req, res, top.cand, TierBM25, string(recall.SourceBM25),
				fmt.Sprintf("由第 4 级 BM25 选定 %s@%s（命中词 %v），未调用通用决策模型", top.cand.EntryID, top.cand.Revision, top.src.MatchedTerms))
		}
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierBM25, Source: string(recall.SourceBM25), Action: "skipped",
			CandidateIDs: candidateIDs(candidatesOf(bmHits)),
			Reason:       fmt.Sprintf("BM25 命中 %d 项但分值不足或存在歧义（最高 %.2f），拒绝按第一条强选，转第 5 级", len(bmHits), top.src.RawScore),
		})
	} else {
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierBM25, Source: string(recall.SourceBM25), Action: "skipped", Reason: "BM25 未在当前候选池命中，转第 5 级",
		})
	}

	// 第 5 级：通用决策模型最后兜底，只在前面全部未决且存在获准候选时调用，允许弃选并交人工选择。
	if s.opts.General == nil {
		res.Outcome, res.DecidedBy = OutcomeManualChoice, "manual_required"
		res.ClarifyPrompt = "高优先级来源未能唯一确定入口，且未配置通用决策模型，请从候选列表中人工选择"
		res.Summary = res.ClarifyPrompt
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierGeneralDecision, Source: "general_decision", Action: "skipped",
			CandidateIDs: candidateIDs(pool), Reason: "未配置本机通用决策模型，保留获准候选交人工选择",
		})
		return res, nil
	}

	res.Stats.GeneralDecisionCalls++
	res.Stats.GeneralUsedAsFallback = true
	prop, chosenID, err := s.proposeChoice(
		ctx, s.opts.General, TierGeneralDecision, req.RequestID,
		buildChoiceState(req, pool), "请仅从以下已获准候选中判断最匹配当前请求的入口；若均不匹配或需求不清，请选择弃选。",
		pool, false, "",
	)
	res.Stats.GeneralDecisionTime += prop.Latency
	source := "general_decision"
	if decision.IsLocalGeneralModel(prop.Provider, prop.ModelID) {
		source = "general_" + prop.Provider
	}
	res.Proposals = append(res.Proposals, prop)
	if err != nil || chosenID == "" {
		res.Outcome, res.DecidedBy = OutcomeManualChoice, "manual_required"
		if err != nil {
			res.ClarifyPrompt = fmt.Sprintf("通用决策模型不可用或输出被拦截（%s），请从候选列表中人工选择", prop.Reason)
			res.Summary = res.ClarifyPrompt
		} else {
			if prop.Selected == AbstainKey && len(pool) > 1 {
				res.ClarifyPrompt = "通用决策模型认为现有候选仍存在歧义或信息不足，请澄清目标或人工选择"
			} else {
				res.ClarifyPrompt = "通用决策模型放弃强选，请人工确认候选入口"
			}
			res.Summary = fmt.Sprintf("%s（%s）", res.ClarifyPrompt, prop.Reason)
		}
		res.Trace = append(res.Trace, TraceStep{
			Tier: TierGeneralDecision, Source: source, Action: "rejected",
			ModelID: prop.ModelID, CandidateIDs: candidateIDs(pool), Latency: prop.Latency, Reason: prop.Reason,
		})
		return res, nil
	}

	chosen, ok := findCandidate(pool, chosenID)
	if !ok {
		res.Outcome, res.DecidedBy = OutcomeManualChoice, "manual_required"
		res.Summary = "模型返回了当前工作集合外的候选，已拒绝采纳并交人工选择"
		return res, nil
	}
	res.Trace = append(res.Trace, TraceStep{
		Tier: TierGeneralDecision, Source: source, Action: "adopted",
		ModelID: prop.ModelID, CandidateIDs: []string{chosen.EntryID}, Latency: prop.Latency, Reason: prop.Reason,
	})
	return s.finalizeSelection(ctx, req, res, chosen, TierGeneralDecision, source,
		fmt.Sprintf("由第 5 级通用决策模型（%s）兜底选定 %s@%s（允许人工弃用并纠正）：%s", prop.ModelID, chosen.EntryID, chosen.Revision, prop.Reason))
}

// finalizeSelection 在最终定案前再次核验实时授权/修订、硬性排除与入口状态，防止推理期间撤权或绕过。
func (s *Selector) finalizeSelection(ctx context.Context, req Request, res SelectionResult, chosen recall.Candidate, tier int, decidedBy, summary string) (SelectionResult, error) {
	if err := s.checkLiveRevision(ctx, res.SnapshotRevision); err != nil {
		outcome, src := revisionFailureOutcome(err, "post_check_auth", "post_check_revision")
		msg := fmt.Sprintf("定案复核时快照修订已变更，已丢弃候选定案：%v", err)
		if outcome == OutcomeDenied {
			msg = fmt.Sprintf("定案复核时权限已被撤销，已拒绝选用目标入口：%v", err)
		}
		res.Selected = nil
		blockResult(&res, tier, src, nil, outcome, msg)
		return res, err
	}
	entry, err := s.verifyEligibleEntry(req.Snapshot, req.Query, chosen.EntryID, s.opts.Now())
	if err != nil {
		res.Selected = nil
		if errors.Is(err, recall.ErrInvalidQuery) {
			blockResult(&res, tier, "post_check_snapshot", nil, OutcomeUnavailable, fmt.Sprintf("定案复核失败，快照或标签校验未通过：%v", err))
		} else if errors.Is(err, recall.ErrHardExcluded) {
			blockResult(&res, tier, "post_check_exclude", nil, OutcomeDenied, fmt.Sprintf("定案复核失败，目标入口命中硬性排除条件：%v", err))
		} else {
			res.Stats.BlockedUnauthorized++
			blockResult(&res, tier, "post_check_auth", nil, OutcomeDenied, fmt.Sprintf("定案复核失败，目标入口不在当前授权范围：%v", err))
		}
		return res, err
	}
	if kinds := effectiveKinds(req); len(kinds) > 0 && !slices.Contains(kinds, entry.Kind) {
		msg := fmt.Sprintf("定案复核失败，目标入口类型 %q 不符合当前阶段要求", entry.Kind)
		res.Selected = nil
		blockResult(&res, tier, "post_check_kind", nil, OutcomeDenied, msg)
		return res, fmt.Errorf("%w: %s", recall.ErrAccessDenied, msg)
	}
	res.Outcome = OutcomeSelected
	res.DecidedTier = tier
	res.DecidedBy = decidedBy
	res.Selected = newSelectedEntry(entry, chosen.Sources)
	res.Summary = summary
	return res, nil
}

func (s *Selector) checkRevisions(ctx context.Context, rev recall.SnapshotRevision) error {
	if err := s.checkTaxonomyRevision(rev); err != nil {
		return err
	}
	return s.checkLiveRevision(ctx, rev)
}

func (s *Selector) checkTaxonomyRevision(rev recall.SnapshotRevision) error {
	if rev.TaxonomyRevision != "" && rev.TaxonomyRevision != s.tax.Ref().Revision {
		return fmt.Errorf("%w: 快照词表修订 %q 与引擎词表 %q 不一致", recall.ErrSnapshotStale, rev.TaxonomyRevision, s.tax.Ref().Revision)
	}
	return nil
}

func (s *Selector) checkLiveRevision(ctx context.Context, expected recall.SnapshotRevision) error {
	if s.opts.CheckRevision == nil {
		return nil
	}
	latest, err := s.opts.CheckRevision(ctx, expected)
	if err != nil {
		if errors.Is(err, recall.ErrAccessDenied) {
			return fmt.Errorf("%w: %v", recall.ErrAccessDenied, err)
		}
		return fmt.Errorf("%w: %v", recall.ErrSnapshotStale, err)
	}
	if latest != expected {
		return fmt.Errorf("%w: 修订由 %+v 变为 %+v", recall.ErrSnapshotStale, expected, latest)
	}
	return nil
}

func revisionFailureOutcome(err error, deniedSource, staleSource string) (Outcome, string) {
	if errors.Is(err, recall.ErrAccessDenied) {
		return OutcomeDenied, deniedSource
	}
	return OutcomeStale, staleSource
}

func blockResult(res *SelectionResult, tier int, source string, candIDs []string, outcome Outcome, summary string) {
	res.Outcome = outcome
	res.DecidedBy = source
	res.Summary = summary
	res.Trace = append(res.Trace, TraceStep{
		Tier:         tier,
		Source:       source,
		Action:       "blocked",
		CandidateIDs: candIDs,
		Reason:       summary,
	})
}

func newSelectedEntry(entry recall.Entry, sources []recall.MatchSource) *SelectedEntry {
	return &SelectedEntry{
		EntryID:  entry.ID,
		Kind:     entry.Kind,
		Revision: entry.Revision,
		Title:    entry.Title,
		Scope:    maps.Clone(entry.Scope),
		Sources:  slices.Clone(sources),
	}
}

func effectiveKinds(req Request) []string {
	if len(req.KindFilter) > 0 {
		return req.KindFilter
	}
	return req.Query.Kinds
}

// authorizeOriginalSnapshot 复用 recall 的原快照权限与全量 ID 唯一性校验，不按种类裁剪原快照。
func authorizeOriginalSnapshot(snap recall.Snapshot, q recall.Query, now time.Time) (recall.Snapshot, error) {
	q.Kinds = nil
	authSnap, _, err := recall.AuthorizeSnapshot(snap, q, now)
	return authSnap, err
}

// verifyEligibleEntry 在原快照上复核权限、唯一性、入口状态与硬性排除，不回显越权或禁选条目的标识、范围或内容。
func (s *Selector) verifyEligibleEntry(snap recall.Snapshot, q recall.Query, entryID string, now time.Time) (recall.Entry, error) {
	authSnap, err := authorizeOriginalSnapshot(snap, q, now)
	if err != nil {
		return recall.Entry{}, err
	}
	id := strings.TrimSpace(entryID)
	entry, ok := authSnap.Entry(id)
	if !ok {
		return recall.Entry{}, fmt.Errorf("%w: 目标入口不存在于当前授权快照或不可用", recall.ErrAccessDenied)
	}
	excluded, err := recall.EntryHardExcluded(s.tax, entry, q.Tags)
	if err != nil {
		return recall.Entry{}, fmt.Errorf("%w: %v", recall.ErrInvalidQuery, err)
	}
	if excluded {
		return recall.Entry{}, fmt.Errorf("%w: %w", recall.ErrAccessDenied, recall.ErrHardExcluded)
	}
	return entry, nil
}

type scoredCandidate struct {
	cand recall.Candidate
	src  recall.MatchSource
}

func filterTreeCandidates(pool []recall.Candidate) []recall.Candidate {
	out := make([]recall.Candidate, 0, len(pool))
	for _, c := range pool {
		if c.TreeMatched {
			out = append(out, c)
		}
	}
	return out
}

func collectSourceHits(pool []recall.Candidate, match func(recall.MatchSource) bool) []scoredCandidate {
	var hits []scoredCandidate
	for _, c := range pool {
		for _, src := range c.Sources {
			if match(src) {
				hits = append(hits, scoredCandidate{cand: c, src: src})
				break
			}
		}
	}
	slices.SortStableFunc(hits, func(a, b scoredCandidate) int {
		return cmp.Or(cmp.Compare(b.src.RawScore, a.src.RawScore), cmp.Compare(a.src.Rank, b.src.Rank), cmp.Compare(a.cand.EntryID, b.cand.EntryID))
	})
	return hits
}

func candidatesOf(hits []scoredCandidate) []recall.Candidate {
	out := make([]recall.Candidate, len(hits))
	for i, h := range hits {
		out[i] = h.cand
	}
	return out
}

func industryModelReady(m *IndustryModel, requireIndustry string) (string, bool) {
	if m == nil || !m.Installed || m.Proposer == nil {
		return "未安装行业微调决策模型，跳过第 3 级（不以通用决策模型替代）", false
	}
	if strings.TrimSpace(m.ModelID) == "" || strings.TrimSpace(m.Industry) == "" || strings.TrimSpace(m.Revision) == "" {
		return "行业微调决策模型 缺少模型标识、行业或修订证明，跳过第 3 级", false
	}
	if decision.IsLocalGeneralModelID(strings.TrimSpace(m.ModelID)) {
		return "通用决策模型不允许占用第 3 级行业微调位次，已跳过", false
	}
	if req := strings.TrimSpace(requireIndustry); req != "" && req != strings.TrimSpace(m.Industry) {
		return fmt.Sprintf("已安装行业模型面向 %q，与当前行业 %q 不符，跳过第 3 级", m.Industry, req), false
	}
	return "", true
}

func buildChoiceState(req Request, pool []recall.Candidate) string {
	var b strings.Builder
	if s := strings.TrimSpace(req.StateSummary); s != "" {
		b.WriteString(s)
	} else if t := strings.TrimSpace(req.Query.Text); t != "" {
		b.WriteString("用户请求：")
		b.WriteString(t)
	}
	if req.Stage != "" {
		fmt.Fprintf(&b, "\n当前阶段：%s", req.Stage)
	}
	if req.Query.Purpose != "" {
		fmt.Fprintf(&b, "\n获准用途：%s", req.Query.Purpose)
	}
	if len(req.Query.Scope) > 0 {
		b.WriteString("\n作用域：")
		for _, k := range slices.Sorted(maps.Keys(req.Query.Scope)) {
			fmt.Fprintf(&b, " %s=%s", k, req.Query.Scope[k])
		}
	}
	fmt.Fprintf(&b, "\n获准候选数：%d", len(pool))
	return strings.TrimSpace(b.String())
}

func describeTreeReason(c recall.Candidate) string {
	for _, src := range c.Sources {
		if src.Kind == recall.SourceTree && src.Reason != "" {
			return src.Reason
		}
	}
	return "维度规则精确匹配"
}

func hasConflictGroup(conflicts []string) bool {
	for _, c := range conflicts {
		if strings.Contains(c, "冲突组") {
			return true
		}
	}
	return false
}

func findCandidate(pool []recall.Candidate, id string) (recall.Candidate, bool) {
	for _, c := range pool {
		if c.EntryID == id {
			return c, true
		}
	}
	return recall.Candidate{}, false
}

func candidateIDs(pool []recall.Candidate) []string {
	ids := make([]string, len(pool))
	for i, c := range pool {
		ids[i] = c.EntryID
	}
	return ids
}
