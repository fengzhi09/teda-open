package roleprompt

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateAxisProfile(t *testing.T) {
	for _, w := range AxisWeightTiers {
		if err := ValidateAxisProfile([]AxisWeight{{Axis: AxisTruth, Weight: w}}); err != nil {
			t.Fatalf("单轴档位 %v 应合法: %v", w, err)
		}
	}
	nonNormalized := []AxisWeight{
		{Axis: AxisTruth, Weight: 1.0},
		{Axis: AxisMomentum, Weight: 1.0},
		{Axis: AxisEarlyRisk, Weight: 0.8},
	}
	if err := ValidateAxisProfile(nonNormalized); err != nil {
		t.Fatalf("非归一化总和 2.8 应被允许: %v", err)
	}
	lowSum := []AxisWeight{{Axis: AxisMinimalFootprint, Weight: 0.2}, {Axis: AxisCausalClarity, Weight: 0.2}}
	if err := ValidateAxisProfile(lowSum); err != nil {
		t.Fatalf("两根低权重轴总和 0.4 应被允许: %v", err)
	}

	bad := map[string][]AxisWeight{
		"空组合":    nil,
		"四根轴":    {{Axis: AxisTruth, Weight: 0.4}, {Axis: AxisMomentum, Weight: 0.4}, {Axis: AxisEarlyRisk, Weight: 0.4}, {Axis: AxisMinimalFootprint, Weight: 0.4}},
		"重复轴":    {{Axis: AxisTruth, Weight: 0.2}, {Axis: AxisTruth, Weight: 0.8}},
		"未知轴":    {{Axis: ValueAxis("求真"), Weight: 0.6}},
		"空轴名":    {{Axis: "", Weight: 0.6}},
		"零权重":    {{Axis: AxisTruth, Weight: 0}},
		"档间值0.5": {{Axis: AxisTruth, Weight: 0.5}},
		"微小偏差":   {{Axis: AxisTruth, Weight: 0.2001}},
		"超上限":    {{Axis: AxisTruth, Weight: 1.2}},
		"负权重":    {{Axis: AxisTruth, Weight: -0.2}},
		"NaN":    {{Axis: AxisTruth, Weight: math.NaN()}},
		"Inf":    {{Axis: AxisMomentum, Weight: math.Inf(1)}},
	}
	for name, sel := range bad {
		if err := ValidateAxisProfile(sel); err == nil {
			t.Errorf("%s 应被拒绝", name)
		}
	}
}

func TestDefaultRoleAxisProfiles(t *testing.T) {
	profiles := DefaultRoleAxisProfiles()
	seen := map[string]bool{}
	for _, p := range profiles {
		if err := ValidateAxisProfile(p.Selections); err != nil {
			t.Fatalf("%s/%s 默认组合非法: %v", p.Role, p.Scenario, err)
		}
		key := p.Role + "/" + p.Scenario
		if seen[key] {
			t.Fatalf("默认组合键重复: %s", key)
		}
		seen[key] = true
	}
	for _, want := range []string{
		"presales-language/normal", "presales-language/emotional-friction",
		"coding-execute/prototype", "coding-execute/core-change",
		"l3-adviser/default", "l4-route/default",
	} {
		if !seen[want] {
			t.Errorf("缺少关键默认组合 %s", want)
		}
	}

	profiles[0].Selections[0].Weight = 0.2
	for _, p := range DefaultRoleAxisProfiles() {
		if p.Selections[0].Weight == 0.2 && p.Role == "presales-language" && p.Scenario == "normal" {
			t.Fatal("默认组合返回值应相互隔离，不被外部修改污染")
		}
	}
}

func TestUpgradedRuntimePromptsPassValidate(t *testing.T) {
	dir := filepath.Join("..", "..", "runtime", "prompts")
	roles := []string{
		"presales-language", "coding-plan", "coding-execute", "l3-adviser", "l2-summary",
		"l4-route", "action-offer", "adviser", "diagnostic", "l5",
	}
	markers := []string{
		"## 5W3H", "- **Why**", "- **Who**", "- **Where**", "- **What**",
		"- **When**", "- **How**", "- **How much**", "- **How to Measure**",
	}
	for _, role := range roles {
		raw, err := os.ReadFile(filepath.Join(dir, role+".md"))
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", role, err)
		}
		text := string(raw)
		if err := Validate(text); err != nil {
			t.Errorf("%s 未通过 Validate: %v", role, err)
		}
		for _, m := range markers {
			if !strings.Contains(text, m) {
				t.Errorf("%s 缺少结构标记 %q", role, m)
			}
		}
	}
}
