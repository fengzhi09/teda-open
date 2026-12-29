//go:build unix

package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func waitChildPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待夹具写出子进程 PID 文件 %s 超时", path)
	return 0
}

func newBoundaryOwner(t *testing.T, mode string, extraEnv ...string) (*Owner, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	childFile := filepath.Join(t.TempDir(), "child.pid")
	env := append([]string{"BOUNDARY_CHILD_PID=" + childFile}, extraEnv...)
	o := NewOwner(context.Background())
	o.executable = func(Agent) (launch, error) {
		return launch{
			program: exe,
			args:    []string{"-test.run=^TestAdviserBoundaryFixtureProcess$", "--", "--boundary-fixture", mode},
			env:     env,
		}, nil
	}
	t.Cleanup(o.Close)
	return o, childFile
}

// stickyPeerWrapper 包装真实 peerProcess，在前 N 次 Terminate 返回停止未确认，随后释放为真实终止。
// 用于确定性验证 CloseConversation、Owner.CloseWithReport、turn 失败文案与 ReconcileProcesses 全链路。
type stickyPeerWrapper struct {
	peerProcess
	blockTerminate atomic.Bool
}

func (w *stickyPeerWrapper) Terminate(grace, killWait time.Duration) StopReceipt {
	if w.blockTerminate.Load() {
		return StopReceipt{Confirmed: false, Detail: "模拟不可中断子进程仍存活"}
	}
	return w.peerProcess.Terminate(grace, killWait)
}

func (w *stickyPeerWrapper) ProbeAlive() bool {
	if w.blockTerminate.Load() {
		return true
	}
	return w.peerProcess.ProbeAlive()
}

func (w *stickyPeerWrapper) ReconcileStop(grace, killWait time.Duration) StopReceipt {
	return w.Terminate(grace, killWait)
}

func TestAdviserUnconfirmedStopSurfacedOnCloseCancelAndReconcile(t *testing.T) {
	oldAck, oldJoin, oldClose, oldGrace := cancelAckTimeout, joinTimeout, closeTimeout, procTermGrace
	cancelAckTimeout = 150 * time.Millisecond
	joinTimeout = 2 * time.Second
	closeTimeout = 3 * time.Second
	procTermGrace = 80 * time.Millisecond
	t.Cleanup(func() {
		cancelAckTimeout, joinTimeout, closeTimeout, procTermGrace = oldAck, oldJoin, oldClose, oldGrace
	})

	t.Run("close_conversation_and_owner_close_report_unconfirmed_then_reconcile", func(t *testing.T) {
		o, childFile := newBoundaryOwner(t, "spawn_sighup")
		var wrapped *stickyPeerWrapper
		o.wrapPeerProcess = func(p peerProcess) peerProcess {
			w := &stickyPeerWrapper{peerProcess: p}
			w.blockTerminate.Store(true)
			wrapped = w
			return w
		}
		t.Cleanup(func() {
			if wrapped != nil {
				wrapped.blockTerminate.Store(false)
				_ = wrapped.peerProcess.Terminate(100*time.Millisecond, 2*time.Second)
			}
		})

		s, err := o.Send("mcode", "", "u1", "启动")
		if err != nil {
			t.Fatal(err)
		}
		childPID := waitChildPIDFile(t, childFile)

		closeErr := o.CloseConversation(s.ConversationRef)
		if !errors.Is(closeErr, ErrStopUnconfirmed) {
			t.Fatalf("CloseConversation 在回收未确认时必须返回 ErrStopUnconfirmed，实际 %v", closeErr)
		}
		if len(o.UnconfirmedStops()) != 1 {
			t.Fatalf("UnconfirmedStops 应登记 1 条未确认记录：%+v", o.UnconfirmedStops())
		}

		// Owner.CloseWithReport 也必须如实上报未确认清单，不能静默返回成功。
		rep := o.CloseWithReport()
		if rep.Confirmed || len(rep.Unconfirmed) != 1 || !strings.Contains(rep.Summary, "停止未确认") {
			t.Fatalf("Owner.CloseWithReport 必须上报未确认项：%+v", rep)
		}
		if last := o.LastCloseReport(); last.Confirmed || len(last.Unconfirmed) != 1 {
			t.Fatalf("LastCloseReport 必须保留最近未确认总账：%+v", last)
		}

		// 解除阻断并执行按原归属 ReconcileProcesses，确认彻底回收零残留。
		wrapped.blockTerminate.Store(false)
		o.ReconcileProcesses(context.Background())
		if len(o.UnconfirmedStops()) != 0 {
			t.Fatalf("ReconcileProcesses 后未确认清单应清空：%+v", o.UnconfirmedStops())
		}
		waitPIDDead(t, childPID, 2*time.Second)
	})

	t.Run("turn_cancel_unconfirmed_process_does_not_claim_terminated", func(t *testing.T) {
		o, childFile := newBoundaryOwner(t, "spawn_ignore_term")
		var wrapped *stickyPeerWrapper
		o.wrapPeerProcess = func(p peerProcess) peerProcess {
			w := &stickyPeerWrapper{peerProcess: p}
			w.blockTerminate.Store(true)
			wrapped = w
			return w
		}
		t.Cleanup(func() {
			if wrapped != nil {
				wrapped.blockTerminate.Store(false)
				_ = wrapped.peerProcess.Terminate(100*time.Millisecond, 2*time.Second)
			}
		})

		s, err := o.Send("mcode", "", "u2", "卡住")
		if err != nil {
			t.Fatal(err)
		}
		childPID := waitChildPIDFile(t, childFile)
		if _, err := o.Cancel(s.ConversationRef, "u2"); err != nil {
			t.Fatal(err)
		}
		failed := waitStage(t, o, s.ConversationRef, StageFailed)
		if strings.Contains(failed.Error, "已断开其连接并终止进程") {
			t.Fatalf("进程组停止未确认时绝不能谎称已终止进程：%q", failed.Error)
		}
		if !strings.Contains(failed.Error, "进程组停止未确认") {
			t.Fatalf("应明确告知进程组停止未确认：%q", failed.Error)
		}
		if failed.Process == nil || failed.Process.State != ProcessStateStopUnconfirmed || failed.Process.StopConfirmed {
			t.Fatalf("快照 Process 应反映 stop_unconfirmed：%+v", failed.Process)
		}

		wrapped.blockTerminate.Store(false)
		o.ReconcileProcesses(context.Background())
		waitPIDDead(t, childPID, 2*time.Second)
	})
}

