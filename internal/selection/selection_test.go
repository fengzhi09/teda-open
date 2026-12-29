package selection

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/decision"
	"teda/internal/recall"
)

type stubProposer struct {
	calls atomic.Int32
	fn    func(ctx context.Context, in decision.Input) (decision.Result, error)
}

func (p *stubProposer) Propose(ctx context.Context, in decision.Input) (decision.Result, error) {
	p.calls.Add(1)
	if p.fn == nil {
		return decision.Result{}, decision.ErrUnavailable
	}
	return p.fn(ctx, in)
}

func baseRevision() recall.SnapshotRevision {
	return recall.SnapshotRevision{
		CatalogRevision:  "cat-v1",
		AuthRevision:     "auth-v1",
		TaxonomyRevision: DualSceneTaxonomyRevision,
	}
}

func dualGrant(store string, purposes ...string) recall.Grant {
	if len(purposes) == 0 {
		purposes = []string{"coding", "presales", "system_read", "general"}
	}
	scope := map[string]string{}
	if store != "" {
		scope["store"] = store
	}
	return recall.Grant{
		SubjectID:            "user-1",
		AllowedPurposes:      purposes,
		Scope:                scope,
		TrustSnapshotEntries: true,
	}
}

func mustTags(t *testing.T, tax *recall.Taxonomy, subject string, facts ...recall.TagInput) *recall.TagSet {
	t.Helper()
	ts, err := recall.NewTagSet("goal", subject, tax)
	if err != nil {
		t.Fatalf("NewTagSet 失败: %v", err)
	}
	if len(facts) > 0 {
		if err := ts.ApplyFacts(tax, facts, "system", time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC), false); err != nil {
			t.Fatalf("ApplyFacts 失败: %v", err)
		}
	}
	return ts
}

