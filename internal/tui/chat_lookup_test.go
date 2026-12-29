package tui

import (
	"context"
	"encoding/json"
	"sync"

	"teda/internal/uiprotocol"
)

type recordingLookupClient struct {
	mu      sync.Mutex
	queries []uiprotocol.SourcesListArgs
}

func (c *recordingLookupClient) Call(ctx context.Context, funcName string, args, out any) error {
	rawArgs, err := json.Marshal(args)
	if err != nil {
		return err
	}
	if funcName == uiprotocol.FuncSourcesList {
		var parsed uiprotocol.SourcesListArgs
		if err := json.Unmarshal(rawArgs, &parsed); err != nil {
			return err
		}
		c.mu.Lock()
		c.queries = append(c.queries, parsed)
		c.mu.Unlock()

		resp := uiprotocol.SourcesListOut{
			Items: []uiprotocol.SourceItem{
				{
					Resource:  parsed.Resource,
					Provider:  "codex",
					NativeID:  "sess-" + parsed.Query,
					Title:     "Session " + parsed.Query,
					Label:     parsed.Query,
					SourceRef: "ref-" + parsed.Query,
					Openable:  true,
				},
			},
		}
		rawOut, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		return json.Unmarshal(rawOut, out)
	}
	return nil
}

func (c *recordingLookupClient) snapshot() []uiprotocol.SourcesListArgs {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]uiprotocol.SourcesListArgs, len(c.queries))
	copy(out, c.queries)
	return out
}
