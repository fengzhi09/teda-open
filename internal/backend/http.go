package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"teda/internal/uiprotocol"
)

// HTTP 层的运行边界。
const (
	// MaxBodyBytes 是请求体上限。
	MaxBodyBytes = 64 << 10
	// MaxConcurrent 是并发请求上限。
	MaxConcurrent = 8
	// ReadTimeout 是单次请求的读取截止时间。
	ReadTimeout = 15 * time.Second
)

// 各操作的 ctx 截止时间；打开会话允许较长的有界解析。
const (
	deadlineSources  = 8 * time.Second
	deadlineOpen     = 90 * time.Second
	deadlineInspect  = 20 * time.Second
	deadlineRelease  = 5 * time.Second
	deadlineDecision = 120 * time.Second
	// deadlineDeliveryRetest 是独立副本交付复测的专用等待上限；复测要复制大树并运行验收容器，
	// 不能沿用通用 120s 截止。实际执行与请求解耦，超过该上限只返回可重试的 DeliveryPending。
	deadlineDeliveryRetest = 15 * time.Minute
	// deadlineCandidateExport 是固定 Android 候选导出的专用等待上限；构建耗时远超通用 20s 截止。
	deadlineCandidateExport = 21 * time.Minute
)

// HandlerOptions 是 HTTP 适配的显式配置。
type HandlerOptions struct {
	// AllowedOrigins 是显式允许的 Origin；为空表示拒绝任何带 Origin 的请求。
	AllowedOrigins []string
	// Address 是监听地址，用于回环 Host 校验；当为实际回环地址与具体端口时同时注册网页直达、受限 API 与静态入口。
	Address string
	// WebStaticFS 是可选的受信只读静态构建文件系统（为空时使用编译期嵌入的 web/dist，绝不从 cwd 动态读取）。
	WebStaticFS fs.FS
	// WebStaticAPIVersion 与 WebStaticUIRevision 可选覆盖静态构建声明的协议版本，用于协议兼容检查与测试。
	WebStaticAPIVersion string
	WebStaticUIRevision string
	// WebManagedHandoff 可选：仅由受信宿主在共享临时后台模式下注入，提供同用户、同工程、同配置的
	// 受管执行服务受控交接与只读准备预检，绝不启用通用代理。
	WebManagedHandoff WebManagedHandoff
}

// Handler 返回暴露 /api/func_routes 的 HTTP 处理器；当 opts.Address 为实际回环地址与具体端口时，
// 同步注册网页直达与受限 API（/web/open、/web/session、/web/logout、/web/api）。
func (s *Service) Handler(opts HandlerOptions) http.Handler {
	return s.newHandler(opts, defaultWebRuntimeOptions())
}

func (s *Service) newHandler(opts HandlerOptions, webOpts webRuntimeOptions) http.Handler {
	sem := make(chan struct{}, MaxConcurrent)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/func_routes", func(w http.ResponseWriter, r *http.Request) {
		fail := func(status int, code, msg string, retryable bool) {
			s.writeProblem(w, status, uiprotocol.Problem{Code: code, Message: msg, Retryable: retryable}, "")
		}
		if r.Method != http.MethodPost {
			fail(http.StatusMethodNotAllowed, uiprotocol.CodeInvalidArgument, "只接受 POST。", false)
			return
		}
		if !loopbackHost(r.Host) {
			fail(http.StatusForbidden, uiprotocol.CodeAccessDenied, "只接受回环主机名。", false)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !slices.Contains(opts.AllowedOrigins, origin) {
			fail(http.StatusForbidden, uiprotocol.CodeAccessDenied, "该 Origin 未获准。", false)
			return
		}
		mediaType, _, mimeErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mimeErr != nil || mediaType != "application/json" {
			fail(http.StatusUnsupportedMediaType, uiprotocol.CodeInvalidArgument, "Content-Type 必须为 application/json。", false)
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			fail(http.StatusServiceUnavailable, uiprotocol.CodeRateLimited, "并发请求已达上限，请稍后重试。", true)
			return
		}

		// 读取请求体之前先落连接级读截止，避免慢 body 在鉴权前长期占用并发槽。
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(ReadTimeout))
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
		if err != nil {
			fail(http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求体不可读。", false)
			return
		}
		if len(body) > MaxBodyBytes {
			fail(http.StatusRequestEntityTooLarge, uiprotocol.CodeBudgetExceeded, "请求体超出输入上限。", false)
			return
		}
		var req uiprotocol.Request
		if err := uiprotocol.DecodeStrict(body, &req); err != nil {
			fail(http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求封套不是严格的三字段 JSON 对象。", false)
			return
		}
		// 浏览器标记头只在这里判定一次，供下方协作拒绝与观察通道共用。协作函数没有网页通路：
		// 真实浏览器请求带任一标记即拒绝，不因 Origin 获准或凭据有效而放宽。
		browser := hasBrowserMarker(r.Header)
		if uiprotocol.IsNativeOnlyFunction(req.FuncName) && (browser || clientChannelOf(r.Context()) == "web") {
			fail(http.StatusForbidden, uiprotocol.CodeAccessDenied, "该函数只对本机原生受信入口开放，不接受浏览器或网页通路。", false)
			return
		}
		if browser && isCollabFunction(req.FuncName) {
			fail(http.StatusForbidden, uiprotocol.CodeAccessDenied, "协作相关函数只对本机原生命令开放，不接受浏览器通路。", false)
			return
		}
		if len(req.FuncArgs) == 0 {
			fail(http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "func_args 缺失。", false)
			return
		}
		if !s.Authenticate(req.FuncAuth) {
			fail(http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "凭据无效。", false)
			return
		}
		view, ok := uiResponseView(r.Header)
		if !ok {
			fail(http.StatusBadRequest, uiprotocol.CodeVersionUnsupported, "不支持的 "+uiprotocol.UIRevisionHeader+"。", false)
			return
		}

		channel := "native"
		if browser && req.FuncName == uiprotocol.FuncObservationList {
			channel = "web"
		}
		ctx := withClientChannel(withResponseView(r.Context(), view), channel)
		times := r.Header.Values(uiprotocol.MessageTimeHeader)
		ctx = context.WithValue(ctx, nativeMessageTimeKey{}, len(times) == 1 && times[0] == "1")
		optIn := r.Header.Values(uiprotocol.BoardDeliveryReviewHeader)
		ctx = context.WithValue(ctx, nativeBoardReviewKey{}, len(optIn) == 1 && optIn[0] == "1")
		ctx, cancel := context.WithTimeout(ctx, s.deadlineFor(req.FuncName))
		defer cancel()
		raw, prob, requestID := s.Dispatch(ctx, req)
		if prob != nil {
			s.writeProblem(w, statusFor(prob.Code), *prob, requestID)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	})
	s.registerInteractionMCPRoutes(mux, sem, opts)
	if endpoint, ok := parseWebEndpoint(opts.Address, s.instanceID); ok {
		s.registerWebRoutes(mux, sem, endpoint, opts.WebManagedHandoff, webOpts)
		s.registerWebStaticRoutes(mux, endpoint, opts)
		return s.wrapPersonSite(wrapWebPathGuard(mux, endpoint), opts, endpoint)
	}
	return mux
}

func (s *Service) writeProblem(w http.ResponseWriter, status int, prob uiprotocol.Problem, requestID string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
		APIVersion: uiprotocol.APIVersion,
		RequestID:  requestID,
		InstanceID: s.instanceID,
		Error:      prob,
	})
}

