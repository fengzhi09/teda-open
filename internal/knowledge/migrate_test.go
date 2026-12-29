package knowledge

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"teda/internal/resource"
)

func openTestResourceService(t *testing.T) *resource.Service {
	t.Helper()
	svc, err := resource.Open(resource.Config{
		RootDir: filepath.Join(t.TempDir(), "resource-root"),
	})
	if err != nil {
		t.Fatalf("打开 resource.Service 失败: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

func TestMigrateAuthorizedEntries_SyntheticReplayRevokeAndBadDigest(t *testing.T) {
	ctx := context.Background()
	catalogDir := t.TempDir()
	initRes, err := InitCatalog(catalogDir)
	if err != nil {
		t.Fatalf("InitCatalog 失败: %v", err)
	}
	beforeRaw, err := os.ReadFile(initRes.CatalogPath)
	if err != nil {
		t.Fatalf("读取旧目录失败: %v", err)
	}

	demoToken := "demo_tok_123456"
	otherToken := "other_tok_123456"
	t.Setenv(DefaultCredentialEnv, demoToken)
	t.Setenv(DefaultCredentialEnv+"_OTHER", otherToken)

	store := NewStore(initRes.CatalogPath)
	legacySvc, err := NewService(store)
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}
	resSvc := openTestResourceService(t)

	// 先通过原知识服务执行已授权搜索，确认明确可迁移的 active 引用。
	st, err := legacySvc.Current()
	if err != nil {
		t.Fatalf("Current 失败: %v", err)
	}
	id, err := legacySvc.ResolveToken(st, demoToken)
	if err != nil {
		t.Fatalf("ResolveToken 失败: %v", err)
	}
	searchOut, err := legacySvc.Search(ctx, st, id, SearchInput{
		APIVersion: APIVersion,
		TaskID:     "task_stock_card",
		Purpose:    "coding",
		Query:      "库存提示",
	})
	if err != nil {
		t.Fatalf("旧服务 Search 失败: %v", err)
	}
	if len(searchOut.Items) != 2 {
		t.Fatalf("期望命中 2 条公开 active 证据，实际 %d", len(searchOut.Items))
	}
	refs := []string{searchOut.Items[0].EvidenceRef, searchOut.Items[1].EvidenceRef}

	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "ws_migrated"}
	reader := resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws_migrated"}

	// 先做 DryRun 预检，确认不产生持久化写入。
	dryReport, err := MigrateAuthorizedEntries(ctx, MigrationRequest{
		Legacy:            legacySvc,
		Token:             demoToken,
		TaskID:            "task_stock_card",
		Purpose:           "coding",
		EvidenceRefs:      refs,
		Resource:          resSvc,
		AdminCaller:       admin,
		TargetSource:      "legacy-json",
		TargetWorkspaceID: "ws_migrated",
		DryRun:            true,
	})
	if err != nil {
		t.Fatalf("DryRun 失败: %v", err)
	}
	if !dryReport.DryRun || len(dryReport.Mappings) != 2 {
		t.Fatalf("DryRun 映射数量异常: %+v", dryReport)
	}
	if items, err := resSvc.Search(ctx, reader, resource.SearchRequest{Source: "legacy-json"}); err != nil || len(items) != 0 {
		t.Fatalf("DryRun 不应写入新服务，实际 items=%d err=%v", len(items), err)
	}

	// 正式受控迁移。
	report, err := MigrateAuthorizedEntries(ctx, MigrationRequest{
		Legacy:            legacySvc,
		Token:             demoToken,
		TaskID:            "task_stock_card",
		Purpose:           "coding",
		EvidenceRefs:      refs,
		Resource:          resSvc,
		AdminCaller:       admin,
		TargetSource:      "legacy-json",
		TargetWorkspaceID: "ws_migrated",
		IdempotencyPrefix: "mig-t25",
	})
	if err != nil {
		t.Fatalf("MigrateAuthorizedEntries 失败: %v", err)
	}
	if len(report.Mappings) != 2 {
		t.Fatalf("期望迁移 2 条映射，实际 %d", len(report.Mappings))
	}

	// 验证旧 catalog.json 未被修改或覆盖。
	afterRaw, err := os.ReadFile(initRes.CatalogPath)
	if err != nil {
		t.Fatalf("重读旧目录失败: %v", err)
	}
	if !bytes.Equal(beforeRaw, afterRaw) {
		t.Fatalf("迁移过程不应修改旧目录文件")
	}

	// 验证新服务可检索到迁移后的受控包。
	resItems, err := resSvc.Search(ctx, reader, resource.SearchRequest{Source: "legacy-json"})
	if err != nil {
		t.Fatalf("新服务 Search 失败: %v", err)
	}
	if len(resItems) != 2 {
		t.Fatalf("期望新服务返回 2 个已授权包，实际 %d", len(resItems))
	}

	// 可重放对照：旧服务精读与新服务精读的内容及摘要必须一致。
	replay, err := VerifyMigrationReplay(ctx, ReplayRequest{
		Legacy:       legacySvc,
		Token:        demoToken,
		TaskID:       "task_stock_card",
		Purpose:      "coding",
		Resource:     resSvc,
		ReaderCaller: reader,
		Report:       report,
	})
	if err != nil {
		t.Fatalf("VerifyMigrationReplay 失败: %v", err)
	}
	if len(replay.Items) != 2 {
		t.Fatalf("期望回放 2 条，实际 %d", len(replay.Items))
	}
	for _, it := range replay.Items {
		if !it.Matched || it.ResourceSHA256 == "" || it.LegacySpanDigest == "" {
			t.Fatalf("回放条目未匹配或缺少摘要: %+v", it)
		}
	}

	// 坏摘要拒绝：篡改映射中的目标摘要后，回放对照必须拒绝。
	badReport := *report
	badMappings := append([]MigrationMapping(nil), report.Mappings...)
	badMappings[0].ResourceRef.SHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
	badReport.Mappings = badMappings
	_, err = VerifyMigrationReplay(ctx, ReplayRequest{
		Legacy:       legacySvc,
		Token:        demoToken,
		TaskID:       "task_stock_card",
		Purpose:      "coding",
		Resource:     resSvc,
		ReaderCaller: reader,
		Report:       &badReport,
	})
	if !errors.Is(err, resource.ErrDigestMismatch) {
		t.Fatalf("期望坏摘要返回 ErrDigestMismatch，实际: %v", err)
	}

	// 撤权拒绝：撤销其中一条的新服务授权后，回放对照必须拒绝。
	if _, err := resSvc.RevokeAccess(ctx, admin, report.Mappings[0].Grant); err != nil {
		t.Fatalf("RevokeAccess 失败: %v", err)
	}
	_, err = VerifyMigrationReplay(ctx, ReplayRequest{
		Legacy:       legacySvc,
		Token:        demoToken,
		TaskID:       "task_stock_card",
		Purpose:      "coding",
		Resource:     resSvc,
		ReaderCaller: reader,
		Report:       report,
	})
	if !errors.Is(err, resource.ErrForbidden) {
		t.Fatalf("期望撤权后回放返回 ErrForbidden，实际: %v", err)
	}
}

func TestMigrateAuthorizedEntries_RejectsPermissionLossAndPreservesStoreScope(t *testing.T) {
	ctx := context.Background()
	demoToken := "demo_tok_123456"
	otherToken := "other_tok_123456"
	t.Setenv(DefaultCredentialEnv, demoToken)
	t.Setenv(DefaultCredentialEnv+"_OTHER", otherToken)

	// 1) 包含主体/接收端白名单的私有条目：即使原主体已授权，也不能降级为空间级授权。
	cat := SyntheticCatalog()
	raw, err := MarshalCatalog(cat)
	if err != nil {
		t.Fatalf("MarshalCatalog 失败: %v", err)
	}
	path := filepath.Join(t.TempDir(), "catalog.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("写入目录失败: %v", err)
	}
	store := NewStore(path)
	legacySvc, err := NewService(store)
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}
	resSvc := openTestResourceService(t)
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "ws_private"}

	_, err = MigrateAuthorizedEntries(ctx, MigrationRequest{
		Legacy:            legacySvc,
		Token:             otherToken,
		TaskID:            "task_other",
		Purpose:           "coding",
		EvidenceRefs:      []string{"ev_private_other@1:span_1"},
		Resource:          resSvc,
		AdminCaller:       admin,
		TargetSource:      "legacy-json",
		TargetWorkspaceID: "ws_private",
	})
	if !errors.Is(err, ErrMigrationPermissionLoss) {
		t.Fatalf("期望主体私有条目被 ErrMigrationPermissionLoss 拒绝，实际: %v", err)
	}

	// 2) 包含 store_id 限制的条目：必须原样保留同店限制，绝不降为公共；跨店调用被拒绝。
	storeCat := SyntheticCatalog()
	storeCat.TaskBindings[0].ObjectScope = map[string]string{"store_id": "store_shanghai"}
	storeCat.Entries[0].ObjectScope = map[string]string{"store_id": "store_shanghai"}
	storeCat.Entries[1].ObjectScope = map[string]string{"store_id": "store_shanghai", "user_id": "user_only_1"}
	storeRaw, err := MarshalCatalog(storeCat)
	if err != nil {
		t.Fatalf("MarshalCatalog 失败: %v", err)
	}
	storePath := filepath.Join(t.TempDir(), "store_catalog.json")
	if err := os.WriteFile(storePath, storeRaw, 0o644); err != nil {
		t.Fatalf("写入目录失败: %v", err)
	}
	storeStore := NewStore(storePath)
	storeLegacySvc, err := NewService(storeStore)
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}

	// 包含 user_id 限制的条目必须被拒绝，不降级为公共。
	_, err = MigrateAuthorizedEntries(ctx, MigrationRequest{
		Legacy:            storeLegacySvc,
		Token:             demoToken,
		TaskID:            "task_stock_card",
		Purpose:           "coding",
		EvidenceRefs:      []string{"ev_stock_copy@1:span_1"},
		Resource:          resSvc,
		AdminCaller:       admin,
		TargetSource:      "legacy-store",
		TargetWorkspaceID: "ws_store",
	})
	if !errors.Is(err, ErrMigrationPermissionLoss) {
		t.Fatalf("期望 user_id 限制被 ErrMigrationPermissionLoss 拒绝，实际: %v", err)
	}

	// 试图用不同的 StoreID 覆盖必须被拒绝。
	_, err = MigrateAuthorizedEntries(ctx, MigrationRequest{
		Legacy:            storeLegacySvc,
		Token:             demoToken,
		TaskID:            "task_stock_card",
		Purpose:           "coding",
		EvidenceRefs:      []string{"ev_stock_rule@2:span_1"},
		Resource:          resSvc,
		AdminCaller:       admin,
		TargetSource:      "legacy-store",
		TargetWorkspaceID: "ws_store",
		StoreID:           "store_beijing",
	})
	if !errors.Is(err, ErrMigrationPermissionLoss) {
		t.Fatalf("期望冲突 StoreID 被 ErrMigrationPermissionLoss 拒绝，实际: %v", err)
	}

	// 正常迁移同店条目：Grant.StoreID 必须保留 store_shanghai。
	storeReport, err := MigrateAuthorizedEntries(ctx, MigrationRequest{
		Legacy:            storeLegacySvc,
		Token:             demoToken,
		TaskID:            "task_stock_card",
		Purpose:           "coding",
		EvidenceRefs:      []string{"ev_stock_rule@2:span_1"},
		Resource:          resSvc,
		AdminCaller:       admin,
		TargetSource:      "legacy-store",
		TargetWorkspaceID: "ws_store",
	})
	if err != nil {
		t.Fatalf("同店条目迁移失败: %v", err)
	}
	if storeReport.Mappings[0].Grant.StoreID != "store_shanghai" {
		t.Fatalf("期望保留 store_shanghai，实际: %q", storeReport.Mappings[0].Grant.StoreID)
	}

	// 同店 reader 可回放对照。
	sameStoreReader := resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws_store", StoreID: "store_shanghai"}
	if _, err := VerifyMigrationReplay(ctx, ReplayRequest{
		Legacy:       storeLegacySvc,
		Token:        demoToken,
		TaskID:       "task_stock_card",
		Purpose:      "coding",
		Resource:     resSvc,
		ReaderCaller: sameStoreReader,
		Report:       storeReport,
	}); err != nil {
		t.Fatalf("同店 reader 回放失败: %v", err)
	}

	// 跨店或无店 reader 必须被拒绝（未降级为公共）。
	for _, otherReader := range []resource.Caller{
		{Role: resource.RoleReader, WorkspaceID: "ws_store", StoreID: "store_beijing"},
		{Role: resource.RoleReader, WorkspaceID: "ws_store"},
	} {
		_, err := VerifyMigrationReplay(ctx, ReplayRequest{
			Legacy:       storeLegacySvc,
			Token:        demoToken,
			TaskID:       "task_stock_card",
			Purpose:      "coding",
			Resource:     resSvc,
			ReaderCaller: otherReader,
			Report:       storeReport,
		})
		if !errors.Is(err, resource.ErrForbidden) {
			t.Fatalf("期望跨店/无店 reader (%+v) 被 ErrForbidden 拒绝，实际: %v", otherReader, err)
		}
	}
}

