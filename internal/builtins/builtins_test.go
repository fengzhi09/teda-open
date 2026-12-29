package builtins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"teda/draft/suites"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/resourceapi"
)

func int64Ptr(v int64) *int64 { return &v }

func basePresalesRequest() presales.Request {
	return presales.Request{
		InvocationID:  "inv-builtins-1",
		GoalRevision:  "goal-rev-1",
		Operation:     presales.OpRecommend,
		Store:         "A",
		Team:          "T1",
		Currency:      "CNY",
		BudgetFen:     int64Ptr(30000),
		Limit:         2,
		Occasion:      "通勤",
		CustomerWords: "通勤，纯色优先，每件不超过 300 元，想看两款",
		Preferences:   []string{"纯色"},
	}
}

func TestOpenDualPackagesAndSQLiteIsolation(t *testing.T) {
	ctx := context.Background()
	// 故意在目录名中包含空格和 #，验证 SQLite URI 编码安全。
	dir := filepath.Join(t.TempDir(), "store #1 with space")
	ws := "ws-main"

	cat, err := Open(ctx, dir, ws)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer func() { _ = cat.Close() }()

	// Caller 必须是非管理身份，不能执行管理操作。
	caller := cat.Caller()
	if caller.Role != resource.RoleReader || caller.WorkspaceID != ws {
		t.Fatalf("Caller 异常: %+v", caller)
	}
	if _, err := cat.Service().RevokeAccess(ctx, caller, resource.GrantRequest{
		WorkspaceID: ws, Source: SourceBuiltin, PackageID: PackageCodingID,
	}); !errors.Is(err, resource.ErrForbidden) {
		t.Fatalf("非管理 Caller 撤权应被拒，got %v", err)
	}

	// 不开放宿主磁盘路径导入白名单，防止访问真实宿主资料。
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: ws}
	if _, err := cat.Service().ImportFromRoot(ctx, admin, resource.ImportRequest{
		Source: "host", SrcDir: t.TempDir(),
	}); !errors.Is(err, resource.ErrUntrustedRoot) {
		t.Fatalf("宿主路径导入应返回 ErrUntrustedRoot，got %v", err)
	}

	// 验证 ListDocs 返回两个预置套件及真实修订和全部文件摘要。
	listed, err := cat.ListDocs(ctx, "")
	if err != nil {
		t.Fatalf("ListDocs 失败: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("期望 2 个预置套件，实际 %d: %+v", len(listed), listed)
	}

	bySuite := map[string]SuiteDocs{}
	for _, sd := range listed {
		bySuite[sd.SuiteID] = sd
	}

	coding, ok := bySuite[SuiteCodingID]
	if !ok {
		t.Fatalf("缺少 %s", SuiteCodingID)
	}
	if coding.PackageID != PackageCodingID || coding.Revision != SuiteCodingRevision || coding.EntryPath != "coding.md" {
		t.Fatalf("coding 元信息不符: %+v", coding)
	}
	if len(coding.Docs) != 3 {
		t.Fatalf("coding 应含 3 份可查文件，实际 %d: %+v", len(coding.Docs), coding.Docs)
	}

	cs, ok := bySuite[SuiteCustomerServiceID]
	if !ok {
		t.Fatalf("缺少 %s", SuiteCustomerServiceID)
	}
	if cs.PackageID != PackageCustomerService || cs.Revision != SuiteCustomerServiceRev || cs.EntryPath != "customer-service.md" {
		t.Fatalf("customer-service 元信息不符: %+v", cs)
	}
	if len(cs.Docs) != 6 {
		t.Fatalf("customer-service 应含总纲 + 五篇共 6 份文件，实际 %d: %+v", len(cs.Docs), cs.Docs)
	}

	// 逐个文件核对精读字节与内嵌原文完全一致（含 coding 两份 JSON 说明且绝不执行）。
	checkFile := func(suiteID string, rev int, relPath string, expectedDigest string) {
		t.Helper()
		want, err := fs.ReadFile(suites.FS, relPath)
		if err != nil {
			t.Fatalf("读取内嵌原文 %s 失败: %v", relPath, err)
		}
		got, err := cat.FetchFile(ctx, suiteID, rev, relPath, expectedDigest)
		if err != nil {
			t.Fatalf("FetchFile %s@%d %s 失败: %v", suiteID, rev, relPath, err)
		}
		if !got.StaticOnly {
			t.Fatalf("%s 应标记 StaticOnly=true", relPath)
		}
		if !bytes.Equal(got.Content, want) {
			t.Fatalf("%s 内容与原文不一致", relPath)
		}
		if got.SHA256 != sha256Hex(want) {
			t.Fatalf("%s 摘要不一致: got=%s want=%s", relPath, got.SHA256, sha256Hex(want))
		}
		if strings.HasSuffix(relPath, ".json") && !json.Valid(got.Content) {
			t.Fatalf("%s 不是合法 JSON", relPath)
		}
	}

	for _, d := range coding.Docs {
		checkFile(SuiteCodingID, SuiteCodingRevision, d.RelPath, d.SHA256)
	}
	for _, d := range cs.Docs {
		checkFile(SuiteCustomerServiceID, SuiteCustomerServiceRev, d.RelPath, d.SHA256)
	}

	// 校验章节级精读同样可用。
	if len(coding.Sections) == 0 {
		t.Fatalf("coding 应提取出章节摘要")
	}
	secRes, err := cat.ReadFile(ctx, ReadFileRequest{
		SuiteID:        SuiteCodingID,
		Revision:       SuiteCodingRevision,
		SectionID:      coding.Sections[0].ID,
		ExpectedDigest: coding.Sections[0].SHA256,
	})
	if err != nil || len(secRes.Content) == 0 {
		t.Fatalf("章节精读失败: res=%+v err=%v", secRes, err)
	}

	// 验证 SQLite relations.db 不保存任何 MD 正文或 JSON 定义体，原文只落在 packages/。
	dbBytes, err := os.ReadFile(filepath.Join(dir, "relations.db"))
	if err != nil {
		t.Fatalf("读取 relations.db 失败: %v", err)
	}
	for _, bodySnippet := range []string{
		"禁止自动合入、推送或部署",
		"verification.bind_candidate@1",
		"l2.change_and_self_test@1",
		"禁止直接联系顾客、下单、锁库存",
		"一次只问会改变下一步判断的问题",
		"金额按同一币种的最小单位比较",
	} {
		if bytes.Contains(dbBytes, []byte(bodySnippet)) {
			t.Fatalf("SQLite relations.db 泄漏了正文片段: %q", bodySnippet)
		}
	}

	// 验证 PackageFS 可直接预检，不重复复制文件。
	pkgFS, err := PackageFS(SuiteCodingID)
	if err != nil {
		t.Fatalf("PackageFS 失败: %v", err)
	}
	pf, err := cat.Service().PreflightImportFS(ctx, admin, SourceBuiltin, pkgFS, ".")
	if err != nil || !pf.AlreadyExists || pf.Conflict {
		t.Fatalf("PreflightImportFS 结果异常: pf=%+v err=%v", pf, err)
	}
}

