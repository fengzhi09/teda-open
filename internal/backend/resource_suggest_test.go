package backend

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"teda/internal/builtins"
	"teda/internal/interaction"
	"teda/internal/knowledge"
	"teda/internal/localrecall"
	"teda/internal/recall"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

const testResourcePrivateBodySentinel = "PRIVATE_BODY_SENTINEL_DO_NOT_LEAK_9911"

type liveKnowledgeFixture struct {
	server      *httptest.Server
	catalogPath string
	token       string
	tokenEnv    string
	calls       atomic.Int32
}

func makeKnowledgeTestEntry(
	ref, itemID string,
	rev int,
	kind, originTask string,
	allowedTasks, allowedSubjects []string,
	title, text string,
	tags map[string][]string,
	val knowledge.Validation,
) knowledge.Entry {
	return knowledge.Entry{
		EvidenceRef:        ref,
		ContextItemID:      itemID,
		Revision:           rev,
		ResourceKind:       kind,
		OriginTaskID:       originTask,
		AllowedTaskIDs:     allowedTasks,
		Title:              title,
		Text:               text,
		SourceText:         text,
		Tags:               tags,
		RequiredDimensions: []string{},
		ObjectScope:        map[string]string{"repository": "repo_stock", "version": "commit_demo_1"},
		Source: knowledge.Source{
			SnapshotRef:     "snapshot_" + itemID + "@1",
			UpstreamVersion: "upstream_" + itemID + "_1",
			Locator:         "docs/" + itemID + ".md#L1",
			ContentDigest:   knowledge.Digest([]byte(text)),
			SpanDigest:      knowledge.Digest([]byte(text)),
		},
		Validation:        val,
		AllowedSubjects:   allowedSubjects,
		AllowedRecipients: []string{"recipient_local_agent"},
		FactStatus:        "current",
		Lifecycle:         "present",
		ValidFrom:         "2026-01-01T00:00:00+08:00",
	}
}

