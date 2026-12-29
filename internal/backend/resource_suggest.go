package backend

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/builtins"
	"teda/internal/knowledge"
	"teda/internal/knowledgeclient"
	"teda/internal/presales"
	"teda/internal/recall"
	"teda/internal/resource"
	"teda/internal/resourceapi"
	"teda/internal/selection"
	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
)

const (
	resourceRecallBackfillTarget = 3
	resourceQueryMaxRunes        = 1024
	knowledgeCandidateFetchLimit = 20
)

type resourceSuggestInput struct {
	subject     suggestSubject
	queryScope  string // "draft" 或 "goal"
	dims        uiprotocol.BoardDimensions
	live        liveSuiteSnapshot
	exec        *uiprotocol.GoalsPreviewExecutionOut
	presalesRef *PresalesMaterialRef
	hook        *boardSuggestHook
	checkLive   func(context.Context) error
}

// suggestContextResources 基于当前工作区、目标/草稿、维度树与上下文，只读召回已授权的知识、已核验经验与工具。
// 全程遵循：
//   - 知识与经验必须经本机知识 API/MCP（s.knowledge）核验，绝不绕过；
//   - 经验必须三项验证全通过且受当前主体与任务边界约束，禁止默认跨任务或跨用户；
//   - 先按维度树查，不足 3 项才按已有本地配置并行跑本地 Q8 语义召回与 BM25，不凑数；
//   - 仅返回必要元数据，绝不泄露原文正文、旧任务数据、宿主路径或凭据；
//   - 未配置或不可用时明确给出缺口，绝不造假。
func (s *Service) suggestContextResources(
	ctx context.Context,
	in resourceSuggestInput,
) (*uiprotocol.ResourceSuggestions, *uiprotocol.Problem) {
	if err := ctx.Err(); err != nil {
		return nil, mapError(ctx, err, "资源与工具建议已取消或超时。")
	}
	if s.isClosed() {
		return nil, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}

	tax, err := selection.DefaultTaxonomy()
	if err != nil {
		return nil, problem(uiprotocol.CodeInternal, "本地维度词表初始化失败。", false)
	}
	manualTags, prob := buildManualSuggestTagSet(in.subject.id, tax, in.dims)
	if prob != nil {
		return nil, prob
	}

	semSearcher, cleanupSem := s.buildResourceSemanticSearcher(in.hook)
	defer cleanupSem()
	var bm25Runner recall.BM25Searcher
	if in.hook != nil && in.hook.resourceBM25 != nil {
		bm25Runner = in.hook.resourceBM25
	}

	liveGuard := func(checkCtx context.Context, expected recall.SnapshotRevision) (recall.SnapshotRevision, error) {
		if err := checkCtx.Err(); err != nil {
			return recall.SnapshotRevision{}, err
		}
		if s.isClosed() {
			return recall.SnapshotRevision{}, recall.ErrCancelled
		}
		if in.checkLive != nil {
			if err := in.checkLive(checkCtx); err != nil {
				return recall.SnapshotRevision{}, err
			}
		}
		return expected, nil
	}

	wsID := s.boardWorkspaceID()
	checkedAt := time.Now().UTC().Format(time.RFC3339)

	knowGroup, knowState, prob := s.recallKnowledgeResourceGroup(
		ctx, tax, manualTags, in, knowledge.ResourceKindKnowledge, semSearcher, bm25Runner, liveGuard,
	)
	if prob != nil {
		return nil, prob
	}
	var expGroup uiprotocol.ResourceSuggestionGroup
	switch {
	case knowState.denied:
		expGroup = uiprotocol.ResourceSuggestionGroup{
			Kind:        uiprotocol.SuggestedResourceKindExperience,
			Configured:  true,
			Available:   false,
			Status:      uiprotocol.ResourceCandidateNeedsAuthorization,
			StatusLabel: "待授权",
			Reason:      "本机知识/经验服务拒绝访问（凭据、任务或用途未获授权），已拦截且未返回任何已核验经验候选。",
			Gaps:        []string{"本机知识/经验服务访问被拒绝，请检查当前任务绑定与检索凭据"},
			Candidates:  []uiprotocol.SuggestedResourceCandidate{},
		}
	case knowState.fault:
		expGroup = uiprotocol.ResourceSuggestionGroup{
			Kind:        uiprotocol.SuggestedResourceKindExperience,
			Configured:  true,
			Available:   false,
			Degraded:    true,
			Status:      uiprotocol.ResourceCandidateUnavailable,
			StatusLabel: "不可用",
			Reason:      knowState.reason,
			Gaps:        []string{"本机知识/经验服务不可用或校验未通过"},
			Candidates:  []uiprotocol.SuggestedResourceCandidate{},
		}
	default:
		expGroup, _, prob = s.recallKnowledgeResourceGroup(
			ctx, tax, manualTags, in, knowledge.ResourceKindExperience, semSearcher, bm25Runner, liveGuard,
		)
		if prob != nil {
			return nil, prob
		}
	}
	toolGroup, prob := s.recallToolResourceGroup(
		ctx, tax, manualTags, in, knowState, semSearcher, bm25Runner, liveGuard, checkedAt,
	)
	if prob != nil {
		return nil, prob
	}

	return &uiprotocol.ResourceSuggestions{
		WorkspaceID: wsID,
		QueryScope:  in.queryScope,
		CheckedAt:   checkedAt,
		Knowledge:   knowGroup,
		Experiences: expGroup,
		Tools:       toolGroup,
	}, nil
}

type knowledgeChannelHealth struct {
	configured bool
	denied     bool
	fault      bool
	reason     string
}

type knowledgePoolItem struct {
	hit        knowledge.Hit
	view       knowledge.View
	matchedDim map[string]string
}

