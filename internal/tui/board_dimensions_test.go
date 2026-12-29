package tui

import (
	"fmt"
	"strings"

	"teda/internal/uiprotocol"
)

// boardDimFake 在 boardFake 基础上模拟 B06 T30/T32 维度校验、已确认维度读取、
// 非 nil 空对象清空本次查询维度、硬性排除拒绝以及后端生成 SelectionReason。
type boardDimFake struct {
	*boardFake
	suggestCalls []map[string]any
	forceMode    string // "", "clarify", "unavailable"
}

func parseDimMap(raw any) (*uiprotocol.BoardDimensions, bool) {
	if raw == nil {
		return nil, false
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	d := &uiprotocol.BoardDimensions{
		Deliverable:  asString(m["deliverable"]),
		Intent:       asString(m["intent"]),
		Stage:        asString(m["stage"]),
		DomainObject: asString(m["domain_object"]),
	}
	if d.DomainObject == "裙子" {
		d.DomainObject = "skirt"
	}
	return d, true
}

func formatFakeSelectionReason(name, id, rev string, dims *uiprotocol.BoardDimensions) string {
	base := fmt.Sprintf("人工确认选用 %s（%s，修订 %s），来源：用户手选确认", name, id, rev)
	if dims == nil || boardDimsEmpty(*dims) {
		return base + "，已确认维度：无（手选默认/已重置）"
	}
	var parts []string
	if dims.Deliverable != "" {
		parts = append(parts, "deliverable="+dims.Deliverable)
	}
	if dims.Intent != "" {
		parts = append(parts, "intent="+dims.Intent)
	}
	if dims.Stage != "" {
		parts = append(parts, "stage="+dims.Stage)
	}
	if dims.DomainObject != "" {
		parts = append(parts, "domain_object="+dims.DomainObject)
	}
	return base + "，已确认维度：" + strings.Join(parts, "、")
}

func (f *boardDimFake) routes(cf *chatFake) map[string]route {
	r := f.boardFake.routes(cf)
	origGet := r[uiprotocol.FuncBoardGet]
	origApply := r[uiprotocol.FuncBoardApply]

	r[uiprotocol.FuncBoardGet] = func(args map[string]any, base uiprotocol.Base) any {
		out := origGet(args, base).(uiprotocol.BoardOut)
		wantSug, _ := args["suggest_suites"].(bool)
		if !wantSug {
			return out
		}
		f.suggestCalls = append(f.suggestCalls, args)
		gid := asString(args["goal_id"])
		idx := f.goalIndex(gid)
		if idx < 0 {
			return out
		}
		g := f.goals[idx]

		// 未传覆盖时才读取目标绑定内的已确认维度；显式传非 nil 空对象时清空本次查询维度。
		var effective uiprotocol.BoardDimensions
		if override, hasObj := parseDimMap(args["dimensions"]); hasObj {
			effective = *override
		} else if ld, li := asString(args["deliverable"]), asString(args["intent"]); ld != "" || li != "" {
			effective = uiprotocol.BoardDimensions{Deliverable: ld, Intent: li}
		} else if g.Suite != nil && g.Suite.Dimensions != nil {
			effective = *g.Suite.Dimensions
		}

		var sugDims *uiprotocol.BoardDimensions
		if !boardDimsEmpty(effective) {
			cp := effective
			sugDims = &cp
		}

		switch f.forceMode {
		case "clarify":
			out.Suggestion = &uiprotocol.SuiteSuggestion{
				GoalID: gid, Revision: g.Revision, Status: "empty_no_match",
				NeedsClarify: true, Dimensions: sugDims, ClarifyPrompt: "请补充或纠正维度",
			}
			return out
		case "unavailable":
			out.Suggestion = &uiprotocol.SuiteSuggestion{
				GoalID: gid, Revision: g.Revision, Status: "unavailable",
				Unavailable: true, Degraded: true, Dimensions: sugDims, Reason: "合成通道故障",
			}
			return out
		}

		// 售后阶段硬性排除售前客服套件，不可被补查覆盖。
		if effective.Stage == "aftersales" {
			out.Suggestion = &uiprotocol.SuiteSuggestion{
				GoalID: gid, Revision: g.Revision, Status: "empty_no_match",
				DecidedBy: "recall_empty", NeedsClarify: true, Dimensions: sugDims,
				ClarifyPrompt: "已确认 stage=aftersales 排除售前套件，无匹配候选",
				Reason:        "售后阶段硬性排除 teda/customer-service，补查不得覆盖已确认排除",
			}
			return out
		}

		rec, recRev, reason := uiprotocol.SuiteCustomerServiceID, uiprotocol.SuiteCustomerServiceRev, "命中女装售前推荐场景"
		if effective.Deliverable == "code_patch" || effective.Intent == "modify_code" || (boardDimsEmpty(effective) && g.ID == "goal-1") {
			rec, recRev, reason = uiprotocol.SuiteCodingID, uiprotocol.SuiteCodingRevision, "命中预置编码套件"
		} else if effective.Stage == "presales" || effective.DomainObject == "skirt" || effective.DomainObject == "dress" {
			reason = fmt.Sprintf("维度树（人工纠正）命中女装售前套件（stage=%s, domain_object=%s）", effective.Stage, effective.DomainObject)
		}
		out.Suggestion = &uiprotocol.SuiteSuggestion{
			GoalID: gid, Revision: g.Revision, Status: "recommended",
			Recommended: rec, RecommendedRev: recRev, DecidedBy: "tree",
			Reason: reason, Deliverable: effective.Deliverable, Intent: effective.Intent, Dimensions: sugDims,
			ChannelNotes: []string{"维度树：命中 1 项", "通用 决策模型：未调用"},
			Candidates: []uiprotocol.SuiteCandidate{{
				SuiteID: rec, SuiteRevision: recRev, Name: "合成候选",
				Sources: []string{"维度树"}, MatchLevel: "精确命中", Reason: reason,
			}},
		}
		return out
	}

	r[uiprotocol.FuncBoardApply] = func(args map[string]any, base uiprotocol.Base) any {
		if asString(args["action"]) != uiprotocol.BoardActionSelectSuite {
			return origApply(args, base)
		}
		f.applyCalls = append(f.applyCalls, args)
		idx := f.goalIndex(asString(args["goal_id"]))
		if idx < 0 {
			return &uiprotocol.Problem{Code: uiprotocol.CodeNotFound, Message: "目标不存在。"}
		}
		sid := asString(args["suite_id"])
		dims, _ := parseDimMap(args["dimensions"])
		if dims != nil && boardDimsEmpty(*dims) {
			dims = nil
		}
		// 后端强制校验硬性排除，禁止售后阶段绑定售前客服套件。
		if sid == uiprotocol.SuiteCustomerServiceID && dims != nil && dims.Stage == "aftersales" {
			return &uiprotocol.Problem{
				Code:    uiprotocol.CodeAccessDenied,
				Message: "已确认维度与所选套件存在硬性排除冲突（如售后阶段不得选用售前套件），已拒绝选用。",
			}
		}
		g := &f.goals[idx]
		for _, s := range f.suites {
			if s.SuiteID == sid {
				g.Revision++
				g.Suite = &uiprotocol.BoardSuiteBinding{
					SuiteID:         s.SuiteID,
					SuiteRevision:   s.SuiteRevision,
					Name:            s.Name,
					Mode:            s.Mode,
					Dimensions:      dims,
					SelectionReason: formatFakeSelectionReason(s.Name, s.SuiteID, s.SuiteRevision, dims),
				}
				return f.out(base, true, &uiprotocol.BoardReceipt{
					CommandID: asString(args["command_id"]),
					Operation: uiprotocol.BoardActionSelectSuite,
					TargetID:  g.ID,
					Revision:  g.Revision,
					Summary:   "已选用套件 " + s.Name,
				})
			}
		}
		return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidArgument, Message: "不支持的套件。"}
	}
	return r
}
