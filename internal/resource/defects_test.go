package resource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefects_D1_SearchRefRoundTripAndDigestScope(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")
	pkgDir := filepath.Join(trustedRoot, "coding-v1")
	makeCodingPkg(t, pkgDir, 1, "BODY_D1_SENTINEL")

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = svc.Close() }()

	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	reader := Caller{Role: RoleReader, WorkspaceID: "ws-1", StoreID: "store-a"}

	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: pkgDir, IdempotencyKey: "d1-imp-1", Activate: true,
	}); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules", StoreID: "store-a",
	}); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}

	items, err := svc.Search(ctx, reader, SearchRequest{Query: "编码"})
	if err != nil || len(items) != 1 {
		t.Fatalf("Search 期望 1 条，got len=%d err=%v", len(items), err)
	}
	item := items[0]
	if item.Ref.SHA256 == "" {
		t.Fatalf("Search 返回的 Ref.SHA256 不应为空")
	}

	// 1. Search 返回的包级 Ref 原样 Fetch 主文必须成功。
	gotDoc, err := svc.Fetch(ctx, reader, FetchRequest{Ref: item.Ref})
	if err != nil {
		t.Fatalf("包级 Ref 原样 Fetch 主文失败: %v", err)
	}
	if !strings.Contains(string(gotDoc.Content), "BODY_D1_SENTINEL") {
		t.Fatalf("主文内容不匹配: %s", string(gotDoc.Content))
	}

	// 2. 章节级引用带章节摘要成功；误用包级 manifest_digest 必须拒绝。
	if len(item.Sections) == 0 {
		t.Fatalf("期望至少一个章节")
	}
	sec := item.Sections[0]
	secRef := item.Ref
	secRef.SectionID = sec.ID
	if _, err := svc.Fetch(ctx, reader, FetchRequest{Ref: secRef}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("章节级引用误用包级 manifest_digest 应返回 ErrDigestMismatch, got %v", err)
	}
	secRef.SHA256 = sec.SHA256
	if _, err := svc.Fetch(ctx, reader, FetchRequest{Ref: secRef}); err != nil {
		t.Fatalf("章节级引用带章节摘要 Fetch 失败: %v", err)
	}

	// 3. 显式文件引用误用包级 manifest_digest 必须拒绝；带文件摘要成功。
	if len(item.Assets) == 0 {
		t.Fatalf("期望至少一个附件")
	}
	assetRef := item.Ref
	assetRef.RelPath = item.Assets[0].RelPath
	if _, err := svc.Fetch(ctx, reader, FetchRequest{Ref: assetRef}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("显式文件引用误用包级 manifest_digest 应返回 ErrDigestMismatch, got %v", err)
	}
	assetRef.SHA256 = item.Assets[0].SHA256
	if _, err := svc.Fetch(ctx, reader, FetchRequest{Ref: assetRef}); err != nil {
		t.Fatalf("显式文件引用带文件摘要 Fetch 失败: %v", err)
	}

	// 4. 错摘要必须拒绝。
	badRef := item.Ref
	badRef.SHA256 = strings.Repeat("0", 64)
	if _, err := svc.Fetch(ctx, reader, FetchRequest{Ref: badRef}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("错摘要应返回 ErrDigestMismatch, got %v", err)
	}
}

