package selection

import (
	"context"
	"errors"
	"strings"
	"testing"

	"teda/internal/recall"
)

// looseStep 是不归属任何套件的合成步骤入口，用于验证第二阶段的归属复核。
var looseStep = recall.Entry{
	ID: "step:teda/loose", Kind: "step", Revision: "1", Title: "无归属的散装澄清步骤", Status: recall.EntryActive,
	Rules: []recall.ApplicabilityRule{{
		ID:         "rule-loose-clarify",
		Conditions: map[string]recall.DimensionCondition{"stage": {Values: []string{"presales_clarify"}}},
	}},
}

func codingCapability(t *testing.T, tax *recall.Taxonomy, snap recall.Snapshot) Request {
	t.Helper()
	return Request{
		Snapshot:   snap,
		KindFilter: []string{SuiteKind},
		Query: recall.Query{
			SubjectID: "user-1", Purpose: "general", Text: "只改 stock.js",
			Tags: mustTags(t, tax, "staged-cap",
				recall.TagInput{Dimension: "deliverable", Values: []string{"code_patch"}},
				recall.TagInput{Dimension: "intent", Values: []string{"modify_code"}},
			),
		},
	}
}

func stepQuery(t *testing.T, tax *recall.Taxonomy, stage string, scope map[string]string) recall.Query {
	t.Helper()
	return recall.Query{
		SubjectID: "user-1",
		Purpose:   "general",
		Scope:     scope,
		Tags:      mustTags(t, tax, "staged-step-"+stage, recall.TagInput{Dimension: "stage", Values: []string{stage}}),
	}
}

func newStagedSelector(t *testing.T) (*Selector, *recall.Taxonomy, *stubProposer, *stubProposer) {
	t.Helper()
	gen, ind := &stubProposer{}, &stubProposer{}
	sel, tax, err := NewDualSceneSelector(recall.Options{}, Options{
		Industry: &IndustryModel{Installed: true, ModelID: "industry/apparel-v1", Industry: "apparel", Revision: "r1", Synthetic: true, Proposer: ind},
		General:  gen,
	})
	if err != nil {
		t.Fatalf("NewDualSceneSelector 失败: %v", err)
	}
	return sel, tax, gen, ind
}