func TestMissingAndTamperedFiles(t *testing.T) {
	ctx := context.Background()

	// 1. 源材料缺失时，openWithFS 明确失败且不产生可用目录。
	incompleteFS := cloneSuitesToMapFS(t)
	delete(incompleteFS, "customer-service/review.md")
	if _, err := openWithFS(ctx, filepath.Join(t.TempDir(), "missing-src"), "ws-1", incompleteFS); !errors.Is(err, ErrInvalidSuite) {
		t.Fatalf("缺少分篇材料应返回 ErrInvalidSuite，got %v", err)
	}

	incompleteCodingFS := cloneSuitesToMapFS(t)
	delete(incompleteCodingFS, "coding.verify.json")
	if _, err := openWithFS(ctx, filepath.Join(t.TempDir(), "missing-json"), "ws-1", incompleteCodingFS); !errors.Is(err, ErrInvalidSuite) {
		t.Fatalf("缺少 coding.verify.json 应返回 ErrInvalidSuite，got %v", err)
	}

	// 2. 安装后磁盘文件缺失或被篡改，精读与重启均不掩盖。
	dir := t.TempDir()
	cat, err := Open(ctx, dir, "ws-1")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	verifyDiskPath := filepath.Join(dir, "packages", SourceBuiltin, PackageCodingID, "1", "coding.verify.json")
	if err := os.Remove(verifyDiskPath); err != nil {
		t.Fatalf("删除磁盘文件失败: %v", err)
	}
	if _, err := cat.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "coding.verify.json", ""); !errors.Is(err, resource.ErrNotFound) {
		t.Fatalf("磁盘缺失应返回 ErrNotFound，got %v", err)
	}

	selectDiskPath := filepath.Join(dir, "packages", SourceBuiltin, PackageCustomerService, "2", "customer-service", "select.md")
	if err := os.WriteFile(selectDiskPath, []byte("# 被篡改的分篇\n"), 0o644); err != nil {
		t.Fatalf("篡改文件失败: %v", err)
	}
	if _, err := cat.FetchFile(ctx, SuiteCustomerServiceID, SuiteCustomerServiceRev, "customer-service/select.md", ""); !errors.Is(err, resource.ErrDigestMismatch) {
		t.Fatalf("磁盘篡改应返回 ErrDigestMismatch，got %v", err)
	}

	// 错摘要与超预算均必须拒绝。
	if _, err := cat.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "coding.md", strings.Repeat("0", 64)); !errors.Is(err, resource.ErrDigestMismatch) {
		t.Fatalf("错误摘要应返回 ErrDigestMismatch，got %v", err)
	}
	if _, err := cat.ReadFile(ctx, ReadFileRequest{
		SuiteID:  SuiteCodingID,
		Revision: SuiteCodingRevision,
		RelPath:  "coding.md",
		MaxBytes: 12,
	}); !errors.Is(err, resource.ErrBudgetExceeded) {
		t.Fatalf("超出预算应返回 ErrBudgetExceeded，got %v", err)
	}

	// 重启后不静默修复已缺失文件。
	_ = cat.Close()
	cat2, err := Open(ctx, dir, "ws-1")
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = cat2.Close() }()
	if _, err := cat2.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "coding.verify.json", ""); !errors.Is(err, resource.ErrNotFound) {
		t.Fatalf("重启不应静默恢复缺失文件，期望 ErrNotFound，got %v", err)
	}
}

