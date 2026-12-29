// Package voice runs the locally installed Fun-ASR-Nano model on in-memory audio.
package voice

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxAudioBytes  = 30 * 16000 * 2
	maxResultBytes = 32 << 10
	workerTimeout  = 75 * time.Second
)

var (
	ErrInvalidAudio = errors.New("录音必须是最长 30 秒的 16 kHz 单声道 PCM")
	ErrUnavailable  = errors.New("本机 Fun-ASR-Nano 转写不可用，请检查模型和 Python 配置")
	ErrBusy         = errors.New("本机转写正在处理另一段录音")
	ErrNoSpeech     = errors.New("没有识别到语音")
)

//go:embed transcribe.py
var workerScript string

// Recognizer owns one lazy local worker for the lifetime of its backend.
// Requests are serialized; failed or canceled requests invalidate the worker.
type Recognizer struct {
	ctx    context.Context
	cancel context.CancelFunc
	lane   chan struct{}
	mu     sync.Mutex
	worker *residentWorker
}

type residentWorker struct {
	cmd           *exec.Cmd
	input         io.WriteCloser
	output        io.ReadCloser
	done          chan struct{}
	python, model string
	sequence      uint64
	stop          sync.Once
}

func NewRecognizer() *Recognizer {
	ctx, cancel := context.WithCancel(context.Background())
	return &Recognizer{ctx: ctx, cancel: cancel, lane: make(chan struct{}, 1)}
}

// Close stops the worker and waits until all request buffers are released.
func (r *Recognizer) Close() {
	r.cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopWorker()
}

func (r *Recognizer) stopWorker() {
	if w := r.worker; w != nil {
		_ = w.cmd.Cancel()
		_ = w.input.Close()
		_ = w.output.Close()
		<-w.done
		r.worker = nil
	}
}

// Transcribe accepts 16 kHz signed 16-bit little-endian mono PCM.
func (r *Recognizer) Transcribe(ctx context.Context, pcm []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(pcm) == 0 || len(pcm) > maxAudioBytes || len(pcm)%2 != 0 {
		return "", ErrInvalidAudio
	}
	if len(bytes.Trim(pcm, "\x00")) == 0 {
		return "", ErrNoSpeech
	}
	select {
	case r.lane <- struct{}{}:
		defer func() { <-r.lane }()
	default:
		return "", ErrBusy
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return "", ErrUnavailable
	}
	model, err := modelDirectory()
	if err != nil {
		r.stopWorker()
		return "", err
	}
	python, err := pythonExecutable(os.Getenv("TEDA_FUNASR_PYTHON"))
	if err != nil {
		r.stopWorker()
		return "", err
	}
	if r.worker != nil {
		select {
		case <-r.worker.done:
			r.stopWorker()
		default:
		}
	}
	if r.worker != nil && (r.worker.model != model || r.worker.python != python) {
		r.stopWorker()
	}
	ctx, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	if r.worker == nil {
		if err := r.startWorker(python, model); err != nil {
			return "", ErrUnavailable
		}
	}
	w := r.worker
	w.sequence++
	type response struct {
		text string
		err  error
	}
	result := make(chan response, 1)
	go func() {
		raw, err := exchange(w, pcm)
		if err != nil {
			result <- response{err: ErrUnavailable}
			return
		}
		text, err := transcript(raw)
		clear(raw)
		result <- response{text, err}
	}()
	select {
	case answer := <-result:
		if ctx.Err() != nil {
			r.stopWorker()
			return "", ctx.Err()
		}
		if r.ctx.Err() != nil {
			r.stopWorker()
			return "", ErrUnavailable
		}
		if answer.err != nil && !errors.Is(answer.err, ErrNoSpeech) {
			r.stopWorker()
		}
		return answer.text, answer.err
	case <-ctx.Done():
		r.stopWorker()
		<-result
		return "", ctx.Err()
	case <-r.ctx.Done():
		r.stopWorker()
		<-result
		return "", ErrUnavailable
	}
}

