package sessioncatalog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/session"
)

const (
	mcodeAPIPrefix        = "/minimax-desktop/api/v1"
	mcodeStreamWindow     = 256
	mcodeFrameBuffer      = 256
	mcodeDefaultTimeout   = 20 * time.Second
	mcodeDefaultBytes     = 8 << 20
	mcodeDefaultPages     = 8
	mcodeDefaultPageLimit = 20
	mcodeToolResultBytes  = 1024
)

// ErrMcodeMethodNotAllowed 表示请求不在三个只读 GET 白名单内，必须在发出前拒绝。
var ErrMcodeMethodNotAllowed = errors.New("mcode 请求不在只读白名单内")

// ErrMcodeNotFound 表示目标项目或会话不存在，与协议失败区分呈现。
var ErrMcodeNotFound = errors.New("mcode 目标不存在")

// appLineConn 是一条按行收发的连接；读取由独立协程异步推入有界通道。
type appLineConn interface {
	Send(line []byte) error
	Lines() <-chan []byte
	Close() error
}

type appProcConn struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	lines chan []byte
	done  chan struct{}
	// reader 在读取协程退出后关闭；Close 必须等它结束再 Wait，避免管道被提前关闭。
	reader  chan struct{}
	devNull *os.File
	once    sync.Once
	waitErr error
}

// dialAppProcess 启动不绑定调用方 ctx 的子进程，关闭只经 Close 有界回收。
func dialAppProcess(command []string) (appLineConn, error) {
	if len(command) == 0 {
		return nil, errors.New("未指定命令")
	}
	cmd := exec.Command(command[0], command[1:]...)
	// stderr 直接接 /dev/null 文件而不是 io.Discard：后者会让 exec 建管道并等待所有持有者关闭，
	// 孙子进程继承 stderr 时 Wait 会被拖住，关闭就无法有界返回。
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	cmd.Stderr = devNull
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = devNull.Close()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = devNull.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = devNull.Close()
		return nil, err
	}
	c := &appProcConn{cmd: cmd, stdin: stdin, devNull: devNull, lines: make(chan []byte, mcodeFrameBuffer), done: make(chan struct{}), reader: make(chan struct{})}
	go func() {
		defer close(c.lines)
		defer close(c.reader)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			select {
			case c.lines <- append([]byte(nil), line...):
			case <-c.done:
				return
			}
		}
	}()
	return c, nil
}

func (c *appProcConn) Send(line []byte) error {
	_, err := c.stdin.Write(append(append([]byte(nil), line...), '\n'))
	return err
}

func (c *appProcConn) Lines() <-chan []byte { return c.lines }

// Close 先关闭 stdin 让子进程自行退出，超时后只杀这一个子进程并回收。
// 读取协程结束只说明 stdout 已 EOF，不等于进程已退出：进程退出的等待独立有界。
// 回收只在 once 内执行一次，重复或并发 Close 不会二次 Wait。
func (c *appProcConn) Close() error {
	c.once.Do(func() {
		close(c.done)
		_ = c.stdin.Close()
		kill := func() {
			if c.cmd.Process != nil {
				_ = c.cmd.Process.Kill()
			}
		}
		// 第一段：读取协程有界结束；超时说明管道仍被占用，只能终止本进程。
		select {
		case <-c.reader:
		case <-time.After(closeGrace):
			kill()
		}
		// 第二段：进程退出有界等待，单次 Wait；超时只杀这一个子进程并真正 Wait 回收。
		waited := make(chan error, 1)
		go func() { waited <- c.cmd.Wait() }()
		select {
		case c.waitErr = <-waited:
		case <-time.After(closeGrace):
			kill()
			select {
			case c.waitErr = <-waited:
			case <-time.After(closeGrace):
				// 回收仍未完成：不再阻塞调用方，进程已收到终止信号。
			}
		}
		// 第三段：读取协程最终有界回收，避免留下孤儿协程。
		select {
		case <-c.reader:
		case <-time.After(closeGrace):
		}
		if c.devNull != nil {
			_ = c.devNull.Close()
		}
	})
	return c.waitErr
}

type appEnvelope struct {
	ID     *int            `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type appFrame struct {
	Type    string            `json:"type"`
	ID      string            `json:"id"`
	Seq     int               `json:"seq"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Payload *struct {
		Encoding string `json:"encoding"`
		Data     string `json:"data"`
	} `json:"payload"`
	Error json.RawMessage `json:"error"`
}

