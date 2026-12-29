package decision

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
)

func floatPtr(v float64) *float64 { return &v }

func validSampleInput() Input {
	return Input{
		State: "player holds 12 coins and faces two doors",
		Questions: map[string]Question{
			"move": {
				Type:         "choice",
				Instructions: "pick next door",
				Criteria:     json.RawMessage(`{"left":"wooden door","right":"iron door"}`),
			},
			"risk": {
				Type:         "score",
				Instructions: "rate danger level",
				Criteria:     json.RawMessage(`["low","medium","high"]`),
			},
			"trap": {
				Type:         "noul",
				Instructions: "is there a trap",
			},
		},
	}
}

func TestEngineProposeSuccessAndJSONContract(t *testing.T) {
	in := validSampleInput()
	e := &Engine{
		proposeFn: func(ctx context.Context, got Input) (map[string]Answer, error) {
			if got.State != in.State || len(got.Questions) != len(in.Questions) {
				t.Fatalf("unexpected input forwarded: %+v", got)
			}
			return map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.700004, "right": 0.3}},
				"risk": {Distribution: map[string]float64{"0": 0.2, "1": 0.5, "2": 0.3}},
				"trap": {Probability: floatPtr(0.65)},
			}, nil
		},
	}

	res, err := e.Propose(context.Background(), in)
	if err != nil {
		t.Fatalf("Propose failed: %v", err)
	}
	if res.Provider != "valen" {
		t.Fatalf("provider = %q, want valen", res.Provider)
	}
	if res.Model != "Valen-Team/Valen-Decision-1.5-0.8B@dc9d3924ae3f129264b89ee6ce18ec30c8defb73" {
		t.Fatalf("model = %q", res.Model)
	}
	if res.FallbackReason != "" {
		t.Fatalf("fallback_reason = %q, want empty", res.FallbackReason)
	}

	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if strings.Contains(string(raw), "fallback_reason") {
		t.Fatalf("expected fallback_reason omitted when empty: %s", raw)
	}
	var decoded Result
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if decoded.Answers["trap"].Probability == nil || *decoded.Answers["trap"].Probability != 0.65 {
		t.Fatalf("unexpected noul probability: %+v", decoded.Answers["trap"])
	}
	if decoded.Answers["risk"].Distribution["2"] != 0.3 {
		t.Fatalf("unexpected score distribution: %+v", decoded.Answers["risk"])
	}
}

func TestEngineCloseSafe(t *testing.T) {
	var nilEngine *Engine
	nilEngine.Close()

	var zero Engine
	zero.Close()
}

func TestEngineProposeUnavailableAndCorruptResponses(t *testing.T) {
	in := validSampleInput()

	var nilEngine *Engine
	if _, err := nilEngine.Propose(context.Background(), in); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("nil engine err = %v, want ErrUnavailable", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	eCanceled := &Engine{
		proposeFn: func(context.Context, Input) (map[string]Answer, error) {
			t.Fatalf("worker should not be called with canceled ctx")
			return nil, nil
		},
	}
	if _, err := eCanceled.Propose(ctx, in); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("canceled ctx err = %v, want ErrUnavailable", err)
	}

	eWorkerErr := &Engine{
		proposeFn: func(context.Context, Input) (map[string]Answer, error) {
			return nil, errors.New("process crashed")
		},
	}
	if _, err := eWorkerErr.Propose(context.Background(), in); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("worker err = %v, want ErrUnavailable", err)
	}

	corruptCases := []struct {
		name string
		ans  map[string]Answer
	}{
		{
			name: "missing question answer",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.5, "right": 0.5}},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
			},
		},
		{
			name: "extra question answer",
			ans: map[string]Answer{
				"move":  {Distribution: map[string]float64{"left": 0.5, "right": 0.5}},
				"risk":  {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap":  {Probability: floatPtr(0.5)},
				"extra": {Probability: floatPtr(0.5)},
			},
		},
		{
			name: "choice key mismatch",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.5, "wrong": 0.5}},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap": {Probability: floatPtr(0.5)},
			},
		},
		{
			name: "score uses labels instead of index",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.5, "right": 0.5}},
				"risk": {Distribution: map[string]float64{"low": 0.5, "medium": 0.3, "high": 0.2}},
				"trap": {Probability: floatPtr(0.5)},
			},
		},
		{
			name: "distribution sum exceeds tolerance",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.5, "right": 0.50002}},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap": {Probability: floatPtr(0.5)},
			},
		},
		{
			name: "distribution contains negative",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": -0.1, "right": 1.1}},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap": {Probability: floatPtr(0.5)},
			},
		},
		{
			name: "distribution contains NaN",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": math.NaN(), "right": 1.0}},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap": {Probability: floatPtr(0.5)},
			},
		},
		{
			name: "choice also sets probability",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.5, "right": 0.5}, Probability: floatPtr(0.5)},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap": {Probability: floatPtr(0.5)},
			},
		},
		{
			name: "noul missing probability",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.5, "right": 0.5}},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap": {},
			},
		},
		{
			name: "noul probability Inf",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.5, "right": 0.5}},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap": {Probability: floatPtr(math.Inf(1))},
			},
		},
		{
			name: "noul probability out of bounds",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.5, "right": 0.5}},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap": {Probability: floatPtr(1.01)},
			},
		},
		{
			name: "noul also sets distribution",
			ans: map[string]Answer{
				"move": {Distribution: map[string]float64{"left": 0.5, "right": 0.5}},
				"risk": {Distribution: map[string]float64{"0": 0.5, "1": 0.3, "2": 0.2}},
				"trap": {Distribution: map[string]float64{"0": 1}, Probability: floatPtr(0.5)},
			},
		},
	}

	for _, tc := range corruptCases {
		t.Run(tc.name, func(t *testing.T) {
			e := &Engine{
				proposeFn: func(context.Context, Input) (map[string]Answer, error) {
					return tc.ans, nil
				},
			}
			_, err := e.Propose(context.Background(), in)
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err = %v, want ErrUnavailable", err)
			}
		})
	}
}

func TestScoreMaxLevelsBoundary(t *testing.T) {
	levels := make([]string, 10)
	dist := make(map[string]float64, 10)
	for i := 0; i < 10; i++ {
		levels[i] = "L" + strconv.Itoa(i)
		dist[strconv.Itoa(i)] = 0.1
	}
	raw, _ := json.Marshal(levels)
	e := &Engine{
		proposeFn: func(context.Context, Input) (map[string]Answer, error) {
			return map[string]Answer{"s": {Distribution: dist}}, nil
		},
	}
	res, err := e.Propose(context.Background(), Input{
		State: "ok",
		Questions: map[string]Question{
			"s": {Type: "score", Instructions: "rate 10 levels", Criteria: raw},
		},
	})
	if err != nil {
		t.Fatalf("expected 10-level score to succeed, got: %v", err)
	}
	if len(res.Answers["s"].Distribution) != 10 {
		t.Fatalf("unexpected dist len: %d", len(res.Answers["s"].Distribution))
	}
}
