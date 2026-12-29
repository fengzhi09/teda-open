package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"teda/internal/backend"
	"teda/internal/uiprotocol"
)

const (
	webProjectDraftEntrySendBoard   = "board_send"
	webProjectDraftEntrySendPending = "board_pending_send"
)

// webProjectDraftSend 是宿主短期内存中的冻结原发送快照；正文、原会话引用与原路由引用不回传浏览器。
type webProjectDraftSend struct {
	sourceEntry       string
	commandID         string
	text              string
	editVersion       uint64
	routeWindowID     string
	advisorID         string
	goalID            string
	goalRevision      uint64
	initialGoalID     string
	initialGoalRev    uint64
	routeRef          string
	chatSendRaw       string
	chatSend          uiprotocol.ChatSendArgs
	chatSendCanonical string
	accepted          bool
}

func validateProjectDraftSendRequest(p webProjectBinding, in *uiprotocol.WebProjectDraftRequest, creator bool) bool {
	if creator || (in.Entry != uiprotocol.WebProjectDraftEntryBoard && in.Entry != uiprotocol.WebProjectDraftEntryBoardPending) ||
		in.AdvisorID == "" || !webProjectDraftRouteWindow.MatchString(in.TabLocator) {
		return false
	}
	if in.CommandID == "" {
		if in.Op != uiprotocol.WebProjectDraftOpSendStatus {
			return false
		}
	} else if !webProjectCommandID.MatchString(in.CommandID) {
		return false
	}
	if in.Entry == uiprotocol.WebProjectDraftEntryBoardPending && (in.GoalID != "" || in.GoalRevision != 0) {
		return false
	}
	if in.TargetGoalID == "" && in.TargetGoalRevision != 0 {
		return false
	}
	if in.TargetGoalID != "" && (!webProjectDraftGoalID.MatchString(in.TargetGoalID) || in.TargetGoalRevision == 0) {
		return false
	}
	if in.InitialGoalID == "" && in.InitialGoalRevision != 0 {
		return false
	}
	if in.InitialGoalID != "" && (!webProjectDraftGoalID.MatchString(in.InitialGoalID) || in.InitialGoalRevision == 0) {
		return false
	}
	if in.RouteRef != "" {
		// 本切片只恢复同工程手动选择的原发送；跨工程自动 route_ref 维持原通路，不经新入口绕过宿主授权。
		return false
	}
	switch in.Op {
	case uiprotocol.WebProjectDraftOpArmSend:
		if in.EditVersion == 0 || in.Text == nil || *in.Text == "" ||
			len(*in.Text) > uiprotocol.WebProjectDraftMaxTextBytes ||
			len(in.ChatSend) == 0 || len(in.ChatSend) > backend.MaxBodyBytes ||
			in.TargetGoalID == "" || in.TargetGoalRevision == 0 {
			return false
		}
		if in.Entry == uiprotocol.WebProjectDraftEntryBoard &&
			(in.GoalID != in.TargetGoalID || in.GoalRevision != in.TargetGoalRevision) {
			return false
		}
		_, ok := decodeProjectDraftSendChat(p, *in)
		return ok
	case uiprotocol.WebProjectDraftOpSendStatus, uiprotocol.WebProjectDraftOpRetrySend:
		if in.EditVersion != 0 || in.Text != nil || len(in.ChatSend) != 0 ||
			in.InitialGoalID != "" || in.InitialGoalRevision != 0 || in.RouteRef != "" {
			return false
		}
		if in.Entry == uiprotocol.WebProjectDraftEntryBoard && (in.GoalID == "" || in.GoalRevision == 0) {
			return false
		}
		if in.Entry == uiprotocol.WebProjectDraftEntryBoard && in.TargetGoalID != "" &&
			(in.TargetGoalID != in.GoalID || in.TargetGoalRevision != in.GoalRevision) {
			return false
		}
		return true
	default:
		return false
	}
}

