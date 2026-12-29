package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"time"

	"teda/internal/backend"
	"teda/internal/uiprotocol"
)

const (
	webProjectDraftTTL        = 30 * time.Minute
	webProjectDraftMaxEntries = 256
)

var (
	webProjectDraftTabLocator  = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	webProjectDraftRouteWindow = regexp.MustCompile(`^[A-Za-z0-9_-]{16,96}$`)
	webProjectDraftGoalID      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
)

const webProjectDraftEntryPendingOp = "board_pending_op"

type webProjectDraftKey struct {
	session      [32]byte
	project      string
	workspace    string
	instance     string
	tab          string
	entry        string
	advisor      string
	goal         string
	goalRevision uint64
	command      string
}

type webProjectDraftEntry struct {
	text        string
	editVersion uint64
	updated     time.Time
	expires     time.Time
	send        *webProjectDraftSend
}

type webProjectDraftSessionKey struct {
	project string
	session [32]byte
}

type webProjectDraftRevocation struct {
	epoch   uint64
	expires time.Time
}

const webProjectDraftRevocationGrace = 30 * time.Second

func (h *webProjectsHandler) cleanupDraftsLocked(now time.Time) {
	for key, entry := range h.drafts {
		if !now.Before(entry.expires) {
			delete(h.drafts, key)
		}
	}
	for key, rev := range h.draftRevocations {
		if !now.Before(rev.expires) {
			delete(h.draftRevocations, key)
		}
	}
}

func (h *webProjectsHandler) draftSessionEpochLocked(key webProjectDraftSessionKey, now time.Time) uint64 {
	if rev, ok := h.draftRevocations[key]; ok && now.Before(rev.expires) {
		return rev.epoch
	}
	return 0
}

func (h *webProjectsHandler) bumpDraftSessionEpochLocked(key webProjectDraftSessionKey, now time.Time) {
	if h.draftRevocations == nil {
		h.draftRevocations = make(map[webProjectDraftSessionKey]webProjectDraftRevocation)
	}
	h.cleanupDraftsLocked(now)
	h.bumpDraftSessionEpochLockedOnly(key, now)
}

func (h *webProjectsHandler) bumpDraftSessionEpochLockedOnly(key webProjectDraftSessionKey, now time.Time) {
	if h.draftRevocations == nil {
		h.draftRevocations = make(map[webProjectDraftSessionKey]webProjectDraftRevocation)
	}
	prev := h.draftSessionEpochLocked(key, now)
	h.draftRevocations[key] = webProjectDraftRevocation{epoch: prev + 1, expires: now.Add(webProjectDraftRevocationGrace)}
}

func (h *webProjectsHandler) forgetProjectDrafts(project, token string) {
	digest := sha256.Sum256([]byte(token))
	h.draftMu.Lock()
	defer h.draftMu.Unlock()
	for key := range h.drafts {
		if key.session == digest && key.project == project {
			delete(h.drafts, key)
		}
	}
	h.bumpDraftSessionEpochLocked(webProjectDraftSessionKey{project: project, session: digest}, time.Now())
}

func (h *webProjectsHandler) forgetProjectDraftKey(key webProjectDraftKey) {
	h.draftMu.Lock()
	defer h.draftMu.Unlock()
	delete(h.drafts, key)
}

func effectiveDraftDeadline(now, sessionExpires time.Time) time.Time {
	expires := now.Add(webProjectDraftTTL)
	if sessionExpires.Before(expires) {
		return sessionExpires
	}
	return expires
}

func draftOut(p webProjectBinding, in uiprotocol.WebProjectDraftRequest, entry webProjectDraftEntry, found bool) uiprotocol.WebProjectDraftOut {
	out := uiprotocol.WebProjectDraftOut{
		InstanceID: p.info.InstanceID, WorkspaceID: p.info.WorkspaceID,
		Entry: in.Entry, AdvisorID: in.AdvisorID, GoalID: in.GoalID, GoalRevision: in.GoalRevision,
		State: uiprotocol.WebProjectDraftStateEmpty,
	}
	if !found {
		return out
	}
	out.EditVersion = entry.editVersion
	out.UpdatedAt = entry.updated.UTC().Format(time.RFC3339)
	out.ExpiresAt = entry.expires.UTC().Format(time.RFC3339)
	if entry.text != "" {
		out.State = uiprotocol.WebProjectDraftStateDraft
		out.HasDraft = true
		out.Text = entry.text
	}
	return out
}

