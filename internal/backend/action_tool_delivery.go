package backend

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"teda/internal/interaction"
	"teda/internal/interaction/browser"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

// CodingDeliveryPreviewResolveRequest 描述服务端为编程交付解析独立副本商品卡预览的受信入参。
// 全部字段由服务端从真实 goalbook 交付与任务运行状态派生，不接受前端直接注入路径或任意 URL。
type CodingDeliveryPreviewResolveRequest struct {
	GoalID          string
	WorkspaceID     string
	DeliveryID      string
	DeliveryVersion int
	TaskID          string
	RunID           string
	PatchDigest     string
	PreviewPath     string
}

// CodingDeliveryPreviewTarget 是预览提供器返回并受服务端校验的商品卡预览绑定结果。
type CodingDeliveryPreviewTarget struct {
	GoalID          string
	WorkspaceID     string
	WorkspaceRef    string
	DeliveryID      string
	DeliveryVersion int
	TaskID          string
	RunID           string
	CandidateID     string
	ApplyID         string
	PatchDigest     string
	VerifierDigest  string
	CopyDigest      string
	PreviewPath     string
	PreviewDigest   string
	PreviewURL      string
	SiteOrigin      string
}

// CodingDeliveryPreviewProvider 定义编程交付独立副本商品卡预览的精确扩展接口。
//
// 实施点说明：
//   - 默认实现（built-in isolatedCopyPreviewServer）：复用 Service.OpenCodingDeliveryPreviewFS，
//     在独立本机回环只读 HTTP 端口上直接提供独立副本中的商品卡 HTML/静态资源，每次请求与执行前均重验
//     原交付未撤回、独立副本文件 SHA-256 未被篡改且冻结补丁摘要匹配，绝不修改原工程、绝不在宿主执行不可信代码。
//   - 后续接入点：若后续工程需要通过隔离容器编译或 SSR 生成商品卡预览，可实现本接口并通过
//     Service.SetCodingDeliveryPreviewProvider 注册到后台实例；ResolvePreview 与 VerifyPreview
//     仍必须绑定真实独立副本的 PatchDigest、VerifierDigest 与 PreviewDigest，禁止放行任意未绑定 URL。
type CodingDeliveryPreviewProvider interface {
	ResolvePreview(ctx context.Context, req CodingDeliveryPreviewResolveRequest) (CodingDeliveryPreviewTarget, error)
	VerifyPreview(ctx context.Context, expected CodingDeliveryPreviewTarget) error
}

type codingPreviewSlot struct {
	token  string
	fsReq  CodingDeliveryPreviewFSRequest
	target CodingDeliveryPreviewTarget
}

type codingPreviewRuntime struct {
	mu             sync.Mutex
	customProvider CodingDeliveryPreviewProvider
	server         *isolatedCopyPreviewServer
}

var (
	codingPreviewRuntimesMu sync.Mutex
	codingPreviewRuntimes   = map[string]*codingPreviewRuntime{}
)

func (s *Service) codingPreviewRuntime() *codingPreviewRuntime {
	if s == nil {
		return nil
	}
	codingPreviewRuntimesMu.Lock()
	defer codingPreviewRuntimesMu.Unlock()
	if rt, ok := codingPreviewRuntimes[s.instanceID]; ok {
		return rt
	}
	rt := &codingPreviewRuntime{}
	codingPreviewRuntimes[s.instanceID] = rt
	return rt
}

func (s *Service) closeCodingPreviewRuntime() {
	if s == nil {
		return
	}
	codingPreviewRuntimesMu.Lock()
	rt := codingPreviewRuntimes[s.instanceID]
	delete(codingPreviewRuntimes, s.instanceID)
	codingPreviewRuntimesMu.Unlock()
	if rt == nil {
		return
	}
	rt.mu.Lock()
	srv := rt.server
	rt.server = nil
	rt.mu.Unlock()
	if srv != nil {
		srv.close()
	}
}

// SetCodingDeliveryPreviewProvider 为当前后台实例注册自定义的编程交付商品卡预览提供器。
// 传 nil 时恢复为默认内置的独立副本只读预览服务。
func (s *Service) SetCodingDeliveryPreviewProvider(provider CodingDeliveryPreviewProvider) {
	if s == nil {
		return
	}
	rt := s.codingPreviewRuntime()
	rt.mu.Lock()
	rt.customProvider = provider
	rt.mu.Unlock()
}