func choiceKeys(t *testing.T, in decision.Input, qid string) []string {
	t.Helper()
	var opts map[string]string
	if err := json.Unmarshal(in.Questions[qid].Criteria, &opts); err != nil {
		t.Fatalf("解析 choice criteria 失败: %v", err)
	}
	keys := make([]string, 0, len(opts))
	for k := range opts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestExplicitManualAndFixedSkipAllModels(t *testing.T) {
	var semCalls atomic.Int32
	gen := &stubProposer{}
	ind := &stubProposer{}
	sel, _, err := NewDualSceneSelector(
		recall.Options{
			Semantic: func(ctx context.Context, snap recall.Snapshot, q, ins string, limit int) (recall.SemanticResponse, error) {
				semCalls.Add(1)
				return recall.SemanticResponse{}, nil
			},
		},
		Options{
			Industry: &IndustryModel{Installed: true, ModelID: "industry/apparel-v1", Industry: "apparel", Revision: "r1", Synthetic: true, Proposer: ind},
			General:  gen,
		},
	)
	if err != nil {
		t.Fatalf("NewDualSceneSelector 失败: %v", err)
	}

	snap := DualSceneSnapshot("snap-1", baseRevision(), dualGrant("A"))

	t.Run("用户手选合法入口零模型调用", func(t *testing.T) {
		res, err := sel.Select(context.Background(), Request{
			RequestID:     "manual-ok",
			Snapshot:      snap,
			Query:         recall.Query{SubjectID: "user-1", Purpose: "coding", Text: "库存"},
			ManualEntryID: EntryCodingSuite,
		})
		if err != nil {
			t.Fatalf("手选失败: %v", err)
		}
		if res.Outcome != OutcomeSelected || res.Selected == nil || res.Selected.EntryID != EntryCodingSuite || res.DecidedTier != TierExplicit {
			t.Fatalf("结果异常: %+v", res)
		}
		if res.Stats.RecallCalls != 0 || semCalls.Load() != 0 || ind.calls.Load() != 0 || gen.calls.Load() != 0 {
			t.Fatalf("手选不应触发召回或模型调用: stats=%+v sem=%d ind=%d gen=%d", res.Stats, semCalls.Load(), ind.calls.Load(), gen.calls.Load())
		}
	})

	t.Run("代码图固定步骤合法零模型调用", func(t *testing.T) {
		res, err := sel.Select(context.Background(), Request{
			RequestID:    "fixed-ok",
			Snapshot:     snap,
			Query:        recall.Query{SubjectID: "user-1", Purpose: "presales", Scope: map[string]string{"suite": EntryPresalesSuite, "store": "A"}},
			FixedEntryID: EntryPresalesEvidenceA,
		})
		if err != nil {
			t.Fatalf("固定步骤失败: %v", err)
		}
		if res.Outcome != OutcomeSelected || res.Selected == nil || res.Selected.EntryID != EntryPresalesEvidenceA || res.DecidedBy != "fixed_step" {
			t.Fatalf("结果异常: %+v", res)
		}
		if gen.calls.Load() != 0 || ind.calls.Load() != 0 {
			t.Fatalf("固定步骤不应调用 决策模型")
		}
	})

	t.Run("手选越权跨店铺立即拒绝且不降级", func(t *testing.T) {
		res, err := sel.Select(context.Background(), Request{
			RequestID:     "manual-cross-store",
			Snapshot:      snap, // 仅授权 A 店
			Query:         recall.Query{SubjectID: "user-1", Purpose: "presales", Scope: map[string]string{"suite": EntryPresalesSuite, "store": "A"}},
			ManualEntryID: EntryPresalesEvidenceB,
		})
		if !errors.Is(err, recall.ErrAccessDenied) {
			t.Fatalf("期望 ErrAccessDenied，实际 %v", err)
		}
		if res.Outcome != OutcomeDenied || res.Selected != nil || gen.calls.Load() != 0 {
			t.Fatalf("越权手选应拒绝且不降级: %+v", res)
		}
	})

	t.Run("固定步骤在撤权快照下阻断", func(t *testing.T) {
		revoked := snap
		revoked.Grant.Revoked = true
		res, err := sel.Select(context.Background(), Request{
			RequestID:    "fixed-revoked",
			Snapshot:     revoked,
			Query:        recall.Query{SubjectID: "user-1", Purpose: "coding", Scope: map[string]string{"suite": EntryCodingSuite}},
			FixedEntryID: EntryCodingExecuteDAG,
		})
		if !errors.Is(err, recall.ErrAccessDenied) || res.Outcome != OutcomeDenied {
			t.Fatalf("撤权应拒绝: outcome=%s err=%v", res.Outcome, err)
		}
	})
}

func TestEmptyVsFaultVsDeniedZeroModelCalls(t *testing.T) {
	gen := &stubProposer{}
	snap := DualSceneSnapshot("snap-empty", baseRevision(), dualGrant("A"))

	t.Run("零命中返回澄清且不调用决策模型", func(t *testing.T) {
		sel, _, err := NewDualSceneSelector(
			recall.Options{
				Semantic: func(ctx context.Context, snap recall.Snapshot, q, ins string, limit int) (recall.SemanticResponse, error) {
					return recall.SemanticResponse{ModelID: "q8", ModelKind: recall.SemanticModelGeneral}, nil
				},
			},
			Options{General: gen},
		)
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		res, err := sel.Select(context.Background(), Request{
			Snapshot: snap,
			Query:    recall.Query{SubjectID: "user-1", Purpose: "general", Text: "量子物理黑洞观测"},
		})
		if err != nil {
			t.Fatalf("零命中不应返回硬错误: %v", err)
		}
		if res.Outcome != OutcomeClarify || res.ClarifyPrompt == "" || gen.calls.Load() != 0 {
			t.Fatalf("期望澄清且0模型调用: %+v calls=%d", res, gen.calls.Load())
		}
	})

	t.Run("补查通道全部故障返回不可用而非澄清", func(t *testing.T) {
		sel, _, err := NewDualSceneSelector(
			recall.Options{
				Semantic: func(ctx context.Context, snap recall.Snapshot, q, ins string, limit int) (recall.SemanticResponse, error) {
					return recall.SemanticResponse{}, context.DeadlineExceeded
				},
				BM25Runner: func(ctx context.Context, snap recall.Snapshot, q string, limit int) ([]recall.BM25Hit, error) {
					return nil, errors.New("索引损坏")
				},
			},
			Options{General: gen},
		)
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		res, err := sel.Select(context.Background(), Request{
			Snapshot: snap,
			Query:    recall.Query{SubjectID: "user-1", Purpose: "general", Text: "库存"},
		})
		if !errors.Is(err, recall.ErrSourceUnavailable) {
			t.Fatalf("期望 ErrSourceUnavailable，实际 %v", err)
		}
		if res.Outcome != OutcomeUnavailable || gen.calls.Load() != 0 {
			t.Fatalf("故障应报 unavailable 且不调用模型: %+v", res)
		}
	})

	t.Run("权限拒绝直接阻断且不调用决策模型", func(t *testing.T) {
		sel, _, err := NewDualSceneSelector(recall.Options{}, Options{General: gen})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		res, err := sel.Select(context.Background(), Request{
			Snapshot: snap,
			Query:    recall.Query{SubjectID: "user-1", Purpose: "forbidden_send", Text: "库存"},
		})
		if !errors.Is(err, recall.ErrAccessDenied) || res.Outcome != OutcomeDenied || gen.calls.Load() != 0 {
			t.Fatalf("越权用途应被拒绝且0模型调用: outcome=%s err=%v calls=%d", res.Outcome, err, gen.calls.Load())
		}
	})
}

func TestMislabelCorrectionAndRerecall(t *testing.T) {
	gen := &stubProposer{}
	sel, tax, err := NewDualSceneSelector(recall.Options{}, Options{General: gen})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	snap := DualSceneSnapshot("snap-fix", baseRevision(), dualGrant("A"))
	// 初始误标为代码补丁
	tags := mustTags(t, tax, "g-mis",
		recall.TagInput{Dimension: "deliverable", Values: []string{"code_patch"}},
		recall.TagInput{Dimension: "intent", Values: []string{"modify_code"}},
		recall.TagInput{Dimension: "stage", Values: []string{"presales"}},
	)
	r1, err := sel.Select(context.Background(), Request{
		Snapshot: snap, KindFilter: []string{"suite"},
		Query: recall.Query{SubjectID: "user-1", Purpose: "general", Text: "通勤裙库存", Tags: tags},
	})
	if err != nil || r1.Selected == nil || r1.Selected.EntryID != EntryCodingSuite {
		t.Fatalf("误标时应先命中 coding: %+v err=%v", r1, err)
	}

	// 人工显式纠正维度后重查
	if err := tags.Revise(tax, recall.TagRevisionRequest{
		ExpectedRevision: tags.Revision,
		Actor:            "operator-1",
		Reason:           "实际需求是售前推荐草稿而非改代码",
		Edits: []recall.TagInput{
			{Dimension: "deliverable", Values: []string{"reviewable_reply"}},
			{Dimension: "intent", Values: []string{"pick_style"}},
		},
	}, false); err != nil {
		t.Fatalf("Revise 失败: %v", err)
	}
	r2, err := sel.Select(context.Background(), Request{
		Snapshot: snap, KindFilter: []string{"suite"},
		Query: recall.Query{SubjectID: "user-1", Purpose: "general", Text: "通勤裙库存", Tags: tags},
	})
	if err != nil || r2.Outcome != OutcomeSelected || r2.Selected.EntryID != EntryPresalesSuite || gen.calls.Load() != 0 {
		t.Fatalf("人工纠错重查应直接选定售前套件且零模型调用: %+v err=%v", r2, err)
	}
}

func TestInvalidDecisionModelOutputsTimeoutAbstainAndPostRevoke(t *testing.T) {
	snap := DualSceneSnapshot("snap-bad", baseRevision(), dualGrant("A"))
	ambigReq := Request{
		RequestID:  "ambig-inventory",
		Snapshot:   snap,
		KindFilter: []string{"suite"},
		// 同时命中 coding 与 presales 两个套件的 "库存"，BM25 分数接近产生歧义，进入第 5 级。
		Query: recall.Query{SubjectID: "user-1", Purpose: "general", Text: "库存"},
	}

	badOutputs := []struct {
		name string
		fn   func(context.Context, decision.Input) (decision.Result, error)
		want ProposalStatus
	}{
		{
			name: "返回候选外未知键",
			fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				return decision.Result{
					Provider: "valen", Model: valenModelID,
					Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
						"suite:unknown/evil": 0.9, EntryCodingSuite: 0.05, AbstainKey: 0.05,
					}}},
				}, nil
			},
			want: ProposalQuarantined,
		},
		{
			name: "分布未归一化",
			fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				return decision.Result{
					Provider: "valen", Model: valenModelID,
					Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
						EntryCodingSuite: 0.9, EntryPresalesSuite: 0.9, AbstainKey: 0.1,
					}}},
				}, nil
			},
			want: ProposalQuarantined,
		},
		{
			name: "含NaN非法值",
			fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				return decision.Result{
					Provider: "valen", Model: valenModelID,
					Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
						EntryCodingSuite: math.NaN(), EntryPresalesSuite: 0.5, AbstainKey: 0.5,
					}}},
				}, nil
			},
			want: ProposalQuarantined,
		},
		{
			name: "模型超时",
			fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				return decision.Result{}, context.DeadlineExceeded
			},
			want: ProposalRejected,
		},
		{
			name: "模型主动弃选",
			fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				return decision.Result{
					Provider: "valen", Model: valenModelID,
					Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
						EntryCodingSuite: 0.20, EntryPresalesSuite: 0.25, AbstainKey: 0.55,
					}}},
				}, nil
			},
			want: ProposalRejected,
		},
		{
			name: "分布接近平局不强选",
			fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				return decision.Result{
					Provider: "valen", Model: valenModelID,
					Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
						EntryCodingSuite: 0.48, EntryPresalesSuite: 0.44, AbstainKey: 0.08,
					}}},
				}, nil
			},
			want: ProposalRejected,
		},
	}

	for _, tc := range badOutputs {
		t.Run(tc.name, func(t *testing.T) {
			sel, _, err := NewDualSceneSelector(recall.Options{}, Options{General: &stubProposer{fn: tc.fn}})
			if err != nil {
				t.Fatalf("构造失败: %v", err)
			}
			res, err := sel.Select(context.Background(), ambigReq)
			if err != nil {
				t.Fatalf("预期转人工选择而不是硬失败: %v", err)
			}
			if res.Outcome != OutcomeManualChoice || res.Selected != nil {
				t.Fatalf("异常/弃选时绝不能强选: %+v", res)
			}
			if len(res.Proposals) != 1 || res.Proposals[0].Status != tc.want {
				t.Fatalf("提案状态期望 %s，实际 %+v", tc.want, res.Proposals)
			}
		})
	}

	t.Run("推理期间撤权拒绝定案且可人工接管验证授权", func(t *testing.T) {
		var revoked atomic.Bool
		gen := &stubProposer{fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
			// 模拟推理期间后台撤销授权
			revoked.Store(true)
			return decision.Result{
				Provider: "valen", Model: valenModelID,
				Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
					EntryCodingSuite: 0.85, EntryPresalesSuite: 0.10, AbstainKey: 0.05,
				}}},
			}, nil
		}}
		sel, _, err := NewDualSceneSelector(recall.Options{}, Options{
			General: gen,
			CheckRevision: func(ctx context.Context, expected recall.SnapshotRevision) (recall.SnapshotRevision, error) {
				if revoked.Load() {
					return recall.SnapshotRevision{}, recall.ErrAccessDenied
				}
				return expected, nil
			},
		})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		res, err := sel.Select(context.Background(), ambigReq)
		if !errors.Is(err, recall.ErrAccessDenied) || res.Outcome != OutcomeDenied || res.Selected != nil {
			t.Fatalf("推理期间撤权必须拒绝定案: outcome=%s err=%v", res.Outcome, err)
		}

		// 正常场景下人工弃用模型提案并纠正为授权内另一入口；试图纠到越权入口必须拒绝。
		revoked.Store(false)
		selNormal, _, _ := NewDualSceneSelector(recall.Options{}, Options{
			General: &stubProposer{fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				return decision.Result{
					Provider: "valen", Model: valenModelID,
					Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
						EntryCodingSuite: 0.80, EntryPresalesSuite: 0.12, AbstainKey: 0.08,
					}}},
				}, nil
			}},
		})
		picked, err := selNormal.Select(context.Background(), ambigReq)
		if err != nil || picked.Outcome != OutcomeSelected || picked.Selected.EntryID != EntryCodingSuite {
			t.Fatalf("基线选择失败: %+v err=%v", picked, err)
		}
		overridden, err := selNormal.ApplyManualOverride(context.Background(), picked, snap, ambigReq.Query, EntryPresalesSuite, "reviewer-1", "实际需要售前推荐")
		if err != nil || overridden.Selected.EntryID != EntryPresalesSuite || overridden.ManualOverride == nil || overridden.ManualOverride.DiscardedProposal == nil {
			t.Fatalf("人工纠正失败: %+v err=%v", overridden, err)
		}
		if _, err := selNormal.ApplyManualOverride(context.Background(), picked, snap, ambigReq.Query, EntryPresalesEvidenceB, "reviewer-1", "越权改选B店"); !errors.Is(err, ErrManualOverrideInvalid) {
			t.Fatalf("越权人工纠正应返回 ErrManualOverrideInvalid，实际 %v", err)
		}
	})
}

