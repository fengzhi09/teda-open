package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/conversation"
	"teda/internal/filelock"
	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/interaction/browser"
	"teda/internal/interaction/desktop"
	"teda/internal/uiprotocol"
)

const (
	defaultActionOfferTTLSeconds    = 300
	actionOfferReceiptSchemaVersion = 1
	actionOfferReceiptFileName      = "action-offer-receipts.json"
	actionOfferReceiptLockName      = "action-offer-receipts.lock"
	actionOfferReceiptMaxBytes      = 2 << 20
	actionOfferReceiptMaxEntries    = 2048
)

var (
	actionOfferLocks        = newKeyedLockTable()
	actionOfferReceiptLocks = newKeyedLockTable()
)

// actionOfferReceipt 仅保存提议一次性消费与丢回执重放所需的脱敏元数据与摘要，
// 绝不落盘用户输入明文、URL 凭据、控件定位器或对话原文。
type actionOfferReceipt struct {
	CommandID         string `json:"command_id"`
	RequestDigest     string `json:"request_digest"`
	WorkspaceID       string `json:"workspace_id"`
	BackendInstanceID string `json:"backend_instance_id"`
	ConversationRef   string `json:"conversation_ref"`
	OfferCommandID    string `json:"offer_command_id"`
	OfferID           string `json:"offer_id"`
	OfferRevision     string `json:"offer_revision"`
	GoalID            string `json:"goal_id"`
	GoalRevision      uint64 `json:"goal_revision"`
	ProposalID        string `json:"proposal_id"`
	ParamsDigest      string `json:"params_digest"`
	CreatedAtUnix     int64  `json:"created_at_unix"`
}

type actionOfferReceiptFile struct {
	SchemaVersion int                           `json:"schema_version"`
	ByOffer       map[string]actionOfferReceipt `json:"by_offer"`
	ByCommand     map[string]string             `json:"by_command"`
}

type actionOfferProposeTestHook struct {
	beforeEnginePropose func(cmdID, offerID string) error
}

var (
	testActionOfferProposeHookMu sync.RWMutex
	testActionOfferProposeHook   *actionOfferProposeTestHook
)

func setTestActionOfferProposeHook(h *actionOfferProposeTestHook) {
	testActionOfferProposeHookMu.Lock()
	testActionOfferProposeHook = h
	testActionOfferProposeHookMu.Unlock()
}

func getTestActionOfferProposeHook() *actionOfferProposeTestHook {
	testActionOfferProposeHookMu.RLock()
	h := testActionOfferProposeHook
	testActionOfferProposeHookMu.RUnlock()
	return h
}

// buildAdviserActionContext 在顾问模式发起一轮对话前只读采集真实的工具、活动目标与有效授权快照。
// 全程零副作用：空工程不创建 goalbook.json 或 interaction.db，不发起网络/DNS 请求，不接触浏览器或桌面窗口。
func (s *Service) buildAdviserActionContext(ctx context.Context, explicitGoalID string) (*conversation.AdviserActionContext, *goalbook.Goal) {
	out := &conversation.AdviserActionContext{
		WorkspaceID:    s.boardWorkspaceID(),
		ExplicitGoalID: strings.TrimSpace(explicitGoalID),
	}
	if ro, reason := s.isInteractionReadOnly(); ro {
		out.WorkspaceReadOnly = true
		out.ReadOnlyReason = reason
		return out, nil
	}

	caps := s.interactionCapabilities()
	out.DriverGapSummary = caps.Reason
	if len(caps.Drivers) > 0 {
		out.Drivers = make([]conversation.AdviserActionDriverSnapshot, 0, len(caps.Drivers))
		for _, d := range caps.Drivers {
			out.Drivers = append(out.Drivers, conversation.AdviserActionDriverSnapshot{
				ID:         d.ID,
				Kind:       d.Kind,
				Version:    d.Version,
				InstanceID: d.InstanceID,
				Title:      d.Title,
				Summary:    d.Summary,
				Actions:    append([]string(nil), d.Actions...),
				Scopes:     append([]string(nil), d.Scopes...),
				Enabled:    d.Enabled,
				Available:  d.Available,
			})
		}
	}

	activeGoals, ok := s.listActiveGoalsReadOnly()
	if !ok {
		return out, nil
	}
	out.ActiveGoalCount = len(activeGoals)

	var selected *goalbook.Goal
	if out.ExplicitGoalID != "" {
		for i := range activeGoals {
			if activeGoals[i].ID == out.ExplicitGoalID {
				selected = &activeGoals[i]
				break
			}
		}
	} else if len(activeGoals) == 1 {
		selected = &activeGoals[0]
	}

	if selected != nil {
		out.GoalSelected = true
		out.GoalID = selected.ID
		out.GoalRevision = selected.Revision
		out.GoalTitle = adviserGoalTitle(*selected)

		grants := s.listLiveActiveGrantsReadOnly(ctx, selected.ID, selected.Revision)
		if len(grants) > 0 {
			out.Grants = make([]conversation.AdviserActionGrantSnapshot, 0, len(grants))
			for _, g := range grants {
				scopes := make([]string, 0, len(g.Scopes))
				for _, sc := range g.Scopes {
					scopes = append(scopes, string(sc))
				}
				rev, _ := strconv.ParseUint(g.GoalRevision, 10, 64)
				out.Grants = append(out.Grants, conversation.AdviserActionGrantSnapshot{
					GrantID:        g.GrantID,
					GoalID:         g.GoalID,
					GoalRevision:   rev,
					DriverID:       g.DriverID,
					DriverVersion:  g.DriverVersion,
					Scopes:         scopes,
					AllowedTargets: append([]interaction.TargetScopeRule(nil), g.AllowedTargets...),
					Status:         string(g.Status),
					ExpiresAtUnix:  g.ExpiresAt.UTC().Unix(),
				})
			}
		}
	}
	if out.ExplicitGoalID != "" {
		return out, selected
	}
	return out, nil
}

// CurrentChatActionOffer 只读核验指定会话当前仍有效且未发生修订漂移的受控动作提议。
// 若目标修订、驱动版本/实例或已匹配授权发生变化，或 expectedOfferRevision 不符，均返回 false，禁止旧提议复用。
func (s *Service) CurrentChatActionOffer(ctx context.Context, convRef, offerID, expectedOfferRevision string) (*uiprotocol.ChatActionOffer, bool) {
	return s.CurrentChatActionOfferForGoal(ctx, convRef, offerID, expectedOfferRevision, "")
}

// CurrentChatActionOfferForGoal 按与 ui.chat.get(goal_id=...) 一致的显式目标绑定口径，
// 只读核验指定会话当前仍有效、未消费且未发生修订漂移的受控动作提议。
func (s *Service) CurrentChatActionOfferForGoal(ctx context.Context, convRef, offerID, expectedOfferRevision, explicitGoalID string) (*uiprotocol.ChatActionOffer, bool) {
	oid := strings.TrimSpace(offerID)
	if s.chat == nil || oid == "" {
		return nil, false
	}
	if consumed, prob := s.isActionOfferConsumed(oid); prob != nil || consumed {
		return nil, false
	}
	snap, ok := s.chat.CurrentActionOfferSnapshot(convRef, "", oid)
	if !ok {
		return nil, false
	}
	proj := s.projectChatActionOffer(ctx, snap, explicitGoalID)
	if proj == nil || proj.OfferID != oid || proj.Readiness == uiprotocol.ChatActionOfferStale {
		return nil, false
	}
	if expRev := strings.TrimSpace(expectedOfferRevision); expRev != "" && proj.OfferRevision != expRev {
		return nil, false
	}
	return proj, true
}

// ConsumeChatActionOffer 在实时复核修订一致性后，原子一次性消费指定会话与轮次的受控动作提议。
// 消费后立即从会话清空，防止重复提交；已失效或修订漂移的提议绝不允许消费。
func (s *Service) ConsumeChatActionOffer(ctx context.Context, convRef, commandID, offerID, expectedOfferRevision string) (*uiprotocol.ChatActionOffer, bool) {
	return s.ConsumeChatActionOfferForGoal(ctx, convRef, commandID, offerID, expectedOfferRevision, "")
}

// ConsumeChatActionOfferForGoal 按与 ui.chat.get(goal_id=...) 一致的目标绑定口径实时复核修订一致性，
// 并在同一提议互斥锁下原子一次性消费指定会话与轮次的受控动作提议。
func (s *Service) ConsumeChatActionOfferForGoal(ctx context.Context, convRef, commandID, offerID, expectedOfferRevision, explicitGoalID string) (*uiprotocol.ChatActionOffer, bool) {
	cmdID := strings.TrimSpace(commandID)
	oid := strings.TrimSpace(offerID)
	if s.chat == nil || cmdID == "" || oid == "" {
		return nil, false
	}
	unlock := actionOfferLocks.lock(s.actionOfferLockKey(oid))
	defer unlock()

	proj, ok := s.CurrentChatActionOfferForGoal(ctx, convRef, oid, expectedOfferRevision, explicitGoalID)
	if !ok || proj.CommandID != cmdID {
		return nil, false
	}
	if _, ok := s.chat.ConsumeActionOffer(convRef, cmdID, oid); !ok {
		return nil, false
	}
	return proj, true
}

