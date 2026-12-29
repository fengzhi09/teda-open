package backend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"teda/internal/uiprotocol"
)

// semanticStub 是本机合成的模型端点，只记录请求次数，不使用真实模型 API。
type semanticStub struct {
	mu     sync.Mutex
	calls  int
	reply  string
	status int
	onCall func()
}

func newSemanticStub(t *testing.T, reply string) *semanticStub {
	t.Helper()
	st := &semanticStub{reply: reply, status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		st.mu.Lock()
		st.calls++
		reply, status, onCall := st.reply, st.status, st.onCall
		st.mu.Unlock()
		if onCall != nil {
			onCall()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		payload, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": reply}}},
		})
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("TEDA_MODEL_BASE_URL", srv.URL)
	t.Setenv("TEDA_MODEL_NAME", "local-mock")
	t.Setenv("TEDA_MODEL_API_KEY", "local-mock-key")
	return st
}

func (s *semanticStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *semanticStub) set(reply string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reply, s.status = reply, status
}

func (s *semanticStub) onRequest(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onCall = fn
}

// semanticFixture 用启动授权的合成会话建立后台、快照与模型运行时。
func semanticFixture(t *testing.T) (*Service, *SemanticRuntime, uiprotocol.SessionOpenOut) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.jsonl")
	call, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "function_call", "name": "shell", "call_id": "c1", "arguments": "{\"command\":[\"echo\",\"hi\"]}"}})
	result, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{
		"type": "function_call_output", "call_id": "c1", "output": "{\"exit_code\":1,\"output\":\"boom\"}"}})
	body := append(append(call, '\n'), append(result, '\n')...)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Workspace: dir, Token: "0123456789abcdef", AllowFiles: []string{path}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	refs := s.initialSourceRefs()
	if len(refs) == 0 {
		t.Fatal("没有登记启动授权来源")
	}
	opened, prob := s.openSnapshot(context.Background(), uiprotocol.SessionOpenArgs{SourceRef: refs[0]})
	if prob != nil {
		t.Fatalf("打开快照失败：%v", prob)
	}
	rt := NewSemanticRuntime(s)
	t.Cleanup(rt.Close)
	return s, rt, opened
}

func preparePlan(t *testing.T, rt *SemanticRuntime, snapshotRef string) uiprotocol.DiagnosisPrepareOut {
	t.Helper()
	out, prob := rt.Prepare(context.Background(), uiprotocol.DiagnosisPrepareArgs{SnapshotRef: snapshotRef})
	if prob != nil {
		t.Fatalf("准备失败：%v", prob)
	}
	return out
}

func submitArgs(plan uiprotocol.DiagnosisPrepareOut) uiprotocol.DiagnosisSubmitArgs {
	return uiprotocol.DiagnosisSubmitArgs{
		PlanRef:       plan.PlanRef,
		PlanDigest:    plan.PlanDigest,
		DisplayedRefs: plan.DisplayedRefs,
		Consent:       true,
	}
}