// CodingDeliveryPreviewOrigin 返回当前后台实例内置独立副本商品卡预览服务监听的回环站点来源（若尚未启动则返回空）。
func (s *Service) CodingDeliveryPreviewOrigin() string {
	if s == nil {
		return ""
	}
	rt := s.codingPreviewRuntime()
	rt.mu.Lock()
	srv := rt.server
	rt.mu.Unlock()
	if srv == nil {
		return ""
	}
	return srv.origin()
}

func (s *Service) isTrustedCodingPreviewOrigin(origin string) bool {
	if s == nil || strings.TrimSpace(origin) == "" {
		return false
	}
	rt := s.codingPreviewRuntime()
	rt.mu.Lock()
	srv := rt.server
	rt.mu.Unlock()
	if srv == nil {
		return false
	}
	return srv.origin() == origin
}

func (s *Service) codingPreviewProvider() (CodingDeliveryPreviewProvider, error) {
	if s == nil || s.isClosed() {
		return nil, interaction.ErrClosed
	}
	rt := s.codingPreviewRuntime()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.customProvider != nil {
		return rt.customProvider, nil
	}
	if rt.server == nil {
		srv, err := startIsolatedCopyPreviewServer(s)
		if err != nil {
			return nil, err
		}
		rt.server = srv
	}
	return rt.server, nil
}

type isolatedCopyPreviewServer struct {
	svc    *Service
	ln     net.Listener
	httpSv *http.Server
	base   string

	mu       sync.RWMutex
	closed   bool
	byToken  map[string]codingPreviewSlot
	byKey    map[string]string
	tokenSeq uint64
}

func startIsolatedCopyPreviewServer(svc *Service) (*isolatedCopyPreviewServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("启动独立副本预览监听失败: %w", err)
	}
	origin := "http://" + ln.Addr().String()
	p := &isolatedCopyPreviewServer{
		svc:     svc,
		ln:      ln,
		base:    origin,
		byToken: map[string]codingPreviewSlot{},
		byKey:   map[string]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/preview/", p.handlePreview)
	p.httpSv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = p.httpSv.Serve(ln)
	}()
	return p, nil
}

func (p *isolatedCopyPreviewServer) origin() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return ""
	}
	return p.base
}

func (p *isolatedCopyPreviewServer) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.byToken = map[string]codingPreviewSlot{}
	p.byKey = map[string]string{}
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.httpSv.Shutdown(ctx)
	_ = p.ln.Close()
}

func (p *isolatedCopyPreviewServer) resolveRuntimeRunID(ctx context.Context, taskID, deliveryRunID, patchDigest string) (string, error) {
	if p.svc == nil || p.svc.tasks == nil || p.svc.tasks.cfg.Runtime == nil {
		return "", fmt.Errorf("%w: 后台未启用任务运行时", interaction.ErrDeliveryInvalid)
	}
	// 若 deliveryRunID 本身已经是 taskruntime 运行编号（如 r-...），直接透传；
	// 若为 goalbook 映射编号（run-coding-...），从 taskruntime.Get 精确还原对应运行的真实 RunID。
	if taskRunIDPattern.MatchString(deliveryRunID) && !strings.HasPrefix(deliveryRunID, "run-coding-") {
		return deliveryRunID, nil
	}
	view, err := p.svc.tasks.cfg.Runtime.Get(ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("%w: 无法读取编程任务 %s 的运行状态: %v", interaction.ErrDeliveryInvalid, taskID, err)
	}
	if view.LastRun == nil || strings.TrimSpace(string(view.LastRun.Run)) == "" {
		return "", fmt.Errorf("%w: 编程任务 %s 缺少已完成的运行记录", interaction.ErrDeliveryInvalid, taskID)
	}
	if strings.HasPrefix(deliveryRunID, "run-coding-") && codingGoalRunID(view) != deliveryRunID {
		return "", fmt.Errorf("%w: 编程交付运行标识 %s 与当前最新运行不匹配", interaction.ErrDeliveryStale, deliveryRunID)
	}
	if patchDigest != "" && view.Candidate != nil && strings.TrimSpace(view.Candidate.PatchDigest) != patchDigest {
		return "", fmt.Errorf("%w: 编程交付补丁摘要与当前任务冻结候选不一致", interaction.ErrDeliveryStale)
	}
	return string(view.LastRun.Run), nil
}

