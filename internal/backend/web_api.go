package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"teda/internal/uiprotocol"
)

// 预留 BoxLite 冷启动与回收时间，并在多工程转发的 100 秒响应限时内返回。
const managedPreflightTimeout = 95 * time.Second

// webAllowedFunctions 是受限网页会话允许调用的 RPC 白名单，覆盖 T54/T55 查询、对话、目标、任务、问答、审批、预算与产物证据。
// 明确排除来源列举、会话源读取、任意文件/技能查看、诊断快照、知识代理与决策提案接口。
var webAllowedFunctions = []string{
	uiprotocol.FuncCapabilitiesGet,
	uiprotocol.FuncTasksOptions,
	uiprotocol.FuncTasksSubmit,
	uiprotocol.FuncTasksList,
	uiprotocol.FuncTasksGet,
	uiprotocol.FuncTasksEvents,
	uiprotocol.FuncTasksRespond,
	uiprotocol.FuncTasksCancel,
	uiprotocol.FuncTasksRetry,
	uiprotocol.FuncTasksUpdate,
	uiprotocol.FuncTasksAppend,
	uiprotocol.FuncTasksReconcile,
	uiprotocol.FuncTasksPause,
	uiprotocol.FuncTasksResume,
	uiprotocol.FuncTasksSteerPreview,
	uiprotocol.FuncTasksSteerConfirm,
	uiprotocol.FuncTasksSteerEdit,
	uiprotocol.FuncTasksSteerCancel,
	uiprotocol.FuncTasksSteerReview,
	uiprotocol.FuncTasksDeliveryRetest,
	uiprotocol.FuncTasksDeliveryPreviewList,
	uiprotocol.FuncTasksDeliveryPreviewRead,
	uiprotocol.FuncTasksCandidateDelivery,
	uiprotocol.FuncArtifactsGet,
	uiprotocol.FuncChatSend,
	uiprotocol.FuncChatGet,
	uiprotocol.FuncGoalConversationSend,
	uiprotocol.FuncGoalConversationGet,
	uiprotocol.FuncChatCancel,
	uiprotocol.FuncChatClose,
	uiprotocol.FuncBudgetGet,
	uiprotocol.FuncBudgetSet,
	uiprotocol.FuncBoardGet,
	uiprotocol.FuncBoardActivity,
	uiprotocol.FuncSuiteBillingGet,
	uiprotocol.FuncBoardApply,
	uiprotocol.FuncGoalsStart,
	uiprotocol.FuncGoalsRoute,
	uiprotocol.FuncGoalsRouteState,
	uiprotocol.FuncL4Overview,
	uiprotocol.FuncGovernanceOpportunities,
	uiprotocol.FuncGovernanceSelect,
	uiprotocol.FuncGoalsPreview,
	uiprotocol.FuncGoalsPlanResume,
	uiprotocol.FuncInteractionGet,
	uiprotocol.FuncInteractionGrant,
	uiprotocol.FuncInteractionRevoke,
	uiprotocol.FuncInteractionPropose,
	uiprotocol.FuncInteractionApprove,
	uiprotocol.FuncInteractionReject,
	uiprotocol.FuncInteractionStop,
	uiprotocol.FuncInteractionReconcile,
	uiprotocol.FuncInteractionEvidence,
	uiprotocol.FuncPresalesStatus,
	uiprotocol.FuncPresalesCurrent,
	uiprotocol.FuncPresalesReplyRead,
	uiprotocol.FuncPresalesStartRead,
	uiprotocol.FuncPresalesQuote,
	uiprotocol.FuncInteractiveResource,
	uiprotocol.FuncDataDisplayRead,
	uiprotocol.FuncBSPImportRead, uiprotocol.FuncBSPImportApply,
	uiprotocol.FuncCodingPRRead, uiprotocol.FuncCodingPRApply,
	uiprotocol.FuncManagersRead, uiprotocol.FuncProfessionsRead, uiprotocol.FuncProfessionsApply, uiprotocol.FuncPresalesSimulate,
	uiprotocol.FuncPresalesPreflight,
	uiprotocol.FuncPresalesPublish,
	uiprotocol.FuncPresalesRevoke,
	uiprotocol.FuncPresalesSelect,
	uiprotocol.FuncTaskBudgetPrefsGet,
	uiprotocol.FuncTaskBudgetPrefsSet,
	uiprotocol.FuncTaskBudgetGet,
	uiprotocol.FuncTaskBudgetCheck,
	uiprotocol.FuncTaskBudgetPolicy,
	uiprotocol.FuncTaskBudgetResolve,
	uiprotocol.FuncExperienceList,
	uiprotocol.FuncExperienceExtract,
	uiprotocol.FuncExperienceAuthorize,
	uiprotocol.FuncExperienceRevoke,
}

// WebAllowedFunctions 返回网页受限会话允许调用的函数名副本。
func WebAllowedFunctions() []string {
	return slices.Clone(webAllowedFunctions)
}

func isWebAllowedFunction(name string) bool {
	return slices.Contains(webAllowedFunctions, name)
}

type webAPIRequest struct {
	FuncName string          `json:"func_name"`
	FuncArgs json.RawMessage `json:"func_args"`
}

// WebSessionInstanceHeader identifies the authenticated session snapshot on the pinned host.
const WebSessionInstanceHeader = "Teda-Web-Session-Instance"

type webAPIHandler struct {
	s               *Service
	sem             chan struct{}
	endpoint        webEndpoint
	store           *webSessionStore
	handoff         WebManagedHandoff
	cop             *http.CrossOriginProtection
	voiceSlot       chan struct{}
	openResource    func(context.Context, string) error
	transcribeVoice func(context.Context, []byte) (string, error)
	activeStreams   atomic.Int32
}

func (s *Service) registerWebRoutes(mux *http.ServeMux, sem chan struct{}, endpoint webEndpoint, handoff WebManagedHandoff, opts webRuntimeOptions) {
	if handoff != nil && len(s.cfg.AllowFiles) == 0 {
		s.ensureSharedGoalReviewKey()
	}
	if opts.openResource == nil {
		opts.openResource = openHostResource
	}
	if opts.transcribeVoice == nil {
		opts.transcribeVoice = s.voice.Transcribe
	}
	h := &webAPIHandler{
		voiceSlot:       make(chan struct{}, 1),
		openResource:    opts.openResource,
		transcribeVoice: opts.transcribeVoice,
		s:               s,
		sem:             sem,
		endpoint:        endpoint,
		store:           newWebSessionStore(s.instanceID, opts),
		handoff:         handoff,
		cop:             http.NewCrossOriginProtection(),
	}
	mux.HandleFunc("/web/open", h.handleOpen)
	mux.HandleFunc("/internal/web/session", h.handleNativeSession)
	mux.HandleFunc(uiprotocol.ProjectWebBindingPath, h.handleProjectBinding)
	mux.HandleFunc("/web/session", h.handleSession)
	mux.HandleFunc("/web/handoff", h.handleHandoff)
	mux.HandleFunc("/web/managed/preflight", h.handleManagedPreflight)
	mux.HandleFunc("/web/managed/prepare", h.handleManagedPrepare)
	mux.HandleFunc("/web/logout", h.handleLogout)
	mux.HandleFunc("/web/api", h.handleAPI)
	mux.HandleFunc("/web/api/stream", h.handleStream)
	mux.HandleFunc(uiprotocol.WebVoicePath, h.handleVoice)
	mux.HandleFunc(uiprotocol.WebResourcePath, h.handleResource)
	mux.HandleFunc(uiprotocol.WebCandidateSourcePath, func(w http.ResponseWriter, r *http.Request) { h.handleCandidateDownload(w, r, "source") })
	mux.HandleFunc(uiprotocol.WebCandidateAPKPath, func(w http.ResponseWriter, r *http.Request) { h.handleCandidateDownload(w, r, "apk") })
	mux.HandleFunc(uiprotocol.WebCandidateWebPath, func(w http.ResponseWriter, r *http.Request) { h.handleCandidateDownload(w, r, "web") })
}

