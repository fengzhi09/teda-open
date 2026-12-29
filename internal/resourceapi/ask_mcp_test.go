package resourceapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/resource"
)

func TestMCPAskInitiation(t *testing.T) {
	const (
		question = "question-private-marker"
		option   = "option-private-marker"
		command  = "command-private-marker"
		targetA  = "primary-target-marker"
		targetB  = "secondary-target-marker"
		unknown  = "unknown-target-marker"
		forged   = "forged-subject-marker"
	)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mu sync.Mutex
	var events []AskInitiation
	var steps []string
	step := func(name string) {
		mu.Lock()
		defer mu.Unlock()
		steps = append(steps, name)
	}
	cfg, auth, token := askTestConfig(t)
	otherToken := genToken(t)
	if err := auth.RegisterToken(otherToken, Binding{
		SubjectID: "bound-agent", GoalID: "bound-goal",
		Caller: resource.Caller{Role: resource.RoleReader, WorkspaceID: "other-workspace"},
	}); err != nil {
		t.Fatal(err)
	}
	cfg.AskObserver = func(event AskInitiation) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
		steps = append(steps, "observe")
	}
	cfg.ResolveAskRoute = func(ctx context.Context, b Binding, layer, to string) (AskDispatch, error) {
		step("authorize")
		if b.SubjectID != "bound-agent" || b.Caller.WorkspaceID != "bound-workspace" || b.GoalID != "bound-goal" || to == unknown {
			return nil, errors.New("private route details: " + to)
		}
		return func(ctx context.Context, in AskUserInput) (*AskUserOutput, error) {
			step("dispatch")
			if in.CommandID == command || in.CommandID == "" || in.Question != question || !slices.Equal(in.Options, []string{option}) {
				t.Errorf("unexpected dispatch input: %+v", in)
			}
			if layer == "L4" {
				deadline, cancel := context.WithTimeout(ctx, time.Millisecond)
				defer cancel()
				<-deadline.Done()
				return nil, deadline.Err()
			}
			return &AskUserOutput{Status: "pending", Notice: layer}, nil
		}, nil
	}
	d := newAskTestDispatcher(t, cfg)
	handler, err := d.StreamableHandler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client := connectStreamableClient(t, ctx, srv.URL, token, false)
	other := connectStreamableClient(t, ctx, srv.URL, otherToken, false)
	call := func(client *mcp.ClientSession, name string, args any, wantCode string, wantSteps ...string) *mcp.CallToolResult {
		t.Helper()
		res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if wantCode != "" {
			if p := extractToolProblem(t, res); p.Code != wantCode || strings.Contains(p.Detail, unknown) || strings.Contains(p.Detail, targetA) {
				t.Fatalf("unexpected tool problem: %+v", p)
			}
		} else if res.IsError {
			t.Fatalf("unexpected tool error: %+v", res)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(steps, wantSteps) {
			t.Fatalf("steps = %v, want %v", steps, wantSteps)
		}
		steps = nil
		return res
	}
	q := AskUserInput{Question: question, Options: []string{option}, CommandID: command}
	request := CrossLayerAskInput{To: targetA, QAndOpts: q}
	for _, tool := range []string{ToolAskL2, ToolAskL3, ToolAskL3} {
		res := call(client, tool, request, "", "observe", "authorize", "dispatch")
		if out := decodeToolText[AskUserOutput](t, res); out.Status != "pending" || strings.ToLower(out.Notice) != strings.TrimPrefix(tool, "ask_") {
			t.Fatalf("unexpected routing receipt: %+v", out)
		}
	}
	request.To = targetB
	call(client, ToolAskL3, request, "", "observe", "authorize", "dispatch")
	request.To = targetA
	call(client, ToolAskL4, request, "DependencyUnavailable", "observe", "authorize", "dispatch")
	call(other, ToolAskL3, request, "AccessDenied", "observe", "authorize")
	request.From = forged
	call(client, ToolAskL3, request, "AccessDenied", "observe")
	request.From, request.To = "", unknown
	call(client, ToolAskL3, request, "AccessDenied", "observe", "authorize")
	call(client, ToolAskUser, q, "", "observe")
	call(client, ToolAskUser, AskUserInput{Question: "请输入密码"}, "AccessDenied", "observe")
	call(client, ToolAskUser, AskUserInput{Question: "请输入密码"}, "AccessDenied", "observe")

	_, _ = client.CallTool(ctx, &mcp.CallToolParams{Name: ToolAskL3, Arguments: map[string]any{"to": 42}})
	auth.RevokeToken(token)
	if res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: ToolAskL3, Arguments: request}); err == nil && !res.IsError {
		t.Fatalf("revoked caller reached tool: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 11 || len(steps) != 0 {
		t.Fatalf("invocations = %d, steps after invalid calls = %v", len(events), steps)
	}
	firstL3 := events[1]
	if firstL3.CommandID != events[2].CommandID || firstL3.TargetRef != events[2].TargetRef {
		t.Fatal("retry changed correlation IDs")
	}
	if events[9].CommandID == events[10].CommandID {
		t.Fatal("unkeyed invocations reused a command ID")
	}
	for _, index := range []int{0, 3, 4, 5, 7} {
		if e := events[index]; e.CommandID == firstL3.CommandID || e.TargetRef == firstL3.TargetRef {
			t.Fatalf("different scope or target shared correlation IDs: %+v", e)
		}
	}
	if events[5].WorkspaceID != "other-workspace" || events[6].WorkspaceID != "bound-workspace" {
		t.Fatalf("wrong workspaces: %+v", events)
	}
	for _, e := range events {
		if e.From != "bound-agent" || e.CommandID == "" || e.TargetRef == "" || e.OccurredAt.IsZero() {
			t.Fatalf("invalid initiation: %+v", e)
		}
	}
	encoded, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{question, option, command, targetA, targetB, unknown, forged, token, otherToken} {
		if strings.Contains(string(encoded), raw) {
			t.Fatalf("raw caller input or credentials reached observer: %s", encoded)
		}
	}
}

