package knowledge

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func randomToken(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)[:16]
}

func writeCatalogFile(t *testing.T, path string, catalog Catalog) {
	t.Helper()
	raw, err := MarshalCatalog(catalog)
	if err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	service    *Service
	state      *State
	identity   Identity
	path       string
	token      string
	otherToken string
}

func newFixture(t *testing.T, mutate func(*Catalog)) *fixture {
	t.Helper()
	catalog := SyntheticCatalog()
	if mutate != nil {
		mutate(&catalog)
	}
	path := filepath.Join(t.TempDir(), "catalog.json")
	writeCatalogFile(t, path, catalog)
	token, other := randomToken(t), randomToken(t)
	t.Setenv(DefaultCredentialEnv, token)
	t.Setenv(DefaultCredentialEnv+"_OTHER", other)
	service, err := NewService(NewStore(path))
	if err != nil {
		t.Fatal(err)
	}
	state, err := service.Current()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := service.ResolveToken(state, token)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{service: service, state: state, identity: identity, path: path, token: token, otherToken: other}
}

func stockSearch(query string) SearchInput {
	return SearchInput{APIVersion: APIVersion, TaskID: "task_stock_card", Purpose: "coding", Query: query}
}

func intPtr(v int) *int { return &v }

func strPtr(v string) *string { return &v }

func problemCode(t *testing.T, err error) string {
	t.Helper()
	var p *Problem
	if !errors.As(err, &p) {
		t.Fatalf("期望 Problem，实际为 %v", err)
	}
	return p.Code
}

func mustMarshal(t *testing.T, catalog Catalog) []byte {
	t.Helper()
	raw, err := MarshalCatalog(catalog)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestSearchReturnsApprovedRuleAndHidesPrivate(t *testing.T) {
	f := newFixture(t, nil)
	out, err := f.service.Search(context.Background(), f.state, f.identity, stockSearch("库存提示"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "ok" || len(out.Items) == 0 {
		t.Fatalf("期望有命中，实际 %s/%d", out.Status, len(out.Items))
	}
	for _, hit := range out.Items {
		if hit.EvidenceRef == "ev_private_other@1:span_1" {
			t.Fatal("私有条目泄漏")
		}
	}
	if out.View.DeliveryPolicyRevision != 1 || out.View.AuthorizationRevision != 1 {
		t.Fatalf("视图缺少修订字段：%#v", out.View)
	}
}

func TestSearchEmptyAndUnknownDimension(t *testing.T) {
	f := newFixture(t, nil)
	out, err := f.service.Search(context.Background(), f.state, f.identity, stockSearch("完全不存在的检索词xyz"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "empty" || len(out.Items) != 0 || out.NextCursor != nil {
		t.Fatalf("空结果形状错误：%#v", out)
	}
	in := stockSearch("库存提示")
	in.RequiredDimensions = map[string][]string{"unknown_dimension": {"x"}}
	if _, err := f.service.Search(context.Background(), f.state, f.identity, in); problemCode(t, err) != "InvalidQuery" {
		t.Fatal("未知维度必须拒绝")
	}
}

func TestAuthorizationNarrowsTaskPurposeAndScope(t *testing.T) {
	f := newFixture(t, nil)
	cases := []struct {
		name string
		in   SearchInput
		code string
	}{
		{"其他任务", SearchInput{APIVersion: APIVersion, TaskID: "task_other", Purpose: "coding", Query: "库存"}, "AccessDenied"},
		{"未授权用途", SearchInput{APIVersion: APIVersion, TaskID: "task_stock_card", Purpose: "research", Query: "库存"}, "AccessDenied"},
		{"越界对象范围", SearchInput{APIVersion: APIVersion, TaskID: "task_stock_card", Purpose: "coding", Query: "库存", ObjectScope: map[string]string{"repository": "repo_other"}}, "AccessDenied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.service.Search(context.Background(), f.state, f.identity, tc.in); problemCode(t, err) != tc.code {
				t.Fatalf("期望 %s", tc.code)
			}
		})
	}
	in := stockSearch("库存")
	in.AsOf = strPtr("2026-01-02T00:00:00+08:00")
	if _, err := f.service.Search(context.Background(), f.state, f.identity, in); problemCode(t, err) != "InvalidQuery" {
		t.Fatal("未实现的历史查询必须明确拒绝")
	}
}

func TestLifecycleAndFactStatusGating(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*Catalog)
		expected string
	}{
		{"归档", func(c *Catalog) { c.Entries[0].Lifecycle = "archived" }, "NeedsRestore"},
		{"隔离", func(c *Catalog) { c.Entries[0].Lifecycle = "quarantined" }, "NeedsRestore"},
		{"清除", func(c *Catalog) { c.Entries[0].Lifecycle = "purged" }, "EvidenceUnavailable"},
		{"过期事实", func(c *Catalog) { c.Entries[0].FactStatus = "stale" }, "EvidenceUnavailable"},
		{"被取代", func(c *Catalog) { c.Entries[0].FactStatus = "superseded" }, "EvidenceUnavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.mutate)
			entry, _ := f.state.Entry("ev_stock_rule@2:span_1")
			in := FetchInput{APIVersion: APIVersion, TaskID: "task_stock_card", Purpose: "coding",
				EvidenceRef: entry.EvidenceRef, ExpectedDigest: entry.Source.SpanDigest}
			if _, err := f.service.Fetch(context.Background(), f.state, f.identity, in); problemCode(t, err) != tc.expected {
				t.Fatalf("期望 %s", tc.expected)
			}
		})
	}
}