func startLiveKnowledgeFixture(t *testing.T, mutate func(*knowledge.Catalog)) *liveKnowledgeFixture {
	t.Helper()
	catalog := knowledge.SyntheticCatalog()
	const tokenEnv = "TEDA_TEST_KNOWLEDGE_SUGGEST_TOKEN"
	const otherEnv = "TEDA_TEST_KNOWLEDGE_SUGGEST_OTHER"
	catalog.Authorizations[0].TokenEnv = tokenEnv
	catalog.Authorizations[1].TokenEnv = otherEnv
	if mutate != nil {
		mutate(&catalog)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	writeKnowledgeCatalogAtomic(t, path, catalog)

	const tok = "know-sug-tok-0123456"
	const otherTok = "other-sug-tok-654321"
	t.Setenv(tokenEnv, tok)
	t.Setenv(otherEnv, otherTok)

	svc, err := knowledge.NewService(knowledge.NewStore(path))
	if err != nil {
		t.Fatalf("knowledge.NewService: %v", err)
	}
	handler, err := svc.Routes(knowledge.DefaultRoutesOptions(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("knowledge.Routes: %v", err)
	}

	fx := &liveKnowledgeFixture{
		catalogPath: path,
		token:       tok,
		tokenEnv:    tokenEnv,
	}
	fx.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.calls.Add(1)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(fx.server.Close)

	t.Setenv("TEDA_KNOWLEDGE_URL", fx.server.URL)
	t.Setenv("TEDA_RETRIEVAL_TOKEN", tok)
	t.Setenv("TEDA_TASK_ID", "task_stock_card")
	t.Setenv("TEDA_PURPOSE", "coding")
	return fx
}

func writeKnowledgeCatalogAtomic(t *testing.T, path string, catalog knowledge.Catalog) {
	t.Helper()
	raw, err := knowledge.MarshalCatalog(catalog)
	if err != nil {
		t.Fatalf("MarshalCatalog: %v", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		t.Fatalf("write tmp catalog: %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("rename catalog: %v", err)
	}
}

func seedWorkspaceResourcePackage(t *testing.T, svc *Service, source, pkgID, title, summary string, tags []string) {
	t.Helper()
	ctx := context.Background()
	cat, err := builtins.Open(ctx, svc.boardBuiltinsResourceDir(), svc.boardWorkspaceID())
	if err != nil {
		t.Fatalf("open builtins: %v", err)
	}
	defer func() { _ = cat.Close() }()

	tagLines := ""
	for _, tg := range tags {
		tagLines += "  - " + tg + "\n"
	}
	manifestYAML := "id: " + pkgID + "\nrevision: 1\ntitle: " + title + "\nsummary: " + summary + "\ndocument: GUIDE.md\ntags:\n" + tagLines
	fsys := fstest.MapFS{
		"resource.yaml": &fstest.MapFile{Data: []byte(manifestYAML)},
		"GUIDE.md":      &fstest.MapFile{Data: []byte("# " + title + "\n" + testResourcePrivateBodySentinel + "\n")},
	}
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: svc.boardWorkspaceID()}
	if _, err := cat.Service().ImportFromFS(ctx, admin, resource.ImportRequest{
		Source:         source,
		IdempotencyKey: "seed-" + source + "-" + pkgID,
		Activate:       true,
	}, fsys, ""); err != nil {
		t.Fatalf("ImportFromFS %s/%s: %v", source, pkgID, err)
	}
	if _, err := cat.Service().GrantAccess(ctx, admin, resource.GrantRequest{
		WorkspaceID: svc.boardWorkspaceID(),
		Source:      source,
		PackageID:   pkgID,
	}); err != nil {
		t.Fatalf("GrantAccess %s/%s: %v", source, pkgID, err)
	}
}

func candidateRefs(cands []uiprotocol.SuggestedResourceCandidate) []string {
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.Source.Ref)
	}
	return out
}

// TestResourceSuggestPreviewAndBoardViaRealKnowledgeAPI 验证：
// 1. 知识与已核验经验经本机知识 HTTP API 召回（不可绕过），返回稳定来源/版本、适用范围、依据标签、有效性、可用状态与原因；
// 2. 未核验经验、验证失败经验、默认跨任务经验、默认跨用户经验与其他主体私有知识全部被拦截；
// 3. 预览与看板建议均不泄露原文正文、私有哨兵、宿主路径、凭据或内部 suite:teda/ 标识，且预览保持完全只读。
func TestResourceSuggestPreviewAndBoardViaRealKnowledgeAPI(t *testing.T) {
	allPass := knowledge.Validation{
		SourceFaithfulness:      "pass",
		ProfessionalCorrectness: "pass",
		TaskApplicability:       "pass",
		RecordRef:               "val_verified_1",
	}
	notChecked := knowledge.Validation{
		SourceFaithfulness:      "pass",
		ProfessionalCorrectness: "not_checked",
		TaskApplicability:       "pass",
		RecordRef:               "val_unverified_1",
	}
	failedVal := knowledge.Validation{
		SourceFaithfulness:      "pass",
		ProfessionalCorrectness: "fail",
		TaskApplicability:       "pass",
		RecordRef:               "val_failed_1",
	}

	kfx := startLiveKnowledgeFixture(t, func(c *knowledge.Catalog) {
		added := []knowledge.Entry{
			makeKnowledgeTestEntry(
				"ev_know_patch@2:span_1", "know_patch_rule", 2,
				knowledge.ResourceKindKnowledge, "", nil, nil,
				"隔离副本补丁规范", "修改源码必须在副本完成三类检查。"+testResourcePrivateBodySentinel,
				map[string][]string{"deliverable": {"code_patch"}, "intent": {"modify_code"}},
				knowledge.Validation{SourceFaithfulness: "pass", ProfessionalCorrectness: "not_checked", TaskApplicability: "pass", RecordRef: "val_k_1"},
			),
			makeKnowledgeTestEntry(
				"ev_exp_verified_same@1:span_1", "exp_same_task", 1,
				knowledge.ResourceKindExperience, "task_stock_card", nil, []string{"subject_demo"},
				"同任务已核验边界对照经验", "修改阈值前先写临界对照单测。"+testResourcePrivateBodySentinel,
				map[string][]string{"deliverable": {"code_patch"}, "intent": {"modify_code"}},
				allPass,
			),
			makeKnowledgeTestEntry(
				"ev_exp_verified_cross_granted@1:span_1", "exp_cross_granted", 1,
				knowledge.ResourceKindExperience, "task_prev", []string{"task_stock_card"}, []string{"subject_demo"},
				"显式授权跨任务复核经验", "交付前复核隔离副本差异。"+testResourcePrivateBodySentinel,
				map[string][]string{"deliverable": {"code_patch"}},
				allPass,
			),
			makeKnowledgeTestEntry(
				"ev_exp_unverified@1:span_1", "exp_unverified", 1,
				knowledge.ResourceKindExperience, "task_stock_card", nil, []string{"subject_demo"},
				"未核验经验不得出现", "未完成专业核验的草稿反思。",
				map[string][]string{"deliverable": {"code_patch"}},
				notChecked,
			),
			makeKnowledgeTestEntry(
				"ev_exp_failed@1:span_1", "exp_failed", 1,
				knowledge.ResourceKindExperience, "task_stock_card", nil, []string{"subject_demo"},
				"验证失败经验不得出现", "验证失败的历史反思。",
				map[string][]string{"deliverable": {"code_patch"}},
				failedVal,
			),
			makeKnowledgeTestEntry(
				"ev_exp_cross_task_denied@1:span_1", "exp_old_task_private", 1,
				knowledge.ResourceKindExperience, "task_old_999", nil, []string{"subject_demo"},
				"旧任务私有经验不得默认跨任务", "旧任务私有经验正文。",
				map[string][]string{"deliverable": {"code_patch"}},
				allPass,
			),
			makeKnowledgeTestEntry(
				"ev_exp_cross_user_empty@1:span_1", "exp_open_subject", 1,
				knowledge.ResourceKindExperience, "task_stock_card", nil, nil,
				"未限定主体经验不得默认共享", "缺少主体授权的经验。",
				map[string][]string{"deliverable": {"code_patch"}},
				allPass,
			),
			makeKnowledgeTestEntry(
				"ev_exp_other_user@1:span_1", "exp_other_user", 1,
				knowledge.ResourceKindExperience, "task_stock_card", nil, []string{"subject_other"},
				"其他用户私有经验不得泄露", "只对 subject_other 可见。",
				map[string][]string{"deliverable": {"code_patch"}},
				allPass,
			),
		}
		c.Entries = append(c.Entries, added...)
		for _, e := range added {
			c.TaskBindings[0].VisibleEvidenceRefs = append(c.TaskBindings[0].VisibleEvidenceRefs, e.EvidenceRef)
		}
	})

	env := newPreviewCodingEnv(t)
	env.cfg.InteractionDrivers = []interaction.Driver{
		newSynthBrowserDriver("bu-synth-check", "1.2.0", "drv-inst-1"),
	}
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	decStub := setupPreviewIsolation(t, svc)
	seedWorkspaceResourcePackage(t, svc, "workspace-pack", "verify-helper", "只读核验辅助包", "用于补丁交付前的规范核验", []string{"deliverable=code_patch", "核验"})

	ctx := context.Background()
	out := callPreview(t, cli, previewArgs(svc.InstanceID(), codingPreviewDraft, codingDims))
	// 启动时因注入了合成驱动而初始化了 interaction 引擎目录，此处精确核对预览本身未打开目标簿、未写入 goalbook.json，且零副作用。
	svc.mu.Lock()
	boardOpened := svc.board != nil
	svc.mu.Unlock()
	if boardOpened {
		t.Fatal("预览不得打开目标簿")
	}
	if _, err := os.Stat(filepath.Join(svc.cfg.StateDir, svc.boardWorkspaceID(), "goalbook.json")); !os.IsNotExist(err) {
		t.Fatalf("预览不得创建 goalbook.json：stat err=%v", err)
	}
	assertPreviewReadOnly(t, svc, cli, env.exec, svc.cfg.StateDir)

	if kfx.calls.Load() == 0 {
		t.Fatal("知识与经验召回必须通过本机知识 HTTP API，实际调用次数为 0")
	}
	if calls, _, _, _, _ := decStub.stats(); calls != 0 {
		t.Fatalf("确定路径不得调用决策模型或外部模型，实际 %d", calls)
	}
	if out.Resources == nil || out.Suggestion == nil || out.Suggestion.Resources == nil {
		t.Fatalf("GoalsPreviewOut 与 Suggestion 均应携带 Resources：out=%+v sug=%+v", out.Resources, out.Suggestion)
	}
	res := out.Resources
	if res.QueryScope != "draft" || res.WorkspaceID == "" || res.CheckedAt == "" {
		t.Fatalf("Resources 顶层元信息不完整：%+v", res)
	}

	// 1. 核对已授权知识候选。
	if !res.Knowledge.Configured || !res.Knowledge.Available || res.Knowledge.Status != uiprotocol.ResourceCandidateReady {
		t.Fatalf("知识分组应就绪：%+v", res.Knowledge)
	}
	knowRefs := candidateRefs(res.Knowledge.Candidates)
	if !slices.Contains(knowRefs, "ev_know_patch@2:span_1") {
		t.Fatalf("应命中同维度已授权知识 ev_know_patch@2:span_1，实际 %v", knowRefs)
	}
	if slices.Contains(knowRefs, "ev_private_other@1:span_1") {
		t.Fatalf("不得泄露其他主体私有知识：%v", knowRefs)
	}
	for _, c := range res.Knowledge.Candidates {
		if c.Kind != uiprotocol.SuggestedResourceKindKnowledge ||
			c.Source.Service != "knowledge-api" || c.Source.Version == "" || c.Source.SnapshotRef == "" ||
			c.Source.UpstreamVersion == "" || c.Source.Locator == "" || c.Source.Digest == "" ||
			c.Source.ReleaseRef == "" || c.Source.IndexRevision == "" ||
			c.Scope.TaskID != "task_stock_card" || c.Scope.Purpose != "coding" ||
			len(c.EvidenceTags) == 0 || len(c.RecallSources) == 0 || c.MatchLevel == "" ||
			c.Validity.Eligibility != "current" || c.Validity.Validation == nil || c.Validity.CheckedAt == "" ||
			!c.Available || c.Status != uiprotocol.ResourceCandidateReady || c.Reason == "" {
			t.Fatalf("知识候选缺少结构化字段：%+v", c)
		}
	}

	// 2. 核对已核验经验候选：旧目录中只有同任务、同主体且已核验的经验可见；跨任务还须有适用条件与审核记录。
	if !res.Experiences.Configured || !res.Experiences.Available || res.Experiences.Status != uiprotocol.ResourceCandidateReady {
		t.Fatalf("经验分组应就绪：%+v", res.Experiences)
	}
	expRefs := candidateRefs(res.Experiences.Candidates)
	slices.Sort(expRefs)
	wantExpRefs := []string{"ev_exp_verified_same@1:span_1"}
	if !slices.Equal(expRefs, wantExpRefs) {
		t.Fatalf("已核验经验候选不符（拒绝未核验、失败与缺少审核的跨任务经验，以及跨主体经验）：got=%v want=%v", expRefs, wantExpRefs)
	}
	for _, c := range res.Experiences.Candidates {
		if c.Kind != uiprotocol.SuggestedResourceKindExperience ||
			!c.Validity.Verified || c.Validity.Validation == nil ||
			c.Validity.Validation.SourceFaithfulness != "pass" ||
			c.Validity.Validation.ProfessionalCorrectness != "pass" ||
			c.Validity.Validation.TaskApplicability != "pass" ||
			c.Validity.Validation.RecordRef == "" ||
			c.Scope.IsolationNote == "" {
			t.Fatalf("经验候选验证与隔离元数据不完整：%+v", c)
		}
	}

	// 3. 核对工具候选：维度树命中编程套件 DAG 工具与同工作区 resourceapi 只读包。
	if !res.Tools.Available || res.Tools.Status != uiprotocol.ResourceCandidateReady {
		t.Fatalf("工具分组应就绪：%+v", res.Tools)
	}
	toolRefs := candidateRefs(res.Tools.Candidates)
	if !slices.Contains(toolRefs, "tool:teda/coding/dag") {
		t.Fatalf("编码维度应命中编程套件 DAG 工具，实际 %v", toolRefs)
	}
	if !slices.Contains(toolRefs, "resource://teda/workspace-pack/verify-helper/1") {
		t.Fatalf("同维度已授权工作区 resourceapi 包应作为工具候选命中，实际 %v", toolRefs)
	}
	for _, c := range res.Tools.Candidates {
		if c.Source.Service == "" || c.Source.Ref == "" || c.Source.Version == "" || c.Scope.Kind == "" || c.Reason == "" {
			t.Fatalf("工具候选结构化字段缺失：%+v", c)
		}
	}

	// 4. 严禁泄露正文哨兵、凭据、宿主路径与内部 ID。
	assertPreviewNoLeak(t, out,
		testResourcePrivateBodySentinel,
		kfx.token,
		"ev_private_other",
		"ev_exp_unverified",
		"ev_exp_failed",
		"ev_exp_cross_task_denied",
		"ev_exp_cross_user_empty",
		"ev_exp_other_user",
		svc.cfg.Workspace, svc.cfg.StateDir, env.rtDir,
	)

	// 5. 目标创建后经 ui.board.get(suggest_suites=true)（cli.BoardSuggest）返回一致的结构化资源与工具建议。
	_, goalID, _ := createTestTopicAndGoal(t, cli, "res-board", codingPreviewDraft.Title, codingPreviewDraft.Objective, codingPreviewDraft.Constraints)
	boardOut, err := cli.BoardSuggest(ctx, goalID, codingDims)
	if err != nil {
		t.Fatalf("BoardSuggest: %v", err)
	}
	if boardOut.Suggestion == nil || boardOut.Suggestion.Resources == nil {
		t.Fatalf("BoardSuggest 应返回 Suggestion.Resources：%+v", boardOut.Suggestion)
	}
	if boardOut.Suggestion.Resources.QueryScope != "goal" {
		t.Fatalf("目标建议 QueryScope 应为 goal，实际 %q", boardOut.Suggestion.Resources.QueryScope)
	}
	if got := candidateRefs(boardOut.Suggestion.Resources.Experiences.Candidates); !slices.Equal(got, wantExpRefs) {
		t.Fatalf("BoardSuggest 应与启动预览返回相同的已核验经验，实际 %v", got)
	}
	assertNoInternalSuggestionLeaks(t, boardOut, svc.cfg.Workspace, svc.cfg.StateDir)
	assertPreviewNoLeak(t, boardOut, testResourcePrivateBodySentinel, kfx.token, "ev_exp_unverified", "ev_exp_cross_task_denied")
}

// TestResourceSuggestNoHardcodedGameOrStoreAndAftersalesHardExclude 验证：
// 1. 不依赖硬编码游戏关键词或固定店铺名，按已登记驱动、工作区资源与维度/本地召回给出真实候选与缺口；
// 2. 售后阶段硬性排除售前工具（跨维度树、Q8 与 BM25 均不得召回）。
func TestResourceSuggestNoHardcodedGameOrStoreAndAftersalesHardExclude(t *testing.T) {
	t.Setenv("TEDA_KNOWLEDGE_URL", "")
	t.Setenv("TEDA_RETRIEVAL_TOKEN", "")
	t.Setenv("TEDA_TASK_ID", "")

	env := newPreviewCodingEnv(t)
	env.cfg.InteractionDrivers = []interaction.Driver{
		newSynthBrowserDriver("bu-verify-page", "2.0.1", "inst-bu-1"),
	}
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	setupPreviewIsolation(t, svc)

	// 1. 合成游戏原型草稿：不靠“游戏”关键词硬编码，按编码维度命中编程工具，按本地语义/BM25 命中浏览器核验驱动；
	// 绝不虚构游戏引擎或美术工具。
	setBoardSuggestHook(t, svc, &boardSuggestHook{
		localRecallDir: t.TempDir(),
		resourceSemantic: func(_ context.Context, snap recall.Snapshot, _ string, _ string, _ int) (recall.SemanticResponse, error) {
			if len(snap.Entries) > 0 && snap.Entries[0].Kind == "tool" {
				return recall.SemanticResponse{
					ModelID:   localrecall.DefaultModelSpec().ModelID(),
					ModelKind: recall.SemanticModelGeneral,
					Hits: []recall.SemanticHit{
						{EntryID: "interaction:bu-verify-page", Score: 0.86},
					},
				}, nil
			}
			return recall.SemanticResponse{}, recall.ErrModelUnavailable
		},
	})
	gameDraft := uiprotocol.GoalStartDraft{
		Title:     "制作离线弹幕原型第一关卡",
		Objective: "先实现移动与受击反馈，并用已登记驱动核验页面状态",
	}
	gameOut := callPreview(t, cli, previewArgs(svc.InstanceID(), gameDraft, codingDims))
	toolRefs := candidateRefs(gameOut.Resources.Tools.Candidates)
	if !slices.Contains(toolRefs, "tool:teda/coding/dag") || !slices.Contains(toolRefs, "interaction:bu-verify-page") {
		t.Fatalf("应真实召回已授权编程工具与已登记交互驱动，实际 %v", toolRefs)
	}
	for _, c := range gameOut.Resources.Tools.Candidates {
		if c.Source.Ref == "interaction:bu-verify-page" {
			if !c.Available || c.Source.Version != "2.0.1" || !slices.Contains(c.Scope.Actions, uiprotocol.InteractionActionVerify) {
				t.Fatalf("交互驱动工具候选元信息不符：%+v", c)
			}
		}
	}

	// 2. 售后阶段硬性排除售前工具：即使语义补查强行返回售前工具，也必须被硬性排除。
	setBoardSuggestHook(t, svc, &boardSuggestHook{
		localRecallDir: t.TempDir(),
		resourceSemantic: func(_ context.Context, _ recall.Snapshot, _ string, _ string, _ int) (recall.SemanticResponse, error) {
			return recall.SemanticResponse{
				ModelID:   localrecall.DefaultModelSpec().ModelID(),
				ModelKind: recall.SemanticModelGeneral,
				Hits: []recall.SemanticHit{
					{EntryID: "tool:teda/customer-service/presales", Score: 0.99},
				},
			}, nil
		},
	})
	afterOut := callPreview(t, cli, previewArgs(svc.InstanceID(), presalesPreviewDraft, &uiprotocol.BoardDimensions{Stage: "aftersales"}))
	if slices.Contains(candidateRefs(afterOut.Resources.Tools.Candidates), "tool:teda/customer-service/presales") {
		t.Fatalf("售后阶段必须硬性排除售前工具，实际 %+v", afterOut.Resources.Tools.Candidates)
	}

	// 3. 未发布单店资料时，售前工具如实标明待配置（不硬编码固定店铺名也不回退演示）。
	setBoardSuggestHook(t, svc, &boardSuggestHook{localRecallDir: t.TempDir()})
	presalesOut := callPreview(t, cli, previewArgs(svc.InstanceID(), presalesPreviewDraft, presalesDims))
	var foundPresalesTool *uiprotocol.SuggestedResourceCandidate
	for i := range presalesOut.Resources.Tools.Candidates {
		if presalesOut.Resources.Tools.Candidates[i].Source.Ref == "tool:teda/customer-service/presales" {
			foundPresalesTool = &presalesOut.Resources.Tools.Candidates[i]
			break
		}
	}
	if foundPresalesTool == nil || foundPresalesTool.Available || foundPresalesTool.Status != uiprotocol.ResourceCandidateNeedsConfig || foundPresalesTool.Scope.Store != "" {
		t.Fatalf("未发布正式单店资料时售前工具应为待配置且不虚构店铺：%+v", foundPresalesTool)
	}
}

// TestResourceSuggestSwitchingRevocationAndWebAPIParity 验证：
// 1. 切换目标/草稿、归档条目或撤销知识凭据时实时重新核验，无旧数据残留；
// 2. 经 WebUI /web/api 调用 ui.goals.preview 与 ui.board.get(suggest_suites=true) 与终端协议一致返回结构化资源与工具建议。
func TestResourceSuggestSwitchingRevocationAndWebAPIParity(t *testing.T) {
	allPass := knowledge.Validation{
		SourceFaithfulness:      "pass",
		ProfessionalCorrectness: "pass",
		TaskApplicability:       "pass",
		RecordRef:               "val_switch_1",
	}
	var currentCatalog knowledge.Catalog
	kfx := startLiveKnowledgeFixture(t, func(c *knowledge.Catalog) {
		added := []knowledge.Entry{
			makeKnowledgeTestEntry(
				"ev_k_switch@1:span_1", "k_switch", 1,
				knowledge.ResourceKindKnowledge, "", nil, nil,
				"切换核验编码规范", "库存修改请遵守边界核验。"+testResourcePrivateBodySentinel,
				map[string][]string{"deliverable": {"code_patch"}},
				allPass,
			),
			makeKnowledgeTestEntry(
				"ev_e_switch@1:span_1", "e_switch", 1,
				knowledge.ResourceKindExperience, "task_stock_card", nil, []string{"subject_demo"},
				"切换核验已验证经验", "修改阈值先补 4/5 对照。"+testResourcePrivateBodySentinel,
				map[string][]string{"deliverable": {"code_patch"}},
				allPass,
			),
		}
		c.Entries = append(c.Entries, added...)
		for _, e := range added {
			c.TaskBindings[0].VisibleEvidenceRefs = append(c.TaskBindings[0].VisibleEvidenceRefs, e.EvidenceRef)
		}
		currentCatalog = *c
	})

	ws := newWebTestServer(t)
	setupPreviewIsolation(t, ws.svc)
	ws.open()
	cookie, paired, pairResp, pairRaw := ws.session(nil)
	if pairResp.StatusCode != http.StatusOK || cookie == nil {
		t.Fatalf("web pair failed: %d %s", pairResp.StatusCode, pairRaw)
	}

	// 1. 经 WebUI /web/api 预览编码草稿，确认结构化知识、已核验经验与工具建议可用且无正文泄露。
	resp1, raw1 := ws.callWebAPI(cookie, paired.CSRF, uiprotocol.FuncGoalsPreview, map[string]any{
		"expected_backend_instance_id": ws.svc.InstanceID(),
		"draft":                        codingPreviewDraft,
		"dimensions":                   codingDims,
	}, nil)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("web ui.goals.preview failed: %d %s", resp1.StatusCode, raw1)
	}
	if strings.Contains(string(raw1), testResourcePrivateBodySentinel) || strings.Contains(string(raw1), kfx.token) {
		t.Fatalf("WebUI 预览响应泄露正文或凭据：%s", raw1)
	}
	var prev1 uiprotocol.GoalsPreviewOut
	if err := uiprotocol.DecodeStrict(raw1, &prev1); err != nil {
		t.Fatalf("WebUI 预览响应严格解码失败：%v", err)
	}
	if prev1.Resources == nil ||
		!slices.Contains(candidateRefs(prev1.Resources.Knowledge.Candidates), "ev_k_switch@1:span_1") ||
		!slices.Contains(candidateRefs(prev1.Resources.Experiences.Candidates), "ev_e_switch@1:span_1") {
		t.Fatalf("WebUI 预览应返回已授权知识与已核验经验：%+v", prev1.Resources)
	}

	// 2. 实时归档经验条目后立即再次预览：必须重新核验并移除已归档条目（无缓存）。
	updated := currentCatalog
	updated.ReleaseRef = "release_demo_2"
	updated.Entries = slices.Clone(currentCatalog.Entries)
	for i := range updated.Entries {
		if updated.Entries[i].EvidenceRef == "ev_e_switch@1:span_1" {
			updated.Entries[i].Lifecycle = "archived"
		}
	}
	writeKnowledgeCatalogAtomic(t, kfx.catalogPath, updated)

	resp2, raw2 := ws.callWebAPI(cookie, paired.CSRF, uiprotocol.FuncGoalsPreview, map[string]any{
		"expected_backend_instance_id": ws.svc.InstanceID(),
		"draft":                        codingPreviewDraft,
		"dimensions":                   codingDims,
	}, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("归档后预览失败：%d %s", resp2.StatusCode, raw2)
	}
	var prev2 uiprotocol.GoalsPreviewOut
	if err := uiprotocol.DecodeStrict(raw2, &prev2); err != nil {
		t.Fatalf("decode prev2: %v", err)
	}
	if slices.Contains(candidateRefs(prev2.Resources.Experiences.Candidates), "ev_e_switch@1:span_1") {
		t.Fatalf("已归档经验不得继续出现在后续预览：%+v", prev2.Resources.Experiences)
	}

	// 3. 撤销知识服务凭据后切换至看板目标建议：知识与经验分组立即降为待授权且候选清空，不残留旧数据。
	t.Setenv(kfx.tokenEnv, "rotated-new-token-99")

	// 经 WebUI 创建议题与目标后调用 ui.board.get(suggest_suites=true)。
	tResp, tRaw := ws.callWebAPI(cookie, paired.CSRF, uiprotocol.FuncBoardApply, map[string]any{
		"expected_backend_instance_id": ws.svc.InstanceID(),
		"command_id":                   "web-res-topic",
		"action":                       uiprotocol.BoardActionCreateTopic,
		"title":                        "资源建议切换测试议题",
	}, nil)
	if tResp.StatusCode != http.StatusOK {
		t.Fatalf("create topic via web: %d %s", tResp.StatusCode, tRaw)
	}
	var tOut uiprotocol.BoardOut
	if err := uiprotocol.DecodeStrict(tRaw, &tOut); err != nil {
		t.Fatalf("decode topic: %v", err)
	}
	gResp, gRaw := ws.callWebAPI(cookie, paired.CSRF, uiprotocol.FuncBoardApply, map[string]any{
		"expected_backend_instance_id": ws.svc.InstanceID(),
		"command_id":                   "web-res-goal",
		"action":                       uiprotocol.BoardActionCreateGoal,
		"topic_id":                     tOut.Receipt.TargetID,
		"title":                        codingPreviewDraft.Title,
		"objective":                    codingPreviewDraft.Objective,
	}, nil)
	if gResp.StatusCode != http.StatusOK {
		t.Fatalf("create goal via web: %d %s", gResp.StatusCode, gRaw)
	}
	var gOut uiprotocol.BoardOut
	if err := uiprotocol.DecodeStrict(gRaw, &gOut); err != nil {
		t.Fatalf("decode goal: %v", err)
	}

	sugResp, sugRaw := ws.callWebAPI(cookie, paired.CSRF, uiprotocol.FuncBoardGet, map[string]any{
		"goal_id":        gOut.Receipt.TargetID,
		"suggest_suites": true,
		"dimensions":     codingDims,
	}, nil)
	if sugResp.StatusCode != http.StatusOK {
		t.Fatalf("web board suggest after token revoke failed: %d %s", sugResp.StatusCode, sugRaw)
	}
	var sugOut uiprotocol.BoardOut
	if err := uiprotocol.DecodeStrict(sugRaw, &sugOut); err != nil {
		t.Fatalf("decode sugOut: %v", err)
	}
	if sugOut.Suggestion == nil || sugOut.Suggestion.Resources == nil {
		t.Fatalf("撤权后看板建议仍应返回结构化 Resources 缺口：%+v", sugOut.Suggestion)
	}
	res3 := sugOut.Suggestion.Resources
	if res3.Knowledge.Status != uiprotocol.ResourceCandidateNeedsAuthorization || res3.Knowledge.Available || len(res3.Knowledge.Candidates) != 0 {
		t.Fatalf("知识凭据失效后知识分组应转为待授权且无候选：%+v", res3.Knowledge)
	}
	if res3.Experiences.Status != uiprotocol.ResourceCandidateNeedsAuthorization || res3.Experiences.Available || len(res3.Experiences.Candidates) != 0 {
		t.Fatalf("知识凭据失效后经验分组应转为待授权且无候选：%+v", res3.Experiences)
	}
}

