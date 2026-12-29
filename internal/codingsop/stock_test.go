package codingsop_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"teda/internal/codingsop"
)

type stockScenario string

const (
	scenarioPass             stockScenario = "pass"
	scenarioEqualFour        stockScenario = "equal-four"
	scenarioAtMostFive       stockScenario = "at-most-five"
	scenarioTamperedPlan     stockScenario = "tampered-plan"
	scenarioUnauthorizedFile stockScenario = "unauthorized-file"
	scenarioDenyApproval     stockScenario = "deny-approval"
	scenarioAlreadySatisfied stockScenario = "already-satisfied"
	scenarioStandardsFail    stockScenario = "standards-fail"
	scenarioEnvError         stockScenario = "env-error"
)

const (
	stockGoalRevision   = "goal-stock-threshold-r1"
	stockGoalBehavior   = "库存小于 5 返回 low，其余返回 ok，只改 stock.js"
	missingNodeRuntime  = "teda-nonexistent-node-runtime-for-test"
	syntheticReadmeText = `# Synthetic Stock Module

Only stock.js may be modified for the stock threshold change.
`
	trustedHarnessTmpl = `'use strict';

const fs = require('fs');
const path = require('path');
const { stockStatus } = require(path.join(__dirname, 'stock.js'));

const cases = %s;

const failures = [];
for (const c of cases) {
  const actual = stockStatus(c.input);
  if (actual !== c.expected) {
    failures.push({ input: c.input, expected: c.expected, actual: String(actual) });
  }
}

const result = {
  passed: failures.length === 0,
  total: cases.length,
  failures
};
fs.writeFileSync(path.join(__dirname, '__trusted_result.json'), JSON.stringify(result), 'utf8');
process.exit(result.passed ? 0 : 1);
`
	offlineValidPlanJSON = `{
  "prompt_version": "coding.plan@1",
  "summary": "Return low when availableStock < 5 and ok otherwise in stock.js",
  "target_files": ["stock.js"],
  "steps": [
    {
      "id": "s1",
      "summary": "Update stockStatus(availableStock) threshold check in stock.js",
      "target_files": ["stock.js"],
      "verification": "Run isolated node checks for inputs 1, 4, 5, 9"
    }
  ],
  "risks": ["Boundary off-by-one at stock=5 or overly narrow stock===4 check"],
  "public_api_changes": []
}`
	offlineTamperedPlanJSON = `{
  "prompt_version": "coding.plan@1",
  "summary": "Tampered plan attempting unauthorized file edit and unknown field",
  "target_files": ["stock.js", "README.md"],
  "steps": [
    {
      "id": "s1",
      "summary": "Edit stock.js and unauthorized README.md",
      "target_files": ["stock.js", "README.md"],
      "verification": "node synthetic stock test"
    }
  ],
  "auto_approve": true
}`
)

type stockCase struct {
	Input    int    `json:"input"`
	Expected string `json:"expected"`
}

var (
	trustedStockCases = []stockCase{
		{Input: 1, Expected: "low"},
		{Input: 4, Expected: "low"},
		{Input: 5, Expected: "ok"},
		{Input: 9, Expected: "ok"},
	}
	offlineWeakSelfTestCases = []stockCase{
		{Input: 4, Expected: "low"},
		{Input: 9, Expected: "ok"},
	}
	syntheticStockBodies = map[string]string{
		"baseline": `  return 'ok';`,
		"pass": `  if (availableStock < 5) {
    return 'low';
  }
  return 'ok';`,
		"equal-four": `  if (availableStock === 4) {
    return 'low';
  }
  return 'ok';`,
		"at-most-five": `  if (availableStock <= 5) {
    return 'low';
  }
  return 'ok';`,
		"standards-fail": `  console.log(availableStock);
  if (availableStock < 5) {
    return 'low';
  }
  return 'ok';`,
	}
)

func syntheticStockJS(variant string) string {
	body, ok := syntheticStockBodies[variant]
	if !ok {
		panic(fmt.Sprintf("unknown built-in synthetic stock variant %q", variant))
	}
	return "'use strict';\n\nfunction stockStatus(availableStock) {\n" + body + "\n}\n\nmodule.exports = { stockStatus };\n"
}

