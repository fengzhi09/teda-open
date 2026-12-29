package backend

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"teda/internal/runmodel"
	"teda/internal/uiprotocol"
)

func TestGovernanceOptimizationUsesScopedLifecycleReceipt(t *testing.T) {
	env := newCodingTaskEnv(t, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		dispatch := runmodel.DispatchFor(spec.Task, spec.Run, "execute")
		if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventRunStarted,
			Dispatch: &runmodel.DispatchReceipt{ID: dispatch, Status: runmodel.DispatchAccepted}}); err != nil {
			return err
		}
		if err := writeBuggyMain(ctx, spec, obs); err != nil {
			return err
		}
		return obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventRunEnded, Text: "PRIVATE-NATIVE-DISPATCH",
			Dispatch: &runmodel.DispatchReceipt{ID: dispatch, Status: runmodel.DispatchUnknown}})
	})
	b := env.start(t, env.rtDir)
	_, goal := createCodingBoardGoal(t, b.svc, "governance-lifecycle", "修复库存检查")
	taskID := submitBoundCoding(t, b.cli, b.svc, goal, "governance-lifecycle-run")
	approveCodingPermission(t, b.cli, b.svc, taskID, "governance-lifecycle-allow", waitOpenCodingPermission(t, b.svc, taskID))
	waitCodingTaskListTerminal(t, b.cli, taskID)
	getBoardOut(t, b.cli)
	list, selectPoint, _ := openOptimizationComparisonWeb(t, b, env)
	selection := selectPoint(goal.ID, "tool_dispatch_unconfirmed")
	if selection.Opportunity.Layer != "L1" || selection.Opportunity.TaskID != taskID {
		t.Fatalf("wrong native lifecycle evidence returned to goal: %+v", selection)
	}
	if out := list(goal.ID, http.StatusOK); len(out.Comparisons) != 1 || out.Comparisons[0].SelectionID != selection.ID {
		t.Fatalf("source lifecycle authorization was lost on lookup: %+v", out)
	}
	assertOptimizationReportChanges(t, optimizationFixtureReport(t, b, env, taskID), nil, func() {
		out := list(goal.ID, http.StatusOK)
		if len(out.Opportunities) != 1 || out.Opportunities[0].Kind != "tool_dispatch_unconfirmed" ||
			len(out.Comparisons) != 1 || out.Comparisons[0].Source.VerificationStatus != "unknown" {
			t.Fatalf("missing verifier report suppressed the independent L1 evidence: %+v", out)
		}
	}, func() {})
	setCodingAccess(t, b.svc, false)
	list(goal.ID, http.StatusForbidden)
}

func openOptimizationComparisonWeb(t *testing.T, b *codingTaskBackend, env *codingTaskEnv) (func(string, int) uiprotocol.GovernanceOpportunitiesOut, func(string, string) uiprotocol.OptimizationSelection, func(string, uint64, uiprotocol.OptimizationOpportunity, int) uiprotocol.OptimizationSelection) {
	t.Helper()
	web, cookie, session := openOptimizationWebSession(t, b, env)
	list := func(goalID string, wantStatus int) uiprotocol.GovernanceOpportunitiesOut {
		t.Helper()
		resp, raw := web.callWebAPI(cookie, session.CSRF, uiprotocol.FuncGovernanceOpportunities, map[string]any{
			"expected_backend_instance_id": b.svc.InstanceID(), "workspace_id": b.svc.boardWorkspaceID(), "goal_id": goalID,
		}, nil)
		if resp.StatusCode != wantStatus {
			t.Fatalf("compare: %d %s", resp.StatusCode, raw)
		}
		var out uiprotocol.GovernanceOpportunitiesOut
		if wantStatus == http.StatusOK && (uiprotocol.DecodeStrict(raw, &out) != nil || (strings.Contains(string(raw), env.wsDir) || strings.Contains(string(raw), "PRIVATE-NATIVE-DISPATCH"))) {
			t.Fatalf("private comparison fields in web response: %s", raw)
		}
		return out
	}
	requestSelection := func(goalID string, revision uint64, point uiprotocol.OptimizationOpportunity, wantStatus int) uiprotocol.OptimizationSelection {
		t.Helper()
		resp, raw := web.callWebAPI(cookie, session.CSRF, uiprotocol.FuncGovernanceSelect, map[string]any{
			"expected_backend_instance_id": b.svc.InstanceID(), "workspace_id": b.svc.boardWorkspaceID(), "goal_id": goalID,
			"command_id": "pick-first-independent-rejection", "expected_goal_revision": revision,
			"opportunity_id": point.ID, "evidence_digest": point.EvidenceDigest, "approved": true,
		}, nil)
		var selection uiprotocol.GovernanceSelectOut
		if resp.StatusCode != wantStatus || (wantStatus == http.StatusOK && uiprotocol.DecodeStrict(raw, &selection) != nil) {
			t.Fatalf("select: %d %s", resp.StatusCode, raw)
		}
		return selection.Selection
	}
	selectPoint := func(goalID, kind string) uiprotocol.OptimizationSelection {
		t.Helper()
		out := list(goalID, http.StatusOK)
		i := slices.IndexFunc(out.Opportunities, func(point uiprotocol.OptimizationOpportunity) bool { return point.Kind == kind })
		if i < 0 || len(out.Comparisons) != 0 {
			t.Fatalf("expected the original evidence for %s: %+v", kind, out)
		}
		point := out.Opportunities[i]
		return requestSelection(goalID, out.GoalRevision, point, http.StatusOK)
	}
	return list, selectPoint, requestSelection
}

func optimizationFixtureReport(t *testing.T, b *codingTaskBackend, env *codingTaskEnv, taskID string) string {
	t.Helper()
	view, err := b.rt.Get(t.Context(), taskID)
	if err != nil || view.Candidate == nil || view.Verification == nil || view.Verification.ReportDigest == "" {
		t.Fatalf("missing frozen candidate or sealed report: %v", err)
	}
	return filepath.Join(filepath.Dir(env.wsDir), "verify-store", "tasks", taskID, "artifacts", "report-"+string(view.Candidate.ID)+".json")
}

func assertOptimizationReportChanges(t *testing.T, path string, substituted []byte, assertUnavailable, assertRestored func()) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	restore := func() {
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	defer restore()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	assertUnavailable()
	changed := bytes.Replace(raw, []byte(`"reason":"`), []byte(`"reason":"changed-`), 1)
	if bytes.Equal(raw, changed) {
		t.Fatal("fixture report reason was not found")
	}
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	assertUnavailable()
	if substituted != nil {
		if err := os.WriteFile(path, substituted, 0o600); err != nil {
			t.Fatal(err)
		}
		assertUnavailable()
	}
	restore()
	assertRestored()
}

func openOptimizationWebSession(t *testing.T, b *codingTaskBackend, env *codingTaskEnv) (*webTestServer, *http.Cookie, WebSessionOut) {
	t.Helper()
	httpServer := httptest.NewUnstartedServer(nil)
	addr := httpServer.Listener.Addr().String()
	httpServer.Config.Handler = b.svc.Handler(HandlerOptions{Address: addr})
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	web := &webTestServer{t: t, svc: b.svc, addr: addr, origin: httpServer.URL, client: httpServer.Client()}
	resp, raw := web.do(http.MethodPost, "/web/open", "{}", http.Header{
		"Content-Type": {"application/json"}, "Authorization": {"Bearer " + env.cfg.Token},
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open: %d %s", resp.StatusCode, raw)
	}
	cookie, session, _, _ := web.session(nil)
	return web, cookie, session
}
