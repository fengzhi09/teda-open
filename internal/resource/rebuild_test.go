package resource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func queryManifestDigests(t *testing.T, svc *Service, source, pkgID string, rev int) (regDigest, derivedDigest string) {
	t.Helper()
	if err := svc.db.QueryRow(
		`SELECT manifest_digest FROM registered_revisions WHERE source = ? AND package_id = ? AND revision = ?`,
		source, pkgID, rev,
	).Scan(&regDigest); err != nil {
		t.Fatalf("查询 registered_revisions 失败 (%s/%s@%d): %v", source, pkgID, rev, err)
	}
	if err := svc.db.QueryRow(
		`SELECT manifest_digest FROM revisions WHERE source = ? AND package_id = ? AND revision = ?`,
		source, pkgID, rev,
	).Scan(&derivedDigest); err != nil {
		t.Fatalf("查询 revisions 失败 (%s/%s@%d): %v", source, pkgID, rev, err)
	}
	return regDigest, derivedDigest
}

func TestRebuild_RejectsTamperAndPreservesIdentityForRecovery(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		wantErr   error
		corrupt   func(t *testing.T, revDir, outsideDir string) (expectDiskCheck func(t *testing.T), fetchRef Ref)
		tamperSrc bool
	}{
		{
			name:    "body_tamper",
			wantErr: ErrDigestMismatch,
			corrupt: func(t *testing.T, revDir, _ string) (func(*testing.T), Ref) {
				doc := filepath.Join(revDir, "index.md")
				raw, err := os.ReadFile(doc)
				if err != nil {
					t.Fatalf("read index.md: %v", err)
				}
				tampered := strings.ReplaceAll(string(raw), "CLEAN_BODY_SENTINEL", "LAUNDERED_BODY")
				if err := os.WriteFile(doc, []byte(tampered), 0o644); err != nil {
					t.Fatalf("write tampered index.md: %v", err)
				}
				return func(t *testing.T) {
					b, err := os.ReadFile(doc)
					if err != nil || !strings.Contains(string(b), "LAUNDERED_BODY") {
						t.Fatalf("RebuildIndex 拒绝时不得删除或改写磁盘数据: err=%v", err)
					}
				}, Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1}
			},
		},
		{
			name:    "manifest_meta_tamper",
			wantErr: ErrDigestMismatch,
			corrupt: func(t *testing.T, revDir, _ string) (func(*testing.T), Ref) {
				mf := filepath.Join(revDir, "resource.yaml")
				raw, err := os.ReadFile(mf)
				if err != nil {
					t.Fatalf("read resource.yaml: %v", err)
				}
				tampered := strings.ReplaceAll(string(raw), "女装售前推荐", "被篡改标题")
				if err := os.WriteFile(mf, []byte(tampered), 0o644); err != nil {
					t.Fatalf("write tampered resource.yaml: %v", err)
				}
				return func(t *testing.T) {
					b, err := os.ReadFile(mf)
					if err != nil || !strings.Contains(string(b), "被篡改标题") {
						t.Fatalf("RebuildIndex 拒绝时不得删除或改写清单文件: err=%v", err)
					}
				}, Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1, RelPath: "resource.yaml"}
			},
		},
		{
			name:    "manifest_identity_mismatch",
			wantErr: ErrInvalidManifest,
			corrupt: func(t *testing.T, revDir, _ string) (func(*testing.T), Ref) {
				mf := filepath.Join(revDir, "resource.yaml")
				raw, err := os.ReadFile(mf)
				if err != nil {
					t.Fatalf("read resource.yaml: %v", err)
				}
				tampered := strings.ReplaceAll(string(raw), "revision: 1", "revision: 2")
				if err := os.WriteFile(mf, []byte(tampered), 0o644); err != nil {
					t.Fatalf("write mismatched resource.yaml: %v", err)
				}
				return func(t *testing.T) {
					if _, err := os.Stat(mf); err != nil {
						t.Fatalf("RebuildIndex 拒绝时不得删除清单文件: %v", err)
					}
				}, Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1, RelPath: "resource.yaml"}
			},
		},
		{
			name:    "undeclared_asset_tamper",
			wantErr: ErrDigestMismatch,
			corrupt: func(t *testing.T, revDir, _ string) (func(*testing.T), Ref) {
				asset := filepath.Join(revDir, "assets", "palette.txt")
				if err := os.WriteFile(asset, []byte("TAMPERED_ASSET_BYTES"), 0o644); err != nil {
					t.Fatalf("tamper asset: %v", err)
				}
				return func(t *testing.T) {
					b, err := os.ReadFile(asset)
					if err != nil || string(b) != "TAMPERED_ASSET_BYTES" {
						t.Fatalf("RebuildIndex 拒绝时不得删除资产文件: err=%v", err)
					}
				}, Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1, RelPath: "assets/palette.txt"}
			},
		},
		{
			name:    "extra_injected_file",
			wantErr: ErrDigestMismatch,
			corrupt: func(t *testing.T, revDir, _ string) (func(*testing.T), Ref) {
				extra := filepath.Join(revDir, "assets", "injected.txt")
				if err := os.WriteFile(extra, []byte("INJECTED"), 0o644); err != nil {
					t.Fatalf("write extra file: %v", err)
				}
				return func(t *testing.T) {
					if _, err := os.Stat(extra); err != nil {
						t.Fatalf("RebuildIndex 拒绝时不得删除磁盘额外文件: %v", err)
					}
				}, Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1, RelPath: "assets/injected.txt"}
			},
		},
		{
			name:    "missing_document_file",
			wantErr: ErrInvalidManifest,
			corrupt: func(t *testing.T, revDir, _ string) (func(*testing.T), Ref) {
				if err := os.Remove(filepath.Join(revDir, "index.md")); err != nil {
					t.Fatalf("remove index.md: %v", err)
				}
				return func(t *testing.T) {
					if _, err := os.Stat(filepath.Join(revDir, "resource.yaml")); err != nil {
						t.Fatalf("RebuildIndex 拒绝时不得删除剩余文件: %v", err)
					}
				}, Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1}
			},
		},
		{
			name:    "missing_revision_dir",
			wantErr: ErrNotFound,
			corrupt: func(t *testing.T, revDir, _ string) (func(*testing.T), Ref) {
				if err := os.RemoveAll(revDir); err != nil {
					t.Fatalf("remove revDir: %v", err)
				}
				return func(*testing.T) {}, Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1}
			},
		},
		{
			name:    "symlink_injected",
			wantErr: ErrPathUnsafe,
			corrupt: func(t *testing.T, revDir, outsideDir string) (func(*testing.T), Ref) {
				outsideFile := filepath.Join(outsideDir, "outside.txt")
				if err := os.WriteFile(outsideFile, []byte("OUTSIDE_SECRET"), 0o644); err != nil {
					t.Fatalf("write outside: %v", err)
				}
				target := filepath.Join(revDir, "index.md")
				if err := os.Remove(target); err != nil {
					t.Fatalf("remove index.md: %v", err)
				}
				if err := os.Symlink(outsideFile, target); err != nil {
					t.Skipf("当前环境不支持 symlink: %v", err)
				}
				return func(t *testing.T) {
					if _, err := os.Lstat(target); err != nil {
						t.Fatalf("RebuildIndex 拒绝时不得删除符号链接: %v", err)
					}
				}, Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			storeRoot := filepath.Join(tmp, "store")
			trustedRoot := filepath.Join(tmp, "trusted")
			outsideDir := filepath.Join(tmp, "outside")
			if err := os.MkdirAll(outsideDir, 0o755); err != nil {
				t.Fatalf("mkdir outside: %v", err)
			}

			cleanDir := filepath.Join(trustedRoot, "womens-v1")
			conflictDir := filepath.Join(trustedRoot, "womens-v1-conflict")
			makeWomenswearPkg(t, cleanDir, 1, "CLEAN_BODY_SENTINEL")
			makeWomenswearPkg(t, conflictDir, 1, "CONFLICT_BODY_SENTINEL")

			svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = svc.Close() }()

			admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
			reader := Caller{Role: RoleReader, WorkspaceID: "ws-1"}

			impRcpt, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
				Source: "builtin", SrcDir: cleanDir, IdempotencyKey: "k-" + tc.name, Activate: true,
			})
			if err != nil {
				t.Fatalf("Import: %v", err)
			}
			if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
				WorkspaceID: "ws-1", Source: "builtin", PackageID: "apparel.womenswear.recommendation",
			}); err != nil {
				t.Fatalf("GrantAccess: %v", err)
			}

			revDir := filepath.Join(storeRoot, "packages", "builtin", "apparel.womenswear.recommendation", "1")
			checkDiskPreserved, fetchRef := tc.corrupt(t, revDir, outsideDir)

			// 1. 重建必须整次拒绝且错误明确、不暴露宿主绝对路径。
			rbRcpt, rbErr := svc.RebuildIndex(ctx, admin)
			if !errors.Is(rbErr, tc.wantErr) {
				t.Fatalf("RebuildIndex 期望错误 %v，实际 err=%v rcpt=%+v", tc.wantErr, rbErr, rbRcpt)
			}
			if rbRcpt != nil {
				t.Fatalf("RebuildIndex 拒绝时回执应为 nil，实际 %+v", rbRcpt)
			}
			if strings.Contains(rbErr.Error(), storeRoot) {
				t.Fatalf("RebuildIndex 错误不应暴露宿主路径: %v", rbErr)
			}
			checkDiskPreserved(t)

			// 2. 原始权威摘要与派生摘要均保持登记值，不被篡改洗白；也没有把损坏提升成 rev2。
			regDigest, derivedDigest := queryManifestDigests(t, svc, "builtin", "apparel.womenswear.recommendation", 1)
			if regDigest != impRcpt.ManifestDigest || derivedDigest != impRcpt.ManifestDigest {
				t.Fatalf("权威摘要被改写: orig=%s reg=%s derived=%s", impRcpt.ManifestDigest, regDigest, derivedDigest)
			}
			if _, err := svc.Rollback(ctx, admin, "builtin", "apparel.womenswear.recommendation", 2); !errors.Is(err, ErrNotFound) {
				t.Fatalf("不得把损坏当成新版本 rev2, got %v", err)
			}

			// 3. 重建拒绝后，篡改或缺失目标读取仍必须拒绝。
			if got, fetchErr := svc.Fetch(ctx, reader, FetchRequest{Ref: fetchRef}); fetchErr == nil {
				t.Fatalf("篡改/损坏后 Fetch 应继续拒绝，却返回了内容: %q", string(got.Content))
			}

			// 4. 异文同版重导仍必须被拒绝。
			if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
				Source: "builtin", SrcDir: conflictDir, Activate: true,
			}); !errors.Is(err, ErrRevisionConflict) {
				t.Fatalf("同版异文重导应返回 ErrRevisionConflict, got %v", err)
			}

			// 5. 使用原始干净同版内容重导可恢复磁盘，并使 Fetch 与 RebuildIndex 恢复正常。
			recRcpt, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
				Source: "builtin", SrcDir: cleanDir, IdempotencyKey: "recover-" + tc.name, Activate: true,
			})
			if err != nil {
				t.Fatalf("干净同版重导恢复失败: %v", err)
			}
			if recRcpt.Reused {
				t.Fatalf("磁盘恢复时 Reused 应为 false: %+v", recRcpt)
			}
			if gotRcpt, err := svc.GetReceipt(ctx, admin, recRcpt.ReceiptID); err != nil || gotRcpt.ReceiptID != recRcpt.ReceiptID {
				t.Fatalf("恢复回执不可查: got=%+v err=%v", gotRcpt, err)
			}

			recovered, err := svc.Fetch(ctx, reader, FetchRequest{
				Ref: Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1},
			})
			if err != nil || !strings.Contains(string(recovered.Content), "CLEAN_BODY_SENTINEL") {
				t.Fatalf("恢复后 Fetch 失败或内容不对: err=%v", err)
			}
			if _, err := svc.RebuildIndex(ctx, admin); err != nil {
				t.Fatalf("恢复后 RebuildIndex 应通过: %v", err)
			}
		})
	}
}