func TestDefects_D2_HTMLSectionGranularityAndInlineHeadings(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")
	pkgDir := filepath.Join(trustedRoot, "html-pkg")

	writeFile(t, pkgDir, "resource.yaml", []byte(
		"id: demo.html.sections\n"+
			"revision: 1\n"+
			"title: HTML 章节测试\n"+
			"summary: 验证多标题与同行 h2 切分\n"+
			"tags: [html]\n"+
			"page: index.html\n",
	))
	// 故意在同一行放多个 <h2> 并内嵌 <script>。
	writeFile(t, pkgDir, "index.html", []byte(
		"<html><head><script>window.PWN=1;alert('x')</script><style>body{color:red}</style></head>"+
			"<body><h1>总览标题</h1><p>总览正文 ALPHA</p>"+
			"<h2>第一小节</h2><p>小节一内容 BETA</p><h2>第二小节</h2><p>小节二内容 GAMMA</p></body></html>",
	))

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = svc.Close() }()

	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	reader := Caller{Role: RoleReader, WorkspaceID: "ws-1"}

	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: pkgDir, Activate: true,
	}); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "demo.html.sections",
	}); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}

	items, err := svc.Search(ctx, reader, SearchRequest{PackageID: "demo.html.sections"})
	if err != nil || len(items) != 1 {
		t.Fatalf("Search 失败: len=%d err=%v", len(items), err)
	}
	secs := items[0].Sections
	if len(secs) != 3 {
		t.Fatalf("期望 3 个 HTML 章节，实际 %d: %+v", len(secs), secs)
	}
	if secs[0].SHA256 == secs[1].SHA256 || secs[1].SHA256 == secs[2].SHA256 {
		t.Fatalf("不同 HTML 章节摘要不应相同: %+v", secs)
	}

	// 精读第二、第三章节（同一行的两个 h2），各自只返回本章节静态文本且不含脚本。
	for idx, want := range []struct {
		mustHave string
		mustNot  string
	}{
		{"ALPHA", "BETA"},
		{"BETA", "GAMMA"},
		{"GAMMA", "BETA"},
	} {
		ref := items[0].Ref
		ref.SectionID = secs[idx].ID
		ref.SHA256 = secs[idx].SHA256
		res, err := svc.Fetch(ctx, reader, FetchRequest{Ref: ref})
		if err != nil {
			t.Fatalf("Fetch section[%d] 失败: %v", idx, err)
		}
		if !res.StaticOnly {
			t.Fatalf("HTML 精读必须标记 StaticOnly=true")
		}
		text := string(res.Content)
		if !strings.Contains(text, want.mustHave) || strings.Contains(text, want.mustNot) || strings.Contains(text, "PWN") {
			t.Fatalf("section[%d] 内容不符合预期: %q", idx, text)
		}
	}
}

func TestDefects_D3_TagReplaceAddRemoveAndNoPrivilegeEscalation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")
	pkgDir := filepath.Join(trustedRoot, "tag-pkg")
	makeCodingPkg(t, pkgDir, 1, "BODY_D3")

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = svc.Close() }()

	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	readerA := Caller{Role: RoleReader, WorkspaceID: "ws-1", StoreID: "store-a"}
	readerB := Caller{Role: RoleReader, WorkspaceID: "ws-1", StoreID: "store-b"}

	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: pkgDir, Activate: true,
	}); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules", StoreID: "store-a",
	}); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}

	// 1. 明确追加标签：保留原有 coding/stock/patch，新增 vip-rule。
	if _, err := svc.UpdateTags(ctx, admin, TagUpdateRequest{
		Source: "builtin", PackageID: "teda.coding.rules",
		AddTags: []string{"vip-rule"},
	}); err != nil {
		t.Fatalf("AddTags: %v", err)
	}
	gotOld, err := svc.Search(ctx, readerA, SearchRequest{Tags: []string{"coding"}})
	if err != nil || len(gotOld) != 1 {
		t.Fatalf("追加后原标签 coding 应仍可召回，got len=%d err=%v", len(gotOld), err)
	}
	gotNew, err := svc.Search(ctx, readerA, SearchRequest{Tags: []string{"vip-rule"}})
	if err != nil || len(gotNew) != 1 {
		t.Fatalf("追加后新标签 vip-rule 应可召回，got len=%d err=%v", len(gotNew), err)
	}

	// 2. 更正/删除旧标签：删 patch，增 review。
	if _, err := svc.UpdateTags(ctx, admin, TagUpdateRequest{
		Source: "builtin", PackageID: "teda.coding.rules",
		RemoveTags: []string{"patch"},
		AddTags:    []string{"review"},
	}); err != nil {
		t.Fatalf("Remove+AddTags: %v", err)
	}
	if got, _ := svc.Search(ctx, readerA, SearchRequest{Tags: []string{"patch"}}); len(got) != 0 {
		t.Fatalf("已删除旧标签 patch 不应再召回")
	}
	if got, _ := svc.Search(ctx, readerA, SearchRequest{Tags: []string{"review"}}); len(got) != 1 {
		t.Fatalf("更正后的标签 review 应可召回")
	}

	// 3. 覆盖并清空维度，且 RebuildIndex 后不复活清单原标签。
	if _, err := svc.UpdateTags(ctx, admin, TagUpdateRequest{
		Source: "builtin", PackageID: "teda.coding.rules",
		Tags: []string{},
	}); err != nil {
		t.Fatalf("清空 Tags: %v", err)
	}
	if _, err := svc.RebuildIndex(ctx, admin); err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	if got, _ := svc.Search(ctx, readerA, SearchRequest{Tags: []string{"coding"}}); len(got) != 0 {
		t.Fatalf("清空 Tags 并重建索引后，清单旧标签不应复活")
	}

	// 4. 改标签绝不扩大权限：未授权的 readerB 仍不可见。
	if got, err := svc.Search(ctx, readerB, SearchRequest{}); err != nil || len(got) != 0 {
		t.Fatalf("未授权 store-b 不应看到资源，got len=%d err=%v", len(got), err)
	}
}

