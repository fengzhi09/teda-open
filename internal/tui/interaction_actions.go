package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type interactionFieldSpec struct {
	key         interactionFieldKey
	label       string
	placeholder string
	value       string
	limit       int
}

var defaultInteractionActions = []string{
	uiprotocol.InteractionActionRead,
	uiprotocol.InteractionActionScreenshot,
	uiprotocol.InteractionActionClick,
	uiprotocol.InteractionActionInput,
	uiprotocol.InteractionActionNavigate,
	uiprotocol.InteractionActionVerify,
}

func (m *model) requireInteractionReady(actionName string) bool {
	it := &m.board.interaction
	if it.busy {
		it.notice = "已有操作正在等待回执，请勿连按或重复提交。"
		return false
	}
	if it.goalID == "" {
		it.notice = "当前未绑定目标，请先在看板中选中具体目标再执行" + actionName + "。"
		return false
	}
	return true
}

func (it *interactionState) preferredDriverIndex() int {
	for i, d := range it.data.Drivers {
		if d.Enabled && d.Available {
			return i
		}
	}
	return 0
}

func (it *interactionState) preferredDriverIndexForKind(kind string) (int, bool) {
	want := strings.ToLower(strings.TrimSpace(kind))
	for i, d := range it.data.Drivers {
		if d.Enabled && d.Available && strings.EqualFold(strings.TrimSpace(d.Kind), want) {
			return i, true
		}
	}
	for i, d := range it.data.Drivers {
		if strings.EqualFold(strings.TrimSpace(d.Kind), want) {
			return i, true
		}
	}
	return -1, false
}

func (it *interactionState) formDeliveryMode() string {
	if it.formDeliveryVerify == nil {
		return ""
	}
	return strings.TrimSpace(it.formDeliveryVerify.Mode)
}

func (it *interactionState) deliveryRegrantRecords(deliveryID string, deliveryVersion int) []interactionDeliveryRegrantRecord {
	if len(it.deliveryRegrants) == 0 {
		return nil
	}
	return it.deliveryRegrants[deliveryPreviewCacheKey(it.goalID, deliveryID, deliveryVersion)]
}

func (it *interactionState) recordDeliveryRegrant(key, grantID, receiptID string, mismatchAt time.Time) {
	key = strings.TrimSpace(key)
	grantID = strings.TrimSpace(grantID)
	if key == "" || grantID == "" {
		return
	}
	if it.deliveryRegrants == nil {
		it.deliveryRegrants = make(map[string][]interactionDeliveryRegrantRecord)
	}
	list := it.deliveryRegrants[key]
	for i := range list {
		if list[i].grantID == grantID {
			list[i].receiptID = receiptID
			list[i].mismatchAt = mismatchAt
			it.deliveryRegrants[key] = list
			return
		}
	}
	it.deliveryRegrants[key] = append(list, interactionDeliveryRegrantRecord{
		grantID:    grantID,
		receiptID:  receiptID,
		mismatchAt: mismatchAt,
	})
}

func (it *interactionState) postMismatchGrantForDelivery(
	v uiprotocol.InteractionDeliveryVerification,
	requiredScope string,
	driverID string,
	driverVersion string,
	target *uiprotocol.InteractionTargetRef,
) (*uiprotocol.InteractionGrant, bool) {
	return findPostMismatchDeliveryGrant(
		v,
		it.goalID,
		it.effectiveGoalRev(),
		it.data.GoalStatus,
		it.data.Grants,
		it.data.Drivers,
		it.data.Receipts,
		it.pendingRevokeGrantID(),
		it.deliveryRegrantRecords(v.DeliveryID, v.DeliveryVersion),
		requiredScope,
		driverID,
		driverVersion,
		target,
		interactionNow(),
	)
}

// canProposeDeliveryVerify 校验某条交付版本当前是否允许发起或提交新的外部核验提案：
// 已撤回、旧版、非 ready、已过时一律阻断；
// 已发生外部核验不一致（mismatch）时，仅当用户在失配后明确签发并持有覆盖本次动作/窗口的新有效授权时才放行，
// 绝不复用旧授权或自动重派。
func (it *interactionState) canProposeDeliveryVerify(
	v uiprotocol.InteractionDeliveryVerification,
	requiredScope string,
	driverID string,
	driverVersion string,
	target *uiprotocol.InteractionTargetRef,
) (bool, string) {
	if ok, reason := canGrantDeliveryVerify(v); !ok {
		return false, reason
	}
	if !isDeliveryVerificationMismatch(v) {
		return true, ""
	}
	if _, ok := it.postMismatchGrantForDelivery(v, requiredScope, driverID, driverVersion, target); ok {
		return true, ""
	}
	recID, _, _ := deliveryMismatchReference(v, it.data.Receipts)
	recRef := ""
	if recID != "" {
		recRef = fmt.Sprintf("（不一致回执:%s）", SafeText(recID))
	}
	if v.Mode == uiprotocol.InteractionDeliveryModePresalesPractice {
		return false, fmt.Sprintf("交付 %s v%d 已检测到外部证据不一致%s，旧授权已阻断；请先按 e 查看证据，确认后按 g 为具体练习窗口 (PracticeWindow=true) 重新授予新权限再发起提案。",
			SafeText(v.DeliveryID), v.DeliveryVersion, recRef)
	}
	if requiredScope != "" {
		return false, fmt.Sprintf("交付 %s v%d 已检测到外部证据不一致%s，旧授权后续动作已阻断；当前缺少失配后新授予的 %s 权限（禁止回退旧授权），请先按 g 重新授权后再提案。",
			SafeText(v.DeliveryID), v.DeliveryVersion, recRef, SafeText(requiredScope))
	}
	return false, fmt.Sprintf("交付 %s v%d 已检测到外部证据不一致%s，已停止同授权后续动作（禁止回滚历史交付或自动重派）；请先按 e 查看证据，确认后按 g 为本交付重新授予全新权限再发起新断言核验。",
		SafeText(v.DeliveryID), v.DeliveryVersion, recRef)
}

func (it *interactionState) upsertGrantSnapshot(g uiprotocol.InteractionGrant) {
	if strings.TrimSpace(g.GrantID) == "" {
		return
	}
	if it.goalID != "" && g.GoalID != "" && g.GoalID != it.goalID {
		return
	}
	for i := range it.data.Grants {
		if it.data.Grants[i].GrantID == g.GrantID {
			it.data.Grants[i] = g
			return
		}
	}
	it.data.Grants = append([]uiprotocol.InteractionGrant{g}, it.data.Grants...)
}

func (it *interactionState) upsertProposalSnapshot(p uiprotocol.InteractionProposal) {
	if strings.TrimSpace(p.ProposalID) == "" {
		return
	}
	if it.goalID != "" && p.GoalID != "" && p.GoalID != it.goalID {
		return
	}
	for i := range it.data.Proposals {
		if it.data.Proposals[i].ProposalID == p.ProposalID {
			it.data.Proposals[i] = p
			return
		}
	}
	it.data.Proposals = append([]uiprotocol.InteractionProposal{p}, it.data.Proposals...)
}

var interactionCodingPreviewAllowedActions = []string{
	uiprotocol.InteractionActionRead,
	uiprotocol.InteractionActionInput,
	uiprotocol.InteractionActionClick,
	uiprotocol.InteractionActionVerify,
	uiprotocol.InteractionActionScreenshot,
}

var interactionAssertKinds = []string{
	"",
	"control_text_contains",
	"control_text_equals",
}

func (it *interactionState) currentAssertKind() string {
	if it.formAssertKindIdx < 0 || it.formAssertKindIdx >= len(interactionAssertKinds) {
		return ""
	}
	return interactionAssertKinds[it.formAssertKindIdx]
}

func interactionAssertKindLabel(kind string) string {
	switch strings.TrimSpace(kind) {
	case "control_text_contains":
		return "控件文本包含 (control_text_contains)"
	case "control_text_equals":
		return "控件文本等于 (control_text_equals)"
	default:
		return "无结构化断言"
	}
}

func (it *interactionState) currentDriver() (uiprotocol.InteractionDriverStatus, bool) {
	if len(it.data.Drivers) == 0 {
		return uiprotocol.InteractionDriverStatus{}, false
	}
	idx := it.formDriverIdx % len(it.data.Drivers)
	if idx < 0 {
		idx = 0
	}
	return it.data.Drivers[idx], true
}

func (it *interactionState) allowedTargetKinds() []string {
	if d, ok := it.currentDriver(); ok {
		return interactionDriverTargetKinds(d.Kind)
	}
	return []string{uiprotocol.InteractionTargetSite, uiprotocol.InteractionTargetWindow}
}

func (it *interactionState) syncTargetKindForDriver() {
	allowed := it.allowedTargetKinds()
	if len(allowed) == 1 {
		if allowed[0] == uiprotocol.InteractionTargetWindow {
			it.formTargetIdx = 1
		} else {
			it.formTargetIdx = 0
		}
	}
}

func (it *interactionState) currentTargetKind() string {
	allowed := it.allowedTargetKinds()
	if len(allowed) == 1 {
		return allowed[0]
	}
	if it.formTargetIdx%2 == 1 {
		return uiprotocol.InteractionTargetWindow
	}
	return uiprotocol.InteractionTargetSite
}

func (it *interactionState) defaultScopeMaskForDriver() int {
	d, ok := it.currentDriver()
	if !ok || len(d.Scopes) == 0 {
		return 1
	}
	if slices.Contains(d.Scopes, uiprotocol.InteractionScopeObserve) {
		return 1
	}
	if slices.Contains(d.Scopes, uiprotocol.InteractionScopeScreenshot) {
		return 2
	}
	if slices.Contains(d.Scopes, uiprotocol.InteractionScopeInteract) {
		return 4
	}
	return 1
}

func (it *interactionState) availableActions() []string {
	mode := it.formDeliveryMode()
	if mode == uiprotocol.InteractionDeliveryModePresalesPractice {
		return []string{uiprotocol.InteractionActionInput}
	}
	var raw []string
	d, hasDriver := it.currentDriver()
	if hasDriver && len(d.Actions) > 0 {
		raw = d.Actions
	} else if len(it.data.Capabilities.SupportedActions) > 0 {
		raw = it.data.Capabilities.SupportedActions
	} else {
		raw = defaultInteractionActions
	}
	targetKind := it.currentTargetKind()
	out := make([]string, 0, len(raw))
	for _, act := range raw {
		reqScope, known := interactionRequiredScope(act)
		if !known {
			continue
		}
		if mode == uiprotocol.InteractionDeliveryModeCodingPreview && !slices.Contains(interactionCodingPreviewAllowedActions, act) {
			continue
		}
		if !interactionActionAllowedForTarget(act, targetKind) {
			continue
		}
		if hasDriver && len(d.Scopes) > 0 && !slices.Contains(d.Scopes, reqScope) {
			continue
		}
		if !slices.Contains(out, act) {
			out = append(out, act)
		}
	}
	return out
}

func (it *interactionState) clampActionIdx() {
	acts := it.availableActions()
	if len(acts) == 0 {
		it.formActionIdx = 0
		return
	}
	if it.formActionIdx < 0 || it.formActionIdx >= len(acts) {
		it.formActionIdx = 0
	}
}

func (it *interactionState) currentAction() string {
	acts := it.availableActions()
	if len(acts) == 0 {
		return ""
	}
	return acts[it.formActionIdx%len(acts)]
}

func (it *interactionState) selectedScopes() []string {
	var scopes []string
	if it.formScopeMask&1 != 0 {
		scopes = append(scopes, uiprotocol.InteractionScopeObserve)
	}
	if it.formScopeMask&2 != 0 {
		scopes = append(scopes, uiprotocol.InteractionScopeScreenshot)
	}
	if it.formScopeMask&4 != 0 {
		scopes = append(scopes, uiprotocol.InteractionScopeInteract)
	}
	return scopes
}

func isInteractionTransportErr(err error) bool {
	if err == nil {
		return false
	}
	var uerr *uiclient.Error
	return !errors.As(err, &uerr)
}

func (it *interactionState) finishWriteErr(actionName, cmdID string, err error) {
	it.finishWriteErrFor(actionName, cmdID, "", "", err)
}

func (it *interactionState) finishWriteErrFor(actionName, cmdID, cmdKind, targetID string, err error) {
	it.busy = false
	it.busyAction = ""
	if isInteractionTransportErr(err) {
		it.unknownCmdID = cmdID
		it.unknownCmdKind = cmdKind
		it.unknownTargetID = targetID
		it.errText = SafeText(err.Error())
		it.notice = fmt.Sprintf("%s请求(%s)失联或超时，结果不明，绝不自动重做；正在只读跟进，也可按 Ctrl+R 刷新或对回执按 c 只读核对。",
			actionName, SafeText(cmdID))
		return
	}
	it.errText = SafeText(err.Error())
	it.notice = fmt.Sprintf("%s未完成：%s", actionName, it.errText)
}

func initInteractionFields(specs []interactionFieldSpec) []interactionField {
	fields := make([]interactionField, len(specs))
	for i, sp := range specs {
		in := newBoardInput(sp.placeholder, sp.limit)
		in.SetValue(sp.value)
		fields[i] = interactionField{key: sp.key, label: sp.label, input: in}
	}
	if len(fields) > 0 {
		fields[0].input.Focus()
	}
	return fields
}

func (it *interactionState) fieldIndex(key interactionFieldKey) int {
	for i := range it.formFields {
		if it.formFields[i].key == key {
			return i
		}
	}
	return -1
}

func (it *interactionState) fieldValue(key interactionFieldKey) string {
	idx := it.fieldIndex(key)
	if idx < 0 {
		return ""
	}
	return it.formFields[idx].input.Value()
}

func (it *interactionState) setFieldValue(key interactionFieldKey, val string) {
	idx := it.fieldIndex(key)
	if idx < 0 {
		return
	}
	it.formFields[idx].input.SetValue(val)
}

func (it *interactionState) snapshotFieldValues() map[interactionFieldKey]string {
	if len(it.formFields) == 0 {
		return nil
	}
	out := make(map[interactionFieldKey]string, len(it.formFields))
	for i := range it.formFields {
		out[it.formFields[i].key] = it.formFields[i].input.Value()
	}
	return out
}

func (it *interactionState) focusFormField(idx int) {
	if len(it.formFields) == 0 {
		it.formIdx = 0
		return
	}
	if idx < 0 {
		idx = len(it.formFields) - 1
	}
	if idx >= len(it.formFields) {
		idx = 0
	}
	for i := range it.formFields {
		if i == idx {
			it.formFields[i].input.Focus()
		} else {
			it.formFields[i].input.Blur()
		}
	}
	it.formIdx = idx
}

// blockSensitiveDraft 在检测到敏感秘密、凭据或敏感控件时立即清空全部表单输入并锁定草稿，
// 阻止本次提交及后续重发，引导用户改用专用凭据入口。
func (it *interactionState) blockSensitiveDraft(reason string) {
	for i := range it.formFields {
		it.formFields[i].input.SetValue("")
		it.formFields[i].input.Blur()
	}
	it.formBoundProcessID = 0
	it.formBindingIdx = -1
	it.formSensitiveBlocked = true
	it.formSensitiveReason = reason
	it.errText = reason
	it.notice = fmt.Sprintf("%s（已清空输入并锁定草稿，禁止提交或重发；请按 Esc 退出。%s）",
		reason, interactionCredentialHint)
}

func (it *interactionState) scanAllFieldsForCredentials() (string, bool) {
	for i := range it.formFields {
		f := it.formFields[i]
		if containsInteractionCredential(f.input.Value()) {
			return fmt.Sprintf("字段「%s」疑似包含密码、令牌或凭据", f.label), true
		}
	}
	return "", false
}