func (s *Service) recallKnowledgeResourceGroup(
	ctx context.Context,
	tax *recall.Taxonomy,
	manualTags *recall.TagSet,
	in resourceSuggestInput,
	resourceKind string,
	semSearcher recall.SemanticSearcher,
	bm25Runner recall.BM25Searcher,
	liveGuard recall.RevisionChecker,
) (uiprotocol.ResourceSuggestionGroup, knowledgeChannelHealth, *uiprotocol.Problem) {
	isExp := resourceKind == knowledge.ResourceKindExperience
	outKind := uiprotocol.SuggestedResourceKindKnowledge
	if isExp {
		outKind = uiprotocol.SuggestedResourceKindExperience
	}
	group := uiprotocol.ResourceSuggestionGroup{
		Kind:       outKind,
		Candidates: []uiprotocol.SuggestedResourceCandidate{},
	}

	if s.knowledge == nil || !s.knowledge.configured() {
		group.Configured = false
		group.Available = false
		group.Status = uiprotocol.ResourceCandidateNeedsConfig
		group.StatusLabel = "待配置"
		if isExp {
			group.Reason = "本机知识/经验检索服务未配置，未生成已核验经验候选。"
			group.Gaps = []string{"未配置本机知识/经验检索服务（经验复用同一受控服务，需先配置 TEDA_KNOWLEDGE_URL、TEDA_RETRIEVAL_TOKEN 与 TEDA_TASK_ID；默认不跨任务或跨用户共享）"}
		} else {
			group.Reason = "本机知识检索服务未配置，未生成知识候选。"
			group.Gaps = []string{"未配置本机知识检索服务（需先配置 TEDA_KNOWLEDGE_URL、TEDA_RETRIEVAL_TOKEN 与 TEDA_TASK_ID）"}
		}
		return group, knowledgeChannelHealth{configured: false, reason: group.Reason}, nil
	}

	queryText := truncateRunesUTF8(strings.TrimSpace(in.subject.queryText), resourceQueryMaxRunes)
	if queryText == "" {
		group.Configured = true
		group.Available = true
		group.Status = uiprotocol.ResourceCandidateEmpty
		group.StatusLabel = "无匹配"
		group.Reason = "缺少可检索的目标或草稿文本，未发起知识/经验召回。"
		return group, knowledgeChannelHealth{configured: true}, nil
	}

	pool := map[string]*knowledgePoolItem{}
	var pinnedView *knowledge.View
	addHits := func(res knowledge.SearchOutput, dimMatches map[string]string) *uiprotocol.Problem {
		if pinnedView == nil {
			v := res.View
			pinnedView = &v
		} else if !sameKnowledgeViewRevision(*pinnedView, res.View) {
			clear(pool)
			return problem(uiprotocol.CodeRevisionMismatch, "本机知识/经验目录或授权修订在查询期间发生变化，旧候选已丢弃，请刷新后重试。", true)
		}
		for _, h := range res.Items {
			if !knowledgeHitEligibleForSuggestion(h, isExp) {
				continue
			}
			it, ok := pool[h.EvidenceRef]
			if !ok {
				it = &knowledgePoolItem{
					hit:        h,
					view:       res.View,
					matchedDim: map[string]string{},
				}
				pool[h.EvidenceRef] = it
			} else {
				it.view = res.View
			}
			for dk, dv := range dimMatches {
				if dv != "" {
					it.matchedDim[dk] = dv
				}
			}
		}
		return nil
	}

	activeDims := activeBoardDimEntries(in.dims)
	var apiNotes []string
	dimMatchedTotal := 0

	// 1. 维度优先查询本机知识/经验 API（绝不绕过本地服务）。
	if len(activeDims) > 0 {
		combined := map[string][]string{
			knowledge.DimensionResourceKind: {resourceKind},
		}
		combinedMap := make(map[string]string, len(activeDims))
		for _, item := range activeDims {
			combined[item.key] = []string{item.value}
			combinedMap[item.key] = item.value
		}
		res, err := s.knowledge.client.SearchWithOptions(ctx, knowledgeclient.SearchOptions{
			Query:              queryText,
			RequiredDimensions: combined,
			Limit:              knowledgeCandidateFetchLimit,
		})
		if err != nil {
			if handled, health, prob := s.handleKnowledgeRecallError(ctx, outKind, isExp, err); handled != nil || prob != nil {
				return handledGroup(outKind, handled), health, prob
			}
			// 目录不含某个维度键（InvalidQuery）时降级逐维度探测。
		} else if prob := addHits(res, combinedMap); prob != nil {
			return group, knowledgeChannelHealth{configured: true}, prob
		}

		// 若组合维度命中不足 3 项，逐项检查单个维度及其词表上级通则（受限于 4 个固定维度，绝不越界扫描）。
		if len(pool) < resourceRecallBackfillTarget {
			for _, item := range activeDims {
				if len(pool) >= resourceRecallBackfillTarget {
					break
				}
				valuesToTry := dimensionQueryValuesWithAncestors(tax, item.key, item.value)
				for _, val := range valuesToTry {
					if len(pool) >= resourceRecallBackfillTarget {
						break
					}
					if len(activeDims) == 1 && val == item.value && err == nil {
						continue
					}
					reqDims := map[string][]string{
						knowledge.DimensionResourceKind: {resourceKind},
						item.key:                        {val},
					}
					singleRes, sErr := s.knowledge.client.SearchWithOptions(ctx, knowledgeclient.SearchOptions{
						Query:              queryText,
						RequiredDimensions: reqDims,
						Limit:              knowledgeCandidateFetchLimit,
					})
					if sErr != nil {
						if handled, health, prob := s.handleKnowledgeRecallError(ctx, outKind, isExp, sErr); handled != nil || prob != nil {
							return handledGroup(outKind, handled), health, prob
						}
						continue
					}
					if prob := addHits(singleRes, map[string]string{item.key: val}); prob != nil {
						return group, knowledgeChannelHealth{configured: true}, prob
					}
				}
			}
		}
		dimMatchedTotal = len(pool)
	}

	// 2. 维度命中不足 3 项时，仅按当前任务与用途授权范围向本机 API 拉取上下文补查池。
	if dimMatchedTotal < resourceRecallBackfillTarget {
		res, err := s.knowledge.client.SearchWithOptions(ctx, knowledgeclient.SearchOptions{
			Query: queryText,
			RequiredDimensions: map[string][]string{
				knowledge.DimensionResourceKind: {resourceKind},
			},
			Limit: knowledgeCandidateFetchLimit,
		})
		if err != nil {
			if isKnowledgeInvalidQuery(err) {
				if !isExp {
					// 兼容未声明 resource_kind 维度的旧版知识服务，仅用于普通知识，绝不混入经验。
					fallbackRes, fbErr := s.knowledge.client.Search(ctx, queryText)
					if fbErr != nil {
						if handled, health, prob := s.handleKnowledgeRecallError(ctx, outKind, isExp, fbErr); handled != nil || prob != nil {
							return handledGroup(outKind, handled), health, prob
						}
					} else if prob := addHits(fallbackRes, nil); prob != nil {
						return group, knowledgeChannelHealth{configured: true}, prob
					} else {
						apiNotes = append(apiNotes, "本机知识服务未声明 resource_kind 维度，已按兼容只读接口检索知识")
					}
				} else {
					group.Configured = true
					group.Available = true
					group.Status = uiprotocol.ResourceCandidateEmpty
					group.StatusLabel = "无匹配"
					group.Reason = "当前本机知识服务未声明 resource_kind=experience 维度，未将普通知识冒充已核验经验。"
					group.Gaps = []string{"尚无带类型与验证状态标记的已核验经验条目"}
					return group, knowledgeChannelHealth{configured: true}, nil
				}
			} else if handled, health, prob := s.handleKnowledgeRecallError(ctx, outKind, isExp, err); handled != nil || prob != nil {
				return handledGroup(outKind, handled), health, prob
			}
		} else if prob := addHits(res, nil); prob != nil {
			return group, knowledgeChannelHealth{configured: true}, prob
		}
	}

	if len(pool) == 0 {
		group.Configured = true
		group.Available = true
		group.Status = uiprotocol.ResourceCandidateEmpty
		group.StatusLabel = "无匹配"
		group.ChannelNotes = append(apiNotes, "本机知识/经验 API：授权范围内命中 0 项")
		if isExp {
			group.Reason = "当前任务与主体授权范围内暂无匹配的已核验经验（不默认跨任务或跨用户共享），未凑数。"
			group.Gaps = []string{"当前上下文未命中已核验经验"}
		} else {
			group.Reason = "当前授权范围内未命中匹配的知识条目，未凑数。"
			group.Gaps = []string{"当前上下文未命中已授权知识"}
		}
		return group, knowledgeChannelHealth{configured: true}, nil
	}

	// 3. 在已获准命中集合上执行本地召回引擎：先按维度树匹配，不足 3 项才并行走本地 Q8 语义与 BM25，不凑数。
	wsID := s.boardWorkspaceID()
	sortedRefs := make([]string, 0, len(pool))
	for ref := range pool {
		sortedRefs = append(sortedRefs, ref)
	}
	slices.Sort(sortedRefs)

	entries := make([]recall.Entry, 0, len(sortedRefs))
	var snapRev recall.SnapshotRevision
	snapRev.TaxonomyRevision = selection.DualSceneTaxonomyRevision
	for _, ref := range sortedRefs {
		item := pool[ref]
		h := item.hit
		if snapRev.CatalogRevision == "" {
			snapRev.CatalogRevision = item.view.ReleaseRef + "@" + item.view.IndexRevision
			snapRev.AuthRevision = fmt.Sprintf("auth-%d-bind-%d", item.view.AuthorizationRevision, item.view.TaskBindingRevision)
		}
		entry := recall.Entry{
			ID:              h.EvidenceRef,
			Kind:            resourceKind,
			Revision:        strconv.Itoa(h.Revision),
			Title:           h.Title,
			Keywords:        slices.Clone(h.MatchedDimensions),
			// Excerpt 仅用于进程内 BM25 或本机回环离线 Q8 语义排序，绝不进入输出 DTO，也不发往外部模型。
			Text:            h.Title + "\n" + h.Excerpt,
			AllowedPurposes: []string{s.knowledge.purpose},
			Status:          recall.EntryActive,
		}
		if len(item.matchedDim) > 0 {
			conds := make(map[string]recall.DimensionCondition, len(item.matchedDim))
			for dk, dv := range item.matchedDim {
				conds[dk] = recall.DimensionCondition{Values: []string{dv}, CoverDescendants: true}
			}
			entry.Rules = []recall.ApplicabilityRule{{
				ID:         "rule-knowledge-" + shortHash("", h.EvidenceRef, 8),
				Conditions: conds,
			}}
		}
		entries = append(entries, entry)
	}

	snap := recall.Snapshot{
		ID:       fmt.Sprintf("resource-suggest:%s:%s:%s", resourceKind, wsID, in.subject.id),
		Revision: snapRev,
		Grant: recall.Grant{
			SubjectID:            wsID,
			AllowedPurposes:      []string{s.knowledge.purpose},
			AllowedEntryIDs:      sortedRefs,
			TrustSnapshotEntries: false,
		},
		Entries: entries,
	}

	eng, err := recall.NewEngine(tax, recall.Options{
		Semantic:       semSearcher,
		BM25Runner:     bm25Runner,
		CheckRevision:  liveGuard,
		BackfillTarget: resourceRecallBackfillTarget,
	})
	if err != nil {
		return group, knowledgeChannelHealth{configured: true}, problem(uiprotocol.CodeInternal, "资源召回引擎初始化失败。", false)
	}

	rec, recErr := eng.Recall(ctx, snap, recall.Query{
		SubjectID: wsID,
		Purpose:   s.knowledge.purpose,
		Kinds:     []string{resourceKind},
		Text:      queryText,
		Tags:      manualTags,
	})
	if prob := resourceRecallGuardProblem(ctx, recErr); prob != nil {
		return group, knowledgeChannelHealth{configured: true}, prob
	}

	notes, degraded := formatRecallChannelNotes(rec)
	notes = append(apiNotes, notes...)

	cands := make([]uiprotocol.SuggestedResourceCandidate, 0, len(rec.Candidates))
	for _, c := range rec.Candidates {
		item, ok := pool[c.EntryID]
		if !ok {
			continue
		}
		cands = append(cands, projectKnowledgeResourceCandidate(wsID, s.knowledge, outKind, isExp, item, c))
	}

	group.Configured = true
	group.Available = true
	group.Degraded = degraded
	group.ChannelNotes = notes
	group.Candidates = cands

	switch {
	case len(cands) > 0:
		group.Status = uiprotocol.ResourceCandidateReady
		if isExp {
			group.StatusLabel = "已核验可用"
			group.Reason = fmt.Sprintf("经本机受控服务与维度/本地召回命中 %d 条已核验经验（不默认跨任务或跨用户共享，仅展示元信息）。", len(cands))
		} else {
			group.StatusLabel = "已就绪"
			group.Reason = fmt.Sprintf("经本机知识服务与维度/本地召回命中 %d 条已授权知识（仅展示元信息，精读正文需重新核验）。", len(cands))
		}
	case rec.Status == recall.StatusUnavailable:
		group.Available = false
		group.Degraded = true
		group.Status = uiprotocol.ResourceCandidateUnavailable
		group.StatusLabel = "不可用"
		group.Reason = "本地补查通道故障且无维度树命中，未返回候选。"
		group.Gaps = []string{"本地召回补查通道发生故障"}
	default:
		group.Status = uiprotocol.ResourceCandidateEmpty
		group.StatusLabel = "无匹配"
		if isExp {
			group.Reason = "当前任务与主体授权范围内未命中匹配的已核验经验，未凑数。"
			group.Gaps = []string{"当前上下文未命中已核验经验"}
		} else {
			group.Reason = "当前授权范围内未命中匹配的知识候选，未凑数。"
			group.Gaps = []string{"当前上下文未命中已授权知识"}
		}
	}
	return group, knowledgeChannelHealth{configured: true}, nil
}

