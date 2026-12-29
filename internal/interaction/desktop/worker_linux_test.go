//go:build linux

package desktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 轻量假 worker：忽略后端传入的 -I/-B/-u/-c 参数，按行回显请求 id。
// 用于在不启动 Xvfb/GTK/AT-SPI 的条件下验证受限子进程看门狗与回收顺序。
const fakeEchoWorkerScript = `#!/bin/sh
while IFS= read -r line; do
  [ -n "$line" ] || continue
  id=${line#*\"id\":}
  id=${id%%,*}
  # 偶数请求立即返回，奇数请求稍慢：复现“上一次调用的看门狗在下一次调用在途时才被调度”。
  case "$id" in
    *[02468]) ;;
    *) sleep 0.02 ;;
  esac
  printf '{"id":%s,"ok":true,"result":{"ok":true}}\n' "$id"
done
`

// 收到请求后写标记文件再长睡，供超时/取消用例确认请求已在途。
const fakeHangWorkerScript = `#!/bin/sh
while IFS= read -r line; do
  [ -n "$line" ] || continue
  id=$(printf '%s' "$line" | sed -n 's/.*"id"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p')
  printf '%s' "$id" > "$HOME/request-received"
  sleep 1000
done
`

func writeFakeWorker(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-worker.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("写入假 worker: %v", err)
	}
	return path
}

func newTestLinuxWorker(t *testing.T, worker string, timeout time.Duration) *linuxWorkerBackend {
	t.Helper()
	b := &linuxWorkerBackend{
		session:        ExplicitX11Session(":99", "unix:path=/tmp/teda-worker-test.bus", "", true),
		pythonExe:      worker,
		commandTimeout: timeout,
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func waitForWorkerMarker(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待假 worker 收到请求超时: %s", path)
		}
		time.Sleep(time.Millisecond)
	}
}

// 已完成调用的看门狗不得在下一次调用期间被 defer cancel 唤醒并误杀共享受限子进程。
// 这是 Xvfb E2E 偶发 EOF 的根因；此处用轻量 worker 稳定复现同一回收顺序。
func TestLinuxWorkerCompletedCallWatchdogDoesNotKillNextCall(t *testing.T) {
	b := newTestLinuxWorker(t, writeFakeWorker(t, fakeEchoWorkerScript), 2*time.Second)
	b.session.WorkDir = t.TempDir()

	firstPID := 0
	for i := 0; i < 200; i++ {
		var out map[string]any
		if err := b.call(context.Background(), "ping", map[string]any{"n": i}, &out); err != nil {
			t.Fatalf("第 %d 次调用失败: %v", i, err)
		}
		pid := b.WorkerPID()
		if pid == 0 {
			t.Fatalf("第 %d 次调用后受限子进程不应消失", i)
		}
		if firstPID == 0 {
			firstPID = pid
		}
		if pid != firstPID {
			t.Fatalf("已完成调用之间受限子进程被重建: %d -> %d（第 %d 次）", firstPID, pid, i)
		}
	}
}

// 超时路径必须在 call 返回前完成进程组回收，不能把终止留在后台与下一次调用竞争。
func TestLinuxWorkerTimeoutReclaimsProcessBeforeReturn(t *testing.T) {
	b := newTestLinuxWorker(t, writeFakeWorker(t, fakeHangWorkerScript), 100*time.Millisecond)
	b.session.WorkDir = t.TempDir()

	proc, err := b.ensureProcess()
	if err != nil {
		t.Fatalf("启动假 worker: %v", err)
	}
	var out map[string]any
	err = b.call(context.Background(), "hang", nil, &out)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时应返回 context.DeadlineExceeded，实际 %v", err)
	}
	select {
	case <-proc.done:
	default:
		t.Fatal("超时调用返回前必须完成受限子进程回收")
	}
	if pid := b.WorkerPID(); pid != 0 {
		t.Fatalf("超时回收后仍有受限子进程存活: pid=%d", pid)
	}
}

// 外部 ctx 在请求已到达 worker 后取消：call 返回取消前必须完成回收，且不误报为成功。
func TestLinuxWorkerCancelReclaimsProcessBeforeReturn(t *testing.T) {
	b := newTestLinuxWorker(t, writeFakeWorker(t, fakeHangWorkerScript), 5*time.Second)
	workDir := t.TempDir()
	b.session.WorkDir = workDir

	proc, err := b.ensureProcess()
	if err != nil {
		t.Fatalf("启动假 worker: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- b.call(ctx, "hang", nil, nil) }()
	waitForWorkerMarker(t, filepath.Join(workDir, "request-received"))
	cancel()

	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("外部取消应返回 context.Canceled，实际 %v", err)
	}
	select {
	case <-proc.done:
	default:
		t.Fatal("取消调用返回前必须完成受限子进程回收")
	}
	if pid := b.WorkerPID(); pid != 0 {
		t.Fatalf("取消回收后仍有受限子进程存活: pid=%d", pid)
	}
}
