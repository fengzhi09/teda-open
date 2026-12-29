package backend

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"teda/internal/uiprotocol"
)

var webResourceExtensions = strings.Fields(".svg .mmd .mermaid .md .markdown .txt .csv .json .log .html .htm .xml .yaml .yml .pdf .doc .docx .ppt .pptx .xls .xlsx .odt .ods .odp .rtf .png .jpg .jpeg .gif .bmp .webp .avif .mp3 .wav .ogg .m4a .flac .mp4 .mov .webm .m4v .zip")

func (h *webAPIHandler) handleResource(w http.ResponseWriter, r *http.Request) {
	if !h.requirePostNoQuery(w, r) || !h.checkBrowserOrigin(w, r) || !h.requireJSONContentType(w, r) {
		return
	}
	if r.URL.ForceQuery || r.URL.RawPath != "" {
		h.fail(w, 400, uiprotocol.CodeInvalidArgument, "资源请求地址无效。", false, "")
		return
	}
	if _, ok := webUIResponseView(r.Header); !ok {
		h.fail(w, 400, uiprotocol.CodeVersionUnsupported, "网页协议修订号不受支持。", false, "")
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
	req, err := uiprotocol.DecodeWebResourceRequest(body)
	if err != nil {
		h.fail(w, 400, uiprotocol.CodeInvalidArgument, "资源请求须包含工程、实例、动作与目标。", false, "")
		return
	}
	workspace := h.s.boardWorkspaceID()
	if workspace == "" || req.WorkspaceID != workspace {
		h.fail(w, 403, uiprotocol.CodeAccessDenied, "资源请求所属工程不匹配。", false, "")
		return
	}
	// Managed sessions cannot grant host access through a different backend.
	if req.InstanceID != session.instanceID || session.instanceID != h.s.instanceID || session.managed != nil {
		h.fail(w, 409, uiprotocol.CodeBackendChanged, "资源请求的后台实例已变更，请重新选择工程。", false, "")
		return
	}
	if !h.verifyVoiceSession(r.Context(), id, session, workspace) {
		h.failResource(w)
		return
	}
	if req.Action == "browser" {
		if !validWebResourceURL(req.Target) {
			h.fail(w, 400, uiprotocol.CodeInvalidArgument, "只接受不含用户凭据的完整 HTTP 或 HTTPS 网址。", false, "")
			return
		}
		if h.launchResource(r.Context(), req.Target) != nil {
			h.failResourceOpener(w)
			return
		}
		h.writeJSON(w, 200, uiprotocol.WebResourceResponse{InstanceID: session.instanceID, WorkspaceID: workspace, Opened: true})
		return
	}
	rel, err := webResourceRelative(h.s.cfg.Workspace, req.Target)
	if err != nil {
		h.failResource(w)
		return
	}
	file, err := h.s.openWebResource(rel)
	if err != nil {
		h.failResource(w)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 != 0 || info.Size() > uiprotocol.WebResourceMaxBytes {
		h.failResource(w)
		return
	}
	prefix := make([]byte, 512)
	n, err := file.Read(prefix)
	if err != nil && !errors.Is(err, io.EOF) {
		h.failResource(w)
		return
	}
	prefix = prefix[:n]
	if bytes.HasPrefix(prefix, []byte("#!")) || bytes.HasPrefix(prefix, []byte("\x7fELF")) || bytes.HasPrefix(prefix, []byte("MZ")) {
		h.failResource(w)
		return
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		h.failResource(w)
		return
	}
	if !h.verifyVoiceSession(r.Context(), id, session, workspace) {
		h.failResource(w)
		return
	}
	if req.Action == "open" {
		ext := strings.ToLower(filepath.Ext(rel))
		if !webResourceOpenableExtension(ext) {
			h.failResource(w)
			return
		}
		path, err := h.s.snapshotWebResource(file, info.Size(), filepath.Base(rel))
		if err != nil {
			if errors.Is(err, errWebResourceSnapshotBudget) {
				h.fail(w, 429, uiprotocol.CodeRateLimited, "打开文件的暂存空间已满，请五分钟后重试。", true, "")
			} else {
				h.failResource(w)
			}
			return
		}
		if !h.verifyVoiceSession(r.Context(), id, session, workspace) || h.launchResource(r.Context(), path) != nil {
			h.s.releaseWebResourceSnapshot(path)
			h.failResourceOpener(w)
			return
		}
		h.writeJSON(w, 200, uiprotocol.WebResourceResponse{InstanceID: session.instanceID, WorkspaceID: workspace, Opened: true})
		return
	}
	setWebNoCacheHeaders(w)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(rel)}))
	w.Header().Set("Content-Security-Policy", webRestrictedCSP)
	w.Header().Set(uiprotocol.WebResourceInstanceHeader, session.instanceID)
	w.Header().Set(uiprotocol.WebResourceWorkspaceHeader, workspace)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(200)
	_, _ = io.CopyN(w, file, info.Size())
}

func (h *webAPIHandler) launchResource(ctx context.Context, target string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return h.openResource(ctx, target)
}

func (h *webAPIHandler) failResource(w http.ResponseWriter) {
	h.fail(w, http.StatusForbidden, uiprotocol.CodeAccessDenied, "资源不在授权范围内、不可安全读取，或本机打开功能不可用。", false, "")
}

