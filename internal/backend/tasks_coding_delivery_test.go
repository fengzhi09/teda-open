package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

// makeBackendDeliveryFakeDocker 构造纯数据核对的假 docker CLI：不执行任何被测工程脚本，
// 仅解析 -v <dir>:/candidate:ro 并检查只读挂载副本中的数据内容是否包含预期片段；
// 同时记录真实调用次数（counterFile）、可选强制失败开关（failFlagFile）与可选并发阻塞门（gatePrefix）。
func makeBackendDeliveryFakeDocker(t *testing.T, targetFile, mustContain, counterFile, failFlagFile, gatePrefix string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake requires /bin/sh")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	script := filepath.Join(t.TempDir(), "backend-delivery-docker.sh")
	body := `#!/bin/sh
if [ "$1" != "run" ]; then
  exit 0
fi
if [ -n '` + counterFile + `' ]; then
  echo 1 >> '` + counterFile + `'
fi
if [ -n '` + gatePrefix + `' ] && [ -f '` + gatePrefix + `.hold' ]; then
  echo entered > '` + gatePrefix + `.entered'
  n=0
  while [ -f '` + gatePrefix + `.hold' ] && [ "$n" -lt 100 ]; do
    sleep 0.05 2>/dev/null || sleep 1
    n=$((n + 1))
  done
fi
if [ -n '` + failFlagFile + `' ] && [ -f '` + failFlagFile + `' ]; then
  echo '{"ok":false,"reason":"forced isolated check failure"}'
  exit 1
fi
cand_dir=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-v" ]; then
    case "$arg" in
      *:/candidate:ro)
        cand_dir="${arg%:/candidate:ro}"
        ;;
    esac
  fi
  prev="$arg"
done
if [ -n "$cand_dir" ] && [ -f "$cand_dir/` + targetFile + `" ] && grep -F -q '` + mustContain + `' "$cand_dir/` + targetFile + `"; then
  echo '{"ok":true}'
  exit 0
fi
echo '{"ok":false,"reason":"isolated check failed"}'
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

type deliveryBackendFixture struct {
	svc                *Service
	cli                *uiclient.Client
	web                *webTestServer
	rt                 *taskruntime.Runtime
	store              *verification.Store
	wsDir              string
	checksDir          string
	stateDir           string
	vroot              string
	stockVer           string
	verProf            runmodel.VerifierProfile
	img                string
	token              string
	dockerCountFile    string
	dockerFailFlagFile string
	dockerGatePrefix   string
}

func (fx *deliveryBackendFixture) dockerRunCount(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(fx.dockerCountFile)
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func newDeliveryBackendFixture(
	t *testing.T,
	targetFile string,
	baseFiles map[string]string,
	mustContain string,
	checksList []runmodel.VerifierCheck,
	onExecute func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error,
	configOpts ...func(*Config),
) *deliveryBackendFixture {
	t.Helper()
	base := t.TempDir()
	wsDir := filepath.Join(base, "project")
	checksDir := filepath.Join(base, "checks")
	stateDir := filepath.Join(base, "board")
	rtDir := filepath.Join(base, "rt")
	verifyDir := filepath.Join(base, "verify")
	counterFile := filepath.Join(base, "docker-runs.count")
	failFlagFile := filepath.Join(base, "docker-fail.flag")
	gatePrefix := filepath.Join(base, "docker-gate")
	for _, d := range []string{wsDir, checksDir, verifyDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for rel, content := range baseFiles {
		p := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		mode := fs.FileMode(0o600)
		if strings.HasSuffix(rel, ".sh") {
			mode = 0o700
		}
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checksDir, "check.js"), []byte("// isolated check entry\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dockerBin := makeBackendDeliveryFakeDocker(t, targetFile, mustContain, counterFile, failFlagFile, gatePrefix)
	store, err := verification.New(verification.Config{
		Root:    verifyDir,
		Docker:  dockerBin,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	const img = "node@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	verProf := runmodel.VerifierProfile{
		Ref:          "v-delivery",
		Image:        img,
		Argv:         []string{"node", "/checks/check.js"},
		ReadRoot:     checksDir,
		AllowedPaths: []string{targetFile},
		Checks:       checksList,
		Timeout:      30 * time.Second,
	}
	verDig, err := verification.ProfileDigest(verProf, img)
	if err != nil {
		t.Fatal(err)
	}
	verProf.Digest = verDig

	execStub := &syntheticCodingExecutor{onExecute: onExecute}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:      rtDir,
		Executor: execStub,
		Preparer: store,
		Verifier: store,
		CodingSOP: &taskruntime.CodingSOPConfig{
			PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) {
				b, _ := json.Marshal(codingsop.PlanResponse{
					PromptVersion: codingsop.PlanPromptID,
					Summary:       "修改 " + targetFile,
					TargetFiles:   []string{targetFile},
					Steps: []codingsop.PlanStep{{
						ID:           "s1",
						Summary:      "更新 " + targetFile + " 业务规则",
						TargetFiles:  []string{targetFile},
						Verification: "运行独立验收器",
					}},
				})
				return string(b), nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	newCfg := Config{
		Workspace: wsDir,
		StateDir:  stateDir,
		Token:     webTestNativeToken,
		Tasks: &TasksConfig{
			Runtime:   rt,
			Artifacts: store,
			Profiles: []TaskProfile{
				{
					Ref: "p-agent-a", Label: "Agent A", Agent: "agent-a", Model: "synth-a", Available: true,
					Runtime: runmodel.RuntimeProfile{Ref: "p-agent-a", Digest: "dig-agent-a", Image: img, Argv: []string{"fake"}, Model: "synth-a"},
				},
				{
					Ref: "p-agent-b", Label: "Agent B", Agent: "agent-b", Model: "synth-b", Available: true,
					Runtime: runmodel.RuntimeProfile{Ref: "p-agent-b", Digest: "dig-agent-b", Image: img, Argv: []string{"fake"}, Model: "synth-b"},
				},
			},
			Workspaces:             []TaskWorkspace{{Ref: "ws-target", Label: "目标工程", Root: wsDir, VerifierRefs: []string{"v-delivery"}}},
			Verifiers:              []TaskVerifier{{Ref: "v-delivery", Label: "固定验收器", Profile: verProf, WorkspaceRefs: []string{"ws-target"}}},
			DefaultDeadlineSeconds: 60,
			MaxDeadlineSeconds:     300,
		},
	}
	for _, opt := range configOpts {
		opt(&newCfg)
	}
	svc, err := New(newCfg)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		svc.Close()
		t.Fatal(err)
	}
	actualAddr := ln.Addr().String()
	origin := "http://" + actualAddr
	var logBuf bytes.Buffer
	httpSrv := &http.Server{
		Handler:           svc.Handler(HandlerOptions{Address: actualAddr}),
		ReadHeaderTimeout: ReadTimeout,
		ReadTimeout:       ReadTimeout,
	}
	go func() {
		_ = httpSrv.Serve(ln)
	}()
	webSrv := &webTestServer{
		t:      t,
		svc:    svc,
		server: httpSrv,
		addr:   actualAddr,
		origin: origin,
		client: &http.Client{Timeout: 10 * time.Second},
		logBuf: &logBuf,
		ws:     wsDir,
	}
	cli, err := uiclient.New(uiclient.Config{URL: origin, Token: webTestNativeToken, InstanceID: svc.InstanceID()})
	if err != nil {
		webSrv.close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		webSrv.close()
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Close(cctx)
	})
	return &deliveryBackendFixture{
		svc:                svc,
		cli:                cli,
		web:                webSrv,
		rt:                 rt,
		store:              store,
		wsDir:              wsDir,
		checksDir:          checksDir,
		stateDir:           stateDir,
		vroot:              verifyDir,
		stockVer:           verDig,
		verProf:            verProf,
		img:                img,
		token:              webTestNativeToken,
		dockerCountFile:    counterFile,
		dockerFailFlagFile: failFlagFile,
		dockerGatePrefix:   gatePrefix,
	}
}

func submitAndApproveDeliveryCodingTask(
	t *testing.T,
	fx *deliveryBackendFixture,
	profileRef, title, objective, cmdPrefix string,
	wantStage taskruntime.Stage,
) (goalbook.Goal, uiprotocol.TaskDetailOut) {
	t.Helper()
	_, g := createCodingBoardGoal(t, fx.svc, title, objective)
	return g, submitAndApproveDeliveryCodingGoal(t, fx, g, profileRef, cmdPrefix, wantStage)
}

func submitAndApproveDeliveryCodingGoal(
	t *testing.T,
	fx *deliveryBackendFixture,
	g goalbook.Goal,
	profileRef, cmdPrefix string,
	wantStage taskruntime.Stage,
) uiprotocol.TaskDetailOut {
	t.Helper()
	sub := callOK[uiprotocol.TaskDetailOut](t, fx.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		ExpectedBackendInstanceID: fx.svc.InstanceID(),
		CommandID:                 cmdPrefix + "-submit",
		Goal:                      g.Objective,
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                profileRef,
		WorkspaceRef:              "ws-target",
		VerifierRef:               "v-delivery",
		BoardGoalID:               g.ID,
		BoardGoalRevision:         g.Revision,
	})
	waiting := waitCodingTaskState(t, fx.cli, sub.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) == 1
	})
	perm := waiting.Pending[0]
	callOK[uiprotocol.TaskDetailOut](t, fx.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		ExpectedBackendInstanceID: fx.svc.InstanceID(),
		CommandID:                 cmdPrefix + "-approve",
		TaskID:                    sub.TaskID,
		Run:                       perm.Run,
		GrantEpoch:                perm.GrantEpoch,
		PermissionRef:             perm.PermissionRef,
		OptionID:                  uiprotocol.TaskPermissionAllowOnce,
		ExpectedRevision:          waiting.Revision,
	})
	done := waitCodingTaskState(t, fx.cli, sub.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return d.Stage == string(wantStage)
	})
	return done
}

func TestCodingDeliveryApplyRetestPreviewAndT63BoundaryStockAndFreight(t *testing.T) {
	ctx := context.Background()

	t.Run("stock_1_4_5_9_two_agents_apply_retest_and_t63_preview", func(t *testing.T) {
		const stockBase = "module.exports = function stockStatus(n) { return 'ok'; };\n"
		const stockFixedA = "module.exports = function stockStatus(n) { return n < 5 ? 'low' : 'ok'; }; // agent-a\n"
		const stockFixedB = "module.exports = function stockStatus(n) { if (n < 5) return 'low'; return 'ok'; }; // agent-b\n"
		const cardHTML = "<article class='sku-card'><h1>演示商品卡</h1><span data-role='stock-badge'></span></article>\n"

		fx := newDeliveryBackendFixture(
			t,
			"stock.js",
			map[string]string{
				"stock.js":      stockBase,
				"web/card.html": cardHTML,
			},
			"n < 5",
			[]runmodel.VerifierCheck{
				{Name: "stock-1", Args: []string{"1"}},
				{Name: "stock-4", Args: []string{"4"}},
				{Name: "stock-5", Args: []string{"5"}},
				{Name: "stock-9", Args: []string{"9"}},
			},
			func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
				body := stockFixedA
				if spec.Spec.Runtime.Ref == "p-agent-b" {
					body = stockFixedB
				}
				return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(body), 0o600)
			},
		)

		// 两个 Agent 分别运行并独立复测与预览，互不串写。
		goalA, doneA := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "库存A", "库存 1/4/5/9 阈值修复 A", "stock-a", taskruntime.StageSucceeded)
		goalB, doneB := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-b", "库存B", "库存 1/4/5/9 阈值修复 B", "stock-b", taskruntime.StageSucceeded)
		if doneA.Runs[0].Run == doneB.Runs[0].Run || doneA.Artifacts[0].PatchDigest == doneB.Artifacts[0].PatchDigest {
			t.Fatalf("two agents should produce distinct runs and patch digests")
		}

		// 1. Agent A 在独立副本应用补丁并复测 1、4、5、9 四例。
		retestA, prob := fx.svc.VerifyCodingDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:                 doneA.TaskID,
			ExpectedRun:            doneA.Runs[0].Run,
			ExpectedCandidateID:    doneA.Artifacts[0].CandidateID,
			ExpectedPatchDigest:    doneA.Artifacts[0].PatchDigest,
			ExpectedVerifierDigest: fx.stockVer,
			ExpectedWorkspaceRef:   "ws-target",
			ExpectedGoalID:         goalA.ID,
		})
		if prob != nil {
			t.Fatalf("VerifyCodingDelivery Agent A failed: %+v", prob)
		}
		if retestA.Verdict != string(runmodel.VerdictVerified) || !retestA.ScopeOK || !retestA.SourceUntouched || len(retestA.Checks) != 4 {
			t.Fatalf("unexpected Agent A delivery retest: %+v", retestA)
		}
		// 复用已封存独立副本再次复测。
		retestAReuse, prob := fx.svc.VerifyCodingDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:          doneA.TaskID,
			ExpectedRun:     doneA.Runs[0].Run,
			ApplyID:         retestA.Binding.ApplyID,
			ReuseFrozenCopy: true,
		})
		if prob != nil || !retestAReuse.ReusedFrozenCopy || retestAReuse.Verdict != string(runmodel.VerdictVerified) {
			t.Fatalf("reuse sealed copy failed: out=%+v prob=%+v", retestAReuse, prob)
		}

		// 2. Agent B 同样独立复测，绑定到自己的 run 与补丁摘要。
		retestB, prob := fx.svc.VerifyCodingDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:         doneB.TaskID,
			ExpectedRun:    doneB.Runs[0].Run,
			ExpectedGoalID: goalB.ID,
		})
		if prob != nil || retestB.Verdict != string(runmodel.VerdictVerified) || retestB.Binding.PatchDigest != doneB.Artifacts[0].PatchDigest {
			t.Fatalf("Agent B delivery retest failed: out=%+v prob=%+v", retestB, prob)
		}

		// 3. T63 预览接口：仅通过运行绑定 + 不透明 file_ref 读取独立副本商品卡与补丁后文件。
		listA, prob := fx.svc.ListCodingDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
			TaskID:               doneA.TaskID,
			ExpectedRun:          doneA.Runs[0].Run,
			ExpectedPatchDigest:  doneA.Artifacts[0].PatchDigest,
			ExpectedWorkspaceRef: "ws-target",
			ExpectedGoalID:       goalA.ID,
			ApplyID:              retestA.Binding.ApplyID,
		})
		if prob != nil || len(listA.Files) != 2 || !listA.Binding.ReadOnly {
			t.Fatalf("ListCodingDeliveryPreview failed: out=%+v prob=%+v", listA, prob)
		}
		rawList, _ := json.Marshal(listA)
		if strings.Contains(string(rawList), fx.wsDir) || strings.Contains(string(rawList), fx.vroot) {
			t.Fatalf("preview index leaked host path: %s", rawList)
		}
		var cardRef, stockRef string
		for _, f := range listA.Files {
			switch f.RelPath {
			case "web/card.html":
				cardRef = f.FileRef
			case "stock.js":
				stockRef = f.FileRef
			}
		}
		readCard, prob := fx.svc.ReadCodingDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewReadArgs{
			TaskID:      doneA.TaskID,
			ExpectedRun: doneA.Runs[0].Run,
			ApplyID:     retestA.Binding.ApplyID,
			FileRef:     cardRef,
		})
		if prob != nil || readCard.Data != cardHTML || !readCard.EOF {
			t.Fatalf("ReadCodingDeliveryPreview card.html failed: out=%+v prob=%+v", readCard, prob)
		}
		readStock, prob := fx.svc.ReadCodingDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewReadArgs{
			TaskID:      doneA.TaskID,
			ExpectedRun: doneA.Runs[0].Run,
			ApplyID:     retestA.Binding.ApplyID,
			FileRef:     stockRef,
		})
		if prob != nil || readStock.Data != stockFixedA {
			t.Fatalf("ReadCodingDeliveryPreview stock.js failed: out=%+v prob=%+v", readStock, prob)
		}

		// 跨运行/跨任务 file_ref 与路径形态入参必须被拒绝！
		if _, prob := fx.svc.ReadCodingDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewReadArgs{
			TaskID:      doneB.TaskID,
			ExpectedRun: doneB.Runs[0].Run,
			ApplyID:     retestB.Binding.ApplyID,
			FileRef:     stockRef, // Agent A 的 file_ref 不能读 Agent B！
		}); prob == nil || prob.Code != uiprotocol.CodeNotFound {
			t.Fatalf("cross-run file_ref must be rejected with NotFound, got %+v", prob)
		}
		if _, prob := fx.svc.ReadCodingDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewReadArgs{
			TaskID:      doneA.TaskID,
			ExpectedRun: doneA.Runs[0].Run,
			FileRef:     "web/card.html", // 绝不接受路径字符串！
		}); prob == nil || prob.Code != uiprotocol.CodeInvalidArgument {
			t.Fatalf("raw path in file_ref must be rejected with InvalidArgument, got %+v", prob)
		}
		if _, prob := fx.svc.ListCodingDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
			TaskID:      doneA.TaskID,
			ExpectedRun: doneB.Runs[0].Run, // 错误 run
		}); prob == nil || prob.Code != uiprotocol.CodeRevisionMismatch {
			t.Fatalf("wrong expected_run must fail with RevisionMismatch, got %+v", prob)
		}
		if _, prob := fx.svc.ListCodingDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
			TaskID:               doneA.TaskID,
			ExpectedRun:          doneA.Runs[0].Run,
			ExpectedWorkspaceRef: "ws-other",
		}); prob == nil || prob.Code != uiprotocol.CodeRevisionMismatch {
			t.Fatalf("wrong workspace_ref must fail with RevisionMismatch, got %+v", prob)
		}

		// 4. T63 进程内只读 PreviewFS 句柄：可读取商品卡与修复文件，不含宿主路径，且篡改立即报错！
		pfs, prob := fx.svc.OpenCodingDeliveryPreviewFS(ctx, CodingDeliveryPreviewFSRequest{
			TaskID:         doneA.TaskID,
			ExpectedRun:    doneA.Runs[0].Run,
			ExpectedGoalID: goalA.ID,
			ApplyID:        retestA.Binding.ApplyID,
		})
		if prob != nil {
			t.Fatalf("OpenCodingDeliveryPreviewFS failed: %+v", prob)
		}
		if s := fmt.Sprintf("%+v", pfs); strings.Contains(s, fx.wsDir) || strings.Contains(s, fx.vroot) {
			t.Fatalf("PreviewFS leaked host path: %s", s)
		}
		gotCard, err := fs.ReadFile(pfs, "web/card.html")
		if err != nil || string(gotCard) != cardHTML {
			t.Fatalf("PreviewFS card.html mismatch: err=%v got=%q", err, gotCard)
		}

		// 篡改独立副本中的商品卡 -> PreviewFS 与 ReadCodingDeliveryPreview 均立即检出并拒绝！
		tamperCard := filepath.Join(fx.vroot, "tasks", doneA.TaskID, doneA.Runs[0].Run, "delivery", retestA.Binding.ApplyID, "applied", "web", "card.html")
		if err := os.WriteFile(tamperCard, []byte("<p>tampered</p>"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := fs.ReadFile(pfs, "web/card.html"); !errors.Is(err, verification.ErrTampered) {
			t.Fatalf("PreviewFS must reject tampered preview file, got %v", err)
		}
		if _, prob := fx.svc.ReadCodingDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewReadArgs{
			TaskID:      doneA.TaskID,
			ExpectedRun: doneA.Runs[0].Run,
			ApplyID:     retestA.Binding.ApplyID,
			FileRef:     cardRef,
		}); prob == nil || prob.Code != uiprotocol.CodeEvidenceUnavailable {
			t.Fatalf("ReadCodingDeliveryPreview must reject tampered copy with EvidenceUnavailable, got %+v", prob)
		}

		// 原工程仍完好无损！
		origStock, err := os.ReadFile(filepath.Join(fx.wsDir, "stock.js"))
		if err != nil || string(origStock) != stockBase {
			t.Fatalf("original source repo mutated: err=%v got=%q", err, origStock)
		}
	})

	t.Run("independent_freight_project_and_source_drift_rejection", func(t *testing.T) {
		const freightBase = "module.exports = function calcFreight(weight) { return 8; };\n"
		const freightFixed = "module.exports = function calcFreight(weight) { return weight > 10 ? 15 : 8; };\n"
		fx := newDeliveryBackendFixture(
			t,
			"freight.js",
			map[string]string{"freight.js": freightBase},
			"weight > 10",
			[]runmodel.VerifierCheck{{Name: "freight-tier"}},
			func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
				return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "freight.js"), []byte(freightFixed), 0o600)
			},
		)

		g, done := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "独立运费", "超重运费阶梯计费", "freight", taskruntime.StageSucceeded)
		out, prob := fx.svc.VerifyCodingDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:         done.TaskID,
			ExpectedRun:    done.Runs[0].Run,
			ExpectedGoalID: g.ID,
		})
		if prob != nil || out.Verdict != string(runmodel.VerdictVerified) || !out.SourceUntouched {
			t.Fatalf("freight VerifyCodingDelivery failed: out=%+v prob=%+v", out, prob)
		}

		// 原工程被外部修改后，再次独立副本应用必须拒绝（拒绝变更）！
		if err := os.WriteFile(filepath.Join(fx.wsDir, "freight.js"), []byte("// external drift\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, prob := fx.svc.VerifyCodingDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:         done.TaskID,
			ExpectedRun:    done.Runs[0].Run,
			ExpectedGoalID: g.ID,
		}); prob == nil || prob.Code != uiprotocol.CodeRevisionMismatch {
			t.Fatalf("source drift must fail with RevisionMismatch, got %+v", prob)
		}
	})

	t.Run("rejected_and_out_of_bounds_have_zero_delivery_and_no_preview", func(t *testing.T) {
		const stockBase = "module.exports = function stockStatus(n) { return 'ok'; };\n"
		mode := "oob"
		fx := newDeliveryBackendFixture(
			t,
			"stock.js",
			map[string]string{"stock.js": stockBase},
			"n < 5",
			[]runmodel.VerifierCheck{{Name: "stock-4", Args: []string{"4"}}},
			func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
				if mode == "oob" {
					// 越界修改未授权文件 outside.txt -> 在冻结阶段即被拦截为 failed，零交付。
					if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte("module.exports = (n) => (n < 5 ? 'low' : 'ok');\n"), 0o600); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "outside.txt"), []byte("unauthorized\n"), 0o600)
				}
				// 范围内改动但未通过独立验收 -> verification_failed，零交付。
				return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte("module.exports = (n) => (n === 4 ? 'low' : 'ok');\n"), 0o600)
			},
		)

		checkZeroDeliveryAndDenied := func(t *testing.T, g goalbook.Goal, failed uiprotocol.TaskDetailOut) {
			t.Helper()
			if len(failed.Runs) == 0 {
				t.Fatalf("expected run record on failed task: %+v", failed)
			}
			runID := failed.Runs[0].Run
			if _, prob := fx.svc.VerifyCodingDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
				TaskID:         failed.TaskID,
				ExpectedRun:    runID,
				ExpectedGoalID: g.ID,
			}); prob == nil || prob.Code != uiprotocol.CodeInvalidState {
				t.Fatalf("non-verified task must be denied delivery retest with InvalidState, got %+v", prob)
			}
			if _, prob := fx.svc.ListCodingDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
				TaskID:         failed.TaskID,
				ExpectedRun:    runID,
				ExpectedGoalID: g.ID,
			}); prob == nil || prob.Code != uiprotocol.CodeInvalidState {
				t.Fatalf("non-verified task must be denied preview list with InvalidState, got %+v", prob)
			}
			if _, prob := fx.svc.OpenCodingDeliveryPreviewFS(ctx, CodingDeliveryPreviewFSRequest{
				TaskID:         failed.TaskID,
				ExpectedRun:    runID,
				ExpectedGoalID: g.ID,
			}); prob == nil || prob.Code != uiprotocol.CodeInvalidState {
				t.Fatalf("non-verified task must be denied PreviewFS with InvalidState, got %+v", prob)
			}
			st, prob := fx.svc.openBoardStore()
			if prob != nil {
				t.Fatalf("openBoardStore: %+v", prob)
			}
			stored, err := st.GetGoal(g.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(stored.Deliveries) != 0 {
				t.Fatalf("non-verified run must record zero deliveries, got %+v", stored.Deliveries)
			}
		}

		// 子案 A：越界修改 -> StageFailed，零交付。
		gOOB, failedOOB := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "越界拒绝", "越界修改应零交付", "oob", taskruntime.StageFailed)
		checkZeroDeliveryAndDenied(t, gOOB, failedOOB)

		// 子案 B：独立验收不通过 -> StageVerificationFail，零交付。
		mode = "rejected"
		gRej, failedRej := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-b", "验收拒绝", "错误实现应零交付", "rej", taskruntime.StageVerificationFail)
		checkZeroDeliveryAndDenied(t, gRej, failedRej)
	})
}

func postDeliveryFuncRoute(
	t *testing.T,
	baseURL, token, funcName string,
	argsRaw []byte,
	headers http.Header,
	hostOverride string,
) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(uiprotocol.Request{
		FuncName: funcName,
		FuncAuth: token,
		FuncArgs: json.RawMessage(argsRaw),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/func_routes", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	}
	req.Header.Set("Content-Type", "application/json")
	for k, vals := range headers {
		req.Header[k] = append([]string(nil), vals...)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func makeDeliveryArgsJSON(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	m := make(map[string]any, len(fields)+2)
	m["api_version"] = uiprotocol.APIVersion
	m["request_id"] = "req-delivery-route-test"
	for k, v := range fields {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func requireDeliveryClientErr(t *testing.T, err error, wantStatus int, wantCode string) {
	t.Helper()
	var uerr *uiclient.Error
	if !errors.As(err, &uerr) || uerr.Code != wantCode || (wantStatus != 0 && uerr.Status != wantStatus) {
		t.Fatalf("expected status=%d code=%s, got err=%v", wantStatus, wantCode, err)
	}
}

func requireDeliveryRawProblem(t *testing.T, status int, raw []byte, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("expected HTTP %d (%s), got %d body=%s", wantStatus, wantCode, status, raw)
	}
	prob := decodeProblemCode(t, raw)
	if prob.Error.Code != wantCode {
		t.Fatalf("expected error code %s, got %s body=%s", wantCode, prob.Error.Code, raw)
	}
}

// TestCodingDeliveryFormalRouteAndPairedWebAPIEndToEnd 通过真实 /api/func_routes 与真实配对网页路由
// (/web/issue -> /web/pair -> /web/api) 端到端验证独立副本复测与只读预览、能力声明、零重跑预览、
// 有界重放零额外副作用与宿主零代码执行边界。
func TestCodingDeliveryFormalRouteAndPairedWebAPIEndToEnd(t *testing.T) {
	ctx := context.Background()
	const stockBase = "module.exports = function stockStatus(n) { return 'ok'; };\n"
	const stockFixed = "module.exports = function stockStatus(n) { return n < 5 ? 'low' : 'ok'; };\n"
	const cardHTML = "<article class='sku-card'><h1>真实路由预览卡</h1><span id='badge'></span></article>\n"
	hostTrapMarker := filepath.Join(t.TempDir(), "host-executed.marker")
	trapScript := "#!/bin/sh\necho executed > '" + hostTrapMarker + "'\n"

	fx := newDeliveryBackendFixture(
		t,
		"stock.js",
		map[string]string{
			"stock.js":      stockBase,
			"web/card.html": cardHTML,
			"host-trap.sh":  trapScript,
		},
		"n < 5",
		[]runmodel.VerifierCheck{
			{Name: "stock-1", Args: []string{"1"}},
			{Name: "stock-4", Args: []string{"4"}},
			{Name: "stock-5", Args: []string{"5"}},
			{Name: "stock-9", Args: []string{"9"}},
		},
		func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
			return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(stockFixed), 0o600)
		},
	)

	goal, done := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "真实路由交付", "库存 1/4/5/9 阈值修复并验证正式与网页路由", "route-e2e", taskruntime.StageSucceeded)
	if len(done.Runs) == 0 || len(done.Artifacts) < 2 {
		t.Fatalf("expected completed run and bound artifacts: %+v", done)
	}
	runID := done.Runs[0].Run
	candID := done.Artifacts[0].CandidateID
	patchDigest := done.Artifacts[0].PatchDigest

	// 配对真实受限网页会话。
	fx.web.open()
	cookie, sess, _, _ := fx.web.session(nil)

	// 1. 原生入口登记全部交付函数，受限网页只开放复测与预览，禁止触发候选导出。
	nativeCaps := callOK[uiprotocol.CapabilitiesOut](t, fx.cli, uiprotocol.FuncCapabilitiesGet, nil)
	for _, fn := range uiprotocol.TaskDeliveryFunctions {
		if !slices.Contains(nativeCaps.Functions, fn) {
			t.Fatalf("native capabilities missing %s: %v", fn, nativeCaps.Functions)
		}
	}
	webCapResp, webCapRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncCapabilitiesGet, nil, nil)
	if webCapResp.StatusCode != http.StatusOK {
		t.Fatalf("web capabilities failed: %d body=%s", webCapResp.StatusCode, webCapRaw)
	}
	var webCaps uiprotocol.CapabilitiesOut
	if err := uiprotocol.DecodeStrict(webCapRaw, &webCaps); err != nil {
		t.Fatalf("decode web capabilities: %v", err)
	}
	for _, fn := range uiprotocol.TaskDeliveryFunctions {
		wantWeb := fn != uiprotocol.FuncTasksCandidateExport
		if slices.Contains(webCaps.Functions, fn) != wantWeb || slices.Contains(WebAllowedFunctions(), fn) != wantWeb {
			t.Fatalf("web capability and allowlist must agree on %s, want allowed=%t", fn, wantWeb)
		}
	}
	// 同一请求缺少验收器摘要，原生入口检查参数，网页入口先拒绝权限。
	exportArgs := map[string]any{
		"expected_backend_instance_id": fx.svc.InstanceID(), "task_id": done.TaskID,
		"expected_run": runID, "expected_candidate_id": candID, "expected_patch_digest": patchDigest,
		"expected_workspace_ref": "ws-target", "expected_goal_id": goal.ID,
	}
	exportBody := makeDeliveryArgsJSON(t, exportArgs)
	headers := http.Header{uiprotocol.UIRevisionHeader: {uiprotocol.UIRevisionCurrent}}
	exportStatus, exportRaw := postDeliveryFuncRoute(t, fx.web.origin, fx.token, uiprotocol.FuncTasksCandidateExport, exportBody, headers, "")
	requireDeliveryRawProblem(t, exportStatus, exportRaw, http.StatusBadRequest, uiprotocol.CodeInvalidArgument)
	headers.Set("Sec-Fetch-Site", "same-origin")
	exportStatus, exportRaw = postDeliveryFuncRoute(t, fx.web.origin, fx.token, uiprotocol.FuncTasksCandidateExport, exportBody, headers, "")
	requireDeliveryRawProblem(t, exportStatus, exportRaw, http.StatusForbidden, uiprotocol.CodeAccessDenied)
	webExport, webExportRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksCandidateExport, exportArgs, nil)
	requireDeliveryRawProblem(t, webExport.StatusCode, webExportRaw, http.StatusForbidden, uiprotocol.CodeAccessDenied)

	// 2. 首次复测前只读预览已核验冻结副本（apply_id=""）：绝不触发重跑，也不创建 delivery 目录！
	countBeforePreview := fx.dockerRunCount(t)
	frozenList, err := fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
		TaskID:                 done.TaskID,
		ExpectedRun:            runID,
		ExpectedCandidateID:    candID,
		ExpectedPatchDigest:    patchDigest,
		ExpectedVerifierDigest: fx.stockVer,
		ExpectedWorkspaceRef:   "ws-target",
		ExpectedGoalID:         goal.ID,
	})
	if err != nil {
		t.Fatalf("ListTaskDeliveryPreview frozen failed: %v", err)
	}
	if frozenList.Binding.CopyKind != verification.PreviewCopyFrozen || !frozenList.Binding.ReadOnly || len(frozenList.Files) != 3 {
		t.Fatalf("unexpected frozen preview list: %+v", frozenList)
	}
	var frozenCardRef string
	for _, f := range frozenList.Files {
		if f.RelPath == "web/card.html" {
			frozenCardRef = f.FileRef
		}
	}
	frozenRead, err := fx.cli.ReadTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewReadArgs{
		TaskID:      done.TaskID,
		ExpectedRun: runID,
		FileRef:     frozenCardRef,
		Offset:      0,
		MaxBytes:    1024,
	})
	if err != nil || frozenRead.Data != cardHTML || !frozenRead.EOF {
		t.Fatalf("ReadTaskDeliveryPreview frozen failed: out=%+v err=%v", frozenRead, err)
	}
	if fx.dockerRunCount(t) != countBeforePreview {
		t.Fatalf("preview must never trigger docker rerun: before=%d after=%d", countBeforePreview, fx.dockerRunCount(t))
	}
	deliveryDirRoot := filepath.Join(fx.vroot, "tasks", done.TaskID, runID, "delivery")
	if _, statErr := os.Stat(deliveryDirRoot); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("preview must not create delivery directory, stat err=%v", statErr)
	}

	// 在尚未执行首次 retest 前，即使猜中规范 apply_id，preview 与 retest 也一律拒绝且不触发重跑或落盘！
	dcForTest, err := fx.rt.DeliveryContext(ctx, done.TaskID, runmodel.RunID(runID))
	if err != nil {
		t.Fatal(err)
	}
	guessedApplyID := canonicalDeliveryApplyID(dcForTest)
	_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
		TaskID:      done.TaskID,
		ExpectedRun: runID,
		ApplyID:     guessedApplyID,
	})
	requireDeliveryClientErr(t, err, http.StatusNotFound, uiprotocol.CodeEvidenceUnavailable)
	_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
		TaskID:          done.TaskID,
		ExpectedRun:     runID,
		ApplyID:         guessedApplyID,
		ReuseFrozenCopy: true,
	})
	requireDeliveryClientErr(t, err, http.StatusNotFound, uiprotocol.CodeNotFound)
	if fx.dockerRunCount(t) != countBeforePreview {
		t.Fatalf("uncreated apply_id rejection must not trigger docker: before=%d after=%d", countBeforePreview, fx.dockerRunCount(t))
	}

	// 3. 正式 /api/func_routes 首次触发 ui.tasks.delivery.retest（支持不带 expected_backend_instance_id 的兼容调用）：
	// 完整核对通过，Docker 只执行本次 4 项检查，原工程完好且宿主不执行用户代码。
	rawRetestArgs := makeDeliveryArgsJSON(t, map[string]any{
		"task_id":                  done.TaskID,
		"expected_run":             runID,
		"expected_candidate_id":    candID,
		"expected_patch_digest":    patchDigest,
		"expected_verifier_digest": fx.stockVer,
	})
	stCode, rawRetestBody := postDeliveryFuncRoute(
		t,
		fx.web.origin,
		fx.token,
		uiprotocol.FuncTasksDeliveryRetest,
		rawRetestArgs,
		http.Header{uiprotocol.UIRevisionHeader: {uiprotocol.UIRevisionCurrent}},
		"",
	)
	if stCode != http.StatusOK {
		t.Fatalf("formal /api/func_routes retest failed: status=%d body=%s", stCode, rawRetestBody)
	}
	var retest1 uiprotocol.TaskDeliveryRetestOut
	if err := uiprotocol.DecodeStrict(rawRetestBody, &retest1); err != nil {
		t.Fatalf("decode formal retest response: %v body=%s", err, rawRetestBody)
	}
	if retest1.Verdict != string(runmodel.VerdictVerified) || !retest1.ScopeOK || !retest1.SourceUntouched ||
		retest1.ReusedFrozenCopy || len(retest1.Checks) != 4 || retest1.Binding.ApplyID != guessedApplyID {
		t.Fatalf("unexpected formal retest output: %+v", retest1)
	}
	if strings.Contains(string(rawRetestBody), fx.wsDir) || strings.Contains(string(rawRetestBody), fx.vroot) {
		t.Fatalf("formal retest leaked host path: %s", rawRetestBody)
	}
	countAfterFirstRetest := fx.dockerRunCount(t)
	if countAfterFirstRetest != countBeforePreview+4 {
		t.Fatalf("expected exactly 4 docker checks on first retest, before=%d after=%d", countBeforePreview, countAfterFirstRetest)
	}

	// 4. 重复重放 retest（经 /api/func_routes 与真实配对 /web/api，混用 reuse_frozen_copy=false/true 与有/无 apply_id）：
	// 实时只读复核后直接返回已确认报告，reused_frozen_copy=true，Docker 执行次数零增加（无无限重放副作用）！
	for i := 0; i < 4; i++ {
		repOut, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:                 done.TaskID,
			ExpectedRun:            runID,
			ExpectedCandidateID:    candID,
			ExpectedPatchDigest:    patchDigest,
			ExpectedVerifierDigest: fx.stockVer,
			ExpectedWorkspaceRef:   "ws-target",
			ExpectedGoalID:         goal.ID,
			ApplyID:                retest1.Binding.ApplyID,
			ReuseFrozenCopy:        i%2 == 1,
		})
		if err != nil {
			t.Fatalf("replay retest #%d failed: %v", i, err)
		}
		if !repOut.ReusedFrozenCopy || repOut.Verdict != string(runmodel.VerdictVerified) || repOut.ReportDigest != retest1.ReportDigest {
			t.Fatalf("replay retest #%d mismatch: %+v", i, repOut)
		}
	}
	webRetestResp, webRetestRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryRetest, map[string]any{
		"expected_backend_instance_id": fx.svc.InstanceID(),
		"task_id":                      done.TaskID,
		"expected_run":                 runID,
		"expected_candidate_id":        candID,
		"expected_patch_digest":        patchDigest,
		"expected_verifier_digest":     fx.stockVer,
		"expected_workspace_ref":       "ws-target",
		"expected_goal_id":             goal.ID,
		"apply_id":                     retest1.Binding.ApplyID,
		"reuse_frozen_copy":            true,
	}, nil)
	if webRetestResp.StatusCode != http.StatusOK {
		t.Fatalf("paired web retest failed: %d body=%s", webRetestResp.StatusCode, webRetestRaw)
	}
	assertWebNoCacheHeaders(t, webRetestResp)
	var webRetestOut uiprotocol.TaskDeliveryRetestOut
	if err := uiprotocol.DecodeStrict(webRetestRaw, &webRetestOut); err != nil {
		t.Fatalf("decode web retest: %v", err)
	}
	if !webRetestOut.ReusedFrozenCopy || webRetestOut.Verdict != string(runmodel.VerdictVerified) || webRetestOut.ReportDigest != retest1.ReportDigest {
		t.Fatalf("unexpected web retest out: %+v", webRetestOut)
	}
	if fx.dockerRunCount(t) != countAfterFirstRetest {
		t.Fatalf("replayed retests must not trigger additional docker executions: want=%d got=%d", countAfterFirstRetest, fx.dockerRunCount(t))
	}

	// 5. 真实配对 /web/api 调用 preview.list 与分页 preview.read，核验 applied_copy 内容且无宿主路径泄漏。
	webListResp, webListRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewList, map[string]any{
		"expected_backend_instance_id": fx.svc.InstanceID(),
		"task_id":                      done.TaskID,
		"expected_run":                 runID,
		"expected_candidate_id":        candID,
		"expected_patch_digest":        patchDigest,
		"expected_verifier_digest":     fx.stockVer,
		"expected_workspace_ref":       "ws-target",
		"expected_goal_id":             goal.ID,
		"apply_id":                     retest1.Binding.ApplyID,
	}, nil)
	if webListResp.StatusCode != http.StatusOK {
		t.Fatalf("paired web preview.list failed: %d body=%s", webListResp.StatusCode, webListRaw)
	}
	assertWebNoCacheHeaders(t, webListResp)
	var webListOut uiprotocol.TaskDeliveryPreviewListOut
	if err := uiprotocol.DecodeStrict(webListRaw, &webListOut); err != nil {
		t.Fatalf("decode web preview.list: %v", err)
	}
	if webListOut.Binding.CopyKind != verification.PreviewCopyApplied || !webListOut.Binding.ReadOnly || len(webListOut.Files) != 3 {
		t.Fatalf("unexpected web preview.list: %+v", webListOut)
	}
	if strings.Contains(string(webListRaw), fx.wsDir) || strings.Contains(string(webListRaw), fx.vroot) {
		t.Fatalf("web preview.list leaked host path: %s", webListRaw)
	}
	var cardRef, stockRef string
	for _, f := range webListOut.Files {
		switch f.RelPath {
		case "web/card.html":
			cardRef = f.FileRef
		case "stock.js":
			stockRef = f.FileRef
		}
	}
	var cardBuf strings.Builder
	var offset uint64
	for pages := 0; pages < 10; pages++ {
		readResp, readRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewRead, map[string]any{
			"expected_backend_instance_id": fx.svc.InstanceID(),
			"task_id":                      done.TaskID,
			"expected_run":                 runID,
			"apply_id":                     retest1.Binding.ApplyID,
			"file_ref":                     cardRef,
			"offset":                       offset,
			"max_bytes":                    24,
		}, nil)
		if readResp.StatusCode != http.StatusOK {
			t.Fatalf("paired web preview.read page %d failed: %d body=%s", pages, readResp.StatusCode, readRaw)
		}
		var pageOut uiprotocol.TaskDeliveryPreviewReadOut
		if err := uiprotocol.DecodeStrict(readRaw, &pageOut); err != nil {
			t.Fatalf("decode web preview.read: %v", err)
		}
		cardBuf.WriteString(pageOut.Data)
		if pageOut.EOF {
			break
		}
		offset = pageOut.NextOffset
	}
	if cardBuf.String() != cardHTML {
		t.Fatalf("web paged preview.read card mismatch: got=%q want=%q", cardBuf.String(), cardHTML)
	}
	stockResp, stockRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewRead, map[string]any{
		"expected_backend_instance_id": fx.svc.InstanceID(),
		"task_id":                      done.TaskID,
		"expected_run":                 runID,
		"apply_id":                     retest1.Binding.ApplyID,
		"file_ref":                     stockRef,
		"offset":                       0,
		"max_bytes":                    1024,
	}, nil)
	if stockResp.StatusCode != http.StatusOK {
		t.Fatalf("paired web preview.read stock.js failed: %d body=%s", stockResp.StatusCode, stockRaw)
	}
	var stockReadOut uiprotocol.TaskDeliveryPreviewReadOut
	if err := uiprotocol.DecodeStrict(stockRaw, &stockReadOut); err != nil || stockReadOut.Data != stockFixed {
		t.Fatalf("web preview.read stock.js mismatch: err=%v out=%+v", err, stockReadOut)
	}
	if fx.dockerRunCount(t) != countAfterFirstRetest {
		t.Fatalf("web preview must not trigger docker rerun: want=%d got=%d", countAfterFirstRetest, fx.dockerRunCount(t))
	}

	// 宿主绝未执行任何工程内脚本，且原工程丝毫未改！
	if _, err := os.Stat(hostTrapMarker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("host executed user project script! marker stat err=%v", err)
	}
	origStock, err := os.ReadFile(filepath.Join(fx.wsDir, "stock.js"))
	if err != nil || string(origStock) != stockBase {
		t.Fatalf("original source repo mutated: err=%v got=%q", err, origStock)
	}

	// 6. 无任务运行时后台：capabilities.unavailable 必须如实列出全部 3 个交付复测/预览函数，调用返回 403 CapabilityUnavailable。
	noRT := newWebTestServer(t)
	noRT.open()
	noRTCookie, noRTSess, _, _ := noRT.session(nil)
	noRTCapResp, noRTCapRaw := noRT.callWebAPI(noRTCookie, noRTSess.CSRF, uiprotocol.FuncCapabilitiesGet, nil, nil)
	if noRTCapResp.StatusCode != http.StatusOK {
		t.Fatalf("no-runtime web capabilities failed: %d body=%s", noRTCapResp.StatusCode, noRTCapRaw)
	}
	var noRTCaps uiprotocol.CapabilitiesOut
	if err := uiprotocol.DecodeStrict(noRTCapRaw, &noRTCaps); err != nil {
		t.Fatal(err)
	}
	unavail := map[string]bool{}
	for _, u := range noRTCaps.Unavailable {
		unavail[u.FuncName] = true
	}
	for _, fn := range uiprotocol.TaskDeliveryFunctions {
		wantWeb := fn != uiprotocol.FuncTasksCandidateExport
		if unavail[fn] != wantWeb || slices.Contains(noRTCaps.Functions, fn) != wantWeb {
			t.Fatalf("unexpected no-runtime web capabilities.unavailable for %s: %v", fn, unavail[fn])
		}
		args := map[string]any{
			"task_id":      done.TaskID,
			"expected_run": runID,
		}
		if fn == uiprotocol.FuncTasksDeliveryPreviewRead {
			args["file_ref"] = cardRef
		}
		resp, raw := noRT.callWebAPI(noRTCookie, noRTSess.CSRF, fn, args, nil)
		if wantWeb {
			requireDeliveryRawProblem(t, resp.StatusCode, raw, http.StatusForbidden, uiprotocol.CodeCapabilityUnavailable)
		} else {
			requireDeliveryRawProblem(t, resp.StatusCode, raw, http.StatusForbidden, uiprotocol.CodeAccessDenied)
		}
	}
}

// TestCodingDeliveryRouteSecurityRejectionsNativeAndWeb 全面验证正式 /api/func_routes 与真实配对 /web/api
// 在版本、请求来源、认证/CSRF、实例、同工程、验收器登记、套件撤权、旧目标切换、过期运行、路径伪造、
// 过期 apply_id、错摘要、篡改、原工程/测试树漂移、未核验候选与有界重放上限上的完整拒绝边界。
func TestCodingDeliveryRouteSecurityRejectionsNativeAndWeb(t *testing.T) {
	ctx := context.Background()
	const stockBase = "module.exports = function stockStatus(n) { return 'ok'; };\n"
	const stockFixed = "module.exports = function stockStatus(n) { return n < 5 ? 'low' : 'ok'; };\n"
	const stockBuggy = "module.exports = function stockStatus(n) { return n === 4 ? 'low' : 'ok'; };\n"
	const cardHTML = "<article class='sku-card'><h1>安全边界商品卡</h1></article>\n"

	var execMode atomic.Int32 // 0=fixed, 1=buggy, 2=oob
	fx := newDeliveryBackendFixture(
		t,
		"stock.js",
		map[string]string{
			"stock.js":      stockBase,
			"web/card.html": cardHTML,
		},
		"n < 5",
		[]runmodel.VerifierCheck{{Name: "stock-4", Args: []string{"4"}}},
		func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
			switch execMode.Load() {
			case 1:
				return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(stockBuggy), 0o600)
			case 2:
				if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(stockFixed), 0o600); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "outside.txt"), []byte("oob\n"), 0o600)
			default:
				return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(stockFixed), 0o600)
			}
		},
	)

	goalA, doneA := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "主交付任务A", "完成安全边界主交付 A", "sec-a", taskruntime.StageSucceeded)
	runA := doneA.Runs[0].Run
	candA := doneA.Artifacts[0].CandidateID
	patchA := doneA.Artifacts[0].PatchDigest

	// 另准备一个正常任务 B，用于跨任务/跨目标/跨 apply_id 拒绝验证。
	_, doneB := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-b", "对照任务B", "完成对照任务 B", "sec-b", taskruntime.StageSucceeded)
	runB := doneB.Runs[0].Run

	fx.web.open()
	cookie, sess, _, _ := fx.web.session(nil)

	// 先完成任务 A 与 B 的首次合法复测，拿到真实的 apply_id 与 file_ref。
	retestA, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
		TaskID:      doneA.TaskID,
		ExpectedRun: runA,
	})
	if err != nil || retestA.Verdict != string(runmodel.VerdictVerified) {
		t.Fatalf("Task A initial retest failed: out=%+v err=%v", retestA, err)
	}
	retestB, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
		TaskID:      doneB.TaskID,
		ExpectedRun: runB,
	})
	if err != nil || retestB.Verdict != string(runmodel.VerdictVerified) {
		t.Fatalf("Task B initial retest failed: out=%+v err=%v", retestB, err)
	}
	listA, err := fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
		TaskID:      doneA.TaskID,
		ExpectedRun: runA,
		ApplyID:     retestA.Binding.ApplyID,
	})
	if err != nil || len(listA.Files) == 0 {
		t.Fatalf("Task A initial preview list failed: out=%+v err=%v", listA, err)
	}
	var cardRefA string
	for _, f := range listA.Files {
		if f.RelPath == "web/card.html" {
			cardRefA = f.FileRef
		}
	}
	if cardRefA == "" {
		t.Fatalf("missing cardRefA in %+v", listA.Files)
	}

	// 1. 版本门禁：/api/func_routes 缺修订头（旧修订 1）、错修订头、错 api_version；/web/api 修订 1/3 均返回 400 VersionUnsupported。
	t.Run("version_and_revision_guards", func(t *testing.T) {
		for _, fn := range uiprotocol.TaskDeliveryFunctions {
			fields := map[string]any{
				"task_id":      doneA.TaskID,
				"expected_run": runA,
				"apply_id":     retestA.Binding.ApplyID,
			}
			if fn == uiprotocol.FuncTasksDeliveryPreviewRead {
				fields["file_ref"] = cardRefA
			}
			argsRaw := makeDeliveryArgsJSON(t, fields)
			// 省略 Teda-UI-Revision -> 旧视图被拒绝 400 VersionUnsupported。
			st, raw := postDeliveryFuncRoute(t, fx.web.origin, fx.token, fn, argsRaw, nil, "")
			requireDeliveryRawProblem(t, st, raw, http.StatusBadRequest, uiprotocol.CodeVersionUnsupported)
			// 非法 Teda-UI-Revision: 1 / 3 -> 400 VersionUnsupported。
			for _, badRev := range []string{"1", "3"} {
				st, raw = postDeliveryFuncRoute(t, fx.web.origin, fx.token, fn, argsRaw, http.Header{uiprotocol.UIRevisionHeader: {badRev}}, "")
				requireDeliveryRawProblem(t, st, raw, http.StatusBadRequest, uiprotocol.CodeVersionUnsupported)
				webResp, webRaw := fx.web.callWebAPI(cookie, sess.CSRF, fn, fields, http.Header{uiprotocol.UIRevisionHeader: {badRev}})
				requireDeliveryRawProblem(t, webResp.StatusCode, webRaw, http.StatusBadRequest, uiprotocol.CodeVersionUnsupported)
			}
			// 错误 api_version: "2" -> 400 VersionUnsupported。
			badVerArgs, _ := json.Marshal(map[string]any{
				"api_version":  "2",
				"request_id":   "req-bad-api-ver",
				"task_id":      doneA.TaskID,
				"expected_run": runA,
			})
			st, raw = postDeliveryFuncRoute(t, fx.web.origin, fx.token, fn, badVerArgs, http.Header{uiprotocol.UIRevisionHeader: {uiprotocol.UIRevisionCurrent}}, "")
			requireDeliveryRawProblem(t, st, raw, http.StatusBadRequest, uiprotocol.CodeVersionUnsupported)
		}
	})

	// 2. 请求来源、原生鉴权、网页配对会话、CSRF、外实例 Cookie 与注销失效。
	t.Run("origin_auth_csrf_and_session_guards", func(t *testing.T) {
		argsRaw := makeDeliveryArgsJSON(t, map[string]any{
			"task_id":      doneA.TaskID,
			"expected_run": runA,
			"apply_id":     retestA.Binding.ApplyID,
		})
		// /api/func_routes: 错 token -> 401；未获准 Origin -> 403；非回环 Host -> 403。
		st, raw := postDeliveryFuncRoute(t, fx.web.origin, "wrong-token", uiprotocol.FuncTasksDeliveryRetest, argsRaw, http.Header{uiprotocol.UIRevisionHeader: {uiprotocol.UIRevisionCurrent}}, "")
		requireDeliveryRawProblem(t, st, raw, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated)
		st, raw = postDeliveryFuncRoute(t, fx.web.origin, fx.token, uiprotocol.FuncTasksDeliveryRetest, argsRaw, http.Header{
			uiprotocol.UIRevisionHeader: {uiprotocol.UIRevisionCurrent},
			"Origin":                    {"http://evil.example"},
		}, "")
		requireDeliveryRawProblem(t, st, raw, http.StatusForbidden, uiprotocol.CodeAccessDenied)
		st, raw = postDeliveryFuncRoute(t, fx.web.origin, fx.token, uiprotocol.FuncTasksDeliveryRetest, argsRaw, http.Header{
			uiprotocol.UIRevisionHeader: {uiprotocol.UIRevisionCurrent},
		}, "evil.example:8080")
		requireDeliveryRawProblem(t, st, raw, http.StatusForbidden, uiprotocol.CodeAccessDenied)

		// /web/api: 未配对（无 Cookie）-> 401；跨源 Origin -> 403；缺/错 CSRF -> 403；旧实例 Cookie -> 409 BackendChanged。
		webBody, _ := json.Marshal(map[string]any{
			"func_name": uiprotocol.FuncTasksDeliveryPreviewList,
			"func_args": json.RawMessage(argsRaw),
		})
		resp, raw := fx.web.do(http.MethodPost, "/web/api", string(webBody), http.Header{
			"Content-Type":   {"application/json"},
			"Origin":         {fx.web.origin},
			"Sec-Fetch-Site": {"same-origin"},
			WebCSRFHeader:    {sess.CSRF},
		}, "")
		requireDeliveryRawProblem(t, resp.StatusCode, raw, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated)

		resp, raw = fx.web.do(http.MethodPost, "/web/api", string(webBody), http.Header{
			"Content-Type":   {"application/json"},
			"Origin":         {"http://evil.example"},
			"Sec-Fetch-Site": {"cross-site"},
			"Cookie":         {cookie.Name + "=" + cookie.Value},
			WebCSRFHeader:    {sess.CSRF},
		}, "")
		requireDeliveryRawProblem(t, resp.StatusCode, raw, http.StatusForbidden, uiprotocol.CodeAccessDenied)

		resp, raw = fx.web.do(http.MethodPost, "/web/api", string(webBody), http.Header{
			"Content-Type":   {"application/json"},
			"Origin":         {fx.web.origin},
			"Sec-Fetch-Site": {"same-origin"},
			"Cookie":         {cookie.Name + "=" + cookie.Value},
			WebCSRFHeader:    {"wrong-csrf-token"},
		}, "")
		requireDeliveryRawProblem(t, resp.StatusCode, raw, http.StatusForbidden, uiprotocol.CodeAccessDenied)

		resp, raw = fx.web.do(http.MethodPost, "/web/api", string(webBody), http.Header{
			"Content-Type":   {"application/json"},
			"Origin":         {fx.web.origin},
			"Sec-Fetch-Site": {"same-origin"},
			"Cookie":         {webCookiePrefix + "b-foreign-old-instance=stale-val"},
			WebCSRFHeader:    {sess.CSRF},
		}, "")
		requireDeliveryRawProblem(t, resp.StatusCode, raw, http.StatusConflict, uiprotocol.CodeBackendChanged)

		// 独立配对一会话并注销后，再用该会话访问 delivery 接口立即返回 401 Unauthenticated。
		fx.web.open()
		tmpCookie, tmpSess, _, _ := fx.web.session(nil)
		logoutResp, _ := fx.web.do(http.MethodPost, "/web/logout", "{}", http.Header{
			"Content-Type":   {"application/json"},
			"Origin":         {fx.web.origin},
			"Sec-Fetch-Site": {"same-origin"},
			"Cookie":         {tmpCookie.Name + "=" + tmpCookie.Value},
			WebCSRFHeader:    {tmpSess.CSRF},
		}, "")
		if logoutResp.StatusCode != http.StatusOK {
			t.Fatalf("web logout failed: %d", logoutResp.StatusCode)
		}
		afterLogoutResp, afterLogoutRaw := fx.web.callWebAPI(tmpCookie, tmpSess.CSRF, uiprotocol.FuncTasksDeliveryPreviewList, map[string]any{
			"task_id":      doneA.TaskID,
			"expected_run": runA,
		}, nil)
		requireDeliveryRawProblem(t, afterLogoutResp.StatusCode, afterLogoutRaw, http.StatusUnauthorized, uiprotocol.CodeUnauthenticated)
	})

	// 3. 实例错配、路径伪造、过期/跨任务 apply_id 与错摘要（双通道校验）。
	t.Run("instance_path_forgery_stale_apply_id_and_wrong_digests", func(t *testing.T) {
		beforeDocker := fx.dockerRunCount(t)

		// 错实例 ID -> 409 BackendChanged。
		_, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			ExpectedBackendInstanceID: "b-stale-instance-id",
			TaskID:                    doneA.TaskID,
			ExpectedRun:               runA,
		})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeBackendChanged)
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
			ExpectedBackendInstanceID: "b-stale-instance-id",
			TaskID:                    doneA.TaskID,
			ExpectedRun:               runA,
		})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeBackendChanged)
		webWrongInstResp, webWrongInstRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewRead, map[string]any{
			"expected_backend_instance_id": "b-stale-instance-id",
			"task_id":                      doneA.TaskID,
			"expected_run":                 runA,
			"file_ref":                     cardRefA,
		}, nil)
		requireDeliveryRawProblem(t, webWrongInstResp.StatusCode, webWrongInstRaw, http.StatusConflict, uiprotocol.CodeBackendChanged)

		// 路径/命令伪造字段 -> 400 InvalidArgument；raw path in file_ref / apply_id -> 400 InvalidArgument。
		for _, badField := range []string{"path", "rel_path", "root", "source_root", "dir", "argv", "image"} {
			for _, fn := range uiprotocol.TaskDeliveryFunctions {
				payload := map[string]any{
					"task_id":      doneA.TaskID,
					"expected_run": runA,
					badField:       "/etc/passwd",
				}
				if fn == uiprotocol.FuncTasksDeliveryPreviewRead {
					payload["file_ref"] = cardRefA
				}
				st, raw := postDeliveryFuncRoute(t, fx.web.origin, fx.token, fn, makeDeliveryArgsJSON(t, payload), http.Header{uiprotocol.UIRevisionHeader: {uiprotocol.UIRevisionCurrent}}, "")
				requireDeliveryRawProblem(t, st, raw, http.StatusBadRequest, uiprotocol.CodeInvalidArgument)
				wResp, wRaw := fx.web.callWebAPI(cookie, sess.CSRF, fn, payload, nil)
				if fn == uiprotocol.FuncTasksCandidateExport {
					requireDeliveryRawProblem(t, wResp.StatusCode, wRaw, http.StatusForbidden, uiprotocol.CodeAccessDenied)
				} else {
					requireDeliveryRawProblem(t, wResp.StatusCode, wRaw, http.StatusBadRequest, uiprotocol.CodeInvalidArgument)
				}
			}
		}
		for _, badRef := range []string{"../etc/passwd", "web/card.html", "/etc/passwd"} {
			_, err := fx.cli.ReadTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewReadArgs{
				TaskID:      doneA.TaskID,
				ExpectedRun: runA,
				ApplyID:     retestA.Binding.ApplyID,
				FileRef:     badRef,
			})
			requireDeliveryClientErr(t, err, http.StatusBadRequest, uiprotocol.CodeInvalidArgument)
		}
		for _, badApply := range []string{"apply-../escape", "/tmp/x", "APPLY-UPPER", "bad"} {
			_, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
				TaskID:      doneA.TaskID,
				ExpectedRun: runA,
				ApplyID:     badApply,
			})
			requireDeliveryClientErr(t, err, http.StatusBadRequest, uiprotocol.CodeInvalidArgument)
		}

		// 过期 / 伪造 / 跨任务 apply_id -> 409 RevisionMismatch，绝不在磁盘建目录！
		for _, staleApply := range []string{"apply-0000000000000000", retestB.Binding.ApplyID} {
			_, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
				TaskID:      doneA.TaskID,
				ExpectedRun: runA,
				ApplyID:     staleApply,
			})
			requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)
			_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
				TaskID:      doneA.TaskID,
				ExpectedRun: runA,
				ApplyID:     staleApply,
			})
			requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)
			wResp, wRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewRead, map[string]any{
				"task_id":      doneA.TaskID,
				"expected_run": runA,
				"apply_id":     staleApply,
				"file_ref":     cardRefA,
			}, nil)
			requireDeliveryRawProblem(t, wResp.StatusCode, wRaw, http.StatusConflict, uiprotocol.CodeRevisionMismatch)

			forgedDir := filepath.Join(fx.vroot, "tasks", doneA.TaskID, runA, "delivery", staleApply)
			if _, statErr := os.Stat(forgedDir); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("stale/forged apply_id %q must not create dir on disk, err=%v", staleApply, statErr)
			}
		}

		// 错摘要 / 错候选 / 错工程引用 / 错目标引用 -> 409 RevisionMismatch。
		wrongCases := []struct {
			name string
			args uiprotocol.TaskDeliveryRetestArgs
		}{
			{"wrong_candidate", uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA, ExpectedCandidateID: "cand-" + strings.Repeat("f", 32)}},
			{"wrong_patch_digest", uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA, ExpectedPatchDigest: strings.Repeat("0", 64)}},
			{"wrong_verifier_digest", uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA, ExpectedVerifierDigest: "wrong-verifier-digest"}},
			{"wrong_workspace_ref", uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA, ExpectedWorkspaceRef: "ws-other"}},
			{"wrong_goal_id", uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA, ExpectedGoalID: "goal_other"}},
		}
		for _, tc := range wrongCases {
			_, err := fx.cli.VerifyTaskDelivery(ctx, tc.args)
			requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)
		}
		if fx.dockerRunCount(t) != beforeDocker {
			t.Fatalf("rejected calls must not invoke docker: before=%d after=%d", beforeDocker, fx.dockerRunCount(t))
		}
	})

	// 4. 同工程与验收器登记核对：另一工程根目录或不同验收器摘要的后台必须拒绝 409 RegistrationChanged。
	t.Run("cross_workspace_and_verifier_registration_rejected", func(t *testing.T) {
		otherWS := t.TempDir()
		otherSvc, err := New(Config{
			Workspace: otherWS,
			StateDir:  fx.stateDir,
			Token:     fx.token,
			Tasks: &TasksConfig{
				Runtime:   fx.rt,
				Artifacts: fx.store,
				Workspaces: []TaskWorkspace{{
					Ref: "ws-other", Label: "另一工程", Root: otherWS, VerifierRefs: []string{"v-delivery"},
				}},
				Verifiers: []TaskVerifier{{
					Ref: "v-delivery", Label: "固定验收器", Profile: fx.verProf, WorkspaceRefs: []string{"ws-other"},
				}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer otherSvc.Close()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: otherSvc.Handler(HandlerOptions{Address: ln.Addr().String()})}
		go func() { _ = srv.Serve(ln) }()
		defer func() { _ = srv.Close() }()
		otherCli, err := uiclient.New(uiclient.Config{URL: "http://" + ln.Addr().String(), Token: fx.token, InstanceID: otherSvc.InstanceID()})
		if err != nil {
			t.Fatal(err)
		}
		_, err = otherCli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRegistrationChanged)
		_, err = otherCli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{TaskID: doneA.TaskID, ExpectedRun: runA})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRegistrationChanged)

		// 同工程但验收器登记摘要变更 -> 409 RegistrationChanged。
		driftedVer := fx.verProf
		driftedVer.Digest = strings.Repeat("d", 64)
		verSvc, err := New(Config{
			Workspace: fx.wsDir,
			StateDir:  fx.stateDir,
			Token:     fx.token,
			Tasks: &TasksConfig{
				Runtime:   fx.rt,
				Artifacts: fx.store,
				Workspaces: []TaskWorkspace{{
					Ref: "ws-target", Label: "目标工程", Root: fx.wsDir, VerifierRefs: []string{"v-delivery"},
				}},
				Verifiers: []TaskVerifier{{
					Ref: "v-delivery", Label: "已改验收器", Profile: driftedVer, WorkspaceRefs: []string{"ws-target"},
				}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer verSvc.Close()
		ln2, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv2 := &http.Server{Handler: verSvc.Handler(HandlerOptions{Address: ln2.Addr().String()})}
		go func() { _ = srv2.Serve(ln2) }()
		defer func() { _ = srv2.Close() }()
		verCli, err := uiclient.New(uiclient.Config{URL: "http://" + ln2.Addr().String(), Token: fx.token, InstanceID: verSvc.InstanceID()})
		if err != nil {
			t.Fatal(err)
		}
		_, err = verCli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRegistrationChanged)
		_, err = verCli.ReadTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewReadArgs{TaskID: doneA.TaskID, ExpectedRun: runA, FileRef: cardRefA})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRegistrationChanged)
	})

	// 5. 套件撤权（越权）：撤销 teda/coding 授权后 3 个方法在原生与网页均返回 403 AccessDenied。
	t.Run("coding_suite_revocation_rejected", func(t *testing.T) {
		setCodingAccess(t, fx.svc, false)
		t.Cleanup(func() { setCodingAccess(t, fx.svc, true) })

		_, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA})
		requireDeliveryClientErr(t, err, http.StatusForbidden, uiprotocol.CodeAccessDenied)
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{TaskID: doneA.TaskID, ExpectedRun: runA})
		requireDeliveryClientErr(t, err, http.StatusForbidden, uiprotocol.CodeAccessDenied)
		wResp, wRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewRead, map[string]any{
			"task_id":      doneA.TaskID,
			"expected_run": runA,
			"apply_id":     retestA.Binding.ApplyID,
			"file_ref":     cardRefA,
		}, nil)
		requireDeliveryRawProblem(t, wResp.StatusCode, wRaw, http.StatusForbidden, uiprotocol.CodeAccessDenied)
	})

	// 6. 旧目标切换：暂停、修订目标规格、切新任务、切换套件、撤回交付、取消目标全部拒绝旧候选！
	t.Run("old_goal_switch_edit_supersede_withdraw_and_cancel_rejected", func(t *testing.T) {
		st, prob := fx.svc.openBoardStore()
		if prob != nil {
			t.Fatalf("openBoardStore: %+v", prob)
		}

		// 6a. 暂停目标 -> 409 InvalidState；恢复后恢复可用。
		gNow, err := st.GetGoal(goalA.ID)
		if err != nil {
			t.Fatal(err)
		}
		paused, _, err := st.PauseGoal(goalbook.TransitionInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "sec-pause-a", ExpectedRevision: gNow.Revision},
			GoalID:      goalA.ID,
			Reason:      "暂停检查",
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{TaskID: doneA.TaskID, ExpectedRun: runA})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
		if _, _, err := st.ResumeGoal(goalbook.TransitionInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "sec-resume-a", ExpectedRevision: paused.Revision},
			GoalID:      goalA.ID,
		}); err != nil {
			t.Fatal(err)
		}

		// 6b. 修订目标正文（旧目标切换为新规格）-> 409 RevisionMismatch！
		gEdit, doneEdit := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "待修订目标", "旧目标规格正文", "sec-edit", taskruntime.StageSucceeded)
		curEdit, err := st.GetGoal(gEdit.ID)
		if err != nil {
			t.Fatal(err)
		}
		newObj := "已切换为全新的目标规格正文"
		if _, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "sec-update-obj", ExpectedRevision: curEdit.Revision},
			GoalID:      gEdit.ID,
			Objective:   &newObj,
		}); err != nil {
			t.Fatal(err)
		}
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneEdit.TaskID, ExpectedRun: doneEdit.Runs[0].Run})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)
		wResp, wRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewList, map[string]any{
			"task_id":      doneEdit.TaskID,
			"expected_run": doneEdit.Runs[0].Run,
		}, nil)
		requireDeliveryRawProblem(t, wResp.StatusCode, wRaw, http.StatusConflict, uiprotocol.CodeRevisionMismatch)

		// 6c. 目标切换到更新的任务（LinkTask 指向新任务）-> 旧任务 409 RevisionMismatch！
		gSwitch, doneSwitch := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "待切任务目标", "目标将切换到新任务", "sec-switch", taskruntime.StageSucceeded)
		curSwitch, err := st.GetGoal(gSwitch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.LinkTask(goalbook.LinkTaskInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "sec-link-newer", ExpectedRevision: curSwitch.Revision},
			GoalID:      gSwitch.ID,
			TaskID:      doneB.TaskID,
			Agent:       "agent-b",
		}); err != nil {
			t.Fatal(err)
		}
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneSwitch.TaskID, ExpectedRun: doneSwitch.Runs[0].Run})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{TaskID: doneSwitch.TaskID, ExpectedRun: doneSwitch.Runs[0].Run})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)

		// 6d. 目标切换套件（不再绑定 teda/coding）-> 409 InvalidState！
		gSuite, doneSuite := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "待切套件目标", "目标将切换绑定套件", "sec-suite", taskruntime.StageSucceeded)
		curSuite, err := st.GetGoal(gSuite.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "sec-switch-suite", ExpectedRevision: curSuite.Revision},
			GoalID:      gSuite.ID,
			Suite:       &goalbook.SuiteBinding{SuiteID: "teda/presales", SuiteRevision: "1"},
		}); err != nil {
			t.Fatal(err)
		}
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneSuite.TaskID, ExpectedRun: doneSuite.Runs[0].Run})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)

		// 6e. 撤回交付 -> 409 InvalidState！
		gWithdraw, doneWithdraw := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "待撤回交付目标", "交付后显式撤回", "sec-withdraw", taskruntime.StageSucceeded)
		_ = callOK[uiprotocol.TaskDetailOut](t, fx.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: doneWithdraw.TaskID})
		curWithdraw, err := st.GetGoal(gWithdraw.ID)
		if err != nil || len(curWithdraw.Deliveries) == 0 {
			t.Fatalf("expected synced delivery before withdraw: err=%v goal=%+v", err, curWithdraw)
		}
		if _, _, err := st.WithdrawDelivery(goalbook.WithdrawDeliveryInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "sec-withdraw-dlv", ExpectedRevision: curWithdraw.Revision},
			GoalID:      gWithdraw.ID,
			DeliveryID:  curWithdraw.Deliveries[0].ID,
			Reason:      "撤回旧交付",
		}); err != nil {
			t.Fatal(err)
		}
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneWithdraw.TaskID, ExpectedRun: doneWithdraw.Runs[0].Run})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{TaskID: doneWithdraw.TaskID, ExpectedRun: doneWithdraw.Runs[0].Run})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)

		// 6f. 取消目标 -> 409 InvalidState！
		gCancel, doneCancel := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "待取消目标", "取消目标后拒绝预览与复测", "sec-cancel", taskruntime.StageSucceeded)
		curCancel, err := st.GetGoal(gCancel.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.CancelGoal(goalbook.TransitionInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "sec-cancel-goal", ExpectedRevision: curCancel.Revision},
			GoalID:      gCancel.ID,
			Reason:      "用户取消",
		}); err != nil {
			t.Fatal(err)
		}
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneCancel.TaskID, ExpectedRun: doneCancel.Runs[0].Run})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{TaskID: doneCancel.TaskID, ExpectedRun: doneCancel.Runs[0].Run})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
	})

	// 7. 过期运行：run1 验收失败后 retry 产生 run2 通过 -> run1 在 3 个接口一律 409 RevisionMismatch，run2 正常通过。
	t.Run("stale_run_after_retry_rejected", func(t *testing.T) {
		execMode.Store(1) // 首次执行产出 buggy 实现 -> verification_failed
		gRetry, failed1 := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "过期运行测试", "重试后旧运行应拒绝", "sec-retry", taskruntime.StageVerificationFail)
		run1 := failed1.Runs[0].Run
		// run1 未获准：3 个接口返回 409 InvalidState。
		_, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: failed1.TaskID, ExpectedRun: run1})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{TaskID: failed1.TaskID, ExpectedRun: run1})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)

		// 重试产出 run2 正确实现 -> succeeded。
		execMode.Store(0)
		callOK[uiprotocol.TaskDetailOut](t, fx.cli, uiprotocol.FuncTasksRetry, uiprotocol.TasksRetryArgs{
			ExpectedBackendInstanceID: fx.svc.InstanceID(),
			CommandID:                 "sec-retry-2",
			TaskID:                    failed1.TaskID,
			ExpectedRevision:          failed1.Revision,
		})
		wait2 := waitCodingTaskState(t, fx.cli, failed1.TaskID, func(d uiprotocol.TaskDetailOut) bool {
			return len(d.Pending) == 1 && d.Pending[0].Run != run1
		})
		callOK[uiprotocol.TaskDetailOut](t, fx.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
			ExpectedBackendInstanceID: fx.svc.InstanceID(),
			CommandID:                 "sec-retry-approve-2",
			TaskID:                    failed1.TaskID,
			Run:                       wait2.Pending[0].Run,
			GrantEpoch:                wait2.Pending[0].GrantEpoch,
			PermissionRef:             wait2.Pending[0].PermissionRef,
			OptionID:                  uiprotocol.TaskPermissionAllowOnce,
			ExpectedRevision:          wait2.Revision,
		})
		done2 := waitCodingTaskState(t, fx.cli, failed1.TaskID, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StageSucceeded)
		})
		run2 := done2.Runs[0].Run
		if run2 == run1 {
			t.Fatalf("expected distinct run2 after retry")
		}

		// 旧 run1 全部拒绝 409 RevisionMismatch！
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: done2.TaskID, ExpectedRun: run1, ExpectedGoalID: gRetry.ID})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{TaskID: done2.TaskID, ExpectedRun: run1, ExpectedGoalID: gRetry.ID})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)
		wResp, wRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewRead, map[string]any{
			"task_id":      done2.TaskID,
			"expected_run": run1,
			"file_ref":     cardRefA,
		}, nil)
		requireDeliveryRawProblem(t, wResp.StatusCode, wRaw, http.StatusConflict, uiprotocol.CodeRevisionMismatch)

		// 新 run2 通过！
		ret2, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: done2.TaskID, ExpectedRun: run2, ExpectedGoalID: gRetry.ID})
		if err != nil || ret2.Verdict != string(runmodel.VerdictVerified) {
			t.Fatalf("run2 retest should succeed: out=%+v err=%v", ret2, err)
		}
	})

	// 8. 越界候选与未获准候选经 /web/api 与 /api/func_routes 均拒绝 409 InvalidState。
	t.Run("oob_candidate_rejected_via_routes", func(t *testing.T) {
		execMode.Store(2)
		t.Cleanup(func() { execMode.Store(0) })
		_, failedOOB := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "越界路由拒绝", "越界修改路由测试", "sec-oob", taskruntime.StageFailed)
		before := fx.dockerRunCount(t)
		_, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: failedOOB.TaskID, ExpectedRun: failedOOB.Runs[0].Run})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
		wResp, wRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewList, map[string]any{
			"task_id":      failedOOB.TaskID,
			"expected_run": failedOOB.Runs[0].Run,
		}, nil)
		requireDeliveryRawProblem(t, wResp.StatusCode, wRaw, http.StatusConflict, uiprotocol.CodeInvalidState)
		if fx.dockerRunCount(t) != before {
			t.Fatalf("oob candidate rejection must not run docker")
		}
	})

	// 9. 独立复测失败时禁止预览该未核验 apply_id；同一失败命令只执行一次，重复调用返回持久回执，
	// Docker 计数零增长，且不再有固定次数导致的永久拒绝。
	t.Run("failed_retest_blocks_preview_and_replays_without_cap", func(t *testing.T) {
		execMode.Store(0)
		_, doneCap := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "失败复测幂等", "验证失败复测禁止预览且同一命令不重放", "sec-cap", taskruntime.StageSucceeded)
		runCap := doneCap.Runs[0].Run

		// 令后续独立复测容器返回检查失败（模拟复测不通过）。
		if err := os.WriteFile(fx.dockerFailFlagFile, []byte("fail"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(fx.dockerFailFlagFile) })

		out1, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneCap.TaskID, ExpectedRun: runCap})
		if err != nil || out1.Verdict != string(runmodel.VerdictRejected) {
			t.Fatalf("expected rejected retest #1, out=%+v err=%v", out1, err)
		}
		// 复测未通过的 apply_id 绝不允许通过只读预览访问！
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
			TaskID:      doneCap.TaskID,
			ExpectedRun: runCap,
			ApplyID:     out1.Binding.ApplyID,
		})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
		wResp, wRaw := fx.web.callWebAPI(cookie, sess.CSRF, uiprotocol.FuncTasksDeliveryPreviewRead, map[string]any{
			"task_id":      doneCap.TaskID,
			"expected_run": runCap,
			"apply_id":     out1.Binding.ApplyID,
			"file_ref":     cardRefA,
		}, nil)
		requireDeliveryRawProblem(t, wResp.StatusCode, wRaw, http.StatusConflict, uiprotocol.CodeInvalidState)

		countAfterFirst := fx.dockerRunCount(t)
		// 同一失败命令连续重放 4 次：返回同一失败报告，不再执行 Docker，也不因固定次数被拒绝。
		for i := 0; i < 4; i++ {
			outN, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneCap.TaskID, ExpectedRun: runCap})
			if err != nil {
				t.Fatalf("replayed failed retest #%d must not be rejected: %v", i, err)
			}
			if outN.Verdict != string(runmodel.VerdictRejected) || !outN.ReusedFrozenCopy || outN.ReportDigest != out1.ReportDigest {
				t.Fatalf("replayed failed retest #%d mismatch: %+v", i, outN)
			}
		}
		if fx.dockerRunCount(t) != countAfterFirst {
			t.Fatalf("failed replay must not invoke docker again: want=%d got=%d", countAfterFirst, fx.dockerRunCount(t))
		}

		// 清空回执缓存模拟回收或重启：仍从持久报告重放，不重跑，也不变成永久拒绝。
		deliveryRetests.mu.Lock()
		deliveryRetests.receipts = map[deliveryReceiptKey]deliveryRetestReceipt{}
		deliveryRetests.order = nil
		deliveryRetests.mu.Unlock()
		outReload, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneCap.TaskID, ExpectedRun: runCap})
		if err != nil || outReload.Verdict != string(runmodel.VerdictRejected) || !outReload.ReusedFrozenCopy || outReload.ReportDigest != out1.ReportDigest {
			t.Fatalf("persisted failed report replay mismatch: out=%+v err=%v", outReload, err)
		}
		if fx.dockerRunCount(t) != countAfterFirst {
			t.Fatalf("persisted failed replay must not invoke docker: want=%d got=%d", countAfterFirst, fx.dockerRunCount(t))
		}
		// 缓存回收后，未核验 apply_id 仍被预览拒绝。
		_, err = fx.cli.ListTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewListArgs{
			TaskID:      doneCap.TaskID,
			ExpectedRun: runCap,
			ApplyID:     out1.Binding.ApplyID,
		})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeInvalidState)
	})

	// 9b. 并发复测防重入：同一运行正在执行独立副本复测时，并发请求立即返回 409 Busy 且不产生二次执行。
	t.Run("concurrent_retest_rejected_busy_no_double_exec", func(t *testing.T) {
		execMode.Store(0)
		_, doneConc := submitAndApproveDeliveryCodingTask(t, fx, "p-agent-a", "并发复测隔离", "验证并发复测返回 Busy 不双跑", "sec-conc", taskruntime.StageSucceeded)
		runConc := doneConc.Runs[0].Run
		beforeConc := fx.dockerRunCount(t)

		holdFile := fx.dockerGatePrefix + ".hold"
		enteredFile := fx.dockerGatePrefix + ".entered"
		_ = os.Remove(enteredFile)
		if err := os.WriteFile(holdFile, []byte("hold"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Remove(holdFile)
			_ = os.Remove(enteredFile)
		})

		firstDone := make(chan struct {
			out uiprotocol.TaskDeliveryRetestOut
			err error
		}, 1)
		go func() {
			out, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneConc.TaskID, ExpectedRun: runConc})
			firstDone <- struct {
				out uiprotocol.TaskDeliveryRetestOut
				err error
			}{out: out, err: err}
		}()

		waitEntered := time.Now().Add(5 * time.Second)
		for time.Now().Before(waitEntered) {
			if _, err := os.Stat(enteredFile); err == nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if _, err := os.Stat(enteredFile); err != nil {
			_ = os.Remove(holdFile)
			t.Fatalf("first retest did not enter docker check in time: %v", err)
		}

		// 并发第 2 个请求立即收到 409 Busy。
		_, busyErr := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneConc.TaskID, ExpectedRun: runConc})
		requireDeliveryClientErr(t, busyErr, http.StatusConflict, uiprotocol.CodeBusy)

		// 放行第 1 个请求并确认总共只执行了 1 次复测检查。
		_ = os.Remove(holdFile)
		first := <-firstDone
		if first.err != nil || first.out.Verdict != string(runmodel.VerdictVerified) {
			t.Fatalf("first concurrent retest should succeed: out=%+v err=%v", first.out, first.err)
		}
		if fx.dockerRunCount(t) != beforeConc+1 {
			t.Fatalf("expected exactly 1 docker run across concurrent requests: before=%d after=%d", beforeConc, fx.dockerRunCount(t))
		}
	})

	// 9c. 同一运行复测超过 3 次全部成功；清空回执缓存后仍按持久报告重放且不触发新的容器执行；
	// 不同任务/运行的合法复测互不占用固定次数，全部成功。
	t.Run("same_run_over_three_retests_and_cache_recycle_never_replays", func(t *testing.T) {
		execMode.Store(0)
		before := fx.dockerRunCount(t)
		for i := 0; i < 5; i++ {
			out, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
				TaskID:          doneA.TaskID,
				ExpectedRun:     runA,
				ApplyID:         retestA.Binding.ApplyID,
				ReuseFrozenCopy: i%2 == 0,
			})
			if err != nil {
				t.Fatalf("same-run retest #%d must not be rejected: %v", i, err)
			}
			if out.Verdict != string(runmodel.VerdictVerified) || !out.ReusedFrozenCopy || out.ReportDigest != retestA.ReportDigest {
				t.Fatalf("same-run retest #%d mismatch: %+v", i, out)
			}
		}
		if fx.dockerRunCount(t) != before {
			t.Fatalf("same-run replays must not invoke docker: before=%d after=%d", before, fx.dockerRunCount(t))
		}

		// 模拟回执缓存回收：持久报告必须继续阻止重放副作用。
		deliveryRetests.mu.Lock()
		deliveryRetests.receipts = map[deliveryReceiptKey]deliveryRetestReceipt{}
		deliveryRetests.order = nil
		deliveryRetests.mu.Unlock()
		outReload, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:      doneA.TaskID,
			ExpectedRun: runA,
			ApplyID:     retestA.Binding.ApplyID,
		})
		if err != nil || outReload.Verdict != string(runmodel.VerdictVerified) || !outReload.ReusedFrozenCopy || outReload.ReportDigest != retestA.ReportDigest {
			t.Fatalf("persisted report replay mismatch: out=%+v err=%v", outReload, err)
		}
		// 另一个任务/运行（doneB）的合法复测同样成功，不受其他项目缓存回收影响。
		outB, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:      doneB.TaskID,
			ExpectedRun: runB,
		})
		if err != nil || outB.Verdict != string(runmodel.VerdictVerified) || outB.ReportDigest != retestB.ReportDigest {
			t.Fatalf("other project retest must still succeed: out=%+v err=%v", outB, err)
		}
		if fx.dockerRunCount(t) != before {
			t.Fatalf("cache recycle replays must not invoke docker: before=%d after=%d", before, fx.dockerRunCount(t))
		}
	})

	// 9d. 持久报告异常（篡改/旧版本）与未知收尾（副本目录被清理）必须拒绝且不重跑，
	// 也不影响其他任务的合法复测；报告恢复后可继续按回执重放。
	t.Run("abnormal_persisted_report_and_missing_copy_never_reexecute", func(t *testing.T) {
		execMode.Store(0)
		before := fx.dockerRunCount(t)
		reportPath := filepath.Join(fx.vroot, "tasks", doneB.TaskID, runB, "delivery", retestB.Binding.ApplyID, "delivery-report.json")
		originalReport, err := os.ReadFile(reportPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(reportPath, 0o600)
			_ = os.WriteFile(reportPath, originalReport, 0o400)
		})

		// 篡改报告：必须按完整性失败拒绝，且不得回退为重新执行容器检查。
		if err := os.Chmod(reportPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(reportPath, []byte(`{"apply_id":"forged","verdict":"verified"}`), 0o400); err != nil {
			t.Fatal(err)
		}
		deliveryRetests.mu.Lock()
		deliveryRetests.receipts = map[deliveryReceiptKey]deliveryRetestReceipt{}
		deliveryRetests.order = nil
		deliveryRetests.mu.Unlock()
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneB.TaskID, ExpectedRun: runB})
		requireDeliveryClientErr(t, err, http.StatusNotFound, uiprotocol.CodeEvidenceUnavailable)
		if fx.dockerRunCount(t) != before {
			t.Fatalf("tampered report must not invoke docker: before=%d after=%d", before, fx.dockerRunCount(t))
		}
		// 其他任务的合法复测不受影响。
		outA, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA})
		if err != nil || outA.Verdict != string(runmodel.VerdictVerified) || outA.ReportDigest != retestA.ReportDigest {
			t.Fatalf("other project retest must survive tampered report: out=%+v err=%v", outA, err)
		}

		// 恢复报告：缓存仍为空，按持久报告重放成功，不重跑。
		if err := os.Chmod(reportPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(reportPath, originalReport, 0o400); err != nil {
			t.Fatal(err)
		}
		outRestored, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneB.TaskID, ExpectedRun: runB})
		if err != nil || outRestored.Verdict != string(runmodel.VerdictVerified) || outRestored.ReportDigest != retestB.ReportDigest {
			t.Fatalf("restored report replay failed: out=%+v err=%v", outRestored, err)
		}
		if fx.dockerRunCount(t) != before {
			t.Fatalf("restored report replay must not invoke docker: before=%d after=%d", before, fx.dockerRunCount(t))
		}

		// 未知收尾：报告仍在但已封存副本被清理，必须拒绝且不得重新执行。
		appliedDir := filepath.Join(fx.vroot, "tasks", doneB.TaskID, runB, "delivery", retestB.Binding.ApplyID, "applied")
		if err := os.RemoveAll(appliedDir); err != nil {
			t.Fatal(err)
		}
		deliveryRetests.mu.Lock()
		deliveryRetests.receipts = map[deliveryReceiptKey]deliveryRetestReceipt{}
		deliveryRetests.order = nil
		deliveryRetests.mu.Unlock()
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneB.TaskID, ExpectedRun: runB})
		requireDeliveryClientErr(t, err, http.StatusNotFound, uiprotocol.CodeEvidenceUnavailable)
		if fx.dockerRunCount(t) != before {
			t.Fatalf("missing sealed copy must not invoke docker: before=%d after=%d", before, fx.dockerRunCount(t))
		}
		// 其他任务仍正常。
		outA2, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{TaskID: doneA.TaskID, ExpectedRun: runA})
		if err != nil || outA2.Verdict != string(runmodel.VerdictVerified) {
			t.Fatalf("other project retest must survive missing copy: out=%+v err=%v", outA2, err)
		}
	})

	// 10. 实时完整性与漂移防线：已缓存回执重放仍实时拦截副本篡改、测试树篡改与原工程漂移！
	t.Run("replay_live_detects_tamper_verifier_drift_and_source_drift", func(t *testing.T) {
		// 10a. 篡改已应用副本文件 -> 重放 retest 与 preview.read 均立即返回 404 EvidenceUnavailable。
		appliedCard := filepath.Join(fx.vroot, "tasks", doneA.TaskID, runA, "delivery", retestA.Binding.ApplyID, "applied", "web", "card.html")
		if err := os.WriteFile(appliedCard, []byte("<p>tampered</p>"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:          doneA.TaskID,
			ExpectedRun:     runA,
			ApplyID:         retestA.Binding.ApplyID,
			ReuseFrozenCopy: true,
		})
		requireDeliveryClientErr(t, err, http.StatusNotFound, uiprotocol.CodeEvidenceUnavailable)
		_, err = fx.cli.ReadTaskDeliveryPreview(ctx, uiprotocol.TaskDeliveryPreviewReadArgs{
			TaskID:      doneA.TaskID,
			ExpectedRun: runA,
			ApplyID:     retestA.Binding.ApplyID,
			FileRef:     cardRefA,
		})
		requireDeliveryClientErr(t, err, http.StatusNotFound, uiprotocol.CodeEvidenceUnavailable)
		// 还原副本文件以测下一项。
		if err := os.WriteFile(appliedCard, []byte(cardHTML), 0o600); err != nil {
			t.Fatal(err)
		}

		// 10b. 篡改验收器测试树 -> 重放 retest 立即返回 409 RevisionMismatch！
		checkPath := filepath.Join(fx.checksDir, "check.js")
		origCheck, err := os.ReadFile(checkPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(checkPath, []byte("// mutated check tree\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:              doneA.TaskID,
			ExpectedRun:         runA,
			ExpectedCandidateID: candA,
			ExpectedPatchDigest: patchA,
			ApplyID:             retestA.Binding.ApplyID,
			ReuseFrozenCopy:     true,
		})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)
		if err := os.WriteFile(checkPath, origCheck, 0o600); err != nil {
			t.Fatal(err)
		}

		// 10c. 原工程被外部修改 -> 重放 retest 立即返回 409 RevisionMismatch！
		if err := os.WriteFile(filepath.Join(fx.wsDir, "stock.js"), []byte("// external source mutation\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = fx.cli.VerifyTaskDelivery(ctx, uiprotocol.TaskDeliveryRetestArgs{
			TaskID:          doneA.TaskID,
			ExpectedRun:     runA,
			ApplyID:         retestA.Binding.ApplyID,
			ReuseFrozenCopy: true,
		})
		requireDeliveryClientErr(t, err, http.StatusConflict, uiprotocol.CodeRevisionMismatch)
	})
}

func TestDeliveryRetestReceiptCacheStaysBounded(t *testing.T) {
	store := &deliveryRetestStore{
		jobs:     map[deliveryRunKey]*deliveryRetestJob{},
		receipts: map[deliveryReceiptKey]deliveryRetestReceipt{},
	}
	for i := 0; i < maxDeliveryRetestCacheEntries+64; i++ {
		store.setReceipt(deliveryReceiptKey{
			instanceID: "inst",
			taskID:     fmt.Sprintf("task-%d", i),
		}, deliveryRetestReceipt{verified: true})
	}
	if len(store.receipts) > maxDeliveryRetestCacheEntries {
		t.Fatalf("receipt cache must stay bounded: got %d", len(store.receipts))
	}
	if len(store.order) > maxDeliveryRetestCacheEntries*2 {
		t.Fatalf("receipt order must stay bounded: got %d", len(store.order))
	}
}
