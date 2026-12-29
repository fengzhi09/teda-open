package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/decision"
	"teda/internal/l4route"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	webProjectsPath = "/web/projects/"
	webAssetsPath   = "/web/assets/"
)

var errUnauthenticatedProjectCookie = errors.New("invalid project cookie value")

type webProjectSpec struct {
	label string
	root  string
}

type webProjectInfo struct {
	ID             string                         `json:"id"`
	Label          string                         `json:"label"`
	InstanceID     string                         `json:"instance_id"`
	WorkspaceID    string                         `json:"workspace_id"`
	Folder         string                         `json:"folder,omitempty"`
	Revision       uint64                         `json:"revision,omitempty"`
	GoalID         string                         `json:"goal_id,omitempty"`
	RouteThreshold *int                           `json:"route_threshold,omitempty"`
	Location       *uiprotocol.WebProjectLocation `json:"location,omitempty"`
}

type webProjectListResponse struct {
	Projects          []webProjectInfo `json:"projects"`
	Creator           *webProjectInfo  `json:"creator,omitempty"`
	TrashController   *webProjectInfo  `json:"trash_controller,omitempty"`
	HasRealProjects   bool             `json:"has_real_projects"`
	RemovedExampleIDs []string         `json:"removed_example_ids"`
}

type webProjectBinding struct {
	info   webProjectInfo
	client *uiclient.ProjectWebClient
	origin string
	root   string
	close  func()
	gate   *sync.RWMutex
}

func (p webProjectBinding) path() string { return webProjectsPath + p.info.ID + "/" }

func (p webProjectBinding) cookieScope() []byte {
	return []byte(p.path() + strconv.FormatUint(p.info.Revision, 10))
}

type webProjectsHandler struct {
	mu                  sync.RWMutex
	host                string
	origin              string
	allowAnyHost        bool
	hadRealProjects     bool
	removedExampleIDs   []string
	info                []webProjectInfo
	projects            map[string]webProjectBinding
	seal                cipher.AEAD
	creator             *webProjectBinding
	creation            *webProjectWorkspaceRegistry
	mounted             *webMountedTrash
	location            *l4route.Location
	locationView        *uiprotocol.WebProjectLocation
	routeEngine         decision.Engine
	routeThreshold      *int
	routeConfirmations  map[string]webRouteConfirmation
	routeSessions       map[webRouteSessionKey]webRouteSession
	goalsStartSessions  map[projectGoalsStartSessionKey]*projectGoalsStartSession
	goalsStartMaterials map[*projectGoalsStartMaterial]struct{}
	freezeMu            sync.Mutex
	creationFreezes     map[string]*webProjectCreationFreeze
	planReceipts        map[string]*webPlanReceipt
	draftMu             sync.Mutex
	drafts              map[webProjectDraftKey]webProjectDraftEntry
	draftRevocations    map[webProjectDraftSessionKey]webProjectDraftRevocation
}

func runWebProjects(ctx context.Context, specs []webProjectSpec, projectsRoot string, out io.Writer, opts webRunOptions) error {
	paths := make([]backendlaunch.ManagedPaths, 0, len(specs))
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		p, err := backendlaunch.LocateManaged(spec.root)
		if err != nil {
			return fmt.Errorf("工程 %q 的目录无法使用：%w", spec.label, err)
		}
		if seen[p.WorkspaceID] {
			return fmt.Errorf("工程 %q 的目录已指定", spec.label)
		}
		seen[p.WorkspaceID] = true
		paths = append(paths, p)
	}

	address := strings.TrimSpace(opts.addr)
	if address == "" {
		address = defaultWebAddr
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("多工程工作台无法监听 %s：%w", address, err)
	}
	defer listener.Close()

	var sealKey [32]byte
	_, _ = rand.Read(sealKey[:])
	block, err := aes.NewCipher(sealKey[:])
	if err != nil {
		return err
	}
	seal, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	h := &webProjectsHandler{
		projects: make(map[string]webProjectBinding, len(specs)), info: make([]webProjectInfo, 0, len(specs)), seal: seal,
	}
	ctx, stop := context.WithCancel(ctx)
	defer func() {
		stop()
		h.closeProjects()
	}()
	switch {
	case projectsRoot != "":
		if err := h.openProjectRegistry(ctx, projectsRoot, opts); err != nil {
			return err
		}
	case len(specs) == 0:
		if err := h.openDefaultProjectRegistry(ctx, opts); err != nil {
			return err
		}
	default:
		h.hadRealProjects = true
		h.mounted = &webMountedTrash{
			projects: make(map[string]webMountedProject, len(specs)),
			commands: make(map[string]webTrashCommand),
		}
	}
	for index, spec := range specs {
		var randomID [16]byte
		_, _ = rand.Read(randomID[:])
		info := webProjectInfo{ID: "p-" + hex.EncodeToString(randomID[:]), Label: spec.label, Revision: 1}
		folder, err := os.OpenRoot(paths[index].Root)
		if err != nil {
			return fmt.Errorf("工程 %q 的目录无法核验", spec.label)
		}
		p, err := openWebProjectBinding(ctx, paths[index], info, opts)
		if err != nil {
			_ = folder.Close()
			return fmt.Errorf("工程 %q 无法接入：%w", spec.label, err)
		}
		project := webMountedProject{binding: p, folder: folder}
		if err := project.checkFolder(); err != nil {
			p.close()
			_ = folder.Close()
			return fmt.Errorf("工程 %q 的目录无法核验：%w", spec.label, err)
		}
		h.mounted.add(project)
		h.projects[info.ID] = p
		h.info = append(h.info, p.info)
	}

	h.host = listener.Addr().String()
	h.origin = "http://" + h.host
	h.allowAnyHost = webAllowAnyHost(address)
	displayHost := h.host
	if hostPart, portPart, splitErr := net.SplitHostPort(h.host); splitErr == nil {
		if ip := net.ParseIP(hostPart); ip != nil && ip.IsUnspecified() {
			displayHost = net.JoinHostPort("127.0.0.1", portPart)
		}
	}
	server := &http.Server{
		Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: backend.ReadTimeout,
		IdleTimeout: time.Minute, WriteTimeout: uiclient.DefaultTimeout + 5*time.Second, MaxHeaderBytes: 32 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	defer server.Close()
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	page := "http://" + displayHost + webProjectsPath
	fmt.Fprintln(out, page)
	if opts.OnReady != nil {
		opts.OnReady(uiclient.WebAccessInfo{URL: page, Static: uiclient.WebStaticStatus{URL: page, Available: true}}, "多工程本机服务", false)
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-done:
		return err
	}
}

