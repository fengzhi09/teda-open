package uiprotocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func i64ptr(v int64) *int64 { return &v }

func TestTaskDetailUsageRoundTripAndLegacyOmit(t *testing.T) {
	full := TaskDetailOut{
		Base:           Base{APIVersion: APIVersion, RequestID: "r-usage-1", InstanceID: "b-1"},
		TaskID:         "t-0123456789abcdef",
		Revision:       3,
		Stage:          "succeeded",
		Goal:           "修复库存判断",
		GoalMode:       TaskGoalHost,
		GrantEpoch:     1,
		Attempts:       1,
		ProfileRef:     "p1",
		Model:          "req-model",
		WorkspaceRef:   "demo",
		WorkspaceLabel: "demo",
		CreatedAt:      "2026-12-14T10:00:00Z",
		UpdatedAt:      "2026-12-14T10:00:05Z",
		Runs:           []TaskRunOut{},
		Pending:        []TaskPermissionOut{},
		Artifacts:      []TaskArtifactOut{},
		Usage: &TaskUsageOut{
			TaskID:        "t-0123456789abcdef",
			GoalID:        "g-01",
			Status:        TaskUsageStatusKnown,
			ReferenceOnly: true,
			Runs:          1,
			Phases:        1,
			WallClockMs:   5000,
			BillableCount: 1,
			ByCurrency: []TaskUsageCurrencyOut{
				{
					Currency:        "CNY",
					Attempts:        1,
					KnownAttempts:   1,
					KnownMicros:     i64ptr(7000),
					CeilKnownMicros: i64ptr(7000),
					InputTokens:     i64ptr(3000),
					OutputTokens:    i64ptr(2000),
					Complete:        true,
				},
			},
			Context: &TaskUsageContextOut{
				Run:           "r-0123456789abcdef",
				Phase:         "execute",
				ContextTokens: i64ptr(8000),
				WindowTokens:  i64ptr(32000),
			},
			Attempts: []TaskUsageAttemptOut{
				{
					Run:     "r-0123456789abcdef",
					Attempt: 1,
					Phase:   "execute",
					Model: TaskUsageModelOut{
						Provider:  "synthetic-provider",
						Requested: "req-model",
						Actual:    "actual-model-1",
						Pricing:   "ref-model-v1",
					},
					Price: &TaskUsagePriceOut{
						ID:          "budget-r1-abcd1234",
						Currency:    "CNY",
						InputRate:   1_000_000,
						OutputRate:  2_000_000,
						Source:      "budget.settings",
						EffectiveAt: "2026-12-14T10:00:00Z",
						Known:       true,
					},
					Input:         TaskUsageTokensOut{Known: true, Kind: "receipt", Count: i64ptr(3000), Source: "sdk.receipt"},
					Output:        TaskUsageTokensOut{Known: true, Kind: "receipt", Count: i64ptr(2000), Source: "sdk.receipt"},
					ContextTokens: i64ptr(8000),
					WindowTokens:  i64ptr(32000),
					Reference: TaskUsageAmountOut{
						Known:      true,
						Currency:   "CNY",
						Micros:     i64ptr(7000),
						CeilMicros: i64ptr(7000),
					},
					StartedAt:   "2026-12-14T10:00:00Z",
					EndedAt:     "2026-12-14T10:00:05Z",
					WallClockMs: 5000,
				},
			},
			Goal: &TaskGoalUsageOut{
				GoalID:        "g-01",
				Status:        TaskUsageStatusKnown,
				TaskCount:     1,
				TaskIDs:       []string{"t-0123456789abcdef"},
				Runs:          1,
				Phases:        1,
				WallClockMs:   5000,
				BillableCount: 1,
				ByCurrency: []TaskUsageCurrencyOut{
					{
						Currency:        "CNY",
						Attempts:        1,
						KnownAttempts:   1,
						KnownMicros:     i64ptr(7000),
						CeilKnownMicros: i64ptr(7000),
						InputTokens:     i64ptr(3000),
						OutputTokens:    i64ptr(2000),
						Complete:        true,
					},
				},
			},
		},
	}

	raw, err := json.Marshal(full)
	if err != nil {
		t.Fatalf("marshal full: %v", err)
	}
	var got TaskDetailOut
	if err := DecodeStrict(raw, &got); err != nil {
		t.Fatalf("strict decode full: %v\n%s", err, raw)
	}
	if got.Usage == nil || !got.Usage.ReferenceOnly || got.Usage.Goal == nil || len(got.Usage.Attempts) != 1 {
		t.Fatalf("round-trip mismatch: %+v", got.Usage)
	}
	if got.Usage.Attempts[0].Model.Actual != "actual-model-1" || got.Usage.Attempts[0].Price == nil || got.Usage.Attempts[0].Price.ID != "budget-r1-abcd1234" {
		t.Fatalf("attempt model/price mismatch: %+v", got.Usage.Attempts[0])
	}

	// 旧视图或无权限工作区（Usage == nil）绝不输出 usage 键，保持修订 1 兼容。
	legacy := full
	legacy.Usage = nil
	legacyRaw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	if strings.Contains(string(legacyRaw), `"usage"`) {
		t.Fatalf("Usage 为 nil 时不得序列化 usage 键：%s", legacyRaw)
	}
}

