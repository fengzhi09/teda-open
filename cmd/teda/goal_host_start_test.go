//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"teda/internal/backendlaunch"
	"teda/internal/l2config"
	"teda/internal/uiprotocol"
)

// goalHostFakeManagedScript 是隔离测试专用的合成受管后台启动脚本：
// 从 --connection 读取真实随机凭据，写回监听地址与实例标识，持续存活供测试验证 Close() 不终止共享服务。
const goalHostFakeManagedScript = `#!/bin/sh
conn=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "--connection" ]; then conn="$arg"; fi
  prev="$arg"
done
if [ -z "$conn" ]; then
  echo "missing --connection" >&2
  exit 2
fi
printf '%s\n' "$*" >> "$TEDA_GOAL_HOST_SPAWN_LOG"
umask 077
token=$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' "$conn")
printf '{"url":"http://%s","token":"%s","backend_instance_id":"%s"}' "$TEDA_GOAL_HOST_ADDR" "$token" "$TEDA_GOAL_HOST_INSTANCE" > "$conn"
printf '{"address":"%s","http_url":"http://%s/api/func_routes","backend_instance_id":"%s"}\n' "$TEDA_GOAL_HOST_ADDR" "$TEDA_GOAL_HOST_ADDR" "$TEDA_GOAL_HOST_INSTANCE"
echo $$ > "$TEDA_GOAL_HOST_PID"
exec sleep 600
`

// newDynamicTokenManagedServer 构造按连接文件随机凭据鉴权的合成受管执行服务，
// 支持 ui.capabilities.get、ui.goals.preview 与幂等 ui.goals.start。
type dynamicManagedBackend struct {
	mu           sync.Mutex
	server       *httptest.Server
	connPath     string
	configPath   string
	instanceID   string
	workspaceID  string
	configRev    string
	allowedPaths []string
	previewCalls int
	startCalls   int
	receipts     map[string]uiprotocol.GoalsStartOut
	lastArgs     map[string]uiprotocol.GoalsStartArgs
	previewHook  func(*uiprotocol.GoalsPreviewOut)
	startHook    func(w http.ResponseWriter, r *http.Request, args uiprotocol.GoalsStartArgs) bool
}

func (b *dynamicManagedBackend) resolvedConfigState() (string, []uiprotocol.TaskProfileOut) {
	b.mu.Lock()
	cfgPath := b.configPath
	rev := b.configRev
	b.mu.Unlock()
	if cfgPath != "" {
		if cfg, err := l2config.Load(cfgPath); err == nil {
			rev = cfg.ConfigRevision()
			broker := l2config.NewBroker()
			defer broker.Close()
			if tps, err := broker.Profiles(cfg); err == nil {
				out := make([]uiprotocol.TaskProfileOut, 0, len(tps))
				for _, p := range tps {
					out = append(out, uiprotocol.TaskProfileOut{
						Ref:               p.Ref,
						Label:             p.Label,
						Agent:             p.Agent,
						Model:             p.Model,
						ModelRef:          p.ModelRef,
						Digest:            p.Runtime.Digest,
						Network:           p.Runtime.Network,
						NetworkMode:       p.NetworkMode,
						Destination:       p.Destination,
						Available:         p.Available,
						UnavailableReason: p.UnavailableReason,
					})
				}
				return rev, out
			}
		}
	}
	return rev, []uiprotocol.TaskProfileOut{
		{
			Ref: "mcode", Label: "mcode · glm-test", Agent: "mcode",
			Model: "glm-test", ModelRef: "m:custom_provider%3Azai-max:glm-test:v:thinking",
			Digest: "prof-managed-dig-1", Network: true, NetworkMode: "bridge",
			Destination: "zai-max · https://api.example.invalid", Available: true,
		},
	}
}

func (b *dynamicManagedBackend) currentInstanceID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.instanceID
}

func (b *dynamicManagedBackend) setInstanceID(id string) {
	b.mu.Lock()
	b.instanceID = id
	b.mu.Unlock()
}

