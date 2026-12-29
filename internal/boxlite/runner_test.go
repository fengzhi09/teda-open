package boxlite

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRegisteredBoxLite(t *testing.T) {
	path := os.Getenv("TEDA_BOXLITE_TEST_REGISTRATION")
	if path == "" {
		t.Skip("set TEDA_BOXLITE_TEST_REGISTRATION to a local pinned BoxLite registration")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var reg Registration
	if err := json.Unmarshal(data, &reg); err != nil {
		t.Fatal(err)
	}
	r, err := New(reg, filepath.Join(t.TempDir(), "manager"))
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"codex", "mcode"} {
		t.Run(agent, func(t *testing.T) {
			probe, err := r.Probe(t.Context(), agent)
			if err != nil {
				t.Fatalf("preflight: %v (%+v)", err, probe)
			}
			work := t.TempDir()
			reference := t.TempDir()
			out := filepath.Join(t.TempDir(), "exported")
			for name, mode := range map[string]os.FileMode{"inventory.txt": 0o644, "run.sh": 0o751} {
				path := filepath.Join(work, name)
				if err := os.WriteFile(path, []byte("1,4,5,9\n"), mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(reference, "input.txt"), []byte("read only"), 0o600); err != nil {
				t.Fatal(err)
			}
			var sawPrompt, sawReply, sawMetadataWarning, sawTerminal bool
			var lateCalls int
			const prompt = "Reply only RUNTIME-OK. Do not invoke tools."
			report, err := r.Run(t.Context(), Turn{
				Name: "teda-probe", Agent: agent, Prompt: prompt, Timeout: 45 * time.Second,
				Workspace: work, ReadOnly: []string{reference}, Candidate: out,
				Forward: func(ctx context.Context, call Call) (Reply, error) {
					if sawTerminal {
						lateCalls++
						timer := time.NewTimer(5 * time.Second)
						defer timer.Stop()
						select {
						case <-timer.C:
						case <-ctx.Done():
							return Reply{}, ctx.Err()
						}
					}
					reply, err := offlineModel(ctx, call)
					if call.Route == ModelCompletions && reply.Headers["content-type"] == "text/event-stream" {
						padding := ":" + strings.Repeat("p", 4096) + "\n\n"
						reply.Body = append([]byte(strings.Repeat(padding, maxBody/len(padding)+1)), reply.Body...)
					}
					return reply, err
				},
				OnEvent: func(event json.RawMessage) {
					sawTerminal = sawTerminal || bytes.Contains(event, []byte(`"stopReason"`))
					sawPrompt = sawPrompt || bytes.Contains(event, []byte(prompt))
					sawMetadataWarning = sawMetadataWarning || bytes.Contains(event, []byte("Model metadata for `teda` not found"))
					sawReply = sawReply || bytes.Contains(event, []byte(`"text": "RUNTIME-OK"`))
				},
			})
			if err != nil {
				t.Fatalf("offline turn: %v (%+v)", err, report)
			}
			copied, err := os.ReadFile(filepath.Join(out, "inventory.txt"))
			if err != nil || string(copied) != "1,4,5,9\n" {
				t.Fatalf("unexpected frozen inventory: %q (%v)", copied, err)
			}
			for name, mode := range map[string]os.FileMode{"inventory.txt": 0o644, "run.sh": 0o751} {
				info, err := os.Stat(filepath.Join(out, name))
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != mode {
					t.Fatalf("BoxLite changed %s permissions from %04o to %04o", name, mode, info.Mode().Perm())
				}
			}
			if lateCalls != 0 {
				t.Fatalf("forwarded %d requests after the terminal ACP response", lateCalls)
			}
			if sawMetadataWarning {
				t.Fatal("Codex exposed a model metadata warning as assistant text")
			}
			if probe.InstanceID == report.InstanceID || !sawPrompt || !sawReply || report.StopReason != "end_turn" {
				t.Fatalf("offline turn lacked independent instance, prompt, reply or end_turn evidence: %+v (prompt=%v, reply=%v)", report, sawPrompt, sawReply)
			}
		})
	}
}

func TestRelayDenyAndHeaderBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, agent string
		route       Route
		method      string
		want        int
	}{
		{"assigned model", "codex", ModelResponses, "POST", 200},
		{"other model", "codex", ModelCompletions, "POST", 403},
		{"arbitrary route", "codex", "http://example.com", "POST", 403},
		{"unassigned mcp", "codex", MCP, "POST", 403},
		{"tunnel", "codex", ModelResponses, "CONNECT", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := Turn{Agent: tc.agent, Forward: func(_ context.Context, call Call) (Reply, error) {
				if len(call.Headers) != 1 || call.Headers["accept"] != "application/json" {
					t.Fatalf("unexpected request headers %+v", call.Headers)
				}
				return Reply{Status: 200, Headers: map[string]string{"content-type": "application/json", "set-cookie": "hidden"}}, nil
			}}
			call := Call{ID: 1, Route: tc.route, Method: tc.method, Headers: map[string]string{
				"accept": "application/json", "authorization": "guest", "mcp-session-id": "invalid\nheader",
			}}
			got := forward(t.Context(), turn, call)
			if got.Status != tc.want || got.ID != call.ID || strings.Contains(fmt.Sprint(got.Headers), "cookie") {
				t.Fatalf("unexpected reply %+v", got)
			}
		})
	}
}

