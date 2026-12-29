package execution

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
)

var ErrProtocol = errors.New("execution: acp protocol error")

// strictReader 是 agent 输出进入 SDK 之前的入站 guard。SDK 对坏 JSON、批量与非法 envelope 只回
// 协议错误并继续读取，不符合本包的 fail-close，所以 NDJSON 边界、单帧与累计预算、JSON-RPC 2.0
// envelope 都在这里校验，任何违规都作为读错误终止 SDK 的接收循环。本 guard 不关联请求 ID。
type strictReader struct {
	src        io.ReadCloser
	br         *bufio.Reader
	frameLimit int
	totalLimit int64
	eofGate    *promptEOFGate

	mu      sync.Mutex
	total   int64
	cause   error
	pending []byte
}

func newStrictReader(src io.ReadCloser, frameLimit int, totalLimit int64) *strictReader {
	return &strictReader{src: src, br: bufio.NewReaderSize(src, 64*1024), frameLimit: frameLimit, totalLimit: totalLimit}
}

// promptEOFGate 协调单次 session/prompt 响应与紧随其后的对端 EOF：
// 当对端发完尾部 session/update 通知与 session/prompt 响应后立刻退出时，
// 延迟放行底层 io.EOF，直到 SDK 完成响应前的通知排空并从 prompt 返回，
// 避免接收循环抢先 shutdown(ErrPeerClosed) 丢弃队列中最后几条通知。
// 若对端未发送匹配该 session/prompt 请求 ID 的响应即退出（如崩溃失联），则立即放行 io.EOF。
type promptEOFGate struct {
	mu          sync.Mutex
	promptID    string
	matchedResp bool
	released    bool
	releaseCh   chan struct{}
}

func newPromptEOFGate() *promptEOFGate {
	return &promptEOFGate{releaseCh: make(chan struct{})}
}

func (g *promptEOFGate) noteOutboundFrame(data []byte) {
	if g == nil {
		return
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return
	}
	var frame struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	if json.Unmarshal(trimmed, &frame) != nil || frame.Method != "session/prompt" || len(frame.ID) == 0 {
		return
	}
	key, ok := canonicalEnvelopeID(frame.ID)
	if !ok {
		return
	}
	g.mu.Lock()
	g.promptID = key
	g.mu.Unlock()
}

func (g *promptEOFGate) noteInboundResponse(idKey string) {
	if g == nil || idKey == "" {
		return
	}
	g.mu.Lock()
	if g.promptID != "" && idKey == g.promptID {
		g.matchedResp = true
	}
	g.mu.Unlock()
}

func (g *promptEOFGate) waitBeforeEOF() {
	if g == nil {
		return
	}
	g.mu.Lock()
	shouldWait := g.matchedResp && !g.released
	ch := g.releaseCh
	g.mu.Unlock()
	if shouldWait {
		<-ch
	}
}

func (g *promptEOFGate) release() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if !g.released {
		g.released = true
		close(g.releaseCh)
	}
	g.mu.Unlock()
}

func (s *strictReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	pending, cause := s.pending, s.cause
	s.pending = nil
	s.mu.Unlock()
	if cause != nil {
		return 0, cause
	}
	if len(pending) > 0 {
		n := copy(p, pending)
		s.stash(pending[n:])
		return n, nil
	}
	frame, err := s.nextFrame()
	if err != nil {
		return 0, s.fail(err)
	}
	n := copy(p, frame)
	s.stash(frame[n:])
	return n, nil
}

func (s *strictReader) stash(rest []byte) {
	if len(rest) == 0 {
		return
	}
	s.mu.Lock()
	s.pending = append([]byte(nil), rest...)
	s.mu.Unlock()
}

func (s *strictReader) fail(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cause == nil {
		s.cause = err
	}
	return s.cause
}