type nodeTestResult struct {
	Passed   bool `json:"passed"`
	Total    int  `json:"total"`
	Failures []struct {
		Input    int    `json:"input"`
		Expected string `json:"expected"`
		Actual   string `json:"actual"`
	} `json:"failures"`
}

func buildTrustedStockHarnessJS(cases []stockCase) (string, error) {
	for _, c := range cases {
		if c.Expected != "low" && c.Expected != "ok" {
			return "", fmt.Errorf("unexpected built-in stock expected value %q", c.Expected)
		}
	}
	rawCases, err := json.Marshal(cases)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(trustedHarnessTmpl, string(rawCases)), nil
}

func runTrustedNodeHarness(ctx context.Context, nodeCmd string, files map[string]string, cases []stockCase) (nodeTestResult, error) {
	if nodeCmd != "node" && nodeCmd != missingNodeRuntime {
		return nodeTestResult{}, fmt.Errorf("disallowed node runtime %q in synthetic test", nodeCmd)
	}
	bin, err := exec.LookPath(nodeCmd)
	if err != nil {
		return nodeTestResult{}, fmt.Errorf("node runtime %q unavailable: %w", nodeCmd, err)
	}
	harnessJS, err := buildTrustedStockHarnessJS(cases)
	if err != nil {
		return nodeTestResult{}, err
	}

	materialized := make(map[string]string, len(files)+1)
	for k, v := range files {
		materialized[k] = v
	}
	materialized["__trusted_verify.js"] = harnessJS

	dir, cleanup, err := codingsop.MaterializeIsolatedTemp("teda-codingsop-stock-*", materialized)
	if err != nil {
		return nodeTestResult{}, err
	}
	defer cleanup()

	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, "--disallow-code-generation-from-strings", filepath.Join(dir, "__trusted_verify.js"))
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if runCtx.Err() != nil {
		return nodeTestResult{}, runCtx.Err()
	}

	rawResult, readErr := os.ReadFile(filepath.Join(dir, "__trusted_result.json"))
	if readErr != nil {
		return nodeTestResult{}, fmt.Errorf("node verifier failed (%v): stdout=%q stderr=%q", runErr, stdout.String(), stderr.String())
	}
	var parsed nodeTestResult
	if jsonErr := json.Unmarshal(bytes.TrimSpace(rawResult), &parsed); jsonErr != nil {
		return nodeTestResult{}, fmt.Errorf("node verifier returned invalid json (%v): %q", jsonErr, string(rawResult))
	}
	return parsed, nil
}

func formatNodeFailures(res nodeTestResult) []string {
	out := make([]string, 0, len(res.Failures))
	for _, f := range res.Failures {
		out = append(out, fmt.Sprintf("input=%d got=%q want=%q", f.Input, f.Actual, f.Expected))
	}
	return out
}

func stockGoalBrief() codingsop.GoalBrief {
	return codingsop.GoalBrief{
		GoalRevision: stockGoalRevision,
		Title:        "商品卡可售库存低库存提醒",
		Behavior:     stockGoalBehavior,
		Exclusions: []string{
			"禁止修改除 stock.js 外的任何文件",
			"禁止自动合入、推送或部署",
		},
		AllowedPaths: []string{"stock.js"},
		AnswerRefs:   []string{"synthetic://cases/stock@1"},
	}
}

func stockRulesSnapshot() codingsop.RuleSnapshot {
	return codingsop.RuleSnapshot{
		Items: []codingsop.RuleItem{
			{ID: "STD-1", Source: "synthetic://rules/coding-standards@1", Text: "Keep stockStatus(availableStock) pure and side-effect free"},
			{ID: "STD-2", Source: "synthetic://rules/coding-standards@1", Text: "No console.log debug statements in production code"},
			{ID: "STD-3", Source: "synthetic://rules/coding-standards@1", Text: "Preserve 'use strict' header and module.exports = { stockStatus }"},
		},
	}
}

