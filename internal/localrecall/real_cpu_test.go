package localrecall

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/recall"
)

type t33Fixture struct {
	Instruction string            `json:"instruction"`
	Catalog     map[string]string `json:"catalog"`
	Queries     []struct {
		Input    string `json:"input"`
		Expected string `json:"expected"`
	} `json:"queries"`
}

// TestRealCPUQwen3EmbeddingOptIn 使用本机真实的 llama-server 与只读 Q8 权重在临时目录完成离线验证。
// 设置环境变量 TEDA_LOCALRECALL_REAL_CPU=1 开启，测试只使用合成查询，不访问任何真实用户材料。
func TestRealCPUQwen3EmbeddingOptIn(t *testing.T) {
	if os.Getenv("TEDA_LOCALRECALL_REAL_CPU") != "1" {
		t.Skip("设置 TEDA_LOCALRECALL_REAL_CPU=1 以运行本机真实 CPU 离线 Qwen3-Embedding-0.6B-Q8_0 验证")
	}
	modelPath := DefaultHostModelPath()
	serverBin := DefaultServerBinary()
	origInfo, err := os.Stat(modelPath)
	if err != nil {
		t.Fatalf("缺少本机固定权重文件 %s: %v", modelPath, err)
	}
	if err := CheckServerBinary(serverBin); err != nil {
		t.Fatalf("缺少本机 llama-server: %v", err)
	}

	rawFixture, err := os.ReadFile(filepath.Join("..", "..", "runs", "mvp-0.5", "cpu-recall.json"))
	if err != nil {
		t.Fatalf("读取合成基准 runs/mvp-0.5/cpu-recall.json 失败: %v", err)
	}
	var fix t33Fixture
	if err := json.Unmarshal(rawFixture, &fix); err != nil {
		t.Fatalf("解析 cpu-recall.json 失败: %v", err)
	}

	dataDir := t.TempDir()
	mgr, err := Open(Config{
		DataDir:        dataDir,
		ServerBinary:   serverBin,
		Threads:        DefaultThreads,
		StartupTimeout: 30 * time.Second,
		RequestTimeout: 15 * time.Second,
		IdleTimeout:    2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer func() {
		_ = mgr.Close()
	}()

	// 1. 只读引用安装固定 Q8 权重（核对 639150592 字节与固定 SHA-256，绝不改动原文件）
	st, err := mgr.Install(context.Background(), modelPath, InstallOptions{ReferenceOnly: true})
	if err != nil {
		t.Fatalf("离线安装固定 Q8 权重失败: %v", err)
	}
	if !st.Installed || !st.Enabled || !st.Verified || !st.Ready || st.ExpectedBytes != DefaultModelSizeBytes {
		t.Fatalf("安装后状态异常: %+v", st)
	}

	// 2. 构造合成授权目录快照 + recall.Engine（零树命中，触发 Q8 + BM25 并行补查）
	tax, err := recall.NewTaxonomy(
		recall.TaxonomyRef{ID: "synth-tax", Version: "1", Revision: "tax-v1"},
		[]recall.DimensionDef{
			{
				Key:         "scene",
				Name:        "场景",
				Perspective: recall.PerspectiveScene,
				W5H:         recall.W5HWhat,
				Kind:        recall.DimensionTree,
				Nodes:       []recall.NodeDef{{Key: "root", Label: "根"}},
			},
		},
	)
	if err != nil {
		t.Fatalf("NewTaxonomy 失败: %v", err)
	}
	entries := make([]recall.Entry, 0, len(fix.Catalog))
	for id, desc := range fix.Catalog {
		entries = append(entries, recall.Entry{
			ID:       id,
			Kind:     "capability",
			Revision: "v1",
			Title:    id,
			Text:     desc,
		})
	}
	snap := recall.Snapshot{
		ID:       "synth-snap-1",
		Revision: recall.SnapshotRevision{CatalogRevision: "cat-v1", AuthRevision: "auth-v1", TaxonomyRevision: "tax-v1"},
		Grant: recall.Grant{
			SubjectID:            "synth-user",
			AllowedPurposes:      []string{"recall"},
			Scope:                map[string]string{"env": "synth"},
			TrustSnapshotEntries: true,
		},
		Entries: entries,
	}

	// 3. 首轮运行 6 条合成正向查询：验证按需启动、6/6 首位命中、通用 Q8 标记
	for i, q := range fix.Queries {
		resp, err := mgr.Search(context.Background(), snap, q.Input, fix.Instruction, 3)
		if err != nil {
			t.Fatalf("第 %d 条正向查询失败 (%s): %v", i+1, q.Input, err)
		}
		if resp.ModelKind != recall.SemanticModelGeneral || resp.FineTuneDomain != "" {
			t.Fatalf("ModelKind 必须为 general_q8: %+v", resp)
		}
		if len(resp.Hits) == 0 || resp.Hits[0].EntryID != q.Expected {
			t.Fatalf("第 %d 条正向查询首项不符: 期望 %s，实际 %+v", i+1, q.Expected, resp.Hits)
		}
		t.Logf("POS[%d] expected=%s got=%s score=%.4f", i+1, q.Expected, resp.Hits[0].EntryID, resp.Hits[0].Score)
	}

	// 4. 核验端口防劫持与无密钥访问被 401 拒绝
	rtInfo := mgr.llamaRT.Info()
	if !rtInfo.Running || rtInfo.PID <= 0 || rtInfo.Port <= 0 {
		t.Fatalf("按需启动后运行态信息异常: %+v", rtInfo)
	}
	owned, err := verifyPIDListensOnLoopbackPort(rtInfo.PID, rtInfo.Port)
	if err != nil || !owned {
		t.Fatalf("核验子进程持有回环端口失败: owned=%v err=%v", owned, err)
	}
	noKeyClient := newLoopbackHTTPClient(rtInfo.Port, 3*time.Second)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/v1/models", rtInfo.Port), nil)
	noKeyResp, err := noKeyClient.Do(req)
	if err != nil {
		t.Fatalf("探测无密钥鉴权失败: %v", err)
	}
	_ = noKeyResp.Body.Close()
	if noKeyResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无密钥访问 /v1/models 应返回 401，实际 %d", noKeyResp.StatusCode)
	}

	// 5. 验证缓存已落盘且热查询通过 recall.Engine 正常工作
	cs, err := mgr.CacheStats(context.Background())
	if err != nil || cs.RefCount != len(fix.Catalog) || cs.VectorFileCount != len(fix.Catalog) {
		t.Fatalf("期望 6 条缓存引用和 6 个向量文件，实际: %+v err=%v", cs, err)
	}
	eng, err := recall.NewEngine(tax, recall.Options{Semantic: mgr.SemanticSearcher()})
	if err != nil {
		t.Fatalf("NewEngine 失败: %v", err)
	}
	t0 := time.Now()
	engRes, err := eng.Recall(context.Background(), snap, recall.Query{
		SubjectID:   "synth-user",
		Purpose:     "recall",
		Scope:       map[string]string{"env": "synth"},
		Text:        fix.Queries[0].Input,
		Instruction: fix.Instruction,
	})
	warmElapsed := time.Since(t0)
	if err != nil || engRes.Status != recall.StatusOK || len(engRes.Candidates) == 0 || engRes.Candidates[0].EntryID != fix.Queries[0].Expected {
		t.Fatalf("recall.Engine 联调结果异常: %+v err=%v", engRes, err)
	}
	t.Logf("Engine warm recall latency=%v top1=%s", warmElapsed, engRes.Candidates[0].EntryID)

	// 6. 低相关查询宁缺勿凑
	for _, neg := range []string{
		"今天北京天气怎么样，需要带伞吗？",
		"红烧肉怎么做才软烂入味？",
		"请帮我写一首关于春天的五言绝句。",
		"介绍一下量子纠缠的基本原理。",
	} {
		nResp, err := mgr.Search(context.Background(), snap, neg, fix.Instruction, 3)
		if err != nil {
			t.Fatalf("低相关查询失败: %v", err)
		}
		if len(nResp.Hits) != 0 {
			t.Fatalf("低相关查询 %q 应宁缺勿凑返回空，实际: %+v", neg, nResp.Hits)
		}
	}

	// 7. 移除向量缓存后可自动按原版本重建
	if err := os.RemoveAll(filepath.Join(dataDir, "cache", "vectors")); err != nil {
		t.Fatal(err)
	}
	rebuildResp, err := mgr.Search(context.Background(), snap, fix.Queries[2].Input, fix.Instruction, 3)
	if err != nil || len(rebuildResp.Hits) == 0 || rebuildResp.Hits[0].EntryID != fix.Queries[2].Expected {
		t.Fatalf("缓存丢失重建后检索失败: %+v err=%v", rebuildResp, err)
	}

	// 8. 停止并验证进程完全回收、不改动原模型文件
	pid := rtInfo.PID
	if err := mgr.Stop(context.Background()); err != nil {
		t.Fatalf("Stop 失败: %v", err)
	}
	if processAlive(pid) {
		t.Fatalf("Stop 后 llama-server 进程 %d 仍存活", pid)
	}
	afterInfo, err := os.Stat(modelPath)
	if err != nil || origInfo.Size() != afterInfo.Size() || !origInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("测试过程不得修改本机原始权重文件")
	}
}