func openWebProjectBinding(ctx context.Context, paths backendlaunch.ManagedPaths, info webProjectInfo, opts webRunOptions) (webProjectBinding, error) {
	conn, err := connectWebProject(ctx, paths.Root, opts)
	if err != nil {
		return webProjectBinding{}, err
	}
	instance, workspace := conn.caps.InstanceID, paths.WorkspaceID
	if conn.caps.Workspace == nil || conn.caps.Workspace.WorkspaceID != workspace || instance == "" || conn.client.InstanceID() != instance {
		conn.release()
		return webProjectBinding{}, errors.New("后台实例与工作空间绑定不匹配")
	}
	bound, err := conn.client.BindProjectWeb(workspace)
	if err != nil {
		conn.release()
		return webProjectBinding{}, err
	}
	close := func() {
		bound.CloseIdleProjectWebConnections()
		conn.release()
	}
	openCtx, cancel := context.WithTimeout(ctx, webOpenTimeout)
	defer cancel()
	static, err := bound.CheckWebStatic(openCtx)
	if err != nil || !static.Available {
		close()
		return webProjectBinding{}, errors.New("无法验证后台的生产网页入口")
	}
	info.InstanceID, info.WorkspaceID = instance, workspace
	return webProjectBinding{info: info, client: bound, origin: strings.TrimSuffix(static.URL, "/web/"), root: paths.Root, close: close, gate: &sync.RWMutex{}}, nil
}

func (h *webProjectsHandler) closeProjects() {
	h.routeEngine.Close()
	if h.location != nil {
		defer h.location.Close()
	}
	if h.creation != nil {
		h.creation.mu.Lock()
		defer h.creation.mu.Unlock()
		defer h.creation.close()
	}
	if h.creator != nil {
		h.creator.close()
	}
	if h.mounted != nil {
		h.mounted.mu.Lock()
		defer h.mounted.mu.Unlock()
		for _, project := range h.mounted.projects {
			project.binding.close()
			_ = project.folder.Close()
		}
		return
	}
	for _, p := range h.projects {
		p.close()
	}
}

