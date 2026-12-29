package backend

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"teda/internal/uiprotocol"
	"teda/web"
)

// WebStatic 协议版本响应头与静态分发安全策略常量。
const (
	// WebAPIVersionHeader 声明静态入口所属后台的 API 版本。
	WebAPIVersionHeader = "X-TEDA-API-Version"
	// WebUIRevisionHeader 声明静态入口所属后台的响应视图修订号。
	WebUIRevisionHeader = "X-TEDA-UI-Revision"

	// webDocumentCSP 为生产工作台主文档提供严格同源内容安全策略：
	// 禁止内联脚本与 eval、禁止外域资源、禁止被任何页面嵌入；保留 style-src 'unsafe-inline' 以兼容 React 内联布局样式。
	webDocumentCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src blob:; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; object-src 'none'; frame-ancestors 'none'"

	// webRestrictedCSP 用于子资源与错误响应，彻底禁止脚本执行与嵌入。
	webRestrictedCSP = "default-src 'none'; frame-ancestors 'none'"

	webStaticMaxIndexBytes = 256 << 10
	webStaticMaxAssetBytes = 16 << 20
)

// webStaticAssetMIMEs 是允许在 /web/assets/ 下分发的生产静态资源扩展名白名单与显式 Content-Type。
// 明确排除 .map、.ts、.tsx、.jsx、.go、.json、.html、.md、.yaml 等源码与配置文件。
var webStaticAssetMIMEs = map[string]string{
	".js":    "application/javascript; charset=utf-8",
	".mjs":   "application/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".webp":  "image/webp",
	".ico":   "image/x-icon",
	".woff2": "font/woff2",
	".woff":  "font/woff",
}

type webStaticHandler struct {
	endpoint        webEndpoint
	fsys            fs.FS
	bundleAPIVer    string
	bundleUIRev     string
	protocolMatched bool
}

func (s *Service) registerWebStaticRoutes(mux *http.ServeMux, endpoint webEndpoint, opts HandlerOptions) {
	fsys := opts.WebStaticFS
	if fsys == nil {
		if embedded, ok := web.DistFS(); ok {
			fsys = embedded
		}
	}
	bundleAPIVer, bundleUIRev := web.ProtocolMeta()
	if strings.TrimSpace(opts.WebStaticAPIVersion) != "" {
		bundleAPIVer = strings.TrimSpace(opts.WebStaticAPIVersion)
	}
	if strings.TrimSpace(opts.WebStaticUIRevision) != "" {
		bundleUIRev = strings.TrimSpace(opts.WebStaticUIRevision)
	}
	h := &webStaticHandler{
		endpoint:        endpoint,
		fsys:            fsys,
		bundleAPIVer:    bundleAPIVer,
		bundleUIRev:     bundleUIRev,
		protocolMatched: bundleAPIVer == uiprotocol.APIVersion && bundleUIRev == uiprotocol.UIRevisionCurrent,
	}
	mux.HandleFunc("/web", h.handleRedirectRoot)
	mux.HandleFunc("/web/", h.handleStatic)
}