func (h *webAPIHandler) fail(w http.ResponseWriter, status int, code, msg string, retryable bool, requestID string) {
	setWebNoCacheHeaders(w)
	h.s.writeProblem(w, status, uiprotocol.Problem{Code: code, Message: msg, Retryable: retryable}, requestID)
}

func (h *webAPIHandler) writeJSON(w http.ResponseWriter, status int, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		h.fail(w, http.StatusInternalServerError, uiprotocol.CodeInternal, "结果序列化失败。", false, "")
		return
	}
	setWebNoCacheHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func setWebNoCacheHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Vary", "Origin, Cookie")
}

func (h *webAPIHandler) requirePostNoQuery(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.fail(w, http.StatusMethodNotAllowed, uiprotocol.CodeInvalidArgument, "只接受 POST。", false, "")
		return false
	}
	if r.URL.RawQuery != "" {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "网页接口不接受 URL 查询参数。", false, "")
		return false
	}
	return true
}

func (h *webAPIHandler) requireJSONContentType(w http.ResponseWriter, r *http.Request) bool {
	cts := r.Header.Values("Content-Type")
	if len(cts) != 1 {
		h.fail(w, http.StatusUnsupportedMediaType, uiprotocol.CodeInvalidArgument, "Content-Type 必须为单一的 application/json。", false, "")
		return false
	}
	mediaType, _, err := mime.ParseMediaType(cts[0])
	if err != nil || mediaType != "application/json" {
		h.fail(w, http.StatusUnsupportedMediaType, uiprotocol.CodeInvalidArgument, "Content-Type 必须为 application/json。", false, "")
		return false
	}
	return true
}

func (h *webAPIHandler) acquireSlot(w http.ResponseWriter) (func(), bool) {
	select {
	case h.sem <- struct{}{}:
		return func() { <-h.sem }, true
	default:
		h.fail(w, http.StatusServiceUnavailable, uiprotocol.CodeRateLimited, "并发请求已达上限，请稍后重试。", true, "")
		return nil, false
	}
}

func (h *webAPIHandler) readBoundedBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	return h.readBoundedBodyLimit(w, r, MaxBodyBytes)
}

func (h *webAPIHandler) readBoundedBodyLimit(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(ReadTimeout))
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求体不可读。", false, "")
		return nil, false
	}
	if int64(len(body)) > limit {
		h.fail(w, http.StatusRequestEntityTooLarge, uiprotocol.CodeBudgetExceeded, "请求体超出输入上限。", false, "")
		return nil, false
	}
	return body, true
}

func (h *webAPIHandler) decodeEmptyObject(w http.ResponseWriter, body []byte) bool {
	var empty struct{}
	if err := uiprotocol.DecodeStrict(body, &empty); err != nil {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求体必须为严格空 JSON 对象 {}。", false, "")
		return false
	}
	return true
}

// checkBrowserOrigin 强制校验精确 Host、无原生 Authorization、无重复 Cookie/Origin、
// Go CrossOriginProtection、Fetch Metadata、精确单值同源 Origin 与可选 Referer。
func (h *webAPIHandler) checkBrowserOrigin(w http.ResponseWriter, r *http.Request) bool {
	if r.Host != h.endpoint.host {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "Host 必须精确匹配本机回环监听地址。", false, "")
		return false
	}
	if len(r.Header.Values("Authorization")) != 0 {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "网页接口不接受 Authorization 凭据头。", false, "")
		return false
	}
	if len(r.Header.Values("Cookie")) > 1 || hasDuplicateWebCookie(r) {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "请求包含重复的 Cookie。", false, "")
		return false
	}
	if err := h.cop.Check(r); err != nil {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "跨源请求已被拒绝。", false, "")
		return false
	}
	if sfs := r.Header.Values("Sec-Fetch-Site"); len(sfs) > 1 || (len(sfs) == 1 && sfs[0] != "same-origin") {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "非同源 Fetch 请求已被拒绝。", false, "")
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "网页接口要求提供精确的同源 Origin。", false, "")
		return false
	}
	if len(origins) > 1 {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "请求包含重复的 Origin 头。", false, "")
		return false
	}
	if origins[0] != h.endpoint.origin {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "Origin 与本机回环监听地址不匹配。", false, "")
		return false
	}
	if refs := r.Header.Values("Referer"); len(refs) > 0 {
		if len(refs) > 1 {
			h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "请求包含重复的 Referer 头。", false, "")
			return false
		}
		refURL, err := url.Parse(refs[0])
		if err != nil || refURL.Scheme != "http" || refURL.Host != h.endpoint.host || refURL.User != nil {
			h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "Referer 与本机回环监听地址不匹配。", false, "")
			return false
		}
	}
	return true
}

func hasDuplicateWebCookie(r *http.Request) bool {
	seen := map[string]int{}
	for _, c := range r.Cookies() {
		if strings.HasPrefix(c.Name, webCookiePrefix) {
			seen[c.Name]++
			if seen[c.Name] > 1 {
				return true
			}
		}
	}
	return false
}

func (h *webAPIHandler) extractSessionCookie(w http.ResponseWriter, r *http.Request) (string, bool) {
	if len(r.Header.Values("Cookie")) > 1 || hasDuplicateWebCookie(r) {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "请求包含重复的 Cookie。", false, "")
		return "", false
	}
	var currentVal string
	foundCurrent := false
	foundForeign := false
	for _, c := range r.Cookies() {
		if c.Name == h.endpoint.cookieName {
			currentVal = c.Value
			foundCurrent = true
		} else if strings.HasPrefix(c.Name, webCookiePrefix) {
			foundForeign = true
		}
	}
	if !foundCurrent {
		if foundForeign {
			h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "网页会话属于已更换的后台实例，请刷新页面重新建立会话。", false, "")
			return "", false
		}
		h.fail(w, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "缺少网页会话 Cookie，请刷新页面重新建立会话。", false, "")
		return "", false
	}
	if currentVal == "" {
		h.clearSessionCookie(w)
		h.fail(w, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "网页会话无效，请刷新页面重新建立会话。", false, "")
		return "", false
	}
	return currentVal, true
}