func (h *webProjectsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if !h.validRequestHost(r.Host) || !h.sameOrigin(r) {
		writeProjectProblem(w, "", http.StatusForbidden, uiprotocol.CodeAccessDenied, "请求来源与多工程网页不匹配。")
		return
	}

	path := r.URL.Path
	const streamActionSuffix = "/web/api/stream"
	isStreamPath := false
	if strings.HasPrefix(path, webProjectsPath) && strings.HasSuffix(path, streamActionSuffix) {
		idPart := strings.TrimSuffix(strings.TrimPrefix(path, webProjectsPath), streamActionSuffix)
		isStreamPath = idPart != "" && !strings.Contains(idPart, "/")
	}
	if (!isStreamPath && r.RequestURI != r.URL.Path) || strings.ContainsAny(path, "\\%") || strings.Contains(path, "//") {
		writeProjectProblem(w, "", http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "网页路径无效。")
		return
	}
	switch {
	case path == webProjectsPath:
		h.serveStatic(w, r, "/web/")
	case path == webProjectsPath+"list":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeProjectProblem(w, "", http.StatusMethodNotAllowed, uiprotocol.CodeInvalidArgument, "工程列表只接受 GET。")
			return
		}
		h.issueRouteBrowser(w, r)
		h.mu.RLock()
		projects := append([]webProjectInfo{}, h.info...)
		hasRealProjects := h.hadRealProjects || len(projects) > 0
		removedExampleIDs := append([]string{}, h.removedExampleIDs...)
		var creator *webProjectInfo
		if h.creator != nil {
			info := h.creator.info
			info.Location = h.locationView
			threshold := h.effectiveRouteThreshold()
			info.RouteThreshold = &threshold
			creator = &info
		}
		h.mu.RUnlock()
		out := webProjectListResponse{
			Projects: projects, Creator: creator, HasRealProjects: hasRealProjects, RemovedExampleIDs: removedExampleIDs,
		}
		if h.mounted != nil {
			out.TrashController = &h.mounted.controller.info
		}
		writeProjectJSON(w, out)
	case strings.HasPrefix(path, webAssetsPath):
		asset := strings.TrimPrefix(path, webAssetsPath)
		if asset == "" || strings.Contains(asset, "/") {
			http.NotFound(w, r)
			return
		}
		h.serveStatic(w, r, path)
	default:
		id, action, ok := strings.Cut(strings.TrimPrefix(path, webProjectsPath), "/")
		if h.mounted != nil && id == h.mounted.controller.info.ID && ok && strings.HasPrefix(path, webProjectsPath) {
			switch action {
			case "web/session", "web/logout", "web/trash", "web/trash/apply":
				h.serveProject(w, r, h.mounted.controller, "/"+action, true)
			default:
				http.NotFound(w, r)
			}
			return
		}
		h.mu.RLock()
		project, found := h.projects[id]
		h.mu.RUnlock()
		creator := h.creator != nil && id == h.creator.info.ID
		if creator {
			project = *h.creator
		}
		if !found && !creator && inactiveProjectNavigation(r) {
			http.Redirect(w, r, webProjectsPath, http.StatusSeeOther)
			return
		}
		if !strings.HasPrefix(path, webProjectsPath) || !ok || (!found && !creator) {
			http.NotFound(w, r)
			return
		}
		if !creator && project.gate != nil {
			project.gate.RLock()
			defer project.gate.RUnlock()
			h.mu.RLock()
			current := h.projects[id].gate == project.gate
			h.mu.RUnlock()
			if !current {
				if inactiveProjectNavigation(r) {
					http.Redirect(w, r, webProjectsPath, http.StatusSeeOther)
					return
				}
				http.NotFound(w, r)
				return
			}
		}
		switch action {
		case "":
			h.serveStatic(w, r, "/web/")
		case "web/api/stream":
			if creator {
				http.NotFound(w, r)
				return
			}
			h.serveProjectStream(w, r, project)
		case "web/session", "web/api", "web/logout", "web/voice", "web/resource",
			"web/candidate/source", "web/candidate/apk", "web/candidate/web",
			"web/managed/preflight", "web/managed/prepare", "web/handoff":
			// 候选取件只属于已建立的工程：creator 入口不得借此取附件。
			if creator && (isProjectManagedEndpoint("/"+action) || projectCandidateDownloadKind("/"+action) != "") {
				http.NotFound(w, r)
				return
			}
			if project.info.Folder != "" {
				record := webProjectRecord{
					ID: project.info.ID, Folder: project.info.Folder, Label: project.info.Label,
				}
				if _, err := h.creation.projectFolder(record, false); err != nil {
					writeProjectUnavailable(w, project.info.InstanceID)
					return
				}
			}
			h.serveProject(w, r, project, "/"+action, creator)
		case "web/draft":
			// 宿主草稿单独判定：仅正常已绑定工程与受限 creator 草稿业务可用，不借道受管或附件入口。
			if project.info.Folder != "" {
				record := webProjectRecord{
					ID: project.info.ID, Folder: project.info.Folder, Label: project.info.Label,
				}
				if _, err := h.creation.projectFolder(record, false); err != nil {
					writeProjectUnavailable(w, project.info.InstanceID)
					return
				}
			}
			h.serveProject(w, r, project, "/web/draft", creator)
		case "web/create", "web/create/status", "web/create/resume", "web/route", "web/route-threshold", "web/trash", "web/trash/apply":
			if !creator {
				http.NotFound(w, r)
				return
			}
			h.serveProject(w, r, project, "/"+action, creator)
		default:
			http.NotFound(w, r)
		}
	}
}

func inactiveProjectNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	rest, ok := strings.CutPrefix(r.URL.Path, webProjectsPath+"p-")
	id, slash := strings.CutSuffix(rest, "/")
	return ok && slash && isWebProjectHex(id, 32)
}

