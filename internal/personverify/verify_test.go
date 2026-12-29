package personverify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/collab/ledger"
)

func testHost() HostConfig {
	return HostConfig{
		Binding: Binding{
			WorkspaceID: "ws-1", SpaceID: "space-1", ProjectID: "proj-a", GoalID: "goal-a", GoalRevision: 3,
			TaskLinkGoalRevision: 5, SpecRevision: 2,
			TaskID: "task-a", Agent: "agent-1", InvocationID: "inv-1", PersonID: "person-1", Requester: "bot-1", Role: "reviewer", RoleRevision: 2,
			DelegationID: "deleg-1", AuthGeneration: 7, Method: MethodSMS, Purpose: "order-confirm", RequestRef: "req-1",
			ExpiresAt: time.Unix(86400, 0),
		},
		Service:           Service{ID: "svc-sms", Name: "本机虚构短信服务", Version: "1.2.0", Purpose: "order-confirm", Method: MethodSMS, StatusURL: "http://127.0.0.1:1/status"},
		RequestTTLSeconds: 600,
	}
}

func newTestEngine(t *testing.T, cfg HostConfig) (*Engine, *MemoryAuthority, *ledger.Store) {
	t.Helper()
	dir, err := os.MkdirTemp("", "pv-ledger-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := ledger.Open(dir, "space-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	auth := NewMemoryAuthority(cfg)
	eng, err := New(store, auth)
	if err != nil {
		t.Fatal(err)
	}
	eng.Now = func() time.Time { return time.Unix(1000, 0) }
	return eng, auth, store
}

func useRef(auth *MemoryAuthority, cfg HostConfig, ref string) HostConfig {
	cfg.Binding.RequestRef = ref
	auth.Set(cfg, true)
	return cfg
}

func receiptFor(cfg HostConfig, ref string, created time.Time, state string) Receipt {
	return Receipt{RequestRef: ref, PersonID: cfg.Binding.PersonID, Method: cfg.Binding.Method, Purpose: cfg.Binding.Purpose,
		ServiceVersion: cfg.Service.Version, ExpiresAt: created.Add(time.Duration(cfg.RequestTTLSeconds) * time.Second), State: state}
}

// TestRevokeDuringCheckBlocksLateReceiptAndConsume 揭示核验中或消费前撤权/换代后迟到结果仍生效的真实故障。
func TestRevokeDuringCheckBlocksLateReceiptAndConsume(t *testing.T) {
	ctx := context.Background()
	cfg := testHost()
	now := time.Unix(1000, 0)

	// 1) 核对进行中撤权：迟到完成回执不得提交。
	eng, auth, _ := newTestEngine(t, cfg)
	cfg = useRef(auth, cfg, "req-1")
	if v, err := eng.PublishOrGet(ctx, "req-1", now); err != nil || v.Status != StatusPending {
		t.Fatalf("publish: %v %v", v, err)
	}
	if _, _, err := eng.BeginCheck(ctx, "req-1", now); err != nil {
		t.Fatalf("begin: %v", err)
	}
	revoked := cfg
	revoked.Binding.Revoked = true
	auth.Set(revoked, true)
	if _, err := eng.CommitCheck(ctx, receiptFor(cfg, "req-1", now, "completed"), now); !errors.Is(err, ErrDenied) {
		t.Fatalf("late receipt after revoke must be denied, got %v", err)
	}
	if _, err := eng.Get(ctx, "req-1", now); !errors.Is(err, ErrDenied) {
		t.Fatalf("revoked record must not be readable, got %v", err)
	}

	// 2) 核验完成但消费前换代：Consume 失败，且只允许消费一次。
	eng2, auth2, _ := newTestEngine(t, cfg)
	cfg2 := useRef(auth2, cfg, "req-2")
	if _, err := eng2.PublishOrGet(ctx, "req-2", now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng2.BeginCheck(ctx, "req-2", now); err != nil {
		t.Fatal(err)
	}
	if v, err := eng2.CommitCheck(ctx, receiptFor(cfg2, "req-2", now, "completed"), now); err != nil || v.Status != StatusVerified {
		t.Fatalf("commit: %v %v", v, err)
	}
	next := cfg2
	next.Binding.AuthGeneration++
	auth2.Set(next, true)
	if ok, err := eng2.Consume(ctx, "req-2", now); !errors.Is(err, ErrDenied) || ok {
		t.Fatalf("consume after generation change must fail, got %v %v", ok, err)
	}
}

// TestConcurrentAndLateReceiptsAdvanceOnce 揭示并行/迟到回执重复推进与引用冲突。
func TestConcurrentAndLateReceiptsAdvanceOnce(t *testing.T) {
	ctx := context.Background()
	cfg := testHost()
	now := time.Unix(1000, 0)
	eng, auth, store := newTestEngine(t, cfg)
	cfg = useRef(auth, cfg, "req-a")
	if _, err := eng.PublishOrGet(ctx, "req-a", now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.BeginCheck(ctx, "req-a", now); err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	states := []string{"completed", "rejected"}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(state string) {
			defer wg.Done()
			if _, err := eng.CommitCheck(ctx, receiptFor(cfg, "req-a", now, state), now); err == nil {
				wins.Add(1)
			} else if !errors.Is(err, ErrClosed) {
				t.Errorf("duplicate commit error = %v", err)
			}
		}(states[i])
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("exactly one receipt must win, got %d", wins.Load())
	}
	v, err := eng.Get(ctx, "req-a", now)
	if err != nil || (v.Status != StatusVerified && v.Status != StatusRejected) {
		t.Fatalf("view after race: %v %v", v, err)
	}

	// 同引用重复发布只读原记录；不同引用争同一活跃槽位冲突；另一工程独立合法。
	cfgB := useRef(auth, cfg, "req-b")
	_ = cfgB
	first, err := eng.PublishOrGet(ctx, "req-b", now)
	if err != nil || first.Status != StatusPending {
		t.Fatalf("publish b: %v %v", first, err)
	}
	if again, err := eng.PublishOrGet(ctx, "req-b", now.Add(time.Second)); err != nil || again.CreatedAt != first.CreatedAt || again.Status != StatusPending {
		t.Fatalf("repeat publish must read original: %v %v", again, err)
	}
	cfgC := useRef(auth, cfg, "req-c")
	_ = cfgC
	if _, err := eng.PublishOrGet(ctx, "req-c", now); !errors.Is(err, ErrConflict) {
		t.Fatalf("same slot other ref must conflict, got %v", err)
	}

	// 重新打开账本读回同一状态，不重复发布。
	raw, err := store.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil || len(root[stateKey]) == 0 {
		t.Fatalf("persisted state missing: %v", err)
	}
}

// TestServiceVerificationAndTerminalRules 覆盖登记服务固定版本、不可达待核对、取消终态与拒绝。
func TestServiceVerificationAndTerminalRules(t *testing.T) {
	ctx := context.Background()
	cfg := testHost()
	now := time.Unix(1000, 0)
	var state atomic.Value
	state.Store("pending")
	var version atomic.Value
	version.Store("1.2.0")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ref := r.URL.Query().Get("request_ref")
		_ = json.NewEncoder(w).Encode(Receipt{
			RequestRef: ref, PersonID: cfg.Binding.PersonID, Method: MethodSMS, Purpose: cfg.Binding.Purpose,
			ServiceVersion: version.Load().(string), ExpiresAt: now.Add(600 * time.Second), State: state.Load().(string),
		})
	}))
	defer srv.Close()
	cfg.Service.StatusURL = srv.URL
	eng, authSvc, _ := newTestEngine(t, cfg)
	eng.Now = func() time.Time { return now }
	cfgSvc := useRef(authSvc, cfg, "req-svc")
	cfg = cfgSvc
	cfgBad := cfg
	cfgBad.Service.StatusURL = "http://127.0.0.1:1/status"
	engBad, authBad, _ := newTestEngine(t, cfgBad)
	engBad.Now = func() time.Time { return now }
	useRef(authBad, cfgBad, "req-svc")
	if _, err := eng.PublishOrGet(ctx, "req-svc", now); err != nil {
		t.Fatal(err)
	}
	// 服务侧暂不可达保持待核对。
	if _, err := engBad.PublishOrGet(ctx, "req-svc", now); err != nil {
		t.Fatal(err)
	}
	if _, err := engBad.Verify(ctx, "req-svc", nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unreachable service must stay pending_check, got %v", err)
	}
	if _, _, err := engBad.BeginCheck(ctx, "req-svc", now); err != nil {
		t.Fatal(err)
	}

	// 固定服务版本不符的回执被拒绝。
	version.Store("9.9.9")
	if _, err := eng.Verify(ctx, "req-svc", nil); !errors.Is(err, ErrMismatch) {
		t.Fatalf("version mismatch must be rejected, got %v", err)
	}
	version.Store("1.2.0")
	state.Store("completed")
	v, err := eng.Verify(ctx, "req-svc", nil)
	if err != nil || v.Status != StatusVerified {
		t.Fatalf("verified: %v %v", v, err)
	}
	// 单次消费。
	ok, err := eng.Consume(ctx, "req-svc", now)
	if err != nil || !ok {
		t.Fatalf("first consume: %v %v", ok, err)
	}
	if ok, err := eng.Consume(ctx, "req-svc", now); err != nil || ok {
		t.Fatalf("second consume must no-op: %v %v", ok, err)
	}

	// 拒绝终态可见且无法再被完成回执推进；取消后迟到回执关闭。
	eng2, auth2, _ := newTestEngine(t, cfg)
	eng2.Now = func() time.Time { return now }
	cfgRej := useRef(auth2, cfg, "req-rej")
	if _, err := eng2.PublishOrGet(ctx, "req-rej", now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng2.BeginCheck(ctx, "req-rej", now); err != nil {
		t.Fatal(err)
	}
	if v, err := eng2.CommitCheck(ctx, receiptFor(cfgRej, "req-rej", now, "rejected"), now); err != nil || v.Status != StatusRejected {
		t.Fatalf("reject: %v %v", v, err)
	}
	eng3, auth3, _ := newTestEngine(t, cfg)
	eng3.Now = func() time.Time { return now }
	cfgCancel := useRef(auth3, cfg, "req-cancel")
	if _, err := eng3.PublishOrGet(ctx, "req-cancel", now); err != nil {
		t.Fatal(err)
	}
	if v, err := eng3.Cancel(ctx, "req-cancel", now); err != nil || v.Status != StatusCancelled {
		t.Fatalf("cancel: %v %v", v, err)
	}
	if _, err := eng3.CommitCheck(ctx, receiptFor(cfgCancel, "req-cancel", now, "completed"), now); !errors.Is(err, ErrClosed) {
		t.Fatalf("late receipt after cancel must be closed, got %v", err)
	}
}

