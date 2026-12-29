package knowledge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// buildCLI 构建真实的 teda 可执行文件；main 包无法被导入，stdio 入口只能经子进程二进制验证。
// 产物是产品 CLI 而非测试二进制，它不会反过来执行 go test，因此不存在测试递归。
func buildCLI(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal("构建真实 CLI 需要 go 在 PATH 中：", err)
	}
	bin := filepath.Join(t.TempDir(), "teda")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, goBin, "build", "-o", bin, "../../cmd/teda").CombinedOutput()
	if err != nil {
		t.Fatalf("构建真实 CLI 失败：%v\n%s", err, out)
	}
	return bin
}

// randomCredential 生成 24 位不透明随机凭据，只经环境变量传给子进程，任何输出都不打印它。
func randomCredential(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buf)
}

func assertNoLeak(t *testing.T, output, token string) {
	t.Helper()
	if strings.Contains(output, token) {
		t.Fatal("输出中出现了凭据值")
	}
}

func TestStdioSDKClientRealBinary(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	if _, err := InitCatalog(dir); err != nil {
		t.Fatal(err)
	}
	token := randomCredential(t)
	var stderr bytes.Buffer
	cmd := exec.Command(bin, "knowledge", "mcp", "--catalog", filepath.Join(dir, "catalog.json"))
	cmd.Env = append(os.Environ(), DefaultCredentialEnv+"="+token)
	cmd.Stderr = &stderr

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := mcp.NewClient(&mcp.Implementation{Name: "teda-stdio-client", Version: "0.1.0"},
		&mcp.ClientOptions{Logger: logger, Capabilities: &mcp.ClientCapabilities{}})
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd, TerminateDuration: 3 * time.Second},
		&mcp.ClientSessionOptions{ProtocolVersion: ProtocolVersion})
	if err != nil {
		t.Fatalf("官方 SDK 客户端经 stdio 建会话失败：%v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	if got := session.InitializeResult(); got.ProtocolVersion != ProtocolVersion || got.ServerInfo == nil || got.ServerInfo.Name != ServerName {
		t.Fatalf("握手结果不符：%#v", got)
	}
	discover, err := session.Discover(ctx, nil)
	if err != nil {
		t.Fatalf("Discover 失败：%v", err)
	}
	if discover.CacheScope != "private" || discover.TTLMs != 0 || len(discover.SupportedVersions) != 1 ||
		discover.SupportedVersions[0] != ProtocolVersion || discover.Capabilities.Tools == nil || discover.Capabilities.Logging != nil {
		t.Fatalf("Discover 结果不符：%#v", discover)
	}
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools 失败：%v", err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	if len(names) != 2 || !contains(names, ToolSearch) || !contains(names, ToolFetch) || list.CacheScope != "private" || list.TTLMs != 0 {
		t.Fatalf("ListTools 结果不符：%v %d", names, list.TTLMs)
	}

	search, err := session.CallTool(ctx, &mcp.CallToolParams{Name: ToolSearch, Arguments: map[string]any{
		"api_version": "1", "task_id": "task_stock_card", "purpose": "coding", "query": "库存提示"}})
	if err != nil || search.IsError {
		t.Fatalf("stdio 搜索失败：%v %#v", err, search)
	}
	raw, err := json.Marshal(search.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var hits SearchOutput
	if err := json.Unmarshal(raw, &hits); err != nil || len(hits.Items) == 0 {
		t.Fatalf("stdio 搜索输出无法解读：%v %s", err, raw)
	}
	hit := hits.Items[0]
	fetch, err := session.CallTool(ctx, &mcp.CallToolParams{Name: ToolFetch, Arguments: map[string]any{
		"api_version": "1", "task_id": "task_stock_card", "purpose": "coding",
		"evidence_ref": hit.EvidenceRef, "expected_digest": hit.Source.SpanDigest}})
	if err != nil || fetch.IsError {
		t.Fatalf("stdio 精读失败：%v %#v", err, fetch)
	}
	raw, err = json.Marshal(fetch.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var evidence FetchOutput
	if err := json.Unmarshal(raw, &evidence); err != nil {
		t.Fatal(err)
	}
	if evidence.EvidenceRef != hit.EvidenceRef || evidence.Text == "" || Digest([]byte(evidence.Text)) != hit.Source.SpanDigest {
		t.Fatalf("精读文本与搜索命中的片段摘要不一致：%s", raw)
	}

	if err := session.Close(); err != nil {
		t.Fatalf("关闭 stdio 会话失败：%v", err)
	}
	if code := cmd.ProcessState.ExitCode(); code != 0 {
		t.Fatalf("stdin 关闭后服务应以 0 退出，实际 %d", code)
	}
	assertNoLeak(t, stderr.String(), token)
	if !strings.Contains(stderr.String(), "server run start") {
		t.Fatal("服务日志没有写到 stderr")
	}
	t.Logf("stdio 会话：%d 个工具，搜索命中 %d 条，精读 %d 字节，子进程退出码 0", len(names), len(hits.Items), len(evidence.Text))
}

// rawRequestMeta 是 2026-07-28 每个请求都必须携带的 _meta 三元组。
const rawRequestMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"teda-stdio-raw","version":"0.1.0"},"io.modelcontextprotocol/clientCapabilities":{}}`

const (
	rawDiscover = `{"jsonrpc":"2.0","id":"discover","method":"server/discover","params":{` + rawRequestMeta + `}}`
	rawNotify   = `{"jsonrpc":"2.0","method":"server/discover","params":{` + rawRequestMeta + `}}`
	rawLegacy   = `{"jsonrpc":"2.0","id":"legacy","method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"teda-stdio-raw","version":"0.1.0"}}}`
	rawList     = `{"jsonrpc":"2.0","id":"list","method":"tools/list","params":{` + rawRequestMeta + `}}`
)

type rawMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func decodeRawLine(t *testing.T, text string) rawMessage {
	t.Helper()
	if !strings.HasSuffix(text, "\n") {
		t.Fatalf("stdout 的行缺少换行分隔：%q", text)
	}
	var msg rawMessage
	if err := json.Unmarshal([]byte(text), &msg); err != nil || msg.JSONRPC != "2.0" {
		t.Fatalf("stdout 出现非协议内容：%q", text)
	}
	return msg
}

// rawServer 用手写的换行分隔 JSON-RPC 直接驱动真实二进制，用来固定线上报文的行为。
type rawServer struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *bytes.Buffer
	lines  chan string
}

func startRaw(t *testing.T, bin, catalog string, env ...string) *rawServer {
	t.Helper()
	cmd := exec.Command(bin, "knowledge", "mcp", "--catalog", catalog)
	cmd.Env = append(os.Environ(), env...)
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(stdout)
		for {
			text, err := reader.ReadString('\n')
			if text != "" {
				lines <- text
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		for range lines {
		}
	})
	return &rawServer{cmd: cmd, stdin: stdin, stderr: stderr, lines: lines}
}

func (s *rawServer) send(t *testing.T, request string) {
	t.Helper()
	if _, err := io.WriteString(s.stdin, request+"\n"); err != nil {
		t.Fatal(err)
	}
}

func (s *rawServer) next(t *testing.T) rawMessage {
	t.Helper()
	select {
	case text, ok := <-s.lines:
		if !ok {
			t.Fatal("stdout 在返回响应前结束")
		}
		return decodeRawLine(t, text)
	case <-time.After(5 * time.Second):
		t.Fatal("5 秒内没有响应行")
	}
	return rawMessage{}
}

// finish 按 stdio 关闭约定关闭 stdin，读完剩余 stdout 并等待进程退出。
func (s *rawServer) finish(t *testing.T) ([]rawMessage, int) {
	t.Helper()
	if err := s.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(10 * time.Second)
	var rest []rawMessage
	for {
		select {
		case text, ok := <-s.lines:
			if !ok {
				return rest, s.wait(t, deadline)
			}
			rest = append(rest, decodeRawLine(t, text))
		case <-deadline:
			t.Fatal("关闭 stdin 后 stdout 未在 10 秒内结束")
		}
	}
}

func (s *rawServer) wait(t *testing.T, deadline <-chan time.Time) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		switch {
		case err == nil:
			return 0
		case errors.As(err, &exitErr):
			return exitErr.ExitCode()
		default:
			t.Fatal(err)
		}
	case <-deadline:
		t.Fatal("关闭 stdin 后进程未在期限内退出")
	}
	return -1
}