func webAllowAnyHost(address string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

func (h *webProjectsHandler) validRequestHost(host string) bool {
	if !h.allowAnyHost {
		return host == h.host
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/@\\#?") {
		return false
	}
	u, err := url.Parse("http://" + host)
	if err != nil || u.Host != host || u.User != nil || u.Hostname() == "" {
		return false
	}
	_, port, err := net.SplitHostPort(h.host)
	if err != nil {
		return false
	}
	if u.Port() != port {
		return port == "80" && u.Port() == ""
	}
	return true
}

func (h *webProjectsHandler) sameOrigin(r *http.Request) bool {
	expectedOrigin, expectedHost := h.origin, h.host
	if r.Host != h.host {
		if !h.validRequestHost(r.Host) {
			return false
		}
		expectedHost = r.Host
		expectedOrigin = "http://" + r.Host
	}
	origins := r.Header.Values("Origin")
	fetchSites := r.Header.Values("Sec-Fetch-Site")
	referers := r.Header.Values("Referer")
	if len(r.Header.Values("Authorization")) != 0 || len(r.Header.Values("Proxy-Authorization")) != 0 ||
		len(origins) > 1 || (len(origins) == 1 && origins[0] != expectedOrigin) ||
		len(fetchSites) > 1 || len(referers) > 1 {
		return false
	}
	if len(fetchSites) == 1 && fetchSites[0] != "same-origin" {
		isNavigation := fetchSites[0] == "none" && (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			r.URL.Path != webProjectsPath+"list"
		if !isNavigation {
			return false
		}
	}
	if r.Method == http.MethodPost && len(origins) != 1 {
		return false
	}
	if len(referers) == 1 {
		ref, err := url.Parse(referers[0])
		return err == nil && ref.User == nil && ref.Scheme == "http" && ref.Host == expectedHost
	}
	return true
}

func (h *webProjectsHandler) serveProjectStream(w http.ResponseWriter, r *http.Request, p webProjectBinding) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeProjectProblem(w, p.info.InstanceID, http.StatusMethodNotAllowed, uiprotocol.CodeInvalidArgument, "流式订阅只接受 GET。")
		return
	}
	cookie, err := h.projectCookie(r, p)
	if err != nil {
		writeProjectProblem(w, p.info.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "工程网页会话 Cookie 无效。")
		return
	}
	if cookie == "" {
		writeProjectProblem(w, p.info.InstanceID, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "缺少此工程的网页会话。")
		return
	}
	upstreamURL := p.origin + "/web/api/stream"
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstreamURL, nil)
	if err != nil {
		writeProjectUnavailable(w, p.info.InstanceID)
		return
	}
	req.Header.Set("Origin", p.origin)
	req.Header.Set("Accept", "text/event-stream")
	req.AddCookie(&http.Cookie{Name: "teda_web_" + p.info.InstanceID, Value: cookie})
	resp, err := p.client.ProjectWebRequest(req)
	if err != nil {
		writeProjectUnavailable(w, p.info.InstanceID)
		return
	}
	defer resp.Body.Close()

	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	for _, key := range []string{
		"Content-Type", "Cache-Control", "Pragma", "X-Accel-Buffering", "X-Content-Type-Options", backend.WebAPIVersionHeader,
	} {
		if values := resp.Header.Values(key); len(values) != 0 {
			w.Header()[http.CanonicalHeaderKey(key)] = slices.Clone(values)
		}
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	}
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if flushErr := rc.Flush(); flushErr != nil {
				return
			}
		}
		if readErr != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		default:
		}
	}
}

func (h *webProjectsHandler) serveStatic(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeProjectProblem(w, "", http.StatusMethodNotAllowed, uiprotocol.CodeInvalidArgument, "静态网页只接受 GET 和 HEAD。")
		return
	}
	resp, err := h.loadProjectStatic(r, path)
	if err != nil {
		writeProjectUnavailable(w, "")
		return
	}
	defer resp.Body.Close()
	for _, key := range []string{
		"Cache-Control", "Pragma", "Content-Type", "Content-Length", "Content-Security-Policy",
		"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "Cross-Origin-Resource-Policy",
		"Cross-Origin-Opener-Policy", "Permissions-Policy", "Vary", backend.WebAPIVersionHeader, backend.WebUIRevisionHeader,
	} {
		if values := resp.Header.Values(key); len(values) != 0 {
			w.Header()[http.CanonicalHeaderKey(key)] = slices.Clone(values)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodGet {
		_, _ = io.Copy(w, resp.Body)
	}
}

func (h *webProjectsHandler) loadProjectStatic(r *http.Request, path string) (*http.Response, error) {
	lastErr := errors.New("project web asset unavailable")
	h.mu.RLock()
	projects := make([]webProjectBinding, 0, len(h.info)+1)
	if h.creator != nil {
		projects = append(projects, *h.creator)
	}
	for _, info := range h.info {
		projects = append(projects, h.projects[info.ID])
	}
	h.mu.RUnlock()
	if len(projects) == 0 && h.mounted != nil {
		projects = append(projects, h.mounted.controller)
	}
	for _, project := range projects {
		req, err := http.NewRequestWithContext(r.Context(), r.Method, project.origin+path, nil)
		if err != nil {
			return nil, err
		}
		resp, err := project.client.ProjectWebRequest(req)
		if err != nil {
			lastErr = err
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}

func (h *webProjectsHandler) serveProject(w http.ResponseWriter, r *http.Request, p webProjectBinding, path string, creator bool) {
	instance := p.info.InstanceID
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeProjectProblem(w, instance, http.StatusMethodNotAllowed, uiprotocol.CodeInvalidArgument, "工程网页接口只接受 POST。")
		return
	}
	contentTypes := r.Header.Values("Content-Type")
	if len(contentTypes) != 1 || !isProjectJSON(contentTypes[0]) {
		writeProjectProblem(w, instance, http.StatusUnsupportedMediaType, uiprotocol.CodeInvalidArgument, "请求格式须为 application/json。")
		return
	}
	csrf := r.Header.Values(backend.WebCSRFHeader)
	if path != "/web/session" && (len(csrf) != 1 || csrf[0] == "") {
		writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "缺少有效的防伪请求头。")
		return
	}
	cookie, err := h.projectCookie(r, p)
	// A restored project keeps its URL, but its old cookie is scoped to an earlier binding.
	if (h.creation != nil || h.mounted != nil) && path == "/web/session" && errors.Is(err, errUnauthenticatedProjectCookie) {
		err = nil
	}
	if err != nil {
		writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "工程网页会话 Cookie 无效。")
		return
	}
	if cookie == "" && path != "/web/session" {
		writeProjectProblem(w, instance, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated, "缺少此工程的网页会话。")
		return
	}
	limit := int64(backend.MaxBodyBytes)
	if path == uiprotocol.WebVoicePath {
		limit = uiprotocol.WebVoiceMaxBodyBytes
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求体无法读取。")
		return
	}
	if int64(len(body)) > limit {
		writeProjectProblem(w, instance, http.StatusRequestEntityTooLarge, uiprotocol.CodeBudgetExceeded, "请求体超出输入上限。")
		return
	}
	if cookie == "" {
		if uiprotocol.DecodeStrict(body, &struct{}{}) != nil {
			writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请求体须为空 JSON 对象。")
			return
		}
		h.createProjectSession(w, r, p, !creator)
		return
	}
	if creator && path == "/web/create" {
		h.createProject(w, r, p, cookie, body)
		return
	}
	if creator && path == "/web/create/status" {
		h.creationStatus(w, r, p, cookie, body)
		return
	}
	if creator && path == "/web/create/resume" {
		h.resumeCreation(w, r, p, cookie, body)
		return
	}
	if creator && path == "/web/route" {
		h.routeProject(w, r, p, cookie, body)
		return
	}
	if creator && (path == "/web/trash" || path == "/web/trash/apply") {
		h.serveTrash(w, r, p, cookie, path, body)
		return
	}
	if creator && path == "/web/route-threshold" {
		h.setRouteThreshold(w, r, p, cookie, body)
		return
	}
	if path == "/web/draft" {
		h.projectDraft(w, r, p, cookie, body, creator)
		return
	}
	var managers *uiprotocol.ManagersReadArgs
	if path == "/web/api" {
		var call projectWebCall
		if json.Unmarshal(body, &call) == nil && call.FuncName == uiprotocol.FuncManagersRead {
			managers = checkProjectManagersRead(w, r, p.info, body, call.FuncArgs, creator)
			if managers == nil {
				return
			}
		} else if creator && (uiprotocol.DecodeStrict(body, &call) != nil || call.FuncName != uiprotocol.FuncCapabilitiesGet) {
			writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "新建项目入口只允许查询自身能力和系统目录。")
			return
		}
	}
	if path == uiprotocol.WebResourcePath && (creator || !checkProjectResource(w, p, body)) {
		if creator {
			writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "请先选择已建立的工程。")
		}
		return
	}
	if projectCandidateDownloadKind(path) != "" && !h.checkProjectCandidateDownload(w, r, p, cookie, body) {
		return
	}
	if path == "/web/managed/prepare" && !checkProjectManagedPrepare(w, p.info, body) {
		return
	}
	if path == uiprotocol.WebVoicePath && !checkProjectVoice(w, p, body, creator) {
		return
	}
	if ref := r.Header.Get(webRouteRefHeader); ref != "" && path == "/web/api" {
		if len(r.Header.Values(webRouteRefHeader)) != 1 || !h.currentProjectRouteCall(r, ref, p.info, cookie, body) {
			writeStaleProjectRoute(w, instance)
			return
		}
		var call projectWebCall
		if json.Unmarshal(body, &call) == nil && call.FuncName == uiprotocol.FuncGoalsRoute {
			var in uiprotocol.GoalsRouteArgs
			if uiprotocol.DecodeStrict(call.FuncArgs, &in) != nil || !h.bindProjectGoalRoute(r, ref, p.info, cookie, in, nil) {
				writeStaleProjectRoute(w, instance)
				return
			}
		}
	}
	if creator && managers != nil {
		readCreatorManagers(w, r, p, cookie, *managers)
		return
	}
	h.forwardProject(w, r, p, path, cookie, body, managers)
}

