package backend

import (
	"context"
	"testing"

	"teda/internal/builtins"
	"teda/internal/selection"
	"teda/internal/uiprotocol"
)

func TestCodingMeasurementSelectsOnlyAuthorizedIndependentStep(t *testing.T) {
	ctx := context.Background()
	env := newPreviewCodingEnv(t)
	b := env.start(t, env.rtDir)
	svc := b.svc
	defer setTestSuiteStepHook(nil)

	var picked []selection.StagedResult
	setTestSuiteStepHook(&suiteStepHook{onResult: func(suiteID, stepID string, result selection.StagedResult, err error) {
		if suiteID != codingSuiteID || stepID != selection.EntryCodingVerifyDAG || err != nil {
			t.Fatalf("unexpected measurement selection: %s %s %v", suiteID, stepID, err)
		}
		picked = append(picked, result)
	}})
	for _, method := range []string{selection.MeasurementStructuredResult, selection.MeasurementProcessExitStatus} {
		if prob := svc.verifyCodingMeasurementStep(ctx, method); prob != nil {
			t.Fatalf("%s: %+v", method, prob)
		}
	}
	if len(picked) != 2 {
		t.Fatalf("两种已登记方式均须走授权选择器: %+v", picked)
	}
	for _, result := range picked {
		if result.Step == nil || result.Step.Selected == nil ||
			result.Step.Selected.EntryID != selection.EntryCodingVerifyDAG ||
			result.Step.DecidedTier != selection.TierDimension ||
			result.Step.SnapshotRevision.TaxonomyRevision != selection.DualSceneTaxonomyRevision {
			t.Fatalf("独立步骤必须按新词表维度召回并定案: %+v", result)
		}
	}
	if prob := svc.verifyCodingMeasurementStep(ctx, "candidate_self_test"); prob == nil || prob.Code != uiprotocol.CodeInvalidState {
		t.Fatalf("执行者自测不能冒充独立方法: %+v", prob)
	}
	setSuiteEnabled(t, ctx, svc, builtins.PackageCodingID, false)
	if prob := svc.verifyCodingMeasurementStep(ctx, selection.MeasurementStructuredResult); prob == nil || prob.Code != uiprotocol.CodeAccessDenied {
		t.Fatalf("关闭套件后不能凭标签恢复访问: %+v", prob)
	}
	if len(picked) != 2 {
		t.Fatalf("越权路径不应发生有效选用: %d", len(picked))
	}
}
