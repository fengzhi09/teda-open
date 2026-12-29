package decision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func requirePython3(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/usr/bin/python3"); err == nil {
		return
	}
	w := &worker{script: "import sys; sys.exit(0)"}
	p, err := w.startProc()
	if err != nil {
		t.Skipf("python3 unavailable: %v", err)
	}
	p.close()
}

func assertProcessReaped(t *testing.T, p *workerProc) {
	t.Helper()
	if p == nil {
		t.Fatal("expected non-nil workerProc")
	}
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for pid %d to be reaped", p.pid())
	}
	if runtime.GOOS == "linux" && p.pid() > 0 {
		procPath := filepath.Join("/proc", strconv.Itoa(p.pid()))
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(procPath); os.IsNotExist(err) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("pid %d still present in %s after reap", p.pid(), procPath)
	}
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for marker file %s", path)
}

func currentProcSnapshot(w *worker) *workerProc {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.proc
}

func sampleChoiceInput(state string) Input {
	return Input{
		State: state,
		Questions: map[string]Question{
			"q_choice": {
				Type:         "choice",
				Instructions: "Pick best option",
				Criteria:     json.RawMessage("{\n  \"a\": \"Option A\",\n  \"b\": \"Option B\"\n}"),
			},
			"q_score": {
				Type:         "score",
				Instructions: "Rate confidence",
				Criteria:     json.RawMessage(`["low", "mid", "high"]`),
			},
			"q_noul": {
				Type:         "noul",
				Instructions: "Is valid?",
			},
		},
	}
}

func TestWorkerCanceledContextDoesNotSpawnProcess(t *testing.T) {
	w := &worker{
		pythonBin: "/nonexistent/python-binary",
		script:    "print('never')",
	}
	defer w.close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := w.propose(ctx, sampleChoiceInput("canceled"))
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want ErrUnavailable + Canceled", err)
	}
	if p := currentProcSnapshot(w); p != nil {
		t.Fatalf("process should not start for canceled ctx, got pid %d", p.pid())
	}
}

func TestWorkerProtocolRoundTripVerbatimAndReuse(t *testing.T) {
	requirePython3(t)

	script := `
import json, os, sys
for line in sys.stdin:
    req = json.loads(line)
    sys.stderr.write("stderr-noise-" * 1500 + "\n")
    sys.stderr.flush()
    qs = req["questions"]
    assert req["state"] == "第一行\n第二行\r\n第三行"
    assert qs["q_choice"]["criteria"] == {"a": "Option A", "b": "Option B"}
    assert qs["q_score"]["criteria"] == ["low", "mid", "high"]
    assert "criteria" not in qs["q_noul"]
    out = {
        "answers": {
            "q_choice": {"distribution": {"a": 0.75, "b": 0.25}},
            "q_score": {"distribution": {"0": 0.1, "1": 0.3, "2": 0.6}},
            "q_noul": {"probability": 0.88},
        }
    }
    sys.stdout.write(json.dumps(out) + "\n")
    sys.stdout.flush()
`
	w := &worker{
		script:        script,
		sourceDir:     t.TempDir(),
		checkpointDir: t.TempDir(),
	}
	defer w.close()

	in := sampleChoiceInput("第一行\n第二行\r\n第三行")
	ans1, err := w.propose(context.Background(), in)
	if err != nil {
		t.Fatalf("first propose failed: %v", err)
	}
	p1 := currentProcSnapshot(w)
	if p1 == nil || p1.pid() <= 0 {
		t.Fatalf("expected running worker process, got %+v", p1)
	}

	if ans1["q_choice"].Distribution["a"] != 0.75 || ans1["q_choice"].Distribution["b"] != 0.25 {
		t.Fatalf("unexpected choice answer: %+v", ans1["q_choice"])
	}
	if ans1["q_score"].Distribution["0"] != 0.1 || ans1["q_score"].Distribution["2"] != 0.6 {
		t.Fatalf("unexpected score answer: %+v", ans1["q_score"])
	}
	if ans1["q_noul"].Probability == nil || *ans1["q_noul"].Probability != 0.88 {
		t.Fatalf("unexpected noul answer: %+v", ans1["q_noul"])
	}

	ans2, err := w.propose(context.Background(), in)
	if err != nil {
		t.Fatalf("second propose failed: %v", err)
	}
	p2 := currentProcSnapshot(w)
	if p2 != p1 || p2.pid() != p1.pid() {
		t.Fatalf("expected resident process reuse: pid1=%d pid2=%d", p1.pid(), p2.pid())
	}
	if ans2["q_noul"].Probability == nil || *ans2["q_noul"].Probability != 0.88 {
		t.Fatalf("unexpected second answer: %+v", ans2["q_noul"])
	}
}