func handledGroup(kind string, g *uiprotocol.ResourceSuggestionGroup) uiprotocol.ResourceSuggestionGroup {
	if g == nil {
		return uiprotocol.ResourceSuggestionGroup{Kind: kind, Candidates: []uiprotocol.SuggestedResourceCandidate{}}
	}
	return *g
}

func (s *Service) handleKnowledgeRecallError(
	ctx context.Context,
	outKind string,
	isExp bool,
	err error,
) (*uiprotocol.ResourceSuggestionGroup, knowledgeChannelHealth, *uiprotocol.Problem) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return nil, knowledgeChannelHealth{configured: true}, mapError(ctx, err, "知识/经验召回已取消或超时。")
	}
	var ce *knowledgeclient.Error
	if errors.As(err, &ce) {
		switch ce.Code {
		case knowledgeclient.CodeCanceled, knowledgeclient.CodeTimeout:
			if ctx.Err() != nil {
				return nil, knowledgeChannelHealth{configured: true}, mapError(ctx, err, "知识/经验召回已取消或超时。")
			}
			g := &uiprotocol.ResourceSuggestionGroup{
				Kind:        outKind,
				Configured:  true,
				Available:   false,
				Degraded:    true,
				Status:      uiprotocol.ResourceCandidateUnavailable,
				StatusLabel: "不可用",
				Reason:      "本机知识/经验服务检索超时，未返回候选。",
				Gaps:        []string{"本机知识/经验服务检索超时"},
				Candidates:  []uiprotocol.SuggestedResourceCandidate{},
			}
			return g, knowledgeChannelHealth{configured: true, fault: true, reason: g.Reason}, nil
		case "AccessDenied":
			label := "知识"
			if isExp {
				label = "已核验经验"
			}
			g := &uiprotocol.ResourceSuggestionGroup{
				Kind:        outKind,
				Configured:  true,
				Available:   false,
				Status:      uiprotocol.ResourceCandidateNeedsAuthorization,
				StatusLabel: "待授权",
				Reason:      fmt.Sprintf("本机知识/经验服务拒绝访问（凭据、任务或用途未获授权），已拦截且未返回任何%s候选。", label),
				Gaps:        []string{"本机知识/经验服务访问被拒绝，请检查当前任务绑定与检索凭据"},
				Candidates:  []uiprotocol.SuggestedResourceCandidate{},
			}
			return g, knowledgeChannelHealth{configured: true, denied: true, reason: g.Reason}, nil
		case "InvalidQuery", knowledgeclient.CodeInvalidArgs:
			return nil, knowledgeChannelHealth{configured: true}, nil
		case knowledgeclient.CodeInvalidConfig:
			g := &uiprotocol.ResourceSuggestionGroup{
				Kind:        outKind,
				Configured:  false,
				Available:   false,
				Status:      uiprotocol.ResourceCandidateNeedsConfig,
				StatusLabel: "待配置",
				Reason:      "本机知识/经验服务配置无效，未生成候选。",
				Gaps:        []string{"本机知识/经验服务配置不完整或无效"},
				Candidates:  []uiprotocol.SuggestedResourceCandidate{},
			}
			return g, knowledgeChannelHealth{configured: false, reason: g.Reason}, nil
		}
	}
	g := &uiprotocol.ResourceSuggestionGroup{
		Kind:        outKind,
		Configured:  true,
		Available:   false,
		Degraded:    true,
		Status:      uiprotocol.ResourceCandidateUnavailable,
		StatusLabel: "不可用",
		Reason:      "本机知识/经验服务当前不可用或响应未通过完整性校验，未返回候选。",
		Gaps:        []string{"本机知识/经验服务不可用或校验未通过"},
		Candidates:  []uiprotocol.SuggestedResourceCandidate{},
	}
	return g, knowledgeChannelHealth{configured: true, fault: true, reason: g.Reason}, nil
}