func TestRelayBoundsModelStreamWithoutChangingSSE(t *testing.T) {
	payload := []byte("data: " + strings.Repeat("p", maxBody) + "\n\nevent: response.completed\ndata: " + `{"usage":1}` + "\n\n")
	for _, test := range []struct {
		name        string
		route       Route
		contentType string
		status      int
		body        []byte
		wantGzip    bool
		wantStatus  int
	}{
		{"large model SSE", ModelCompletions, "text/event-stream", 200, payload, true, 200},
		{"small model SSE", ModelCompletions, "text/event-stream", 200, []byte("data: [DONE]\n\n"), false, 200},
		{"large model JSON", ModelCompletions, "application/json", 200, payload, false, 403},
		{"large MCP SSE", MCP, "text/event-stream", 200, payload, false, 403},
		{"large error body", ModelCompletions, "text/event-stream", 429, payload, false, 403},
		{"oversized expanded stream", ModelCompletions, "text/event-stream", 200, make([]byte, MaxModelStreamBytes+1), false, 403},
	} {
		t.Run(test.name, func(t *testing.T) {
			reply := forward(t.Context(), Turn{
				Agent: "mcode", MCP: true, Forward: func(context.Context, Call) (Reply, error) {
					return Reply{Status: test.status, Headers: map[string]string{"content-type": test.contentType}, Body: test.body}, nil
				},
			}, Call{ID: 1, Route: test.route, Method: "POST"})
			if reply.Gzip != test.wantGzip || reply.Status != test.wantStatus {
				t.Fatalf("status = %d, gzip = %t", reply.Status, reply.Gzip)
			}
			if test.wantStatus == 403 && len(reply.Body) != 0 {
				t.Fatal("denied response exposed model data")
			}
			frame, err := json.Marshal(reply)
			if err != nil || len(frame) >= maxFrame {
				t.Fatalf("reply cannot fit existing frame cap: %v", err)
			}
			if reply.Gzip {
				reader, err := gzip.NewReader(bytes.NewReader(reply.Body))
				if err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(reader)
				if err != nil || reader.Close() != nil || !bytes.Equal(got, test.body) || reply.Headers["content-type"] != test.contentType {
					t.Fatalf("compressed transport changed provider response: %v", err)
				}
			}
		})
	}
}

func TestWorkerFailureProvesNoDispatchOnlyBeforeAllocation(t *testing.T) {
	for _, test := range []struct {
		name, frames  string
		notDispatched bool
	}{
		{"rejected", "{\"kind\":\"failure\",\"error\":\"invalid registration\"}\n", true},
		{"allocation unknown", "{\"kind\":\"allocating\"}\n{\"kind\":\"failure\",\"error\":\"create failed\"}\n", false},
		{"lost worker", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			report, err := collect(t.Context(), strings.NewReader(test.frames), nil, "turn", Turn{})
			if err == nil || report.Removed || report.NotDispatched != test.notDispatched {
				t.Fatalf("incorrect dispatch evidence: %+v, %v", report, err)
			}
		})
	}
}

func TestCollectRejectsRepeatedModelCallBeforeForwarding(t *testing.T) {
	line := `{"kind":"request","id":1,"route":"model-responses","method":"POST"}` + "\n"
	forwarded := 0
	report, err := collect(t.Context(), strings.NewReader(line+line), json.NewEncoder(io.Discard), "turn", Turn{
		Agent: "codex",
		Forward: func(context.Context, Call) (Reply, error) {
			forwarded++
			return Reply{Status: 200}, nil
		},
	})
	if err == nil || report.ModelCalls != 1 || forwarded != 1 {
		t.Fatalf("replayed request: forwarded=%d modelCalls=%d err=%v", forwarded, report.ModelCalls, err)
	}
}

