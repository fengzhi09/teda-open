package selection

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/decision"
	"teda/internal/recall"
)

// TestHardExcludeAftersalesNeverSelectsPresalesAcrossAllTiers 复现外部审计严重误选场景并验证全层级与两路补查拦截：
// deliverable=reviewable_reply, intent=pick_style, stage=aftersales，文本“库存 商品 推荐草稿”，
// 售前套件不得经 BM25、通用 Q8、职业微调语义、行业或通用 决策模型 重引入或定案。
func TestHardExcludeAftersalesNeverSelectsPresalesAcrossAllTiers(t *testing.T) {
	tax, err := DefaultTaxonomy()
	if err != nil {
		t.Fatalf("DefaultTaxonomy: %v", err)
	}
	snap := DualSceneSnapshot("snap-gap-fix", baseRevision(), dualGrant("A"))
	tags := mustTags(t, tax, "g-aftersales-gap",
		recall.TagInput{Dimension: "deliverable", Values: []string{"reviewable_reply"}},
		recall.TagInput{Dimension: "intent", Values: []string{"pick_style"}},
		recall.TagInput{Dimension: "stage", Values: []string{"aftersales"}},
	)
	req := Request{
		RequestID: "gap-aftersales-req", Stage: "suite_suggest", Snapshot: snap, KindFilter: []string{SuiteKind},
		Query: recall.Query{SubjectID: "user-1", Purpose: "general", Text: "库存 商品 推荐草稿", Tags: tags},
	}

	t.Run("默认真实BM25不再将售前套件第四级定案", func(t *testing.T) {
		sel, _, err := NewDualSceneSelector(recall.Options{}, Options{})
		if err != nil {
			t.Fatalf("NewDualSceneSelector: %v", err)
		}
		res, err := sel.Select(context.Background(), req)
		if err != nil {
			t.Fatalf("Select: %v", err)
		}
		if res.Selected != nil && res.Selected.EntryID == EntryPresalesSuite {
			t.Fatalf("售后请求严禁选出售前套件: %+v", res)
		}
		if res.Selected != nil {
			t.Fatalf("当前仅剩弱相关候选时不得强选定案，期望 Selected=nil，实际 %+v", res.Selected)
		}
		for _, c := range res.Candidates {
			if c.EntryID == EntryPresalesSuite {
				t.Fatalf("被硬性排除的售前套件不得进入候选集: %+v", res.Candidates)
			}
		}
	})

	t.Run("BM25与Q8及微调召回与行业通用模型均无法重引入售前套件", func(t *testing.T) {
		for name, semKind := range map[string]string{
			"通用Q8+BM25+行业通用模型":   recall.SemanticModelGeneral,
			"职业微调召回+BM25+行业通用模型": recall.SemanticModelDomainTuned,
		} {
			var indSawBanned, genSawBanned bool
			ind := &stubProposer{fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				keys := choiceKeys(t, in, "select_entry")
				if slices.Contains(keys, EntryPresalesSuite) {
					indSawBanned = true
				}
				return decision.Result{
					Provider: "valen-industry", Model: "industry/apparel-v1",
					Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
						EntryPresalesSuite: 0.90, AbstainKey: 0.10,
					}}},
				}, nil
			}}
			gen := &stubProposer{fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				keys := choiceKeys(t, in, "select_entry")
				if slices.Contains(keys, EntryPresalesSuite) {
					genSawBanned = true
				}
				return decision.Result{
					Provider: "valen", Model: valenModelID,
					Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
						EntryPresalesSuite: 0.90, AbstainKey: 0.10,
					}}},
				}, nil
			}}
			sel, _, err := NewDualSceneSelector(
				recall.Options{
					Semantic: func(ctx context.Context, view recall.Snapshot, text, ins string, limit int) (recall.SemanticResponse, error) {
						return recall.SemanticResponse{
							ModelID: "sem-rogue", ModelKind: semKind, FineTuneDomain: "apparel", FineTuneRevision: "r1",
							Hits: []recall.SemanticHit{{EntryID: EntryPresalesSuite, Score: 0.99}},
						}, nil
					},
					BM25Runner: func(ctx context.Context, view recall.Snapshot, text string, limit int) ([]recall.BM25Hit, error) {
						return []recall.BM25Hit{{EntryID: EntryPresalesSuite, Score: 9.9, MatchedTerms: []string{"推荐草稿"}}}, nil
					},
				},
				Options{
					Industry: &IndustryModel{Installed: true, ModelID: "industry/apparel-v1", Industry: "apparel", Revision: "r1", Synthetic: true, Proposer: ind},
					General:  gen,
				},
			)
			if err != nil {
				t.Fatalf("%s: NewDualSceneSelector: %v", name, err)
			}
			res, err := sel.Select(context.Background(), req)
			if err != nil {
				t.Fatalf("%s: Select: %v", name, err)
			}
			if indSawBanned || genSawBanned {
				t.Fatalf("%s: 禁选入口不得进入行业或通用模型选项", name)
			}
			if res.Selected != nil || len(res.Candidates) != 0 || res.Outcome != OutcomeClarify {
				t.Fatalf("%s: 全通道禁选后应为空无匹配澄清且不定案: outcome=%s selected=%+v cands=%+v", name, res.Outcome, res.Selected, res.Candidates)
			}
			if ind.calls.Load() != 0 || gen.calls.Load() != 0 {
				t.Fatalf("%s: 禁选后零候选不得调用行业或通用 决策模型: ind=%d gen=%d", name, ind.calls.Load(), gen.calls.Load())
			}
		}
	})
}