func TestWorkerWaitQueueContextCancelDoesNotKillInFlight(t *testing.T) {
	requirePython3(t)

	marker := filepath.Join(t.TempDir(), "entered.flag")
	script := fmt.Sprintf(`
import json, sys, time
marker = %q
for line in sys.stdin:
    req = json.loads(line)
    if req["state"] == "slow":
        with open(marker, "w", encoding="utf-8") as f:
            f.write("1")
        time.sleep(0.25)
    sys.stdout.write(json.dumps({"answers": {"q": {"probability": 0.9}}}) + "\n")
    sys.stdout.flush()
`, marker)

	w := &worker{
		script:        script,
		sourceDir:     t.TempDir(),
		checkpointDir: t.TempDir(),
	}
	defer w.close()

	slowErrCh := make(chan error, 1)
	go func() {
		_, err := w.propose(context.Background(), Input{
			State:     "slow",
			Questions: map[string]Question{"q": {Type: "noul", Instructions: "slow"}},
		})
		slowErrCh <- err
	}()

	waitForFile(t, marker, 3*time.Second)
	pBefore := currentProcSnapshot(w)

	waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := w.propose(waitCtx, Input{
		State:     "queued",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "queued"}},
	})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued request error = %v, want ErrUnavailable + DeadlineExceeded", err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("queued cancel took too long: %v", elapsed)
	}

	if err := <-slowErrCh; err != nil {
		t.Fatalf("in-flight slow request should still succeed, got: %v", err)
	}

	if _, err := w.propose(context.Background(), Input{
		State:     "fast",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "fast"}},
	}); err != nil {
		t.Fatalf("follow-up fast request failed: %v", err)
	}
	pAfter := currentProcSnapshot(w)
	if pAfter != pBefore || pAfter.pid() != pBefore.pid() {
		t.Fatalf("queued cancel should not kill resident worker: before=%d after=%d", pBefore.pid(), pAfter.pid())
	}
}

func TestWorkerInFlightContextCancelKillsReapsAndRestarts(t *testing.T) {
	requirePython3(t)

	marker := filepath.Join(t.TempDir(), "inflight.flag")
	script := fmt.Sprintf(`
import json, sys, time
marker = %q
for line in sys.stdin:
    req = json.loads(line)
    if req["state"] == "hang":
        with open(marker, "w", encoding="utf-8") as f:
            f.write("1")
        time.sleep(10)
    sys.stdout.write(json.dumps({"answers": {"q": {"probability": 0.42}}}) + "\n")
    sys.stdout.flush()
`, marker)

	w := &worker{
		script:        script,
		sourceDir:     t.TempDir(),
		checkpointDir: t.TempDir(),
	}
	defer w.close()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := w.propose(ctx, Input{
			State:     "hang",
			Questions: map[string]Question{"q": {Type: "noul", Instructions: "hang"}},
		})
		errCh <- err
	}()

	waitForFile(t, marker, 3*time.Second)
	p1 := currentProcSnapshot(w)
	cancel()

	err := <-errCh
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight cancel error = %v, want ErrUnavailable + Canceled", err)
	}
	assertProcessReaped(t, p1)

	ans, err := w.propose(context.Background(), Input{
		State:     "ok",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "ok"}},
	})
	if err != nil {
		t.Fatalf("restart propose failed: %v", err)
	}
	if ans["q"].Probability == nil || *ans["q"].Probability != 0.42 {
		t.Fatalf("unexpected restarted answer: %+v", ans)
	}
	p2 := currentProcSnapshot(w)
	if p2 == nil || p2.pid() == p1.pid() {
		t.Fatalf("expected new pid after restart: old=%d new=%v", p1.pid(), p2)
	}
}

