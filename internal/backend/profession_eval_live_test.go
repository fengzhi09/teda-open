package backend

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

// Explicit opt-in only. Run against an isolated workspace with an already
// configured loopback model, never a user project, provider key or remote URL.
func TestProfessionEvaluationLive(t *testing.T) {
	if os.Getenv("TEDA_TEST_PROFESSION_QWEN") != "1" {
		t.Skip("本机 Qwen 评测未启用")
	}
	t.Setenv(l3model.EnvConfigPath, filepath.Join(t.TempDir(), "unconfigured"))
	t.Setenv(l3model.EnvMode, l3model.ModeIndependent)
	t.Setenv(l3model.EnvModelName, "Qwen4-35B-A3B")
	t.Setenv(l3model.EnvModelBaseURL, "http://127.0.0.1:43682/v1")
	t.Setenv(l3model.EnvModelAPIKey, "")
	t.Setenv(l3model.EnvModelKeyEnv, "")
	f := newGoalWebFixture(t, "profession-evaluation", nil)
	invoke := func(a uiprotocol.ProfessionArgs, want bool) uiprotocol.ProfessionOut {
		t.Helper()
		a.APIVersion, a.RequestID = "1", "roles-live"
		a.GoalID, a.ExpectedWorkspaceID, a.ExpectedBackendInstanceID = f.goal.ID, f.workspace, f.instance
		body, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		name := uiprotocol.FuncProfessionsRead
		if a.Action != "" {
			name = uiprotocol.FuncProfessionsApply
		}
		code, raw := f.call(t, name, body, f.cookie, f.csrf, uiprotocol.UIRevisionCurrent)
		var out uiprotocol.ProfessionOut
		if (code == 200) != want || (want && json.Unmarshal(raw, &out) != nil) {
			t.Fatalf("%s %d: %.300s", name, code, raw)
		}
		return out
	}
	var read uiprotocol.ProfessionArgs
	state := invoke(read, true)
	if state.Model != "Qwen4-35B-A3B" || len(state.Versions) < 2 {
		t.Fatalf("模型或样本未就绪，%s", state.Model)
	}
	for n, suite := range []string{"presales", "delivery-review", "custom", "cancel"} {
		v := state.Versions[n%2]
		a := uiprotocol.ProfessionArgs{Action: "evaluate", CommandID: "roles-" + suite, PackageID: v.PackageID, SHA256: v.SHA256, Suite: suite, ExpectedRevision: state.Revision}
		if suite == "custom" {
			a.Cases = []uiprotocol.ProfessionCase{{ID: "count", Input: "只写整数，13 加 9 的结果。", Expected: "22"}}
		}
		if suite == "cancel" {
			a.Suite = "delivery-review"
		}
		invoke(a, false)
		a.Confirmed = true
		start := invoke(a, true)
		if len(start.Evaluations) != n+1 {
			t.Fatal("未生成评测记录")
		}
		first := start.Evaluations[0]
		second := invoke(a, true)
		if second.Evaluations[0].RunID != first.RunID || len(second.Evaluations) != n+1 {
			t.Fatal("重放重复受理")
		}
		if suite == "cancel" {
			invoke(uiprotocol.ProfessionArgs{Action: "cancel", RunID: first.RunID, Confirmed: true, ExpectedRevision: state.Revision, CommandID: "stop-live"}, true)
		}
		for deadline := time.Now().Add(2 * time.Minute); ; {
			got := invoke(read, true)
			if len(got.Evaluations) != n+1 || got.Revision != state.Revision || got.Active != nil {
				t.Fatal("评测改变目录或绑定")
			}
			r := got.Evaluations[0]
			if r.Status == "running" {
				if time.Now().After(deadline) {
					t.Fatal("原生评测等待超时")
				}
				time.Sleep(150 * time.Millisecond)
				continue
			}
			if r.Version != v || r.Model != state.Model || r.RunID != first.RunID {
				t.Fatal("报告版本或模型发生变化")
			}
			if suite == "cancel" {
				if r.Status != "cancelled" || r.CompletedCalls >= r.TotalCalls {
					t.Fatal("取消无效")
				}
			} else {
				if r.Status != "completed" || r.CompletedCalls != r.TotalCalls {
					t.Fatal("题组未完成")
				}
				for _, c := range r.Cases {
					if c.Baseline == nil || c.Candidate == nil || c.Change == "pending" || c.Change == "inconclusive" {
						t.Errorf("本机回执不完整 %s", c.ID)
					}
				}
			}
			data, _ := json.Marshal(r)
			t.Logf("REPORT %s", data)
			break
		}
	}
}