type mcodeAppClient struct {
	conn     appLineConn
	mu       sync.Mutex
	nextID   int
	resps    chan appEnvelope
	notes    chan appEnvelope
	maxBytes int
	// stop 关闭后读取协程立即退出并关闭两个投递通道，异常路径也能回收协程。
	stop     chan struct{}
	stopOnce sync.Once
}

func newMcodeAppClient(conn appLineConn, maxBytes int) *mcodeAppClient {
	c := &mcodeAppClient{
		conn:     conn,
		resps:    make(chan appEnvelope, 16),
		notes:    make(chan appEnvelope, mcodeFrameBuffer),
		maxBytes: maxBytes,
		stop:     make(chan struct{}),
	}
	go c.read()
	return c
}

// close 停止读取协程；投递通道只由 read 关闭，避免并发关闭。
func (c *mcodeAppClient) close() {
	c.stopOnce.Do(func() {
		if c.stop != nil {
			close(c.stop)
		}
	})
}

func (c *mcodeAppClient) read() {
	defer close(c.resps)
	defer close(c.notes)
	for {
		select {
		case <-c.stop:
			return
		case line, ok := <-c.conn.Lines():
			if !ok {
				return
			}
			var env appEnvelope
			if err := json.Unmarshal(line, &env); err != nil {
				// 非法行无法归属到任何帧；缺帧由 collect 的序号连续性校验兜住。
				continue
			}
			target := c.notes
			if env.ID != nil && env.Method == "" {
				target = c.resps
			}
			// 队列满时阻塞等待消费，绝不静默丢帧；停止时由 stop 退出。
			select {
			case target <- env:
			case <-c.stop:
				return
			}
		}
	}
}

func (c *mcodeAppClient) send(method string, params any, id *int) error {
	payload, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.Send(payload)
}

func (c *mcodeAppClient) rpc(ctx context.Context, method string, params any, result any) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	if err := c.send(method, params, &id); err != nil {
		return fmt.Errorf("发送 %s 失败：%w", method, err)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case env, ok := <-c.resps:
			if !ok {
				return fmt.Errorf("%s 没有响应：子进程已退出", method)
			}
			if env.ID == nil || *env.ID != id {
				continue
			}
			return takeResponse(method, env, result)
		}
	}
}

func takeResponse(method string, env appEnvelope, result any) error {
	if env.Error != nil {
		return fmt.Errorf("%s 返回错误：%s", method, env.Error.Message)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(env.Result, result)
}

func (c *mcodeAppClient) initialize(ctx context.Context) error {
	var result struct {
		ProtocolVersion int `json:"protocolVersion"`
		Capabilities    struct {
			DesktopService struct {
				TransportProtocolVersion int `json:"transportProtocolVersion"`
			} `json:"desktopService"`
		} `json:"capabilities"`
	}
	if err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": "teda-readonly", "version": "0.1.0"},
		"capabilities":    map[string]any{"desktopService": map[string]any{"transportProtocolVersion": 2}},
	}, &result); err != nil {
		return err
	}
	if result.ProtocolVersion != 1 {
		return fmt.Errorf("mcode 协议版本是 %d，不是预期的 1", result.ProtocolVersion)
	}
	if result.Capabilities.DesktopService.TransportProtocolVersion != 2 {
		return errors.New("mcode 未声明 desktopService.transportProtocolVersion 2")
	}
	return c.send("initialized", map[string]any{}, nil)
}

// get 只发一个白名单 GET；accepted 只是受理，业务内容必须由后续帧拼完才算完成。
func (c *mcodeAppClient) get(ctx context.Context, method, requestID, rawURL string) ([]byte, error) {
	if method != "GET" {
		return nil, fmt.Errorf("%w：%s", ErrMcodeMethodNotAllowed, method)
	}
	if err := validateMcodeGET(rawURL); err != nil {
		return nil, err
	}
	var accepted struct {
		Accepted  bool   `json:"accepted"`
		RequestID string `json:"requestId"`
	}
	frame := map[string]any{
		"type": "request", "id": requestID, "method": "GET",
		"url": rawURL, "headers": map[string]string{}, "streamWindow": mcodeStreamWindow,
	}
	if err := c.rpc(ctx, "desktopService/transport", map[string]any{"frame": frame}, &accepted); err != nil {
		return nil, err
	}
	if !accepted.Accepted {
		return nil, fmt.Errorf("mcode 未受理只读请求 %s", requestID)
	}
	if accepted.RequestID != "" && accepted.RequestID != requestID {
		return nil, fmt.Errorf("mcode 受理的请求 ID 是 %s，不是 %s", accepted.RequestID, requestID)
	}
	return c.collect(ctx, requestID, rawURL)
}