func TestRevocationAfterSearchRejectsFetch(t *testing.T) {
	f := newFixture(t, nil)
	out, err := f.service.Search(context.Background(), f.state, f.identity, stockSearch("库存提示"))
	if err != nil {
		t.Fatal(err)
	}
	view := out.View.QueryView
	catalog := SyntheticCatalog()
	catalog.AuthorizationRevision = 2
	catalog.TaskBindings[0].VisibleEvidenceRefs = []string{"ev_stock_copy@1:span_1"}
	writeCatalogFile(t, f.path, catalog)
	state, err := f.service.Current()
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := state.Entry("ev_stock_rule@2:span_1")
	in := FetchInput{APIVersion: APIVersion, TaskID: "task_stock_card", Purpose: "coding",
		EvidenceRef: entry.EvidenceRef, ExpectedDigest: entry.Source.SpanDigest, QueryView: strPtr(view)}
	if _, err := f.service.Fetch(context.Background(), state, f.identity, in); problemCode(t, err) != "StaleSelection" {
		t.Fatal("撤回后旧查询视图必须失效")
	}
	in.QueryView = nil
	if _, err := f.service.Fetch(context.Background(), state, f.identity, in); problemCode(t, err) != "EvidenceUnavailable" {
		t.Fatal("撤回后精读必须拒绝")
	}
}

func TestCursorBindingAndTampering(t *testing.T) {
	f := newFixture(t, nil)
	in := stockSearch("库存提示")
	in.Limit = intPtr(1)
	first, err := f.service.Search(context.Background(), f.state, f.identity, in)
	if err != nil {
		t.Fatal(err)
	}
	if first.NextCursor == nil || first.Status != "ok" {
		t.Fatalf("正常分页应为 ok 且带游标：%#v", first)
	}
	next := stockSearch("库存提示")
	next.Limit = intPtr(1)
	next.Cursor = first.NextCursor
	second, err := f.service.Search(context.Background(), f.state, f.identity, next)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Items) != 1 || second.Items[0].EvidenceRef == first.Items[0].EvidenceRef {
		t.Fatalf("第二页应返回不同条目：%#v", second.Items)
	}
	tampered := *first.NextCursor
	tampered = tampered[:len(tampered)-1] + "A"
	if tampered == *first.NextCursor {
		tampered = tampered[:len(tampered)-1] + "B"
	}
	bad := next
	bad.Cursor = strPtr(tampered)
	if _, err := f.service.Search(context.Background(), f.state, f.identity, bad); problemCode(t, err) != "CursorStale" {
		t.Fatal("篡改游标必须拒绝")
	}
	otherTask := next
	otherTask.TaskID = "task_other"
	if _, err := f.service.Search(context.Background(), f.state, f.identity, otherTask); problemCode(t, err) != "AccessDenied" {
		t.Fatal("换任务必须先被授权拒绝")
	}
	otherSubject := next
	if _, err := f.service.Search(context.Background(), f.state, Identity{SubjectID: "subject_other", RecipientProfile: "recipient_other"}, otherSubject); problemCode(t, err) != "AccessDenied" {
		t.Fatal("换主体必须被授权拒绝")
	}
	catalog := SyntheticCatalog()
	catalog.GovernanceRevision = 7
	writeCatalogFile(t, f.path, catalog)
	state, err := f.service.Current()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Search(context.Background(), state, f.identity, next); problemCode(t, err) != "CursorStale" {
		t.Fatal("治理修订变化后旧游标必须失效")
	}
}