func (h *webAPIHandler) authenticateSession(w http.ResponseWriter, r *http.Request) (string, webSessionRecord, bool) {
	sessionID, ok := h.extractSessionCookie(w, r)
	if !ok {
		return "", webSessionRecord{}, false
	}
	rec, err := h.store.lookupSession(sessionID, h.endpoint.origin)
	if err != nil {
		h.handleSessionAuthError(w, err)
		return "", webSessionRecord{}, false
	}
	w.Header().Set(WebSessionInstanceHeader, rec.instanceID)
	return sessionID, rec, true
}

func (h *webAPIHandler) handleSessionAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errWebAuthBackendChanged):
		h.clearSessionCookie(w)
		h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "网页会话所属的后台实例已更换，请刷新页面重新建立会话。", false, "")
	case errors.Is(err, errWebAuthOriginMismatch):
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "网页会话来源或防伪令牌不匹配。", false, "")
	default:
		h.clearSessionCookie(w)
		h.fail(w, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "网页会话无效、已过期或已撤销，请刷新页面重新建立会话。", false, "")
	}
}

func (h *webAPIHandler) checkCSRF(w http.ResponseWriter, r *http.Request, expected string) (string, bool) {
	vals := r.Header.Values(WebCSRFHeader)
	if len(vals) != 1 || !constantTimeEqual(vals[0], expected) {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "缺少或无效的防伪令牌 "+WebCSRFHeader+"。", false, "")
		return "", false
	}
	return vals[0], true
}

func (h *webAPIHandler) setSessionCookie(w http.ResponseWriter, sessionID string, now, expiresAt time.Time) {
	maxAge := int(math.Ceil(expiresAt.Sub(now).Seconds()))
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name:     h.endpoint.cookieName,
		Value:    sessionID,
		Path:     webCookiePath,
		Domain:   "",
		Expires:  expiresAt.UTC(),
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

func (h *webAPIHandler) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     h.endpoint.cookieName,
		Value:    "",
		Path:     webCookiePath,
		Domain:   "",
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// handleOpen 处理 POST /web/open：受信原生入口，无 Origin、严格 Bearer 原生 token、空 JSON 对象，
// 开启本实例直达模式；仅返回实例 ID，绝不返回原生密钥或任何网页凭据。
func (h *webAPIHandler) handleOpen(w http.ResponseWriter, r *http.Request) {
	body, ok := h.readNativeRequest(w, r)
	if !ok || !h.decodeEmptyObject(w, body) {
		return
	}
	h.writeJSON(w, http.StatusOK, WebOpenOut{InstanceID: h.store.open()})
}

// currentPersonPort 仅对当前本地实例且未切换到受管实例的会话返回本人站合法端口；
// 不返回网址、文件、身份、配置或凭据。传送到本人站只表示登录前导航，不代表授权。
func (h *webAPIHandler) currentPersonPort(rec webSessionRecord) string {
	if rec.managed != nil || rec.instanceID != h.s.instanceID {
		return ""
	}
	_, _, port, ok := personSiteEndpoint(h.endpoint)
	if !ok || !validConcretePort(port) {
		return ""
	}
	return port
}

// handleNativeSession signs one restricted session for a verified host handoff.
// The native caller must pin this instance before it can receive a session.
func (h *webAPIHandler) handleNativeSession(w http.ResponseWriter, r *http.Request) {
	body, ok := h.readNativeRequest(w, r)
	if !ok {
		return
	}
	var in struct {
		InstanceID    string `json:"instance_id"`
		FixedInstance bool   `json:"fixed_instance,omitempty"`
	}
	if err := uiprotocol.DecodeStrict(body, &in); err != nil || in.InstanceID == "" {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "必须提供目标实例标识。", false, "")
		return
	}
	if in.InstanceID != h.s.instanceID {
		h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "受管后台实例已更换。", false, "")
		return
	}
	sessionID, rec, now, _ := h.store.createSession(h.endpoint.origin, true, in.FixedInstance)
	h.setSessionCookie(w, sessionID, now, rec.expiresAt)
	h.writeJSON(w, http.StatusOK, WebSessionOut{
		CSRF:       rec.csrf,
		ExpiresAt:  rec.expiresAt,
		InstanceID: rec.instanceID,
		PersonPort: h.currentPersonPort(rec),
	})
}

func (h *webAPIHandler) readNativeRequest(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if !h.requirePostNoQuery(w, r) {
		return nil, false
	}
	if r.Host != h.endpoint.host {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "Host 必须精确匹配本机回环监听地址。", false, "")
		return nil, false
	}
	if len(r.Header.Values("Origin")) != 0 {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "原生网页入口拒绝携带 Origin 的请求。", false, "")
		return nil, false
	}
	if len(r.Header.Values("Sec-Fetch-Site")) != 0 {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "原生网页入口拒绝浏览器 Fetch 请求。", false, "")
		return nil, false
	}
	if !h.authenticateNativeBearer(r) {
		h.fail(w, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "原生 Bearer 凭据无效。", false, "")
		return nil, false
	}
	if !h.requireJSONContentType(w, r) {
		return nil, false
	}
	release, ok := h.acquireSlot(w)
	if !ok {
		return nil, false
	}
	defer release()

	body, ok := h.readBoundedBody(w, r)
	if !ok {
		return nil, false
	}
	if h.s.isClosed() {
		h.fail(w, http.StatusConflict, uiprotocol.CodeInvalidState, "后台已关闭。", false, "")
		return nil, false
	}
	return body, true
}