func decodeProjectDraftSendChat(p webProjectBinding, in uiprotocol.WebProjectDraftRequest) (uiprotocol.ChatSendArgs, bool) {
	var chat uiprotocol.ChatSendArgs
	if in.Text == nil || uiprotocol.DecodeStrict(in.ChatSend, &chat) != nil {
		return chat, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(in.ChatSend, &fields) != nil {
		return chat, false
	}
	if _, ok := fields["recovery_retry"]; ok {
		return chat, false
	}
	var version, requestID string
	if raw, ok := fields["api_version"]; ok {
		_ = json.Unmarshal(raw, &version)
	}
	if raw, ok := fields["request_id"]; ok {
		_ = json.Unmarshal(raw, &requestID)
	}
	if version != uiprotocol.APIVersion || requestID == "" {
		return chat, false
	}
	if chat.CommandID != in.CommandID || chat.AgentRef != in.AdvisorID ||
		chat.ExpectedBackendInstanceID != p.info.InstanceID || chat.RouteWindowID != in.TabLocator ||
		chat.GoalID != in.TargetGoalID || chat.GoalRouteRef == "" ||
		len(chat.Text) > uiprotocol.WebProjectDraftMaxTextBytes {
		return chat, false
	}
	if chat.DraftAnswer == nil {
		if chat.Text != *in.Text {
			return chat, false
		}
	} else if chat.Text != "" && chat.Text != *in.Text {
		return chat, false
	}
	return chat, true
}

func canonicalProjectDraftSendChat(raw json.RawMessage) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return string(raw)
	}
	delete(fields, "api_version")
	delete(fields, "request_id")
	out, err := json.Marshal(fields)
	if err != nil {
		return string(raw)
	}
	return string(out)
}

func buildProjectDraftSend(in uiprotocol.WebProjectDraftRequest, chat uiprotocol.ChatSendArgs) webProjectDraftSend {
	return webProjectDraftSend{
		sourceEntry: in.Entry, commandID: in.CommandID, text: *in.Text, editVersion: in.EditVersion,
		routeWindowID: in.TabLocator, advisorID: in.AdvisorID,
		goalID: in.TargetGoalID, goalRevision: in.TargetGoalRevision,
		initialGoalID: in.InitialGoalID, initialGoalRev: in.InitialGoalRevision,
		routeRef: in.RouteRef, chatSendRaw: string(in.ChatSend), chatSend: chat,
		chatSendCanonical: canonicalProjectDraftSendChat(in.ChatSend),
	}
}

func sameProjectDraftSend(a, b webProjectDraftSend) bool {
	return a.sourceEntry == b.sourceEntry && a.commandID == b.commandID && a.text == b.text &&
		a.editVersion == b.editVersion && a.routeWindowID == b.routeWindowID && a.advisorID == b.advisorID &&
		a.goalID == b.goalID && a.goalRevision == b.goalRevision &&
		a.initialGoalID == b.initialGoalID && a.initialGoalRev == b.initialGoalRev &&
		a.routeRef == b.routeRef && a.chatSendCanonical == b.chatSendCanonical
}

func projectDraftSendEntryName(source string) string {
	if source == uiprotocol.WebProjectDraftEntryBoard {
		return webProjectDraftEntrySendBoard
	}
	return webProjectDraftEntrySendPending
}

func projectDraftSendKey(base webProjectDraftKey, send webProjectDraftSend) webProjectDraftKey {
	key := base
	key.entry = projectDraftSendEntryName(send.sourceEntry)
	key.command = send.commandID
	key.goal = send.goalID
	key.goalRevision = send.goalRevision
	return key
}

func projectDraftSendOut(p webProjectBinding, in uiprotocol.WebProjectDraftRequest, send *uiprotocol.WebProjectDraftSendOut) uiprotocol.WebProjectDraftOut {
	out := uiprotocol.WebProjectDraftOut{
		InstanceID: p.info.InstanceID, WorkspaceID: p.info.WorkspaceID,
		Entry: in.Entry, AdvisorID: in.AdvisorID, GoalID: in.GoalID, GoalRevision: in.GoalRevision,
		State: uiprotocol.WebProjectDraftStateEmpty,
	}
	out.Send = send
	return out
}

