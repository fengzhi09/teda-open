package backend

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"

	"teda/internal/uiprotocol"
)

const candidateDownloadCSP = "default-src 'none'; sandbox; frame-ancestors 'none'"

var errCandidateHeaderRejected = errors.New("candidate download rejected before headers")

func (h *webAPIHandler) handleCandidateDownload(w http.ResponseWriter, r *http.Request, kind string) {
	if !h.requirePostNoQuery(w, r) || !h.checkBrowserOrigin(w, r) || !h.requireJSONContentType(w, r) {
		return
	}
	if r.URL.ForceQuery || r.URL.RawPath != "" {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "取件请求地址无效。", false, "")
		return
	}
	if _, ok := webUIResponseView(r.Header); !ok {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeVersionUnsupported, "网页协议修订号不受支持。", false, "")
		return
	}
	id, session, ok := h.authenticateSession(w, r)
	if !ok {
		return
	}
	if _, ok := h.checkCSRF(w, r, session.csrf); !ok {
		return
	}
	release, ok := h.acquireSlot(w)
	if !ok {
		return
	}
	defer release()
	body, ok := h.readBoundedBodyLimit(w, r, 16<<10)
	if !ok {
		return
	}
	var req uiprotocol.WebCandidateDownloadRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "取件请求须包含实例、工程、任务、运行与完整冻结候选绑定。", false, "")
		return
	}
	workspace := h.s.boardWorkspaceID()
	if workspace == "" || req.WorkspaceID != workspace {
		h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "取件请求所属工程不匹配。", false, "")
		return
	}
	// 入口先比对请求实例与当前可信会话绑定实例；受管会话的转发目标只取自受信快照，绝不取自请求。
	if req.InstanceID != session.instanceID {
		h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "取件请求的后台实例已变更，请重新选择工程。", false, "")
		return
	}
	if session.managed != nil {
		h.handleManagedCandidateDownload(w, r, id, session, req, body, kind, workspace)
		return
	}
	if session.instanceID != h.s.instanceID {
		h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "取件请求的后台实例已变更，请重新选择工程。", false, "")
		return
	}
	if !h.verifyVoiceSession(r.Context(), id, session, workspace) {
		h.failResource(w)
		return
	}
	fsReq := CodingDeliveryPreviewFSRequest{
		ExpectedBackendInstanceID: session.instanceID,
		TaskID:                    strings.TrimSpace(req.TaskID),
		ExpectedRun:               strings.TrimSpace(req.ExpectedRun),
		ExpectedCandidateID:       strings.TrimSpace(req.ExpectedCandidateID),
		ExpectedPatchDigest:       strings.TrimSpace(req.ExpectedPatchDigest),
		ExpectedVerifierDigest:    strings.TrimSpace(req.ExpectedVerifierDigest),
		ExpectedWorkspaceRef:      strings.TrimSpace(req.ExpectedWorkspaceRef),
		ExpectedGoalID:            strings.TrimSpace(req.ExpectedGoalID),
	}
	// 在实际输出头与每次写出前重验网页会话与冻结目标，过期目标或已变更会话不得拿到响应体。
	recheck := func() *uiprotocol.Problem {
		if r.Context().Err() != nil || h.s.isClosed() || !h.store.confirmSessionSnapshot(id, session) ||
			!h.verifyVoiceSession(r.Context(), id, session, workspace) {
			return problem(uiprotocol.CodeBackendChanged, "取件会话的工程、实例或授权已变更，请重新核对。", false)
		}
		if _, prob := h.s.validateCandidateReadGuard(r.Context(), fsReq); prob != nil {
			return prob
		}
		return nil
	}
	setCommon := func(binding CodingCandidateReadBinding) {
		setWebNoCacheHeaders(w)
		w.Header().Set("Content-Security-Policy", candidateDownloadCSP)
		w.Header().Set(uiprotocol.WebResourceInstanceHeader, session.instanceID)
		w.Header().Set(uiprotocol.WebResourceWorkspaceHeader, workspace)
		w.Header().Set(uiprotocol.WebCandidateBindingHeader, CandidateBindingHeader(binding))
		w.Header().Set(uiprotocol.WebCandidateTreeHeader, binding.TreeDigest)
		w.Header().Set(uiprotocol.WebCandidatePatchHeader, binding.PatchDigest)
	}
	if kind == "source" {
		var headerProb *uiprotocol.Problem
		wrote := false
		stream := &candidateLocalWriter{w: w, limit: uiprotocol.WebResourceMaxBytes, active: func() bool { return recheck() == nil }}
		prob := h.s.WriteCodingCandidateSource(r.Context(), fsReq, stream, func(binding CodingCandidateReadBinding) error {
			if p := recheck(); p != nil {
				headerProb = p
				return errCandidateHeaderRejected
			}
			setCommon(binding)
			name := "candidate-" + strings.TrimPrefix(binding.CandidateID, "cand-") + ".zip"
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
			w.Header().Set(uiprotocol.WebCandidateFileNameHeader, name)
			w.WriteHeader(http.StatusOK)
			wrote = true
			return nil
		})
		if headerProb != nil && !wrote {
			h.fail(w, statusFor(headerProb.Code), headerProb.Code, headerProb.Message, headerProb.Retryable, "")
			return
		}
		if prob != nil {
			if wrote {
				// 已发头后任何失败（撤权、损坏、超限）都必须中止连接，绝不静默短流成功。
				panic(http.ErrAbortHandler)
			}
			h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, "")
			return
		}
		if !wrote {
			h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "取件会话的授权已变更，请重新核对。", false, "")
			return
		}
		if stream.failed || recheck() != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	var file *os.File
	var meta candidateArtifactMeta
	var binding CodingCandidateReadBinding
	var found bool
	var prob *uiprotocol.Problem
	if kind == "web" {
		streamWeb, ok, p := h.s.OpenCodingCandidateWeb(r.Context(), fsReq)
		meta, binding = streamWeb.Meta, streamWeb.Binding
		found, prob, file = ok, p, streamWeb.File
	} else {
		streamAPK, ok, p := h.s.OpenCodingCandidateAPK(r.Context(), fsReq)
		meta, binding = streamAPK.Meta, streamAPK.Binding
		found, prob, file = ok, p, streamAPK.File
	}
	if prob != nil {
		h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, "")
		return
	}
	if !found {
		label := "APK"
		if kind == "web" {
			label = "网页 ZIP"
		}
		h.fail(w, http.StatusNotFound, uiprotocol.CodeNotFound, "尚无独立"+label+"构建产物；可先取回完整源码核验。", false, "")
		return
	}
	defer file.Close()
	if p := recheck(); p != nil {
		h.fail(w, statusFor(p.Code), p.Code, p.Message, p.Retryable, "")
		return
	}
	att, prob := NewCandidateAttachment(kind, req, binding, session.instanceID, workspace, meta.FileName, meta.SHA256, meta.Size)
	if prob != nil {
		h.fail(w, statusFor(prob.Code), prob.Code, prob.Message, prob.Retryable, "")
		return
	}
	guard := CandidateForwardGuard{
		Authorized: func() bool { return recheck() == nil },
		Settled:    func() bool { return recheck() == nil },
	}
	if ok, sent := ForwardCandidateAttachment(w, file, att, guard); !ok {
		if sent {
			panic(http.ErrAbortHandler)
		}
		h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "取件会话的工程、实例或授权已变更，请重新核对。", false, "")
	}
}

