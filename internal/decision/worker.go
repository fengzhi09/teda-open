package decision

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	defaultWriteTimeout     = 10 * time.Second
	defaultReadTimeout      = 60 * time.Second
	defaultIdleTimeout      = 2 * time.Minute
	defaultWaitDelay        = 2 * time.Second
	defaultMaxResponseBytes = 4 << 20
	stderrRingCapacity      = 2048
	maxDiagTextLen          = 256
)

var errResponseTooLarge = errors.New("response exceeds max line size")

type worker struct {
	mu        sync.Mutex
	sem       chan struct{}
	closedCh  chan struct{}
	closeDone chan struct{}
	closed    bool
	inFlight  bool
	waiting   int
	proc      *workerProc
	idleTimer *time.Timer
	idleGen   uint64

	pythonBin        string
	script           string
	sourceDir        string
	checkpointDir    string
	writeTimeout     time.Duration
	readTimeout      time.Duration
	idleTimeout      time.Duration
	maxResponseBytes int
}

type workerResponse struct {
	Answers map[string]Answer `json:"answers"`
	Error   string            `json:"error"`
}

func (w *worker) propose(ctx context.Context, in Input) (map[string]Answer, error) {
	if w == nil {
		return nil, fmt.Errorf("%w: nil worker", ErrUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	ctx, cancel := context.WithTimeout(ctx, valenRequestTimeout)
	defer cancel()

	if err := w.acquire(ctx); err != nil {
		return nil, err
	}
	defer w.release()

	payload, err := encodeInputLine(in)
	if err != nil {
		return nil, err
	}

	p, err := w.ensureProc(ctx)
	if err != nil {
		return nil, err
	}

	line, err := p.roundTrip(
		ctx,
		payload,
		w.effectiveWriteTimeout(),
		w.effectiveReadTimeout(p),
		w.effectiveMaxResponseBytes(),
	)
	if err != nil {
		w.discardProc(p)
		if w.isClosed() {
			return nil, fmt.Errorf("%w: worker closed", ErrUnavailable)
		}
		return nil, err
	}

	answers, recycle, err := decodeResponseLine(line)
	if err != nil {
		if recycle {
			w.discardProc(p)
		}
		return nil, err
	}
	p.warm = true
	return answers, nil
}

func (w *worker) close() {
	if w == nil {
		return
	}

	w.mu.Lock()
	if w.closed {
		done := w.closeDone
		w.mu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	w.closed = true
	if w.closedCh == nil {
		w.closedCh = make(chan struct{})
	}
	close(w.closedCh)
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
	w.idleGen++
	done := make(chan struct{})
	w.closeDone = done
	p := w.proc
	sem := w.sem
	w.mu.Unlock()

	defer close(done)

	if p != nil {
		p.terminate()
	}

	if sem != nil {
		sem <- struct{}{}
		defer func() { <-sem }()
	}

	w.mu.Lock()
	rem := w.proc
	w.proc = nil
	w.mu.Unlock()

	if rem != nil {
		rem.close()
	}
	if p != nil && p != rem {
		p.close()
	}
}

func (w *worker) isClosed() bool {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	return closed
}

func (w *worker) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return fmt.Errorf("%w: worker closed", ErrUnavailable)
	}
	if w.waiting >= valenQueueLimit {
		w.mu.Unlock()
		return fmt.Errorf("%w: Valen request queue is full", ErrUnavailable)
	}
	w.waiting++
	defer func() {
		w.mu.Lock()
		w.waiting--
		w.mu.Unlock()
	}()
	if w.sem == nil {
		w.sem = make(chan struct{}, 1)
	}
	if w.closedCh == nil {
		w.closedCh = make(chan struct{})
	}
	sem := w.sem
	closedCh := w.closedCh
	w.mu.Unlock()

	select {
	case sem <- struct{}{}:
	case <-closedCh:
		return fmt.Errorf("%w: worker closed", ErrUnavailable)
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		<-sem
		return fmt.Errorf("%w: worker closed", ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		w.mu.Unlock()
		<-sem
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	w.inFlight = true
	w.idleGen++
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
	w.mu.Unlock()
	return nil
}

func (w *worker) release() {
	w.mu.Lock()
	w.inFlight = false
	sem := w.sem
	if w.proc != nil && !w.closed {
		if w.proc.exited() {
			p := w.proc
			w.proc = nil
			w.mu.Unlock()
			p.close()
			<-sem
			return
		}
		w.idleGen++
		gen := w.idleGen
		if w.idleTimer != nil {
			w.idleTimer.Stop()
			w.idleTimer = nil
		}
		if d := w.effectiveIdleTimeout(); d > 0 {
			w.idleTimer = time.AfterFunc(d, func() {
				w.onIdleTimeout(gen)
			})
		}
	}
	w.mu.Unlock()
	<-sem
}

func (w *worker) onIdleTimeout(gen uint64) {
	w.mu.Lock()
	if w.closed || w.inFlight || w.idleGen != gen || w.proc == nil {
		w.mu.Unlock()
		return
	}
	sem := w.sem
	w.mu.Unlock()

	select {
	case sem <- struct{}{}:
	default:
		return
	}
	defer func() { <-sem }()

	w.mu.Lock()
	if w.closed || w.inFlight || w.idleGen != gen || w.proc == nil {
		w.mu.Unlock()
		return
	}
	p := w.proc
	w.proc = nil
	w.idleTimer = nil
	w.mu.Unlock()

	p.close()
}

func (w *worker) ensureProc(ctx context.Context) (*workerProc, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil, fmt.Errorf("%w: worker closed", ErrUnavailable)
	}
	existing := w.proc
	if existing != nil && !existing.exited() && existing.reader.Buffered() == 0 {
		w.mu.Unlock()
		return existing, nil
	}
	w.proc = nil
	w.mu.Unlock()

	if existing != nil {
		existing.close()
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	p, err := w.startProc()
	if err != nil {
		return nil, err
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		p.close()
		return nil, fmt.Errorf("%w: worker closed", ErrUnavailable)
	}
	w.proc = p
	w.mu.Unlock()
	return p, nil
}

func (w *worker) discardProc(p *workerProc) {
	if p == nil {
		return
	}
	w.mu.Lock()
	if w.proc == p {
		w.proc = nil
	}
	w.mu.Unlock()
	p.close()
}

func (w *worker) startProc() (*workerProc, error) {
	sourceDir, checkpointDir, err := w.resolvePaths()
	if err != nil {
		return nil, err
	}

	script := w.effectiveScript()
	if strings.TrimSpace(script) == "" {
		return nil, fmt.Errorf("%w: empty %s script", ErrUnavailable, providerValen)
	}

	privateDir, err := os.MkdirTemp("/tmp", "teda-valen-")
	if err != nil {
		return nil, fmt.Errorf("%w: could not create Valen work directory", ErrUnavailable)
	}
	started := false
	defer func() {
		if !started {
			_ = os.RemoveAll(privateDir)
		}
	}()
	args := []string{"-I", "-B", "-u", "-c", script, sourceDir, checkpointDir}

	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("%w: create stdin pipe: %v", ErrUnavailable, err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, fmt.Errorf("%w: create stdout pipe: %v", ErrUnavailable, err)
	}

	cmd := exec.Command(w.effectivePythonBin(), args...)
	cmd.Dir = privateDir
	cmd.Env = valenEnv(privateDir)
	cmd.Stdin = inR
	cmd.Stdout = outW
	stderrBuf := newRingBuffer(stderrRingCapacity)
	cmd.Stderr = io.Discard
	cmd.WaitDelay = defaultWaitDelay

	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, fmt.Errorf("%w: start %s: %v", ErrUnavailable, providerValen, err)
	}

	started = true
	_ = inR.Close()
	_ = outW.Close()

	p := &workerProc{
		cmd:    cmd,
		stdin:  inW,
		stdout: outR,
		reader: bufio.NewReaderSize(outR, 4096),
		stderr: stderrBuf,
		done:   make(chan struct{}),
	}
	go func() {
		p.waitErr = cmd.Wait()
		if privateDir != "" {
			_ = os.RemoveAll(privateDir)
		}
		close(p.done)
	}()
	return p, nil
}

func (w *worker) resolvePaths() (string, string, error) {
	if w.sourceDir != "" && w.checkpointDir != "" {
		return w.sourceDir, w.checkpointDir, nil
	}
	return valenPaths()
}

func (w *worker) effectivePythonBin() string {
	if s := strings.TrimSpace(w.pythonBin); s != "" {
		return s
	}
	return valenPythonBin
}

func (w *worker) effectiveScript() string {
	if w.script != "" {
		return w.script
	}
	return valenScript
}

func (w *worker) effectiveWriteTimeout() time.Duration {
	if w.writeTimeout > 0 {
		return w.writeTimeout
	}
	return defaultWriteTimeout
}

func (w *worker) effectiveReadTimeout(p *workerProc) time.Duration {
	if w.readTimeout > 0 {
		return w.readTimeout
	}
	if p.warm {
		return valenReadTimeout
	}
	return defaultReadTimeout
}

func (w *worker) effectiveIdleTimeout() time.Duration {
	if w.idleTimeout > 0 {
		return w.idleTimeout
	}
	if w.idleTimeout < 0 {
		return 0
	}
	return defaultIdleTimeout
}

func (w *worker) effectiveMaxResponseBytes() int {
	if w.maxResponseBytes > 0 {
		return w.maxResponseBytes
	}
	return defaultMaxResponseBytes
}

type workerProc struct {
	cmd       *exec.Cmd
	stdin     *os.File
	stdout    *os.File
	reader    *bufio.Reader
	stderr    *ringBuffer
	done      chan struct{}
	waitErr   error
	warm      bool
	termOnce  sync.Once
	closeOnce sync.Once
}

func (p *workerProc) exited() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *workerProc) pid() int {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *workerProc) terminate() {
	if p == nil {
		return
	}
	p.termOnce.Do(func() {
		now := time.Now()
		_ = p.stdin.SetWriteDeadline(now)
		_ = p.stdout.SetReadDeadline(now)
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		_ = p.stdin.Close()
		_ = p.stdout.Close()
	})
}

func (p *workerProc) close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		p.terminate()
		<-p.done
	})
}