func TestReverseBackfillArrivalOrderDeterministic(t *testing.T) {
	run := func(semDelay, bmDelay time.Duration) SelectionResult {
		sel, _, err := NewDualSceneSelector(
			recall.Options{
				Semantic: func(ctx context.Context, snap recall.Snapshot, q, ins string, limit int) (recall.SemanticResponse, error) {
					time.Sleep(semDelay)
					return recall.SemanticResponse{
						ModelID: "general-q8-v1", ModelKind: recall.SemanticModelGeneral,
						Hits: []recall.SemanticHit{{EntryID: EntryPresalesSuite, Score: 0.88}, {EntryID: EntryCodingSuite, Score: 0.80}},
					}, nil
				},
				BM25Runner: func(ctx context.Context, snap recall.Snapshot, q string, limit int) ([]recall.BM25Hit, error) {
					time.Sleep(bmDelay)
					return recall.SearchBM25(ctx, snap, q, limit)
				},
			},
			Options{
				General: &stubProposer{fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
					return decision.Result{
						Provider: "valen", Model: valenModelID,
						Answers: map[string]decision.Answer{"select_entry": {Distribution: map[string]float64{
							EntryCodingSuite: 0.75, EntryPresalesSuite: 0.15, AbstainKey: 0.10,
						}}},
					}, nil
				}},
			},
		)
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		snap := DualSceneSnapshot("snap-order", baseRevision(), dualGrant("A"))
		res, err := sel.Select(context.Background(), Request{
			Snapshot: snap, KindFilter: []string{"suite"},
			Query: recall.Query{SubjectID: "user-1", Purpose: "general", Text: "库存"},
		})
		if err != nil {
			t.Fatalf("Select 失败: %v", err)
		}
		return res
	}

	rFastSem := run(2*time.Millisecond, 25*time.Millisecond)
	rFastBM := run(25*time.Millisecond, 2*time.Millisecond)
	if rFastSem.Outcome != rFastBM.Outcome || rFastSem.Selected.EntryID != rFastBM.Selected.EntryID {
		t.Fatalf("反序返回改变了选用结果: %+v vs %+v", rFastSem.Selected, rFastBM.Selected)
	}
	if !slices.Equal(candidateIDs(rFastSem.Candidates), candidateIDs(rFastBM.Candidates)) {
		t.Fatalf("反序返回改变了候选顺序: %v vs %v", candidateIDs(rFastSem.Candidates), candidateIDs(rFastBM.Candidates))
	}
}