func TestCrossSuiteAndThirdPartyIsolation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ws := "ws-iso"

	cat, err := Open(ctx, dir, ws)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 1. 禁止跨套件读取文件。
	if _, err := cat.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "customer-service.md", ""); !errors.Is(err, resource.ErrNotFound) {
		t.Fatalf("coding 套件读取 customer-service.md 应拒绝，got %v", err)
	}
	if _, err := cat.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "customer-service/clarify.md", ""); !errors.Is(err, resource.ErrNotFound) {
		t.Fatalf("coding 套件读取 clarify.md 应拒绝，got %v", err)
	}
	if _, err := cat.FetchFile(ctx, SuiteCustomerServiceID, SuiteCustomerServiceRev, "coding.md", ""); !errors.Is(err, resource.ErrNotFound) {
		t.Fatalf("customer-service 套件读取 coding.md 应拒绝，got %v", err)
	}
	if _, err := cat.FetchFile(ctx, SuiteCustomerServiceID, SuiteCustomerServiceRev, "coding.execute.json", ""); !errors.Is(err, resource.ErrNotFound) {
		t.Fatalf("customer-service 套件读取 coding.execute.json 应拒绝，got %v", err)
	}

	// 2. 路径越界、内部清单、未知套件和非法版本全部拒绝。
	for _, badPath := range []string{
		"../teda.customer-service/2/customer-service.md",
		"/etc/passwd",
		`customer-service\clarify.md`,
	} {
		if _, err := cat.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, badPath, ""); !errors.Is(err, resource.ErrPathUnsafe) {
			t.Fatalf("越界路径 %q 应返回 ErrPathUnsafe，got %v", badPath, err)
		}
	}
	if _, err := cat.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "resource.yaml", ""); !errors.Is(err, resource.ErrForbidden) {
		t.Fatalf("直接读取 resource.yaml 应返回 ErrForbidden，got %v", err)
	}
	if _, err := cat.ListDocs(ctx, "thirdparty/unknown"); !errors.Is(err, ErrUnknownSuite) {
		t.Fatalf("未知套件 ListDocs 应返回 ErrUnknownSuite，got %v", err)
	}
	if _, err := cat.FetchFile(ctx, "thirdparty/unknown", 1, "index.md", ""); !errors.Is(err, ErrUnknownSuite) {
		t.Fatalf("未知套件 FetchFile 应返回 ErrUnknownSuite，got %v", err)
	}
	if _, err := cat.FetchFile(ctx, SuiteCodingID, 0, "coding.md", ""); !errors.Is(err, resource.ErrInvalidArgument) {
		t.Fatalf("浮动修订 0 应返回 ErrInvalidArgument，got %v", err)
	}
	if _, err := cat.FetchFile(ctx, SuiteCodingID, 2, "coding.md", ""); !errors.Is(err, resource.ErrNotFound) {
		t.Fatalf("不存在修订应返回 ErrNotFound，got %v", err)
	}

	// 3. 禁止自动给第三方资源授权（即使重启也不授权）。
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: ws}
	thirdPartyFS := fstest.MapFS{
		"resource.yaml": &fstest.MapFile{Data: []byte("id: vendor.secret\nrevision: 1\ntitle: 第三方包\ndocument: index.md\n")},
		"index.md":      &fstest.MapFile{Data: []byte("# 第三方秘密\nSECRET_VENDOR_BODY\n")},
	}
	if _, err := cat.Service().ImportFromFS(ctx, admin, resource.ImportRequest{
		Source: "thirdparty", Activate: true,
	}, thirdPartyFS, "."); err != nil {
		t.Fatalf("导入第三方包失败: %v", err)
	}
	_ = cat.Close()

	cat2, err := Open(ctx, dir, ws)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = cat2.Close() }()

	allVisible, err := cat2.Service().Search(ctx, cat2.Caller(), resource.SearchRequest{})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	for _, it := range allVisible {
		if it.Ref.Source == "thirdparty" || it.Ref.PackageID == "vendor.secret" {
			t.Fatalf("第三方资源绝不应自动授权给工作区: %+v", it)
		}
	}
	if _, err := cat2.Service().Fetch(ctx, cat2.Caller(), resource.FetchRequest{
		Ref: resource.Ref{Source: "thirdparty", PackageID: "vendor.secret", Revision: 1},
	}); !errors.Is(err, resource.ErrForbidden) {
		t.Fatalf("未授权第三方资源精读应返回 ErrForbidden，got %v", err)
	}
}