// TestResourceSuggestTaskScopedToolGaps 验证工具缺口按任务相关性精准披露：
// 1. 纯编码任务不混入未启用售前资料缺口、未请求的 BU/CU 交互驱动缺口或重复的知识工具缺口；
// 2. 实际涉及浏览器/网页交互的任务在缺少 BU/CU 驱动时如实披露受控交互工具缺口；
// 3. 售前客服任务不混入编程执行工具缺口，未发布单店资料时如实披露售前资料工具缺口。
func TestResourceSuggestTaskScopedToolGaps(t *testing.T) {
	t.Setenv("TEDA_KNOWLEDGE_URL", "")
	t.Setenv("TEDA_RETRIEVAL_TOKEN", "")
	t.Setenv("TEDA_TASK_ID", "")

	wsDir := t.TempDir()
	stateDir := t.TempDir()
	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	setBoardSuggestHook(t, svc, &boardSuggestHook{localRecallDir: t.TempDir()})

	// 1. 纯编码草稿（如商品卡低库存改造）：只保留编码工具自身缺口，不被售前、BU/CU 或未命中的知识检索工具缺口挤占。
	plainCodingDraft := uiprotocol.GoalStartDraft{
		Title:     "商品卡低库存提示",
		Objective: "修改 product.js，在库存小于 5 时显示“库存紧张”，其余逻辑不变",
	}
	codingOut := callPreview(t, cli, previewArgs(svc.InstanceID(), plainCodingDraft, codingDims))
	if codingOut.Resources == nil {
		t.Fatal("编码预览应返回 Resources")
	}
	codingGaps := strings.Join(codingOut.Resources.Tools.Gaps, "\n")
	if !strings.Contains(codingGaps, "编程执行工具缺口") {
		t.Fatalf("未连接执行服务的纯编码预览应披露编码执行缺口，实际 %v", codingOut.Resources.Tools.Gaps)
	}
	for _, forbid := range []string{"售前资料工具缺口", "受控交互工具缺口", "知识/经验检索工具缺口"} {
		if strings.Contains(codingGaps, forbid) {
			t.Fatalf("纯编码任务不应混入无关工具缺口 %q，实际 %v", forbid, codingOut.Resources.Tools.Gaps)
		}
	}

	// 1b. 带“规范”验收词的编码草稿：即便命中知识检索工具候选，仍不得混入售前或未请求的 BU/CU 缺口。
	normCodingOut := callPreview(t, cli, previewArgs(svc.InstanceID(), codingPreviewDraft, codingDims))
	normGaps := strings.Join(normCodingOut.Resources.Tools.Gaps, "\n")
	for _, forbid := range []string{"售前资料工具缺口", "受控交互工具缺口"} {
		if strings.Contains(normGaps, forbid) {
			t.Fatalf("编码任务不应混入无关工具缺口 %q，实际 %v", forbid, normCodingOut.Resources.Tools.Gaps)
		}
	}

	// 2. 明确涉及网页/浏览器核验的编码草稿：未登记驱动时如实披露受控交互工具缺口，仍不混入售前缺口。
	webVerifyDraft := uiprotocol.GoalStartDraft{
		Title:     "修改商品卡并用浏览器打开网页验证",
		Objective: "调整低库存展示，并在浏览器中打开页面截图核验",
	}
	webOut := callPreview(t, cli, previewArgs(svc.InstanceID(), webVerifyDraft, codingDims))
	webGaps := strings.Join(webOut.Resources.Tools.Gaps, "\n")
	if !strings.Contains(webGaps, "受控交互工具缺口") {
		t.Fatalf("涉及浏览器/网页的任务缺少驱动时应如实披露受控交互工具缺口，实际 %v", webOut.Resources.Tools.Gaps)
	}
	if strings.Contains(webGaps, "售前资料工具缺口") {
		t.Fatalf("涉及浏览器的编码任务不应混入售前资料缺口，实际 %v", webOut.Resources.Tools.Gaps)
	}

	// 3. 售前客服草稿：如实披露未发布单店资料缺口，不混入编程执行工具缺口或未请求的 BU/CU 缺口。
	presalesOut := callPreview(t, cli, previewArgs(svc.InstanceID(), presalesPreviewDraft, presalesDims))
	presalesGaps := strings.Join(presalesOut.Resources.Tools.Gaps, "\n")
	if !strings.Contains(presalesGaps, "售前资料工具缺口") {
		t.Fatalf("未发布单店资料的售前预览应披露售前资料工具缺口，实际 %v", presalesOut.Resources.Tools.Gaps)
	}
	for _, forbid := range []string{"编程执行工具缺口", "受控交互工具缺口"} {
		if strings.Contains(presalesGaps, forbid) {
			t.Fatalf("纯售前任务不应混入无关工具缺口 %q，实际 %v", forbid, presalesOut.Resources.Tools.Gaps)
		}
	}
}