func TestListModeDoesNotCallDecisionModel(t *testing.T) {
	gen := &stubProposer{}
	extra := recall.Entry{
		ID: "doc:teda/customer-service/commute-pairing", Kind: "doc", Revision: "1", Title: "通勤搭配指南",
		Keywords: []string{"通勤裙", "通勤", "搭配", "推荐资料"}, Text: "通勤裙搭配浅色衬衫与外套参考资料",
		Scope: map[string]string{"store": "A"}, AllowedPurposes: []string{"presales", "general"}, Status: recall.EntryActive,
	}
	sel, tax, err := NewDualSceneSelector(
		recall.Options{
			Semantic: func(ctx context.Context, snap recall.Snapshot, q, ins string, limit int) (recall.SemanticResponse, error) {
				return recall.SemanticResponse{
					ModelID: "general-q8-v1", ModelKind: recall.SemanticModelGeneral,
					Hits: []recall.SemanticHit{{EntryID: extra.ID, Score: 0.86}},
				}, nil
			},
		},
		Options{General: gen},
	)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	snap := DualSceneSnapshot("snap-docs", baseRevision(), dualGrant("A"), extra)
	// 查询细类 dress（连衣裙），通过由细到粗命中上级通则 womenswear（A 店女装通用选款原则）。
	tags := mustTags(t, tax, "g-doc",
		recall.TagInput{Dimension: "deliverable", Values: []string{"reference_doc"}},
		recall.TagInput{Dimension: "domain_object", Values: []string{"dress"}},
	)
	res, err := sel.Select(context.Background(), Request{
		Mode:       ModeList,
		Snapshot:   snap,
		KindFilter: []string{"doc"},
		Query:      recall.Query{SubjectID: "user-1", Purpose: "presales", Scope: map[string]string{"store": "A"}, Text: "通勤裙 推荐资料", Tags: tags},
	})
	if err != nil {
		t.Fatalf("列表模式失败: %v", err)
	}
	if res.Outcome != OutcomeListCandidates || len(res.Candidates) != 2 || gen.calls.Load() != 0 {
		t.Fatalf("期望返回 2 条资料候选且 0 模型调用: %+v", res)
	}
	// 验证重合项保留多路来源
	var foundOverlap bool
	for _, c := range res.Candidates {
		if c.EntryID == extra.ID && len(c.Sources) == 2 {
			foundOverlap = true
		}
	}
	if !foundOverlap {
		t.Fatalf("期望补查重合项 %s 保留 Q8 与 BM25 两份来源: %+v", extra.ID, res.Candidates)
	}
}