// wrapWebPathGuard 在 ServeMux 执行任何路径规范化/301 重定向之前拦截 /web 命名空间内的路径遍历、
// 双斜杠、反斜杠、编码分隔符与控制字符，避免归一化绕过，且绝不干扰 /api/func_routes 或合法的 /web/{open,session,logout,api}。
func wrapWebPathGuard(next http.Handler, endpoint webEndpoint) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isWebNamespaceRequest(r) && hasForbiddenWebPath(r) {
			setWebStaticSecurityHeaders(w, webRestrictedCSP)
			setWebStaticNoCacheHeaders(w)
			if r.Host != endpoint.host {
				writeWebStaticText(w, r, http.StatusForbidden, "Host 必须精确匹配本机回环监听地址。")
				return
			}
			writeWebStaticText(w, r, http.StatusBadRequest, "请求路径包含非法字符或遍历序列，已拒绝。")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isWebNamespaceRequest(r *http.Request) bool {
	return isWebNamespacePath(r.URL.Path) || isWebNamespacePath(r.URL.RawPath) || isWebNamespacePath(rawRequestURIPath(r.RequestURI))
}

func isWebNamespacePath(p string) bool {
	if p == "" {
		return false
	}
	if p == "/web" || strings.HasPrefix(p, "/web/") || strings.HasPrefix(p, "/web\\") {
		return true
	}
	low := strings.ToLower(p)
	return strings.HasPrefix(low, "/web%2f") || strings.HasPrefix(low, "/web%5c") || strings.HasPrefix(low, "/web%2e")
}

func rawRequestURIPath(uri string) string {
	if uri == "" {
		return ""
	}
	if i := strings.IndexByte(uri, '?'); i >= 0 {
		uri = uri[:i]
	}
	// httptest.NewRequest 或绝对表单请求形如 http://host/path，仅抽取路径部分做遍历检查。
	if schemeEnd := strings.Index(uri, "://"); schemeEnd >= 0 {
		rest := uri[schemeEnd+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return rest[slash:]
		}
		return ""
	}
	return uri
}

func hasForbiddenWebPath(r *http.Request) bool {
	for _, candidate := range []string{r.URL.Path, r.URL.RawPath, rawRequestURIPath(r.RequestURI)} {
		if candidate == "" {
			continue
		}
		if containsForbiddenPathPattern(candidate) {
			return true
		}
	}
	return false
}

func containsForbiddenPathPattern(p string) bool {
	if strings.Contains(p, "..") || strings.Contains(p, "//") || strings.Contains(p, "\\") || strings.ContainsRune(p, '\x00') {
		return true
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return true
		}
	}
	low := strings.ToLower(p)
	for _, encoded := range []string{"%2e", "%2f", "%5c", "%00"} {
		if strings.Contains(low, encoded) {
			return true
		}
	}
	return false
}

func (h *webStaticHandler) handleRedirectRoot(w http.ResponseWriter, r *http.Request) {
	if !h.checkStaticRequest(w, r, false) {
		return
	}
	setWebStaticNoCacheHeaders(w)
	w.Header().Set("Location", "/web/")
	w.WriteHeader(http.StatusFound)
}

func (h *webStaticHandler) handleStatic(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/web/":
		if !h.checkStaticRequest(w, r, false) {
			return
		}
		if !h.checkBundleReady(w, r) {
			return
		}
		h.serveIndex(w, r)
	case strings.HasPrefix(p, "/web/assets/"):
		if !h.checkStaticRequest(w, r, true) {
			return
		}
		name := strings.TrimPrefix(p, "/web/assets/")
		mimeType, ok := allowedAssetMIME(name)
		if !ok {
			setWebStaticNoCacheHeaders(w)
			writeWebStaticText(w, r, http.StatusNotFound, "请求的静态资源不存在或不在允许分发范围内。")
			return
		}
		if !h.checkBundleReady(w, r) {
			return
		}
		h.serveAsset(w, r, name, mimeType)
	default:
		// 显式拒绝任何非生产静态路由（含 /web/src/*、/web/package.json、/web/index.html、/web/api/* 等），
		// 绝不做 SPA 兜底回退，也不暴露源码或吞掉未注册 API 子路径。
		if !h.checkStaticRequest(w, r, false) {
			return
		}
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusNotFound, "请求的网页资源不存在。")
	}
}

