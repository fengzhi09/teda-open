package professioneval

import (
	"context"
	"errors"
	"strings"
	"time"

	"teda/internal/l3model"
	"teda/internal/roleprompt"
	"teda/internal/uiprotocol"
)

// Call 必须使用宿主固定的本机 L3，不能复用对话或回退至外部模型。
type Call func(context.Context, []l3model.Message) (l3model.ChatResult, error)

// Compare 交替两组顺序，调用之间不传递历史。写不下回执时停止，不重复生成。
func Compare(ctx context.Context, r *uiprotocol.ProfessionEvaluation, text string, call Call, save func() error) error {
	for i := range r.Cases {
		row := &r.Cases[i]
		for j := 0; j < 2; j++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidate := i%2 != j
			messages := []l3model.Message{{Role: "system", Content: instruction(r.Suite)}}
			if candidate {
				messages = append(messages, l3model.Message{Role: "user", Content: roleprompt.ProfessionContext(text)})
			}
			messages = append(messages, l3model.Message{Role: "user", Content: row.Input})
			out := outcome(ctx, r.Model, r.Suite, row.Expected, call, messages)
			if candidate {
				row.Candidate = &out
			} else {
				row.Baseline = &out
			}
			r.CompletedCalls++
			if j == 1 {
				row.Change = compare(row.Baseline.Status, row.Candidate.Status)
			}
			if err := save(); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func compare(base, candidate string) string {
	switch {
	case base == "error" || candidate == "error":
		return "inconclusive"
	case base == candidate:
		return "unchanged"
	case candidate == "pass":
		return "improved"
	default:
		return "regressed"
	}
}

func outcome(ctx context.Context, model, suite, expected string, call Call, messages []l3model.Message) uiprotocol.ProfessionResult {
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	start := time.Now()
	result, err := call(callCtx, messages)
	out := uiprotocol.ProfessionResult{ElapsedMS: time.Since(start).Milliseconds(), Status: "error"}
	u := result.Usage
	if u.PromptTokens > 0 {
		out.PromptTokens = &u.PromptTokens
	}
	if u.CompletionTokens > 0 {
		out.CompletionTokens = &u.CompletionTokens
	}
	if u.TotalTokens > 0 {
		out.TotalTokens = &u.TotalTokens
	}
	switch {
	case errors.Is(callCtx.Err(), context.Canceled):
		out.Reason = "已停止调用"
	case callCtx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		out.Reason = "推理超时"
	case err != nil:
		out.Reason = "本机模型调用失败，请检查服务和配置"
	case u.Model != model:
		out.Reason = "回执模型不一致"
	case result.FinishReason != "stop" || strings.TrimSpace(result.Content) == "":
		out.Reason = "未收到完整作答"
	case len(result.Content) > 2048:
		out.Reason = "作答超过 2048 字节，未纳入计分"
	default:
		out.Answer = strings.TrimSpace(result.Content)
		if matches(suite, out.Answer, expected) {
			out.Status = "pass"
		} else {
			out.Status, out.Reason = "fail", "作答与预期内容或格式不符"
		}
	}
	return out
}
