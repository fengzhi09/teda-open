package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

func runCodingTaskToSucceeded(t *testing.T, env *codingTaskEnv, b *codingTaskBackend, title, objective, cmdPrefix string) uiprotocol.TaskDetailOut {
	t.Helper()
	_, g := createCodingBoardGoal(t, b.svc, title, objective)
	sub := callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		ExpectedBackendInstanceID: b.svc.InstanceID(),
		CommandID:                 cmdPrefix + "-submit",
		Goal:                      objective,
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                "p-coding",
		WorkspaceRef:              "ws-main",
		VerifierRef:               "v-coding",
		BoardGoalID:               g.ID,
		BoardGoalRevision:         g.Revision,
	})
	waiting := waitCodingTaskState(t, b.cli, sub.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) == 1
	})
	perm := waiting.Pending[0]
	callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		ExpectedBackendInstanceID: b.svc.InstanceID(),
		CommandID:                 cmdPrefix + "-approve",
		TaskID:                    sub.TaskID,
		Run:                       perm.Run,
		GrantEpoch:                perm.GrantEpoch,
		PermissionRef:             perm.PermissionRef,
		OptionID:                  uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision:          waiting.Revision,
	})
	return waitCodingTaskState(t, b.cli, sub.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(taskruntime.StageSucceeded)
	})
}

