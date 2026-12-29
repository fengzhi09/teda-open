package backendlaunch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// f081PreviewPlan 在首次登记前生成计划，模拟并发首次登记。
func f081PreviewPlan(t *testing.T, f *managedFixture, assertions []AcceptanceAssertion) *PreparePlan {
	t.Helper()
	plan, err := PlanPrepareManaged(prepareOpts(f, PrepareProfileMcode, assertions))
	if err != nil {
		t.Fatalf("PlanPrepareManaged: %v", err)
	}
	if plan.Registered {
		t.Fatalf("预期预览时尚未登记")
	}
	return plan
}

func f081RegisterPlan(t *testing.T, f *managedFixture, plan *PreparePlan, assertions []AcceptanceAssertion) (*PreparedInfo, error) {
	t.Helper()
	info := &PreparedInfo{Plan: *plan}
	err := prepareRegister(context.Background(), f.paths, plan, prepareOpts(f, PrepareProfileMcode, assertions), info, 3*time.Second)
	return info, err
}

func readRegisteredCheck(t *testing.T, f *managedFixture) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(prepareChecksDir(f.paths), prepareCheckFile))
	if err != nil {
		t.Fatalf("读取 check.js 失败: %v", err)
	}
	return string(raw)
}

// TestF081ConcurrentFirstRegistrationRejectsSamePathDifferentText 覆盖竞态条件：
// 路径相同但文本不同，第二次登记必须被拒绝，check.js 不得被改写。
func TestF081ConcurrentFirstRegistrationRejectsSamePathDifferentText(t *testing.T) {
	f := newManagedFixture(t)
	prepareFixtureProject(t, f.root)
	writeSyntheticMcodeConfig(t, "zai-max", "glm-test", "https://api.example.invalid/v1", true)
	assertionsA := []AcceptanceAssertion{{Kind: AssertFileContains, Path: "README.md", Text: "ALPHA-ACCEPT-TEXT"}}
	assertionsB := []AcceptanceAssertion{{Kind: AssertFileContains, Path: "README.md", Text: "BETA-ACCEPT-TEXT"}}
	planA := f081PreviewPlan(t, f, assertionsA)
	planB := f081PreviewPlan(t, f, assertionsB)
	first, err := f081RegisterPlan(t, f, planA, assertionsA)
	if err != nil {
		t.Fatalf("目标 A 登记失败: %v", err)
	}
	planB.ConfigRevision = first.Plan.ConfigRevision
	before := readRegisteredCheck(t, f)
	_, errB := f081RegisterPlan(t, f, planB, assertionsB)
	if !errors.Is(errB, ErrPrepareNotConfirmed) {
		t.Fatalf("相同路径不同文本的第二次登记必须拒绝，实际 err=%v", errB)
	}
	after := readRegisteredCheck(t, f)
	if after != before {
		t.Fatal("被拒绝的并发登记改写了 check.js")
	}
	if !strings.Contains(after, "ALPHA-ACCEPT-TEXT") || strings.Contains(after, "BETA-ACCEPT-TEXT") {
		t.Fatal("check.js 内容与已登记目标不一致")
	}
}

// TestF081ConcurrentFirstRegistrationRejectsDifferentJSExportExpected 覆盖同一路径、
// 同一导出名但期望返回值不同的 js_export_equals 断言。
func TestF081ConcurrentFirstRegistrationRejectsDifferentJSExportExpected(t *testing.T) {
	f := newManagedFixture(t)
	prepareFixtureProject(t, f.root)
	writeSyntheticMcodeConfig(t, "zai-max", "glm-test", "https://api.example.invalid/v1", true)
	assertionsA := []AcceptanceAssertion{{Kind: AssertJSExportEquals, Path: "src/a.js", Text: "answer", Value: json.RawMessage(`{"args":[1],"expected":1}`)}}
	assertionsB := []AcceptanceAssertion{{Kind: AssertJSExportEquals, Path: "src/a.js", Text: "answer", Value: json.RawMessage(`{"args":[1],"expected":2}`)}}
	planA := f081PreviewPlan(t, f, assertionsA)
	planB := f081PreviewPlan(t, f, assertionsB)
	first, err := f081RegisterPlan(t, f, planA, assertionsA)
	if err != nil {
		t.Fatalf("目标 A 登记失败: %v", err)
	}
	planB.ConfigRevision = first.Plan.ConfigRevision
	before := readRegisteredCheck(t, f)
	_, errB := f081RegisterPlan(t, f, planB, assertionsB)
	if !errors.Is(errB, ErrPrepareNotConfirmed) {
		t.Fatalf("期望值不同的第二次登记必须拒绝，实际 err=%v", errB)
	}
	if after := readRegisteredCheck(t, f); after != before {
		t.Fatal("被拒绝的并发登记改写了 check.js")
	}
}

