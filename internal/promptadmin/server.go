// 包 promptadmin 提供仅供本机专人使用的提示词管理页面与 API，
// 读写一律经过 roleprompt，不接入普通后台。
package promptadmin

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/roleprompt"
	"teda/web"
)

const (
	entryPath = "/web/admin.html"
	assetsDir = "/web/assets/"

	// maxBody 远大于任何提示词正文，只用于拒绝失控的请求。
	maxBody = 1 << 20

	// 只放行同源脚本、行内样式与 data: 字体，不允许第三方资源或被嵌入。
	csp = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
		"font-src 'self' data:; img-src 'self' data:; connect-src 'self'; " +
		"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// ErrNoWebUI 表示构建产物未嵌入管理页面。
var ErrNoWebUI = errors.New("未嵌入管理页面：先执行 cd web && npm ci && npm run build，再执行 go build -tags webui")

// Server 是单会话的本机管理服务，只应监听 127.0.0.1。
type Server struct {
	dir        string
	dist       fs.FS
	token      string
	roles      map[string]bool
	evaluation *Evaluation
	// host 是监听得到的 127.0.0.1:端口；为空时拒绝一切请求。
	host string
}

// New 为提示词目录 dir 与前端构建产物 dist 创建服务，并生成 32 字节随机会话令牌。
func New(dir string, dist fs.FS) *Server {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret) // Go 1.24 起失败会直接终止进程，无需处理错误
	s := &Server{dir: dir, dist: dist, token: hex.EncodeToString(secret), roles: map[string]bool{}}
	for _, e := range roleprompt.Catalog {
		s.roles[e.Role] = true
	}
	return s
}

// URL 是可直接打开的管理页面地址；令牌放在 fragment，浏览器不会随请求发送。
func (s *Server) URL() string {
	return "http://" + s.host + entryPath + "#token=" + s.token
}

// Run 启动服务并阻塞到进程结束，只在终端输出一次可打开的地址。
func Run(dir string, port int, stdout io.Writer, evaluation *Evaluation) error {
	dist, ok := web.DistFS()
	if !ok {
		return ErrNoWebUI
	}
	if _, err := fs.Stat(dist, "admin.html"); err != nil {
		return ErrNoWebUI
	}
	s := New(dir, dist)
	s.evaluation = evaluation
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("管理员服务无法监听 127.0.0.1:%d: %w", port, err)
	}
	s.host = ln.Addr().String()
	fmt.Fprintf(stdout, "提示词管理页面（含会话令牌，请勿转发），按 Ctrl+C 退出：\n%s\n", s.URL())
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	return srv.Serve(ln)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")

	// 精确 Host 阻止域名重绑定；只有 GET 可以不带 Origin，跨源一律拒绝且不提供 CORS。
	origin := r.Header.Get("Origin")
	if s.host == "" || r.Host != s.host ||
		(origin != "" && origin != "http://"+s.host) ||
		(origin == "" && r.Method != http.MethodGet) {
		writeError(w, http.StatusForbidden, "请求被拒绝")
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/"):
		s.api(w, r)
	case r.URL.Path == entryPath:
		s.static(w, r, "admin.html")
	case strings.HasPrefix(r.URL.Path, assetsDir):
		s.static(w, r, "assets/"+strings.TrimPrefix(r.URL.Path, assetsDir))
	default:
		writeError(w, http.StatusNotFound, "未找到")
	}
}

// api 处理 /api/ 下的全部请求，任何方法都先验证令牌。
func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.token)) != 1 {
		writeError(w, http.StatusUnauthorized, "未授权")
		return
	}
	if r.URL.Path == "/api/prompts/evaluation" && r.Method == http.MethodGet {
		s.evaluationInfo(w)
		return
	}
	role, action, ok := s.resolve(r.URL.Path)
	if !ok {
		writeError(w, http.StatusNotFound, "未找到")
		return
	}
	switch {
	case r.Method == http.MethodGet && role == "":
		s.list(w)
	case r.Method == http.MethodGet && action == "":
		snap, err := roleprompt.LoadForEdit(s.dir, role)
		s.respond(w, role, snap, err)
	case r.Method == http.MethodGet && action == "history":
		s.history(w, role)
	case r.Method == http.MethodPut && action == "" && role != "":
		s.save(w, r, role)
	case r.Method == http.MethodPost && action == "evaluate":
		s.evaluate(w, r, role)
	default:
		writeError(w, http.StatusMethodNotAllowed, "方法不允许")
	}
}