func TestMigrateAuthorizedEntries_RespectsLegacyAuthBudgetAndAdminRole(t *testing.T) {
	ctx := context.Background()
	demoToken := "demo_tok_123456"
	otherToken := "other_tok_123456"
	t.Setenv(DefaultCredentialEnv, demoToken)
	t.Setenv(DefaultCredentialEnv+"_OTHER", otherToken)

	cat := SyntheticCatalog()
	raw, err := MarshalCatalog(cat)
	if err != nil {
		t.Fatalf("MarshalCatalog 失败: %v", err)
	}
	path := filepath.Join(t.TempDir(), "catalog.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("写入目录失败: %v", err)
	}
	store := NewStore(path)
	legacySvc, err := NewService(store)
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}
	resSvc := openTestResourceService(t)
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "ws_check"}

	// 未授权凭据必须被旧服务拒绝。
	_, err = MigrateAuthorizedEntries(ctx, MigrationRequest{
		Legacy:            legacySvc,
		Token:             "wrong_tok_123456",
		TaskID:            "task_stock_card",
		Purpose:           "coding",
		EvidenceRefs:      []string{"ev_stock_rule@2:span_1"},
		Resource:          resSvc,
		AdminCaller:       admin,
		TargetSource:      "legacy-json",
		TargetWorkspaceID: "ws_check",
	})
	var prob *Problem
	if !errors.As(err, &prob) || prob.Code != "AccessDenied" {
		t.Fatalf("期望错误凭据返回 AccessDenied，实际: %v", err)
	}

	// 超出合法预算范围必须被旧服务拒绝。
	_, err = MigrateAuthorizedEntries(ctx, MigrationRequest{
		Legacy:            legacySvc,
		Token:             demoToken,
		TaskID:            "task_stock_card",
		Purpose:           "coding",
		EvidenceRefs:      []string{"ev_stock_rule@2:span_1"},
		MaxBytes:          10,
		Resource:          resSvc,
		AdminCaller:       admin,
		TargetSource:      "legacy-json",
		TargetWorkspaceID: "ws_check",
	})
	if !errors.As(err, &prob) || prob.Code != "InvalidQuery" {
		t.Fatalf("期望非法预算返回 InvalidQuery，实际: %v", err)
	}

	// 非 admin 调用方必须被 resource 拒绝。
	_, err = MigrateAuthorizedEntries(ctx, MigrationRequest{
		Legacy:            legacySvc,
		Token:             demoToken,
		TaskID:            "task_stock_card",
		Purpose:           "coding",
		EvidenceRefs:      []string{"ev_stock_rule@2:span_1"},
		Resource:          resSvc,
		AdminCaller:       resource.Caller{Role: resource.RoleReader, WorkspaceID: "ws_check"},
		TargetSource:      "legacy-json",
		TargetWorkspaceID: "ws_check",
	})
	if !errors.Is(err, resource.ErrForbidden) {
		t.Fatalf("期望非 admin 返回 ErrForbidden，实际: %v", err)
	}
}