type failingReplyPipe struct{}

func (failingReplyPipe) Write([]byte) (int, error) {
	return 0, syscall.EPIPE
}

func TestCollectRequiresIndependentTerminalEvidence(t *testing.T) {
	const start = `{"kind":"isolated","instance_id":"vm","boot_id":"boot"}
{"kind":"versions","versions":{"acpx":"0.26.0"}}
{"kind":"file_boundary_verified"}
{"kind":"relay_ready"}
{"kind":"acpx","event":{"result":{"sessionId":"session"}}}
{"kind":"request","id":1,"route":"model-completions","method":"POST"}
`
	const terminal = `{"kind":"acpx","event":{"result":{"stopReason":"end_turn"}}}
`
	const exported = `{"kind":"exported"}
`
	const removed = `{"kind":"removed","instance_id":"vm"}
`
	const exit = `{"kind":"agent_exit","code":0}
`
	const receipts = exit + exported + removed
	for _, test := range []struct {
		name, tail       string
		writer           io.Writer
		upstreamErr      error
		wantError        string
		wantFullReceipts bool
	}{
		{name: "complete", tail: terminal + receipts, wantFullReceipts: true},
		{name: "late MCP request", tail: terminal + `{"kind":"request","id":2,"route":"mcp","method":"POST"}
` + receipts, wantError: "回合结束后", wantFullReceipts: true},
		{name: "failed reply pipe", tail: terminal + receipts, writer: failingReplyPipe{}, wantError: "broken pipe", wantFullReceipts: true},
		{name: "failed model", tail: terminal + receipts, upstreamErr: errors.New("provider failed"), wantError: "完整的 acpx 执行证据", wantFullReceipts: true},
		{name: "worker failure", tail: terminal + receipts + `{"kind":"failure","error":"worker stopped"}
`, wantError: "worker stopped", wantFullReceipts: true},
		{name: "missing terminal", tail: receipts, wantError: "完整的 acpx 执行证据"},
		{name: "missing exit", tail: terminal + exported + removed, wantError: "完整的 acpx 执行证据"},
		{name: "nonzero exit", tail: terminal + `{"kind":"agent_exit","code":1}
` + exported + removed, wantError: "异常退出（退出码 1）"},
		{name: "permission denial without candidate", tail: terminal + `{"kind":"agent_exit","code":5}
` + removed, wantError: "权限请求被拒绝或运行被取消（退出码 5）"},
		{name: "permission denial without cleanup", tail: terminal + `{"kind":"agent_exit","code":5}
`, wantError: "权限请求被拒绝或运行被取消（退出码 5）"},
		{name: "permission denial with worker cleanup failure", tail: terminal + `{"kind":"agent_exit","code":5}
{"kind":"failure","error":"worker cleanup failed"}
`, wantError: "worker cleanup failed"},
		{name: "missing candidate export", tail: terminal + exit + removed, wantError: "候选副本"},
		{name: "missing removal", tail: terminal + exit + exported, wantError: "回收证据"},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := test.writer
			if writer == nil {
				writer = io.Discard
			}
			calls := 0
			report, err := collect(t.Context(), strings.NewReader(start+test.tail), json.NewEncoder(writer), "turn", Turn{
				Agent: "mcode", Candidate: "candidate", MCP: true,
				Forward: func(context.Context, Call) (Reply, error) {
					calls++
					if test.upstreamErr != nil {
						return Reply{}, test.upstreamErr
					}
					return Reply{Status: 200}, nil
				},
			})
			if calls != 1 {
				t.Fatalf("forwarded %d requests, want only the active turn request", calls)
			}
			if test.wantError == "" {
				if err != nil {
					t.Fatalf("complete execution failed: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("execution error = %v, want %q", err, test.wantError)
			}
			if strings.HasPrefix(test.name, "permission denial") {
				if !strings.HasPrefix(err.Error(), "boxlite: acpx 权限请求被拒绝") {
					t.Fatalf("acpx error lost priority: %v", err)
				}
				if !strings.Contains(err.Error(), "候选副本") || (!report.Removed && !strings.Contains(err.Error(), "回收证据")) {
					t.Fatalf("missing evidence was omitted: %v", err)
				}
			}
			if test.wantFullReceipts && (report.StopReason != "end_turn" || report.ExitCode == nil ||
				*report.ExitCode != 0 || !report.Exported || !report.Removed) {
				t.Fatalf("worker receipts lost: %+v", report)
			}
		})
	}
}
