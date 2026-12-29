package backendlaunch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"teda/internal/backend"
	"teda/internal/l2config"
	"teda/internal/uiprotocol"
)

func newPrepareTestHandoff(t *testing.T) (*ManagedWebHandoff, string) {
	t.Helper()
	root := t.TempDir()
	h, err := NewManagedWebHandoff(root)
	if err != nil {
		t.Fatalf("NewManagedWebHandoff: %v", err)
	}
	return h, root
}

func prepareTestPlan(profile, digest string, registered bool) *PreparePlan {
	plan := &PreparePlan{
		Version:        preparePlanVersion,
		WorkspaceID:    "ws-prepare-test",
		Label:          "show",
		Registered:     registered,
		ConfigRevision: "cfg-rev-1",
		Profile:        profile,
		ProfileStatus:  PrepareProfileReady,
		Isolation:      PrepareIsolationDocker,
		ProfileRef:     "prof-" + profile,
		Provider:       "zai-max",
		Model:          "glm-5.4",
		ModelRef:       "zai-max/glm-5.4",
		Digest:         digest,
	}
	if registered {
		plan.ExistingVerifiers = []string{"verifier-1"}
	}
	return plan
}

func prepareTestHandle(h *ManagedWebHandoff, instanceID string) *ManagedHandle {
	return &ManagedHandle{
		Paths:      ManagedPaths{WorkspaceID: h.workspaceID},
		Config:     &l2config.Config{},
		InstanceID: instanceID,
		Caps: uiprotocol.CapabilitiesOut{
			Base: uiprotocol.Base{APIVersion: uiprotocol.APIVersion, InstanceID: instanceID},
			Workspace: &uiprotocol.WorkspaceIdentityOut{
				WorkspaceID:    h.workspaceID,
				ConfigRevision: "cfg-rev-1",
			},
			Tasks: uiprotocol.TasksCapabilities{ExecutionAvailable: true},
		},
	}
}

func TestManagedWebHandoffRejectsIncompatibleCapabilities(t *testing.T) {
	h, _ := newPrepareTestHandoff(t)
	handle := prepareTestHandle(h, "inst-old-protocol")
	handle.Caps.APIVersion = "0"
	h.discover = func(context.Context) (*ManagedHandle, string, error) {
		return handle, "cfg-rev-1", nil
	}
	if _, err := h.OpenSession(context.Background(), h.workspaceID, "", ""); !errors.Is(err, backend.ErrWebManagedProtocolMismatch) {
		t.Fatalf("能力协议版本不兼容应拒绝交接，err=%v", err)
	}
	out := h.Preflight(context.Background(), h.workspaceID, backend.WebManagedPreflightRequest{Profile: PrepareProfileMcode})
	if out.UnavailableKind != "protocol_mismatch" || out.Ready {
		t.Fatalf("能力协议版本不兼容的预检输出错误：%+v", out)
	}
}

func TestManagedWebHandoffPreflightRejectsMissingAssertionsForFirstRegistration(t *testing.T) {
	h, _ := newPrepareTestHandoff(t)
	h.planPrepare = func(opts PrepareManagedOptions) (*PreparePlan, error) {
		return prepareTestPlan(PrepareProfileMcode, "digest-abc", false), nil
	}
	out := h.Preflight(context.Background(), h.workspaceID, backend.WebManagedPreflightRequest{
		Profile: PrepareProfileMcode,
	})
	if out.Ready || out.UnavailableKind != "assertions_missing" {
		t.Fatalf("首次登记缺少断言时不应放行: %+v", out)
	}
}

func TestManagedWebHandoffPreflightRejectsInvalidAssertionAndWorkspaceMismatch(t *testing.T) {
	h, root := newPrepareTestHandoff(t)
	planCalls := 0
	h.planPrepare = func(opts PrepareManagedOptions) (*PreparePlan, error) {
		planCalls++
		return prepareTestPlan(PrepareProfileMcode, "digest-abc", false), nil
	}

	bad := h.Preflight(context.Background(), h.workspaceID, backend.WebManagedPreflightRequest{
		Profile:    PrepareProfileMcode,
		Assertions: []backend.WebManagedAssertion{{Kind: AssertFileContains, Path: "../outside.js", Text: "x"}},
	})
	if bad.UnavailableKind != "invalid_assertions" || planCalls != 0 {
		t.Fatalf("非法断言应零副作用拒绝: %+v planCalls=%d", bad, planCalls)
	}

	mismatch := h.Preflight(context.Background(), "ws-other", backend.WebManagedPreflightRequest{})
	if mismatch.UnavailableKind != "workspace_mismatch" || planCalls != 0 {
		t.Fatalf("跨工程预检应零副作用拒绝: %+v planCalls=%d", mismatch, planCalls)
	}
	if !strings.Contains(mismatch.Reason, "工作空间") {
		t.Fatalf("跨工程原因应可读: %q", mismatch.Reason)
	}
	if root == "" {
		t.Fatal("测试根目录不应为空")
	}
}

