package tui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type route func(args map[string]any, base uiprotocol.Base) any

// fakeBackend 用 httptest 提供真实 HTTP JSON 往返：请求与响应都经 uiclient 的严格编解码。
type fakeBackend struct {
	mu    sync.Mutex
	names []string
	calls []map[string]any
}

func (f *fakeBackend) record(name string, args map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.names = append(f.names, name)
	f.calls = append(f.calls, args)
}

func (f *fakeBackend) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, got := range f.names {
		if got == name {
			n++
		}
	}
	return n
}

func (f *fakeBackend) argsOf(name string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []map[string]any{}
	for i, got := range f.names {
		if got == name {
			out = append(out, f.calls[i])
		}
	}
	return out
}

func asString(v any) string {
	text, _ := v.(string)
	return text
}

func asInt(v any) int {
	number, _ := v.(float64)
	return int(number)
}

func newBackend(t *testing.T, routes map[string]route) (*uiclient.Client, *fakeBackend) {
	t.Helper()
	fb := &fakeBackend{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req uiprotocol.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var args map[string]any
		_ = json.Unmarshal(req.FuncArgs, &args)
		fb.record(req.FuncName, args)
		base := uiprotocol.Base{
			APIVersion: uiprotocol.APIVersion,
			RequestID:  asString(args["request_id"]),
			InstanceID: "test-instance",
		}
		w.Header().Set("Content-Type", "application/json")
		handler, ok := routes[req.FuncName]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
				APIVersion: base.APIVersion, RequestID: base.RequestID, InstanceID: base.InstanceID,
				Error: uiprotocol.Problem{Code: uiprotocol.CodeUnknownFunction, Message: "unknown"},
			})
			return
		}
		out := handler(args, base)
		if problem, isProblem := out.(*uiprotocol.Problem); isProblem {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
				APIVersion: base.APIVersion, RequestID: base.RequestID, InstanceID: base.InstanceID,
				Error: *problem,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	client, err := uiclient.New(uiclient.Config{
		URL: srv.URL, Token: "test-token", InstanceID: "test-instance", Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client, fb
}

// drainPollRounds 是每次 drain 模拟的轮询轮数：恰好跨过详情刷新周期，
// 周期刷新执行过一次之后就停，自续的轮询不会无限执行。
const drainPollRounds = taskDetailEvery

type drainState struct{ polls int }

// drain 逐层执行命令并把回执喂回 Update，覆盖 tea.Batch 与 Update 返回的后续命令。
// 轮询间隔在模拟期间缩到毫秒，不让用例真等一秒；生产间隔由专门的用例钉住。
func drain(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	production := taskPollInterval
	taskPollInterval = time.Millisecond
	defer func() { taskPollInterval = production }()
	drainItem(t, m, cmd, &drainState{})
}

func drainItem(t *testing.T, m *model, cmd tea.Cmd, state *drainState) {
	t.Helper()
	for depth := 0; cmd != nil && depth < 12; depth++ {
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, item := range batch {
				if item != nil {
					drainItem(t, m, item, state)
				}
			}
			return
		}
		if _, ok := msg.(taskPollMsg); ok {
			if state.polls == drainPollRounds {
				return
			}
			state.polls++
		}
		_, next := m.Update(msg)
		cmd = next
	}
}

func press(m *model, msg tea.KeyPressMsg) tea.Cmd {
	_, cmd := m.handleKey(msg)
	return cmd
}

// startLookupFor 直接按匹配结果进入查找阶段，等价于输入框已敲出该后缀语法。
func startLookupFor(m *model, match Match) (bool, tea.Cmd) {
	st := &m.picker.selector
	m.invalidateSelector()
	st.active = true
	st.match = match
	st.cursor, st.offset = 0, 0
	st.candidates = nil
	st.gaps = nil
	st.note = ""
	return true, m.startLookup(match)
}

func key(text string) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: rune(text[0]), Text: text}
}

func entry(id string, line, turn int, kind, name, summary, status string) uiprotocol.Entry {
	return uiprotocol.Entry{
		EntryID: id, Ref: uiprotocol.Ref{Line: line, Turn: turn},
		Kind: kind, Name: name, Summary: summary, Status: status, HasBody: true,
	}
}

func openOut(base uiprotocol.Base, snapshot, label string, turns []int, page uiprotocol.Page) uiprotocol.SessionOpenOut {
	return uiprotocol.SessionOpenOut{
		Base: base, SnapshotRef: snapshot, ContentDigest: "sha256:demo", LineKind: "jsonl",
		Bytes: 512, Lines: 6, Turns: len(turns), TurnNumbers: turns,
		Source: uiprotocol.SourceItem{
			SourceRef: "src-1", Resource: uiprotocol.ResourceSession,
			Provider: "codex", Title: label, Label: label, Openable: true,
		},
		Gaps: []uiprotocol.Gap{{Line: 6, Message: "压缩边界"}},
		Page: page,
	}
}