func (p *workerProc) roundTrip(
	ctx context.Context,
	payload []byte,
	writeTimeout time.Duration,
	readTimeout time.Duration,
	maxRespBytes int,
) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	writeDone := make(chan error, 1)
	go func() {
		_, err := writeAll(p.stdin, payload)
		writeDone <- err
	}()

	writeTimer := time.NewTimer(writeTimeout)
	defer writeTimer.Stop()

	select {
	case err := <-writeDone:
		if err != nil {
			p.close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctxErr)
			}
			return nil, p.wrapIOError("write request", err)
		}
	case <-writeTimer.C:
		p.close()
		<-writeDone
		return nil, fmt.Errorf("%w: write timeout", ErrUnavailable)
	case <-ctx.Done():
		p.close()
		<-writeDone
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}

	if err := ctx.Err(); err != nil {
		p.close()
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	type readResult struct {
		line []byte
		err  error
	}
	readDone := make(chan readResult, 1)
	go func() {
		line, err := readLineBounded(p.reader, maxRespBytes)
		readDone <- readResult{line: line, err: err}
	}()

	readTimer := time.NewTimer(readTimeout)
	defer readTimer.Stop()

	select {
	case res := <-readDone:
		if res.err != nil {
			p.close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctxErr)
			}
			return nil, p.wrapIOError("read response", res.err)
		}
		return res.line, nil
	case <-readTimer.C:
		p.close()
		<-readDone
		return nil, fmt.Errorf("%w: read timeout", ErrUnavailable)
	case <-ctx.Done():
		p.close()
		<-readDone
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}
}