func TestSuggestTagsAndScore(t *testing.T) {
	t.Run("打标建议跳过已确认维度，仅校验词表内节点，全确定时零调用", func(t *testing.T) {
		gen := &stubProposer{fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
			if _, has := in.Questions["deliverable"]; has {
				t.Fatalf("已有事实的 deliverable 不应发给模型")
			}
			if _, has := in.Questions["budget"]; has {
				t.Fatalf("标量维度 budget 不应发给模型")
			}
			return decision.Result{
				Provider: "valen", Model: valenModelID,
				Answers: map[string]decision.Answer{
					"intent": {Distribution: map[string]float64{"modify_code": 0.82, "pick_style": 0.10, UnknownTagKey: 0.08}},
					"stage":  {Distribution: map[string]float64{"presales": 0.30, "aftersales": 0.25, UnknownTagKey: 0.45}},
				},
			}, nil
		}}
		sel, tax, err := NewDualSceneSelector(recall.Options{}, Options{General: gen})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		existing := mustTags(t, tax, "g-tag", recall.TagInput{Dimension: "deliverable", Values: []string{"code_patch"}})

		out, err := sel.SuggestTags(context.Background(), TagSuggestionRequest{
			RequestID:  "tag-1",
			State:      "库存不足 5 时返回 low，只改 stock.js，给我补丁。",
			Existing:   existing,
			ApplyToSet: true,
			Dimensions: []TagDimensionSpec{
				{Dimension: "deliverable", CandidateIDs: []string{"code_patch", "reviewable_reply"}},
				{Dimension: "budget", CandidateIDs: []string{"300"}},
				{Dimension: "intent", CandidateIDs: []string{"modify_code", "pick_style", "nonexistent_val"}},
				{Dimension: "stage", CandidateIDs: []string{"presales", "aftersales"}},
			},
		})
		if err != nil {
			t.Fatalf("SuggestTags 失败: %v", err)
		}
		if out.Calls != 1 || out.SkippedDims["deliverable"] == "" || out.SkippedDims["budget"] == "" {
			t.Fatalf("跳过逻辑不符合预期: %+v", out)
		}
		if eff, ok := existing.Effective("intent"); !ok || eff.Origin != recall.OriginInferred || !slices.Equal(eff.Values, []string{"modify_code"}) {
			t.Fatalf("建议应落入 inferred 层: %+v", eff)
		}
		if eff, ok := existing.Effective("stage"); !ok || !eff.Unknown {
			t.Fatalf("无法判定的维度应保留 unknown: %+v", eff)
		}
		// 若仅请求已确认维度，调用数必须为 0。
		outZero, err := sel.SuggestTags(context.Background(), TagSuggestionRequest{
			State:      "已确定",
			Existing:   existing,
			Dimensions: []TagDimensionSpec{{Dimension: "deliverable", CandidateIDs: []string{"code_patch"}}},
		})
		if err != nil || outZero.Calls != 0 {
			t.Fatalf("已确定维度应零调用: %+v err=%v", outZero, err)
		}
	})

	t.Run("有序评分校验量表分布并与人评分开存放", func(t *testing.T) {
		gen := &stubProposer{fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
			return decision.Result{
				Provider: "valen", Model: valenModelID,
				Answers: map[string]decision.Answer{
					"relevance": {Distribution: map[string]float64{"0": 0.10, "1": 0.25, "2": 0.65}},
				},
			}, nil
		}}
		sel, _, err := NewDualSceneSelector(recall.Options{}, Options{General: gen})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		sc, err := sel.Score(context.Background(), ScoreRequest{
			RequestID: "score-1",
			State:     "给顾客推荐两条有库存的通勤裙并起草待审回复。",
			Criteria: []ScoreCriterion{{
				ID:           "relevance",
				Instructions: "评价该请求与女装售前推荐的相关度",
				Levels:       []string{"无关", "有些相关", "直接相关"},
			}},
		})
		if err != nil {
			t.Fatalf("Score 失败: %v", err)
		}
		rec := sc.ModelScores["relevance"]
		if rec.TopLevelIndex != 2 || rec.TopLevelLabel != "直接相关" || rec.Proposal.Confidence != nil || sc.HumanReview != nil {
			t.Fatalf("评分结果不符合契约: %+v", sc)
		}
		sc.HumanReview = &HumanReview{Reviewer: "qa-1", LevelIndex: map[string]int{"relevance": 2}, ReviewedAt: time.Now()}
		if sc.HumanReview.LevelIndex["relevance"] != 2 || sc.ModelScores["relevance"].Proposal.CalibrationStatus != "uncalibrated" {
			t.Fatalf("模型评分与人评分离校验失败: %+v", sc)
		}
	})

	t.Run("缺模型或非法评分分布显式拒绝", func(t *testing.T) {
		selNoModel, tax, err := NewDualSceneSelector(recall.Options{}, Options{})
		if err != nil {
			t.Fatalf("构造失败: %v", err)
		}
		if _, err := selNoModel.SuggestTags(context.Background(), TagSuggestionRequest{
			State:      "需要建议",
			Existing:   mustTags(t, tax, "g-nomodel"),
			Dimensions: []TagDimensionSpec{{Dimension: "intent", CandidateIDs: []string{"modify_code", "pick_style"}}},
		}); !errors.Is(err, ErrModelMissing) {
			t.Fatalf("缺模型打标建议应返回 ErrModelMissing，实际 %v", err)
		}

		selBadScore, _, _ := NewDualSceneSelector(recall.Options{}, Options{
			General: &stubProposer{fn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
				return decision.Result{
					Provider: "valen", Model: valenModelID,
					Answers: map[string]decision.Answer{"r": {Distribution: map[string]float64{"0": 0.9, "1": 0.9}}},
				}, nil
			}},
		})
		if _, err := selBadScore.Score(context.Background(), ScoreRequest{
			State:    "测试非法评分",
			Criteria: []ScoreCriterion{{ID: "r", Instructions: "评分", Levels: []string{"低", "高"}}},
		}); !errors.Is(err, ErrModelMissing) {
			t.Fatalf("非法评分分布应拒绝并返回 ErrModelMissing，实际 %v", err)
		}
	})
}