func isKnowledgeInvalidQuery(err error) bool {
	var ce *knowledgeclient.Error
	return errors.As(err, &ce) && (ce.Code == "InvalidQuery" || ce.Code == knowledgeclient.CodeInvalidArgs)
}

func sameKnowledgeViewRevision(a, b knowledge.View) bool {
	return a.ReleaseRef == b.ReleaseRef &&
		a.IndexRevision == b.IndexRevision &&
		a.GovernanceRevision == b.GovernanceRevision &&
		a.AuthorizationRevision == b.AuthorizationRevision &&
		a.TaskBindingRevision == b.TaskBindingRevision &&
		a.DeliveryPolicyRevision == b.DeliveryPolicyRevision
}

func knowledgeHitEligibleForSuggestion(h knowledge.Hit, isExp bool) bool {
	if h.Eligibility != "current" || strings.TrimSpace(h.EvidenceRef) == "" || strings.TrimSpace(h.Title) == "" {
		return false
	}
	v := h.Validation
	if v.SourceFaithfulness == "fail" || v.ProfessionalCorrectness == "fail" || v.TaskApplicability == "fail" {
		return false
	}
	if isExp {
		return v.SourceFaithfulness == "pass" &&
			v.ProfessionalCorrectness == "pass" &&
			v.TaskApplicability == "pass" &&
			strings.TrimSpace(v.RecordRef) != ""
	}
	return true
}

func dimensionQueryValuesWithAncestors(tax *recall.Taxonomy, dimKey, value string) []string {
	vals := []string{value}
	if tax == nil {
		return vals
	}
	anc, err := tax.Ancestors(dimKey, value)
	if err != nil {
		return vals
	}
	for _, a := range anc {
		vals = appendUnique(vals, a)
	}
	return vals
}

func projectKnowledgeResourceCandidate(
	wsID string,
	kr *KnowledgeRuntime,
	outKind string,
	isExp bool,
	item *knowledgePoolItem,
	cand recall.Candidate,
) uiprotocol.SuggestedResourceCandidate {
	h := item.hit
	v := h.Validation
	vCopy := v
	recallSources, matchLevel, reason := formatCandidateEvidence(cand)

	var tags []string
	for _, src := range cand.Sources {
		for _, p := range src.DimensionPaths {
			tags = appendUnique(tags, p.Dimension+"="+p.MatchedNode)
		}
	}
	for _, md := range h.MatchedDimensions {
		if md == knowledge.DimensionResourceKind {
			tags = appendUnique(tags, knowledge.DimensionResourceKind+"="+outKind)
			continue
		}
		if mv, ok := item.matchedDim[md]; ok && mv != "" {
			tags = appendUnique(tags, md+"="+mv)
		} else {
			tags = appendUnique(tags, md)
		}
	}
	if isExp {
		tags = appendUnique(tags, knowledge.DimensionResourceKind+"="+knowledge.ResourceKindExperience)
	}

	verified := v.SourceFaithfulness == "pass" && v.TaskApplicability == "pass"
	statusLabel := "已就绪"
	isoNote := "受本机知识服务当前任务与用途绑定约束，仅展示元信息，精读正文须经受控精读并重新核验。"
	if isExp {
		verified = v.SourceFaithfulness == "pass" && v.ProfessionalCorrectness == "pass" && v.TaskApplicability == "pass" && strings.TrimSpace(v.RecordRef) != ""
		statusLabel = "已核验可用"
		isoNote = "仅限当前已授权主体与当前/显式授权任务复用，禁止默认跨任务或跨用户共享；精读正文须重新核验。"
	}

	return uiprotocol.SuggestedResourceCandidate{
		Kind:  outKind,
		Title: h.Title,
		Source: uiprotocol.SuggestedResourceSource{
			Service:         "knowledge-api",
			Ref:             h.EvidenceRef,
			ItemID:          h.ContextItemID,
			Version:         fmt.Sprintf("r%d", h.Revision),
			SnapshotRef:     h.Source.SnapshotRef,
			UpstreamVersion: h.Source.UpstreamVersion,
			Locator:         h.Source.Locator,
			Digest:          h.Source.SpanDigest,
			ReleaseRef:      item.view.ReleaseRef,
			IndexRevision:   item.view.IndexRevision,
			EndpointHost:    kr.host,
		},
		Scope: uiprotocol.SuggestedResourceScope{
			Kind:          "task",
			WorkspaceID:   wsID,
			TaskID:        kr.taskID,
			Purpose:       kr.purpose,
			IsolationNote: isoNote,
		},
		EvidenceTags:  tags,
		RecallSources: recallSources,
		MatchLevel:    matchLevel,
		Validity: uiprotocol.SuggestedResourceValidity{
			Eligibility:           h.Eligibility,
			Verified:              verified,
			Validation:            &vCopy,
			CheckedAt:             item.view.CheckedAt,
			AuthorizationRevision: item.view.AuthorizationRevision,
			TaskBindingRevision:   item.view.TaskBindingRevision,
		},
		Available:   true,
		Status:      uiprotocol.ResourceCandidateReady,
		StatusLabel: statusLabel,
		Reason:      reason,
	}
}

type toolCatalogItem struct {
	entry recall.Entry
	cand  uiprotocol.SuggestedResourceCandidate
	gaps  []string
}