func (p *workerProc) wrapIOError(op string, err error) error {
	stderr := sanitizeText(p.stderr.String(), maxDiagTextLen)
	if stderr != "" {
		return fmt.Errorf("%w: %s: %v (stderr: %s)", ErrUnavailable, op, err, stderr)
	}
	return fmt.Errorf("%w: %s: %v", ErrUnavailable, op, err)
}

func encodeInputLine(in Input) ([]byte, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("%w: encode input: %v", ErrInvalid, err)
	}
	if bytes.ContainsAny(raw, "\r\n") {
		return nil, fmt.Errorf("%w: encoded input contains newline", ErrInvalid)
	}
	raw = append(raw, '\n')
	return raw, nil
}

func decodeResponseLine(line []byte) (map[string]Answer, bool, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil, true, fmt.Errorf("%w: empty worker response", ErrUnavailable)
	}
	if trimmed[0] != '{' {
		return nil, true, fmt.Errorf("%w: non-object worker response", ErrUnavailable)
	}
	var resp workerResponse
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return nil, true, fmt.Errorf("%w: invalid Valen response", ErrUnavailable)
	}
	if code := strings.TrimSpace(resp.Error); code != "" {
		return rejectValenResponse(code, resp.Answers != nil)
	}
	if resp.Answers == nil {
		return nil, true, fmt.Errorf("%w: invalid worker response: missing answers", ErrUnavailable)
	}
	return resp.Answers, false, nil
}