// candidateLocalWriter 在本地源码流写出前复核授权并施加 256 MiB 硬上限；超限块整块拒绝且不写出额外字节。
type candidateLocalWriter struct {
	w       io.Writer
	written int64
	limit   int64
	active  func() bool
	failed  bool
}

func (c *candidateLocalWriter) Write(p []byte) (int, error) {
	if c.failed || !c.active() {
		c.failed = true
		return 0, errCandidateHeaderRejected
	}
	if int64(len(p)) > c.limit-c.written {
		c.failed = true
		return 0, errCandidateHeaderRejected
	}
	n, err := c.w.Write(p)
	c.written += int64(n)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		c.failed = true
	}
	return n, err
}

func (h *webAPIHandler) handleManagedCandidateDownload(w http.ResponseWriter, r *http.Request, id string, session webSessionRecord, req uiprotocol.WebCandidateDownloadRequest, body []byte, kind, workspace string) {
	target := session.managed.Target()
	ms, ok := session.managed.(WebManagedCandidateSession)
	if !ok || target.InstanceID == "" || target.InstanceID != session.instanceID || target.WorkspaceID != workspace || h.handoff == nil {
		h.failManagedAPISession(w, id, session, "candidate."+kind, "受管执行服务未提供受控候选附件接口或绑定已变更，请重新核对。")
		return
	}
	verify := func() bool {
		if h.s.isClosed() || r.Context().Err() != nil || !h.store.confirmSessionSnapshot(id, session) {
			return false
		}
		return session.managed.Target() == target && h.handoff.VerifyTarget(r.Context(), workspace, target) == nil
	}
	if !verify() {
		h.failManagedAPISession(w, id, session, "candidate."+kind, "受管执行服务的工程、实例或配置已变更，请重新核对后连接。")
		return
	}
	resp, err := ms.OpenCandidate(r.Context(), kind, req, r.Header.Get(uiprotocol.UIRevisionHeader))
	if !verify() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if r.Context().Err() != nil {
			return
		}
		h.failManagedAPISession(w, id, session, "candidate."+kind, "受管执行服务的工程、实例或配置已变更，请重新核对后连接。")
		return
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "受管执行服务的候选取件流已取消，请重新核对后重试。", false, "")
			return
		}
		h.failManagedAPISession(w, id, session, "candidate."+kind, "受管执行服务连接中断、已重启或会话失效，已停止旧页面取件。")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10+1))
		if len(raw) > 64<<10 {
			raw = nil
		}
		h.failManagedCandidate(w, id, session, resp.StatusCode, raw)
		return
	}
	att := VerifyCandidateAttachment(kind, body, resp, target.InstanceID, workspace)
	if att == nil {
		h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "受管执行服务返回的候选附件未通过绑定、实例或摘要校验，已拒绝取件。", false, "")
		return
	}
	guard := CandidateForwardGuard{
		Authorized: verify,
		Settled:    verify,
	}
	if ok, sent := ForwardCandidateAttachment(w, resp.Body, att, guard); !ok {
		if sent {
			panic(http.ErrAbortHandler)
		}
		h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "取件会话的工程、实例或授权已变更，请重新核对。", false, "")
	}
}

