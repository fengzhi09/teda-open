package l2config

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Codex 出网经本次运行专用的受控 HTTP CONNECT relay。upstream 是宿主 loopback 上固定的 HTTP 代理，
// bind 是 Docker bridge 网关在宿主侧的地址；两者都由受信配置显式给出，不继承后台进程的全局代理。
const (
	// DefaultProxyAllowedHosts 是 init 为 Codex 登记的唯一允许目标域，端口固定 443。
	DefaultProxyAllowedHosts = "chatgpt.com,openai.com"
	// DefaultProxyRef 是 init 为 Codex 档位登记的路由引用。
	DefaultProxyRef = "codex-egress"

	proxyNoProxy = "localhost,127.0.0.1,::1"

	relayMaxConns        = 32
	relayMaxHeaderBytes  = 16 << 10
	relayHandshakeWindow = 10 * time.Second
	relayIdleTimeout     = 90 * time.Second
	relayIdleCheck       = 15 * time.Second
	// relayCloseGrace 是 Close 等待已接收处理器退出的确定上限；两端连接都已关闭，正常在毫秒内收敛。
	relayCloseGrace = 2 * time.Second
	brokerMaxRelays = 8
)

// ProxyRouteConfig 是受信配置里的一条显式代理路由。
type ProxyRouteConfig struct {
	Ref          string `yaml:"ref"`
	Upstream     string `yaml:"upstream"`
	Bind         string `yaml:"bind"`
	AllowedHosts string `yaml:"allowed_hosts"`
}

// proxyRoute 是归一化后的路由；它参与档位摘要，但每次运行的随机端口与随机认证不参与。
type proxyRoute struct {
	ref            string
	upstreamScheme string // 空默认 "http"
	upstreamHost   string
	bind           string
	allowed        []string
	allowedPorts   []int // 空默认 [443]
}

var (
	dnsNamePattern   = regexp.MustCompile(`^[a-z0-9.-]+$`)
	errHeaderTooBig  = errors.New("proxy request header too large")
	proxyEnvNameList = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY"}
)

// proxyEnvNames 是路由可能经 CredentialResolver 返回的环境变量名；档位登记时先列入 CredentialEnvNames。
func proxyEnvNames() []string { return append([]string(nil), proxyEnvNameList...) }

// validDNSHostLabels 校验域名由至少两段合法 DNS 标签构成，拒绝 IP 字面量与全数字 TLD 混淆。
func validDNSHostLabels(h string) bool {
	if h == "" || len(h) > 253 || net.ParseIP(h) != nil {
		return false
	}
	if !dnsNamePattern.MatchString(h) || strings.Contains(h, "..") ||
		strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") ||
		strings.HasPrefix(h, "-") || strings.HasSuffix(h, "-") {
		return false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
	}
	tld := labels[len(labels)-1]
	hasAlpha := false
	for i := 0; i < len(tld); i++ {
		if tld[i] >= 'a' && tld[i] <= 'z' {
			hasAlpha = true
			break
		}
	}
	return hasAlpha
}

func (r proxyRoute) effectiveScheme() string {
	if r.upstreamScheme == "" {
		return "http"
	}
	return r.upstreamScheme
}

func (r proxyRoute) upstreamURL() string {
	if r.upstreamHost == "" {
		return ""
	}
	return r.effectiveScheme() + "://" + r.upstreamHost
}

func (r proxyRoute) effectivePorts() []int {
	if len(r.allowedPorts) == 0 {
		return []int{443}
	}
	return r.allowedPorts
}

func (r proxyRoute) allowsPort(port int) bool {
	if port < 1 || port > 65535 {
		return false
	}
	return slices.Contains(r.effectivePorts(), port)
}

func (r proxyRoute) allowsHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if !validDNSHostLabels(host) {
		return false
	}
	for _, a := range r.allowed {
		if host == a || strings.HasSuffix(host, "."+a) {
			return true
		}
	}
	return false
}

func (r proxyRoute) allowsHostPort(host string, port int) bool {
	return r.allowsPort(port) && r.allowsHost(host)
}