func TestManagedWebHandoffPrepareRejectsStaleSnapshotWithoutSideEffects(t *testing.T) {
	h, _ := newPrepareTestHandoff(t)
	plan := prepareTestPlan(PrepareProfileMcode, "digest-abc", false)
	h.planPrepare = func(opts PrepareManagedOptions) (*PreparePlan, error) { return plan, nil }
	prepareCalls := 0
	h.prepareManaged = func(ctx context.Context, opts PrepareManagedOptions) (*ManagedHandle, error) {
		prepareCalls++
		return nil, errors.New("must not be called")
	}

	_, err := h.Prepare(context.Background(), h.workspaceID, backend.WebManagedPrepareRequest{
		Profile:     PrepareProfileMcode,
		Assertions:  []backend.WebManagedAssertion{{Kind: AssertFileContains, Path: "product.js", Text: "库存紧张"}},
		WorkspaceID: plan.WorkspaceID,
		PlanDigest:  "digest-stale",
	})
	var prepErr *backend.WebManagedPrepareError
	if !errors.As(err, &prepErr) || prepErr.Kind != "plan_mismatch" {
		t.Fatalf("应拒绝过期计划摘要，实际 err=%v", err)
	}
	if prepareCalls != 0 {
		t.Fatalf("过期计划不得触发 PrepareManaged，实际 %d 次", prepareCalls)
	}
}

func TestManagedWebHandoffPrepareRejectsMissingAssertionAndUnavailableProfile(t *testing.T) {
	h, _ := newPrepareTestHandoff(t)
	plan := prepareTestPlan(PrepareProfileMcode, "digest-abc", false)
	h.planPrepare = func(opts PrepareManagedOptions) (*PreparePlan, error) { return plan, nil }
	prepareCalls := 0
	h.prepareManaged = func(ctx context.Context, opts PrepareManagedOptions) (*ManagedHandle, error) {
		prepareCalls++
		return nil, errors.New("must not be called")
	}

	_, err := h.Prepare(context.Background(), h.workspaceID, backend.WebManagedPrepareRequest{
		Profile:     PrepareProfileMcode,
		WorkspaceID: plan.WorkspaceID,
		PlanDigest:  plan.Digest,
	})
	var prepErr *backend.WebManagedPrepareError
	if !errors.As(err, &prepErr) || prepErr.Kind != "assertions_missing" {
		t.Fatalf("首次登记缺少断言应拒绝，实际 err=%v", err)
	}

	unavailable := prepareTestPlan(PrepareProfileMcode, "digest-abc", false)
	unavailable.ProfileStatus = PrepareProfileModelMissing
	unavailable.ProfileErrorKind = "model_not_configured"
	unavailable.ProfileReason = "本机未配置 mcode 模型"
	h.planPrepare = func(opts PrepareManagedOptions) (*PreparePlan, error) { return unavailable, nil }
	_, err = h.Prepare(context.Background(), h.workspaceID, backend.WebManagedPrepareRequest{
		Profile:     PrepareProfileMcode,
		Assertions:  []backend.WebManagedAssertion{{Kind: AssertFileContains, Path: "product.js", Text: "库存紧张"}},
		WorkspaceID: unavailable.WorkspaceID,
		PlanDigest:  unavailable.Digest,
	})
	if !errors.As(err, &prepErr) || prepErr.Kind != "model_not_configured" {
		t.Fatalf("档位不可用应返回可解释原因，实际 err=%v", err)
	}
	if prepareCalls != 0 {
		t.Fatalf("拒绝路径不得触发 PrepareManaged，实际 %d 次", prepareCalls)
	}
}

func TestManagedWebHandoffPrepareRejectsVerifierAmbiguity(t *testing.T) {
	h, _ := newPrepareTestHandoff(t)
	plan := prepareTestPlan(PrepareProfileMcode, "digest-abc", true)
	plan.ExistingVerifiers = []string{"ver-a", "ver-b"}
	h.planPrepare = func(opts PrepareManagedOptions) (*PreparePlan, error) { return plan, nil }
	prepareCalls := 0
	h.prepareManaged = func(ctx context.Context, opts PrepareManagedOptions) (*ManagedHandle, error) {
		prepareCalls++
		return nil, errors.New("must not be called")
	}
	_, err := h.Prepare(context.Background(), h.workspaceID, backend.WebManagedPrepareRequest{
		Profile:     PrepareProfileMcode,
		WorkspaceID: plan.WorkspaceID,
		PlanDigest:  plan.Digest,
	})
	var prepErr *backend.WebManagedPrepareError
	if !errors.As(err, &prepErr) || prepErr.Kind != "verifier_ambiguous" {
		t.Fatalf("多验收器应拒绝并不代选，实际 err=%v", err)
	}
	if prepareCalls != 0 {
		t.Fatalf("拒绝路径不得触发 PrepareManaged，实际 %d 次", prepareCalls)
	}
}
