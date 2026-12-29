package promptadmin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/roleprompt"
)

func TestEvaluationComparesCurrentDraftAndPreservesBaseline(t *testing.T) {
	s, base := newServer(t)
	var requests atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var in struct {
			Model    string            `json:"model"`
			Messages []l3model.Message `json:"messages"`
		}
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&in) != nil ||
			in.Model != "fixture" || len(in.Messages) != 2 || in.Messages[0].Role != "system" ||
			in.Messages[1].Role != "user" || in.Messages[0].Content != validText && in.Messages[0].Content != otherText {
			t.Error("评测发送了不一致的模型、样本或提示词")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		candidate := in.Messages[0].Content == otherText
		sample := in.Messages[1].Content
		if sample != "gain" && sample != "loss" {
			t.Errorf("模型收到未预先登记的样本 %q", sample)
		}
		out := "miss"
		if (sample == "gain") == candidate {
			out = "match"
		}
		writeEvaluationFixtureResponse(w, out, true)
	}))
	t.Cleanup(model.Close)
	s.evaluation = loadTestEvaluation(t, model.URL, nil)
	path := "/api/prompts/" + base.Role + "/evaluate"
	post := func(body string) call {
		return call{method: http.MethodPost, path: path, body: body, origin: sameOrigin, auth: "Bearer " + s.token, ctype: "application/json"}
	}
	request := post(saveBody(base.SHA256, otherText))
	crossSite := request
	crossSite.origin = "https://elsewhere.example"
	wantError(t, s, s.do(t, crossSite), http.StatusForbidden)
	noAuth := request
	noAuth.auth = ""
	wantError(t, s, s.do(t, noAuth), http.StatusUnauthorized)
	withPath := post(strings.TrimSuffix(request.body, "}") + `,"samples_file":"/tmp/other.json"}`)
	wantError(t, s, s.do(t, withPath), http.StatusBadRequest)
	repeatedField := post(strings.TrimSuffix(request.body, "}") + `,"text":"duplicate"}`)
	wantError(t, s, s.do(t, repeatedField), http.StatusBadRequest)
	wantError(t, s, s.do(t, post(saveBody(strings.Repeat("0", 64), otherText))), http.StatusConflict)
	wantError(t, s, s.do(t, post(saveBody(base.SHA256, base.Text))), http.StatusBadRequest)
	if requests.Load() != 0 {
		t.Fatal("拒绝的请求触发了模型")
	}

	got := s.do(t, request)
	var result evaluationResult
	if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &result) != nil || len(result.Cases) != 2 {
		t.Fatalf("评测结果无效：%s", got.Body.String())
	}
	if result.Model != "fixture" || result.Role != base.Role || result.BaselineSHA != base.SHA256 ||
		result.CandidateSHA != evaluationDigest(otherText) || result.SampleSHA != s.evaluation.suiteSHA {
		t.Fatalf("报告未绑定本次评测输入：%+v", result)
	}
	gain, loss := result.Cases[0], result.Cases[1]
	if gain.Change != "improved" || gain.Baseline.Status != "fail" || gain.Candidate.Status != "pass" ||
		loss.Change != "regressed" || loss.Baseline.Status != "pass" || loss.Candidate.Status != "fail" {
		t.Fatalf("改善和回退结果不符：%+v", result.Cases)
	}
	for _, row := range result.Cases {
		for _, outcome := range []evaluationOutcome{row.Baseline, row.Candidate} {
			if outcome.Cost.Known || outcome.Cost.Reason != "缺少价格" || outcome.TotalTokens == nil || *outcome.TotalTokens != 31 {
				t.Fatalf("评测把未知价格当成实际费用或遗漏了回执：%+v", outcome)
			}
		}
	}
	replay := s.do(t, request)
	if replay.Code != http.StatusOK || replay.Body.String() != got.Body.String() || requests.Load() != 4 {
		t.Fatalf("重复提交再次请求模型或返回不同结果：%d", requests.Load())
	}
	current, err := roleprompt.Load(s.dir, base.Role)
	if err != nil || current != base {
		t.Fatal("对照评测改变磁盘版本")
	}
	history, err := roleprompt.History(s.dir, base.Role)
	if err != nil || len(history) > 0 {
		t.Fatal("对照评测写入了历史")
	}
	if _, err := roleprompt.Save(t.Context(), s.dir, base.Role, base.SHA256, thirdText); err != nil {
		t.Fatal(err)
	}
	wantError(t, s, s.do(t, request), http.StatusConflict)
	if requests.Load() != 4 {
		t.Fatal("磁盘基线变更后仍触发模型")
	}
}