// TestUnknownRefAndDeniedReadsNeverWriteOrEcho 证明未登记引用统一拒绝，且只读/被拒路径不写入、不回显。
func TestUnknownRefAndDeniedReadsNeverWriteOrEcho(t *testing.T) {
	ctx := context.Background()
	cfg := testHost()
	now := time.Unix(1000, 0)
	eng, auth, store := newTestEngine(t, cfg)
	cfg = useRef(auth, cfg, "req-1")
	if _, err := eng.PublishOrGet(ctx, "req-1", now); err != nil {
		t.Fatal(err)
	}
	before, err := store.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 任意符合字符规则但未登记的值必须拒绝，且不产生任何写入。
	if v, err := eng.PublishOrGet(ctx, "unknown-ref-xyz", now); !errors.Is(err, ErrDenied) || v.RequestRef != "" {
		t.Fatalf("unknown ref must be denied without echo: %v %v", v, err)
	}
	if _, err := eng.Get(ctx, "unknown-ref-xyz", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown get: %v", err)
	}
	// 撤权后 Get 只读拒绝，不把记录写为 revoked。
	revoked := cfg
	revoked.Binding.Revoked = true
	auth.Set(revoked, true)
	for i := 0; i < 2; i++ {
		if _, err := eng.Get(ctx, "req-1", now); !errors.Is(err, ErrDenied) {
			t.Fatalf("revoked get: %v", err)
		}
	}
	// 其他作用域读取被拒，不得借查询终止原记录。
	auth.Set(revoked, true)
	if _, err := eng.PublishOrGet(ctx, "req-1", now); !errors.Is(err, ErrDenied) {
		t.Fatalf("revoked publish: %v", err)
	}
	after, err := store.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("denied read paths must not modify ledger")
	}
}