func TestRebuild_PartialCorruptionRejectsAllAndKeepsUntouchedRevisionsAndStates(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")

	codingV1 := filepath.Join(trustedRoot, "coding-v1")
	codingV2 := filepath.Join(trustedRoot, "coding-v2")
	womensV1 := filepath.Join(trustedRoot, "womens-v1")
	makeCodingPkg(t, codingV1, 1, "CODING_V1_KEEP")
	makeCodingPkg(t, codingV2, 2, "CODING_V2_TARGET")
	makeWomenswearPkg(t, womensV1, 1, "WOMENS_V1_KEEP")

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	reader := Caller{Role: RoleReader, WorkspaceID: "ws-1", StoreID: "store-a"}

	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: codingV1, Activate: true}); err != nil {
		t.Fatalf("Import codingV1: %v", err)
	}
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: codingV2, Activate: true}); err != nil {
		t.Fatalf("Import codingV2: %v", err)
	}
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: womensV1, Activate: true}); err != nil {
		t.Fatalf("Import womensV1: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules", StoreID: "store-a"}); err != nil {
		t.Fatalf("Grant coding: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{WorkspaceID: "ws-1", Source: "builtin", PackageID: "apparel.womenswear.recommendation"}); err != nil {
		t.Fatalf("Grant womens: %v", err)
	}
	// 回退 coding 到 rev1，并撤销 womens 权限。
	if _, err := svc.Rollback(ctx, admin, "builtin", "teda.coding.rules", 1); err != nil {
		t.Fatalf("Rollback coding -> 1: %v", err)
	}
	if _, err := svc.RevokeAccess(ctx, admin, GrantRequest{WorkspaceID: "ws-1", Source: "builtin", PackageID: "apparel.womenswear.recommendation"}); err != nil {
		t.Fatalf("Revoke womens: %v", err)
	}

	// 只篡改非激活的 coding rev2 的声明附件 assets/check.json。
	tamperedAsset := filepath.Join(storeRoot, "packages", "builtin", "teda.coding.rules", "2", "assets", "check.json")
	if err := os.WriteFile(tamperedAsset, []byte(`{"sentinel":"TAMPERED_REV2_ASSET"}`), 0o644); err != nil {
		t.Fatalf("tamper rev2 asset: %v", err)
	}

	if _, err := svc.RebuildIndex(ctx, admin); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("历史修订资产篡改时 RebuildIndex 应整次拒绝返回 ErrDigestMismatch, got %v", err)
	}

	// 重启服务后，原干净 rev1 仍保持生效与可读，rev2 资产仍拒绝，womens 撤权保持。
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	svc, err = Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.RebuildIndex(ctx, admin); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("重启后未修复前 RebuildIndex 仍应拒绝, got %v", err)
	}
	items, err := svc.Search(ctx, reader, SearchRequest{})
	if err != nil || len(items) != 1 || items[0].Ref.PackageID != "teda.coding.rules" || items[0].Ref.Revision != 1 {
		t.Fatalf("重启后回退指针与撤权边界被破坏: items=%+v err=%v", items, err)
	}
	if _, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 2, RelPath: "assets/check.json"},
	}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("被篡改的 rev2 附件仍应拒绝读取, got %v", err)
	}
	if _, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "apparel.womenswear.recommendation", Revision: 1},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("重启后已撤权资源仍应返回 ErrForbidden, got %v", err)
	}

	// 干净同版重导 rev2（不激活，保持回退到 rev1），恢复后重建通过且回退与撤权均保持。
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: codingV2, Activate: false}); err != nil {
		t.Fatalf("恢复 codingV2 失败: %v", err)
	}
	if _, err := svc.RebuildIndex(ctx, admin); err != nil {
		t.Fatalf("恢复后 RebuildIndex 应通过: %v", err)
	}
	items, err = svc.Search(ctx, reader, SearchRequest{})
	if err != nil || len(items) != 1 || items[0].Ref.Revision != 1 {
		t.Fatalf("恢复并重建后回退修订 1 与撤权应保持: items=%+v err=%v", items, err)
	}
	gotAsset, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 2, RelPath: "assets/check.json"},
	})
	if err != nil || !strings.Contains(string(gotAsset.Content), "ASSET_BYTES_CODING_9981") {
		t.Fatalf("恢复后 rev2 附件应可读回原内容: err=%v", err)
	}
}