func projectDraftSendState(commandID, goalID string, goalRevision uint64, state string, retryable bool) *uiprotocol.WebProjectDraftSendOut {
	return &uiprotocol.WebProjectDraftSendOut{
		CommandID: commandID, GoalID: goalID, GoalRevision: goalRevision,
		State: state, Retryable: retryable,
	}
}

func (h *webProjectsHandler) findProjectDraftSendLocked(base webProjectDraftKey, in uiprotocol.WebProjectDraftRequest) (webProjectDraftKey, webProjectDraftEntry, bool) {
	wantEntry := projectDraftSendEntryName(in.Entry)
	for key, entry := range h.drafts {
		if entry.send == nil || key.entry != wantEntry || key.command != in.CommandID {
			continue
		}
		if key.session != base.session || key.project != base.project || key.workspace != base.workspace ||
			key.instance != base.instance || key.tab != base.tab || key.advisor != base.advisor {
			continue
		}
		if in.Entry == uiprotocol.WebProjectDraftEntryBoard &&
			(key.goal != in.GoalID || key.goalRevision != in.GoalRevision) {
			continue
		}
		if in.TargetGoalID != "" && (key.goal != in.TargetGoalID || key.goalRevision != in.TargetGoalRevision) {
			continue
		}
		return key, entry, true
	}
	return webProjectDraftKey{}, webProjectDraftEntry{}, false
}

// findLatestProjectDraftSendLocked 在精确来源/目标范围内按最近更新时间找一个冻结发送；仅用于只读状态查询。
func (h *webProjectsHandler) findLatestProjectDraftSendLocked(base webProjectDraftKey, in uiprotocol.WebProjectDraftRequest) (webProjectDraftKey, webProjectDraftEntry, bool) {
	wantEntry := projectDraftSendEntryName(in.Entry)
	var foundKey webProjectDraftKey
	var foundEntry webProjectDraftEntry
	matched := false
	for key, entry := range h.drafts {
		if entry.send == nil || key.entry != wantEntry {
			continue
		}
		if in.CommandID != "" && key.command != in.CommandID {
			continue
		}
		if key.session != base.session || key.project != base.project || key.workspace != base.workspace ||
			key.instance != base.instance || key.tab != base.tab || key.advisor != base.advisor {
			continue
		}
		if in.Entry == uiprotocol.WebProjectDraftEntryBoard &&
			(key.goal != in.GoalID || key.goalRevision != in.GoalRevision) {
			continue
		}
		if in.TargetGoalID != "" && (key.goal != in.TargetGoalID || key.goalRevision != in.TargetGoalRevision) {
			continue
		}
		if !matched || entry.updated.After(foundEntry.updated) ||
			(entry.updated.Equal(foundEntry.updated) && key.command > foundKey.command) {
			foundKey, foundEntry, matched = key, entry, true
		}
	}
	return foundKey, foundEntry, matched
}

func (h *webProjectsHandler) findProjectDraftSendCommandLocked(base webProjectDraftKey, commandID string) (webProjectDraftKey, webProjectDraftEntry, bool) {
	for key, entry := range h.drafts {
		if entry.send == nil || key.command != commandID {
			continue
		}
		if key.entry != webProjectDraftEntrySendBoard && key.entry != webProjectDraftEntrySendPending {
			continue
		}
		if key.session != base.session || key.project != base.project || key.workspace != base.workspace ||
			key.instance != base.instance || key.tab != base.tab || key.advisor != base.advisor {
			continue
		}
		return key, entry, true
	}
	return webProjectDraftKey{}, webProjectDraftEntry{}, false
}