func (r *Recognizer) startWorker(python, model string) error {
	cmd := exec.CommandContext(r.ctx, python, "-I", "-B", "-c", workerScript, model)
	cmd.Dir = filepath.VolumeName(python) + string(filepath.Separator)
	cmd.Env = workerEnvironment()
	cmd.WaitDelay = time.Second
	configureWorker(cmd)
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return err
	}
	w := &residentWorker{cmd: cmd, input: input, output: output, done: make(chan struct{}), python: python, model: model}
	signal := cmd.Cancel
	cmd.Cancel = func() error {
		var err error
		w.stop.Do(func() { err = signal() })
		return err
	}
	started := make(chan error, 1)
	go func() {
		// Linux parent-death signals follow the creating OS thread.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			started <- err
			close(w.done)
			return
		}
		started <- nil
		if waitWorkerBeforeReap(cmd) {
			_ = cmd.Cancel()
		}
		_ = cmd.Wait()
		w.stop.Do(func() {})
		close(w.done)
	}()
	if err := <-started; err != nil {
		input.Close()
		output.Close()
		return err
	}
	r.worker = w

	return nil
}

func exchange(w *residentWorker, pcm []byte) ([]byte, error) {
	var header [16]byte
	copy(header[:4], "TV01")
	binary.BigEndian.PutUint64(header[4:12], w.sequence)
	binary.BigEndian.PutUint32(header[12:], uint32(len(pcm)))
	if _, err := io.Copy(w.input, bytes.NewReader(header[:])); err != nil {
		return nil, err
	}
	if _, err := io.Copy(w.input, bytes.NewReader(pcm)); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(w.output, header[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(header[12:])
	if string(header[:4]) != "TV01" || binary.BigEndian.Uint64(header[4:12]) != w.sequence || size == 0 || size > maxResultBytes {
		return nil, ErrUnavailable
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(w.output, raw); err != nil {
		clear(raw)
		return nil, err
	}
	return raw, nil
}

func modelDirectory() (string, error) {
	path := os.Getenv("TEDA_FUNASR_MODEL_DIR")
	if path == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", ErrUnavailable
		}
		path = filepath.Join(cache, "teda", "models", "Fun-ASR-Nano-2512")
	}
	if !filepath.IsAbs(path) {
		return "", ErrUnavailable
	}
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", ErrUnavailable
	}
	for _, file := range []string{
		"config.yaml", "model.pt", "multilingual.tiktoken",
		filepath.Join("Qwen3-0.6B", "config.json"),
		filepath.Join("Qwen3-0.6B", "tokenizer_config.json"),
		filepath.Join("Qwen3-0.6B", "tokenizer.json"),
	} {
		resolved, err := filepath.EvalSymlinks(filepath.Join(root, file))
		if err != nil {
			return "", ErrUnavailable
		}
		rel, err := filepath.Rel(root, resolved)
		if err != nil || !filepath.IsLocal(rel) {
			return "", ErrUnavailable
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return "", ErrUnavailable
		}
	}
	return root, nil
}

func pythonExecutable(configured string) (string, error) {
	paths := []string{"/usr/bin/python3", "/usr/local/bin/python3", "/opt/homebrew/bin/python3"}
	if configured != "" {
		paths = []string{configured}
	} else if runtime.GOOS == "windows" {
		return "", ErrUnavailable
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return "", ErrUnavailable
		}
		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0) {
			return path, nil
		}
	}
	return "", ErrUnavailable
}

func workerEnvironment() []string {
	env := []string{
		"HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1", "HF_HUB_DISABLE_TELEMETRY=1",
		"TIKTOKEN_CACHE_DIR=", "TOKENIZERS_PARALLELISM=false", "TORCH_FORCE_WEIGHTS_ONLY_LOAD=1",
		"OMP_NUM_THREADS=2", "MKL_NUM_THREADS=2", "CUDA_VISIBLE_DEVICES=",
	}
	if runtime.GOOS == "windows" {
		env = append(env, "SYSTEMROOT="+os.Getenv("SYSTEMROOT"))
	}
	return env
}

func transcript(raw []byte) (string, error) {
	var text *string
	if !utf8.Valid(raw) || json.Unmarshal(raw, &text) != nil || text == nil {
		return "", ErrUnavailable
	}
	if trimmed := strings.TrimSpace(*text); trimmed != "" {
		return trimmed, nil
	}
	return "", ErrNoSpeech
}