// reliableBindingsFor 从当前目标已有提案与有效授权中提取可靠站点/窗口绑定；
// 窗口绑定严格要求存在显式且非通配符的 AppID 与 WindowID，绝不将模糊标题当作窗口身份。
func (it *interactionState) reliableBindingsFor(driverID, targetKind string) []interactionTargetBinding {
	var out []interactionTargetBinding

	findWindowIdx := func(appID, windowID, ctxID string) int {
		for i, b := range out {
			if b.appID == appID && b.windowID == windowID {
				if ctxID == "" || b.contextID == "" || b.contextID == ctxID {
					return i
				}
			}
		}
		return -1
	}
	findSiteIdx := func(origin, ctxID string) int {
		for i, b := range out {
			if b.siteOrigin == origin && b.contextID == ctxID {
				return i
			}
		}
		return -1
	}

	switch targetKind {
	case uiprotocol.InteractionTargetWindow:
		now := interactionNow()
		// 先收集当前目标已生效的练习窗口授权规则，便于准确标识每个窗口绑定是否获准作为练习窗口。
		isGrantedPracticeWindow := func(appID, winID string, pid int, title string) bool {
			for _, g := range it.data.Grants {
				if !it.evaluateGrantAt(g, now).effective {
					continue
				}
				if driverID != "" && g.DriverID != driverID {
					continue
				}
				if !slices.Contains(g.Scopes, uiprotocol.InteractionScopeInteract) {
					continue
				}
				for _, r := range g.AllowedTargets {
					if r.Kind != uiprotocol.InteractionTargetWindow || !r.PracticeWindow {
						continue
					}
					if r.AppID != appID {
						continue
					}
					if r.WindowID != "" && r.WindowID != winID {
						continue
					}
					if r.ProcessID > 0 && pid > 0 && r.ProcessID != pid {
						continue
					}
					if r.WindowTitlePrefix != "" && title != "" && !strings.HasPrefix(title, r.WindowTitlePrefix) {
						continue
					}
					return true
				}
			}
			return false
		}

		// 0. 优先纳入后台当前实例返回的受信原生窗口绑定 (BoundTargets)，带完整 ContextID / PID / WindowID。
		for _, bt := range it.data.BoundTargets {
			if bt.Kind != uiprotocol.InteractionTargetWindow {
				continue
			}
			appID, err1 := validateInteractionID(bt.AppID, "app_id")
			winID, err2 := validateInteractionWindowID(bt.WindowID)
			if err1 != nil || err2 != nil {
				continue
			}
			ctxID := strings.TrimSpace(bt.ContextID)
			if ctxID != "" {
				if normCtx, err := validateInteractionID(ctxID, "context_id"); err == nil {
					ctxID = normCtx
				} else {
					ctxID = ""
				}
			}
			practice := isGrantedPracticeWindow(appID, winID, bt.ProcessID, strings.TrimSpace(bt.WindowTitle))
			if idx := findWindowIdx(appID, winID, ctxID); idx >= 0 {
				if out[idx].contextID == "" && ctxID != "" {
					out[idx].contextID = ctxID
				}
				if out[idx].processID <= 0 && bt.ProcessID > 0 {
					out[idx].processID = bt.ProcessID
				}
				if out[idx].windowTitle == "" && bt.WindowTitle != "" {
					out[idx].windowTitle = strings.TrimSpace(bt.WindowTitle)
				}
				if practice {
					out[idx].practiceWindow = true
				}
				continue
			}
			out = append(out, interactionTargetBinding{
				kind:           uiprotocol.InteractionTargetWindow,
				driverID:       driverID,
				contextID:      ctxID,
				appID:          appID,
				windowID:       winID,
				processID:      bt.ProcessID,
				windowTitle:    strings.TrimSpace(bt.WindowTitle),
				practiceWindow: practice,
				source:         "受信绑定",
			})
		}

		// 1. 从已有提案中提取含精确 WindowID 与 ContextID 的窗口绑定。
		for _, p := range it.data.Proposals {
			if driverID != "" && p.DriverID != driverID {
				continue
			}
			if p.Target.Kind != uiprotocol.InteractionTargetWindow {
				continue
			}
			appID, err1 := validateInteractionID(p.Target.AppID, "app_id")
			winID, err2 := validateInteractionWindowID(p.Target.WindowID)
			if err1 != nil || err2 != nil {
				continue
			}
			ctxID := strings.TrimSpace(p.Target.ContextID)
			if ctxID != "" {
				if normCtx, err := validateInteractionID(ctxID, "context_id"); err == nil {
					ctxID = normCtx
				} else {
					ctxID = ""
				}
			}
			practice := isGrantedPracticeWindow(appID, winID, p.Target.ProcessID, strings.TrimSpace(p.Target.WindowTitle))
			if idx := findWindowIdx(appID, winID, ctxID); idx >= 0 {
				if out[idx].contextID == "" && ctxID != "" {
					out[idx].contextID = ctxID
				}
				if out[idx].processID <= 0 && p.Target.ProcessID > 0 {
					out[idx].processID = p.Target.ProcessID
				}
				if out[idx].windowTitle == "" && p.Target.WindowTitle != "" {
					out[idx].windowTitle = p.Target.WindowTitle
				}
				if practice {
					out[idx].practiceWindow = true
				}
				continue
			}
			out = append(out, interactionTargetBinding{
				kind:           uiprotocol.InteractionTargetWindow,
				driverID:       p.DriverID,
				contextID:      ctxID,
				appID:          appID,
				windowID:       winID,
				processID:      p.Target.ProcessID,
				windowTitle:    strings.TrimSpace(p.Target.WindowTitle),
				practiceWindow: practice,
				source:         "提案 " + p.ProposalID,
			})
		}
		// 2. 再从当前生效授权规则中提取显式绑定 WindowID 的窗口规则（仅含标题前缀的规则不视为可靠窗口身份）。
		for _, g := range it.data.Grants {
			if !it.evaluateGrantAt(g, now).effective {
				continue
			}
			if driverID != "" && g.DriverID != driverID {
				continue
			}
			hasInteract := slices.Contains(g.Scopes, uiprotocol.InteractionScopeInteract)
			for _, r := range g.AllowedTargets {
				if r.Kind != uiprotocol.InteractionTargetWindow {
					continue
				}
				appID, err1 := validateInteractionID(r.AppID, "app_id")
				winID, err2 := validateInteractionWindowID(r.WindowID)
				if err1 != nil || err2 != nil {
					continue
				}
				practice := r.PracticeWindow && hasInteract
				if idx := findWindowIdx(appID, winID, ""); idx >= 0 {
					if out[idx].processID <= 0 && r.ProcessID > 0 {
						out[idx].processID = r.ProcessID
					}
					if out[idx].windowTitle == "" && r.WindowTitlePrefix != "" {
						out[idx].windowTitle = r.WindowTitlePrefix
					}
					if practice {
						out[idx].practiceWindow = true
					}
					continue
				}
				out = append(out, interactionTargetBinding{
					kind:           uiprotocol.InteractionTargetWindow,
					driverID:       g.DriverID,
					appID:          appID,
					windowID:       winID,
					processID:      r.ProcessID,
					windowTitle:    strings.TrimSpace(r.WindowTitlePrefix),
					practiceWindow: practice,
					source:         "授权 " + g.GrantID,
				})
			}
		}

	case uiprotocol.InteractionTargetSite:
		for _, p := range it.data.Proposals {
			if driverID != "" && p.DriverID != driverID {
				continue
			}
			if p.Target.Kind != uiprotocol.InteractionTargetSite {
				continue
			}
			origin := strings.TrimSpace(p.Target.SiteOrigin)
			normURL := strings.TrimSpace(p.Target.URL)
			if normURL != "" {
				if o, u, sens, err := validateAndNormalizeInteractionURL(normURL); err == nil && !sens {
					origin, normURL = o, u
				} else {
					continue
				}
			} else if origin != "" {
				if o, sens, err := validateAndNormalizeInteractionOrigin(origin); err == nil && !sens {
					origin, normURL = o, o+"/"
				} else {
					continue
				}
			} else {
				continue
			}
			ctxID := strings.TrimSpace(p.Target.ContextID)
			if ctxID != "" {
				if normCtx, err := validateInteractionID(ctxID, "context_id"); err == nil {
					ctxID = normCtx
				} else {
					ctxID = ""
				}
			}
			if findSiteIdx(origin, ctxID) >= 0 {
				continue
			}
			out = append(out, interactionTargetBinding{
				kind:       uiprotocol.InteractionTargetSite,
				driverID:   p.DriverID,
				contextID:  ctxID,
				siteOrigin: origin,
				url:        normURL,
				pathPrefix: "/",
				source:     "提案 " + p.ProposalID,
			})
		}
		now := interactionNow()
		for _, g := range it.data.Grants {
			if !it.evaluateGrantAt(g, now).effective {
				continue
			}
			if driverID != "" && g.DriverID != driverID {
				continue
			}
			for _, r := range g.AllowedTargets {
				if r.Kind != uiprotocol.InteractionTargetSite {
					continue
				}
				origin, sens, err := validateAndNormalizeInteractionOrigin(r.SiteOrigin)
				if err != nil || sens {
					continue
				}
				prefix, psens, perr := validateInteractionPathPrefix(r.PathPrefix)
				if perr != nil || psens {
					prefix = "/"
				}
				if prefix == "" {
					prefix = "/"
				}
				ctxID := it.uniqueBrowserContextID(driverID, origin)
				if findSiteIdx(origin, ctxID) >= 0 {
					continue
				}
				out = append(out, interactionTargetBinding{
					kind:       uiprotocol.InteractionTargetSite,
					driverID:   g.DriverID,
					contextID:  ctxID,
					siteOrigin: origin,
					url:        origin + prefix,
					pathPrefix: prefix,
					source:     "授权 " + g.GrantID,
				})
			}
		}
	}
	return out
}

func (it *interactionState) browserContextIDsForOrigin(driverID, origin string) []string {
	var out []string
	for _, p := range it.data.Proposals {
		if driverID != "" && p.DriverID != driverID {
			continue
		}
		if p.Target.Kind != uiprotocol.InteractionTargetSite {
			continue
		}
		ctxID := strings.TrimSpace(p.Target.ContextID)
		if ctxID == "" {
			continue
		}
		if _, err := validateInteractionID(ctxID, "context_id"); err != nil {
			continue
		}
		pOrigin := strings.TrimSpace(p.Target.SiteOrigin)
		if pOrigin != "" {
			if norm, sens, err := validateAndNormalizeInteractionOrigin(pOrigin); err == nil && !sens {
				pOrigin = norm
			}
		} else if p.Target.URL != "" {
			if norm, _, sens, err := validateAndNormalizeInteractionURL(p.Target.URL); err == nil && !sens {
				pOrigin = norm
			}
		}
		if pOrigin != origin {
			continue
		}
		if !slices.Contains(out, ctxID) {
			out = append(out, ctxID)
		}
	}
	return out
}

func (it *interactionState) uniqueBrowserContextID(driverID, origin string) string {
	ids := it.browserContextIDsForOrigin(driverID, origin)
	if len(ids) == 1 {
		return ids[0]
	}
	return ""
}

func (it *interactionState) refreshFormBindings() {
	d, ok := it.currentDriver()
	driverID := ""
	if ok {
		driverID = d.ID
	}
	all := it.reliableBindingsFor(driverID, it.currentTargetKind())
	// 客服草稿填入练习窗口提案严格只列出已标记 PracticeWindow=true 的练习窗口候选，防止误选普通窗口；
	// 若当前交付版本处于外部核验不一致状态，则只允许列出已获失配后全新练习窗口授权的候选。
	if it.sub == interactionScreenProposeForm && it.formDeliveryMode() == uiprotocol.InteractionDeliveryModePresalesPractice {
		requirePostMismatch := it.formDeliveryVerify != nil && isDeliveryVerificationMismatch(*it.formDeliveryVerify)
		drvVer := ""
		if ok {
			drvVer = d.Version
		}
		filtered := make([]interactionTargetBinding, 0, len(all))
		for _, b := range all {
			if !b.practiceWindow {
				continue
			}
			if requirePostMismatch {
				target := uiprotocol.InteractionTargetRef{
					Kind:        uiprotocol.InteractionTargetWindow,
					AppID:       b.appID,
					WindowID:    b.windowID,
					ProcessID:   b.processID,
					WindowTitle: b.windowTitle,
				}
				if _, okGrant := it.postMismatchGrantForDelivery(*it.formDeliveryVerify, uiprotocol.InteractionScopeInteract, driverID, drvVer, &target); !okGrant {
					continue
				}
			}
			filtered = append(filtered, b)
		}
		all = filtered
	}
	it.formBindings = all
	if it.formBindingIdx >= len(it.formBindings) {
		it.formBindingIdx = -1
		it.formBoundProcessID = 0
	}
}

func (it *interactionState) collectSafeControlsForForm() []uiprotocol.InteractionControlRef {
	mode := it.formDeliveryMode()
	var out []uiprotocol.InteractionControlRef
	seen := map[string]struct{}{}
	add := func(c uiprotocol.InteractionControlRef) {
		cid := strings.TrimSpace(c.ControlID)
		loc := strings.TrimSpace(c.Locator)
		if cid == "" && loc == "" {
			return
		}
		if sens, _ := isSensitiveInteractionControl(c); sens {
			return
		}
		if isUnsafeInteractionLocator(loc) {
			return
		}
		if mode == uiprotocol.InteractionDeliveryModeCodingPreview {
			if bad, _ := isDisallowedCodingPreviewControl(c); bad {
				return
			}
		} else if mode == uiprotocol.InteractionDeliveryModePresalesPractice {
			if bad, _ := isDisallowedPresalesPracticeControl(c); bad {
				return
			}
		}
		key := cid + "|" + loc
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		out = append(out, uiprotocol.InteractionControlRef{
			ControlID: cid,
			Role:      strings.TrimSpace(c.Role),
			Locator:   loc,
			Label:     strings.TrimSpace(c.Label),
		})
	}
	if it.formDeliveryVerify != nil && len(it.cachedSafeControls) > 0 {
		dk := deliveryPreviewCacheKey(it.goalID, it.formDeliveryVerify.DeliveryID, it.formDeliveryVerify.DeliveryVersion)
		for _, c := range it.cachedSafeControls[dk] {
			add(c)
		}
	}
	if len(it.cachedSafeControls) > 0 {
		for _, c := range it.cachedSafeControls[strings.TrimSpace(it.goalID)] {
			add(c)
		}
	}
	d, hasDriver := it.currentDriver()
	for _, p := range it.data.Proposals {
		if hasDriver && p.DriverID != d.ID {
			continue
		}
		if it.formDeliveryVerify != nil && p.Delivery != nil {
			if p.Delivery.DeliveryID != it.formDeliveryVerify.DeliveryID || p.Delivery.DeliveryVersion != it.formDeliveryVerify.DeliveryVersion {
				continue
			}
		}
		add(p.Control)
	}
	return out
}

func (it *interactionState) refreshFormSafeControls() {
	it.formSafeControls = it.collectSafeControlsForForm()
	if it.formSafeControlIdx >= len(it.formSafeControls) {
		it.formSafeControlIdx = -1
	}
}

func (it *interactionState) applyFormSafeControl(idx int) {
	if idx < 0 || idx >= len(it.formSafeControls) {
		it.formSafeControlIdx = -1
		return
	}
	c := it.formSafeControls[idx]
	it.formSafeControlIdx = idx
	it.setFieldValue(interactionFieldControlID, c.ControlID)
	it.setFieldValue(interactionFieldControlRole, c.Role)
	it.setFieldValue(interactionFieldControlLocator, c.Locator)
	it.setFieldValue(interactionFieldControlLabel, c.Label)
}

func (it *interactionState) cycleFormSafeControl() {
	if len(it.formSafeControls) == 0 {
		it.notice = "当前尚无已缓存的受信安全控件候选；可先执行只读观察 (read) 并查看证据以解析安全控件，或手动填写安全控件编号。"
		return
	}
	next := it.formSafeControlIdx + 1
	if next >= len(it.formSafeControls) {
		next = 0
	}
	it.applyFormSafeControl(next)
	it.notice = fmt.Sprintf("已选择受信安全控件 (%d/%d)：%s。",
		next+1, len(it.formSafeControls), SafeText(formatInteractionControl(it.formSafeControls[next])))
}

func (it *interactionState) rememberDeliveryPreviewPath(deliveryID string, deliveryVersion int, previewPath string) {
	previewPath = strings.TrimSpace(previewPath)
	if previewPath == "" || strings.TrimSpace(deliveryID) == "" || deliveryVersion <= 0 {
		return
	}
	if it.lastPreviewPaths == nil {
		it.lastPreviewPaths = map[string]string{}
	}
	it.lastPreviewPaths[deliveryPreviewCacheKey(it.goalID, deliveryID, deliveryVersion)] = previewPath
}

func (it *interactionState) rememberedDeliveryPreviewPath(deliveryID string, deliveryVersion int) string {
	if len(it.lastPreviewPaths) > 0 {
		if p := strings.TrimSpace(it.lastPreviewPaths[deliveryPreviewCacheKey(it.goalID, deliveryID, deliveryVersion)]); p != "" {
			return p
		}
	}
	// 回退从已有同交付版本提案/回执中读取服务端确认的相对 PreviewPath。
	for i := len(it.data.Proposals) - 1; i >= 0; i-- {
		p := it.data.Proposals[i]
		if p.Delivery != nil && p.Delivery.DeliveryID == deliveryID && p.Delivery.DeliveryVersion == deliveryVersion && strings.TrimSpace(p.Delivery.PreviewPath) != "" {
			return strings.TrimSpace(p.Delivery.PreviewPath)
		}
	}
	for i := len(it.data.Receipts) - 1; i >= 0; i-- {
		r := it.data.Receipts[i]
		if r.Delivery != nil && r.Delivery.DeliveryID == deliveryID && r.Delivery.DeliveryVersion == deliveryVersion && strings.TrimSpace(r.Delivery.PreviewPath) != "" {
			return strings.TrimSpace(r.Delivery.PreviewPath)
		}
	}
	return ""
}

func (it *interactionState) applyFormBinding(idx int) {
	if idx < 0 || idx >= len(it.formBindings) {
		it.formBindingIdx = -1
		it.formBoundProcessID = 0
		return
	}
	b := it.formBindings[idx]
	it.formBindingIdx = idx
	if b.kind == uiprotocol.InteractionTargetWindow {
		it.setFieldValue(interactionFieldAppID, b.appID)
		it.setFieldValue(interactionFieldWindowID, b.windowID)
		it.setFieldValue(interactionFieldContextID, b.contextID)
		it.setFieldValue(interactionFieldWindowTitle, b.windowTitle)
		it.setFieldValue(interactionFieldWindowTitlePref, b.windowTitle)
		it.formBoundProcessID = b.processID
	} else {
		it.setFieldValue(interactionFieldSiteOrigin, b.siteOrigin)
		it.setFieldValue(interactionFieldSiteURL, b.url)
		it.setFieldValue(interactionFieldPathPrefix, firstNonEmpty(b.pathPrefix, "/"))
		it.setFieldValue(interactionFieldContextID, b.contextID)
		it.formBoundProcessID = 0
	}
}

func (it *interactionState) cycleFormBinding() {
	if len(it.formBindings) == 0 {
		if it.currentTargetKind() == uiprotocol.InteractionTargetWindow {
			it.notice = "当前目标尚无可靠的已登记窗口绑定候选，请手动输入精确 AppID、WindowID 与 ContextID（禁止用标题代替窗口ID）。"
		} else {
			it.notice = "当前目标尚无已知站点/浏览器上下文绑定候选，请手动填写站点来源。"
		}
		return
	}
	next := it.formBindingIdx + 1
	if next >= len(it.formBindings) {
		next = 0
	}
	it.applyFormBinding(next)
	it.notice = fmt.Sprintf("已选择可靠绑定 (%d/%d)：%s。", next+1, len(it.formBindings), formatInteractionBinding(it.formBindings[next]))
}

func (it *interactionState) syncBoundSelectionAfterEdit() {
	if it.formBindingIdx < 0 || it.formBindingIdx >= len(it.formBindings) {
		return
	}
	b := it.formBindings[it.formBindingIdx]
	if b.kind == uiprotocol.InteractionTargetWindow {
		if strings.TrimSpace(it.fieldValue(interactionFieldAppID)) != b.appID ||
			strings.TrimSpace(it.fieldValue(interactionFieldWindowID)) != b.windowID {
			it.formBindingIdx = -1
			it.formBoundProcessID = 0
		}
	}
}

func formatInteractionBinding(b interactionTargetBinding) string {
	if b.kind == uiprotocol.InteractionTargetWindow {
		var parts []string
		parts = append(parts, "app="+SafeText(b.appID))
		parts = append(parts, "win="+SafeText(b.windowID))
		if b.contextID != "" {
			parts = append(parts, "ctx="+SafeText(b.contextID))
		}
		if b.processID > 0 {
			parts = append(parts, fmt.Sprintf("pid=%d", b.processID))
		}
		if b.windowTitle != "" {
			parts = append(parts, "「"+SafeText(b.windowTitle)+"」")
		}
		if b.practiceWindow {
			parts = append(parts, "[练习窗口]")
		}
		return strings.Join(parts, " ") + " [" + SafeText(b.source) + "]"
	}
	s := SafeText(firstNonEmpty(b.url, b.siteOrigin))
	if b.contextID != "" {
		s += " ctx=" + SafeText(b.contextID)
	}
	return s + " [" + SafeText(b.source) + "]"
}

// --- 授权表单 ---

func (it *interactionState) cycleFormDriver() bool {
	n := len(it.data.Drivers)
	if n == 0 {
		return false
	}
	wantKind := ""
	switch it.formDeliveryMode() {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		wantKind = "browser"
	case uiprotocol.InteractionDeliveryModePresalesPractice:
		wantKind = "desktop"
	}
	if wantKind == "" {
		it.formDriverIdx = (it.formDriverIdx + 1) % n
		return true
	}
	for step := 1; step <= n; step++ {
		cand := (it.formDriverIdx + step) % n
		if strings.EqualFold(strings.TrimSpace(it.data.Drivers[cand].Kind), wantKind) {
			if cand == it.formDriverIdx {
				if wantKind == "browser" {
					it.notice = "编程商品卡预览核验仅支持浏览器驱动，暂无其他浏览器驱动可切换（按 Ctrl+V 可切回普通独立模式）。"
				} else {
					it.notice = "客服练习窗口核验仅支持桌面驱动，暂无其他桌面驱动可切换（按 Ctrl+V 可切回普通独立模式）。"
				}
				return false
			}
			it.formDriverIdx = cand
			return true
		}
	}
	return false
}