func (h *webProjectsHandler) projectDraftSendOperation(w http.ResponseWriter, ctx context.Context, p webProjectBinding, cookie, csrf string, in uiprotocol.WebProjectDraftRequest, baseKey webProjectDraftKey, sessionExpires time.Time, draftEpoch uint64, sessionKey webProjectDraftSessionKey) {
	switch in.Op {
	case uiprotocol.WebProjectDraftOpArmSend:
		h.projectDraftArmSend(w, ctx, p, cookie, csrf, in, baseKey, sessionExpires, draftEpoch, sessionKey)
	case uiprotocol.WebProjectDraftOpSendStatus:
		h.projectDraftSendStatus(w, ctx, p, cookie, csrf, in, baseKey, sessionExpires, draftEpoch, sessionKey)
	case uiprotocol.WebProjectDraftOpRetrySend:
		h.projectDraftRetrySend(w, ctx, p, cookie, csrf, in, baseKey, sessionExpires, draftEpoch, sessionKey)
	default:
		writeProjectProblem(w, p.info.InstanceID, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "草稿操作无效。")
	}
}

func (h *webProjectsHandler) projectDraftArmSend(w http.ResponseWriter, ctx context.Context, p webProjectBinding, cookie, csrf string, in uiprotocol.WebProjectDraftRequest, baseKey webProjectDraftKey, sessionExpires time.Time, draftEpoch uint64, sessionKey webProjectDraftSessionKey) {
	instance := p.info.InstanceID
	chat, ok := decodeProjectDraftSendChat(p, in)
	if !ok {
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "原发送参数无效。")
		return
	}
	candidate := buildProjectDraftSend(in, chat)
	now := time.Now()
	h.draftMu.Lock()
	h.cleanupDraftsLocked(now)
	if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
		h.draftMu.Unlock()
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return
	}
	if _, existing, found := h.findProjectDraftSendCommandLocked(baseKey, in.CommandID); found {
		send := existing.send
		h.draftMu.Unlock()
		if send == nil || !sameProjectDraftSend(*send, candidate) {
			writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "原发送命令号已登记不同请求。")
			return
		}
		writeProjectJSON(w, projectDraftSendOut(p, in, projectDraftSendState(send.commandID, send.goalID, send.goalRevision, uiprotocol.WebProjectDraftSendUnknown, false)))
		return
	}
	h.draftMu.Unlock()

	sendOut, check := h.queryProjectDraftSendState(ctx, p, cookie, csrf, candidate)
	switch check {
	case draftSendUnauthorized:
		h.forgetProjectDrafts(p.info.ID, cookie)
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return
	case draftSendFailed:
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法核对原目标路由记录，未登记发送。")
		return
	case draftSendGone:
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "原目标路由记录不可用于登记发送。")
		return
	}
	if sendOut.Status != uiprotocol.GoalRouteSendRetryable {
		message := "原发送状态不确定，不能登记为待发送。"
		if sendOut.Status == uiprotocol.GoalRouteSendAccepted {
			message = "原命令已受理，无需登记发送。"
		}
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, message)
		return
	}

	now = time.Now()
	expires := effectiveDraftDeadline(now, sessionExpires)
	if !now.Before(expires) {
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return
	}
	sendKey := projectDraftSendKey(baseKey, candidate)
	h.draftMu.Lock()
	h.cleanupDraftsLocked(now)
	if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
		h.draftMu.Unlock()
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return
	}
	h.cleanupDraftsLocked(now)
	if _, existing, found := h.findProjectDraftSendCommandLocked(baseKey, in.CommandID); found {
		send := existing.send
		h.draftMu.Unlock()
		if send == nil || !sameProjectDraftSend(*send, candidate) {
			writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "原发送命令号已登记不同请求。")
			return
		}
		writeProjectJSON(w, projectDraftSendOut(p, in, projectDraftSendState(send.commandID, send.goalID, send.goalRevision, uiprotocol.WebProjectDraftSendUnknown, false)))
		return
	}
	if h.drafts == nil {
		h.drafts = make(map[webProjectDraftKey]webProjectDraftEntry)
	}
	maskDraft := true
	if draft, found := h.drafts[baseKey]; found {
		if draft.editVersion > in.EditVersion {
			maskDraft = false
		} else if draft.editVersion == in.EditVersion && draft.text != "" && draft.text != candidate.text {
			h.draftMu.Unlock()
			writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "当前编辑版本已变化，未登记发送。")
			return
		}
	}
	adds := 0
	if _, found := h.drafts[sendKey]; !found {
		adds++
	}
	if _, found := h.drafts[baseKey]; !found && maskDraft {
		adds++
	}
	if len(h.drafts)+adds > webProjectDraftMaxEntries {
		h.draftMu.Unlock()
		writeProjectProblem(w, instance, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "草稿暂存容量已满，请稍后重试。")
		return
	}
	if maskDraft {
		h.drafts[baseKey] = webProjectDraftEntry{editVersion: in.EditVersion, updated: now, expires: expires}
	}
	sendCopy := candidate
	sendCopy.accepted = false
	h.drafts[sendKey] = webProjectDraftEntry{
		text: candidate.text, editVersion: candidate.editVersion, updated: now, expires: expires, send: &sendCopy,
	}
	h.draftMu.Unlock()
	writeProjectJSON(w, projectDraftSendOut(p, in, projectDraftSendState(candidate.commandID, candidate.goalID, candidate.goalRevision, uiprotocol.WebProjectDraftSendUnknown, false)))
}

