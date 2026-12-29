package execution

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"teda/internal/runmodel"
)

func TestProjectorEventBudgetAndAssistantDropProtection(t *testing.T) {
	t.Run("projects >2200 assistant chunks continuously when within NotificationTextLimit", func(t *testing.T) {
		obs := &recordingObserver{}
		var errMu sync.Mutex
		var gotErr error
		proj := &projector{
			spec:       runmodel.RunSpec{Task: "t-0123456789abcdef", Run: "r-0123456789abcdef", GrantEpoch: 1},
			obs:        obs,
			redact:     func(s string) string { return s },
			textLimit:  4096,
			totalLimit: 1 << 20,
			subagents:  newSubagentIndex(8),
			onError: func(err error) {
				errMu.Lock()
				gotErr = err
				errMu.Unlock()
			},
		}
		const n = 2200
		for i := 1; i <= n; i++ {
			proj.emit(runmodel.EventAssistantText, "", 0, fmt.Sprintf("chunk-%04d ", i))
		}
		errMu.Lock()
		defer errMu.Unlock()
		if gotErr != nil {
			t.Fatalf("unexpected projector error after %d chunks: %v", n, gotErr)
		}
		if got := obs.count(runmodel.EventAssistantText); got != n {
			t.Fatalf("assistant event count = %d, want %d", got, n)
		}
	})

	t.Run("non-strict drop suppresses empty assistant_text spam while preserving tool and subagent events", func(t *testing.T) {
		obs := &recordingObserver{}
		var gotErr error
		proj := &projector{
			spec:       runmodel.RunSpec{Task: "t-0123456789abcdef", Run: "r-0123456789abcdef", GrantEpoch: 1},
			obs:        obs,
			redact:     func(s string) string { return s },
			textLimit:  256,
			totalLimit: 100,
			subagents:  newSubagentIndex(8),
			onError:    func(err error) { gotErr = err },
		}
		// 前 2 条 40B 通过（累计 80B），第 3 条触及 100B 发出唯一一次截断提示，后续 500 条 assistant_text 不再产生空事件。
		for i := 0; i < 503; i++ {
			proj.emit(runmodel.EventAssistantText, "", 0, strings.Repeat("x", 40))
		}
		// 即使通知正文已达上限，工具调用与结构化子代理事件仍须保留且不报错。
		proj.emit(runmodel.EventCommandStarted, "cmd-1", 0, "kind=exec title=test")
		proj.emit(runmodel.EventCommandFinished, "cmd-1", 0, "status=completed")
		proj.emitWithSubagent(runmodel.EventNativeSubagent, "", 0, "subagent update", &runmodel.SubagentState{
			Task: "t-0123456789abcdef", ParentRun: "r-0123456789abcdef", GrantEpoch: 1,
			SessionID: "child-1", Lifecycle: runmodel.SubagentStateRunning,
		})

		if gotErr != nil {
			t.Fatalf("non-strict projector must not fail task on notification text limit: %v", gotErr)
		}
		if got := obs.count(runmodel.EventAssistantText); got != 3 {
			t.Fatalf("assistant events after NotificationTextLimit drop = %d, want 3 (2 normal + 1 notice)", got)
		}
		if !strings.Contains(obs.text(runmodel.EventAssistantText), "notification text limit reached") {
			t.Fatalf("missing truncation notice in assistant text: %q", obs.text(runmodel.EventAssistantText))
		}
		if obs.count(runmodel.EventCommandStarted) != 1 || obs.count(runmodel.EventCommandFinished) != 1 || obs.count(runmodel.EventNativeSubagent) != 1 {
			t.Fatalf("tool/subagent structured events must still be projected after text limit: start=%d finish=%d sub=%d",
				obs.count(runmodel.EventCommandStarted), obs.count(runmodel.EventCommandFinished), obs.count(runmodel.EventNativeSubagent))
		}
	})
}