func TestRebuild_DoesNotPromoteUnregisteredDiskRevisionOrDraft(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")

	v1Dir := filepath.Join(trustedRoot, "v1")
	draftDir := filepath.Join(trustedRoot, "v5-draft")
	makeCodingPkg(t, v1Dir, 1, "REGISTERED_V1")
	makeCodingPkg(t, draftDir, 5, "REGISTERED_DRAFT_V5")

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = svc.Close() }()

	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	reader := Caller{Role: RoleReader, WorkspaceID: "ws-1"}

	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: v1Dir, Activate: true}); err != nil {
		t.Fatalf("Import v1: %v", err)
	}
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: draftDir, Activate: false}); err != nil {
		t.Fatalf("Import draft v5: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules"}); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}

	// 直接在磁盘 packages/ 下放置未登记版本 rev99 与未登记包 rogue/evil@1。
	unregRevDir := filepath.Join(storeRoot, "packages", "builtin", "teda.coding.rules", "99")
	unregPkgDir := filepath.Join(storeRoot, "packages", "rogue", "evil.pkg", "1")
	makeCodingPkg(t, unregRevDir, 99, "UNREGISTERED_REV_99")
	writeFile(t, unregPkgDir, "resource.yaml", []byte("id: evil.pkg\nrevision: 1\ndocument: index.md\n"))
	writeFile(t, unregPkgDir, "index.md", []byte("# evil\nUNREGISTERED_EVIL\n"))

	rcpt, err := svc.RebuildIndex(ctx, admin)
	if err != nil {
		t.Fatalf("RebuildIndex 应仅重建已登记的 2 个修订: %v", err)
	}
	if rcpt.Revision != 2 {
		t.Fatalf("不应提升磁盘未登记目录，期望重建 2 个修订，实际 %d", rcpt.Revision)
	}

	// 未登记版本与未登记包均不可被检索、读取或回退，且磁盘数据未被代码删除。
	if _, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 99},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未登记磁盘版本 99 不得可读, got %v", err)
	}
	if _, err := svc.Rollback(ctx, admin, "builtin", "teda.coding.rules", 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不得回退到未登记磁盘版本 99, got %v", err)
	}
	if _, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 5},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未发布草稿 5 不得可读, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(unregRevDir, "index.md")); err != nil {
		t.Fatalf("RebuildIndex 不得删除磁盘未登记数据: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unregPkgDir, "index.md")); err != nil {
		t.Fatalf("RebuildIndex 不得删除磁盘未登记包数据: %v", err)
	}

	// 若状态表指向未登记修订，RebuildIndex 必须整次拒绝。
	if _, err := svc.db.Exec(
		`INSERT INTO published_revisions(source, package_id, revision, first_activated_at) VALUES('builtin', 'teda.coding.rules', 99, '2026-12-13T00:00:00Z')`,
	); err != nil {
		t.Fatalf("构造异常 published_revisions 失败: %v", err)
	}
	if _, err := svc.RebuildIndex(ctx, admin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("状态表引用未登记修订时 RebuildIndex 应拒绝并返回 ErrNotFound, got %v", err)
	}
}