// projectChatActionOffer 基于实时工作空间、目标簿、已登记驱动与有效授权核验模型提出的受控动作提议，
// 生成可供 TUI/Web 直接展示并传给 ui.interaction.propose 的只读投影。
// 全程绝不触发授权、访问地址、DNS 解析、建目标或执行驱动。
func (s *Service) projectChatActionOffer(ctx context.Context, snap conversation.Snapshot, explicitGoalID string) *uiprotocol.ChatActionOffer {
	src := snap.ActionOffer
	if src == nil || responseViewOf(ctx) == viewLegacy {
		return nil
	}
	if consumed, prob := s.isActionOfferConsumed(src.OfferID); prob == nil && consumed {
		return nil
	}
	reqScope, ok := src.Action.RequiredScope()
	if !ok {
		return nil
	}

	wsID := s.boardWorkspaceID()
	runID := "action-run-" + shortHash("", snap.ConversationRef+":"+src.CommandID+":"+src.OfferID, 8)
	stepID := "action-step-1"
	ttlSec := s.actionOfferTTLSeconds()

	out := &uiprotocol.ChatActionOffer{
		OfferID:           src.OfferID,
		CommandID:         src.CommandID,
		ConversationRef:   snap.ConversationRef,
		AgentRef:          snap.AgentRef,
		WorkspaceID:       wsID,
		BackendInstanceID: s.instanceID,
		RunID:             runID,
		StepID:            stepID,
		RequiredScope:     string(reqScope),
		TTLSeconds:        ttlSec,
		Requirement:       src.Requirement,
		Target:            chatActionFromTarget(src.Target),
		Control:           chatActionFromControl(src.Control),
		Action:            string(src.Action),
		Params:            chatActionFromParams(src.Params),
		Expected:          chatActionFromExpected(src.Expected),
	}
	// 模型绝不允许填入原生窗口标识；在宿主从真实授权唯一绑定前强制清空。
	if src.Target.Kind == interaction.TargetWindow {
		out.Target.WindowID = ""
		out.Target.ProcessID = 0
		out.Target.ContextID = ""
	}

	preconditions := make([]uiprotocol.ChatActionPrecondition, 0, 7)
	addPre := func(code string, passed bool, summary string) {
		preconditions = append(preconditions, uiprotocol.ChatActionPrecondition{
			Code:    code,
			Passed:  passed,
			Summary: summary,
		})
	}

	var (
		stale              bool
		staleReason        string
		blocked            bool
		blockReason        string
		driverAvailable    bool
		needsGoal          bool
		needsGoalSelection bool
		needsClarification bool
		clarifyReason      string
		scopeGranted       bool
		grantMissingReason string
	)

	// 1. 工作区可写性核验（单文件诊断或只读工作区直接阻断，零副作用）。
	if ro, roReason := s.isInteractionReadOnly(); ro {
		blocked = true
		blockReason = roReason
		addPre("workspace_writable", false, roReason)
	} else {
		addPre("workspace_writable", true, "当前工作区允许受控动作提案。")
	}

	// 2. 纯离线目标与动作安全策略复核（绝不触发 DNS 或访问目标地址）。
	if policyErr := validateActionOfferOfflinePolicy(src); policyErr != "" {
		blocked = true
		if blockReason == "" {
			blockReason = policyErr
		}
		addPre("target_policy", false, policyErr)
	}

	// 3. 读取实时活动目标并检查绑定目标修订是否发生漂移。
	reqExplicitGoal := strings.TrimSpace(explicitGoalID)
	effExplicitGoal := reqExplicitGoal
	if effExplicitGoal == "" && src.Context != nil {
		effExplicitGoal = strings.TrimSpace(src.Context.ExplicitGoalID)
	}

	var (
		activeGoals  []goalbook.Goal
		resolvedGoal *goalbook.Goal
	)
	if !blocked {
		var goalsOK bool
		activeGoals, goalsOK = s.listActiveGoalsReadOnly()
		if !goalsOK {
			blocked = true
			blockReason = "目标簿当前不可用，无法核验活动目标与权限。"
			addPre("active_goal", false, blockReason)
		} else {
			// 若提议形成时已绑定具体目标，检查跨目标切换或修订/状态漂移。
			if src.Context != nil && src.Context.GoalSelected && src.Context.GoalID != "" {
				boundGoalID := src.Context.GoalID
				if reqExplicitGoal != "" && reqExplicitGoal != boundGoalID {
					stale = true
					staleReason = "当前选定目标已变化，旧动作提议绑定于原目标，不可跨目标复用。"
				} else {
					liveGoal, found := s.peekGoalReadOnly(boundGoalID)
					switch {
					case !found:
						stale = true
						staleReason = "原绑定目标已不存在，旧动作提议已失效，不可复用。"
					case liveGoal.Status != goalbook.GoalActive:
						stale = true
						staleReason = fmt.Sprintf("原绑定目标当前状态为 %s（非活动），旧动作提议已失效，不可复用。", liveGoal.Status)
					case liveGoal.Revision != src.Context.GoalRevision:
						stale = true
						staleReason = fmt.Sprintf("目标修订已由 %d 变更为 %d，旧动作提议已失效，请重新发起确认。", src.Context.GoalRevision, liveGoal.Revision)
					default:
						gCopy := liveGoal
						resolvedGoal = &gCopy
					}
				}
			} else {
				// 提议形成时未绑定唯一活动目标：按当前活动目标状态评估。
				switch {
				case effExplicitGoal != "":
					for i := range activeGoals {
						if activeGoals[i].ID == effExplicitGoal {
							gCopy := activeGoals[i]
							resolvedGoal = &gCopy
							break
						}
					}
					if resolvedGoal == nil {
						if len(activeGoals) == 0 {
							needsGoal = true
						} else {
							needsGoalSelection = true
							out.GoalCandidates = buildActionGoalCandidates(activeGoals)
						}
					}
				case len(activeGoals) == 0:
					needsGoal = true
				case len(activeGoals) == 1:
					gCopy := activeGoals[0]
					resolvedGoal = &gCopy
				default:
					needsGoalSelection = true
					out.GoalCandidates = buildActionGoalCandidates(activeGoals)
				}
			}

			switch {
			case stale:
				addPre("active_goal", false, staleReason)
			case resolvedGoal != nil:
				out.GoalID = resolvedGoal.ID
				out.GoalRevision = resolvedGoal.Revision
				addPre("active_goal", true, fmt.Sprintf("已绑定活动目标（修订 %d）。", resolvedGoal.Revision))
			case needsGoal:
				out.GoalDraft = buildEmptyProjectGoalDraft(src, runID, stepID)
				addPre("active_goal", false, "当前空工程尚无活动目标，需先依 goal_draft 建立持久议题与目标（无需绑定编程或预置演示客服套件）。")
			case needsGoalSelection:
				addPre("active_goal", false, fmt.Sprintf("工作区存在 %d 个活动目标且未选定目标，请先在界面选定目标（严禁跨目标借用授权）。", len(activeGoals)))
			}
		}
	}

	// 4. 实时驱动匹配、驱动版本/实例漂移检查与内置浏览器离线边界检查。
	var (
		selectedDriver *uiprotocol.InteractionDriverStatus
		liveGrants     []interaction.Grant
	)
	if !blocked {
		caps := s.interactionCapabilities()
		if resolvedGoal != nil {
			liveGrants = s.listLiveActiveGrantsReadOnly(ctx, resolvedGoal.ID, resolvedGoal.Revision)
		}

		var drvAmbiguous bool
		var drvUnavailReason string
		selectedDriver, drvAmbiguous, drvUnavailReason = selectLiveActionDriver(caps.Drivers, src.Target.Kind, src.Action, reqScope, liveGrants)

		// 检查驱动修订漂移：若提议形成时存在匹配的可用驱动，现在被停用、注销或更换了版本/实例，则旧提议失效。
		if src.Context != nil && len(src.Context.Drivers) > 0 {
			boundDrv := findBoundActionDriver(src.Context.Drivers, src.Target.Kind, src.Action, reqScope, src.Context.Grants)
			if boundDrv != nil {
				liveMatch := findDriverByID(caps.Drivers, boundDrv.ID)
				switch {
				case liveMatch == nil:
					stale = true
					if staleReason == "" {
						staleReason = "原绑定动作驱动已注销，旧动作提议已失效，不可复用。"
					}
				case !liveMatch.Enabled || !liveMatch.Available:
					stale = true
					if staleReason == "" {
						staleReason = "原绑定动作驱动已停用或不可用，旧动作提议已失效，不可复用。"
					}
				case liveMatch.Version != boundDrv.Version || liveMatch.InstanceID != boundDrv.InstanceID:
					stale = true
					if staleReason == "" {
						staleReason = "动作驱动版本或运行实例已变化，旧动作提议已失效，请重新提出。"
					}
				}
			}
		}

		switch {
		case drvAmbiguous:
			needsClarification = true
			clarifyReason = "存在多个同级可用的受控动作驱动且无法唯一确定，请先在界面澄清或完成范围授权。"
			addPre("driver_available", false, clarifyReason)
		case selectedDriver != nil:
			driverAvailable = true
			out.DriverID = selectedDriver.ID
			out.DriverKind = selectedDriver.Kind
			out.DriverVersion = selectedDriver.Version
			out.DriverInstanceID = selectedDriver.InstanceID
			addPre("driver_available", true, fmt.Sprintf("驱动 %s（%s）已就绪。", selectedDriver.ID, selectedDriver.Version))

			// 若命中的是内置浏览器驱动，执行纯离线同源/私网/防自访后台策略校验（严禁 DNS 查询）。
			if src.Target.Kind == interaction.TargetSite {
				if guardErr := s.checkBrowserDriverGuardOffline(selectedDriver.ID, src.Target, src.Action, src.Params); guardErr != "" {
					blocked = true
					blockReason = guardErr
					addPre("target_policy", false, guardErr)
				} else {
					addPre("target_policy", true, "目标站点符合浏览器隔离与防私网/防后台自访策略。")
				}
			} else {
				addPre("target_policy", true, "桌面目标未命中终端、Shell、密码器或认证窗口黑名单。")
			}
		default:
			if drvUnavailReason == "" {
				drvUnavailReason = "当前未登记支持该动作的可用驱动。"
				if caps.Reason != "" {
					drvUnavailReason = caps.Reason
				}
			}
			addPre("driver_available", false, drvUnavailReason)
			addPre("target_policy", true, "动作结构与文本已通过纯安全校验。")
		}
	}

	// 5. 窗口精确绑定（严禁把模糊标题当作 ID）与目标作用域授权核验，以及授权撤权/过期漂移检查。
	var matchedGrant *interaction.Grant
	if !blocked && driverAvailable && selectedDriver != nil && resolvedGoal != nil {
		// 检查提议形成时是否已有匹配授权，现被撤销或过期。
		if !stale && src.Context != nil && src.Context.GoalSelected && src.Context.GoalID == resolvedGoal.ID {
			if boundGrantID := findMatchingSnapshotGrant(src.Context.Grants, selectedDriver.ID, selectedDriver.Version, src.Target, src.Action, src.Params, reqScope); boundGrantID != "" {
				if !hasLiveGrantID(liveGrants, boundGrantID) {
					stale = true
					staleReason = "关联受控动作授权已撤销、过期或变更，旧动作提议已失效，不可复用。"
				}
			}
		}

		switch src.Target.Kind {
		case interaction.TargetSite:
			addPre("target_resolved", true, "目标站点来源与地址明确。")
			if g := matchLiveSiteGrant(liveGrants, selectedDriver.ID, selectedDriver.Version, src.Target, src.Action, src.Params, reqScope); g != nil {
				matchedGrant = g
				scopeGranted = true
				out.MatchedGrantID = g.GrantID
				addPre("scope_granted", true, fmt.Sprintf("目标已持有有效的 %s 站点授权。", reqScope))
			} else {
				scopeGranted = false
				grantMissingReason = fmt.Sprintf("当前目标缺少覆盖 %s 的 %s 有效授权，需由用户在界面显式授权。", src.Target.SiteOrigin, reqScope)
				addPre("scope_granted", false, grantMissingReason)
				out.GrantHint = buildSiteGrantHint(selectedDriver, reqScope, src.Target)
			}

		case interaction.TargetWindow:
			res := resolveAuthorizedWindowTarget(s, resolvedGoal.ID, selectedDriver.ID, selectedDriver.Version, liveGrants, src.Target, reqScope)
			switch res.state {
			case windowResolveMatched:
				out.Target = chatActionFromTarget(res.target)
				matchedGrant = res.grant
				scopeGranted = true
				out.MatchedGrantID = res.grant.GrantID
				addPre("target_resolved", true, fmt.Sprintf("已唯一绑定已授权原生窗口（%s / %s）。", res.target.AppID, res.target.WindowID))
				addPre("scope_granted", true, fmt.Sprintf("目标已持有该窗口的有效 %s 授权。", reqScope))
			case windowResolveAmbiguous:
				needsClarification = true
				clarifyReason = res.reason
				addPre("target_resolved", false, res.reason)
				addPre("scope_granted", false, "待澄清具体目标窗口后再核验授权。")
			default:
				scopeGranted = false
				grantMissingReason = res.reason
				addPre("target_resolved", false, "尚无匹配的精确原生窗口绑定（严禁把模糊窗口标题当作窗口 ID）。")
				addPre("scope_granted", false, res.reason)
				out.GrantHint = &uiprotocol.ChatActionGrantHint{
					DriverID:           selectedDriver.ID,
					DriverVersion:      selectedDriver.Version,
					RequiredScope:      string(reqScope),
					NeedsWindowBinding: true,
				}
			}
		}
	} else if !blocked && driverAvailable && selectedDriver != nil && needsGoal {
		// 空工程场景同样提供只读授权参考范围，便于 UI 建目标后顺滑引导授权，无需用户手填表。
		if src.Target.Kind == interaction.TargetSite {
			out.GrantHint = buildSiteGrantHint(selectedDriver, reqScope, src.Target)
		} else {
			out.GrantHint = &uiprotocol.ChatActionGrantHint{
				DriverID:           selectedDriver.ID,
				DriverVersion:      selectedDriver.Version,
				RequiredScope:      string(reqScope),
				NeedsWindowBinding: true,
			}
		}
	}

	// 6. 修订漂移汇总前置项。
	if stale {
		addPre("offer_revision_current", false, staleReason)
	} else {
		addPre("offer_revision_current", true, "提议绑定的目标、驱动与授权状态未发生漂移。")
	}

	// 7. 构造参数摘要与脱敏影响预览（绝不含用户输入明文或凭据）。
	normTarget := toInteractionTarget(out.Target)
	out.ParamsDigest, out.ParamsSummary, out.ImpactPreview = buildChatActionPreview(
		src.Action, normTarget, src.Control, src.Params, src.Expected,
	)

	// 8. 按严格优先级得出最终 Readiness；任何情况下都不代表自动批准或执行。
	switch {
	case stale:
		out.Readiness = uiprotocol.ChatActionOfferStale
		out.ReadyToPropose = false
		out.BlockReason = staleReason
	case blocked:
		out.Readiness = uiprotocol.ChatActionOfferBlocked
		out.ReadyToPropose = false
		out.BlockReason = blockReason
	case !driverAvailable:
		out.Readiness = uiprotocol.ChatActionOfferDriverUnavailable
		out.ReadyToPropose = false
		out.BlockReason = "受控动作驱动当前未就绪或已停用，无法提交动作提案。"
	case needsGoal:
		out.Readiness = uiprotocol.ChatActionOfferNeedsGoal
		out.ReadyToPropose = false
		out.BlockReason = "当前空工程尚无活动目标，请先依据 goal_draft 建立持久议题与目标（无需绑定编程或预置演示客服套件）。"
	case needsGoalSelection:
		out.Readiness = uiprotocol.ChatActionOfferNeedsGoalSelect
		out.ReadyToPropose = false
		out.BlockReason = "工作区存在多个活动目标，请先在界面选定目标后再核验权限并提交提案。"
	case needsClarification:
		out.Readiness = uiprotocol.ChatActionOfferNeedsClarification
		out.ReadyToPropose = false
		out.BlockReason = clarifyReason
	case !scopeGranted || matchedGrant == nil:
		out.Readiness = uiprotocol.ChatActionOfferNeedsGrant
		out.ReadyToPropose = false
		out.BlockReason = grantMissingReason
	default:
		out.Readiness = uiprotocol.ChatActionOfferReady
		out.ReadyToPropose = true
		out.SuggestedFunc = uiprotocol.FuncInteractionPropose
	}

	out.Preconditions = preconditions
	out.OfferRevision = computeChatActionOfferRevision(out)
	return out
}

