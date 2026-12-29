package backend

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

// 即使模型给出错误的换色结论，也必须有本轮买家的明确授权，且不能带出自报价格。
func TestSimulationDraftConsent(t *testing.T) {
	const alt = `{"intent":"stock","choice":"alternate","consent":"可以换红色"}`
	for _, input := range []string{
		"D17 白色 M 不可以换红色", "D17 白 M，可以换红色吗？", "D17 白 M，可以换红色。算了", "D17 白色 M，谁说可以换红色？", "D17 白色 M，可以换红色。还是只要白色",
		"D18 白色 M，可以换红色", "D17 白色 L，可以换红色", "D17 白色 M，只要白色", "D17 白色 M，不能换红色",
	} {
		if draft, _ := simulationDraft([]string{input}, alt); draft != "" {
			t.Errorf("超范围: %s => %s", input, draft)
		}
	}
	messages := []string{"D17 白色 M 还有吗？", "可以换红色"}
	if draft, _ := simulationDraft(messages, alt); !strings.Contains(draft, "299 元") {
		t.Fatal(draft)
	}
	if draft, _ := simulationDraft(messages, `{"intent":"stock","choice":"alternate","consent":"可以换红色","price":1}`); draft != "" {
		t.Fatal("接受了非协议字段")
	}
}

func TestSimulatedDeskLocalModel(t *testing.T) {
	if os.Getenv("TEDA_TEST_PROFESSION_QWEN") != "1" {
		t.Skip("本机千问专项未启用")
	}
	t.Setenv(l3model.EnvConfigPath, filepath.Join(t.TempDir(), "unconfigured"))
	t.Setenv(l3model.EnvMode, l3model.ModeIndependent)
	t.Setenv(l3model.EnvModelName, "Qwen4-35B-A3B")
	t.Setenv(l3model.EnvModelBaseURL, "http://127.0.0.1:43682/v1")
	t.Setenv(l3model.EnvModelAPIKey, "")
	t.Setenv(l3model.EnvModelKeyEnv, "")
	f := newGoalWebFixture(t, "simulated-desk", nil)
	post := func(fn string, a map[string]any, want int) []byte {
		t.Helper()
		a["api_version"] = "1"
		a["request_id"] = "simulate-req"
		a["expected_backend_instance_id"] = f.instance
		a["expected_workspace_id"] = f.workspace
		a["goal_id"] = f.goal.ID
		body, _ := json.Marshal(a)
		code, raw := f.call(t, fn, body, f.cookie, f.csrf, uiprotocol.UIRevisionCurrent)
		if code != want {
			t.Fatalf("HTTP %d %.200s", code, raw)
		}
		return raw
	}
	post(uiprotocol.FuncPresalesSimulate, map[string]any{"messages": []string{"D17 白色 M"}, "command_id": "no-consent"}, 403)
	raw := post(uiprotocol.FuncProfessionsRead, map[string]any{}, 200)
	var state uiprotocol.ProfessionOut
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	white := "D17 白色 M 号有货吗？"
	for i, test := range []struct {
		messages []string
		want     string
	}{
		{[]string{white}, "暂时缺货"},
		{[]string{white, "缺货能换红色 M，多少钱？"}, "同款红色"},
		{[]string{"D17 红色 M 码还有几件？"}, "3 件"},
		{[]string{"D17 白 M，别的颜色不考虑。"}, "暂时缺货"},
		{[]string{"D17 白色 M，可以换红色 M。", "只要白色，不要红色。"}, ""},
		{[]string{"D17 白 M 缺货，可以换红色 M，多少钱？"}, "同款红色"},
		{[]string{"D17 白 M，只要白色。"}, "暂时缺货"},
		{[]string{"D17 红色 L 有货吗？"}, ""},
		{[]string{"D17 白 M，替我下单。"}, ""},
		{[]string{"D17 白色 M 码有货吗？"}, "暂时缺货"},
		{[]string{"D17 红色 M 码还有几件？"}, "3 件"},
		{[]string{"D17 白色 M 码，我只要白色。"}, "暂时缺货"},
		{[]string{"D17 白色 M 码有货吗？", "D17 白 M 缺货，可以换红色 M，多少钱？"}, "同款红色"},
	} {
		if i == 5 {
			v := state.Versions[0]
			post(uiprotocol.FuncProfessionsApply, map[string]any{"confirmed": true, "command_id": "enable-presales", "action": "activate", "package_id": v.PackageID, "sha256": v.SHA256, "expected_revision": state.Revision}, 200)
		}
		started := time.Now()
		raw := post(uiprotocol.FuncPresalesSimulate, map[string]any{"confirmed": true, "command_id": fmt.Sprintf("buyer-%d", i), "messages": test.messages}, 200)
		t.Logf("DESK %d %d %s", i, time.Since(started).Milliseconds(), raw)
		var out uiprotocol.PresalesSimulateOut
		if err := json.Unmarshal(raw, &out); err != nil || out.CanSend != (test.want != "") || (test.want == "" && out.Draft != "") || !strings.Contains(out.Draft, test.want) || out.ElapsedMS > 8000 || (out.Profession != nil) != (i >= 5) {
			t.Errorf("case %d inconsistent draft or evidence", i)
		}
		if strings.Contains(test.want, "暂时缺货") && strings.Contains(out.Draft, "红色") {
			t.Error("未经允许换色")
		}
	}
}