func (h *webProjectsHandler) projectDraft(w http.ResponseWriter, r *http.Request, p webProjectBinding, cookie string, body []byte, creator bool) {
	instance := p.info.InstanceID
	in, err := uiprotocol.DecodeWebProjectDraftRequest(body)
	if err != nil {
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "草稿请求格式无效。")
		return
	}
	switch {
	case in.WorkspaceID != p.info.WorkspaceID:
		writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "草稿请求所属工程与网页会话不匹配。")
		return
	case in.InstanceID != instance:
		writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeBackendChanged, "草稿请求绑定的后台实例与当前工程不一致。")
		return
	}
	switch in.Entry {
	case uiprotocol.WebProjectDraftEntryBoard:
	case uiprotocol.WebProjectDraftEntryBoardNoGoal, uiprotocol.WebProjectDraftEntryBoardPending:
		if creator {
			writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "创建入口仅支持无目标的自动选择草稿。")
			return
		}
	default:
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "当前入口不支持宿主草稿暂存。")
		return
	}
	switch {
	case !webProjectDraftTabLocator.MatchString(in.TabLocator):
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "页签定位符无效。")
		return
	case in.AdvisorID != "" && !webProjectAdvisorID.MatchString(in.AdvisorID):
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "顾问标识无效。")
		return
	case creator && (in.GoalID != "" || in.GoalRevision != 0):
		writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "创建入口仅支持无目标的自动选择草稿。")
		return
	case in.GoalID == "" && in.GoalRevision != 0:
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "自动选择草稿不应携带目标修订。")
		return
	case in.GoalID != "" && (!webProjectDraftGoalID.MatchString(in.GoalID) || in.GoalRevision == 0):
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "显式目标草稿须提供有效的目标和修订。")
		return
	}
	switch in.Op {
	case uiprotocol.WebProjectDraftOpRead:
		if in.EditVersion != 0 || in.Text != nil {
			writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "读取草稿不接受编辑版本或正文。")
			return
		}
	case uiprotocol.WebProjectDraftOpUpsert:
		if in.EditVersion == 0 || in.Text == nil {
			writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "保存草稿须提供编辑版本和正文。")
			return
		}
		if len(*in.Text) > uiprotocol.WebProjectDraftMaxTextBytes {
			writeProjectProblem(w, instance, http.StatusRequestEntityTooLarge, uiprotocol.CodeBudgetExceeded, "草稿正文超出暂存上限。")
			return
		}
	case uiprotocol.WebProjectDraftOpDelete:
		if in.EditVersion == 0 || in.Text != nil {
			writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "删除草稿须提供编辑版本且不得携带正文。")
			return
		}
	case uiprotocol.WebProjectDraftOpFreeze:
		if in.Entry != uiprotocol.WebProjectDraftEntryBoardPending || in.GoalID != "" || in.GoalRevision != 0 ||
			!webProjectCommandID.MatchString(in.CommandID) || !webProjectDraftRouteWindow.MatchString(in.TabLocator) ||
			in.Text == nil || *in.Text == "" || len(*in.Text) > uiprotocol.WebProjectDraftMaxTextBytes {
			writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "冻结草稿须提供待判定槽位、原话和命令号。")
			return
		}
	case uiprotocol.WebProjectDraftOpRestore:
		if in.Entry != uiprotocol.WebProjectDraftEntryBoardPending || in.GoalID != "" || in.GoalRevision != 0 ||
			in.AdvisorID == "" || in.EditVersion != 0 || in.Text != nil || in.CommandID != "" ||
			!webProjectDraftRouteWindow.MatchString(in.TabLocator) {
			writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "恢复草稿只接受待判定槽位和顾问定位。")
			return
		}
	case uiprotocol.WebProjectDraftOpRelease, uiprotocol.WebProjectDraftOpConsume:
		if in.Entry != uiprotocol.WebProjectDraftEntryBoardPending || in.GoalID != "" || in.GoalRevision != 0 ||
			in.AdvisorID == "" || in.Text != nil || !webProjectCommandID.MatchString(in.CommandID) ||
			!webProjectDraftRouteWindow.MatchString(in.TabLocator) {
			writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "草稿操作须提供待判定槽位、顾问和原命令号。")
			return
		}
	case uiprotocol.WebProjectDraftOpArmSend, uiprotocol.WebProjectDraftOpSendStatus, uiprotocol.WebProjectDraftOpRetrySend:
		if !validateProjectDraftSendRequest(p, &in, creator) {
			writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "原发送登记或状态请求无效。")
			return
		}
	default:
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "草稿操作无效。")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	csrf := r.Header.Get(backend.WebCSRFHeader)
	sessionKey := webProjectDraftSessionKey{project: p.info.ID, session: sha256.Sum256([]byte(cookie))}
	h.draftMu.Lock()
	draftEpoch := h.draftSessionEpochLocked(sessionKey, time.Now())
	h.draftMu.Unlock()
	sessionExpires := h.verifyProjectDraftSession(ctx, w, p, cookie, csrf)
	if sessionExpires.IsZero() {
		return
	}

	baseKey := webProjectDraftKey{
		session: sha256.Sum256([]byte(cookie)), project: p.info.ID,
		workspace: p.info.WorkspaceID, instance: p.info.InstanceID, tab: in.TabLocator,
		entry: in.Entry, advisor: in.AdvisorID, goal: in.GoalID, goalRevision: in.GoalRevision,
	}
	key := baseKey

	needsTarget := in.GoalID != ""
	if needsTarget {
		switch h.verifyProjectDraftGoal(ctx, w, p, cookie, csrf, in.GoalID, in.GoalRevision) {
		case draftGoalOK:
		case draftGoalMissing:
			h.forgetProjectDraftKey(key)
			writeProjectProblem(w, instance, http.StatusNotFound, uiprotocol.CodeNotFound, "原目标已不可用，未核对的草稿已隐藏。")
			return
		case draftGoalChanged:
			h.forgetProjectDraftKey(key)
			writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeRevisionMismatch, "原目标版本已变化，请重新核对后继续。")
			return
		case draftGoalUnauthorized:
			h.forgetProjectDrafts(p.info.ID, cookie)
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		default:
			writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法核对原目标版本，请稍后重试。")
			return
		}
	}

	switch in.Op {
	case uiprotocol.WebProjectDraftOpFreeze, uiprotocol.WebProjectDraftOpRestore,
		uiprotocol.WebProjectDraftOpRelease, uiprotocol.WebProjectDraftOpConsume:
		h.projectDraftOperation(w, ctx, p, cookie, csrf, in, baseKey, sessionExpires, draftEpoch, sessionKey)
		return
	case uiprotocol.WebProjectDraftOpArmSend, uiprotocol.WebProjectDraftOpSendStatus, uiprotocol.WebProjectDraftOpRetrySend:
		h.projectDraftSendOperation(w, ctx, p, cookie, csrf, in, baseKey, sessionExpires, draftEpoch, sessionKey)
		return
	}

	now := time.Now()
	h.draftMu.Lock()
	defer h.draftMu.Unlock()
	h.cleanupDraftsLocked(now)
	if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return
	}
	if h.drafts == nil {
		h.drafts = make(map[webProjectDraftKey]webProjectDraftEntry)
	}
	existing, found := h.drafts[key]

	switch in.Op {
	case uiprotocol.WebProjectDraftOpRead:
		writeProjectJSON(w, draftOut(p, in, existing, found))
	case uiprotocol.WebProjectDraftOpUpsert:
		text := *in.Text
		if found {
			switch {
			case in.EditVersion < existing.editVersion || (in.EditVersion == existing.editVersion && text != existing.text):
				writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "草稿版本已更新，请先重新读取后再保存。")
				return
			case in.EditVersion == existing.editVersion:
				writeProjectJSON(w, draftOut(p, in, existing, true))
				return
			}
		} else if len(h.drafts) >= webProjectDraftMaxEntries {
			writeProjectProblem(w, instance, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "草稿暂存容量已满，请稍后重试。")
			return
		}
		entry := webProjectDraftEntry{
			text: text, editVersion: in.EditVersion, updated: now,
			expires: effectiveDraftDeadline(now, sessionExpires),
		}
		if !now.Before(entry.expires) {
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		}
		h.drafts[key] = entry
		writeProjectJSON(w, draftOut(p, in, entry, true))
	case uiprotocol.WebProjectDraftOpDelete:
		if !found {
			out := draftOut(p, in, webProjectDraftEntry{}, false)
			out.EditVersion = in.EditVersion
			writeProjectJSON(w, out)
			return
		}
		if existing.editVersion != in.EditVersion && !(existing.text == "" && in.EditVersion > existing.editVersion) {
			writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "草稿版本不匹配，未删除较新的内容。")
			return
		}
		if existing.text == "" && in.EditVersion > existing.editVersion {
			entry := webProjectDraftEntry{editVersion: in.EditVersion, updated: now, expires: effectiveDraftDeadline(now, sessionExpires)}
			h.drafts[key] = entry
			writeProjectJSON(w, draftOut(p, in, entry, true))
			return
		}
		entry := webProjectDraftEntry{editVersion: existing.editVersion, updated: now, expires: effectiveDraftDeadline(now, sessionExpires)}
		h.drafts[key] = entry
		writeProjectJSON(w, draftOut(p, in, entry, true))
	}
}

