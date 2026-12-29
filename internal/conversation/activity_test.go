package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type slowActivityChunk struct {
	Kind       string `json:"kind,omitempty"` // default agent_message_chunk; 可为 agent_thought_chunk
	Text       string `json:"text"`
	WaitFile   string `json:"wait_file,omitempty"`
	SignalFile string `json:"signal_file,omitempty"`
}

type slowActivityStep struct {
	SignalPromptFile string              `json:"signal_prompt_file,omitempty"`
	WaitStartFile    string              `json:"wait_start_file,omitempty"`
	Chunks           []slowActivityChunk `json:"chunks,omitempty"`
	WaitEndFile      string              `json:"wait_end_file,omitempty"`
	WaitCancel       bool                `json:"wait_cancel,omitempty"`
}

type slowActivityScript struct {
	AgentName  string             `json:"agent_name,omitempty"`
	AgentTitle string             `json:"agent_title,omitempty"`
	Steps      []slowActivityStep `json:"steps"`
}

func newSlowActivityOwner(t *testing.T, script slowActivityScript) *Owner {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "slow-activity.json")
	raw, err := json.Marshal(script)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scriptPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	o := NewOwner(context.Background())
	o.executable = func(Agent) (launch, error) {
		return launch{
			program: os.Args[0],
			args:    []string{"-test.run=^TestSlowActivityACPProcess$", "--", "--slow-activity-acp", scriptPath},
		}, nil
	}
	t.Cleanup(o.Close)
	return o
}

func waitFileExists(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待信号文件超时：%s", path)
}

func waitSnap(t *testing.T, o *Owner, ref string, pred func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last Snapshot
	for time.Now().Before(deadline) {
		snap, err := o.Get(ref)
		if err != nil {
			t.Fatal(err)
		}
		last = snap
		if pred(snap) {
			return snap
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("等待快照条件超时，最后快照：%+v activity=%+v", last, last.Activity)
	return Snapshot{}
}

// TestActivityCancelTransitionsAndNewTurnClean 覆盖取消中（cancelling）、已取消清空以及新轮无旧进度残留。
func TestActivityCancelTransitionsAndNewTurnClean(t *testing.T) {
	dir := t.TempDir()
	promptReady := filepath.Join(dir, "cancel.ready")
	o := newSlowActivityOwner(t, slowActivityScript{
		AgentName: "mcode",
		Steps: []slowActivityStep{
			{SignalPromptFile: promptReady, WaitCancel: true},
			{Chunks: []slowActivityChunk{{Text: "取消后的新一轮回复"}}},
		},
	})

	sent, err := o.Send("mcode", "", "cmd-cancel-1", "等我取消")
	if err != nil {
		t.Fatal(err)
	}
	waitFileExists(t, promptReady)
	waitSnap(t, o, sent.ConversationRef, func(s Snapshot) bool {
		return s.Activity != nil && s.Activity.Phase == ActivityPhaseWaitingModel
	})

	cancelling, err := o.Cancel(sent.ConversationRef, "cmd-cancel-1")
	if err != nil {
		t.Fatal(err)
	}
	if cancelling.Stage != StageResponding || cancelling.Activity == nil || cancelling.Activity.Phase != ActivityPhaseCancelling {
		t.Fatalf("取消受理时应立即暴露 cancelling 阶段：stage=%q activity=%+v", cancelling.Stage, cancelling.Activity)
	}

	cancelled := waitSnap(t, o, sent.ConversationRef, func(s Snapshot) bool {
		return s.Stage == StageCancelled
	})
	if cancelled.Activity != nil {
		t.Fatalf("cancelled 终态不得残留 Activity：%+v", cancelled.Activity)
	}

	// 新一轮继续：起始活动必须干净无旧取消状态。
	next, err := o.Send("mcode", sent.ConversationRef, "cmd-cancel-2", "新一轮")
	if err != nil {
		t.Fatal(err)
	}
	if next.Activity == nil || next.Activity.Phase != ActivityPhaseStarting || next.Activity.ResponseBytes != 0 || next.Activity.LastAction != nil {
		t.Fatalf("新一轮起始活动不得残留旧进度：%+v", next.Activity)
	}
	done := waitSnap(t, o, sent.ConversationRef, func(s Snapshot) bool {
		return s.LastCommandID == "cmd-cancel-2" && s.Stage == StageIdle
	})
	if done.Activity != nil {
		t.Fatalf("新一轮结束后不得残留 Activity：%+v", done.Activity)
	}
}

func TestSlowActivityACPProcess(t *testing.T) {
	scriptPath, helper := "", false
	for i, a := range os.Args {
		if a == "--slow-activity-acp" && i+1 < len(os.Args) {
			scriptPath, helper = os.Args[i+1], true
		}
	}
	if !helper {
		return
	}
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		os.Exit(11)
	}
	var script slowActivityScript
	if err := json.Unmarshal(raw, &script); err != nil {
		os.Exit(12)
	}

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	var outMu sync.Mutex
	reply := func(v any) {
		outMu.Lock()
		defer outMu.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(v)
	}

	touch := func(p string) {
		if p != "" {
			_ = os.WriteFile(p, []byte("1"), 0o600)
		}
	}

	var cancelMu sync.Mutex
	cancelCh := make(chan struct{}, 1)
	waitFileOrCancel := func(path string) bool {
		if path == "" {
			return false
		}
		for {
			if _, err := os.Stat(path); err == nil {
				return false
			}
			select {
			case <-cancelCh:
				return true
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	session := fmt.Sprintf("slow-act-sess-%d", os.Getpid())
	promptIdx := 0
	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		method, _ := m["method"].(string)
		id := m["id"]
		switch method {
		case "initialize":
			res := map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}
			if script.AgentName != "" || script.AgentTitle != "" {
				info := map[string]any{"name": script.AgentName, "version": "1.0.0"}
				if script.AgentTitle != "" {
					info["title"] = script.AgentTitle
				}
				res["agentInfo"] = info
			}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
		case "session/new":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": session, "configOptions": []any{}}})
		case "session/cancel":
			cancelMu.Lock()
			select {
			case cancelCh <- struct{}{}:
			default:
			}
			cancelMu.Unlock()
		case "session/prompt":
			var step slowActivityStep
			if promptIdx < len(script.Steps) {
				step = script.Steps[promptIdx]
			}
			promptIdx++
			// 清空可能残留的旧取消信号。
			select {
			case <-cancelCh:
			default:
			}
			go func(reqID any, st slowActivityStep) {
				touch(st.SignalPromptFile)
				if waitFileOrCancel(st.WaitStartFile) {
					reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
					return
				}
				for _, ch := range st.Chunks {
					if waitFileOrCancel(ch.WaitFile) {
						reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
						return
					}
					kind := ch.Kind
					if kind == "" {
						kind = "agent_message_chunk"
					}
					reply(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": session,
							"update": map[string]any{
								"sessionUpdate": kind,
								"content":       map[string]any{"type": "text", "text": ch.Text},
							},
						},
					})
					touch(ch.SignalFile)
				}
				if st.WaitCancel {
					<-cancelCh
					reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
					return
				}
				if waitFileOrCancel(st.WaitEndFile) {
					reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
					return
				}
				reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
			}(id, step)
		}
	}
	os.Exit(0)
}