// 分步选用回归：第二阶段必须锁定第一阶段定案的套件与快照修订，冲突时失败而不是改写调用方意向。
func TestSelectStagedLocksCapabilityAndRevision(t *testing.T) {
	sel, tax, gen, ind := newStagedSelector(t)
	snap := DualSceneSnapshot("snap-staged", baseRevision(), dualGrant("A"), looseStep)

	t.Run("预置冲突套件作用域时失败且不改写调用方意向", func(t *testing.T) {
		stepScope := map[string]string{"suite": EntryPresalesSuite}
		st, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: codingCapability(t, tax, snap),
			Step:       Request{RequestID: "req-step", KindFilter: []string{"step"}, Query: stepQuery(t, tax, "presales_clarify", stepScope)},
		})
		if !errors.Is(err, ErrStagedConflict) || !errors.Is(err, recall.ErrAccessDenied) {
			t.Fatalf("期望分步冲突且按权限拒绝，实际 %v", err)
		}
		if st.Capability.Selected == nil || st.Capability.Selected.EntryID != EntryCodingSuite {
			t.Fatalf("能力阶段应先定案编码套件: %+v", st.Capability)
		}
		step := st.Step
		if step == nil || step.Outcome != OutcomeDenied || step.DecidedBy != "staged_conflict" || step.Selected != nil {
			t.Fatalf("冲突的步骤阶段应被阻断: %+v", step)
		}
		if !strings.Contains(step.Summary, EntryPresalesSuite) || !strings.Contains(step.Summary, EntryCodingSuite) {
			t.Fatalf("冲突摘要应同时说明预置作用域与锁定能力: %s", step.Summary)
		}
		if len(step.Trace) != 1 || step.Trace[0].Action != "blocked" || step.Trace[0].Reason != step.Summary {
			t.Fatalf("冲突应留下阻断追溯: %+v", step.Trace)
		}
		if stepScope["suite"] != EntryPresalesSuite || len(stepScope) != 1 {
			t.Fatalf("不得改写调用方传入的作用域: %v", stepScope)
		}
		if step.Stats.RecallCalls != 0 || gen.calls.Load() != 0 || ind.calls.Load() != 0 {
			t.Fatalf("冲突应在任何召回或模型调用之前阻断: %+v gen=%d ind=%d", step.Stats, gen.calls.Load(), ind.calls.Load())
		}
	})

	t.Run("固定能力后预置冲突作用域同样失败", func(t *testing.T) {
		capability := Request{
			Snapshot:     snap,
			KindFilter:   []string{SuiteKind},
			FixedEntryID: EntryCodingSuite,
			Query:        recall.Query{SubjectID: "user-1", Purpose: "general", Scope: map[string]string{"store": "A"}},
		}
		st, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: capability,
			Step:       Request{KindFilter: []string{"step"}, Query: stepQuery(t, tax, "presales_clarify", map[string]string{"suite": EntryPresalesSuite})},
		})
		if !errors.Is(err, ErrStagedConflict) || st.Step == nil || st.Step.Selected != nil {
			t.Fatalf("固定能力后冲突作用域应失败: %+v err=%v", st.Step, err)
		}
		if st.Capability.DecidedBy != "fixed_step" {
			t.Fatalf("前置条件不成立，能力阶段应由固定入口定案: %+v", st.Capability)
		}
	})

	t.Run("预置同套件作用域或未预置时正常定案", func(t *testing.T) {
		for name, scope := range map[string]map[string]string{
			"同套件": {"suite": EntryCodingSuite},
			"未预置": nil,
		} {
			st, err := sel.SelectStaged(context.Background(), StagedRequest{
				Capability: codingCapability(t, tax, snap),
				Step:       Request{KindFilter: []string{"step"}, Query: stepQuery(t, tax, "coding_execute", scope)},
			})
			if err != nil || st.Step == nil || st.Step.Selected == nil {
				t.Fatalf("%s：两阶段应定案: %+v err=%v", name, st, err)
			}
			if st.Step.Selected.EntryID != EntryCodingExecuteDAG {
				t.Fatalf("%s：步骤应落在编码套件内，实际 %s", name, st.Step.Selected.EntryID)
			}
			lock := st.Step.Trace[0]
			if lock.Source != "staged_lock" || lock.Action != "narrowed" {
				t.Fatalf("%s：应记录能力锁定追溯: %+v", name, st.Step.Trace)
			}
			if !strings.Contains(st.Summary, "两阶段选用完成") {
				t.Fatalf("%s：摘要异常: %s", name, st.Summary)
			}
		}
	})

	t.Run("步骤阶段沿用能力阶段的用途与主体", func(t *testing.T) {
		capability := codingCapability(t, tax, snap)
		capability.Query.Purpose, capability.Query.SubjectID = "coding", "user-1"
		st, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: capability,
			Step:       Request{KindFilter: []string{"step"}, Query: stepQuery(t, tax, "coding_execute", nil)},
		})
		if err != nil || st.Step == nil || st.Step.Selected == nil {
			t.Fatalf("两阶段应定案: %+v err=%v", st, err)
		}
	})

	t.Run("步骤阶段快照修订与能力阶段不一致时拒绝", func(t *testing.T) {
		rev := baseRevision()
		rev.CatalogRevision = "cat-v2"
		staleSnap := DualSceneSnapshot("snap-staged-stale", rev, dualGrant("A"))
		st, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: codingCapability(t, tax, snap),
			Step:       Request{Snapshot: staleSnap, KindFilter: []string{"step"}, Query: stepQuery(t, tax, "coding_execute", nil)},
		})
		if !errors.Is(err, ErrStagedConflict) || !errors.Is(err, recall.ErrSnapshotStale) {
			t.Fatalf("修订漂移应按分步冲突且修订过期拒绝，实际 %v", err)
		}
		if st.Step == nil || st.Step.Outcome != OutcomeStale || st.Step.Selected != nil || st.Step.Stats.RecallCalls != 0 {
			t.Fatalf("修订不一致的步骤阶段应被阻断且不召回: %+v", st.Step)
		}
	})

	t.Run("步骤阶段提供同修订快照时可以沿用", func(t *testing.T) {
		sameRevSnap := DualSceneSnapshot("snap-staged-step", baseRevision(), dualGrant("A"), looseStep)
		st, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: codingCapability(t, tax, snap),
			Step:       Request{Snapshot: sameRevSnap, KindFilter: []string{"step"}, Query: stepQuery(t, tax, "coding_execute", nil)},
		})
		if err != nil || st.Step == nil || st.Step.Selected == nil || st.Step.Selected.EntryID != EntryCodingExecuteDAG {
			t.Fatalf("同修订快照应正常定案: %+v err=%v", st.Step, err)
		}
	})
}