// nextFrame 读取并校验一帧，返回含换行符的完整行。空行与纯空白行跳过，但同样计入累计预算。
func (s *strictReader) nextFrame() ([]byte, error) {
	for {
		var buf []byte
		for {
			chunk, err := s.br.ReadSlice('\n')
			if len(buf)+len(chunk) > s.frameLimit {
				return nil, fmt.Errorf("%w: frame exceeds %d bytes (config: %s)", ErrProtocol, s.frameLimit, diagKeyFrameLimit)
			}
			buf = append(buf, chunk...)
			if err == nil {
				break
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if errors.Is(err, io.EOF) {
				if len(bytes.TrimSpace(buf)) == 0 {
					s.eofGate.waitBeforeEOF()
					return nil, io.EOF
				}
				return nil, fmt.Errorf("%w: truncated frame at EOF", ErrProtocol)
			}
			return nil, err
		}
		// 所有消费的 wire 字节都计入总预算：纯空白流不能靠跳过空行绕过 64MiB 上限。
		s.mu.Lock()
		s.total += int64(len(buf))
		over := s.total > s.totalLimit
		s.mu.Unlock()
		if over {
			return nil, fmt.Errorf("%w: total stream exceeds %d bytes (config: %s)", ErrProtocol, s.totalLimit, diagKeyTotalByteLimit)
		}
		if len(bytes.TrimSpace(buf)) == 0 {
			continue
		}
		respID, err := checkEnvelopeWithResponseID(bytes.TrimSpace(buf))
		if err != nil {
			return nil, err
		}
		if respID != "" {
			s.eofGate.noteInboundResponse(respID)
		}
		return buf, nil
	}
}

// Close 解除阻塞读取并让 SDK 的关闭路径收口；幂等。
func (s *strictReader) Close() error {
	s.eofGate.release()
	return s.src.Close()
}

func canonicalEnvelopeID(raw json.RawMessage) (string, bool) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", false
	}
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return "", false
		}
		return fmt.Sprintf("n:%.0f", n), true
	case string:
		return "s:" + n, true
	default:
		return "", false
	}
}

// checkEnvelope 校验单个 JSON-RPC 2.0 对象帧的形状。响应 ID 是否属于在途请求由 SDK 判断。
func checkEnvelope(frame []byte) error {
	_, err := checkEnvelopeWithResponseID(frame)
	return err
}

// checkEnvelopeWithResponseID 校验单个 JSON-RPC 2.0 对象帧的形状；若是合法响应帧则返回其规范 ID 键，
// 供 promptEOFGate 在对端紧随响应退出时等待通知排空。
func checkEnvelopeWithResponseID(frame []byte) (string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(frame, &fields); err != nil {
		return "", fmt.Errorf("%w: frame is not a JSON object", ErrProtocol)
	}
	if string(bytes.TrimSpace(fields["jsonrpc"])) != `"2.0"` {
		return "", fmt.Errorf("%w: jsonrpc must be 2.0", ErrProtocol)
	}
	id, hasID := fields["id"]
	var idKey string
	if hasID {
		var ok bool
		idKey, ok = canonicalEnvelopeID(id)
		if !ok {
			return "", fmt.Errorf("%w: id must be an integer or string", ErrProtocol)
		}
	}
	_, hasMethod := fields["method"]
	var method string
	if hasMethod {
		if json.Unmarshal(fields["method"], &method) != nil {
			return "", fmt.Errorf("%w: method must be a string", ErrProtocol)
		}
	}
	_, hasResult := fields["result"]
	rpcErr, hasError := fields["error"]
	switch {
	case hasMethod && method != "":
		if hasResult || hasError {
			return "", fmt.Errorf("%w: request carries result or error", ErrProtocol)
		}
		if params, ok := fields["params"]; ok && !json.Valid(params) {
			return "", fmt.Errorf("%w: invalid params", ErrProtocol)
		}
		return "", nil
	case hasID:
		if !hasResult && !hasError {
			return "", fmt.Errorf("%w: response without result or error", ErrProtocol)
		}
		if hasError {
			var e struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(rpcErr, &e) != nil || len(e.Message) > 4096 {
				return "", fmt.Errorf("%w: error message too long", ErrProtocol)
			}
		}
		return idKey, nil
	default:
		return "", fmt.Errorf("%w: frame is neither request nor response", ErrProtocol)
	}
}