// failManagedCandidate 安全映射目标受管服务的非 200 JSON 错误，凭据、Cookie 与 Location 绝不透出，
// 缺少文件或候选错误保持结构化错误语义，绝不伪造为附件。
func (h *webAPIHandler) failManagedCandidate(w http.ResponseWriter, sessionID string, session webSessionRecord, status int, raw []byte) {
	code := ""
	var er uiprotocol.ErrorResponse
	if len(raw) != 0 && uiprotocol.DecodeStrict(raw, &er) == nil {
		code = strings.TrimSpace(er.Error.Code)
	}
	if code == uiprotocol.CodeUnauthenticated || code == uiprotocol.CodeBackendChanged {
		h.failManagedAPISession(w, sessionID, session, "candidate.", "受管执行服务实例已更换、会话已失效或候选绑定已变化，请重新核对。")
		return
	}
	allowed := map[string]bool{
		uiprotocol.CodeInvalidArgument: true, uiprotocol.CodeAccessDenied: true, uiprotocol.CodeNotFound: true,
		uiprotocol.CodeEvidenceUnavailable: true, uiprotocol.CodeBudgetExceeded: true, uiprotocol.CodeRateLimited: true,
		uiprotocol.CodeDependencyUnavailable: true, uiprotocol.CodeCapabilityUnavailable: true, uiprotocol.CodeTimeout: true,
		uiprotocol.CodeRevisionMismatch: true, uiprotocol.CodeRegistrationChanged: true,
		uiprotocol.CodeInvalidState: true, uiprotocol.CodeConflict: true,
	}
	if !allowed[code] {
		switch status {
		case http.StatusBadRequest:
			code = uiprotocol.CodeInvalidArgument
		case http.StatusForbidden:
			code = uiprotocol.CodeAccessDenied
		case http.StatusNotFound:
			code = uiprotocol.CodeNotFound
		case http.StatusRequestEntityTooLarge:
			code = uiprotocol.CodeBudgetExceeded
		case http.StatusTooManyRequests:
			code = uiprotocol.CodeRateLimited
		case http.StatusServiceUnavailable:
			code = uiprotocol.CodeDependencyUnavailable
		case http.StatusGatewayTimeout:
			code = uiprotocol.CodeTimeout
		default:
			h.fail(w, http.StatusConflict, uiprotocol.CodeBackendChanged, "受管执行服务拒绝了候选取件请求，请重新核对后重试。", false, "")
			return
		}
	}
	msg := "受管执行服务拒绝了候选取件请求。"
	switch code {
	case uiprotocol.CodeNotFound:
		msg = "尚无该类型的独立候选构建产物；可先取回完整源码核验。"
	case uiprotocol.CodeAccessDenied:
		msg = "受管执行服务拒绝了当前取件授权。"
	case uiprotocol.CodeInvalidArgument:
		msg = "取件请求绑定字段无效。"
	case uiprotocol.CodeBudgetExceeded:
		msg = "候选附件超出长度上限。"
	case uiprotocol.CodeRateLimited, uiprotocol.CodeDependencyUnavailable, uiprotocol.CodeTimeout:
		msg = "受管执行服务暂时不可用，请稍后重试。"
	case uiprotocol.CodeRevisionMismatch:
		msg = "任务或候选状态已变化，请刷新后重试。"
	case uiprotocol.CodeRegistrationChanged:
		msg = "候选或任务引用的档位、工程或验收登记已变化，不能按原配置继续。"
	case uiprotocol.CodeInvalidState:
		msg = "当前阶段不允许该候选取件操作。"
	case uiprotocol.CodeConflict:
		msg = "同一操作标识已用于不同参数，未重新执行。"
	}
	h.fail(w, statusFor(code), code, msg, code == uiprotocol.CodeRateLimited || code == uiprotocol.CodeDependencyUnavailable || code == uiprotocol.CodeTimeout, "")
}