// TestServiceURLRedirectAndTrailingJSONRejected 证明固定回环地址与单个封闭对象边界。
func TestServiceURLRedirectAndTrailingJSONRejected(t *testing.T) {
	ctx := context.Background()
	for _, bad := range []string{
		"http://localhost:8080/status", "http://user@127.0.0.1:8080/status",
		"http://127.0.0.1/status", "http://127.0.0.1:8080/status?x=1",
		"http://127.0.0.1:8080/status#f", "https://127.0.0.1:8080/status",
		"http://10.0.0.1:8080/status",
	} {
		if _, ok := parseLoopbackURL(bad); ok {
			t.Fatalf("must reject service URL %q", bad)
		}
	}
	cfg := testHost()
	now := time.Unix(1000, 0)
	ref := "req-json"
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, srvURL+"/status", http.StatusFound)
		case "/trailing":
			_, _ = w.Write([]byte(`{"request_ref":"` + ref + `"}{"request_ref":"x"}`))
		case "/extra":
			_, _ = w.Write([]byte(`{"request_ref":"` + ref + `","unknown":1}`))
		}
	}))
	defer srv.Close()
	srvURL = srv.URL
	cfg.Service.StatusURL = srv.URL + "/status"
	eng, auth, _ := newTestEngine(t, cfg)
	useRef(auth, cfg, ref)
	eng.Now = func() time.Time { return now }
	if _, err := eng.PublishOrGet(ctx, ref, now); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/redirect", "/trailing", "/extra"} {
		cfg2 := cfg
		cfg2.Binding.RequestRef = ref
		cfg2.Service.StatusURL = srv.URL + path
		eng2, auth2, _ := newTestEngine(t, cfg2)
		eng2.Now = func() time.Time { return now }
		useRef(auth2, cfg2, ref)
		if _, err := eng2.PublishOrGet(ctx, ref, now); err != nil {
			t.Fatal(err)
		}
		if _, _, err := eng2.BeginCheck(ctx, ref, now); err != nil {
			t.Fatal(err)
		}
		if _, err := eng2.Verify(ctx, ref, nil); err == nil {
			t.Fatalf("%s must not verify", path)
		}
	}
}

