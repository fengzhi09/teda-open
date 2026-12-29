package builtins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/presales"
	"teda/internal/resource"
)

func writeStoreFixtureDir(t *testing.T, dir, store, team, brand string, rev int, priceFen int64, stock int, now time.Time) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	collected := now.Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	expires := now.Add(2 * time.Hour).UTC().Format(time.RFC3339)
	catalog := map[string]any{
		"schema":       presales.StoreSchema,
		"store":        store,
		"revision":     rev,
		"source":       fmt.Sprintf("pos-%s-v%d", store, rev),
		"collected_at": collected,
		"expires_at":   expires,
		"currency":     "CNY",
		"team":         team,
		"brands":       []string{brand},
		"guides": []map[string]any{
			{"id": "G1", "brand": brand, "revision": fmt.Sprintf("%d", rev), "section": "G1"},
		},
		"products": []map[string]any{
			{
				"receipt":      fmt.Sprintf("%s-R%d-01", store, rev),
				"store":        store,
				"sku":          store + "-W01",
				"name":         "藏青色纯色直筒裙",
				"brand":        brand,
				"guide":        "G1",
				"tags":         []string{"纯色", "通勤"},
				"on_sale":      true,
				"currency":     "CNY",
				"price_fen":    priceFen,
				"stock":        stock,
				"source":       fmt.Sprintf("pos-%s-v%d", store, rev),
				"collected_at": collected,
			},
		},
	}
	raw, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		t.Fatalf("marshal store.json: %v", err)
	}
	files := map[string][]byte{
		"store.json":   raw,
		"team-rule.md": []byte("# 团队话术\n\n只推荐本店在售有货款，预算含上限，不凑数。\n"),
		"guides.md":    []byte("# 品牌指南\n\n## G1\n藏青色直筒裙可配浅色衬衫。\n"),
		"evidence.md":  []byte(fmt.Sprintf("# 采集说明\n\n店铺 %s 版本 %d。\n", store, rev)),
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func TestBuiltinsPresalesStoreInjectionAndDemoPolicy(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.FixedZone("CST", 8*3600))
	nowFn := func() time.Time { return now }

	rootDir := t.TempDir()
	trustedRoot := t.TempDir()
	const wsID = "ws-builtins-store-e2e"

	cat, err := Open(ctx, rootDir, wsID)
	if err != nil {
		t.Fatalf("builtins.Open: %v", err)
	}
	defer func() { _ = cat.Close() }()

	// 1. 演示数据仅在明确选择时可用：默认 PresalesWithOptions{} 与 nil 正式源必须拒绝，绝不静默回退演示。
	if _, err := cat.PresalesWithOptions(ctx, PresalesOptions{}); !errors.Is(err, presales.ErrUnavailable) {
		t.Fatalf("未提供正式源且未选择演示时应返回 ErrUnavailable，got %v", err)
	}
	if _, err := cat.PresalesWithSource(ctx, "S1", "", "T1", nil); !errors.Is(err, presales.ErrUnavailable) {
		t.Fatalf("nil 正式源应返回 ErrUnavailable，got %v", err)
	}
	demoDeps, err := cat.PresalesWithOptions(ctx, PresalesOptions{UseDemo: true})
	if err != nil || !demoDeps.AllowSynthetic {
		t.Fatalf("显式 UseDemo=true 应成功且 AllowSynthetic=true，got deps=%+v err=%v", demoDeps, err)
	}

	// 2. 复用同一个 builtins.Catalog.Service() 挂载本地单店资料服务（零平行资源库）。
	storeSvc, err := presales.OpenLocalStoreService(presales.LocalStoreConfig{
		Service:      cat.Service(),
		WorkspaceID:  cat.Caller().WorkspaceID,
		TrustedRoots: []string{trustedRoot},
		Now:          nowFn,
	})
	if err != nil {
		t.Fatalf("OpenLocalStoreService: %v", err)
	}
	defer func() { _ = storeSvc.Close() }()

	s1v1Dir := filepath.Join(trustedRoot, "s1-v1")
	s1v2Dir := filepath.Join(trustedRoot, "s1-v2")
	s2v1Dir := filepath.Join(trustedRoot, "s2-v1")
	writeStoreFixtureDir(t, s1v1Dir, "S1", "T1", "素雅甲", 1, 29500, 3, now)
	writeStoreFixtureDir(t, s1v2Dir, "S1", "T1", "素雅甲", 2, 24500, 3, now)
	writeStoreFixtureDir(t, s2v1Dir, "S2", "T2", "明朗乙", 1, 26000, 2, now)

	publish := func(dir, store, team, brand string, rev int) {
		req := presales.StorePreflightRequest{
			Dir: dir, Subject: "host:admin", Store: store, Team: team, Brands: []string{brand}, Revision: rev,
		}
		pf, err := storeSvc.Preflight(ctx, req)
		if err != nil {
			t.Fatalf("Preflight %s@%d: %v", store, rev, err)
		}
		if _, err := storeSvc.Publish(ctx, presales.StorePublishRequest{
			StorePreflightRequest: req, SourceDigest: pf.SourceDigest, PreflightDigest: pf.PreflightDigest,
		}); err != nil {
			t.Fatalf("Publish %s@%d: %v", store, rev, err)
		}
	}
	publish(s1v1Dir, "S1", "T1", "素雅甲", 1)
	publish(s2v1Dir, "S2", "T2", "明朗乙", 1)

	dsS1, err := storeSvc.DataSource(ctx, "S1", "T1")
	if err != nil {
		t.Fatalf("DataSource S1: %v", err)
	}
	dsS2, err := storeSvc.DataSource(ctx, "S2", "T2")
	if err != nil {
		t.Fatalf("DataSource S2: %v", err)
	}

	// 同时指定 Source 与 UseDemo=true 必须拒绝。
	if _, err := cat.PresalesWithOptions(ctx, PresalesOptions{Source: dsS1, UseDemo: true}); !errors.Is(err, resource.ErrInvalidArgument) {
		t.Fatalf("同时指定正式源和 UseDemo 应返回 ErrInvalidArgument，got %v", err)
	}

	// 3. 正式数据源注入：AllowSynthetic 恒为 false，完整跑通 SOP + 单店正式事实。
	depsS1, err := cat.PresalesWithOptions(ctx, PresalesOptions{
		StoreID: "S1", TeamID: "T1", Source: dsS1, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("PresalesWithOptions S1: %v", err)
	}
	if depsS1.AllowSynthetic {
		t.Fatalf("正式单店接入绝不允许 AllowSynthetic=true")
	}

	reqS1 := presales.Request{
		InvocationID: "inv-e2e-s1", GoalRevision: "g1", Operation: presales.OpRecommend,
		Store: "S1", Team: "T1", Currency: "CNY", BudgetFen: int64Ptr(30000), Limit: 2,
		Occasion: "通勤", CustomerWords: "通勤，纯色优先，300以内", Preferences: []string{"纯色"},
	}
	res1, err := presales.Run(ctx, reqS1, depsS1)
	if err != nil || res1.Status != presales.StatusDraft || res1.Draft == nil || res1.Draft.Synthetic || res1.Evidence.Synthetic {
		t.Fatalf("S1 v1 正式运行失败: status=%s draft=%+v ev=%+v err=%v", res1.Status, res1.Draft, res1.Evidence, err)
	}
	if res1.Evidence.Revision != "1" || !strings.Contains(res1.Draft.Text, "295 元") {
		t.Fatalf("S1 v1 应为 295 元 rev=1，got rev=%s text=%q", res1.Evidence.Revision, res1.Draft.Text)
	}

	// 若有人向 PresalesWithSource 注入返回 Synthetic=true 的假数据源，必须立刻阻断。
	fakeDemo := presales.NewDemoCatalog()
	fakeDeps, err := cat.PresalesWithSource(ctx, "A", "", "T1", fakeDemo)
	if err != nil {
		t.Fatalf("PresalesWithSource fake: %v", err)
	}
	fakeRes, err := presales.Run(ctx, basePresalesRequest(), fakeDeps)
	if err == nil || fakeRes.Status != presales.StatusBlocked || fakeRes.Reason != presales.ReasonSyntheticDisallowed {
		t.Fatalf("正式注入收到合成数据必须阻塞(synthetic_disallowed)，got %s/%s err=%v", fakeRes.Status, fakeRes.Reason, err)
	}

	// 4. 原子发布 S1 v2（换价到 245 元）：复用旧 depsS1 立刻读到新价与新修订。
	publish(s1v2Dir, "S1", "T1", "素雅甲", 2)
	res2, err := presales.Run(ctx, reqS1, depsS1)
	if err != nil || res2.Status != presales.StatusDraft || res2.Evidence.Revision != "2" || !strings.Contains(res2.Draft.Text, "245 元") {
		t.Fatalf("S1 v2 换价后期望 245 元 rev=2，got status=%s rev=%s text=%q err=%v",
			res2.Status, res2.Evidence.Revision, res2.Draft.Text, err)
	}

	// 5. 撤销 S1 单店资料权：旧 depsS1 立刻被阻断，S2 不受影响。
	if err := storeSvc.Revoke(ctx, "S1", "T1"); err != nil {
		t.Fatalf("Revoke S1/T1: %v", err)
	}
	resRevoked, err := presales.Run(ctx, reqS1, depsS1)
	if err != nil || resRevoked.Status != presales.StatusNeedsEvidence || resRevoked.Reason != presales.ReasonAccessDenied || resRevoked.Draft != nil {
		t.Fatalf("撤权后旧 depsS1 必须阻断(access_denied)且无草稿，got %s/%s draft=%+v err=%v",
			resRevoked.Status, resRevoked.Reason, resRevoked.Draft, err)
	}

	// S2 仍正常且磁盘损坏后绝不回退演示。
	depsS2, err := cat.PresalesWithOptions(ctx, PresalesOptions{
		StoreID: "S2", TeamID: "T2", Source: dsS2, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("PresalesWithOptions S2: %v", err)
	}
	reqS2 := reqS1
	reqS2.InvocationID, reqS2.Store, reqS2.Team = "inv-e2e-s2", "S2", "T2"
	if r, err := presales.Run(ctx, reqS2, depsS2); err != nil || r.Status != presales.StatusDraft || !strings.Contains(r.Draft.Text, "260 元") {
		t.Fatalf("S2 v1 应正常运行: status=%s draft=%+v err=%v", r.Status, r.Draft, err)
	}

	// 6. 重启 Catalog 与 LocalStoreService：S2 保持可用，S1 仍撤权，RebuildIndex 通过。
	if err := cat.Close(); err != nil {
		t.Fatalf("cat.Close: %v", err)
	}
	cat2, err := Open(ctx, rootDir, wsID)
	if err != nil {
		t.Fatalf("reopen Catalog: %v", err)
	}
	defer func() { _ = cat2.Close() }()
	storeSvc2, err := presales.OpenLocalStoreService(presales.LocalStoreConfig{
		Service:      cat2.Service(),
		WorkspaceID:  cat2.Caller().WorkspaceID,
		TrustedRoots: []string{trustedRoot},
		Now:          nowFn,
	})
	if err != nil {
		t.Fatalf("reopen LocalStoreService: %v", err)
	}
	if _, err := storeSvc2.Current(ctx, "S1", "T1"); !errors.Is(err, presales.ErrForbidden) {
		t.Fatalf("重启后已撤权的 S1 不得恢复，got %v", err)
	}
	if cur, err := storeSvc2.Current(ctx, "S2", "T2"); err != nil || cur.Revision != 1 {
		t.Fatalf("重启后 S2 应保持 v1，got %+v err=%v", cur, err)
	}
	if _, err := cat2.Service().RebuildIndex(ctx, resource.Caller{Role: resource.RoleAdmin, WorkspaceID: wsID}); err != nil {
		t.Fatalf("共享资源库 RebuildIndex 应通过校验: %v", err)
	}

	// 损坏 S2 资产后：绝不回退演示。
	s2Asset := filepath.Join(rootDir, "packages", presales.StoreSource, presales.StorePackageID("S2"), "1", "assets", "store.json")
	if err := os.Remove(s2Asset); err != nil {
		t.Fatalf("删除 S2 store.json 失败: %v", err)
	}
	dsS2After, _ := storeSvc2.DataSource(ctx, "S2", "T2")
	depsS2After, err := cat2.PresalesWithOptions(ctx, PresalesOptions{
		StoreID: "S2", TeamID: "T2", Source: dsS2After, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("PresalesWithOptions S2 after restart: %v", err)
	}
	resDamaged, err := presales.Run(ctx, reqS2, depsS2After)
	if err != nil || resDamaged.Status != presales.StatusNeedsEvidence || resDamaged.Draft != nil || resDamaged.Evidence != nil {
		t.Fatalf("资产缺失/损坏时不得回退演示，got %+v err=%v", resDamaged, err)
	}
}