func (h *webProjectsHandler) projectDraftOperation(w http.ResponseWriter, ctx context.Context, p webProjectBinding, cookie, csrf string, in uiprotocol.WebProjectDraftRequest, baseKey webProjectDraftKey, sessionExpires time.Time, draftEpoch uint64, sessionKey webProjectDraftSessionKey) {
	instance := p.info.InstanceID
	opKey := baseKey
	opKey.entry, opKey.command, opKey.goal, opKey.goalRevision = webProjectDraftEntryPendingOp, in.CommandID, "", 0
	if in.Op == uiprotocol.WebProjectDraftOpRestore {
		opKey.command = ""
	}
	emptyOut := func() uiprotocol.WebProjectDraftOut { return draftOut(p, in, webProjectDraftEntry{}, false) }
	writeEmpty := func() { writeProjectJSON(w, emptyOut()) }
	switch in.Op {
	case uiprotocol.WebProjectDraftOpFreeze:
		now := time.Now()
		text := *in.Text
		h.draftMu.Lock()
		defer h.draftMu.Unlock()
		h.cleanupDraftsLocked(now)
		if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		}
		if h.drafts == nil {
			h.drafts = make(map[webProjectDraftKey]webProjectDraftEntry)
		}
		version := in.EditVersion
		if existing, found := h.drafts[baseKey]; found {
			if existing.text == text {
				if existing.editVersion > version {
					version = existing.editVersion
				}
			} else if existing.editVersion+1 > version {
				version = existing.editVersion + 1
			}
		} else {
			version++
			if len(h.drafts) >= webProjectDraftMaxEntries {
				writeProjectProblem(w, instance, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "草稿暂存容量已满，请稍后重试。")
				return
			}
		}
		expires := effectiveDraftDeadline(now, sessionExpires)
		if !now.Before(expires) {
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		}
		draftEntry := webProjectDraftEntry{text: text, editVersion: version, updated: now, expires: expires}
		for key, entry := range h.drafts {
			if key.session == baseKey.session && key.project == baseKey.project && key.workspace == baseKey.workspace &&
				key.instance == baseKey.instance && key.tab == baseKey.tab && key.advisor == baseKey.advisor &&
				key.entry == webProjectDraftEntryPendingOp && key.goal == "" && key.goalRevision == 0 {
				if key.command == in.CommandID && entry.text != text {
					writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "原目标判断命令号已用于不同原话。")
					return
				}
				delete(h.drafts, key)
			}
		}
		if _, exists := h.drafts[opKey]; !exists && len(h.drafts) >= webProjectDraftMaxEntries {
			writeProjectProblem(w, instance, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "草稿暂存容量已满，请稍后重试。")
			return
		}
		h.drafts[baseKey], h.drafts[opKey] = draftEntry, draftEntry
		out := draftOut(p, in, draftEntry, true)
		out.CommandID = in.CommandID
		writeProjectJSON(w, out)
	case uiprotocol.WebProjectDraftOpRestore:
		now := time.Now()
		h.draftMu.Lock()
		h.cleanupDraftsLocked(now)
		if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
			h.draftMu.Unlock()
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		}
		var foundKey webProjectDraftKey
		var foundEntry webProjectDraftEntry
		matched := false
		for key, entry := range h.drafts {
			if key.session == baseKey.session && key.project == baseKey.project && key.workspace == baseKey.workspace &&
				key.instance == baseKey.instance && key.tab == baseKey.tab && key.advisor == baseKey.advisor &&
				key.entry == webProjectDraftEntryPendingOp && key.goal == "" && key.goalRevision == 0 && entry.text != "" {
				if !matched || entry.updated.After(foundEntry.updated) {
					foundKey, foundEntry, matched = key, entry, true
				}
			}
		}
		h.draftMu.Unlock()
		if !matched {
			writeEmpty()
			return
		}
		question, check := h.verifyProjectDraftRouteState(ctx, p, cookie, csrf, foundKey, foundEntry)
		if check == draftRouteUnauthorized {
			h.forgetProjectDrafts(p.info.ID, cookie)
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		}
		if check != draftRoutePending {
			if check == draftRouteGone {
				h.draftMu.Lock()
				h.cleanupDraftsLocked(time.Now())
				if h.draftSessionEpochLocked(sessionKey, time.Now()) == draftEpoch {
					delete(h.drafts, foundKey)
				}
				h.draftMu.Unlock()
			}
			writeEmpty()
			return
		}
		if h.verifyProjectDraftSession(ctx, w, p, cookie, csrf).IsZero() {
			return
		}
		now = time.Now()
		h.draftMu.Lock()
		h.cleanupDraftsLocked(now)
		if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
			h.draftMu.Unlock()
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		}
		current, ok := h.drafts[foundKey]
		if !ok || current.text != foundEntry.text || current.editVersion != foundEntry.editVersion {
			h.draftMu.Unlock()
			writeEmpty()
			return
		}
		h.draftMu.Unlock()
		out := draftOut(p, in, current, true)
		out.CommandID, out.RouteWindowID = foundKey.command, foundKey.tab
		out.Question = &uiprotocol.WebProjectDraftQuestion{Action: uiprotocol.GoalRouteAskUser, QuestionID: question.QuestionID, Prompt: question.Prompt, Options: question.Options}
		writeProjectJSON(w, out)
	case uiprotocol.WebProjectDraftOpRelease:
		now := time.Now()
		h.draftMu.Lock()
		defer h.draftMu.Unlock()
		h.cleanupDraftsLocked(now)
		if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		}
		delete(h.drafts, opKey)
		writeEmpty()
	case uiprotocol.WebProjectDraftOpConsume:
		now := time.Now()
		h.draftMu.Lock()
		h.cleanupDraftsLocked(now)
		if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
			h.draftMu.Unlock()
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		}
		frozen, exists := h.drafts[opKey]
		if !exists {
			h.draftMu.Unlock()
			writeEmpty()
			return
		}
		if in.EditVersion != frozen.editVersion {
			h.draftMu.Unlock()
			writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "原冻结编辑版本不匹配，未消费草稿。")
			return
		}
		h.draftMu.Unlock()
		if _, check := h.verifyProjectDraftRouteState(ctx, p, cookie, csrf, opKey, frozen); check != draftRouteAccepted {
			switch check {
			case draftRouteUnauthorized:
				h.forgetProjectDrafts(p.info.ID, cookie)
				writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			case draftRouteFailed:
				writeProjectProblem(w, instance, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法核对原命令受理状态，未消费草稿。")
			default:
				writeEmpty()
			}
			return
		}
		if h.verifyProjectDraftSession(ctx, w, p, cookie, csrf).IsZero() {
			return
		}
		now = time.Now()
		h.draftMu.Lock()
		defer h.draftMu.Unlock()
		h.cleanupDraftsLocked(now)
		if h.draftSessionEpochLocked(sessionKey, now) != draftEpoch {
			writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
			return
		}
		current, ok := h.drafts[opKey]
		if !ok {
			writeEmpty()
			return
		}
		if current.editVersion != in.EditVersion || current.text != frozen.text {
			writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeConflict, "原冻结编辑版本已变化，未消费草稿。")
			return
		}
		delete(h.drafts, opKey)
		expires := effectiveDraftDeadline(now, sessionExpires)
		if draft, ok := h.drafts[baseKey]; ok && draft.text == frozen.text && draft.editVersion == frozen.editVersion {
			h.drafts[baseKey] = webProjectDraftEntry{editVersion: draft.editVersion, updated: now, expires: expires}
		}
		consumed := webProjectDraftEntry{editVersion: frozen.editVersion, updated: now, expires: expires}
		writeProjectJSON(w, draftOut(p, in, consumed, true))
	default:
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "草稿操作无效。")
	}
}