func (s *Service) actionOfferTTLSeconds() int {
	if s.cfg.Interaction != nil && s.cfg.Interaction.DefaultProposalTTL > 0 {
		sec := int(s.cfg.Interaction.DefaultProposalTTL / time.Second)
		if sec > 0 {
			return sec
		}
	}
	return defaultActionOfferTTLSeconds
}

func (s *Service) interactionClockNow() time.Time {
	if s.cfg.Interaction != nil && s.cfg.Interaction.Now != nil {
		return s.cfg.Interaction.Now().UTC()
	}
	return time.Now().UTC()
}

// listActiveGoalsReadOnly 只读列举当前工作空间活动目标；若空工程尚未创建 goalbook.json，
// 直接返回空切片而不触碰磁盘。
func (s *Service) listActiveGoalsReadOnly() ([]goalbook.Goal, bool) {
	if ws := s.workspaceIdentity(); ws.ReadOnly {
		return nil, false
	}
	st, exists, ok := s.peekBoardStoreReadOnly()
	if !ok {
		return nil, false
	}
	if !exists || st == nil {
		return nil, true
	}
	goals, err := st.ListGoals(goalbook.GoalFilter{})
	if err != nil {
		return nil, false
	}
	active := make([]goalbook.Goal, 0, len(goals))
	for _, g := range goals {
		if g.Status == goalbook.GoalActive {
			active = append(active, g)
		}
	}
	sort.Slice(active, func(i, j int) bool {
		if active[i].CreatedAt.Equal(active[j].CreatedAt) {
			return active[i].ID < active[j].ID
		}
		return active[i].CreatedAt.Before(active[j].CreatedAt)
	})
	return active, true
}

func (s *Service) peekGoalReadOnly(goalID string) (goalbook.Goal, bool) {
	gid := strings.TrimSpace(goalID)
	if gid == "" {
		return goalbook.Goal{}, false
	}
	st, exists, ok := s.peekBoardStoreReadOnly()
	if !ok || !exists || st == nil {
		return goalbook.Goal{}, false
	}
	g, err := st.GetGoal(gid)
	if err != nil {
		return goalbook.Goal{}, false
	}
	return g, true
}

func (s *Service) peekBoardStoreReadOnly() (st *goalbook.Store, exists bool, ok bool) {
	s.mu.Lock()
	closed := s.closed
	st = s.board
	s.mu.Unlock()
	if closed {
		return nil, false, false
	}
	if st != nil {
		return st, true, true
	}
	statePath := filepath.Join(s.boardStateBaseDir(), s.boardWorkspaceID(), "goalbook.json")
	if _, err := os.Stat(statePath); err != nil {
		if os.IsNotExist(err) {
			return nil, false, true
		}
		return nil, false, false
	}
	opened, prob := s.openBoardStore()
	if prob != nil || opened == nil {
		return nil, false, false
	}
	return opened, true, true
}

// listLiveActiveGrantsReadOnly 只读列出指定目标当前修订下的有效授权；
// 绝不创建空 interaction.db，也绝不执行写操作（重启后失效的原生桌面授权仅在内存中按无效过滤）。
func (s *Service) listLiveActiveGrantsReadOnly(ctx context.Context, goalID string, goalRevision uint64) []interaction.Grant {
	grants, _ := s.readLiveActiveGrants(ctx, goalID, goalRevision)
	return grants
}

