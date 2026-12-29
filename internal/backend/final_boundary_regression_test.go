package backend

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"teda/internal/session"
	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
	"testing"
)

type mutableFinalProvider struct{ entries []sessioncatalog.Entry }

func (p *mutableFinalProvider) Name() string { return "codex" }
func (p *mutableFinalProvider) Note() string { return "token=synthetic-status-secret" }
func (p *mutableFinalProvider) List(context.Context, string) ([]sessioncatalog.Entry, error) {
	return p.entries, nil
}

func finalListedRef(t *testing.T, s *Service) string {
	t.Helper()
	out, p := reviewDispatch(s, uiprotocol.FuncSourcesList, map[string]any{"resource": "session"})
	if p != nil {
		t.Fatal(p)
	}
	return out["items"].([]any)[0].(map[string]any)["source_ref"].(string)
}

func TestFinalReviewRefreshIdentity(t *testing.T) {
	s := reviewService(t, reviewProvider{[]sessioncatalog.Entry{{Provider: "codex", ID: "a", Path: "/synthetic", Openable: false}}})
	first, second := finalListedRef(t, s), finalListedRef(t, s)
	t.Logf("first=%q second=%q", first, second)
	if first == "" || second != first {
		t.Fatal("刷新未保留有效来源引用")
	}
}

func TestFinalReviewProviderRevocation(t *testing.T) {
	p := &mutableFinalProvider{}
	s := reviewService(t, p)
	initial := filepath.Join(t.TempDir(), "initial.jsonl")
	changed := filepath.Join(t.TempDir(), "other.jsonl")
	os.WriteFile(initial, []byte(`{"type":"session_meta","payload":{"id":"a"}}`+"\n"), 0600)
	os.WriteFile(changed, []byte(`{"type":"session_meta","payload":{"id":"b"}}`+"\n"), 0600)
	p.entries = []sessioncatalog.Entry{{Provider: "codex", ID: "a", Path: initial, CWD: s.cfg.Workspace, Openable: true}}
	ref := finalListedRef(t, s)
	p.entries = []sessioncatalog.Entry{{Provider: "codex", ID: "a", Path: changed, CWD: t.TempDir(), Openable: false}}
	out, problem := reviewDispatch(s, uiprotocol.FuncSessionOpen, map[string]any{"source_ref": ref})
	t.Logf("revoked open problem=%v snapshot=%v", problem, out["snapshot_ref"])
	if problem == nil {
		t.Fatal("已变更授权来源仍可打开")
	}
}