func (h *webProjectsHandler) projectDraftSendStatus(w http.ResponseWriter, ctx context.Context, p webProjectBinding, cookie, csrf string, in uiprotocol.WebProjectDraftRequest, baseKey webProjectDraftKey, sessionExpires time.Time, draftEpoch uint64, sessionKey webProjectDraftSessionKey) {
	instance := p.info.InstanceID
	now := time.Now()
	h.draftMu.Lock()
	h.cleanupDraftsLocked(now)
	if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
		h.draftMu.Unlock()
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return
	}
	key, entry, found := h.findLatestProjectDraftSendLocked(baseKey, in)
	var frozen webProjectDraftSend
	if found && entry.send != nil {
		frozen = *entry.send
	}
	h.draftMu.Unlock()
	if !found || entry.send == nil {
		writeProjectJSON(w, projectDraftSendOut(p, in, nil))
		return
	}
	sendOut, check := h.queryProjectDraftSendState(ctx, p, cookie, csrf, frozen)
	if check == draftSendUnauthorized {
		h.forgetProjectDrafts(p.info.ID, cookie)
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return
	}
	if !h.revalidateDraftSendSession(ctx, w, p, cookie, csrf, sessionKey, draftEpoch) {
		return
	}
	if check == draftSendOK || check == draftSendFailed {
		h.draftMu.Lock()
		h.cleanupDraftsLocked(time.Now())
		current, exists := h.drafts[key]
		stillCurrent := exists && current.send != nil && current.send.commandID == frozen.commandID &&
			current.send.text == frozen.text && current.send.editVersion == frozen.editVersion
		h.draftMu.Unlock()
		if !stillCurrent {
			writeProjectJSON(w, projectDraftSendOut(p, in, nil))
			return
		}
	}
	switch check {
	case draftSendFailed:
		writeProjectJSON(w, projectDraftSendOut(p, in, projectDraftSendState(frozen.commandID, frozen.goalID, frozen.goalRevision, uiprotocol.WebProjectDraftSendUnknown, false)))
		return
	case draftSendGone:
		h.forgetProjectDraftSendKey(key, draftEpoch, sessionKey)
		writeProjectJSON(w, projectDraftSendOut(p, in, nil))
		return
	}
	switch sendOut.Status {
	case uiprotocol.GoalRouteSendAccepted:
		h.markProjectDraftSendAccepted(baseKey, key, sessionExpires, draftEpoch, sessionKey, &frozen)
		writeProjectJSON(w, projectDraftSendOut(p, in, projectDraftSendState(frozen.commandID, frozen.goalID, frozen.goalRevision, uiprotocol.WebProjectDraftSendAccepted, false)))
	case uiprotocol.GoalRouteSendRetryable:
		writeProjectJSON(w, projectDraftSendOut(p, in, projectDraftSendState(frozen.commandID, frozen.goalID, frozen.goalRevision, uiprotocol.WebProjectDraftSendRetryable, true)))
	default:
		writeProjectJSON(w, projectDraftSendOut(p, in, projectDraftSendState(frozen.commandID, frozen.goalID, frozen.goalRevision, uiprotocol.WebProjectDraftSendUnknown, false)))
	}
}

