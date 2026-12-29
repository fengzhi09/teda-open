package sessioncatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

type fakeConn struct {
	responses map[string]any
	calls     []string
	closed    bool
}

func (f *fakeConn) Call(ctx context.Context, method string, params any, result any) error {
	f.calls = append(f.calls, method)
	raw, ok := f.responses[method]
	if !ok {
		return fmt.Errorf("没有 %s 的样例", method)
	}
	payload, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(payload, result)
}

func (f *fakeConn) Notify(method string, params any) error {
	f.calls = append(f.calls, method)
	return nil
}

func (f *fakeConn) Close() error { f.closed = true; return nil }

func TestWriteMethodsAreRejected(t *testing.T) {
	for _, method := range []string{"thread/new", "thread/resume", "session/load", "session/new", "turn/start"} {
		if err := (&procConn{}).Call(context.Background(), method, nil, nil); !errors.Is(err, ErrMethodNotAllowed) {
			t.Fatalf("%s 应被拒绝，实际 %v", method, err)
		}
		if err := (&procConn{}).Notify(method, nil); !errors.Is(err, ErrMethodNotAllowed) {
			t.Fatalf("通知 %s 应被拒绝，实际 %v", method, err)
		}
	}
}

type stubProvider struct {
	name    string
	entries []Entry
	err     error
	block   bool
}

func (s *stubProvider) Name() string { return s.name }
func (s *stubProvider) Note() string { return "" }
func (s *stubProvider) List(ctx context.Context, cwd string) ([]Entry, error) {
	if s.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.entries, s.err
}

func TestCatalogKeepsPerProviderFailure(t *testing.T) {
	catalog := &Catalog{Providers: []Provider{
		&stubProvider{name: "codex", entries: []Entry{{Provider: "codex", ID: "a"}}},
		&stubProvider{name: "mcode", err: errors.New("未找到 mcode 可执行文件")},
	}, Timeout: time.Second}
	result := catalog.List(context.Background(), "/x")
	if len(result.Entries) != 1 {
		t.Fatalf("可用来源的条目应保留，实际 %d", len(result.Entries))
	}
	if result.Statuses[1].Err == nil {
		t.Fatal("失败来源应保留错误")
	}
}

func TestCatalogTimeout(t *testing.T) {
	catalog := &Catalog{Providers: []Provider{&stubProvider{name: "codex", block: true}}, Timeout: 50 * time.Millisecond}
	result := catalog.List(context.Background(), "/x")
	if result.Statuses[0].Err == nil {
		t.Fatal("超时来源应报告错误")
	}
}

func TestCatalogCapsEntries(t *testing.T) {
	many := make([]Entry, MaxEntriesPerProvider+50)
	for i := range many {
		many[i] = Entry{Provider: "codex", ID: fmt.Sprintf("id-%d", i)}
	}
	catalog := &Catalog{Providers: []Provider{&stubProvider{name: "codex", entries: many}}, Timeout: time.Second}
	if got := len(catalog.List(context.Background(), "/x").Entries); got != MaxEntriesPerProvider {
		t.Fatalf("条目应被限制在 %d，实际 %d", MaxEntriesPerProvider, got)
	}
}
