package promptadmin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"teda/internal/budget"
	"teda/internal/l3model"
	"teda/internal/roleprompt"
)

const (
	maxEvaluationRuns = 32
	maxModelReply     = 32 << 10
)

var errEvaluationReplyLimit = errors.New("evaluation reply exceeds limit")

type evaluationModel interface {
	StreamChat(context.Context, []l3model.Message, func(string) error) (l3model.ChatResult, error)
}

type evaluationCase struct {
	ID       string `json:"id"`
	Input    string `json:"input"`
	Expected string `json:"expected"`
}

// Evaluation holds the run configuration and replay results for one administrator session.
type Evaluation struct {
	modelName    string
	model        evaluationModel
	price        budget.Settings
	cases        []evaluationCase
	suiteSHA     string
	timeout      time.Duration
	modelTimeout time.Duration

	mu     sync.Mutex
	active bool
	runs   map[string]*evaluationRun
}

type evaluationRun struct {
	done   chan struct{}
	result evaluationResult
	stale  bool
	failed bool
}

type evaluationResult struct {
	RunID            string                 `json:"run_id"`
	Role             string                 `json:"role"`
	Model            string                 `json:"model"`
	SampleSHA        string                 `json:"sample_sha256"`
	BaselineSHA      string                 `json:"baseline_sha256"`
	CandidateSHA     string                 `json:"candidate_sha256"`
	ElapsedMS        int64                  `json:"elapsed_ms"`
	TotalTimeoutMS   int64                  `json:"total_timeout_ms"`
	PerCallTimeoutMS int64                  `json:"per_call_timeout_ms"`
	Cases            []evaluationComparison `json:"cases"`
}

type evaluationComparison struct {
	ID        string            `json:"id"`
	Change    string            `json:"change"`
	Baseline  evaluationOutcome `json:"baseline"`
	Candidate evaluationOutcome `json:"candidate"`
}

type evaluationOutcome struct {
	Status           string             `json:"status"`
	Reason           string             `json:"reason,omitempty"`
	ElapsedMS        int64              `json:"elapsed_ms"`
	PromptTokens     *int               `json:"prompt_tokens,omitempty"`
	CompletionTokens *int               `json:"completion_tokens,omitempty"`
	TotalTokens      *int               `json:"total_tokens,omitempty"`
	Cost             budget.ExactAmount `json:"cost"`
}

func evaluationDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func (e *Evaluation) callTimeout() time.Duration {
	share := e.timeout / time.Duration(2*len(e.cases))
	if e.modelTimeout > 0 {
		return min(share, e.modelTimeout)
	}
	return share
}

func (e *Evaluation) compare(ctx context.Context, role, id string, base roleprompt.Snapshot, text, candidateSHA string) evaluationResult {
	clock := time.Now()
	result := evaluationResult{
		RunID: id, Role: role, Model: e.modelName, SampleSHA: e.suiteSHA,
		BaselineSHA: base.SHA256, CandidateSHA: candidateSHA, Cases: make([]evaluationComparison, 0, len(e.cases)),
		TotalTimeoutMS: e.timeout.Milliseconds(), PerCallTimeoutMS: e.callTimeout().Milliseconds(),
	}
	for i, sample := range e.cases {
		var baseline, candidate evaluationOutcome
		if i%2 == 0 {
			baseline = e.outcome(ctx, base.Text, sample)
			candidate = e.outcome(ctx, text, sample)
		} else {
			candidate = e.outcome(ctx, text, sample)
			baseline = e.outcome(ctx, base.Text, sample)
		}
		change := "unchanged"
		switch {
		case baseline.Status == "error" || candidate.Status == "error":
			change = "inconclusive"
		case baseline.Status == "fail" && candidate.Status == "pass":
			change = "improved"
		case baseline.Status == "pass" && candidate.Status == "fail":
			change = "regressed"
		}
		result.Cases = append(result.Cases, evaluationComparison{
			ID: sample.ID, Change: change, Baseline: baseline, Candidate: candidate,
		})
	}
	result.ElapsedMS = time.Since(clock).Milliseconds()
	return result
}

func (e *Evaluation) outcome(ctx context.Context, prompt string, sample evaluationCase) evaluationOutcome {
	out := evaluationOutcome{Status: "error", Cost: budget.ExactAmount{Reason: "缺少完整用量回执"}}
	if ctx.Err() != nil {
		out.Reason = "run_timeout"
		return out
	}
	callCtx, cancel := context.WithTimeout(ctx, e.callTimeout())
	defer cancel()
	start := time.Now()
	var seen int
	res, err := e.model.StreamChat(callCtx, []l3model.Message{
		{Role: "system", Content: prompt},
		{Role: "user", Content: sample.Input},
	}, func(delta string) error {
		seen += len(delta)
		if seen > maxModelReply {
			return errEvaluationReplyLimit
		}
		return nil
	})
	out.ElapsedMS = time.Since(start).Milliseconds()
	if res.Usage.PromptTokens > 0 {
		out.PromptTokens = &res.Usage.PromptTokens
	}
	if res.Usage.CompletionTokens > 0 {
		out.CompletionTokens = &res.Usage.CompletionTokens
	}
	if res.Usage.TotalTokens > 0 {
		out.TotalTokens = &res.Usage.TotalTokens
	}
	if out.PromptTokens != nil && out.CompletionTokens != nil {
		amount, priceErr := budget.PreEstimateFromTokens(e.price, int64(*out.PromptTokens), int64(*out.CompletionTokens))
		if priceErr == nil {
			out.Cost = amount.Amount
		}
	}
	switch {
	case ctx.Err() != nil:
		out.Reason = "run_timeout"
	case errors.Is(err, context.DeadlineExceeded), callCtx.Err() != nil:
		out.Reason = "timeout"
	case errors.Is(err, errEvaluationReplyLimit):
		out.Reason = "reply_limit"
	case err != nil:
		out.Reason = "model_error"
	case res.Usage.Model != e.modelName:
		out.Reason = "model_mismatch"
		out.Cost = budget.ExactAmount{Reason: "模型与参考价格不匹配"}
	case res.FinishReason != "" && res.FinishReason != "stop":
		out.Reason = "incomplete"
	case strings.TrimSpace(res.Content) == strings.TrimSpace(sample.Expected):
		out.Status = "pass"
	default:
		out.Status = "fail"
		out.Reason = "output_mismatch"
	}
	return out
}

func (e *Evaluation) begin(id string) (*evaluationRun, bool, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if run, ok := e.runs[id]; ok {
		return run, false, http.StatusOK
	}
	if e.active || len(e.runs) >= maxEvaluationRuns {
		return nil, false, http.StatusTooManyRequests
	}
	run := &evaluationRun{done: make(chan struct{})}
	e.active = true
	e.runs[id] = run
	return run, true, http.StatusOK
}

func (e *Evaluation) complete(run *evaluationRun) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.active = false
	close(run.done)
}
