package uiprotocol

import (
	"slices"
	"testing"
)

func TestInteractionFunctionsRegisteredAndDistinct(t *testing.T) {
	if len(InteractionFunctions) != 9 {
		t.Fatalf("期望 9 个受控动作函数，实际 %d", len(InteractionFunctions))
	}
	if FuncInteractionPropose == FuncInteractionApprove || FuncInteractionApprove == FuncInteractionReject {
		t.Fatalf("提案、批准与拒绝必须为不同函数")
	}
	for _, fn := range InteractionFunctions {
		if !IsInteractionFunction(fn) {
			t.Fatalf("IsInteractionFunction(%q) 应为 true", fn)
		}
		if !slices.Contains(SupportedFunctions, fn) {
			t.Fatalf("SupportedFunctions 缺少 %q", fn)
		}
		if slices.Contains(UnavailableFunctions, fn) {
			t.Fatalf("UnavailableFunctions 不应包含 %q", fn)
		}
	}
	if IsInteractionFunction(FuncCapabilitiesGet) {
		t.Fatalf("非受控动作函数不应命中 IsInteractionFunction")
	}
}
