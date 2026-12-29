package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"teda/internal/uiprotocol"
)

const (
	maxConcurrentWebStreams    = 32
	webStreamChatPollInterval  = 120 * time.Millisecond
	webStreamTaskPollInterval  = 180 * time.Millisecond
	webStreamKeepaliveInterval = 15 * time.Second
)

type webTaskStreamPayload struct {
	Detail uiprotocol.TaskDetailOut  `json:"detail"`
	Events []uiprotocol.TaskEventOut `json:"events"`
}

type webStreamDonePayload struct {
	Stage string `json:"stage"`
}

type webChatStreamSignature struct {
	stage            string
	entryCount       int
	lastSeq          int
	lastTextLen      int
	actPhase         string
	actThinkingBytes int
	actRespBytes     int
	errorText        string
}

type webTaskStreamSignature struct {
	revision     uint64
	stage        string
	pendingCount int
	eventCount   int
	lastEventSeq uint64
}

func (h *webAPIHandler) handleStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		h.fail(w, http.StatusMethodNotAllowed, uiprotocol.CodeInvalidArgument, "流式订阅只接受 GET。", false, "")
		return
	}
	if !h.checkStreamBrowserOrigin(w, r) {
		return
	}
	sessionID, rec, ok := h.authenticateSession(w, r)
	if !ok {
		return
	}
	if !h.store.confirmSessionSnapshot(sessionID, rec) {
		h.fail(w, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "网页会话已失效，请重新建立会话。", false, "")
		return
	}
	if h.s == nil || h.s.isClosed() {
		h.fail(w, http.StatusConflict, uiprotocol.CodeInvalidState, "后台已关闭。", false, "")
		return
	}
	if rec.managed != nil {
		h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "受管交接会话暂不支持流式订阅，请使用轮询接口。", false, "")
		return
	}
	if !h.acquireStreamSlot(w) {
		return
	}
	defer h.activeStreams.Add(-1)

	q := r.URL.Query()
	kind := q.Get("kind")
	baseCtx := withClientChannel(withResponseView(r.Context(), viewCurrent), "web")

	switch kind {
	case "chat":
		convRef := q.Get("conversation_ref")
		goalID := q.Get("goal_id")
		if convRef == "" {
			h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "conversation_ref 必填。", false, "")
			return
		}
		chatCtx := context.WithValue(baseCtx, managerChatScopeKey{}, shortHash("", sessionID, 32))
		chatCtx = context.WithValue(chatCtx, goalRouteSessionGenerationKey{}, shortHash("", rec.csrf, 32))
		first, prob := h.readChatStreamSnapshot(chatCtx, convRef, goalID)
		if prob != nil {
			h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, "")
			return
		}
		rc, ok := h.beginStream(w)
		if !ok {
			return
		}
		h.streamChatLoop(chatCtx, w, rc, sessionID, rec, convRef, goalID, first)
	case "task":
		taskID := q.Get("task_id")
		if taskID == "" {
			h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "task_id 必填。", false, "")
			return
		}
		first, prob := h.readTaskStreamSnapshot(baseCtx, taskID)
		if prob != nil {
			h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, "")
			return
		}
		rc, ok := h.beginStream(w)
		if !ok {
			return
		}
		h.streamTaskLoop(baseCtx, w, rc, sessionID, rec, taskID, first)
	default:
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "kind 必须为 chat 或 task。", false, "")
	}
}