type draftRouteCheck int

const (
	draftRoutePending draftRouteCheck = iota
	draftRouteGone
	draftRouteAccepted
	draftRouteUnauthorized
	draftRouteFailed
)

// verifyProjectDraftRouteState 只读查询原路由命令的待补答投影，不创建命令、不调用模型、不返回授权引用。
func (h *webProjectsHandler) verifyProjectDraftRouteState(ctx context.Context, p webProjectBinding, cookie, csrf string, opKey webProjectDraftKey, opEntry webProjectDraftEntry) (uiprotocol.WebProjectDraftQuestion, draftRouteCheck) {
	var zero uiprotocol.WebProjectDraftQuestion
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	args := uiprotocol.GoalsRouteArgs{
		ExpectedBackendInstanceID: p.info.InstanceID, ExpectedWorkspaceID: p.info.WorkspaceID,
		CommandID: opKey.command, RouteWindowID: opKey.tab, Text: opEntry.text, AgentRef: opKey.advisor,
	}
	args.APIVersion = uiprotocol.APIVersion
	args.RequestID = "host-draft-state-" + hex.EncodeToString(nonce[:])
	payload, err := json.Marshal(struct {
		FuncName string                    `json:"func_name"`
		FuncArgs uiprotocol.GoalsRouteArgs `json:"func_args"`
	}{FuncName: uiprotocol.FuncGoalsRouteState, FuncArgs: args})
	if err != nil {
		return zero, draftRouteFailed
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.origin+"/web/api", bytes.NewReader(payload))
	if err != nil {
		return zero, draftRouteFailed
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", p.origin)
	req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
	req.Header.Set(backend.WebCSRFHeader, csrf)
	req.AddCookie(&http.Cookie{Name: "teda_web_" + p.info.InstanceID, Value: cookie})
	resp, err := p.client.ProjectWebRequest(req)
	if err != nil {
		return zero, draftRouteFailed
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, backend.MaxBodyBytes+1))
	if err != nil || len(raw) > backend.MaxBodyBytes || !isProjectJSON(resp.Header.Get("Content-Type")) || p.client.ContainsToken(string(raw)) {
		return zero, draftRouteFailed
	}
	if resp.StatusCode != http.StatusOK {
		var failure uiprotocol.ErrorResponse
		_ = uiprotocol.DecodeStrict(raw, &failure)
		switch {
		case resp.StatusCode == http.StatusUnauthorized || failure.Error.Code == uiprotocol.CodeUnauthenticated:
			return zero, draftRouteUnauthorized
		case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound ||
			failure.Error.Code == uiprotocol.CodeAccessDenied || failure.Error.Code == uiprotocol.CodeNotFound ||
			failure.Error.Code == uiprotocol.CodeRevisionMismatch || failure.Error.Code == uiprotocol.CodeInvalidState ||
			failure.Error.Code == uiprotocol.CodeBackendChanged:
			return zero, draftRouteGone
		default:
			return zero, draftRouteFailed
		}
	}
	var out uiprotocol.GoalsRouteStateOut
	if uiprotocol.DecodeStrict(raw, &out) != nil || out.InstanceID != p.info.InstanceID ||
		out.RequestID != args.RequestID || out.WorkspaceID != p.info.WorkspaceID || out.CommandID != args.CommandID {
		return zero, draftRouteFailed
	}
	if out.Accepted {
		return zero, draftRouteAccepted
	}
	if !out.Pending {
		return zero, draftRouteGone
	}
	if out.Action != uiprotocol.GoalRouteAskUser || out.QuestionID == "" || out.Prompt == "" {
		return zero, draftRouteFailed
	}
	options := append([]uiprotocol.GoalRouteOption{}, out.Options...)
	return uiprotocol.WebProjectDraftQuestion{Action: out.Action, QuestionID: out.QuestionID, Prompt: out.Prompt, Options: options}, draftRoutePending
}

