package taskruntime

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
	"teda/internal/verification"
)

func TestCodingSOPIndependentStockBoundaryRejectsPassingWrongSelfTest(t *testing.T) {
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("Docker unavailable")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js unavailable for the synthetic L2 self-test")
	}

	for _, tc := range []struct {
		name, implementation, atFive string
		weakSelfTest                 bool
		stage                        Stage
		verdict                      runmodel.Verdict
	}{
		{"wrong_boundary_with_passing_self_test", strings.Replace(sopStockFixed, "< 5", "<= 5", 1), "low", false, StageVerificationFail, runmodel.VerdictRejected},
		{"wrong_boundary_with_candidate_exit_zero", strings.Replace(sopStockFixed, "< 5", "<= 5", 1), "low", true, StageVerificationFail, runmodel.VerdictRejected},
		{"correct_boundary", sopStockFixed, "ok", false, StageSucceeded, runmodel.VerdictVerified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			const verifyTimeout = 20 * time.Second
			source, rules, checks := setupSyntheticRepo(t, sopStockBaseline)
			write := func(root, name, body string) error {
				return os.WriteFile(filepath.Join(root, name), []byte(body), 0o600)
			}
			// Both the original candidate and the approved replacement self-test live in the L2 tree.
			if err := write(source, "self-test.cjs", "process.exitCode = 1;\n"); err != nil {
				t.Fatal(err)
			}
			allowed := []string{"self-test.cjs", "stock.js"}
			spec := codingSOPTaskSpec(source, rules, checks, &runmodel.CodingSOPSpec{
				Enabled: true, GoalID: "goal-stock", GoalRevision: "goal-stock-r1", AllowedPaths: allowed,
			})
			spec.Goal = "库存小于 5 时提醒：4 应提醒，5、6 不应提醒"
			image := spec.Runtime.Image
			if output, err := exec.Command(docker, "image", "inspect", image).CombinedOutput(); err != nil {
				t.Skipf("Pinned local Node.js image unavailable: %v %s", err, output)
			}
			// The explicitly registered Node.js check accepts exit zero under its existing contract.
			// The separate L3 goal assertions must still all pass.
			if err := write(checks, "test-stock.js", "process.exit(0);\n"); err != nil {
				t.Fatal(err)
			}
			spec.Verification.ExitOnly = true
			spec.Verification.Image = image
			spec.Verification.AllowedPaths = allowed
			spec.Verification.Digest, err = verification.ProfileDigest(spec.Verification, image)
			if err != nil {
				t.Fatal(err)
			}
			assertions := []goalcheck.Assertion{
				{Kind: goalcheck.KindJSExportEquals, Name: "stock-4", Path: "stock.js", Text: "stockStatus", Value: json.RawMessage(`{"args":[4],"expected":"low"}`)},
				{Kind: goalcheck.KindJSExportEquals, Name: "stock-5", Path: "stock.js", Text: "stockStatus", Value: json.RawMessage(`{"args":[5],"expected":"ok"}`)},
				{Kind: goalcheck.KindJSExportEquals, Name: "stock-6", Path: "stock.js", Text: "stockStatus", Value: json.RawMessage(`{"args":[6],"expected":"ok"}`)},
			}
			spec.Verification, err = verification.BindGoalAssertions(spec.Verification, assertions)
			if err != nil {
				t.Fatal(err)
			}
			storeRoot := t.TempDir()
			if err := os.Chmod(storeRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			store, err := verification.New(verification.Config{Root: storeRoot, Docker: docker})
			if err != nil {
				t.Fatal(err)
			}
			executor := &fakeExecutor{stopOK: true, onExecute: func(run runmodel.RunSpec, _ runmodel.Observer) {
				root := run.Spec.Workspace.Root
				if err := write(root, "stock.js", tc.implementation); err != nil {
					t.Error(err)
					return
				}
				selfTest := `const assert = require('node:assert/strict');
const {stockStatus} = require('./stock.js');
assert.deepEqual([4, 5, 6].map(stockStatus), ['low', '` + tc.atFive + `', 'ok']);
console.log('L2 self-test passed');
`
				if tc.weakSelfTest {
					selfTest = "process.exit(0);\n"
				}
				if err := write(root, "self-test.cjs", selfTest); err != nil {
					t.Error(err)
					return
				}
				cmd := exec.Command(node, "self-test.cjs")
				cmd.Dir = root
				out, err := cmd.CombinedOutput()
				want := "L2 self-test passed"
				if tc.weakSelfTest {
					want = ""
				}
				if err != nil || strings.TrimSpace(string(out)) != want {
					t.Errorf("L2 self-test: %v %s", err, out)
				}
				t.Logf("L2 self-test exited 0 (exit-only candidate script=%v); L2 implementation returns %s for stock=5", tc.weakSelfTest, tc.atFive)
			}}
			plan := strings.ReplaceAll(sopValidPlanJSON, `["stock.js"]`, `["stock.js", "self-test.cjs"]`)
			rt, err := New(Config{Dir: stateDir(t), Executor: executor, Preparer: store, Verifier: store,
				PermissionTimeout: 10 * time.Second, VerifyTimeout: verifyTimeout,
				CodingSOP: &CodingSOPConfig{PlanModel: func(context.Context, codingsop.RenderedPrompt) (string, error) { return plan, nil }},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rt.Close(ctx) })
			submitted, err := rt.Submit(ctx, "cmd-independent-stock", spec)
			if err != nil {
				t.Fatal(err)
			}
			view, permission := waitPendingPermission(t, rt, submitted.ID)
			if _, err := rt.Respond(ctx, "cmd-independent-stock-approve", submitted.ID, view.Revision, runmodel.PermissionDecision{
				Run: permission.Run, GrantEpoch: permission.GrantEpoch, Command: runmodel.CommandID(permission.Ref), Allow: true,
			}); err != nil {
				t.Fatal(err)
			}
			// Freeze and the real Docker Check each receive VerifyTimeout.
			done := waitStageNotActiveWithin(t, rt, submitted.ID, 2*verifyTimeout+5*time.Second)
			if done.Stage != tc.stage || done.Candidate == nil || done.Verification == nil ||
				done.Verification.Verdict != tc.verdict || done.Verification.VerifierDigest != spec.Verification.Digest ||
				!done.Verification.BelongsTo(*done.Candidate) ||
				done.CodingSOP == nil || done.CodingSOP.Deliverable != (tc.verdict == runmodel.VerdictVerified) {
				t.Fatalf("candidate was not decided by the bound verifier: stage=%s failure=%+v candidate=%+v verification=%+v SOP=%+v",
					done.Stage, done.Failure, done.Candidate, done.Verification, done.CodingSOP)
			}
			implementVerified := false
			for _, trace := range done.CodingSOP.Nodes {
				if trace.ID == "implement" {
					implementVerified = trace.Status == codingsop.NodeStatusPassed &&
						strings.Contains(trace.Summary, "L2 结构检查通过") &&
						strings.Contains(trace.Summary, "功能自测未核实") &&
						strings.Contains(trace.Summary, "文本补丁摘要")
				}
			}
			if !implementVerified {
				t.Fatalf("L2 trace must report structural evidence and unverified functional self-test: %+v", done.CodingSOP.Nodes)
			}
			page, err := store.ReadArtifact(ctx, submitted.ID, done.Verification.Report, 0)
			if err != nil {
				t.Fatal(err)
			}
			var report struct {
				Checks []struct {
					Name     string
					OK       bool
					ExitCode int `json:"exit_code"`
					Stdout   string
				}
			}
			if err := json.Unmarshal(page.Data, &report); err != nil {
				t.Fatal(err)
			}
			if len(report.Checks) != 2 || report.Checks[0].Name != "default" || !report.Checks[0].OK ||
				report.Checks[0].ExitCode != 0 || report.Checks[1].Name != "goal-assertions" ||
				report.Checks[1].OK != (tc.verdict == runmodel.VerdictVerified) {
				t.Fatalf("unexpected report checks: %+v", report.Checks)
			}
			var goal struct {
				Results []struct {
					Name string
					OK   bool
				}
			}
			if err := json.Unmarshal([]byte(report.Checks[1].Stdout), &goal); err != nil {
				t.Fatalf("read independent checks: %v", err)
			}
			want := map[string]bool{"stock-4": true, "stock-5": tc.atFive == "ok", "stock-6": true}
			for _, result := range goal.Results {
				if expected, ok := want[result.Name]; !ok || result.OK != expected {
					t.Fatalf("independent stock result %+v, expected %v", result, want)
				}
				delete(want, result.Name)
			}
			if len(want) > 0 {
				t.Fatalf("unexecuted independent cases: %v", want)
			}
			original, err := os.ReadFile(filepath.Join(source, "stock.js"))
			if err != nil || string(original) != sopStockBaseline {
				t.Fatalf("original project was modified: %v %q", err, original)
			}
			t.Logf("L3 independent checks: %+v; deliverable=%v", goal.Results, done.CodingSOP.Deliverable)
		})
	}
}
