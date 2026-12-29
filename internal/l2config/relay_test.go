package l2config

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// echoOrigin 是本地回显服务，充当白名单域在测试里的真实目的地。
func echoOrigin(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						_, _ = c.Write(buf[:n])
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

type upstreamRecord struct {
	authority string
	host      string
	proxyAuth string
	headers   []string
}

// fakeUpstream 记录 relay 发来的 CONNECT 请求，并把任何目标接到 origin，不访问外网。
type fakeUpstream struct {
	ln     net.Listener
	origin string
	status int
	mu     sync.Mutex
	recs   []upstreamRecord
}

func startFakeUpstream(t *testing.T, origin string, status int) *fakeUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeUpstream{ln: ln, origin: origin, status: status}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeUpstream) addr() string { return f.ln.Addr().String() }

func (f *fakeUpstream) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	var headers []string
	for k := range req.Header {
		headers = append(headers, k)
	}
	f.mu.Lock()
	f.recs = append(f.recs, upstreamRecord{authority: req.RequestURI, host: req.Host, proxyAuth: req.Header.Get("Proxy-Authorization"), headers: headers})
	f.mu.Unlock()
	if f.status != http.StatusOK {
		fmt.Fprintf(c, "HTTP/1.1 %d Upstream\r\nContent-Length: 0\r\n\r\n", f.status)
		return
	}
	up, err := net.Dial("tcp", f.origin)
	if err != nil {
		return
	}
	defer up.Close()
	_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	go func() { _, _ = io.Copy(up, io.MultiReader(br, c)) }()
	_, _ = io.Copy(c, up)
}

func (f *fakeUpstream) records() []upstreamRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]upstreamRecord(nil), f.recs...)
}

func testRoute(f *fakeUpstream) proxyRoute {
	return proxyRoute{ref: DefaultProxyRef, upstreamHost: f.addr(), bind: "127.0.0.1", allowed: []string{"chatgpt.com", "openai.com"}}
}

func relayAuth(r *relay) string {
	u, _ := url.Parse(r.url)
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.String()))
}

// connect 发送 CONNECT 并把 extra 同包紧跟在头之后，返回客户端侧 reader 与响应状态。
func connect(t *testing.T, r *relay, authority, auth string, extra []byte) (*bufio.Reader, net.Conn, int) {
	t.Helper()
	c, err := net.DialTimeout("tcp", r.ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\nX-Client-Extra: v\r\n\r\n", authority, authority, auth)
	if len(extra) > 0 {
		_, _ = c.Write(extra)
	}
	br := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("relay 未响应：%v", err)
	}
	return br, c, resp.StatusCode
}

func TestRelayRejectsForeignAuthPortsMethodsAndMalformedAuthority(t *testing.T) {
	origin := echoOrigin(t)
	fu := startFakeUpstream(t, origin, http.StatusOK)
	r, err := startRelay(testRoute(fu))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	auth := relayAuth(r)
	cases := []struct {
		authority, auth string
		want            int
	}{
		{"chatgpt.com:443", "Basic dGVkYTp3cm9uZw==", http.StatusProxyAuthRequired},
		{"evilchatgpt.com:443", auth, http.StatusForbidden},
		{"chatgpt.com.evil.test:443", auth, http.StatusForbidden},
		{"chatgpt.com:8443", auth, http.StatusForbidden},
		{"user@chatgpt.com:443", auth, http.StatusForbidden},
		{"chatgpt.com:443/path", auth, http.StatusForbidden},
		{"openai.com", auth, http.StatusForbidden},
	}
	for _, tc := range cases {
		_, c, status := connect(t, r, tc.authority, tc.auth, nil)
		if status != tc.want {
			t.Fatalf("%s 应得到 %d，得到 %d", tc.authority, tc.want, status)
		}
		_ = c.Close()
	}
	c, err := net.Dial("tcp", r.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(c, "GET http://chatgpt.com/ HTTP/1.1\r\nHost: chatgpt.com\r\nProxy-Authorization: %s\r\n\r\n", auth)
	br := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("非 CONNECT 应被拒绝：%v %v", resp, err)
	}
	_ = c.Close()
	if n := len(fu.records()); n != 0 {
		t.Fatalf("被拒绝的请求不得到达上游，上游收到 %d 条", n)
	}
}

func TestRelayCloseIsIdempotentAndReleasesListenerAndConnections(t *testing.T) {
	origin := echoOrigin(t)
	fu := startFakeUpstream(t, origin, http.StatusOK)
	r, err := startRelay(testRoute(fu))
	if err != nil {
		t.Fatal(err)
	}
	br, c, status := connect(t, r, "chatgpt.com:443", relayAuth(r), nil)
	if status != http.StatusOK {
		t.Fatalf("隧道应建立，得到 %d", status)
	}
	_, _ = c.Write([]byte("x"))
	buf := make([]byte, 1)
	_, _ = br.Read(buf)
	r.Close()
	r.Close()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := br.Read(buf); err == nil {
		t.Fatal("Close 后活动连接应被关闭")
	}
	ln, err := net.Listen("tcp", r.ln.Addr().String())
	if err != nil {
		t.Fatalf("Close 后端口仍被占用，listener 未释放：%v", err)
	}
	_ = ln.Close()
}