func TestRebuild_TamperedDiskWithClearedDerivedIndexStillRejectedAndRecoverable(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")

	v1Dir := filepath.Join(trustedRoot, "v1")
	makeCodingPkg(t, v1Dir, 1, "ORIGINAL_CLEAN_V1")

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	reader := Caller{Role: RoleReader, WorkspaceID: "ws-1"}

	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: v1Dir, Activate: true}); err != nil {
		t.Fatalf("Import v1: %v", err)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules"}); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}

	// 同时清空派生表 revisions 并篡改磁盘正文，模拟最坏场景。
	if _, err := svc.db.Exec(`DELETE FROM revisions`); err != nil {
		t.Fatalf("清空 revisions: %v", err)
	}
	docPath := filepath.Join(storeRoot, "packages", "builtin", "teda.coding.rules", "1", "index.md")
	if err := os.WriteFile(docPath, []byte("# 编码总则\nLAUNDERED\n"), 0o644); err != nil {
		t.Fatalf("tamper: %v", err)
	}

	if _, err := svc.RebuildIndex(ctx, admin); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("派生表清空+磁盘篡改时 RebuildIndex 仍必须按权威表拒绝, got %v", err)
	}

	// 重启后仍拒绝；用原始干净同版重导即可同时恢复磁盘和派生索引。
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	svc, err = Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if _, err := svc.RebuildIndex(ctx, admin); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("重启后未修复前 RebuildIndex 仍应拒绝, got %v", err)
	}
	if _, err := svc.ImportFromRoot(ctx, admin, ImportRequest{Source: "builtin", SrcDir: v1Dir, Activate: true}); err != nil {
		t.Fatalf("干净同版重导恢复失败: %v", err)
	}
	got, err := svc.Fetch(ctx, reader, FetchRequest{
		Ref: Ref{Source: "builtin", PackageID: "teda.coding.rules", Revision: 1},
	})
	if err != nil || !strings.Contains(string(got.Content), "ORIGINAL_CLEAN_V1") {
		t.Fatalf("恢复后读取失败: err=%v", err)
	}
	if _, err := svc.RebuildIndex(ctx, admin); err != nil {
		t.Fatalf("恢复后 RebuildIndex 应通过: %v", err)
	}
}