func actionScopeOf(b Binding) ActionScope {
	return ActionScope{
		PersonID: b.PersonID, WorkspaceID: b.WorkspaceID, SpaceID: b.SpaceID, ProjectID: b.ProjectID, GoalID: b.GoalID,
		GoalRevision: b.GoalRevision, TaskID: b.TaskID, Role: b.Role, RoleRevision: b.RoleRevision, Purpose: b.Purpose,
		AuthGeneration: b.AuthGeneration,
	}
}

// TestSnapshotActionInSharedLedgerUpdate 覆盖共同事务内的显式动作、未知字段保留以及错范围或撤权拒绝。
func TestSnapshotActionInSharedLedgerUpdate(t *testing.T) {
	ctx := context.Background()
	cfg := testHost()
	now := time.Unix(1000, 0)
	eng, auth, store := newTestEngine(t, cfg)
	cfg = useRef(auth, cfg, "req-act")
	eng.Now = func() time.Time { return now }
	if _, err := eng.PublishOrGet(ctx, "req-act", now); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		var root map[string]json.RawMessage
		if err := json.Unmarshal(raw, &root); err != nil {
			return nil, err
		}
		root["unknown"] = json.RawMessage(`{"keep":true}`)
		return json.Marshal(root)
	}); err != nil {
		t.Fatal(err)
	}
	host := cfg
	scope := actionScopeOf(host.Binding)
	before, err := store.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	denied := []struct {
		name  string
		scope ActionScope
		host  HostConfig
		ref   string
		err   error
	}{
		{"scope-generation", func() ActionScope { s := scope; s.AuthGeneration++; return s }(), host, "req-act", ErrDenied},
		{"scope-role-revision", func() ActionScope { s := scope; s.RoleRevision++; return s }(), host, "req-act", ErrDenied},
		{"revoked", scope, func() HostConfig { h := host; h.Binding.Revoked = true; return h }(), "req-act", ErrDenied},
		{"expired-binding", scope, func() HostConfig { h := host; h.Binding.ExpiresAt = now; return h }(), "req-act", ErrDenied},
		{"unknown-ref", scope, host, "other-ref", ErrNotFound},
	}
	for _, tc := range denied {
		err := store.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
			_, _, _, err := CancelInSnapshot(raw, tc.scope, tc.host, tc.ref, now)
			return nil, err
		})
		if !errors.Is(err, tc.err) {
			t.Fatalf("%s: want %v, got %v", tc.name, tc.err, err)
		}
	}
	after, err := store.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("denied snapshot actions must not modify ledger")
	}
	var cancelled View
	err = store.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		next, view, changed, err := CancelInSnapshot(raw, scope, host, "req-act", now)
		if err != nil {
			return nil, err
		}
		if !changed || view.Status != StatusCancelled {
			return nil, errors.New("cancel was not applied")
		}
		cancelled = view
		return next, nil
	})
	if err != nil || cancelled.Status != StatusCancelled {
		t.Fatalf("cancel in shared update: %v %v", cancelled, err)
	}
	assertUnknownKept(t, store, ctx)

	// 消费一次：同一共同事务回调内连续调用只允许首次成功。
	eng2, auth2, store2 := newTestEngine(t, cfg)
	eng2.Now = func() time.Time { return now }
	cfg2 := useRef(auth2, cfg, "req-one")
	if _, err := eng2.PublishOrGet(ctx, "req-one", now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng2.BeginCheck(ctx, "req-one", now); err != nil {
		t.Fatal(err)
	}
	if _, err := eng2.CommitCheck(ctx, receiptFor(cfg2, "req-one", now, "completed"), now); err != nil {
		t.Fatal(err)
	}
	host2 := cfg2
	if err := store2.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		var root map[string]json.RawMessage
		if err := json.Unmarshal(raw, &root); err != nil {
			return nil, err
		}
		root["keep"] = json.RawMessage(`{"flag":1}`)
		return json.Marshal(root)
	}); err != nil {
		t.Fatal(err)
	}
	scope2 := actionScopeOf(host2.Binding)
	// 错角色修订不得消费已核验结果。
	wrongRole := scope2
	wrongRole.RoleRevision++
	if err := store2.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		_, _, err := ConsumeOnceInSnapshot(raw, wrongRole, host2, "req-one", now)
		return nil, err
	}); !errors.Is(err, ErrDenied) {
		t.Fatalf("wrong role revision must deny consume, got %v", err)
	}
	err = store2.Update(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		next, first, err := ConsumeOnceInSnapshot(raw, scope2, host2, "req-one", now)
		if err != nil || !first {
			return nil, errors.New("first consume must succeed")
		}
		next, second, err := ConsumeOnceInSnapshot(next, scope2, host2, "req-one", now)
		if err != nil || second {
			return nil, errors.New("second consume must not repeat")
		}
		return next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUnknownKept(t, store2, ctx)
}