// 能力阶段只能定案套件，否则第二阶段没有可锁定的归属。
func TestSelectStagedCapabilityMustBeSuite(t *testing.T) {
	sel, tax, gen, ind := newStagedSelector(t)
	snap := DualSceneSnapshot("snap-staged-suite", baseRevision(), dualGrant("A"))
	cases := []struct {
		name       string
		kindFilter []string
		wantErr    error
	}{
		{"显式限定非套件类型", []string{"step"}, ErrInvalidRequest},
		{"未限定类型但固定到步骤", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := sel.SelectStaged(context.Background(), StagedRequest{
				Capability: Request{
					Snapshot:     snap,
					KindFilter:   tc.kindFilter,
					FixedEntryID: EntryCodingExecuteDAG,
					Query:        recall.Query{SubjectID: "user-1", Purpose: "coding", Scope: map[string]string{"suite": EntryCodingSuite}},
				},
				Step: Request{KindFilter: []string{"step"}, Query: stepQuery(t, tax, "coding_execute", nil)},
			})
			if err == nil {
				t.Fatalf("能力阶段定案非套件入口时必须失败: %+v", st)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("期望 %v，实际 %v", tc.wantErr, err)
			}
			if st.Step != nil {
				t.Fatalf("能力阶段未定案套件时不得进入步骤阶段: %+v", st.Step)
			}
			if gen.calls.Load() != 0 || ind.calls.Load() != 0 {
				t.Fatalf("不得调用模型: gen=%d ind=%d", gen.calls.Load(), ind.calls.Load())
			}
		})
	}

	t.Run("未限定类型时只在套件中选用能力", func(t *testing.T) {
		capability := codingCapability(t, tax, snap)
		capability.KindFilter = nil
		st, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: capability,
			Step:       Request{KindFilter: []string{"step"}, Query: stepQuery(t, tax, "coding_execute", nil)},
		})
		if err != nil || st.Capability.Selected == nil || st.Capability.Selected.Kind != SuiteKind {
			t.Fatalf("能力阶段应定案套件: %+v err=%v", st.Capability, err)
		}
	})
}