func (b *dynamicManagedBackend) handle(w http.ResponseWriter, r *http.Request) {
	var req uiprotocol.Request
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	w.Header().Set("Content-Type", "application/json")
	instID := b.currentInstanceID()
	if err := json.Unmarshal(body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	conn, err := l2config.ReadConnection(b.connPath)
	if err != nil || conn.Token == "" || req.FuncAuth != conn.Token {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
			APIVersion: uiprotocol.APIVersion,
			InstanceID: instID,
			Error:      uiprotocol.Problem{Code: uiprotocol.CodeUnauthenticated, Message: "unauth"},
		})
		return
	}
	var meta struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(req.FuncArgs, &meta)
	base := uiprotocol.Base{
		APIVersion: uiprotocol.APIVersion,
		RequestID:  meta.RequestID,
		InstanceID: instID,
	}

	writeProb := func(code, msg string, retryable bool) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{
			APIVersion: uiprotocol.APIVersion,
			RequestID:  meta.RequestID,
			InstanceID: instID,
			Error:      uiprotocol.Problem{Code: code, Message: msg, Retryable: retryable},
		})
	}

	switch req.FuncName {
	case uiprotocol.FuncCapabilitiesGet:
		rev, _ := b.resolvedConfigState()
		out := uiprotocol.CapabilitiesOut{
			Base: base,
			Workspace: &uiprotocol.WorkspaceIdentityOut{
				WorkspaceID:    b.workspaceID,
				Label:          "sample-app",
				Status:         uiprotocol.WorkspaceStatusExplicit,
				ConfigRevision: rev,
				ProjectCount:   1,
			},
			Tasks: uiprotocol.TasksCapabilities{
				ExecutionAvailable: true,
				Mode:               uiprotocol.TaskModePersistent,
			},
		}
		_ = json.NewEncoder(w).Encode(out)

	case uiprotocol.FuncGoalsPreview:
		var args uiprotocol.GoalsPreviewArgs
		if err := json.Unmarshal(req.FuncArgs, &args); err != nil {
			writeProb(uiprotocol.CodeInvalidArgument, "bad preview", false)
			return
		}
		if args.ExpectedBackendInstanceID != instID {
			writeProb(uiprotocol.CodeBackendChanged, "instance mismatch", false)
			return
		}
		b.mu.Lock()
		b.previewCalls++
		hook := b.previewHook
		b.mu.Unlock()
		rev, profiles := b.resolvedConfigState()

		out := uiprotocol.GoalsPreviewOut{
			Base:       base,
			Draft:      args.Draft,
			Dimensions: args.Dimensions,
			Workspace: &uiprotocol.WorkspaceIdentityOut{
				WorkspaceID:    b.workspaceID,
				Label:          "sample-app",
				Status:         uiprotocol.WorkspaceStatusExplicit,
				ConfigRevision: rev,
				ProjectCount:   1,
			},
			Suggestion: &uiprotocol.SuiteSuggestion{
				Recommended:    uiprotocol.SuiteCodingID,
				RecommendedRev: uiprotocol.SuiteCodingRevision,
				Status:         "recommended",
				DecidedBy:      "dimension_tree",
				Reason:         "命中编程套件",
			},
			ManualOptions: codingManualOptions(true),
			Execution: &uiprotocol.GoalsPreviewExecutionOut{
				Available:      true,
				ConfigRevision: rev,
				Profiles:       profiles,
				Workspaces: []uiprotocol.TaskWorkspaceOut{
					{Ref: "sample-app", Label: "sample-app", VerifierRefs: []string{"project-checks"}},
				},
				Verifiers: []uiprotocol.TaskVerifierOut{
					{Ref: "project-checks", Label: "项目核验", Digest: "ver-managed-dig-1", AllowedPaths: append([]string(nil), b.allowedPaths...), Checks: []string{"check.js"}, Bound: true},
				},
				Combinations: []uiprotocol.TaskCombinationOut{
					{
						WorkspaceRef: "sample-app", WorkspaceLabel: "sample-app",
						VerifierRef: "project-checks", VerifierLabel: "项目核验", VerifierDigest: "ver-managed-dig-1",
						AllowedPaths: append([]string(nil), b.allowedPaths...), Checks: []string{"check.js"},
					},
				},
			},
		}
		if hook != nil {
			hook(&out)
		}
		_ = json.NewEncoder(w).Encode(out)

	case uiprotocol.FuncGoalsStart:
		var args uiprotocol.GoalsStartArgs
		if err := json.Unmarshal(req.FuncArgs, &args); err != nil {
			writeProb(uiprotocol.CodeInvalidArgument, "bad start", false)
			return
		}
		b.mu.Lock()
		b.startCalls++
		hook := b.startHook
		b.mu.Unlock()
		if hook != nil && hook(w, r, args) {
			return
		}
		if args.ExpectedBackendInstanceID != instID {
			writeProb(uiprotocol.CodeBackendChanged, "instance mismatch", false)
			return
		}
		if !args.Confirmed {
			writeProb(uiprotocol.CodeConsentRequired, "consent required", false)
			return
		}
		if args.ExpectedWorkspaceID != b.workspaceID {
			writeProb(uiprotocol.CodeRegistrationChanged, "workspace mismatch", false)
			return
		}

		rev, _ := b.resolvedConfigState()
		b.mu.Lock()
		defer b.mu.Unlock()
		if prev, ok := b.receipts[args.CommandID]; ok {
			prev.Base = base
			prev.Replayed = true
			_ = json.NewEncoder(w).Encode(prev)
			return
		}
		out := uiprotocol.GoalsStartOut{
			Base:             base,
			CommandID:        args.CommandID,
			Replayed:         false,
			ConfigRevision:   rev,
			Workspace:        &uiprotocol.WorkspaceIdentityOut{WorkspaceID: b.workspaceID, Label: "sample-app", Status: uiprotocol.WorkspaceStatusExplicit, ConfigRevision: rev, ProjectCount: 1},
			TopicID:          "top-real-01",
			TopicCreated:     true,
			GoalID:           "goal-real-01",
			GoalRevision:     1,
			GoalSpecRevision: 1,
			GoalCreated:      true,
			SuiteID:          args.SuiteID,
			SuiteRevision:    args.SuiteRevision,
			TaskID:           "task-real-01",
		}
		b.receipts[args.CommandID] = out
		b.lastArgs[args.CommandID] = args
		_ = json.NewEncoder(w).Encode(out)

	default:
		writeProb(uiprotocol.CodeUnknownFunction, "unknown", false)
	}
}

