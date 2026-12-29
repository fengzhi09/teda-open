package codingsop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"teda/internal/patchtext"
)

type jsonSuiteDoc struct {
	SchemaVersion int    `json:"schema_version"`
	SOPID         string `json:"sop_id"`
	Kind          string `json:"kind"`
	ArtifactType  string `json:"artifact_type"`
	Steps         []struct {
		ID        string   `json:"id"`
		DependsOn []string `json:"depends_on"`
		Run       struct {
			Kind string `json:"kind"`
			Ref  string `json:"ref"`
		} `json:"run"`
	} `json:"steps"`
}

func TestStepSpecsMatchSuiteJSON(t *testing.T) {
	tests := []struct {
		name     string
		jsonPath string
		got      []NodeSpec
	}{
		{
			name:     "execute_8_nodes",
			jsonPath: filepath.Join("..", "..", "draft", "suites", "coding.execute.json"),
			got:      ExecuteStepSpecs(),
		},
		{
			name:     "verify_5_nodes",
			jsonPath: filepath.Join("..", "..", "draft", "suites", "coding.verify.json"),
			got:      VerifyStepSpecs(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.jsonPath)
			if err != nil {
				t.Fatalf("read %s: %v", tc.jsonPath, err)
			}
			var doc jsonSuiteDoc
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.jsonPath, err)
			}
			if len(tc.got) != len(doc.Steps) {
				t.Fatalf("step count mismatch: got %d, want %d", len(tc.got), len(doc.Steps))
			}
			for i, want := range doc.Steps {
				g := tc.got[i]
				if g.ID != want.ID || g.Kind != want.Run.Kind || g.Ref != want.Run.Ref {
					t.Errorf("step[%d] mismatch: got (%s,%s,%s) want (%s,%s,%s)",
						i, g.ID, g.Kind, g.Ref, want.ID, want.Run.Kind, want.Run.Ref)
				}
				wantDeps := want.DependsOn
				if len(wantDeps) == 0 && len(g.DependsOn) == 0 {
					continue
				}
				if !reflect.DeepEqual(g.DependsOn, wantDeps) {
					t.Errorf("step %s depends_on mismatch: got %v, want %v", g.ID, g.DependsOn, wantDeps)
				}
			}
		})
	}

	all := AllStepSpecs()
	if len(all) != 13 {
		t.Fatalf("expected 13 total nodes, got %d", len(all))
	}
	dag, err := NewFullDAG()
	if err != nil {
		t.Fatalf("NewFullDAG failed: %v", err)
	}
	if len(dag.Order()) != 13 {
		t.Fatalf("expected 13 sorted nodes, got %d", len(dag.Order()))
	}
}

func TestDAGValidationBlocksBeforeSideEffects(t *testing.T) {
	sideEffects := 0
	okHandler := func(_ context.Context, _ *struct{}) (NodeOutcome, error) {
		sideEffects++
		return NodeOutcome{Status: NodeStatusPassed}, nil
	}

	tests := []struct {
		name     string
		nodes    []NodeSpec
		handlers map[string]NodeHandler[struct{}]
		wantErr  error
	}{
		{
			name:     "empty_graph",
			nodes:    nil,
			handlers: map[string]NodeHandler[struct{}]{},
			wantErr:  ErrGraphInvalid,
		},
		{
			name: "empty_node_id",
			nodes: []NodeSpec{
				{ID: "", Ref: "a@1"},
			},
			handlers: map[string]NodeHandler[struct{}]{"a@1": okHandler},
			wantErr:  ErrGraphInvalid,
		},
		{
			name: "duplicate_node_id",
			nodes: []NodeSpec{
				{ID: "a", Ref: "a@1"},
				{ID: "a", Ref: "a@1"},
			},
			handlers: map[string]NodeHandler[struct{}]{"a@1": okHandler},
			wantErr:  ErrDuplicateNode,
		},
		{
			name: "missing_dependency",
			nodes: []NodeSpec{
				{ID: "a", Ref: "a@1", DependsOn: []string{"ghost"}},
			},
			handlers: map[string]NodeHandler[struct{}]{"a@1": okHandler},
			wantErr:  ErrMissingDep,
		},
		{
			name: "self_cycle",
			nodes: []NodeSpec{
				{ID: "a", Ref: "a@1", DependsOn: []string{"a"}},
			},
			handlers: map[string]NodeHandler[struct{}]{"a@1": okHandler},
			wantErr:  ErrGraphCycle,
		},
		{
			name: "multi_node_cycle",
			nodes: []NodeSpec{
				{ID: "a", Ref: "a@1", DependsOn: []string{"c"}},
				{ID: "b", Ref: "b@1", DependsOn: []string{"a"}},
				{ID: "c", Ref: "c@1", DependsOn: []string{"b"}},
			},
			handlers: map[string]NodeHandler[struct{}]{"a@1": okHandler, "b@1": okHandler, "c@1": okHandler},
			wantErr:  ErrGraphCycle,
		},
		{
			name: "missing_handler",
			nodes: []NodeSpec{
				{ID: "a", Ref: "missing@1"},
			},
			handlers: map[string]NodeHandler[struct{}]{},
			wantErr:  ErrMissingHandler,
		},
		{
			name: "nil_handler",
			nodes: []NodeSpec{
				{ID: "a", Ref: "a@1"},
			},
			handlers: map[string]NodeHandler[struct{}]{"a@1": nil},
			wantErr:  ErrMissingHandler,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sideEffects = 0
			_, err := NewDAG(tc.nodes, tc.handlers)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err %v, want %v", err, tc.wantErr)
			}
			if sideEffects != 0 {
				t.Fatalf("expected 0 side effects on invalid graph, got %d", sideEffects)
			}
		})
	}
}

