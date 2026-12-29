package resource

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func writeFile(t *testing.T, root, rel string, content []byte) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func makeCodingPkg(t *testing.T, dir string, rev int, bodySentinel string) {
	t.Helper()
	writeFile(t, dir, "resource.yaml", []byte(
		"id: teda.coding.rules\n"+
			"revision: "+itoa(rev)+"\n"+
			"title: 编码规则包\n"+
			"summary: 演示代码改动与库存边界检查\n"+
			"industries: [software]\n"+
			"professions: [engineer]\n"+
			"tags: [coding, stock, patch]\n"+
			"document: index.md\n"+
			"assets:\n"+
			"  - path: assets/check.json\n"+
			"requires: [repo.read, repo.patch]\n",
	))
	writeFile(t, dir, "index.md", []byte(
		"# 编码总则\n"+
			"所有改动必须经过独立验收。\n\n"+
			"## 库存边界\n"+
			bodySentinel+"\n"+
			"库存小于 5 返回 low，否则返回 ok。\n",
	))
	writeFile(t, dir, "assets/check.json", []byte(`{"sentinel":"ASSET_BYTES_CODING_9981"}`))
}

func makeWomenswearPkg(t *testing.T, dir string, rev int, bodySentinel string) {
	t.Helper()
	writeFile(t, dir, "resource.yaml", []byte(
		"id: apparel.womenswear.recommendation\n"+
			"revision: "+itoa(rev)+"\n"+
			"title: 女装售前推荐\n"+
			"summary: 通勤裙推荐策略与话术\n"+
			"industries: [apparel]\n"+
			"professions: [customer_service, sales]\n"+
			"tags: [womenswear, presales, commute]\n"+
			"document: index.md\n"+
			"page: index.html\n"+
			"sops:\n"+
			"  - id: recommend\n"+
			"    guide: sops/recommend/sop.md\n"+
			"requires: [store.catalog, store.availability]\n",
	))
	writeFile(t, dir, "index.md", []byte(
		"# 女装推荐总纲\n"+
			bodySentinel+"\n\n"+
			"## 预算澄清\n"+
			"未提供预算时先追问预算，不得直接查货。\n",
	))
	writeFile(t, dir, "index.html", []byte(
		"<html><head><style>.x{color:red}</style><script>window.HACKED=1;alert('boom')</script></head>"+
			"<body><h1>女装图文页</h1><p>静态说明：通勤连衣裙推荐指南。</p></body></html>",
	))
	writeFile(t, dir, "sops/recommend/sop.md", []byte(
		"# 售前推荐流程\n先澄清预算，再核实库存。\n",
	))
	writeFile(t, dir, "assets/palette.txt", []byte("ASSET_BYTES_APPAREL_7742"))
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [16]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func TestT22_T23_T24_EndToEnd(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")
	untrustedRoot := filepath.Join(tmp, "untrusted")

	codingV1 := filepath.Join(trustedRoot, "coding-v1")
	womensV1 := filepath.Join(trustedRoot, "womens-v1")
	womensV2 := filepath.Join(trustedRoot, "womens-v2")
	womensV1Tampered := filepath.Join(trustedRoot, "womens-v1-tampered")
	makeCodingPkg(t, codingV1, 1, "BODY_SENTINEL_CODING_V1_SECRET_TEXT")
	makeWomenswearPkg(t, womensV1, 1, "BODY_SENTINEL_WOMENS_V1_SECRET_TEXT")
	makeWomenswearPkg(t, womensV2, 2, "BODY_SENTINEL_WOMENS_V2_NEW_TEXT")
	makeWomenswearPkg(t, womensV1Tampered, 1, "BODY_SENTINEL_WOMENS_V1_CONFLICT")

	svc, err := Open(Config{
		RootDir:              storeRoot,
		TrustedImportRoots:   []string{trustedRoot},
		DefaultMaxFetchBytes: 4096,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = svc.Close() }()

	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	readerA := Caller{Role: RoleReader, WorkspaceID: "ws-1", StoreID: "store-a", BrandID: "brand-x", TeamID: "team-1"}
	readerB := Caller{Role: RoleReader, WorkspaceID: "ws-1", StoreID: "store-b", BrandID: "brand-x", TeamID: "team-1"}

	// 1. 普通检索身份不能执行管理操作。
	if _, err := svc.PreflightImport(ctx, readerA, ImportRequest{Source: "builtin", SrcDir: codingV1}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader preflight 应返回 ErrForbidden, got %v", err)
	}
	if _, err := svc.ImportFromRoot(ctx, readerA, ImportRequest{Source: "builtin", SrcDir: codingV1}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader import 应返回 ErrForbidden, got %v", err)
	}

	// 2. 禁止非受控根目录导入。
	untrustedPkg := filepath.Join(untrustedRoot, "bad")
	makeCodingPkg(t, untrustedPkg, 1, "UNTRUSTED")
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: untrustedPkg}); !errors.Is(err, ErrUntrustedRoot) {
		t.Fatalf("非受控目录导入应返回 ErrUntrustedRoot, got %v", err)
	}

	// 3. 预检并导入编码规则包与女装推荐包。
	pf, err := svc.PreflightImport(ctx, admin, ImportRequest{Source: "builtin", SrcDir: womensV1})
	if err != nil {
		t.Fatalf("PreflightImport womensV1: %v", err)
	}
	if pf.AlreadyExists || pf.Conflict || len(pf.Warnings) == 0 {
		t.Fatalf("预检结果异常: %+v", pf)
	}

	rCoding, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: codingV1, IdempotencyKey: "imp-coding-1", Activate: true,
	})
	if err != nil {
		t.Fatalf("Import codingV1: %v", err)
	}
	rWomens1, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: womensV1, IdempotencyKey: "imp-womens-1", Activate: true,
	})
	if err != nil {
		t.Fatalf("Import womensV1: %v", err)
	}

	// 4. 重复导入同版同摘要应幂等返回原回执。
	rWomens1Dup, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: womensV1, IdempotencyKey: "imp-womens-1", Activate: true,
	})
	if err != nil {
		t.Fatalf("幂等重复导入失败: %v", err)
	}
	if !rWomens1Dup.Reused || rWomens1Dup.ReceiptID != rWomens1.ReceiptID {
		t.Fatalf("期望复用原回执 %s，实际 %+v", rWomens1.ReceiptID, rWomens1Dup)
	}

	// 5. 同版异文必须拒绝且保留原修订。
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: womensV1Tampered, Activate: true,
	}); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("同版异文应返回 ErrRevisionConflict, got %v", err)
	}

	// 6. 验证 SQLite relations.db 中绝不包含正文或附件字节。
	dbBytes, err := os.ReadFile(filepath.Join(storeRoot, "relations.db"))
	if err != nil {
		t.Fatalf("read relations.db: %v", err)
	}
	for _, forbidden := range []string{
		"BODY_SENTINEL_CODING_V1_SECRET_TEXT",
		"BODY_SENTINEL_WOMENS_V1_SECRET_TEXT",
		"ASSET_BYTES_CODING_9981",
		"ASSET_BYTES_APPAREL_7742",
	} {
		if bytes.Contains(dbBytes, []byte(forbidden)) {
			t.Fatalf("SQLite relations.db 泄漏了正文或附件内容: %s", forbidden)
		}
	}

	// 7. 跨店策略复用与私有名录隔离。
	// 女装策略跨店授权（StoreID=""），编码规则仅授权给 store-a。
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "apparel.womenswear.recommendation",
	}); err != nil {
		t.Fatalf("Grant womenswear: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules", StoreID: "store-a",
	}); err != nil {
		t.Fatalf("Grant coding store-a: %v", err)
	}

	listA, err := svc.List(ctx, readerA, SearchRequest{})
	if err != nil || len(listA) != 2 {
		t.Fatalf("store-a 应看到 2 个包，实际 len=%d err=%v", len(listA), err)
	}
	listB, err := svc.List(ctx, readerB, SearchRequest{})
	if err != nil || len(listB) != 1 || listB[0].Ref.PackageID != "apparel.womenswear.recommendation" {
		t.Fatalf("store-b 应只看到跨店女装包，实际 %+v err=%v", listB, err)
	}
	// store-b 越权精读 store-a 的编码包必须拒绝。
	if _, err := svc.Fetch(ctx, readerB, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 1},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("store-b 跨店精读应返回 ErrForbidden, got %v", err)
	}

	// 8. HTML 静态精读不执行脚本且剥离 <script>。
	htmlRes, err := svc.Fetch(ctx, readerA, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1, RelPath: "index.html"},
	})
	if err != nil {
		t.Fatalf("Fetch index.html: %v", err)
	}
	if !htmlRes.StaticOnly || strings.Contains(string(htmlRes.Content), "HACKED") || !strings.Contains(string(htmlRes.Content), "女装图文页") {
		t.Fatalf("HTML 静态提取异常: static=%v content=%q", htmlRes.StaticOnly, string(htmlRes.Content))
	}

	// 9. 预算超限与错误摘要拒绝。
	if _, err := svc.Fetch(ctx, readerA, FetchRequest{
		Ref:      Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1},
		MaxBytes: 8,
	}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("超预算应返回 ErrBudgetExceeded, got %v", err)
	}
	if _, err := svc.Fetch(ctx, readerA, FetchRequest{
		Ref:            Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1},
		ExpectedDigest: "0000000000000000000000000000000000000000000000000000000000000000",
	}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("错误摘要应返回 ErrDigestMismatch, got %v", err)
	}

	// 10. 导入新修订 rev 2 并激活：旧固定引用 rev 1 仍读到 V1 正文，不串版。
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: womensV2, Activate: true,
	}); err != nil {
		t.Fatalf("Import womensV2: %v", err)
	}
	oldRefRes, err := svc.Fetch(ctx, readerA, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1},
	})
	if err != nil || !strings.Contains(string(oldRefRes.Content), "BODY_SENTINEL_WOMENS_V1_SECRET_TEXT") {
		t.Fatalf("旧引用 rev 1 串版或失败: err=%v content=%q", err, string(oldRefRes.Content))
	}
	newRefRes, err := svc.Fetch(ctx, readerA, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 2},
	})
	if err != nil || !strings.Contains(string(newRefRes.Content), "BODY_SENTINEL_WOMENS_V2_NEW_TEXT") {
		t.Fatalf("新引用 rev 2 读取失败: err=%v content=%q", err, string(newRefRes.Content))
	}

	// 11. 改标签 + 撤权 + 回退 + 重建索引：重建不恢复权限，回退不恢复权限，改标签保留。
	if _, err := svc.UpdateTags(ctx, admin, TagUpdateRequest{
		Source: "builtin", PackageID: "apparel.womenswear.recommendation", Tags: []string{"vip-dress"},
	}); err != nil {
		t.Fatalf("UpdateTags: %v", err)
	}
	if _, err := svc.RevokeAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules", StoreID: "store-a",
	}); err != nil {
		t.Fatalf("RevokeAccess: %v", err)
	}
	if _, err := svc.Rollback(ctx, admin, "builtin", "apparel.womenswear.recommendation", 1); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if _, err := svc.RebuildIndex(ctx, admin); err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}

	// 撤权后即使重建索引也不能恢复。
	if _, err := svc.Fetch(ctx, readerA, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 1},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("重建索引后已撤权限不应恢复, got %v", err)
	}

	// 12. 重启服务后，回退生效修订、标签覆盖、回执和旧引用均保持一致。
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	svc2, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = svc2.Close() }()

	items, err := svc2.Search(ctx, readerA, SearchRequest{Tags: []string{"vip-dress"}})
	if err != nil || len(items) != 1 || items[0].Ref.Revision != 1 {
		t.Fatalf("重启后应保留回退修订 1 与覆盖标签 vip-dress，实际 %+v err=%v", items, err)
	}
	gotRcpt, err := svc2.GetReceipt(ctx, admin, rCoding.ReceiptID)
	if err != nil || gotRcpt.PackageID != "teda.coding.rules" {
		t.Fatalf("重启后查询回执失败: %+v err=%v", gotRcpt, err)
	}

	// 停用后立即拒绝读取。
	if _, err := svc2.SetEnabled(ctx, admin, "builtin", "apparel.womenswear.recommendation", false); err != nil {
		t.Fatalf("SetEnabled false: %v", err)
	}
	if _, err := svc2.Fetch(ctx, readerA, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1},
	}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("停用后应返回 ErrDisabled, got %v", err)
	}
}