func TestDefects_D4_IdempotencyAndReimportActivateSwitch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")
	v1Dir := filepath.Join(trustedRoot, "v1")
	v2Dir := filepath.Join(trustedRoot, "v2")
	makeCodingPkg(t, v1Dir, 1, "BODY_D4_V1")
	makeCodingPkg(t, v2Dir, 2, "BODY_D4_V2")

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = svc.Close() }()

	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	reader := Caller{Role: RoleReader, WorkspaceID: "ws-1"}

	r1, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, IdempotencyKey: "k-v1", Activate: true,
	})
	if err != nil {
		t.Fatalf("Import v1: %v", err)
	}
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v2Dir, IdempotencyKey: "k-v2", Activate: true,
	}); err != nil {
		t.Fatalf("Import v2: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules",
	}); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}

	// 1. 重复旧 idempotency_key (k-v1) 不得重复切换生效指针（当前仍应是 rev2）。
	r1Dup, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, IdempotencyKey: "k-v1", Activate: true,
	})
	if err != nil {
		t.Fatalf("重复 k-v1 失败: %v", err)
	}
	if !r1Dup.Reused || r1Dup.ReceiptID != r1.ReceiptID {
		t.Fatalf("重复 k-v1 应复用原回执，got %+v", r1Dup)
	}
	items, _ := svc.Search(ctx, reader, SearchRequest{PackageID: "teda.coding.rules"})
	if len(items) != 1 || items[0].Ref.Revision != 2 {
		t.Fatalf("重复旧 key 不应切回 rev1，当前 revision=%d", items[0].Ref.Revision)
	}

	// 2. 重复旧 key 传不同内容必须拒绝（防串请求）。
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v2Dir, IdempotencyKey: "k-v1", Activate: true,
	}); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("重复 key 传不同修订应返回 ErrRevisionConflict, got %v", err)
	}

	// 3. 新请求（新 key）相同内容重导 rev1 且 Activate=true，必须真正切回 rev1 且回执准确。
	rSwitch, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, IdempotencyKey: "k-v1-reactivate", Activate: true,
	})
	if err != nil {
		t.Fatalf("新请求重导 rev1 Activate=true 失败: %v", err)
	}
	if rSwitch.Reused {
		t.Fatalf("真正发生生效指针切换时 Reused 应为 false: %+v", rSwitch)
	}
	items, _ = svc.Search(ctx, reader, SearchRequest{PackageID: "teda.coding.rules"})
	if len(items) != 1 || items[0].Ref.Revision != 1 {
		t.Fatalf("新请求重导 rev1 Activate=true 后生效修订应为 1，实际 %d", items[0].Ref.Revision)
	}
}

