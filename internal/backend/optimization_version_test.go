package backend

import (
	"testing"

	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

func TestOptimizationVersionWithoutPinHasNoReleaseChange(t *testing.T) {
	svc := &Service{}
	if got := svc.optimizationVersion(t.Context(), resource.SuiteTarget{}); got.Status != uiprotocol.OptimizationBaselineUnpinned ||
		got.Baseline != nil || got.CurrentBinding != nil {
		t.Fatalf("unpinned optimization gained version evidence: %+v", got)
	}
}
