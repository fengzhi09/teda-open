package resourceapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	defaultMaxBodyBytes   int64 = 65536
	defaultMaxConcurrent        = 16
	defaultRequestTimeout       = 5 * time.Second
)

// RoutesOptions 控制本地回环 HTTP 服务的限额与安全边界。
type RoutesOptions struct {
	AllowedOrigins  []string
	MaxBodyBytes    int64
	MaxConcurrent   int
	RequestTimeout  time.Duration
	Logger          *slog.Logger
	SideTalkHandler http.Handler
}

// DefaultRoutesOptions 返回默认安全限额。
func DefaultRoutesOptions(logger *slog.Logger) RoutesOptions {
	return RoutesOptions{Logger: logger}.normalized()
}

func (o RoutesOptions) normalized() RoutesOptions {
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = defaultMaxBodyBytes
	}
	if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = defaultMaxConcurrent
	}
	if o.RequestTimeout <= 0 {
		o.RequestTimeout = defaultRequestTimeout
	}
	return o
}

// ValidateListen 仅允许字面回环地址或 localhost，拒绝公网监听。
func ValidateListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("监听地址必须形如 127.0.0.1:8788")
	}
	if !hostIsLoopback(host) {
		return errors.New("只允许监听字面回环 IP（127.0.0.1 / ::1）或 localhost")
	}
	return nil
}

func hostIsLoopback(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	name := strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if strings.EqualFold(name, "localhost") {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

// Readiness 是服务就绪后输出到 stdout 的一行 JSON，绝不含任何凭据。
type Readiness struct {
	Service   string `json:"service"`
	Address   string `json:"address"`
	HTTPURL   string `json:"http_url"`
	MCPURL    string `json:"mcp_url"`
	HealthURL string `json:"health_url"`
}

// NewReadiness 按实际监听地址构造就绪输出。
func NewReadiness(addr net.Addr) Readiness {
	base := "http://" + addr.String()
	return Readiness{
		Service:   ServerName,
		Address:   addr.String(),
		HTTPURL:   base + "/api/func_routes",
		MCPURL:    base + "/mcp",
		HealthURL: base + "/healthz",
	}
}

// Routes 在同一回环端口装配 /api/func_routes、/mcp 与 /healthz。
func (d *Dispatcher) Routes(opts RoutesOptions) (http.Handler, error) {
	opts = opts.normalized()
	mcpHandler, err := d.StreamableHandler()
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/api/func_routes", d.funcRoutesHandler(opts))
	mux.Handle("/mcp", mcpHandler)
	if opts.SideTalkHandler != nil {
		mux.Handle("/side-talk", opts.SideTalkHandler)
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeProblem(w, NewProblem("InvalidQuery", "只接受 GET。").WithStatus(http.StatusMethodNotAllowed, "方法不允许"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "service": ServerName, "version": ServerVersion})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeProblem(w, NewProblem("EvidenceUnavailable", "没有该路径。"))
	})
	return guardHTTP(mux, opts), nil
}

func guardHTTP(next http.Handler, opts RoutesOptions) http.Handler {
	sem := make(chan struct{}, opts.MaxConcurrent)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostIsLoopback(r.Host) {
			writeProblem(w, NewProblem("AccessDenied", "只接受回环主机名。"))
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !slices.Contains(opts.AllowedOrigins, origin) {
			writeProblem(w, NewProblem("AccessDenied", "该 Origin 未获准。"))
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			writeProblem(w, NewProblem("RateLimited", "并发请求已达上限，请稍后重试。"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), opts.RequestTimeout)
		defer cancel()
		rc := http.NewResponseController(w)
		if deadline, ok := ctx.Deadline(); ok {
			_ = rc.SetReadDeadline(deadline)
			defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type funcRouteEnvelope struct {
	FuncName string          `json:"func_name"`
	FuncArgs json.RawMessage `json:"func_args"`
	FuncAuth string          `json:"func_auth,omitempty"`
}

func (d *Dispatcher) funcRoutesHandler(opts RoutesOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeProblem(w, NewProblem("InvalidQuery", "只接受 POST。").WithStatus(http.StatusMethodNotAllowed, "方法不允许"))
			return
		}
		payload, err := d.handleFuncRouteRequest(r, opts)
		if err != nil {
			writeProblem(w, err)
			return
		}
		writeJSON(w, http.StatusOK, payload)
	})
}

func (d *Dispatcher) handleFuncRouteRequest(r *http.Request, opts RoutesOptions) (any, error) {
	media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if !strings.EqualFold(strings.TrimSpace(media), "application/json") {
		return nil, NewProblem("InvalidQuery", "Content-Type 必须为 application/json。")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, opts.MaxBodyBytes+1))
	if err != nil {
		return nil, NewProblem("InvalidQuery", "请求体不可读或已超时。")
	}
	if r.Context().Err() != nil {
		return nil, NewProblem("DependencyUnavailable", "请求已取消或超时。")
	}
	if int64(len(body)) > opts.MaxBodyBytes {
		return nil, NewProblem("PayloadTooLarge", "请求体超出输入上限。")
	}
	var env funcRouteEnvelope
	if err := StrictDecodeJSON(body, &env); err != nil {
		return nil, NewProblem("InvalidQuery", "请求封套不是严格的 JSON 对象。")
	}
	if len(env.FuncArgs) == 0 || string(bytes.TrimSpace(env.FuncArgs)) == "null" {
		return nil, NewProblem("InvalidQuery", "func_args 缺失。")
	}
	if d.authorizer == nil {
		return nil, NewProblem("DependencyUnavailable", "未配置授权解析器。")
	}
	token := env.FuncAuth
	if token == "" {
		if scheme, rest, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " "); ok && strings.EqualFold(scheme, "Bearer") {
			token = strings.TrimSpace(rest)
		}
	}
	binding, digest, err := d.authorizer.ResolveToken(r.Context(), token)
	if err != nil {
		return nil, err
	}
	ctx := context.WithValue(r.Context(), authContextKey{}, resolvedAuth{binding: binding, digest: digest})
	payload, err := d.dispatchHTTPFunc(ctx, binding, env.FuncName, env.FuncArgs)
	if err != nil {
		return nil, err
	}
	if _, err := d.authorizer.Reverify(r.Context(), digest, binding); err != nil {
		return nil, err
	}
	return payload, nil
}

// StrictDecodeJSON 严格解析单个 JSON 值，拒绝未知字段与尾部多余数据。
func StrictDecodeJSON(raw []byte, target any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("JSON 后存在多余内容")
	}
	return nil
}

func writeRawResponse(w http.ResponseWriter, status int, contentType string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		writeProblem(w, NewProblem("DependencyUnavailable", "结果序列化失败。"))
		return
	}
	writeRawResponse(w, status, "application/json; charset=utf-8", body)
}

func writeProblem(w http.ResponseWriter, err error) {
	p, body := MarshalProblem(err)
	writeRawResponse(w, p.Status, "application/problem+json; charset=utf-8", body)
}

// Serve 在给定回环监听器上运行 HTTP 服务，ctx 取消时优雅关停。
func Serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: defaultRequestTimeout}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		case <-done:
		}
	}()
	err := srv.Serve(listener)
	close(done)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
