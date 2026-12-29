package hotmcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/privatepath"
)

const maxFrame = 128 << 10
const maxProgram = 64 << 20

func programOK(path string, st os.FileInfo) bool {
	return st.Mode().IsRegular() && st.Mode()&0111 != 0 && privatepath.NoSharedWrite(path, st) && st.Size() >= 4 && st.Size() <= maxProgram
}

// 不在工程目录运行程序。核验时把同一文件描述符读出的字节放入本次私有目录，
// 避免检查后因路径被替换而启动另一程序。仅允许主机批准的独立可执行文件。
func verifiedProgram(path, expected string, dst io.Writer) bool {

	st, err := os.Lstat(path)
	if err != nil || !programOK(path, st) {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) || !programOK(path, actual) {
		return false
	}
	// 只接受原生 ELF 或 Mach-O，拒绝脚本和宿主解释器参数。
	var header [4]byte
	if _, err := f.ReadAt(header[:], 0); err != nil {
		return false
	}
	switch string(header[:]) {
	case "\x7fELF", "\xcf\xfa\xed\xfe", "\xca\xfe\xba\xbe":
	default:
		return false
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(h, dst), io.LimitReader(f, maxProgram+1))
	return err == nil && n <= maxProgram && hex.EncodeToString(h.Sum(nil)) == expected
}

func start(ctx context.Context, p permit) (mcp.Transport, func(), error) {
	if p.transport == "http" {
		client := &http.Client{
			Timeout: 5 * time.Second, Transport: boundedHTTP{&http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16 << 10}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		return &mcp.StreamableClientTransport{Endpoint: p.address, HTTPClient: client, DisableStandaloneSSE: true, MaxRetries: -1, MaxEventSize: maxFrame}, client.CloseIdleConnections, nil
	}
	dir, err := os.MkdirTemp("", "teda-readonly-*")
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	remove := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "service")
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		remove()
		return nil, nil, ErrUnavailable
	}
	verified := verifiedProgram(p.address, p.exeHash, dst)
	if dst.Close() != nil || !verified {
		remove()
		return nil, nil, ErrDenied
	}
	cmd := exec.CommandContext(ctx, path, p.options...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "TMPDIR=" + dir, "LANG=C.UTF-8"}
	return &mcp.CommandTransport{Command: cmd, MaxLineLength: maxFrame, TerminateDuration: 200 * time.Millisecond}, remove, nil
}

type boundedHTTP struct{ *http.Transport }

func (h boundedHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := h.Transport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if response.ContentLength > maxFrame {
		response.Body.Close()
		return nil, ErrUnavailable
	}
	response.Body = struct {
		io.Reader
		io.Closer
	}{io.LimitReader(response.Body, maxFrame), response.Body}
	return response, nil
}

func invoke(ctx context.Context, p permit, args json.RawMessage, valid func() bool) (string, error) {
	arguments, ok := validatedArgs(p.tool.InputSchema, args)
	if !ok {
		return "", ErrArguments
	}
	if !valid() {
		return "", ErrDenied
	}
	transport, cleanup, err := start(ctx, p)
	if err != nil {
		return "", err
	}
	defer cleanup()
	if !valid() {
		return "", ErrDenied
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "teda-readonly", Version: "1"}, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{}, Logger: slog.New(slog.DiscardHandler),
	})
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return "", ErrUnavailable
	}
	defer session.Close()
	init := session.InitializeResult()
	if init == nil || init.ServerInfo == nil || init.ServerInfo.Name != p.implementation || init.ServerInfo.Version != p.version {
		return "", ErrDenied
	}
	catalog, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil || catalog == nil || catalog.NextCursor != "" || len(catalog.Tools) > 128 {
		return "", ErrUnavailable
	}
	found := false
	for _, t := range catalog.Tools {
		if t == nil || t.Name != p.tool.Name {
			continue
		}
		a := t.Annotations
		if found || a == nil || !a.ReadOnlyHint || a.DestructiveHint != nil && *a.DestructiveHint || a.OpenWorldHint == nil || *a.OpenWorldHint ||
			!matchesSchema(p.tool.InputSchema, t.InputSchema) {
			return "", ErrDenied
		}
		found = true
	}
	if !found || !valid() {
		return "", ErrDenied
	}
	reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: p.tool.Name, Arguments: arguments})
	if !valid() {
		return "", ErrDenied
	}
	if err != nil || reply == nil || reply.IsError || len(reply.Content) != 1 {
		return "", ErrUnavailable
	}
	text, ok := reply.Content[0].(*mcp.TextContent)
	if !ok || text == nil || !safeText(text.Text, 2048) {
		return "", ErrUnavailable
	}
	return text.Text, nil
}

// MCP client 将 schema 解码为对象，比较其语义内容，不依赖 JSON 键顺序。
func matchesSchema(want json.RawMessage, got any) bool {
	a, err := json.Marshal(got)
	if err != nil {
		return false
	}
	var m map[string]any
	if json.Unmarshal(want, &m) != nil {
		return false
	}
	b, err := json.Marshal(m)
	return err == nil && bytes.Equal(a, b)
}
