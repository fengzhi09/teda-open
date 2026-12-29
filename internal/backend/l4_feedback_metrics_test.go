package backend

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/feedback"
	"teda/internal/uiprotocol"
)

func l4f64(v float64) *float64 { return &v }

func l4AlmostEqual(got *float64, want float64) bool {
	return got != nil && math.Abs(*got-want) < 1e-9
}

func l4TestHandling(id, issueID, layer string) feedback.Handling {
	return feedback.Handling{
		ID: id, IssueID: issueID, TaskID: "task-" + id, RunID: "run-" + id, Layer: layer,
		ActorID: "actor-" + id, ActorVersion: "v1", GoalRevision: "rev1",
		BSPID: "bsp-demo", BSPRevision: "v1", Industry: "games", Profession: "studio", Category: "dispatch",
	}
}

func TestL4FeedbackMetricsPeakFirstValidAndDedup(t *testing.T) {
	day := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	h := l4TestHandling("h-l4", "issue-1", "L4")
	facts := []feedback.Fact{
		{EventID: "ev-h1", EvidenceID: "e1", At: day, Handling: &h},
		// 决策点 p1：首次有效评分 20，同点复评 95 不覆盖首评。
		{EventID: "ev-d1", EvidenceID: "e1", At: day.Add(time.Minute), Decision: &feedback.Decision{HandlingID: h.ID, PointID: "p1", Type: "工程路由", Order: 1, Score: l4f64(20)}},
		{EventID: "ev-d2", EvidenceID: "e1", At: day.Add(2 * time.Minute), Decision: &feedback.Decision{HandlingID: h.ID, PointID: "p1", Type: "工程路由", Order: 2, Score: l4f64(95)}},
		// 决策点 p2：Order 1 尚无有效分（nil），Order 2 首次有效评分 40，复评 88 不覆盖。
		{EventID: "ev-d3", EvidenceID: "e1", At: day.Add(3 * time.Minute), Decision: &feedback.Decision{HandlingID: h.ID, PointID: "p2", Type: "职业分派", Order: 1}},
		{EventID: "ev-d4", EvidenceID: "e1", At: day.Add(4 * time.Minute), Decision: &feedback.Decision{HandlingID: h.ID, PointID: "p2", Type: "职业分派", Order: 2, Score: l4f64(40)}},
		{EventID: "ev-d5", EvidenceID: "e1", At: day.Add(5 * time.Minute), Decision: &feedback.Decision{HandlingID: h.ID, PointID: "p2", Type: "职业分派", Order: 3, Score: l4f64(88)}},
		// 决策点 p3：60 分；另一点并列 60 分不抬高均值，也不增加承接数。
		{EventID: "ev-d6", EvidenceID: "e1", At: day.Add(6 * time.Minute), Decision: &feedback.Decision{HandlingID: h.ID, PointID: "p3", Type: "资源分配", Order: 1, Score: l4f64(60)}},
		{EventID: "ev-d7", EvidenceID: "e1", At: day.Add(7 * time.Minute), Decision: &feedback.Decision{HandlingID: h.ID, PointID: "p4", Type: "整体交付", Order: 1, Score: l4f64(60)}},
		{EventID: "ev-disp", EvidenceID: "e1", At: day.Add(8 * time.Minute), Disposition: &feedback.Disposition{HandlingID: h.ID, Outcome: "direct"}},
	}
	receipts := make([]feedback.Receipt, 0, len(facts)+2)
	for i, f := range facts {
		receipts = append(receipts, feedback.Receipt{Sequence: int64(i + 1), Fact: f})
	}
	// 重复回执：相同 EventID 再次出现，以及完全重复的 Handling 回执，均不得增加承接数。
	receipts = append(receipts,
		feedback.Receipt{Sequence: 90, Fact: facts[0]},
		feedback.Receipt{Sequence: 91, Fact: facts[5]},
	)

	out := computeL4FeedbackMetrics(receipts)
	if out.Handlings != 1 || out.SelfResolved != 1 {
		t.Fatalf("handlings/self_resolved = %d/%d, want 1/1", out.Handlings, out.SelfResolved)
	}
	if !l4AlmostEqual(out.ConfusionMean, 60) || out.ConfusionValid != 1 || out.ConfusionApplicable != 1 {
		t.Fatalf("confusion = mean:%v valid:%d applicable:%d, want mean 60, valid/applicable 1/1", out.ConfusionMean, out.ConfusionValid, out.ConfusionApplicable)
	}
	l4b := out.ByLayer["L4"]
	if l4b.Handlings != 1 || !l4AlmostEqual(l4b.ConfusionMean, 60) || !l4AlmostEqual(l4b.SelfResolutionRate, 100) {
		t.Fatalf("L4 bucket mismatch: %+v", l4b)
	}
	if l4b.DirectResolutionRate != nil || l4b.FinalResolutionRate != nil {
		t.Fatalf("escalated==0 时上送解决率必须为 nil: %+v", l4b)
	}
	if len(out.Daily) != 1 || out.Daily[0].Date != "2026-12-01" || !l4AlmostEqual(out.Daily[0].ConfusionMean, 60) {
		t.Fatalf("daily mismatch: %+v", out.Daily)
	}
}