// checkStaticRequest 强制核对方法、精确回环 Host、无查询参数、无 Authorization、同源 Origin、
// Fetch Metadata、可选 Referer 与可选客户端视图修订号；在静态资源缺失或协议不匹配前先行执行，绝不放宽来源限制。
func (h *webStaticHandler) checkStaticRequest(w http.ResponseWriter, r *http.Request, isAsset bool) bool {
	setWebStaticSecurityHeaders(w, webRestrictedCSP)

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodHead)
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusMethodNotAllowed, "静态网页入口仅接受 GET 与 HEAD。")
		return false
	}
	if r.Host != h.endpoint.host {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusForbidden, "Host 必须精确匹配本机回环监听地址。")
		return false
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusBadRequest, "网页静态入口不接受 URL 查询参数，请勿在 URL 中携带凭据。")
		return false
	}
	if len(r.Header.Values("Authorization")) != 0 {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusForbidden, "网页静态入口不接受 Authorization 凭据头。")
		return false
	}
	// crossNav 判定用户主动点击其他站点链接直达 /web/ 的唯一特例：仅 GET、精确路径 /web/、无 Origin，
	// 且 Fetch Metadata 各恰好一个：Mode=navigate、Dest=document、User=?1、Site=cross-site 或 same-site。
	// 仅此特例允许随导航携带外部合法 Referer；其余跨源、资源、API 与框架限制一律不放宽。
	singleFetchMeta := func(name, value string) bool {
		vs := r.Header.Values(name)
		return len(vs) == 1 && vs[0] == value
	}
	crossNav := !isAsset && r.Method == http.MethodGet && r.URL.Path == "/web/" &&
		len(r.Header.Values("Origin")) == 0 && singleFetchMeta("Sec-Fetch-Mode", "navigate") &&
		singleFetchMeta("Sec-Fetch-Dest", "document") && singleFetchMeta("Sec-Fetch-User", "?1") &&
		(singleFetchMeta("Sec-Fetch-Site", "cross-site") || singleFetchMeta("Sec-Fetch-Site", "same-site"))

	origins := r.Header.Values("Origin")
	if len(origins) > 1 || (len(origins) == 1 && origins[0] != h.endpoint.origin) {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusForbidden, "跨源 Origin 请求已被拒绝。")
		return false
	}
	sfs := r.Header.Values("Sec-Fetch-Site")
	if len(sfs) > 1 {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusForbidden, "请求包含重复的 Sec-Fetch-Site 头。")
		return false
	}
	if len(sfs) == 1 {
		if isAsset {
			if sfs[0] != "same-origin" {
				setWebStaticNoCacheHeaders(w)
				writeWebStaticText(w, r, http.StatusForbidden, "静态资源仅允许同源页面加载。")
				return false
			}
		} else if !crossNav {
			// crossNav 特例已保证唯一的 Sec-Fetch-Site 为 cross-site 或 same-site。
			if sfs[0] != "same-origin" && sfs[0] != "none" {
				setWebStaticNoCacheHeaders(w)
				writeWebStaticText(w, r, http.StatusForbidden, "跨站导航或跨源加载已被拒绝。")
				return false
			}
		}
	}
	refs := r.Header.Values("Referer")
	if len(refs) > 0 {
		if len(refs) > 1 {
			setWebStaticNoCacheHeaders(w)
			writeWebStaticText(w, r, http.StatusForbidden, "请求包含重复的 Referer 头。")
			return false
		}
		refURL, err := url.Parse(refs[0])
		if crossNav {
			// 直达特例：仅接受因此携带的外部合法 Referer（http/https 绝对地址、含主机、无用户信息）。
			if err != nil || (refURL.Scheme != "http" && refURL.Scheme != "https") || refURL.Host == "" || refURL.User != nil {
				setWebStaticNoCacheHeaders(w)
				writeWebStaticText(w, r, http.StatusForbidden, "直达导航携带的 Referer 不是合法的外部地址。")
				return false
			}
		} else if err != nil || refURL.Scheme != "http" || refURL.Host != h.endpoint.host || refURL.User != nil {
			setWebStaticNoCacheHeaders(w)
			writeWebStaticText(w, r, http.StatusForbidden, "Referer 与本机回环监听地址不匹配。")
			return false
		}
	}
	if revs := r.Header.Values(uiprotocol.UIRevisionHeader); len(revs) > 0 {
		if len(revs) != 1 || (revs[0] != "" && revs[0] != uiprotocol.UIRevisionCurrent) {
			setWebStaticNoCacheHeaders(w)
			writeWebStaticText(w, r, http.StatusUpgradeRequired, "请求的协议视图修订号与当前后台不兼容，请重启并匹配同一版本。")
			return false
		}
	}
	return true
}

func (h *webStaticHandler) checkBundleReady(w http.ResponseWriter, r *http.Request) bool {
	if !h.protocolMatched {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusUpgradeRequired,
			"网页静态资源协议版本与当前后台不兼容（静态资源协议 v"+h.bundleAPIVer+"/rev "+h.bundleUIRev+
				"，当前后台协议 v"+uiprotocol.APIVersion+"/rev "+uiprotocol.UIRevisionCurrent+
				"），请重启并匹配同一版本的 teda 与 teda-backend。")
		return false
	}
	if h.fsys == nil {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusServiceUnavailable,
			"当前构建未包含 WebUI 静态资源。请在 web 目录执行 npm ci && npm run build 后，使用 -tags webui 重新构建 teda-backend。")
		return false
	}
	return true
}

