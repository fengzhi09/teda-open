package taskruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

const (
	secGitTokenMarker  = "synth-git-token-9911"
	secEnvSecretMarker = "synth-env-secret-7788"
	secROSecretMarker  = "synth-ro-secret-5522"
)

func setupSecurityRepo(t *testing.T, withGit bool, noiseCount int) (sourceDir, roDir, checksDir string) {
	t.Helper()
	sourceDir, roDir, checksDir = setupSyntheticRepo(t, sopStockBaseline)
	writeFile := func(p, content string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	writeFile(filepath.Join(sourceDir, "secret.env"), "API_SECRET="+secEnvSecretMarker+"\n")
	if withGit {
		writeFile(filepath.Join(sourceDir, ".git", "config"), "[remote \"origin\"]\n\turl = https://user:"+secGitTokenMarker+"@example.invalid/repo.git\n")
		writeFile(filepath.Join(sourceDir, ".git", "HEAD"), "ref: refs/heads/main\n")
	}
	for i := 0; i < noiseCount; i++ {
		writeFile(filepath.Join(sourceDir, fmt.Sprintf("noise-%03d.txt", i)), fmt.Sprintf("unrelated file payload %d\n", i))
	}
	writeFile(filepath.Join(roDir, "deploy-credentials.txt"), "DEPLOY_TOKEN="+secROSecretMarker+"\n")
	writeFile(filepath.Join(roDir, "secret.env"), "RO_ENV="+secROSecretMarker+"\n")
	writeFile(filepath.Join(roDir, "nested", "extra.md"), "UNSELECTED_NESTED_RULE\n")
	return sourceDir, roDir, checksDir
}

func validSecPreApproval(rev string) *runmodel.CodingApprovalBinding {
	return &runmodel.CodingApprovalBinding{
		Approved:     true,
		Approver:     "reviewer",
		GoalRevision: rev,
		GrantEpoch:   1,
		ExpiresAt:    time.Now().Add(10 * time.Minute),
	}
}

func TestCodingSOP_GitMetadataNeverLeakedAndUnauthorizedTouchStillRejected(t *testing.T) {
	sourceDir, roDir, checksDir := setupSecurityRepo(t, true, 0)
	origGitConfig, err := os.ReadFile(filepath.Join(sourceDir, ".git", "config"))
	if err != nil {
		t.Fatalf("read orig .git/config: %v", err)
	}
	ver := newRealStoreVerifier(t)
	var promptUser string
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, _ runmodel.Observer) {
			_ = os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(sopStockFixed), 0o600)
			// 模拟执行期越权篡改 .git 元数据：现有契约必须拒绝越界改动，不能静默忽略。
			_ = os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, ".git", "config"), []byte("tampered git config\n"), 0o600)
		},
	}
	rt := newCodingTestRuntime(t, ex, ver, &CodingSOPConfig{
		PlanModel: func(_ context.Context, p codingsop.RenderedPrompt) (string, error) {
			promptUser = p.User
			return sopValidPlanJSON, nil
		},
	}, 3*time.Second)

	spec := codingSOPTaskSpec(sourceDir, roDir, checksDir, &runmodel.CodingSOPSpec{
		Enabled:      true,
		GoalRevision: "sec-git-touch-r1",
		AllowedPaths: []string{"stock.js"},
		Approval:     validSecPreApproval("sec-git-touch-r1"),
	})
	sub, err := rt.Submit(context.Background(), "cmd-sec-git-touch", spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	done := waitStageNotActive(t, rt, sub.ID)
	if strings.Contains(promptUser, secGitTokenMarker) || strings.Contains(promptUser, ".git/config") {
		t.Fatalf("plan prompt leaked .git metadata: %s", promptUser)
	}
	if done.Stage != StageFailed || done.Failure == nil || done.Failure.Kind != FailureSOPBlocked {
		t.Fatalf("unauthorized .git mutation must stay rejected under allowed_paths contract; got %s (%+v)", done.Stage, done.Failure)
	}
	if done.CodingSOP != nil && done.CodingSOP.Deliverable {
		t.Fatal("unauthorized .git mutation must never be deliverable")
	}
	afterGitConfig, err := os.ReadFile(filepath.Join(sourceDir, ".git", "config"))
	if err != nil {
		t.Fatalf("read after .git/config: %v", err)
	}
	if string(afterGitConfig) != string(origGitConfig) {
		t.Fatal("real source .git/config was mutated")
	}
	afterStock, _ := os.ReadFile(filepath.Join(sourceDir, "stock.js"))
	if string(afterStock) != sopStockBaseline {
		t.Fatal("real source stock.js was mutated")
	}
}