func (c *mcodeAppClient) collect(ctx context.Context, requestID, rawURL string) ([]byte, error) {
	var body bytes.Buffer
	started := false
	lastSeq := -1
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case env, ok := <-c.notes:
			if !ok {
				return nil, errors.New("子进程已退出，读取中断")
			}
			if env.Method != "desktopService/transport" {
				continue
			}
			var params struct {
				Frame appFrame `json:"frame"`
			}
			if err := json.Unmarshal(env.Params, &params); err != nil {
				continue
			}
			f := params.Frame
			if f.ID != requestID {
				continue
			}
			if lastSeq >= 0 && f.Seq != lastSeq+1 {
				return nil, fmt.Errorf("帧序号必须连续，期望 %d，收到 %d（请求 %s）", lastSeq+1, f.Seq, requestID)
			}
			lastSeq = f.Seq
			switch f.Type {
			case "response-start":
				if started {
					return nil, errors.New("同一请求出现两个 response-start")
				}
				started = true
				if f.Status == 404 {
					return nil, fmt.Errorf("%w：%s", ErrMcodeNotFound, rawURL)
				}
				if f.Status != 200 {
					return nil, fmt.Errorf("只读请求 %s 返回状态 %d", rawURL, f.Status)
				}
			case "stream-chunk":
				if !started {
					return nil, errors.New("stream-chunk 出现在 response-start 之前")
				}
				if f.Payload == nil || f.Payload.Encoding != "base64" {
					return nil, errors.New("stream-chunk 缺少 base64 载荷")
				}
				chunk, err := base64.StdEncoding.DecodeString(f.Payload.Data)
				if err != nil {
					return nil, fmt.Errorf("stream-chunk base64 解码失败：%w", err)
				}
				if body.Len()+len(chunk) > c.maxBytes {
					return nil, fmt.Errorf("响应超过 %d 字节预算", c.maxBytes)
				}
				body.Write(chunk)
			case "stream-done":
				if !started {
					return nil, errors.New("stream-done 出现在 response-start 之前")
				}
				return body.Bytes(), nil
			case "stream-error":
				return nil, fmt.Errorf("mcode 流式错误：%s", strings.TrimSpace(string(f.Error)))
			default:
				return nil, fmt.Errorf("未知帧类型 %q", f.Type)
			}
		}
	}
}

// validateMcodeGET 只放行 project/sessions、session/<id>、session/<id>/message 三个路径。
// 校验在解码后的路径段上进行：编码斜杠、反斜杠、点段与多重编码一律拒绝，
// 避免服务端二次解码后逃逸出只读白名单。
func validateMcodeGET(rawURL string) error {
	reject := func(reason string) error {
		return fmt.Errorf("%w：%s（%s）", ErrMcodeMethodNotAllowed, rawURL, reason)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return reject("URL 无法解析")
	}
	if u.Scheme != "" || u.Host != "" || !strings.HasPrefix(u.EscapedPath(), mcodeAPIPrefix+"/") {
		return reject("必须是无主机的 API 相对路径")
	}
	raw := strings.Split(strings.TrimPrefix(u.EscapedPath(), mcodeAPIPrefix+"/"), "/")
	segments := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "" || seg == "." || seg == ".." {
			return reject("路径段非法")
		}
		decoded, err := url.PathUnescape(seg)
		if err != nil {
			return reject("路径段无法解码")
		}
		if decoded == "" || decoded == "." || decoded == ".." {
			return reject("解码后路径段非法")
		}
		if strings.ContainsAny(decoded, "/\\\x00") {
			return reject("解码后路径段含分隔符")
		}
		if strings.Contains(decoded, "%") {
			return reject("路径段存在多重编码")
		}
		segments = append(segments, decoded)
	}
	query := u.Query()
	var allowed map[string]bool
	switch {
	case len(segments) == 2 && segments[0] == "project" && segments[1] == "sessions":
		if query.Get("workspace_dir") == "" {
			return reject("缺少 workspace_dir")
		}
		allowed = map[string]bool{"workspace_dir": true, "limit": true}
	case len(segments) == 2 && segments[0] == "session":
		if !isMcodeSessionID(segments[1]) {
			return reject("会话 ID 非法")
		}
		allowed = map[string]bool{"include_side_chats": true}
	case len(segments) == 3 && segments[0] == "session" && segments[2] == "message":
		if !isMcodeSessionID(segments[1]) {
			return reject("会话 ID 非法")
		}
		allowed = map[string]bool{"limit": true, "include_attachment_read_urls": true, "tool_result_inline_bytes": true, "before": true}
	default:
		return reject("不在三个只读路径内")
	}
	for key := range query {
		if !allowed[key] {
			return reject("查询字段不在只读白名单内")
		}
	}
	return nil
}