func (s *Service) readLiveActiveGrants(ctx context.Context, goalID string, goalRevision uint64) ([]interaction.Grant, error) {
	gid := strings.TrimSpace(goalID)
	if gid == "" || goalRevision == 0 {
		return nil, nil
	}
	if ro, _ := s.isInteractionReadOnly(); ro {
		return nil, nil
	}
	s.interactionMu.Lock()
	closed := s.interactionClosed
	eng := s.interactionEng
	s.interactionMu.Unlock()
	if closed {
		return nil, nil
	}
	if eng == nil {
		dbPath := filepath.Join(s.interactionRootDir(), "interaction.db")
		if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		var err error
		eng, err = s.openInteractionEngineCore()
		if err != nil {
			return nil, err
		}
	}
	grants, err := eng.ListGrants(ctx, s.userInteractionCaller(ctx), gid)
	if err != nil {
		return nil, err
	}
	now := s.interactionClockNow()
	wsID := s.boardWorkspaceID()
	subject := s.interactionSubject()
	revStr := strconv.FormatUint(goalRevision, 10)

	var activeDeskGrants map[string]bool
	var deskID string
	if h := s.driverHost(); h != nil {
		h.mu.Lock()
		deskID = h.desktopDriverIDLocked()
		if len(h.desktopGrantBindings) > 0 {
			activeDeskGrants = make(map[string]bool, len(h.desktopGrantBindings))
			for id := range h.desktopGrantBindings {
				activeDeskGrants[id] = true
			}
		}
		h.mu.Unlock()
	}

	out := make([]interaction.Grant, 0, len(grants))
	for _, g := range grants {
		if g.Status != interaction.GrantActive {
			continue
		}
		if g.GoalID != gid || g.ProjectID != wsID || g.Subject != subject || g.GoalRevision != revStr {
			continue
		}
		if !now.Before(g.ExpiresAt) {
			continue
		}
		if isNativeDesktopGrant(g, deskID) && !activeDeskGrants[g.GrantID] {
			// 重启后原进程内原生窗口绑定已失效；只读过滤，不触发写库。
			continue
		}
		out = append(out, g)
	}
	return out, nil
}

func validateActionOfferOfflinePolicy(src *conversation.ActionOffer) string {
	if src == nil {
		return "缺少受控动作提议内容。"
	}
	if src.Target.Kind == interaction.TargetWindow {
		if denied, reason := desktop.CheckDeniedApp(src.Target.AppID, "", "", src.Target.WindowTitle); denied {
			return interaction.SanitizeSummary(reason)
		}
		if src.Action == interaction.ActionNavigate {
			return "桌面窗口目标不支持 navigate 动作。"
		}
		if strings.TrimSpace(src.Params.Attribute) != "" {
			if err := desktop.ValidateReadAttribute(src.Params.Attribute); err != nil {
				return "禁止读取剪贴板或受限桌面属性。"
			}
		}
		return ""
	}
	if src.Target.Kind == interaction.TargetSite {
		if _, _, err := browser.ValidateTarget(src.Target, browser.Config{}); err != nil {
			return "目标站点未通过浏览器安全策略校验。"
		}
		if err := browser.ValidateControl(src.Control, src.Action == interaction.ActionClick || src.Action == interaction.ActionInput); err != nil {
			return "控件引用未通过浏览器安全策略校验。"
		}
		cfg := browser.Config{ViewportWidth: 16384, ViewportHeight: 16384}
		if err := browser.ValidateActionParams(src.Action, src.Params, src.Target.SiteOrigin, cfg); err != nil {
			return "动作参数未通过浏览器安全策略校验。"
		}
	}
	return ""
}

// checkBrowserDriverGuardOffline 纯离线复核内置浏览器驱动的原点边界（防自访 TEDA 后台、防私网/回环越权、
// 支持显式受信回环测试白名单）；绝不调用 DNS LookupIP 或发起网络连接。
func (s *Service) checkBrowserDriverGuardOffline(
	driverID string,
	target interaction.TargetRef,
	action interaction.ActionKind,
	params interaction.ActionParams,
) string {
	h := s.driverHost()
	if h == nil {
		return ""
	}
	bDrv := h.lookupBrowserDriver(driverID)
	if bDrv == nil || bDrv.guard == nil {
		return ""
	}
	urls := []string{target.SiteOrigin, target.URL}
	if action == interaction.ActionNavigate {
		urls = append(urls, params.URL)
	}
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if reason := validateOriginGuardPureOffline(bDrv.guard, raw); reason != "" {
			return reason
		}
	}
	return ""
}