func (m *model) openInteractionGrantForm() tea.Cmd {
	if !m.requireInteractionReady("授权") {
		return nil
	}
	it := &m.board.interaction
	if len(it.data.Drivers) == 0 {
		it.notice = "当前无可用驱动，无法授予工具范围。"
		return nil
	}
	it.formDriverIdx = it.preferredDriverIndex()
	it.formScopeMask = it.defaultScopeMaskForDriver()
	it.formTargetIdx = 0
	it.formPracticeWindow = false
	it.formDeliveryVerify = nil
	it.formRegrantConfirmed = false
	it.formRegrantReceiptID = ""
	it.formSensitiveBlocked = false
	it.formSensitiveReason = ""
	it.formBindingIdx = -1
	it.formBoundProcessID = 0
	it.formScrollY = 0
	it.syncTargetKindForDriver()
	it.rebuildGrantFields(false)
	if it.currentTargetKind() == uiprotocol.InteractionTargetWindow && len(it.formBindings) > 0 {
		it.applyFormBinding(0)
	}
	it.sub = interactionScreenGrantForm
	it.notice = "请通过结构化表单设置授权范围（TTL 最长 24 小时 / 86400 秒，无需手写 JSON）。"
	return textinput.Blink
}

func (m *model) openInteractionGrantFormForSelectedDelivery() tea.Cmd {
	if !m.requireInteractionReady("交付核验授权") {
		return nil
	}
	it := &m.board.interaction
	v, ok := it.selectedDeliveryVerification()
	if !ok {
		it.notice = "当前目标尚无可核验的交付记录，可按 1-4 切区发起普通独立授权。"
		return nil
	}
	return m.openInteractionGrantFormForDelivery(v)
}

func (m *model) openInteractionDeliveryRegrantConfirm(v uiprotocol.InteractionDeliveryVerification) tea.Cmd {
	it := &m.board.interaction
	recID, mismatchAt, mismatchReason := deliveryMismatchReference(v, it.data.Receipts)
	summary := []string{
		fmt.Sprintf("交付对象：%s v%d（模式:%s · 原状态:%s）",
			SafeText(v.DeliveryID), v.DeliveryVersion,
			interactionDeliveryModeLabel(v.Mode),
			interactionDeliveryRawStatusLabel(v.DeliveryStatus)),
	}
	if recID != "" {
		recLine := fmt.Sprintf("绑定不一致回执：%s", SafeText(recID))
		if !mismatchAt.IsZero() {
			recLine += "（发生于 " + formatInteractionTime(mismatchAt) + "）"
		}
		summary = append(summary, recLine)
	}
	summary = append(summary, "不一致原因："+SafeText(mismatchReason))
	if len(v.EvidenceIDs) > 0 {
		summary = append(summary, fmt.Sprintf("关联只读证据：%d 条（若尚未查看，请按 Esc 返回交付区按 e 查看证据后再重新授权）。", len(v.EvidenceIDs)))
	}
	if v.Mode == uiprotocol.InteractionDeliveryModePresalesPractice {
		summary = append(summary, "窗口边界：新授权仍须显式指定精确 AppID、WindowID 与练习窗口标记 (PracticeWindow=true)，严禁对普通窗口或发送控件放行。")
	}
	summary = append(summary,
		"安全边界：确认后仅打开同交付同版本的全新授权表单，绝不自动重派或重放任何动作，也不会覆盖历史不一致回执或原套件交付历史。",
		"复验要求：新授权生效后仍须逐条提交新提案并人工单次批准；无业务断言的单步成功不会将状态提示为验证通过。",
	)
	it.confirm = &interactionConfirmSpec{
		kind:            interactionConfirmDeliveryRegrant,
		title:           fmt.Sprintf("确认核验不一致后重新授权 · %s v%d", SafeText(v.DeliveryID), v.DeliveryVersion),
		summary:         summary,
		deliveryID:      v.DeliveryID,
		deliveryVersion: v.DeliveryVersion,
		deliveryMode:    v.Mode,
		receiptID:       recID,
	}
	it.confirmScrollY = 0
	it.sub = interactionScreenConfirm
	it.notice = fmt.Sprintf("交付 %s v%d 存在外部核验不一致；请核对绑定回执与原因后按 y/Enter 进入全新授权表单，或按 n/Esc 取消。",
		SafeText(v.DeliveryID), v.DeliveryVersion)
	return nil
}

func (m *model) openInteractionGrantFormForDelivery(v uiprotocol.InteractionDeliveryVerification) tea.Cmd {
	it := &m.board.interaction
	if ok, reason := canGrantDeliveryVerify(v); !ok {
		it.notice = reason
		return nil
	}
	if len(it.data.Drivers) == 0 {
		it.notice = "当前无可用驱动，无法授予交付核验权限。"
		return nil
	}
	if isDeliveryVerificationMismatch(v) {
		return m.openInteractionDeliveryRegrantConfirm(v)
	}
	return m.openInteractionGrantFormForDeliveryDirect(v, false, "")
}

func (m *model) openInteractionGrantFormForDeliveryDirect(
	v uiprotocol.InteractionDeliveryVerification,
	regrantConfirmed bool,
	regrantReceiptID string,
) tea.Cmd {
	it := &m.board.interaction
	if ok, reason := canGrantDeliveryVerify(v); !ok {
		it.notice = reason
		return nil
	}
	if len(it.data.Drivers) == 0 {
		it.notice = "当前无可用驱动，无法授予交付核验权限。"
		return nil
	}
	cp := v
	switch v.Mode {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		drvIdx, found := it.preferredDriverIndexForKind("browser")
		if !found {
			it.notice = "当前无可用浏览器驱动，无法授予编程商品卡预览核验权限。"
			return nil
		}
		it.formDriverIdx = drvIdx
		it.formTargetIdx = 0
		it.formPracticeWindow = false
		it.formDeliveryVerify = &cp
		it.formRegrantConfirmed = regrantConfirmed
		it.formRegrantReceiptID = regrantReceiptID
		it.formScopeMask = 1 | 4 // 默认 observe + interact，支持读取、交互、点击与回读
		if d, ok := it.currentDriver(); ok && len(d.Scopes) > 0 {
			mask := 0
			if slices.Contains(d.Scopes, uiprotocol.InteractionScopeObserve) {
				mask |= 1
			}
			if slices.Contains(d.Scopes, uiprotocol.InteractionScopeInteract) {
				mask |= 4
			}
			if mask == 0 {
				mask = it.defaultScopeMaskForDriver()
			}
			it.formScopeMask = mask
		}
		it.formSensitiveBlocked = false
		it.formSensitiveReason = ""
		it.formBindingIdx = -1
		it.formBoundProcessID = 0
		it.formScrollY = 0
		it.rebuildGrantFields(false)
		it.sub = interactionScreenGrantForm
		if regrantConfirmed {
			it.notice = fmt.Sprintf("核对后重新授权：已绑定编程交付 %s v%d（服务端派生站点，不自动重派、保留不一致历史）；核对作用域后按 Enter 授予新权限。",
				SafeText(v.DeliveryID), v.DeliveryVersion)
		} else {
			it.notice = fmt.Sprintf("已绑定编程交付 %s v%d（站点范围由服务端从独立副本派生，无需且不可填写 URL）；核对作用域与相对路径后按 Enter 授权。",
				SafeText(v.DeliveryID), v.DeliveryVersion)
		}
		return textinput.Blink

	case uiprotocol.InteractionDeliveryModePresalesPractice:
		drvIdx, found := it.preferredDriverIndexForKind("desktop")
		if !found {
			it.notice = "当前无可用桌面驱动，无法授予客服练习窗口权限。"
			return nil
		}
		it.formDriverIdx = drvIdx
		it.formTargetIdx = 1
		it.formPracticeWindow = true
		it.formDeliveryVerify = &cp
		it.formRegrantConfirmed = regrantConfirmed
		it.formRegrantReceiptID = regrantReceiptID
		it.formScopeMask = 1 | 4 // observe + interact
		if d, ok := it.currentDriver(); ok && len(d.Scopes) > 0 {
			mask := 0
			if slices.Contains(d.Scopes, uiprotocol.InteractionScopeObserve) {
				mask |= 1
			}
			if slices.Contains(d.Scopes, uiprotocol.InteractionScopeInteract) {
				mask |= 4
			}
			if mask == 0 {
				mask = it.defaultScopeMaskForDriver()
			}
			it.formScopeMask = mask
		}
		it.formSensitiveBlocked = false
		it.formSensitiveReason = ""
		it.formBindingIdx = -1
		it.formBoundProcessID = 0
		it.formScrollY = 0
		it.rebuildGrantFields(false)
		if len(it.formBindings) == 1 {
			it.applyFormBinding(0)
		}
		it.sub = interactionScreenGrantForm
		if regrantConfirmed {
			it.notice = fmt.Sprintf("核对后重新授权：为客服草稿 %s v%d 显式授权具体练习窗口（PracticeWindow=true，不自动重派、保留不一致历史）；核对 AppID 与 WindowID 后按 Enter 授予。",
				SafeText(v.DeliveryID), v.DeliveryVersion)
		} else {
			it.notice = fmt.Sprintf("为客服草稿 %s v%d 显式授权具体练习窗口（PracticeWindow=true，仅允许填充对客草稿，严禁发送）；请核对精确 AppID 与 WindowID 后按 Enter 授予。",
				SafeText(v.DeliveryID), v.DeliveryVersion)
		}
		return textinput.Blink
	default:
		it.notice = fmt.Sprintf("不支持的交付核验模式 %q。", SafeText(v.Mode))
		return nil
	}
}

func (it *interactionState) rebuildGrantFields(preserve bool) {
	var saved map[interactionFieldKey]string
	var prevKey interactionFieldKey
	if preserve {
		saved = it.snapshotFieldValues()
		if it.formIdx >= 0 && it.formIdx < len(it.formFields) {
			prevKey = it.formFields[it.formIdx].key
		}
	}
	var specs []interactionFieldSpec
	if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModeCodingPreview {
		defaultPath := ""
		if it.formDeliveryVerify != nil {
			defaultPath = it.rememberedDeliveryPreviewPath(it.formDeliveryVerify.DeliveryID, it.formDeliveryVerify.DeliveryVersion)
		}
		specs = []interactionFieldSpec{
			{key: interactionFieldPreviewPath, label: "相对预览路径 (PreviewPath，可选，如 product-card.html；留空自动解析，禁止 URL 或 ..)", placeholder: "例如 product-card.html", value: defaultPath, limit: 200},
			{key: interactionFieldTTL, label: "有效期秒数 (TTL，必填，1-86400 秒 / 最长 24h)", placeholder: "600", value: "600", limit: 16},
		}
	} else if it.currentTargetKind() == uiprotocol.InteractionTargetSite {
		specs = []interactionFieldSpec{
			{key: interactionFieldSiteOrigin, label: "站点来源 (SiteOrigin，必填，如 https://example.test)", placeholder: "例如 https://example.test", limit: 200},
			{key: interactionFieldPathPrefix, label: "路径前缀 (PathPrefix，可选，以 / 开头)", placeholder: "例如 /docs", value: "/", limit: 200},
			{key: interactionFieldTTL, label: "有效期秒数 (TTL，必填，1-86400 秒 / 最长 24h)", placeholder: "600", value: "600", limit: 16},
		}
	} else {
		winLabel := "窗口编号 (WindowID，推荐精确绑定，禁止 * 或标题)"
		if it.formPracticeWindow {
			winLabel = "窗口编号 (WindowID，练习窗口必填精确窗口编号，禁止 * 或模糊标题)"
		}
		specs = []interactionFieldSpec{
			{key: interactionFieldAppID, label: "应用标识 (AppID，必填，禁止 *)", placeholder: "例如 app.demo", limit: 120},
			{key: interactionFieldWindowID, label: winLabel, placeholder: "例如 win-1 或 0x1a2b（按 Ctrl+B 选已绑定窗口）", limit: 120},
			{key: interactionFieldWindowTitlePref, label: "窗口标题前缀 (可选，仅作辅助限制)", placeholder: "例如 练习窗口", limit: 120},
			{key: interactionFieldTTL, label: "有效期秒数 (TTL，必填，1-86400 秒 / 最长 24h)", placeholder: "600", value: "600", limit: 16},
		}
	}
	it.formFields = initInteractionFields(specs)
	if preserve && len(saved) > 0 {
		for i := range it.formFields {
			if v, ok := saved[it.formFields[i].key]; ok {
				it.formFields[i].input.SetValue(v)
			}
		}
	}
	focusIdx := 0
	if prevKey != "" {
		if idx := it.fieldIndex(prevKey); idx >= 0 {
			focusIdx = idx
		}
	}
	it.focusFormField(focusIdx)
	it.refreshFormBindings()
}

func (m *model) handleInteractionGrantFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	key := msg.String()
	if key == "esc" {
		m.clearInteractionDrafts()
		it.sub = interactionScreenMain
		it.notice = "已取消授权表单并清空草稿，未提交。"
		return m, nil
	}
	if it.formSensitiveBlocked {
		it.notice = fmt.Sprintf("%s（已清空并锁定草稿，禁止提交或重发；请按 Esc 退出。%s）",
			it.formSensitiveReason, interactionCredentialHint)
		return m, nil
	}
	switch key {
	case "ctrl+s":
		it.blockSensitiveDraft("授权表单不支持敏感秘密输入，已拦截")
		return m, nil
	case "ctrl+v":
		if it.formDeliveryVerify != nil {
			it.formDeliveryVerify = nil
			it.formRegrantConfirmed = false
			it.formRegrantReceiptID = ""
			it.formPracticeWindow = false
			it.formBindingIdx = -1
			it.formBoundProcessID = 0
			it.rebuildGrantFields(false)
			it.notice = "已切换为普通独立授权模式（保留原独立动作路径）。"
			return m, nil
		}
		v, ok := it.latestGrantableDelivery()
		if !ok {
			it.notice = "当前目标没有可核验的最新有效交付（未产出、已撤回或已过时），请使用普通独立授权。"
			return m, nil
		}
		return m, m.openInteractionGrantFormForDelivery(v)
	case "ctrl+p":
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModeCodingPreview {
			it.notice = "编程商品卡预览授权为服务端派生站点范围，不支持练习窗口标记。"
			return m, nil
		}
		if it.currentTargetKind() != uiprotocol.InteractionTargetWindow {
			it.notice = "仅应用窗口 (window) 授权支持练习窗口标记 (PracticeWindow)；请先切到桌面驱动或窗口类型。"
			return m, nil
		}
		it.formPracticeWindow = !it.formPracticeWindow
		it.rebuildGrantFields(true)
		if it.formPracticeWindow {
			it.notice = "已显式开启练习窗口标记 (PracticeWindow=true)：必须填写精确 AppID 与 WindowID 并包含交互作用域 (F5/Alt+3)。"
		} else {
			it.notice = "已关闭练习窗口标记 (PracticeWindow=false)：该窗口将作为普通窗口授权（不可用于客服草稿练习填充）。"
		}
		return m, nil
	case "ctrl+d", "f2":
		if it.cycleFormDriver() {
			it.syncTargetKindForDriver()
			if it.currentTargetKind() != uiprotocol.InteractionTargetWindow {
				it.formPracticeWindow = false
			}
			it.formBindingIdx = -1
			it.formBoundProcessID = 0
			it.rebuildGrantFields(true)
			if it.currentTargetKind() == uiprotocol.InteractionTargetWindow &&
				strings.TrimSpace(it.fieldValue(interactionFieldWindowID)) == "" && len(it.formBindings) > 0 {
				it.applyFormBinding(0)
			}
		}
		return m, nil
	case "ctrl+t":
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModeCodingPreview {
			it.notice = "编程商品卡预览授权锁定为服务端派生站点范围，不可切换为窗口类型。"
			return m, nil
		}
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModePresalesPractice {
			it.notice = "客服练习窗口授权锁定为应用窗口目标 (window)，不可切换为站点类型。"
			return m, nil
		}
		if len(it.allowedTargetKinds()) <= 1 {
			if it.currentTargetKind() == uiprotocol.InteractionTargetWindow {
				it.notice = "当前桌面驱动仅支持应用窗口目标 (window)。"
			} else {
				it.notice = "当前浏览器驱动仅支持站点目标 (site)。"
			}
			return m, nil
		}
		it.formTargetIdx = (it.formTargetIdx + 1) % 2
		if it.currentTargetKind() != uiprotocol.InteractionTargetWindow {
			it.formPracticeWindow = false
		}
		it.formBindingIdx = -1
		it.formBoundProcessID = 0
		it.rebuildGrantFields(false)
		if it.currentTargetKind() == uiprotocol.InteractionTargetWindow && len(it.formBindings) > 0 {
			it.applyFormBinding(0)
		}
		return m, nil
	case "ctrl+b":
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModeCodingPreview {
			it.notice = "编程商品卡预览站点范围由服务端根据真实交付与独立副本派生，无需手动选择站点绑定。"
			return m, nil
		}
		it.cycleFormBinding()
		return m, nil
	case "f3", "alt+1":
		it.formScopeMask ^= 1
		return m, nil
	case "f4", "alt+2":
		it.formScopeMask ^= 2
		return m, nil
	case "f5", "alt+3":
		it.formScopeMask ^= 4
		return m, nil
	case "pgup":
		if len(it.formFields) > 0 {
			it.focusFormField(max(it.formIdx-2, 0))
		}
		return m, nil
	case "pgdown":
		if len(it.formFields) > 0 {
			it.focusFormField(min(it.formIdx+2, len(it.formFields)-1))
		}
		return m, nil
	case "tab", "down":
		it.focusFormField(it.formIdx + 1)
		return m, nil
	case "shift+tab", "up":
		it.focusFormField(it.formIdx - 1)
		return m, nil
	case "enter":
		return m, m.submitInteractionGrant()
	}
	if it.formIdx >= 0 && it.formIdx < len(it.formFields) {
		var cmd tea.Cmd
		it.formFields[it.formIdx].input, cmd = it.formFields[it.formIdx].input.Update(msg)
		it.syncBoundSelectionAfterEdit()
		return m, cmd
	}
	return m, nil
}