func assertDiscover(t *testing.T, msg rawMessage) {
	t.Helper()
	var result struct {
		SupportedVersions []string `json:"supportedVersions"`
	}
	if msg.ID != "discover" || msg.Error != nil || json.Unmarshal(msg.Result, &result) != nil ||
		len(result.SupportedVersions) != 1 || result.SupportedVersions[0] != ProtocolVersion {
		t.Fatalf("discover 响应不符：%+v %s", msg, msg.Result)
	}
}

func TestStdioRawWireRealBinary(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	if _, err := InitCatalog(dir); err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(dir, "catalog.json")
	token := randomCredential(t)
	credential := DefaultCredentialEnv + "=" + token

	t.Run("discover_list_then_stdin_eof", func(t *testing.T) {
		server := startRaw(t, bin, catalog, credential)
		server.send(t, rawDiscover)
		assertDiscover(t, server.next(t))
		server.send(t, rawList)
		if list := server.next(t); list.ID != "list" || list.Error != nil ||
			!strings.Contains(string(list.Result), ToolSearch) || !strings.Contains(string(list.Result), ToolFetch) {
			t.Fatalf("tools/list 响应不符：%+v", list)
		}
		if rest, code := server.finish(t); code != 0 || len(rest) != 0 {
			t.Fatalf("关闭 stdin 后退出码 %d，多余输出 %+v", code, rest)
		}
		assertNoLeak(t, server.stderr.String(), token)
	})

	// 一次性管道（请求后立即关闭 stdin）是手写探针的常见写法。官方 SDK 客户端读完响应才关闭 stdin，
	// 所以产品行为以前一个用例为准；这里只固定进程仍正常退出且 stdout 只有协议，响应条数仅作记录。
	t.Run("immediate_stdin_eof", func(t *testing.T) {
		silent := 0
		for range 20 {
			server := startRaw(t, bin, catalog, credential)
			server.send(t, rawDiscover)
			rest, code := server.finish(t)
			if code != 0 || len(rest) > 1 {
				t.Fatalf("退出码 %d，收到 %d 条响应", code, len(rest))
			}
			if len(rest) == 0 {
				silent++
			}
		}
		t.Logf("请求后立即关闭 stdin 的 20 次中，%d 次没有收到 discover 响应", silent)
	})

	t.Run("legacy_initialize_rejected", func(t *testing.T) {
		server := startRaw(t, bin, catalog, credential)
		server.send(t, rawLegacy)
		legacy := server.next(t)
		var data struct {
			Supported []string `json:"supported"`
		}
		if legacy.ID != "legacy" || legacy.Error == nil || legacy.Error.Code != mcp.CodeUnsupportedProtocolVersion ||
			json.Unmarshal(legacy.Error.Data, &data) != nil || len(data.Supported) != 1 {
			t.Fatalf("旧版 initialize 应被拒绝并声明支持版本：%+v", legacy)
		}
		server.send(t, rawDiscover)
		assertDiscover(t, server.next(t))
		if _, code := server.finish(t); code != 0 {
			t.Fatalf("退出码 %d", code)
		}
	})

	t.Run("discover_without_id_is_notification", func(t *testing.T) {
		server := startRaw(t, bin, catalog, credential)
		server.send(t, rawNotify)
		server.send(t, rawList)
		if got := server.next(t); got.ID != "list" || got.Error != nil {
			t.Fatalf("无 id 的 discover 是通知，不应有响应，实际收到 id=%q", got.ID)
		}
		if _, code := server.finish(t); code != 0 {
			t.Fatalf("退出码 %d", code)
		}
	})

	t.Run("missing_credential_fails_closed", func(t *testing.T) {
		cmd := exec.Command(bin, "knowledge", "mcp", "--catalog", catalog)
		cmd.Env = append(os.Environ(), DefaultCredentialEnv+"=")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("应退出码 1，实际 %v", err)
		}
		if stdout.Len() != 0 {
			t.Fatalf("启动失败时 stdout 必须为空：%q", stdout.String())
		}
		if !strings.Contains(stderr.String(), DefaultCredentialEnv) {
			t.Fatalf("stderr 应指出缺失的环境变量名：%s", stderr.String())
		}
	})
}
