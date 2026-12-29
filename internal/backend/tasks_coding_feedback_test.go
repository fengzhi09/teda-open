package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/decision"
	"teda/internal/feedback"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

type codingFeedbackTestLog struct {
	slog.Handler
	answered chan struct{}
	denied   chan struct{}
}

func (l codingFeedbackTestLog) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "编程规划收到咨询答复，缺少采用证据" {
		select {
		case l.answered <- struct{}{}:
		default:
		}
	}
	if r.Message == "编程反馈采集当前无授权" {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "phase" && a.Value.String() == "record" {
				select {
				case l.denied <- struct{}{}:
				default:
				}
			}
			return true
		})
	}
	return l.Handler.Handle(ctx, r)
}

func TestCodingFeedbackOfficialFlow(t *testing.T) {
	testCodingFeedbackOfficialFlow(t, "", "", "unscored-v1", false)
}

func TestCodingFeedbackAuthorizedLocalScore(t *testing.T) {
	testCodingFeedbackOfficialFlow(t, testValenProvider, testValenModel, "valen-confusion-v1", false)
}

func TestCodingFeedbackLiveValen(t *testing.T) {
	if os.Getenv("TEDA_LIVE_VALEN") != "1" {
		t.Skip("需要显式启用本机 Valen")
	}
	testCodingFeedbackOfficialFlow(t, testValenProvider, testValenModel, "valen-confusion-v1", true)
}

