package l2config

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/boxlite"
	"teda/internal/runmodel"
	"teda/internal/verification"
)

func TestBoxLiteGatewayRejectsAlternateDestinationAndModel(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer fixture-only" {
			t.Errorf("unexpected host request: URI=%s", r.URL.Path)
		}
		var p struct {
			Model string `json:"model"`
			Store *bool  `json:"store"`
		}
		if json.NewDecoder(r.Body).Decode(&p) != nil || p.Model != "bound-model" || p.Store == nil || *p.Store {
			t.Errorf("unbound model request: %+v", p)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{}")
	}))
	defer server.Close()
	t.Setenv("TEDA_TEST_MODEL_KEY", "fixture-only")
	m := BoxLiteModel{Endpoint: server.URL + "/v1/responses", Model: "bound-model", KeyEnv: "TEDA_TEST_MODEL_KEY"}
	f, _, err := openBoxLiteGateway(runmodel.RunSpec{GrantEpoch: 1}, m)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"model":"wrong"}`,
		`{"model":"teda","background":true}`,
		`{"model":"teda","tools":[{"type":"mcp","server_url":"http://127.0.0.1"}]}`,
	} {
		if _, err := f(t.Context(), boxlite.Call{Route: boxlite.ModelResponses, Body: []byte(body)}); err == nil {
			t.Fatal("unauthorized payload accepted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	call := boxlite.Call{Route: boxlite.ModelResponses, Body: []byte(`{"model":"teda"}`)}
	if _, err := f(ctx, call); err == nil || calls.Load() != 0 {
		t.Fatal("revoked session reached its upstream")
	}
	if rep, err := f(t.Context(), call); err != nil || rep.Status != 200 || calls.Load() != 1 {
		t.Fatalf("authorized request was not forwarded: %+v %v", rep, err)
	}
}

func TestBoxLiteModelStreamCancelsAnInFlightResponse(t *testing.T) {
	flushed, upstreamDone := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": waiting\n\n")
		w.(http.Flusher).Flush()
		close(flushed)
		<-r.Context().Done()
		close(upstreamDone)
	}))
	defer server.Close()
	gateway, _, err := openBoxLiteModelGateway(
		BoxLiteModel{Endpoint: server.URL + "/v1/chat/completions", Model: "fixture"},
		func(route boxlite.Route) bool { return route == boxlite.ModelCompletions }, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	type result struct {
		reply boxlite.Reply
		err   error
	}
	results := make(chan result, 1)
	go func() {
		reply, err := gateway(ctx, boxlite.Call{Route: boxlite.ModelCompletions, Body: []byte(`{"model":"teda","stream":true}`)})
		results <- result{reply, err}
	}()
	select {
	case <-flushed:
	case <-ctx.Done():
		t.Fatal("the model response never started")
	}
	stop()
	select {
	case <-upstreamDone:
	case <-time.After(3 * time.Second):
		t.Fatal("the upstream request did not observe cancellation")
	}
	got := <-results
	if got.err == nil || len(got.reply.Body) != 0 {
		t.Fatal("a canceled model stream returned a response")
	}
}

type boxLiteTestObserver struct {
	events []runmodel.ProgressEvent
}

func (o *boxLiteTestObserver) Emit(e runmodel.ProgressEvent) error {
	o.events = append(o.events, e)
	return nil
}

func (o *boxLiteTestObserver) Permission(_ context.Context, _ runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	return runmodel.PermissionDecision{}, nil
}

func TestRegisteredBoxLiteExecutorFreezesActualPatch(t *testing.T) {
	for _, agent := range []string{AgentCodex, AgentMcode} {
		t.Run(agent, func(t *testing.T) {
			testRegisteredBoxLitePatch(t, agent)
		})
	}
}

func testRegisteredBoxLitePatch(t *testing.T, agent string) {
	regPath := os.Getenv("TEDA_BOXLITE_TEST_REGISTRATION")
	if regPath == "" {
		t.Skip("set TEDA_BOXLITE_TEST_REGISTRATION to a local pinned BoxLite registration")
	}
	raw, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}
	var reg boxlite.Registration
	if err := json.Unmarshal(raw, &reg); err != nil {
		t.Fatal(err)
	}
	var patchIssued atomic.Bool
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var data struct {
			Model  string          `json:"model"`
			Tools  json.RawMessage `json:"tools"`
			Stream bool            `json:"stream"`
		}
		if json.NewDecoder(r.Body).Decode(&data) != nil || data.Model != "teda-coding-fixture" {
			t.Error("model request did not use bound host route")
			w.WriteHeader(400)
			return
		}
		if agent == AgentMcode {
			writeMcodeFixtureTurn(w, data.Tools, data.Stream, &patchIssued)
			return
		}
		var item map[string]any
		if strings.Contains(string(data.Tools), "apply_patch") && patchIssued.CompareAndSwap(false, true) {
			item = map[string]any{
				"type": "custom_tool_call", "name": "apply_patch", "call_id": "teda-patch", "id": "teda-patch-item",
				"input": "*** Begin Patch\n*** Update File: inventory.txt\n@@\n-1,4,5,9\n+1,4,5,8\n*** End Patch",
			}
		} else if strings.Contains(string(data.Tools), "exec_command") && patchIssued.CompareAndSwap(false, true) {
			item = map[string]any{
				"type": "function_call", "name": "exec_command", "call_id": "teda-patch", "id": "teda-patch-item",
				"arguments": `{"cmd":"printf '1,4,5,8\n' > inventory.txt","workdir":"/teda/work"}`,
			}
		} else if strings.Contains(string(data.Tools), "shell_command") && patchIssued.CompareAndSwap(false, true) {
			item = map[string]any{
				"type": "function_call", "name": "shell_command", "call_id": "teda-patch", "id": "teda-patch-item",
				"arguments": `{"command":"printf '1,4,5,8\n' > inventory.txt","workdir":"/teda/work"}`,
			}
		} else {
			item = map[string]any{"type": "message", "role": "assistant", "id": "teda-msg",
				"content": []map[string]string{{"type": "output_text", "text": "Completed."}}}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		id := fmt.Sprintf("teda-response-%d", calls.Load())
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]string{"id": id}},
			{"type": "response.output_item.done", "item": item},
			{"type": "response.completed", "response": map[string]any{"id": id, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}},
		} {
			body, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], body)
		}
	}))
	defer model.Close()
	wire := "/v1/responses"
	if agent == AgentMcode {
		wire = "/v1/chat/completions"
	}
	box := &BoxLiteConfig{Runtime: reg, Models: map[string]BoxLiteModel{
		agent: {Endpoint: model.URL + wire, Model: "teda-coding-fixture"},
	}}
	profile, err := BoxLiteProfilePreview(box, agent)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Version: 1, Isolation: IsolationBoxLite, BoxLite: box, Profiles: []ProfileConfig{profile}, base: t.TempDir()}
	built, err := BuildWithOptions(t.Context(), cfg, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	if len(built.Profiles) != 1 || !built.Profiles[0].Available || calls.Load() != 0 {
		t.Fatalf("preflight did not establish offline readiness: %+v", built.Profiles)
	}
	source := t.TempDir()
	name := "inventory.txt"
	if err := os.WriteFile(filepath.Join(source, name), []byte("1,4,5,9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	artifactRoot := filepath.Join(t.TempDir(), "artifacts")
	if err := os.Mkdir(artifactRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	artifacts, err := verification.New(verification.Config{Root: artifactRoot})
	if err != nil {
		t.Fatal(err)
	}
	checks := t.TempDir()
	if err := os.WriteFile(filepath.Join(checks, "stock.js"), []byte(`