func parseStrictPort(portStr string) (int, bool) {
	if portStr == "" {
		return 0, false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portStr {
		return 0, false
	}
	return port, true
}

func (r proxyRoute) allowsAuthority(authority string) (string, string, bool) {
	host, portStr, err := net.SplitHostPort(authority)
	if err != nil {
		return "", "", false
	}
	port, ok := parseStrictPort(portStr)
	if !ok {
		return "", "", false
	}
	host = strings.ToLower(host)
	if !r.allowsHostPort(host, port) {
		return "", "", false
	}
	return host, portStr, true
}

// normalizeProxyRoute 校验并归一化一条路由。只接受 loopback 上固定的 HTTP 上游与宿主可绑定的单播 IPv4
// （或本机 loopback），拒绝空地址、0.0.0.0、路径、userinfo 与非 http 协议。
func normalizeProxyRoute(rc ProxyRouteConfig) (proxyRoute, error) {
	bad := configErr("proxy_routes 只接受 http://127.0.0.1:PORT 的 upstream、可绑定的 IPv4 bind 与逗号分隔的 allowed_hosts")
	if !refPattern.MatchString(rc.Ref) {
		return proxyRoute{}, bad
	}
	u, err := url.Parse(rc.Upstream)
	if err != nil || u.Scheme != "http" || u.Path != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return proxyRoute{}, bad
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return proxyRoute{}, bad
	}
	if _, ok := parseStrictPort(portStr); !ok {
		return proxyRoute{}, bad
	}
	ip := net.ParseIP(rc.Bind)
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.To4() == nil && !ip.IsLoopback() {
		return proxyRoute{}, bad
	}
	var allowed []string
	for _, h := range strings.Split(rc.AllowedHosts, ",") {
		h = strings.ToLower(strings.TrimSpace(h))
		if !validDNSHostLabels(h) {
			return proxyRoute{}, bad
		}
		allowed = append(allowed, h)
	}
	if len(allowed) == 0 {
		return proxyRoute{}, bad
	}
	return proxyRoute{
		ref:            rc.Ref,
		upstreamScheme: "http",
		upstreamHost:   u.Host,
		bind:           rc.Bind,
		allowed:        allowed,
		allowedPorts:   []int{443},
	}, nil
}

// label 是可展示的非秘密路由元数据：目标域与上游主机，不含随机认证或端口。
func (r proxyRoute) label() string {
	return "经代理 " + strings.Join(r.allowed, ",") + " → " + r.upstreamHost
}

func (r proxyRoute) allowSummary() string {
	ports := r.effectivePorts()
	portStrs := make([]string, len(ports))
	for i, p := range ports {
		portStrs[i] = strconv.Itoa(p)
	}
	return strings.Join(r.allowed, ",") + ":" + strings.Join(portStrs, ",")
}

// relayOptions 控制受控 relay 的认证、HTTP 转发、并发与超时参数。
type relayOptions struct {
	maxConns        int
	requireAuth     bool
	handshakeWindow time.Duration
	idleTimeout     time.Duration
	idleCheck       time.Duration
	dial            dialFunc
}

// relay 是一次运行的临时受控代理（仅 CONNECT 与随机认证）。
// Close 关闭 listener 与全部连接（含已拨通的上游），幂等。
type relay struct {
	route           proxyRoute
	user            string
	pass            string
	ln              net.Listener
	url             string
	max             int
	requireAuth     bool
	handshakeWindow time.Duration
	idleTimeout     time.Duration
	idleCheck       time.Duration

	// ctx 随 Close 撤销，拨号与上游握手都绑定它；closing 由 mu 保护并先于 Close 的 Wait 置位，
	// 让 Accept 之后的 Add 不会晚于 Wait，也不会在处理器内部等待自己。
	ctx      context.Context
	cancel   context.CancelFunc
	dial     dialFunc
	wg       sync.WaitGroup
	closing  bool
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	closed   chan struct{}
	once     sync.Once
	slots    chan struct{}
	rejects  atomic.Int64
	tunnels  atomic.Int64
	upstream atomic.Int64
}

// dialFunc 是 relay 连接上游的方式；默认是带握手窗口超时的 DialContext，测试可替换以确定地停在拨号阶段。
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", sourceErr("random_unavailable")
	}
	return hex.EncodeToString(buf), nil
}