func (p *isolatedCopyPreviewServer) ResolvePreview(ctx context.Context, req CodingDeliveryPreviewResolveRequest) (CodingDeliveryPreviewTarget, error) {
	p.mu.RLock()
	closed := p.closed
	base := p.base
	p.mu.RUnlock()
	if closed || p.svc == nil || p.svc.isClosed() {
		return CodingDeliveryPreviewTarget{}, interaction.ErrClosed
	}

	runtimeRunID, err := p.resolveRuntimeRunID(ctx, strings.TrimSpace(req.TaskID), strings.TrimSpace(req.RunID), strings.TrimSpace(req.PatchDigest))
	if err != nil {
		return CodingDeliveryPreviewTarget{}, err
	}

	fsReq := CodingDeliveryPreviewFSRequest{
		ExpectedBackendInstanceID: p.svc.instanceID,
		TaskID:                    strings.TrimSpace(req.TaskID),
		ExpectedRun:               runtimeRunID,
		ExpectedPatchDigest:       strings.TrimSpace(req.PatchDigest),
		ExpectedGoalID:            strings.TrimSpace(req.GoalID),
	}
	pfs, prob := p.svc.OpenCodingDeliveryPreviewFS(ctx, fsReq)
	if prob != nil {
		return CodingDeliveryPreviewTarget{}, mapCodingPreviewProblem(prob)
	}
	entryPath, previewDigest, err := resolveAndHashPreviewEntry(pfs, req.PreviewPath)
	if err != nil {
		return CodingDeliveryPreviewTarget{}, err
	}
	binding := pfs.Binding()
	fsReq.ExpectedCandidateID = string(binding.CandidateID)
	fsReq.ExpectedPatchDigest = binding.PatchDigest
	fsReq.ExpectedVerifierDigest = binding.VerifierDigest
	fsReq.ApplyID = binding.ApplyID

	copyDigest := strings.TrimSpace(binding.AppliedDigest)
	if copyDigest == "" {
		copyDigest = strings.TrimSpace(binding.TreeDigest)
	}
	slotKey := strings.Join([]string{
		req.GoalID,
		req.DeliveryID,
		fmt.Sprintf("%d", req.DeliveryVersion),
		binding.PatchDigest,
		copyDigest,
		entryPath,
	}, "|")

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return CodingDeliveryPreviewTarget{}, interaction.ErrClosed
	}
	tok, ok := p.byKey[slotKey]
	if !ok {
		var rnd [8]byte
		_, _ = rand.Read(rnd[:])
		p.tokenSeq++
		tok = fmt.Sprintf("pv%x%d", rnd[:], p.tokenSeq)
		p.byKey[slotKey] = tok
	}

	cleanEntry := strings.TrimPrefix(path.Clean("/"+entryPath), "/")
	previewURL := base + "/preview/" + tok + "/" + cleanEntry
	target := CodingDeliveryPreviewTarget{
		GoalID:          req.GoalID,
		WorkspaceID:     req.WorkspaceID,
		DeliveryID:      req.DeliveryID,
		DeliveryVersion: req.DeliveryVersion,
		TaskID:          string(binding.TaskID),
		RunID:           string(binding.Run),
		CandidateID:     string(binding.CandidateID),
		ApplyID:         binding.ApplyID,
		PatchDigest:     binding.PatchDigest,
		VerifierDigest:  binding.VerifierDigest,
		CopyDigest:      copyDigest,
		PreviewPath:     cleanEntry,
		PreviewDigest:   previewDigest,
		PreviewURL:      previewURL,
		SiteOrigin:      base,
	}
	p.byToken[tok] = codingPreviewSlot{
		token:  tok,
		fsReq:  fsReq,
		target: target,
	}
	return target, nil
}