func TestDAGCancelAndFailedDependencySkip(t *testing.T) {
	t.Run("failed_dependency_skips_downstream", func(t *testing.T) {
		var ran []string
		nodes := []NodeSpec{
			{ID: "a", Ref: "a@1"},
			{ID: "b", Ref: "b@1", DependsOn: []string{"a"}},
			{ID: "c", Ref: "c@1"},
			{ID: "d", Ref: "d@1", DependsOn: []string{"b", "c"}},
		}
		handlers := map[string]NodeHandler[struct{}]{
			"a@1": func(_ context.Context, _ *struct{}) (NodeOutcome, error) {
				ran = append(ran, "a")
				return NodeOutcome{Status: NodeStatusFailed}, errors.New("boom")
			},
			"b@1": func(_ context.Context, _ *struct{}) (NodeOutcome, error) {
				ran = append(ran, "b")
				return NodeOutcome{Status: NodeStatusPassed}, nil
			},
			"c@1": func(_ context.Context, _ *struct{}) (NodeOutcome, error) {
				ran = append(ran, "c")
				return NodeOutcome{Status: NodeStatusPassed}, nil
			},
			"d@1": func(_ context.Context, _ *struct{}) (NodeOutcome, error) {
				ran = append(ran, "d")
				return NodeOutcome{Status: NodeStatusPassed}, nil
			},
		}
		dag, err := NewDAG(nodes, handlers)
		if err != nil {
			t.Fatalf("NewDAG: %v", err)
		}
		traces, _ := dag.Execute(context.Background(), &struct{}{}, nil)
		if !reflect.DeepEqual(ran, []string{"a", "c"}) {
			t.Fatalf("ran = %v, want [a c]", ran)
		}
		traceMap := indexTraces(traces)
		if traceMap["b"].Status != NodeStatusSkipped || traceMap["d"].Status != NodeStatusSkipped {
			t.Fatalf("expected b and d skipped, got b=%s d=%s", traceMap["b"].Status, traceMap["d"].Status)
		}
	})

	t.Run("context_canceled_mid_run", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var ran []string
		nodes := []NodeSpec{
			{ID: "a", Ref: "a@1"},
			{ID: "b", Ref: "b@1", DependsOn: []string{"a"}},
		}
		handlers := map[string]NodeHandler[struct{}]{
			"a@1": func(_ context.Context, _ *struct{}) (NodeOutcome, error) {
				ran = append(ran, "a")
				cancel()
				return NodeOutcome{Status: NodeStatusPassed}, nil
			},
			"b@1": func(_ context.Context, _ *struct{}) (NodeOutcome, error) {
				ran = append(ran, "b")
				return NodeOutcome{Status: NodeStatusPassed}, nil
			},
		}
		dag, err := NewDAG(nodes, handlers)
		if err != nil {
			t.Fatalf("NewDAG: %v", err)
		}
		traces, execErr := dag.Execute(ctx, &struct{}{}, nil)
		if !errors.Is(execErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", execErr)
		}
		if !reflect.DeepEqual(ran, []string{"a"}) {
			t.Fatalf("ran = %v, want [a]", ran)
		}
		if traces[1].Status != NodeStatusCanceled {
			t.Fatalf("expected b canceled, got %s", traces[1].Status)
		}
	})
}