const stock = require("node:fs").readFileSync("/candidate/inventory.txt", "utf8");
console.log(JSON.stringify({ok: stock === "1,4,5,8\n"}));
`), 0o600); err != nil {
		t.Fatal(err)
	}
	verifier := runmodel.VerifierProfile{Ref: "stock-verifier", Image: DefaultImage,
		Argv: []string{"node", "/checks/stock.js"}, ReadRoot: checks, AllowedPaths: []string{name}}
	verifier.Digest, err = verification.ProfileDigest(verifier, DefaultImage)
	if err != nil {
		t.Fatal(err)
	}
	fixtureID := fmt.Sprintf("%x", sha256.Sum256([]byte(source)))[:16]
	spec := runmodel.RunSpec{
		Task: runmodel.TaskID("t-" + fixtureID), Run: runmodel.RunID("r-" + fixtureID),
		Attempt: 1, Command: "boxlite-cmd", GrantEpoch: 1, Baseline: "pending",
		Spec: runmodel.TaskSpec{
			Goal:         "Update inventory.txt from 1,4,5,9 to 1,4,5,8.",
			GoalMode:     runmodel.GoalHost,
			Workspace:    runmodel.WorkspaceGrant{Root: source},
			Runtime:      built.Profiles[0].Runtime,
			Verification: verifier,
		},
	}
	prepared, err := artifacts.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Spec.Workspace.Root, spec.Baseline = prepared.Workspace, prepared.Baseline
	obs := &boxLiteTestObserver{}
	out, err := built.Executor.Execute(t.Context(), spec, obs)
	if err != nil || out.Status != runmodel.StatusClaimedComplete {
		t.Fatalf("BoxLite execution did not finish: %+v (%v), provider calls=%d, events=%+v", out, err, calls.Load(), obs.events)
	}
	receipt, err := built.Executor.Stop(t.Context(), out.Identity)
	if err != nil || !receipt.Stopped {
		t.Fatalf("BoxLite stop was not confirmed: %+v (%v)", receipt, err)
	}
	candidate, err := artifacts.Freeze(t.Context(), spec)
	if err != nil || candidate.PatchDigest == "" {
		t.Fatalf("BoxLite patch not frozen: %+v (%v)", candidate, err)
	}
	if !patchIssued.Load() {
		t.Fatal("Agent did not advertise a supported editing tool")
	}
	original, _ := os.ReadFile(filepath.Join(source, name))
	edited, _ := os.ReadFile(filepath.Join(prepared.Workspace, name))
	if string(original) != "1,4,5,9\n" || string(edited) != "1,4,5,8\n" {
		t.Fatalf("unexpected original and exported inventory: %q %q, events=%+v", original, edited, obs.events)
	}
	checked, err := artifacts.Check(t.Context(), spec, candidate)
	if err != nil || checked.Verdict != runmodel.VerdictVerified || checked.VerifierDigest != verifier.Digest {
		t.Fatalf("independent verifier did not accept the frozen patch: %+v (%v)", checked, err)
	}
}

func writeMcodeFixtureTurn(w http.ResponseWriter, tools json.RawMessage, stream bool, patchIssued *atomic.Bool) {
	message := map[string]any{"role": "assistant", "content": "Completed."}
	reason := "stop"
	if strings.Contains(string(tools), `"name":"run_code"`) && patchIssued.CompareAndSwap(false, true) {
		message = map[string]any{"role": "assistant", "tool_calls": []map[string]any{{
			"index": 0, "id": "teda-write", "type": "function", "function": map[string]string{
				"name": "run_code", "arguments": `{"code":"const path = '/teda/work/inventory.txt'; await tools.read({path}); console.log(await tools.write({path,content:'1,4,5,8\\n'}))"}`,
			},
		}}}
		reason = "tool_calls"
	}
	usage := map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}
	chunk := func(key string, fragment map[string]any, finish any, object string) []byte {
		body, _ := json.Marshal(map[string]any{"id": "chatcmpl-teda-fixture", "created": 1,
			"object": object, "model": "teda-coding-fixture", "usage": usage,
			"choices": []map[string]any{{"index": 0, key: fragment, "finish_reason": finish}}})
		return body
	}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		w.Write(chunk("message", message, reason, "chat.completion"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n",
		chunk("delta", message, nil, "chat.completion.chunk"),
		chunk("delta", map[string]any{}, reason, "chat.completion.chunk"))
}