func testCodingFeedbackOfficialFlow(t *testing.T, modelProvider, modelID, scorerVersion string, liveScore bool) {
	t.Helper()
	withScore := modelProvider != ""

	var correct atomic.Bool
	env := newCodingTaskEnv(t, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		if correct.Load() {
			return writeFixedMain(ctx, spec, obs)
		}
		return writeBuggyMain(ctx, spec, obs)
	})
	answered := make(chan struct{}, 1)
	denied := make(chan struct{}, 1)
	env.cfg.Logger = slog.New(codingFeedbackTestLog{Handler: slog.NewTextHandler(io.Discard, nil), answered: answered, denied: denied})
	scoreGate := make(chan struct{})
	scoreStarted := make(chan struct{}, 1)
	var blockUntilRevoked atomic.Bool
	revokedScoreStarted, revokedScoreGate := make(chan struct{}, 1), make(chan struct{})
	scorer := &stubDecisionEngine{proposeFn: func(ctx context.Context, in decision.Input) (decision.Result, error) {
		if blockUntilRevoked.Load() {
			select {
			case revokedScoreStarted <- struct{}{}:
			default:
			}
			select {
			case <-revokedScoreGate:
			case <-ctx.Done():
				return decision.Result{}, ctx.Err()
			}
		}
		distribution := map[string]float64{"0": 0, "1": 1, "2": 0, "3": 0, "4": 0}
		provider := modelProvider
		switch {
		case strings.Contains(in.State, "review.goal_and_scope@1"):
			// This response must stay unscored despite a plausible positive value.
			distribution["unexpected"] = 1
		case strings.Contains(in.State, "review.project_standards@1"):
			distribution["1"], distribution["4"] = 0, 1
		case strings.Contains(in.State, "l2.plan_slice@1"):
			select {
			case scoreStarted <- struct{}{}:
			default:
			}
			select {
			case <-scoreGate:
			case <-ctx.Done():
				return decision.Result{}, ctx.Err()
			}
		default:
			provider = "untrusted"
		}
		return decision.Result{Provider: provider, Model: modelID, Answers: map[string]decision.Answer{
			"confusion": {Distribution: distribution},
		}}, nil
	}}
	start := func() *codingTaskBackend {
		b := env.start(t, env.rtDir)
		if !liveScore {
			b.svc.decisionTestCaller = scorer
		}
		return b
	}
	b := start()
	private := t.TempDir()
	if err := os.Chmod(private, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(private, "grants.json")
	t.Setenv(feedback.HostConfigEnv, path)
	ctx := t.Context()
	host := feedback.HostIdentity{WorkspaceID: b.svc.boardWorkspaceID(), ProjectID: "ws-main", ProjectRoot: env.wsDir}
	host.ReadRoots = []string{env.cfg.Tasks.Verifiers[0].Profile.ReadRoot}
	label := feedback.HostLabels{BSPID: "software-frontend", BSPRevision: "2026.1", Industry: "software", Profession: "frontend"}
	reg := map[string]any{
		"id": "coding", "workspace_id": host.WorkspaceID, "project_id": host.ProjectID, "project_root": host.ProjectRoot,
		"read_roots": host.ReadRoots, "permission_scope": "coding-test", "scorer_version": scorerVersion,
		"collect": true, "read": true, "labels": []feedback.HostLabels{label},
	}
	save := func() {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"registrations": []any{reg}})
		if err != nil {
			t.Fatal(err)
		}
		tmp := path + ".next"
		if err := os.WriteFile(tmp, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	save()
	read := func() []feedback.Receipt {
		t.Helper()
		rows, err := feedback.PageHost(ctx, host, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	_, g := createCodingBoardGoal(t, b.svc, "反馈校验", "修复边界校验")
	args := uiprotocol.TasksSubmitArgs{
		CommandID: "feedback-start", Goal: g.Objective, GoalMode: uiprotocol.TaskGoalHost, ProfileRef: "p-coding",
		WorkspaceRef: "ws-main", VerifierRef: "v-coding", BoardGoalID: g.ID, BoardGoalRevision: g.Revision,
		ExpectedBackendInstanceID: b.svc.instanceID,
	}
	started := callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksSubmit, args)
	initial := waitCodingTaskState(t, b.cli, started.TaskID, func(d uiprotocol.TaskDetailOut) bool { return len(d.Pending) == 1 })
	replay := callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksSubmit, args)
	if replay.TaskID != started.TaskID {
		t.Fatalf("重试提交改变任务身份 %+v", replay)
	}
	atApproval := read()
	if len(atApproval) < 4 || atApproval[0].Fact.Handling == nil || atApproval[1].Fact.Handling == nil ||
		atApproval[2].Fact.Delegation == nil || atApproval[3].Fact.Decision == nil || atApproval[3].Fact.Decision.Score != nil {
		t.Fatalf("生成并校验计划后仅应存在承接、下派和未得分决策 %+v", atApproval)
	}
	l3, l2 := atApproval[0].Fact.Handling, atApproval[1].Fact.Handling
	for _, h := range []*feedback.Handling{l3, l2} {
		if h.TaskID != started.TaskID || h.ID != taskruntime.CodingFeedbackHandlingID(h.Layer, h.TaskID, h.GoalRevision) ||
			h.BSPID != label.BSPID || h.BSPRevision != label.BSPRevision || h.Industry != label.Industry || h.Profession != label.Profession {
			t.Fatalf("承接与实际登记不一致 %+v", h)
		}
	}

	approve := func(d uiprotocol.TaskDetailOut, command string) {
		t.Helper()
		p := d.Pending[0]
		_ = callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
			CommandID: command, TaskID: d.TaskID, Run: p.Run, GrantEpoch: p.GrantEpoch,
			PermissionRef: p.PermissionRef, OptionID: uiprotocol.TaskPermissionAllowOnce,
			ExpectedRevision: d.Revision, ExpectedBackendInstanceID: b.svc.instanceID,
		})
	}
	if withScore && !liveScore {
		select {
		case <-scoreStarted:
		case <-time.After(time.Second):
			t.Fatal("规划评分未在审批之前启动")
		}
	}
	approve(initial, "feedback-approve-1")
	failed := waitCodingTaskState(t, b.cli, started.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Failure != nil })
	failureFacts := read()
	if withScore {
		if !liveScore {
			close(scoreGate) // 业务已经到达终态，旁路评分可继续完成。
		}
		want := map[string]float64{"plan": 25, "standards": 100}
		timeout := 4 * time.Second
		if liveScore {
			want["spec"] = 0
			timeout = 75 * time.Second
		}
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			failureFacts = read()
			pending := len(want)
			for _, r := range failureFacts {
				d := r.Fact.Decision
				if d == nil || d.Score == nil {
					continue
				}
				score, ok := want[d.PointID]
				if !ok || (!liveScore && *d.Score != score) || *d.Score < 0 || *d.Score > 100 {
					t.Fatalf("评分缺少有效模型证据 %+v 数值 %v", d, *d.Score)
				}
				pending--
			}
			if pending == 0 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		for _, r := range failureFacts {
			if d := r.Fact.Decision; d != nil && d.Score != nil {
				t.Logf("决策点 %s 的首个有效困惑度 %.3f", d.PointID, *d.Score)
				delete(want, d.PointID)
			}
		}
		if len(want) != 0 {
			t.Fatalf("缺少本机模型评分回执 %v", want)
		}
	}

	if slices.ContainsFunc(failureFacts, func(r feedback.Receipt) bool {
		return r.Fact.Disposition != nil
	}) {
		t.Fatalf("批准和失败验收均不能结案 %+v", failureFacts)
	}

	other := host
	other.ProjectID = "ws-other"
	if _, err := feedback.LookupHost(ctx, other); !errors.Is(err, feedback.ErrDenied) {
		t.Fatalf("其他工程不应取得授权 %v", err)
	}
	b.stop()
	b = start()
	failed = callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: started.TaskID})
	correct.Store(true)
	_ = callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksRetry, uiprotocol.TasksRetryArgs{
		CommandID: "feedback-retry", TaskID: started.TaskID, ExpectedRevision: failed.Revision, ExpectedBackendInstanceID: b.svc.instanceID,
	})
	retried := waitCodingTaskState(t, b.cli, started.TaskID, func(d uiprotocol.TaskDetailOut) bool { return len(d.Pending) == 1 })
	if got := read(); len(got) != len(failureFacts) || !got[0].Fact.At.Equal(atApproval[0].Fact.At) {
		t.Fatalf("重启和重试必须保留首次承接 %+v", got)
	}
	approve(retried, "feedback-approve-2")
	_ = waitCodingTaskState(t, b.cli, started.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageSucceeded) })
	final := read()
	for deadline := time.Now().Add(time.Second); len(final) < len(failureFacts)+2 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		final = read()
	}
	for _, id := range []string{l2.ID, l3.ID} {
		if !slices.ContainsFunc(final, func(r feedback.Receipt) bool {
			return r.Fact.Disposition != nil && r.Fact.Disposition.HandlingID == id && r.Fact.Disposition.Outcome == "direct"
		}) || len(final) != len(failureFacts)+2 {
			t.Fatalf("通过独立验收后应各增加一条领域和规划解决回执 %+v", final)
		}
	}
	window := callOK[uiprotocol.ObservationListOut](t, b.cli, uiprotocol.FuncObservationList, uiprotocol.ObservationListArgs{
		ExpectedBackendInstanceID: b.svc.instanceID,
		WorkspaceID:               host.WorkspaceID, WorkspaceRef: host.ProjectID, ProjectBinding: projectBinding(host.ProjectRoot),
		Source: uiprotocol.ObservationFeedback, Limit: 100,
	})
	data, err := json.Marshal(window)
	if err != nil || len(window.Events) == 0 || window.SourceBinding == "" {
		t.Fatalf("反馈读取缺少回执或绑定：%v", err)
	}
	for _, root := range append([]string{host.ProjectRoot, private}, host.ReadRoots...) {
		if root != "" && strings.Contains(string(data), root) {
			t.Fatal("反馈读取返回了宿主路径")
		}
	}
	export := os.Getenv("TEDA_TEST_CODING_FEEDBACK_EXPORT")
	if export == "" {
		parent := t.TempDir()
		if err := os.Chmod(parent, 0700); err != nil {
			t.Fatal(err)
		}
		export = filepath.Join(parent, "csv")
	}
	if n, err := feedback.ExportHost(ctx, "coding", export, feedback.ExportOptions{Batch: "coding-fixture", Location: time.UTC}); err != nil || n != 0 {
		t.Fatalf("导出失败 %v，未投影委托数 %d", err, n)
	}

	if !withScore {
		_, consultedGoal := createCodingBoardGoal(t, b.svc, "咨询答复证据", "修复边界校验")
		args.CommandID, args.BoardGoalID, args.BoardGoalRevision = "feedback-consulted", consultedGoal.ID, consultedGoal.Revision
		args.ExpectedBackendInstanceID = b.svc.instanceID
		consulted := callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksSubmit, args)
		consultedPending := waitCodingTaskState(t, b.cli, consulted.TaskID, func(d uiprotocol.TaskDetailOut) bool { return len(d.Pending) == 1 })
		var planner, domain string
		for _, r := range read() {
			if h := r.Fact.Handling; h != nil && h.TaskID == consulted.TaskID {
				switch h.Layer {
				case "L2":
					planner = h.ID
				case "L3":
					domain = h.ID
				}
			}
		}
		// A gateway receipt proves only that an answer was returned.
		entry := feedback.Ask{HandlingID: planner, Tool: "ask_l3", TargetRef: "coding-domain", CommandID: "plan-consult", Phase: "entry"}
		answer := entry
		answer.Phase = "answered"
		if err := feedback.RecordHost(ctx, host,
			feedback.Fact{EventID: "fixture-entry", EvidenceID: "fixture-entry", At: time.Now(), Ask: &entry},
			feedback.Fact{EventID: "fixture-answer", EvidenceID: "fixture-answer", At: time.Now(), Ask: &answer},
		); err != nil {
			t.Fatal(err)
		}
		approve(consultedPending, "feedback-approve-consulted")
		_ = waitCodingTaskState(t, b.cli, consulted.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageSucceeded) })
		select {
		case <-answered:
		case <-time.After(2 * time.Second):
			t.Fatal("旁路未核对咨询答复")
		}
		gotDomain := false
		for _, r := range read() {
			if d := r.Fact.Disposition; d != nil {
				if d.HandlingID == planner {
					t.Fatalf("咨询答复缺少采纳证据，不应宣告规划自解决或咨询后解决 %+v", d)
				}
				gotDomain = gotDomain || d.HandlingID == domain
			}
		}
		if !gotDomain {
			t.Fatal("已核实的 L3 验收仍应解决")
		}
	}

	b.stop()
	b = start()
	blockUntilRevoked.Store(true)
	_, revokedGoal := createCodingBoardGoal(t, b.svc, "撤销反馈授权", "修复边界校验")
	args.CommandID, args.BoardGoalID, args.BoardGoalRevision = "feedback-revoked", revokedGoal.ID, revokedGoal.Revision
	args.ExpectedBackendInstanceID = b.svc.instanceID
	revoked := callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksSubmit, args)
	revokedPending := waitCodingTaskState(t, b.cli, revoked.TaskID, func(d uiprotocol.TaskDetailOut) bool { return len(d.Pending) == 1 })
	if withScore && !liveScore {
		select {
		case <-revokedScoreStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("撤权测试的评分未启动")
		}
	}
	var beforeRevoke []feedback.Receipt
	if !liveScore {
		beforeRevoke = read()
	}
	reg["collect"] = false
	save()
	if grant, err := feedback.LookupHost(ctx, host); err != nil || grant.Collect || !grant.Read {
		t.Fatalf("应确认采集已撤权且仍可读取，授权 %+v，错误 %v", grant, err)
	}
	if liveScore {
		beforeRevoke = read()
	}
	if withScore && !liveScore {
		close(revokedScoreGate)
		select {
		case <-denied:
		case <-time.After(2 * time.Second):
			t.Fatal("迟到的评分没有被明确拒绝")
		}
	}
	approve(revokedPending, "feedback-approve-revoked")
	_ = waitCodingTaskState(t, b.cli, revoked.TaskID, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(taskruntime.StageSucceeded) })
	if calls, _, _, _, _ := scorer.stats(); !withScore && calls != 0 {
		t.Fatalf("未启用评分的授权调用了模型 %d 次", calls)
	}
	if got := read(); len(got) != len(beforeRevoke) {
		t.Fatalf("撤销采集后任务仍完成，且没有新增回执 %+v", got)
	}
}

func TestCodingFeedbackRejectsAmbiguousProjectAlias(t *testing.T) {
	env := newCodingTaskEnv(t, writeFixedMain)
	env.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding"}
	env.cfg.Tasks.Workspaces = append(env.cfg.Tasks.Workspaces, TaskWorkspace{
		Ref: "ws-alias", Root: env.wsDir, VerifierRefs: []string{"v-coding"},
	})
	b := env.start(t, env.rtDir)
	spec := runmodel.RunSpec{Spec: runmodel.TaskSpec{
		Runtime:      env.cfg.Tasks.Profiles[0].Runtime,
		Verification: env.cfg.Tasks.Verifiers[0].Profile,
		CodingSOP:    &runmodel.CodingSOPSpec{ReleaseRef: codingReleaseRef},
	}}
	_, _, _, ok := b.svc.resolveCodingFeedbackHost(t.Context(), spec, env.wsDir, nil)
	if ok {
		t.Fatal("同一路径存在多个工程登记时不能任择其一归属编程反馈")
	}
}