func TestWorkerReadTimeoutKillsReapsAndRestarts(t *testing.T) {
	requirePython3(t)

	// 进程启动完成、进入读循环前先写 ready 标记；测试只在标记出现后发请求，
	// 让 100ms 读超时只覆盖注入的挂起，而不把 Python 冷启动耗时算进去。
	readyMarker := filepath.Join(t.TempDir(), "ready.pid")
	script := fmt.Sprintf(`
import json, os, sys, time
with open(%q, "w", encoding="utf-8") as f:
    f.write(str(os.getpid()))
for line in sys.stdin:
    req = json.loads(line)
    if req["state"] == "hang":
        time.sleep(10)
    sys.stdout.write(json.dumps({"answers": {"q": {"probability": 0.77}}}) + "\n")
    sys.stdout.flush()
`, readyMarker)
	w := &worker{
		script:        script,
		sourceDir:     t.TempDir(),
		checkpointDir: t.TempDir(),
		readTimeout:   100 * time.Millisecond,
	}
	defer w.close()

	waitReady := func(oldPID int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			raw, err := os.ReadFile(readyMarker)
			if err == nil {
				if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 && pid != oldPID {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("worker pid did not become ready (old pid %d)", oldPID)
	}

	// 先起好进程并等到 ready，再验证正常请求；冷启动不计入 100ms 读超时预算。
	if _, err := w.ensureProc(context.Background()); err != nil {
		t.Fatalf("pre-start worker failed: %v", err)
	}
	waitReady(0)
	if _, err := w.propose(context.Background(), Input{
		State:     "ok",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "warm"}},
	}); err != nil {
		t.Fatalf("warm propose failed: %v", err)
	}
	p1 := currentProcSnapshot(w)

	_, err := w.propose(context.Background(), Input{
		State:     "hang",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "hang"}},
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("read timeout error = %v, want ErrUnavailable", err)
	}
	assertProcessReaped(t, p1)

	// 重启同样先等新进程 ready，再验证超时后的恢复请求；读超时仍为 100ms。
	if _, err := w.ensureProc(context.Background()); err != nil {
		t.Fatalf("restart worker failed: %v", err)
	}
	waitReady(p1.pid())
	ans, err := w.propose(context.Background(), Input{
		State:     "ok",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "after"}},
	})
	if err != nil {
		t.Fatalf("post-timeout restart failed: %v", err)
	}
	if ans["q"].Probability == nil || *ans["q"].Probability != 0.77 {
		t.Fatalf("unexpected answer after restart: %+v", ans)
	}
	p2 := currentProcSnapshot(w)
	if p2 == nil || p2.pid() == p1.pid() {
		t.Fatalf("expected new pid after read timeout: old=%d new=%v", p1.pid(), p2)
	}
}

func TestWorkerWriteTimeoutKillsReapsAndRestarts(t *testing.T) {
	requirePython3(t)

	flagFile := filepath.Join(t.TempDir(), "first-run.pid")
	script := fmt.Sprintf(`
import json, os, sys, time
flag = %q
if not os.path.exists(flag):
    with open(flag, "w", encoding="utf-8") as f:
        f.write(str(os.getpid()))
    time.sleep(10)
for line in sys.stdin:
    json.loads(line)
    sys.stdout.write(json.dumps({"answers": {"q": {"probability": 0.33}}}) + "\n")
    sys.stdout.flush()
`, flagFile)

	w := &worker{
		script:        script,
		sourceDir:     t.TempDir(),
		checkpointDir: t.TempDir(),
		writeTimeout:  100 * time.Millisecond,
		readTimeout:   2 * time.Second,
	}
	defer w.close()

	largePayload := strings.Repeat("x", 512*1024)
	_, err := w.propose(context.Background(), Input{
		State:     largePayload,
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "big"}},
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("write timeout error = %v, want ErrUnavailable", err)
	}
	if p := currentProcSnapshot(w); p != nil {
		t.Fatalf("expected worker proc cleared after write timeout, got pid %d", p.pid())
	}
	if rawPID, readErr := os.ReadFile(flagFile); readErr == nil {
		if oldPID, parseErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); parseErr == nil && runtime.GOOS == "linux" && oldPID > 0 {
			procPath := filepath.Join("/proc", strconv.Itoa(oldPID))
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				if _, statErr := os.Stat(procPath); os.IsNotExist(statErr) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, statErr := os.Stat(procPath); !os.IsNotExist(statErr) {
				t.Fatalf("write-timeout pid %d still present in %s", oldPID, procPath)
			}
		}
	}

	ans, err := w.propose(context.Background(), Input{
		State:     "small",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "ok"}},
	})
	if err != nil {
		t.Fatalf("post-write-timeout restart failed: %v", err)
	}
	if ans["q"].Probability == nil || *ans["q"].Probability != 0.33 {
		t.Fatalf("unexpected answer after restart: %+v", ans)
	}
}

func TestWorkerInvalidRawCriteriaReturnsErrInvalidWithoutStarting(t *testing.T) {
	w := &worker{
		pythonBin: "/nonexistent/python-binary",
		script:    "print('never')",
	}
	defer w.close()

	_, err := w.propose(context.Background(), Input{
		State: "bad",
		Questions: map[string]Question{
			"q": {
				Type:         "choice",
				Instructions: "bad json",
				Criteria:     json.RawMessage(`{invalid`),
			},
		},
	})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("error = %v, want ErrInvalid", err)
	}
	if p := currentProcSnapshot(w); p != nil {
		t.Fatalf("process should not start on invalid input, got pid %d", p.pid())
	}
}