func (m *model) submitInteractionGrant() tea.Cmd {
	it := &m.board.interaction
	if it.formSensitiveBlocked {
		it.notice = fmt.Sprintf("%s（已清空并锁定草稿，禁止提交或重发；请按 Esc 退出。%s）",
			it.formSensitiveReason, interactionCredentialHint)
		return nil
	}
	if !m.requireInteractionReady("授权") {
		return nil
	}
	d, ok := it.currentDriver()
	if !ok {
		it.notice = "缺少可用驱动。"
		return nil
	}
	if !d.Enabled || !d.Available {
		it.notice = fmt.Sprintf("驱动 %s 当前已停用或不可用，请按 Ctrl+D 切换可用驱动。", SafeText(firstNonEmpty(d.Title, d.ID)))
		return nil
	}
	// 优先检测敏感凭据，命中即清空并锁定草稿，防止后续重发。
	if credReason, hit := it.scanAllFieldsForCredentials(); hit {
		it.blockSensitiveDraft(credReason)
		return nil
	}
	scopes := it.selectedScopes()
	if len(scopes) == 0 {
		it.notice = "请至少勾选一个作用域（按 F3/Alt+1 观察、F4/Alt+2 截图、F5/Alt+3 交互）。"
		return nil
	}
	if len(d.Scopes) > 0 {
		for _, sc := range scopes {
			if !slices.Contains(d.Scopes, sc) {
				it.notice = fmt.Sprintf("当前驱动 %s 不支持作用域 %s（支持：%s）。",
					SafeText(d.ID), SafeText(sc), strings.Join(d.Scopes, ","))
				return nil
			}
		}
	}

	rawTTL := strings.TrimSpace(it.fieldValue(interactionFieldTTL))
	ttl, ttlErr := strconv.Atoi(rawTTL)
	if ttlErr != nil || ttl <= 0 || ttl > interactionMaxGrantTTLSeconds {
		it.notice = fmt.Sprintf("授权有效期 (TTL) 必须为 1 至 %d 秒之间的整数（最长 24 小时）。", interactionMaxGrantTTLSeconds)
		return nil
	}

	// 若当前绑定了交付核验，提交前再对照最新快照复核该交付未撤回、未过时；
	// 若该交付存在外部核验不一致，必须经过显式确认且绑定的最新不一致回执未发生变化。
	var (
		regrantKey             string
		regrantReceiptID       string
		regrantMismatchAt      time.Time
		regrantDeliveryID      string
		regrantDeliveryVersion int
	)
	if it.formDeliveryVerify != nil {
		dv := *it.formDeliveryVerify
		live, found := findDeliveryVerification(it.data.DeliveryVerifications, dv.DeliveryID, dv.DeliveryVersion)
		if !found {
			it.notice = fmt.Sprintf("交付 %s v%d 已不在当前目标交付列表中，禁止提交授权。", SafeText(dv.DeliveryID), dv.DeliveryVersion)
			return nil
		}
		if ok, reason := canGrantDeliveryVerify(live); !ok {
			it.notice = reason
			return nil
		}
		if isDeliveryVerificationMismatch(live) {
			liveRecID, liveMismatchAt, _ := deliveryMismatchReference(live, it.data.Receipts)
			if !it.formRegrantConfirmed {
				it.notice = fmt.Sprintf("交付 %s v%d 已出现外部核验不一致（回执:%s），请先按 Esc 核对证据并重新按 g 确认后再签发新授权。",
					SafeText(live.DeliveryID), live.DeliveryVersion, SafeText(firstNonEmpty(liveRecID, "-")))
				return nil
			}
			if it.formRegrantReceiptID != "" && liveRecID != "" && liveRecID != it.formRegrantReceiptID {
				it.notice = fmt.Sprintf("交付 %s v%d 已出现更新的不一致回执 %s（原确认绑定 %s），请按 Esc 核对最新证据后重新按 g 确认。",
					SafeText(live.DeliveryID), live.DeliveryVersion, SafeText(liveRecID), SafeText(it.formRegrantReceiptID))
				return nil
			}
			regrantKey = deliveryPreviewCacheKey(it.goalID, live.DeliveryID, live.DeliveryVersion)
			regrantReceiptID = firstNonEmpty(liveRecID, it.formRegrantReceiptID)
			regrantMismatchAt = liveMismatchAt
			regrantDeliveryID = live.DeliveryID
			regrantDeliveryVersion = live.DeliveryVersion
		}
	}

	// 分支 1：编程商品卡预览交付核验授权 —— allowed_targets 严格留空，由服务端派生精确本站点范围。
	if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModeCodingPreview {
		if !strings.EqualFold(strings.TrimSpace(d.Kind), "browser") {
			it.notice = fmt.Sprintf("编程商品卡预览授权仅允许浏览器驱动，当前驱动 %s (%s) 不适用。", SafeText(d.ID), SafeText(d.Kind))
			return nil
		}
		normPath, sens, err := validateInteractionRelativePreviewPath(it.fieldValue(interactionFieldPreviewPath))
		if err != nil {
			if sens {
				it.blockSensitiveDraft("相对预览路径拦截：" + err.Error())
				return nil
			}
			it.notice = err.Error()
			return nil
		}
		dv := *it.formDeliveryVerify
		it.rememberDeliveryPreviewPath(dv.DeliveryID, dv.DeliveryVersion, normPath)

		cmdID := newInteractionCmdID("grant")
		args := uiprotocol.InteractionGrantArgs{
			InteractionCommandMeta: m.interactionCommandMeta(cmdID),
			ExpectedGoalRevision:   it.effectiveGoalRev(),
			DriverID:               d.ID,
			DriverVersion:          d.Version,
			Scopes:                 scopes,
			AllowedTargets:         nil, // 严格留空，由服务端从真实交付与独立副本派生精确本站点范围
			TTLSeconds:             ttl,
			DeliveryVerify: &uiprotocol.InteractionDeliveryVerifyRequest{
				Mode:            uiprotocol.InteractionDeliveryModeCodingPreview,
				DeliveryID:      dv.DeliveryID,
				DeliveryVersion: dv.DeliveryVersion,
				PreviewPath:     normPath,
			},
		}
		it.busy = true
		it.busyAction = "授予编程预览核验权限"
		it.lastCommandID = cmdID
		it.unknownCmdID = ""
		it.unknownCmdKind = ""
		it.unknownTargetID = ""
		m.bumpInteractionReadWatermark()
		m.clearInteractionDrafts()
		it.sub = interactionScreenMain

		client, expectedInst, _, boundGen := m.interactionBackend()
		return startInteractionRPC(&it.actCancel, &it.actGen, client,
			func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionGrantOut, error) {
				return c.InteractionGrant(ctx, args)
			},
			uiprotocol.FuncInteractionGrant, args,
			func(gen int, out uiprotocol.InteractionGrantOut, err error) tea.Msg {
				return interactionGrantMsg{
					gen:                    gen,
					boundGen:               boundGen,
					expectedInst:           expectedInst,
					cmdID:                  cmdID,
					regrantKey:             regrantKey,
					regrantReceiptID:       regrantReceiptID,
					regrantMismatchAt:      regrantMismatchAt,
					regrantDeliveryID:      regrantDeliveryID,
					regrantDeliveryVersion: regrantDeliveryVersion,
					out:                    out,
					err:                    err,
				}
			},
		)
	}

	targetKind := it.currentTargetKind()
	if !slices.Contains(interactionDriverTargetKinds(d.Kind), targetKind) {
		it.notice = fmt.Sprintf("驱动 %s (%s) 不支持 %s 类型授权目标。", SafeText(d.ID), SafeText(d.Kind), SafeText(targetKind))
		return nil
	}

	rule := uiprotocol.InteractionTargetScopeRule{Kind: targetKind}
	if targetKind == uiprotocol.InteractionTargetSite {
		origin, sens, err := validateAndNormalizeInteractionOrigin(it.fieldValue(interactionFieldSiteOrigin))
		if err != nil {
			if sens {
				it.blockSensitiveDraft("站点来源拦截：" + err.Error())
				return nil
			}
			it.notice = "站点来源无效：" + err.Error()
			return nil
		}
		prefix, psens, perr := validateInteractionPathPrefix(it.fieldValue(interactionFieldPathPrefix))
		if perr != nil {
			if psens {
				it.blockSensitiveDraft("路径前缀拦截：" + perr.Error())
				return nil
			}
			it.notice = perr.Error()
			return nil
		}
		rule.SiteOrigin = origin
		rule.PathPrefix = prefix
	} else {
		rawApp := strings.TrimSpace(it.fieldValue(interactionFieldAppID))
		rawWin := strings.TrimSpace(it.fieldValue(interactionFieldWindowID))
		rawTitlePref := strings.TrimSpace(it.fieldValue(interactionFieldWindowTitlePref))
		if sens, reason := isSensitiveWindowAppOrTitle(rawApp, rawTitlePref); sens {
			it.blockSensitiveDraft("拒绝授予敏感/认证窗口权限：" + reason)
			return nil
		}
		appID, err := validateInteractionID(rawApp, "应用标识 (AppID)")
		if err != nil {
			it.notice = err.Error()
			return nil
		}
		rule.AppID = appID
		if it.formPracticeWindow {
			if !slices.Contains(scopes, uiprotocol.InteractionScopeInteract) {
				it.notice = "练习窗口授权必须勾选交互作用域 (F5/Alt+3 interact)，才能将获准客服草稿填入该窗口。"
				return nil
			}
			if rawWin == "" {
				it.notice = "显式授权练习窗口 (PracticeWindow=true) 必须填写精确的窗口编号 (WindowID)，禁止仅靠模糊标题授权。"
				return nil
			}
		}
		if rawWin != "" {
			winID, err := validateInteractionWindowID(rawWin)
			if err != nil {
				it.notice = err.Error()
				return nil
			}
			rule.WindowID = winID
		}
		if it.formBoundProcessID > 0 && it.formBindingIdx >= 0 && it.formBindingIdx < len(it.formBindings) {
			b := it.formBindings[it.formBindingIdx]
			if b.appID == rule.AppID && b.windowID == rule.WindowID {
				rule.ProcessID = it.formBoundProcessID
			}
		}
		rule.WindowTitlePrefix = rawTitlePref
		rule.PracticeWindow = it.formPracticeWindow
	}

	cmdID := newInteractionCmdID("grant")
	args := uiprotocol.InteractionGrantArgs{
		InteractionCommandMeta: m.interactionCommandMeta(cmdID),
		ExpectedGoalRevision:   it.effectiveGoalRev(),
		DriverID:               d.ID,
		DriverVersion:          d.Version,
		Scopes:                 scopes,
		AllowedTargets:         []uiprotocol.InteractionTargetScopeRule{rule},
		TTLSeconds:             ttl,
	}
	it.busy = true
	it.busyAction = "授予工具权限"
	it.lastCommandID = cmdID
	it.unknownCmdID = ""
	it.unknownCmdKind = ""
	it.unknownTargetID = ""
	m.bumpInteractionReadWatermark()
	m.clearInteractionDrafts()
	it.sub = interactionScreenMain

	client, expectedInst, _, boundGen := m.interactionBackend()
	return startInteractionRPC(&it.actCancel, &it.actGen, client,
		func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionGrantOut, error) {
			return c.InteractionGrant(ctx, args)
		},
		uiprotocol.FuncInteractionGrant, args,
		func(gen int, out uiprotocol.InteractionGrantOut, err error) tea.Msg {
			return interactionGrantMsg{
				gen:                    gen,
				boundGen:               boundGen,
				expectedInst:           expectedInst,
				cmdID:                  cmdID,
				regrantKey:             regrantKey,
				regrantReceiptID:       regrantReceiptID,
				regrantMismatchAt:      regrantMismatchAt,
				regrantDeliveryID:      regrantDeliveryID,
				regrantDeliveryVersion: regrantDeliveryVersion,
				out:                    out,
				err:                    err,
			}
		},
	)
}

func (m *model) handleInteractionGrantMsg(msg interactionGrantMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	if msg.gen != it.actGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markInteractionBackendChanged()
			m.stopInteractionPolling()
			it.finishWriteErrFor("授权", msg.cmdID, "grant", "", msg.err)
			return m, nil
		}
		it.finishWriteErrFor("授权", msg.cmdID, "grant", "", msg.err)
		if !m.isInteractionScreenActive() {
			return m, nil
		}
		return m, m.scheduleInteractionPoll()
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, "", nil); bad {
		it.busy, it.busyAction = false, ""
		m.markInteractionBackendChanged()
		m.stopInteractionPolling()
		it.errText, it.notice = reason, reason
		return m, nil
	}
	m.bumpInteractionReadWatermark()
	it.busy, it.busyAction, it.errText = false, "", ""
	it.section = interactionSecGrants
	it.detailY = 0
	grantID := strings.TrimSpace(msg.out.Grant.GrantID)
	if msg.regrantKey != "" && grantID != "" {
		it.recordDeliveryRegrant(msg.regrantKey, grantID, msg.regrantReceiptID, msg.regrantMismatchAt)
	}
	if grantID != "" {
		it.upsertGrantSnapshot(msg.out.Grant)
		it.pendingSelectSection = interactionSecGrants
		it.pendingSelectID = grantID
		it.selectItemByID(grantID)
	}
	if msg.regrantKey != "" {
		it.notice = fmt.Sprintf("已为交付 %s v%d 重新授予全新权限 %s（范围:%s；未自动重派，请到 [5]交付核验按 p 发起新断言提案）。",
			SafeText(msg.regrantDeliveryID), msg.regrantDeliveryVersion, SafeText(grantID), strings.Join(msg.out.Grant.Scopes, ","))
	} else {
		it.notice = fmt.Sprintf("已授予权限 %s（范围:%s）。", SafeText(grantID), strings.Join(msg.out.Grant.Scopes, ","))
	}
	if !m.isInteractionScreenActive() {
		return m, nil
	}
	return m, m.startInteractionGet()
}

// --- 结构化提案表单 ---

func (m *model) openInteractionProposeForm() tea.Cmd {
	if !m.requireInteractionReady("提案") {
		return nil
	}
	it := &m.board.interaction
	if len(it.data.Drivers) == 0 {
		it.notice = "当前无可用驱动，无法发起动作提案。"
		return nil
	}
	it.formDriverIdx = it.preferredDriverIndex()
	it.formActionIdx = 0
	it.formTargetIdx = 0
	it.formClear = false
	it.formPracticeWindow = false
	it.formDeliveryVerify = nil
	it.formAssertKindIdx = 0
	it.formSafeControlIdx = -1
	it.formSensitiveBlocked = false
	it.formSensitiveReason = ""
	it.formBindingIdx = -1
	it.formBoundProcessID = 0
	it.formScrollY = 0
	it.syncTargetKindForDriver()
	it.clampActionIdx()
	it.rebuildProposeFields(false)
	if it.currentTargetKind() == uiprotocol.InteractionTargetWindow && len(it.formBindings) > 0 {
		it.applyFormBinding(0)
	}
	it.sub = interactionScreenProposeForm
	it.notice = "请填写非敏感受控动作提案（提案仅进入待审批，绝不直接执行；禁止输入密码/凭据）。"
	return textinput.Blink
}

func (m *model) openInteractionProposeFormForSelectedDelivery() tea.Cmd {
	if !m.requireInteractionReady("交付核验提案") {
		return nil
	}
	it := &m.board.interaction
	v, ok := it.selectedDeliveryVerification()
	if !ok {
		it.notice = "当前目标尚无可核验的交付记录，可按 1-4 切区发起普通独立动作提案。"
		return nil
	}
	return m.openInteractionProposeFormForDelivery(v)
}

func (m *model) openInteractionProposeFormForDelivery(v uiprotocol.InteractionDeliveryVerification) tea.Cmd {
	it := &m.board.interaction
	if ok, reason := it.canProposeDeliveryVerify(v, "", "", "", nil); !ok {
		it.notice = reason
		return nil
	}
	if len(it.data.Drivers) == 0 {
		it.notice = "当前无可用驱动，无法发起交付核验提案。"
		return nil
	}
	cp := v
	switch v.Mode {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		drvIdx, found := it.preferredDriverIndexForKind("browser")
		if !found {
			it.notice = "当前无可用浏览器驱动，无法发起编程商品卡预览核验提案。"
			return nil
		}
		it.formDriverIdx = drvIdx
		it.formTargetIdx = 0
		it.formActionIdx = 0
		it.formClear = true // 方便连续填 4 与 5 时覆盖原值
		it.formPracticeWindow = false
		it.formDeliveryVerify = &cp
		it.formAssertKindIdx = 0
		it.formSafeControlIdx = -1
		it.formSensitiveBlocked = false
		it.formSensitiveReason = ""
		it.formBindingIdx = -1
		it.formBoundProcessID = 0
		it.formScrollY = 0
		it.clampActionIdx()
		it.sub = interactionScreenProposeForm
		it.rebuildProposeFields(false)
		it.notice = fmt.Sprintf("已绑定编程交付 %s v%d（仅允许相对 preview_path，端上不接受用户 URL 冒充；Ctrl+A 切动作，Ctrl+K 选安全控件，Ctrl+E 切断言；提案不直接执行）。",
			SafeText(v.DeliveryID), v.DeliveryVersion)
		return textinput.Blink

	case uiprotocol.InteractionDeliveryModePresalesPractice:
		drvIdx, found := it.preferredDriverIndexForKind("desktop")
		if !found {
			it.notice = "当前无可用桌面驱动，无法发起客服练习窗口填充提案。"
			return nil
		}
		it.formDriverIdx = drvIdx
		it.formTargetIdx = 1
		it.formActionIdx = 0
		it.formClear = true
		it.formPracticeWindow = true
		it.formDeliveryVerify = &cp
		it.formAssertKindIdx = 0
		it.formSafeControlIdx = -1
		it.formSensitiveBlocked = false
		it.formSensitiveReason = ""
		it.formBindingIdx = -1
		it.formBoundProcessID = 0
		it.formScrollY = 0
		it.clampActionIdx()
		it.sub = interactionScreenProposeForm
		it.rebuildProposeFields(false)
		if len(it.formBindings) == 1 {
			it.applyFormBinding(0)
		}
		if len(it.formBindings) == 0 {
			it.notice = fmt.Sprintf("⚠ 尚未发现已标记 PracticeWindow=true 的练习窗口授权；请先按 Esc 回交付区按 g 显式授权具体练习窗口后再为 %s v%d 提交填充提案。",
				SafeText(v.DeliveryID), v.DeliveryVersion)
		} else {
			it.notice = fmt.Sprintf("已绑定客服草稿 %s v%d（单店:%s）：仅将对客正文填入已授权练习窗口，严禁发送或带内部依据；按 Ctrl+B 选练习窗口、Ctrl+K 选输入控件。",
				SafeText(v.DeliveryID), v.DeliveryVersion, SafeText(firstNonEmpty(v.Store, "当前获准单店")))
		}
		return textinput.Blink
	default:
		it.notice = fmt.Sprintf("不支持的交付核验模式 %q。", SafeText(v.Mode))
		return nil
	}
}