func validateOriginGuardPureOffline(g *browserOriginGuard, raw string) string {
	origin, u, err := browser.NormalizeOrigin(raw)
	if err != nil {
		return "目标站点地址不合法或包含受禁凭据/元数据地址。"
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	port := effectiveURLPort(u)

	// 1. 永远禁止受控浏览器访问当前 TEDA 后台监听端口（仅字面量回环检查，不触发 DNS）。
	if g.selfPortFn != nil {
		if selfPort := strings.TrimSpace(g.selfPortFn()); selfPort != "" && port == selfPort {
			if isLoopbackHostname(host) {
				return "禁止受控浏览器访问当前 TEDA 后台地址。"
			}
			if addr, parseErr := netip.ParseAddr(host); parseErr == nil && addr.Unmap().IsLoopback() {
				return "禁止受控浏览器访问当前 TEDA 后台地址。"
			}
		}
	}

	// 2. 明确受信的合成回环测试白名单。
	if _, allowed := g.allowLoopback[origin]; allowed {
		if !isLoopbackHostname(host) {
			return "回环白名单仅允许回环主机。"
		}
		return ""
	}
	if g.loopbackOnly {
		return fmt.Sprintf("当前受控浏览器仅允许访问明确受信的合成回环页面，拒绝 %s。", origin)
	}

	// 3. 生产默认安全策略：离线拦截本机回环、内网保留域名与私有 IP 字面量（不触发 DNS 查询）。
	if isBlockedPrivateHostname(host) {
		return fmt.Sprintf("禁止受控浏览器访问本机或私有主机 %q。", host)
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		if isDisallowedBrowserAddr(addr) {
			return "禁止受控浏览器访问本机回环、链路本地或私有网络地址。"
		}
	}
	return ""
}

func selectLiveActionDriver(
	drivers []uiprotocol.InteractionDriverStatus,
	targetKind interaction.TargetKind,
	action interaction.ActionKind,
	reqScope interaction.Scope,
	liveGrants []interaction.Grant,
) (selected *uiprotocol.InteractionDriverStatus, ambiguous bool, unavailReason string) {
	actionStr := string(action)
	scopeStr := string(reqScope)

	type cand struct {
		driver       uiprotocol.InteractionDriverStatus
		priority     int
		hasGrant     bool
		exactMatched bool
	}

	var usable []cand
	var disabledCount int
	var unsupportedCount int

	for _, d := range drivers {
		matchesKind, prio := driverMatchesTargetKind(d, targetKind, liveGrants)
		if !matchesKind {
			continue
		}
		if !slices.Contains(d.Actions, actionStr) || !slices.Contains(d.Scopes, scopeStr) {
			unsupportedCount++
			continue
		}
		if !d.Enabled || !d.Available {
			disabledCount++
			continue
		}
		hasGrant := false
		for _, g := range liveGrants {
			if g.DriverID == d.ID && (g.DriverVersion == "" || g.DriverVersion == d.Version) && slices.Contains(g.Scopes, reqScope) {
				for _, r := range g.AllowedTargets {
					if r.Kind == targetKind {
						hasGrant = true
						break
					}
				}
			}
		}
		usable = append(usable, cand{driver: d, priority: prio, hasGrant: hasGrant})
	}

	if len(usable) == 0 {
		switch {
		case disabledCount > 0:
			return nil, false, "目标受控动作驱动当前已停用或不可用。"
		case unsupportedCount > 0:
			return nil, false, fmt.Sprintf("已登记驱动不支持动作 %s 或作用域 %s。", actionStr, scopeStr)
		default:
			return nil, false, "当前未登记支持该目标类型的受控动作驱动。"
		}
	}

	// 优先选已持有匹配授权的驱动。
	var withGrant []cand
	for _, c := range usable {
		if c.hasGrant {
			withGrant = append(withGrant, c)
		}
	}
	pool := usable
	if len(withGrant) > 0 {
		pool = withGrant
	}
	if len(pool) == 1 {
		d := pool[0].driver
		return &d, false, ""
	}

	// 按类别优先级（原生 browser/desktop 优先于通用 synthetic）排序；最高优先级唯一时确定选用，否则报歧义。
	sort.Slice(pool, func(i, j int) bool {
		if pool[i].priority != pool[j].priority {
			return pool[i].priority > pool[j].priority
		}
		return pool[i].driver.ID < pool[j].driver.ID
	})
	if pool[0].priority > pool[1].priority {
		d := pool[0].driver
		return &d, false, ""
	}
	return nil, true, ""
}

func driverMatchesTargetKind(d uiprotocol.InteractionDriverStatus, targetKind interaction.TargetKind, grants []interaction.Grant) (bool, int) {
	switch targetKind {
	case interaction.TargetSite:
		switch d.Kind {
		case string(interaction.DriverBrowser):
			return true, 3
		case string(interaction.DriverDesktop):
			return false, 0
		case string(interaction.DriverSynthetic):
			hasSiteGrant, hasWinGrant := driverGrantTargetKinds(d.ID, grants)
			if hasSiteGrant {
				return true, 2
			}
			if hasWinGrant && !hasSiteGrant {
				return false, 0
			}
			if slices.Contains(d.Actions, string(interaction.ActionNavigate)) {
				return true, 2
			}
			return true, 1
		}
	case interaction.TargetWindow:
		switch d.Kind {
		case string(interaction.DriverDesktop):
			return true, 3
		case string(interaction.DriverBrowser):
			return false, 0
		case string(interaction.DriverSynthetic):
			hasSiteGrant, hasWinGrant := driverGrantTargetKinds(d.ID, grants)
			if hasWinGrant {
				return true, 2
			}
			if hasSiteGrant && !hasWinGrant {
				return false, 0
			}
			if !slices.Contains(d.Actions, string(interaction.ActionNavigate)) {
				return true, 2
			}
			return true, 1
		}
	}
	return false, 0
}

func driverGrantTargetKinds(driverID string, grants []interaction.Grant) (hasSite, hasWindow bool) {
	for _, g := range grants {
		if g.DriverID != driverID {
			continue
		}
		for _, r := range g.AllowedTargets {
			if r.Kind == interaction.TargetSite {
				hasSite = true
			}
			if r.Kind == interaction.TargetWindow {
				hasWindow = true
			}
		}
	}
	return hasSite, hasWindow
}

func findBoundActionDriver(
	drivers []conversation.AdviserActionDriverSnapshot,
	targetKind interaction.TargetKind,
	action interaction.ActionKind,
	reqScope interaction.Scope,
	snapGrants []conversation.AdviserActionGrantSnapshot,
) *conversation.AdviserActionDriverSnapshot {
	protoDrivers := make([]uiprotocol.InteractionDriverStatus, 0, len(drivers))
	for _, d := range drivers {
		protoDrivers = append(protoDrivers, uiprotocol.InteractionDriverStatus{
			ID: d.ID, Kind: d.Kind, Version: d.Version, InstanceID: d.InstanceID,
			Title: d.Title, Summary: d.Summary, Actions: d.Actions, Scopes: d.Scopes,
			Enabled: d.Enabled, Available: d.Available,
		})
	}
	grants := snapshotToInteractionGrants(snapGrants)
	sel, ambig, _ := selectLiveActionDriver(protoDrivers, targetKind, action, reqScope, grants)
	if sel == nil || ambig {
		return nil
	}
	for i := range drivers {
		if drivers[i].ID == sel.ID {
			cp := drivers[i]
			return &cp
		}
	}
	return nil
}

func findDriverByID(drivers []uiprotocol.InteractionDriverStatus, id string) *uiprotocol.InteractionDriverStatus {
	for i := range drivers {
		if drivers[i].ID == id {
			cp := drivers[i]
			return &cp
		}
	}
	return nil
}

func snapshotToInteractionGrants(snaps []conversation.AdviserActionGrantSnapshot) []interaction.Grant {
	if len(snaps) == 0 {
		return nil
	}
	out := make([]interaction.Grant, 0, len(snaps))
	for _, g := range snaps {
		scopes := make([]interaction.Scope, 0, len(g.Scopes))
		for _, sc := range g.Scopes {
			scopes = append(scopes, interaction.Scope(sc))
		}
		out = append(out, interaction.Grant{
			GrantID:        g.GrantID,
			GoalID:         g.GoalID,
			GoalRevision:   strconv.FormatUint(g.GoalRevision, 10),
			DriverID:       g.DriverID,
			DriverVersion:  g.DriverVersion,
			Scopes:         scopes,
			AllowedTargets: g.AllowedTargets,
			Status:         interaction.GrantStatus(g.Status),
			ExpiresAt:      time.Unix(g.ExpiresAtUnix, 0).UTC(),
		})
	}
	return out
}

func matchLiveSiteGrant(
	grants []interaction.Grant,
	driverID, driverVersion string,
	target interaction.TargetRef,
	action interaction.ActionKind,
	params interaction.ActionParams,
	reqScope interaction.Scope,
) *interaction.Grant {
	for i := range grants {
		g := grants[i]
		if g.DriverID != driverID {
			continue
		}
		if g.DriverVersion != "" && driverVersion != "" && g.DriverVersion != driverVersion {
			continue
		}
		if !slices.Contains(g.Scopes, reqScope) {
			continue
		}
		for _, rule := range g.AllowedTargets {
			if siteTargetMatchesRule(target, action, params, rule) {
				cp := g
				return &cp
			}
		}
	}
	return nil
}

func siteTargetMatchesRule(target interaction.TargetRef, action interaction.ActionKind, params interaction.ActionParams, rule interaction.TargetScopeRule) bool {
	if target.Kind != interaction.TargetSite || rule.Kind != interaction.TargetSite {
		return false
	}
	if target.SiteOrigin != rule.SiteOrigin {
		return false
	}
	if target.URL != "" && !siteURLMatchesRule(target.URL, rule) {
		return false
	}
	if action == interaction.ActionNavigate {
		if strings.TrimSpace(params.URL) == "" || !siteURLMatchesRule(params.URL, rule) {
			return false
		}
	}
	return true
}

func siteURLMatchesRule(rawURL string, rule interaction.TargetScopeRule) bool {
	origin, u, err := browser.NormalizeOrigin(rawURL)
	if err != nil || origin != rule.SiteOrigin {
		return false
	}
	prefix := strings.TrimSpace(rule.PathPrefix)
	if prefix == "" || prefix == "/" {
		return true
	}
	cleanPath := u.Path
	if cleanPath == "" {
		cleanPath = "/"
	} else {
		cleanPath = path.Clean(cleanPath)
		if !strings.HasPrefix(cleanPath, "/") {
			cleanPath = "/" + cleanPath
		}
	}
	return cleanPath == prefix || strings.HasPrefix(cleanPath, prefix+"/")
}

type windowResolveState uint8

const (
	windowResolveNone windowResolveState = iota
	windowResolveMatched
	windowResolveAmbiguous
)

type windowResolveResult struct {
	state  windowResolveState
	target interaction.TargetRef
	grant  *interaction.Grant
	reason string
}

// resolveAuthorizedWindowTarget 严格从当前目标已生效的桌面授权规则中唯一解析原生窗口身份；
// 严禁将模型给出的模糊窗口标题充当 window_id；多个匹配或无法可靠确认时要求发起澄清。
func resolveAuthorizedWindowTarget(
	s *Service,
	goalID, driverID, driverVersion string,
	grants []interaction.Grant,
	hint interaction.TargetRef,
	reqScope interaction.Scope,
) windowResolveResult {
	type winCandidate struct {
		key    string
		target interaction.TargetRef
		grant  interaction.Grant
	}
	isBuiltinDesktop := s.driverHost() != nil && s.driverHost().lookupDesktopDriver(driverID) != nil
	seen := make(map[string]struct{})
	var matched []winCandidate
	unverifiedTitleOnly := false

	hintApp := strings.TrimSpace(hint.AppID)
	hintTitle := strings.TrimSpace(hint.WindowTitle)

	for _, g := range grants {
		if g.DriverID != driverID {
			continue
		}
		if g.DriverVersion != "" && driverVersion != "" && g.DriverVersion != driverVersion {
			continue
		}
		if !slices.Contains(g.Scopes, reqScope) {
			continue
		}
		for _, rule := range g.AllowedTargets {
			if rule.Kind != interaction.TargetWindow {
				continue
			}
			appID := strings.TrimSpace(rule.AppID)
			winID := strings.TrimSpace(rule.WindowID)
			if appID == "" || appID == "*" || winID == "" || winID == "*" {
				continue
			}
			if hintApp != "" && !strings.EqualFold(appID, hintApp) {
				continue
			}
			ruleTitle := strings.TrimSpace(rule.WindowTitlePrefix)
			if hintTitle != "" {
				if ruleTitle != "" {
					if !strings.HasPrefix(hintTitle, ruleTitle) && !strings.HasPrefix(ruleTitle, hintTitle) {
						continue
					}
				} else if hintApp == "" {
					// 仅有模糊窗口标题且授权规则未绑定标题前缀、模型又未匹配 app_id，不能靠模糊标题猜窗口。
					unverifiedTitleOnly = true
					continue
				}
			}

			normWID := winID
			ctxID := ""
			if isBuiltinDesktop {
				var err error
				normWID, err = desktop.NormalizeWindowID(winID)
				if err != nil {
					continue
				}
				ctxID, err = DesktopWindowContextID(goalID, normWID)
				if err != nil {
					continue
				}
			}
			key := fmt.Sprintf("%s|%s|%d", strings.ToLower(appID), normWID, rule.ProcessID)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}

			displayTitle := ruleTitle
			if displayTitle == "" {
				displayTitle = hintTitle
			}
			matched = append(matched, winCandidate{
				key: key,
				target: interaction.TargetRef{
					Kind:        interaction.TargetWindow,
					ContextID:   ctxID,
					AppID:       appID,
					ProcessID:   rule.ProcessID,
					WindowID:    normWID,
					WindowTitle: interaction.SanitizeSummary(displayTitle),
				},
				grant: g,
			})
		}
	}

	switch {
	case len(matched) == 1:
		g := matched[0].grant
		return windowResolveResult{state: windowResolveMatched, target: matched[0].target, grant: &g}
	case len(matched) > 1:
		return windowResolveResult{
			state:  windowResolveAmbiguous,
			reason: fmt.Sprintf("当前目标存在 %d 个匹配的已授权桌面窗口，无法可靠唯一选择，请先澄清具体窗口（严禁将模糊标题充当窗口 ID）。", len(matched)),
		}
	case unverifiedTitleOnly:
		return windowResolveResult{
			state:  windowResolveAmbiguous,
			reason: "仅凭模糊窗口标题无法可靠匹配已授权原生窗口，请先澄清目标应用或重新选窗绑定。",
		}
	default:
		return windowResolveResult{
			state:  windowResolveNone,
			reason: fmt.Sprintf("当前目标尚无匹配的精确绑定桌面窗口 %s 授权，请先在受信界面选定具体原生窗口并授权。", reqScope),
		}
	}
}

func findMatchingSnapshotGrant(
	snapGrants []conversation.AdviserActionGrantSnapshot,
	driverID, driverVersion string,
	target interaction.TargetRef,
	action interaction.ActionKind,
	params interaction.ActionParams,
	reqScope interaction.Scope,
) string {
	grants := snapshotToInteractionGrants(snapGrants)
	if target.Kind == interaction.TargetSite {
		if g := matchLiveSiteGrant(grants, driverID, driverVersion, target, action, params, reqScope); g != nil {
			return g.GrantID
		}
		return ""
	}
	// 窗口目标：仅当快照中能唯一匹配某条授权规则时，记录该授权以便检测撤权/过期漂移。
	var matchedID string
	for _, g := range grants {
		if g.DriverID != driverID || (g.DriverVersion != "" && driverVersion != "" && g.DriverVersion != driverVersion) {
			continue
		}
		if !slices.Contains(g.Scopes, reqScope) {
			continue
		}
		for _, r := range g.AllowedTargets {
			if r.Kind != interaction.TargetWindow || strings.TrimSpace(r.AppID) == "" || strings.TrimSpace(r.WindowID) == "" || r.WindowID == "*" {
				continue
			}
			if hintApp := strings.TrimSpace(target.AppID); hintApp != "" && !strings.EqualFold(r.AppID, hintApp) {
				continue
			}
			if hintTitle := strings.TrimSpace(target.WindowTitle); hintTitle != "" && strings.TrimSpace(r.WindowTitlePrefix) != "" {
				if !strings.HasPrefix(hintTitle, r.WindowTitlePrefix) && !strings.HasPrefix(r.WindowTitlePrefix, hintTitle) {
					continue
				}
			}
			if matchedID != "" && matchedID != g.GrantID {
				return ""
			}
			matchedID = g.GrantID
		}
	}
	return matchedID
}

