package l2config

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"time"
)

// waitFor 在 limit 内等条件成立，用短轮询代替固定 sleep；超时即失败。
func waitFor(t *testing.T, limit time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("等待条件超时")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// holdingUpstream 收到 CONNECT 后只记录、不回应 200，保持连接直到 relay 关闭；读到 EOF 时关闭 closeSeen。
type holdingUpstream struct {
	ln        net.Listener
	closeSeen chan struct{}
	mu        sync.Mutex
	requests  int
	rest      []byte
}

func (h *holdingUpstream) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	if _, err := http.ReadRequest(br); err != nil {
		return
	}
	h.mu.Lock()
	h.requests++
	h.mu.Unlock()
	rest, _ := io.ReadAll(br)
	h.mu.Lock()
	h.rest = append(h.rest, rest...)
	h.mu.Unlock()
	close(h.closeSeen)
}

func (h *holdingUpstream) snapshot() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.requests, len(h.rest)
}

func sendConnect(t *testing.T, r *relay) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", r.ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_, _ = fmt.Fprintf(c, "CONNECT chatgpt.com:443 HTTP/1.1\r\nHost: chatgpt.com:443\r\nProxy-Authorization: %s\r\n\r\n", relayAuth(r))
	return c
}

// readToEOF 要求连接在 1s 内读到 EOF；中途的任何响应字节忽略，超时才算失败。
func readToEOF(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 512)
	for {
		_, err := c.Read(buf)
		if err == nil {
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("Close 后连接没有在 1s 内关闭")
		}
		return
	}
}

func TestRelayCloseDuringUpstreamDialCancelsDialAndLeaksNothing(t *testing.T) {
	entered := make(chan struct{})
	dialErr := make(chan error, 1)
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(entered)
		<-ctx.Done()
		dialErr <- ctx.Err()
		return nil, ctx.Err()
	}
	r, err := startRelayDial(proxyRoute{ref: DefaultProxyRef, upstreamHost: "127.0.0.1:9", bind: "127.0.0.1", allowed: []string{"chatgpt.com"}}, relayMaxConns, dial)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	before := runtime.NumGoroutine()
	_ = sendConnect(t, r)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("relay 没有进入拨号阶段")
	}
	started := time.Now()
	r.Close()
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("拨号阻塞时 Close 应立即收敛，耗时 %v", elapsed)
	}
	select {
	case err := <-dialErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("拨号应以 ctx 取消结束：%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("拨号没有随 Close 取消")
	}
	waitFor(t, 3*time.Second, func() bool { return runtime.NumGoroutine() <= before })
	if r.connCount() != 0 {
		t.Fatalf("Close 后仍登记着连接：%d", r.connCount())
	}
	ln, err := net.Listen("tcp", r.ln.Addr().String())
	if err != nil {
		t.Fatalf("Close 后端口仍被占用：%v", err)
	}
	_ = ln.Close()
}