func TestProbeStartsNoListenerAndConcurrentResolveCancelClosesRelays(t *testing.T) {
	syntheticHome(t)
	origin := echoOrigin(t)
	fu := startFakeUpstream(t, origin, http.StatusOK)
	b := NewBroker()
	profiles, err := b.Profiles(&Config{Isolation: IsolationDocker,
		Profiles:    []ProfileConfig{{Ref: "codex", Agent: AgentCodex, Model: "gpt-test", ModelRef: "gpt-test", ProxyRoute: DefaultProxyRef}},
		ProxyRoutes: []ProxyRouteConfig{{Ref: DefaultProxyRef, Upstream: "http://" + fu.addr(), Bind: "127.0.0.1", AllowedHosts: DefaultProxyAllowedHosts}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.relayCount() != 0 {
		t.Fatal("Profiles 不得启动 listener")
	}
	if err := b.Probe("codex"); err != nil || b.relayCount() != 0 {
		t.Fatalf("Probe 只做纯解析：%v relays=%d", err, b.relayCount())
	}
	profile := profiles[0].Runtime
	if !strings.Contains(profiles[0].Destination, "chatgpt.com,openai.com") || strings.Contains(profiles[0].Destination, "@") {
		t.Fatalf("目的地应只展示非秘密路由元数据：%s", profiles[0].Destination)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	addrs := make([]string, 2)
	for i := range addrs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			vals, err := b.Resolve(ctx, profile)
			if err != nil {
				t.Errorf("Resolve 失败：%v", err)
				return
			}
			for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
				if vals[k] != vals["HTTPS_PROXY"] {
					t.Errorf("代理变量不一致：%s", k)
				}
			}
			u, err := url.Parse(vals["HTTPS_PROXY"])
			if err != nil || u.User == nil {
				t.Errorf("代理 URL 应含随机认证：%v", err)
				return
			}
			if pw, ok := u.User.Password(); !ok || pw == "" {
				t.Errorf("代理 URL 应含随机认证：%v", err)
				return
			}
			addrs[i] = u.Host
		}(i)
	}
	wg.Wait()
	if addrs[0] == "" || addrs[0] == addrs[1] || b.relayCount() != 2 {
		t.Fatalf("两次 Resolve 应各得独立 relay：%v relays=%d", addrs, b.relayCount())
	}
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for b.relayCount() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if b.relayCount() != 0 {
		t.Fatal("runCtx 取消后 relay 未释放")
	}
	for _, addr := range addrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("取消后端口 %s 仍被占用：%v", addr, err)
		}
		_ = ln.Close()
	}
	b.Close()
	b.Close()
	if _, err := b.Resolve(t.Context(), profile); err == nil || b.relayCount() != 0 {
		t.Fatalf("Broker 关闭后不得新建 relay：%v %d", err, b.relayCount())
	}
	fresh := NewBroker()
	if _, err := fresh.Profiles(&Config{Isolation: IsolationDocker,
		Profiles:    []ProfileConfig{{Ref: "codex", Agent: AgentCodex, Model: "gpt-test", ModelRef: "gpt-test", ProxyRoute: DefaultProxyRef}},
		ProxyRoutes: []ProxyRouteConfig{{Ref: DefaultProxyRef, Upstream: "http://" + fu.addr(), Bind: "127.0.0.1", AllowedHosts: DefaultProxyAllowedHosts}},
	}); err != nil {
		t.Fatal(err)
	}
	canceled, cancel2 := context.WithCancel(t.Context())
	cancel2()
	if _, err := fresh.Resolve(canceled, profile); err == nil || fresh.relayCount() != 0 {
		t.Fatalf("已取消的 runCtx 不得留下 relay：%v %d", err, fresh.relayCount())
	}
	digests := map[string]bool{}
	for i := 0; i < 2; i++ {
		if _, err := fresh.Resolve(t.Context(), profile); err != nil {
			t.Fatal(err)
		}
		items, err := fresh.Profiles(&Config{Isolation: IsolationDocker,
			Profiles:    []ProfileConfig{{Ref: "codex", Agent: AgentCodex, Model: "gpt-test", ModelRef: "gpt-test", ProxyRoute: DefaultProxyRef}},
			ProxyRoutes: []ProxyRouteConfig{{Ref: DefaultProxyRef, Upstream: "http://" + fu.addr(), Bind: "127.0.0.1", AllowedHosts: DefaultProxyAllowedHosts}},
		})
		if err != nil {
			t.Fatal(err)
		}
		digests[items[0].Runtime.Digest] = true
	}
	if len(digests) != 1 {
		t.Fatal("随机 relay 端口与认证改变了登记摘要")
	}
}