func TestRevokeDisableRollbackSurviveRestartAndRebuild(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ws1 := "ws-1"
	ws2 := "ws-2"
	wsPreRevoked := "ws-pre-revoked"

	cat, err := Open(ctx, dir, ws1)
	if err != nil {
		t.Fatalf("Open ws1: %v", err)
	}
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: ws1}

	// 导入一个历史修订 rev 1 并回退 customer-service 到 rev 1。
	csRev1FS := makeCustomerServiceRev1FS()
	if _, err := cat.Service().ImportFromFS(ctx, admin, resource.ImportRequest{
		Source: SourceBuiltin, Activate: false,
	}, csRev1FS, "."); err != nil {
		t.Fatalf("导入 customer-service rev 1 失败: %v", err)
	}
	if _, err := cat.Service().Rollback(ctx, admin, SourceBuiltin, PackageCustomerService, 1); err != nil {
		t.Fatalf("回退到 rev 1 失败: %v", err)
	}

	// 撤权 ws1 对 customer-service 的访问，并停用 coding。
	if _, err := cat.Service().RevokeAccess(ctx, admin, resource.GrantRequest{
		WorkspaceID: ws1, Source: SourceBuiltin, PackageID: PackageCustomerService,
	}); err != nil {
		t.Fatalf("撤权失败: %v", err)
	}
	if _, err := cat.Service().SetEnabled(ctx, admin, SourceBuiltin, PackageCodingID, false); err != nil {
		t.Fatalf("停用 coding 失败: %v", err)
	}
	// 提前对尚未打开过的 ws-pre-revoked 显式撤权。
	if _, err := cat.Service().RevokeAccess(ctx, admin, resource.GrantRequest{
		WorkspaceID: wsPreRevoked, Source: SourceBuiltin, PackageID: PackageCustomerService,
	}); err != nil {
		t.Fatalf("预撤权 wsPreRevoked 失败: %v", err)
	}
	_ = cat.Close()

	// 1. 重启后：已撤权、已停用、已回退全部保持，绝不恢复。
	cat2, err := Open(ctx, dir, ws1)
	if err != nil {
		t.Fatalf("Reopen ws1: %v", err)
	}
	if docs, err := cat2.ListDocs(ctx, ""); err != nil || len(docs) != 0 {
		t.Fatalf("重启后 ws1 应看不到已停用和已撤权的套件，got len=%d err=%v", len(docs), err)
	}
	if _, err := cat2.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "coding.md", ""); !errors.Is(err, resource.ErrDisabled) {
		t.Fatalf("重启后 coding 应保持停用(ErrDisabled)，got %v", err)
	}
	if _, err := cat2.FetchFile(ctx, SuiteCustomerServiceID, SuiteCustomerServiceRev, "customer-service.md", ""); !errors.Is(err, resource.ErrForbidden) {
		t.Fatalf("重启后 customer-service 应保持撤权(ErrForbidden)，got %v", err)
	}
	if _, err := cat2.Presales(ctx); !errors.Is(err, presales.ErrForbidden) {
		t.Fatalf("重启后 Presales 应拒绝已撤权工作区，got %v", err)
	}

	// 2. 删除初始化状态文件并重建索引后再重启：仍不恢复撤权、停用与回退。
	if _, err := cat2.Service().RebuildIndex(ctx, admin); err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	_ = cat2.Close()
	if err := os.Remove(filepath.Join(dir, stateFileName)); err != nil {
		t.Fatalf("删除状态文件失败: %v", err)
	}

	cat3, err := Open(ctx, dir, ws1)
	if err != nil {
		t.Fatalf("Reopen ws1 after state removal: %v", err)
	}
	defer func() { _ = cat3.Close() }()
	if _, err := cat3.FetchFile(ctx, SuiteCustomerServiceID, SuiteCustomerServiceRev, "customer-service.md", ""); !errors.Is(err, resource.ErrForbidden) {
		t.Fatalf("删除状态文件并重建索引后，已撤权仍不得恢复，got %v", err)
	}
	if _, err := cat3.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "coding.md", ""); !errors.Is(err, resource.ErrDisabled) {
		t.Fatalf("删除状态文件后，已停用仍不得恢复，got %v", err)
	}

	// 3. 新工作区 ws2 首次打开可看到回退后的 rev 1（而非被恢复到 rev 2），且不影响 ws1。
	catWS2, err := Open(ctx, dir, ws2)
	if err != nil {
		t.Fatalf("Open ws2: %v", err)
	}
	defer func() { _ = catWS2.Close() }()
	ws2Docs, err := catWS2.ListDocs(ctx, SuiteCustomerServiceID)
	if err != nil || len(ws2Docs) != 1 || ws2Docs[0].Revision != 1 {
		t.Fatalf("ws2 应看到回退后的修订 1，实际 %+v err=%v", ws2Docs, err)
	}
	// ws1 仍保持撤权。
	if _, err := cat3.FetchFile(ctx, SuiteCustomerServiceID, 1, "customer-service.md", ""); !errors.Is(err, resource.ErrForbidden) {
		t.Fatalf("ws2 初始化不应影响 ws1 撤权状态，got %v", err)
	}

	// 4. 预先被撤权的 wsPreRevoked 首次 Open 也不得恢复权限。
	catPre, err := Open(ctx, dir, wsPreRevoked)
	if err != nil {
		t.Fatalf("Open wsPreRevoked: %v", err)
	}
	defer func() { _ = catPre.Close() }()
	if _, err := catPre.Presales(ctx); !errors.Is(err, presales.ErrForbidden) {
		t.Fatalf("预撤权工作区首次 Open 不得恢复授权，got %v", err)
	}
}