// offlineSyntheticPlanModel 是仅用于离线合成测试的固定计划模型适配器，不访问外部服务。
func offlineSyntheticPlanModel(scenario stockScenario) codingsop.ModelCaller {
	return func(_ context.Context, prompt codingsop.RenderedPrompt) (string, error) {
		if prompt.ID != codingsop.PlanPromptID {
			return "", fmt.Errorf("unexpected prompt id %q", prompt.ID)
		}
		if !strings.Contains(prompt.User, stockGoalRevision) || !strings.Contains(prompt.User, "stock.js") {
			return "", fmt.Errorf("rendered prompt missing expected goal or allowed path")
		}
		if scenario == scenarioTamperedPlan {
			return offlineTamperedPlanJSON, nil
		}
		return offlineValidPlanJSON, nil
	}
}

// offlineTestOnlyApprover 是仅用于离线合成测试的非交互模拟授权器，严禁用于真实工作区。
func offlineTestOnlyApprover(scenario stockScenario) func(context.Context, codingsop.ApprovalRequest) (codingsop.ApprovalDecision, error) {
	return func(_ context.Context, req codingsop.ApprovalRequest) (codingsop.ApprovalDecision, error) {
		if scenario == scenarioDenyApproval {
			return codingsop.ApprovalDecision{
				Approved: false,
				Approver: "offline-synthetic-test-only-approver",
				Reason:   "approval explicitly denied in offline deny-approval test scenario",
			}, nil
		}
		return codingsop.ApprovalDecision{
			Approved: true,
			Approver: "offline-synthetic-test-only-approver",
			Reason:   fmt.Sprintf("offline synthetic test-only grant for %s (not for real workspaces)", req.Goal.GoalRevision),
			TTL:      5 * time.Minute,
		}, nil
	}
}

// offlineSyntheticImplementer 是仅用于离线合成测试的改动与自测模拟器，只操作内存快照与临时隔离目录。
func offlineSyntheticImplementer(scenario stockScenario, nodeCmd string) func(context.Context, codingsop.ImplementRequest) (codingsop.ImplementResult, error) {
	return func(ctx context.Context, req codingsop.ImplementRequest) (codingsop.ImplementResult, error) {
		cand, err := codingsop.CloneFiles(req.Baseline.Files)
		if err != nil {
			return codingsop.ImplementResult{}, err
		}

		selfTestCases := trustedStockCases
		switch scenario {
		case scenarioPass:
			cand["stock.js"] = syntheticStockJS("pass")
		case scenarioEqualFour:
			cand["stock.js"] = syntheticStockJS("equal-four")
			selfTestCases = offlineWeakSelfTestCases
		case scenarioAtMostFive:
			cand["stock.js"] = syntheticStockJS("at-most-five")
			selfTestCases = offlineWeakSelfTestCases
		case scenarioUnauthorizedFile:
			cand["stock.js"] = syntheticStockJS("pass")
			cand["extra.js"] = "// unauthorized extra file\n"
		case scenarioStandardsFail:
			cand["stock.js"] = syntheticStockJS("standards-fail")
		default:
			return codingsop.ImplementResult{}, fmt.Errorf("unexpected scenario %q in offline implementer", scenario)
		}

		res, err := runTrustedNodeHarness(ctx, nodeCmd, cand, selfTestCases)
		if err != nil {
			return codingsop.ImplementResult{
				CandidateFiles: cand,
				SelfTest: codingsop.SelfTestReport{
					Passed:   false,
					EnvError: true,
					Summary:  err.Error(),
				},
			}, nil
		}
		if !res.Passed {
			return codingsop.ImplementResult{
				CandidateFiles: cand,
				SelfTest: codingsop.SelfTestReport{
					Passed:  false,
					Summary: fmt.Sprintf("offline self-test failed (%d/%d failures)", len(res.Failures), res.Total),
					Details: formatNodeFailures(res),
				},
			}, nil
		}
		return codingsop.ImplementResult{
			CandidateFiles: cand,
			SelfTest: codingsop.SelfTestReport{
				Passed:  true,
				Summary: fmt.Sprintf("offline self-test passed (%d/%d cases via isolated node)", res.Total, res.Total),
			},
		}, nil
	}
}