func (h *webAPIHandler) authenticateNativeBearer(r *http.Request) bool {
	auths := r.Header.Values("Authorization")
	if len(auths) != 1 {
		return false
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(auths[0], prefix) {
		return false
	}
	presented := strings.TrimPrefix(auths[0], prefix)
	if presented == "" || strings.TrimSpace(presented) != presented {
		return false
	}
	return h.s.Authenticate(presented)
}

// handleSession 处理 POST /web/session：严格同源且请求体为严格空 JSON 对象；已有本实例 Cookie 时沿用原校验，
// 恢复相同的 csrf 与状态且不延长会话寿命；无本实例 Cookie 时仅当直达模式已开启才自动创建会话（否则 401），
// 重复、无效或伪造的 Cookie 一律拒绝，绝不降格为新建会话。
func (h *webAPIHandler) handleSession(w http.ResponseWriter, r *http.Request) {
	if !h.requirePostNoQuery(w, r) {
		return
	}
	if !h.checkBrowserOrigin(w, r) {
		return
	}
	if !h.requireJSONContentType(w, r) {
		return
	}
	release, ok := h.acquireSlot(w)
	if !ok {
		return
	}
	defer release()

	body, ok := h.readBoundedBody(w, r)
	if !ok {
		return
	}
	if !h.decodeEmptyObject(w, body) {
		return
	}
	if h.s.isClosed() {
		h.fail(w, http.StatusConflict, uiprotocol.CodeInvalidState, "后台已关闭。", false, "")
		return
	}
	var sessionID string
	var rec webSessionRecord
	if _, err := r.Cookie(h.endpoint.cookieName); err == http.ErrNoCookie {
		var now time.Time
		sessionID, rec, now, err = h.store.createSession(h.endpoint.origin, false, false)
		if err != nil {
			h.fail(w, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "后台实例尚未开启直达模式。", false, "")
			return
		}
		h.setSessionCookie(w, sessionID, now, rec.expiresAt)
	} else {
		sessionID, rec, ok = h.authenticateSession(w, r)
		if !ok {
			return
		}
	}

	out := WebSessionOut{
		CSRF:       rec.csrf,
		ExpiresAt:  rec.expiresAt,
		InstanceID: rec.instanceID,
		PersonPort: h.currentPersonPort(rec),
	}
	localWS := strings.TrimSpace(h.s.workspaceIdentity().WorkspaceID)
	if rec.managed != nil {
		target := rec.managed.Target()
		checkCtx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		var verifyErr error
		if h.handoff != nil {
			verifyErr = h.handoff.VerifyTarget(checkCtx, localWS, target)
		}
		if verifyErr == nil {
			verifyErr = rec.managed.CheckAlive(checkCtx)
		}
		if verifyErr != nil {
			old := h.store.invalidateManagedSession(sessionID, rec.managed)
			if old != nil {
				h.clearSessionCookie(w)
				logoutManagedSessionsAsync([]WebManagedSession{old})
			}
			h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "受管执行服务已重启、配置已变更或会话已失效，已停止旧页面复用，请重新加载页面。", false, "")
			return
		}
		out.Handoff = webHandoffHintFromTarget(WebManagedStateActive, target, "")
	} else if !rec.fixedInstance && h.handoff != nil && localWS != "" {
		probeCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		st := h.handoff.Probe(probeCtx, localWS)
		cancel()
		hint := webHandoffHintFromStatus(st)
		if rec.handoffPaused && hint.State == WebManagedStateReady {
			hint.State = WebManagedStatePaused
			if hint.Reason == "" {
				hint.Reason = "已暂停自动切换到同工程受管执行服务，可手动恢复连接。"
			}
		}
		out.Handoff = hint
	}
	if !h.store.confirmSessionSnapshot(sessionID, rec) {
		h.rejectStaleWebSnapshot(w, "")
		return
	}
	h.writeJSON(w, http.StatusOK, out)
}

// handleHandoff 处理 POST /web/handoff：在严格同源、Cookie 与 X-TEDA-CSRF 保护下，
// 显式执行同用户/同工程/同配置受管实例交接（轮换新 CSRF、不延长会话寿命）或显式撤回至临时服务。
// 绝不接受网页传入路径、URL、命令或凭据。
func (h *webAPIHandler) handleHandoff(w http.ResponseWriter, r *http.Request) {
	if !h.requirePostNoQuery(w, r) {
		return
	}
	if !h.checkBrowserOrigin(w, r) {
		return
	}
	if !h.requireJSONContentType(w, r) {
		return
	}
	release, ok := h.acquireSlot(w)
	if !ok {
		return
	}
	defer release()

	sessionID, rec, ok := h.authenticateSession(w, r)
	if !ok {
		return
	}
	csrf, ok := h.checkCSRF(w, r, rec.csrf)
	if !ok {
		return
	}
	if rec.fixedInstance {
		h.fail(w, http.StatusConflict, uiprotocol.CodeCapabilityUnavailable, "当前网页会话不支持同工程受管交接。", false, "")
		return
	}
	if h.s.isClosed() {
		h.fail(w, http.StatusConflict, uiprotocol.CodeInvalidState, "后台已关闭。", false, "")
		return
	}
	body, ok := h.readBoundedBody(w, r)
	if !ok {
		return
	}
	var req webHandoffRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求体必须为严格的受管交接 JSON 对象。", false, "")
		return
	}
	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = "switch"
	}
	if action != "switch" && action != "revoke" {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "不支持的受管交接动作，仅允许 switch 或 revoke。", false, "")
		return
	}
	if action == "revoke" {
		if strings.TrimSpace(req.ExpectedInstanceID) != "" || strings.TrimSpace(req.ExpectedConfigRevision) != "" {
			h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "revoke 动作不接受目标期望字段。", false, "")
			return
		}
		updated, prevInst, oldManaged, switched, err := h.store.revokeManaged(sessionID, h.endpoint.origin, csrf)
		if err != nil {
			h.handleSessionAuthError(w, err)
			return
		}
		if oldManaged != nil {
			logoutCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			_ = oldManaged.Logout(logoutCtx)
			cancel()
		}
		h.writeJSON(w, http.StatusOK, WebHandoffOut{
			CSRF:               updated.csrf,
			ExpiresAt:          updated.expiresAt,
			InstanceID:         updated.instanceID,
			PreviousInstanceID: prevInst,
			Switched:           switched,
			Revoked:            true,
			Handoff: &WebHandoffHint{
				State:       WebManagedStatePaused,
				WorkspaceID: strings.TrimSpace(h.s.workspaceIdentity().WorkspaceID),
				Reason:      "已撤回至普通临时服务并暂停自动切换，原对话与草稿已保留。",
			},
		})
		return
	}

	if h.handoff == nil {
		h.fail(w, http.StatusConflict, uiprotocol.CodeCapabilityUnavailable, "当前后台实例不支持同工程受管交接。", false, "")
		return
	}
	localWS := strings.TrimSpace(h.s.workspaceIdentity().WorkspaceID)
	if localWS == "" {
		h.fail(w, http.StatusConflict, uiprotocol.CodeInvalidState, "当前后台缺少有效工作空间标识，拒绝执行受管交接。", false, "")
		return
	}
	expInst := strings.TrimSpace(req.ExpectedInstanceID)
	expCfg := strings.TrimSpace(req.ExpectedConfigRevision)
	if len(expInst) > 128 || len(expCfg) > 128 {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "期望实例或配置修订参数过长。", false, "")
		return
	}

	// 若当前会话已绑定同一受管实例与配置修订且仍健康，幂等返回当前绑定，不延长寿命。
	if rec.managed != nil {
		curTarget := rec.managed.Target()
		if (expInst == "" || expInst == curTarget.InstanceID) && (expCfg == "" || expCfg == curTarget.ConfigRevision) {
			checkCtx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
			err := h.handoff.VerifyTarget(checkCtx, localWS, curTarget)
			if err == nil {
				err = rec.managed.CheckAlive(checkCtx)
			}
			cancel()
			if err == nil {
				h.writeJSON(w, http.StatusOK, WebHandoffOut{
					CSRF:               rec.csrf,
					ExpiresAt:          rec.expiresAt,
					InstanceID:         rec.instanceID,
					PreviousInstanceID: rec.instanceID,
					Switched:           false,
					Handoff:            webHandoffHintFromTarget(WebManagedStateActive, curTarget, ""),
				})
				return
			}
		}
	}

	openCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	nextSess, err := h.handoff.OpenSession(openCtx, localWS, expInst, expCfg)
	if err != nil {
		status, code, msg, retryable := mapManagedHandoffError(err)
		h.fail(w, status, code, msg, retryable, "")
		return
	}
	target := nextSess.Target()
	if strings.TrimSpace(target.InstanceID) == "" || target.InstanceID == h.s.instanceID || target.WorkspaceID != localWS ||
		(expInst != "" && expInst != target.InstanceID) || (expCfg != "" && expCfg != target.ConfigRevision) {
		logoutManagedSessionsAsync([]WebManagedSession{nextSess})
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "受管目标实例身份与当前工程不匹配，已拒绝交接。", false, "")
		return
	}

	updated, prevInst, oldManaged, err := h.store.switchToManaged(sessionID, h.endpoint.origin, csrf, nextSess)
	if err != nil {
		logoutManagedSessionsAsync([]WebManagedSession{nextSess})
		h.handleSessionAuthError(w, err)
		return
	}
	if oldManaged != nil {
		logoutManagedSessionsAsync([]WebManagedSession{oldManaged})
	}
	h.writeJSON(w, http.StatusOK, WebHandoffOut{
		CSRF:               updated.csrf,
		ExpiresAt:          updated.expiresAt,
		InstanceID:         updated.instanceID,
		PreviousInstanceID: prevInst,
		Switched:           true,
		Handoff:            webHandoffHintFromTarget(WebManagedStateActive, target, ""),
	})
}