func TestPresalesLazyReadSyntheticSourceAndPostConstructRevoke(t *testing.T) {
	ctx := context.Background()

	// 1. 删除非必要分篇（clarify.md）后仍能完成 base 推荐，证明 base 绝不读取 clarify.md 正文，
	//    同时 Presales(ctx) 构造阶段不读取任何正文。
	t.Run("base_skips_clarify_and_marks_synthetic_source", func(t *testing.T) {
		dir := t.TempDir()
		cat, err := Open(ctx, dir, "ws-presales-base")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = cat.Close() }()

		clarifyDisk := filepath.Join(dir, "packages", SourceBuiltin, PackageCustomerService, "2", "customer-service", "clarify.md")
		if err := os.Remove(clarifyDisk); err != nil {
			t.Fatalf("移除 clarify.md 失败: %v", err)
		}

		deps, err := cat.Presales(ctx)
		if err != nil {
			t.Fatalf("Presales 构造不应读取 clarify.md，got %v", err)
		}
		if deps.Suite.ID != SuiteCustomerServiceID || deps.Suite.Revision != "2" || deps.EntryPath != "customer-service.md" {
			t.Fatalf("Presales Suite/EntryPath 异常: %+v", deps)
		}

		res, err := presales.Run(ctx, basePresalesRequest(), deps)
		if err != nil {
			t.Fatalf("presales.Run(base) 失败: %v", err)
		}
		if res.Status != presales.StatusDraft {
			t.Fatalf("期望 StatusDraft，实际 %s (%s: %s)", res.Status, res.Reason, res.Summary)
		}
		if !slices.Equal(res.Receipts(), []string{"A1"}) {
			t.Fatalf("期望回执 [A1]，实际 %v", res.Receipts())
		}
		if res.Sent || res.Writes != 0 {
			t.Fatalf("禁止发送与写入: sent=%v writes=%d", res.Sent, res.Writes)
		}
		if res.Evidence == nil || !res.Evidence.Synthetic || res.Evidence.Source != SyntheticDemoSourceID {
			t.Fatalf("动态货源必须标明来自合成 DemoCatalog: %+v", res.Evidence)
		}
		if res.Draft == nil || !res.Draft.Synthetic {
			t.Fatalf("草稿应透传合成货源标记: %+v", res.Draft)
		}
		gotParts := make([]string, 0, len(res.SOP))
		for _, u := range res.SOP {
			gotParts = append(gotParts, u.Part)
			if u.Revision != "2" || u.SHA256 == "" {
				t.Fatalf("SOP 取证记录不完整: %+v", u)
			}
		}
		wantParts := []string{"sop", "evidence", "select", "compose", "review"}
		if !slices.Equal(gotParts, wantParts) {
			t.Fatalf("base 读取分篇应为 %v，实际 %v", wantParts, gotParts)
		}
	})

	// 2. 缺预算只追问：删除其余四篇文件，仍能构造 Presales 并完成 unknown_budget，
	//    证明绝不读取未需分篇正文，也不查商品。
	t.Run("unknown_budget_never_reads_unused_parts", func(t *testing.T) {
		dir := t.TempDir()
		cat, err := Open(ctx, dir, "ws-presales-ask")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = cat.Close() }()

		pkgDir := filepath.Join(dir, "packages", SourceBuiltin, PackageCustomerService, "2", "customer-service")
		for _, unused := range []string{"evidence.md", "select.md", "compose.md", "review.md"} {
			if err := os.Remove(filepath.Join(pkgDir, unused)); err != nil {
				t.Fatalf("移除 %s 失败: %v", unused, err)
			}
		}

		deps, err := cat.Presales(ctx)
		if err != nil {
			t.Fatalf("Presales 构造不应读取未需分篇，got %v", err)
		}

		req := basePresalesRequest()
		req.BudgetFen = nil
		res, err := presales.Run(ctx, req, deps)
		if err != nil {
			t.Fatalf("presales.Run(unknown_budget) 失败: %v", err)
		}
		if res.Status != presales.StatusAskUser || res.Reason != presales.ReasonMissingBudget {
			t.Fatalf("期望 ask_user/missing_budget，实际 %s/%s", res.Status, res.Reason)
		}
		if res.Evidence != nil || res.Draft != nil {
			t.Fatalf("缺预算不得查询商品或生成草稿: evidence=%+v draft=%+v", res.Evidence, res.Draft)
		}
		gotParts := make([]string, 0, len(res.SOP))
		for _, u := range res.SOP {
			gotParts = append(gotParts, u.Part)
		}
		if !slices.Equal(gotParts, []string{"sop", "clarify"}) {
			t.Fatalf("unknown_budget 仅应读取 [sop clarify]，实际 %v", gotParts)
		}

		// 若此时带着预算运行，因为 evidence.md 确实缺失，必须阻塞。
		blocked, err := presales.Run(ctx, basePresalesRequest(), deps)
		if err == nil || blocked.Status != presales.StatusBlocked || blocked.Reason != presales.ReasonDocUnavailable {
			t.Fatalf("缺失 evidence.md 时应阻塞(doc_unavailable)，实际 status=%s reason=%s err=%v", blocked.Status, blocked.Reason, err)
		}
	})

	// 3. 撤权或停用后，已构造的 deps 也不能再查到文档；同时验证禁止跨套件读取与拒绝发送。
	t.Run("revoke_and_disable_block_already_built_deps", func(t *testing.T) {
		dir := t.TempDir()
		ws := "ws-presales-revoke"
		cat, err := Open(ctx, dir, ws)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = cat.Close() }()

		deps, err := cat.Presales(ctx)
		if err != nil {
			t.Fatalf("Presales: %v", err)
		}

		// 构造完成后直接尝试跨套件读取，必须被拒。
		if _, err := deps.Docs.ReadDoc(ctx, presales.DocRequest{
			Ref: presales.DocRef{
				Suite: presales.SuiteRef{ID: SuiteCodingID, Revision: "1"},
				Part:  presales.PartEntry,
				Path:  "coding.md",
			},
		}); !errors.Is(err, presales.ErrForbidden) {
			t.Fatalf("跨套件 ReadDoc 应返回 presales.ErrForbidden，got %v", err)
		}
		// 禁止读取非总纲声明文件（如 example.md）。
		if _, err := deps.Docs.ReadDoc(ctx, presales.DocRequest{
			Ref: presales.DocRef{
				Suite: deps.Suite,
				Part:  presales.PartClarify,
				Path:  "customer-service/example.md",
			},
		}); !errors.Is(err, presales.ErrForbidden) {
			t.Fatalf("伪造分篇路径读取 example.md 应返回 presales.ErrForbidden，got %v", err)
		}

		// 禁止发送直接拒绝且零读取。
		sendReq := basePresalesRequest()
		sendReq.Operation = presales.OpSend
		sendRes, err := presales.Run(ctx, sendReq, deps)
		if err != nil || sendRes.Status != presales.StatusDenied || sendRes.Reason != presales.ReasonForbiddenSend || len(sendRes.SOP) != 0 {
			t.Fatalf("forbidden_send 异常: res=%+v err=%v", sendRes, err)
		}

		// 撤权后，复用旧 deps 必须立刻被拒。
		admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: ws}
		if _, err := cat.Service().RevokeAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: ws, Source: SourceBuiltin, PackageID: PackageCustomerService,
		}); err != nil {
			t.Fatalf("RevokeAccess: %v", err)
		}
		revokedRes, err := presales.Run(ctx, basePresalesRequest(), deps)
		if err == nil || revokedRes.Status != presales.StatusBlocked || revokedRes.Reason != presales.ReasonAccessDenied {
			t.Fatalf("撤权后复用旧 deps 应阻塞(access_denied)，实际 status=%s reason=%s err=%v", revokedRes.Status, revokedRes.Reason, err)
		}
		if revokedRes.Draft != nil || revokedRes.Evidence != nil || len(revokedRes.SOP) != 0 {
			t.Fatalf("撤权后不得返回草稿、依据或 SOP 记录: %+v", revokedRes)
		}

		// 恢复授权后改为停用，复用旧 deps 也必须立刻被拒。
		if _, err := cat.Service().GrantAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: ws, Source: SourceBuiltin, PackageID: PackageCustomerService,
		}); err != nil {
			t.Fatalf("GrantAccess: %v", err)
		}
		if _, err := cat.Service().SetEnabled(ctx, admin, SourceBuiltin, PackageCustomerService, false); err != nil {
			t.Fatalf("SetEnabled false: %v", err)
		}
		disabledRes, err := presales.Run(ctx, basePresalesRequest(), deps)
		if err == nil || disabledRes.Status != presales.StatusBlocked || disabledRes.Reason != presales.ReasonAccessDenied {
			t.Fatalf("停用后复用旧 deps 应阻塞(access_denied)，实际 status=%s reason=%s err=%v", disabledRes.Status, disabledRes.Reason, err)
		}
	})

	// 4. 覆盖预算边界、缺证待核实、指南不符与店铺级作用域隔离。
	t.Run("over_budget_gaps_and_scoped_presales", func(t *testing.T) {
		dir := t.TempDir()
		ws := "ws-presales-scope"
		cat, err := Open(ctx, dir, ws)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = cat.Close() }()

		deps, err := cat.Presales(ctx)
		if err != nil {
			t.Fatalf("Presales: %v", err)
		}

		// 预算低于 300 元：A1 超预算、A2 超预算、A3 零库存，仅读 sop/evidence/select，不读 compose/review。
		overReq := basePresalesRequest()
		overReq.BudgetFen = int64Ptr(29999)
		overRes, err := presales.Run(ctx, overReq, deps)
		if err != nil || overRes.Status != presales.StatusNoMatch {
			t.Fatalf("over_budget 期望 no_match，实际 status=%s err=%v", overRes.Status, err)
		}
		overParts := make([]string, 0, len(overRes.SOP))
		for _, u := range overRes.SOP {
			overParts = append(overParts, u.Part)
		}
		if !slices.Equal(overParts, []string{"sop", "evidence", "select"}) {
			t.Fatalf("over_budget 仅应读取 [sop evidence select]，实际 %v", overParts)
		}

		// 未知库存与指南品牌不符：仅读 sop/evidence，不进入 select/compose/review。
		missingStockCat := presales.NewDemoCatalog()
		missingStockCat.Source = SyntheticDemoSourceID
		missingStockCat.Products[0].Stock = nil
		depsGap := deps
		depsGap.Source = missingStockCat
		gapRes, err := presales.Run(ctx, basePresalesRequest(), depsGap)
		if err != nil || gapRes.Status != presales.StatusNeedsEvidence || gapRes.Reason != presales.ReasonMissingStock {
			t.Fatalf("missing_stock 期望 needs_evidence/missing_stock，实际 %s/%s err=%v", gapRes.Status, gapRes.Reason, err)
		}
		gapParts := make([]string, 0, len(gapRes.SOP))
		for _, u := range gapRes.SOP {
			gapParts = append(gapParts, u.Part)
		}
		if !slices.Equal(gapParts, []string{"sop", "evidence"}) {
			t.Fatalf("missing_stock 仅应读取 [sop evidence]，实际 %v", gapParts)
		}

		// 店铺限定作用域：撤销通用授权并仅授权 A 店/T1，B 店请求必须被拒。
		admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: ws}
		if _, err := cat.Service().RevokeAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: ws, Source: SourceBuiltin, PackageID: PackageCustomerService,
		}); err != nil {
			t.Fatalf("RevokeAccess: %v", err)
		}
		if _, err := cat.Service().GrantAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: ws, Source: SourceBuiltin, PackageID: PackageCustomerService, StoreID: "A", TeamID: "T1",
		}); err != nil {
			t.Fatalf("GrantAccess scoped: %v", err)
		}
		if _, err := cat.PresalesForScope(ctx, "B", "", "T1"); !errors.Is(err, presales.ErrForbidden) {
			t.Fatalf("未授权 B 店构造 PresalesForScope 应被拒，got %v", err)
		}
		var nilCat *Catalog
		if _, err := nilCat.Presales(ctx); !errors.Is(err, resource.ErrInvalidArgument) {
			t.Fatalf("nil Catalog.Presales 应返回 ErrInvalidArgument，got %v", err)
		}
		if _, err := nilCat.PresalesForScope(ctx, "A", "", "T1"); !errors.Is(err, resource.ErrInvalidArgument) {
			t.Fatalf("nil Catalog.PresalesForScope 应返回 ErrInvalidArgument，got %v", err)
		}
		scopedDeps, err := cat.PresalesForScope(ctx, "A", "", "T1")
		if err != nil {
			t.Fatalf("已授权 A 店构造 PresalesForScope 失败: %v", err)
		}
		crossStoreReq := basePresalesRequest()
		crossStoreReq.Store = "B"
		crossRes, err := presales.Run(ctx, crossStoreReq, scopedDeps)
		if err == nil || crossRes.Status != presales.StatusBlocked || crossRes.Reason != presales.ReasonAccessDenied {
			t.Fatalf("跨店复用 A 店 Deps 应阻塞(access_denied)，实际 %s/%s err=%v", crossRes.Status, crossRes.Reason, err)
		}
	})
}