func defaultUpstreamDial(route proxyRoute, timeout time.Duration) dialFunc {
	baseDialer := &net.Dialer{Timeout: timeout}
	if route.effectiveScheme() == "https" {
		hostOnly, _, _ := net.SplitHostPort(route.upstreamHost)
		tlsDialer := &tls.Dialer{
			NetDialer: baseDialer,
			Config: &tls.Config{
				ServerName: hostOnly,
				MinVersion: tls.VersionTLS12,
			},
		}
		return tlsDialer.DialContext
	}
	return baseDialer.DialContext
}

// startRelay 在 bind 上监听随机端口。调用方必须负责 Close；失败时不留下任何 listener。
func startRelay(route proxyRoute) (*relay, error) { return startRelayLimit(route, relayMaxConns) }

func startRelayLimit(route proxyRoute, maxConns int) (*relay, error) {
	return startRelayDial(route, maxConns, (&net.Dialer{Timeout: relayHandshakeWindow}).DialContext)
}

func startRelayDial(route proxyRoute, maxConns int, dial dialFunc) (*relay, error) {
	return startRelayWithOptions(route, relayOptions{
		maxConns:        maxConns,
		requireAuth:     true,
		handshakeWindow: relayHandshakeWindow,
		idleTimeout:     relayIdleTimeout,
		idleCheck:       relayIdleCheck,
		dial:            dial,
	})
}

func startRelayWithOptions(route proxyRoute, opts relayOptions) (*relay, error) {
	if opts.maxConns <= 0 {
		opts.maxConns = relayMaxConns
	}
	if opts.handshakeWindow <= 0 {
		opts.handshakeWindow = relayHandshakeWindow
	}
	if opts.idleTimeout <= 0 {
		opts.idleTimeout = relayIdleTimeout
	}
	if opts.idleCheck <= 0 {
		opts.idleCheck = relayIdleCheck
	}
	if opts.dial == nil {
		opts.dial = defaultUpstreamDial(route, opts.handshakeWindow)
	}
	var user, pass string
	if opts.requireAuth {
		var err error
		user, err = randomHex(8)
		if err != nil {
			return nil, err
		}
		pass, err = randomHex(16)
		if err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(route.bind, "0"))
	if err != nil {
		return nil, sourceErr("proxy_relay_unavailable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &relay{
		route:           route,
		user:            user,
		pass:            pass,
		ln:              ln,
		max:             opts.maxConns,
		requireAuth:     opts.requireAuth,
		handshakeWindow: opts.handshakeWindow,
		idleTimeout:     opts.idleTimeout,
		idleCheck:       opts.idleCheck,
		ctx:             ctx,
		cancel:          cancel,
		dial:            opts.dial,
		conns:           map[net.Conn]struct{}{},
		closed:          make(chan struct{}),
		slots:           make(chan struct{}, opts.maxConns),
	}
	if opts.requireAuth {
		r.url = "http://" + user + ":" + pass + "@" + ln.Addr().String() + "/"
	} else {
		r.url = "http://" + ln.Addr().String()
	}
	go r.serve()
	return r, nil
}

// proxyEnv 是交给本次容器子进程的代理环境。值含随机认证，只经 CredentialResolver 的内存通道传递，
// 不进入 argv、状态、事件或日志；NO_PROXY 固定为 loopback，容器内本机 HTTP/MCP 不经代理。
func (r *relay) proxyEnv() map[string]string {
	return map[string]string{"HTTP_PROXY": r.url, "HTTPS_PROXY": r.url, "http_proxy": r.url, "https_proxy": r.url, "NO_PROXY": proxyNoProxy}
}

func (r *relay) serve() {
	for {
		conn, err := r.ln.Accept()
		if err != nil {
			if r.isClosing() {
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		// Add 必须在 closing 置位之前完成：Close 先在同一把锁下置位再 Wait，晚到的连接直接关闭。
		r.mu.Lock()
		if r.closing {
			r.mu.Unlock()
			_ = conn.Close()
			return
		}
		r.wg.Add(1)
		r.mu.Unlock()
		go func() {
			defer r.wg.Done()
			r.handle(conn)
		}()
	}
}

func (r *relay) isClosing() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closing
}

// Close 撤销 relay 的 ctx、关闭 listener 与全部活动连接（含已拨通的上游），并在 relayCloseGrace 内
// 等待处理器退出；重复调用无副作用。拨号与上游握手中的处理器随 ctx 立即返回，不再向上游发出 CONNECT。
func (r *relay) Close() {
	r.once.Do(func() {
		r.mu.Lock()
		r.closing = true
		r.mu.Unlock()
		r.cancel()
		close(r.closed)
		_ = r.ln.Close()
		r.mu.Lock()
		for c := range r.conns {
			_ = c.Close()
		}
		r.conns = map[net.Conn]struct{}{}
		r.mu.Unlock()
		done := make(chan struct{})
		go func() {
			r.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(relayCloseGrace):
		}
	})
}

func (r *relay) register(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return false
	}
	r.conns[c] = struct{}{}
	return true
}

func (r *relay) unregister(c net.Conn) {
	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

func (r *relay) connCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns)
}