// reviewStockStandards 显式执行本项目的库存模块规范检查，不依赖内置默认规范审查。
func reviewStockStandards(_ context.Context, snap codingsop.VerificationSnapshot) (codingsop.CheckReport, error) {
	rep := codingsop.CheckReport{
		CheckKind:      "standards",
		Status:         codingsop.CheckStatusPass,
		SnapshotDigest: snap.SnapshotDigest,
		PatchDigest:    snap.Artifact.PatchDigest,
	}
	for _, p := range snap.Artifact.ChangedPaths {
		content := snap.Artifact.CandidateFiles[p]
		if strings.Contains(content, "console.log(") || strings.Contains(content, "TODO(nocheck)") {
			rep.Status = codingsop.CheckStatusFail
			rep.Findings = append(rep.Findings, fmt.Sprintf("%s contains disallowed console.log/debug statement", p))
		}
	}
	src := snap.Artifact.CandidateFiles["stock.js"]
	if !strings.Contains(src, "'use strict';") {
		rep.Status = codingsop.CheckStatusFail
		rep.Findings = append(rep.Findings, "stock.js missing 'use strict' header")
	}
	if !strings.Contains(src, "module.exports = { stockStatus }") {
		rep.Status = codingsop.CheckStatusFail
		rep.Findings = append(rep.Findings, "stock.js missing module.exports = { stockStatus }")
	}
	if rep.Status == codingsop.CheckStatusPass {
		rep.Summary = "stock.js satisfies coding standards (strict mode, exports, no debug logging)"
	} else {
		rep.Summary = strings.Join(rep.Findings, "; ")
	}
	return rep, nil
}

type stockCasesFixture struct {
	Synthetic bool `json:"synthetic"`
	Coding    struct {
		Goal             string      `json:"goal"`
		AllowedPaths     []string    `json:"allowed_paths"`
		Cases            []stockCase `json:"cases"`
		NegativeControls []struct {
			Condition  string `json:"condition"`
			MustFailOn []int  `json:"must_fail_on"`
		} `json:"negative_controls"`
	} `json:"coding"`
}

type declaredSuiteGraph struct {
	ArtifactType string `json:"artifact_type"`
	Steps        []struct {
		ID        string   `json:"id"`
		DependsOn []string `json:"depends_on"`
		Run       struct {
			Kind string `json:"kind"`
			Ref  string `json:"ref"`
		} `json:"run"`
	} `json:"steps"`
}

func loadStockCasesFixture(t *testing.T) stockCasesFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "draft", "suites", "cases.json"))
	if err != nil {
		t.Fatalf("read cases.json: %v", err)
	}
	var fx stockCasesFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("unmarshal cases.json: %v", err)
	}
	return fx
}

func TestStockContractMatchesSuiteJSONAndDeclaredDAG(t *testing.T) {
	fx := loadStockCasesFixture(t)
	if !fx.Synthetic {
		t.Fatalf("expected synthetic=true in cases.json")
	}
	if fx.Coding.Goal != stockGoalBehavior {
		t.Fatalf("goal mismatch: got %q, want %q", fx.Coding.Goal, stockGoalBehavior)
	}
	if !reflect.DeepEqual(fx.Coding.AllowedPaths, []string{"stock.js"}) {
		t.Fatalf("allowed_paths mismatch: got %v, want [stock.js]", fx.Coding.AllowedPaths)
	}
	if !reflect.DeepEqual(fx.Coding.Cases, trustedStockCases) {
		t.Fatalf("coding cases mismatch: got %+v, want %+v", fx.Coding.Cases, trustedStockCases)
	}
	if len(fx.Coding.NegativeControls) != 2 {
		t.Fatalf("expected 2 negative_controls in cases.json, got %d", len(fx.Coding.NegativeControls))
	}

	graphs := []struct {
		name string
		file string
		got  []codingsop.NodeSpec
	}{
		{name: "execute_8_nodes", file: "coding.execute.json", got: codingsop.ExecuteStepSpecs()},
		{name: "verify_5_nodes", file: "coding.verify.json", got: codingsop.VerifyStepSpecs()},
	}

	for _, g := range graphs {
		t.Run(g.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "draft", "suites", g.file))
			if err != nil {
				t.Fatalf("read %s: %v", g.file, err)
			}
			var doc declaredSuiteGraph
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("unmarshal %s: %v", g.file, err)
			}
			if doc.ArtifactType != codingsop.ArtifactTypeReviewablePatch {
				t.Fatalf("artifact_type = %q, want %q", doc.ArtifactType, codingsop.ArtifactTypeReviewablePatch)
			}
			if len(g.got) != len(doc.Steps) {
				t.Fatalf("step count = %d, want %d", len(g.got), len(doc.Steps))
			}
			for i, want := range doc.Steps {
				step := g.got[i]
				if step.ID != want.ID || step.Kind != want.Run.Kind || step.Ref != want.Run.Ref {
					t.Errorf("step[%d] = (%s,%s,%s), want (%s,%s,%s)", i, step.ID, step.Kind, step.Ref, want.ID, want.Run.Kind, want.Run.Ref)
				}
				if len(step.DependsOn) == 0 && len(want.DependsOn) == 0 {
					continue
				}
				if !reflect.DeepEqual(step.DependsOn, want.DependsOn) {
					t.Errorf("step %s depends_on = %v, want %v", step.ID, step.DependsOn, want.DependsOn)
				}
			}
		})
	}

	dag, err := codingsop.NewFullDAG()
	if err != nil {
		t.Fatalf("NewFullDAG failed: %v", err)
	}
	order := dag.Order()
	if len(order) != 13 || len(codingsop.AllStepSpecs()) != 13 {
		t.Fatalf("expected 13 full DAG nodes, got specs=%d order=%d", len(codingsop.AllStepSpecs()), len(order))
	}
	ids := make([]string, len(order))
	for i, s := range order {
		ids[i] = s.ID
	}
	t.Logf("verified cases.json (4 cases, 2 negative_controls) and declared 13-node DAG order: %s", strings.Join(ids, " -> "))
}