func TestT22_InvalidManifestAndSymlinkAndFSImport(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	trustedRoot := filepath.Join(tmp, "trusted")
	svc, err := Open(Config{RootDir: filepath.Join(tmp, "store"), TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = svc.Close() }()
	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}

	// 路径越界清单
	badPathDir := filepath.Join(trustedRoot, "bad-path")
	writeFile(t, badPathDir, "resource.yaml", []byte("id: bad.path\nrevision: 1\ndocument: ../outside.md\n"))
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: badPathDir}); !errors.Is(err, ErrPathUnsafe) {
		t.Fatalf("越界路径应返回 ErrPathUnsafe, got %v", err)
	}

	// 缺文件清单
	missingDir := filepath.Join(trustedRoot, "missing")
	writeFile(t, missingDir, "resource.yaml", []byte("id: bad.missing\nrevision: 1\ndocument: missing.md\n"))
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: missingDir}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("缺文件应返回 ErrInvalidManifest, got %v", err)
	}

	// 包内符号链接拒绝
	symDir := filepath.Join(trustedRoot, "sym")
	outside := filepath.Join(tmp, "outside.md")
	_ = os.WriteFile(outside, []byte("# outside\nsecret"), 0o644)
	writeFile(t, symDir, "resource.yaml", []byte("id: bad.sym\nrevision: 1\ndocument: index.md\n"))
	if err := os.Symlink(outside, filepath.Join(symDir, "index.md")); err != nil {
		t.Skipf("当前环境不支持 symlink: %v", err)
	}
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: symDir}); !errors.Is(err, ErrPathUnsafe) {
		t.Fatalf("符号链接应返回 ErrPathUnsafe, got %v", err)
	}

	// 内嵌 fs.FS 导入闭环
	memFS := fstest.MapFS{
		"pkg/resource.yaml": &fstest.MapFile{Data: []byte("id: embedded.demo\nrevision: 1\ntags: [demo]\ndocument: index.md\n")},
		"pkg/index.md":      &fstest.MapFile{Data: []byte("# 内嵌文档\nhello embedded\n")},
	}
	rcpt, err := svc.ImportFromFS(ctx, admin, ImportRequest{Source: "embedded", Activate: true}, memFS, "pkg")
	if err != nil || rcpt.PackageID != "embedded.demo" {
		t.Fatalf("ImportFromFS 失败: rcpt=%+v err=%v", rcpt, err)
	}
}