func TestReceipt_TraceabilityAcrossDuplicateAndRecoveryAndRestart(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storeRoot := filepath.Join(tmp, "store")
	trustedRoot := filepath.Join(tmp, "trusted")

	v1Dir := filepath.Join(trustedRoot, "v1")
	makeCodingPkg(t, v1Dir, 1, "RECEIPT_BODY_V1")

	svc, err := Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	admin := Caller{Role: RoleAdmin, WorkspaceID: "ws-1"}
	reader := Caller{Role: RoleReader, WorkspaceID: "ws-1"}

	// 1. 首次导入。
	firstRcpt, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, IdempotencyKey: "trace-k1", Activate: true,
	})
	if err != nil {
		t.Fatalf("Import first: %v", err)
	}
	if firstRcpt.Reused {
		t.Fatalf("首次导入 Reused 应为 false: %+v", firstRcpt)
	}
	if _, err := svc.GrantAccess(ctx, admin, GrantRequest{
		WorkspaceID: "ws-1", Source: "builtin", PackageID: "teda.coding.rules",
	}); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}

	// 2. 无幂等键重复导入：必须返回已持久化的原回执 ID，GetReceipt 可追溯。
	dupNoKey, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, Activate: true,
	})
	if err != nil {
		t.Fatalf("无幂等键重复导入失败: %v", err)
	}
	if !dupNoKey.Reused || dupNoKey.ReceiptID != firstRcpt.ReceiptID {
		t.Fatalf("无幂等键重复导入应复用原回执 %s，实际 %+v", firstRcpt.ReceiptID, dupNoKey)
	}
	gotNoKey, err := svc.GetReceipt(ctx, admin, dupNoKey.ReceiptID)
	if err != nil || gotNoKey.ReceiptID != firstRcpt.ReceiptID {
		t.Fatalf("无幂等键重复导入回执应可通过 GetReceipt 查到: got=%+v err=%v", gotNoKey, err)
	}

	// 3. 新幂等键重复导入：持久化回执的 Reused 字段与返回值一致，按 ID 与 Key 均可查。
	dupNewKey, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, IdempotencyKey: "trace-k2", Activate: true,
	})
	if err != nil {
		t.Fatalf("新幂等键重复导入失败: %v", err)
	}
	if !dupNewKey.Reused {
		t.Fatalf("新幂等键重复导入 Reused 应为 true: %+v", dupNewKey)
	}
	gotByID, err := svc.GetReceipt(ctx, admin, dupNewKey.ReceiptID)
	if err != nil || !gotByID.Reused || gotByID.IdempotencyKey != "trace-k2" {
		t.Fatalf("按 ID 查询新幂等键回执字段不一致: got=%+v err=%v", gotByID, err)
	}
	gotByKey, err := svc.GetReceipt(ctx, admin, "trace-k2")
	if err != nil || gotByKey.ReceiptID != dupNewKey.ReceiptID || !gotByKey.Reused {
		t.Fatalf("按 Key 查询新幂等键回执字段不一致: got=%+v err=%v", gotByKey, err)
	}

	// 4. 顺带校验：篡改同文件其它章节后，读取本章节也必须被拒绝。
	items, err := svc.Search(ctx, reader, SearchRequest{PackageID: "teda.coding.rules"})
	if err != nil || len(items) != 1 || len(items[0].Sections) < 2 {
		t.Fatalf("Search 期望至少 2 个章节: items=%+v err=%v", items, err)
	}
	sec0 := items[0].Sections[0]
	docPath := filepath.Join(storeRoot, "packages", "builtin", "teda.coding.rules", "1", "index.md")
	origDoc, _ := os.ReadFile(docPath)
	tamperedOtherSection := strings.ReplaceAll(string(origDoc), "RECEIPT_BODY_V1", "TAMPERED_SECOND_SECTION")
	if err := os.WriteFile(docPath, []byte(tamperedOtherSection), 0o644); err != nil {
		t.Fatalf("tamper second section: %v", err)
	}
	sec0Ref := items[0].Ref
	sec0Ref.SectionID = sec0.ID
	sec0Ref.SHA256 = sec0.SHA256
	if _, err := svc.Fetch(ctx, reader, FetchRequest{Ref: sec0Ref}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("同文件其它章节被篡改时，读取本章节也应返回 ErrDigestMismatch, got %v", err)
	}

	// 5. 修复后重启，所有历史回执仍可追溯。
	recRcpt, err := svc.ImportFromRoot(ctx, admin, ImportRequest{
		Source: "builtin", SrcDir: v1Dir, IdempotencyKey: "trace-recover", Activate: true,
	})
	if err != nil || recRcpt.Reused {
		t.Fatalf("修复导入异常: rcpt=%+v err=%v", recRcpt, err)
	}
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	svc, err = Open(Config{RootDir: storeRoot, TrustedImportRoots: []string{trustedRoot}})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = svc.Close() }()

	for _, id := range []string{firstRcpt.ReceiptID, dupNewKey.ReceiptID, "trace-k2", recRcpt.ReceiptID} {
		if _, err := svc.GetReceipt(ctx, admin, id); err != nil {
			t.Fatalf("重启后回执 %s 不可追溯: %v", id, err)
		}
	}
}