func (s *Service) recallToolResourceGroup(
	ctx context.Context,
	tax *recall.Taxonomy,
	manualTags *recall.TagSet,
	in resourceSuggestInput,
	knowHealth knowledgeChannelHealth,
	semSearcher recall.SemanticSearcher,
	bm25Runner recall.BM25Searcher,
	liveGuard recall.RevisionChecker,
	checkedAt string,
) (uiprotocol.ResourceSuggestionGroup, *uiprotocol.Problem) {
	wsID := s.boardWorkspaceID()
	group := uiprotocol.ResourceSuggestionGroup{
		Kind:       uiprotocol.SuggestedResourceKindTool,
		Configured: true,
		Candidates: []uiprotocol.SuggestedResourceCandidate{},
	}

	items, interactionGaps, err := s.collectWorkspaceToolCatalog(ctx, tax, in, knowHealth, checkedAt)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return group, mapError(ctx, err, "工具能力核验已取消或超时。")
		}
		return group, mapError(ctx, err, "读取当前工作区已授权工具目录失败。")
	}

	if len(items) == 0 {
		group.Configured = false
		group.Available = false
		group.Status = uiprotocol.ResourceCandidateNeedsConfig
		group.StatusLabel = "待配置"
		group.Reason = "当前工作区尚未登记可用工具或已授权套件能力。"
		group.Gaps = interactionGaps
		return group, nil
	}

	byID := make(map[string]toolCatalogItem, len(items))
	entries := make([]recall.Entry, 0, len(items))
	allowedIDs := make([]string, 0, len(items))
	for _, it := range items {
		byID[it.entry.ID] = it
		entries = append(entries, it.entry)
		allowedIDs = append(allowedIDs, it.entry.ID)
	}
	slices.Sort(allowedIDs)

	queryText := truncateRunesUTF8(strings.TrimSpace(in.subject.queryText), resourceQueryMaxRunes)
	snap := recall.Snapshot{
		ID: fmt.Sprintf("tool-suggest:%s:%s", wsID, in.subject.id),
		Revision: recall.SnapshotRevision{
			CatalogRevision:  in.live.catalogRev,
			AuthRevision:     in.live.authRev,
			TaxonomyRevision: selection.DualSceneTaxonomyRevision,
		},
		Grant: recall.Grant{
			SubjectID:            wsID,
			AllowedPurposes:      []string{"general"},
			AllowedEntryIDs:      allowedIDs,
			TrustSnapshotEntries: false,
		},
		Entries: entries,
	}

	eng, err := recall.NewEngine(tax, recall.Options{
		Semantic:       semSearcher,
		BM25Runner:     bm25Runner,
		CheckRevision:  liveGuard,
		BackfillTarget: resourceRecallBackfillTarget,
	})
	if err != nil {
		return group, problem(uiprotocol.CodeInternal, "工具召回引擎初始化失败。", false)
	}

	rec, recErr := eng.Recall(ctx, snap, recall.Query{
		SubjectID: wsID,
		Purpose:   "general",
		Kinds:     []string{"tool"},
		Text:      queryText,
		Tags:      manualTags,
	})
	if prob := resourceRecallGuardProblem(ctx, recErr); prob != nil {
		return group, prob
	}

	notes, degraded := formatRecallChannelNotes(rec)
	cands := make([]uiprotocol.SuggestedResourceCandidate, 0, len(rec.Candidates))
	matchedIDs := make(map[string]bool, len(rec.Candidates))
	readyCount := 0
	for _, rc := range rec.Candidates {
		item, ok := byID[rc.EntryID]
		if !ok {
			continue
		}
		matchedIDs[rc.EntryID] = true
		proj := item.cand
		recallSources, matchLevel, recallReason := formatCandidateEvidence(rc)
		proj.RecallSources = recallSources
		proj.MatchLevel = matchLevel
		for _, src := range rc.Sources {
			for _, p := range src.DimensionPaths {
				proj.EvidenceTags = appendUnique(proj.EvidenceTags, p.Dimension+"="+p.MatchedNode)
			}
		}
		if proj.Reason != "" && recallReason != "" {
			proj.Reason = recallReason + "；" + proj.Reason
		} else if proj.Reason == "" {
			proj.Reason = recallReason
		}
		if proj.Available {
			readyCount++
		}
		cands = append(cands, proj)
	}

	gaps := collectRelevantToolGaps(items, byID, matchedIDs, interactionGaps, in.dims, queryText)

	group.ChannelNotes = notes
	group.Degraded = degraded
	group.Gaps = gaps
	group.Candidates = cands

	switch {
	case len(cands) > 0 && readyCount > 0:
		group.Available = true
		group.Status = uiprotocol.ResourceCandidateReady
		group.StatusLabel = "已就绪"
		group.Reason = fmt.Sprintf("命中 %d 项工具候选（其中 %d 项已按本机登记核实可用），确认前不会执行任何工具调用。", len(cands), readyCount)
	case len(cands) > 0:
		group.Available = false
		group.Status = uiprotocol.ResourceCandidateNeedsConfig
		group.StatusLabel = "待配置"
		group.Reason = fmt.Sprintf("命中 %d 项相关工具，但当前本机配置或授权条件尚未齐备，已逐项标明缺口。", len(cands))
	case rec.Status == recall.StatusUnavailable:
		group.Available = false
		group.Degraded = true
		group.Status = uiprotocol.ResourceCandidateUnavailable
		group.StatusLabel = "不可用"
		group.Reason = "工具补查通道发生故障且无维度树命中，未返回候选。"
		group.Gaps = appendUnique(group.Gaps, "本地工具召回补查通道故障")
	default:
		group.Available = len(gaps) == 0
		group.Status = uiprotocol.ResourceCandidateEmpty
		group.StatusLabel = "无匹配"
		group.Reason = "当前工作区已授权工具内未命中与该上下文匹配的候选，未凑数。"
	}
	return group, nil
}

// collectRelevantToolGaps 仅聚合与当前任务相关的真实工具缺口：
// 已命中的工具与维度明确指向的套件缺口优先披露；未启用的无关套件（如编码任务里的售前）与
// 未请求交互动作的 BU/CU 驱动缺口不再挤占当前任务建议；空匹配时回退披露工作区工具缺口。
func collectRelevantToolGaps(
	items []toolCatalogItem,
	byID map[string]toolCatalogItem,
	matchedIDs map[string]bool,
	unregisteredInteractionGaps []string,
	dims uiprotocol.BoardDimensions,
	queryText string,
) []string {
	var out []string
	addAll := func(gs []string) {
		for _, g := range gs {
			out = appendUnique(out, g)
		}
	}

	for _, it := range items {
		if matchedIDs[it.entry.ID] {
			addAll(it.gaps)
		}
	}
	if dims.Deliverable == "code_patch" || dims.Intent == "modify_code" {
		if it, ok := byID["tool:teda/coding/dag"]; ok {
			addAll(it.gaps)
		}
	}
	if dims.Stage != "aftersales" &&
		(dims.Stage == "presales" || dims.Deliverable == "reviewable_reply" || dims.Intent == "pick_style") {
		if it, ok := byID["tool:teda/customer-service/presales"]; ok {
			addAll(it.gaps)
		}
	}
	if len(unregisteredInteractionGaps) > 0 && (len(matchedIDs) == 0 || queryMentionsInteraction(queryText, dims)) {
		addAll(unregisteredInteractionGaps)
	}
	if len(matchedIDs) == 0 {
		for _, it := range items {
			if dims.Stage == "aftersales" && it.entry.ID == "tool:teda/customer-service/presales" {
				continue
			}
			addAll(it.gaps)
		}
	}
	return out
}

func queryMentionsInteraction(queryText string, dims uiprotocol.BoardDimensions) bool {
	text := strings.ToLower(strings.TrimSpace(queryText + " " + dims.DomainObject + " " + dims.Deliverable + " " + dims.Intent))
	if text == "" {
		return false
	}
	for _, kw := range []string{
		"浏览器", "网页", "网址", "桌面", "窗口", "截图", "截屏", "点击", "受控交互", "受控动作", "打开页面", "访问页面",
		"browser", "playwright", "chromium", "desktop", "screenshot", "webpage", "http://", "https://",
	} {
		if strings.Contains(text, kw) {
			return true
		}
	}
	return false
}