func (p *isolatedCopyPreviewServer) VerifyPreview(ctx context.Context, expected CodingDeliveryPreviewTarget) error {
	p.mu.RLock()
	closed := p.closed
	base := p.base
	p.mu.RUnlock()
	if closed || p.svc == nil || p.svc.isClosed() {
		return interaction.ErrClosed
	}

	u, err := url.Parse(strings.TrimSpace(expected.PreviewURL))
	if err != nil {
		return fmt.Errorf("%w: 预览地址格式非法", interaction.ErrDeliveryTampered)
	}
	origin, _, err := browser.NormalizeOrigin(expected.PreviewURL)
	if err != nil || origin != base {
		return fmt.Errorf("%w: 预览地址不属于当前后台实例的独立副本预览服务", interaction.ErrDeliveryTampered)
	}
	tok, relPath, ok := parsePreviewTokenPath(u.Path)
	if !ok {
		return fmt.Errorf("%w: 预览地址缺少有效受控预览令牌", interaction.ErrDeliveryTampered)
	}

	p.mu.RLock()
	slot, exists := p.byToken[tok]
	p.mu.RUnlock()
	if !exists {
		return fmt.Errorf("%w: 预览会话已失效或后台已重启，请重新生成预览提案", interaction.ErrDeliveryStale)
	}
	if slot.target.GoalID != expected.GoalID ||
		slot.target.DeliveryID != expected.DeliveryID ||
		slot.target.DeliveryVersion != expected.DeliveryVersion ||
		slot.target.PatchDigest != expected.PatchDigest ||
		slot.target.PreviewPath != relPath {
		return fmt.Errorf("%w: 预览槽位与交付绑定不一致", interaction.ErrDeliveryTampered)
	}

	pfs, prob := p.svc.OpenCodingDeliveryPreviewFS(ctx, slot.fsReq)
	if prob != nil {
		return mapCodingPreviewProblem(prob)
	}
	binding := pfs.Binding()
	if binding.PatchDigest != expected.PatchDigest {
		return fmt.Errorf("%w: 冻结补丁摘要已漂移", interaction.ErrDeliveryTampered)
	}
	if expected.VerifierDigest != "" && binding.VerifierDigest != expected.VerifierDigest {
		return fmt.Errorf("%w: 验收器摘要已漂移", interaction.ErrDeliveryTampered)
	}
	_, curDigest, err := resolveAndHashPreviewEntry(pfs, relPath)
	if err != nil {
		return fmt.Errorf("%w: 独立副本预览校验失败: %v", interaction.ErrDeliveryTampered, err)
	}
	if curDigest != expected.PreviewDigest {
		return fmt.Errorf("%w: 独立副本预览内容已被篡改", interaction.ErrDeliveryTampered)
	}
	return nil
}

func (p *isolatedCopyPreviewServer) handlePreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tok, relPath, ok := parsePreviewTokenPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	p.mu.RLock()
	slot, exists := p.byToken[tok]
	p.mu.RUnlock()
	if !exists {
		http.Error(w, "preview expired or unknown", http.StatusGone)
		return
	}
	if !isPreviewRefererSameToken(r.Header.Get("Referer"), tok) {
		http.Error(w, "cross-preview access forbidden", http.StatusForbidden)
		return
	}
	if !isPreviewSubresourceAllowed(slot.target.PreviewPath, relPath) {
		http.Error(w, "preview subresource out of directory scope", http.StatusForbidden)
		return
	}

	pfs, prob := p.svc.OpenCodingDeliveryPreviewFS(r.Context(), slot.fsReq)
	if prob != nil {
		http.Error(w, "preview unavailable or withdrawn", http.StatusConflict)
		return
	}
	binding := pfs.Binding()
	if binding.PatchDigest != slot.target.PatchDigest {
		http.Error(w, "patch digest mismatch", http.StatusConflict)
		return
	}
	// 入口文件始终重验完整 PreviewDigest；同独立副本同目录内的只读静态资源（CSS/SVG/JSON 等）同样走 PreviewFS SHA-256 核验。
	if relPath == slot.target.PreviewPath {
		_, curDigest, err := resolveAndHashPreviewEntry(pfs, relPath)
		if err != nil || curDigest != slot.target.PreviewDigest {
			http.Error(w, "preview content tampered", http.StatusConflict)
			return
		}
	}
	data, err := pfs.ReadFile(relPath)
	if err != nil {
		http.Error(w, "preview file unavailable or tampered", http.StatusConflict)
		return
	}
	ct := previewContentType(relPath)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", buildPreviewCSP(relPath, data))
	w.Header().Set("X-Teda-Delivery-ID", slot.target.DeliveryID)
	w.Header().Set("X-Teda-Delivery-Version", fmt.Sprintf("%d", slot.target.DeliveryVersion))
	w.Header().Set("X-Teda-Patch-Digest", slot.target.PatchDigest)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

