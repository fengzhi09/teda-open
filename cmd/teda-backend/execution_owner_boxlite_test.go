//go:build !windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/boxlite"
	"teda/internal/budget"
	"teda/internal/l2config"
	"teda/internal/runmodel"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func testBoxLiteSingleCommand(t *testing.T, binary string) {
	t.Helper()
	regPath := os.Getenv("TEDA_BOXLITE_TEST_REGISTRATION")
	if regPath == "" {
		t.Skip("set TEDA_BOXLITE_TEST_REGISTRATION to a local pinned BoxLite registration")
	}
	steps := 6
	if value := os.Getenv("TEDA_BOXLITE_TEST_STEPS"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 6 || parsed > 110 {
			t.Fatal("TEDA_BOXLITE_TEST_STEPS must be from 6 to 110")
		}
		steps = parsed
	}
	docker, err := exec.LookPath("docker")
	if err != nil || exec.CommandContext(t.Context(), docker, "image", "inspect", "--format", "{{.Id}}", l2config.DefaultImage).Run() != nil {
		t.Fatal("preinstalled pinned local verifier image is unavailable")
	}
	body, e := os.ReadFile(regPath)
	if e != nil {
		t.Fatal(e)
	}
	var runtime boxlite.Registration
	if e = json.Unmarshal(body, &runtime); e != nil {
		t.Fatal(e)
	}
	var issued, confirmed, models atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	var disconnected bool
	defer func() {
		if !disconnected {
			close(release)
		}
	}()

	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string
			Tools json.RawMessage
			Input json.RawMessage
		}
		if e := json.NewDecoder(r.Body).Decode(&req); e != nil || r.URL.Path != "/v1/responses" || req.Model != "owner-lab" || !strings.Contains(string(req.Tools), "exec_command") {
			t.Error("unexpected local model call")
			w.WriteHeader(400)
			return
		}
		n := int(models.Add(1))
		if n == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				t.Error("owner canceled the in-flight request when the relay exited")
				return
			}
		}
		if n > steps+1 {
			t.Error("unexpected additional model request")
			w.WriteHeader(http.StatusConflict)
			return
		}
		if n > 1 {
			tag := fmt.Sprintf("ACK%03d", n-1)
			var content []struct {
				Type   string
				CallID string `json:"call_id"`
				Output json.RawMessage
			}
			_ = json.Unmarshal(req.Input, &content)
			valid := false
			for _, item := range content {
				if item.Type == "function_call_output" && item.CallID == fmt.Sprintf("job-%03d", n-1) && strings.Contains(string(item.Output), tag) {
					valid = true
				}
			}
			if !valid {
				t.Errorf("missing tool result at %d, count=%d, input_bytes=%d", n, len(content), len(req.Input))
				w.WriteHeader(400)
				return
			}
			confirmed.Add(1)
		}
		var item map[string]any
		if n <= steps {
			cmd := fmt.Sprintf("set -eu; test $(wc -l < inventory.txt) -eq %d; printf '%%s,%%s\\n' %d $((%d * %d)) >> inventory.txt; printf 'ACK%03d\\n'", n, n, n, n, n)
			args, _ := json.Marshal(map[string]any{"cmd": cmd, "workdir": "/teda/work"})
			item = map[string]any{"type": "function_call", "name": "exec_command", "call_id": fmt.Sprintf("job-%03d", n), "id": fmt.Sprintf("fc_job%03d", n), "arguments": string(args)}
			issued.Add(1)
		} else {
			item = map[string]any{"type": "message", "role": "assistant", "id": "final", "content": []map[string]string{{"type": "output_text", "text": "候选表已写入。"}}}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		id := fmt.Sprintf("reply-%03d", n)
		for _, e := range []map[string]any{
			{"type": "response.created", "response": map[string]string{"id": id}},
			{"type": "response.output_item.done", "item": item},
			{"type": "response.completed", "response": map[string]any{"id": id, "usage": map[string]int{"input_tokens": 100, "output_tokens": 10, "total_tokens": 110}}},
		} {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], b)
		}
	}))
	t.Cleanup(model.Close)
	fixture := newOwnerProcessFixture(t, binary, &l2config.BoxLiteConfig{Runtime: runtime, Models: map[string]l2config.BoxLiteModel{l2config.AgentCodex: {Endpoint: model.URL + "/v1/responses", Model: "owner-lab"}}})
	root := filepath.Dir(fixture.init.Base)
	// Use the preinstalled, independently isolated verifier only.
	fixture.env = append(fixture.env, "TEDA_TEST_DOCKER="+docker)
	if err := os.WriteFile(filepath.Join(root, "bin", "docker"), []byte(`#!/bin/sh
case "$1" in
 run) shift; exec "$TEDA_TEST_DOCKER" run --pull=never "$@" ;;
 pull|build) exit 125 ;;
 *) exec "$TEDA_TEST_DOCKER" "$@" ;;
esac
`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "bin", "docker"), 0700); err != nil {
		t.Fatal(err)
	}
	verifyProgram := fmt.Sprintf(`const fs=require("node:fs");
const lines=fs.readFileSync("/candidate/inventory.txt","utf8").split("\n");
const expected=["zero"];
for(let i=1;i<=%d;i++) expected.push(String(i)+","+String(i*i));
expected.push("");
const ok=lines.length===expected.length&&lines.every((r,i)=>r===expected[i]);
console.log(JSON.stringify({ok}));
`, steps)
	if err := os.WriteFile(filepath.Join(root, "checks", "check.js"), []byte(verifyProgram), 0600); err != nil {
		t.Fatal(err)
	}
	store, e := budget.Open(filepath.Join(root, "config", "teda", "budget.json"))
	if e != nil {
		t.Fatal(e)
	}
	_, e = store.Update(t.Context(), budget.Settings{Currency: "CNY", Model: "owner-lab", InputRate: 1000000, OutputRate: 1000000, OutputTokens: 50})
	if e != nil {
		t.Fatal(e)
	}
	ready, relay, done := fixture.serve(t)
	client := fixture.client(t)
	limit := 20 * time.Minute
	if steps < 12 {
		limit = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	var current uiprotocol.TaskDetailOut
	policy := &uiprotocol.TaskBudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: int64(steps/2)*110 - 1}
	args := uiprotocol.TasksSubmitArgs{CommandID: "single-instruction", Goal: fmt.Sprintf("保留 inventory.txt 第一行。对 1 到 %d 的各项依次核对已有行数并单独追加一行数字及其平方，以逗号分隔，禁止覆盖或重复。", steps), GoalMode: uiprotocol.TaskGoalHost, ProfileRef: fixture.init.Profiles[0], WorkspaceRef: fixture.init.Workspaces[0], VerifierRef: fixture.init.Verifiers[0], DeadlineSeconds: int(limit.Seconds()), ExpectedBackendInstanceID: ready.BackendInstanceID, ReadRefs: []string{}, BudgetPolicy: policy}
	if e := client.Call(ctx, uiprotocol.FuncTasksSubmit, args, &current); e != nil {
		t.Fatal(e)
	}
	taskID := current.TaskID
	originalOwner := fixture.owner(t)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first model call did not arrive")
	}
	// Save the live receipt before closing the public connection during a model call.
	var live uiprotocol.TasksEventsOut
	if err := client.Call(ctx, uiprotocol.FuncTasksEvents, uiprotocol.TasksEventsArgs{TaskID: taskID, Limit: 200}, &live); err != nil {
		t.Fatal(err)
	}
	var dispatch uiprotocol.TaskEventOut
	for _, event := range live.Events {
		if event.Dispatch != nil && event.Dispatch.ID != "" && event.Run != "" {
			dispatch = event
		}
	}
	if dispatch.Dispatch == nil || live.NextSeq == 0 {
		t.Fatal("missing live dispatch receipt")
	}
	var held uiprotocol.TaskDetailOut
	if err := client.Call(ctx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &held); err != nil {
		t.Fatal(err)
	}
	preview, err := client.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID: taskID, ExpectedWorkspaceRef: held.WorkspaceRef, ExpectedRun: dispatch.Run, ExpectedRevision: held.Revision,
		Addition: "补充说明仅用于预览。"})
	if err != nil || preview.TaskID != taskID || preview.GrantEpoch != held.GrantEpoch || preview.Revision != held.Revision {
		t.Fatalf("could not inspect bound in-flight task: %v", err)
	}
	var viewed uiprotocol.TaskDetailOut
	if err := client.Call(ctx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &viewed); err != nil {
		t.Fatal(err)
	}
	if viewed.GrantEpoch != held.GrantEpoch || viewed.Goal != held.Goal || viewed.Revision != held.Revision ||
		!reflect.DeepEqual(viewed.Steer, held.Steer) || models.Load() != 1 {
		t.Fatal("read-only preview mutated the approved task or renewed its dispatch")
	}
	if err := relay.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-done
	close(release)
	disconnected = true
	// Reaching a second request proves that the first sandbox action ended while no UI relay existed.
	for models.Load() < 2 {
		select {
		case <-ctx.Done():
			t.Fatal("execution made no progress while the relay was gone")
		case <-time.After(50 * time.Millisecond):
		}
	}
	reconnected, relay, done := fixture.serve(t)
	if reconnected != ready || fixture.owner(t) != originalOwner {
		t.Fatal("public reconnection changed the execution owner")
	}
	client = fixture.client(t)
	approved := 0
	var atWait int32
	var extendedAlert string
	for {
		current = uiprotocol.TaskDetailOut{}
		if e := client.Call(ctx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &current); e != nil {
			t.Fatal(e)
		}
		if current.Budget != nil && current.Budget.PendingAlert != nil && current.Budget.PendingAlert.Blocking {
			a := current.Budget.PendingAlert
			before := models.Load()
			atWait = before
			time.Sleep(1200 * time.Millisecond)
			if before != models.Load() || approved > 0 {
				t.Fatal("budget was not enforced")
			}
			// Recover via a new relay during the wait. The execution owner and task must be unchanged.
			if e := relay.Process.Kill(); e != nil {
				t.Fatal(e)
			}
			<-done
			ready2, _, _ := fixture.serve(t)
			if fixture.owner(t) != originalOwner || ready != ready2 {
				t.Fatal("new execution instead of recovery")
			}
			client = fixture.client(t)
			current = uiprotocol.TaskDetailOut{}
			if e := client.Call(ctx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &current); e != nil {
				t.Fatal(e)
			}
			if current.Budget == nil || current.Budget.PendingAlert == nil {
				t.Fatal("reconnected task lost its pending budget decision")
			}
			recovered := current.Budget.PendingAlert
			if recovered.ID != a.ID || recovered.Run != a.Run || recovered.GrantEpoch != a.GrantEpoch ||
				recovered.PolicyRevision != a.PolicyRevision || !recovered.Blocking || recovered.Status != a.Status ||
				before != models.Load() || current.GrantEpoch != dispatch.Epoch || current.Attempts != 1 {
				t.Fatalf("reconnected budget decision or execution binding changed: model_requests=%d/%d epoch=%d/%d attempts=%d",
					before, models.Load(), current.GrantEpoch, dispatch.Epoch, current.Attempts)
			}
			approval := uiprotocol.TaskBudgetResolveArgs{
				CommandID: "allow-more", TaskID: taskID, ExpectedRevision: current.Revision, ExpectedBackendInstanceID: ready.BackendInstanceID,
				AlertID: a.ID, Run: a.Run, GrantEpoch: a.GrantEpoch, PolicyRevision: a.PolicyRevision,
				Action: uiprotocol.TaskBudgetActionExtend, Policy: &uiprotocol.TaskBudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 50000},
			}
			wrong := approval
			wrong.ExpectedBackendInstanceID += "-foreign"
			_, err := client.TaskBudgetResolve(ctx, wrong)
			var rejected *uiclient.Error
			if !errors.As(err, &rejected) || rejected.Code != uiprotocol.CodeBackendChanged || models.Load() != before {
				t.Fatalf("foreign owner could resume execution: %v", err)
			}
			if _, err := client.TaskBudgetResolve(ctx, approval); err != nil {
				t.Fatal(err)
			}
			approved++
			extendedAlert = a.ID
			t.Logf("budget paused at model request %d; original owner received one extension", before)
		}
		if current.Stage == "succeeded" || current.Stage == "failed" || current.Stage == "verification_failed" || current.Stage == "completed" || current.Stage == "canceled" || current.Stage == "interrupted" || current.Stage == "reconciling" || current.Stage == "pending_review" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("unexpected wait stage=%s requests=%d pending=%d", current.Stage, models.Load(), len(current.Pending))
		case <-time.After(100 * time.Millisecond):
		}
	}
	receiptIDs := make(map[string]bool)
	receipts := make([]uiprotocol.TaskToolReceiptOut, 0, steps)
	after := uint64(0)
	var sawDispatchCompletion, sawPostReconnect bool
	var session string
	for {
		var events uiprotocol.TasksEventsOut
		if err := client.Call(ctx, uiprotocol.FuncTasksEvents, uiprotocol.TasksEventsArgs{TaskID: taskID, AfterSeq: after, Limit: 70}, &events); err != nil {
			t.Fatal(err)
		}
		lastSeq := after
		for _, event := range events.Events {
			if event.Seq <= lastSeq {
				t.Fatal("event cursor returned out-of-order or duplicate events")
			}
			lastSeq = event.Seq
			if event.Tool == nil && event.Dispatch == nil {
				continue
			}
			if event.Run != dispatch.Run || event.Epoch != dispatch.Epoch {
				t.Fatal("observed an execution receipt under a different run or grant")
			}
			if event.Dispatch != nil {
				if event.Dispatch.ID != dispatch.Dispatch.ID {
					t.Fatal("observed a second dispatch")
				}
				if event.Dispatch.Status == "reported" {
					sawDispatchCompletion = true
				}
			}
			if event.Tool == nil || event.Tool.Status != "completed" {
				continue
			}
			receipt := *event.Tool
			if receipt.Call == "" || receipt.Dispatch != dispatch.Dispatch.ID || receipt.Session == "" {
				t.Fatal("unbound completion receipt")
			}
			if session == "" {
				session = receipt.Session
			}
			if receiptIDs[receipt.Call] || session != receipt.Session {
				t.Fatal("duplicate receipt or different sandbox session")
			}
			receiptIDs[receipt.Call] = true
			receipts = append(receipts, receipt)
			sawPostReconnect = sawPostReconnect || event.Seq > live.NextSeq
		}
		if !events.HasMore {
			break
		}
		if events.NextSeq != lastSeq || events.NextSeq <= after {
			t.Fatal("event cursor failed to advance")
		}
		after = events.NextSeq
	}
	if !sawDispatchCompletion || !sawPostReconnect || len(receipts) != steps {
		t.Fatalf("expected one reported dispatch and %d unique completion receipts; got %d", steps, len(receipts))
	}
	var replay uiprotocol.TaskDetailOut
	if err := client.Call(ctx, uiprotocol.FuncTasksSubmit, args, &replay); err != nil {
		t.Fatal(err)
	}
	if replay.TaskID != taskID || replay.Attempts != 1 || len(replay.Runs) != 1 || replay.Runs[0].Run != dispatch.Run || replay.GrantEpoch != dispatch.Epoch {
		t.Fatal("same command did not return the original task, run and grant")
	}
	original, err := os.ReadFile(filepath.Join(root, "project", "inventory.txt"))
	if err != nil || string(original) != "zero\n" {
		t.Fatal("original workspace changed")
	}
	var expected strings.Builder
	expected.WriteString("zero\n")
	for i := 1; i <= steps; i++ {
		fmt.Fprintf(&expected, "%d,%d\n", i, i*i)
	}
	frozen, err := os.ReadFile(filepath.Join(fixture.init.Base, "artifacts", "tasks", taskID, dispatch.Run, "candidate", "inventory.txt"))
	if err != nil || string(frozen) != expected.String() {
		t.Fatalf("frozen candidate did not contain exactly the independently specified rows: %v", err)
	}
	if current.Stage != "succeeded" || current.Verification == nil || current.Verification.ReportRef == "" ||
		current.Verification.Verdict != string(runmodel.VerdictVerified) ||
		int(confirmed.Load()) != steps || int(models.Load()) != steps+1 || int(issued.Load()) != steps ||
		approved != 1 || int(atWait) != steps/2 || current.Attempts != 1 {
		t.Fatalf("step, frozen artifact or budget evidence missing: stage=%s requests=%d issued=%d confirmed=%d extensions=%d at_alert=%d",
			current.Stage, models.Load(), issued.Load(), confirmed.Load(), approved, atWait)
	}
	if current.Budget == nil || current.Budget.PendingAlert != nil {
		t.Fatal("extended budget still pending after completion")
	}
	extensionReceipts := 0
	for _, alert := range current.Budget.AlertHistory {
		if alert.ID == extendedAlert && alert.Run == dispatch.Run && alert.GrantEpoch == dispatch.Epoch && alert.ResolvedAction == uiprotocol.TaskBudgetActionExtend {
			extensionReceipts++
		}
	}
	if extensionReceipts != 1 {
		t.Fatalf("expected one persistent receipt for the budget extension, got %d", extensionReceipts)
	}
	if current.Usage == nil || current.Usage.Status != "known" || len(current.Usage.ByCurrency) != 1 {
		t.Fatal("single known usage record missing")
	}
	total := current.Usage.ByCurrency[0]
	if total.Attempts != 1 || total.KnownAttempts != 1 || !total.Complete || total.Currency != "CNY" ||
		total.KnownMicros == nil || *total.KnownMicros != int64(steps+1)*110 ||
		total.InputTokens == nil || *total.InputTokens != int64(steps+1)*100 ||
		total.OutputTokens == nil || *total.OutputTokens != int64(steps+1)*10 {
		t.Fatalf("usage mismatch: %+v", total)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(frozen))
	if path := os.Getenv("TEDA_BOXLITE_TEST_EVIDENCE"); path != "" {
		// Only carry opaque IDs, known synthetic aggregate counters and the candidate digest.
		evidence := map[string]any{
			"command": args.CommandID, "submitted": 1, "task": taskID, "run": dispatch.Run, "grant_epoch": dispatch.Epoch,
			"steps": steps, "model_requests": models.Load(), "attempts": current.Attempts,
			"issued": issued.Load(), "confirmed": confirmed.Load(), "reported_receipts": receipts,
			"budget_extensions": extensionReceipts, "at_alert": atWait, "status": current.Stage,
			"verified_frozen_copies": 1, "result_sha256": digest, "totals": current.Usage.ByCurrency,
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			t.Fatalf("create synthetic evidence file: %v", err)
		}
		encoder := json.NewEncoder(file)
		encoder.SetIndent("", "  ")
		err = errors.Join(encoder.Encode(evidence), file.Close())
		if err != nil {
			t.Fatalf("write synthetic evidence file: %v", err)
		}
	}
	t.Logf("steps=%d model_requests=%d completed_receipts=%d attempts=1 extensions=1 at_alert=%d frozen_sha256=%s",
		steps, models.Load(), len(receipts), atWait, digest)
}