func TestCodingArtifactGetBindingConfirmedTUIWebLegacyAndTamperGuards(t *testing.T) {
	// 构造超过 64KiB 的多页补丁，确保分页读取与分页中途篡改都被逐页核对覆盖。
	bigPad := strings.Repeat("// pad-0123456789abcdef0123456789abcdef0123456789abcdef\n", 1400)
	env := newCodingTaskEnv(t, func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
		return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "main.go"), []byte(codingMainFixed+bigPad), 0o600)
	})
	b := env.start(t, env.rtDir)
	done := runCodingTaskToSucceeded(t, env, b, "产物绑定核对", "修复库存判断并产出大补丁", "art-bind")

	if len(done.Artifacts) != 2 || len(done.Runs) == 0 || done.CodingSOP == nil || done.Verification == nil {
		t.Fatalf("expected 2 bound artifacts, got artifacts=%+v runs=%+v", done.Artifacts, done.Runs)
	}
	curRun := done.Runs[0].Run
	patchArt := done.Artifacts[0]
	reportArt := done.Artifacts[1]
	if patchArt.Kind != "patch" || patchArt.Run != curRun || patchArt.CandidateID == "" || patchArt.PatchDigest == "" || patchArt.SnapshotDigest != done.CodingSOP.SnapshotDigest {
		t.Fatalf("TaskDetailOut patch artifact missing explicit binding: %+v", patchArt)
	}
	if reportArt.Kind != "report" || reportArt.Run != curRun || reportArt.CandidateID != patchArt.CandidateID || reportArt.VerifierDigest != done.Verification.VerifierDigest {
		t.Fatalf("TaskDetailOut report artifact missing explicit binding: %+v", reportArt)
	}

	ctx := context.Background()

	// 1. TUI 既有只传 task_id+ref+offset 的调用仍可读，且逐页返回确认绑定。
	var reassembled bytes.Buffer
	var offset uint64
	pages := 0
	for {
		page, err := b.cli.GetArtifact(ctx, uiprotocol.ArtifactsGetArgs{
			TaskID: done.TaskID,
			Ref:    patchArt.Ref,
			Offset: offset,
		})
		if err != nil {
			t.Fatalf("TUI style GetArtifact page %d failed: %v", pages, err)
		}
		if page.Binding == nil || !page.Binding.Verified || !page.Binding.CurrentRun {
			t.Fatalf("expected confirmed binding on page %d: %+v", pages, page)
		}
		if page.Run != curRun || page.CandidateID != patchArt.CandidateID || page.PatchDigest != patchArt.PatchDigest || page.SnapshotDigest != done.CodingSOP.SnapshotDigest {
			t.Fatalf("flat binding fields mismatch: %+v", page)
		}
		reassembled.WriteString(page.Data)
		pages++
		if page.EOF {
			break
		}
		offset = page.NextOffset
	}
	if pages < 2 {
		t.Fatalf("expected multi-page patch (>64KiB), got %d page(s)", pages)
	}

	// 2. 网页带显式预期字段读取报告并核对返回绑定。
	repOut, err := b.cli.GetArtifact(ctx, uiprotocol.ArtifactsGetArgs{
		TaskID:                 done.TaskID,
		Ref:                    reportArt.Ref,
		ExpectedRun:            curRun,
		ExpectedCandidateID:    reportArt.CandidateID,
		ExpectedPatchDigest:    reportArt.PatchDigest,
		ExpectedVerifierDigest: reportArt.VerifierDigest,
	})
	if err != nil {
		t.Fatalf("Web style GetArtifact report failed: %v", err)
	}
	if repOut.Binding == nil || !repOut.Binding.Verified || repOut.Binding.ReportVerdict != string(runmodel.VerdictVerified) ||
		repOut.VerifierDigest != done.Verification.VerifierDigest || repOut.PatchDigest != patchArt.PatchDigest {
		t.Fatalf("unexpected report confirmed binding: %+v", repOut)
	}

	// 3. 旧视图（无 Teda-UI-Revision 头）：服务端仍严格校验绑定，输出省略修订 2 新增字段；且拒绝旧视图携带 expected_*。
	legacyArgs, _ := json.Marshal(map[string]any{
		"api_version": uiprotocol.APIVersion,
		"request_id":  "r-legacy-art",
		"task_id":     done.TaskID,
		"ref":         reportArt.Ref,
		"offset":      0,
	})
	status, legacyRaw := postRawRevision(t, b.ts.URL, uiprotocol.FuncArtifactsGet, string(legacyArgs), "token-0123456789")
	if status != http.StatusOK {
		t.Fatalf("legacy ui.artifacts.get failed: status=%d body=%s", status, legacyRaw)
	}
	for _, forbidden := range []string{`"binding"`, `"patch_digest"`, `"candidate_id"`, `"verifier_digest"`} {
		if strings.Contains(string(legacyRaw), forbidden) {
			t.Fatalf("legacy ui.artifacts.get must omit revision-2 field %s: %s", forbidden, legacyRaw)
		}
	}
	legacyBadArgs, _ := json.Marshal(map[string]any{
		"api_version":  uiprotocol.APIVersion,
		"request_id":   "r-legacy-art-bad",
		"task_id":      done.TaskID,
		"ref":          reportArt.Ref,
		"offset":       0,
		"expected_run": curRun,
	})
	status, _ = postRawRevision(t, b.ts.URL, uiprotocol.FuncArtifactsGet, string(legacyBadArgs), "token-0123456789")
	if status != http.StatusBadRequest {
		t.Fatalf("legacy ui.artifacts.get with expected_run must be rejected with 400, got %d", status)
	}

	// 4. 错绑拒绝：错误 expected_run / expected_patch_digest / expected_candidate_id / expected_verifier_digest。
	for _, tc := range []struct {
		name string
		args uiprotocol.ArtifactsGetArgs
		want string
	}{
		{
			name: "wrong_run",
			args: uiprotocol.ArtifactsGetArgs{TaskID: done.TaskID, Ref: patchArt.Ref, ExpectedRun: "r-ffffffffffffffff"},
			want: uiprotocol.CodeRevisionMismatch,
		},
		{
			name: "wrong_patch_digest",
			args: uiprotocol.ArtifactsGetArgs{TaskID: done.TaskID, Ref: patchArt.Ref, ExpectedRun: curRun, ExpectedPatchDigest: strings.Repeat("0", 64)},
			want: uiprotocol.CodeRevisionMismatch,
		},
		{
			name: "wrong_candidate_id",
			args: uiprotocol.ArtifactsGetArgs{TaskID: done.TaskID, Ref: patchArt.Ref, ExpectedCandidateID: "cand-" + strings.Repeat("f", 32)},
			want: uiprotocol.CodeRevisionMismatch,
		},
		{
			name: "wrong_verifier_digest",
			args: uiprotocol.ArtifactsGetArgs{TaskID: done.TaskID, Ref: reportArt.Ref, ExpectedVerifierDigest: "wrong-ver-dig"},
			want: uiprotocol.CodeRevisionMismatch,
		},
		{
			name: "forged_ref_on_disk",
			args: uiprotocol.ArtifactsGetArgs{TaskID: done.TaskID, Ref: "patch/cand-" + strings.Repeat("e", 32)},
			want: uiprotocol.CodeEvidenceUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "forged_ref_on_disk" {
				forgedPath := filepath.Join(env.verify.root, "tasks", done.TaskID, "artifacts", "patch-cand-"+strings.Repeat("e", 32)+".txt")
				if err := os.WriteFile(forgedPath, []byte("forged patch"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := b.cli.GetArtifact(ctx, tc.args)
			var uerr *uiclient.Error
			if !errors.As(err, &uerr) || uerr.Code != tc.want {
				t.Fatalf("%s: expected error code %s, got %v", tc.name, tc.want, err)
			}
		})
	}

	// 5. 分页中途篡改磁盘补丁文件：读取第 2 页立即拒绝！
	artDir := filepath.Join(env.verify.root, "tasks", done.TaskID, "artifacts")
	patchPath := filepath.Join(artDir, "patch-"+patchArt.CandidateID+".txt")
	origPatch, err := os.ReadFile(patchPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), origPatch...)
	tampered[len(tampered)-1] ^= 0x01
	if err := os.WriteFile(patchPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.cli.GetArtifact(ctx, uiprotocol.ArtifactsGetArgs{
		TaskID: done.TaskID,
		Ref:    patchArt.Ref,
		Offset: verification.ArtifactPageSize,
	})
	var uerr *uiclient.Error
	if !errors.As(err, &uerr) || uerr.Code != uiprotocol.CodeEvidenceUnavailable {
		t.Fatalf("tampered patch on page 2 must be rejected with EvidenceUnavailable, got %v", err)
	}

	// 6. 替换磁盘报告为伪造内容（错误 patch_digest 或 run）-> 拒绝！
	reportPath := filepath.Join(artDir, "report-"+reportArt.CandidateID+".json")
	_ = os.Chmod(reportPath, 0o600)
	forgedReport, _ := json.Marshal(map[string]any{
		"candidate":       reportArt.CandidateID,
		"run":             curRun,
		"verifier_digest": reportArt.VerifierDigest,
		"patch_digest":    strings.Repeat("9", 64),
		"verdict":         "verified",
	})
	if err := os.WriteFile(reportPath, forgedReport, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.cli.GetArtifact(ctx, uiprotocol.ArtifactsGetArgs{
		TaskID: done.TaskID,
		Ref:    reportArt.Ref,
	})
	if !errors.As(err, &uerr) || uerr.Code != uiprotocol.CodeEvidenceUnavailable {
		t.Fatalf("replaced report with forged patch_digest must be rejected with EvidenceUnavailable, got %v", err)
	}
}
