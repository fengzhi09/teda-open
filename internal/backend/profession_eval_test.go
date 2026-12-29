package backend

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

// 阻塞第一次模型请求，验证幂等、另一实例看到的租约、跨目标取消和重启回读。
func TestProfessionEvaluationLeaseAndReceipts(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
		}
	}))
	defer model.Close()
	s, _, _ := newBoardTestServer(t, t.TempDir(), t.TempDir(), nil, nil)
	err := s.chat.ConfigureL3(l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{BaseURL: model.URL, Model: "local"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), webProjectReadBindingKey{}, webProjectReadBinding{active: func() bool { return true }})
	dir := t.TempDir()
	v := initialProfessionCatalog("").Versions[0]
	text, err := readProfessionText(dir, v)
	if err != nil {
		t.Fatal(err)
	}
	req := uiprotocol.ProfessionArgs{Action: "evaluate", CommandID: "eval-command", GoalID: "first", PackageID: v.PackageID, SHA256: v.SHA256, Suite: "presales"}
	submit := func() ([]uiprotocol.ProfessionEvaluation, *uiprotocol.Problem) {
		return s.professionEvaluations(ctx, dir, req, v, text)
	}
	if _, p := submit(); p == nil {
		t.Fatal("默认启动未确认的推理")
	}
	req.Confirmed = true
	results, p := submit()
	if p != nil || len(results) != 1 {
		t.Fatalf("未受理: %v", p)
	}
	id := results[0].RunID
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("未开始")
	}
	if again, p := submit(); p != nil || again[0].RunID != id {
		t.Fatal("重放未识别")
	}
	req.CommandID = "second"
	if _, p := submit(); p == nil || p.Code != uiprotocol.CodeBusy {
		t.Fatal("重复启动未拦截")
	}
	other := new(professionJobs)
	if peer, p := other.history(dir); p != nil || peer[0].Status != "running" {
		t.Fatal("另一实例误判后台已退出")
	}
	req.Action, req.RunID = "cancel", id
	if _, p := s.professionEvaluations(ctx, t.TempDir(), req, v, text); p == nil {
		t.Fatal("其他目标取消了当前评测")
	}
	if _, p := submit(); p != nil {
		t.Fatal(p)
	}
	s.professionJobs.wg.Wait()
	reopened, p := other.history(dir)
	if p != nil || reopened[0].Status != "cancelled" || calls.Load() != 1 {
		t.Fatal("取消后重复调用或重开证据丢失")
	}
	if err := writeProfessionEvaluation(dir, results[0]); err != nil {
		t.Fatal(err)
	}
	if stale, p := other.history(dir); p != nil || stale[0].Status != "interrupted" {
		t.Fatal("无租约仍误报运行中")
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, p := other.history(dir); p == nil {
		t.Fatal("篡改回执仍可读")
	}
}