var previewInlineScriptRE = regexp.MustCompile(`(?is)<script(\s[^>]*)?>(.*?)</script>`)
var previewScriptSrcAttrRE = regexp.MustCompile(`(?i)\bsrc\s*=`)

func isPreviewRefererSameToken(referer string, wantToken string) bool {
	ref := strings.TrimSpace(referer)
	if ref == "" {
		return true
	}
	u, err := url.Parse(ref)
	if err != nil {
		return false
	}
	if !strings.HasPrefix(u.Path, "/preview/") {
		return true
	}
	refTok, _, ok := parsePreviewTokenPath(u.Path)
	return ok && refTok == wantToken
}

func isPreviewSubresourceAllowed(entryPath, relPath string) bool {
	if relPath == entryPath {
		return true
	}
	entryDir := path.Dir(entryPath)
	if entryDir == "." || entryDir == "" {
		return !strings.Contains(relPath, "..")
	}
	return strings.HasPrefix(relPath, entryDir+"/")
}

func buildPreviewCSP(relPath string, data []byte) string {
	scriptSrc := "'self'"
	if isPreviewHTMLPath(relPath) && len(data) > 0 {
		matches := previewInlineScriptRE.FindAllSubmatch(data, -1)
		seen := make(map[string]struct{}, len(matches))
		hashes := make([]string, 0, len(matches))
		for _, m := range matches {
			if len(m) < 3 {
				continue
			}
			attrs := m[1]
			body := m[2]
			if len(attrs) > 0 && previewScriptSrcAttrRE.Match(attrs) {
				continue
			}
			sum := sha256.Sum256(body)
			h := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
			if _, ok := seen[h]; !ok {
				seen[h] = struct{}{}
				hashes = append(hashes, h)
			}
		}
		if len(hashes) > 0 {
			scriptSrc += " " + strings.Join(hashes, " ")
		}
	}
	return "default-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src " + scriptSrc + "; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
}

func parsePreviewTokenPath(urlPath string) (token string, relPath string, ok bool) {
	trimmed := strings.TrimPrefix(urlPath, "/preview/")
	if trimmed == urlPath || trimmed == "" {
		return "", "", false
	}
	slash := strings.IndexByte(trimmed, '/')
	if slash <= 0 || slash >= len(trimmed)-1 {
		return "", "", false
	}
	token = trimmed[:slash]
	rawRel := trimmed[slash+1:]
	if strings.Contains(rawRel, "..") || strings.Contains(rawRel, "\\") || strings.HasPrefix(rawRel, "/") {
		return "", "", false
	}
	clean := strings.TrimPrefix(path.Clean("/"+rawRel), "/")
	if clean == "" || clean == "." {
		return "", "", false
	}
	return token, clean, true
}

