package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/resource"
	"teda/internal/suitebilling"
)

func TestSuiteCLIUsesScopedResourceLifecycle(t *testing.T) {
	ctx := context.Background()
	root, source := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		"resource.yaml": "id: service\nrevision: 9\nsuites: [suite.yaml]\nentries: [{id: draft, path: draft.md}]\n",
		"suite.yaml": `publisher: alpha
suite_id: support
suite_revision: 2
entry: presales.draft
requires:
  - {kind: profession, source: local, package: service, revision: 9, entry: draft}
output: recommendation_draft@1
`,
		"draft.md": "# 待审草稿\n",
		"guide.md": "# 附加说明\n",
	} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	common := []string{"--root", root, "--workspace-id", "work", "--store", "A"}
	run := func(command, want string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		params := append(append([]string{command}, common...), args...)
		answer := ""
		if command == "trial" || command == "upgrade" || command == "rollback" {
			answer = "确认\n"
		}
		if err := runSuiteCommand(ctx, params, strings.NewReader(answer), &out); err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		if !strings.Contains(out.String(), want) {
			t.Fatalf("%s returned %q, want %q", command, out.String(), want)
		}
		return out.String()
	}
	for _, fake := range []string{"fake=teda/local/service@9:", "fake=alpha/builtin/service@9:"} {
		args := append(append([]string{"preflight-import"}, common...), "--alias", "fake", "--public-suite-import-alias", fake+source)
		var out bytes.Buffer
		if err := runSuiteCommand(ctx, args, strings.NewReader(""), &out); err == nil ||
			!strings.Contains(err.Error(), "不能使用 TEDA 内置来源或发布方") {
			t.Fatalf("reserved distributor accepted: %q %v", out.String(), err)
		}
	}
	alias := []string{"--alias", "alpha9", "--public-suite-import-alias", "alpha9=alpha/local/service@9:" + source}
	run("preflight-import", "local/service@9", alias...)
	if _, err := os.Stat(filepath.Join(root, "relations.db")); !os.IsNotExist(err) {
		t.Fatalf("preflight wrote to the selected catalog: %v", err)
	}
	run("import", "local/service@9", alias...)
	run("grant-package", "local/service", "--source", "local", "--package", "service")
	run("list", "alpha/support@2")
	version := []string{"--publisher", "alpha", "--suite", "support", "--revision", "2", "--entry", "presales.draft"}
	run("inspect", "依赖 profession local/service@9 draft", version...)
	run("preflight", "已校验 draft local/service@9 draft.md", version...)
	managed := filepath.Join(root, "packages", "local", "service", "9", "guide.md")
	if err := os.WriteFile(managed, []byte("# 已被替换\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var tampered bytes.Buffer
	args := append(append([]string{"preflight"}, common...), version...)
	if err := runSuiteCommand(ctx, args, strings.NewReader(""), &tampered); err == nil {
		t.Fatalf("preflight accepted altered auxiliary content: %q", tampered.String())
	}
	if err := os.WriteFile(managed, []byte("# 附加说明\n"), 0600); err != nil {
		t.Fatal(err)
	}
	installed := strings.Fields(run("install", "alpha/support@2", version...))[1]
	target := []string{"--entry", "presales.draft", "--installation", installed}
	run("binding", "绑定修订 0", "--entry", "presales.draft")
	run("trial", "试行安装 "+installed, append(append([]string{}, target...), "--expected-revision", "0", "--trial-for", "1h")...)
	promoted := run("enable", "正式安装 "+installed, append(append([]string{}, target...), "--expected-revision", "1")...)
	receipt := strings.Fields(promoted)[4]
	run("receipt", "绑定修订 2", "--receipt", receipt)
	run("import", "mirror/service@9", "--alias", "mirror", "--public-suite-import-alias", "mirror=alpha/mirror/service@9:"+source)
	run("grant-package", "mirror/service", "--source", "mirror", "--package", "service")
	mirror := strings.Fields(run("install", "alpha/support@2", append(append([]string{}, version...), "--source", "mirror")...))[1]
	args = append(append([]string{"trial"}, common...), "--entry", "presales.draft", "--installation", mirror,
		"--expected-revision", "2", "--trial-for", "1h")
	var sourceChange bytes.Buffer
	if err := runSuiteCommand(ctx, args, strings.NewReader(""), &sourceChange); err == nil ||
		!strings.Contains(sourceChange.String(), "待确认 发行来源变化") {
		t.Fatalf("source switch escaped review: %q, %v", sourceChange.String(), err)
	}
	for name, replacements := range map[string]map[string]string{
		"resource.yaml": {"revision: 9": "revision: 10"},
		"suite.yaml":    {"suite_revision: 2": "suite_revision: 3", "revision: 9": "revision: 10"},
	} {
		path := filepath.Join(source, name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		for before, after := range replacements {
			text = strings.ReplaceAll(text, before, after)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run("import", "local/service@10", "--alias", "alpha10", "--public-suite-import-alias", "alpha10=alpha/local/service@10:"+source)
	version[5] = "3"
	next := strings.Fields(run("install", "alpha/support@3", version...))[1]
	var rejected bytes.Buffer
	unconfirmed := append(append([]string{"trial"}, common...), "--entry", "presales.draft", "--installation", next,
		"--expected-revision", "2", "--trial-for", "1h")
	if err := runSuiteCommand(ctx, unconfirmed, strings.NewReader(""), &rejected); err == nil ||
		!strings.Contains(rejected.String(), "原依赖 profession local/service@9 draft") {
		t.Fatalf("dependency revision changed without review: %q, %v", rejected.String(), err)
	}
	run("trial", "试行安装 "+next, "--entry", "presales.draft", "--installation", next, "--expected-revision", "2", "--trial-for", "1h")
	run("upgrade", "正式安装 "+next, "--entry", "presales.draft", "--installation", next, "--expected-revision", "3")
	run("rollback", "正式安装 "+installed, "--entry", "presales.draft", "--installation", installed, "--expected-revision", "4")
	run("stop", installed, "--installation", installed)
	run("binding", "已撤销的正式安装 "+installed, "--entry", "presales.draft")
}

func TestSuiteCLIPaidInstallRequiresAnExplicitAnswer(t *testing.T) {
	ctx := t.Context()
	root, source, ledgerDir := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv(suitebilling.HostDirEnv, ledgerDir)
	for name, content := range map[string]string{
		"resource.yaml": "id: service\nrevision: 1\nsuites: [suite.yaml]\n",
		"suite.yaml":    "publisher: alpha\nsuite_id: support\nsuite_revision: 2\nentry: presales.draft\nbindings: [store.catalog]\neffects: [read_stock]\n",
	} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	common := []string{"--root", root, "--workspace-id", "work", "--store", "A"}
	call := func(command, answer string, flags ...string) (string, error) {
		t.Helper()
		args := append(append([]string{command}, common...), flags...)
		var out bytes.Buffer
		err := runSuiteCommand(ctx, args, strings.NewReader(answer), &out)
		return out.String(), err
	}
	if _, err := call("import", "", "--alias", "alpha", "--suite-import-alias", "alpha=alpha/local/service@1:"+source); err != nil {
		t.Fatal(err)
	}
	if _, err := call("grant-package", "", "--source", "local", "--package", "service"); err != nil {
		t.Fatal(err)
	}
	version := []string{"--publisher", "alpha", "--suite", "support", "--revision", "2", "--entry", "presales.draft"}
	out, err := call("preflight", "", version...)
	if err != nil || !strings.Contains(out, "缺少有效") {
		t.Fatalf("missing entitlement: %q %v", out, err)
	}
	ledger, err := suitebilling.OpenHost(ctx, ledgerDir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if err := ledger.ConfigureFeature(ctx, suitebilling.FeatureGrant{Workspace: "work", Feature: "isv", Authorization: "feature",
		PriceRevision: "feature-1", Currency: "CNY", Minor: 15}); err != nil {
		t.Fatal(err)
	}
	if err := ledger.ConfigureHolding(ctx, suitebilling.Holding{Workspace: "work",
		Suite: resource.SuiteKey{PublisherID: "alpha", SuiteID: "support"}, Feature: "isv", Authorization: "holding",
		Price: suitebilling.Price{Revision: "price-7", Currency: "CNY", HoldingMinor: 30, CallMinor: 3}, CallLimit: 5}); err != nil {
		t.Fatal(err)
	}
	out, err = call("install", "拒绝\n", version...)
	if err == nil {
		t.Fatal("an unconfirmed paid install was accepted")
	}
	for _, want := range []string{"price-7", "feature-1", "调用上限 5", "store.catalog", "read_stock", "套件清单 SHA-256"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in %q", want, out)
		}
	}
	out, err = call("install", "确认\n", version...)
	if err != nil || !strings.Contains(out, "安装 rcpt-") {
		t.Fatalf("confirmed install: %q %v", out, err)
	}
}