func (it *interactionState) rebuildProposeFields(preserve bool) {
	var saved map[interactionFieldKey]string
	var prevKey interactionFieldKey
	if preserve {
		saved = it.snapshotFieldValues()
		if it.formIdx >= 0 && it.formIdx < len(it.formFields) {
			prevKey = it.formFields[it.formIdx].key
		}
	}
	d, hasDriver := it.currentDriver()
	mode := it.formDeliveryMode()
	targetKind := it.currentTargetKind()
	action := it.currentAction()

	var specs []interactionFieldSpec
	switch mode {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		defaultPath := ""
		if it.formDeliveryVerify != nil {
			defaultPath = it.rememberedDeliveryPreviewPath(it.formDeliveryVerify.DeliveryID, it.formDeliveryVerify.DeliveryVersion)
		}
		specs = append(specs, interactionFieldSpec{
			key:         interactionFieldPreviewPath,
			label:       "相对预览路径 (PreviewPath，可选，如 product-card.html；禁止填写 URL 或 ..)",
			placeholder: "例如 product-card.html",
			value:       defaultPath,
			limit:       200,
		})
		if interactionActionSupportsControl(action) {
			ctrlIDLabel := "控件编号 (ControlID，可选，按 Ctrl+K 选安全控件，如 stock/check/result)"
			if interactionActionNeedsControl(action) {
				ctrlIDLabel = "控件编号 (ControlID，必填，按 Ctrl+K 选安全控件，禁止外链/提交)"
			}
			specs = append(specs,
				interactionFieldSpec{key: interactionFieldControlID, label: ctrlIDLabel, placeholder: "例如 stock / check / result", limit: 120},
				interactionFieldSpec{key: interactionFieldControlRole, label: "控件角色 (Role，可选，如 textbox/button/status，禁止 link/submit)", placeholder: "例如 textbox / button / status", limit: 60},
				interactionFieldSpec{key: interactionFieldControlLocator, label: "控件定位器 (Locator，可选，如 #stock / #check / #result)", placeholder: "例如 #stock", limit: 160},
				interactionFieldSpec{key: interactionFieldControlLabel, label: "控件展示标签 (Label，可选)", placeholder: "例如 当前库存 / 检查库存 / 检查结果", limit: 120},
			)
		}
		switch action {
		case uiprotocol.InteractionActionInput:
			specs = append(specs, interactionFieldSpec{
				key:         interactionFieldInputText,
				label:       "非敏感输入文本 (Text，必填，如 4 或 5；禁止密码/凭据)",
				placeholder: "例如 4 或 5",
				limit:       512,
			})
		case uiprotocol.InteractionActionRead:
			specs = append(specs, interactionFieldSpec{
				key:         interactionFieldReadAttribute,
				label:       "读取属性 (Attribute，可选，如 text/value)",
				placeholder: "例如 text",
				limit:       64,
			})
		}
		if action == uiprotocol.InteractionActionVerify && it.formAssertKindIdx == 0 {
			it.formAssertKindIdx = 1 // verify 动作默认开启 control_text_contains，按 Ctrl+E 可切 equals/无
		}
		if (action == uiprotocol.InteractionActionVerify || action == uiprotocol.InteractionActionClick || action == uiprotocol.InteractionActionRead) &&
			it.currentAssertKind() != "" {
			specs = append(specs,
				interactionFieldSpec{
					key:         interactionFieldAssertControlID,
					label:       "断言控件编号 (AssertControlID，留空沿用上方 ControlID，如 result)",
					placeholder: "例如 result",
					limit:       120,
				},
				interactionFieldSpec{
					key:         interactionFieldAssertValue,
					label:       fmt.Sprintf("断言期望值 (%s，如 low 或 ok)", it.currentAssertKind()),
					placeholder: "例如 low 或 ok",
					limit:       200,
				},
			)
		}
		specs = append(specs, interactionFieldSpec{
			key:         interactionFieldExpectedSummary,
			label:       "预期结果摘要 (必填)",
			placeholder: "例如 填入库存 4 / 点击检查 / 读回 low",
			limit:       200,
		})

	case uiprotocol.InteractionDeliveryModePresalesPractice:
		ctxLabel := "上下文编号 (ContextID，桌面练习窗口绑定必填，按 Ctrl+B 带出)"
		specs = append(specs,
			interactionFieldSpec{key: interactionFieldAppID, label: "练习窗口应用标识 (AppID，必填，须已获 PracticeWindow=true 授权)", placeholder: "按 Ctrl+B 选择已授权练习窗口", limit: 120},
			interactionFieldSpec{key: interactionFieldWindowID, label: "练习窗口编号 (WindowID，必填，禁止 * 或模糊标题)", placeholder: "例如 win-practice 或 0x1a2b", limit: 120},
			interactionFieldSpec{key: interactionFieldContextID, label: ctxLabel, placeholder: "例如 ctx-practice-1（按 Ctrl+B 带出）", limit: 160},
			interactionFieldSpec{key: interactionFieldWindowTitle, label: "练习窗口标题 (WindowTitle，可选，仅展示不作身份)", placeholder: "例如 客服练习窗口", limit: 120},
			interactionFieldSpec{key: interactionFieldControlID, label: "输入控件编号 (ControlID，必填，按 Ctrl+K 选安全输入框，严禁发送按钮)", placeholder: "例如 draft-input", limit: 120},
			interactionFieldSpec{key: interactionFieldControlLabel, label: "输入控件标签 (Label，可选，严禁发送/提交)", placeholder: "例如 练习草稿输入框", limit: 120},
			interactionFieldSpec{
				key:         interactionFieldExpectedSummary,
				label:       "预期结果摘要 (必填；正文由服务端提取，不发送，证据不记正文)",
				placeholder: "仅将获准单店对客草稿填入练习窗口（不发送）",
				value:       "仅将获准单店对客草稿填入练习窗口（不发送）",
				limit:       200,
			},
		)

	default:
		if targetKind == uiprotocol.InteractionTargetSite {
			specs = append(specs,
				interactionFieldSpec{key: interactionFieldSiteOrigin, label: "站点来源 (SiteOrigin，必填，如 https://example.test)", placeholder: "例如 https://example.test", limit: 200},
				interactionFieldSpec{key: interactionFieldSiteURL, label: "目标地址 (URL，可选，须与来源同源)", placeholder: "例如 https://example.test/form", limit: 300},
				interactionFieldSpec{key: interactionFieldContextID, label: "会话上下文 (ContextID，浏览器绑定可选)", placeholder: "例如 ctx-goal-1（按 Ctrl+B 可选已知绑定）", limit: 160},
			)
		} else {
			ctxLabel := "上下文编号 (ContextID，窗口绑定可选)"
			if hasDriver && strings.EqualFold(d.Kind, "desktop") {
				ctxLabel = "上下文编号 (ContextID，桌面窗口绑定必填)"
			}
			specs = append(specs,
				interactionFieldSpec{key: interactionFieldAppID, label: "应用标识 (AppID，必填，禁止 *)", placeholder: "例如 app.demo", limit: 120},
				interactionFieldSpec{key: interactionFieldWindowID, label: "窗口编号 (WindowID，必填，禁止 * 或模糊标题)", placeholder: "例如 win-1 或 0x1a2b（按 Ctrl+B 选真实窗口）", limit: 120},
				interactionFieldSpec{key: interactionFieldContextID, label: ctxLabel, placeholder: "例如 ctx-win-1（按 Ctrl+B 选已有绑定）", limit: 160},
				interactionFieldSpec{key: interactionFieldWindowTitle, label: "窗口标题 (WindowTitle，可选，仅展示不作身份)", placeholder: "例如 主窗口（不能替代 WindowID）", limit: 120},
			)
		}

		if interactionActionSupportsControl(action) {
			ctrlIDLabel := "控件编号 (ControlID，可选)"
			if interactionActionNeedsControl(action) {
				ctrlIDLabel = "控件编号 (ControlID，必填，禁止盲点/盲打)"
			}
			specs = append(specs,
				interactionFieldSpec{key: interactionFieldControlID, label: ctrlIDLabel, placeholder: "例如 btn-submit / draft-box", limit: 120},
				interactionFieldSpec{key: interactionFieldControlRole, label: "控件角色 (Role，可选，如 button/textbox，禁止 password)", placeholder: "例如 button / textbox", limit: 60},
				interactionFieldSpec{key: interactionFieldControlLocator, label: "控件定位器 (Locator，可选，如 #submit-btn)", placeholder: "例如 #submit-btn", limit: 160},
				interactionFieldSpec{key: interactionFieldControlLabel, label: "控件展示标签 (Label，可选，不自动复制 ControlID)", placeholder: "例如 提交按钮", limit: 120},
			)
		}

		switch action {
		case uiprotocol.InteractionActionInput:
			specs = append(specs, interactionFieldSpec{
				key:         interactionFieldInputText,
				label:       "非敏感输入文本 (Text，必填，禁止密码/令牌/密钥)",
				placeholder: "仅填普通非敏感文本",
				limit:       512,
			})
		case uiprotocol.InteractionActionNavigate:
			specs = append(specs, interactionFieldSpec{
				key:         interactionFieldNavigateURL,
				label:       "站内跳转地址 (URL，必填，须与站点来源同源)",
				placeholder: "例如 https://example.test/next",
				limit:       300,
			})
		case uiprotocol.InteractionActionRead:
			specs = append(specs, interactionFieldSpec{
				key:         interactionFieldReadAttribute,
				label:       "读取属性 (Attribute，可选，如 text/value)",
				placeholder: "例如 text",
				limit:       64,
			})
		}

		specs = append(specs, interactionFieldSpec{
			key:         interactionFieldExpectedSummary,
			label:       "预期结果摘要 (必填)",
			placeholder: "例如 页面显示已保存提示",
			limit:       200,
		})
	}

	it.formFields = initInteractionFields(specs)
	if preserve && len(saved) > 0 {
		for i := range it.formFields {
			if v, ok := saved[it.formFields[i].key]; ok {
				it.formFields[i].input.SetValue(v)
			}
		}
	}
	focusIdx := 0
	if prevKey != "" {
		if idx := it.fieldIndex(prevKey); idx >= 0 {
			focusIdx = idx
		}
	}
	it.focusFormField(focusIdx)
	it.refreshFormBindings()
	it.refreshFormSafeControls()
}

func (m *model) handleInteractionProposeFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	key := msg.String()
	if key == "esc" {
		m.clearInteractionDrafts()
		it.sub = interactionScreenMain
		it.notice = "已取消提案表单并清空草稿，未提交。"
		return m, nil
	}
	if it.formSensitiveBlocked {
		it.notice = fmt.Sprintf("%s（已清空并锁定草稿，禁止提交或重发；请按 Esc 退出。%s）",
			it.formSensitiveReason, interactionCredentialHint)
		return m, nil
	}
	switch key {
	case "ctrl+s":
		it.blockSensitiveDraft("通用受控动作不支持敏感输入模式，禁止输入或发送密码、口令或密钥")
		return m, nil
	case "ctrl+v":
		if it.formDeliveryVerify != nil {
			it.formDeliveryVerify = nil
			it.formPracticeWindow = false
			it.formAssertKindIdx = 0
			it.formClear = false
			it.formBindingIdx = -1
			it.formBoundProcessID = 0
			it.formSafeControlIdx = -1
			it.clampActionIdx()
			it.rebuildProposeFields(false)
			it.notice = "已切换为普通独立动作提案模式（保留原独立动作路径）。"
			return m, nil
		}
		v, ok := it.latestProposableDelivery()
		if !ok {
			it.notice = "当前目标没有可直接提案的最新有效交付（未产出、已撤回、已过时或不一致后尚未重新授权），请先到 [5]交付区处理或使用普通独立动作。"
			return m, nil
		}
		return m, m.openInteractionProposeFormForDelivery(v)
	case "ctrl+d":
		if it.cycleFormDriver() {
			it.syncTargetKindForDriver()
			it.formActionIdx = 0
			it.clampActionIdx()
			it.formBindingIdx = -1
			it.formBoundProcessID = 0
			it.formSafeControlIdx = -1
			it.rebuildProposeFields(true)
			if it.currentTargetKind() == uiprotocol.InteractionTargetWindow &&
				strings.TrimSpace(it.fieldValue(interactionFieldWindowID)) == "" && len(it.formBindings) > 0 {
				it.applyFormBinding(0)
			}
		}
		return m, nil
	case "ctrl+a":
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModePresalesPractice {
			it.notice = "客服练习窗口核验仅允许定向填充 (input)，严禁点击或发送动作。"
			return m, nil
		}
		acts := it.availableActions()
		if len(acts) > 0 {
			it.formActionIdx = (it.formActionIdx + 1) % len(acts)
			it.rebuildProposeFields(true)
		}
		return m, nil
	case "ctrl+t":
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModeCodingPreview {
			it.notice = "编程商品卡预览核验锁定为服务端派生站点目标 (site)。"
			return m, nil
		}
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModePresalesPractice {
			it.notice = "客服练习窗口核验锁定为已授权练习窗口目标 (window)。"
			return m, nil
		}
		if len(it.allowedTargetKinds()) <= 1 {
			if it.currentTargetKind() == uiprotocol.InteractionTargetWindow {
				it.notice = "当前桌面驱动仅支持应用窗口目标 (window)。"
			} else {
				it.notice = "当前浏览器驱动仅支持站点目标 (site)。"
			}
			return m, nil
		}
		it.formTargetIdx = (it.formTargetIdx + 1) % 2
		it.clampActionIdx()
		it.formBindingIdx = -1
		it.formBoundProcessID = 0
		it.rebuildProposeFields(true)
		if it.currentTargetKind() == uiprotocol.InteractionTargetWindow &&
			strings.TrimSpace(it.fieldValue(interactionFieldWindowID)) == "" && len(it.formBindings) > 0 {
			it.applyFormBinding(0)
		}
		return m, nil
	case "ctrl+b":
		if it.formDeliveryMode() == uiprotocol.InteractionDeliveryModeCodingPreview {
			it.notice = "编程商品卡预览地址由服务端从独立副本派生，无需选择站点绑定（端上禁止用 URL 冒充交付）。"
			return m, nil
		}
		it.cycleFormBinding()
		return m, nil
	case "ctrl+k":
		it.cycleFormSafeControl()
		return m, nil
	case "ctrl+e":
		mode := it.formDeliveryMode()
		if mode == uiprotocol.InteractionDeliveryModePresalesPractice {
			it.notice = "客服练习窗口提案禁止文本断言，以防草稿正文泄漏或内容伪造。"
			return m, nil
		}
		if mode != uiprotocol.InteractionDeliveryModeCodingPreview {
			it.notice = "仅编程商品卡预览核验模式支持快捷切换结构化断言 (Ctrl+E)。"
			return m, nil
		}
		act := it.currentAction()
		if act != uiprotocol.InteractionActionVerify && act != uiprotocol.InteractionActionClick && act != uiprotocol.InteractionActionRead {
			it.notice = "当前动作不支持断言回读，请按 Ctrl+A 切到 verify / click / read。"
			return m, nil
		}
		it.formAssertKindIdx = (it.formAssertKindIdx + 1) % len(interactionAssertKinds)
		it.rebuildProposeFields(true)
		it.notice = "已切换结构化断言类型：" + interactionAssertKindLabel(it.currentAssertKind()) + "。"
		return m, nil
	case "ctrl+l":
		if it.currentAction() == uiprotocol.InteractionActionInput {
			it.formClear = !it.formClear
			if it.formClear {
				it.notice = "已开启输入前清空原内容 (ClearFirst=true)。"
			} else {
				it.notice = "已关闭输入前清空原内容 (ClearFirst=false)。"
			}
		} else {
			it.notice = "仅 input（输入）动作支持 ClearFirst 清空选项。"
		}
		return m, nil
	case "pgup":
		if len(it.formFields) > 0 {
			it.focusFormField(max(it.formIdx-2, 0))
		}
		return m, nil
	case "pgdown":
		if len(it.formFields) > 0 {
			it.focusFormField(min(it.formIdx+2, len(it.formFields)-1))
		}
		return m, nil
	case "tab", "down":
		it.focusFormField(it.formIdx + 1)
		return m, nil
	case "shift+tab", "up":
		it.focusFormField(it.formIdx - 1)
		return m, nil
	case "enter":
		return m, m.submitInteractionPropose()
	}
	if it.formIdx >= 0 && it.formIdx < len(it.formFields) {
		var cmd tea.Cmd
		it.formFields[it.formIdx].input, cmd = it.formFields[it.formIdx].input.Update(msg)
		it.syncBoundSelectionAfterEdit()
		return m, cmd
	}
	return m, nil
}

func (it *interactionState) hasActivePracticeWindowGrantForTarget(driverID, driverVersion string, target uiprotocol.InteractionTargetRef) bool {
	now := interactionNow()
	for _, g := range it.data.Grants {
		if !it.evaluateGrantAt(g, now).effective {
			continue
		}
		if g.DriverID != driverID {
			continue
		}
		if g.DriverVersion != "" && driverVersion != "" && g.DriverVersion != driverVersion {
			continue
		}
		if !slices.Contains(g.Scopes, uiprotocol.InteractionScopeInteract) {
			continue
		}
		for _, r := range g.AllowedTargets {
			if r.Kind != uiprotocol.InteractionTargetWindow || !r.PracticeWindow {
				continue
			}
			if r.AppID != target.AppID {
				continue
			}
			if r.WindowID != "" && r.WindowID != target.WindowID {
				continue
			}
			if r.ProcessID > 0 && target.ProcessID > 0 && r.ProcessID != target.ProcessID {
				continue
			}
			if r.WindowTitlePrefix != "" && target.WindowTitle != "" && !strings.HasPrefix(target.WindowTitle, r.WindowTitlePrefix) {
				continue
			}
			return true
		}
	}
	return false
}