var funcDeadlines = map[string]time.Duration{
	uiprotocol.FuncSourcesList:          deadlineSources,
	uiprotocol.FuncSessionOpen:          deadlineOpen,
	uiprotocol.FuncDiagnosisSubmit:      35 * time.Second,
	uiprotocol.FuncSessionRelease:       deadlineRelease,
	uiprotocol.FuncCapabilitiesGet:      deadlineRelease,
	uiprotocol.FuncTasksReconcile:       60 * time.Second,
	uiprotocol.FuncGoalsRoute:           deadlineDecision,
	uiprotocol.FuncDecisionPropose:      deadlineDecision,
	uiprotocol.FuncInteractionReconcile: 30 * time.Second,
	uiprotocol.FuncTasksDeliveryRetest:  deadlineDeliveryRetest,
	uiprotocol.FuncTasksCandidateExport: deadlineCandidateExport,
}

func (s *Service) deadlineFor(funcName string) time.Duration {
	// 复测允许宿主显式配置独立等待上限；其他 RPC 不受影响，不做全局放宽。
	if funcName == uiprotocol.FuncTasksDeliveryRetest && s != nil && s.cfg.DeliveryRetestTimeout > 0 {
		return s.cfg.DeliveryRetestTimeout
	}
	if d, ok := funcDeadlines[funcName]; ok {
		return d
	}
	return deadlineInspect
}

func statusFor(code string) int {
	switch code {
	case uiprotocol.CodeInvalidArgument, uiprotocol.CodeVersionUnsupported, uiprotocol.CodeUnknownFunction:
		return http.StatusBadRequest
	case uiprotocol.CodeUnauthenticated:
		return http.StatusUnauthorized
	case uiprotocol.CodeAccessDenied, uiprotocol.CodeCapabilityUnavailable, uiprotocol.CodeConsentRequired:
		return http.StatusForbidden
	case uiprotocol.CodeNotFound, uiprotocol.CodeEvidenceUnavailable:
		return http.StatusNotFound
	case uiprotocol.CodeCursorStale, uiprotocol.CodeSnapshotExpired, uiprotocol.CodeBusy, uiprotocol.CodePlanStale, uiprotocol.CodePlanMismatch,
		uiprotocol.CodeConflict, uiprotocol.CodeRevisionMismatch, uiprotocol.CodeInvalidState,
		uiprotocol.CodeBackendChanged, uiprotocol.CodeRegistrationChanged:
		return http.StatusConflict
	case uiprotocol.CodeModelRejected, uiprotocol.CodeSecretRejected:
		return http.StatusUnprocessableEntity
	case uiprotocol.CodeBudgetExceeded:
		return http.StatusUnprocessableEntity
	case uiprotocol.CodeCanceled:
		return 499
	case uiprotocol.CodeTimeout, uiprotocol.CodeRateLimited, uiprotocol.CodeDependencyUnavailable, uiprotocol.CodeSecretDeliveryUncertain:
		return http.StatusServiceUnavailable
	case uiprotocol.CodeDeliveryPending:
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func loopbackHost(host string) bool {
	if host == "" {
		return false
	}
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	name = strings.Trim(name, "[]")
	switch strings.ToLower(name) {
	case "127.0.0.1", "localhost", "::1":
		return true
	default:
		return false
	}
}

// hasBrowserMarker 报告请求是否带有真实浏览器通路的标记头 Origin 或 Sec-Fetch-Site：任一出现即为真，不看取值；
// 本机原生命令两者都不带。
func hasBrowserMarker(h http.Header) bool {
	return len(h.Values("Origin")) > 0 || len(h.Values("Sec-Fetch-Site")) > 0
}

var errNotFound = errors.New("not found")