func TestL4FeedbackMetricsUnscoredHandlingDenominator(t *testing.T) {
	day := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	mkH := func(id, layer string) feedback.Handling { return l4TestHandling(id, "iss-"+id, layer) }
	h1, h2, h3 := mkH("h1", "L2"), mkH("h2", "L2"), mkH("h3", "L2")
	l4u := mkH("h-l4", "L4")
	facts := []feedback.Fact{
		// h1：有有效 0 分（零分有效），本层直接解决。
		{EventID: "u1", EvidenceID: "e", At: day, Handling: &h1},
		{EventID: "u2", EvidenceID: "e", At: day.Add(time.Minute), Decision: &feedback.Decision{HandlingID: h1.ID, PointID: "p", Order: 1, Score: l4f64(0)}},
		{EventID: "u3", EvidenceID: "e", At: day.Add(2 * time.Minute), Disposition: &feedback.Disposition{HandlingID: h1.ID, Outcome: "direct"}},
		// h2：无评分，但本层直接解决——仍计入自解决率分子分母，不进困惑度分母。
		{EventID: "u4", EvidenceID: "e", At: day, Handling: &h2},
		{EventID: "u5", EvidenceID: "e", At: day.Add(2 * time.Minute), Disposition: &feedback.Disposition{HandlingID: h2.ID, Outcome: "assisted"}},
		// h3：无评分，未解决（移交），不计本层自解分子，计入分母。
		{EventID: "u6", EvidenceID: "e", At: day, Handling: &h3},
		// L4：唯一一笔承接完全无分，困惑度均值必须为 nil，但自解决率可为 0%（非 nil）。
		{EventID: "u7", EvidenceID: "e", At: day, Handling: &l4u},
		{EventID: "u8", EvidenceID: "e", At: day.Add(3 * time.Minute), Disposition: &feedback.Disposition{HandlingID: l4u.ID, Outcome: "failed"}},
	}
	receipts := make([]feedback.Receipt, 0, len(facts))
	for i, f := range facts {
		receipts = append(receipts, feedback.Receipt{Sequence: int64(i + 1), Fact: f})
	}
	out := computeL4FeedbackMetrics(receipts)

	l2 := out.ByLayer["L2"]
	if l2.Handlings != 3 || l2.SelfResolved != 2 || !l4AlmostEqual(l2.SelfResolutionRate, 200.0/3.0) {
		t.Fatalf("L2 self resolution should count unscored handlings in denominator: %+v", l2)
	}
	if l2.ConfusionValid != 1 || l2.ConfusionApplicable != 3 || !l4AlmostEqual(l2.ConfusionMean, 0) {
		t.Fatalf("L2 confusion must keep valid zero score and exclude unscored from mean: %+v", l2)
	}

	l4 := out.ByLayer["L4"]
	if l4.Handlings != 1 || l4.ConfusionValid != 0 || l4.ConfusionApplicable != 1 || l4.ConfusionMean != nil {
		t.Fatalf("L4 unscored confusion_mean must be nil with valid/applicable 0/1: %+v", l4)
	}
	if !l4AlmostEqual(l4.SelfResolutionRate, 0) {
		t.Fatalf("L4 self_resolution_rate 0%% must be non-nil 0: %v", l4.SelfResolutionRate)
	}

	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"confusion_mean":null`) {
		t.Fatalf("JSON must encode missing confusion mean as null, got %s", string(raw))
	}
	var decoded uiprotocol.L4FeedbackMetricsOut
	if err := uiprotocol.DecodeStrict(raw, &decoded); err != nil {
		t.Fatalf("DecodeStrict failed: %v", err)
	}
	if decoded.ByLayer["L4"].ConfusionMean != nil {
		t.Fatal("decoded L4 confusion_mean should remain nil")
	}
}

func TestL4FeedbackMetricsLayerResolutionRates(t *testing.T) {
	day := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	hA2 := l4TestHandling("ha2", "issueA", "L2")
	hA3 := l4TestHandling("ha3", "issueA", "L3")
	hA4 := l4TestHandling("ha4", "issueA", "L4")
	hB2 := l4TestHandling("hb2", "issueB", "L2")
	hC3 := l4TestHandling("hc3", "issueC", "L3")
	hD4 := l4TestHandling("hd4", "issueD", "L4")

	// 承接链：
	// A: L2(ha2) -> L3(ha3) -> L4(ha4, direct)
	// B: L2(hb2, direct)
	// C: L3(hc3, assisted)
	// D: L4(hd4, failed)
	facts := []feedback.Fact{
		{EventID: "e1", EvidenceID: "ev", At: day, Handling: &hA2},
		{EventID: "e2", EvidenceID: "ev", At: day.Add(time.Minute), Handling: &hB2},
		{EventID: "e3", EvidenceID: "ev", At: day.Add(2 * time.Minute), Disposition: &feedback.Disposition{HandlingID: hB2.ID, Outcome: "direct"}},
		{EventID: "e4", EvidenceID: "ev", At: day.Add(3 * time.Minute), Handling: &hC3},
		{EventID: "e5", EvidenceID: "ev", At: day.Add(4 * time.Minute), Disposition: &feedback.Disposition{HandlingID: hC3.ID, Outcome: "assisted"}},
		{EventID: "e6", EvidenceID: "ev", At: day.Add(5 * time.Minute), Handling: &hD4},
		{EventID: "e7", EvidenceID: "ev", At: day.Add(6 * time.Minute), Disposition: &feedback.Disposition{HandlingID: hD4.ID, Outcome: "failed"}},
		// 正式移交回执同时终结来源承接并建立接手承接。
		{EventID: "e8", EvidenceID: "ev", At: day.Add(10 * time.Minute), Transfer: &feedback.Transfer{FromID: hA2.ID, Receiver: hA3}},
		{EventID: "e9", EvidenceID: "ev", At: day.Add(20 * time.Minute), Transfer: &feedback.Transfer{FromID: hA3.ID, Receiver: hA4}},
		{EventID: "e10", EvidenceID: "ev", At: day.Add(30 * time.Minute), Disposition: &feedback.Disposition{HandlingID: hA4.ID, Outcome: "direct"}},
	}
	receipts := make([]feedback.Receipt, 0, len(facts))
	for i, f := range facts {
		receipts = append(receipts, feedback.Receipt{Sequence: int64(i + 1), Fact: f})
	}

	out := computeL4FeedbackMetrics(receipts)

	l2 := out.ByLayer["L2"]
	if l2.Handlings != 2 || l2.SelfResolved != 1 || !l4AlmostEqual(l2.SelfResolutionRate, 50) ||
		l2.Escalated != 1 || l2.DirectResolved != 0 || !l4AlmostEqual(l2.DirectResolutionRate, 0) ||
		l2.FinalResolved != 1 || !l4AlmostEqual(l2.FinalResolutionRate, 100) {
		t.Fatalf("L2 rates mismatch: %+v", l2)
	}

	l3 := out.ByLayer["L3"]
	if l3.Handlings != 2 || l3.SelfResolved != 1 || !l4AlmostEqual(l3.SelfResolutionRate, 50) ||
		l3.Escalated != 1 || l3.DirectResolved != 1 || !l4AlmostEqual(l3.DirectResolutionRate, 100) ||
		l3.FinalResolved != 1 || !l4AlmostEqual(l3.FinalResolutionRate, 100) {
		t.Fatalf("L3 rates mismatch: %+v", l3)
	}

	l4 := out.ByLayer["L4"]
	if l4.Handlings != 2 || l4.SelfResolved != 1 || !l4AlmostEqual(l4.SelfResolutionRate, 50) || l4.Escalated != 0 ||
		l4.DirectResolutionRate != nil || l4.FinalResolutionRate != nil {
		t.Fatalf("L4 rates mismatch: %+v", l4)
	}
	if _, ok := out.ByLayer["L1"]; ok {
		t.Fatal("L1 must not appear in ByLayer")
	}
}

func TestL4FeedbackMetricsDailySeries(t *testing.T) {
	d1 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	mkH := func(id, issue, layer string) feedback.Handling { return l4TestHandling(id, issue, layer) }
	h1, h2, h3, h4, h5 := mkH("d1a", "i1", "L2"), mkH("d1b", "i2", "L4"), mkH("d2a", "i3", "L4"), mkH("d2b", "i4", "L4"), mkH("d2c", "i5", "L2")
	l3Recv := l4TestHandling("d1c-l3", "i5", "L3")

	facts := []feedback.Fact{
		// Day 1: h1 (L2, peak 60, 自解后又被移交? 不——保持 h1 本层自解，h5 为跨日移交场景)。
		{EventID: "f01", EvidenceID: "e", At: d1, Handling: &h1},
		{EventID: "f02", EvidenceID: "e", At: d1.Add(time.Minute), Decision: &feedback.Decision{HandlingID: h1.ID, PointID: "p", Order: 1, Score: l4f64(60)}},
		{EventID: "f03", EvidenceID: "e", At: d1.Add(2 * time.Minute), Disposition: &feedback.Disposition{HandlingID: h1.ID, Outcome: "direct"}},
		// Day 1: h2 (L4, peak 40, failed)。
		{EventID: "f04", EvidenceID: "e", At: d1, Handling: &h2},
		{EventID: "f05", EvidenceID: "e", At: d1.Add(time.Minute), Decision: &feedback.Decision{HandlingID: h2.ID, PointID: "p", Order: 1, Score: l4f64(40)}},
		{EventID: "f06", EvidenceID: "e", At: d1.Add(3 * time.Minute), Disposition: &feedback.Disposition{HandlingID: h2.ID, Outcome: "failed"}},
		// Day 2: h3 (L4, peak 30, direct)，h4 (L4, 无评分, direct)，h5 (L2 于 Day1 深夜 23:30 承接，Day2 移交 L3 并直接解决)。
		{EventID: "f07", EvidenceID: "e", At: d2, Handling: &h3},
		{EventID: "f08", EvidenceID: "e", At: d2.Add(time.Minute), Decision: &feedback.Decision{HandlingID: h3.ID, PointID: "p", Order: 1, Score: l4f64(30)}},
		{EventID: "f09", EvidenceID: "e", At: d2.Add(2 * time.Minute), Disposition: &feedback.Disposition{HandlingID: h3.ID, Outcome: "direct"}},
		{EventID: "f10", EvidenceID: "e", At: d2, Handling: &h4},
		{EventID: "f11", EvidenceID: "e", At: d2.Add(2 * time.Minute), Disposition: &feedback.Disposition{HandlingID: h4.ID, Outcome: "direct"}},
		{EventID: "f12", EvidenceID: "e", At: time.Date(2026, 12, 5, 23, 30, 0, 0, time.UTC), Handling: &h5},
		{EventID: "f13", EvidenceID: "e", At: d2.Add(time.Hour), Transfer: &feedback.Transfer{FromID: h5.ID, Receiver: l3Recv}},
		{EventID: "f14", EvidenceID: "e", At: d2.Add(2 * time.Hour), Disposition: &feedback.Disposition{HandlingID: l3Recv.ID, Outcome: "direct"}},
	}
	receipts := make([]feedback.Receipt, 0, len(facts))
	for i, f := range facts {
		receipts = append(receipts, feedback.Receipt{Sequence: int64(i + 1), Fact: f})
	}

	out := computeL4FeedbackMetrics(receipts)
	if len(out.Daily) != 2 {
		t.Fatalf("want 2 daily points, got %+v", out.Daily)
	}
	d0, d1pt := out.Daily[0], out.Daily[1]
	if d0.Date != "2026-12-05" || d1pt.Date != "2026-12-06" {
		t.Fatalf("daily dates mismatch: %s, %s", d0.Date, d1pt.Date)
	}

	// Day 1 含 L2(h1: 60 自解)、L4(h2: 40 未解) 与 23:30 的 L2(h5: 无评分, 移交)：共 3 笔。
	if d0.Handlings != 3 || d0.ConfusionValid != 2 || d0.ConfusionApplicable != 3 ||
		!l4AlmostEqual(d0.ConfusionMean, 50) || !l4AlmostEqual(d0.SelfResolutionRate, 100.0/3.0) {
		t.Fatalf("day 1 overall mismatch: %+v", d0)
	}
	if got := d0.ByLayer["L2"]; got.Handlings != 2 || !l4AlmostEqual(got.ConfusionMean, 60) || got.ConfusionValid != 1 || got.ConfusionApplicable != 2 ||
		!l4AlmostEqual(got.DirectResolutionRate, 100) || !l4AlmostEqual(got.FinalResolutionRate, 100) {
		t.Fatalf("day 1 L2 bucket mismatch (上送后解决应归来源承接日): %+v", got)
	}

	// Day2 承接含 L4(h3,h4) 与 L3 自己的接手承接 l3Recv，共 3 笔；有分仅 h3(30)。
	if d1pt.Handlings != 3 || d1pt.ConfusionValid != 1 || d1pt.ConfusionApplicable != 3 ||
		!l4AlmostEqual(d1pt.ConfusionMean, 30) || !l4AlmostEqual(d1pt.SelfResolutionRate, 100) {
		t.Fatalf("day 2 overall mismatch (不得把 h5 的次日移交再算成来源层新承接): %+v", d1pt)
	}
	if got := d1pt.ByLayer["L4"]; got.Handlings != 2 || got.ConfusionValid != 1 || !l4AlmostEqual(got.ConfusionMean, 30) || !l4AlmostEqual(got.SelfResolutionRate, 100) {
		t.Fatalf("day 2 L4 bucket mismatch: %+v", got)
	}
	if got := d1pt.ByLayer["L3"]; got.Handlings != 1 || !l4AlmostEqual(got.SelfResolutionRate, 100) {
		t.Fatalf("L3 接收方自解只算在 L3 自己的承接日（Day2 新增 1 笔 L3 承接且自解）: %+v", got)
	}
	if got := d0.ByLayer["L3"]; got.Handlings != 0 || got.SelfResolutionRate != nil {
		t.Fatalf("Day1 尚无 L3 承接，L3 率值必须为 nil: %+v", got)
	}
}

func l4HostTestEnv(t *testing.T) (*Service, feedback.HostIdentity, string) {
	t.Helper()
	wsDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(parent, "private")
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(private, "grants.json")

	svc, _, _ := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	svc.tasks = newTaskService(&TasksConfig{Workspaces: []TaskWorkspace{{Ref: "ws-main", Label: "测试工程", Root: wsDir}}})

	host := feedback.HostIdentity{WorkspaceID: svc.boardWorkspaceID(), ProjectID: "ws-main", ProjectRoot: wsDir}
	t.Setenv(feedback.HostConfigEnv, configPath)
	return svc, host, configPath
}

func writeL4HostGrant(t *testing.T, configPath string, host feedback.HostIdentity, read, collect bool) {
	t.Helper()
	label := feedback.HostLabels{BSPID: "bsp-demo", BSPRevision: "v1", Industry: "games", Profession: "studio"}
	reg := map[string]any{
		"id": "l4-grant", "workspace_id": host.WorkspaceID, "project_id": host.ProjectID, "project_root": host.ProjectRoot,
		"permission_scope": "gen-1", "scorer_version": "score-v1",
		"collect": collect, "read": read, "labels": []feedback.HostLabels{label},
	}
	raw, err := json.Marshal(map[string]any{"registrations": []any{reg}})
	if err != nil {
		t.Fatal(err)
	}
	tmp := configPath + ".next"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, configPath); err != nil {
		t.Fatal(err)
	}
}

func callL4OverviewOut(t *testing.T, svc *Service) uiprotocol.L4OverviewOut {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{
		"api_version": "1", "request_id": "r-l4fm",
		"expected_backend_instance_id": svc.instanceID,
		"expected_workspace_id":        svc.boardWorkspaceID(),
	})
	resp, prob := l4OverviewRoute(context.Background(), svc, raw, baseArgsView{APIVersion: "1", RequestID: "r-l4fm"})
	if prob != nil {
		t.Fatalf("ui.l4.overview 不应因反馈库状态报错: %+v", prob)
	}
	encoded, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var out uiprotocol.L4OverviewOut
	if err := uiprotocol.DecodeStrict(encoded, &out); err != nil {
		t.Fatalf("DecodeStrict: %v (raw=%s)", err, string(encoded))
	}
	return out
}

func assertL4RatesNil(t *testing.T, fm *uiprotocol.L4FeedbackMetricsOut) {
	t.Helper()
	if fm == nil {
		t.Fatal("FeedbackMetrics must not be nil")
	}
	if fm.ConfusionMean != nil || fm.SelfResolutionRate != nil || fm.DirectResolutionRate != nil || fm.FinalResolutionRate != nil {
		t.Fatalf("顶层率值/均值必须全为 nil: %+v", fm)
	}
	if len(fm.ByLayer) != 3 {
		t.Fatalf("ByLayer 必须只包含 L2/L3/L4 三层: %+v", fm.ByLayer)
	}
	for _, layer := range []string{"L2", "L3", "L4"} {
		b, ok := fm.ByLayer[layer]
		if !ok || b.ConfusionMean != nil || b.SelfResolutionRate != nil || b.DirectResolutionRate != nil || b.FinalResolutionRate != nil {
			t.Fatalf("%s 层率值必须为 nil: %+v ok=%v", layer, b, ok)
		}
	}
}

func TestL4FeedbackMetricsOverviewStatusesAndRealStore(t *testing.T) {
	ctx := context.Background()
	svc, host, configPath := l4HostTestEnv(t)

	// 1. 未配置反馈环境（ErrDisabled）-> unavailable，率值全 nil。
	t.Setenv(feedback.HostConfigEnv, "")
	out := callL4OverviewOut(t, svc)
	if out.FeedbackMetrics.SourceStatus != l4FeedbackSourceUnavailable || out.FeedbackMetrics.Note == "" {
		t.Fatalf("disabled feedback status mismatch: %+v", out.FeedbackMetrics)
	}
	assertL4RatesNil(t, out.FeedbackMetrics)

	// 2. 配置了授权但反馈库尚未建立（ErrNotReady）-> empty，率值全 nil。
	t.Setenv(feedback.HostConfigEnv, configPath)
	writeL4HostGrant(t, configPath, host, true, true)
	out = callL4OverviewOut(t, svc)
	if out.FeedbackMetrics.SourceStatus != l4FeedbackSourceEmpty || out.FeedbackMetrics.Note == "" {
		t.Fatalf("not-ready feedback status mismatch: %+v", out.FeedbackMetrics)
	}
	assertL4RatesNil(t, out.FeedbackMetrics)

	// 3. 空库（已建库但无回执）-> empty，率值全 nil。
	if err := feedback.RecordHost(ctx, host); err != nil {
		t.Fatalf("create empty feedback store: %v", err)
	}
	out = callL4OverviewOut(t, svc)
	if out.FeedbackMetrics.SourceStatus != l4FeedbackSourceEmpty {
		t.Fatalf("empty db status mismatch: %+v", out.FeedbackMetrics)
	}
	assertL4RatesNil(t, out.FeedbackMetrics)

	// 4. 无读取权限（read=false）-> unavailable（或诚实非 ok 状态），绝不填零也不报错。
	writeL4HostGrant(t, configPath, host, false, false)
	out = callL4OverviewOut(t, svc)
	if out.FeedbackMetrics.SourceStatus != l4FeedbackSourceUnavailable && out.FeedbackMetrics.SourceStatus != l4FeedbackSourceEmpty {
		t.Fatalf("denied feedback status must be unavailable/empty: %+v", out.FeedbackMetrics)
	}
	assertL4RatesNil(t, out.FeedbackMetrics)

	// 5. 恢复授权并写入真实回执：走通真实 SQLite 存储 -> PageHostWindow -> 聚合全链路。
	writeL4HostGrant(t, configPath, host, true, true)
	day1 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	gh1 := l4TestHandling("g1-l4", "issueG1", "L4")
	gh2 := l4TestHandling("g2-l2", "issueG2", "L2")
	gh2r3 := l4TestHandling("g2-l3", "issueG2", "L3")
	gUnscored := l4TestHandling("g3-l4", "issueG3", "L4")
	hostFacts := []feedback.Fact{
		{EventID: "h-ev-1", EvidenceID: "evidence-1", At: day1, Handling: &gh1},
		{EventID: "h-ev-2", EvidenceID: "evidence-1", At: day1.Add(time.Minute), Decision: &feedback.Decision{HandlingID: gh1.ID, PointID: "route", Type: "工程路由", Order: 1, Score: l4f64(20)}},
		{EventID: "h-ev-3", EvidenceID: "evidence-1", At: day1.Add(2 * time.Minute), Decision: &feedback.Decision{HandlingID: gh1.ID, PointID: "role", Type: "职业分派", Order: 1, Score: l4f64(40)}},
		{EventID: "h-ev-4", EvidenceID: "evidence-1", At: day1.Add(3 * time.Minute), Decision: &feedback.Decision{HandlingID: gh1.ID, PointID: "res", Type: "资源分配", Order: 1, Score: l4f64(60)}},
		{EventID: "h-ev-5", EvidenceID: "evidence-1", At: day1.Add(4 * time.Minute), Decision: &feedback.Decision{HandlingID: gh1.ID, PointID: "route", Type: "工程路由", Order: 2, Score: l4f64(99)}},
		{EventID: "h-ev-6", EvidenceID: "evidence-1", At: day1.Add(5 * time.Minute), Disposition: &feedback.Disposition{HandlingID: gh1.ID, Outcome: "direct"}},
		{EventID: "h-ev-7", EvidenceID: "evidence-1", At: day1, Handling: &gh2},
		{EventID: "h-ev-8", EvidenceID: "evidence-1", At: day1.Add(time.Minute), Decision: &feedback.Decision{HandlingID: gh2.ID, PointID: "check", Order: 1, Score: l4f64(90)}},
		{EventID: "h-ev-9", EvidenceID: "evidence-1", At: day1.Add(2 * time.Minute), Transfer: &feedback.Transfer{FromID: gh2.ID, Receiver: gh2r3}},
		{EventID: "h-ev-10", EvidenceID: "evidence-1", At: day1.Add(10 * time.Minute), Decision: &feedback.Decision{HandlingID: gh2r3.ID, PointID: "verify", Order: 1, Score: l4f64(30)}},
		{EventID: "h-ev-11", EvidenceID: "evidence-1", At: day1.Add(15 * time.Minute), Disposition: &feedback.Disposition{HandlingID: gh2r3.ID, Outcome: "direct"}},
		// 第二天无评分 L4 承接且失败：自解决率分母+1，困惑度分母不加。
		{EventID: "h-ev-12", EvidenceID: "evidence-1", At: day2, Handling: &gUnscored},
		{EventID: "h-ev-13", EvidenceID: "evidence-1", At: day2.Add(time.Minute), Disposition: &feedback.Disposition{HandlingID: gUnscored.ID, Outcome: "failed"}},
	}
	// 重发相同 EventID 且内容一致的回执：底层幂等忽略，聚合也不得重复计数。
	if err := feedback.RecordHost(ctx, host, hostFacts...); err != nil {
		t.Fatalf("RecordHost: %v", err)
	}
	if err := feedback.RecordHost(ctx, host, hostFacts[0]); err != nil {
		t.Fatalf("RecordHost idempotent retry: %v", err)
	}

	out = callL4OverviewOut(t, svc)
	fm := out.FeedbackMetrics
	if fm.SourceStatus != l4FeedbackSourceOK || fm.SourceBinding == "" {
		t.Fatalf("expected ok source status with binding: %+v", fm)
	}
	// L4: gh1(peak 60, direct) + gUnscored(无分, failed) -> handlings 2, self 1/2=50, valid 1, applicable 2, mean 60。
	l4b := fm.ByLayer["L4"]
	if l4b.Handlings != 2 || !l4AlmostEqual(l4b.SelfResolutionRate, 50) || !l4AlmostEqual(l4b.ConfusionMean, 60) ||
		l4b.ConfusionValid != 1 || l4b.ConfusionApplicable != 2 {
		t.Fatalf("real store L4 bucket mismatch: %+v", l4b)
	}
	// L2: gh2(peak 90, 移交) -> handlings 1, self 0%, escalated 1, direct 100%, final 100%。
	l2b := fm.ByLayer["L2"]
	if l2b.Handlings != 1 || !l4AlmostEqual(l2b.SelfResolutionRate, 0) || !l4AlmostEqual(l2b.ConfusionMean, 90) ||
		l2b.Escalated != 1 || !l4AlmostEqual(l2b.DirectResolutionRate, 100) || !l4AlmostEqual(l2b.FinalResolutionRate, 100) {
		t.Fatalf("real store L2 bucket mismatch: %+v", l2b)
	}
	// L3: gh2r3(peak 30, direct) -> handlings 1, self 100%, confusion 30。
	l3b := fm.ByLayer["L3"]
	if l3b.Handlings != 1 || !l4AlmostEqual(l3b.SelfResolutionRate, 100) || !l4AlmostEqual(l3b.ConfusionMean, 30) {
		t.Fatalf("real store L3 bucket mismatch: %+v", l3b)
	}
	if len(fm.Daily) != 2 {
		t.Fatalf("expected 2 daily points from real store, got %+v", fm.Daily)
	}
	// Day1 承接含 L4(gh1:60 自解)、L2(gh2:90 移交) 与 L3(gh2r3:30 自解)：均值 60，自解决率 2/3。
	if fm.Daily[0].Date != "2026-12-10" || !l4AlmostEqual(fm.Daily[0].ConfusionMean, 60) || !l4AlmostEqual(fm.Daily[0].SelfResolutionRate, 200.0/3.0) {
		t.Fatalf("day1 aggregated from real store mismatch: %+v", fm.Daily[0])
	}
	if fm.Daily[1].Date != "2026-12-11" || fm.Daily[1].ConfusionMean != nil || fm.Daily[1].ConfusionValid != 0 || !l4AlmostEqual(fm.Daily[1].SelfResolutionRate, 0) {
		t.Fatalf("day2 missing-score point must keep confusion_mean null: %+v", fm.Daily[1])
	}
}