// TestF081ConcurrentFirstRegistrationAcceptsIdenticalAssertions 证明内容完全一致的并发复用仍然放行，
// 且不重写固定资料、不伪造新的登记。
func TestF081ConcurrentFirstRegistrationAcceptsIdenticalAssertions(t *testing.T) {
	f := newManagedFixture(t)
	prepareFixtureProject(t, f.root)
	writeSyntheticMcodeConfig(t, "zai-max", "glm-test", "https://api.example.invalid/v1", true)
	assertions := []AcceptanceAssertion{
		{Kind: AssertFileContains, Path: "README.md", Text: "SHARED-TEXT"},
		{Kind: AssertFileNotContains, Path: "README.md", Text: "TODO"},
	}
	planA := f081PreviewPlan(t, f, assertions)
	planB := f081PreviewPlan(t, f, assertions)
	first, err := f081RegisterPlan(t, f, planA, assertions)
	if err != nil {
		t.Fatalf("目标 A 登记失败: %v", err)
	}
	planB.ConfigRevision = first.Plan.ConfigRevision
	before := readRegisteredCheck(t, f)
	infoB, errB := f081RegisterPlan(t, f, planB, assertions)
	if errB != nil {
		t.Fatalf("内容一致的并发复用被误拒: %v", errB)
	}
	if infoB.Acceptance != PrepareAcceptanceDeclarative || !infoB.Plan.ManagedVerifier {
		t.Fatalf("并发复用未如实报告自动声明式验收: %+v", infoB)
	}
	if after := readRegisteredCheck(t, f); after != before {
		t.Fatal("内容一致的并发复用改写了 check.js")
	}
	cfgBefore, _ := os.ReadFile(f.paths.ConfigPath)
	if len(cfgBefore) == 0 {
		t.Fatal("受管配置缺失")
	}
}

// TestF081ConcurrentFirstRegistrationRejectsTamperedCheckContent 证明比对的是完整固定文件内容：
// 即使允许路径一致，check.js 内容被改动后也不得被当作同一目标复用。
func TestF081ConcurrentFirstRegistrationRejectsTamperedCheckContent(t *testing.T) {
	f := newManagedFixture(t)
	prepareFixtureProject(t, f.root)
	writeSyntheticMcodeConfig(t, "zai-max", "glm-test", "https://api.example.invalid/v1", true)
	assertions := []AcceptanceAssertion{{Kind: AssertFileContains, Path: "README.md", Text: "SHARED-TEXT"}}
	planA := f081PreviewPlan(t, f, assertions)
	planB := f081PreviewPlan(t, f, assertions)
	first, err := f081RegisterPlan(t, f, planA, assertions)
	if err != nil {
		t.Fatalf("目标 A 登记失败: %v", err)
	}
	planB.ConfigRevision = first.Plan.ConfigRevision
	checkPath := filepath.Join(prepareChecksDir(f.paths), prepareCheckFile)
	raw, err := os.ReadFile(checkPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := string(raw)
	tampered = strings.Replace(tampered, "SHARED-TEXT", "TAMPERED-TEXT", 1)
	if tampered == string(raw) {
		t.Fatal("测试夹具未能改写 check.js")
	}
	if err := os.WriteFile(checkPath, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errB := f081RegisterPlan(t, f, planB, assertions); !errors.Is(errB, ErrPrepareNotConfirmed) {
		t.Fatalf("固定文件内容被改动后必须拒绝复用，实际 err=%v", errB)
	}
}

// TestF081ConcurrentFirstRegistrationRejectsExtraCheckFile 证明目录内多出的文件也算内容不一致。
func TestF081ConcurrentFirstRegistrationRejectsExtraCheckFile(t *testing.T) {
	f := newManagedFixture(t)
	prepareFixtureProject(t, f.root)
	writeSyntheticMcodeConfig(t, "zai-max", "glm-test", "https://api.example.invalid/v1", true)
	assertions := []AcceptanceAssertion{{Kind: AssertFileContains, Path: "README.md", Text: "SHARED-TEXT"}}
	planA := f081PreviewPlan(t, f, assertions)
	planB := f081PreviewPlan(t, f, assertions)
	first, err := f081RegisterPlan(t, f, planA, assertions)
	if err != nil {
		t.Fatalf("目标 A 登记失败: %v", err)
	}
	planB.ConfigRevision = first.Plan.ConfigRevision
	if err := os.WriteFile(filepath.Join(prepareChecksDir(f.paths), "extra.cjs"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errB := f081RegisterPlan(t, f, planB, assertions); !errors.Is(errB, ErrPrepareNotConfirmed) {
		t.Fatalf("目录内多出文件时必须拒绝复用，实际 err=%v", errB)
	}
}

// A matching old preview alone does not prove which first registration ran.