// verifyProjectDraftSession 每次草稿操作都重新向已绑定的后台核验当前 Cookie 与防伪令牌。
// 已失效、被撤销或已注销的会话立即清理本会话草稿且不返回任何正文。
func (h *webProjectsHandler) verifyProjectDraftSession(ctx context.Context, w http.ResponseWriter, p webProjectBinding, cookie, csrf string) time.Time {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.origin+"/web/session", bytes.NewReader([]byte("{}")))
	if err != nil {
		writeProjectProblem(w, p.info.InstanceID, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法核验工程会话，请稍后重试。")
		return time.Time{}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", p.origin)
	req.AddCookie(&http.Cookie{Name: "teda_web_" + p.info.InstanceID, Value: cookie})
	resp, err := p.client.ProjectWebRequest(req)
	if err != nil {
		writeProjectProblem(w, p.info.InstanceID, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法核验工程会话，请稍后重试。")
		return time.Time{}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, backend.MaxBodyBytes+1))
	if err != nil || len(raw) > backend.MaxBodyBytes || !isProjectJSON(resp.Header.Get("Content-Type")) || p.client.ContainsToken(string(raw)) {
		writeProjectProblem(w, p.info.InstanceID, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法核验工程会话，请稍后重试。")
		return time.Time{}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		h.forgetProjectDrafts(p.info.ID, cookie)
		writeProjectProblem(w, p.info.InstanceID, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return time.Time{}
	}
	if resp.StatusCode == http.StatusConflict {
		h.forgetProjectDrafts(p.info.ID, cookie)
		writeProjectProblem(w, p.info.InstanceID, http.StatusConflict, uiprotocol.CodeBackendChanged, "工程网页会话已切换或失效，原草稿已清理，请重新加载页面。")
		return time.Time{}
	}
	var session backend.WebSessionOut
	if resp.StatusCode != http.StatusOK || uiprotocol.DecodeStrict(raw, &session) != nil ||
		len(resp.Header.Values("Set-Cookie")) != 0 || session.CSRF == "" {
		writeProjectProblem(w, p.info.InstanceID, http.StatusServiceUnavailable, uiprotocol.CodeDependencyUnavailable, "暂时无法核验工程会话，请稍后重试。")
		return time.Time{}
	}
	// 先核对实际防伪令牌，伪造令牌不得触发任何清理。
	if subtle.ConstantTimeCompare([]byte(csrf), []byte(session.CSRF)) != 1 {
		writeProjectProblem(w, p.info.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "工程草稿的防伪令牌与网页会话不匹配。")
		return time.Time{}
	}
	handoffOK, switched := draftSessionHandoffState(session, p)
	if session.InstanceID != p.info.InstanceID {
		if switched || (session.Handoff != nil && (session.Handoff.State == backend.WebManagedStateActive ||
			session.Handoff.State == backend.WebManagedStatePaused)) {
			h.forgetProjectDrafts(p.info.ID, cookie)
			writeProjectProblem(w, p.info.InstanceID, http.StatusConflict, uiprotocol.CodeBackendChanged, "工程网页会话已撤销或已切换到其他后台实例，原草稿已清理。")
			return time.Time{}
		}
		writeProjectProblem(w, p.info.InstanceID, http.StatusConflict, uiprotocol.CodeBackendChanged, "工程网页会话绑定的后台实例已变化。")
		return time.Time{}
	}
	if !handoffOK {
		if switched {
			h.forgetProjectDrafts(p.info.ID, cookie)
			writeProjectProblem(w, p.info.InstanceID, http.StatusConflict, uiprotocol.CodeBackendChanged, "工程网页会话已撤销或已切换到其他后台实例，原草稿已清理。")
			return time.Time{}
		}
		writeProjectProblem(w, p.info.InstanceID, http.StatusConflict, uiprotocol.CodeBackendChanged, "工程网页会话交接状态尚未核对，请稍后重试。")
		return time.Time{}
	}
	if !time.Now().Before(session.ExpiresAt) {
		h.forgetProjectDrafts(p.info.ID, cookie)
		writeProjectProblem(w, p.info.InstanceID, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "工程网页会话已失效，请刷新网页。")
		return time.Time{}
	}
	return session.ExpiresAt
}

type draftGoalCheck int

const (
	draftGoalOK draftGoalCheck = iota
	draftGoalMissing
	draftGoalChanged
	draftGoalUnauthorized
	draftGoalFailed
)

// draftSessionHandoffState：普通 handoff none 同原实例可读回；
// active 换到其他实例或明确 paused 撤权都必须清理并隐藏，不把 paused 当普通已授权会话。
func draftSessionHandoffState(session backend.WebSessionOut, p webProjectBinding) (ok, switched bool) {
	if session.Handoff == nil {
		return true, false
	}
	h := session.Handoff
	if h.WorkspaceID != "" && h.WorkspaceID != p.info.WorkspaceID {
		return false, false
	}
	switch h.State {
	case backend.WebManagedStateNone, backend.WebManagedStateReady, backend.WebManagedStateStopped,
		backend.WebManagedStateError:
		return true, false
	case backend.WebManagedStatePaused:
		return false, true
	case backend.WebManagedStateActive:
		if h.TargetInstance == "" {
			return false, false
		}
		if h.TargetInstance != p.info.InstanceID || session.InstanceID != p.info.InstanceID {
			return false, true
		}
		return true, false
	default:
		return false, false
	}
}

// verifyProjectDraftGoal 只通过现有纯读 ui.board.activity 核对目标仍存在且修订一致，不触发对账或任何写操作。
func (h *webProjectsHandler) verifyProjectDraftGoal(ctx context.Context, w http.ResponseWriter, p webProjectBinding, cookie, csrf, goalID string, expectedRevision uint64) draftGoalCheck {
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	args := uiprotocol.BoardActivityArgs{
		Base: uiprotocol.Base{
			APIVersion: uiprotocol.APIVersion,
			RequestID:  "host-draft-" + hex.EncodeToString(nonce[:]),
		},
		ExpectedBackendInstanceID: p.info.InstanceID,
		ExpectedWorkspaceID:       p.info.WorkspaceID,
		GoalID:                    goalID,
		GoalRevision:              expectedRevision,
	}
	payload, err := json.Marshal(struct {
		FuncName string                       `json:"func_name"`
		FuncArgs uiprotocol.BoardActivityArgs `json:"func_args"`
	}{FuncName: uiprotocol.FuncBoardActivity, FuncArgs: args})
	if err != nil {
		return draftGoalFailed
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.origin+"/web/api", bytes.NewReader(payload))
	if err != nil {
		return draftGoalFailed
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", p.origin)
	req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
	req.Header.Set(backend.WebCSRFHeader, csrf)
	req.AddCookie(&http.Cookie{Name: "teda_web_" + p.info.InstanceID, Value: cookie})
	resp, err := p.client.ProjectWebRequest(req)
	if err != nil {
		return draftGoalFailed
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, backend.MaxBodyBytes+1))
	if err != nil || len(raw) > backend.MaxBodyBytes || !isProjectJSON(resp.Header.Get("Content-Type")) || p.client.ContainsToken(string(raw)) {
		return draftGoalFailed
	}
	if resp.StatusCode != http.StatusOK {
		var failure uiprotocol.ErrorResponse
		_ = uiprotocol.DecodeStrict(raw, &failure)
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
			failure.Error.Code == uiprotocol.CodeUnauthenticated || failure.Error.Code == uiprotocol.CodeAccessDenied ||
			failure.Error.Code == uiprotocol.CodeBackendChanged || failure.Error.Code == uiprotocol.CodeInvalidState:
			return draftGoalUnauthorized
		case resp.StatusCode == http.StatusNotFound || failure.Error.Code == uiprotocol.CodeNotFound:
			return draftGoalMissing
		case resp.StatusCode == http.StatusConflict && failure.Error.Code == uiprotocol.CodeRevisionMismatch:
			return draftGoalChanged
		default:
			return draftGoalFailed
		}
	}
	var board uiprotocol.BoardActivityOut
	if uiprotocol.DecodeStrict(raw, &board) != nil || !uiprotocol.MatchesBoardActivity(board, args) {
		return draftGoalFailed
	}
	return draftGoalOK
}