func TestPackageAuthorizationMatchesSuiteScope(t *testing.T) {
	ctx := t.Context()
	trusted := t.TempDir()
	pkg := filepath.Join(trusted, "coding")
	makeCodingPkg(t, pkg, 1, "授权范围")
	svc, err := Open(Config{RootDir: t.TempDir(), TrustedImportRoots: []string{trusted}})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	admin := Caller{Role: RoleAdmin}
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: pkg, Activate: true}); err != nil {
		t.Fatal(err)
	}
	shared := GrantRequest{WorkspaceID: "ws", Source: "builtin", PackageID: "teda.coding.rules"}
	a, b := shared, shared
	a.StoreID, a.BrandID, a.TeamID = "a", "brand", "team"
	b.StoreID = "b"
	set := func(req GrantRequest, allowed bool) {
		t.Helper()
		change := svc.RevokeAccess
		if allowed {
			change = svc.GrantAccess
		}
		if _, err := change(ctx, admin, req); err != nil {
			t.Fatal(err)
		}
	}
	ref := Ref{Source: shared.Source, PackageID: shared.PackageID, Revision: 1}
	verify := func(req GrantRequest, allowed bool) {
		t.Helper()
		caller := Caller{WorkspaceID: req.WorkspaceID, StoreID: req.StoreID, BrandID: req.BrandID, TeamID: req.TeamID}
		list, err := svc.List(ctx, caller, SearchRequest{Source: ref.Source, PackageID: ref.PackageID})
		if err != nil || (len(list) == 1) != allowed {
			t.Errorf("list for %+v = %v %v, want allowed %v", caller, len(list), err, allowed)
		}
		_, fetchErr := svc.Fetch(ctx, caller, FetchRequest{Ref: ref})
		for route, err := range map[string]error{"fetch": fetchErr, "suite": checkSuitePackage(ctx, svc.db, caller, ref, nil)} {
			if (allowed && err != nil) || (!allowed && !errors.Is(err, ErrForbidden)) {
				t.Errorf("%s for %+v = %v, want allowed %v", route, caller, err, allowed)
			}
		}
	}
	set(shared, true)
	set(b, true)
	verify(a, true)
	verify(b, true)
	set(a, false)
	verify(a, false)
	verify(b, true)
	otherTeam := a
	otherTeam.TeamID = "other-team"
	verify(otherTeam, true)
	set(a, true)
	verify(a, true)
	set(shared, false)
	verify(shared, false)
	verify(a, true)
	verify(b, true)
	set(a, false)
	verify(a, false)
	verify(b, true)
}