func TestResourceAPIMCPCompatibility(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ws := "ws-mcp"

	cat, err := Open(ctx, dir, ws)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = cat.Close() }()

	disp, err := resourceapi.NewDispatcher(resourceapi.Config{
		Resources: cat.Service(),
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	binding := resourceapi.Binding{
		SubjectID: "mcp-reader-1",
		Caller:    cat.Caller(),
		GoalID:    "goal-mcp-1",
		AllowedSources: []string{
			SourceBuiltin,
		},
	}

	searchOut, err := disp.Search(ctx, binding, resourceapi.SearchInput{Source: SourceBuiltin})
	if err != nil || searchOut.Total != 3 || !slices.ContainsFunc(searchOut.Items, func(item resourceapi.SearchEntry) bool {
		return item.Ref.PackageID == InteractiveQuotePackage && item.Page == "quote.json"
	}) {
		t.Fatalf("resourceapi Search 应包含两个原套件和声明式报价资源: out=%+v err=%v", searchOut, err)
	}

	skillList, err := disp.ListSkills(ctx, binding, resourceapi.SkillListInput{Source: SourceBuiltin})
	if err != nil || len(skillList.Skills) != 3 {
		t.Fatalf("resourceapi ListSkills 应保留三份资源的静态使用说明: out=%+v err=%v", skillList, err)
	}

	skillDetail, err := disp.GetSkill(ctx, binding, resourceapi.SkillGetInput{
		URI:            resourceapi.SkillURI(SourceBuiltin, SuiteCodingRevision, PackageCodingID),
		IncludeContent: true,
	})
	if err != nil || !strings.Contains(skillDetail.Content, "coding.execute.json") {
		t.Fatalf("GetSkill(teda.coding) 异常: detail=%+v err=%v", skillDetail, err)
	}

	fetchedJSON, err := disp.Fetch(ctx, binding, resourceapi.FetchInput{
		Source:    SourceBuiltin,
		PackageID: PackageCodingID,
		Revision:  SuiteCodingRevision,
		RelPath:   "coding.execute.json",
	})
	if err != nil || !json.Valid([]byte(fetchedJSON.Content)) {
		t.Fatalf("resourceapi Fetch coding.execute.json 失败: out=%+v err=%v", fetchedJSON, err)
	}
}

// TestDualProcessHelper 作为双进程测试的子进程入口；未设置环境变量时直接跳过。
func TestDualProcessHelper(t *testing.T) {
	dir := os.Getenv("TEDA_BUILTINS_HELPER_DIR")
	ws := os.Getenv("TEDA_BUILTINS_HELPER_WS")
	mode := os.Getenv("TEDA_BUILTINS_HELPER_MODE")
	if dir == "" || ws == "" {
		return
	}

	ctx := context.Background()
	cat, err := Open(ctx, dir, ws)
	if err != nil {
		t.Fatalf("child Open(%s): %v", mode, err)
	}
	defer func() { _ = cat.Close() }()

	switch mode {
	case "init-and-read":
		docs, err := cat.ListDocs(ctx, "")
		if err != nil || len(docs) != 2 {
			t.Fatalf("child ListDocs 期望 2 个套件，got len=%d err=%v", len(docs), err)
		}
		if _, err := cat.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "coding.execute.json", ""); err != nil {
			t.Fatalf("child FetchFile coding.execute.json: %v", err)
		}
		deps, err := cat.Presales(ctx)
		if err != nil {
			t.Fatalf("child Presales: %v", err)
		}
		res, err := presales.Run(ctx, basePresalesRequest(), deps)
		if err != nil || res.Status != presales.StatusDraft {
			t.Fatalf("child presales.Run: status=%s err=%v", res.Status, err)
		}
	case "verify-revoked":
		if _, err := cat.Presales(ctx); !errors.Is(err, presales.ErrForbidden) {
			t.Fatalf("child 撤权后重启 Presales 应返回 ErrForbidden，got %v", err)
		}
		if _, err := cat.FetchFile(ctx, SuiteCodingID, SuiteCodingRevision, "coding.md", ""); err != nil {
			t.Fatalf("child 未撤权的 coding 应仍可读: %v", err)
		}
	default:
		t.Fatalf("未知 helper mode: %q", mode)
	}
}