func resolveAndHashPreviewEntry(pfs *verification.PreviewFS, requestedPath string) (string, string, error) {
	if pfs == nil {
		return "", "", fmt.Errorf("%w: 缺少独立副本预览句柄", interaction.ErrDeliveryInvalid)
	}
	entries := pfs.Entries()
	byPath := make(map[string]verification.PreviewFileEntry, len(entries))
	for _, ent := range entries {
		byPath[ent.RelPath] = ent
	}

	req := strings.TrimSpace(requestedPath)
	var chosen string
	if req != "" {
		if strings.Contains(req, "://") || strings.HasPrefix(req, "/") || strings.Contains(req, "\\") || strings.Contains(req, "..") {
			return "", "", fmt.Errorf("%w: preview_path 必须为独立副本内的相对文件路径", interaction.ErrInvalidInput)
		}
		clean := strings.TrimPrefix(path.Clean("/"+req), "/")
		ent, ok := byPath[clean]
		if !ok {
			return "", "", fmt.Errorf("%w: 独立副本中不存在指定预览文件 %q", interaction.ErrDeliveryInvalid, clean)
		}
		if ent.Binary || !isPreviewHTMLPath(clean) {
			return "", "", fmt.Errorf("%w: 预览入口仅允许独立副本中的 HTML 文件", interaction.ErrDeliveryInvalid)
		}
		chosen = clean
	} else {
		preferred := []string{
			"product-card.html",
			"preview/product-card.html",
			"card.html",
			"preview/card.html",
			"preview.html",
			"index.html",
			"public/index.html",
			"dist/index.html",
		}
		for _, cand := range preferred {
			if ent, ok := byPath[cand]; ok && !ent.Binary {
				chosen = cand
				break
			}
		}
		if chosen == "" {
			var htmlFiles []string
			for _, ent := range entries {
				if !ent.Binary && isPreviewHTMLPath(ent.RelPath) {
					htmlFiles = append(htmlFiles, ent.RelPath)
				}
			}
			if len(htmlFiles) == 1 {
				chosen = htmlFiles[0]
			} else if len(htmlFiles) > 1 {
				chosen = htmlFiles[0]
			}
		}
		if chosen == "" {
			return "", "", fmt.Errorf("%w: 独立副本中未找到可只读预览的 HTML 文件（如需构建渲染请注册 CodingDeliveryPreviewProvider）", interaction.ErrDeliveryInvalid)
		}
	}

	data, err := pfs.ReadFile(chosen)
	if err != nil {
		return "", "", fmt.Errorf("%w: 读取独立副本预览文件失败或文件已被篡改: %v", interaction.ErrDeliveryTampered, err)
	}
	binding := pfs.Binding()
	copyDigest := strings.TrimSpace(binding.AppliedDigest)
	if copyDigest == "" {
		copyDigest = strings.TrimSpace(binding.TreeDigest)
	}
	sum := sha256.New()
	_, _ = sum.Write([]byte("teda-coding-preview-v1\x00"))
	_, _ = sum.Write([]byte(binding.PatchDigest + "\x00" + binding.VerifierDigest + "\x00" + copyDigest + "\x00" + chosen + "\x00"))
	_, _ = sum.Write(data)
	return chosen, hex.EncodeToString(sum.Sum(nil)), nil
}

func isPreviewHTMLPath(relPath string) bool {
	ext := strings.ToLower(filepath.Ext(relPath))
	return ext == ".html" || ext == ".htm"
}

func previewContentType(relPath string) string {
	ext := strings.ToLower(filepath.Ext(relPath))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	default:
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt
		}
		return "text/plain; charset=utf-8"
	}
}

func mapCodingPreviewProblem(prob *uiprotocol.Problem) error {
	if prob == nil {
		return nil
	}
	switch prob.Code {
	case uiprotocol.CodeRevisionMismatch, uiprotocol.CodePlanStale:
		return fmt.Errorf("%w: %s", interaction.ErrDeliveryStale, prob.Message)
	case uiprotocol.CodeEvidenceUnavailable:
		return fmt.Errorf("%w: %s", interaction.ErrDeliveryTampered, prob.Message)
	case uiprotocol.CodeInvalidState:
		if strings.Contains(prob.Message, "撤回") || strings.Contains(prob.Message, "替代") {
			return fmt.Errorf("%w: %s", interaction.ErrDeliveryWithdrawn, prob.Message)
		}
		return fmt.Errorf("%w: %s", interaction.ErrDeliveryTampered, prob.Message)
	case uiprotocol.CodeAccessDenied:
		return fmt.Errorf("%w: %s", interaction.ErrForbidden, prob.Message)
	default:
		return fmt.Errorf("%w: %s", interaction.ErrDeliveryInvalid, prob.Message)
	}
}

// ListDeliveryVerifications 为 MCP 或套件工具调用方提供按目标隔离的只读交付外部验证结果视图，
// 不覆盖套件历史、不触发驱动执行、不增加套件调用次数。
func (h *ActionToolHost) ListDeliveryVerifications(
	ctx context.Context,
	caller ActionToolCaller,
	goalID string,
	deliveryID string,
	deliveryVersion int,
) ([]uiprotocol.InteractionDeliveryVerification, error) {
	if h == nil || h.svc == nil {
		return nil, interaction.ErrClosed
	}
	goal, err := h.svc.verifyGoalExists(goalID)
	if err != nil {
		return nil, err
	}
	eng, err := h.svc.ensureInteractionEngine()
	if err != nil {
		return nil, err
	}
	c := h.svc.toolInteractionCaller(caller)
	return h.svc.loadDeliveryVerificationsForGoal(ctx, eng, c, goal, strings.TrimSpace(deliveryID), deliveryVersion)
}
