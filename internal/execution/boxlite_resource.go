package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"teda/internal/boxlite"
	"teda/internal/runmodel"
)

// BoxLiteResources 持有本次来宾会话的资源网关和实时授权检查。
type BoxLiteResources struct {
	Forward boxlite.Forward
	Check   func(context.Context) error
	Close   func()
}

var errBoxLiteResourceRevoked = errors.New("BoxLite 资源授权失效，已停止旧会话")
var errBoxLiteToolListUnavailable = errors.New("无法读取 BoxLite MCP 工具列表")

// ListTools observes the original gateway through its authorized tools/list method.
func (r *BoxLiteResources) ListTools(ctx context.Context) ([]runmodel.MCPToolDescription, error) {
	if r.Check(ctx) != nil {
		return nil, errBoxLiteResourceRevoked
	}
	reply, err := r.Forward(ctx, boxlite.Call{
		Route: boxlite.MCP, Method: http.MethodPost,
		Headers: map[string]string{"accept": "application/json, text/event-stream", "content-type": "application/json"},
		Body:    []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`),
	})
	if err != nil || reply.Status != http.StatusOK {
		err = errBoxLiteToolListUnavailable
	}
	var tools []runmodel.MCPToolDescription
	if err == nil {
		tools, err = decodeBoxLiteToolList(reply.Body)
	}
	if r.Check(ctx) != nil {
		return nil, errBoxLiteResourceRevoked
	}
	return tools, err
}

func decodeBoxLiteToolList(body []byte) ([]runmodel.MCPToolDescription, error) {
	var response struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Result  *struct {
			NextCursor string `json:"nextCursor"`
			Tools      []struct {
				Name         string          `json:"name"`
				Title        string          `json:"title"`
				Description  string          `json:"description"`
				InputSchema  json.RawMessage `json:"inputSchema"`
				OutputSchema json.RawMessage `json:"outputSchema"`
				Annotations  struct {
					Title    string `json:"title"`
					ReadOnly *bool  `json:"readOnlyHint"`
				} `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if len(body) > 1<<20 || json.Unmarshal(body, &response) != nil || response.JSONRPC != "2.0" || response.ID != 1 ||
		response.Error != nil || response.Result == nil || response.Result.NextCursor != "" || response.Result.Tools == nil {
		return nil, errBoxLiteToolListUnavailable
	}
	tools := make([]runmodel.MCPToolDescription, 0, len(response.Result.Tools))
	for _, tool := range response.Result.Tools {
		if tool.Name == "" || !mcpSchemaObject(tool.InputSchema) || (tool.OutputSchema != nil && !mcpSchemaObject(tool.OutputSchema)) {
			return nil, errBoxLiteToolListUnavailable
		}
		title := tool.Title
		if title == "" {
			title = tool.Annotations.Title
		}
		tools = append(tools, runmodel.MCPToolDescription{
			Name: tool.Name, Title: title, Description: tool.Description,
			InputSchema: tool.InputSchema, OutputSchema: tool.OutputSchema, ReadOnly: tool.Annotations.ReadOnly,
		})
	}
	return tools, nil
}

func mcpSchemaObject(schema json.RawMessage) bool {
	data := bytes.TrimSpace(schema)
	return len(data) > 0 && data[0] == '{'
}

func boxLiteRunGrantCheck(observer runmodel.Observer, spec runmodel.RunSpec) func(context.Context) error {
	checker, ok := observer.(interface {
		CheckRunGrant(context.Context, runmodel.RunSpec) error
	})
	if !ok {
		return nil
	}
	return func(ctx context.Context) error { return checker.CheckRunGrant(ctx, spec) }
}

func bindBoxLiteResources(parent context.Context, model boxlite.Forward, resources *BoxLiteResources) (context.Context, boxlite.Forward, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	check := func() error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if resources.Check(ctx) != nil {
			cancel(errBoxLiteResourceRevoked)
		}
		return context.Cause(ctx)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if check() != nil {
					return
				}
			}
		}
	}()
	return ctx, func(callCtx context.Context, call boxlite.Call) (boxlite.Reply, error) {
			if err := check(); err != nil {
				return boxlite.Reply{}, err
			}
			forward := model
			if call.Route == boxlite.MCP {
				forward = resources.Forward
			}
			requestCtx, cancelRequest := context.WithCancel(callCtx)
			stopCancellation := context.AfterFunc(ctx, cancelRequest)
			defer stopCancellation()
			defer cancelRequest()
			reply, err := forward(requestCtx, call)
			if revoked := check(); revoked != nil {
				return boxlite.Reply{}, revoked
			}
			return reply, err
		}, func() {
			cancel(nil)
			<-done
		}
}