func (h *webProjectsHandler) projectDraftRetrySend(w http.ResponseWriter, ctx context.Context, p webProjectBinding, cookie, csrf string, in uiprotocol.WebProjectDraftRequest, baseKey webProjectDraftKey, sessionExpires time.Time, draftEpoch uint64, sessionKey webProjectDraftSessionKey) {
	instance := p.info.InstanceID
	now := time.Now()
	h.draftMu.Lock()
	h.cleanupDraftsLocked(now)
	if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
		h.draftMu.Unlock()
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return
	}
	key, entry, found := h.findProjectDraftSendLocked(baseKey, in)
	var frozen webProjectDraftSend
	if found && entry.send != nil {
		frozen = *entry.send
	}
	h.draftMu.Unlock()
	if !found || entry.send == nil {
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "没有可重试的原发送登记。")
		return
	}
	sendOut, check := h.queryProjectDraftSendState(ctx, p, cookie, csrf, frozen)
	if check == draftSendUnauthorized {
		h.forgetProjectDrafts(p.info.ID, cookie)
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return
	}
	if !h.revalidateDraftSendSession(ctx, w, p, cookie, csrf, sessionKey, draftEpoch) {
		return
	}
	switch check {
	case draftSendFailed:
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法确认原发送状态，未重试。")
		return
	case draftSendGone:
		h.forgetProjectDraftSendKey(key, draftEpoch, sessionKey)
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "原发送登记已失效，未重试。")
		return
	}
	switch sendOut.Status {
	case uiprotocol.GoalRouteSendAccepted:
		h.markProjectDraftSendAccepted(baseKey, key, sessionExpires, draftEpoch, sessionKey, &frozen)
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "原命令已受理，未重复发送。")
		return
	case uiprotocol.GoalRouteSendRetryable:
		h.forwardProjectDraftSendRetry(w, ctx, p, cookie, csrf, baseKey, key, sessionExpires, draftEpoch, sessionKey, &frozen)
		return
	default:
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "原发送状态不确定，未重试。")
		return
	}
}

func (h *webProjectsHandler) forwardProjectDraftSendRetry(w http.ResponseWriter, ctx context.Context, p webProjectBinding, cookie, csrf string, baseKey, sendKey webProjectDraftKey, sessionExpires time.Time, draftEpoch uint64, sessionKey webProjectDraftSessionKey, frozen *webProjectDraftSend) {
	instance := p.info.InstanceID
	var retryArgs map[string]json.RawMessage
	if json.Unmarshal([]byte(frozen.chatSendRaw), &retryArgs) != nil {
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法准备原发送，未重试。")
		return
	}
	// 窄恢复标记只存在于本次宿主显式重试转发的参数中，不改写冻结原参数或浏览器存储。
	retryArgs["recovery_retry"] = json.RawMessage("true")
	retryRaw, err := json.Marshal(retryArgs)
	if err != nil {
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法准备原发送，未重试。")
		return
	}
	payload, err := json.Marshal(struct {
		FuncName string          `json:"func_name"`
		FuncArgs json.RawMessage `json:"func_args"`
	}{FuncName: uiprotocol.FuncChatSend, FuncArgs: retryRaw})
	if err != nil {
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法准备原发送，未重试。")
		return
	}
	reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, p.origin+"/web/api", bytes.NewReader(payload))
	if err != nil {
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法准备原发送，未重试。")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", p.origin)
	req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
	req.Header.Set(backend.WebCSRFHeader, csrf)
	if frozen.routeRef != "" {
		req.Header.Set(uiprotocol.ProjectRouteRefHeader, frozen.routeRef)
	}
	req.AddCookie(&http.Cookie{Name: "teda_web_" + instance, Value: cookie})
	resp, err := p.client.ProjectWebRequest(req)
	if err != nil {
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法确认原发送结果，请刷新发送状态。")
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, backend.MaxBodyBytes+1))
	if err != nil || len(raw) > backend.MaxBodyBytes || !isProjectJSON(resp.Header.Get("Content-Type")) || p.client.ContainsToken(string(raw)) {
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法确认原发送结果，请刷新发送状态。")
		return
	}
	if resp.StatusCode != http.StatusOK {
		var failure uiprotocol.ErrorResponse
		if uiprotocol.DecodeStrict(raw, &failure) != nil {
			writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法确认原发送结果，请刷新发送状态。")
			return
		}
		writeProjectRawJSON(w, resp.StatusCode, raw)
		return
	}
	var out uiprotocol.ChatOut
	if uiprotocol.DecodeStrict(raw, &out) != nil || out.InstanceID != instance {
		writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法确认原发送结果，请刷新发送状态。")
		return
	}
	if out.Budget == nil && acceptedProjectRouteChat(frozen.chatSend, out) {
		h.markProjectDraftSendAccepted(baseKey, sendKey, sessionExpires, draftEpoch, sessionKey, frozen)
	}
	writeProjectRawJSON(w, http.StatusOK, raw)
}