func page1() uiprotocol.Page {
	return uiprotocol.Page{
		Entries: []uiprotocol.Entry{
			entry("e1", 1, 1, "call", "shell", "go test", "pending"),
			entry("e2", 2, 1, "result", "shell", "FAIL", "failed"),
		},
		NextCursor: "c2",
		Complete:   false,
	}
}

func page2() uiprotocol.Page {
	return uiprotocol.Page{
		Entries: []uiprotocol.Entry{
			entry("e3", 3, 2, "call", "shell", "go vet", "pending"),
			entry("e4", 4, 2, "result", "shell", "ok", "success"),
		},
		Complete: true,
	}
}

func sessionRoutes(t *testing.T, snapshot, label string) map[string]route {
	t.Helper()
	return map[string]route{
		uiprotocol.FuncSessionOpen: func(args map[string]any, base uiprotocol.Base) any {
			return openOut(base, snapshot, label, []int{1, 2}, page1())
		},
		uiprotocol.FuncSessionTimeline: func(args map[string]any, base uiprotocol.Base) any {
			out := uiprotocol.SessionTimelineOut{Base: base, SnapshotRef: snapshot}
			switch {
			case asInt(args["anchor_line"]) == 3:
				out.Page = page2()
				out.SelectedRef = &uiprotocol.Ref{Line: 3, Turn: 2}
			case asString(args["cursor"]) == "c2":
				out.Page = page2()
			default:
				out.Page = page1()
			}
			return out
		},
		uiprotocol.FuncSessionEvidence: func(args map[string]any, base uiprotocol.Base) any {
			line := asInt(args["line"])
			return uiprotocol.SessionEvidenceOut{
				Base: base, SnapshotRef: snapshot,
				Ref:  uiprotocol.Ref{Line: line, Turn: asInt(args["turn"])},
				Kind: "result", Name: "shell", Summary: "证据", Status: "failed",
				Body: "body-" + asString(args["request_id"]), Partial: true, PartialReason: "32KiB 上限",
			}
		},
		uiprotocol.FuncSessionRelease: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.SessionReleaseOut{Base: base, SnapshotRef: asString(args["snapshot_ref"]), Status: "released"}
		},
		uiprotocol.FuncDiagnosisLocal: func(args map[string]any, base uiprotocol.Base) any {
			return uiprotocol.DiagnosisLocalOut{
				Base: base, SnapshotRef: snapshot, SourceRef: "src-1", ContentDigest: "sha256:demo",
				Turn: asInt(args["turn"]), Summary: "本地结论",
				Findings: []uiprotocol.Finding{{Level: "fact", Title: "失败", Detail: "首次失败",
					Refs: []uiprotocol.Ref{{Line: 3, Turn: 2}}}},
			}
		},
	}
}

func baseCaps() uiprotocol.CapabilitiesOut {
	return uiprotocol.CapabilitiesOut{
		Base:           uiprotocol.Base{APIVersion: uiprotocol.APIVersion, InstanceID: "test-instance"},
		WorkspaceLabel: "/workspace/demo",
		Resources:      uiprotocol.SupportedResources,
		Functions:      uiprotocol.SupportedFunctions,
		Semantic:       uiprotocol.SemanticCapabilities{ModelConfigured: true},
		Knowledge:      uiprotocol.KnowledgeCapabilities{Configured: true, TaskID: "task-1", Purpose: "diag", EndpointHost: "127.0.0.1"},
	}
}

func semanticRoutes(t *testing.T, snapshot string, submitArgs *[]map[string]any) map[string]route {
	t.Helper()
	routes := sessionRoutes(t, snapshot, "demo.jsonl")
	routes[uiprotocol.FuncDiagnosisPrepare] = func(args map[string]any, base uiprotocol.Base) any {
		refs := make([]uiprotocol.Ref, 0, 8)
		for i := 0; i < 8; i++ {
			refs = append(refs, uiprotocol.Ref{Line: 10 + i, Turn: 1, CallID: "c1"})
		}
		return uiprotocol.DiagnosisPrepareOut{
			Base: base, PlanRef: "plan-1", PlanDigest: "sha256:plan",
			Destination:   uiprotocol.SemanticDestination{Host: "127.0.0.1", Model: "model-x"},
			DisplayedRefs: refs,
			Scope:         uiprotocol.PlanScope{SnapshotRef: snapshot, ContentDigest: "sha256:demo", Turn: 0, RefCount: 8, RequestBytes: 2048},
			ScopeSummary:  "全快照 8 条引用",
		}
	}
	routes[uiprotocol.FuncDiagnosisSubmit] = func(args map[string]any, base uiprotocol.Base) any {
		if submitArgs != nil {
			*submitArgs = append(*submitArgs, args)
		}
		return uiprotocol.DiagnosisSubmitOut{
			Base: base, PlanRef: asString(args["plan_ref"]), SnapshotRef: snapshot, Turn: 0,
			Summary: "语义结论", Findings: []uiprotocol.Finding{{Level: "inference", Title: "模型判断", Detail: "细节"}},
		}
	}
	return routes
}