func TestTaskUsageUnknownOmitsZeroValuesAndRejectsRawReceiptFields(t *testing.T) {
	unknown := TaskUsageOut{
		TaskID:         "t-0123456789abcdef",
		GoalID:         "t-0123456789abcdef",
		Status:         TaskUsageStatusUnknown,
		ReferenceOnly:  true,
		Runs:           1,
		Phases:         1,
		UnknownPhases:  1,
		BillableCount:  1,
		UnknownReasons: []string{"输入用量未知：仅上下文窗口占用"},
		ByCurrency: []TaskUsageCurrencyOut{
			{
				Currency:        "CNY",
				Attempts:        1,
				UnknownAttempts: 1,
				Complete:        false,
				Reasons:         []string{"输入用量未知：仅上下文窗口占用"},
			},
		},
		Attempts: []TaskUsageAttemptOut{
			{
				Run:           "r-0123456789abcdef",
				Attempt:       1,
				Phase:         "execute",
				Input:         TaskUsageTokensOut{Known: false, Kind: "context_window", Source: "acp:session/usage_update", Reason: "仅上下文窗口占用"},
				Output:        TaskUsageTokensOut{Known: false, Kind: "unknown", Reason: "无输出回执"},
				ContextTokens: i64ptr(12345),
				WindowTokens:  i64ptr(200000),
				Reference: TaskUsageAmountOut{
					Known:    false,
					Currency: "CNY",
					Reason:   "输入用量未知：仅上下文窗口占用",
				},
			},
		},
	}

	raw, err := json.Marshal(unknown)
	if err != nil {
		t.Fatalf("marshal unknown: %v", err)
	}
	s := string(raw)
	for _, forbidden := range []string{`"count"`, `"micros"`, `"nano_micros"`, `"ceil_micros"`, `"known_micros"`, `"ceil_known_micros"`, `"input_tokens"`, `"output_tokens"`} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("未知用量不得输出零值字段 %s：%s", forbidden, s)
		}
	}

	// 严格解码必须拒绝任何原始回执扩展字段。
	bad := `{"task_id":"t-0123456789abcdef","goal_id":"g1","status":"unknown","reference_only":true,"runs":1,"phases":1,"unknown_phases":1,"wall_clock_ms":0,"billable_count":1,"attempts":[{"run":"r-1","attempt":1,"phase":"execute","receipt_id":"rcpt-1","model":{},"input":{"known":false,"kind":"unknown","reason":"x"},"output":{"known":false,"kind":"unknown","reason":"x"},"reference":{"known":false,"reason":"x"},"wall_clock_ms":0}]}`
	var dst TaskUsageOut
	if err := DecodeStrict([]byte(bad), &dst); err == nil {
		t.Fatal("原始回执字段 receipt_id 必须被严格解码拒绝")
	}
}
