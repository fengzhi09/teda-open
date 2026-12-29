package voice

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRecognizerClosedRejectsAudio(t *testing.T) {
	r := NewRecognizer()
	r.Close()
	r.Close()
	if _, err := r.Transcribe(context.Background(), []byte{1, 0}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("closed recognizer accepted audio: %v", err)
	}
}

func TestResidentReusesWorkerAndSeparatesRequests(t *testing.T) {
	fixturePython(t, `reply(str(os.getpid()) + ":" + str(sequence) + ":" + pcm.hex())`)
	r := NewRecognizer()
	defer r.Close()
	first, err := r.Transcribe(context.Background(), []byte{1, 2})
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Transcribe(context.Background(), []byte{3, 4})
	if err != nil {
		t.Fatal(err)
	}
	a, b := strings.Split(first, ":"), strings.Split(second, ":")
	if len(a) != 3 || len(b) != 3 || a[0] != b[0] || a[1] != "1" || b[1] != "2" || a[2] != "0102" || b[2] != "0304" {
		t.Fatalf("worker was replaced or audio crossed requests: %q %q", first, second)
	}
	fixturePython(t, `reply("changed configuration")`)
	if text, err := r.Transcribe(context.Background(), []byte{1, 0}); err != nil || text != "changed configuration" {
		t.Fatalf("configuration change ignored: %q %v", text, err)
	}
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("worker did not reach checkpoint")
}