func hasLiveGrantID(grants []interaction.Grant, grantID string) bool {
	for _, g := range grants {
		if g.GrantID == grantID {
			return true
		}
	}
	return false
}

func buildSiteGrantHint(drv *uiprotocol.InteractionDriverStatus, reqScope interaction.Scope, target interaction.TargetRef) *uiprotocol.ChatActionGrantHint {
	prefix := ""
	if u, err := url.Parse(target.URL); err == nil && u.Path != "" && u.Path != "/" {
		clean := path.Clean(u.Path)
		if strings.HasPrefix(clean, "/") && !strings.Contains(clean, "..") {
			prefix = clean
		}
	}
	return &uiprotocol.ChatActionGrantHint{
		DriverID:      drv.ID,
		DriverVersion: drv.Version,
		RequiredScope: string(reqScope),
		AllowedTargets: []uiprotocol.InteractionTargetScopeRule{
			{
				Kind:       uiprotocol.InteractionTargetSite,
				SiteOrigin: target.SiteOrigin,
				PathPrefix: prefix,
			},
		},
	}
}

func buildActionGoalCandidates(goals []goalbook.Goal) []uiprotocol.ChatActionGoalCandidate {
	out := make([]uiprotocol.ChatActionGoalCandidate, 0, len(goals))
	for _, g := range goals {
		out = append(out, uiprotocol.ChatActionGoalCandidate{
			GoalID:       g.ID,
			GoalRevision: g.Revision,
			Title:        interaction.SanitizeSummary(g.Title),
			Status:       string(g.Status),
		})
	}
	return out
}

func buildEmptyProjectGoalDraft(src *conversation.ActionOffer, runID, stepID string) *uiprotocol.ChatActionGoalDraftInfo {
	title := strings.TrimSpace(src.Title)
	if title == "" {
		title = deriveActionGoalTitle(src.Requirement, src.Action)
	}
	title = interaction.SanitizeSummary(title)
	objective := interaction.SanitizeSummary(src.Requirement)
	acceptance := []string{src.Expected.Summary}
	if len(src.Expected.Assertions) > 0 {
		acceptance = append(acceptance, fmt.Sprintf("附带 %d 项结构化核验断言（批准执行后由受控驱动核对）", len(src.Expected.Assertions)))
	}
	return &uiprotocol.ChatActionGoalDraftInfo{
		TopicTitle:   interaction.SanitizeSummary("受控动作：" + title),
		TopicSummary: objective,
		Draft: uiprotocol.GoalStartDraft{
			Title:       title,
			Objective:   objective,
			Constraints: []string{"受控动作仅在用户显式授予作用域权限并单次批准后执行", "无需绑定编程套件或预置演示客服"},
			Acceptance:  acceptance,
			Note:        "由主对话受控动作提议自动起草；经 ui.board.apply 创建持久议题与目标后即可授权并提交动作提案。",
		},
		RequiresSuiteBinding: false,
		SuggestedCreateFunc:  uiprotocol.FuncBoardApply,
		SuggestedTopicAction: uiprotocol.BoardActionCreateTopic,
		SuggestedGoalAction:  uiprotocol.BoardActionCreateGoal,
		RunID:                runID,
		StepID:               stepID,
		Guidance:             "当前空工程尚无活动目标；界面可直接按本草稿调用 ui.board.apply 建立持久议题与目标（无需绑定编程套件或预置演示客服），再完成范围授权并提交 ui.interaction.propose。",
	}
}

func deriveActionGoalTitle(requirement string, action interaction.ActionKind) string {
	s := strings.TrimSpace(requirement)
	runes := []rune(s)
	if len(runes) == 0 {
		return fmt.Sprintf("受控动作（%s）", action)
	}
	if len(runes) > 36 {
		return string(runes[:36]) + "…"
	}
	return s
}