func TestDefects_D5_DraftRevisionBlockedAndPublishedHistoryRetained(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")
	v1Dir := filepath.Join(trustedRoot, "v1")
	v2Dir := filepath.Join(trustedRoot, "v2")
	draftDir := filepath.Join(trustedRoot, "v9-draft")
	makeCodingPkg(t, v1Dir, 1, "BODY_D5_V1")
	makeCodingPkg(t, v2Dir, 2, "BODY_D5_V2")
	makeCodingPkg(t, draftDir, 9, "BODY_D5_SECRET_DRAFT")

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	reader := Caller{Role: RoleReader, WorkspaceID: "ws-1"}

	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: v1Dir, Activate: true}); err != nil {
		t.Fatalf("Import v1: %v", err)
	}
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: v2Dir, Activate: true}); err != nil {
		t.Fatalf("Import v2: %v", err)
	}
	rDraft, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: draftDir, Activate: false})
	if err != nil {
		t.Fatalf("Import draft v9: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules",
	}); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}

	// 1. 无摘要或提供正确摘要，都不能读取从未生效的草稿 rev9。
	if _, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 9},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("无摘要读取草稿 rev9 应返回 ErrNotFound, got %v", err)
	}
	if _, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 9, SHA256: rDraft.ManifestDigest},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("提供正确摘要读取草稿 rev9 仍应返回 ErrNotFound, got %v", err)
	}

	// 2. 重启 + RebuildIndex 不能洗白草稿，同时保留曾生效的历史版本 rev1。
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	svc, err = Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Re-Open: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.RebuildIndex(ctx, admin); err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	if _, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 9, SHA256: rDraft.ManifestDigest},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重启并重建索引后草稿 rev9 仍应被拒, got %v", err)
	}

	// 3. 曾生效的 rev1 仍可读取；撤权后立即返回 ErrForbidden。
	gotV1, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 1},
	})
	if err != nil || !strings.Contains(string(gotV1.Content), "BODY_D5_V1") {
		t.Fatalf("曾生效历史版本 rev1 应可读，got err=%v", err)
	}
	if _, err := svc.RevokeAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules",
	}); err != nil {
		t.Fatalf("RevokeAccess: %v", err)
	}
	if _, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 1},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("撤权后读取历史版本 rev1 应返回 ErrForbidden, got %v", err)
	}
}

func TestDefects_D6_MissingOrTamperedDiskRepairAndSafeErrors(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")
	v1Dir := filepath.Join(trustedRoot, "v1")
	makeCodingPkg(t, v1Dir, 1, "BODY_D6_CLEAN")

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = svc.Close() }()

	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	reader := Caller{Role: RoleReader, WorkspaceID: "ws-1"}

	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, IdempotencyKey: "d6-k1", Activate: true,
	}); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules",
	}); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}

	revDiskDir := filepath.Join(storeRoot, "packages", "builtin", "teda.coding.rules", "1")

	// 1. 删除磁盘修订目录后，Fetch 必须返回 ErrNotFound 且不得暴露宿主路径。
	if err := os.RemoveAll(revDiskDir); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	_, fetchErr := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 1},
	})
	if !errors.Is(fetchErr, ErrNotFound) {
		t.Fatalf("磁盘目录缺失时 Fetch 应返回 ErrNotFound, got %v", fetchErr)
	}
	if strings.Contains(fetchErr.Error(), storeRoot) {
		t.Fatalf("错误信息不应暴露宿主路径: %v", fetchErr)
	}

	// 2. 重导同内容必须修复磁盘文件并使 Fetch 恢复成功。
	rcpt, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, IdempotencyKey: "d6-k2", Activate: true,
	})
	if err != nil {
		t.Fatalf("重导修复失败: %v", err)
	}
	if rcpt.Reused {
		t.Fatalf("修复磁盘后 Reused 应为 false: %+v", rcpt)
	}
	got, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 1},
	})
	if err != nil || !strings.Contains(string(got.Content), "BODY_D6_CLEAN") {
		t.Fatalf("修复后 Fetch 应成功，got err=%v", err)
	}

	// 3. 篡改磁盘文件后，Fetch 返回 ErrDigestMismatch 且不暴露路径；重导修复后恢复。
	if err := os.WriteFile(filepath.Join(revDiskDir, "index.md"), []byte("TAMPERED"), 0o644); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	_, tamperErr := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 1},
	})
	if !errors.Is(tamperErr, ErrDigestMismatch) {
		t.Fatalf("磁盘文件篡改时 Fetch 应返回 ErrDigestMismatch, got %v", tamperErr)
	}
	if strings.Contains(tamperErr.Error(), storeRoot) {
		t.Fatalf("篡改错误信息不应暴露宿主路径: %v", tamperErr)
	}
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, Activate: true,
	}); err != nil {
		t.Fatalf("篡改后重导修复失败: %v", err)
	}
	if _, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 1},
	}); err != nil {
		t.Fatalf("篡改修复后 Fetch 应成功: %v", err)
	}
}