// TestExplicitFixedManualOverrideAndPostCheckEnforceHardExclusionNoLeak 验证显式固定、手选、人工覆盖、
// 分步选用与最终定案复核均不可绕过硬性排除与跨店授权，且阻断时不回显目标 ID。
func TestExplicitFixedManualOverrideAndPostCheckEnforceHardExclusionNoLeak(t *testing.T) {
	sel, tax, gen, ind := newStagedSelector(t)
	snap := DualSceneSnapshot("snap-exp-ex", baseRevision(), dualGrant("A"))

	aftersalesTags := mustTags(t, tax, "g-exp-aftersales",
		recall.TagInput{Dimension: "stage", Values: []string{"aftersales"}},
	)
	baseAftersalesQ := recall.Query{
		SubjectID: "user-1", Purpose: "general", Scope: map[string]string{"store": "A"},
		Text: "推荐草稿", Tags: aftersalesTags,
	}

	t.Run("显式固定与手选命中硬排除时阻断不降级且不泄漏ID", func(t *testing.T) {
		for name, req := range map[string]Request{
			"显式固定": {Snapshot: snap, KindFilter: []string{SuiteKind}, FixedEntryID: EntryPresalesSuite, Query: baseAftersalesQ},
			"用户手选": {Snapshot: snap, KindFilter: []string{SuiteKind}, ManualEntryID: EntryPresalesSuite, Query: baseAftersalesQ},
		} {
			res, err := sel.Select(context.Background(), req)
			if !errors.Is(err, recall.ErrHardExcluded) || !errors.Is(err, recall.ErrAccessDenied) {
				t.Fatalf("%s: 期望 ErrHardExcluded+ErrAccessDenied，实际 %v", name, err)
			}
			if res.Outcome != OutcomeDenied || res.Selected != nil {
				t.Fatalf("%s: 应阻断且不定案: outcome=%s selected=%+v", name, res.Outcome, res.Selected)
			}
			if res.Stats.RecallCalls != 0 || res.Stats.BlockedUnauthorized != 0 || gen.calls.Load() != 0 || ind.calls.Load() != 0 {
				t.Fatalf("%s: 显式硬排除阻断不应调用召回/模型或误计越权: stats=%+v", name, res.Stats)
			}
			assertNoLeak(t, err, res, EntryPresalesSuite)
		}
	})

	t.Run("人工覆盖命中硬排除时拒绝且不泄漏ID", func(t *testing.T) {
		prev := SelectionResult{Outcome: OutcomeClarify}
		out, err := sel.ApplyManualOverride(context.Background(), prev, snap, baseAftersalesQ, EntryPresalesSuite, "reviewer-1", "强改售前")
		if !errors.Is(err, ErrManualOverrideInvalid) || !errors.Is(err, recall.ErrHardExcluded) || !errors.Is(err, recall.ErrAccessDenied) {
			t.Fatalf("期望 ErrManualOverrideInvalid+ErrHardExcluded，实际 %v", err)
		}
		if out.Selected != nil || out.Outcome != OutcomeClarify {
			t.Fatalf("拒绝人工覆盖应保持原结果不变: %+v", out)
		}
		assertNoLeak(t, err, out, EntryPresalesSuite)
	})

	t.Run("显式手选与固定越权跨店入口不泄漏目标ID与敏感内容", func(t *testing.T) {
		secretEntry := recall.Entry{
			ID: "tool:store-b/secret-pricing-999", Kind: "tool", Revision: "1",
			Title: "SECRET_STORE_B_TITLE", Text: "SECRET_STORE_B_BODY",
			Scope: map[string]string{SuiteKind: EntryPresalesSuite, "store": "B-PRIVATE"}, Status: recall.EntryActive,
		}
		snapWithSecret := DualSceneSnapshot("snap-no-id-leak", baseRevision(), dualGrant("A"), secretEntry)
		qA := recall.Query{SubjectID: "user-1", Purpose: "presales", Scope: map[string]string{SuiteKind: EntryPresalesSuite, "store": "A"}}
		for name, req := range map[string]Request{
			"手选越权不泄ID": {Snapshot: snapWithSecret, ManualEntryID: secretEntry.ID, Query: qA},
			"固定越权不泄ID": {Snapshot: snapWithSecret, FixedEntryID: secretEntry.ID, Query: qA},
		} {
			res, err := sel.Select(context.Background(), req)
			if !errors.Is(err, recall.ErrAccessDenied) || errors.Is(err, recall.ErrHardExcluded) || res.Outcome != OutcomeDenied || res.Stats.BlockedUnauthorized != 1 {
				t.Fatalf("%s: 越权应按未授权阻断: outcome=%s stats=%+v err=%v", name, res.Outcome, res.Stats, err)
			}
			assertNoLeak(t, err, res, secretEntry.ID, secretEntry.Title, secretEntry.Text, "B-PRIVATE")
		}
		_, err := sel.ApplyManualOverride(context.Background(), SelectionResult{Outcome: OutcomeClarify}, snapWithSecret, qA, secretEntry.ID, "reviewer-1", "越权覆盖")
		if !errors.Is(err, ErrManualOverrideInvalid) || !errors.Is(err, recall.ErrAccessDenied) {
			t.Fatalf("越权人工覆盖应失败: %v", err)
		}
		assertNoLeak(t, err, SelectionResult{}, secretEntry.ID, secretEntry.Title, secretEntry.Text, "B-PRIVATE")
	})

	t.Run("SelectStaged两阶段固定与手选均受硬排除约束", func(t *testing.T) {
		stCap, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: Request{Snapshot: snap, KindFilter: []string{SuiteKind}, FixedEntryID: EntryPresalesSuite, Query: baseAftersalesQ},
			Step:       Request{KindFilter: []string{"step"}, Query: stepQuery(t, tax, "presales_clarify", nil)},
		})
		if !errors.Is(err, recall.ErrHardExcluded) || stCap.Capability.Selected != nil || stCap.Step != nil {
			t.Fatalf("能力阶段硬排除必须阻断且不进步骤阶段: cap=%+v step=%+v err=%v", stCap.Capability, stCap.Step, err)
		}

		// 能力阶段锁定售前套件，但步骤阶段人工显式排除 presales_evidence，固定到 A 店取证入口必须阻断。
		stepExTags := mustTags(t, tax, "g-step-ex")
		if err := stepExTags.Revise(tax, recall.TagRevisionRequest{
			ExpectedRevision: stepExTags.Revision, Actor: "user", Reason: "禁止查商品库存",
			Edits: []recall.TagInput{{Dimension: "stage", Values: []string{"presales_evidence"}, Excluded: true}},
		}, false); err != nil {
			t.Fatalf("Revise: %v", err)
		}
		stStep, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: Request{
				Snapshot: snap, KindFilter: []string{SuiteKind}, FixedEntryID: EntryPresalesSuite,
				Query: recall.Query{SubjectID: "user-1", Purpose: "presales", Scope: map[string]string{"store": "A"}},
			},
			Step: Request{
				KindFilter: []string{"tool"}, FixedEntryID: EntryPresalesEvidenceA,
				Query: recall.Query{Scope: map[string]string{"store": "A"}, Tags: stepExTags},
			},
		})
		if !errors.Is(err, recall.ErrHardExcluded) || stStep.Step == nil || stStep.Step.Selected != nil || stStep.Step.Outcome != OutcomeDenied {
			t.Fatalf("步骤阶段硬排除必须阻断: step=%+v err=%v", stStep.Step, err)
		}
		assertNoLeak(t, err, *stStep.Step, EntryPresalesEvidenceA)
	})

	t.Run("推理期间标签修订触发硬排除时最终定案复核拦截且不泄漏ID", func(t *testing.T) {
		// 初始无 stage 约束，两套件经 BM25 同词“库存”进入第 5 级通用 决策模型；
		// 推理期间标签被人工修订为 stage=aftersales，定案复核必须拦下售前套件。
		liveTags := mustTags(t, tax, "g-midflight")
		now := time.Date(2026, 12, 13, 10, 5, 0, 0, time.UTC)
		genMid := &stubProposer{fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
			if err := liveTags.Revise(tax, recall.TagRevisionRequest{
				ExpectedRevision: liveTags.Revision, Actor: "operator", Reason: "中途确认属于售后阶段", Now: now,
				Edits: []recall.TagInput{{Dimension: "stage", Values: []string{"aftersales"}}},
			}, false); err != nil {
				return decision.Result{}, err
			}
			return decision.Result{
				Provider: "valen", Model: valenModelID,
				Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
					EntryPresalesSuite: 0.85, EntryCodingSuite: 0.10, AbstainKey: 0.05,
				}}},
			}, nil
		}}
		selMid, _, err := NewDualSceneSelector(recall.Options{}, Options{General: genMid})
		if err != nil {
			t.Fatalf("NewDualSceneSelector: %v", err)
		}
		res, err := selMid.Select(context.Background(), Request{
			Snapshot: snap, KindFilter: []string{SuiteKind},
			Query: recall.Query{SubjectID: "user-1", Purpose: "general", Text: "库存", Tags: liveTags},
		})
		if !errors.Is(err, recall.ErrHardExcluded) || !errors.Is(err, recall.ErrAccessDenied) {
			t.Fatalf("最终定案复核应拦截中途触发硬排除的入口，实际 %v", err)
		}
		if res.Outcome != OutcomeDenied || res.DecidedBy != "post_check_exclude" || res.Selected != nil {
			t.Fatalf("定案复核应阻断且不定案: outcome=%s decidedBy=%q selected=%+v", res.Outcome, res.DecidedBy, res.Selected)
		}
		if strings.Contains(err.Error(), EntryPresalesSuite) || strings.Contains(res.Summary, EntryPresalesSuite) {
			t.Fatalf("定案复核错误与摘要不得回显被拦截 ID: err=%v summary=%s", err, res.Summary)
		}
		lastTrace := res.Trace[len(res.Trace)-1]
		if lastTrace.Source != "post_check_exclude" || len(lastTrace.CandidateIDs) != 0 || strings.Contains(lastTrace.Reason, EntryPresalesSuite) {
			t.Fatalf("定案复核追溯不得回显被拦截 ID: %+v", lastTrace)
		}
	})

	t.Run("软推测与未知标签不得阻断显式固定或手选", func(t *testing.T) {
		now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
		inferredAftersales := mustTags(t, tax, "g-soft-exp")
		if _, err := inferredAftersales.ApplySuggestions(tax, []recall.TagInput{{Dimension: "stage", Values: []string{"aftersales"}}}, "model", now, false); err != nil {
			t.Fatalf("ApplySuggestions: %v", err)
		}
		unknownStage := mustTags(t, tax, "g-unk-exp", recall.TagInput{Dimension: "stage", Unknown: true, RawValue: "待确认"})

		for name, ts := range map[string]*recall.TagSet{
			"仅软推测售后": inferredAftersales,
			"未知阶段":   unknownStage,
		} {
			res, err := sel.Select(context.Background(), Request{
				Snapshot: snap, KindFilter: []string{SuiteKind}, FixedEntryID: EntryPresalesSuite,
				Query: recall.Query{SubjectID: "user-1", Purpose: "general", Tags: ts},
			})
			if err != nil || res.Outcome != OutcomeSelected || res.Selected == nil || res.Selected.EntryID != EntryPresalesSuite {
				t.Fatalf("%s: 软推测/未知不得阻断显式固定: outcome=%s selected=%+v err=%v", name, res.Outcome, res.Selected, err)
			}
		}
	})
}

