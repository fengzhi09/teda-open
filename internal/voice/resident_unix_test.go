//go:build unix

package voice

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestResidentCancellationStopsProcessGroup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process liveness check uses procfs")
	}
	model := fixturePython(t, `
import subprocess
child = subprocess.Popen(["/bin/sleep", "30"])
with open(os.path.join(sys.argv[5], "child"), "w") as f: f.write(str(child.pid))
time.sleep(30)
`)
	r := NewRecognizer()
	defer r.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { _, _ = r.Transcribe(ctx, []byte{1, 0}); close(done) }()
	path := filepath.Join(model, "child")
	waitFile(t, path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("worker was not reaped")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if os.IsNotExist(err) {
			return
		}
		fields := strings.SplitN(string(stat), ") ", 2)
		// A zombie has exited and cannot retain audio or execute more work.
		if err == nil && len(fields) == 2 && strings.HasPrefix(fields[1], "Z ") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("worker descendant remained alive")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
