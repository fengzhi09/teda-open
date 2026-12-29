package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

const (
	maxQuestions       = 32
	maxTotalCandidates = 128
	probSumTolerance   = 1e-5
)

var (
	ErrInvalid     = errors.New("decision: invalid input")
	ErrUnavailable = errors.New("decision: unavailable")
)

type Input struct {
	State     string              `json:"state"`
	Questions map[string]Question `json:"questions"`
}

type Question struct {
	Type         string          `json:"type"`
	Instructions string          `json:"instructions"`
	Criteria     json.RawMessage `json:"criteria,omitempty"`
}

type Result struct {
	Provider       string            `json:"provider"`
	Model          string            `json:"model"`
	FallbackReason string            `json:"fallback_reason,omitempty"`
	Answers        map[string]Answer `json:"answers"`
}

type Answer struct {
	Distribution map[string]float64 `json:"distribution,omitempty"`
	Probability  *float64           `json:"probability,omitempty"`
}

// Engine runs the local provider selected at the first valid request.
type Engine struct {
	configureOnce sync.Once
	configErr     error
	local         worker
	proposeFn     func(context.Context, Input) (map[string]Answer, error)
}

type questionSpec struct {
	kind string
	keys map[string]struct{}
}

func (e *Engine) Close() {
	if e == nil {
		return
	}
	e.local.close()
}

func (e *Engine) Propose(ctx context.Context, in Input) (Result, error) {
	if e == nil {
		return Result{}, fmt.Errorf("%w: nil engine", ErrUnavailable)
	}
	specs, err := validateInput(in)
	if err != nil {
		return Result{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	fn := e.proposeFn
	if fn == nil {
		e.configureOnce.Do(func() {
			_, e.configErr = loadModelProvider()
		})
		if e.configErr != nil {
			return Result{}, e.configErr
		}
		fn = e.local.propose
	}
	result := Result{Provider: providerValen, Model: modelValen}
	answers, err := fn(ctx, in)
	if err != nil {
		if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) {
			return result, err
		}
		return result, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if err := validateAnswers(specs, answers); err != nil {
		return result, err
	}
	result.Answers = answers
	return result, nil
}

func validateInput(in Input) (map[string]questionSpec, error) {
	if strings.TrimSpace(in.State) == "" {
		return nil, fmt.Errorf("%w: empty state", ErrInvalid)
	}
	if len(in.Questions) == 0 || len(in.Questions) > maxQuestions {
		return nil, fmt.Errorf("%w: question count %d out of range", ErrInvalid, len(in.Questions))
	}
	specs := make(map[string]questionSpec, len(in.Questions))
	totalCandidates := 0
	for id, q := range in.Questions {
		if strings.TrimSpace(id) == "" || strings.TrimSpace(q.Instructions) == "" {
			return nil, fmt.Errorf("%w: empty question id or instructions", ErrInvalid)
		}
		raw := bytes.TrimSpace(q.Criteria)
		switch q.Type {
		case "choice":
			if len(raw) == 0 || raw[0] != '{' {
				return nil, fmt.Errorf("%w: choice %q criteria must be object", ErrInvalid, id)
			}
			var opts map[string]string
			if err := json.Unmarshal(raw, &opts); err != nil || len(opts) < 2 {
				return nil, fmt.Errorf("%w: choice %q needs at least 2 options", ErrInvalid, id)
			}
			keys := make(map[string]struct{}, len(opts))
			for k, v := range opts {
				if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
					return nil, fmt.Errorf("%w: choice %q has empty option", ErrInvalid, id)
				}
				keys[k] = struct{}{}
			}
			totalCandidates += len(opts)
			specs[id] = questionSpec{kind: "choice", keys: keys}
		case "score":
			if len(raw) == 0 || raw[0] != '[' {
				return nil, fmt.Errorf("%w: score %q criteria must be array", ErrInvalid, id)
			}
			var levels []string
			if err := json.Unmarshal(raw, &levels); err != nil || len(levels) < 2 || len(levels) > 10 {
				return nil, fmt.Errorf("%w: score %q needs 2-10 levels", ErrInvalid, id)
			}
			keys := make(map[string]struct{}, len(levels))
			for i, v := range levels {
				if strings.TrimSpace(v) == "" {
					return nil, fmt.Errorf("%w: score %q has empty level", ErrInvalid, id)
				}
				keys[strconv.Itoa(i)] = struct{}{}
			}
			totalCandidates += len(levels)
			specs[id] = questionSpec{kind: "score", keys: keys}
		case "noul":
			if len(raw) != 0 {
				return nil, fmt.Errorf("%w: noul %q must not set criteria", ErrInvalid, id)
			}
			totalCandidates += 2
			specs[id] = questionSpec{kind: "noul"}
		default:
			return nil, fmt.Errorf("%w: unknown type %q for %q", ErrInvalid, q.Type, id)
		}
	}
	if totalCandidates > maxTotalCandidates {
		return nil, fmt.Errorf("%w: total candidates %d exceeds limit", ErrInvalid, totalCandidates)
	}
	return specs, nil
}

func validateAnswers(specs map[string]questionSpec, answers map[string]Answer) error {
	if len(answers) != len(specs) {
		return fmt.Errorf("%w: answer count mismatch", ErrUnavailable)
	}
	for id, spec := range specs {
		ans, ok := answers[id]
		if !ok {
			return fmt.Errorf("%w: missing answer %q", ErrUnavailable, id)
		}
		if spec.kind == "noul" {
			if len(ans.Distribution) != 0 || ans.Probability == nil || !validProb(*ans.Probability) {
				return fmt.Errorf("%w: invalid noul answer %q", ErrUnavailable, id)
			}
			continue
		}
		if ans.Probability != nil || len(ans.Distribution) != len(spec.keys) {
			return fmt.Errorf("%w: invalid distribution shape %q", ErrUnavailable, id)
		}
		sum := 0.0
		for k := range spec.keys {
			v, ok := ans.Distribution[k]
			if !ok || !validProb(v) {
				return fmt.Errorf("%w: invalid distribution value %q[%q]", ErrUnavailable, id, k)
			}
			sum += v
		}
		if math.Abs(sum-1.0) > probSumTolerance {
			return fmt.Errorf("%w: distribution sum %g for %q", ErrUnavailable, sum, id)
		}
	}
	return nil
}

func validProb(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1
}
