package roleprompt

import (
	"errors"
	"fmt"
)

// ValueAxis 是全局五条正交价值张力轴之一的标识。
type ValueAxis string

const (
	AxisTruth            ValueAxis = "求真严苛"
	AxisMinimalFootprint ValueAxis = "最小代价"
	AxisMomentum         ValueAxis = "果断推进"
	AxisCausalClarity    ValueAxis = "因果透明"
	AxisEarlyRisk        ValueAxis = "风险前置"
)

// ValueAxes 列出全部五条正交价值张力轴。
var ValueAxes = [...]ValueAxis{
	AxisTruth, AxisMinimalFootprint, AxisMomentum, AxisCausalClarity, AxisEarlyRisk,
}

// AxisWeightTiers 是每根轴允许独立选取的五档非归一化权重。
var AxisWeightTiers = [...]float64{0.2, 0.4, 0.6, 0.8, 1.0}

// AxisWeight 表示一根价值轴及其独立权重；权重之和不要求等于 1。
type AxisWeight struct {
	Axis   ValueAxis `json:"axis"`
	Weight float64   `json:"weight"`
}

// RoleAxisProfile 给出某角色在特定场景下的默认价值轴组合。
type RoleAxisProfile struct {
	Role       string       `json:"role"`
	Scenario   string       `json:"scenario"`
	Selections []AxisWeight `json:"selections"`
}

// ValidateAxisProfile 校验 1～3 根互不相同的合法价值轴，且每根轴权重恰好属于五档之一。
// 各轴独立加权，总和允许大于或小于 1，不做归一化。
func ValidateAxisProfile(selections []AxisWeight) error {
	if len(selections) < 1 || len(selections) > 3 {
		return errors.New("roleprompt: 价值轴组合须包含 1 至 3 根轴")
	}
	var seen [len(ValueAxes)]bool
	for _, sel := range selections {
		idx := -1
		for i, axis := range ValueAxes {
			if sel.Axis == axis {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("roleprompt: 未知价值轴 %q", string(sel.Axis))
		}
		if seen[idx] {
			return fmt.Errorf("roleprompt: 价值轴 %q 重复选择", string(sel.Axis))
		}
		seen[idx] = true
		validWeight := false
		for _, tier := range AxisWeightTiers {
			if sel.Weight == tier {
				validWeight = true
				break
			}
		}
		if !validWeight {
			return fmt.Errorf("roleprompt: 价值轴 %q 权重 %v 不在五档允许值内", string(sel.Axis), sel.Weight)
		}
	}
	return nil
}

// DefaultRoleAxisProfiles 返回各核心角色在典型场景下的默认价值轴组合。
// 每次调用都返回独立切片，调用方修改不会污染默认值。
func DefaultRoleAxisProfiles() []RoleAxisProfile {
	return []RoleAxisProfile{
		{Role: "presales-language", Scenario: "normal", Selections: []AxisWeight{
			{Axis: AxisTruth, Weight: 0.8}, {Axis: AxisMinimalFootprint, Weight: 0.6}, {Axis: AxisCausalClarity, Weight: 0.4},
		}},
		{Role: "presales-language", Scenario: "emotional-friction", Selections: []AxisWeight{
			{Axis: AxisEarlyRisk, Weight: 1.0}, {Axis: AxisTruth, Weight: 0.6}, {Axis: AxisMinimalFootprint, Weight: 0.4},
		}},
		{Role: "coding-plan", Scenario: "default", Selections: []AxisWeight{
			{Axis: AxisMinimalFootprint, Weight: 0.8}, {Axis: AxisTruth, Weight: 0.6}, {Axis: AxisCausalClarity, Weight: 0.6},
		}},
		{Role: "coding-execute", Scenario: "prototype", Selections: []AxisWeight{
			{Axis: AxisMomentum, Weight: 1.0}, {Axis: AxisMinimalFootprint, Weight: 0.8}, {Axis: AxisTruth, Weight: 0.4},
		}},
		{Role: "coding-execute", Scenario: "core-change", Selections: []AxisWeight{
			{Axis: AxisTruth, Weight: 0.8}, {Axis: AxisEarlyRisk, Weight: 0.8}, {Axis: AxisMinimalFootprint, Weight: 0.6},
		}},
		{Role: "l3-adviser", Scenario: "default", Selections: []AxisWeight{
			{Axis: AxisTruth, Weight: 0.8}, {Axis: AxisMinimalFootprint, Weight: 0.6}, {Axis: AxisEarlyRisk, Weight: 0.6},
		}},
		{Role: "l2-summary", Scenario: "default", Selections: []AxisWeight{
			{Axis: AxisCausalClarity, Weight: 0.8}, {Axis: AxisTruth, Weight: 0.6}, {Axis: AxisMinimalFootprint, Weight: 0.4},
		}},
		{Role: "l4-route", Scenario: "default", Selections: []AxisWeight{
			{Axis: AxisMomentum, Weight: 0.8}, {Axis: AxisMinimalFootprint, Weight: 0.6}, {Axis: AxisCausalClarity, Weight: 0.6},
		}},
		{Role: "action-offer", Scenario: "default", Selections: []AxisWeight{
			{Axis: AxisEarlyRisk, Weight: 0.8}, {Axis: AxisCausalClarity, Weight: 0.6}, {Axis: AxisMinimalFootprint, Weight: 0.4},
		}},
		{Role: "adviser", Scenario: "default", Selections: []AxisWeight{
			{Axis: AxisMinimalFootprint, Weight: 0.8}, {Axis: AxisMomentum, Weight: 0.6}, {Axis: AxisTruth, Weight: 0.4},
		}},
		{Role: "diagnostic", Scenario: "default", Selections: []AxisWeight{
			{Axis: AxisTruth, Weight: 1.0}, {Axis: AxisCausalClarity, Weight: 0.8}, {Axis: AxisMinimalFootprint, Weight: 0.4},
		}},
		{Role: "l5", Scenario: "default", Selections: []AxisWeight{
			{Axis: AxisTruth, Weight: 0.8}, {Axis: AxisEarlyRisk, Weight: 0.6}, {Axis: AxisCausalClarity, Weight: 0.6},
		}},
	}
}