func TestMCPAskToolRegistration(t *testing.T) {
	cfg, _, token := askTestConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	observe := func(AskInitiation) {}
	resolve := func(context.Context, Binding, string, string) (AskDispatch, error) { return nil, nil }
	for _, tc := range []struct {
		name     string
		observer func(AskInitiation)
		resolver AskRouteResolver
		native   bool
		want     []string
	}{
		{name: "default"},
		{name: "observer only", observer: observe},
		{name: "resolver only", resolver: resolve},
		{name: "opted in", observer: observe, resolver: resolve, want: []string{ToolAskL2, ToolAskL3, ToolAskL4}},
		{name: "native read-only", observer: observe, resolver: resolve, native: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := cfg
			local.AskObserver, local.ResolveAskRoute = tc.observer, tc.resolver
			d := newAskTestDispatcher(t, local)
			handler, err := d.StreamableHandler()
			wantCount := 12 + len(tc.want)
			if tc.native {
				handler, err = d.NativeResourceHandler(ToolSearch, ToolAskL2, ToolAskL3, ToolAskL4)
				wantCount = 1
			}
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			session := connectStreamableClient(t, ctx, srv.URL, token, false)
			listed, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			var asks []string
			for _, tool := range listed.Tools {
				if strings.HasPrefix(tool.Name, "ask_") {
					asks = append(asks, tool.Name)
				}
			}
			if len(listed.Tools) != wantCount || !slices.Equal(asks, tc.want) {
				t.Fatalf("listed %d tools with asks %v, want %d tools with asks %v", len(listed.Tools), asks, wantCount, tc.want)
			}
		})
	}
}

func askTestConfig(t *testing.T) (Config, *StaticAuthorizer, string) {
	t.Helper()
	svc, err := resource.Open(resource.Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	auth, token := NewStaticAuthorizer(), genToken(t)
	if err := auth.RegisterToken(token, Binding{
		SubjectID: "bound-agent", GoalID: "bound-goal",
		Caller: resource.Caller{Role: resource.RoleReader, WorkspaceID: "bound-workspace"},
	}); err != nil {
		t.Fatal(err)
	}
	return Config{Resources: svc, Authorizer: auth}, auth, token
}

func newAskTestDispatcher(t *testing.T, cfg Config) *Dispatcher {
	t.Helper()
	d, err := NewDispatcher(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