func TestFinalReviewProviderAncestorEscape(t *testing.T) {
	base := t.TempDir()
	directory := filepath.Join(base, "listed")
	os.Mkdir(directory, 0700)
	initial := filepath.Join(directory, "session.jsonl")
	os.WriteFile(initial, []byte(`{"type":"session_meta","payload":{"id":"a"}}`+"\n"), 0600)
	p := &mutableFinalProvider{}
	s := reviewService(t, p)
	p.entries = []sessioncatalog.Entry{{Provider: "codex", ID: "a", Path: initial, CWD: s.cfg.Workspace, Openable: true}}
	ref := finalListedRef(t, s)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "session.jsonl"), []byte(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"OUTSIDE_SYNTHETIC_BODY"}]}}`+"\n"), 0600)
	os.Rename(directory, filepath.Join(base, "original"))
	os.Symlink(outside, directory)
	out, problem := reviewDispatch(s, uiprotocol.FuncSessionOpen, map[string]any{"source_ref": ref})
	if problem != nil {
		return
	}
	ev, problem := reviewDispatch(s, uiprotocol.FuncSessionEvidence, map[string]any{"snapshot_ref": out["snapshot_ref"], "line": 1})
	t.Logf("outside body=%v problem=%v", ev["body"], problem)
	if strings.Contains(ev["body"].(string), "OUTSIDE_SYNTHETIC_BODY") {
		t.Fatal("来源目录变化后读到其他文件")
	}
}

func TestFinalReviewMetadata(t *testing.T) {
	p := &mutableFinalProvider{entries: []sessioncatalog.Entry{{Provider: "codex", ID: "token=synthetic-id-secret", Title: "token=synthetic-title-secret", Path: "/synthetic", Openable: false}}}
	s := reviewService(t, p)
	out, problem := reviewDispatch(s, uiprotocol.FuncSourcesList, map[string]any{"resource": "session"})
	if problem != nil {
		t.Fatal(problem)
	}
	raw, _ := json.Marshal(out)
	t.Logf("metadata=%s", raw)
	if strings.Contains(string(raw), "synthetic-title-secret") || strings.Contains(string(raw), "synthetic-status-secret") || strings.Contains(string(raw), "synthetic-id-secret") {
		t.Fatal("来源元数据泄漏结构凭据")
	}
}

type closingFinalOpener struct{ s *Service }

func (o closingFinalOpener) Open(context.Context, string, string) (*session.Snapshot, error) {
	o.s.Close()
	return session.FromMcodeMessages(session.McodeMeta{SessionID: "a"}, []session.McodeMessage{{Role: "user", Content: "synthetic"}}, nil), nil
}
func TestFinalReviewClosedPublication(t *testing.T) {
	s := reviewService(t, reviewProvider{})
	s.cfg.Mcode = closingFinalOpener{s}
	ref := s.addSource(&source{resource: "session", provider: "mcode", nativeID: "a", kind: kindProvider, openable: true})
	out, problem := reviewDispatch(s, uiprotocol.FuncSessionOpen, map[string]any{"source_ref": ref})
	t.Logf("close-during-open problem=%v snapshot=%v retained=%d", problem, out["snapshot_ref"], len(s.snapshots))
	if problem == nil || len(s.snapshots) != 0 {
		t.Fatal("关闭后台后仍发布快照")
	}
}

func TestFinalReviewCanceledTimeline(t *testing.T) {
	s := reviewService(t, reviewProvider{})
	snap := session.FromMcodeMessages(session.McodeMeta{SessionID: "a"}, []session.McodeMessage{{Role: "user", Content: "synthetic"}}, nil)
	s.snapshots["x"] = &snapshotEntry{ref: "x", snap: snap, src: &source{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	args, _ := json.Marshal(map[string]any{"api_version": "1", "request_id": "r", "snapshot_ref": "x"})
	_, problem, _ := s.Dispatch(ctx, uiprotocol.Request{FuncName: uiprotocol.FuncSessionTimeline, FuncArgs: args})
	t.Logf("canceled timeline problem=%v", problem)
	if problem == nil || problem.Code != uiprotocol.CodeCanceled {
		t.Fatal("公开入口忽略取消")
	}
}

func TestFinalReviewConcurrentSourceRefresh(t *testing.T) {
	s := reviewService(t, reviewProvider{})
	ref := s.addSource(&source{kind: kindProvider, provider: "codex", nativeID: "a", path: "/synthetic"})
	src, _ := s.lookupSource(ref)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			s.addSource(&source{kind: kindProvider, provider: "codex", nativeID: "a", path: "/synthetic", title: "new", openable: true})
		}
	}()
	for i := 0; i < 1000; i++ {
		_ = src.item()
	}
	wg.Wait()
}

func TestFinalReviewOpenOutputBudget(t *testing.T) {
	s := reviewService(t, reviewProvider{})
	path := filepath.Join(t.TempDir(), "invalid.jsonl")
	os.WriteFile(path, []byte(strings.Repeat("x\n", 10000)), 0600)
	f, _ := os.Open(path)
	defer f.Close()
	ref := s.addSource(&source{kind: kindAllowFile, resource: "session", openable: true, path: path, handle: f})
	args, _ := json.Marshal(map[string]any{"api_version": "1", "request_id": "r", "source_ref": ref})
	raw, problem, _ := s.Dispatch(context.Background(), uiprotocol.Request{FuncName: uiprotocol.FuncSessionOpen, FuncArgs: args})
	t.Logf("input=20000 output=%d page_budget=%d problem=%v", len(raw), MaxPageBytes, problem)
	if problem != nil || len(raw) > 1<<20 {
		t.Fatal("输出超过总预算或正常有界打开失败")
	}
	var result uiprotocol.SessionOpenOut
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.GapCount < 10000 || !result.GapsPartial || len(result.Gaps) > 256 {
		t.Fatal("缺口截断未明确标记")
	}
}
