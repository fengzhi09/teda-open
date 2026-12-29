package backend

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"teda/internal/session"
	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
	"testing"
)

type reviewProvider struct{ entries []sessioncatalog.Entry }

func (p reviewProvider) Name() string { return "codex" }
func (p reviewProvider) Note() string { return "" }
func (p reviewProvider) List(context.Context, string) ([]sessioncatalog.Entry, error) {
	return p.entries, nil
}
func reviewService(t *testing.T, p sessioncatalog.Provider) *Service {
	t.Helper()
	s, e := New(Config{Workspace: t.TempDir(), Token: "0123456789abcdef", Providers: []sessioncatalog.Provider{p}})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(s.Close)
	return s
}
func reviewDispatch(s *Service, name string, a map[string]any) (map[string]any, *uiprotocol.Problem) {
	a["api_version"] = "1"
	a["request_id"] = "r"
	r, _ := json.Marshal(a)
	out, p, _ := s.Dispatch(context.Background(), uiprotocol.Request{FuncName: name, FuncArgs: r})
	var m map[string]any
	json.Unmarshal(out, &m)
	return m, p
}
func TestReviewSourceExhaustion(t *testing.T) {
	entries := []sessioncatalog.Entry{}
	for i := 0; i < 100; i++ {
		entries = append(entries, sessioncatalog.Entry{Provider: "codex", ID: string(rune(1000 + i)), Title: "fixture", Path: "/synthetic", Openable: false})
	}
	s := reviewService(t, reviewProvider{entries})
	var n int
	for i := 0; i < 41; i++ {
		out, p := reviewDispatch(s, uiprotocol.FuncSourcesList, map[string]any{"resource": "session", "limit": 100})
		if p != nil {
			t.Fatal(p)
		}
		n = len(out["items"].([]any))
		for _, item := range out["items"].([]any) {
			if item.(map[string]any)["source_ref"] == "" {
				t.Fatal("刷新返回空引用")
			}
		}
	}
	t.Logf("第41次列举 items=%d sources=%d", n, len(s.sources))
	if n != 100 || len(s.sources) != 100 {
		t.Fatalf("来源刷新未复用: items=%d sources=%d", n, len(s.sources))
	}
}
func TestReviewCursorGrowth(t *testing.T) {
	s := reviewService(t, reviewProvider{[]sessioncatalog.Entry{{Provider: "codex", ID: "a"}, {Provider: "codex", ID: "b"}}})
	for i := 0; i < 500; i++ {
		reviewDispatch(s, uiprotocol.FuncSourcesList, map[string]any{"resource": "session", "limit": 1})
	}
	t.Logf("500次首页 cursors=%d sources=%d", len(s.cursors), len(s.sources))
	if len(s.cursors) > MaxCursors {
		t.Fatalf("游标未设上限: %d", len(s.cursors))
	}
}
func TestReviewProviderSymlink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "private.jsonl")
	body := `{"type":"session_meta","payload":{"id":"secret"}}` + "\n"
	os.WriteFile(outside, []byte(body), 0600)
	allowed := filepath.Join(t.TempDir(), "listed.jsonl")
	os.Symlink(outside, allowed)
	s := reviewService(t, reviewProvider{[]sessioncatalog.Entry{{Provider: "codex", ID: "synthetic", Path: allowed, Openable: true}}})
	out, p := reviewDispatch(s, uiprotocol.FuncSourcesList, map[string]any{"resource": "session"})
	if p != nil {
		t.Fatal(p)
	}
	items := out["items"].([]any)
	if len(items) == 0 {
		return
	}
	ref := items[0].(map[string]any)["source_ref"]
	_, p = reviewDispatch(s, uiprotocol.FuncSessionOpen, map[string]any{"source_ref": ref})
	if p == nil {
		t.Fatal("provider范围外符号链接被读取")
	}
}

type reviewCanceledOpener struct{ cancel context.CancelFunc }