func (s *Service) collectWorkspaceToolCatalog(
	ctx context.Context,
	tax *recall.Taxonomy,
	in resourceSuggestInput,
	knowHealth knowledgeChannelHealth,
	checkedAt string,
) ([]toolCatalogItem, []string, error) {
	wsID := s.boardWorkspaceID()
	items := make([]toolCatalogItem, 0, 8)
	var interactionGaps []string

	// 1. 已授权编程套件执行与独立验收工具（仅在编程套件获准时暴露，绝不泄露已停用或撤权套件信息）。
	if le, ok := in.live.entriesByID[selection.EntryCodingSuite]; ok {
		exec := in.exec
		if exec == nil {
			exec = s.previewExecution(in.live)
		}
		avail := exec != nil && exec.Available
		status, statusLabel := uiprotocol.ResourceCandidateNeedsConfig, "待配置"
		reason := "编程套件已授权，但执行条件未齐。"
		var configRev string
		var itemGaps []string
		if exec != nil {
			configRev = exec.ConfigRevision
		}
		if avail {
			status, statusLabel = uiprotocol.ResourceCandidateReady, "已就绪"
			reason = fmt.Sprintf("已核实 %d 个可用执行组合（%d 工程 / %d 验收器），确认后在隔离副本执行且不修改原件。",
				len(exec.Combinations), len(exec.Workspaces), len(exec.Verifiers))
		} else if exec != nil && len(exec.Gaps) > 0 {
			reason = "编程套件已授权，但执行条件未齐：" + strings.Join(exec.Gaps, "、") + "。"
			for _, g := range exec.Gaps {
				itemGaps = appendUnique(itemGaps, "编程执行工具缺口："+g)
			}
		}
		rules := projectSuiteRules(selection.EntryCodingSuite, []recall.ApplicabilityRule{{
			ID: "rule-tool-coding-dag",
			Conditions: map[string]recall.DimensionCondition{
				"deliverable": {Values: []string{"code_patch"}},
				"intent":      {Values: []string{"modify_code"}, CoverDescendants: true},
			},
		}}, in.dims)
		kw := append([]string{"coding", "dag", "补丁", "代码", "验收", "隔离副本"}, le.docs.Tags...)
		items = append(items, toolCatalogItem{
			entry: recall.Entry{
				ID:              "tool:teda/coding/dag",
				Kind:            "tool",
				Revision:        le.info.SuiteRevision,
				Title:           "编程套件执行与独立验收工具",
				Keywords:        kw,
				Text:            le.docs.Title + " " + le.docs.Summary + " 在隔离副本执行代码修改并运行已绑定独立验收器",
				AllowedPurposes: []string{"general"},
				Status:          recall.EntryActive,
				Rules:           rules,
			},
			cand: uiprotocol.SuggestedResourceCandidate{
				Kind:  uiprotocol.SuggestedResourceKindTool,
				Title: "编程套件执行与独立验收工具",
				Source: uiprotocol.SuggestedResourceSource{
					Service:       "builtin-suite",
					Ref:           "tool:teda/coding/dag",
					ItemID:        uiprotocol.SuiteCodingID,
					Version:       "rev-" + le.info.SuiteRevision,
					Digest:        le.docs.ManifestDigest,
					IndexRevision: configRev,
				},
				Scope: uiprotocol.SuggestedResourceScope{
					Kind:          "suite",
					WorkspaceID:   wsID,
					SuiteID:       uiprotocol.SuiteCodingID,
					IsolationNote: "仅在隔离副本修改代码并由独立验收器核验，确认前不启动执行。",
				},
				EvidenceTags: []string{"suite=" + uiprotocol.SuiteCodingID},
				Validity: uiprotocol.SuggestedResourceValidity{
					Eligibility: "active",
					Verified:    avail,
					CheckedAt:   checkedAt,
				},
				Available:   avail,
				Status:      status,
				StatusLabel: statusLabel,
				Reason:      reason,
				Requires:    slices.Clone(le.docs.Requires),
				Effects:     slices.Clone(le.info.Effects),
			},
			gaps: itemGaps,
		})
	}

	// 2. 已授权客服售前资料取证与待审草稿工具（绝不硬编码固定店铺，全部按实时核实结果投影，且保留售后硬性排除）。
	if le, ok := in.live.entriesByID[selection.EntryPresalesSuite]; ok {
		pRef := in.presalesRef
		if pRef == nil {
			resolved, _, _ := s.resolvePresalesMaterialWithCatalog(ctx, nil, true)
			pRef = &resolved
		}
		avail := pRef != nil && pRef.Available
		status, statusLabel := uiprotocol.ResourceCandidateNeedsConfig, "待配置"
		reason := "客服套件已授权，但当前工作空间尚未配置有效单店资料（默认不回退演示）。"
		storeScope := ""
		matVersion := "rev-" + le.info.SuiteRevision
		matDigest := le.docs.ManifestDigest
		var itemGaps []string
		if avail {
			status, statusLabel = uiprotocol.ResourceCandidateReady, "已就绪"
			storeScope = strings.TrimSpace(pRef.Store)
			if pRef.FormalImported && pRef.Revision > 0 {
				matVersion = fmt.Sprintf("rev-%s/store-v%d", le.info.SuiteRevision, pRef.Revision)
				if strings.TrimSpace(pRef.SourceDigest) != "" {
					matDigest = pRef.SourceDigest
				}
				reason = fmt.Sprintf("已实时核实当前工作区正式单店资料（店铺 %s / 版本 v%d），草稿仅待人工审核，不自动外发。", storeScope, pRef.Revision)
			} else {
				reason = "已核实当前工作区显式选择的合成演示资料，草稿仅用于人工审核演练，不得作为真实对客资料。"
			}
		} else {
			if pRef != nil && strings.TrimSpace(pRef.ProblemReason) != "" {
				reason = pRef.ProblemReason
			}
			itemGaps = appendUnique(itemGaps, "售前资料工具缺口："+reason)
		}
		rules := projectSuiteRules(selection.EntryPresalesSuite, []recall.ApplicabilityRule{{
			ID: "rule-tool-presales-draft",
			Conditions: map[string]recall.DimensionCondition{
				"deliverable": {Values: []string{"reviewable_reply"}},
				"intent":      {Values: []string{"pick_style"}, CoverDescendants: true},
				"stage":       {Values: []string{"presales"}, CoverDescendants: true},
			},
			Excludes: map[string][]string{"stage": {"aftersales"}},
		}}, in.dims)
		kw := append([]string{"presales", "售前", "选款", "推荐草稿", "待审回复", "话术"}, le.docs.Tags...)
		tags := []string{"suite=" + uiprotocol.SuiteCustomerServiceID}
		if storeScope != "" {
			tags = append(tags, "store="+storeScope)
		}
		items = append(items, toolCatalogItem{
			entry: recall.Entry{
				ID:              "tool:teda/customer-service/presales",
				Kind:            "tool",
				Revision:        le.info.SuiteRevision,
				Title:           "售前资料取证与待审草稿工具",
				Keywords:        kw,
				Text:            le.docs.Title + " " + le.docs.Summary + " 按当前工作区已授权单店资料选款起草待人工复核回复",
				AllowedPurposes: []string{"general"},
				Status:          recall.EntryActive,
				Rules:           rules,
			},
			cand: uiprotocol.SuggestedResourceCandidate{
				Kind:  uiprotocol.SuggestedResourceKindTool,
				Title: "售前资料取证与待审草稿工具",
				Source: uiprotocol.SuggestedResourceSource{
					Service: "builtin-suite",
					Ref:     "tool:teda/customer-service/presales",
					ItemID:  uiprotocol.SuiteCustomerServiceID,
					Version: matVersion,
					Digest:  matDigest,
				},
				Scope: uiprotocol.SuggestedResourceScope{
					Kind:          "suite",
					WorkspaceID:   wsID,
					SuiteID:       uiprotocol.SuiteCustomerServiceID,
					Store:         storeScope,
					IsolationNote: "仅限当前工作区已授权单店资料，不跨店、不自动发送、不建单。",
				},
				EvidenceTags: tags,
				Validity: uiprotocol.SuggestedResourceValidity{
					Eligibility: "active",
					Verified:    avail,
					CheckedAt:   checkedAt,
				},
				Available:   avail,
				Status:      status,
				StatusLabel: statusLabel,
				Reason:      reason,
				Requires:    slices.Clone(le.docs.Requires),
				Effects:     slices.Clone(le.info.Effects),
			},
			gaps: itemGaps,
		})
	}

	// 3. 受控交互动作驱动工具（浏览器 BU / 桌面 CU / 合成驱动）：全部取自实时能力快照，未登记则如实报缺口。
	interCaps := s.interactionCapabilities()
	if len(interCaps.Drivers) == 0 {
		if strings.TrimSpace(interCaps.Reason) != "" {
			interactionGaps = appendUnique(interactionGaps, "受控交互工具缺口："+interCaps.Reason)
		} else {
			interactionGaps = appendUnique(interactionGaps, "受控交互工具缺口：当前未登记可用的浏览器或桌面受控动作驱动。")
		}
	} else {
		for _, drv := range interCaps.Drivers {
			title := strings.TrimSpace(drv.Title)
			if title == "" {
				title = fmt.Sprintf("受控交互驱动（%s）", drv.ID)
			}
			avail := drv.Enabled && drv.Available
			status, statusLabel := uiprotocol.ResourceCandidateReady, "已就绪（需单次授权）"
			reason := fmt.Sprintf("已登记 %s 驱动（版本 %s），支持动作：%s；仅在用户单次授权确认后执行。",
				drv.Kind, drv.Version, strings.Join(drv.Actions, "、"))
			var itemGaps []string
			if !drv.Enabled {
				status, statusLabel = uiprotocol.ResourceCandidateNeedsAuthorization, "已停用/待授权"
				reason = fmt.Sprintf("驱动 %s（版本 %s）当前已停用或未授权，无法执行动作。", drv.ID, drv.Version)
				itemGaps = appendUnique(itemGaps, reason)
			} else if !drv.Available {
				status, statusLabel = uiprotocol.ResourceCandidateNeedsConfig, "待配置"
				reason = fmt.Sprintf("驱动 %s（版本 %s）当前不可用，请检查本机依赖环境。", drv.ID, drv.Version)
				itemGaps = appendUnique(itemGaps, reason)
			}
			kw := driverSearchKeywords(drv)
			tags := []string{"driver=" + drv.Kind}
			for _, sc := range drv.Scopes {
				tags = appendUnique(tags, "scope="+sc)
			}
			items = append(items, toolCatalogItem{
				entry: recall.Entry{
					ID:              "interaction:" + drv.ID,
					Kind:            "tool",
					Revision:        drv.Version,
					Title:           title,
					Keywords:        kw,
					Text:            strings.TrimSpace(title + " " + drv.Summary + " " + strings.Join(kw, " ")),
					AllowedPurposes: []string{"general"},
					Status:          recall.EntryActive,
				},
				cand: uiprotocol.SuggestedResourceCandidate{
					Kind:  uiprotocol.SuggestedResourceKindTool,
					Title: title,
					Source: uiprotocol.SuggestedResourceSource{
						Service:     "backend-interaction",
						Ref:         "interaction:" + drv.ID,
						ItemID:      drv.ID,
						Version:     drv.Version,
						SnapshotRef: drv.InstanceID,
					},
					Scope: uiprotocol.SuggestedResourceScope{
						Kind:          "driver",
						WorkspaceID:   wsID,
						Actions:       slices.Clone(drv.Actions),
						Scopes:        slices.Clone(drv.Scopes),
						IsolationNote: "受控交互工具，必须经目标绑定、单次权限授予与确认后方可执行，不默认放权。",
					},
					EvidenceTags: tags,
					Validity: uiprotocol.SuggestedResourceValidity{
						Eligibility: "active",
						Verified:    avail,
						CheckedAt:   checkedAt,
					},
					Available:   avail,
					Status:      status,
					StatusLabel: statusLabel,
					Reason:      reason,
					Requires:    []string{"interaction.grant@1", "user.approval@1"},
					Effects:     slices.Clone(drv.Actions),
				},
				gaps: itemGaps,
			})
		}
	}

	// 4. 本机受控知识与经验检索工具（状态与 s.knowledge 实时核验完全一致）。
	knowCaps := s.knowledge.Capabilities()
	knowToolAvail := knowCaps.Configured && !knowHealth.denied && !knowHealth.fault
	knowToolStatus, knowToolLabel := uiprotocol.ResourceCandidateReady, "已就绪"
	knowToolReason := fmt.Sprintf("已配置本机知识/经验检索服务（任务 %s / 用途 %s），支持受控只读检索与精读核验。", knowCaps.TaskID, knowCaps.Purpose)
	var knowToolGaps []string
	switch {
	case !knowCaps.Configured:
		knowToolStatus, knowToolLabel = uiprotocol.ResourceCandidateNeedsConfig, "待配置"
		knowToolReason = "本机知识/经验检索服务未配置，无法检索受控知识与已核验经验。"
		knowToolGaps = appendUnique(knowToolGaps, "知识/经验检索工具缺口："+knowToolReason)
	case knowHealth.denied:
		knowToolStatus, knowToolLabel = uiprotocol.ResourceCandidateNeedsAuthorization, "待授权"
		knowToolReason = knowHealth.reason
		knowToolGaps = appendUnique(knowToolGaps, "知识/经验检索工具缺口："+knowToolReason)
	case knowHealth.fault:
		knowToolStatus, knowToolLabel = uiprotocol.ResourceCandidateUnavailable, "不可用"
		knowToolReason = knowHealth.reason
		knowToolGaps = appendUnique(knowToolGaps, "知识/经验检索工具缺口："+knowToolReason)
	}
	items = append(items, toolCatalogItem{
		entry: recall.Entry{
			ID:              "tool:teda/knowledge-search",
			Kind:            "tool",
			Revision:        "api-" + knowledge.APIVersion,
			Title:           "本机受控知识与经验检索工具",
			Keywords:        []string{"知识", "经验", "检索", "证据", "规则", "规范", "knowledge", "experience"},
			Text:            "通过本机受控 API/MCP 检索已授权知识与已核验经验，返回来源、版本与验证状态，不访问外网",
			AllowedPurposes: []string{"general"},
			Status:          recall.EntryActive,
			Rules: []recall.ApplicabilityRule{{
				ID: "rule-tool-knowledge-search",
				Conditions: map[string]recall.DimensionCondition{
					"deliverable": {Values: []string{"reference_doc"}, CoverDescendants: true},
					"intent":      {Values: []string{"lookup"}, CoverDescendants: true},
				},
			}},
		},
		cand: uiprotocol.SuggestedResourceCandidate{
			Kind:  uiprotocol.SuggestedResourceKindTool,
			Title: "本机受控知识与经验检索工具",
			Source: uiprotocol.SuggestedResourceSource{
				Service:      "knowledge-api",
				Ref:          "tool:teda/knowledge-search",
				ItemID:       knowledge.ToolSearch,
				Version:      "api-" + knowledge.APIVersion,
				EndpointHost: knowCaps.EndpointHost,
			},
			Scope: uiprotocol.SuggestedResourceScope{
				Kind:          "task",
				WorkspaceID:   wsID,
				TaskID:        knowCaps.TaskID,
				Purpose:       knowCaps.Purpose,
				IsolationNote: "仅访问启动配置固定的本机回环知识/经验服务与任务范围，禁止跨任务或跨用户越权。",
			},
			EvidenceTags: []string{"channel=knowledge-api", "readonly"},
			Validity: uiprotocol.SuggestedResourceValidity{
				Eligibility: "active",
				Verified:    knowToolAvail,
				CheckedAt:   checkedAt,
			},
			Available:   knowToolAvail,
			Status:      knowToolStatus,
			StatusLabel: knowToolLabel,
			Reason:      knowToolReason,
		},
		gaps: knowToolGaps,
	})

	// 5. 同工作区经 resourceapi 授权的其他只读资源/技能包（仅列元信息，不读正文，不越权访问未授权包）。
	if resItems, err := s.collectAuthorizedResourceAPITools(ctx, tax, wsID, checkedAt); err != nil {
		return nil, nil, err
	} else {
		items = append(items, resItems...)
	}

	// 6. 受信启动配置中已登记的只读技能目录摘要（仅返回名称，绝不泄露宿主路径）。
	if len(s.skillRoots) > 0 {
		if skillRes, sErr := sessioncatalog.ListSkills(ctx, s.skillRoots); sErr == nil {
			for _, sk := range skillRes.Entries {
				name := strings.TrimSpace(sk.Name)
				if name == "" {
					continue
				}
				ref := "skill:workspace/" + name
				items = append(items, toolCatalogItem{
					entry: recall.Entry{
						ID:              ref,
						Kind:            "tool",
						Revision:        "workspace-skill",
						Title:           "已登记工作区技能：" + name,
						Keywords:        []string{"skill", "技能", name},
						Text:            name + " 工作区只读技能",
						AllowedPurposes: []string{"general"},
						Status:          recall.EntryActive,
					},
					cand: uiprotocol.SuggestedResourceCandidate{
						Kind:  uiprotocol.SuggestedResourceKindTool,
						Title: "已登记工作区技能：" + name,
						Source: uiprotocol.SuggestedResourceSource{
							Service: "workspace-skill",
							Ref:     ref,
							ItemID:  name,
							Version: "workspace-skill",
						},
						Scope: uiprotocol.SuggestedResourceScope{
							Kind:          "workspace",
							WorkspaceID:   wsID,
							IsolationNote: "来自受信启动配置登记的只读技能目录，仅展示名称，不暴露宿主路径。",
						},
						EvidenceTags: []string{"skill=" + name},
						Validity: uiprotocol.SuggestedResourceValidity{
							Eligibility: "active",
							Verified:    true,
							CheckedAt:   checkedAt,
						},
						Available:   true,
						Status:      uiprotocol.ResourceCandidateReady,
						StatusLabel: "已就绪",
						Reason:      "当前工作区已登记的只读技能入口。",
					},
				})
			}
		}
	}

	return items, interactionGaps, nil
}