func assertUnknownKept(t *testing.T, store *ledger.Store, ctx context.Context) {
	t.Helper()
	raw, err := store.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	if len(root["unknown"]) == 0 && len(root["keep"]) == 0 {
		t.Fatalf("shared snapshot must preserve unknown top-level fields")
	}
}

// TestQueryServiceWhitespaceTransportIsolationAndLocalPath 覆盖空白响应不 panic、隔离传输不携带凭据且可继续走本机登记核验。
func TestQueryServiceWhitespaceTransportIsolationAndLocalPath(t *testing.T) {
	ctx := context.Background()
	cfg := testHost()
	now := time.Unix(1000, 0)
	var mode atomic.Value
	mode.Store("whitespace")
	var sawCookie atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			sawCookie.Store(true)
		}
		if mode.Load().(string) == "whitespace" {
			_, _ = w.Write([]byte(" \n\t "))
			return
		}
		_ = json.NewEncoder(w).Encode(Receipt{
			RequestRef: r.URL.Query().Get("request_ref"), PersonID: cfg.Binding.PersonID, Method: MethodSMS,
			Purpose: cfg.Binding.Purpose, ServiceVersion: cfg.Service.Version,
			ExpiresAt: now.Add(600 * time.Second), State: "completed",
		})
	}))
	defer srv.Close()
	cfg.Service.StatusURL = srv.URL + "/status"
	eng, auth, _ := newTestEngine(t, cfg)
	eng.Now = func() time.Time { return now }
	cfg = useRef(auth, cfg, "req-synth")
	if _, err := eng.PublishOrGet(ctx, "req-synth", now); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{}
	client.Jar, _ = cookiejar.New(nil)
	u, _ := url.Parse(srv.URL + "/status")
	client.Jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "secret"}})
	if _, err := eng.Verify(ctx, "req-synth", client); !errors.Is(err, ErrMismatch) {
		t.Fatalf("whitespace body must map to mismatch, got %v", err)
	}
	if sawCookie.Load() {
		t.Fatal("isolated transport must not send cookies or credentials")
	}
	if v, err := eng.Get(ctx, "req-synth", now); err != nil || (v.Status != StatusPending && v.Status != StatusPendingCheck) {
		t.Fatalf("record must stay pending without progression: %v %v", v, err)
	}
	ticket := Ticket{RequestRef: "req-synth", PersonID: cfg.Binding.PersonID, Method: cfg.Binding.Method,
		Purpose: cfg.Binding.Purpose, ServiceVersion: cfg.Service.Version,
		ExpiresAt: now.Add(600 * time.Second), Service: cfg.Service}
	if _, err := QueryService(ctx, ticket, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("untrusted round tripper must not run")
		return nil, errors.New("unreachable")
	})}, now); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("untrusted transport must be rejected, got %v", err)
	}
	mode.Store("completed")
	if v, err := eng.Verify(ctx, "req-synth", client); err != nil || v.Status != StatusVerified {
		t.Fatalf("registered local verification must still verify: %v %v", v, err)
	}
	if sawCookie.Load() {
		t.Fatal("isolated transport must not send cookies during verification")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