func (h *webAPIHandler) acquireStreamSlot(w http.ResponseWriter) bool {
	for {
		n := h.activeStreams.Load()
		if n >= maxConcurrentWebStreams {
			h.fail(w, http.StatusServiceUnavailable, uiprotocol.CodeRateLimited, "并发流式订阅已达上限，请稍后重试或改用轮询接口。", true, "")
			return false
		}
		if h.activeStreams.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// checkStreamBrowserOrigin 允许原生 EventSource 省略同源 GET 的 Origin 头，
// 但只要携带 Origin 或 Sec-Fetch-Site 就必须精确同源，并沿用 Host 与 Cookie 边界。
func (h *webAPIHandler) checkStreamBrowserOrigin(w http.ResponseWriter, r *http.Request) bool {
	deny := func(msg string) bool {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, msg, false, "")
		return false
	}
	if r.Host != h.endpoint.host {
		return deny("Host 必须精确匹配本机回环监听地址。")
	}
	if len(r.Header.Values("Authorization")) != 0 {
		return deny("网页接口不接受 Authorization 凭据头。")
	}
	if len(r.Header.Values("Cookie")) > 1 || hasDuplicateWebCookie(r) {
		return deny("请求包含重复的 Cookie。")
	}
	if h.cop != nil {
		if err := h.cop.Check(r); err != nil {
			return deny("跨源请求已被拒绝。")
		}
	}
	if sfs := r.Header.Values("Sec-Fetch-Site"); len(sfs) > 1 || (len(sfs) == 1 && sfs[0] != "same-origin") {
		return deny("非同源 Fetch 请求已被拒绝。")
	}
	if origins := r.Header.Values("Origin"); len(origins) > 1 || (len(origins) == 1 && origins[0] != h.endpoint.origin) {
		return deny("Origin 与本机回环监听地址不匹配。")
	}
	if refs := r.Header.Values("Referer"); len(refs) > 0 {
		if len(refs) > 1 {
			return deny("请求包含重复的 Referer 头。")
		}
		refURL, err := url.Parse(refs[0])
		if err != nil || refURL.Scheme != "http" || refURL.Host != h.endpoint.host || refURL.User != nil {
			return deny("Referer 与本机回环监听地址不匹配。")
		}
	}
	return true
}

func (h *webAPIHandler) beginStream(w http.ResponseWriter) (*http.ResponseController, bool) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	hdr := w.Header()
	hdr.Set("Content-Type", "text/event-stream; charset=utf-8")
	hdr.Set("Cache-Control", "no-cache, no-transform")
	hdr.Set("Connection", "keep-alive")
	hdr.Set("X-Accel-Buffering", "no")
	hdr.Set("X-Content-Type-Options", "nosniff")
	if err := rc.Flush(); err != nil {
		if errors.Is(err, http.ErrNotSupported) {
			h.fail(w, http.StatusInternalServerError, uiprotocol.CodeInternal, "当前连接不支持流式写入。", false, "")
		}
		return nil, false
	}
	return rc, true
}

func (h *webAPIHandler) readChatStreamSnapshot(ctx context.Context, convRef, goalID string) (uiprotocol.ChatOut, *uiprotocol.Problem) {
	out, prob := h.s.chatGet(ctx, uiprotocol.ChatGetArgs{
		ConversationRef:       convRef,
		GoalID:                goalID,
		SupportsDraftQuestion: true,
	})
	if prob != nil {
		return uiprotocol.ChatOut{}, prob
	}
	out.Base = uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: "web-stream", InstanceID: h.s.instanceID}
	return out, nil
}

func (h *webAPIHandler) readTaskStreamSnapshot(ctx context.Context, taskID string) (webTaskStreamPayload, *uiprotocol.Problem) {
	detail, prob := h.s.getTask(ctx, uiprotocol.TasksGetArgs{TaskID: taskID})
	if prob != nil {
		return webTaskStreamPayload{}, prob
	}
	evOut, prob := h.s.tasks.events(ctx, uiprotocol.TasksEventsArgs{TaskID: taskID, AfterSeq: 0, Limit: 200})
	if prob != nil {
		return webTaskStreamPayload{}, prob
	}
	detail.Base = uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: "web-stream", InstanceID: h.s.instanceID}
	events := evOut.Events
	if events == nil {
		events = []uiprotocol.TaskEventOut{}
	}
	return webTaskStreamPayload{Detail: detail, Events: events}, nil
}

func chatStreamSignatureOf(out uiprotocol.ChatOut) webChatStreamSignature {
	sig := webChatStreamSignature{
		stage:      out.Stage,
		entryCount: len(out.Entries),
		errorText:  out.Error,
	}
	if len(out.Entries) > 0 {
		last := out.Entries[len(out.Entries)-1]
		sig.lastSeq = last.Seq
		sig.lastTextLen = len(last.Text)
	}
	if out.Activity != nil {
		sig.actPhase = out.Activity.Phase
		sig.actThinkingBytes = out.Activity.ThinkingBytes
		sig.actRespBytes = out.Activity.ResponseBytes
	}
	return sig
}