func TestAdviserBoundaryFixtureProcess(t *testing.T) {
	mode := ""
	for i, a := range os.Args {
		if a == "--boundary-fixture" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			break
		}
	}
	if mode == "" {
		return
	}
	signal.Ignore(syscall.SIGHUP)
	if mode == "spawn_ignore_term" || mode == "spawn_codex_wrapper" {
		signal.Ignore(syscall.SIGTERM)
	}
	childFile := os.Getenv("BOUNDARY_CHILD_PID")
	writeChildPID := func(pid int) {
		if childFile == "" {
			return
		}
		_ = os.WriteFile(childFile, []byte(strconv.Itoa(pid)), 0o600)
	}

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	var mu sync.Mutex
	reply := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(v)
	}
	sid := fmt.Sprintf("boundary-sess-%d", os.Getpid())
	sendChunk := func(text string) {
		reply(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": sid,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": text},
				},
			},
		})
	}

	var pendingID any
	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		id := m["id"]
		method, _ := m["method"].(string)
		switch method {
		case "initialize":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
		case "session/new":
			opts := []any{}
			if mode == "spawn_codex_wrapper" {
				opts = []any{
					map[string]any{
						"id": "mode", "name": "Mode", "type": "select", "currentValue": "read-only",
						"options": []any{
							map[string]any{"value": "read-only", "name": "Read only"},
							map[string]any{"value": "write", "name": "Write"},
						},
					},
					map[string]any{
						"id": "model", "name": "Model", "type": "select", "currentValue": "gpt-5.3-codex",
						"options": []any{
							map[string]any{"value": "gpt-5.3-codex", "name": "gpt-5.3-codex"},
						},
					},
				}
			}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": sid, "configOptions": opts}})
		case "session/set_config_option":
			opts := []any{map[string]any{
				"id": "permissionMode", "name": "Permission mode", "type": "select", "currentValue": "plan",
				"options": []any{
					map[string]any{"value": "default", "name": "Default"},
					map[string]any{"value": "plan", "name": "Plan"},
				},
			}}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": opts}})
		case "session/cancel":
			if mode == "spawn_late_exit" && pendingID != nil {
				pidToReply := pendingID
				pendingID = nil
				go func() {
					// 模拟迟退：延迟超过 cancelAckTimeout 后才尝试回复
					time.Sleep(400 * time.Millisecond)
					reply(map[string]any{"jsonrpc": "2.0", "id": pidToReply, "result": map[string]any{"stopReason": "cancelled"}})
				}()
			}
		case "session/prompt":
			switch mode {
			case "spawn_sighup":
				child := exec.Command("/bin/sleep", "365")
				if err := child.Start(); err == nil {
					writeChildPID(child.Process.Pid)
				}
				pendingID = id
				sendChunk("spawned-sighup-child")
			case "spawn_ignore_term", "spawn_codex_wrapper":
				child := exec.Command("/bin/sh", "-c", "trap '' TERM HUP; exec /bin/sleep 365")
				if err := child.Start(); err == nil {
					writeChildPID(child.Process.Pid)
				}
				pendingID = id
				sendChunk("spawned-ignore-term-child")
			case "spawn_late_exit":
				child := exec.Command("/bin/sleep", "365")
				if err := child.Start(); err == nil {
					writeChildPID(child.Process.Pid)
				}
				pendingID = id
				sendChunk("spawned-late-exit-child")
			case "inspect_env_and_fs":
				cwdEnts, _ := os.ReadDir(".")
				cwdNames := make([]string, 0, len(cwdEnts))
				for _, e := range cwdEnts {
					cwdNames = append(cwdNames, e.Name())
				}
				envKeys := make([]string, 0, len(os.Environ()))
				for _, kv := range os.Environ() {
					k, _, _ := strings.Cut(kv, "=")
					envKeys = append(envKeys, k)
				}
				report, _ := json.Marshal(map[string]any{
					"cwd_entries": cwdNames,
					"env_keys":    envKeys,
					"env_all":     strings.Join(os.Environ(), "\n"),
				})
				sendChunk(string(report))
				reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})

			}
		}
	}
	os.Exit(0)
}