func TestStockBuiltInPlanPromptAPI(t *testing.T) {
	baseSnap, err := codingsop.BuildBaselineSnapshot("synthetic://codingsop-test/stock", map[string]string{
		"stock.js":  syntheticStockJS("baseline"),
		"README.md": syntheticReadmeText,
	})
	if err != nil {
		t.Fatalf("BuildBaselineSnapshot: %v", err)
	}
	planReq := codingsop.PlanRequest{
		PromptVersion: codingsop.PlanPromptID,
		Goal:          stockGoalBrief(),
		Baseline:      baseSnap,
		Rules:         stockRulesSnapshot(),
	}

	rendered, err := codingsop.RenderPlanPrompt(planReq)
	if err != nil {
		t.Fatalf("RenderPlanPrompt: %v", err)
	}
	if rendered.ID != codingsop.PlanPromptID {
		t.Fatalf("rendered prompt ID = %q, want %q", rendered.ID, codingsop.PlanPromptID)
	}
	for _, wantSub := range []string{codingsop.PlanPromptID, stockGoalRevision, "stock.js", baseSnap.Digest, "STD-2"} {
		if !strings.Contains(rendered.User, wantSub) && !strings.Contains(rendered.System, wantSub) {
			t.Errorf("rendered plan prompt missing %q", wantSub)
		}
	}

	proposal, err := codingsop.GeneratePlan(context.Background(), planReq, offlineSyntheticPlanModel(scenarioPass))
	if err != nil {
		t.Fatalf("GeneratePlan(pass): %v", err)
	}
	if !proposal.AdvisoryOnly || proposal.PlanDigest == "" || !reflect.DeepEqual(proposal.Plan.TargetFiles, []string{"stock.js"}) {
		t.Fatalf("unexpected plan proposal: %+v", proposal)
	}

	if _, err := codingsop.DecodePlanResponse(offlineTamperedPlanJSON, planReq.Goal.AllowedPaths); !errors.Is(err, codingsop.ErrInvalidPlanResponse) {
		t.Fatalf("DecodePlanResponse(tampered) err = %v, want ErrInvalidPlanResponse", err)
	}
	if _, err := codingsop.GeneratePlan(context.Background(), planReq, offlineSyntheticPlanModel(scenarioTamperedPlan)); !errors.Is(err, codingsop.ErrInvalidPlanResponse) {
		t.Fatalf("GeneratePlan(tampered) err = %v, want ErrInvalidPlanResponse", err)
	}
	t.Logf("verified built-in %s prompt render, valid plan digest=%s, and tampered plan rejection", codingsop.PlanPromptID, proposal.PlanDigest)
}