func TestBudgetProducesPartialOrRejects(t *testing.T) {
	long := strings.Repeat("库存提示边界说明。", 400)
	mutate := func(c *Catalog) {
		c.Entries = append(c.Entries, syntheticEntry("ev_zz_long@1:span_1", "knowledge_long", 1, "长条目", long, long,
			map[string][]string{"what": {"库存提示"}}, map[string]string{"repository": "repo_stock", "version": "commit_demo_1"}, nil, nil))
		c.Entries = append(c.Entries, syntheticEntry("ev_aa_short@1:span_1", "knowledge_short", 1, "短条目", "库存提示的简短说明。", "库存提示的简短说明。",
			map[string][]string{"what": {"库存提示"}}, map[string]string{"repository": "repo_stock", "version": "commit_demo_1"}, nil, nil))
		c.TaskBindings[0].VisibleEvidenceRefs = append(c.TaskBindings[0].VisibleEvidenceRefs, "ev_zz_long@1:span_1", "ev_aa_short@1:span_1")
	}
	f := newFixture(t, mutate)
	in := stockSearch("库存提示")
	in.MaxOutputBytes = intPtr(4096)
	out, err := f.service.Search(context.Background(), f.state, f.identity, in)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "partial" || len(out.PartialReasons) != 1 || out.PartialReasons[0] != "output_budget" || out.NextCursor == nil {
		t.Fatalf("预算截断应产生 partial 且可续查：%#v", out)
	}
	entry, _ := f.state.Entry("ev_zz_long@1:span_1")
	fetch := FetchInput{APIVersion: APIVersion, TaskID: "task_stock_card", Purpose: "coding",
		EvidenceRef: entry.EvidenceRef, ExpectedDigest: entry.Source.SpanDigest, MaxOutputBytes: intPtr(4096)}
	if _, err := f.service.Fetch(context.Background(), f.state, f.identity, fetch); problemCode(t, err) != "BudgetExceeded" {
		t.Fatal("精读超预算必须拒绝而不是截断")
	}
}

func TestCatalogFailClosed(t *testing.T) {
	f := newFixture(t, nil)
	if err := os.WriteFile(f.path, []byte(`{"schema_version":"teda.catalog/1","unknown":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Current(); err == nil {
		t.Fatal("非法目录必须 fail closed")
	}
	t.Setenv(DefaultCredentialEnv, "")
	state, err := ParseCatalog(mustMarshal(t, SyntheticCatalog()))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateCredentials(state); err == nil {
		t.Fatal("缺少凭据环境变量必须报错")
	}
}

func TestEmbeddedToolsMatchGeneratedContract(t *testing.T) {
	generated, err := os.ReadFile(filepath.Join("..", "..", "draft", "retrieval-http-mcp", "mcp-tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(generated) != string(EmbeddedTools()) {
		t.Fatal("包内工具定义与生成物不一致，请重新复制 draft/retrieval-http-mcp/mcp-tools.json")
	}
}