func (s *Service) collectAuthorizedResourceAPITools(
	ctx context.Context,
	tax *recall.Taxonomy,
	wsID string,
	checkedAt string,
) ([]toolCatalogItem, error) {
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), wsID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cat.Close() }()

	disp, err := resourceapi.NewDispatcher(resourceapi.Config{Resources: cat.Service()})
	if err != nil {
		return nil, nil
	}
	binding := resourceapi.Binding{
		SubjectID: "backend-suggest:" + wsID,
		Caller: resource.Caller{
			Role:        resource.RoleReader,
			WorkspaceID: wsID,
		},
	}
	searched, err := disp.Search(ctx, binding, resourceapi.SearchInput{})
	if err != nil {
		return nil, nil
	}

	out := make([]toolCatalogItem, 0, len(searched.Items))
	for _, it := range searched.Items {
		// builtin 套件与单店售前资料包已由上方专用能力核验条目覆盖，避免重复或绕过单店资料校验。
		if it.Ref.Source == builtins.SourceBuiltin || it.Ref.Source == presales.StoreSource {
			continue
		}
		ref := it.ResourceURI
		if ref == "" {
			ref = resourceapi.ResourceURI(it.Ref.Source, it.Ref.PackageID, it.Ref.Revision, "", "")
		}
		var tags []string
		var rules []recall.ApplicabilityRule
		conds := map[string]recall.DimensionCondition{}
		for _, t := range it.Tags {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			tags = appendUnique(tags, t)
			if k, v, ok := strings.Cut(t, "="); ok && tax != nil {
				if canon, rErr := tax.Resolve(strings.TrimSpace(k), strings.TrimSpace(v)); rErr == nil {
					conds[strings.TrimSpace(k)] = recall.DimensionCondition{Values: []string{canon}, CoverDescendants: true}
				}
			}
		}
		for _, ind := range it.Industries {
			tags = appendUnique(tags, "industry="+ind)
		}
		for _, prof := range it.Professions {
			tags = appendUnique(tags, "profession="+prof)
		}
		if len(conds) > 0 {
			rules = []recall.ApplicabilityRule{{
				ID:         "rule-resapi-" + shortHash("", ref, 8),
				Conditions: conds,
			}}
		}
		kw := make([]string, 0, len(it.Tags)+len(it.Industries)+len(it.Professions)+2)
		kw = append(kw, it.Ref.Source, it.Ref.PackageID)
		kw = append(kw, it.Tags...)
		kw = append(kw, it.Industries...)
		kw = append(kw, it.Professions...)

		out = append(out, toolCatalogItem{
			entry: recall.Entry{
				ID:              ref,
				Kind:            "tool",
				Revision:        strconv.Itoa(it.Ref.Revision),
				Title:           firstNonEmpty(it.Title, it.Ref.PackageID),
				Keywords:        kw,
				Text:            strings.TrimSpace(it.Title + " " + it.Summary + " " + strings.Join(it.Tags, " ")),
				AllowedPurposes: []string{"general"},
				Status:          recall.EntryActive,
				Rules:           rules,
			},
			cand: uiprotocol.SuggestedResourceCandidate{
				Kind:  uiprotocol.SuggestedResourceKindTool,
				Title: firstNonEmpty(it.Title, it.Ref.PackageID),
				Source: uiprotocol.SuggestedResourceSource{
					Service: "resource-api",
					Ref:     ref,
					ItemID:  it.Ref.Source + "/" + it.Ref.PackageID,
					Version: fmt.Sprintf("r%d", it.Ref.Revision),
					Locator: it.SkillURI,
					Digest:  it.Ref.SHA256,
				},
				Scope: uiprotocol.SuggestedResourceScope{
					Kind:          "workspace",
					WorkspaceID:   wsID,
					IsolationNote: "来自同工作区已授权只读资源包（resourceapi），仅展示目录元信息，精读须固定修订核验。",
				},
				EvidenceTags: tags,
				Validity: uiprotocol.SuggestedResourceValidity{
					Eligibility: "active",
					Verified:    true,
					CheckedAt:   checkedAt,
				},
				Available:   true,
				Status:      uiprotocol.ResourceCandidateReady,
				StatusLabel: "已就绪",
				Reason:      firstNonEmpty(it.Summary, "当前工作区已授权只读资源/技能包。"),
				Requires:    slices.Clone(it.Requires),
			},
		})
	}
	return out, nil
}