func TestEvaluationKnownPriceAndModelFailure(t *testing.T) {
	s, base := newServer(t)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []l3model.Message `json:"messages"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) != 2 {
			t.Error("评测请求缺少消息")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Messages[0].Content == otherText {
			http.Error(w, "synthetic internal details", http.StatusServiceUnavailable)
			return
		}
		writeEvaluationFixtureResponse(w, "match", true)
	}))
	t.Cleanup(model.Close)
	s.evaluation = loadTestEvaluation(t, model.URL, &evaluationPrice{Currency: "USD", InputRate: 1_000_000, OutputRate: 2_000_000})
	got := s.do(t, call{
		method: http.MethodPost, path: "/api/prompts/" + base.Role + "/evaluate", body: saveBody(base.SHA256, otherText),
		origin: sameOrigin, auth: "Bearer " + s.token, ctype: "application/json",
	})
	var result evaluationResult
	if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &result) != nil || len(result.Cases) != 2 {
		t.Fatalf("评测结果无效：%s", got.Body.String())
	}
	for _, row := range result.Cases {
		if row.Change != "inconclusive" || !row.Baseline.Cost.Known || row.Baseline.Cost.Micros != 34 ||
			row.Candidate.Status != "error" || row.Candidate.Cost.Known || row.Candidate.TotalTokens != nil {
			t.Fatalf("费用或失败归因有误：%+v", row)
		}
	}
	if strings.Contains(got.Body.String(), "synthetic internal details") {
		t.Fatal("评测结果泄露了模型内部错误")
	}
}

func TestEvaluationRejectsBaselineChangedDuringRun(t *testing.T) {
	s, base := newServer(t)
	modelCalled := make(chan struct{})
	resume := make(chan struct{})
	var count atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) == 1 {
			close(modelCalled)
			select {
			case <-resume:
			case <-r.Context().Done():
				return
			}
		}
		writeEvaluationFixtureResponse(w, "match", false)
	}))
	t.Cleanup(model.Close)
	s.evaluation = loadTestEvaluation(t, model.URL, nil)
	start := call{
		method: http.MethodPost, path: "/api/prompts/" + base.Role + "/evaluate", body: saveBody(base.SHA256, otherText),
		origin: sameOrigin, auth: "Bearer " + s.token, ctype: "application/json",
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- s.do(t, start) }()
	select {
	case <-modelCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("模型未接收评测请求")
	}
	if _, err := roleprompt.Save(t.Context(), s.dir, base.Role, base.SHA256, thirdText); err != nil {
		close(resume)
		t.Fatal(err)
	}
	close(resume)
	var got *httptest.ResponseRecorder
	select {
	case got = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("评测未完成")
	}
	wantError(t, s, got, http.StatusConflict)
	disk, err := roleprompt.Load(s.dir, base.Role)
	if err != nil || disk.Text != thirdText {
		t.Fatal("迟到评测覆盖了已批准的新版本")
	}
}

func loadTestEvaluation(t *testing.T, modelURL string, price *evaluationPrice) *Evaluation {
	t.Helper()
	dir := t.TempDir()
	config := evaluationModelFile{Model: l3model.ModelConfig{BaseURL: modelURL + "/v1", Model: "fixture"}, Price: price}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	samplesFile, modelFile := filepath.Join(dir, "samples.json"), filepath.Join(dir, "model.json")
	if err = os.WriteFile(samplesFile, []byte(`{"cases":[{"id":"one","input":"gain","expected":"match"},{"id":"two","input":"loss","expected":"match"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(modelFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	eval, err := LoadEvaluation(samplesFile, modelFile, 2, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return eval
}

func writeEvaluationFixtureResponse(w http.ResponseWriter, text string, usage bool) {
	w.Header().Set("Content-Type", "application/json")
	var fields string
	if usage {
		fields = `,"usage":{"prompt_tokens":28,"completion_tokens":3,"total_tokens":31}`
	}
	_, _ = fmt.Fprintf(w, `{"model":"fixture","choices":[{"message":{"content":%q},"finish_reason":"stop"}]%s}`, text, fields)
}
