package voice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTranscribeInputBoundaries(t *testing.T) {
	r := NewRecognizer()
	t.Cleanup(r.Close)
	for _, pcm := range [][]byte{nil, {1}, make([]byte, maxAudioBytes+2)} {
		if _, err := r.Transcribe(context.Background(), pcm); !errors.Is(err, ErrInvalidAudio) {
			t.Fatalf("length %d: %v", len(pcm), err)
		}
	}
	if _, err := r.Transcribe(context.Background(), []byte{0, 0}); !errors.Is(err, ErrNoSpeech) {
		t.Fatalf("silent PCM: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Transcribe(ctx, []byte{1, 0}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request: %v", err)
	}
	t.Setenv("TEDA_FUNASR_MODEL_DIR", t.TempDir())
	if _, err := r.Transcribe(context.Background(), []byte{1, 0}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("model not installed: %v", err)
	}
}

func TestTranscribePassesOnlyPCMToIsolatedWorker(t *testing.T) {
	r := NewRecognizer()
	t.Cleanup(r.Close)
	fixturePython(t, `
assert sys.argv[1:4] == ["-I", "-B", "-c"] and os.getcwd() == "/"
assert os.environ["HF_HUB_OFFLINE"] == "1" and os.environ["TORCH_FORCE_WEIGHTS_ONLY_LOAD"] == "1"
assert os.environ["OMP_NUM_THREADS"] == "2" and os.environ["MKL_NUM_THREADS"] == "2"
assert "VOICE_TEST_SECRET" not in os.environ and "PYTHONPATH" not in os.environ
assert pcm == bytes([1, 128, 253, 127])
reply(" 测试转写。 ")
`)

	t.Setenv("VOICE_TEST_SECRET", "fixture-secret")
	t.Setenv("PYTHONPATH", t.TempDir())
	want := "测试转写。"
	got, err := r.Transcribe(context.Background(), []byte{0x01, 0x80, 0xfd, 0x7f})
	if err != nil || got != want {
		t.Fatalf("transcript %q: %v", got, err)
	}
}

func TestTranscribeCancelsWorkerAndReleasesLane(t *testing.T) {
	r := NewRecognizer()
	t.Cleanup(r.Close)
	model := fixturePython(t, `
open(os.path.join(sys.argv[5], "started"), "w").close()
time.sleep(30)
`)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		_, err := r.Transcribe(ctx, []byte{1, 0})
		done <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(model, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("speech worker did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := r.Transcribe(context.Background(), []byte{1, 0}); !errors.Is(err, ErrBusy) {
		t.Fatalf("concurrent request: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceling worker: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("speech worker did not stop")
	}
	fixturePython(t, `reply("")`)
	if _, err := r.Transcribe(context.Background(), []byte{1, 0}); !errors.Is(err, ErrNoSpeech) {
		t.Fatalf("worker lane was not reusable after cancellation: %v", err)
	}
}

func TestTranscribeDoesNotExposeWorkerErrors(t *testing.T) {
	r := NewRecognizer()
	t.Cleanup(r.Close)
	fixturePython(t, `sys.stderr.write("private model path and audio content"); sys.exit(1)`)
	_, err := r.Transcribe(context.Background(), []byte{1, 0})
	if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "private") {
		t.Fatalf("worker failure escaped the public error boundary: %v", err)
	}

}

func fixturePython(t *testing.T, program string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("process fixture uses the POSIX shell")
	}
	temp := t.TempDir()
	python := filepath.Join(temp, "fixture-python")
	fixture := `#!/usr/bin/python3
import os, sys, struct, json, time

def exact(size):
    data = bytearray()
    while len(data) < size:
        chunk = sys.stdin.buffer.read(size - len(data))
        if not chunk:
            sys.exit(0)
        data.extend(chunk)
    return data

while True:
    header = exact(16)
    magic, sequence, size = struct.unpack(">4sQI", header)
    assert magic == b"TV01" and 0 < size <= 960000
    pcm = exact(size)
    def reply(text):
        payload = json.dumps(text, ensure_ascii=False).encode()
        sys.stdout.buffer.write(struct.pack(">4sQI", magic, sequence, len(payload)) + payload)
        sys.stdout.buffer.flush()
    exec(PROGRAM)
`
	fixture = strings.Replace(fixture, "PROGRAM", strconv.Quote(program), 1)
	if err := os.WriteFile(python, []byte(fixture), 0o700); err != nil {
		t.Fatal(err)
	}

	model := filepath.Join(temp, "model with spaces")
	if err := os.MkdirAll(filepath.Join(model, "Qwen3-0.6B"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"config.yaml", "model.pt", "multilingual.tiktoken", "Qwen3-0.6B/config.json",
		"Qwen3-0.6B/tokenizer_config.json", "Qwen3-0.6B/tokenizer.json"} {
		if err := os.WriteFile(filepath.Join(model, file), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TEDA_FUNASR_PYTHON", python)
	t.Setenv("TEDA_FUNASR_MODEL_DIR", model)
	return model
}