func (h *webStaticHandler) serveIndex(w http.ResponseWriter, r *http.Request) {
	data, ok := readBoundedStaticFile(h.fsys, "index.html", webStaticMaxIndexBytes)
	if !ok || len(data) == 0 {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusServiceUnavailable,
			"当前构建的 WebUI 静态入口 index.html 不可用，请重新构建前端与 teda-backend。")
		return
	}
	// 拒绝意外打包进来的 Vite 开发模式源码入口，避免暴露源码路径。
	if bytes.Contains(data, []byte("/src/main.tsx")) || bytes.Contains(data, []byte("/@vite/client")) {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusServiceUnavailable,
			"静态入口不是生产构建产物，已拒绝分发。")
		return
	}
	setWebStaticSecurityHeaders(w, webDocumentCSP)
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(self), geolocation=(), payment=(), usb=()")
	setWebStaticNoCacheHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (h *webStaticHandler) serveAsset(w http.ResponseWriter, r *http.Request, name, mimeType string) {
	data, ok := readBoundedStaticFile(h.fsys, "assets/"+name, webStaticMaxAssetBytes)
	if !ok {
		setWebStaticNoCacheHeaders(w)
		writeWebStaticText(w, r, http.StatusNotFound, "请求的静态资源不存在。")
		return
	}
	setWebStaticSecurityHeaders(w, webRestrictedCSP)
	if isHashedAssetFilename(name) {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "private, no-cache")
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func readBoundedStaticFile(fsys fs.FS, name string, maxBytes int64) ([]byte, bool) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		return nil, false
	}
	if info.Size() > maxBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

func allowedAssetMIME(name string) (string, bool) {
	if name == "" || len(name) > 255 || name[0] == '.' {
		return "", false
	}
	if strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		return "", false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_') {
			return "", false
		}
	}
	ext := strings.ToLower(path.Ext(name))
	mimeType, ok := webStaticAssetMIMEs[ext]
	return mimeType, ok
}

// isHashedAssetFilename 识别 Vite 生产构建带内容哈希的文件名（如 index-B-7qOuTA.js、index-ABCD_12-.css）。
func isHashedAssetFilename(name string) bool {
	if name == "" || len(name) > 255 || name[0] == '.' {
		return false
	}
	if strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_') {
			return false
		}
	}
	ext := path.Ext(name)
	if len(ext) < 2 {
		return false
	}
	base := strings.TrimSuffix(name, ext)
	// Vite/Rollup 默认生成 8 位 base64url 散列（可能包含 '-' 与 '_'）。
	if len(base) >= 10 && base[len(base)-9] == '-' && isValidAssetHashPrefix(base[:len(base)-9]) && isValidAssetHash(base[len(base)-8:], true) {
		return true
	}
	// 兼容超过 8 位的无连字符散列（如自定义长度 hex/base64url）。
	idx := strings.LastIndexByte(base, '-')
	if idx <= 0 {
		return false
	}
	hash := base[idx+1:]
	return len(hash) >= 8 && isValidAssetHashPrefix(base[:idx]) && isValidAssetHash(hash, false)
}

func isValidAssetHashPrefix(prefix string) bool {
	if prefix == "" || prefix[0] == '-' || prefix[len(prefix)-1] == '-' {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return true
		}
	}
	return false
}

func isValidAssetHash(hash string, allowDash bool) bool {
	hasAlnum := false
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			hasAlnum = true
		case c == '_' || (allowDash && c == '-'):
		default:
			return false
		}
	}
	return hasAlnum
}

func setWebStaticSecurityHeaders(w http.ResponseWriter, csp string) {
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
	w.Header().Set("Vary", "Origin")
	w.Header().Set(WebAPIVersionHeader, uiprotocol.APIVersion)
	w.Header().Set(WebUIRevisionHeader, uiprotocol.UIRevisionCurrent)
}

func setWebStaticNoCacheHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

func writeWebStaticText(w http.ResponseWriter, r *http.Request, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, msg)
	}
}
