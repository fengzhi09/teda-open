package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"time"

	"teda/internal/boxlite"
	"teda/internal/runmodel"
)

func trackBoxLiteModelCalls(forward boxlite.Forward, obs runmodel.Observer, spec runmodel.RunSpec, phase string, cancel func(error)) boxlite.Forward {
	gate, _ := obs.(interface {
		BeforeModelCall(context.Context, runmodel.RunSpec, uint64) error
	})
	return func(ctx context.Context, call boxlite.Call) (boxlite.Reply, error) {
		if call.Route == boxlite.MCP {
			return forward(ctx, call)
		}
		if gate != nil {
			if err := gate.BeforeModelCall(ctx, spec, call.ID); err != nil {
				cancel(err)
				return boxlite.Reply{}, err
			}
		}
		reply, err := forward(ctx, call)
		if err != nil || reply.Status < http.StatusOK || reply.Status >= http.StatusMultipleChoices {
			return reply, err
		}
		const source = "boxlite.host_model_response"
		in, out := boxLiteResponseUsage(call.Route, reply)
		evidence := runmodel.UsageEvidence{
			Run: spec.Run, Phase: phase, RequestedModel: spec.Spec.Runtime.Model,
			ReceiptID: fmt.Sprintf("%s.%d", runmodel.DispatchFor(spec.Task, spec.Run, phase), call.ID),
			Input:     in, Output: out, Source: source, At: time.Now(),
		}
		if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventUsage, Usage: &evidence}); err != nil {
			cancel(err)
			return boxlite.Reply{}, err
		}
		return reply, nil
	}
}

type boxLiteTokenUsage struct {
	Input      *int64 `json:"input_tokens"`
	Output     *int64 `json:"output_tokens"`
	Prompt     *int64 `json:"prompt_tokens"`
	Completion *int64 `json:"completion_tokens"`
}

func boxLiteResponseUsage(route boxlite.Route, reply boxlite.Reply) (runmodel.UsageTokens, runmodel.UsageTokens) {
	var usage *boxLiteTokenUsage
	read := func(data []byte, streaming bool) {
		var frame struct {
			Type     string             `json:"type"`
			Usage    *boxLiteTokenUsage `json:"usage"`
			Response struct {
				Usage *boxLiteTokenUsage `json:"usage"`
			} `json:"response"`
		}
		if json.Unmarshal(data, &frame) != nil {
			return
		}
		switch {
		case route == boxlite.ModelResponses && streaming && frame.Type == "response.completed" && frame.Response.Usage != nil:
			usage = frame.Response.Usage
		case (!streaming || route == boxlite.ModelCompletions) && frame.Usage != nil:
			usage = frame.Usage
		}
	}
	contentType, _, _ := mime.ParseMediaType(reply.Headers["content-type"])
	switch contentType {
	case "text/event-stream":
		var data bytes.Buffer
		for line := range bytes.SplitSeq(reply.Body, []byte("\n")) {
			line = bytes.TrimSuffix(line, []byte("\r"))
			if len(line) == 0 && data.Len() > 0 {
				read(data.Bytes(), true)
				data.Reset()
				continue
			}
			if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data.Write(bytes.TrimPrefix(value, []byte(" ")))
				data.WriteByte('\n')
			}
		}
		if data.Len() > 0 {
			read(data.Bytes(), true)
		}
	case "application/json":
		read(reply.Body, false)
	}
	token := func(count *int64) runmodel.UsageTokens {
		if count == nil || *count < 0 {
			return runmodel.UnknownUsageTokens("宿主模型响应未提供可验证的用量")
		}
		return runmodel.ReceiptTokens(*count, "boxlite.host_model_response")
	}
	if usage == nil {
		return token(nil), token(nil)
	}
	if route == boxlite.ModelCompletions {
		return token(usage.Prompt), token(usage.Completion)
	}
	return token(usage.Input), token(usage.Output)
}
