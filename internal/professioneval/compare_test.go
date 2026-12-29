package professioneval

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

// 生成端只见本题输入，轮换顺序，任何调用错误都不能算一次模型失分。
func TestPairedBlindInputsAndIndependentScores(t *testing.T) {
	cases := []uiprotocol.ProfessionCase{
		{ID: "one", Input: "first", Expected: "mark1"},
		{ID: "two", Input: "second", Expected: "mark2"},
		{ID: "three", Input: "third", Expected: "mark3"},
	}
	rows, hash, err := Freeze("custom", cases)
	if err != nil {
		t.Fatal(err)
	}
	cases[0].Expected = "changed"
	if _, changed, _ := Freeze("custom", cases); changed == hash {
		t.Fatal("题目预期变化未改变题集摘要")
	}
	r := uiprotocol.ProfessionEvaluation{Suite: "custom", Model: "local", Cases: rows}
	calls, saved := 0, 0
	run := func(ctx context.Context, m []l3model.Message) (l3model.ChatResult, error) {
		i := calls
		calls++
		if len(m) != []int{2, 3, 3, 2, 2, 3}[i] || m[len(m)-1].Content != cases[i/2].Input || m[0].Role != "system" || strings.Contains(fmt.Sprint(m), "mark") ||
			(strings.Contains(fmt.Sprint(m), "guide-text") != (len(m) == 3)) {
			t.Fatalf("调用 %d 的角色或样本泄露: %v", i, m)
		}
		if i == 4 {
			return l3model.ChatResult{}, errors.New("private")
		}
		return l3model.ChatResult{Content: []string{"wrong", "mark1", "wrong", "mark2", "", "mark3"}[i], FinishReason: "stop", Usage: l3model.Usage{Model: "local"}}, nil
	}
	if err := Compare(t.Context(), &r, "guide-text", run, func() error { saved++; return nil }); err != nil {
		t.Fatal(err)
	}
	if saved != 6 || r.CompletedCalls != 6 || rows[0].Change != "improved" || rows[1].Change != "regressed" || rows[2].Change != "inconclusive" || rows[2].Baseline.TotalTokens != nil || strings.Contains(rows[2].Baseline.Reason, "private") {
		t.Fatalf("缺证或退化计分错误: %+v", r)
	}
}

func TestMalformedAnswersCannotPass(t *testing.T) {
	const expected = `["通过",""]`
	for _, bad := range []string{`["通过",null]`, `["通过"]`, `["通过",""] and more`, `["通过","M2"]`} {
		if matches("delivery-review", bad, expected) {
			t.Fatal(bad)
		}
	}
	q := uiprotocol.ProfessionCase{ID: "q", Input: "question", Expected: "42"}
	for _, v := range [][]uiprotocol.ProfessionCase{nil, {q, q}, {{ID: "q", Input: "question"}}} {
		if _, _, err := Freeze("custom", v); err == nil {
			t.Fatal("错误题集被接受")
		}
	}
	if _, _, err := Freeze("presales", []uiprotocol.ProfessionCase{q}); err == nil {
		t.Fatal("允许替换内建判据")
	}
}