func TestDualProcessOpenAndRevoke(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	ws := "ws-dual-proc"

	runChild := func(mode string) ([]byte, error) {
		cmd := exec.Command(exe, "-test.run=^TestDualProcessHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"TEDA_BUILTINS_HELPER_DIR="+dir,
			"TEDA_BUILTINS_HELPER_WS="+ws,
			"TEDA_BUILTINS_HELPER_MODE="+mode,
		)
		return cmd.CombinedOutput()
	}

	// 三个独立 OS 进程同时冷启动打开同一个目录（模拟 backend + teda-mcp 并发启动）。
	const workers = 3
	var wg sync.WaitGroup
	errs := make([]error, workers)
	outs := make([][]byte, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			outs[idx], errs[idx] = runChild("init-and-read")
		}(i)
	}
	wg.Wait()
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("并发子进程 %d 失败: %v\n输出:\n%s", i, errs[i], string(outs[i]))
		}
	}

	// 父进程打开同一目录并撤权 customer-service，再起独立子进程确认重启不恢复。
	ctx := context.Background()
	cat, err := Open(ctx, dir, ws)
	if err != nil {
		t.Fatalf("parent Open: %v", err)
	}
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: ws}
	if _, err := cat.Service().RevokeAccess(ctx, admin, resource.GrantRequest{
		WorkspaceID: ws, Source: SourceBuiltin, PackageID: PackageCustomerService,
	}); err != nil {
		_ = cat.Close()
		t.Fatalf("parent RevokeAccess: %v", err)
	}
	// 保持父进程 Catalog 处于打开状态的同时启动子进程，验证双进程共存。
	out, childErr := runChild("verify-revoked")
	_ = cat.Close()
	if childErr != nil {
		t.Fatalf("撤权验证子进程失败: %v\n输出:\n%s", childErr, string(out))
	}
}

