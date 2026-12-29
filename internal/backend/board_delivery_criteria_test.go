package backend

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

func TestBoardDeliveryCriteriaIndependentReceipts(t *testing.T) {
	ctx := context.Background()
	required := []uiprotocol.BoardRequiredCheck{
		{ID: "android-device", Label: "Android 真机", Scope: "登记测试机安装、启动及玩法", VerifierRef: "test-lab"},
		{ID: "apple-device", Label: "Apple 真机", Scope: "登记测试机安装、启动及玩法", VerifierRef: "test-lab"},
		{ID: "harmony-build", Label: "鸿蒙构建", Scope: "登记工具链的包构建", VerifierRef: "test-lab"},
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	verifier := verification.EvidenceVerifier{
		Ref: "test-lab", ToolVersion: "fixture-1.0", PublicKey: base64.StdEncoding.EncodeToString(pub), ReceiptDir: t.TempDir(),
		Checks: make(map[string]string, len(required)),
	}
	for _, check := range required {
		verifier.Checks[check.ID] = check.Scope
	}
	verifier.Checks["optional-lint"] = "非必验的可选静态检查"
	fx := newBoardReviewFixture(t, func(cfg *Config) {
		cfg.Tasks.Workspaces[0].EvidenceVerifiers = []verification.EvidenceVerifier{verifier}
		cfg.Tasks.Workspaces[0].RequiredEvidenceByVerifier = map[string][]goalcheck.RequiredCheck{"v-delivery": domainRequiredChecks(required)}
	})
	options := callOK[uiprotocol.TasksOptionsOut](t, fx.cli, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{WorkspaceRef: "ws-target"})
	if len(options.Workspaces) != 1 || len(options.Workspaces[0].EvidenceVerifiers) != 1 ||
		options.Workspaces[0].EvidenceVerifiers[0].ToolVersion != verifier.ToolVersion ||
		!slices.Equal(options.Workspaces[0].RequiredEvidenceByVerifier["v-delivery"], required) {
		t.Fatalf("wrong independent verifier options: %+v", options.Workspaces)
	}
	publicOptions, err := json.Marshal(options)
	if err != nil || strings.Contains(string(publicOptions), verifier.ReceiptDir) || strings.Contains(string(publicOptions), verifier.PublicKey) {
		t.Fatal("independent verifier projection exposed private registration details")
	}
	st, prob := fx.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "分项独立验收"})
	if err != nil {
		t.Fatal(err)
	}
	create := uiprotocol.BoardApplyArgs{
		Action: uiprotocol.BoardActionCreateGoal, CommandID: "criterion-create", TopicID: topic.ID,
		Title: "三项交付", Objective: "核对各设备交付", Acceptance: []string{"原目标范围", "用户试用意见"},
		SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision, RequiredChecks: &required, ConfirmRequiredChecks: true,
	}
	created, err := fx.cli.BoardApply(ctx, create)
	if err != nil || created.Receipt == nil {
		t.Fatalf("create goal: %+v %v", created.Receipt, err)
	}
	goalID := created.Receipt.TargetID
	g, err := st.GetGoal(goalID)
	if err != nil {
		t.Fatal(err)
	}
	submitAndApproveDeliveryCodingGoal(t, fx, g, "p-agent-a", "criterion-candidate", taskruntime.StageSucceeded)
	read := func(t *testing.T, want ...string) uiprotocol.BoardGoal {
		t.Helper()
		out, err := fx.cli.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID, IncludeClosed: true})
		if err != nil || len(out.Goals) != 1 || len(out.Goals[0].Deliveries) != 1 {
			t.Fatalf("board review goal: %+v %v", out, err)
		}
		board := out.Goals[0]
		actual := board.Deliveries[0].Review
		if actual == nil {
			t.Fatal("missing delivery review")
		}
		got := mapSlice(actual.Criteria, func(c uiprotocol.BoardDeliveryCriterion) string { return c.Status })
		if !slices.Equal(got, want) {
			t.Fatalf("criteria: %v, want %v", got, want)
		}
		return board
	}
	initial := read(t, "missing", "missing", "missing")
	sign := func(binding verification.CriterionBinding, verdict runmodel.Verdict, expires time.Time, source ...string) []byte {
		t.Helper()
		observationID := binding.CriterionID
		if len(source) > 0 {
			observationID = source[0]
		}
		observation := sha256.Sum256([]byte(observationID))
		doc, err := verification.SignCriterionReceipt(verification.CriterionReceipt{
			Binding: binding, Verdict: verdict, ObservationRef: "controlled-lab-fixture",
			ObservationDigest: hex.EncodeToString(observation[:]), ObservedAt: time.Now().UTC(), ExpiresAt: expires,
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	write := func(board uiprotocol.BoardGoal, index int, verdict runmodel.Verdict) {
		t.Helper()
		binding := board.Deliveries[0].Review.Criteria[index].ReceiptBinding
		if binding == nil {
			t.Fatal("missing frozen criterion binding")
		}
		if err := verification.ImportCriterionReceipt(ctx, verifier, binding.ProjectRef,
			sign(verification.CriterionBinding(*binding), verdict, time.Now().Add(time.Hour)), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	write(initial, 0, runmodel.VerdictVerified)
	write(initial, 2, runmodel.VerdictRejected)
	partial := read(t, "passed", "missing", "failed")
	if partial.Deliveries[0].Review.CanAccept || !partial.Deliveries[0].Review.CanReturn {
		t.Fatal("partial platform evidence must allow return and block acceptance")
	}
	requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, boardReviewArgs(partial, "partial-accept"), uiprotocol.CodeEvidenceUnavailable)

	// An otherwise authentic receipt cannot be copied or edited to cover a different criterion or candidate.
	apple := verification.CriterionBinding(*partial.Deliveries[0].Review.Criteria[1].ReceiptBinding)
	appleName, err := verification.CriterionReceiptFilename(apple)
	if err != nil {
		t.Fatal(err)
	}
	receiptPath := filepath.Join(verifier.ReceiptDir, appleName)
	for _, tc := range []struct {
		name   string
		change func(*verification.CriterionBinding)
	}{
		{"criterion-id", func(b *verification.CriterionBinding) { b.CriterionID = required[0].ID }},
		{"project", func(b *verification.CriterionBinding) { b.ProjectRef = "ws-other" }},
		{"goal-spec-revision", func(b *verification.CriterionBinding) { b.SpecRevision++ }},
		{"delivery-version", func(b *verification.CriterionBinding) { b.DeliveryVersion++ }},
		{"scope", func(b *verification.CriterionBinding) { b.Scope = "" }},
		{"verifier-version", func(b *verification.CriterionBinding) { b.ToolVersion = "unregistered-2.0" }},
	} {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			changed := apple
			tc.change(&changed)
			if err := os.WriteFile(receiptPath, sign(changed, runmodel.VerdictVerified, time.Now().Add(time.Hour)), 0o600); err != nil {
				t.Fatal(err)
			}
			rejected := read(t, "passed", "missing", "failed")
			requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, boardReviewArgs(rejected, "wrong-"+tc.name), uiprotocol.CodeEvidenceUnavailable)
		})
	}
	expired := sign(apple, runmodel.VerdictVerified, time.Now().Add(-time.Second))
	tampered := []byte(strings.ReplaceAll(string(sign(apple, runmodel.VerdictRejected, time.Now().Add(time.Hour))), `"rejected"`, `"verified"`))

	if err := os.WriteFile(receiptPath, sign(apple, runmodel.VerdictVerified, time.Now().Add(time.Hour), required[0].ID), 0o600); err != nil {
		t.Fatal(err)
	}
	duplicate := read(t, "missing", "missing", "failed")
	requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, boardReviewArgs(duplicate, "duplicate-source"), uiprotocol.CodeEvidenceUnavailable)
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"expired", expired},
		{"tampered", tampered},
	} {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			if err := os.WriteFile(receiptPath, tc.raw, 0o600); err != nil {
				t.Fatal(err)
			}
			rejected := read(t, "passed", "missing", "failed")
			requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, boardReviewArgs(rejected, tc.name), uiprotocol.CodeEvidenceUnavailable)
		})
	}
	if err := os.Remove(receiptPath); err != nil {
		t.Fatal(err)
	}
	write(partial, 1, runmodel.VerdictVerified)
	write(partial, 2, runmodel.VerdictVerified)
	complete := read(t, "passed", "passed", "passed")
	if !complete.Deliveries[0].Review.CanAccept || complete.Status != string(goalbook.GoalActive) {
		t.Fatal("fully verified delivery must await an explicit user decision")
	}
	requireBoardReviewError(t, fx.cli, boardReviewArgs(partial, "old-summary"), uiprotocol.CodeRevisionMismatch)
	staleVersion := boardReviewArgs(complete, "old-delivery")
	staleVersion.DeliveryVersion++
	requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, staleVersion, uiprotocol.CodeRevisionMismatch)
	empty := []uiprotocol.BoardRequiredCheck{}
	edit := uiprotocol.BoardApplyArgs{
		Action: uiprotocol.BoardActionUpdateGoal, CommandID: "unconfirmed-scope", GoalID: goalID,
		ExpectedRevision: complete.Revision, RequiredChecks: &empty,
	}
	requireBoardReviewRejectedWithoutWrite(t, st, fx.cli, edit, uiprotocol.CodeInvalidArgument)
	config := fx.svc.cfg
	opts := *config.Tasks
	opts.Workspaces = slices.Clone(opts.Workspaces)
	opts.Workspaces[0].EvidenceVerifiers = nil
	config.Tasks = &opts
	unregistered, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer unregistered.Close()
	unregisteredServer := httptest.NewServer(unregistered.Handler(HandlerOptions{}))
	defer unregisteredServer.Close()
	unregisteredClient, err := uiclient.New(uiclient.Config{URL: unregisteredServer.URL, Token: fx.token, InstanceID: unregistered.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	unregisteredOut, err := unregisteredClient.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil || len(unregisteredOut.Goals) != 1 || unregisteredOut.Goals[0].Deliveries[0].Review.CanAccept {
		t.Fatalf("unregistered verifier must prevent acceptance: %+v %v", unregisteredOut, err)
	}
	requireBoardReviewRejectedWithoutWrite(t, st, unregisteredClient, boardReviewArgs(unregisteredOut.Goals[0], "unregistered-verifier"), uiprotocol.CodeEvidenceUnavailable)
	changedPolicy := *fx.svc.cfg.Tasks
	changedPolicy.Workspaces = slices.Clone(changedPolicy.Workspaces)
	changedPolicy.Workspaces[0].RequiredEvidenceByVerifier = map[string][]goalcheck.RequiredCheck{"v-delivery": domainRequiredChecks(required[:1])}
	changedConfig := fx.svc.cfg
	changedConfig.Tasks = &changedPolicy
	changedService, err := New(changedConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer changedService.Close()
	changedServer := httptest.NewServer(changedService.Handler(HandlerOptions{}))
	defer changedServer.Close()
	changedClient, err := uiclient.New(uiclient.Config{URL: changedServer.URL, Token: fx.token, InstanceID: changedService.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	requireBoardReviewRejectedWithoutWrite(t, st, changedClient, boardReviewArgs(complete, "changed-policy"), uiprotocol.CodeRegistrationChanged)
	reordered := slices.Clone(required)
	slices.Reverse(reordered)
	t.Run("keep-frozen-delivery-after-reordering", func(t *testing.T) {
		update, err := fx.cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			Action: uiprotocol.BoardActionUpdateGoal, CommandID: "reorder-criteria", GoalID: goalID,
			ExpectedRevision: complete.Revision, RequiredChecks: &reordered, ConfirmRequiredChecks: true,
		})
		if err != nil || update.Receipt == nil {
			t.Fatalf("reorder equivalent criteria: %+v %v", update.Receipt, err)
		}
		after := read(t, "passed", "passed", "passed")
		if after.SpecRevision != complete.SpecRevision || len(after.RequiredCheckHistory) != 0 || !after.Deliveries[0].Review.CanAccept {
			t.Fatalf("reordering revised the goal or invalidated receipts: %+v", after)
		}
		complete = after
	})
	expect := boardReviewArgs(complete, "accept-all-criteria")
	accepted, err := fx.cli.BoardApply(ctx, expect)
	if err != nil || accepted.Receipt == nil {
		t.Fatalf("accept: %+v %v", accepted.Receipt, err)
	}
	decided := read(t, "passed", "passed", "passed")
	if decided.Status != string(goalbook.GoalCompleted) {
		t.Fatal("expected completed goal")
	}
	for _, check := range decided.Deliveries[0].Review.Criteria {
		if check.Evidence == nil || check.Evidence.ToolVersion != verifier.ToolVersion ||
			check.Evidence.ObservedAt == nil || check.Evidence.ExpiresAt == nil ||
			check.Evidence.ReceiptRef == "" || !verification.IsSHA256Hex(check.Evidence.ObservationDigest) {
			t.Fatalf("decided criterion lacks audit data: %+v", check)
		}
	}
	restarted, err := New(fx.svc.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	restartedServer := httptest.NewServer(restarted.Handler(HandlerOptions{}))
	defer restartedServer.Close()
	restartedClient, err := uiclient.New(uiclient.Config{URL: restartedServer.URL, Token: fx.token, InstanceID: restarted.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	replay, err := restartedClient.BoardApply(ctx, expect)
	if err != nil || replay.Receipt == nil || !replay.Receipt.Replayed || replay.Receipt.Revision != decided.Revision {
		t.Fatalf("command replay: %+v %v", replay.Receipt, err)
	}

	create.CommandID = "criterion-create-return"
	created, err = fx.cli.BoardApply(ctx, create)
	if err != nil || created.Receipt == nil {
		t.Fatalf("create second project target: %+v %v", created.Receipt, err)
	}
	goalID = created.Receipt.TargetID
	g, err = st.GetGoal(goalID)
	if err != nil {
		t.Fatal(err)
	}
	submitAndApproveDeliveryCodingGoal(t, fx, g, "p-agent-a", "criterion-return-candidate", taskruntime.StageSucceeded)
	returning := read(t, "missing", "missing", "missing")
	write(returning, 0, runmodel.VerdictVerified)
	write(returning, 2, runmodel.VerdictRejected)
	returning = read(t, "passed", "missing", "failed")
	ret := boardReviewArgs(returning, "return-partial-criteria")
	ret.Action, ret.CheckedCriteria, ret.Reason = uiprotocol.BoardActionReturnDelivery, nil, "补齐缺失的设备验收证据"
	returned, err := restartedClient.BoardApply(ctx, ret)
	if err != nil || returned.Receipt == nil {
		t.Fatalf("return partial evidence: %+v %v", returned.Receipt, err)
	}
	returning = read(t, "passed", "missing", "failed")
	if returning.Status != string(goalbook.GoalActive) || returning.Deliveries[0].Review.Status != uiprotocol.BoardDeliveryReviewReturned {
		t.Fatal("return must preserve criterion outcomes and keep the goal active")
	}
	requireBoardReviewRejectedWithoutWrite(t, st, restartedClient, uiprotocol.BoardApplyArgs{
		Action: uiprotocol.BoardActionUpdateGoal, CommandID: "drop-without-scope", GoalID: goalID,
		ExpectedRevision: returning.Revision, RequiredChecks: &empty, ConfirmRequiredChecks: true,
	}, uiprotocol.CodeInvalidArgument)
	revised, err := restartedClient.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		Action: uiprotocol.BoardActionUpdateGoal, CommandID: "confirm-scope-update", GoalID: goalID,
		ExpectedRevision: returning.Revision, RequiredChecks: &empty, ConfirmRequiredChecks: true,
		Objective: "缩小为单端原型", Acceptance: []string{"按原型目标重新核对"},
	})
	if err != nil || revised.Receipt == nil {
		t.Fatalf("explicit scope update: %+v %v", revised.Receipt, err)
	}
	frozen := read(t, "passed", "missing", "failed")
	if len(frozen.RequiredCheckHistory) != 1 || len(frozen.RequiredChecks) != 0 ||
		!slices.Equal(frozen.RequiredCheckHistory[0].Checks, required) ||
		frozen.RequiredCheckHistory[0].Objective != returning.Objective ||
		!slices.Equal(frozen.RequiredCheckHistory[0].Acceptance, returning.Acceptance) ||
		frozen.RequiredCheckHistory[0].SpecRevision != returning.SpecRevision || frozen.SpecRevision != returning.SpecRevision+1 {
		t.Fatal("scope update must preserve the original requirements and revise the target")
	}
	_, err = restartedClient.GoalsStart(ctx, uiprotocol.GoalsStartArgs{
		CommandID: "relaunch-with-dropped-required-checks", GoalID: frozen.ID, ExpectedGoalRevision: frozen.Revision, Confirmed: true,
		Draft:        uiprotocol.GoalStartDraft{Title: frozen.Title, Objective: frozen.Objective, Acceptance: frozen.Acceptance},
		WorkspaceRef: "ws-target", VerifierRef: "v-delivery", ProfileRef: "p-agent-a",
		SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision,
	})
	requireDeliveryClientErr(t, err, statusFor(uiprotocol.CodeInvalidArgument), uiprotocol.CodeInvalidArgument)
}

func TestRequiredEvidencePolicyRejectsOmissionBeforeManagedStart(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	checks := []uiprotocol.BoardRequiredCheck{
		{ID: "first-platform", Label: "第一交付范围", Scope: "第一范围独立验证", VerifierRef: "test-lab"},
		{ID: "second-platform", Label: "第二交付范围", Scope: "第二范围独立验证", VerifierRef: "test-lab"},
	}
	changedLabel := slices.Clone(checks)
	changedLabel[0].Label += "（改写）"
	changedScope := slices.Clone(checks)
	changedScope[0].Scope += "（改写）"
	changedID := slices.Clone(checks)
	changedID[0].ID += "-other"
	for _, tc := range []struct {
		name     string
		policy   []uiprotocol.BoardRequiredCheck
		supplied []uiprotocol.BoardRequiredCheck
		code     string
	}{
		{"omitted", checks, nil, uiprotocol.CodeInvalidArgument},
		{"partial", checks, checks[:1], uiprotocol.CodeInvalidArgument},
		{"changed-label", checks, changedLabel, uiprotocol.CodeInvalidArgument},
		{"changed-scope", checks, changedScope, uiprotocol.CodeInvalidArgument},
		{"changed-id", checks, changedID, uiprotocol.CodeInvalidArgument},
		{"unconfigured-scope", nil, checks, uiprotocol.CodeRegistrationChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fx := newBoardReviewFixture(t, func(cfg *Config) {
				ws := &cfg.Tasks.Workspaces[0]
				ws.EvidenceVerifiers = []verification.EvidenceVerifier{{
					Ref: "test-lab", ToolVersion: "fixture-1.0", PublicKey: base64.StdEncoding.EncodeToString(pub), ReceiptDir: t.TempDir(),
					Checks: map[string]string{checks[0].ID: checks[0].Scope, checks[1].ID: checks[1].Scope},
				}}
				if len(tc.policy) > 0 {
					ws.RequiredEvidenceByVerifier = map[string][]goalcheck.RequiredCheck{"v-delivery": domainRequiredChecks(tc.policy)}
				}
			})
			st, prob := fx.svc.openBoardStore()
			if prob != nil {
				t.Fatal(prob)
			}
			draft := uiprotocol.GoalStartDraft{
				Title: "多项独立交付验收", Objective: "完成第一及第二交付范围",
				Acceptance: []string{"第一范围独立核验", "第二范围独立核验"}, RequiredChecks: tc.supplied,
			}
			_, err := fx.cli.GoalsStart(ctx, uiprotocol.GoalsStartArgs{
				CommandID: "confirm-missing-criteria", TopicTitle: "多项要求", Confirmed: true, Draft: draft,
				WorkspaceRef: "ws-target", VerifierRef: "v-delivery", ProfileRef: "p-agent-a",
				SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision,
			})
			requireDeliveryClientErr(t, err, statusFor(tc.code), tc.code)
			goals, err := st.ListGoals(goalbook.GoalFilter{})
			if err != nil || len(goals) != 0 {
				t.Fatalf("rejected goals.start changed the goal store: %d %v", len(goals), err)
			}
			topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "已有目标"})
			if err != nil {
				t.Fatal(err)
			}
			goal, _, err := st.CreateGoal(goalbook.CreateGoalInput{
				TopicID: topic.ID, Title: draft.Title, Objective: draft.Objective,
				Acceptance: draft.Acceptance, RequiredChecks: domainRequiredChecks(draft.RequiredChecks),
				Suite: &goalbook.SuiteBinding{SuiteID: codingSuiteID, SuiteRevision: codingSuiteRevision},
			})
			if err != nil {
				t.Fatal(err)
			}
			var task uiprotocol.TaskDetailOut
			err = fx.cli.Call(ctx, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
				ExpectedBackendInstanceID: fx.svc.InstanceID(), CommandID: "bypass-criteria-start",
				WorkspaceRef: "ws-target", VerifierRef: "v-delivery", ProfileRef: "p-agent-a",
				Goal: goal.Objective, GoalMode: uiprotocol.TaskGoalHost, BoardGoalID: goal.ID, BoardGoalRevision: goal.Revision,
			}, &task)
			requireDeliveryClientErr(t, err, statusFor(tc.code), tc.code)
			unchanged, err := st.GetGoal(goal.ID)
			if err != nil || unchanged.Revision != goal.Revision || len(unchanged.Runs) != 0 || len(unchanged.Deliveries) != 0 {
				t.Fatalf("direct submission created work despite missing criteria: %+v %v", unchanged, err)
			}
		})
	}
}