// computeInteractionActionParamsDigest 复用与 interaction 引擎一致的参数摘要口径：
// 对输入文本仅记录 SHA-256 与字符长度，绝不将明文写入日志、回执或持久化文件。
func computeInteractionActionParamsDigest(action interaction.ActionKind, controlID string, params interaction.ActionParams) string {
	digestPayload := struct {
		Action     interaction.ActionKind `json:"action"`
		ControlID  string                 `json:"control_id,omitempty"`
		TextHash   string                 `json:"text_hash,omitempty"`
		TextLen    int                    `json:"text_len,omitempty"`
		ClearFirst bool                   `json:"clear_first,omitempty"`
		URL        string                 `json:"url,omitempty"`
		Attribute  string                 `json:"attribute,omitempty"`
		Region     *interaction.Region    `json:"region,omitempty"`
		MaxBytes   int                    `json:"max_bytes,omitempty"`
		TimeoutMS  int                    `json:"timeout_ms,omitempty"`
	}{
		Action:     action,
		ControlID:  strings.TrimSpace(controlID),
		ClearFirst: params.ClearFirst,
		URL:        strings.TrimSpace(params.URL),
		Attribute:  strings.TrimSpace(params.Attribute),
		Region:     params.Region,
		MaxBytes:   params.MaxBytes,
		TimeoutMS:  params.TimeoutMS,
	}
	if params.Text != "" {
		sum := sha256.Sum256([]byte(params.Text))
		digestPayload.TextHash = hex.EncodeToString(sum[:])
		digestPayload.TextLen = len([]rune(params.Text))
	}
	raw, _ := json.Marshal(digestPayload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func buildChatActionPreview(
	action interaction.ActionKind,
	target interaction.TargetRef,
	control interaction.ControlRef,
	params interaction.ActionParams,
	expected interaction.ExpectedOutcome,
) (paramsDigest, paramsSummary string, preview uiprotocol.InteractionImpactPreview) {
	paramsDigest = computeInteractionActionParamsDigest(action, control.ControlID, params)

	inputPreview := ""
	switch action {
	case interaction.ActionInput:
		runeCount := len([]rune(params.Text))
		paramsSummary = fmt.Sprintf("input(control=%s, chars=%d, clear=%t, digest=%s)", control.ControlID, runeCount, params.ClearFirst, paramsDigest[:12])
		inputPreview = fmt.Sprintf("定向输入非敏感文本（%d 字符，摘要 %s）", runeCount, paramsDigest[:12])
	case interaction.ActionClick:
		paramsSummary = fmt.Sprintf("click(control=%s)", control.ControlID)
	case interaction.ActionNavigate:
		paramsSummary = fmt.Sprintf("navigate(url=%s)", interaction.SanitizeSummary(params.URL))
	case interaction.ActionScreenshot:
		if params.Region != nil {
			paramsSummary = fmt.Sprintf("screenshot(region=%d,%d,%dx%d)", params.Region.X, params.Region.Y, params.Region.Width, params.Region.Height)
		} else {
			paramsSummary = "screenshot(target_scope)"
		}
	case interaction.ActionRead:
		paramsSummary = fmt.Sprintf("read(control=%s, attr=%s)", control.ControlID, params.Attribute)
	case interaction.ActionVerify:
		paramsSummary = fmt.Sprintf("verify(control=%s, assertions=%d)", control.ControlID, len(expected.Assertions))
	}

	targetLabel := formatChatActionTargetLabel(target)
	controlLabel := formatChatActionControlLabel(control)
	sideEffect := action.DefaultSideEffectLevel()
	irreversibleNote := "只读或截图操作不会改写目标状态；截图按目标私有保存且受独立权限控制。"
	if sideEffect == interaction.SideEffectStateChange {
		irreversibleNote = "外部交互动作一旦送达目标即可能产生外部副作用，引擎不承诺自动撤销已生效动作。"
	}

	preview = uiprotocol.InteractionImpactPreview{
		Title:            fmt.Sprintf("受控动作确认：%s", action),
		Summary:          interaction.SanitizeSummary(fmt.Sprintf("将在 %s 上执行 %s；预期：%s", targetLabel, paramsSummary, expected.Summary)),
		TargetLabel:      targetLabel,
		ControlLabel:     controlLabel,
		ActionSummary:    paramsSummary,
		InputPreview:     inputPreview,
		SideEffectLevel:  string(sideEffect),
		IrreversibleNote: irreversibleNote,
	}
	return paramsDigest, paramsSummary, preview
}

func formatChatActionTargetLabel(t interaction.TargetRef) string {
	switch t.Kind {
	case interaction.TargetSite:
		if t.URL != "" {
			return interaction.SanitizeSummary(t.URL)
		}
		return interaction.SanitizeSummary(t.SiteOrigin)
	case interaction.TargetWindow:
		switch {
		case t.AppID != "" && t.WindowID != "" && t.WindowTitle != "":
			return interaction.SanitizeSummary(fmt.Sprintf("app=%s window=%s (%s)", t.AppID, t.WindowID, t.WindowTitle))
		case t.AppID != "" && t.WindowID != "":
			return interaction.SanitizeSummary(fmt.Sprintf("app=%s window=%s", t.AppID, t.WindowID))
		case t.AppID != "" && t.WindowTitle != "":
			return interaction.SanitizeSummary(fmt.Sprintf("app=%s（待选窗绑定：%s）", t.AppID, t.WindowTitle))
		case t.WindowTitle != "":
			return interaction.SanitizeSummary(fmt.Sprintf("桌面窗口（待选窗绑定：%s）", t.WindowTitle))
		default:
			return "桌面窗口（待选窗绑定）"
		}
	default:
		return "unknown"
	}
}

func formatChatActionControlLabel(c interaction.ControlRef) string {
	if c.ControlID == "" {
		return ""
	}
	if c.Label != "" {
		return interaction.SanitizeSummary(fmt.Sprintf("%s (%s/%s)", c.ControlID, c.Role, c.Label))
	}
	if c.Role != "" {
		return interaction.SanitizeSummary(fmt.Sprintf("%s (%s)", c.ControlID, c.Role))
	}
	return c.ControlID
}

func computeChatActionOfferRevision(o *uiprotocol.ChatActionOffer) string {
	payload := struct {
		WorkspaceID       string                                `json:"workspace_id"`
		BackendInstanceID string                                `json:"backend_instance_id"`
		ConversationRef   string                                `json:"conversation_ref"`
		OfferID           string                                `json:"offer_id"`
		CommandID         string                                `json:"command_id"`
		GoalID            string                                `json:"goal_id"`
		GoalRevision      uint64                                `json:"goal_revision"`
		RunID             string                                `json:"run_id"`
		StepID            string                                `json:"step_id"`
		TTLSeconds        int                                   `json:"ttl_seconds"`
		DriverID          string                                `json:"driver_id"`
		DriverVersion     string                                `json:"driver_version"`
		DriverInstanceID  string                                `json:"driver_instance_id"`
		MatchedGrantID    string                                `json:"matched_grant_id"`
		Target            uiprotocol.InteractionTargetRef       `json:"target"`
		Control           uiprotocol.InteractionControlRef      `json:"control"`
		Action            string                                `json:"action"`
		ParamsDigest      string                                `json:"params_digest"`
		Expected          uiprotocol.InteractionExpectedOutcome `json:"expected"`
		Readiness         string                                `json:"readiness"`
	}{
		WorkspaceID:       o.WorkspaceID,
		BackendInstanceID: o.BackendInstanceID,
		ConversationRef:   o.ConversationRef,
		OfferID:           o.OfferID,
		CommandID:         o.CommandID,
		GoalID:            o.GoalID,
		GoalRevision:      o.GoalRevision,
		RunID:             o.RunID,
		StepID:            o.StepID,
		TTLSeconds:        o.TTLSeconds,
		DriverID:          o.DriverID,
		DriverVersion:     o.DriverVersion,
		DriverInstanceID:  o.DriverInstanceID,
		MatchedGrantID:    o.MatchedGrantID,
		Target:            o.Target,
		Control:           o.Control,
		Action:            o.Action,
		ParamsDigest:      o.ParamsDigest,
		Expected:          o.Expected,
		Readiness:         o.Readiness,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return "actrev-" + hex.EncodeToString(sum[:12])
}

// --- ActionOffer 绑定校验、防篡改与脱敏消费回执 ---

func (s *Service) actionOfferLockKey(offerID string) string {
	return s.interactionRootDir() + "\x00" + strings.TrimSpace(offerID)
}

func normalizeActionOfferRef(in *uiprotocol.ChatActionOfferRef) *uiprotocol.ChatActionOfferRef {
	if in == nil {
		return nil
	}
	return &uiprotocol.ChatActionOfferRef{
		OfferID:           strings.TrimSpace(in.OfferID),
		WorkspaceID:       strings.TrimSpace(in.WorkspaceID),
		BackendInstanceID: strings.TrimSpace(in.BackendInstanceID),
		ConversationRef:   strings.TrimSpace(in.ConversationRef),
		CommandID:         strings.TrimSpace(in.CommandID),
		OfferRevision:     strings.TrimSpace(in.OfferRevision),
		GoalID:            strings.TrimSpace(in.GoalID),
	}
}

func validActionOfferRefToken(s string, maxLen int) bool {
	if s == "" || len(s) > maxLen || strings.Contains(s, "..") || strings.ContainsAny(s, "/\\\x00\r\n\t") {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func (s *Service) validateActionOfferRefStatic(ref *uiprotocol.ChatActionOfferRef, goalID string) *uiprotocol.Problem {
	if ref == nil {
		return nil
	}
	if !validActionOfferRefToken(ref.OfferID, 160) ||
		!validActionOfferRefToken(ref.WorkspaceID, 160) ||
		!validActionOfferRefToken(ref.BackendInstanceID, 160) ||
		!validActionOfferRefToken(ref.ConversationRef, 160) ||
		!validActionOfferRefToken(ref.CommandID, conversation.CommandIDMaxLen) ||
		!validActionOfferRefToken(ref.OfferRevision, 160) ||
		!validActionOfferRefToken(ref.GoalID, 160) {
		return problem(uiprotocol.CodeInvalidArgument, "action_offer 绑定引用缺少必填字段或格式不合法。", false)
	}
	if ref.WorkspaceID != s.boardWorkspaceID() {
		return problem(uiprotocol.CodeConflict, "动作提议绑定的工作空间与当前后台不一致，请刷新后重新确认。", false)
	}
	if ref.BackendInstanceID != s.instanceID {
		return problem(uiprotocol.CodeBackendChanged, "动作提议所属的后台实例与当前实例不一致，请在新实例重新获取提议或由用户重新确认。", false)
	}
	if ref.GoalID != goalID {
		return problem(uiprotocol.CodePlanMismatch, "动作提议绑定的目标归属与本次提案 goal_id 不一致，拒绝跨目标提交。", false)
	}
	return nil
}

func actionOfferNotReadyProblem(proj *uiprotocol.ChatActionOffer) *uiprotocol.Problem {
	switch proj.Readiness {
	case uiprotocol.ChatActionOfferStale:
		return problem(uiprotocol.CodePlanStale, "受控动作提议绑定的目标、驱动或授权状态已变化，旧提议已失效，请重新发起确认。", false)
	case uiprotocol.ChatActionOfferNeedsGrant:
		return problem(uiprotocol.CodeAccessDenied, "当前目标尚未获得该受控动作所需的有效授权，请先在受信界面完成授权并刷新提议。", false)
	case uiprotocol.ChatActionOfferDriverUnavailable:
		return problem(uiprotocol.CodeCapabilityUnavailable, "目标受控动作驱动当前不可用或已停用，无法提交该提议。", false)
	case uiprotocol.ChatActionOfferBlocked:
		return problem(uiprotocol.CodeAccessDenied, "该受控动作提议违反安全边界或工作区处于只读模式，已阻止。", false)
	default:
		return problem(uiprotocol.CodeInvalidState, "受控动作提议的前置目标或澄清条件尚未就绪，请完成后刷新提议。", false)
	}
}

func verifyActionOfferProposalMatch(
	args uiprotocol.InteractionProposeArgs,
	rawRunID, rawStepID, paramsDigest string,
	proj *uiprotocol.ChatActionOffer,
) *uiprotocol.Problem {
	mismatch := func(reason string) *uiprotocol.Problem {
		return problem(uiprotocol.CodePlanMismatch, "提案参数与已核验的受控动作提议不一致（"+reason+"），禁止篡改提议参数；如需修改请重新确认或手工提交提案。", false)
	}
	if rawRunID != proj.RunID || rawStepID != proj.StepID {
		return mismatch("run_id 或 step_id 不符")
	}
	if strings.TrimSpace(args.DriverID) != proj.DriverID || strings.TrimSpace(args.DriverVersion) != proj.DriverVersion {
		return mismatch("驱动标识或版本不符")
	}
	if strings.TrimSpace(args.Action) != proj.Action {
		return mismatch("动作类型不符")
	}
	if args.TTLSeconds != proj.TTLSeconds {
		return mismatch("提案有效期 ttl_seconds 不符")
	}
	if !interactionTargetsEqual(args.Target, proj.Target) {
		return mismatch("目标对象不符")
	}
	if !interactionControlsEqual(args.Control, proj.Control) {
		return mismatch("控件引用不符")
	}
	if paramsDigest != proj.ParamsDigest || !interactionParamsEqual(args.Params, proj.Params) {
		return mismatch("动作参数或参数摘要不符")
	}
	if !interactionExpectedEqual(args.Expected, proj.Expected) {
		return mismatch("预期结果或断言不符")
	}
	return nil
}

func interactionTargetsEqual(a, b uiprotocol.InteractionTargetRef) bool {
	return a.Kind == b.Kind &&
		a.ContextID == b.ContextID &&
		a.SiteOrigin == b.SiteOrigin &&
		a.URL == b.URL &&
		a.AppID == b.AppID &&
		a.ProcessID == b.ProcessID &&
		a.WindowID == b.WindowID &&
		a.WindowTitle == b.WindowTitle &&
		a.ObservationRef.ObservationID == b.ObservationRef.ObservationID &&
		a.ObservationRef.Revision == b.ObservationRef.Revision &&
		a.ObservationRef.Digest == b.ObservationRef.Digest &&
		a.ObservationRef.ObservedAt.Equal(b.ObservationRef.ObservedAt)
}

func interactionControlsEqual(a, b uiprotocol.InteractionControlRef) bool {
	return a.ControlID == b.ControlID &&
		a.Role == b.Role &&
		a.Locator == b.Locator &&
		a.Label == b.Label &&
		a.Sensitive == b.Sensitive
}

func interactionParamsEqual(a, b uiprotocol.InteractionActionParams) bool {
	if a.Text != b.Text || a.Sensitive != b.Sensitive || a.ClearFirst != b.ClearFirst ||
		a.URL != b.URL || a.Attribute != b.Attribute || a.FullScreen != b.FullScreen ||
		a.MaxBytes != b.MaxBytes || a.TimeoutMS != b.TimeoutMS {
		return false
	}
	if (a.Region == nil) != (b.Region == nil) {
		return false
	}
	if a.Region != nil && *a.Region != *b.Region {
		return false
	}
	return true
}

func interactionExpectedEqual(a, b uiprotocol.InteractionExpectedOutcome) bool {
	if a.Summary != b.Summary || len(a.Assertions) != len(b.Assertions) {
		return false
	}
	for i := range a.Assertions {
		if a.Assertions[i] != b.Assertions[i] {
			return false
		}
	}
	return true
}

func (s *Service) isActionOfferConsumed(offerID string) (bool, *uiprotocol.Problem) {
	oid := strings.TrimSpace(offerID)
	if oid == "" {
		return false, nil
	}
	if s.interactionCmds != nil {
		if _, ok := s.interactionCmds.lookupConsumedOffer(oid, ""); ok {
			return true, nil
		}
	}
	_, ok, prob := s.loadActionOfferReceipt(oid, "")
	return ok, prob
}

func (s *Service) lookupActionOfferReceipt(offerID, cmdID string) (actionOfferReceipt, bool, bool, *uiprotocol.Problem) {
	if s.interactionCmds != nil {
		if rec, ok := s.interactionCmds.lookupConsumedOffer(offerID, cmdID); ok {
			return rec, true, false, nil
		}
	}
	rec, ok, prob := s.loadActionOfferReceipt(offerID, cmdID)
	return rec, ok, ok, prob
}

// loadActionOfferReceipt 只读查询已持久化的脱敏动作提议消费回执；文件尚不存在时不产生任何磁盘写入。
func (s *Service) loadActionOfferReceipt(offerID, cmdID string) (actionOfferReceipt, bool, *uiprotocol.Problem) {
	oid := strings.TrimSpace(offerID)
	cid := strings.TrimSpace(cmdID)
	if oid == "" && cid == "" {
		return actionOfferReceipt{}, false, nil
	}
	dir := s.interactionRootDir()
	unlock := actionOfferReceiptLocks.lock(dir)
	defer unlock()

	statePath := filepath.Join(dir, actionOfferReceiptFileName)
	fi, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return actionOfferReceipt{}, false, nil
	}
	if err != nil {
		return actionOfferReceipt{}, false, problem(uiprotocol.CodeInternal, "读取动作提议消费回执失败。", false)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > actionOfferReceiptMaxBytes {
		return actionOfferReceipt{}, false, problem(uiprotocol.CodeInternal, "本地动作提议消费回执文件异常或已损坏。", false)
	}

	lockPath := filepath.Join(dir, actionOfferReceiptLockName)
	if fiLock, lockStatErr := os.Lstat(lockPath); lockStatErr == nil && fiLock.Mode()&fs.ModeSymlink != 0 {
		return actionOfferReceipt{}, false, problem(uiprotocol.CodeInternal, "本地动作提议消费回执锁文件异常。", false)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return actionOfferReceipt{}, false, problem(uiprotocol.CodeInternal, "打开动作提议消费回执锁失败。", false)
	}
	defer func() { _ = lf.Close() }()
	if err := filelock.LockShared(lf); err != nil {
		return actionOfferReceipt{}, false, problem(uiprotocol.CodeInternal, "锁定动作提议消费回执失败。", false)
	}
	defer func() { _ = filelock.Unlock(lf) }()

	data, err := readActionOfferReceiptFile(statePath)
	if err != nil {
		return actionOfferReceipt{}, false, problem(uiprotocol.CodeInternal, "本地动作提议消费回执文件已损坏或版本不兼容。", false)
	}
	if oid != "" {
		if rec, ok := data.ByOffer[oid]; ok {
			return rec, true, nil
		}
	}
	if cid != "" {
		if mappedOfferID, ok := data.ByCommand[cid]; ok {
			if rec, ok2 := data.ByOffer[mappedOfferID]; ok2 {
				return rec, true, nil
			}
		}
	}
	return actionOfferReceipt{}, false, nil
}

func (s *Service) saveActionOfferReceipt(rec actionOfferReceipt) *uiprotocol.Problem {
	dir := s.interactionRootDir()
	unlock := actionOfferReceiptLocks.lock(dir)
	defer unlock()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return problem(uiprotocol.CodeInternal, "初始化动作提议消费回执目录失败。", false)
	}
	_ = os.Chmod(dir, 0o700)

	lockPath := filepath.Join(dir, actionOfferReceiptLockName)
	if fi, err := os.Lstat(lockPath); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return problem(uiprotocol.CodeInternal, "本地动作提议消费回执锁文件异常。", false)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return problem(uiprotocol.CodeInternal, "打开动作提议消费回执锁失败。", false)
	}
	defer func() { _ = lf.Close() }()
	if err := filelock.LockExclusive(lf); err != nil {
		return problem(uiprotocol.CodeInternal, "锁定动作提议消费回执失败。", false)
	}
	defer func() { _ = filelock.Unlock(lf) }()

	statePath := filepath.Join(dir, actionOfferReceiptFileName)
	data, err := readActionOfferReceiptFile(statePath)
	if err != nil {
		return problem(uiprotocol.CodeInternal, "本地动作提议消费回执文件已损坏或版本不兼容。", false)
	}
	if data.ByOffer == nil {
		data.ByOffer = map[string]actionOfferReceipt{}
	}
	if data.ByCommand == nil {
		data.ByCommand = map[string]string{}
	}
	if _, exists := data.ByOffer[rec.OfferID]; !exists && len(data.ByOffer) >= actionOfferReceiptMaxEntries {
		evictOldestActionOfferReceipt(data.ByOffer, data.ByCommand)
	}
	data.SchemaVersion = actionOfferReceiptSchemaVersion
	data.ByOffer[rec.OfferID] = rec
	data.ByCommand[rec.CommandID] = rec.OfferID

	if err := writeActionOfferReceiptFile(dir, statePath, data); err != nil {
		return problem(uiprotocol.CodeInternal, "写入动作提议消费回执失败。", false)
	}
	return nil
}

func evictOldestActionOfferReceipt(byOffer map[string]actionOfferReceipt, byCmd map[string]string) {
	oldestID := ""
	var oldestTS int64
	for id, rec := range byOffer {
		if oldestID == "" || rec.CreatedAtUnix < oldestTS || (rec.CreatedAtUnix == oldestTS && id < oldestID) {
			oldestID = id
			oldestTS = rec.CreatedAtUnix
		}
	}
	if oldestID != "" {
		if old, ok := byOffer[oldestID]; ok {
			if byCmd[old.CommandID] == oldestID {
				delete(byCmd, old.CommandID)
			}
			delete(byOffer, oldestID)
		}
	}
}

func readActionOfferReceiptFile(statePath string) (actionOfferReceiptFile, error) {
	fi, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return actionOfferReceiptFile{
			SchemaVersion: actionOfferReceiptSchemaVersion,
			ByOffer:       map[string]actionOfferReceipt{},
			ByCommand:     map[string]string{},
		}, nil
	}
	if err != nil {
		return actionOfferReceiptFile{}, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > actionOfferReceiptMaxBytes {
		return actionOfferReceiptFile{}, errors.New("invalid action offer receipt file")
	}
	f, err := os.Open(statePath)
	if err != nil {
		return actionOfferReceiptFile{}, err
	}
	defer func() { _ = f.Close() }()

	var out actionOfferReceiptFile
	dec := json.NewDecoder(io.LimitReader(f, actionOfferReceiptMaxBytes+1))
	if err := dec.Decode(&out); err != nil || dec.More() || out.SchemaVersion != actionOfferReceiptSchemaVersion || out.ByOffer == nil || out.ByCommand == nil {
		return actionOfferReceiptFile{}, errors.New("corrupt action offer receipts")
	}
	return out, nil
}

func writeActionOfferReceiptFile(dir, statePath string, data actionOfferReceiptFile) error {
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	if len(raw) > actionOfferReceiptMaxBytes {
		return errors.New("action offer receipt file exceeds size limit")
	}
	if fi, err := os.Lstat(statePath); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return errors.New("action offer receipt path is symlink")
	}
	tmp, err := os.CreateTemp(dir, "action-offer-receipts-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	closed, cleanup := false, true
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	closed = true
	if err := os.Rename(tmpName, statePath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func chatActionFromTarget(in interaction.TargetRef) uiprotocol.InteractionTargetRef {
	return uiprotocol.InteractionTargetRef{
		Kind:           string(in.Kind),
		ContextID:      in.ContextID,
		SiteOrigin:     in.SiteOrigin,
		URL:            in.URL,
		AppID:          in.AppID,
		ProcessID:      in.ProcessID,
		WindowID:       in.WindowID,
		WindowTitle:    in.WindowTitle,
		ObservationRef: fromInteractionObservationRef(in.ObservationRef),
	}
}

func chatActionFromControl(in interaction.ControlRef) uiprotocol.InteractionControlRef {
	return uiprotocol.InteractionControlRef{
		ControlID: in.ControlID,
		Role:      in.Role,
		Locator:   in.Locator,
		Label:     in.Label,
		Sensitive: in.Sensitive,
	}
}

func chatActionFromParams(in interaction.ActionParams) uiprotocol.InteractionActionParams {
	out := uiprotocol.InteractionActionParams{
		Text:       in.Text,
		Sensitive:  in.Sensitive,
		ClearFirst: in.ClearFirst,
		URL:        in.URL,
		Attribute:  in.Attribute,
		FullScreen: in.FullScreen,
		MaxBytes:   in.MaxBytes,
		TimeoutMS:  in.TimeoutMS,
	}
	if in.Region != nil {
		r := *in.Region
		out.Region = &uiprotocol.InteractionRegion{X: r.X, Y: r.Y, Width: r.Width, Height: r.Height}
	}
	return out
}

func chatActionFromExpected(in interaction.ExpectedOutcome) uiprotocol.InteractionExpectedOutcome {
	out := uiprotocol.InteractionExpectedOutcome{Summary: in.Summary}
	if len(in.Assertions) > 0 {
		out.Assertions = make([]uiprotocol.InteractionOutcomeAssertion, 0, len(in.Assertions))
		for _, a := range in.Assertions {
			out.Assertions = append(out.Assertions, uiprotocol.InteractionOutcomeAssertion{
				ID:            a.ID,
				Kind:          a.Kind,
				ControlID:     a.ControlID,
				ExpectedValue: a.ExpectedValue,
			})
		}
	}
	return out
}