func validReply(t *testing.T, plan uiprotocol.DiagnosisPrepareOut) string {
	t.Helper()
	if len(plan.DisplayedRefs) == 0 {
		t.Fatal("准备结果没有可引用的证据行")
	}
	raw, err := json.Marshal(map[string]any{"findings": []any{map[string]any{
		"level": "inference", "title": "t", "detail": "d", "lines": []int{plan.DisplayedRefs[0].Line},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestSemanticPrepareSendsNothingAndIsStable(t *testing.T) {
	st := newSemanticStub(t, "{}")
	_, rt, opened := semanticFixture(t)
	first := preparePlan(t, rt, opened.SnapshotRef)
	if st.count() != 0 {
		t.Fatal("准备阶段不应发出模型请求")
	}
	if first.PlanRef == "" || first.PlanDigest == "" || len(first.DisplayedRefs) == 0 {
		t.Fatalf("准备输出不完整：%+v", first)
	}
	second := preparePlan(t, rt, opened.SnapshotRef)
	if second.PlanDigest != first.PlanDigest {
		t.Fatal("同一快照与回合的准备摘要应稳定")
	}
	if len(second.DisplayedRefs) != len(first.DisplayedRefs) {
		t.Fatal("同一快照与回合的准备引用应稳定")
	}
	if st.count() != 0 {
		t.Fatal("准备阶段不应发出模型请求")
	}
}

func TestSemanticSubmitRejectsWithoutSending(t *testing.T) {
	st := newSemanticStub(t, "{}")
	_, rt, opened := semanticFixture(t)

	cases := map[string]func(*uiprotocol.DiagnosisSubmitArgs){
		"同意不足": func(in *uiprotocol.DiagnosisSubmitArgs) { in.Consent = false },
		"摘要不符": func(in *uiprotocol.DiagnosisSubmitArgs) { in.PlanDigest = "deadbeef" },
		"伪引用": func(in *uiprotocol.DiagnosisSubmitArgs) {
			in.DisplayedRefs = []uiprotocol.Ref{{Line: 9999, Turn: 1}}
		},
		"引用数量相同但内容不同": func(in *uiprotocol.DiagnosisSubmitArgs) {
			refs := make([]uiprotocol.Ref, len(in.DisplayedRefs))
			copy(refs, in.DisplayedRefs)
			refs[0].Line = 4242
			in.DisplayedRefs = refs
		},
		"未知计划": func(in *uiprotocol.DiagnosisSubmitArgs) { in.PlanRef = "plan-not-registered" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			plan := preparePlan(t, rt, opened.SnapshotRef)
			in := submitArgs(plan)
			mutate(&in)
			if _, prob := rt.Submit(context.Background(), in); prob == nil {
				t.Fatal("应被拒绝")
			}
			if st.count() != 0 {
				t.Fatalf("校验失败时不得发出请求，实际 %d 次", st.count())
			}
		})
	}
}

func TestSemanticSubmitRejectsExpiredConfigAndReleased(t *testing.T) {
	t.Run("过期", func(t *testing.T) {
		st := newSemanticStub(t, "{}")
		_, rt, opened := semanticFixture(t)
		plan := preparePlan(t, rt, opened.SnapshotRef)
		rt.ttl = time.Nanosecond
		if _, prob := rt.Submit(context.Background(), submitArgs(plan)); prob == nil {
			t.Fatal("过期计划应被拒绝")
		}
		if st.count() != 0 {
			t.Fatal("过期计划不得发出请求")
		}
	})
	t.Run("配置变化", func(t *testing.T) {
		st := newSemanticStub(t, "{}")
		_, rt, opened := semanticFixture(t)
		plan := preparePlan(t, rt, opened.SnapshotRef)
		t.Setenv("TEDA_MODEL_NAME", "another-model")
		if _, prob := rt.Submit(context.Background(), submitArgs(plan)); prob == nil {
			t.Fatal("配置变化后应被拒绝")
		}
		if st.count() != 0 {
			t.Fatal("配置变化后不得发出请求")
		}
	})
	t.Run("快照已释放", func(t *testing.T) {
		st := newSemanticStub(t, "{}")
		s, rt, opened := semanticFixture(t)
		plan := preparePlan(t, rt, opened.SnapshotRef)
		if _, prob := s.release(context.Background(), uiprotocol.SessionReleaseArgs{SnapshotRef: opened.SnapshotRef}); prob != nil {
			t.Fatalf("释放失败：%v", prob)
		}
		if _, prob := rt.Submit(context.Background(), submitArgs(plan)); prob == nil {
			t.Fatal("快照释放后应被拒绝")
		}
		if st.count() != 0 {
			t.Fatal("快照释放后不得发出请求")
		}
	})
}

func TestSemanticSubmitSendsOnceAndRejectsUnsentLine(t *testing.T) {
	st := newSemanticStub(t, "{}")
	_, rt, opened := semanticFixture(t)
	plan := preparePlan(t, rt, opened.SnapshotRef)
	st.set(validReply(t, plan), http.StatusOK)

	out, prob := rt.Submit(context.Background(), submitArgs(plan))
	if prob != nil {
		t.Fatalf("合法提交应成功：%v", prob)
	}
	if st.count() != 1 {
		t.Fatalf("合法提交应只发一次，实际 %d 次", st.count())
	}
	if len(out.Findings) != 1 || out.Findings[0].Level != "inference" || len(out.Findings[0].Refs) == 0 {
		t.Fatalf("诊断输出不完整：%+v", out.Findings)
	}
	if len(out.SentRefs) != len(plan.DisplayedRefs) {
		t.Fatal("应返回完整引用")
	}
	if _, prob := rt.Submit(context.Background(), submitArgs(plan)); prob == nil {
		t.Fatal("重复提交应被拒绝")
	}
	if st.count() != 1 {
		t.Fatalf("重复提交不得再发请求，实际 %d 次", st.count())
	}

	second := preparePlan(t, rt, opened.SnapshotRef)
	st.set("{\"findings\":[{\"level\":\"inference\",\"title\":\"t\",\"detail\":\"d\",\"lines\":[999]}]}", http.StatusOK)
	if _, prob := rt.Submit(context.Background(), submitArgs(second)); prob == nil || prob.Code != uiprotocol.CodeModelRejected {
		t.Fatalf("引用未发送行应被拒绝：%v", prob)
	}
	if st.count() != 2 {
		t.Fatalf("拒绝后不得重试，实际 %d 次", st.count())
	}
}

func TestSemanticSubmitCanceledDoesNotResend(t *testing.T) {
	st := newSemanticStub(t, "{}")
	_, rt, opened := semanticFixture(t)
	plan := preparePlan(t, rt, opened.SnapshotRef)
	st.set(validReply(t, plan), http.StatusInternalServerError)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st.onRequest(cancel)

	if _, prob := rt.Submit(ctx, submitArgs(plan)); prob == nil {
		t.Fatal("取消后应返回问题")
	}
	if st.count() != 1 {
		t.Fatalf("取消不得触发重试，实际 %d 次", st.count())
	}
	if _, prob := rt.Submit(context.Background(), submitArgs(plan)); prob == nil {
		t.Fatal("已消费的计划不得再次发送")
	}
	if st.count() != 1 {
		t.Fatalf("再次提交不得发请求，实际 %d 次", st.count())
	}
}

func TestSemanticPlansBounded(t *testing.T) {
	newSemanticStub(t, "{}")
	_, rt, opened := semanticFixture(t)
	for i := 0; i < MaxSemanticPlans+8; i++ {
		preparePlan(t, rt, opened.SnapshotRef)
	}
	rt.mu.Lock()
	n := len(rt.plans)
	rt.mu.Unlock()
	if n > MaxSemanticPlans {
		t.Fatalf("计划数应受限，保留 %d 个", n)
	}
	if n == 0 {
		t.Fatal("应保留最近的计划")
	}
}