func (o reviewCanceledOpener) Open(ctx context.Context, cwd, id string) (*session.Snapshot, error) {
	o.cancel()
	return session.FromMcodeMessages(session.McodeMeta{SessionID: id}, []session.McodeMessage{{Role: "user", Content: "synthetic"}}, nil), nil
}
func TestReviewCanceledPublication(t *testing.T) {
	s := reviewService(t, reviewProvider{})
	ctx, cancel := context.WithCancel(context.Background())
	s.cfg.Mcode = reviewCanceledOpener{cancel}
	ref := s.addSource(&source{resource: "session", provider: "mcode", nativeID: "a", kind: kindProvider, openable: true})
	raw, _ := json.Marshal(map[string]any{"api_version": "1", "request_id": "r", "source_ref": ref})
	out, p, _ := s.Dispatch(ctx, uiprotocol.Request{FuncName: uiprotocol.FuncSessionOpen, FuncArgs: raw})
	t.Logf("ctx=%v problem=%v snapshots=%d response=%s", ctx.Err(), p, len(s.snapshots), out)
	if p == nil || p.Code != uiprotocol.CodeCanceled || len(s.snapshots) != 0 {
		t.Fatal("取消后仍提交快照")
	}
}
func TestReviewEmptyCanceledFreeze(t *testing.T) {
	f, e := os.CreateTemp(t.TempDir(), "empty*.jsonl")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	snap, e := session.FreezeHandle(ctx, f, f.Name())
	t.Logf("已取消空文件 snap!=nil=%v err=%v", snap != nil, e)
	if !errors.Is(e, context.Canceled) || snap != nil {
		t.Fatal("预取消空文件仍冻结成功")
	}
}
func TestReviewDTOCredentialFields(t *testing.T) {
	s := reviewService(t, reviewProvider{})
	p := filepath.Join(t.TempDir(), "fixture.jsonl")
	os.WriteFile(p, []byte(`{"type":"token=synthetic-secret","payload":{"call_id":"api_key=synthetic-call-secret","text":"safe"}}`+"\n"), 0600)
	f, _ := os.Open(p)
	defer f.Close()
	ref := s.addSource(&source{kind: kindAllowFile, resource: "session", openable: true, path: p, handle: f})
	out, prob := reviewDispatch(s, uiprotocol.FuncSessionOpen, map[string]any{"source_ref": ref})
	if prob != nil {
		t.Fatal(prob)
	}
	raw, _ := json.Marshal(out["page"])
	if strings.Contains(string(raw), "synthetic-secret") || strings.Contains(string(raw), "synthetic-call-secret") {
		t.Fatal("DTO泄漏结构凭据")
	}
}
func TestReviewLooseNulls(t *testing.T) {
	s := reviewService(t, reviewProvider{})
	raw := []byte(`{"api_version":"1","request_id":null}`)
	out, p, _ := s.Dispatch(context.Background(), uiprotocol.Request{FuncName: uiprotocol.FuncCapabilitiesGet, FuncArgs: raw})
	if p == nil || p.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("null request_id 被接受: %s", out)
	}
}
func TestReviewTimelineSearch(t *testing.T) {
	s := reviewService(t, reviewProvider{})
	p := filepath.Join(t.TempDir(), "fixture.jsonl")
	payload := map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "shell", "call_id": "c1", "arguments": "rawneedle"}}
	raw, _ := json.Marshal(payload)
	os.WriteFile(p, append(raw, '\n'), 0600)
	f, _ := os.Open(p)
	defer f.Close()
	ref := s.addSource(&source{kind: kindAllowFile, resource: "session", openable: true, path: p, handle: f})
	out, prob := reviewDispatch(s, uiprotocol.FuncSessionOpen, map[string]any{"source_ref": ref})
	if prob != nil {
		t.Fatal(prob)
	}
	out, prob = reviewDispatch(s, uiprotocol.FuncSessionTimeline, map[string]any{"snapshot_ref": out["snapshot_ref"], "query": "c1"})
	if prob != nil {
		t.Fatal(prob)
	}
	if len(out["page"].(map[string]any)["entries"].([]any)) != 1 {
		t.Fatal("CallID/Raw查询语义丢失")
	}
}

func TestReviewSnapshotQuotaFailureDoesNotAddOrphan(t *testing.T) {
	s := reviewService(t, reviewProvider{})
	path := filepath.Join(t.TempDir(), "fixture.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"safe"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ref := s.addSource(&source{kind: kindAllowFile, resource: "session", openable: true, path: path, handle: f})
	for i := 0; i < MaxSnapshots; i++ {
		if _, p := reviewDispatch(s, uiprotocol.FuncSessionOpen, map[string]any{"source_ref": ref}); p != nil {
			t.Fatal(p)
		}
	}
	_, prob := reviewDispatch(s, uiprotocol.FuncSessionOpen, map[string]any{"source_ref": ref})
	if prob == nil || len(s.snapshots) != MaxSnapshots {
		t.Fatalf("失败打开改变配额: problem=%v retained=%d", prob, len(s.snapshots))
	}
}
