package boxlite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// CheckOffline exercises a real acpx turn with a model response generated locally.
func (r *Runner) CheckOffline(ctx context.Context, agent string) (Report, error) {
	var response bool
	report, err := r.Run(ctx, Turn{
		Name: "teda-offline-check", Agent: agent, Timeout: 45 * time.Second,
		Prompt:  "Reply only RUNTIME-OK. Do not invoke tools.",
		Forward: offlineModel,
		OnEvent: func(raw json.RawMessage) {
			response = response || bytes.Contains(raw, []byte(`"text": "RUNTIME-OK"`))
		},
	})
	if err == nil && (!response || report.StopReason != "end_turn") {
		err = errors.New("boxlite: 离线探针未收到预期的 acpx 首轮响应")
	}
	return report, err
}

func offlineModel(_ context.Context, call Call) (Reply, error) {
	sse := "text/event-stream"
	if call.Route == ModelResponses {
		id := "resp_teda_offline"
		body := fmt.Sprintf(`event: response.created
data: {"type":"response.created","response":{"id":%q}}

event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","id":"msg_offline","content":[{"type":"output_text","text":"RUNTIME-OK"}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":%q,"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}

`, id, id)
		return Reply{Status: http.StatusOK, Headers: map[string]string{"content-type": sse}, Body: []byte(body)}, nil
	}

	var payload struct {
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(call.Body, &payload); err != nil {
		return Reply{}, err
	}
	if !payload.Stream {
		body := `{"id":"chatcmpl-teda-offline","object":"chat.completion","created":1,"model":"teda","choices":[{"index":0,"message":{"role":"assistant","content":"RUNTIME-OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
		return Reply{Status: http.StatusOK, Headers: map[string]string{"content-type": "application/json"}, Body: []byte(body)}, nil
	}
	body := `data: {"id":"chatcmpl-teda-offline","object":"chat.completion.chunk","created":1,"model":"teda","choices":[{"index":0,"delta":{"role":"assistant","content":"RUNTIME-OK"},"finish_reason":null}]}

data: {"id":"chatcmpl-teda-offline","object":"chat.completion.chunk","created":1,"model":"teda","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}

data: [DONE]

`
	return Reply{Status: http.StatusOK, Headers: map[string]string{"content-type": sse}, Body: []byte(body)}, nil
}
