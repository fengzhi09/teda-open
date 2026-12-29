package backendlaunch

import (
	"os"
	"path/filepath"
	"testing"
)

// TestConcurrentManagedCheckComparisonUsesFullPathSet 证明路径集合中任一路径不同都会被拒绝，
// 不会因为部分路径相同而放行。
func TestConcurrentManagedCheckComparisonUsesFullPathSet(t *testing.T) {
	f := newManagedFixture(t)
	prepareFixtureProject(t, f.root)
	writeSyntheticMcodeConfig(t, "zai-max", "glm-test", "https://api.example.invalid/v1", true)
	assertionsA := []AcceptanceAssertion{
		{Kind: AssertFileContains, Path: "README.md", Text: "FIRST"},
		{Kind: AssertFileContains, Path: "package.json", Text: "FIRST"},
	}
	assertionsB := []AcceptanceAssertion{
		{Kind: AssertFileContains, Path: "README.md", Text: "FIRST"},
		{Kind: AssertFileContains, Path: "package.json", Text: "FIRST"},
		{Kind: AssertFileContains, Path: "docs.md", Text: "FIRST"},
	}
	planA := f081PreviewPlan(t, f, assertionsA)
	planB := f081PreviewPlan(t, f, assertionsB)
	first, err := f081RegisterPlan(t, f, planA, assertionsA)
	if err != nil {
		t.Fatalf("目标 A 登记失败: %v", err)
	}
	planB.ConfigRevision = first.Plan.ConfigRevision
	if _, errB := f081RegisterPlan(t, f, planB, assertionsB); errB == nil {
		t.Fatal("路径集合不同的并发登记必须拒绝")
	}
	if _, err := os.Stat(filepath.Join(prepareChecksDir(f.paths), prepareExportLoaderFile)); err != nil {
		t.Fatalf("固定加载器缺失: %v", err)
	}
}