// handleManagedPreflight 处理 POST /web/managed/preflight：
// 为下一单元“同一网页首次准备执行服务”提供严格受权的只读零副作用预检接口；
// 强制要求同源、有效会话 Cookie 与有效 X-TEDA-CSRF，绝不凭未授权 Web 触发初始化或暴露路径/凭据。
func (h *webAPIHandler) handleManagedPreflight(w http.ResponseWriter, r *http.Request) {
	if !h.requirePostNoQuery(w, r) {
		return
	}
	if !h.checkBrowserOrigin(w, r) {
		return
	}
	if !h.requireJSONContentType(w, r) {
		return
	}
	release, ok := h.acquireSlot(w)
	if !ok {
		return
	}
	defer release()

	sessionID, rec, ok := h.authenticateSession(w, r)
	if !ok {
		return
	}
	if _, ok := h.checkCSRF(w, r, rec.csrf); !ok {
		return
	}
	if h.s.isClosed() {
		h.fail(w, http.StatusConflict, uiprotocol.CodeInvalidState, "后台已关闭。", false, "")
		return
	}
	body, ok := h.readBoundedBody(w, r)
	if !ok {
		return
	}
	var preflightReq WebManagedPreflightRequest
	if err := uiprotocol.DecodeStrict(body, &preflightReq); err != nil {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求体必须为严格的受管准备预检 JSON 对象。", false, "")
		return
	}
	ws := h.s.workspaceIdentity()
	localWS := strings.TrimSpace(ws.WorkspaceID)
	if h.handoff == nil {
		if h.s.tasks != nil && h.s.tasks.caps.ExecutionAvailable {
			h.writeJSON(w, http.StatusOK, WebManagedPreflightOut{
				Ready:          true,
				Registered:     true,
				Running:        true,
				WorkspaceID:    localWS,
				ConfigRevision: strings.TrimSpace(ws.ConfigRevision),
				InstanceID:     h.s.instanceID,
				Reason:         "当前已直接连接受管执行服务。",
			})
			return
		}
		h.fail(w, http.StatusConflict, uiprotocol.CodeCapabilityUnavailable, "当前后台入口未提供本机受管准备预检能力。", false, "")
		return
	}
	preflightCtx, cancel := context.WithTimeout(r.Context(), managedPreflightTimeout)
	defer cancel()
	out := h.handoff.Preflight(preflightCtx, localWS, preflightReq)
	out.ReviewProof = h.s.proveManagedGoalPreflight(out, preflightReq)
	if !h.store.confirmSessionSnapshot(sessionID, rec) {
		h.rejectStaleWebSnapshot(w, "")
		return
	}
	h.writeJSON(w, http.StatusOK, out)
}

// handleManagedPrepare 处理 POST /web/managed/prepare：
// 在严格同源、有效会话 Cookie 与有效 CSRF 保护下，由受信宿主按用户确认的准备计划登记并拉起
// 同工程受管共享服务。网页只传枚举化基础 Agent、隔离档位与声明式验收断言及预检快照，
// 绝不传路径、命令或凭据；准备本身不提交目标、不创建任务、不触发审批或计费。
func (h *webAPIHandler) handleManagedPrepare(w http.ResponseWriter, r *http.Request) {
	if !h.requirePostNoQuery(w, r) {
		return
	}
	if !h.checkBrowserOrigin(w, r) {
		return
	}
	if !h.requireJSONContentType(w, r) {
		return
	}
	release, ok := h.acquireSlot(w)
	if !ok {
		return
	}
	defer release()

	sessionID, rec, ok := h.authenticateSession(w, r)
	if !ok {
		return
	}
	if _, ok := h.checkCSRF(w, r, rec.csrf); !ok {
		return
	}
	if h.s.isClosed() {
		h.fail(w, http.StatusConflict, uiprotocol.CodeInvalidState, "后台已关闭。", false, "")
		return
	}
	body, ok := h.readBoundedBody(w, r)
	if !ok {
		return
	}
	var req WebManagedPrepareRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求体必须为严格的受管准备 JSON 对象。", false, "")
		return
	}
	if len(req.Profile) > 32 || len(req.Isolation) > 32 || len(req.WorkspaceID) > 128 || len(req.PlanDigest) > 128 {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "准备请求字段过长。", false, "")
		return
	}
	if strings.TrimSpace(req.Profile) == "" {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "缺少本次准备使用的基础 Agent 档位。", false, "")
		return
	}
	ws := h.s.workspaceIdentity()
	localWS := strings.TrimSpace(ws.WorkspaceID)
	if h.handoff == nil || rec.fixedInstance {
		h.fail(w, http.StatusConflict, uiprotocol.CodeCapabilityUnavailable, "当前会话未提供本机受管准备能力。", false, "")
		return
	}
	if !h.store.confirmSessionSnapshot(sessionID, rec) {
		h.rejectStaleWebSnapshot(w, "")
		return
	}
	prepareCtx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	out, err := h.handoff.Prepare(prepareCtx, localWS, req)
	if !h.store.confirmSessionSnapshot(sessionID, rec) {
		h.rejectStaleWebSnapshot(w, "")
		return
	}
	if err != nil {
		var prepErr *WebManagedPrepareError
		if errors.As(err, &prepErr) {
			status := http.StatusConflict
			code := uiprotocol.CodeCapabilityUnavailable
			switch prepErr.Kind {
			case "invalid_assertions", "invalid_profile", "profile_required", "plan_mismatch":
				status = http.StatusBadRequest
				code = uiprotocol.CodeInvalidArgument
			case "workspace_mismatch":
				status = http.StatusForbidden
				code = uiprotocol.CodeAccessDenied
			case "protocol_mismatch":
				status = http.StatusUpgradeRequired
				code = uiprotocol.CodeVersionUnsupported
			}
			msg := strings.TrimSpace(prepErr.Reason)
			if remediation := strings.TrimSpace(prepErr.Remediation); remediation != "" {
				if msg == "" {
					msg = remediation
				} else if !strings.Contains(msg, remediation) {
					msg += " " + remediation
				}
			}
			h.fail(w, status, code, msg, prepErr.Retryable, "")
			return
		}
		h.fail(w, http.StatusConflict, uiprotocol.CodeCapabilityUnavailable, "受管执行服务准备失败，请原地重试。", true, "")
		return
	}
	out.ReviewProof = h.s.proveManagedGoalPreparation(out, req)
	h.writeJSON(w, http.StatusOK, out)
}