func webResourceRelative(root, target string) (string, error) {
	deny := errors.New("invalid resource")
	if strings.TrimSpace(target) != target || strings.ContainsAny(target, "\\\x00") || strings.IndexFunc(target, unicode.IsControl) >= 0 {
		return "", deny
	}
	for strings.HasPrefix(target, "./") {
		target = strings.TrimPrefix(target, "./")
	}
	for _, component := range strings.Split(target, "/") {
		if component == ".." {
			return "", deny
		}
	}
	if strings.HasPrefix(target, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", deny
		}
		target = filepath.Join(home, target[2:])
	}
	if filepath.IsAbs(target) {
		rel, err := filepath.Rel(root, target)
		if err != nil {
			return "", deny
		}
		target = rel
	}
	if !filepath.IsLocal(target) {
		return "", deny
	}
	for _, part := range strings.Split(target, "/") {
		low := strings.ToLower(part)
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") || strings.Contains(low, "secret") || strings.Contains(low, "credential") || strings.Contains(low, "private_key") || strings.Contains(low, "password") || strings.Contains(low, "api-key") || strings.Contains(low, "api_key") || strings.HasPrefix(low, "id_rsa") || strings.HasPrefix(low, "id_ed25519") || strings.Contains(low, "token") || low == "id_rsa" || low == "id_ed25519" {
			return "", deny
		}
	}
	ext := strings.ToLower(filepath.Ext(target))
	for _, allowed := range webResourceExtensions {
		if ext == allowed {
			return target, nil
		}
	}
	return "", deny
}

func validWebResourceURL(target string) bool {
	if strings.TrimSpace(target) != target || strings.ContainsAny(target, "\\\x00") || strings.IndexFunc(target, unicode.IsControl) >= 0 {
		return false
	}
	u, err := url.Parse(target)
	if err != nil || u.Opaque != "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return false
	}
	decoded, err := url.PathUnescape(target)
	return err == nil && strings.IndexFunc(decoded, unicode.IsControl) < 0
}

func (s *Service) snapshotWebResource(reader io.Reader, size int64, name string) (string, error) {
	s.mu.Lock()
	if s.closed || size < 0 {
		s.mu.Unlock()
		return "", errors.New("closed snapshot store")
	}
	s.resourceSnapshotMu.Lock()
	retained := s.resourceSnapshots[:0]
	for _, snapshot := range s.resourceSnapshots {
		if snapshot.ready && time.Since(snapshot.createdAt) >= 5*time.Minute {
			_ = os.RemoveAll(snapshot.dir)
			s.resourceSnapshotBytes -= snapshot.size
		} else {
			retained = append(retained, snapshot)
		}
	}
	s.resourceSnapshots = retained
	if len(s.resourceSnapshots) >= 16 || s.resourceSnapshotBytes+size > uiprotocol.WebResourceMaxBytes {
		s.resourceSnapshotMu.Unlock()
		s.mu.Unlock()
		return "", errWebResourceSnapshotBudget
	}
	dir, err := os.MkdirTemp("", "teda-resource-")
	if err != nil {
		s.resourceSnapshotMu.Unlock()
		s.mu.Unlock()
		return "", err
	}
	path := filepath.Join(dir, name)
	s.resourceSnapshots = append(s.resourceSnapshots, resourceSnapshot{dir: dir, size: size})
	s.resourceSnapshotBytes += size
	s.resourceSnapshotMu.Unlock()
	s.mu.Unlock()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
	if err != nil {
		s.releaseWebResourceSnapshot(path)
		return "", err
	}
	n, copyErr := io.Copy(file, io.LimitReader(reader, size+1))
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil || n != size || !safeWebResourceSnapshot(path) {
		s.releaseWebResourceSnapshot(path)
		return "", errors.New("snapshot changed")
	}
	s.resourceSnapshotMu.Lock()
	defer s.resourceSnapshotMu.Unlock()
	for i := range s.resourceSnapshots {
		if s.resourceSnapshots[i].dir == dir {
			s.resourceSnapshots[i].createdAt = time.Now()
			s.resourceSnapshots[i].ready = true
			return path, nil
		}
	}
	return "", errors.New("snapshot store closed")
}

type resourceSnapshot struct {
	dir       string
	size      int64
	createdAt time.Time
	ready     bool
}

func (s *Service) releaseWebResourceSnapshot(path string) {
	s.resourceSnapshotMu.Lock()
	defer s.resourceSnapshotMu.Unlock()
	for i, snapshot := range s.resourceSnapshots {
		if snapshot.dir == filepath.Dir(path) {
			_ = os.RemoveAll(snapshot.dir)
			s.resourceSnapshotBytes -= snapshot.size
			s.resourceSnapshots = append(s.resourceSnapshots[:i], s.resourceSnapshots[i+1:]...)
			return
		}
	}
}

func (s *Service) closeWebResourceSnapshots() {
	s.resourceSnapshotMu.Lock()
	defer s.resourceSnapshotMu.Unlock()
	for _, snapshot := range s.resourceSnapshots {
		_ = os.RemoveAll(snapshot.dir)
	}
	s.resourceSnapshots = nil
	s.resourceSnapshotBytes = 0
}

func webResourceOpenableExtension(ext string) bool {
	return ext != ".html" && ext != ".htm" && ext != ".svg" && ext != ".xml"
}

func safeWebResourceSnapshot(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	var prefix [512]byte
	n, err := file.Read(prefix[:])
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	return !bytes.HasPrefix(prefix[:n], []byte("#!")) && !bytes.HasPrefix(prefix[:n], []byte("\x7fELF")) && !bytes.HasPrefix(prefix[:n], []byte("MZ"))
}

var errWebResourceSnapshotBudget = errors.New("resource snapshot budget")

func (h *webAPIHandler) failResourceOpener(w http.ResponseWriter) {
	h.fail(w, 503, uiprotocol.CodeCapabilityUnavailable, "本机打开功能不可用，请在 Linux 桌面安装 gio 并配置默认程序。", false, "")
}
