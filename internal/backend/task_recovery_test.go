package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/execution"
	"teda/internal/goalbook"
	"teda/internal/knowledge"
	"teda/internal/recall"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	recoveryPeerRun      = "TEDA_TEST_FRESH_RECOVERY_PEER"
	recoveryKnowledge    = "库存知识策略 KNOWLEDGE-ONLY-CASE"
	recoveryExperience   = "库存验证经验 EXPERIENCE-ONLY-CASE"
	recoveryForeign      = "库存跨目标材料 FOREIGN-ONLY-CASE"
	recoveryOriginalPlan = "ORIGINAL-SESSION-PLAN-ONLY"
)

// This separate process has no session store. A run gets exactly one session/new
// and one prompt, which the peer records before it returns an ACP response.
func TestFreshRecoveryACPPeer(t *testing.T) {
	run := os.Getenv(recoveryPeerRun)
	if run == "" {
		return
	}
	dir := os.Getenv("TEDA_TEST_FRESH_RECOVERY_CAPTURE")
	session := "fresh-" + run
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(make([]byte, 4096), 512<<10)
	write := json.NewEncoder(os.Stdout).Encode
	opened := false
	for scan.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Session string `json:"sessionId"`
				Prompt  []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			} `json:"params"`
		}
		if err := json.Unmarshal(scan.Bytes(), &req); err != nil {
			t.Fatal(err)
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]bool{"loadSession": false},
			}
		case "session/new":
			if opened {
				t.Fatal("unexpected second session/new")
			}
			opened = true
			result = map[string]any{
				"sessionId": session,
				"configOptions": []any{map[string]any{
					"id": "model", "name": "Model", "type": "select", "category": "model",
					"currentValue": "synthetic-model",
					"options":      []map[string]string{{"value": "synthetic-model", "name": "Synthetic"}},
				}},
			}
		case "session/set_config_option":
			result = map[string]any{"configOptions": []any{}}
		case "session/prompt":
			if !opened || req.Params.Session != session || len(req.Params.Prompt) != 1 {
				t.Fatalf("prompt outside the new session: %+v", req)
			}
			file, err := os.OpenFile(filepath.Join(dir, run+".prompt"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			prompt := req.Params.Prompt[0].Text
			if _, err := file.WriteString(prompt); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			summary := recoveryOriginalPlan
			if strings.Contains(prompt, recoveryExperience) {
				summary = "verified experience selected a boundary test"
			}
			plan := map[string]any{"prompt_version": "coding.plan@1", "summary": summary, "target_files": []string{"main.go"},
				"steps": []map[string]any{{"id": "s1", "summary": "check bounds", "target_files": []string{"main.go"}, "verification": "go test ./..."}}}
			body, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			if err := write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
				"sessionId": session, "update": map[string]any{
					"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": string(body)},
				},
			}}); err != nil {
				t.Fatal(err)
			}
			result = map[string]string{"stopReason": "end_turn"}
		default:
			t.Fatalf("unexpected native method %s", req.Method)
		}
		if err := write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			t.Fatal(err)
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func startFreshRecoveryBackend(t *testing.T, env *codingTaskEnv, fixtureBinary string) *codingTaskBackend {
	t.Helper()
	exec, err := execution.New(execution.Config{DockerBinary: fixtureBinary, HandshakeTimeout: 2 * time.Second, StopTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir: env.rtDir, Executor: exec, Preparer: env.verify, Verifier: env.verify,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg
	tasks := *cfg.Tasks
	tasks.Runtime, tasks.CheckpointPause = rt, true
	cfg.Tasks = &tasks
	svc, err := New(cfg)
	if err != nil {
		rt.Close(context.Background())
		t.Fatal(err)
	}
	ts := httptest.NewServer(svc.Handler(HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: cfg.Token, InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	b := &codingTaskBackend{svc: svc, cli: cli, rt: rt, ts: ts}
	t.Cleanup(b.stop)
	return b
}

func testRecoveryCatalog(taskID, goalID, purpose string) knowledge.Catalog {
	c := knowledge.SyntheticCatalog()
	const subject = "subject_demo"
	scope := map[string]string{"goal_id": goalID}
	copyEntry := func(kind, name, text string) knowledge.Entry {
		e := c.Entries[0]
		e.EvidenceRef, e.ContextItemID = name+"@2:span_1", name
		e.Text, e.SourceText = text, text
		e.Title, e.ResourceKind = text, kind
		e.Source.ContentDigest, e.Source.SpanDigest = knowledge.Digest([]byte(text)), knowledge.Digest([]byte(text))
		e.Validation.ProfessionalCorrectness = "pass"
		e.ObjectScope, e.Tags = scope, map[string][]string{"intent": {"modify_code"}}
		e.AllowedSubjects, e.AllowedRecipients = []string{subject}, []string{"recipient_local_agent"}
		e.OriginTaskID = taskID
		return e
	}
	c.Entries = []knowledge.Entry{
		copyEntry("knowledge", "ev_recovery_known", recoveryKnowledge),
		copyEntry("experience", "ev_recovery_exp", recoveryExperience),
		copyEntry("experience", "ev_recovery_foreign", recoveryForeign),
	}
	c.Entries[2].OriginTaskID = "different-task"
	c.TaskBindings = []knowledge.TaskBinding{{
		TaskID: taskID, RequirementID: goalID, BindingRevision: 1, ObjectScope: scope, AllowedPurposes: []string{purpose},
		VisibleEvidenceRefs: []string{c.Entries[0].EvidenceRef, c.Entries[1].EvidenceRef, c.Entries[2].EvidenceRef},
	}}
	c.Authorizations = c.Authorizations[:1]
	c.Authorizations[0].TaskIDs, c.Authorizations[0].Purposes = []string{taskID}, []string{purpose}
	return c
}

func TestCodingFreshSessionRecoveryUsesCurrentAuthorizedContext(t *testing.T) {
	testCodingFreshSessionRecovery(t, nil)
}

type releasedRecoveryContext struct {
	goal    goalbook.Goal
	release func(t *testing.T, backend *codingTaskBackend, catalog string, target string) string
}

func testCodingFreshSessionRecovery(t *testing.T, publish func(*testing.T, *codingTaskEnv) releasedRecoveryContext) {
	env := newCodingTaskEnv(t, nil)
	var released releasedRecoveryContext
	if publish != nil {
		released = publish(t, env)
	}
	env.cfg.Tasks.Profiles[0].Runtime.Image = "demo@sha256:" + strings.Repeat("a", 64)
	fixture := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(fixture, "docker-fixture")
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
	container) echo 'No such container' >&2; exit 1 ;;
	run) export %s="$5" TEDA_TEST_FRESH_RECOVERY_CAPTURE=%q; exec %q -test.run '^TestFreshRecoveryACPPeer$' ;;
	*) exit 64 ;;
esac
`, recoveryPeerRun, fixture, exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	start := func() *codingTaskBackend { return startFreshRecoveryBackend(t, env, wrapper) }
	b := start()
	g := released.goal
	if g.ID == "" {
		st, initial := createCodingBoardGoal(t, b.svc, "会话重建", "修复库存边界")
		g = confirmRecoveryIntent(t, st, initial, "modify_code")
	}
	id := submitBoundCoding(t, b.cli, b.svc, g, "recovery-start")
	waitPlan := func(b *codingTaskBackend, previous string) uiprotocol.TaskDetailOut {
		return waitCodingTaskState(t, b.cli, id, func(d uiprotocol.TaskDetailOut) bool {
			return d.Failure != nil || len(d.Pending) == 1 && d.Pending[0].Run != previous
		})
	}
	pause := func(b *codingTaskBackend, d uiprotocol.TaskDetailOut, command string) uiprotocol.TaskDetailOut {
		t.Helper()
		if d.Failure != nil || len(d.Pending) != 1 {
			t.Fatalf("planning did not reach approval: %+v, sop %+v", d.Failure, d.CodingSOP)
		}
		callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksPause, uiprotocol.TasksPauseArgs{
			ExpectedBackendInstanceID: b.svc.InstanceID(), CommandID: command, TaskID: id, ExpectedRevision: d.Revision,
		})
		paused := waitCodingTaskState(t, b.cli, id, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == "paused" })
		if paused.Checkpoint == nil {
			t.Fatal("missing checkpoint")
		}
		return paused
	}
	prompt := func(run string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(fixture, taskruntime.ContainerPrefix+run+".prompt"))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	recoveryMethods := func(run string) (how, measure string) {
		t.Helper()
		text := strings.TrimSpace(prompt(run))
		payload := text[strings.LastIndexByte(text, '\n')+1:]
		// Other facts include nested values, so isolate the two method facts before strict decoding.
		var raw struct {
			Context struct {
				Facts []json.RawMessage `json:"context_facts"`
			} `json:"fresh_session_context"`
		}
		if err := json.Unmarshal([]byte(payload), &raw); err != nil {
			t.Fatalf("decode recovery facts: %v", err)
		}
		for _, item := range raw.Context.Facts {
			var identity struct{ Facet recall.W5H }
			if err := json.Unmarshal(item, &identity); err != nil {
				t.Fatal(err)
			}
			if identity.Facet != recall.W5HHow && identity.Facet != recall.W5HHowToMeasure {
				continue
			}
			var fact struct {
				Status string
				Values map[string]string
			}
			if err := json.Unmarshal(item, &fact); err != nil {
				t.Fatal(err)
			}
			if fact.Status != "selected" {
				t.Fatalf("method fact unavailable: %s", item)
			}
			packed, err := json.Marshal(fact.Values)
			if err != nil {
				t.Fatal(err)
			}
			if identity.Facet == recall.W5HHow {
				if fact.Values["execution_guide_ref"] == "" || fact.Values["verifier_ref"] != "" || fact.Values["verification_mode"] != "" {
					t.Fatalf("How must contain only execution references: %s", item)
				}
				how = string(packed)
			} else {
				if fact.Values["verifier_ref"] != "v-coding" || fact.Values["verification_mode"] != "structured_result" || fact.Values["execution_guide_ref"] != "" {
					t.Fatalf("How to Measure must use the bound verifier: %s", item)
				}
				measure = string(packed)
			}
		}
		if how == "" || measure == "" {
			t.Fatalf("method facts missing for %s", run)
		}
		return how, measure
	}
	original := waitPlan(b, "")
	first := pause(b, original, "recovery-pause-1")
	firstRun := first.Checkpoint.Run
	if p := prompt(firstRun); strings.Contains(p, "fresh_session_context") {
		t.Fatal("initial prompt claimed to be a recovery")
	}

	const purpose = "coding_recovery:p-coding"
	catalog := testRecoveryCatalog(id, g.ID, purpose)
	if released.release != nil {
		catalog.TaskBindings[0].VisibleEvidenceRefs = []string{catalog.Entries[0].EvidenceRef, catalog.Entries[2].EvidenceRef}
	}
	knowledgeFixture := startKnowledge(t, catalog)
	expRef := catalog.Entries[1].EvidenceRef
	if released.release != nil {
		expRef = released.release(t, b, knowledgeFixture.path, id)
	}
	configureKnowledge(t, knowledgeFixture.server.URL, knowledgeFixture.token, id, purpose)
	b.stop()
	b = start()
	ctx := context.Background()
	const addition = "按偶数金额规则复核"
	pv, err := b.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID: id, Addition: addition, ApplyMode: uiprotocol.TaskSteerApplyReplanDispatch,
	})
	if err != nil || !pv.CanApply {
		t.Fatalf("preview replan: %+v, %v", pv, err)
	}
	args := uiprotocol.TasksSteerConfirmArgs{
		CommandID: "recovery-replan", TaskID: id, ExpectedRevision: pv.Revision, ExpectedWorkspaceID: pv.WorkspaceID,
		ExpectedWorkspaceRef: pv.WorkspaceRef, ExpectedGoalID: pv.GoalID, ExpectedRun: pv.ActiveRun,
		ExpectedConfigRevision: pv.ConfigRevision, PreviewDigest: pv.PreviewDigest, Addition: addition,
		ApplyMode: uiprotocol.TaskSteerApplyReplanDispatch,
	}
	if _, err := b.cli.TasksSteerConfirm(ctx, args); err != nil {
		t.Fatal(err)
	}
	positive := waitPlan(b, firstRun)
	if positive.Failure != nil || len(positive.Pending) != 1 {
		t.Fatalf("recovery plan failed: %+v, sop %+v", positive.Failure, positive.CodingSOP)
	}
	secondRun := positive.Pending[0].Run
	for _, line := range []string{addition, "modify_code", recoveryKnowledge, recoveryExperience, first.Checkpoint.ID,
		"reported_prior_delegation_do_not_replay", `"kind":"measurement_step","ref":"step:teda/coding/dag-verify","revision":"tax-v2"`, `"context_facts"`, `"facet":"who"`, `"facet":"what"`, `"facet":"why"`,
		`"facet":"when"`, `"facet":"where"`, `"facet":"how"`, `"facet":"how_much"`, `"facet":"how_to_measure"`, `"profile_ref":"p-coding"`,
		`"workspace_ref":"ws-main"`, `"verifier_ref":"v-coding"`} {
		if !strings.Contains(prompt(secondRun), line) {
			t.Fatalf("missing actual recovery input %q, audit %+v", line, positive.RecoveryContext)
		}
	}
	for _, forbidden := range []string{recoveryForeign, recoveryOriginalPlan, "fresh-" + taskruntime.ContainerPrefix + firstRun} {
		if strings.Contains(prompt(secondRun), forbidden) {
			t.Fatalf("new session received prior or unauthorized input %q", forbidden)
		}
	}
	audit := positive.RecoveryContext
	if audit == nil || audit.Status != "used" || audit.SourceRun != firstRun || audit.Run != secondRun ||
		audit.GoalID != g.ID || audit.GrantEpoch != positive.GrantEpoch ||
		!slices.ContainsFunc(audit.Entries, func(e uiprotocol.TaskRecoveryEntryOut) bool {
			return e.Kind == "intervention" && e.Status == "selected"
		}) {
		t.Fatalf("invalid recovery provenance: %+v", audit)
	}
	raw, _ := json.Marshal(positive)
	if strings.Contains(string(raw), recoveryKnowledge) || strings.Contains(string(raw), recoveryExperience) ||
		strings.Contains(string(raw), recoveryForeign) {
		t.Fatal("private body leaked to task details")
	}
	replayed, err := b.cli.TasksSteerConfirm(ctx, args)
	if err != nil || replayed.Steer == nil || replayed.Steer.LastApplied == nil || replayed.Steer.LastApplied.AppliedRun != secondRun {
		t.Fatalf("replay changed the dispatched run: %+v, %v", replayed, err)
	}

	secondHow, secondMeasure := recoveryMethods(secondRun)
	second := pause(b, positive, "recovery-pause-2")
	if released.release != nil {
		if err := knowledge.RevokeExperience(ctx, knowledgeFixture.path, expRef); err != nil {
			t.Fatal(err)
		}
	} else {
		catalog.AuthorizationRevision++
		catalog.TaskBindings[0].BindingRevision++
		catalog.TaskBindings[0].VisibleEvidenceRefs = []string{catalog.Entries[0].EvidenceRef, catalog.Entries[2].EvidenceRef}
		knowledgeFixture.writeCatalog(t, catalog)
	}
	resume := uiprotocol.TasksResumeArgs{
		ExpectedBackendInstanceID: b.svc.InstanceID(), CommandID: "recovery-resume", TaskID: id, ExpectedRevision: second.Revision,
	}
	callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksResume, resume)
	negative := waitPlan(b, secondRun)
	if negative.Failure != nil || len(negative.Pending) != 1 {
		t.Fatalf("resume plan failed: %+v, sop %+v", negative.Failure, negative.CodingSOP)
	}
	thirdRun := negative.Pending[0].Run
	newPrompt := prompt(thirdRun)
	thirdHow, thirdMeasure := recoveryMethods(thirdRun)
	if secondHow != thirdHow || secondMeasure != thirdMeasure {
		t.Fatalf("plan-only changes lost the original authorized methods: before=%s/%s after=%s/%s", secondHow, secondMeasure, thirdHow, thirdMeasure)
	}
	planTrace := func(d uiprotocol.TaskDetailOut) string {
		t.Helper()
		if d.CodingSOP != nil {
			for _, node := range d.CodingSOP.Nodes {
				if node.ID == "plan" && node.Status == "passed" {
					return node.Summary
				}
			}
		}
		t.Fatalf("recorded plan node missing for %s", d.TaskID)
		return ""
	}
	if planTrace(positive) == planTrace(negative) {
		t.Fatal("changing authorized evidence must exercise two different execution plans")
	}
	for _, allowed := range []string{recoveryKnowledge, addition, second.Checkpoint.ID, "restored_worktree"} {
		if !strings.Contains(newPrompt, allowed) {
			t.Fatalf("missing still-authorized evidence %q", allowed)
		}
	}
	for _, forbidden := range []string{recoveryExperience, recoveryForeign, "fresh-" + taskruntime.ContainerPrefix + secondRun} {
		if strings.Contains(newPrompt, forbidden) {
			t.Fatalf("recovered revoked context %q", forbidden)
		}
	}
	if negative.RecoveryContext == nil || negative.RecoveryContext.Status != "used" ||
		!slices.ContainsFunc(negative.RecoveryContext.Entries, func(e uiprotocol.TaskRecoveryEntryOut) bool { return e.Kind == "experience" && e.Status == "missing" }) {
		t.Fatalf("missing explicit experience gap: %+v", negative.RecoveryContext)
	}
	callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksResume, resume)
	third := pause(b, negative, "recovery-pause-3")
	b.stop()
	env.cfg.Tasks.Verifiers[0].Profile.Digest = "replacement-verifier-different-digest"
	b = start()
	var unused uiprotocol.TaskDetailOut
	err = b.cli.Call(ctx, uiprotocol.FuncTasksResume, uiprotocol.TasksResumeArgs{
		ExpectedBackendInstanceID: b.svc.InstanceID(), CommandID: "recovery-resume-without-verifier", TaskID: id, ExpectedRevision: third.Revision,
	}, &unused)
	var rejected *uiclient.Error
	if !errors.As(err, &rejected) || rejected.Code != uiprotocol.CodeRegistrationChanged {
		t.Fatalf("changed independent verifier must block resume before a new prompt: %v", err)
	}
	prompts, err := filepath.Glob(filepath.Join(fixture, "*.prompt"))
	if err != nil || len(prompts) != 3 {
		t.Fatalf("peer received %d prompts across three runs, err %v", len(prompts), err)
	}
}

func confirmRecoveryIntent(t *testing.T, st *goalbook.Store, g goalbook.Goal, intent string) goalbook.Goal {
	t.Helper()
	g.Suite.Dimensions = &goalbook.Dimensions{Intent: intent}
	g, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "recovery-tag-" + g.ID, ExpectedRevision: g.Revision},
		GoalID:      g.ID, Suite: g.Suite,
	})
	if err != nil {
		t.Fatal(err)
	}
	return g
}