func cloneSuitesToMapFS(t *testing.T) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	err := fs.WalkDir(suites.FS, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		b, err := fs.ReadFile(suites.FS, p)
		if err != nil {
			return err
		}
		out[p] = &fstest.MapFile{Data: b}
		return nil
	})
	if err != nil {
		t.Fatalf("复制 suites.FS 失败: %v", err)
	}
	return out
}

func makeCustomerServiceRev1FS() fstest.MapFS {
	entry := []byte("# 女装售前推荐总纲（历史修订1）\n\n- [需求澄清](customer-service/clarify.md)\n")
	clarify := []byte("# 需求澄清（历史修订1）\n\n缺预算先追问。\n")
	mf := "id: " + PackageCustomerService + "\n" +
		"revision: 1\n" +
		"title: 女装售前推荐（修订1）\n" +
		"summary: 历史回退测试修订\n" +
		"document: customer-service.md\n" +
		"assets:\n" +
		"  - path: customer-service.md\n" +
		"    sha256: " + sha256Hex(entry) + "\n" +
		"    type: markdown\n" +
		"  - path: customer-service/clarify.md\n" +
		"    sha256: " + sha256Hex(clarify) + "\n" +
		"    type: markdown\n"
	return fstest.MapFS{
		"resource.yaml":               &fstest.MapFile{Data: []byte(mf)},
		"customer-service.md":         &fstest.MapFile{Data: entry},
		"customer-service/clarify.md": &fstest.MapFile{Data: clarify},
	}
}
