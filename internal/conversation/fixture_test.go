package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type scriptFixtureStep struct {
	Text              string   `json:"text"`
	Chunks            []string `json:"chunks,omitempty"`
	DelayMS           int      `json:"delay_ms,omitempty"`
	RequestPermission bool     `json:"request_permission,omitempty"`
	WaitCancel        bool     `json:"wait_cancel,omitempty"`
	SignalPromptFile  string   `json:"signal_prompt_file,omitempty"`
}

type scriptPromptRecord struct {
	Session string `json:"session"`
	Prompt  int    `json:"prompt"`
	Text    string `json:"text"`
	PermErr string `json:"perm_err,omitempty"`
}

func newScriptTestOwner(t *testing.T, steps []scriptFixtureStep) (*Owner, string) {
	t.Helper()
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "script.json")
	b, err := json.Marshal(steps)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scriptPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "prompts.jsonl")
	o := NewOwner(context.Background())
	o.executable = func(Agent) (launch, error) {
		return launch{
			program: os.Args[0],
			args:    []string{"-test.run=^TestScriptFixtureProcess$", "--", "--script-fixture", scriptPath},
			env:     []string{"SCRIPT_FIXTURE_LOG=" + logPath},
		}, nil
	}
	t.Cleanup(o.Close)
	return o, logPath
}

func readPromptLogOptional(t *testing.T, path string) []scriptPromptRecord {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read prompt log: %v", err)
	}
	var out []scriptPromptRecord
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec scriptPromptRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode prompt log %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func readPromptLog(t *testing.T, path string) []scriptPromptRecord {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("read prompt log: %v", err)
	}
	return readPromptLogOptional(t, path)
}

func allTranscriptText(s Snapshot) string {
	var b strings.Builder
	for _, e := range s.Entries {
		b.WriteString(e.Kind)
		b.WriteString(":")
		b.WriteString(e.Text)
		if e.Detail != nil {
			b.WriteString("\n")
			b.WriteString(e.Detail.Summary)
			b.WriteString("\n")
			b.WriteString(e.Detail.Body)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestScriptFixtureProcess(t *testing.T) {
	scriptPath, helper := "", false
	for i, a := range os.Args {
		if a == "--script-fixture" && i+1 < len(os.Args) {
			scriptPath, helper = os.Args[i+1], true
		}
	}
	if !helper {
		return
	}
	// 严格核对 Agent 工作目录仍是私有空临时目录，绝不是工程目录。
	if info, err := os.Stat("."); err != nil || info.Mode().Perm() != 0o700 {
		os.Exit(2)
	}
	if ents, err := os.ReadDir("."); err != nil || len(ents) != 0 {
		os.Exit(3)
	}
	rawScript, err := os.ReadFile(scriptPath)
	if err != nil {
		os.Exit(4)
	}
	var steps []scriptFixtureStep
	if err := json.Unmarshal(rawScript, &steps); err != nil {
		os.Exit(5)
	}
	logPath := os.Getenv("SCRIPT_FIXTURE_LOG")

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	var outMu sync.Mutex
	reply := func(v any) {
		outMu.Lock()
		defer outMu.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(v)
	}

	session := fmt.Sprintf("chat-sess-%d", os.Getpid())
	var cancelMu sync.Mutex
	var activeCancel chan struct{}
	var logMu sync.Mutex
	var permMu sync.Mutex
	permResp := make(chan string, 1)
	signalPrompt := func(path string, pNum int) {
		if path == "" {
			return
		}
		tmp := fmt.Sprintf("%s.%d.tmp", path, pNum)
		if os.WriteFile(tmp, []byte(fmt.Sprintf("%d\n", pNum)), 0o600) == nil {
			_ = os.Rename(tmp, path)
		}
	}
	sendChunks := func(chunks []string) {
		for _, ch := range chunks {
			reply(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": session,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": ch},
					},
				},
			})
		}
	}

	prompts := 0
	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		method, _ := m["method"].(string)
		if method == "" {
			if errObj, ok := m["error"].(map[string]any); ok {
				msg, _ := errObj["message"].(string)
				permMu.Lock()
				select {
				case permResp <- msg:
				default:
				}
				permMu.Unlock()
			}
			continue
		}
		id := m["id"]
		switch method {
		case "initialize":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
		case "session/new":
			options := []any{map[string]any{
				"id": "permissionMode", "name": "Permission mode", "type": "select", "currentValue": "default",
				"options": []any{
					map[string]any{"value": "default", "name": "Default"},
					map[string]any{"value": "plan", "name": "Plan"},
				},
			}}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": session, "configOptions": options}})
		case "session/set_config_option":
			options := []any{map[string]any{
				"id": "permissionMode", "name": "Permission mode", "type": "select", "currentValue": "plan",
				"options": []any{
					map[string]any{"value": "default", "name": "Default"},
					map[string]any{"value": "plan", "name": "Plan"},
				},
			}}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": options}})
		case "session/cancel":
			cancelMu.Lock()
			if activeCancel != nil {
				select {
				case activeCancel <- struct{}{}:
				default:
				}
			}
			cancelMu.Unlock()
		case "session/prompt":
			prompts++
			idx := prompts - 1
			text, _ := promptText(m)
			stepCancel := make(chan struct{}, 1)
			cancelMu.Lock()
			activeCancel = stepCancel
			cancelMu.Unlock()
			go func(reqID any, pNum, stepIdx int, pText string, cancelCh chan struct{}) {
				defer func() {
					cancelMu.Lock()
					if activeCancel == cancelCh {
						activeCancel = nil
					}
					cancelMu.Unlock()
				}()
				var step scriptFixtureStep
				if stepIdx < len(steps) {
					step = steps[stepIdx]
				} else {
					step = scriptFixtureStep{Text: "默认回复"}
				}
				rec := scriptPromptRecord{Session: session, Prompt: pNum, Text: pText}
				if step.RequestPermission {
					reply(map[string]any{
						"jsonrpc": "2.0",
						"id":      fmt.Sprintf("perm-%d", pNum),
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": session,
							"toolCall":  map[string]any{"toolCallId": "tc-1", "title": "bash"},
							"options":   []any{map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"}},
						},
					})
					select {
					case rec.PermErr = <-permResp:
					case <-time.After(2 * time.Second):
						rec.PermErr = "timeout"
					}
				}
				if logPath != "" {
					logMu.Lock()
					if f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
						b, _ := json.Marshal(rec)
						_, _ = f.Write(append(b, '\n'))
						_ = f.Close()
					}
					logMu.Unlock()
				}
				if step.WaitCancel {
					if len(step.Chunks) > 0 {
						sendChunks(step.Chunks)
					} else if step.Text != "" {
						sendChunks([]string{step.Text})
					}
					signalPrompt(step.SignalPromptFile, pNum)
					select {
					case <-cancelCh:
						reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
						return
					case <-time.After(5 * time.Second):
						reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
						return
					}
				}
				signalPrompt(step.SignalPromptFile, pNum)
				if step.DelayMS > 0 {
					select {
					case <-cancelCh:
						reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
						return
					case <-time.After(time.Duration(step.DelayMS) * time.Millisecond):
					}
				}
				chunks := step.Chunks
				if len(chunks) == 0 {
					chunks = []string{step.Text}
				}
				sendChunks(chunks)
				reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
			}(id, prompts, idx, text, stepCancel)
		}
	}
	os.Exit(0)
}