func (m *model) submitInteractionPropose() tea.Cmd {
	it := &m.board.interaction
	if it.formSensitiveBlocked {
		it.notice = fmt.Sprintf("%s（已清空并锁定草稿，禁止提交或重发；请按 Esc 退出。%s）",
			it.formSensitiveReason, interactionCredentialHint)
		return nil
	}
	if !m.requireInteractionReady("提案") {
		return nil
	}
	d, ok := it.currentDriver()
	if !ok {
		it.notice = "缺少可用驱动。"
		return nil
	}
	if !d.Enabled || !d.Available {
		it.notice = fmt.Sprintf("驱动 %s 当前已停用或不可用，请按 Ctrl+D 切换可用驱动。", SafeText(firstNonEmpty(d.Title, d.ID)))
		return nil
	}
	if strings.TrimSpace(d.Version) == "" {
		it.notice = "驱动缺少版本号，无法发起协议绑定提案。"
		return nil
	}

	// 1. 优先拦截一切凭据、敏感控件或认证窗口：命中即清空草稿并锁定重发。
	if credReason, hit := it.scanAllFieldsForCredentials(); hit {
		it.blockSensitiveDraft(credReason)
		return nil
	}

	mode := it.formDeliveryMode()
	var dvReq *uiprotocol.InteractionDeliveryVerifyRequest
	var liveDV *uiprotocol.InteractionDeliveryVerification
	if it.formDeliveryVerify != nil {
		dv := *it.formDeliveryVerify
		live, found := findDeliveryVerification(it.data.DeliveryVerifications, dv.DeliveryID, dv.DeliveryVersion)
		if !found {
			it.notice = fmt.Sprintf("交付 %s v%d 已不在当前目标交付列表中，禁止提交核验提案。", SafeText(dv.DeliveryID), dv.DeliveryVersion)
			return nil
		}
		if ok, reason := it.canProposeDeliveryVerify(live, "", "", "", nil); !ok {
			it.notice = reason
			return nil
		}
		cp := live
		liveDV = &cp
		if strings.TrimSpace(dv.DeliveryID) == "" || dv.DeliveryVersion <= 0 {
			it.notice = "交付核验提案必须明确关联 delivery_id 与 delivery_version。"
			return nil
		}
		dvReq = &uiprotocol.InteractionDeliveryVerifyRequest{
			Mode:            mode,
			DeliveryID:      dv.DeliveryID,
			DeliveryVersion: dv.DeliveryVersion,
		}
	}

	action := it.currentAction()
	if mode == uiprotocol.InteractionDeliveryModePresalesPractice {
		action = uiprotocol.InteractionActionInput
	}
	reqScope, knownAction := interactionRequiredScope(action)
	if !knownAction {
		it.notice = "当前驱动和目标类型下没有兼容的受控动作。"
		return nil
	}
	if mode == uiprotocol.InteractionDeliveryModeCodingPreview && !slices.Contains(interactionCodingPreviewAllowedActions, action) {
		it.notice = fmt.Sprintf("编程商品卡预览核验仅允许只读、截图、定向输入、点击或核验动作，拒绝 %s。", SafeText(action))
		return nil
	}
	if len(d.Actions) > 0 && !slices.Contains(d.Actions, action) {
		it.notice = fmt.Sprintf("驱动 %s 不支持动作 %s。", SafeText(d.ID), SafeText(action))
		return nil
	}
	if len(d.Scopes) > 0 && !slices.Contains(d.Scopes, reqScope) {
		it.notice = fmt.Sprintf("驱动 %s 不支持动作 %s 所需作用域 %s。", SafeText(d.ID), SafeText(action), SafeText(reqScope))
		return nil
	}

	targetKind := it.currentTargetKind()
	if mode == uiprotocol.InteractionDeliveryModeCodingPreview {
		if !strings.EqualFold(strings.TrimSpace(d.Kind), "browser") {
			it.notice = fmt.Sprintf("编程商品卡预览核验仅允许浏览器驱动，当前驱动 %s (%s) 不适用。", SafeText(d.ID), SafeText(d.Kind))
			return nil
		}
		targetKind = uiprotocol.InteractionTargetSite
	} else if mode == uiprotocol.InteractionDeliveryModePresalesPractice {
		if !strings.EqualFold(strings.TrimSpace(d.Kind), "desktop") {
			it.notice = fmt.Sprintf("客服练习窗口填充仅允许桌面驱动，当前驱动 %s (%s) 不适用。", SafeText(d.ID), SafeText(d.Kind))
			return nil
		}
		targetKind = uiprotocol.InteractionTargetWindow
	}
	if !slices.Contains(interactionDriverTargetKinds(d.Kind), targetKind) {
		it.notice = fmt.Sprintf("驱动 %s (%s) 不兼容 %s 目标类型。", SafeText(d.ID), SafeText(d.Kind), SafeText(targetKind))
		return nil
	}
	if !interactionActionAllowedForTarget(action, targetKind) {
		it.notice = fmt.Sprintf("动作 %s 仅适用于站点目标 (site)，不适用于窗口目标。", SafeText(action))
		return nil
	}

	// 2. 控件敏感性与必填校验（先检测敏感控件并清空锁定，绝不复制 ControlID 到 Label）。
	var ctrl uiprotocol.InteractionControlRef
	if interactionActionSupportsControl(action) {
		ctrl = uiprotocol.InteractionControlRef{
			ControlID: strings.TrimSpace(it.fieldValue(interactionFieldControlID)),
			Role:      strings.TrimSpace(it.fieldValue(interactionFieldControlRole)),
			Locator:   strings.TrimSpace(it.fieldValue(interactionFieldControlLocator)),
			Label:     strings.TrimSpace(it.fieldValue(interactionFieldControlLabel)),
			Sensitive: false, // 通用动作严禁发送敏感标记；敏感场景下方直接阻断
		}
		if sens, reason := isSensitiveInteractionControl(ctrl); sens {
			it.blockSensitiveDraft("通用受控动作禁止操作敏感控件（" + reason + "）")
			return nil
		}
		if isUnsafeInteractionLocator(ctrl.Locator) {
			it.notice = "控件定位器 (Locator) 包含禁止的脚本或控制字符，已拦截。"
			return nil
		}
		if mode == uiprotocol.InteractionDeliveryModeCodingPreview && (action == uiprotocol.InteractionActionInput || action == uiprotocol.InteractionActionClick) {
			if bad, reason := isDisallowedCodingPreviewControl(ctrl); bad {
				it.notice = reason
				return nil
			}
			if ctrl.ControlID == "" && ctrl.Locator == "" {
				it.notice = fmt.Sprintf("编程商品卡预览中的 %s 动作必须绑定明确控件编号或定位器。", SafeText(action))
				return nil
			}
		} else if mode == uiprotocol.InteractionDeliveryModePresalesPractice {
			if bad, reason := isDisallowedPresalesPracticeControl(ctrl); bad {
				it.notice = reason
				return nil
			}
			if ctrl.ControlID == "" {
				it.notice = "客服练习窗口填充必须填写明确的输入控件编号 (ControlID)，严禁盲打或点击发送。"
				return nil
			}
		} else if interactionActionNeedsControl(action) && ctrl.ControlID == "" {
			it.notice = fmt.Sprintf("动作 %s 必须填写明确的控件编号 (ControlID)，禁止全局盲点或盲打。", SafeText(action))
			return nil
		}
	}

	// 3. 目标对象协议校验与可靠绑定（含 coding_preview 禁 URL 冒充 / presales_practice 禁普通窗口）。
	target := uiprotocol.InteractionTargetRef{Kind: targetKind}
	if mode == uiprotocol.InteractionDeliveryModeCodingPreview {
		normPath, sens, err := validateInteractionRelativePreviewPath(it.fieldValue(interactionFieldPreviewPath))
		if err != nil {
			if sens {
				it.blockSensitiveDraft("相对预览路径拦截：" + err.Error())
				return nil
			}
			it.notice = err.Error()
			return nil
		}
		dvReq.PreviewPath = normPath
		it.rememberDeliveryPreviewPath(dvReq.DeliveryID, dvReq.DeliveryVersion, normPath)
		// target 只保留 Kind=site，SiteOrigin 与 URL 严格留空，由服务端从真实交付与独立副本派生并冻结。
	} else {
		rawCtxID := strings.TrimSpace(it.fieldValue(interactionFieldContextID))
		if rawCtxID != "" {
			normCtx, err := validateInteractionID(rawCtxID, "上下文编号 (ContextID)")
			if err != nil {
				it.notice = err.Error()
				return nil
			}
			target.ContextID = normCtx
		}

		if targetKind == uiprotocol.InteractionTargetSite {
			rawOrigin := strings.TrimSpace(it.fieldValue(interactionFieldSiteOrigin))
			rawURL := strings.TrimSpace(it.fieldValue(interactionFieldSiteURL))
			if rawOrigin == "" && rawURL == "" {
				it.notice = "站点目标必须填写站点来源 (SiteOrigin) 或目标地址 (URL)。"
				return nil
			}
			var urlOrigin, normURL string
			if rawURL != "" {
				o, u, sens, err := validateAndNormalizeInteractionURL(rawURL)
				if err != nil {
					if sens {
						it.blockSensitiveDraft("目标地址拦截：" + err.Error())
						return nil
					}
					it.notice = "目标地址 (URL) 无效：" + err.Error()
					return nil
				}
				urlOrigin, normURL = o, u
			}
			var origin string
			if rawOrigin != "" {
				o, sens, err := validateAndNormalizeInteractionOrigin(rawOrigin)
				if err != nil {
					if sens {
						it.blockSensitiveDraft("站点来源拦截：" + err.Error())
						return nil
					}
					it.notice = "站点来源 (SiteOrigin) 无效：" + err.Error()
					return nil
				}
				origin = o
			}
			if origin != "" && urlOrigin != "" && origin != urlOrigin {
				it.notice = fmt.Sprintf("站点来源 (%s) 与目标地址来源 (%s) 不一致。", origin, urlOrigin)
				return nil
			}
			if origin == "" {
				origin = urlOrigin
			}
			if normURL == "" {
				normURL = origin + "/"
			}
			target.SiteOrigin = origin
			target.URL = normURL
			if target.ContextID == "" && strings.EqualFold(d.Kind, "browser") {
				knownCtxs := it.browserContextIDsForOrigin(d.ID, origin)
				if len(knownCtxs) == 1 {
					target.ContextID = knownCtxs[0]
				} else if len(knownCtxs) > 1 && interactionActionNeedsControl(action) {
					it.notice = "该站点存在多个已知浏览器会话上下文，请按 Ctrl+B 选择或填写明确的 ContextID。"
					return nil
				}
			}
		} else {
			rawApp := strings.TrimSpace(it.fieldValue(interactionFieldAppID))
			rawWin := strings.TrimSpace(it.fieldValue(interactionFieldWindowID))
			rawTitle := strings.TrimSpace(it.fieldValue(interactionFieldWindowTitle))
			if sens, reason := isSensitiveWindowAppOrTitle(rawApp, rawTitle); sens {
				it.blockSensitiveDraft("通用受控动作禁止操作敏感/认证窗口（" + reason + "）")
				return nil
			}
			appID, err := validateInteractionID(rawApp, "应用标识 (AppID)")
			if err != nil {
				it.notice = err.Error()
				return nil
			}
			if rawWin == "" && rawTitle != "" {
				it.notice = "窗口目标必须填写明确的窗口编号 (WindowID)，禁止把模糊窗口标题当作窗口身份。"
				return nil
			}
			winID, err := validateInteractionWindowID(rawWin)
			if err != nil {
				it.notice = err.Error()
				return nil
			}
			if target.ContextID == "" {
				// 仅在 BoundTargets 中存在唯一精确匹配的 (AppID, WindowID) 时自动带出受信 ContextID，绝不猜测。
				var matchedBT []uiprotocol.InteractionTargetRef
				for _, bt := range it.data.BoundTargets {
					if bt.Kind == uiprotocol.InteractionTargetWindow && bt.AppID == appID && bt.WindowID == winID && strings.TrimSpace(bt.ContextID) != "" {
						matchedBT = append(matchedBT, bt)
					}
				}
				if len(matchedBT) == 1 {
					target.ContextID = strings.TrimSpace(matchedBT[0].ContextID)
					if target.ProcessID == 0 && matchedBT[0].ProcessID > 0 {
						target.ProcessID = matchedBT[0].ProcessID
					}
				}
			}
			if strings.EqualFold(d.Kind, "desktop") && target.ContextID == "" {
				it.notice = "桌面窗口目标必须填写明确的绑定上下文编号 (ContextID)，可按 Ctrl+B 选择已有可靠窗口绑定。"
				return nil
			}
			target.AppID = appID
			target.WindowID = winID
			target.WindowTitle = rawTitle
			if it.formBoundProcessID > 0 && it.formBindingIdx >= 0 && it.formBindingIdx < len(it.formBindings) {
				b := it.formBindings[it.formBindingIdx]
				if b.appID == target.AppID && b.windowID == target.WindowID {
					target.ProcessID = it.formBoundProcessID
				}
			}
			if mode == uiprotocol.InteractionDeliveryModePresalesPractice {
				if !it.hasActivePracticeWindowGrantForTarget(d.ID, d.Version, target) {
					it.notice = "目标窗口尚未获得明确标记为练习窗口 (PracticeWindow=true) 的有效交互授权，禁止填入客服草稿；请先按 Esc 回交付区按 g 显式授权具体练习窗口。"
					return nil
				}
			}
		}
	}

	// 若该交付版本处于外部核验不一致状态，提交前精确复核失配后新授权是否覆盖本次驱动、作用域与目标窗口（绝不回退旧授权）。
	if liveDV != nil && isDeliveryVerificationMismatch(*liveDV) {
		if ok, reason := it.canProposeDeliveryVerify(*liveDV, reqScope, d.ID, d.Version, &target); !ok {
			it.notice = reason
			return nil
		}
	}

	// 4. 动作参数协议校验（仅发封闭允许字段，绝不带 Sensitive / FullScreen；客服模式严禁前端注入正文）。
	params := uiprotocol.InteractionActionParams{}
	switch action {
	case uiprotocol.InteractionActionInput:
		if mode == uiprotocol.InteractionDeliveryModePresalesPractice {
			// 客服对客草稿正文严格由服务端从最新有效草稿提取，客户端绝不注入 Text 或内部依据。
			params.Text = ""
			params.ClearFirst = it.formClear
		} else {
			inputText := it.fieldValue(interactionFieldInputText)
			if inputText == "" {
				it.notice = "输入动作 (input) 的输入文本不能为空。"
				return nil
			}
			if len(inputText) > interactionMaxInputTextBytes {
				it.notice = fmt.Sprintf("输入文本超出上限 %d 字节。", interactionMaxInputTextBytes)
				return nil
			}
			if containsInteractionCredential(inputText) {
				it.blockSensitiveDraft("输入文本疑似包含密码、令牌或密钥")
				return nil
			}
			params.Text = inputText
			params.ClearFirst = it.formClear
		}
	case uiprotocol.InteractionActionNavigate:
		rawNav := strings.TrimSpace(it.fieldValue(interactionFieldNavigateURL))
		if rawNav == "" {
			it.notice = "站内导航 (navigate) 必须填写明确的跳转地址 (URL)。"
			return nil
		}
		navOrigin, normNavURL, sens, err := validateAndNormalizeInteractionURL(rawNav)
		if err != nil {
			if sens {
				it.blockSensitiveDraft("跳转地址拦截：" + err.Error())
				return nil
			}
			it.notice = "跳转地址 (URL) 无效：" + err.Error()
			return nil
		}
		if target.SiteOrigin != "" && navOrigin != target.SiteOrigin {
			it.notice = fmt.Sprintf("站内导航地址来源 (%s) 与目标站点来源 (%s) 不一致，拒绝跨源跳转。", navOrigin, target.SiteOrigin)
			return nil
		}
		params.URL = normNavURL
	case uiprotocol.InteractionActionRead:
		attr := strings.TrimSpace(it.fieldValue(interactionFieldReadAttribute))
		if attr != "" {
			params.Attribute = attr
		}
	}

	// 5. 预期结果摘要与可选结构化断言校验。
	expectedSummary := strings.TrimSpace(it.fieldValue(interactionFieldExpectedSummary))
	if expectedSummary == "" {
		it.notice = "请填写预期结果摘要。"
		return nil
	}
	expected := uiprotocol.InteractionExpectedOutcome{Summary: expectedSummary}
	if mode == uiprotocol.InteractionDeliveryModeCodingPreview {
		assertKind := it.currentAssertKind()
		assertVal := strings.TrimSpace(it.fieldValue(interactionFieldAssertValue))
		assertCtrl := firstNonEmpty(strings.TrimSpace(it.fieldValue(interactionFieldAssertControlID)), ctrl.ControlID)
		if assertKind != "" && assertVal != "" {
			if assertCtrl == "" {
				it.notice = "填写了结构化断言期望值，请填写断言控件编号 (如 result) 或上方控件编号 (ControlID)。"
				return nil
			}
			expected.Assertions = []uiprotocol.InteractionOutcomeAssertion{{
				ID:            "assert-1",
				Kind:          assertKind,
				ControlID:     assertCtrl,
				ExpectedValue: assertVal,
			}}
		}
	}

	cmdID := newInteractionCmdID("prop")
	args := uiprotocol.InteractionProposeArgs{
		InteractionCommandMeta: m.interactionCommandMeta(cmdID),
		ExpectedGoalRevision:   it.effectiveGoalRev(),
		DriverID:               d.ID,
		DriverVersion:          d.Version,
		Target:                 target,
		Control:                ctrl,
		Action:                 action,
		Params:                 params,
		Expected:               expected,
		DeliveryVerify:         dvReq,
	}
	it.busy = true
	if dvReq != nil {
		it.busyAction = "提交交付核验提案"
	} else {
		it.busyAction = "提交动作提案"
	}
	it.lastCommandID = cmdID
	it.unknownCmdID = ""
	it.unknownCmdKind = ""
	it.unknownTargetID = ""
	m.bumpInteractionReadWatermark()
	m.clearInteractionDrafts()
	it.sub = interactionScreenMain

	client, expectedInst, _, boundGen := m.interactionBackend()
	return startInteractionRPC(&it.actCancel, &it.actGen, client,
		func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionProposeOut, error) {
			if args.DeliveryVerify != nil {
				return c.InteractionProposeDeliveryVerify(ctx, args)
			}
			return c.InteractionPropose(ctx, args)
		},
		uiprotocol.FuncInteractionPropose, args,
		func(gen int, out uiprotocol.InteractionProposeOut, err error) tea.Msg {
			return interactionProposeMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, cmdID: cmdID, out: out, err: err}
		},
	)
}

func (m *model) handleInteractionProposeMsg(msg interactionProposeMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	if msg.gen != it.actGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markInteractionBackendChanged()
			m.stopInteractionPolling()
			it.finishWriteErrFor("提案", msg.cmdID, "propose", "", msg.err)
			return m, nil
		}
		it.finishWriteErrFor("提案", msg.cmdID, "propose", "", msg.err)
		if !m.isInteractionScreenActive() {
			return m, nil
		}
		return m, m.scheduleInteractionPoll()
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, "", nil); bad {
		it.busy, it.busyAction = false, ""
		m.markInteractionBackendChanged()
		m.stopInteractionPolling()
		it.errText, it.notice = reason, reason
		return m, nil
	}
	m.bumpInteractionReadWatermark()
	it.busy, it.busyAction, it.errText = false, "", ""
	it.section = interactionSecProposals
	it.detailY = 0
	propID := strings.TrimSpace(msg.out.Proposal.ProposalID)
	if propID != "" {
		it.upsertProposalSnapshot(msg.out.Proposal)
		it.pendingSelectSection = interactionSecProposals
		it.pendingSelectID = propID
		it.selectItemByID(propID)
	}
	it.notice = fmt.Sprintf("已创建待审批提案 %s（已定位，未执行，按 Enter 核查后单独批准或拒绝）。",
		SafeText(propID))
	if !m.isInteractionScreenActive() {
		return m, nil
	}
	return m, m.startInteractionGet()
}

// --- 提案核查与批准/拒绝 ---

func (m *model) openInteractionReview() tea.Cmd {
	if !m.requireInteractionReady("核查提案") {
		return nil
	}
	it := &m.board.interaction
	p, ok := it.selectedProposal()
	if !ok {
		it.notice = "请先在提案区选中一条提案。"
		return nil
	}
	return m.openInteractionReviewForProposal(p)
}

func (m *model) openInteractionReviewForProposal(p uiprotocol.InteractionProposal) tea.Cmd {
	if !m.requireInteractionReady("核查提案") {
		return nil
	}
	it := &m.board.interaction
	if p.Status != "pending" {
		it.notice = fmt.Sprintf("提案 %s 当前状态为 %s（已过期或由另一端处理），不可再次批准或拒绝。",
			SafeText(p.ProposalID), SafeText(p.Status))
		return nil
	}
	if interactionProposalExpired(p, interactionNow()) {
		it.notice = fmt.Sprintf("提案 %s 已过期（有效期至 %s），过期禁止批准或重试，请按需重新发起提案。",
			SafeText(p.ProposalID), formatInteractionTime(p.ExpiresAt))
		return nil
	}
	cp := p
	it.reviewProposal = &cp
	it.scrollY = 0
	it.sub = interactionScreenReview
	if sens, sensReason := inspectProposalSensitivity(p); sens {
		it.notice = fmt.Sprintf("⚠ 该提案涉及敏感对象（%s），通用动作禁止批准；请按 n 拒绝或 Esc 取消。%s",
			SafeText(sensReason), interactionCredentialHint)
	} else if blockReason := it.deliveryApprovalBlockReason(p); blockReason != "" {
		it.notice = fmt.Sprintf("⚠ %s；请按 n 拒绝或 Esc 取消（过期/撤回/不一致不重试）。", blockReason)
	} else {
		it.notice = "请核查影响范围、交付绑定、期限、真实敏感状态与展示摘要：按 y 批准，n 拒绝，Esc 取消不批准。"
	}
	return nil
}