func checkProjectVoice(w http.ResponseWriter, p webProjectBinding, body []byte, fixedInstance bool) bool {
	request, err := uiprotocol.DecodeWebVoiceRequest(body)
	switch {
	case err != nil:
		writeProjectProblem(w, p.info.InstanceID, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "语音请求须包含工程、实例与 PCM 数据。")
	case request.WorkspaceID != p.info.WorkspaceID:
		writeProjectProblem(w, p.info.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "语音请求所属工程与网页会话不匹配。")
	case fixedInstance && request.InstanceID != p.info.InstanceID:
		writeProjectProblem(w, p.info.InstanceID, http.StatusConflict, uiprotocol.CodeBackendChanged, "语音请求绑定的后台实例已变更。")
	default:
		return true
	}
	return false
}

func (h *webProjectsHandler) projectCookie(r *http.Request, p webProjectBinding) (string, error) {
	headers := r.Header.Values("Cookie")
	if len(headers) == 0 {
		return "", nil
	}
	if len(headers) != 1 {
		return "", errors.New("duplicate cookie headers")
	}
	cookies, err := http.ParseCookie(headers[0])
	if err != nil {
		return "", err
	}
	prefix := webProjectCookiePrefix(h.host)
	var matched *http.Cookie
	for _, cookie := range cookies {
		if !strings.HasPrefix(cookie.Name, prefix) {
			continue
		}
		if matched != nil || cookie.Name != prefix+p.info.ID {
			return "", errors.New("incorrect project cookie")
		}
		matched = cookie
	}
	if matched == nil {
		return "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(matched.Value)
	if err != nil {
		return "", errUnauthenticatedProjectCookie
	}
	token, err := h.seal.Open(nil, nil, raw, p.cookieScope())
	if err != nil || len(token) == 0 {
		return "", errUnauthenticatedProjectCookie
	}
	return string(token), nil
}

func (h *webProjectsHandler) createProjectSession(w http.ResponseWriter, r *http.Request, p webProjectBinding, allowHandoff bool) {
	createSession := p.client.CreateProjectWebSession
	if allowHandoff {
		createSession = p.client.CreateSwitchableProjectWebSession
	}
	before := h.routeSessionBeforeRequest(r, p.info.ID)
	session, cookie, err := createSession(r.Context())
	if err != nil {
		if e := (*uiclient.Error)(nil); errors.As(err, &e) && e.Code == uiprotocol.CodeRateLimited {
			writeProjectProblem(w, p.info.InstanceID, http.StatusServiceUnavailable, e.Code, e.Message)
			return
		}
		writeProjectUnavailable(w, p.info.InstanceID)
		return
	}
	verified := backend.WebSessionOut{
		CSRF: session.CSRF, InstanceID: session.InstanceID, ExpiresAt: session.ExpiresAt,
	}
	h.rememberRouteSession(r, p.info.ID, cookie.Value, verified, before)
	h.rememberProjectGoalsStartSession(p, cookie.Value, verified, nil)
	cookie.Value = base64.RawURLEncoding.EncodeToString(h.seal.Seal(nil, nil, []byte(cookie.Value), p.cookieScope()))
	h.setProjectCookie(w, p, cookie)
	writeProjectJSON(w, session)
}

func (h *webProjectsHandler) forwardProject(w http.ResponseWriter, r *http.Request, p webProjectBinding, path, cookie string, body []byte, managers *uiprotocol.ManagersReadArgs) {
	ctx := r.Context()
	var candidateSession *projectGoalsStartSession
	if projectCandidateDownloadKind(path) != "" {
		candidateSession = h.projectGoalsStartSession(p, cookie)
		if candidateSession != nil {
			var cancel context.CancelFunc
			ctx, cancel = candidateSession.requestContext(ctx)
			defer cancel()
		}
	}
	start := h.negotiateProjectGoalsStart(r, p, path, cookie, body)
	if start != nil {
		var cancel context.CancelFunc
		ctx, cancel = start.session.requestContext(ctx)
		defer cancel()
		defer h.trackProjectGoalsStartMaterial(p, start, cancel)()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.origin+path, bytes.NewReader(body))
	if err != nil {
		writeProjectUnavailable(w, p.info.InstanceID)
		return
	}
	req.GetBody = nil
	req.Header.Set("Origin", p.origin)
	req.Header.Set("Content-Type", "application/json")
	if start != nil {
		req.Header.Set("Accept", uiprotocol.GoalsStartStreamMediaType)
	}
	ref := r.Header.Get(webRouteRefHeader)
	routed := path == "/web/api" && ref != "" && goalRouteCallNeedsProjectRef(body)
	if routed {
		req.Header.Set(webRouteRefHeader, ref)
	}
	req.Header[http.CanonicalHeaderKey(uiprotocol.UIRevisionHeader)] = slices.Clone(r.Header.Values(uiprotocol.UIRevisionHeader))
	if path != "/web/session" {
		req.Header.Set(backend.WebCSRFHeader, r.Header.Get(backend.WebCSRFHeader))
	}
	req.AddCookie(&http.Cookie{Name: "teda_web_" + p.info.InstanceID, Value: cookie})
	var before webRouteSessionBinding
	var startSessionBefore *projectGoalsStartSession
	if path == "/web/session" || path == "/web/handoff" {
		before = h.routeSessionBeforeRequest(r, p.info.ID)
		startSessionBefore = h.projectGoalsStartSession(p, cookie)
	}
	resp, err := p.client.ProjectWebRequest(req)
	if err != nil {
		writeProjectUnavailable(w, p.info.InstanceID)
		return
	}
	defer resp.Body.Close()
	if isProjectGoalsStartStream(resp.Header.Get("Content-Type")) {
		if start == nil {
			writeProjectUnavailable(w, p.info.InstanceID)
			return
		}
		h.forwardProjectGoalsStart(w, r, p, cookie, start, resp)
		return
	}
	if path == uiprotocol.WebResourcePath && resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Type") == "application/octet-stream" {
		resource, _ := uiprotocol.DecodeWebResourceRequest(body)
		if resource.Action != "read" {
			writeProjectUnavailable(w, p.info.InstanceID)
			return
		}
		h.forwardProjectResource(w, p, resp)
		return
	}
	if kind := projectCandidateDownloadKind(path); kind != "" && resp.StatusCode == http.StatusOK {
		expectedInstance := p.info.InstanceID
		if candidateSession != nil {
			expectedInstance = candidateSession.binding.instanceID
		}
		att := backend.VerifyCandidateAttachment(kind, body, resp, expectedInstance, p.info.WorkspaceID)
		if att == nil {
			writeProjectUnavailable(w, p.info.InstanceID)
			return
		}
		active := func() bool {
			if r.Context().Err() != nil || ctx.Err() != nil {
				return false
			}
			if candidateSession != nil {
				return h.currentProjectGoalsStart(r, p, candidateSession)
			}
			return h.projectStillBound(p)
		}
		guard := backend.CandidateForwardGuard{Authorized: active, Settled: active}
		if ok, sent := backend.ForwardCandidateAttachment(w, resp.Body, att, guard); !ok {
			if sent {
				// 响应头与部分正文已经发出，无法再改状态码：中止连接，不给浏览器留下被静默截断的成功附件。
				panic(http.ErrAbortHandler)
			}
			writeProjectUnavailable(w, p.info.InstanceID)
		}
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, uiclient.MaxResponseBytes+1))
	var observed struct {
		InstanceID string `json:"instance_id"`
	}
	if err != nil || len(raw) > uiclient.MaxResponseBytes || !isProjectJSON(resp.Header.Get("Content-Type")) ||
		p.client.ContainsToken(string(raw)) || json.Unmarshal(raw, &observed) != nil ||
		!validProjectResponse(p.info, path, body, resp, raw, observed.InstanceID, r.Header.Get(backend.WebCSRFHeader)) {
		writeProjectUnavailable(w, p.info.InstanceID)
		return
	}
	if path == uiprotocol.WebResourcePath && resp.StatusCode == http.StatusOK {
		var opened uiprotocol.WebResourceResponse
		resource, _ := uiprotocol.DecodeWebResourceRequest(body)
		if resource.Action == "read" || uiprotocol.DecodeStrict(raw, &opened) != nil || opened.InstanceID != p.info.InstanceID || opened.WorkspaceID != p.info.WorkspaceID || !opened.Opened {
			writeProjectUnavailable(w, p.info.InstanceID)
			return
		}
	}
	if path == uiprotocol.WebVoicePath && resp.StatusCode == http.StatusOK {
		var voice uiprotocol.WebVoiceResponse
		if uiprotocol.DecodeStrict(raw, &voice) != nil || voice.WorkspaceID != p.info.WorkspaceID ||
			len(voice.Text) > uiprotocol.WebVoiceMaxTextBytes || strings.TrimSpace(voice.Text) == "" {
			writeProjectUnavailable(w, p.info.InstanceID)
			return
		}
	}
	if count := len(resp.Header.Values("Set-Cookie")); count != 0 {
		cookies := resp.Cookies()
		if count != 1 || len(cookies) != 1 || cookies[0].Name != "teda_web_"+p.info.InstanceID || cookies[0].MaxAge >= 0 ||
			cookies[0].Value != "" {
			writeProjectUnavailable(w, p.info.InstanceID)
			return
		}
		h.setProjectCookie(w, p, cookies[0])
		h.forgetRouteSession(r, p.info.ID, cookie)
		h.forgetProjectGoalsStartSession(p, cookie)
		h.forgetProjectDrafts(p.info.ID, cookie)
		if h.creator != nil && p.info.ID == h.creator.info.ID {
			h.revokeCreatorRouteAttribution(cookie)
		}
	}
	if resp.StatusCode == http.StatusOK {
		switch path {
		case "/web/session":
			var restored backend.WebSessionOut
			if uiprotocol.DecodeStrict(raw, &restored) == nil {
				h.rememberRouteSession(r, p.info.ID, cookie, restored, before)
				if startSessionBefore != nil {
					h.rememberProjectGoalsStartSession(p, cookie, restored, startSessionBefore)
				}
			}
		case "/web/handoff":
			var handoff backend.WebHandoffOut
			if uiprotocol.DecodeStrict(raw, &handoff) == nil {
				verified := backend.WebSessionOut{
					CSRF: handoff.CSRF, InstanceID: handoff.InstanceID, ExpiresAt: handoff.ExpiresAt,
				}
				h.rememberRouteSession(r, p.info.ID, cookie, verified, before)
				if startSessionBefore != nil {
					h.rememberProjectGoalsStartSession(p, cookie, verified, startSessionBefore)
				}
			}
		}
	}
	if managers != nil {
		if resp.StatusCode != http.StatusOK {
			writeProjectManagersError(w, resp.StatusCode, raw, *managers, p.info.InstanceID)
			return
		}
		out, ok := decodeProjectManagersRead(raw, *managers)
		if !ok {
			writeProjectUnavailable(w, p.info.InstanceID)
			return
		}
		writeProjectJSON(w, out)
		return
	}
	if routed && !h.currentProjectRouteCall(r, ref, p.info, cookie, body) {
		writeStaleProjectRoute(w, observed.InstanceID)
		return
	}
	if path == "/web/api" && resp.StatusCode == http.StatusOK {
		var call projectWebCall
		_ = json.Unmarshal(body, &call)
		switch {
		case call.FuncName == uiprotocol.FuncPresalesRevoke:
			h.stopRevokedProjectGoalsStarts(p, call.FuncArgs, raw)
		case call.FuncName == uiprotocol.FuncGoalsRoute:
			var in uiprotocol.GoalsRouteArgs
			var out uiprotocol.GoalsRouteOut
			if uiprotocol.DecodeStrict(call.FuncArgs, &in) != nil || uiprotocol.DecodeStrict(raw, &out) != nil ||
				out.WorkspaceID != p.info.WorkspaceID || out.CommandID != in.CommandID ||
				out.RequestID != in.RequestID || out.InstanceID != in.ExpectedBackendInstanceID || !validProjectGoalRouteOut(out) {
				writeProjectUnavailable(w, p.info.InstanceID)
				return
			}
			if routed && !h.bindProjectGoalRoute(r, ref, p.info, cookie, in, &out) {
				writeStaleProjectRoute(w, observed.InstanceID)
				return
			}
		case call.FuncName == uiprotocol.FuncBoardActivity:
			var args uiprotocol.BoardActivityArgs
			var out uiprotocol.BoardActivityOut
			if uiprotocol.DecodeStrict(call.FuncArgs, &args) != nil || args.ExpectedWorkspaceID != p.info.WorkspaceID ||
				uiprotocol.DecodeStrict(raw, &out) != nil || !uiprotocol.MatchesBoardActivity(out, args) {
				writeProjectUnavailable(w, p.info.InstanceID)
				return
			}
		case call.FuncName == uiprotocol.FuncChatSend:
			if routed && !validProjectRouteChat(body, raw) {
				writeProjectUnavailable(w, p.info.InstanceID)
				return
			}
			var args uiprotocol.ChatSendArgs
			if uiprotocol.DecodeStrict(call.FuncArgs, &args) == nil {
				h.recordPlanReceipt(r, p, args, raw)
			}
		case call.FuncName == uiprotocol.FuncDataDisplayRead:
			var display uiprotocol.DataDisplayReadOut
			if uiprotocol.DecodeStrict(raw, &display) != nil || display.WorkspaceID != p.info.WorkspaceID {
				writeProjectUnavailable(w, p.info.InstanceID)
				return
			}
		case call.FuncName == uiprotocol.FuncCapabilitiesGet && h.creator != nil && p.info.ID == h.creator.info.ID:
			raw, err = creatorCapabilities(raw, p.info)
			if err != nil {
				writeProjectUnavailable(w, p.info.InstanceID)
				return
			}
		}
		h.confirmProjectChatRoute(r.Context(), r.Header.Get(webRouteRefHeader), h.routeBrowser(r), cookie, r.Header.Get(backend.WebCSRFHeader), p, body, raw)
	}

	if path == "/web/api" && resp.StatusCode == http.StatusConflict && resp.Header.Get("Teda-Web-Stale-Read") == "1" {
		w.Header().Set("Teda-Web-Stale-Read", "1")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(raw)
}