func writeAll(w io.Writer, b []byte) (int, error) {
	total := 0
	for total < len(b) {
		n, err := w.Write(b[total:])
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func readLineBounded(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(line)+len(frag) > limit {
			return nil, errResponseTooLarge
		}
		line = append(line, frag...)
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

func minimalEnv(workDir string) []string {
	if runtime.GOOS == "windows" {
		return []string{
			`PATH=C:\Windows\System32;C:\Windows`,
			`SystemRoot=C:\Windows`,
			"TEMP=" + workDir,
			"TMP=" + workDir,
			"PYTHONUTF8=1",
			"PYTHONIOENCODING=utf-8",
			"PYTHONUNBUFFERED=1",
			"PYTHONDONTWRITEBYTECODE=1",
		}
	}
	return []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"LANG=C.UTF-8",
		"TMPDIR=" + workDir,
		"PYTHONUTF8=1",
		"PYTHONIOENCODING=utf-8",
		"PYTHONUNBUFFERED=1",
		"PYTHONDONTWRITEBYTECODE=1",
	}
}

func sanitizeText(s string, maxLen int) string {
	cleaned := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)), " ")
	if maxLen > 0 {
		runes := []rune(cleaned)
		if len(runes) > maxLen {
			return string(runes[:maxLen])
		}
	}
	return cleaned
}

type ringBuffer struct {
	mu   sync.Mutex
	buf  []byte
	pos  int
	full bool
}

func newRingBuffer(size int) *ringBuffer {
	return &ringBuffer{buf: make([]byte, size)}
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	capN := len(r.buf)
	if capN == 0 || n == 0 {
		return n, nil
	}
	if n >= capN {
		copy(r.buf, p[n-capN:])
		r.pos = 0
		r.full = true
		return n, nil
	}
	first := capN - r.pos
	if n < first {
		copy(r.buf[r.pos:], p)
		r.pos += n
		return n, nil
	}
	copy(r.buf[r.pos:], p[:first])
	rem := n - first
	copy(r.buf, p[first:])
	r.pos = rem
	r.full = true
	return n, nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		return string(r.buf[:r.pos])
	}
	out := make([]byte, len(r.buf))
	first := copy(out, r.buf[r.pos:])
	copy(out[first:], r.buf[:r.pos])
	return string(out)
}