func writeProjectRawJSON(w http.ResponseWriter, status int, raw []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func (h *webProjectsHandler) markProjectDraftSendAccepted(baseKey, sendKey webProjectDraftKey, sessionExpires time.Time, draftEpoch uint64, sessionKey webProjectDraftSessionKey, frozen *webProjectDraftSend) {
	now := time.Now()
	h.draftMu.Lock()
	defer h.draftMu.Unlock()
	h.cleanupDraftsLocked(now)
	if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
		return
	}
	if current, ok := h.drafts[sendKey]; ok && current.send != nil {
		copied := *current.send
		copied.accepted = true
		current.send = &copied
		h.drafts[sendKey] = current
	}
	if draft, ok := h.drafts[baseKey]; ok && draft.send == nil &&
		draft.text == frozen.text && draft.editVersion == frozen.editVersion {
		h.drafts[baseKey] = webProjectDraftEntry{
			editVersion: draft.editVersion, updated: now,
			expires: effectiveDraftDeadline(now, sessionExpires),
		}
	}
}

// revalidateDraftSendSession 在异步状态查询或重试前再次核对当前 Cookie 与撤销纪元，通过后才回传新状态。
func (h *webProjectsHandler) revalidateDraftSendSession(ctx context.Context, w http.ResponseWriter, p webProjectBinding, cookie, csrf string, sessionKey webProjectDraftSessionKey, draftEpoch uint64) bool {
	if h.verifyProjectDraftSession(ctx, w, p, cookie, csrf).IsZero() {
		return false
	}
	now := time.Now()
	h.draftMu.Lock()
	h.cleanupDraftsLocked(now)
	current := h.draftSessionEpochLocked(sessionKey, now)
	h.draftMu.Unlock()
	if current != draftEpoch {
		writeProjectProblem(w, p.info.InstanceID, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return false
	}
	return true
}

func (h *webProjectsHandler) forgetProjectDraftSendKey(key webProjectDraftKey, draftEpoch uint64, sessionKey webProjectDraftSessionKey) {
	now := time.Now()
	h.draftMu.Lock()
	defer h.draftMu.Unlock()
	h.cleanupDraftsLocked(now)
	if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
		return
	}
	delete(h.drafts, key)
}

type draftSendQueryCheck int

const (
	draftSendOK draftSendQueryCheck = iota
	draftSendGone
	draftSendUnauthorized
	draftSendFailed
)