func TestGeneralValenCannotSupplyIndustryEvidence(t *testing.T) {
	const valen = "Valen-Team/Valen-Decision-1.5-0.8B@dc9d3924ae3f129264b89ee6ce18ec30c8defb73"
	for _, tt := range []struct {
		name, declaredModel string
		calls               int32
	}{
		{"declared general model", valen, 0},
		{"general result from industry adapter", "industry/apparel-v1", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proposer := &stubProposer{fn: func(context.Context, decision.Input) (decision.Result, error) {
				return decision.Result{
					Provider: "valen", Model: valen,
					Answers: map[string]decision.Answer{
						"select_entry": {Distribution: map[string]float64{
							EntryPresalesSuite: .90, EntryCodingSuite: .05, AbstainKey: .05,
						}},
					},
				}, nil
			}}
			selector, _, err := NewDualSceneSelector(recall.Options{}, Options{
				Industry: &IndustryModel{Installed: true, ModelID: tt.declaredModel, Industry: "apparel", Revision: "r1", Proposer: proposer},
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := selector.Select(t.Context(), Request{
				Snapshot: DualSceneSnapshot("snap-valen", baseRevision(), dualGrant("A")), KindFilter: []string{"suite"},
				RequireIndustry: "apparel",
				Query:           recall.Query{SubjectID: "user-1", Purpose: "general", Text: "stock.js 代码改动 reviewable_patch"},
			})
			if err != nil || result.Outcome != OutcomeSelected || result.DecidedTier != TierBM25 ||
				result.Selected == nil || result.Selected.EntryID != EntryCodingSuite || proposer.calls.Load() != tt.calls {
				t.Fatalf("result = %+v, calls = %d, err = %v", result, proposer.calls.Load(), err)
			}
			if tt.calls != 0 && (len(result.Proposals) != 1 || result.Proposals[0].Status != ProposalQuarantined ||
				result.Proposals[0].ModelID != valen) {
				t.Fatalf("industry result was not quarantined: %+v", result.Proposals)
			}
		})
	}
}