func driverSearchKeywords(drv uiprotocol.InteractionDriverStatus) []string {
	kw := []string{drv.ID, drv.Kind, drv.Title}
	kw = append(kw, drv.Actions...)
	kw = append(kw, drv.Scopes...)
	switch strings.ToLower(strings.TrimSpace(drv.Kind)) {
	case "browser":
		kw = append(kw, "浏览器", "网页", "页面", "站点", "交互", "核验", "截图", "点击", "输入")
	case "desktop":
		kw = append(kw, "桌面", "窗口", "原生", "界面", "交互", "核验", "截图", "点击", "输入")
	default:
		kw = append(kw, "受控动作", "交互", "界面", "核验")
	}
	out := make([]string, 0, len(kw))
	for _, k := range kw {
		if t := strings.TrimSpace(k); t != "" {
			out = appendUnique(out, t)
		}
	}
	return out
}

func formatRecallChannelNotes(res recall.RecallResult) ([]string, bool) {
	notes := make([]string, 0, len(res.Channels))
	degraded := res.Status == recall.StatusDegraded
	for _, ch := range res.Channels {
		note, chDeg := formatSingleChannelNote(ch)
		if note != "" {
			notes = append(notes, note)
		}
		degraded = degraded || chDeg
	}
	return notes, degraded
}

func resourceRecallGuardProblem(ctx context.Context, err error) *uiprotocol.Problem {
	if err == nil {
		return nil
	}
	if errors.Is(err, recall.ErrAccessDenied) {
		return suggestGuardProblem(ctx, selection.OutcomeDenied, err, true)
	}
	if errors.Is(err, recall.ErrSnapshotStale) {
		return suggestGuardProblem(ctx, selection.OutcomeStale, err, true)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, recall.ErrCancelled) || ctx.Err() != nil {
		return mapError(ctx, err, "资源与工具建议已取消或超时。")
	}
	// ErrSourceUnavailable 由调用方在组状态内显式标记为 unavailable，不阻断整体预览。
	return nil
}

func subjectQueryScope(subj suggestSubject) string {
	if subj.revision > 0 && !strings.HasPrefix(subj.id, "draft-") {
		return "goal"
	}
	return "draft"
}

func truncateRunesUTF8(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