func (r *relay) reply(conn net.Conn, status string) {
	_ = conn.SetWriteDeadline(time.Now().Add(r.handshakeWindow))
	_, _ = conn.Write([]byte("HTTP/1.1 " + status + "\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
}

func readHead(br *bufio.Reader, limit int) ([]byte, error) {
	var head []byte
	for total := 0; ; {
		line, isPrefix, err := br.ReadLine()
		if err != nil {
			return nil, err
		}
		total += len(line) + 2
		if isPrefix || total > limit {
			return nil, errHeaderTooBig
		}
		head = append(head, line...)
		head = append(head, '\r', '\n')
		if len(line) == 0 {
			return head, nil
		}
	}
}

// target 校验 CONNECT 的 authority：只接受白名单域或其真正子域以及允许端口。
// userinfo、路径、IP 字面量与任何非域名字符都被拒绝。
func (r *relay) target(authority string) (string, bool) {
	host, _, ok := r.route.allowsAuthority(authority)
	return host, ok
}

func (r *relay) authorized(header string) bool {
	expected := "Basic " + base64.StdEncoding.EncodeToString([]byte(r.user+":"+r.pass))
	return subtle.ConstantTimeCompare([]byte(header), []byte(expected)) == 1
}

// countingConn 记录最近一次读写时间，供空闲检查关闭隧道。
type countingConn struct {
	net.Conn
	last *atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.last.Store(time.Now().UnixNano())
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.last.Store(time.Now().UnixNano())
	}
	return n, err
}

func (c *countingConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func pump(dst io.Writer, src io.Reader, done chan<- struct{}) {
	_, _ = io.Copy(dst, src)
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	close(done)
}

func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func splitHostDefaultPort(hostport string, defaultPort int) (string, int, bool) {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" || strings.ContainsAny(hostport, " \t\r\n\x00/@\\") {
		return "", 0, false
	}
	if strings.Contains(hostport, ":") {
		h, pStr, err := net.SplitHostPort(hostport)
		if err != nil {
			return "", 0, false
		}
		p, ok := parseStrictPort(pStr)
		if !ok {
			return "", 0, false
		}
		return strings.ToLower(h), p, true
	}
	return strings.ToLower(hostport), defaultPort, true
}

func (r *relay) watchIdle(done <-chan struct{}, client, up io.Closer, last, upLast *atomic.Int64) {
	ticker := time.NewTicker(r.idleCheck)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-r.closed:
			_ = client.Close()
			_ = up.Close()
			return
		case <-ticker.C:
			if time.Since(time.Unix(0, last.Load())) > r.idleTimeout || time.Since(time.Unix(0, upLast.Load())) > r.idleTimeout {
				_ = client.Close()
				_ = up.Close()
				return
			}
		}
	}
}

func (r *relay) replyUpstreamErr(client net.Conn, err error) {
	if r.isClosing() {
		return
	}
	r.upstream.Add(1)
	if isTimeoutErr(err) {
		r.reply(client, "504 Gateway Timeout")
		return
	}
	r.reply(client, "502 Bad Gateway")
}