func (it *interactionState) deliveryApprovalBlockReason(p uiprotocol.InteractionProposal) string {
	if p.Delivery == nil {
		return ""
	}
	live, found := findDeliveryVerification(it.data.DeliveryVerifications, p.Delivery.DeliveryID, p.Delivery.DeliveryVersion)
	if !found {
		return ""
	}
	if ok, reason := canGrantDeliveryVerify(live); !ok {
		return reason
	}
	if !isDeliveryVerificationMismatch(live) {
		return ""
	}
	recID, mismatchAt, _ := deliveryMismatchReference(live, it.data.Receipts)
	recRef := ""
	if recID != "" {
		recRef = fmt.Sprintf("（不一致回执:%s）", SafeText(recID))
	}
	if !mismatchAt.IsZero() && !p.CreatedAt.IsZero() && !p.CreatedAt.After(mismatchAt) {
		return fmt.Sprintf("交付 %s v%d 在该提案提交后已出现外部核验不一致%s，旧提案禁止批准或重试，请拒绝后按新授权重新提案。",
			SafeText(live.DeliveryID), live.DeliveryVersion, recRef)
	}
	if _, ok := it.postMismatchGrantForDelivery(live, p.RequiredScope, p.DriverID, p.DriverVersion, &p.Target); !ok {
		return fmt.Sprintf("交付 %s v%d 已检测到外部证据不一致%s，旧授权已阻断且当前缺少失配后覆盖本动作的新有效授权；禁止批准，请拒绝或重新授权后重试。",
			SafeText(live.DeliveryID), live.DeliveryVersion, recRef)
	}
	return ""
}

func (m *model) handleInteractionReviewKey(key string) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	switch key {
	case "esc":
		it.reviewProposal = nil
		it.sub = interactionScreenMain
		it.notice = "已取消核查弹窗，未批准提案。"
		return m, nil
	case "up", "k":
		it.scrollY = max(it.scrollY-1, 0)
	case "down", "j":
		it.scrollY++
	case "pgup":
		it.scrollY = max(it.scrollY-max(m.listHeight()-2, 3), 0)
	case "pgdown":
		it.scrollY += max(m.listHeight()-2, 3)
	case "y":
		return m, m.submitInteractionDecision(true)
	case "n":
		return m, m.submitInteractionDecision(false)
	}
	return m, nil
}

func (m *model) submitInteractionDecision(approve bool) tea.Cmd {
	if !m.requireInteractionReady("审批") {
		return nil
	}
	it := &m.board.interaction
	if it.reviewProposal == nil {
		it.sub = interactionScreenMain
		return nil
	}
	p := *it.reviewProposal
	if p.Status != "pending" {
		it.reviewProposal = nil
		it.sub = interactionScreenMain
		it.notice = "该提案已非待审批状态，操作已取消。"
		return nil
	}
	if approve {
		if interactionProposalExpired(p, interactionNow()) {
			it.notice = fmt.Sprintf("已阻止批准过期提案 %s（有效期至 %s）：过期不重试，请按 Esc 关闭弹窗。",
				SafeText(p.ProposalID), formatInteractionTime(p.ExpiresAt))
			return nil
		}
		for _, live := range it.data.Proposals {
			if live.ProposalID == p.ProposalID && live.Status != "pending" {
				it.notice = fmt.Sprintf("该提案已被更新为「%s(%s)」，不可再批准；请按 Esc 关闭弹窗。",
					interactionProposalStatusLabel(live.Status), SafeText(live.Status))
				return nil
			}
		}
		if sens, sensReason := inspectProposalSensitivity(p); sens {
			it.notice = fmt.Sprintf("已阻止批准敏感提案（%s）：通用受控动作禁止执行敏感目标或凭据输入，请按 n 拒绝。%s",
				SafeText(sensReason), interactionCredentialHint)
			return nil
		}
		if blockReason := it.deliveryApprovalBlockReason(p); blockReason != "" {
			it.notice = fmt.Sprintf("已阻止批准失效交付提案：%s；请按 n 拒绝或 Esc 取消。", blockReason)
			return nil
		}
	}
	cmdID := newInteractionCmdID("dec")
	it.busy = true
	it.lastCommandID = cmdID
	it.unknownCmdID = ""
	it.unknownCmdKind = ""
	it.unknownTargetID = ""
	it.reviewProposal = nil
	it.sub = interactionScreenMain
	m.bumpInteractionReadWatermark()

	client, expectedInst, _, boundGen := m.interactionBackend()
	if approve {
		it.busyAction = "批准提案 " + p.ProposalID
		args := uiprotocol.InteractionApproveArgs{
			InteractionCommandMeta: m.interactionCommandMeta(cmdID),
			ProposalID:             p.ProposalID,
			ExpectedGoalRevision:   p.GoalRevision,
			PresentationDigest:     p.PresentationDigest,
		}
		return startInteractionRPC(&it.actCancel, &it.actGen, client,
			func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionDecisionOut, error) {
				return c.InteractionApprove(ctx, args)
			},
			uiprotocol.FuncInteractionApprove, args,
			func(gen int, out uiprotocol.InteractionDecisionOut, err error) tea.Msg {
				return interactionDecisionMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, cmdID: cmdID, approve: true, proposal: p, out: out, err: err}
			},
		)
	}

	it.busyAction = "拒绝提案 " + p.ProposalID
	args := uiprotocol.InteractionRejectArgs{
		InteractionCommandMeta: m.interactionCommandMeta(cmdID),
		ProposalID:             p.ProposalID,
	}
	return startInteractionRPC(&it.actCancel, &it.actGen, client,
		func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionDecisionOut, error) {
			return c.InteractionReject(ctx, args)
		},
		uiprotocol.FuncInteractionReject, args,
		func(gen int, out uiprotocol.InteractionDecisionOut, err error) tea.Msg {
			return interactionDecisionMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, cmdID: cmdID, approve: false, proposal: p, out: out, err: err}
		},
	)
}

func (m *model) handleInteractionDecisionMsg(msg interactionDecisionMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	if msg.gen != it.actGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	actionName := "拒绝提案"
	cmdKind := "reject"
	if msg.approve {
		actionName = "批准提案"
		cmdKind = "approve"
	}
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markInteractionBackendChanged()
			m.stopInteractionPolling()
			it.finishWriteErrFor(actionName, msg.cmdID, cmdKind, msg.proposal.ProposalID, msg.err)
			return m, nil
		}
		it.finishWriteErrFor(actionName, msg.cmdID, cmdKind, msg.proposal.ProposalID, msg.err)
		if !m.isInteractionScreenActive() {
			return m, nil
		}
		if isInteractionTransportErr(msg.err) {
			return m, m.scheduleInteractionPoll()
		}
		// 服务端明确拒绝（例如另一端已处理或修订冲突）：立即只读同步最新状态，不覆盖错误提示。
		m.bumpInteractionReadWatermark()
		return m, m.startInteractionGetWithMode(true)
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, "", nil); bad {
		it.busy, it.busyAction = false, ""
		m.markInteractionBackendChanged()
		m.stopInteractionPolling()
		it.errText, it.notice = reason, reason
		return m, nil
	}
	m.bumpInteractionReadWatermark()
	it.busy, it.busyAction, it.errText = false, "", ""

	propID := firstNonEmpty(msg.out.Approval.ProposalID, msg.proposal.ProposalID)
	goalID := firstNonEmpty(msg.out.Approval.GoalID, msg.proposal.GoalID, it.goalID)
	nextStatus := "rejected"
	if msg.approve {
		nextStatus = "approved"
	}
	if propID != "" && (it.data.GoalID == "" || it.data.GoalID == goalID) {
		for i := range it.data.Proposals {
			if it.data.Proposals[i].ProposalID == propID {
				it.data.Proposals[i].Status = nextStatus
				break
			}
		}
	}
	if msg.approve {
		if msg.out.Dispatched && propID != "" && goalID != "" {
			if it.dispatchedAwaiting == nil {
				it.dispatchedAwaiting = make(map[string]interactionDispatchedApproval)
			}
			ap := msg.proposal
			ap.ProposalID = propID
			ap.GoalID = goalID
			ap.Status = "approved"
			it.dispatchedAwaiting[propID] = interactionDispatchedApproval{
				goalID:     goalID,
				proposalID: propID,
				approvalID: msg.out.Approval.ApprovalID,
				dispatched: true,
				proposal:   ap,
			}
			it.notice = fmt.Sprintf("已批准提案 %s（收据:%s），后台已受理派发，正在自动只读跟进执行回执（不会重发审批）。",
				SafeText(propID), SafeText(msg.out.Approval.ApprovalID))
		} else {
			it.notice = fmt.Sprintf("已批准提案 %s（收据:%s），正在只读同步执行状态。",
				SafeText(propID), SafeText(msg.out.Approval.ApprovalID))
		}
	} else {
		if propID != "" && it.dispatchedAwaiting != nil {
			delete(it.dispatchedAwaiting, propID)
		}
		it.notice = fmt.Sprintf("已拒绝提案 %s（终结状态，另一端不可再批准）。", SafeText(propID))
	}
	if !m.isInteractionScreenActive() {
		return m, nil
	}
	return m, m.startInteractionGet()
}

// --- 撤销授权 / 停止确认弹窗 ---

func (m *model) openInteractionRevokeConfirm() tea.Cmd {
	if !m.requireInteractionReady("撤销授权") {
		return nil
	}
	it := &m.board.interaction
	entry, ok := it.selectedGrantEntry()
	if !ok {
		it.notice = "请先在授权区选中一条授权。"
		return nil
	}
	g := entry.grant
	if !entry.eval.effective {
		if entry.eval.bucket == "pending_verify" && it.unknownCmdID != "" && it.unknownCmdKind == "revoke" && it.unknownTargetID == g.GrantID {
			it.notice = fmt.Sprintf("授权 %s 上次撤权请求(%s)结果待核实，暂不计入有效授权；请等待只读同步或按 Ctrl+R 核对，勿重复提交。",
				SafeText(g.GrantID), SafeText(it.unknownCmdID))
			return nil
		}
		it.notice = fmt.Sprintf("授权 %s 当前为「%s(%s)」（历史/非生效），无需撤销。",
			SafeText(g.GrantID), entry.eval.label, SafeText(firstNonEmpty(g.Status, "-")))
		return nil
	}
	it.confirm = &interactionConfirmSpec{
		kind:    interactionConfirmRevoke,
		title:   "确认撤销工具授权",
		grantID: g.GrantID,
		summary: []string{
			fmt.Sprintf("授权编号：%s（驱动:%s）", SafeText(g.GrantID), SafeText(g.DriverID)),
			fmt.Sprintf("作用域：%s", strings.Join(g.Scopes, ", ")),
			"撤销后将联动请求停止受该授权约束的在途动作。",
		},
	}
	it.sub = interactionScreenConfirm
	return nil
}

func (m *model) openInteractionStopConfirm(wholeGoal bool) tea.Cmd {
	if !m.requireInteractionReady("停止动作") {
		return nil
	}
	it := &m.board.interaction
	if wholeGoal {
		it.confirm = &interactionConfirmSpec{
			kind:  interactionConfirmStopGoal,
			title: "确认停止当前目标下的全部受控动作",
			summary: []string{
				fmt.Sprintf("目标：%s [%s]", SafeText(firstNonEmpty(it.goalTitle, it.goalID)), SafeText(it.goalID)),
				"将取消未决提案并请求停止在途执行，结果以回执为准。",
			},
		}
		it.sub = interactionScreenConfirm
		return nil
	}
	p, ok := it.selectedProposal()
	if !ok {
		it.notice = "请先在提案区选中要停止的提案，或按 S 停止整个目标下的受控动作。"
		return nil
	}
	it.confirm = &interactionConfirmSpec{
		kind:       interactionConfirmStopProposal,
		title:      "确认停止单个提案",
		proposalID: p.ProposalID,
		summary: []string{
			fmt.Sprintf("提案编号：%s（状态:%s 动作:%s）", SafeText(p.ProposalID), SafeText(p.Status), SafeText(p.Action)),
			"将取消该提案或请求停止其在途执行。",
		},
	}
	it.sub = interactionScreenConfirm
	return nil
}

func (m *model) handleInteractionConfirmKey(key string) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	switch key {
	case "esc", "n":
		it.confirm = nil
		it.confirmScrollY = 0
		it.sub = interactionScreenMain
		it.notice = "已取消操作，未提交。"
		return m, nil
	case "up", "k":
		it.confirmScrollY = max(it.confirmScrollY-1, 0)
	case "down", "j":
		it.confirmScrollY++
	case "pgup":
		it.confirmScrollY = max(it.confirmScrollY-max(m.listHeight()-2, 3), 0)
	case "pgdown":
		it.confirmScrollY += max(m.listHeight()-2, 3)
	case "y", "enter":
		return m, m.executeInteractionConfirm()
	}
	return m, nil
}

func (m *model) executeInteractionConfirm() tea.Cmd {
	if !m.requireInteractionReady("确认操作") {
		return nil
	}
	it := &m.board.interaction
	if it.confirm == nil {
		it.sub = interactionScreenMain
		return nil
	}
	spec := *it.confirm
	it.confirm = nil
	it.sub = interactionScreenMain

	client, expectedInst, _, boundGen := m.interactionBackend()
	switch spec.kind {
	case interactionConfirmRevoke:
		cmdID := newInteractionCmdID("rev")
		args := uiprotocol.InteractionRevokeArgs{
			InteractionCommandMeta: m.interactionCommandMeta(cmdID),
			GrantID:                spec.grantID,
		}
		it.busy, it.busyAction, it.lastCommandID = true, "撤销授权", cmdID
		it.unknownCmdID, it.unknownCmdKind, it.unknownTargetID = "", "", ""
		m.bumpInteractionReadWatermark()
		return startInteractionRPC(&it.actCancel, &it.actGen, client,
			func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionGrantOut, error) {
				return c.InteractionRevoke(ctx, args)
			},
			uiprotocol.FuncInteractionRevoke, args,
			func(gen int, out uiprotocol.InteractionGrantOut, err error) tea.Msg {
				return interactionRevokeMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, cmdID: cmdID, grantID: spec.grantID, out: out, err: err}
			},
		)
	case interactionConfirmDeliveryRegrant:
		live, found := findDeliveryVerification(it.data.DeliveryVerifications, spec.deliveryID, spec.deliveryVersion)
		if !found {
			it.notice = fmt.Sprintf("交付 %s v%d 已不在当前目标交付列表中，已取消重新授权。",
				SafeText(spec.deliveryID), spec.deliveryVersion)
			return nil
		}
		if ok, reason := canGrantDeliveryVerify(live); !ok {
			it.notice = reason
			return nil
		}
		if isDeliveryVerificationMismatch(live) {
			liveRecID, _, _ := deliveryMismatchReference(live, it.data.Receipts)
			if spec.receiptID != "" && liveRecID != "" && liveRecID != spec.receiptID {
				it.notice = fmt.Sprintf("交付 %s v%d 已出现更新的不一致回执 %s（原确认绑定 %s），请先按 e 查看最新证据后重新按 g 确认。",
					SafeText(live.DeliveryID), live.DeliveryVersion, SafeText(liveRecID), SafeText(spec.receiptID))
				return nil
			}
			return m.openInteractionGrantFormForDeliveryDirect(live, true, firstNonEmpty(liveRecID, spec.receiptID))
		}
		return m.openInteractionGrantFormForDeliveryDirect(live, false, "")
	case interactionConfirmStopProposal, interactionConfirmStopGoal:
		cmdID := newInteractionCmdID("stop")
		args := uiprotocol.InteractionStopArgs{
			InteractionCommandMeta: m.interactionCommandMeta(cmdID),
			ProposalID:             spec.proposalID,
		}
		it.busy, it.busyAction, it.lastCommandID = true, "停止受控动作", cmdID
		it.unknownCmdID, it.unknownCmdKind, it.unknownTargetID = "", "", ""
		m.bumpInteractionReadWatermark()
		return startInteractionRPC(&it.actCancel, &it.actGen, client,
			func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionStopOut, error) {
				return c.InteractionStop(ctx, args)
			},
			uiprotocol.FuncInteractionStop, args,
			func(gen int, out uiprotocol.InteractionStopOut, err error) tea.Msg {
				return interactionStopMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, cmdID: cmdID, proposalID: spec.proposalID, out: out, err: err}
			},
		)
	}
	return nil
}

func (m *model) handleInteractionRevokeMsg(msg interactionRevokeMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	if msg.gen != it.actGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markInteractionBackendChanged()
			m.stopInteractionPolling()
			it.finishWriteErrFor("撤销授权", msg.cmdID, "revoke", msg.grantID, msg.err)
			return m, nil
		}
		it.finishWriteErrFor("撤销授权", msg.cmdID, "revoke", msg.grantID, msg.err)
		if !m.isInteractionScreenActive() {
			return m, nil
		}
		return m, m.scheduleInteractionPoll()
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, "", nil); bad {
		it.busy, it.busyAction = false, ""
		m.markInteractionBackendChanged()
		m.stopInteractionPolling()
		it.errText, it.notice = reason, reason
		return m, nil
	}
	m.bumpInteractionReadWatermark()
	it.busy, it.busyAction, it.errText = false, "", ""
	prevSelectedID := it.selectedItemID()
	revGrantID := firstNonEmpty(msg.out.Grant.GrantID, msg.grantID)
	for i := range it.data.Grants {
		if it.data.Grants[i].GrantID == revGrantID {
			if msg.out.Grant.Status != "" {
				it.data.Grants[i].Status = msg.out.Grant.Status
			} else {
				it.data.Grants[i].Status = "revoked"
			}
			if msg.out.Grant.RevokedAt != nil {
				it.data.Grants[i].RevokedAt = msg.out.Grant.RevokedAt
			}
			if msg.out.Grant.RevokedReason != "" {
				it.data.Grants[i].RevokedReason = msg.out.Grant.RevokedReason
			}
			break
		}
	}
	it.restoreSelectedItemID(prevSelectedID)
	it.dispatchedAwaiting = pruneInteractionDispatchedTrackers(
		it.dispatchedAwaiting, it.goalID, it.goalRev, it.data, interactionNow(),
	)
	it.notice = fmt.Sprintf("已撤销授权 %s（状态:%s，当前%s）。",
		SafeText(revGrantID), SafeText(firstNonEmpty(msg.out.Grant.Status, "revoked")), it.formatGrantCountSummary())
	if !m.isInteractionScreenActive() {
		return m, nil
	}
	return m, m.startInteractionGet()
}

func (m *model) handleInteractionStopMsg(msg interactionStopMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	if msg.gen != it.actGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markInteractionBackendChanged()
			m.stopInteractionPolling()
			it.finishWriteErrFor("停止动作", msg.cmdID, "stop", msg.proposalID, msg.err)
			return m, nil
		}
		it.finishWriteErrFor("停止动作", msg.cmdID, "stop", msg.proposalID, msg.err)
		if !m.isInteractionScreenActive() {
			return m, nil
		}
		return m, m.scheduleInteractionPoll()
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, "", nil); bad {
		it.busy, it.busyAction = false, ""
		m.markInteractionBackendChanged()
		m.stopInteractionPolling()
		it.errText, it.notice = reason, reason
		return m, nil
	}
	m.bumpInteractionReadWatermark()
	it.busy, it.busyAction, it.errText = false, "", ""
	if len(msg.out.Stop.CanceledProposals) > 0 && len(it.dispatchedAwaiting) > 0 {
		for _, pid := range msg.out.Stop.CanceledProposals {
			delete(it.dispatchedAwaiting, pid)
		}
	}
	it.notice = fmt.Sprintf("停止请求已受理（状态:%s(%s)，取消提案:%d，已停:%d）。",
		interactionStopStateLabel(msg.out.Stop.StopState), SafeText(msg.out.Stop.StopState),
		len(msg.out.Stop.CanceledProposals), len(msg.out.Stop.StoppedClaims))
	if !m.isInteractionScreenActive() {
		return m, nil
	}
	return m, m.startInteractionGet()
}