// isMcodeSessionID 只接受单一受控 ID：字母数字、下划线、连字符与点，且不以点开头。
func isMcodeSessionID(id string) bool {
	if id == "" || len(id) > 128 || strings.HasPrefix(id, ".") {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_' || r == '-' || r == '.':
		default:
			return false
		}
	}
	return true
}

func mcodeSessionsURL(cwd string, limit int) string {
	q := url.Values{}
	q.Set("workspace_dir", cwd)
	q.Set("limit", strconv.Itoa(limit))
	return mcodeAPIPrefix + "/project/sessions?" + q.Encode()
}

func mcodeSessionURL(id string) string {
	return mcodeAPIPrefix + "/session/" + url.PathEscape(id) + "?include_side_chats=false"
}

func mcodeMessagesURL(id string, limit int, before string) string {
	q := url.Values{}
	q.Set("limit", strconv.Itoa(limit))
	q.Set("include_attachment_read_urls", "false")
	q.Set("tool_result_inline_bytes", strconv.Itoa(mcodeToolResultBytes))
	if before != "" {
		q.Set("before", before)
	}
	return mcodeAPIPrefix + "/session/" + url.PathEscape(id) + "/message?" + q.Encode()
}

// mcodeSessionInfo 是列表与元数据接口共用的会话字段。
type mcodeSessionInfo struct {
	SessionID    string          `json:"session_id"`
	WorkspaceDir string          `json:"workspace_dir"`
	Title        string          `json:"title"`
	UpdatedAt    json.RawMessage `json:"updated_at"`
}

// McodeApp 通过 mcode app-server 桌面只读通道列举与打开会话。
// 每次调用都新起一个子进程并在返回前回收，不调用 load、resume、activate 或 prompt。
type McodeApp struct {
	Command   []string
	Timeout   time.Duration
	MaxBytes  int
	MaxPages  int
	PageLimit int

	dial func(command []string) (appLineConn, error)
}

func (p *McodeApp) Name() string { return "mcode" }

func (p *McodeApp) Note() string { return "" }

func (p *McodeApp) command(cwd string) []string {
	base := p.Command
	if len(base) == 0 {
		base = []string{"mcode"}
	}
	return append(append([]string{}, base...), "app-server", "--stdio", "--workspace", cwd, "--auth-mode", "desktop")
}

func (p *McodeApp) connect(ctx context.Context, cwd string) (*mcodeAppClient, error) {
	dial := p.dial
	if dial == nil {
		dial = dialAppProcess
	}
	maxBytes := p.MaxBytes
	if maxBytes <= 0 {
		maxBytes = mcodeDefaultBytes
	}
	conn, err := dial(p.command(cwd))
	if err != nil {
		return nil, fmt.Errorf("无法启动 mcode app-server：%w", err)
	}
	client := newMcodeAppClient(conn, maxBytes)
	if err := client.initialize(ctx); err != nil {
		client.close()
		_ = conn.Close()
		return nil, err
	}
	return client, nil
}