func (r *relay) handle(raw net.Conn) {
	defer raw.Close()
	select {
	case r.slots <- struct{}{}:
	default:
		r.rejects.Add(1)
		r.reply(raw, "503 Service Unavailable")
		return
	}
	defer func() { <-r.slots }()
	if !r.register(raw) {
		return
	}
	defer r.unregister(raw)

	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	client := &countingConn{Conn: raw, last: &last}
	_ = raw.SetDeadline(time.Now().Add(r.handshakeWindow))
	br := bufio.NewReaderSize(client, 4096)
	head, err := readHead(br, relayMaxHeaderBytes)
	if err != nil {
		r.rejects.Add(1)
		if errors.Is(err, errHeaderTooBig) {
			r.reply(client, "431 Request Header Fields Too Large")
		}
		return
	}
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(head)))
	if err != nil || req.Method != http.MethodConnect {
		r.rejects.Add(1)
		r.reply(client, "405 Method Not Allowed")
		return
	}
	// 先认证再判定目标，未认证的客户端得不到任何目标信息。
	if r.requireAuth && !r.authorized(req.Header.Get("Proxy-Authorization")) {
		r.rejects.Add(1)
		_, _ = client.Write([]byte("HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"teda\"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
		return
	}
	r.handleConnect(raw, client, br, &last, req)
}

func (r *relay) handleConnect(raw net.Conn, client *countingConn, br *bufio.Reader, last *atomic.Int64, req *http.Request) {
	host, port, ok := r.route.allowsAuthority(req.RequestURI)
	if !ok {
		r.rejects.Add(1)
		r.reply(client, "403 Forbidden")
		return
	}
	authority := net.JoinHostPort(host, port)
	dialCtx, dialCancel := context.WithTimeout(r.ctx, r.handshakeWindow)
	upRaw, err := r.dial(dialCtx, "tcp", r.route.upstreamHost)
	dialCancel()
	if err != nil {
		r.replyUpstreamErr(client, err)
		return
	}
	defer upRaw.Close()
	// 上游连上即登记：与 Close 竞争时登记失败，连接立即关闭，不再向上游发出 CONNECT。
	if !r.register(upRaw) {
		return
	}
	defer r.unregister(upRaw)
	var upLast atomic.Int64
	upLast.Store(time.Now().UnixNano())
	up := &countingConn{Conn: upRaw, last: &upLast}
	_ = upRaw.SetDeadline(time.Now().Add(r.handshakeWindow))
	// 只向上游发送固定的 CONNECT 行与 Host；客户端的任何头（含本 relay 的 Proxy-Authorization）都不转发。
	if _, err := up.Write([]byte("CONNECT " + authority + " HTTP/1.1\r\nHost: " + authority + "\r\n\r\n")); err != nil {
		r.replyUpstreamErr(client, err)
		return
	}
	ubr := bufio.NewReaderSize(up, 4096)
	resp, err := http.ReadResponse(ubr, &http.Request{Method: http.MethodConnect})
	if err != nil {
		r.replyUpstreamErr(client, err)
		return
	}
	if resp.StatusCode != http.StatusOK {
		r.upstream.Add(1)
		r.reply(client, "502 Bad Gateway")
		return
	}
	_ = raw.SetDeadline(time.Time{})
	_ = upRaw.SetDeadline(time.Time{})
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	r.tunnels.Add(1)

	done := make(chan struct{})
	defer close(done)
	go r.watchIdle(done, client, up, last, &upLast)
	// 头之后同包到达的 TLS 字节仍留在 bufio 里；以 MultiReader 保留它们再接原始连接。
	c2u := make(chan struct{})
	u2c := make(chan struct{})
	go pump(up, io.MultiReader(br, client), c2u)
	go pump(client, io.MultiReader(ubr, up), u2c)
	<-c2u
	<-u2c
}

// rawHostHeaders 从原始请求头字节中提取全部 Host 头，避免 net/http.ReadRequest 在绝对代理 URI 下
// 用 RequestURI 覆盖 req.Host 而掩盖客户端发出的冲突 Host 头（防代理走私）。