func (h *webProjectsHandler) setProjectCookie(w http.ResponseWriter, p webProjectBinding, upstream *http.Cookie) {
	http.SetCookie(w, &http.Cookie{
		Name: webProjectCookiePrefix(h.host) + p.info.ID, Value: upstream.Value, Path: p.path(),
		Expires: upstream.Expires, MaxAge: upstream.MaxAge, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func isProjectJSON(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "application/json"
}

func writeProjectJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(value)
}

func writeProjectProblem(w http.ResponseWriter, instance string, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
		APIVersion: uiprotocol.APIVersion, InstanceID: instance,
		Error: uiprotocol.Problem{Code: code, Message: message, Retryable: code == uiprotocol.CodeRateLimited || code == uiprotocol.CodeBusy},
	})
}

func writeProjectUnavailable(w http.ResponseWriter, instance string) {
	writeProjectProblem(w, instance, http.StatusConflict, uiprotocol.CodeBackendChanged, "无法核验已绑定的工程后台。请重启多工程网页服务。")
}

// projectCandidateDownloadKind 返回候选取件路径对应的附件类型（source/apk/web）；其他路径返回空串。
func projectCandidateDownloadKind(path string) string {
	switch path {
	case uiprotocol.WebCandidateSourcePath:
		return "source"
	case uiprotocol.WebCandidateAPKPath:
		return "apk"
	case uiprotocol.WebCandidateWebPath:
		return "web"
	}
	return ""
}