// handleLogout 处理 POST /web/logout：核对同源、Cookie 与 X-TEDA-CSRF 后立即作废会话并清除本实例 Cookie。
func (h *webAPIHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !h.requirePostNoQuery(w, r) {
		return
	}
	if !h.checkBrowserOrigin(w, r) {
		return
	}
	if !h.requireJSONContentType(w, r) {
		return
	}
	release, ok := h.acquireSlot(w)
	if !ok {
		return
	}
	defer release()

	sessionID, rec, ok := h.authenticateSession(w, r)
	if !ok {
		return
	}
	csrf, ok := h.checkCSRF(w, r, rec.csrf)
	if !ok {
		return
	}
	body, ok := h.readBoundedBody(w, r)
	if !ok {
		return
	}
	if !h.decodeEmptyObject(w, body) {
		return
	}
	oldManaged, err := h.store.revokeSession(sessionID, h.endpoint.origin, csrf)
	if err != nil {
		h.handleSessionAuthError(w, err)
		return
	}
	if oldManaged != nil {
		logoutCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		_ = oldManaged.Logout(logoutCtx)
		cancel()
	}
	h.clearSessionCookie(w)
	h.writeJSON(w, http.StatusOK, WebLogoutOut{
		Revoked:    true,
		InstanceID: rec.instanceID,
	})
}

// handleAPI 处理 POST /web/api：严格校验同源、Cookie、实例与 X-TEDA-CSRF，只接受严格 {func_name,func_args}，
// 默认使用响应视图修订 2，经白名单和网页边界过滤后复用 s.Dispatch 或受控交接目标受管会话。
func (h *webAPIHandler) handleAPI(w http.ResponseWriter, r *http.Request) {
	if !h.requirePostNoQuery(w, r) {
		return
	}
	if !h.checkBrowserOrigin(w, r) {
		return
	}
	if !h.requireJSONContentType(w, r) {
		return
	}
	release, ok := h.acquireSlot(w)
	if !ok {
		return
	}
	defer release()

	sessionID, rec, ok := h.authenticateSession(w, r)
	if !ok {
		return
	}
	if _, ok := h.checkCSRF(w, r, rec.csrf); !ok {
		return
	}
	if h.s.isClosed() {
		h.fail(w, http.StatusConflict, uiprotocol.CodeInvalidState, "后台已关闭。", false, "")
		return
	}
	body, ok := h.readBoundedBody(w, r)
	if !ok {
		return
	}
	var req webAPIRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求封套必须为严格的双字段 JSON 对象 {func_name, func_args}。", false, "")
		return
	}
	if req.FuncName == "" || len(bytes.TrimSpace(req.FuncArgs)) == 0 || bytes.Equal(bytes.TrimSpace(req.FuncArgs), []byte("null")) {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "func_name 与 func_args 必填。", false, "")
		return
	}
	view, ok := webUIResponseView(r.Header)
	if !ok {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeVersionUnsupported, "不支持的 "+uiprotocol.UIRevisionHeader+"。", false, "")
		return
	}
	if !slices.Contains(uiprotocol.SupportedFunctions, req.FuncName) {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeUnknownFunction, "未知 func_name。", false, "")
		return
	}
	if !isWebAllowedFunction(req.FuncName) {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "受限网页会话无权调用该函数。", false, "")
		return
	}
	if prob := guardWebFuncArgs(req.FuncName, req.FuncArgs); prob != nil {
		h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, "")
		return
	}
	if req.FuncName == uiprotocol.FuncBoardActivity && len(h.s.cfg.AllowFiles) != 0 {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "当前会话的文件授权不包含工程运行摘要。", false, "")
		return
	}
	if isGoalConversationFunction(req.FuncName) {
		boundWorkspace, boundInstance := h.s.boardWorkspaceID(), h.s.instanceID
		if rec.managed != nil {
			target := rec.managed.Target()
			boundWorkspace, boundInstance = target.WorkspaceID, target.InstanceID
		}
		if prob := guardWebGoalConversationBinding(r.Context(), req, boundWorkspace, boundInstance); prob != nil {
			h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, "")
			return
		}
	}
	// 派发前复核授权快照仍与当前会话绑定一致，阻断切换/撤回完成后仍按旧快照执行的迟到写入。
	if !h.store.confirmSessionSnapshot(sessionID, rec) {
		h.rejectStaleWebSnapshot(w, req.FuncName)
		return
	}

	if rec.managed != nil {
		if req.FuncName == uiprotocol.FuncPresalesReplyRead {
			h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "受管交接会话无法核验本机工程网页绑定，不能读取客服答复原件。", false, "")
			return
		}
		if req.FuncName == uiprotocol.FuncPresalesStartRead {
			h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "受管交接会话无法核验本机工程网页绑定，不能读取客服启动状态。", false, "")
			return
		}
		h.dispatchManagedAPI(w, r, sessionID, rec, req)
		return
	}

	ctx, cancel := context.WithTimeout(withClientChannel(withResponseView(r.Context(), view), "web"), h.s.deadlineFor(req.FuncName))
	defer cancel()
	switch req.FuncName {
	case uiprotocol.FuncGoalsRoute, uiprotocol.FuncGoalsRouteState, uiprotocol.FuncGoalsPreview, uiprotocol.FuncChatSend, uiprotocol.FuncChatGet, uiprotocol.FuncChatCancel, uiprotocol.FuncChatClose,
		uiprotocol.FuncGoalConversationSend, uiprotocol.FuncManagersRead, uiprotocol.FuncL4Overview:
		ctx = context.WithValue(ctx, managerChatScopeKey{}, shortHash("", sessionID, 32))
		ctx = context.WithValue(ctx, goalRouteSessionGenerationKey{}, shortHash("", rec.csrf, 32))
	}
	if req.FuncName == uiprotocol.FuncGovernanceSelect {
		ctx = context.WithValue(ctx, optimizationWebAdmissionKey{}, func() bool {
			return h.store.confirmSessionSnapshot(sessionID, rec)
		})
	}
	if req.FuncName == uiprotocol.FuncGoalsRoute || req.FuncName == uiprotocol.FuncGoalsRouteState || req.FuncName == uiprotocol.FuncChatSend {
		ctx = withGoalRouteProjectRef(ctx, r)
		ctx = context.WithValue(ctx, chatWebAdmissionKey{}, func() bool {
			return h.store.confirmSessionSnapshot(sessionID, rec)
		})
	}
	if usesWebProjectReadBinding(req.FuncName) {
		binding := webProjectReadBinding{
			scope:       shortHash("", sessionID+"\x00"+rec.csrf, 32),
			workspaceID: h.s.boardWorkspaceID(),
			instanceID:  rec.instanceID,
			active: func() bool {
				return !h.s.isClosed() && h.store.confirmSessionSnapshot(sessionID, rec)
			},
		}
		ctx = context.WithValue(ctx, webProjectReadBindingKey{}, binding)
	}
	var startStream *webGoalStartStream
	if req.FuncName == uiprotocol.FuncGoalsStart && view != viewLegacy &&
		r.Header.Get("Accept") == uiprotocol.GoalsStartStreamMediaType {
		openingCtx, invalidateOpening := context.WithCancelCause(ctx)
		defer invalidateOpening(nil)
		ctx = openingCtx
		startStream = &webGoalStartStream{w: w, cancel: cancel}
		defer startStream.stopWatching(h.s)
		sink := goalStartOpeningSink{
			active: func() bool { return h.store.confirmSessionSnapshot(sessionID, rec) },
			watch: func(source presalesOpeningSource) {
				startStream.watch = h.s.watchPresalesOpening(openingCtx, source, invalidateOpening)
			},
			send: startStream.open,
		}
		ctx = context.WithValue(ctx, goalStartOpeningKey{}, sink)
	}
	raw, prob, requestID := h.s.Dispatch(ctx, uiprotocol.Request{
		FuncName: req.FuncName,
		FuncArgs: req.FuncArgs,
	})
	if startStream != nil {
		startStream.stopWatching(h.s)
	}
	if h.s.isClosed() || !h.store.confirmSessionSnapshot(sessionID, rec) {
		if startStream != nil && startStream.started {
			startStream.fail(h.s.instanceID, requestID, problem(uiprotocol.CodeBackendChanged, "网页会话绑定已变化，请刷新页面。", false))
			return
		}
		h.rejectStaleWebSnapshot(w, req.FuncName)
		return
	}
	if startStream != nil && startStream.started {
		if context.Cause(ctx) == errPresalesOpeningInvalidated {
			prob = problem(uiprotocol.CodeRevisionMismatch, "单店资料授权或修订已变化，本轮首句已失效。", false)
		}
		if prob != nil {
			startStream.fail(h.s.instanceID, requestID, prob)
		} else {
			startStream.write(uiprotocol.GoalsStartResultEvent{Type: uiprotocol.GoalsStartEventResult, Result: raw})
		}
		return
	}
	if prob != nil {
		h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, requestID)
		return
	}
	if req.FuncName == uiprotocol.FuncCapabilitiesGet {
		restricted, err := restrictWebCapabilities(raw)
		if err != nil {
			h.fail(w, http.StatusInternalServerError, uiprotocol.CodeInternal, "受限能力清单序列化失败。", false, requestID)
			return
		}
		raw = restricted
	}
	setWebNoCacheHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func isHandoffWebRead(funcName string) bool {
	switch funcName {
	case uiprotocol.FuncCapabilitiesGet, uiprotocol.FuncBoardGet, uiprotocol.FuncBoardActivity, uiprotocol.FuncTasksList, uiprotocol.FuncDataDisplayRead, uiprotocol.FuncManagersRead, uiprotocol.FuncL4Overview:
		return true
	default:
		return false
	}
}