// --- 交付核验快捷交互（复用原有审批、核对与私有证据流程） ---

func (m *model) activateSelectedDeliveryVerification() tea.Cmd {
	it := &m.board.interaction
	v, ok := it.selectedDeliveryVerification()
	if !ok {
		it.notice = "当前目标尚无可核验的交付记录。"
		return nil
	}
	pres := deriveDeliveryVerificationPresentation(v, it.data.Proposals, it.data.Receipts)
	if pres.PendingProposal != nil {
		return m.openInteractionReviewForProposal(*pres.PendingProposal)
	}
	if len(v.EvidenceIDs) > 0 || (pres.LatestReceipt != nil && (len(pres.LatestReceipt.AfterEvidence) > 0 || len(pres.LatestReceipt.BeforeEvidence) > 0)) {
		return m.startInteractionEvidenceFromDelivery()
	}
	if okGrant, reason := canGrantDeliveryVerify(v); !okGrant {
		it.notice = reason
		return nil
	}
	if okPropose, reason := it.canProposeDeliveryVerify(v, "", "", "", nil); !okPropose {
		it.notice = reason
		return nil
	}
	it.notice = fmt.Sprintf("交付 %s v%d 尚未有待审提案或证据：按 g 授予核验权限，按 p 发起结构化核验提案。",
		SafeText(v.DeliveryID), v.DeliveryVersion)
	return nil
}

func (m *model) startInteractionReconcileFromDelivery() tea.Cmd {
	if !m.requireInteractionReady("核对回执") {
		return nil
	}
	it := &m.board.interaction
	v, ok := it.selectedDeliveryVerification()
	if !ok {
		it.notice = "请先在交付核验区选中一条交付记录。"
		return nil
	}
	pres := deriveDeliveryVerificationPresentation(v, it.data.Proposals, it.data.Receipts)
	var target *uiprotocol.InteractionReceipt
	for i := range pres.MatchedReceipts {
		if interactionReceiptNeedsReconcile(pres.MatchedReceipts[i]) {
			cp := pres.MatchedReceipts[i]
			target = &cp
			break
		}
	}
	if target == nil && pres.LatestReceipt != nil {
		target = pres.LatestReceipt
	}
	if target == nil && v.LatestReceiptID != "" {
		for i := range it.data.Receipts {
			if it.data.Receipts[i].ReceiptID == v.LatestReceiptID {
				cp := it.data.Receipts[i]
				target = &cp
				break
			}
		}
	}
	if target == nil {
		it.notice = fmt.Sprintf("交付 %s v%d 尚无需要核对的执行回执。", SafeText(v.DeliveryID), v.DeliveryVersion)
		return nil
	}
	return m.startInteractionReconcileByReceipt(*target)
}

func (m *model) startInteractionEvidenceFromDelivery() tea.Cmd {
	it := &m.board.interaction
	if it.goalID == "" {
		it.notice = "未绑定目标，无法查询证据。"
		return nil
	}
	v, ok := it.selectedDeliveryVerification()
	if !ok {
		it.notice = "请先在交付核验区选中一条交付记录再按 e 查看证据。"
		return nil
	}
	evID := ""
	pres := deriveDeliveryVerificationPresentation(v, it.data.Proposals, it.data.Receipts)
	if pres.LatestReceipt != nil {
		if len(pres.LatestReceipt.AfterEvidence) > 0 {
			evID = pres.LatestReceipt.AfterEvidence[0].EvidenceID
		} else if len(pres.LatestReceipt.BeforeEvidence) > 0 {
			evID = pres.LatestReceipt.BeforeEvidence[0].EvidenceID
		}
	}
	if evID == "" && len(v.EvidenceIDs) > 0 {
		evID = v.EvidenceIDs[len(v.EvidenceIDs)-1]
	}
	if evID == "" {
		it.notice = fmt.Sprintf("交付 %s v%d 尚无关联的私有证据引用。", SafeText(v.DeliveryID), v.DeliveryVersion)
		return nil
	}
	return m.startInteractionEvidenceByID(evID)
}

// --- 只读核对不明回执 ---

func (m *model) startInteractionReconcile() tea.Cmd {
	if !m.requireInteractionReady("核对回执") {
		return nil
	}
	it := &m.board.interaction
	r, ok := it.selectedReceipt()
	if !ok {
		it.notice = "请先在回执区选中一条回执再按 c 发起只读核对。"
		return nil
	}
	return m.startInteractionReconcileByReceipt(r)
}

func (m *model) startInteractionReconcileByReceipt(r uiprotocol.InteractionReceipt) tea.Cmd {
	it := &m.board.interaction
	cmdID := newInteractionCmdID("rec")
	args := uiprotocol.InteractionReconcileArgs{
		InteractionCommandMeta: m.interactionCommandMeta(cmdID),
		ReceiptID:              r.ReceiptID,
	}
	it.busy, it.busyAction, it.lastCommandID = true, "只读核对回执 "+r.ReceiptID, cmdID
	m.bumpInteractionReadWatermark()
	it.notice = fmt.Sprintf("正在只读核对回执 %s（绝不重放原动作）…", SafeText(r.ReceiptID))
	client, expectedInst, _, boundGen := m.interactionBackend()
	return startInteractionRPC(&it.actCancel, &it.actGen, client,
		func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionReconcileOut, error) {
			return c.InteractionReconcile(ctx, args)
		},
		uiprotocol.FuncInteractionReconcile, args,
		func(gen int, out uiprotocol.InteractionReconcileOut, err error) tea.Msg {
			return interactionReconcileMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, cmdID: cmdID, receiptID: r.ReceiptID, out: out, err: err}
		},
	)
}

func (m *model) handleInteractionReconcileMsg(msg interactionReconcileMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	if msg.gen != it.actGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markInteractionBackendChanged()
			m.stopInteractionPolling()
			it.finishWriteErrFor("只读核对", msg.cmdID, "reconcile", msg.receiptID, msg.err)
			return m, nil
		}
		it.finishWriteErrFor("只读核对", msg.cmdID, "reconcile", msg.receiptID, msg.err)
		if !m.isInteractionScreenActive() {
			return m, nil
		}
		return m, m.scheduleInteractionPoll()
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, "", nil); bad {
		it.busy, it.busyAction = false, ""
		m.markInteractionBackendChanged()
		m.stopInteractionPolling()
		it.errText, it.notice = reason, reason
		return m, nil
	}
	m.bumpInteractionReadWatermark()
	it.busy, it.busyAction, it.errText = false, "", ""
	it.unknownCmdID, it.unknownCmdKind, it.unknownTargetID = "", "", ""
	for i := range it.data.Receipts {
		if it.data.Receipts[i].ReceiptID == msg.out.Receipt.ReceiptID {
			it.data.Receipts[i] = msg.out.Receipt
			break
		}
	}
	it.notice = fmt.Sprintf("核对完成（未重放动作）：回执 %s 效果=%s(%s)（%s）。",
		SafeText(msg.out.Receipt.ReceiptID),
		interactionEffectStatusLabel(msg.out.Receipt.EffectStatus),
		SafeText(msg.out.Receipt.EffectStatus),
		SafeText(msg.out.Receipt.Summary))
	if !m.isInteractionScreenActive() {
		return m, nil
	}
	return m, m.startInteractionGet()
}

// --- 私有证据只读查询（不含本机路径） ---

func (m *model) startInteractionEvidenceFromReceipt() tea.Cmd {
	it := &m.board.interaction
	if it.goalID == "" {
		it.notice = "未绑定目标，无法查询证据。"
		return nil
	}
	r, ok := it.selectedReceipt()
	if !ok {
		it.notice = "请先在回执区选中一条回执再按 e 或 Enter 查看证据。"
		return nil
	}
	var evID string
	if len(r.AfterEvidence) > 0 {
		evID = r.AfterEvidence[0].EvidenceID
	} else if len(r.BeforeEvidence) > 0 {
		evID = r.BeforeEvidence[0].EvidenceID
	}
	if evID == "" {
		it.notice = "该回执没有关联的证据引用。"
		return nil
	}
	return m.startInteractionEvidenceByID(evID)
}

func (m *model) startInteractionEvidenceByID(evID string) tea.Cmd {
	it := &m.board.interaction
	if it.goalID == "" {
		it.notice = "未绑定目标，无法查询证据。"
		return nil
	}
	evID = strings.TrimSpace(evID)
	if evID == "" {
		it.notice = "缺少有效的证据引用编号。"
		return nil
	}
	it.evidenceLoading = true
	it.evidenceOut = nil
	it.evidenceErr = ""
	it.evidenceY = 0
	it.sub = interactionScreenEvidence

	client, expectedInst, expectedWS, boundGen := m.interactionBackend()
	args := uiprotocol.InteractionEvidenceArgs{
		ExpectedWorkspaceID: firstNonEmpty(expectedWS, it.workspaceID),
		GoalID:              it.goalID,
		EvidenceID:          evID,
	}
	return startInteractionRPC(&it.actCancel, &it.actGen, client,
		func(ctx context.Context, c *uiclient.Client) (uiprotocol.InteractionEvidenceOut, error) {
			return c.InteractionEvidence(ctx, args)
		},
		uiprotocol.FuncInteractionEvidence, args,
		func(gen int, out uiprotocol.InteractionEvidenceOut, err error) tea.Msg {
			return interactionEvidenceMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, out: out, err: err}
		},
	)
}

func (m *model) handleInteractionEvidenceMsg(msg interactionEvidenceMsg) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	if msg.gen != it.actGen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	it.evidenceLoading = false
	if msg.err != nil {
		if backendChanged(msg.err) {
			m.markInteractionBackendChanged()
			m.stopInteractionPolling()
		}
		it.evidenceErr = SafeText(msg.err.Error())
		return m, nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, "", nil); bad {
		m.markInteractionBackendChanged()
		m.stopInteractionPolling()
		it.evidenceErr = reason
		it.notice = reason
		return m, nil
	}
	cp := msg.out
	it.evidenceOut = &cp
	if len(msg.out.SafeControls) > 0 {
		safe := make([]uiprotocol.InteractionControlRef, 0, len(msg.out.SafeControls))
		for _, c := range msg.out.SafeControls {
			if sens, _ := isSensitiveInteractionControl(c); sens {
				continue
			}
			safe = append(safe, c)
		}
		if len(safe) > 0 {
			if it.cachedSafeControls == nil {
				it.cachedSafeControls = map[string][]uiprotocol.InteractionControlRef{}
			}
			goalKey := strings.TrimSpace(firstNonEmpty(msg.out.Evidence.GoalID, it.goalID))
			if goalKey != "" {
				it.cachedSafeControls[goalKey] = safe
			}
			if rcID := strings.TrimSpace(msg.out.Evidence.ReceiptID); rcID != "" {
				for _, r := range it.data.Receipts {
					if r.ReceiptID == rcID && r.Delivery != nil {
						dk := deliveryPreviewCacheKey(goalKey, r.Delivery.DeliveryID, r.Delivery.DeliveryVersion)
						it.cachedSafeControls[dk] = safe
						break
					}
				}
			}
		}
	}
	return m, nil
}

func (m *model) handleInteractionEvidenceKey(key string) (tea.Model, tea.Cmd) {
	it := &m.board.interaction
	switch key {
	case "esc":
		it.sub = interactionScreenMain
		it.evidenceOut = nil
		it.evidenceErr = ""
	case "up", "k":
		it.evidenceY = max(it.evidenceY-1, 0)
	case "down", "j":
		it.evidenceY++
	case "pgup":
		it.evidenceY = max(it.evidenceY-max(m.listHeight()-2, 3), 0)
	case "pgdown":
		it.evidenceY += max(m.listHeight()-2, 3)
	}
	return m, nil
}

// applyInteractionPrefill 在从主对话进入现有工具终端并收到首屏快照后，执行一次性只读首屏填充或定位。
// 绝不自动提交授权、提案或批准，绝不猜测窗口 ID。
func (m *model) applyInteractionPrefill(prefill interactionActionPrefill) tea.Cmd {
	it := &m.board.interaction
	switch prefill.kind {
	case interactionPrefillGrant:
		return m.applyInteractionGrantPrefill(prefill)
	case interactionPrefillReview:
		it.section = interactionSecProposals
		it.cursor, it.detailY = 0, 0
		if pid := strings.TrimSpace(prefill.proposalID); pid != "" {
			for i, p := range it.data.Proposals {
				if p.ProposalID == pid {
					it.cursor = i
					if p.Status == "pending" {
						return m.openInteractionReview()
					}
					it.notice = fmt.Sprintf("提案 %s 当前状态为 %s，无需再次审批；可按 4 查看回执与证据。",
						SafeText(p.ProposalID), SafeText(p.Status))
					return nil
				}
			}
		}
		it.clampCursor()
		return nil
	case interactionPrefillEvidence:
		it.section = interactionSecReceipts
		it.cursor, it.detailY = 0, 0
		for i, r := range it.data.Receipts {
			if (prefill.receiptID != "" && r.ReceiptID == prefill.receiptID) ||
				(prefill.proposalID != "" && r.ProposalID == prefill.proposalID) {
				it.cursor = i
				return m.startInteractionEvidenceFromReceipt()
			}
		}
		it.clampCursor()
		return nil
	case interactionPrefillMain:
		it.section = prefill.section
		it.cursor, it.detailY = 0, 0
		it.clampCursor()
		return nil
	default:
		return nil
	}
}

func (m *model) applyInteractionGrantPrefill(prefill interactionActionPrefill) tea.Cmd {
	it := &m.board.interaction
	if it.goalID == "" {
		it.section = interactionSecDrivers
		it.notice = "当前尚未绑定活动目标，无法预填授权范围；请先建立或选择目标。"
		return nil
	}
	if len(it.data.Drivers) == 0 {
		it.section = interactionSecDrivers
		it.notice = "当前无可用驱动，无法授予工具范围。"
		return nil
	}
	driverIdx := -1
	wantDriver := strings.TrimSpace(prefill.driverID)
	for i, d := range it.data.Drivers {
		if wantDriver != "" && d.ID == wantDriver {
			if !d.Enabled || !d.Available {
				it.section = interactionSecDrivers
				it.cursor = i
				it.notice = fmt.Sprintf("驱动 %s 当前不可用或已停用，无法预填授权；请先检查驱动状态。", SafeText(d.ID))
				return nil
			}
			driverIdx = i
			break
		}
	}
	if driverIdx < 0 && wantDriver != "" {
		it.section = interactionSecDrivers
		it.notice = fmt.Sprintf("未在当前实例找到已登记的驱动 %s，无法预填授权。", SafeText(wantDriver))
		return nil
	}

	cmd := m.openInteractionGrantForm()
	if it.sub != interactionScreenGrantForm {
		return cmd
	}
	if driverIdx >= 0 {
		it.formDriverIdx = driverIdx
		it.syncTargetKindForDriver()
	}

	// 按后台推导的最小必需作用域设置勾选，绝不扩大未请求的权限。
	switch strings.TrimSpace(prefill.requiredScope) {
	case uiprotocol.InteractionScopeObserve:
		it.formScopeMask = 1
	case uiprotocol.InteractionScopeScreenshot:
		it.formScopeMask = 2
	case uiprotocol.InteractionScopeInteract:
		it.formScopeMask = 4
	}

	wantKind := strings.TrimSpace(prefill.target.Kind)
	if wantKind == "" && len(prefill.allowedTargets) > 0 {
		wantKind = strings.TrimSpace(prefill.allowedTargets[0].Kind)
	}
	if wantKind == uiprotocol.InteractionTargetWindow {
		for _, k := range it.allowedTargetKinds() {
			if k == uiprotocol.InteractionTargetWindow {
				it.formTargetIdx = 1
				break
			}
		}
	} else if wantKind == uiprotocol.InteractionTargetSite {
		for _, k := range it.allowedTargetKinds() {
			if k == uiprotocol.InteractionTargetSite {
				it.formTargetIdx = 0
				break
			}
		}
	}

	it.formBindingIdx = -1
	it.formBoundProcessID = 0
	it.rebuildGrantFields(false)

	if it.currentTargetKind() == uiprotocol.InteractionTargetSite {
		origin := strings.TrimSpace(prefill.target.SiteOrigin)
		pathPrefix := "/"
		if len(prefill.allowedTargets) > 0 {
			if v := strings.TrimSpace(prefill.allowedTargets[0].SiteOrigin); v != "" {
				origin = v
			}
			if v := strings.TrimSpace(prefill.allowedTargets[0].PathPrefix); v != "" {
				pathPrefix = v
			}
		}
		if origin != "" {
			it.setFieldValue(interactionFieldSiteOrigin, origin)
		}
		if pathPrefix != "" {
			it.setFieldValue(interactionFieldPathPrefix, pathPrefix)
		}
		it.notice = "已根据动作提议首屏预填最小站点授权范围（未自动提交）；核对后按 Enter 授予，Esc 取消返回。"
		return cmd
	}

	// 窗口场景：只预填受信应用标识，严禁把模糊窗口标题充当 WindowID；优先引导从受信候选绑定。
	appID := strings.TrimSpace(prefill.target.AppID)
	windowID := strings.TrimSpace(prefill.target.WindowID)
	titlePrefix := ""
	if len(prefill.allowedTargets) > 0 {
		if v := strings.TrimSpace(prefill.allowedTargets[0].AppID); v != "" {
			appID = v
		}
		if v := strings.TrimSpace(prefill.allowedTargets[0].WindowID); v != "" {
			windowID = v
		}
		if v := strings.TrimSpace(prefill.allowedTargets[0].WindowTitlePrefix); v != "" {
			titlePrefix = v
		}
	}
	var matchedBindings []int
	if len(it.formBindings) > 0 {
		for i, b := range it.formBindings {
			if appID != "" && !strings.EqualFold(b.appID, appID) {
				continue
			}
			if windowID != "" && b.windowID != windowID {
				continue
			}
			matchedBindings = append(matchedBindings, i)
		}
	}
	if len(matchedBindings) == 1 {
		it.applyFormBinding(matchedBindings[0])
		it.notice = "已从当前目标唯一受信窗口候选预填精确绑定（未自动提交）；核对后按 Enter 授予，或按 Ctrl+B 切换候选。"
		return cmd
	}
	if appID != "" {
		it.setFieldValue(interactionFieldAppID, appID)
	}
	if windowID != "" && !prefill.needsWinBind {
		it.setFieldValue(interactionFieldWindowID, windowID)
	}
	if titlePrefix != "" {
		it.setFieldValue(interactionFieldWindowTitlePref, titlePrefix)
	}
	if len(matchedBindings) > 1 {
		it.notice = fmt.Sprintf("检测到 %d 个匹配应用 %s 的受信窗口候选（绝不猜测窗口）；请按 Ctrl+B 显式选择精确窗口后再按 Enter 授予。",
			len(matchedBindings), SafeText(appID))
	} else if prefill.needsWinBind || windowID == "" {
		if len(it.formBindings) > 0 {
			it.notice = "已预填应用标识（绝不把窗口标题充当窗口编号）；请按 Ctrl+B 从受信窗口候选选择精确窗口，核对后 Enter 授予。"
		} else {
			it.notice = "已预填应用标识（绝不猜测窗口编号）；请核对并填写精确原生 WindowID 后按 Enter 授予，Esc 取消返回。"
		}
	}
	return cmd
}
