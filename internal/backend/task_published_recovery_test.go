package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"teda/internal/experience"
	"teda/internal/goalbook"
	"teda/internal/knowledge"
	"teda/internal/l3model"
	"teda/internal/runmodel"
	"teda/internal/uiprotocol"
)

func TestPublishedExperienceRecoveryAndRevocation(t *testing.T) {
	testCodingFreshSessionRecovery(t, preparePublishedRecovery)
}

// The three sample tasks run through real task submission, an approved coding
// workflow, immutable candidate freeze and distinct independent checks.
func preparePublishedRecovery(t *testing.T, env *codingTaskEnv) releasedRecoveryContext {
	t.Helper()
	env.exec.onExecute = func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		receipt := &runmodel.DispatchReceipt{ID: runmodel.DispatchFor(spec.Task, spec.Run, "execute"), Status: runmodel.DispatchAccepted}
		if err := obs.Emit(runmodel.ProgressEvent{Kind: runmodel.EventRunStarted, Run: spec.Run, Dispatch: receipt}); err != nil {
			return err
		}
		if err := writeFixedMain(ctx, spec, obs); err != nil {
			return err
		}
		return obs.Emit(runmodel.ProgressEvent{Kind: runmodel.EventRunEnded, Run: spec.Run, Dispatch: &runmodel.DispatchReceipt{
			ID: receipt.ID, Status: runmodel.DispatchReported,
		}})
	}
	b := env.start(t, env.rtDir)
	runSample := func(name, intent string) (string, goalbook.Goal) {
		t.Helper()
		st, goal := createCodingBoardGoal(t, b.svc, name, "修复 main.go 库存边界")
		goal = confirmRecoveryIntent(t, st, goal, intent)
		id := submitBoundCoding(t, b.cli, b.svc, goal, "experience-submit-"+name)
		pending := waitCodingTaskState(t, b.cli, id, func(d uiprotocol.TaskDetailOut) bool {
			return len(d.Pending) == 1 || d.Failure != nil
		})
		if pending.Failure != nil {
			t.Fatalf("sample did not reach approval: %+v", pending.Failure)
		}
		p := pending.Pending[0]
		callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
			ExpectedBackendInstanceID: b.svc.InstanceID(), CommandID: "experience-approve-" + name,
			TaskID: id, ExpectedRevision: pending.Revision, Run: p.Run, GrantEpoch: p.GrantEpoch,
			PermissionRef: p.PermissionRef, OptionID: uiprotocol.TaskPermissionAllowOnce,
		})
		verified := waitCodingTaskState(t, b.cli, id, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == "succeeded" || d.Failure != nil
		})
		if verified.Failure != nil || verified.Verification == nil || verified.Verification.Verdict != "verified" {
			t.Fatalf("sample did not pass verification: %+v / %+v", verified.Failure, verified.Verification)
		}
		return id, storeGoal(t, b.svc, goal.ID)
	}
	source, sourceGoal := runSample("source", "modify_code")
	positive, _ := runSample("positive", "modify_code")
	negative, _ := runSample("negative", "pick_style")
	st, newGoal := createCodingBoardGoal(t, b.svc, "新目标复用", "复核另一项库存边界")
	goal := confirmRecoveryIntent(t, st, newGoal, "modify_code")
	b.stop()

	return releasedRecoveryContext{goal: goal, release: func(t *testing.T, b *codingTaskBackend, path, target string) string {
		t.Helper()
		ctx := context.Background()
		ev, err := experience.ReadEvidence(ctx, b.cli, source)
		if err != nil || !ev.MachineVerified {
			t.Fatalf("source evidence did not prove actual verification: %+v %v", ev, err)
		}
		model := experienceRecoveryModel(t)
		p, err := experience.Propose(ctx, model, "fixture", "../../runtime/prompts", ev)
		if err != nil {
			t.Fatal(err)
		}
		state, err := knowledge.NewStore(path).Current()
		if err != nil {
			t.Fatal(err)
		}
		c := state.Catalog
		c.Authorizations[0].TaskIDs = append(c.Authorizations[0].TaskIDs, source)
		idx := slices.IndexFunc(c.TaskBindings, func(b knowledge.TaskBinding) bool { return b.TaskID == target })
		if idx < 0 {
			t.Fatal("target binding missing")
		}
		bind := &c.TaskBindings[idx]
		bind.ContextDimensions = ev.Tags
		src := *bind
		src.TaskID = source
		src.RequirementID = sourceGoal.ID
		src.ObjectScope = map[string]string{"goal_id": sourceGoal.ID}
		src.VisibleEvidenceRefs = nil
		c.TaskBindings = append(c.TaskBindings, src)
		raw, _ := knowledge.MarshalCatalog(c)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		const purpose = "coding_recovery:p-coding"
		ref, err := experience.Publish(ctx, b.cli, path, c.Authorizations[0].SubjectID, purpose, "合成验收审核人", p.Digest(), positive, negative, p)
		if err != nil {
			t.Fatal(err)
		}
		if err := knowledge.GrantExperience(ctx, path, ref, target, c.Authorizations[0].SubjectID, purpose, nil); err == nil {
			t.Fatal("a new Goal must be separately confirmed")
		}
		confirmed, err := experience.ReadReuseTarget(ctx, b.cli, target, goal.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := knowledge.GrantExperience(ctx, path, ref, target, c.Authorizations[0].SubjectID, purpose, confirmed); err != nil {
			t.Fatal(err)
		}
		return ref
	}}
}

func experienceRecoveryModel(t *testing.T) *l3model.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []l3model.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Errorf("invalid model request: %v", err)
			return
		}
		firstRole := strings.Contains(req.Messages[0].Content, "# L2 执行总结")
		var in struct {
			Refs   []string `json:"allowed_evidence_refs"`
			Source struct {
				Refs []string `json:"allowed_evidence_refs"`
			} `json:"source"`
		}
		if err := json.Unmarshal([]byte(req.Messages[1].Content), &in); err != nil {
			t.Error(err)
			return
		}
		out := map[string]any{}
		if firstRole {
			out = map[string]any{"actions": []string{"冻结候选后独立复测"}, "result": "验收通过", "evidence": in.Refs[:1], "gaps": []string{}}
		} else {
			if !strings.Contains(req.Messages[0].Content, "# L3 经验提炼") {
				t.Error("missing experience role")
				return
			}
			out = map[string]any{"title": "库存边界复测", "method": recoveryExperience, "counterexample": "商品推荐任务不采用编码验收器",
				"conditions": map[string]map[string][]string{"applicable": {"intent": {"modify_code"}}, "excluded": {"intent": {"pick_style"}}},
				"evidence":   in.Source.Refs[:1]}
		}
		body, err := json.Marshal(out)
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{
			{"message": map[string]string{"content": string(body)}, "finish_reason": "stop"},
		}})
	}))
	t.Cleanup(server.Close)
	client, err := experience.NewLocalModel(l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{
		BaseURL: server.URL, Model: "fixture",
	}})
	if err != nil {
		t.Fatal(err)
	}
	return client
}