func taskStreamSignatureOf(payload webTaskStreamPayload) webTaskStreamSignature {
	sig := webTaskStreamSignature{
		revision:     payload.Detail.Revision,
		stage:        payload.Detail.Stage,
		pendingCount: len(payload.Detail.Pending),
		eventCount:   len(payload.Events),
	}
	if len(payload.Events) > 0 {
		sig.lastEventSeq = payload.Events[len(payload.Events)-1].Seq
	}
	return sig
}

func chatStreamStageTerminal(stage string) bool {
	switch stage {
	case "idle", "cancelled", "failed", "closed":
		return true
	default:
		return false
	}
}

func taskStreamStageTerminal(stage string) bool {
	switch stage {
	case "succeeded", "failed", "verification_failed", "canceled", "cancelled":
		return true
	default:
		return false
	}
}

func (h *webAPIHandler) streamSessionActive(sessionID string, rec webSessionRecord) bool {
	return h.s != nil && !h.s.isClosed() && h.store.confirmSessionSnapshot(sessionID, rec)
}

func (h *webAPIHandler) streamChatLoop(ctx context.Context, w http.ResponseWriter, rc *http.ResponseController, sessionID string, rec webSessionRecord, convRef, goalID string, first uiprotocol.ChatOut) {
	if writeWebStreamEvent(w, rc, "chat", first) != nil {
		return
	}
	if chatStreamStageTerminal(first.Stage) {
		_ = writeWebStreamEvent(w, rc, "done", webStreamDonePayload{Stage: first.Stage})
		return
	}

	sig := chatStreamSignatureOf(first)
	lastActivity := time.Now()
	ticker := time.NewTicker(webStreamChatPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !h.streamSessionActive(sessionID, rec) {
				return
			}
			out, prob := h.readChatStreamSnapshot(ctx, convRef, goalID)
			if prob != nil {
				return
			}
			cur := chatStreamSignatureOf(out)
			changed := cur != sig
			if changed {
				if writeWebStreamEvent(w, rc, "chat", out) != nil {
					return
				}
				sig = cur
				lastActivity = time.Now()
			}
			if chatStreamStageTerminal(out.Stage) {
				_ = writeWebStreamEvent(w, rc, "done", webStreamDonePayload{Stage: out.Stage})
				return
			}
			if !changed && time.Since(lastActivity) >= webStreamKeepaliveInterval {
				if writeWebStreamKeepalive(w, rc) != nil {
					return
				}
				lastActivity = time.Now()
			}
		}
	}
}

func (h *webAPIHandler) streamTaskLoop(ctx context.Context, w http.ResponseWriter, rc *http.ResponseController, sessionID string, rec webSessionRecord, taskID string, first webTaskStreamPayload) {
	if writeWebStreamEvent(w, rc, "task", first) != nil {
		return
	}
	if taskStreamStageTerminal(first.Detail.Stage) {
		_ = writeWebStreamEvent(w, rc, "done", webStreamDonePayload{Stage: first.Detail.Stage})
		return
	}

	sig := taskStreamSignatureOf(first)
	lastActivity := time.Now()
	ticker := time.NewTicker(webStreamTaskPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !h.streamSessionActive(sessionID, rec) {
				return
			}
			payload, prob := h.readTaskStreamSnapshot(ctx, taskID)
			if prob != nil {
				return
			}
			cur := taskStreamSignatureOf(payload)
			changed := cur != sig
			if changed {
				if writeWebStreamEvent(w, rc, "task", payload) != nil {
					return
				}
				sig = cur
				lastActivity = time.Now()
			}
			if taskStreamStageTerminal(payload.Detail.Stage) {
				_ = writeWebStreamEvent(w, rc, "done", webStreamDonePayload{Stage: payload.Detail.Stage})
				return
			}
			if !changed && time.Since(lastActivity) >= webStreamKeepaliveInterval {
				if writeWebStreamKeepalive(w, rc) != nil {
					return
				}
				lastActivity = time.Now()
			}
		}
	}
}

func writeWebStreamEvent(w http.ResponseWriter, rc *http.ResponseController, event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw); err != nil {
		return err
	}
	return rc.Flush()
}

func writeWebStreamKeepalive(w http.ResponseWriter, rc *http.ResponseController) error {
	if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
		return err
	}
	return rc.Flush()
}