func (h *webAPIHandler) rejectStaleWebSnapshot(w http.ResponseWriter, funcName string) {
	if isHandoffWebRead(funcName) {
		// 客户端仅在自己正在交接时等待其正式回执。
		w.Header().Set("Teda-Web-Stale-Read", "1")
	}
	h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged,
		"网页会话的受管交接状态已变更，已停止旧页面提交；请刷新页面同步当前会话后重试。", false, "")
}

func (h *webAPIHandler) failManagedAPISession(w http.ResponseWriter, sessionID string, rec webSessionRecord, funcName, message string) {
	old := h.store.invalidateManagedSession(sessionID, rec.managed)
	if old != nil {
		h.clearSessionCookie(w)
		logoutManagedSessionsAsync([]WebManagedSession{old})
	} else if isHandoffWebRead(funcName) && !h.store.confirmSessionSnapshot(sessionID, rec) {
		h.rejectStaleWebSnapshot(w, funcName)
		return
	}
	h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, message, false, "")
}

func (h *webAPIHandler) dispatchManagedAPI(w http.ResponseWriter, r *http.Request, sessionID string, rec webSessionRecord, req webAPIRequest) {
	target := rec.managed.Target()
	ctx, cancel := context.WithTimeout(withGoalRouteProjectRef(r.Context(), r), h.s.deadlineFor(req.FuncName))
	defer cancel()
	var expectedInstance string
	var managersArgs uiprotocol.ManagersReadArgs
	var activityArgs uiprotocol.BoardActivityArgs
	switch req.FuncName {
	case uiprotocol.FuncBoardActivity:
		prob := decodeArgs(req.FuncArgs, &activityArgs)
		if prob == nil {
			prob = guardBoardActivityScope(activityArgs, target.WorkspaceID, rec.instanceID)
		}
		if prob != nil {
			h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, activityArgs.RequestID)
			return
		}
		if target.InstanceID != rec.instanceID {
			h.failManagedAPISession(w, sessionID, rec, req.FuncName, "运行摘要所属后台实例已变更。请重新选择工程。")
			return
		}
		expectedInstance = activityArgs.ExpectedBackendInstanceID
	case uiprotocol.FuncManagersRead:
		args, prob := decodeManagersRead(req.FuncArgs)
		if prob == nil {
			prob = guardManagersBinding(args, target.WorkspaceID, rec.instanceID)
		}
		if prob != nil {
			h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, args.RequestID)
			return
		}
		if target.InstanceID != rec.instanceID {
			h.failManagedAPISession(w, sessionID, rec, req.FuncName, "管理器所属工程或后台实例已变更。请重新选择工程。")
			return
		}
		managersArgs = args
		expectedInstance = args.ExpectedBackendInstanceID
	case uiprotocol.FuncDataDisplayRead:
		args, prob := decodeDataDisplayRead(req.FuncArgs)
		if prob == nil {
			prob = guardDataDisplayBinding(args, h.s.boardWorkspaceID(), rec.instanceID)
		}
		if prob != nil {
			h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, args.RequestID)
			return
		}
		if target.WorkspaceID != args.WorkspaceID || target.InstanceID != rec.instanceID {
			h.failManagedAPISession(w, sessionID, rec, req.FuncName, "展示会话的工程或后台实例已变更。请重新选择工程。")
			return
		}
		expectedInstance = args.InstanceID
	default:
		var prob *uiprotocol.Problem
		expectedInstance, prob = parseWebExpectedInstanceID(req.FuncArgs)
		if prob == nil {
			prob = guardWebExpectedInstanceID(req.FuncArgs, target.InstanceID)
		}
		if prob != nil {
			h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, "")
			return
		}
	}

	if h.handoff == nil || h.handoff.VerifyTarget(ctx, h.s.boardWorkspaceID(), target) != nil {
		h.failManagedAPISession(w, sessionID, rec, req.FuncName, "受管执行服务的工程、实例或配置已变更，请重新核对后连接。")
		return
	}
	status, raw, err := rec.managed.CallAPI(ctx, req.FuncName, req.FuncArgs, uiprotocol.UIRevisionCurrent)
	// 旧受管服务的读取可能已派发，交接完成后也不能应用旧结果或注销新绑定。
	if !h.store.confirmSessionSnapshot(sessionID, rec) {
		h.rejectStaleWebSnapshot(w, req.FuncName)
		return
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			h.fail(w, http.StatusGatewayTimeout, uiprotocol.CodeTimeout, "调用同工程受管执行服务超时，请稍后重试。", true, "")
			return
		}
		h.failManagedAPISession(w, sessionID, rec, req.FuncName, "受管执行服务连接中断、已重启或会话失效，已停止旧页面提交，请重新加载页面。")
		return
	}
	if status == http.StatusUnauthorized {
		h.failManagedAPISession(w, sessionID, rec, req.FuncName, "受管执行服务实例已更换或会话已失效，请重新加载页面。")
		return
	}
	if status == http.StatusBadRequest && isManagedVersionUnsupportedBody(status, raw) {
		// 目标构建协议过旧时返回可操作的升级提示，不把原始错误体透给浏览器，也不静默回落。
		h.fail(w, http.StatusUpgradeRequired, uiprotocol.CodeVersionUnsupported,
			"受管执行服务协议版本与当前后台不兼容，已停止转发；请重启并匹配同一版本的 teda 与 teda-backend。", false, "")
		return
	}
	if isManagedBackendChangedBody(status, raw) {
		// 目标因缺少 expected_backend_instance_id 而拒绝时，这是网页侧绑定字段缺失的参数错误，
		// 不能误判为目标实例更换并删除整条会话；真实实例更换（已携带正确期望实例）仍走破坏性失效。
		if expectedInstance == "" {
			h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument,
				"请求缺少必填的当前受管实例标识 expected_backend_instance_id，未在受管执行服务执行；请刷新页面同步当前实例后重试。", false, "")
			return
		}
		h.failManagedAPISession(w, sessionID, rec, req.FuncName, "受管执行服务实例已更换或会话已失效，请重新加载页面。")
		return
	}
	if status == http.StatusOK {
		observed := extractResponseInstanceID(raw)
		if observed == "" || observed != target.InstanceID {
			h.failManagedAPISession(w, sessionID, rec, req.FuncName, "受管执行服务返回的实例标识与已核验目标不一致，已拒绝响应。")
			return
		}
		if req.FuncName == uiprotocol.FuncDataDisplayRead {
			var display uiprotocol.DataDisplayReadOut
			if uiprotocol.DecodeStrict(raw, &display) != nil || display.WorkspaceID != target.WorkspaceID {
				h.failManagedAPISession(w, sessionID, rec, req.FuncName, "工程数据展示的回执与已核验工程不一致。")
				return
			}
		}
		if req.FuncName == uiprotocol.FuncBoardActivity {
			var out uiprotocol.BoardActivityOut
			if uiprotocol.DecodeStrict(raw, &out) != nil || !uiprotocol.MatchesBoardActivity(out, activityArgs) {
				h.failManagedAPISession(w, sessionID, rec, req.FuncName, "运行摘要的回执与已核验工程或目标不一致。")
				return
			}
		}
		if req.FuncName == uiprotocol.FuncManagersRead && !matchesManagersRead(raw, managersArgs) {
			h.failManagedAPISession(w, sessionID, rec, req.FuncName, "管理器回执与已核验工程或视图不一致。")
			return
		}
		if req.FuncName == uiprotocol.FuncCapabilitiesGet {
			restricted, err := restrictWebCapabilities(raw)
			if err != nil {
				h.fail(w, http.StatusInternalServerError, uiprotocol.CodeInternal, "受限能力清单序列化失败。", false, "")
				return
			}
			raw = restricted
		}
	}
	setWebNoCacheHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func isManagedBackendChangedBody(status int, raw []byte) bool {
	if status != http.StatusConflict || len(raw) == 0 {
		return false
	}
	var errResp uiprotocol.ErrorResponse
	if err := json.Unmarshal(raw, &errResp); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(errResp.Error.Code), uiprotocol.CodeBackendChanged)
}