// checkProjectCandidateDownload 在转发前严格解码取件请求，核对工程、受信项目会话快照的实例/Cookie/CSRF
// 与关联 live 授权；受管目标绝不由浏览器请求指定，转发始终只发往 p.origin 的固定三类路径。
func (h *webProjectsHandler) checkProjectCandidateDownload(w http.ResponseWriter, r *http.Request, p webProjectBinding, cookie string, body []byte) bool {
	var req uiprotocol.WebCandidateDownloadRequest
	err := uiprotocol.DecodeStrict(body, &req)
	if err != nil {
		writeProjectProblem(w, p.info.InstanceID, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "取件请求须包含实例、工程、任务、运行与完整冻结候选绑定。")
		return false
	}
	if req.WorkspaceID != p.info.WorkspaceID {
		writeProjectProblem(w, p.info.InstanceID, http.StatusForbidden, uiprotocol.CodeAccessDenied, "取件请求所属工程不匹配。")
		return false
	}
	csrf := r.Header.Get(backend.WebCSRFHeader)
	snapshot := h.projectGoalsStartSession(p, cookie)
	if snapshot == nil {
		// 本地直达兼容路径仅接受当前本机实例；受管实例必须由可信会话快照证明。
		if req.InstanceID != p.info.InstanceID {
			writeProjectProblem(w, p.info.InstanceID, http.StatusConflict, uiprotocol.CodeBackendChanged, "取件请求的后台实例已变更。")
			return false
		}
		return true
	}
	if snapshot.binding != makeWebRouteSessionBinding(cookie, csrf, snapshot.binding.instanceID) ||
		snapshot.binding.instanceID == "" || snapshot.binding.instanceID != req.InstanceID ||
		!h.currentProjectGoalsStart(r, p, snapshot) {
		writeProjectProblem(w, p.info.InstanceID, http.StatusConflict, uiprotocol.CodeBackendChanged, "取件会话的实例、Cookie、CSRF 或授权已变更，请重新核对。")
		return false
	}
	return true
}

func (h *webProjectsHandler) projectStillBound(p webProjectBinding) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	current, ok := h.projects[p.info.ID]
	return ok && current.client == p.client && sameRouteTarget(current.info, p.info)
}
