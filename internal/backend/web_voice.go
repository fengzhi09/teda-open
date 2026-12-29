package backend

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/uiprotocol"
	"teda/internal/voice"
)

const webVoiceTimeout = 75 * time.Second

func (h *webAPIHandler) handleVoice(w http.ResponseWriter, r *http.Request) {
	if !h.requirePostNoQuery(w, r) || !h.checkBrowserOrigin(w, r) || !h.requireJSONContentType(w, r) {
		return
	}
	if r.URL.ForceQuery || r.URL.RawPath != "" {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "语音请求地址无效。", false, "")
		return
	}

	sessionID, session, ok := h.authenticateSession(w, r)
	if !ok {
		return
	}
	if _, ok := h.checkCSRF(w, r, session.csrf); !ok {
		return
	}
	select {
	case h.voiceSlot <- struct{}{}:
		defer func() { <-h.voiceSlot }()
	default:
		h.fail(w, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "本机正在转写，请稍后重试。", true, "")
		return
	}
	body, ok := h.readBoundedBodyLimit(w, r, uiprotocol.WebVoiceMaxBodyBytes)
	if !ok {
		return
	}
	req, err := uiprotocol.DecodeWebVoiceRequest(body)
	if err != nil {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "语音请求须包含工程、实例与 PCM 数据。", false, "")
		return
	}
	workspace := h.s.boardWorkspaceID()
	if workspace == "" || req.WorkspaceID != workspace {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "语音请求所属工程与网页会话不匹配。", false, "")
		return
	}
	if req.InstanceID != session.instanceID {
		h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "语音请求绑定的后台实例已变更。", false, "")
		return
	}
	if len(req.PCMBase64) > base64.StdEncoding.EncodedLen(uiprotocol.WebVoiceMaxPCMBytes) ||
		strings.ContainsAny(req.PCMBase64, "\r\n") {
		h.failVoice(w, voice.ErrInvalidAudio)
		return
	}
	pcm, err := base64.StdEncoding.Strict().DecodeString(req.PCMBase64)
	if err != nil || len(pcm) == 0 || len(pcm) > uiprotocol.WebVoiceMaxPCMBytes || len(pcm)%2 != 0 {
		h.failVoice(w, voice.ErrInvalidAudio)
		return
	}
	defer clear(pcm)

	ctx, cancel := context.WithTimeout(r.Context(), webVoiceTimeout)
	defer cancel()
	if !h.verifyVoiceSession(ctx, sessionID, session, workspace) {
		h.failVoiceSession(w, ctx)
		return
	}
	text, err := h.transcribeVoice(ctx, pcm)
	if ctx.Err() != nil {
		h.failVoice(w, ctx.Err())
		return
	}
	if !h.verifyVoiceSession(ctx, sessionID, session, workspace) {
		h.failVoiceSession(w, ctx)
		return
	}
	if err != nil {
		h.failVoice(w, err)
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		h.failVoice(w, voice.ErrNoSpeech)
		return
	}
	if len(text) > uiprotocol.WebVoiceMaxTextBytes || !utf8.ValidString(text) {
		h.failVoice(w, errors.New("invalid voice response"))
		return
	}
	h.writeJSON(w, http.StatusOK, uiprotocol.WebVoiceResponse{
		InstanceID: session.instanceID, WorkspaceID: workspace, Text: text,
	})
}

func (h *webAPIHandler) verifyVoiceSession(ctx context.Context, id string, session webSessionRecord, workspace string) bool {
	if session.managed != nil {
		target := session.managed.Target()
		if target.InstanceID != session.instanceID || target.WorkspaceID != workspace || h.handoff == nil {
			return false
		}
		checkCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if h.handoff.VerifyTarget(checkCtx, workspace, target) != nil || session.managed.CheckAlive(checkCtx) != nil {
			return false
		}
	}
	return ctx.Err() == nil && !h.s.isClosed() && h.store.confirmSessionSnapshot(id, session)
}

func (h *webAPIHandler) failVoiceSession(w http.ResponseWriter, ctx context.Context) {
	if err := ctx.Err(); err != nil {
		h.failVoice(w, err)
		return
	}
	h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "语音会话的工程、实例或授权已变更，请重新核对。", false, "")
}

func (h *webAPIHandler) failVoice(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, voice.ErrInvalidAudio):
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "语音须为标准 Base64 编码的 16 kHz 单声道 PCM，最长 30 秒。", false, "")
	case errors.Is(err, voice.ErrUnavailable):
		h.fail(w, http.StatusServiceUnavailable, uiprotocol.CodeCapabilityUnavailable, "本机语音识别未就绪，请核对 Fun-ASR-Nano 本机依赖和权重配置。", false, "")
	case errors.Is(err, voice.ErrBusy):
		h.fail(w, http.StatusTooManyRequests, uiprotocol.CodeRateLimited, "本机正在转写，请稍后重试。", true, "")
	case errors.Is(err, voice.ErrNoSpeech):
		h.fail(w, http.StatusUnprocessableEntity, uiprotocol.CodeInvalidArgument, "未识别到语音，请重新录音。", false, "")
	case errors.Is(err, context.DeadlineExceeded):
		h.fail(w, http.StatusGatewayTimeout, uiprotocol.CodeTimeout, "语音转写超时，请缩短录音后重试。", true, "")
	case errors.Is(err, context.Canceled):
		h.fail(w, http.StatusRequestTimeout, uiprotocol.CodeCanceled, "语音转写已取消。", false, "")
	default:
		h.fail(w, http.StatusInternalServerError, uiprotocol.CodeInternal, "本机语音转写失败。", false, "")
	}
}