// resolve 把路径识别为列表、角色或角色历史；未登记的角色与其它路径视为不存在。
func (s *Server) resolve(path string) (role, action string, ok bool) {
	segs := strings.Split(path, "/") // segs[0] 恒为空
	api := len(segs) > 2 && segs[1] == "api" && segs[2] == "prompts"
	switch {
	case api && len(segs) == 3:
		return "", "", true
	case api && len(segs) == 4 && s.roles[segs[3]]:
		return segs[3], "", true
	case api && len(segs) == 5 && (segs[4] == "history" || segs[4] == "evaluate") && s.roles[segs[3]]:
		return segs[3], segs[4], true
	}
	return "", "", false
}

func (s *Server) list(w http.ResponseWriter) {
	entries := roleprompt.Catalog
	if entries == nil {
		entries = []roleprompt.Entry{} // 始终返回数组而非 null
	}
	writeJSON(w, http.StatusOK, entries)
}

func (s *Server) history(w http.ResponseWriter, role string) {
	snaps, err := roleprompt.History(s.dir, role)
	if err == nil && snaps == nil {
		snaps = []roleprompt.Snapshot{}
	}
	s.respond(w, role, snaps, err)
}

// respond 输出读取结果；失败原因只写到本机终端，响应保持固定文案。
func (s *Server) respond(w http.ResponseWriter, role string, v any, err error) {
	if err != nil {
		log.Printf("提示词管理：读取 %s 失败", role)
		writeError(w, http.StatusInternalServerError, "读取失败")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// save 只接受恰好含 expected 与 text 的单个 JSON 对象，多余或未知内容一律拒绝。
func (s *Server) save(w http.ResponseWriter, r *http.Request, role string) {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "需要 application/json")
		return
	}
	var body struct {
		Expected *string `json:"expected"`
		Text     *string `json:"text"`
	}
	raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(readErr, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "请求过大")
		return
	case readErr != nil:
		writeError(w, http.StatusBadRequest, "请求格式错误")
		return
	case !utf8.Valid(raw):
		writeError(w, http.StatusBadRequest, "请求正文不是合法的 UTF-8")
		return
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err := dec.Decode(&body)
	if err == nil {
		err = dec.Decode(new(any)) // 只接受一个 JSON 值，其后必须是 io.EOF
		if err == nil {
			err = errors.New("请求包含多个 JSON 值")
		}
	}
	switch {
	case err != nil && !errors.Is(err, io.EOF), body.Expected == nil, body.Text == nil:
		writeError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if err := roleprompt.Validate(*body.Text); err != nil {
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), "roleprompt: "))
		return
	}
	snap, err := roleprompt.Save(r.Context(), s.dir, role, *body.Expected, *body.Text)
	switch {
	case errors.Is(err, roleprompt.ErrConflict):
		writeError(w, http.StatusConflict, "内容已被修改，请刷新后重试")
	case err != nil:
		log.Printf("提示词管理：保存 %s 失败", role)
		writeError(w, http.StatusInternalServerError, "保存失败")
	default:
		writeJSON(w, http.StatusOK, snap)
	}
}

// static 只返回普通文件，不列目录；越界路径一律视为不存在。
func (s *Server) static(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "方法不允许")
		return
	}
	content, info, ok := s.openStatic(name)
	if !ok {
		writeError(w, http.StatusNotFound, "未找到")
		return
	}
	defer content.Close()
	http.ServeContent(w, r, name, info.ModTime(), content)
}

// openStatic 只返回可定位的普通文件；目录、越界路径与不可定位的文件均视为不存在。
func (s *Server) openStatic(name string) (io.ReadSeekCloser, fs.FileInfo, bool) {
	if !fs.ValidPath(name) {
		return nil, nil, false
	}
	f, err := s.dist.Open(name)
	if err != nil {
		return nil, nil, false
	}
	info, err := f.Stat()
	content, ok := f.(io.ReadSeekCloser)
	if err != nil || !ok || !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, false
	}
	return content, info, true
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, struct {
		Error string `json:"error"`
	}{msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
