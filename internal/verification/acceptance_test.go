package verification

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/runmodel"
)

func newSteerAcceptanceFixture(t *testing.T) (*Store, string, runmodel.VerifierProfile) {
	t.Helper()
	root := t.TempDir()
	_ = os.Chmod(root, 0o700)
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, _ error) error {
			_ = os.Chmod(p, 0o700)
			return nil
		})
	})

	// 合成假 docker：模拟旧验收器永远通过（{"ok":true}），聚焦测试补充断言与待核验阻断逻辑。
	fakeBin := filepath.Join(t.TempDir(), "fake-docker.sh")
	script := "#!/bin/sh\necho '{\"ok\":true}'\nexit 0\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	checksDir := filepath.Join(t.TempDir(), "checks")
	if err := os.MkdirAll(checksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checksDir, "check.js"), []byte("console.log(JSON.stringify({ok:true}));\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	srcDir := filepath.Join(t.TempDir(), "source")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "product.js"), []byte("function badge(stock){ return stock < 5 ? '库存紧张' : '充足'; }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "card.json"), []byte(`{"soldOut":{"color":"gray","text":"已售罄"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	profile := runmodel.VerifierProfile{
		Ref:          "verify-product-v1",
		Image:        nodeImage,
		Argv:         []string{"node", "/checks/check.js"},
		ReadRoot:     checksDir,
		AllowedPaths: []string{"product.js", "card.json"},
		Checks:       []runmodel.VerifierCheck{{Name: "legacy-low-stock"}},
	}
	digest, err := ProfileDigest(profile, nodeImage)
	if err != nil {
		t.Fatal(err)
	}
	profile.Digest = digest

	store, err := New(Config{Root: root, Docker: fakeBin, Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return store, srcDir, profile
}

func TestSteerAcceptanceOmissionRejectedAndCompleteVerified(t *testing.T) {
	store, srcDir, profile := newSteerAcceptanceFixture(t)
	ctx := context.Background()

	assertions, digest, err := runmodel.NormalizeAcceptanceAssertions([]runmodel.AcceptanceAssertion{
		{Kind: runmodel.AssertFileContains, Name: "售罄灰色提示", Path: "product.js", Text: "已售罄"},
		{Kind: runmodel.AssertJSONEquals, Name: "售罄颜色配置", Path: "card.json", JSONPath: []string{"soldOut", "color"}, Value: json.RawMessage(`"gray"`)},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 遗漏场景：旧验收器通过，但 product.js 漏掉“已售罄” -> 必须被拒绝
	spec1 := runmodel.RunSpec{
		Task:       "t-1111111111111111",
		Run:        "r-1111111111111111",
		Attempt:    2,
		Command:    "cmd-1",
		GrantEpoch: 2,
		Spec: runmodel.TaskSpec{
			Goal:         "库存<5提示库存紧张\n补充：页面增加售罄时的灰色提示",
			GoalMode:     runmodel.GoalHost,
			Workspace:    runmodel.WorkspaceGrant{Root: srcDir},
			Runtime:      runmodel.RuntimeProfile{Ref: "rt", Image: nodeImage, Argv: []string{"node"}, Digest: "rt-d"},
			Verification: profile,
			SteerAcceptance: &runmodel.SteerAcceptanceSpec{
				Status:          runmodel.SteerAcceptanceBound,
				SteerID:         "st-0000000000000001",
				Assertions:      assertions,
				AssertionDigest: digest,
			},
		},
	}
	prep1, err := store.Prepare(ctx, spec1)
	if err != nil {
		t.Fatal(err)
	}
	spec1.Baseline = prep1.Baseline
	spec1.Spec.Workspace.Root = prep1.Workspace

	cand1, err := store.Freeze(ctx, spec1)
	if err != nil {
		t.Fatal(err)
	}
	res1, err := store.Check(ctx, spec1, cand1)
	if err != nil {
		t.Fatal(err)
	}
	if res1.Verdict != runmodel.VerdictRejected {
		t.Fatalf("expected VerdictRejected on omitted steer requirement, got %s (%s)", res1.Verdict, res1.Reason)
	}
	if !strings.Contains(res1.Reason, "售罄灰色提示") {
		t.Fatalf("expected failure reason to identify missing steer assertion, got %q", res1.Reason)
	}

	// 2. 完整场景：补齐 product.js 的售罄提示 -> 必须通过
	spec2 := spec1
	spec2.Run = "r-2222222222222222"
	spec2.Attempt = 3
	spec2.Spec.Workspace.Root = srcDir
	prep2, err := store.Prepare(ctx, spec2)
	if err != nil {
		t.Fatal(err)
	}
	spec2.Baseline = prep2.Baseline
	spec2.Spec.Workspace.Root = prep2.Workspace
	if err := os.WriteFile(filepath.Join(prep2.Workspace, "product.js"), []byte("function badge(stock){ if(stock===0) return '已售罄(gray)'; return stock < 5 ? '库存紧张' : '充足'; }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cand2, err := store.Freeze(ctx, spec2)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := store.Check(ctx, spec2, cand2)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Verdict != runmodel.VerdictVerified {
		t.Fatalf("expected VerdictVerified when all legacy + steer assertions pass, got %s (%s)", res2.Verdict, res2.Reason)
	}
}

func TestSteerAcceptancePendingVerificationAndTamperRejected(t *testing.T) {
	store, srcDir, profile := newSteerAcceptanceFixture(t)
	ctx := context.Background()

	// 1. 缺断言防误报：即使旧验收器通过，也绝不能返回 VerdictVerified
	specPending := runmodel.RunSpec{
		Task:       "t-3333333333333333",
		Run:        "r-3333333333333333",
		Attempt:    2,
		Command:    "cmd-3",
		GrantEpoch: 2,
		Spec: runmodel.TaskSpec{
			Goal:         "库存<5提示库存紧张\n补充：页面增加售罄时的灰色提示",
			GoalMode:     runmodel.GoalHost,
			Workspace:    runmodel.WorkspaceGrant{Root: srcDir},
			Runtime:      runmodel.RuntimeProfile{Ref: "rt", Image: nodeImage, Argv: []string{"node"}, Digest: "rt-d"},
			Verification: profile,
			SteerAcceptance: &runmodel.SteerAcceptanceSpec{
				Status:          runmodel.SteerAcceptancePendingVerification,
				SteerID:         "st-0000000000000002",
				PendingSteerIDs: []string{"st-0000000000000002"},
			},
		},
	}
	prep, err := store.Prepare(ctx, specPending)
	if err != nil {
		t.Fatal(err)
	}
	specPending.Baseline = prep.Baseline
	specPending.Spec.Workspace.Root = prep.Workspace
	cand, err := store.Freeze(ctx, specPending)
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.Check(ctx, specPending, cand)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != runmodel.VerdictInconclusive {
		t.Fatalf("expected VerdictInconclusive when steer assertions are pending, got %s (%s)", res.Verdict, res.Reason)
	}

	// 2. 断言摘要篡改 -> 必须返回 VerdictInconclusive
	specTampered := specPending
	specTampered.Run = "r-4444444444444444"
	specTampered.Spec.Workspace.Root = srcDir
	specTampered.Spec.SteerAcceptance = &runmodel.SteerAcceptanceSpec{
		Status:          runmodel.SteerAcceptanceBound,
		SteerID:         "st-0000000000000003",
		Assertions:      []runmodel.AcceptanceAssertion{{Kind: runmodel.AssertFileContains, Path: "product.js", Text: "库存紧张"}},
		AssertionDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
	}
	prepT, err := store.Prepare(ctx, specTampered)
	if err != nil {
		t.Fatal(err)
	}
	specTampered.Baseline = prepT.Baseline
	specTampered.Spec.Workspace.Root = prepT.Workspace
	candT, err := store.Freeze(ctx, specTampered)
	if err != nil {
		t.Fatal(err)
	}
	resT, err := store.Check(ctx, specTampered, candT)
	if err != nil {
		t.Fatal(err)
	}
	if resT.Verdict != runmodel.VerdictInconclusive {
		t.Fatalf("expected VerdictInconclusive on tampered assertion digest, got %s (%s)", resT.Verdict, resT.Reason)
	}
}