func (p *McodeApp) List(ctx context.Context, cwd string) ([]Entry, error) {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = mcodeDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, err := p.connect(ctx, cwd)
	if err != nil {
		return nil, err
	}
	defer client.close()
	defer client.conn.Close()

	limit := p.PageLimit
	if limit <= 0 {
		limit = mcodeDefaultPageLimit
	}
	raw, err := client.get(ctx, "GET", "list-sessions", mcodeSessionsURL(cwd, limit))
	if errors.Is(err, ErrMcodeNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var payload struct {
		Sessions []struct {
			Session mcodeSessionInfo `json:"session"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("mcode 会话列表不是合法 JSON：%w", err)
	}
	entries := make([]Entry, 0, len(payload.Sessions))
	for _, item := range payload.Sessions {
		id := strings.TrimSpace(item.Session.SessionID)
		if id == "" {
			continue
		}
		entries = append(entries, Entry{
			Provider:  p.Name(),
			ID:        sanitize(id, MaxTitleRunes),
			Title:     sanitize(firstNonEmpty(item.Session.Title, id), MaxTitleRunes),
			CWD:       sanitize(item.Session.WorkspaceDir, MaxTitleRunes),
			Path:      "mcode://session/" + id,
			UpdatedAt: parseTime(item.Session.UpdatedAt),
			Openable:  true,
		})
	}
	return entries, nil
}

// Open 重新核对会话所属目录后分页读取消息，返回冻结快照。
func (p *McodeApp) Open(ctx context.Context, cwd, id string) (*session.Snapshot, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("缺少 mcode 会话 ID")
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = mcodeDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, err := p.connect(ctx, cwd)
	if err != nil {
		return nil, err
	}
	defer client.close()
	defer client.conn.Close()

	meta, err := p.meta(ctx, client, cwd, id)
	if err != nil {
		return nil, err
	}
	msgs, gaps, err := p.messages(ctx, client, id)
	if err != nil {
		return nil, err
	}
	return session.FromMcodeMessages(meta, msgs, gaps), nil
}

func (p *McodeApp) meta(ctx context.Context, client *mcodeAppClient, cwd, id string) (session.McodeMeta, error) {
	raw, err := client.get(ctx, "GET", "session-meta", mcodeSessionURL(id))
	if err != nil {
		return session.McodeMeta{}, err
	}
	var payload struct {
		Session mcodeSessionInfo `json:"session"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return session.McodeMeta{}, fmt.Errorf("mcode 会话元数据不是合法 JSON：%w", err)
	}
	if payload.Session.SessionID != "" && payload.Session.SessionID != id {
		return session.McodeMeta{}, fmt.Errorf("mcode 返回的会话 ID 是 %s，不是请求的 %s", payload.Session.SessionID, id)
	}
	if payload.Session.WorkspaceDir == "" || filepath.Clean(payload.Session.WorkspaceDir) != filepath.Clean(cwd) {
		return session.McodeMeta{}, fmt.Errorf("会话属于 %s，不是当前项目 %s，拒绝打开", payload.Session.WorkspaceDir, cwd)
	}
	return session.McodeMeta{
		SessionID:    id,
		WorkspaceDir: payload.Session.WorkspaceDir,
		Title:        payload.Session.Title,
	}, nil
}

func (p *McodeApp) messages(ctx context.Context, client *mcodeAppClient, id string) ([]session.McodeMessage, []string, error) {
	limit := p.PageLimit
	if limit <= 0 {
		limit = mcodeDefaultPageLimit
	}
	maxPages := p.MaxPages
	if maxPages <= 0 {
		maxPages = mcodeDefaultPages
	}
	var pages [][]session.McodeMessage
	gaps := []string{}
	cursor := ""
	seen := map[string]bool{}
	seenMsg := map[string]bool{}
	total := 0
	budget := client.maxBytes
	for page := 0; page < maxPages; page++ {
		raw, err := client.get(ctx, "GET", "session-messages-"+strconv.Itoa(page), mcodeMessagesURL(id, limit, cursor))
		if err != nil {
			return nil, nil, err
		}
		msgs, pageGaps, err := session.DecodeMcodeMessages(raw)
		if err != nil {
			return nil, nil, err
		}
		// 较早的一页整体前插，保证因果顺序，不按 timestamp 重排。
		pages = append([][]session.McodeMessage{msgs}, pages...)
		gaps = append(gaps, pageGaps...)
		total += len(raw)
		var nav struct {
			NextCursor string `json:"next_cursor"`
			HasMore    bool   `json:"has_more"`
		}
		if err := json.Unmarshal(raw, &nav); err != nil {
			return nil, nil, fmt.Errorf("mcode 消息分页字段不是合法 JSON：%w", err)
		}
		repeated := false
		for _, m := range msgs {
			if m.MsgID == "" {
				continue
			}
			if seenMsg[m.MsgID] {
				repeated = true
			}
			seenMsg[m.MsgID] = true
		}
		if repeated {
			gaps = append(gaps, "分页出现重复消息，更早消息可能未读取")
			break
		}
		if !nav.HasMore {
			break
		}
		if nav.NextCursor == "" {
			gaps = append(gaps, "还有更早消息但响应没有游标，未继续读取")
			break
		}
		if seen[nav.NextCursor] {
			gaps = append(gaps, "分页游标重复，更早消息未继续读取")
			break
		}
		if total > budget {
			gaps = append(gaps, fmt.Sprintf("累计响应超过 %d 字节预算，更早消息未读取", budget))
			break
		}
		seen[nav.NextCursor] = true
		cursor = nav.NextCursor
		if page == maxPages-1 {
			gaps = append(gaps, fmt.Sprintf("分页达到上限 %d 页，更早消息未读取", maxPages))
		}
	}
	flat := make([]session.McodeMessage, 0, len(pages)*limit)
	for _, page := range pages {
		flat = append(flat, page...)
	}
	return flat, gaps, nil
}