func TestPromptAndStrictPlanDecoding(t *testing.T) {
	snap, err := BuildBaselineSnapshot("synthetic://currency", map[string]string{
		"round.go": "package money\nfunc RoundCents(v int) int { return v }\n",
	})
	if err != nil {
		t.Fatalf("BuildBaselineSnapshot: %v", err)
	}
	req := PlanRequest{
		PromptVersion: PlanPromptID,
		Goal: GoalBrief{
			GoalRevision: "goal-currency-r1",
			Title:        "Half-up rounding",
			Behavior:     "Round half-up to nearest 10 cents",
			Exclusions:   []string{"Do not alter public signature"},
			AllowedPaths: []string{"round.go"},
		},
		Baseline: snap,
		Rules: RuleSnapshot{
			Digest: "rules-digest-1",
			Items:  []RuleItem{{ID: "R1", Source: "eng-guide", Text: "Use integer math only"}},
		},
	}

	rendered, err := RenderPlanPrompt(req)
	if err != nil {
		t.Fatalf("RenderPlanPrompt: %v", err)
	}
	for _, wantSub := range []string{PlanPromptID, "goal-currency-r1", "Round half-up", "round.go", "Use integer math only", snap.Digest} {
		if !strings.Contains(rendered.User, wantSub) && !strings.Contains(rendered.System, wantSub) {
			t.Errorf("rendered prompt missing %q", wantSub)
		}
	}

	tests := []struct {
		name       string
		raw        string
		wantErr    bool
		wantErrSub string
	}{
		{
			name: "valid_plan",
			raw: `{
				"prompt_version": "coding.plan@1",
				"summary": "Implement integer half-up rounding in round.go",
				"target_files": ["round.go"],
				"steps": [{"id": "s1", "summary": "Update RoundCents", "target_files": ["round.go"], "verification": "go test ./..."}]
			}`,
		},
		{
			name:    "empty_response",
			raw:     "   ",
			wantErr: true,
		},
		{
			name:    "markdown_fenced",
			raw:     "```json\n{\"prompt_version\":\"coding.plan@1\",\"summary\":\"x\",\"target_files\":[\"round.go\"],\"steps\":[{\"id\":\"s1\",\"summary\":\"x\",\"target_files\":[\"round.go\"],\"verification\":\"v\"}]}\n```",
			wantErr: true,
		},
		{
			name:    "unknown_field_rejected",
			raw:     `{"prompt_version":"coding.plan@1","summary":"x","target_files":["round.go"],"steps":[{"id":"s1","summary":"x","target_files":["round.go"],"verification":"v"}],"auto_approve":true}`,
			wantErr: true,
		},
		{
			name:       "duplicate_json_key_rejected",
			raw:        `{"prompt_version":"coding.plan@1","summary":"x","target_files":["round.go"],"target_files":["round.go"],"steps":[{"id":"s1","summary":"x","target_files":["round.go"],"verification":"v"}]}`,
			wantErr:    true,
			wantErrSub: "duplicate json key",
		},
		{
			name:       "case_insensitive_duplicate_json_key_rejected",
			raw:        `{"prompt_version":"coding.plan@1","summary":"x","target_files":["round.go"],"Target_Files":["round.go"],"steps":[{"id":"s1","summary":"x","target_files":["round.go"],"verification":"v"}]}`,
			wantErr:    true,
			wantErrSub: "duplicate json key",
		},
		{
			name:       "nested_duplicate_json_key_rejected",
			raw:        `{"prompt_version":"coding.plan@1","summary":"x","target_files":["round.go"],"steps":[{"id":"s1","id":"s1","summary":"x","target_files":["round.go"],"verification":"v"}]}`,
			wantErr:    true,
			wantErrSub: "duplicate json key",
		},
		{
			name:    "trailing_garbage_rejected",
			raw:     `{"prompt_version":"coding.plan@1","summary":"x","target_files":["round.go"],"steps":[{"id":"s1","summary":"x","target_files":["round.go"],"verification":"v"}]} extra`,
			wantErr: true,
		},
		{
			name:    "empty_steps_rejected",
			raw:     `{"prompt_version":"coding.plan@1","summary":"x","target_files":["round.go"],"steps":[]}`,
			wantErr: true,
		},
		{
			name:    "unauthorized_file_rejected",
			raw:     `{"prompt_version":"coding.plan@1","summary":"x","target_files":["round.go","billing.go"],"steps":[{"id":"s1","summary":"x","target_files":["billing.go"],"verification":"v"}]}`,
			wantErr: true,
		},
		{
			name:    "path_traversal_rejected",
			raw:     `{"prompt_version":"coding.plan@1","summary":"x","target_files":["../round.go"],"steps":[{"id":"s1","summary":"x","target_files":["../round.go"],"verification":"v"}]}`,
			wantErr: true,
		},
		{
			name:    "wrong_prompt_version",
			raw:     `{"prompt_version":"coding.plan@99","summary":"x","target_files":["round.go"],"steps":[{"id":"s1","summary":"x","target_files":["round.go"],"verification":"v"}]}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := DecodePlanResponse(tc.raw, req.Goal.AllowedPaths)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got valid response: %+v", resp)
				}
				if !errors.Is(err, ErrInvalidPlanResponse) {
					t.Fatalf("expected ErrInvalidPlanResponse, got %v", err)
				}
				if tc.wantErrSub != "" && !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("error %q missing expected substring %q", err.Error(), tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.PromptVersion != PlanPromptID {
				t.Fatalf("prompt version = %q", resp.PromptVersion)
			}
		})
	}
}

func reviewFixtureSpec(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
	rep := CheckReport{
		CheckKind:      "spec",
		Status:         CheckStatusPass,
		SnapshotDigest: s.SnapshotDigest,
		PatchDigest:    s.Artifact.PatchDigest,
	}
	if err := ValidateAllowedPaths(s.Artifact.ChangedPaths, s.Goal.AllowedPaths); err != nil {
		rep.Status = CheckStatusFail
		rep.Findings = append(rep.Findings, err.Error())
	}
	if err := ValidateAllowedPaths(s.Artifact.ChangedPaths, s.Grant.AllowedPaths); err != nil {
		rep.Status = CheckStatusFail
		rep.Findings = append(rep.Findings, err.Error())
	}
	if len(s.Artifact.ChangedPaths) == 0 {
		rep.Status = CheckStatusFail
		rep.Findings = append(rep.Findings, "patch modifies no files")
	}
	if s.Artifact.AutoMerged {
		rep.Status = CheckStatusFail
		rep.Findings = append(rep.Findings, "patch must not be auto-merged")
	}
	if strings.TrimSpace(s.Artifact.Patch) == "" {
		rep.Status = CheckStatusFail
		rep.Findings = append(rep.Findings, "unified patch must not be empty")
	}
	for _, p := range s.Artifact.ChangedPaths {
		content, ok := s.Artifact.CandidateFiles[p]
		if !ok {
			rep.Status = CheckStatusFail
			rep.Findings = append(rep.Findings, fmt.Sprintf("changed path %s missing from candidate files", p))
			continue
		}
		if !strings.Contains(s.Artifact.Patch, "+++ b/"+p) {
			rep.Status = CheckStatusFail
			rep.Findings = append(rep.Findings, fmt.Sprintf("patch header missing target path %s", p))
		}
		if p == "heading.txt" && !strings.HasPrefix(content, "# ") {
			rep.Status = CheckStatusFail
			rep.Findings = append(rep.Findings, "heading.txt must remain a level-1 markdown heading")
		}
	}
	if rep.Status == CheckStatusPass {
		rep.Summary = fmt.Sprintf("scope matches goal %s (%s)", s.Goal.GoalRevision, strings.Join(s.Artifact.ChangedPaths, ", "))
	} else {
		rep.Summary = strings.Join(rep.Findings, "; ")
	}
	return rep, nil
}

func reviewFixtureStandards(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
	rep := CheckReport{
		CheckKind:      "standards",
		Status:         CheckStatusPass,
		SnapshotDigest: s.SnapshotDigest,
		PatchDigest:    s.Artifact.PatchDigest,
	}
	for _, p := range s.Artifact.ChangedPaths {
		content, ok := s.Artifact.CandidateFiles[p]
		if !ok {
			rep.Status = CheckStatusFail
			rep.Findings = append(rep.Findings, fmt.Sprintf("changed path %s missing from candidate files", p))
			continue
		}
		if strings.Contains(content, "console.log(") || strings.Contains(content, "TODO(nocheck)") {
			rep.Status = CheckStatusFail
			rep.Findings = append(rep.Findings, fmt.Sprintf("%s contains disallowed debug statement", p))
		}
		if !strings.HasSuffix(content, "\n") || strings.HasSuffix(content, "\n\n") {
			rep.Status = CheckStatusFail
			rep.Findings = append(rep.Findings, fmt.Sprintf("%s must keep a single trailing newline", p))
		}
		if p == "heading.txt" && (strings.Contains(content, "\t") || strings.Contains(content, " \n")) {
			rep.Status = CheckStatusFail
			rep.Findings = append(rep.Findings, "heading.txt must not contain tabs or trailing spaces")
		}
	}
	if rep.Status == CheckStatusPass {
		rep.Summary = fmt.Sprintf("changed files satisfy standards (%s)", strings.Join(s.Artifact.ChangedPaths, ", "))
	} else {
		rep.Summary = strings.Join(rep.Findings, "; ")
	}
	return rep, nil
}

func makeGenericFixture(t *testing.T) (RunRequest, Deps, *int, *int) {
	t.Helper()
	baseFiles := map[string]string{
		"heading.txt": "#   hello   world\n",
	}
	fixedFiles := map[string]string{
		"heading.txt": "# hello world\n",
	}
	snap, err := BuildBaselineSnapshot("synthetic://markdown-normalizer", baseFiles)
	if err != nil {
		t.Fatalf("BuildBaselineSnapshot: %v", err)
	}
	req := RunRequest{
		RunID:        "run-md-001",
		ReleaseRef:   "teda/coding@0.5.0-exp",
		WorkspaceRef: "synthetic://markdown-normalizer",
		SourceRefs:   []string{"rules://style"},
		Goal: GoalBrief{
			GoalRevision: "goal-md-r1",
			Title:        "Normalize heading whitespace",
			Behavior:     "Collapse multiple spaces in heading.txt to single space",
			Exclusions:   []string{"Only modify heading.txt"},
			AllowedPaths: []string{"heading.txt"},
		},
		Verifier: VerifierRef{
			ID:      "verifier.markdown",
			Version: "1.0.0",
			Trusted: true,
		},
	}

	implCalls := 0
	freezeCalls := 0
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	deps := Deps{
		InspectWorkspace: func(_ context.Context, _ GoalBrief, _ string) (BaselineSnapshot, error) {
			return snap, nil
		},
		FetchRules: func(_ context.Context, _ GoalBrief, _ []string) (RuleSnapshot, error) {
			return RuleSnapshot{
				Items: []RuleItem{{ID: "MD-1", Source: "rules://style", Text: "Keep single trailing newline"}},
			}, nil
		},
		PlanModel: func(_ context.Context, _ RenderedPrompt) (string, error) {
			return `{
				"prompt_version": "coding.plan@1",
				"summary": "Collapse extra spaces in heading.txt",
				"target_files": ["heading.txt"],
				"steps": [{"id": "s1", "summary": "Rewrite heading.txt", "target_files": ["heading.txt"], "verification": "verify normalized heading"}]
			}`, nil
		},
		Approve: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			return ApprovalDecision{Approved: true, Approver: "test-harness", TTL: 5 * time.Minute}, nil
		},
		CheckBaseline: func(_ context.Context, b BaselineSnapshot, _ ChangeGrant, _ VerifierRef) (BaselineEvidence, error) {
			if b.Files["heading.txt"] == "# hello world\n" {
				return BaselineEvidence{Status: BaselineAlreadySatisfied, Summary: "already normalized"}, nil
			}
			return BaselineEvidence{Status: BaselineFailedAsExpected, FailureMatch: true, Summary: "baseline has extra spaces"}, nil
		},
		Implement: func(_ context.Context, _ ImplementRequest) (ImplementResult, error) {
			implCalls++
			return ImplementResult{
				CandidateFiles: fixedFiles,
				SelfTest:       SelfTestReport{Passed: true, Summary: "heading normalized"},
			}, nil
		},
		Freeze: func(ctx context.Context, r FreezeRequest) (ReviewablePatch, error) {
			freezeCalls++
			return DefaultFreeze(ctx, r)
		},
		RunBehavior: func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
			if s.Artifact.CandidateFiles["heading.txt"] == "# hello world\n" {
				return CheckReport{
					CheckKind:      "behavior",
					Status:         CheckStatusPass,
					SnapshotDigest: s.SnapshotDigest,
					PatchDigest:    s.Artifact.PatchDigest,
					Summary:        "heading matches expected format",
				}, nil
			}
			return CheckReport{
				CheckKind:      "behavior",
				Status:         CheckStatusFail,
				SnapshotDigest: s.SnapshotDigest,
				PatchDigest:    s.Artifact.PatchDigest,
				Summary:        "heading does not match expected format",
			}, nil
		},
		ReviewSpec:      reviewFixtureSpec,
		ReviewStandards: reviewFixtureStandards,
		Now:             func() time.Time { return now },
	}
	return req, deps, &implCalls, &freezeCalls
}

func TestVerifyOnlyGuards(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	baseSnap, _ := BuildBaselineSnapshot("synthetic://verify-only", map[string]string{"a.txt": "old\n"})
	grant := ChangeGrant{
		GrantID:        "grant-1",
		RunID:          "run-1",
		GoalRevision:   "goal-1",
		WorkspaceRef:   "synthetic://verify-only",
		BaselineDigest: baseSnap.Digest,
		PlanDigest:     "plan-1",
		AllowedPaths:   []string{"a.txt"},
		Verifier:       VerifierRef{ID: "v1", Version: "1.0", Trusted: true},
		Approver:       "tester",
		IssuedAt:       now.Add(-time.Minute),
		ExpiresAt:      now.Add(5 * time.Minute),
		Approved:       true,
	}
	art, err := DefaultFreeze(context.Background(), FreezeRequest{
		RunID:      "run-1",
		ReleaseRef: "rel-1",
		Goal:       GoalBrief{GoalRevision: "goal-1", Behavior: "update a", AllowedPaths: []string{"a.txt"}},
		Baseline:   baseSnap,
		Candidate:  map[string]string{"a.txt": "new\n"},
		SelfTest:   SelfTestReport{Passed: true},
		Grant:      grant,
		Verifier:   grant.Verifier,
	})
	if err != nil {
		t.Fatalf("DefaultFreeze: %v", err)
	}

	makeBase := func() (VerifyRequest, Deps) {
		vreq := VerifyRequest{
			RunID:      "run-1",
			ReleaseRef: "rel-1",
			Goal:       GoalBrief{GoalRevision: "goal-1", Behavior: "update a", AllowedPaths: []string{"a.txt"}},
			Verifier:   grant.Verifier,
			Grant:      grant,
			Artifact:   art,
		}
		deps := Deps{
			RunBehavior: func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
				if s.Artifact.CandidateFiles["a.txt"] != "new\n" {
					return CheckReport{CheckKind: "behavior", Status: CheckStatusFail, SnapshotDigest: s.SnapshotDigest, PatchDigest: s.Artifact.PatchDigest, Summary: "a.txt mismatch"}, nil
				}
				return CheckReport{CheckKind: "behavior", Status: CheckStatusPass, SnapshotDigest: s.SnapshotDigest, PatchDigest: s.Artifact.PatchDigest, Summary: "ok"}, nil
			},
			ReviewSpec:      reviewFixtureSpec,
			ReviewStandards: reviewFixtureStandards,
			Now:             func() time.Time { return now },
		}
		return vreq, deps
	}

	tests := []struct {
		name            string
		mutate          func(*VerifyRequest, *Deps)
		wantStatus      RunStatus
		wantBlockedKind string
	}{
		{
			name:       "valid_verify",
			mutate:     func(_ *VerifyRequest, _ *Deps) {},
			wantStatus: StatusPassed,
		},
		{
			name: "tampered_patch_digest",
			mutate: func(vr *VerifyRequest, _ *Deps) {
				vr.Artifact.Patch += "# tampered\n"
			},
			wantStatus: StatusBlocked,
		},
		{
			name: "wrong_release_version",
			mutate: func(vr *VerifyRequest, _ *Deps) {
				vr.ReleaseRef = "rel-2"
			},
			wantStatus: StatusBlocked,
		},
		{
			name: "expired_grant_on_bind",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.Now = func() time.Time { return now.Add(10 * time.Minute) }
			},
			wantStatus: StatusDenied,
		},
		{
			name: "unapproved_grant_denied",
			mutate: func(vr *VerifyRequest, _ *Deps) {
				vr.Grant.Approved = false
			},
			wantStatus: StatusDenied,
		},
		{
			name: "grant_expired_at_exact_boundary",
			mutate: func(vr *VerifyRequest, d *Deps) {
				exp := vr.Grant.ExpiresAt
				d.Now = func() time.Time { return exp }
			},
			wantStatus: StatusDenied,
		},
		{
			name: "grant_not_yet_active",
			mutate: func(vr *VerifyRequest, d *Deps) {
				beforeIssue := vr.Grant.IssuedAt.Add(-time.Second)
				d.Now = func() time.Time { return beforeIssue }
			},
			wantStatus: StatusDenied,
		},
		{
			name: "grant_missing_approver",
			mutate: func(vr *VerifyRequest, _ *Deps) {
				vr.Grant.Approver = ""
			},
			wantStatus: StatusDenied,
		},
		{
			name: "missing_evidence_checker_nil",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.RunBehavior = nil
			},
			wantStatus:      StatusBlocked,
			wantBlockedKind: "behavior",
		},
		{
			name: "missing_spec_checker_nil",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.ReviewSpec = nil
			},
			wantStatus:      StatusBlocked,
			wantBlockedKind: "spec",
		},
		{
			name: "missing_standards_checker_nil",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.ReviewStandards = nil
			},
			wantStatus:      StatusBlocked,
			wantBlockedKind: "standards",
		},
		{
			name: "stale_report_snapshot_digest",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.RunBehavior = func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
					return CheckReport{CheckKind: "behavior", Status: CheckStatusPass, SnapshotDigest: "wrong-snapshot", PatchDigest: s.Artifact.PatchDigest, Summary: "stale"}, nil
				}
			},
			wantStatus: StatusBlocked,
		},
		{
			name: "mismatched_report_patch_digest",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.ReviewSpec = func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
					return CheckReport{CheckKind: "spec", Status: CheckStatusPass, SnapshotDigest: s.SnapshotDigest, PatchDigest: "wrong-patch-digest", Summary: "stale"}, nil
				}
			},
			wantStatus: StatusBlocked,
		},
		{
			name: "permission_expired_before_verdict",
			mutate: func(_ *VerifyRequest, d *Deps) {
				cur := now
				d.Now = func() time.Time { return cur }
				d.RunBehavior = func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
					cur = now.Add(10 * time.Minute)
					return CheckReport{CheckKind: "behavior", Status: CheckStatusPass, SnapshotDigest: s.SnapshotDigest, PatchDigest: s.Artifact.PatchDigest, Summary: "ok"}, nil
				}
			},
			wantStatus: StatusDenied,
		},
		{
			name: "checker_env_error",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.RunBehavior = func(_ context.Context, _ VerificationSnapshot) (CheckReport, error) {
					return CheckReport{}, errors.New("node executable not found")
				}
			},
			wantStatus: StatusEnvError,
		},
		{
			name: "pending_review_without_machine_failure",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.RunBehavior = func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
					return s.NewCheckReport("behavior", CheckStatusPendingReview, "legacy tests passed; supplemented requirement awaiting human review"), nil
				}
			},
			wantStatus: StatusPendingReview,
		},
		{
			name: "pending_review_cannot_mask_spec_failure",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.RunBehavior = func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
					return s.NewCheckReport("behavior", CheckStatusPendingReview, "legacy tests passed; supplemented requirement awaiting human review"), nil
				}
				d.ReviewSpec = func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
					return s.NewCheckReport("spec", CheckStatusFail, "scope mismatch", "out of scope"), nil
				}
			},
			wantStatus: StatusVerifyFailed,
		},
		{
			name: "pending_review_cannot_mask_env_error",
			mutate: func(_ *VerifyRequest, d *Deps) {
				d.RunBehavior = func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
					return s.NewCheckReport("behavior", CheckStatusPendingReview, "legacy tests passed; awaiting review"), nil
				}
				d.ReviewStandards = func(_ context.Context, s VerificationSnapshot) (CheckReport, error) {
					return s.NewCheckReport("standards", CheckStatusEnvError, "linter unavailable"), nil
				}
			},
			wantStatus: StatusEnvError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vr, deps := makeBase()
			tc.mutate(&vr, &deps)
			rep, _ := RunVerifyOnly(context.Background(), vr, deps)
			if rep.Status != tc.wantStatus {
				t.Fatalf("status = %s, want %s (summary: %s)", rep.Status, tc.wantStatus, rep.Summary)
			}
			if tc.wantStatus == StatusPassed {
				if rep.Verdict == nil || !rep.Verdict.Deliverable || rep.Verdict.AutoMerged {
					t.Fatalf("expected deliverable non-auto-merged verdict, got %+v", rep.Verdict)
				}
				if rep.Verdict.SnapshotDigest == "" || rep.Verdict.PatchDigest != vr.Artifact.PatchDigest || len(rep.Verdict.Checks) != 3 {
					t.Fatalf("unexpected verdict metadata/checks: %+v", rep.Verdict)
				}
				for _, kind := range []string{"behavior", "spec", "standards"} {
					c := rep.Verdict.Checks[kind]
					if c == nil || c.CheckKind != kind || c.Status != CheckStatusPass || c.SnapshotDigest != rep.Verdict.SnapshotDigest || c.PatchDigest != vr.Artifact.PatchDigest {
						t.Fatalf("unexpected %s report: %+v", kind, c)
					}
				}
				return
			}
			if rep.Verdict != nil && rep.Verdict.Deliverable {
				t.Fatalf("non-passing verification must never be deliverable")
			}
			if tc.wantBlockedKind != "" {
				if rep.Verdict == nil || rep.Verdict.Checks[tc.wantBlockedKind] == nil || rep.Verdict.Checks[tc.wantBlockedKind].Status != CheckStatusBlocked {
					t.Fatalf("expected %s check blocked, got verdict=%+v", tc.wantBlockedKind, rep.Verdict)
				}
			}
		})
	}
}

func TestBuildUnifiedPatchAndDefaultFreezeFormat(t *testing.T) {
	const wantLiveM1Digest = "f56ae97d3916d20bb3e46bc7fdad80deb92052d2e712f1a5fb629e12646136f6"
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	t.Run("live_m1_exact_digest_and_git_header", func(t *testing.T) {
		baseFiles := map[string]string{
			"stock.js":  "module.exports = (n) => \"ok\";\n",
			"readme.md": "# demo\n",
		}
		candFiles := map[string]string{
			"stock.js":  "module.exports = (n) => (n < 5 ? \"low\" : \"ok\");\n",
			"readme.md": "# demo\n",
		}
		baseSnap, err := BuildBaselineSnapshot("demo", baseFiles)
		if err != nil {
			t.Fatalf("BuildBaselineSnapshot: %v", err)
		}
		grant := ChangeGrant{
			GrantID:        "grant-live-m1",
			RunID:          "run-live-m1",
			GoalRevision:   "1",
			WorkspaceRef:   "demo",
			BaselineDigest: baseSnap.Digest,
			PlanDigest:     "plan-live-m1",
			AllowedPaths:   []string{"stock.js"},
			Verifier:       VerifierRef{ID: "v-live", Version: "1", Trusted: true},
			Approver:       "tester",
			IssuedAt:       now.Add(-time.Minute),
			ExpiresAt:      now.Add(5 * time.Minute),
			Approved:       true,
		}
		art, err := DefaultFreeze(context.Background(), FreezeRequest{
			RunID:      "run-live-m1",
			ReleaseRef: "teda/coding@1",
			Goal:       GoalBrief{GoalRevision: "1", Behavior: "stock < 5 low", AllowedPaths: []string{"stock.js"}},
			Baseline:   baseSnap,
			Candidate:  candFiles,
			SelfTest:   SelfTestReport{Passed: true},
			Grant:      grant,
			Verifier:   grant.Verifier,
		})
		if err != nil {
			t.Fatalf("DefaultFreeze: %v", err)
		}
		if err := art.VerifyIntegrity(); err != nil {
			t.Fatalf("VerifyIntegrity: %v", err)
		}
		if art.PatchDigest != wantLiveM1Digest {
			t.Fatalf("PatchDigest = %s, want %s\npatch:\n%s", art.PatchDigest, wantLiveM1Digest, art.Patch)
		}
		wantPatch, _ := patchtext.DiffFiles(baseFiles, candFiles)
		if art.Patch != wantPatch {
			t.Fatalf("patch differs from patchtext.DiffFiles:\ngot:\n%q\nwant:\n%q", art.Patch, wantPatch)
		}
	})

	t.Run("add_delete_multiline_and_no_trailing_newline", func(t *testing.T) {
		baseFiles := map[string]string{
			"multi.txt": "1\n2\n3\n4\n5\n6\n7\n8\n9\n",
			"del.txt":   "remove-me",
			"keep.txt":  "unchanged\n",
		}
		candFiles := map[string]string{
			"multi.txt": "1\n2\n3\n4\nFIVE\n6\n7\n8\n9\n",
			"add.txt":   "added-no-eol",
			"keep.txt":  "unchanged\n",
		}
		patch, changed, err := buildUnifiedPatch(baseFiles, candFiles)
		if err != nil {
			t.Fatalf("buildUnifiedPatch: %v", err)
		}
		wantPatch, wantChanged := patchtext.DiffFiles(baseFiles, candFiles)
		if !reflect.DeepEqual(changed, wantChanged) || patch != wantPatch {
			t.Fatalf("mismatch vs patchtext:\nchanged=%v want=%v\npatch:\n%s\nwant:\n%s", changed, wantChanged, patch, wantPatch)
		}
		for _, sub := range []string{
			"diff --git a/add.txt b/add.txt\nnew file mode 100644\n--- /dev/null\n+++ b/add.txt\n@@ -0,0 +1,1 @@\n+added-no-eol\n\\ No newline at end of file\n",
			"diff --git a/del.txt b/del.txt\ndeleted file mode 100644\n--- a/del.txt\n+++ /dev/null\n@@ -1,1 +0,0 @@\n-remove-me\n\\ No newline at end of file\n",
			"diff --git a/multi.txt b/multi.txt\n--- a/multi.txt\n+++ b/multi.txt\n@@ -2,7 +2,7 @@\n",
		} {
			if !strings.Contains(patch, sub) {
				t.Errorf("patch missing %q\npatch:\n%s", sub, patch)
			}
		}
	})
}

func TestPlanFilteringBoundaryPreservesFullBaselineForDiff(t *testing.T) {
	fullFiles := map[string]string{
		"src/app.go":         "package app\nconst v = 1\n",
		"src/.env":           "SECRET=UNAUTH_ENV_MARKER\n",
		"src/priv.key":       "KEY=UNAUTH_KEY_MARKER\n",
		".git/config":        "TOKEN=UNAUTH_GIT_MARKER\n",
		"unrelated/notes.md": "BODY=UNAUTH_NOTE_MARKER\n",
	}

	t.Run("workflow_filters_plan_summaries_while_keeping_full_files_for_diff", func(t *testing.T) {
		var seenPrompt string
		var seenBaselineSummaries []FileSummary
		req := RunRequest{
			RunID:        "run-filter-boundary",
			ReleaseRef:   "teda/coding@1",
			WorkspaceRef: "synthetic://ws-filter",
			Goal: GoalBrief{
				GoalRevision: "g-filter-1",
				Behavior:     "update src/app.go only",
				AllowedPaths: []string{"src/app.go"},
			},
			Verifier: VerifierRef{ID: "ver", Version: "1", Trusted: true},
		}
		deps := Deps{
			InspectWorkspace: func(_ context.Context, _ GoalBrief, wsRef string) (BaselineSnapshot, error) {
				// 故意返回未过滤的完整基线，验证 handleBaseline 与 RenderPlanPrompt 边界统一过滤且不破坏完整 Files。
				return BuildBaselineSnapshot(wsRef, fullFiles)
			},
			PlanModel: func(_ context.Context, p RenderedPrompt) (string, error) {
				seenPrompt = p.User
				return `{"prompt_version":"coding.plan@1","summary":"update app","target_files":["src/app.go"],"steps":[{"id":"s1","summary":"bump","target_files":["src/app.go"],"verification":"go test"}]}`, nil
			},
			Approve: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
				return ApprovalDecision{Approved: true, Approver: "reviewer", TTL: time.Minute}, nil
			},
			CheckBaseline: func(_ context.Context, baseline BaselineSnapshot, _ ChangeGrant, _ VerifierRef) (BaselineEvidence, error) {
				seenBaselineSummaries = baseline.Summaries
				if len(baseline.Files) != len(fullFiles) {
					t.Errorf("baseline.Files must stay complete for diff: got %d, want %d", len(baseline.Files), len(fullFiles))
				}
				return BaselineEvidence{Status: BaselineFailedAsExpected, FailureMatch: true, Summary: "fails before change"}, nil
			},
			Implement: func(_ context.Context, req ImplementRequest) (ImplementResult, error) {
				cand, err := CloneFiles(req.Baseline.Files)
				if err != nil {
					return ImplementResult{}, err
				}
				cand["src/app.go"] = "package app\nconst v = 2\n"
				cand[".git/config"] = "TAMPERED\n"
				return ImplementResult{CandidateFiles: cand, SelfTest: SelfTestReport{Passed: true, Summary: "ok"}}, nil
			},
		}
		rep, err := Run(context.Background(), req, deps)
		if err == nil || rep.Status != StatusBlocked {
			t.Fatalf("expected unauthorized .git/config mutation blocked via full baseline diff, got status=%s err=%v", rep.Status, err)
		}
		if !strings.Contains(seenPrompt, "src/app.go") {
			t.Fatalf("authorized file missing from plan prompt: %s", seenPrompt)
		}
		for _, marker := range []string{"UNAUTH_ENV_MARKER", "UNAUTH_KEY_MARKER", "UNAUTH_GIT_MARKER", "UNAUTH_NOTE_MARKER", ".git/config", "src/.env", "src/priv.key", "unrelated/notes.md"} {
			if strings.Contains(seenPrompt, marker) {
				t.Errorf("plan prompt leaked unauthorized marker %q", marker)
			}
		}
		if len(seenBaselineSummaries) != 1 || seenBaselineSummaries[0].Path != "src/app.go" {
			t.Fatalf("handleBaseline summaries = %+v, want only [src/app.go]", seenBaselineSummaries)
		}
	})

	t.Run("direct_render_and_path_predicates", func(t *testing.T) {
		snap, err := BuildBaselineSnapshot("synthetic://direct", fullFiles)
		if err != nil {
			t.Fatalf("BuildBaselineSnapshot: %v", err)
		}
		rendered, err := RenderPlanPrompt(PlanRequest{
			PromptVersion: PlanPromptID,
			Goal:          GoalBrief{GoalRevision: "r1", Behavior: "touch src", AllowedPaths: []string{"src"}},
			Baseline:      snap,
		})
		if err != nil {
			t.Fatalf("RenderPlanPrompt: %v", err)
		}
		if !strings.Contains(rendered.User, "src/app.go") {
			t.Fatalf("missing authorized file in direct RenderPlanPrompt: %s", rendered.User)
		}
		for _, forbidden := range []string{"UNAUTH_ENV_MARKER", "UNAUTH_KEY_MARKER", "UNAUTH_GIT_MARKER", "UNAUTH_NOTE_MARKER"} {
			if strings.Contains(rendered.User, forbidden) {
				t.Errorf("direct RenderPlanPrompt leaked %q", forbidden)
			}
		}
		if !IsGitMetadataPath("a/.GIT/config") || IsGitMetadataPath("src/gitignore.go") {
			t.Fatalf("unexpected IsGitMetadataPath results")
		}
		for _, sens := range []string{".env", ".env.prod", "app.env", "cert.PEM", "id_rsa.key"} {
			if !IsSensitiveFileName(sens) {
				t.Errorf("IsSensitiveFileName(%q) = false, want true", sens)
			}
		}
		if IsSensitiveFileName("env.go") {
			t.Errorf("IsSensitiveFileName(env.go) = true, want false")
		}
	})
}

func indexTraces(traces []NodeTrace) map[string]NodeTrace {
	m := make(map[string]NodeTrace, len(traces))
	for _, tr := range traces {
		m[tr.ID] = tr
	}
	return m
}