// 步骤阶段的手选、固定与召回入口一律复核授权、版本与归属。
func TestSelectStagedStepEntryMustBelongToCapability(t *testing.T) {
	sel, tax, gen, ind := newStagedSelector(t)
	snap := DualSceneSnapshot("snap-staged-owner", baseRevision(), dualGrant("A"), looseStep)
	fixedCapability := func(id string) Request {
		return Request{
			Snapshot:     snap,
			KindFilter:   []string{SuiteKind},
			FixedEntryID: id,
			Query:        recall.Query{SubjectID: "user-1", Purpose: "general", Scope: map[string]string{"store": "A"}},
		}
	}

	t.Run("固定或手选的入口必须归属锁定套件", func(t *testing.T) {
		cases := []struct {
			name    string
			fixed   string
			manual  string
			wantErr error
		}{
			{"固定到无归属入口", looseStep.ID, "", ErrStagedConflict},
			{"手选到无归属入口", "", looseStep.ID, ErrStagedConflict},
			{"固定到其他套件入口", EntryPresalesClarify, "", recall.ErrAccessDenied},
			{"手选到其他套件入口", "", EntryPresalesClarify, recall.ErrAccessDenied},
		}
		for _, tc := range cases {
			st, err := sel.SelectStaged(context.Background(), StagedRequest{
				Capability: fixedCapability(EntryCodingSuite),
				Step: Request{
					KindFilter: []string{"step"}, FixedEntryID: tc.fixed, ManualEntryID: tc.manual,
					Query: recall.Query{SubjectID: "user-1", Purpose: "coding", Scope: map[string]string{"store": "A"}},
				},
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("%s：期望 %v，实际 %v", tc.name, tc.wantErr, err)
			}
			if st.Step == nil || st.Step.Outcome != OutcomeDenied || st.Step.Selected != nil {
				t.Fatalf("%s：步骤阶段应被阻断: %+v", tc.name, st.Step)
			}
		}
	})

	t.Run("越权入口在步骤阶段照旧拒绝且不降级", func(t *testing.T) {
		st, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: fixedCapability(EntryPresalesSuite),
			Step:       Request{KindFilter: []string{"tool"}, FixedEntryID: EntryPresalesEvidenceB, Query: recall.Query{Scope: map[string]string{"store": "A"}}},
		})
		if !errors.Is(err, recall.ErrAccessDenied) || errors.Is(err, ErrStagedConflict) {
			t.Fatalf("越权应由授权复核拒绝，实际 %v", err)
		}
		if st.Step == nil || st.Step.Stats.BlockedUnauthorized != 1 || st.Step.Selected != nil {
			t.Fatalf("越权固定入口应被阻断并计入越权统计: %+v", st.Step)
		}
	})

	t.Run("固定入口归属正确时直接采纳", func(t *testing.T) {
		st, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: fixedCapability(EntryPresalesSuite),
			Step:       Request{KindFilter: []string{"tool"}, FixedEntryID: EntryPresalesEvidenceA, Query: recall.Query{Scope: map[string]string{"store": "A"}}},
		})
		if err != nil || st.Step == nil || st.Step.Selected == nil || st.Step.Selected.EntryID != EntryPresalesEvidenceA {
			t.Fatalf("归属正确的固定入口应定案: %+v err=%v", st.Step, err)
		}
		if st.Step.Selected.Revision != "2" || st.Step.DecidedBy != "fixed_step" {
			t.Fatalf("固定入口应带快照内修订直接采纳: %+v", st.Step)
		}
	})

	t.Run("召回得到的入口同样复核归属", func(t *testing.T) {
		// 无归属步骤能被维度树唯一命中并通过授权复核，仍不得带出已锁定的编码套件。
		res, err := sel.Select(context.Background(), Request{
			Snapshot: snap, KindFilter: []string{"step"},
			Query: stepQuery(t, tax, "presales_clarify", map[string]string{"suite": EntryCodingSuite}),
		})
		if err != nil || res.Selected == nil || res.Selected.EntryID != looseStep.ID {
			t.Fatalf("前置条件不成立，单阶段选用应选中无归属步骤: %+v err=%v", res, err)
		}
		st, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: codingCapability(t, tax, snap),
			Step:       Request{KindFilter: []string{"step"}, Query: stepQuery(t, tax, "presales_clarify", nil)},
		})
		if !errors.Is(err, ErrStagedConflict) || st.Step == nil || st.Step.Selected != nil {
			t.Fatalf("召回得到的无归属入口应被拒绝: %+v err=%v", st.Step, err)
		}
		if st.Step.Stats.RecallCalls != 1 || gen.calls.Load() != 0 || ind.calls.Load() != 0 {
			t.Fatalf("应经一次召回、零模型调用后被归属复核阻断: %+v gen=%d ind=%d", st.Step.Stats, gen.calls.Load(), ind.calls.Load())
		}
	})
}

func assertNoLeak(t *testing.T, err error, res SelectionResult, secrets ...string) {
	t.Helper()
	var parts []string
	if err != nil {
		parts = append(parts, err.Error())
	}
	parts = append(parts, res.Summary, res.ClarifyPrompt)
	for _, tr := range res.Trace {
		parts = append(parts, tr.Reason)
		parts = append(parts, tr.CandidateIDs...)
	}
	joined := strings.Join(parts, "\n")
	for _, s := range secrets {
		if strings.Contains(joined, s) {
			t.Fatalf("响应不得回显越权条目内容 %q:\n%s", s, joined)
		}
	}
}

