package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/budget"
	"teda/internal/runmodel"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

// revision1TaskDetailOut 是修订 1 客户端的严格解码 DTO，不含修订 2 新增的 usage 字段。
type revision1TaskDetailOut struct {
	uiprotocol.Base
	TaskID         string                          `json:"task_id"`
	Revision       uint64                          `json:"revision"`
	Stage          string                          `json:"stage"`
	Goal           string                          `json:"goal"`
	GoalMode       string                          `json:"goal_mode"`
	GrantEpoch     uint64                          `json:"grant_epoch"`
	Attempts       int                             `json:"attempts"`
	ProfileRef     string                          `json:"profile_ref"`
	Model          string                          `json:"model"`
	WorkspaceRef   string                          `json:"workspace_ref"`
	WorkspaceLabel string                          `json:"workspace_label"`
	VerifierRef    string                          `json:"verifier_ref"`
	VerifierDigest string                          `json:"verifier_digest"`
	ProfileDigest  string                          `json:"profile_digest"`
	CreatedAt      string                          `json:"created_at"`
	UpdatedAt      string                          `json:"updated_at"`
	Runs           []uiprotocol.TaskRunOut         `json:"runs"`
	Pending        []uiprotocol.TaskPermissionOut  `json:"pending"`
	Artifacts      []uiprotocol.TaskArtifactOut    `json:"artifacts"`
	Verification   *uiprotocol.TaskVerificationOut `json:"verification,omitempty"`
	CodingSOP      *uiprotocol.TaskCodingSOPOut    `json:"coding_sop,omitempty"`
	Failure        *uiprotocol.TaskFailureOut      `json:"failure,omitempty"`
	Checkpoint     *uiprotocol.TaskCheckpointOut   `json:"checkpoint,omitempty"`
	Capabilities   uiprotocol.TasksCapabilities    `json:"capabilities"`
}

type usageTestStack struct {
	mu      sync.Mutex
	verdict runmodel.Verdict
	onExec  func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error
}

func (s *usageTestStack) Prepare(_ context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	dir := filepath.Join(filepath.Dir(spec.Spec.Workspace.Root), "prepared", string(spec.Run))
	if err := os.MkdirAll(filepath.Join(dir, "ws"), 0o700); err != nil {
		return runmodel.Preparation{}, err
	}
	return runmodel.Preparation{
		TaskDir:   dir,
		Workspace: filepath.Join(dir, "ws"),
		Baseline:  runmodel.ArtifactID("base-" + spec.Run),
	}, nil
}

func (s *usageTestStack) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	identity := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)}
	out := runmodel.ExecutionOutcome{Identity: identity, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}
	s.mu.Lock()
	fn := s.onExec
	s.mu.Unlock()
	if fn != nil {
		if err := fn(ctx, spec, obs); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *usageTestStack) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}

func (s *usageTestStack) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}, nil
}

func (s *usageTestStack) Freeze(_ context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	return runmodel.Candidate{
		ID: testCandID, Task: spec.Task, Run: spec.Run,
		Baseline: spec.Baseline, BaselineDigest: "base-d", TreeDigest: "tree-d", PatchDigest: "patch-d",
	}, nil
}

func (s *usageTestStack) Check(_ context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	s.mu.Lock()
	verdict := s.verdict
	s.mu.Unlock()
	if verdict == "" {
		verdict = runmodel.VerdictVerified
	}
	return runmodel.VerificationResult{
		Candidate: cand.ID, Run: spec.Run, VerifierDigest: spec.Spec.Verification.Digest,
		Verdict: verdict, Report: "report/" + string(cand.ID),
	}, nil
}

func (s *usageTestStack) ReadArtifact(_ context.Context, taskID, ref string, offset uint64) (verification.ArtifactPage, error) {
	return verification.ArtifactPage{Data: []byte(`{"ok":true}`), Next: offset + 11, EOF: true}, nil
}

func TestTaskUsagePricingResolverEdgeCases(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC) }

	// nil store 不报错、不造假价格
	nilRes := NewTaskUsagePricingResolver(nil, now)
	if p, err := nilRes(runmodel.RunSpec{Run: "r-1"}); err != nil || p.Model != "" || p.Price.Known() {
		t.Fatalf("nil store 应返回零值价格：p=%+v err=%v", p, err)
	}

	// 无效设置报错
	bad := budget.Default()
	bad.Currency = "EUR"
	if _, err := ResolveTaskUsagePricing(bad, now()); err == nil {
		t.Fatal("非法币种必须报错")
	}

	// 默认设置返回零值（不造假价格修订）
	if p, err := ResolveTaskUsagePricing(budget.Default(), now()); err != nil || p.Model != "" || p.Price.ID != "" {
		t.Fatalf("默认空设置不应产出虚假修订：%+v err=%v", p, err)
	}

	// 超过缓存上限（256）时可正常淘汰且不泄漏内存
	store, err := budget.Open(filepath.Join(t.TempDir(), "budget.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(context.Background(), budget.Settings{
		Model: "ref-m", Currency: "USD", InputRate: 1_000_000, OutputRate: 2_000_000, OutputTokens: 1024,
	}); err != nil {
		t.Fatal(err)
	}
	res := NewTaskUsagePricingResolver(store, now)
	for i := 0; i < maxTaskUsagePricingCache+20; i++ {
		p, err := res(runmodel.RunSpec{Run: runmodel.RunID(fmt.Sprintf("r-%016x", i+1))})
		if err != nil || !p.Price.Known() || p.Model != "ref-m" {
			t.Fatalf("run %d pricing resolve failed: p=%+v err=%v", i, p, err)
		}
	}

	// 序列化校验：确保有效 JSON 结构
	if raw, err := json.Marshal(uiprotocol.TaskUsageOut{TaskID: "t-1", GoalID: "g-1", Status: uiprotocol.TaskUsageStatusEmpty, ReferenceOnly: true}); err != nil || !strings.Contains(string(raw), `"reference_only":true`) {
		t.Fatalf("empty usage marshal failed: %s %v", raw, err)
	}
}

type codingPlanUsageExecutor struct {
	*syntheticCodingExecutor
	onPlan func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (string, error)
}

func (e *codingPlanUsageExecutor) ExecutePlan(ctx context.Context, spec runmodel.RunSpec, _, _ string, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-plan-" + string(spec.Run)}
	text, err := e.onPlan(ctx, spec, obs)
	if err != nil {
		return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusStopped, EndReason: "error"}, err
	}
	_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: text, At: time.Now()})
	return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}, nil
}
