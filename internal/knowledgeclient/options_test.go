package knowledgeclient_test

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"teda/internal/knowledge"
	"teda/internal/knowledgeclient"
)

func TestSearchWithOptionsFiltersKnowledgeAndExperienceOverRealHTTP(t *testing.T) {
	catalog := knowledge.SyntheticCatalog()
	expText := "修改边界阈值前先建立临界值对照用例。"
	expEntry := knowledge.Entry{
		EvidenceRef:        "ev_exp_boundary@1:span_1",
		ContextItemID:      "exp_boundary_check",
		Revision:           1,
		ResourceKind:       knowledge.ResourceKindExperience,
		OriginTaskID:       "task_stock_card",
		Title:              "边界值对照验证经验",
		Text:               expText,
		SourceText:         expText,
		Tags:               map[string][]string{"deliverable": {"code_patch"}, "intent": {"modify_code"}},
		RequiredDimensions: []string{},
		ObjectScope:        map[string]string{"repository": "repo_stock", "version": "commit_demo_1"},
		Source: knowledge.Source{
			SnapshotRef:     "snapshot_exp_boundary@1",
			UpstreamVersion: "upstream_exp_boundary_1",
			Locator:         "lines:1-1",
			ContentDigest:   knowledge.Digest([]byte(expText)),
			SpanDigest:      knowledge.Digest([]byte(expText)),
		},
		Validation: knowledge.Validation{
			SourceFaithfulness:      "pass",
			ProfessionalCorrectness: "pass",
			TaskApplicability:       "pass",
			RecordRef:               "validation_exp_boundary_1",
		},
		AllowedSubjects:   []string{"subject_demo"},
		AllowedRecipients: []string{"recipient_local_agent"},
		FactStatus:        "current",
		Lifecycle:         "present",
		ValidFrom:         "2026-01-01T00:00:00+08:00",
	}
	catalog.Entries = append(catalog.Entries, expEntry)
	catalog.TaskBindings[0].VisibleEvidenceRefs = append(catalog.TaskBindings[0].VisibleEvidenceRefs, expEntry.EvidenceRef)

	path := filepath.Join(t.TempDir(), "catalog.json")
	raw, err := knowledge.MarshalCatalog(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(knowledge.DefaultCredentialEnv, token)
	t.Setenv(knowledge.DefaultCredentialEnv+"_OTHER", "other-token-9876543210")

	svc, err := knowledge.NewService(knowledge.NewStore(path))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := svc.Routes(knowledge.DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	cli := newClient(t, knowledgeclient.Config{URL: ts.URL, Token: token, TaskID: taskID, Purpose: "coding"})
	ctx := context.Background()

	// 1. 维度筛选已核验经验。
	expOut, err := cli.SearchWithOptions(ctx, knowledgeclient.SearchOptions{
		Query: "无直接词项重合查询",
		RequiredDimensions: map[string][]string{
			knowledge.DimensionResourceKind: {knowledge.ResourceKindExperience},
			"deliverable":                   {"code_patch"},
		},
		Limit: 5,
	})
	if err != nil {
		t.Fatalf("SearchWithOptions experience: %v", err)
	}
	if expOut.Status != "ok" || len(expOut.Items) != 1 || expOut.Items[0].EvidenceRef != expEntry.EvidenceRef {
		t.Fatalf("应仅命中已核验经验：%+v", expOut)
	}
	if !slices.Contains(expOut.Items[0].MatchedDimensions, "deliverable") {
		t.Fatalf("应包含匹配维度标签：%+v", expOut.Items[0].MatchedDimensions)
	}

	// 2. 筛选普通知识，不应混入经验条目。
	knowOut, err := cli.SearchWithOptions(ctx, knowledgeclient.SearchOptions{
		Query:              "库存提示",
		RequiredDimensions: map[string][]string{knowledge.DimensionResourceKind: {knowledge.ResourceKindKnowledge}},
		Limit:              10,
	})
	if err != nil {
		t.Fatalf("SearchWithOptions knowledge: %v", err)
	}
	if knowOut.Status != "ok" || len(knowOut.Items) == 0 {
		t.Fatalf("应命中授权知识：%+v", knowOut)
	}
	for _, hit := range knowOut.Items {
		if hit.EvidenceRef == expEntry.EvidenceRef {
			t.Fatalf("knowledge 查询不得混入经验条目")
		}
	}

	// 3. 非法 limit 拒绝，不发出请求。
	if _, err := cli.SearchWithOptions(ctx, knowledgeclient.SearchOptions{Query: "库存", Limit: 51}); errorCode(t, err) != knowledgeclient.CodeInvalidArgs {
		t.Fatalf("超限 limit 应返回 InvalidArgument，实际 %v", err)
	}
	if _, err := cli.SearchWithOptions(ctx, knowledgeclient.SearchOptions{Query: "库存", Limit: -1}); errorCode(t, err) != knowledgeclient.CodeInvalidArgs {
		t.Fatalf("负 limit 应返回 InvalidArgument，实际 %v", err)
	}
}