func TestWorkerIdleTimeoutReleasesAndRestarts(t *testing.T) {
	requirePython3(t)

	script := `
import json, sys
for line in sys.stdin:
    json.loads(line)
    sys.stdout.write(json.dumps({"answers": {"q": {"probability": 0.55}}}) + "\n")
    sys.stdout.flush()
`
	w := &worker{
		script:        script,
		sourceDir:     t.TempDir(),
		checkpointDir: t.TempDir(),
		idleTimeout:   120 * time.Millisecond,
	}
	defer w.close()

	if _, err := w.propose(context.Background(), Input{
		State:     "first",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "1"}},
	}); err != nil {
		t.Fatalf("first propose failed: %v", err)
	}
	p1 := currentProcSnapshot(w)
	if p1 == nil {
		t.Fatal("expected running worker after first propose")
	}

	assertProcessReaped(t, p1)

	deadline := time.Now().Add(time.Second)
	for currentProcSnapshot(w) != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if p := currentProcSnapshot(w); p != nil {
		t.Fatalf("expected worker proc cleared after idle timeout, still have pid %d", p.pid())
	}

	if _, err := w.propose(context.Background(), Input{
		State:     "second",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "2"}},
	}); err != nil {
		t.Fatalf("second propose after idle release failed: %v", err)
	}
	p2 := currentProcSnapshot(w)
	if p2 == nil || p2.pid() == p1.pid() {
		t.Fatalf("expected fresh pid after idle release: old=%d new=%v", p1.pid(), p2)
	}
}

func TestWorkerUnexpectedIdleExitRestartsCleanly(t *testing.T) {
	requirePython3(t)

	script := `
import json, sys
for line in sys.stdin:
    req = json.loads(line)
    sys.stdout.write(json.dumps({"answers": {"q": {"probability": 0.66}}}) + "\n")
    sys.stdout.flush()
    if req["state"] == "exit-after":
        sys.exit(0)
`
	w := &worker{
		script:        script,
		sourceDir:     t.TempDir(),
		checkpointDir: t.TempDir(),
	}
	defer w.close()

	if _, err := w.propose(context.Background(), Input{
		State:     "exit-after",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "1"}},
	}); err != nil {
		t.Fatalf("first propose failed: %v", err)
	}
	p1 := currentProcSnapshot(w)
	if p1 != nil {
		assertProcessReaped(t, p1)
	}

	ans, err := w.propose(context.Background(), Input{
		State:     "stay",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "2"}},
	})
	if err != nil {
		t.Fatalf("second propose after idle exit failed: %v", err)
	}
	if ans["q"].Probability == nil || *ans["q"].Probability != 0.66 {
		t.Fatalf("unexpected answer: %+v", ans)
	}
	p2 := currentProcSnapshot(w)
	if p2 == nil || (p1 != nil && p2.pid() == p1.pid()) {
		t.Fatalf("expected fresh pid after unexpected idle exit: old=%v new=%v", p1, p2)
	}
}

func TestWorkerCloseUnblocksInFlightAndQueuedAndRejectsFutureCalls(t *testing.T) {
	requirePython3(t)

	marker := filepath.Join(t.TempDir(), "close-inflight.flag")
	script := fmt.Sprintf(`
import json, sys, time
marker = %q
for line in sys.stdin:
    with open(marker, "w", encoding="utf-8") as f:
        f.write("1")
    time.sleep(10)
`, marker)

	w := &worker{
		script:        script,
		sourceDir:     t.TempDir(),
		checkpointDir: t.TempDir(),
	}

	inFlightErr := make(chan error, 1)
	go func() {
		_, err := w.propose(context.Background(), Input{
			State:     "in-flight",
			Questions: map[string]Question{"q": {Type: "noul", Instructions: "1"}},
		})
		inFlightErr <- err
	}()

	waitForFile(t, marker, 3*time.Second)
	p := currentProcSnapshot(w)

	queuedErr := make(chan error, 1)
	go func() {
		_, err := w.propose(context.Background(), Input{
			State:     "queued",
			Questions: map[string]Question{"q": {Type: "noul", Instructions: "2"}},
		})
		queuedErr <- err
	}()
	time.Sleep(30 * time.Millisecond)

	var closeWG sync.WaitGroup
	closeWG.Add(2)
	go func() {
		defer closeWG.Done()
		w.close()
	}()
	go func() {
		defer closeWG.Done()
		w.close()
	}()
	closeWG.Wait()

	assertProcessReaped(t, p)

	select {
	case err := <-inFlightErr:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("in-flight error on close = %v, want ErrUnavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight propose did not unblock on close")
	}

	select {
	case err := <-queuedErr:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("queued error on close = %v, want ErrUnavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued propose did not unblock on close")
	}

	if _, err := w.propose(context.Background(), Input{
		State:     "after-close",
		Questions: map[string]Question{"q": {Type: "noul", Instructions: "3"}},
	}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("propose after close error = %v, want ErrUnavailable", err)
	}
	if gotProc := currentProcSnapshot(w); gotProc != nil {
		t.Fatalf("expected no process spawned after close, got pid %d", gotProc.pid())
	}
}