// isManagedVersionUnsupportedBody 识别目标受管实例因协议修订不兼容而拒绝转发的稳定错误体。
func isManagedVersionUnsupportedBody(status int, raw []byte) bool {
	if status != http.StatusBadRequest || len(raw) == 0 {
		return false
	}
	var errResp uiprotocol.ErrorResponse
	if err := json.Unmarshal(raw, &errResp); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(errResp.Error.Code), uiprotocol.CodeVersionUnsupported)
}

// webUIResponseView 为 /web/api 解析协商头：缺省默认使用修订 2，只允许省略或显式 2，拒绝旧修订、未知修订及重复头。
func webUIResponseView(h http.Header) (responseView, bool) {
	values := h.Values(uiprotocol.UIRevisionHeader)
	switch {
	case len(values) == 0, len(values) == 1 && values[0] == "", len(values) == 1 && values[0] == uiprotocol.UIRevisionCurrent:
		return viewCurrent, true
	default:
		return viewCurrent, false
	}
}

// guardWebFuncArgs 在进入 Dispatch 前拦截网页通道禁止提交的凭据字段（含大小写变体与重复键）。
func guardWebFuncArgs(funcName string, rawArgs json.RawMessage) *uiprotocol.Problem {
	if funcName != uiprotocol.FuncBoardApply {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(rawArgs))
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil
		}
		if strings.EqualFold(key, "secret_value") {
			trimmed := bytes.TrimSpace(val)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte(`""`)) && !bytes.Equal(trimmed, []byte("null")) {
				return problem(uiprotocol.CodeAccessDenied, "网页通道不支持提交凭据，请在受信宿主终端完成。", false)
			}
		}
	}
	return nil
}

// restrictWebCapabilities 把 ui.capabilities.get 的输出收敛为网页会话实际可用的受限能力清单。
func restrictWebCapabilities(raw json.RawMessage) (json.RawMessage, error) {
	var out uiprotocol.CapabilitiesOut
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	out.Semantic = uiprotocol.SemanticCapabilities{}
	out.Knowledge = uiprotocol.KnowledgeCapabilities{}
	out.Resources = []string{}
	out.Functions = slices.DeleteFunc(out.Functions, func(name string) bool {
		return !isWebAllowedFunction(name)
	})
	out.InitialSourceRefs = []string{}
	filtered := make([]uiprotocol.UnavailableCapability, 0, len(out.Unavailable))
	for _, item := range out.Unavailable {
		if isWebAllowedFunction(item.FuncName) {
			filtered = append(filtered, item)
		}
	}
	out.Unavailable = filtered
	if out.Board.TrustedSecretHost != nil {
		out.Board.TrustedSecretHost.WebHandoffOnly = true
	}
	out.Notes = []string{"当前为受限网页会话：仅开放工作台查询、对话、目标、任务、问答、审批、预算与产物证据接口，不支持读取本机文件、会话源或提交原生凭据。"}
	return json.Marshal(out)
}