// 回归：原快照入口 ID 唯一性在显式手选/固定、种类筛选前、缺条件澄清、人工覆盖与 SelectStaged 两端统一生效，
// 同时保持授权错误、过期拒绝原顺序且不回显越权条目内容。
func TestDuplicateEntryIDRejectedAcrossAllPaths(t *testing.T) {
	sel, tax, gen, ind := newStagedSelector(t)
	baseQ := recall.Query{SubjectID: "user-1", Purpose: "general", Scope: map[string]string{"store": "A"}, Text: "重复目录"}

	t.Run("手选与固定路径拒绝同ID重复条目", func(t *testing.T) {
		dupA := recall.Entry{ID: "suite:dup/explicit", Kind: SuiteKind, Revision: "1", Title: "首条修订1", Status: recall.EntryActive}
		dupB := recall.Entry{ID: "suite:dup/explicit", Kind: SuiteKind, Revision: "9", Title: "次条修订9", Status: recall.EntryActive}
		snap := DualSceneSnapshot("snap-dup-exp", baseRevision(), dualGrant("A"), dupA, dupB)

		for name, req := range map[string]Request{
			"固定入口": {Snapshot: snap, FixedEntryID: dupA.ID, Query: baseQ},
			"用户手选": {Snapshot: snap, ManualEntryID: dupA.ID, Query: baseQ},
			"固定他处唯一但快照含他处重复": {Snapshot: snap, FixedEntryID: EntryCodingSuite, Query: baseQ},
		} {
			res, err := sel.Select(context.Background(), req)
			if !errors.Is(err, recall.ErrInvalidQuery) || res.Outcome != OutcomeUnavailable || res.Selected != nil {
				t.Fatalf("%s: 期望 ErrInvalidQuery 且不定案，实际 outcome=%s selected=%+v err=%v", name, res.Outcome, res.Selected, err)
			}
			if res.Stats.RecallCalls != 0 || res.Stats.BlockedUnauthorized != 0 || gen.calls.Load() != 0 || ind.calls.Load() != 0 {
				t.Fatalf("%s: 重复快照不应调用召回/模型或误记越权: %+v", name, res.Stats)
			}
		}
	})

	t.Run("按种类筛选前检出跨类型及滤外重复ID", func(t *testing.T) {
		sameID := "entry:dup/cross-kind"
		dupSuite := recall.Entry{ID: sameID, Kind: SuiteKind, Revision: "1", Title: "同ID套件", Status: recall.EntryActive}
		dupStep := recall.Entry{ID: sameID, Kind: "step", Revision: "2", Title: "同ID步骤", Status: recall.EntryActive}
		stepA := recall.Entry{ID: "step:dup/outside", Kind: "step", Revision: "1", Title: "滤外步骤1", Status: recall.EntryActive}
		stepB := recall.Entry{ID: "step:dup/outside", Kind: "step", Revision: "2", Title: "滤外步骤2", Status: recall.EntryActive}

		for name, snap := range map[string]recall.Snapshot{
			"跨类型同ID":  DualSceneSnapshot("snap-dup-ck", baseRevision(), dualGrant("A"), dupSuite, dupStep),
			"筛选外重复ID": DualSceneSnapshot("snap-dup-out", baseRevision(), dualGrant("A"), stepA, stepB),
		} {
			res, err := sel.Select(context.Background(), Request{
				Snapshot:   snap,
				KindFilter: []string{SuiteKind},
				Query:      baseQ,
			})
			if !errors.Is(err, recall.ErrInvalidQuery) || res.Selected != nil || len(res.Candidates) != 0 {
				t.Fatalf("%s: 期望 ErrInvalidQuery 且无候选，实际 outcome=%s cands=%d err=%v", name, res.Outcome, len(res.Candidates), err)
			}
		}
	})

	t.Run("缺必要条件与人工覆盖同样校验原快照唯一性", func(t *testing.T) {
		dupA := recall.Entry{ID: "doc:dup/extra", Kind: "doc", Revision: "1", Title: "资料1", Status: recall.EntryActive}
		dupB := recall.Entry{ID: "doc:dup/extra", Kind: "doc", Revision: "2", Title: "资料2", Status: recall.EntryActive}
		snap := DualSceneSnapshot("snap-dup-misc", baseRevision(), dualGrant("A"), dupA, dupB)

		res, err := sel.Select(context.Background(), Request{
			Snapshot:        snap,
			MissingRequired: []string{"每件预算"},
			Query:           baseQ,
		})
		if !errors.Is(err, recall.ErrInvalidQuery) || res.Outcome != OutcomeUnavailable {
			t.Fatalf("MissingRequired 遇重复 ID 应返回 ErrInvalidQuery: outcome=%s err=%v", res.Outcome, err)
		}

		_, err = sel.ApplyManualOverride(context.Background(), SelectionResult{Outcome: OutcomeClarify}, snap, baseQ, EntryCodingSuite, "reviewer-1", "手动纠正")
		if !errors.Is(err, ErrManualOverrideInvalid) || !errors.Is(err, recall.ErrInvalidQuery) {
			t.Fatalf("ApplyManualOverride 遇重复 ID 应返回 ErrManualOverrideInvalid+ErrInvalidQuery，实际 %v", err)
		}
	})

	t.Run("SelectStaged 能力阶段与步骤阶段两端均校验原快照唯一性", func(t *testing.T) {
		cleanSnap := DualSceneSnapshot("snap-clean", baseRevision(), dualGrant("A"))
		dupCapA := recall.Entry{ID: "suite:dup/cap", Kind: SuiteKind, Revision: "1", Title: "首条套件", Status: recall.EntryActive}
		dupCapB := recall.Entry{ID: "suite:dup/cap", Kind: SuiteKind, Revision: "7", Title: "次条套件", Status: recall.EntryActive}
		dupCrossA := recall.Entry{ID: "entry:dup/cap-cross", Kind: SuiteKind, Revision: "1", Title: "套件版", Status: recall.EntryActive}
		dupCrossB := recall.Entry{ID: "entry:dup/cap-cross", Kind: "step", Revision: "2", Title: "步骤版", Status: recall.EntryActive}

		capCases := map[string]Request{
			"能力阶段固定重复套件":  {Snapshot: DualSceneSnapshot("snap-cap1", baseRevision(), dualGrant("A"), dupCapA, dupCapB), FixedEntryID: dupCapA.ID, Query: baseQ},
			"能力阶段手选重复套件":  {Snapshot: DualSceneSnapshot("snap-cap2", baseRevision(), dualGrant("A"), dupCapA, dupCapB), ManualEntryID: dupCapA.ID, Query: baseQ},
			"能力阶段召回跨类型重复": codingCapability(t, tax, DualSceneSnapshot("snap-cap3", baseRevision(), dualGrant("A"), dupCrossA, dupCrossB)),
		}
		for name, capReq := range capCases {
			st, err := sel.SelectStaged(context.Background(), StagedRequest{
				Capability: capReq,
				Step:       Request{KindFilter: []string{"step"}, Query: stepQuery(t, tax, "coding_execute", nil)},
			})
			if !errors.Is(err, recall.ErrInvalidQuery) || st.Capability.Selected != nil || st.Step != nil {
				t.Fatalf("%s: 能力阶段重复 ID 必须阻断且不进步骤阶段: cap=%+v step=%+v err=%v", name, st.Capability.Selected, st.Step, err)
			}
		}

		dupStepA := recall.Entry{ID: "step:dup/step", Kind: "step", Revision: "1", Title: "步骤1", Scope: map[string]string{SuiteKind: EntryCodingSuite}, Status: recall.EntryActive}
		dupStepB := recall.Entry{ID: "step:dup/step", Kind: "step", Revision: "9", Title: "步骤9", Scope: map[string]string{SuiteKind: EntryCodingSuite}, Status: recall.EntryActive}
		dupDocA := recall.Entry{ID: "doc:dup/step-out", Kind: "doc", Revision: "1", Title: "滤外资料1", Status: recall.EntryActive}
		dupDocB := recall.Entry{ID: "doc:dup/step-out", Kind: "doc", Revision: "2", Title: "滤外资料2", Status: recall.EntryActive}
		stepDupSameKind := DualSceneSnapshot("snap-step-dup1", baseRevision(), dualGrant("A"), dupStepA, dupStepB)
		stepDupOutsideKind := DualSceneSnapshot("snap-step-dup2", baseRevision(), dualGrant("A"), dupDocA, dupDocB)

		stepCases := map[string]Request{
			"步骤阶段固定重复入口":   {Snapshot: stepDupSameKind, KindFilter: []string{"step"}, FixedEntryID: dupStepA.ID, Query: baseQ},
			"步骤阶段手选重复入口":   {Snapshot: stepDupSameKind, KindFilter: []string{"step"}, ManualEntryID: dupStepA.ID, Query: baseQ},
			"步骤阶段召回滤外重复入口": {Snapshot: stepDupOutsideKind, KindFilter: []string{"step"}, Query: stepQuery(t, tax, "coding_execute", nil)},
		}
		for name, stepReq := range stepCases {
			st, err := sel.SelectStaged(context.Background(), StagedRequest{
				Capability: Request{Snapshot: cleanSnap, FixedEntryID: EntryCodingSuite, Query: baseQ},
				Step:       stepReq,
			})
			if !errors.Is(err, recall.ErrInvalidQuery) || st.Step == nil || st.Step.Selected != nil {
				t.Fatalf("%s: 步骤阶段重复 ID 必须阻断: step=%+v err=%v", name, st.Step, err)
			}
		}
	})

	t.Run("授权错误与过期拒绝按原顺序优先于重复ID", func(t *testing.T) {
		dupA := recall.Entry{ID: "suite:dup/order", Kind: SuiteKind, Revision: "1", Title: "重复1", Status: recall.EntryActive}
		dupB := recall.Entry{ID: "suite:dup/order", Kind: SuiteKind, Revision: "2", Title: "重复2", Status: recall.EntryActive}
		dupSnap := DualSceneSnapshot("snap-dup-ord", baseRevision(), dualGrant("A"), dupA, dupB)

		revokedSnap := dupSnap
		revokedSnap.Grant.Revoked = true
		if res, err := sel.Select(context.Background(), Request{Snapshot: revokedSnap, FixedEntryID: dupA.ID, Query: baseQ}); !errors.Is(err, recall.ErrAccessDenied) || res.Outcome != OutcomeDenied {
			t.Fatalf("显式路径撤权应优先于重复 ID: outcome=%s err=%v", res.Outcome, err)
		}
		if res, err := sel.Select(context.Background(), Request{Snapshot: revokedSnap, KindFilter: []string{SuiteKind}, Query: baseQ}); !errors.Is(err, recall.ErrAccessDenied) || res.Outcome != OutcomeDenied {
			t.Fatalf("召回路径撤权应优先于重复 ID: outcome=%s err=%v", res.Outcome, err)
		}
		if res, err := sel.Select(context.Background(), Request{Snapshot: revokedSnap, MissingRequired: []string{"预算"}, Query: baseQ}); !errors.Is(err, recall.ErrAccessDenied) || res.Outcome != OutcomeDenied {
			t.Fatalf("缺条件路径撤权应优先于重复 ID: outcome=%s err=%v", res.Outcome, err)
		}

		staleTaxSnap := dupSnap
		staleTaxSnap.Revision.TaxonomyRevision = "tax-old"
		if res, err := sel.Select(context.Background(), Request{Snapshot: staleTaxSnap, FixedEntryID: dupA.ID, Query: baseQ}); !errors.Is(err, recall.ErrSnapshotStale) || res.Outcome != OutcomeStale {
			t.Fatalf("显式路径词表过期应优先于重复 ID: outcome=%s err=%v", res.Outcome, err)
		}
		if res, err := sel.Select(context.Background(), Request{Snapshot: staleTaxSnap, KindFilter: []string{SuiteKind}, Query: baseQ}); !errors.Is(err, recall.ErrSnapshotStale) || res.Outcome != OutcomeStale {
			t.Fatalf("召回路径词表过期应优先于重复 ID: outcome=%s err=%v", res.Outcome, err)
		}

		// 实时 CheckRevision 撤权或修订过期在显式与缺条件路径同样优先于重复 ID。
		for name, revErr := range map[string]error{"实时撤权": recall.ErrAccessDenied, "实时过期": recall.ErrSnapshotStale} {
			selLive, _, err := NewDualSceneSelector(recall.Options{}, Options{
				CheckRevision: func(ctx context.Context, expected recall.SnapshotRevision) (recall.SnapshotRevision, error) {
					return recall.SnapshotRevision{}, revErr
				},
			})
			if err != nil {
				t.Fatalf("NewDualSceneSelector: %v", err)
			}
			if _, err := selLive.Select(context.Background(), Request{Snapshot: dupSnap, FixedEntryID: dupA.ID, Query: baseQ}); !errors.Is(err, revErr) {
				t.Fatalf("%s显式路径应优先于重复 ID: 期望 %v，实际 %v", name, revErr, err)
			}
			if _, err := selLive.Select(context.Background(), Request{Snapshot: dupSnap, MissingRequired: []string{"预算"}, Query: baseQ}); !errors.Is(err, revErr) {
				t.Fatalf("%s缺条件路径应优先于重复 ID: 期望 %v，实际 %v", name, revErr, err)
			}
		}

		// SelectStaged 步骤阶段：预置冲突套件与修订漂移均应在重复 ID 之前按原顺序阻断。
		cleanSnap := DualSceneSnapshot("snap-clean-ord", baseRevision(), dualGrant("A"))
		stPreset, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: Request{Snapshot: cleanSnap, FixedEntryID: EntryCodingSuite, Query: baseQ},
			Step: Request{
				Snapshot:   dupSnap,
				KindFilter: []string{"step"},
				Query:      stepQuery(t, tax, "presales_clarify", map[string]string{SuiteKind: EntryPresalesSuite}),
			},
		})
		if !errors.Is(err, ErrStagedConflict) || !errors.Is(err, recall.ErrAccessDenied) || stPreset.Step.Stats.RecallCalls != 0 {
			t.Fatalf("步骤预置冲突应优先于重复 ID: step=%+v err=%v", stPreset.Step, err)
		}

		driftRev := baseRevision()
		driftRev.CatalogRevision = "cat-v2"
		driftDupSnap := DualSceneSnapshot("snap-drift-dup", driftRev, dualGrant("A"), dupA, dupB)
		stDrift, err := sel.SelectStaged(context.Background(), StagedRequest{
			Capability: Request{Snapshot: cleanSnap, FixedEntryID: EntryCodingSuite, Query: baseQ},
			Step:       Request{Snapshot: driftDupSnap, KindFilter: []string{"step"}, Query: stepQuery(t, tax, "coding_execute", nil)},
		})
		if !errors.Is(err, ErrStagedConflict) || !errors.Is(err, recall.ErrSnapshotStale) || stDrift.Step.Stats.RecallCalls != 0 {
			t.Fatalf("步骤修订漂移应优先于重复 ID: step=%+v err=%v", stDrift.Step, err)
		}
	})

	t.Run("越权条目拒绝与越权重复条目均不回显越权内容", func(t *testing.T) {
		secretEntry := recall.Entry{
			ID: "step:opaque/secret-target", Kind: "step", Revision: "3",
			Title: "SECRET_TITLE_DO_NOT_LEAK", Text: "SECRET_BODY_DO_NOT_LEAK",
			Scope:           map[string]string{SuiteKind: EntryPresalesSuite, "store": "STORE_SECRET_Z"},
			AllowedSubjects: []string{"other-owner-only"},
			Status:          recall.EntryActive,
		}
		snapUnique := DualSceneSnapshot("snap-secret-uniq", baseRevision(), dualGrant("A"), secretEntry)

		for name, req := range map[string]Request{
			"手选越权入口": {Snapshot: snapUnique, ManualEntryID: secretEntry.ID, Query: baseQ},
			"固定越权入口": {Snapshot: snapUnique, FixedEntryID: secretEntry.ID, Query: baseQ},
		} {
			res, err := sel.Select(context.Background(), req)
			if !errors.Is(err, recall.ErrAccessDenied) || res.Outcome != OutcomeDenied || res.Selected != nil {
				t.Fatalf("%s: 期望 ErrAccessDenied，实际 outcome=%s err=%v", name, res.Outcome, err)
			}
			assertNoLeak(t, err, res, secretEntry.Title, secretEntry.Text, "STORE_SECRET_Z", "other-owner-only")
		}

		_, err := sel.ApplyManualOverride(context.Background(), SelectionResult{Outcome: OutcomeClarify}, snapUnique, baseQ, secretEntry.ID, "reviewer-1", "越权覆盖")
		if !errors.Is(err, ErrManualOverrideInvalid) || !errors.Is(err, recall.ErrAccessDenied) {
			t.Fatalf("越权人工覆盖应返回 ErrManualOverrideInvalid+ErrAccessDenied，实际 %v", err)
		}
		assertNoLeak(t, err, SelectionResult{}, secretEntry.Title, secretEntry.Text, "STORE_SECRET_Z", "other-owner-only")

		secretDup := secretEntry
		secretDup.Revision = "4"
		snapSecretDup := DualSceneSnapshot("snap-secret-dup", baseRevision(), dualGrant("A"), secretEntry, secretDup)
		resDup, err := sel.Select(context.Background(), Request{Snapshot: snapSecretDup, FixedEntryID: EntryCodingSuite, Query: baseQ})
		if !errors.Is(err, recall.ErrInvalidQuery) || resDup.Selected != nil {
			t.Fatalf("越权重复 ID 快照应拒绝: outcome=%s err=%v", resDup.Outcome, err)
		}
		assertNoLeak(t, err, resDup, secretEntry.ID, secretEntry.Title, secretEntry.Text, "STORE_SECRET_Z", "other-owner-only")
	})
}