// TestBuiltinTaxonomySkirtAliasStopsAtSkirt 验证内置词表中“裙子”解析到 skirt 且不推断连衣裙，
// 同时可在授权内沿父级命中女装通则、不命中连衣裙专用规则。
func TestBuiltinTaxonomySkirtAliasStopsAtSkirt(t *testing.T) {
	sel, tax, err := NewDualSceneSelector(recall.Options{}, Options{})
	if err != nil {
		t.Fatalf("NewDualSceneSelector: %v", err)
	}
	resolved, err := tax.Resolve("domain_object", "裙子")
	if err != nil || resolved != "skirt" {
		t.Fatalf("内置词表应将“裙子”解析为 skirt，实际 %q err=%v", resolved, err)
	}
	ancestors, err := tax.Ancestors("domain_object", "裙子")
	if err != nil || !slices.Equal(ancestors, []string{"skirt", "womenswear", "apparel"}) {
		t.Fatalf("“裙子”祖先链异常，不得推断连衣裙: %v err=%v", ancestors, err)
	}

	dressOnly := recall.Entry{
		ID: "tool:teda/customer-service/dress-only", Kind: "tool", Revision: "1", Title: "连衣裙专用核验",
		Scope: map[string]string{SuiteKind: EntryPresalesSuite, "store": "A"}, AllowedPurposes: []string{"presales", "general"}, Status: recall.EntryActive,
		Rules: []recall.ApplicabilityRule{{
			ID: "r-dress-only",
			Conditions: map[string]recall.DimensionCondition{
				"stage":         condExact("presales_evidence"),
				"domain_object": condTree("dress"),
			},
		}},
	}
	excludeDressOnly := recall.Entry{
		ID: "doc:teda/customer-service/non-dress-guide", Kind: "doc", Revision: "1", Title: "非连衣裙通用裙装指南",
		Keywords: []string{"裙子", "穿搭"}, Text: "裙装通用穿搭原则",
		Scope: map[string]string{"store": "A"}, AllowedPurposes: []string{"presales", "general"}, Status: recall.EntryActive,
		Rules: []recall.ApplicabilityRule{{
			ID:       "r-exclude-dress",
			Excludes: map[string][]string{"domain_object": {"dress"}},
		}},
	}
	snap := DualSceneSnapshot("snap-skirt", baseRevision(), dualGrant("A"), dressOnly, excludeDressOnly)

	// “裙子” + 售前取证：命中获准 A 店女装通则（skirt->womenswear），绝不命中连衣裙专用规则或跨店 B 店。
	tagsSkirt := mustTags(t, tax, "g-skirt",
		recall.TagInput{Dimension: "stage", Values: []string{"presales_evidence"}},
		recall.TagInput{Dimension: "domain_object", Values: []string{"裙子"}},
	)
	res, err := sel.Select(context.Background(), Request{
		Snapshot: snap, KindFilter: []string{"tool"},
		Query: recall.Query{
			SubjectID: "user-1", Purpose: "presales",
			Scope: map[string]string{SuiteKind: EntryPresalesSuite, "store": "A"},
			Text:  "裙子 库存", Tags: tagsSkirt,
		},
	})
	if err != nil || res.Outcome != OutcomeSelected || res.Selected == nil || res.Selected.EntryID != EntryPresalesEvidenceA {
		t.Fatalf("“裙子”应命中获准 A 店女装通则: outcome=%s selected=%+v err=%v", res.Outcome, res.Selected, err)
	}
	for _, c := range res.Candidates {
		if c.EntryID == dressOnly.ID && c.TreeMatched {
			t.Fatalf("“裙子”不得推断连衣裙并命中连衣裙专用规则: %+v", c)
		}
		if c.EntryID == EntryPresalesEvidenceB {
			t.Fatalf("跨店 B 店入口不得进入候选: %+v", c)
		}
	}

	// 仅排除 dress 的资料对“裙子”仍可见（不把裙子误判为连衣裙），对“连衣裙”则被硬排除。
	tagsSkirtOnly := mustTags(t, tax, "g-skirt-doc", recall.TagInput{Dimension: "domain_object", Values: []string{"裙子"}})
	resSkirtDoc, err := sel.Select(context.Background(), Request{
		Mode: ModeList, Snapshot: snap, KindFilter: []string{"doc"},
		Query: recall.Query{SubjectID: "user-1", Purpose: "presales", Scope: map[string]string{"store": "A"}, Text: "裙子 穿搭", Tags: tagsSkirtOnly},
	})
	if err != nil {
		t.Fatalf("Select skirt doc: %v", err)
	}
	foundGuide := false
	for _, c := range resSkirtDoc.Candidates {
		if c.EntryID == excludeDressOnly.ID {
			foundGuide = true
		}
	}
	if !foundGuide {
		t.Fatalf("仅排除连衣裙的资料对“裙子”应保留: %+v", resSkirtDoc.Candidates)
	}

	tagsDressOnly := mustTags(t, tax, "g-dress-doc", recall.TagInput{Dimension: "domain_object", Values: []string{"连衣裙"}})
	resDressDoc, err := sel.Select(context.Background(), Request{
		Mode: ModeList, Snapshot: snap, KindFilter: []string{"doc"},
		Query: recall.Query{SubjectID: "user-1", Purpose: "presales", Scope: map[string]string{"store": "A"}, Text: "裙子 穿搭", Tags: tagsDressOnly},
	})
	if err != nil {
		t.Fatalf("Select dress doc: %v", err)
	}
	for _, c := range resDressDoc.Candidates {
		if c.EntryID == excludeDressOnly.ID {
			t.Fatalf("排除连衣裙的资料对“连衣裙”请求必须过滤: %+v", resDressDoc.Candidates)
		}
	}
}