// TestGoalHostStartRejectsFirstTimePlanProfileTampering 验证首次登记计划返回给前端后，
// 篡改公开 Profile 字段（模型、模型引用、档位引用、提供方、指纹）一律在本地拦截，绝不调用 PrepareManaged。
func TestGoalHostStartRejectsFirstTimePlanProfileTampering(t *testing.T) {
	t.Setenv("TEDA_CODING_ISOLATION", "docker")
	home, root, paths := setupIsolatedGoalEnv(t)
	writeGoalTestMcodeConfig(t, home, "zai-max", "glm-test", "https://api.example.invalid/v1", true)

	convSrv := newGoalMockServer(t, "b-eph-tamper")
	convSrv.previewFunc = func(args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, *uiprotocol.Problem) {
		return ephemeralPreviewOut(paths, args.Draft), nil
	}
	caps := uiprotocol.CapabilitiesOut{
		Base:      uiprotocol.Base{InstanceID: "b-eph-tamper"},
		Workspace: &uiprotocol.WorkspaceIdentityOut{WorkspaceID: paths.WorkspaceID, Label: "sample-app", Status: uiprotocol.WorkspaceStatusExplicit},
		Tasks:     uiprotocol.TasksCapabilities{ExecutionAvailable: false, Mode: uiprotocol.TaskModeEphemeral},
	}
	host := newGoalHost(convSrv.client(t), caps, root, "mcode")
	var prepareCalls atomic.Int32
	host.prepareManaged = func(context.Context, backendlaunch.PrepareManagedOptions) (*backendlaunch.ManagedHandle, error) {
		prepareCalls.Add(1)
		return nil, errors.New("tampered plan must not call prepareManaged")
	}

	basePlan, err := host.Plan(context.Background(), sampleCodingOffer())
	if err != nil || !basePlan.Ready {
		t.Fatalf("base Plan: ready=%v err=%v gaps=%v", basePlan.Ready, err, basePlan.Gaps)
	}

	cases := []struct {
		name   string
		tamper func(*goalPlan)
	}{
		{"篡改模型", func(p *goalPlan) { p.Preview.Execution.Profiles[0].Model = "glm-other" }},
		{"篡改模型引用", func(p *goalPlan) {
			p.Preview.Execution.Profiles[0].ModelRef = "m:custom_provider%3Azai-max:glm-other:v:thinking"
		}},
		{"篡改档位引用", func(p *goalPlan) { p.Preview.Execution.Profiles[0].Ref = "mcode-other" }},
		{"篡改提供方目的地", func(p *goalPlan) { p.Preview.Execution.Profiles[0].Destination = "other-prov" }},
		{"篡改非密指纹", func(p *goalPlan) { p.Preview.Execution.Profiles[0].Digest = "forged-stamp" }},
		{"篡改StartArgs档位引用", func(p *goalPlan) { p.StartArgs.ProfileRef = "codex" }},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := basePlan
			p.Offer = cloneChatGoalOffer(basePlan.Offer)
			p.StartArgs = cloneGoalsStartArgs(basePlan.StartArgs)
			wsCopy := *basePlan.Preview.Workspace
			p.Preview.Workspace = &wsCopy
			execCopy := *basePlan.Preview.Execution
			execCopy.Profiles = append([]uiprotocol.TaskProfileOut(nil), basePlan.Preview.Execution.Profiles...)
			p.Preview.Execution = &execCopy
			tc.tamper(&p)

			if _, err := host.Start(context.Background(), p, fmt.Sprintf("cmd-ft-tamper-%d", i)); err == nil {
				t.Fatalf("篡改场景 %q 必须被拒绝", tc.name)
			}
		})
	}
	if prepareCalls.Load() != 0 {
		t.Fatalf("篡改首次计划不得调用 PrepareManaged，实际 %d", prepareCalls.Load())
	}
}