// queryProjectDraftSendState 只读核对原路由记录、最终目标与主交谈绑定；不创建命令、不调用模型、不发送。
func (h *webProjectsHandler) queryProjectDraftSendState(ctx context.Context, p webProjectBinding, cookie, csrf string, send webProjectDraftSend) (uiprotocol.GoalRouteSendOut, draftSendQueryCheck) {
	var zero uiprotocol.GoalRouteSendOut
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	args := uiprotocol.GoalsRouteArgs{
		ExpectedBackendInstanceID: p.info.InstanceID, ExpectedWorkspaceID: p.info.WorkspaceID,
		CommandID: send.commandID, RouteWindowID: send.routeWindowID, Text: send.text,
		AgentRef: send.advisorID, GoalID: send.initialGoalID, GoalRevision: send.initialGoalRev,
		Send: &uiprotocol.GoalRouteSendQuery{
			FinalGoalID: send.goalID, FinalGoalRevision: send.goalRevision,
			ConversationRef: send.chatSend.ConversationRef,
			GoalRouteRef:    send.chatSend.GoalRouteRef,
		},
	}
	args.APIVersion = uiprotocol.APIVersion
	args.RequestID = "host-draft-send-" + hex.EncodeToString(nonce[:])
	payload, err := json.Marshal(struct {
		FuncName string                    `json:"func_name"`
		FuncArgs uiprotocol.GoalsRouteArgs `json:"func_args"`
	}{FuncName: uiprotocol.FuncGoalsRouteState, FuncArgs: args})
	if err != nil {
		return zero, draftSendFailed
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.origin+"/web/api", bytes.NewReader(payload))
	if err != nil {
		return zero, draftSendFailed
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", p.origin)
	req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
	req.Header.Set(backend.WebCSRFHeader, csrf)
	if send.routeRef != "" {
		req.Header.Set(uiprotocol.ProjectRouteRefHeader, send.routeRef)
	}
	req.AddCookie(&http.Cookie{Name: "teda_web_" + p.info.InstanceID, Value: cookie})
	resp, err := p.client.ProjectWebRequest(req)
	if err != nil {
		return zero, draftSendFailed
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, backend.MaxBodyBytes+1))
	if err != nil || len(raw) > backend.MaxBodyBytes || !isProjectJSON(resp.Header.Get("Content-Type")) || p.client.ContainsToken(string(raw)) {
		return zero, draftSendFailed
	}
	if resp.StatusCode != http.StatusOK {
		var failure uiprotocol.ErrorResponse
		_ = uiprotocol.DecodeStrict(raw, &failure)
		switch {
		case resp.StatusCode == http.StatusUnauthorized || failure.Error.Code == uiprotocol.CodeUnauthenticated:
			return zero, draftSendUnauthorized
		case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound ||
			failure.Error.Code == uiprotocol.CodeAccessDenied || failure.Error.Code == uiprotocol.CodeNotFound ||
			failure.Error.Code == uiprotocol.CodeRevisionMismatch || failure.Error.Code == uiprotocol.CodeInvalidState ||
			failure.Error.Code == uiprotocol.CodeBackendChanged:
			return zero, draftSendGone
		default:
			return zero, draftSendFailed
		}
	}
	var out uiprotocol.GoalsRouteStateOut
	if uiprotocol.DecodeStrict(raw, &out) != nil || out.InstanceID != p.info.InstanceID ||
		out.RequestID != args.RequestID || out.WorkspaceID != p.info.WorkspaceID || out.CommandID != args.CommandID {
		return zero, draftSendFailed
	}
	if out.Send == nil {
		return zero, draftSendGone
	}
	if out.Send.CommandID != send.commandID || out.Send.GoalID != send.goalID ||
		out.Send.GoalRevision != send.goalRevision {
		return zero, draftSendGone
	}
	switch out.Send.Status {
	case uiprotocol.GoalRouteSendUnknown:
		out.Send.Retryable = false
	case uiprotocol.GoalRouteSendAccepted:
		out.Send.Retryable = false
	case uiprotocol.GoalRouteSendRetryable:
		out.Send.Retryable = true
	default:
		return zero, draftSendGone
	}
	return *out.Send, draftSendOK
}
