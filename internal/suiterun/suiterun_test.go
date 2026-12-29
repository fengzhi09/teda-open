package suiterun

import (
	"testing"

	"teda/internal/goalbook"
)

func TestParseBudgetFen(t *testing.T) {
	valid := []struct {
		in   string
		want int64
	}{
		{"300", 30000},
		{"300元", 30000},
		{"300 元", 30000},
		{"¥300", 30000},
		{"￥299.5", 29950},
		{"CNY 299.99", 29999},
		{"0.50", 50},
		{"30000分", 30000},
		{"1分", 1},
	}
	for _, tc := range valid {
		got, err := ParseBudgetFen(tc.in)
		if err != nil {
			t.Errorf("ParseBudgetFen(%q) unexpected err: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseBudgetFen(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"0",
		"0.00",
		"-100",
		"+100",
		"abc",
		"300.001",
		"12.345元",
		"1e2",
		"300.5分",
		"0分",
		"999999999999",
		".5",
		"300.",
	}
	for _, in := range invalid {
		if got, err := ParseBudgetFen(in); err == nil {
			t.Errorf("ParseBudgetFen(%q) = %d, want error", in, got)
		}
	}
}

func TestComputeUsageBusinessRequestRules(t *testing.T) {
	t.Run("multiple_requests_retries_failures_and_unknown_results", func(t *testing.T) {
		goals := []goalbook.Goal{{
			ID: "goal", Suite: &goalbook.SuiteBinding{SuiteID: "teda/customer-service", SuiteRevision: "2"},
			Runs: []goalbook.RunRecord{
				{RunID: "success-1", InvocationID: "request-a", Status: "succeeded"},
				{RunID: "success-retry", InvocationID: "request-a", Status: "succeeded"},
				{RunID: "failed-retry", InvocationID: "request-a", Status: "failed"},
				{RunID: "failed", InvocationID: "request-b", Status: "failed"},
				{RunID: "canceled", InvocationID: "request-c", Status: "canceled"},
				{RunID: "denied", InvocationID: "request-d", Status: "denied"},
				{RunID: "running", InvocationID: "request-e", Status: "running"},
				{RunID: "unknown", InvocationID: "request-f", Status: "unknown"},
				{RunID: "success-2", InvocationID: "request-g", Status: "succeeded"},
			},
		}}
		usage := ComputeUsage(goals, nil)
		if usage.HeldSuites != 1 || usage.SuccessfulCalls != 2 {
			t.Fatalf("多次请求仅两个成功业务请求应计量，实际 %+v", usage)
		}
	})

	t.Run("old_revision_success_counts_once_and_revision_dedups_holding", func(t *testing.T) {
		goals := []goalbook.Goal{
			{
				ID: "old", Suite: &goalbook.SuiteBinding{SuiteID: "teda/customer-service", SuiteRevision: "1"},
				Runs: []goalbook.RunRecord{{RunID: "old-run", InvocationID: "old-request", Status: "succeeded"}},
			},
			{
				ID: "new", Suite: &goalbook.SuiteBinding{SuiteID: "teda/customer-service", SuiteRevision: "2"},
				Runs: []goalbook.RunRecord{
					{RunID: "new-run", InvocationID: "new-request", Status: "succeeded"},
					{RunID: "new-retry", InvocationID: "new-request", Status: "succeeded"},
				},
			},
			{
				ID: "duplicate", Suite: &goalbook.SuiteBinding{SuiteID: "teda/customer-service", SuiteRevision: "2"},
				Runs: []goalbook.RunRecord{{RunID: "failed", InvocationID: "failed-request", Status: "failed"}},
			},
		}
		usage := ComputeUsage(goals, nil)
		if usage.HeldSuites != 1 || usage.SuccessfulCalls != 2 {
			t.Fatalf("跨修订应只持有一套，新旧两个成功请求各计一次，实际 %+v", usage)
		}
	})
}

func TestComputeUsageDedupAndFilter(t *testing.T) {
	goals := []goalbook.Goal{
		{
			ID:     "g1",
			Status: goalbook.GoalActive,
			Suite:  &goalbook.SuiteBinding{SuiteID: "teda/customer-service", SuiteRevision: "2"},
			Runs: []goalbook.RunRecord{
				{RunID: "r1", InvocationID: "inv-1", Status: "succeeded"},
				{RunID: "r2", InvocationID: "inv-1", Status: "succeeded"}, // 重复调用标识不翻倍
				{RunID: "r3", InvocationID: "inv-2", Status: "failed"},
				{RunID: "r4", InvocationID: "inv-3", Status: "canceled"},
				{RunID: "r5", InvocationID: "inv-4", Status: "denied"},
				{RunID: "r6", InvocationID: "inv-5", Status: "running"},
			},
		},
		{
			ID:     "g2",
			Status: goalbook.GoalDraft,
			Suite:  &goalbook.SuiteBinding{SuiteID: "teda/customer-service", SuiteRevision: "2"}, // 同套件去重
			Runs: []goalbook.RunRecord{
				{RunID: "r7", InvocationID: "inv-6", Status: "succeeded"},
			},
		},
		{
			ID:     "g3",
			Status: goalbook.GoalCanceled,
			Suite:  &goalbook.SuiteBinding{SuiteID: "teda/coding", SuiteRevision: "1"}, // 已取消目标不计持有
		},
	}

	u := ComputeUsage(goals, nil)
	if u.HeldSuites != 1 {
		t.Fatalf("HeldSuites = %d, want 1", u.HeldSuites)
	}
	if u.SuccessfulCalls != 2 {
		t.Fatalf("SuccessfulCalls = %d, want 2", u.SuccessfulCalls)
	}
}
