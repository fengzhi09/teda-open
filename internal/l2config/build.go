package l2config

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"teda/internal/backend"
	"teda/internal/boxlite"
	"teda/internal/execution"
	"teda/internal/runmodel"
)

const IsolationDocker = "docker"
const maxPersistedRuntimeState = 128 << 20

type BuildOptions struct {
	SkipPreflight bool
}

type Built struct {
	Config           *Config
	Workspace        ResolvedWorkspace
	Executor         *execution.Executor
	Broker           *Broker
	Profiles         []backend.TaskProfile
	BoxLitePreflight map[string]BoxLitePreflight
}

func (b *Built) Close() {
	if b != nil && b.Broker != nil {
		b.Broker.Close()
	}
}

func validIsolation(v string) bool {
	return v == "" || v == IsolationDocker || v == IsolationBoxLite
}

// ProfileIsolation 返回单个档位最终绑定的隔离类型（profile 级优先，缺省继承顶层 isolation，旧配置默认 docker）。
func (c *Config) ProfileIsolation(p ProfileConfig) string {
	if p.Isolation != "" {
		return p.Isolation
	}
	if c != nil && c.Isolation != "" {
		return c.Isolation
	}
	return IsolationBoxLite
}

// Build 结合受信登记构建执行器和 BoxLite 的离线预检报告。
func Build(cfg *Config) (*Built, error) {
	return BuildWithOptions(context.Background(), cfg, BuildOptions{})
}

// BuildWithOptions 允许显式传入上下文与预检选项来装配受信执行器与档位表。
func BuildWithOptions(ctx context.Context, cfg *Config, opts BuildOptions) (*Built, error) {
	if cfg == nil {
		return nil, configErr("配置为空")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	broker := NewBroker()
	built, err := buildWith(ctx, cfg, broker, opts)
	if err != nil {
		broker.Close()
		return nil, err
	}
	return built, nil
}

func buildWith(ctx context.Context, cfg *Config, broker *Broker, opts BuildOptions) (*Built, error) {
	if cfg == nil {
		return nil, configErr("配置为空")
	}
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	resolvedWS := cfg.ResolveWorkspace()
	if resolvedWS.Root == filepath.Join(cfg.base, "workspace") {
		if err := mkdirPrivate(resolvedWS.Root); err != nil {
			return nil, err
		}
	}

	profiles, err := broker.Profiles(cfg)
	if err != nil {
		return nil, err
	}

	runtimeDir := filepath.Join(cfg.base, "runtime")
	execCfg := cfg.executionConfig(broker.Resolve)
	execCfg.WorkspaceID = resolvedWS.ID
	boxReports := make(map[string]BoxLitePreflight)
	runner, _ := cfg.BoxLite.runner(cfg.base)
	execCfg.BoxLite = &execution.BoxLiteConfig{
		Runner: runner, Records: filepath.Join(cfg.base, "boxlite-dispatch"),
		Budget: cfg.treeBudget(), Profiles: map[string]execution.BoxLiteProfile{},
		Owns: func(id runmodel.RunIdentity) bool {
			kind, ok := resolvePersistedRunBackend(runtimeDir, id)
			return ok && kind == execution.BackendKind(IsolationBoxLite)
		},
	}
	execCfg.DockerMcodeProfiles = make(map[string]runmodel.RuntimeProfile)
	for i := range profiles {
		if !strings.HasPrefix(profiles[i].Runtime.Image, execution.BoxLiteImagePrefix) {
			if needsMcodeShims(profiles[i].Agent, profiles[i].Runtime.Image) {
				runtime := profiles[i].Runtime
				runtime.Argv = slices.Clone(runtime.Argv)
				runtime.CredentialEnvNames = slices.Clone(runtime.CredentialEnvNames)
				execCfg.DockerMcodeProfiles[profiles[i].Ref] = runtime
			}
			continue
		}
		var p ProfileConfig
		for _, registered := range cfg.Profiles {
			if registered.Ref == profiles[i].Ref {
				p = registered
				break
			}
		}
		if !opts.SkipPreflight {
			report, probeErr := PreflightBoxLite(ctx, cfg.BoxLite, cfg.base, p)
			boxReports[p.Ref] = report
			if probeErr != nil {
				profiles[i].Available, profiles[i].UnavailableReason = false, report.Reason
				continue
			}
		}
		model, modelErr := cfg.BoxLite.model(p)
		if modelErr == nil {
			execCfg.BoxLite.Profiles[p.Ref] = execution.BoxLiteProfile{
				Agent: p.Agent, Digest: profiles[i].Runtime.Digest,
				OpenGateway: func(_ context.Context, spec runmodel.RunSpec) (boxlite.Forward, map[string]string, error) {
					return openBoxLiteGateway(spec, model)
				},
				OpenMCP: func(ctx context.Context, spec runmodel.RunSpec, checkRun func(context.Context) error) (*execution.BoxLiteResources, error) {
					return openBoxLiteResources(ctx, resolvedWS, p.Agent, spec, checkRun)
				},
			}
		}
	}
	executor, err := execution.New(execCfg)
	if err != nil {
		return nil, err
	}
	return &Built{
		Config: cfg, Workspace: resolvedWS, Executor: executor, Broker: broker,
		Profiles: profiles, BoxLitePreflight: boxReports,
	}, nil
}

// persistedRuntimeState 是 taskruntime/state.json 的只读最小投影，用于在进程重启后识别残留 run
// 属于 Docker 还是 BoxLite，防止把微虚机误交给 Docker 对账。
type persistedRuntimeState struct {
	Tasks map[string]*persistedTaskRecord `json:"tasks"`
}

type persistedTaskRecord struct {
	Spec    runmodel.TaskSpec   `json:"spec"`
	Active  *persistedRunRecord `json:"active"`
	LastRun *persistedRunRecord `json:"last_run"`
}

type persistedRunRecord struct {
	Spec     runmodel.RunSpec     `json:"spec"`
	Identity runmodel.RunIdentity `json:"identity"`
}

func readPersistedRuntimeState(runtimeDir string) (*persistedRuntimeState, error) {
	p := filepath.Join(runtimeDir, "state.json")
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxPersistedRuntimeState {
		return nil, configErr("运行时状态文件不可读")
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPersistedRuntimeState+1))
	if err != nil || int64(len(data)) > maxPersistedRuntimeState {
		return nil, configErr("运行时状态文件超出上限")
	}
	var st persistedRuntimeState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func backendKindFromImage(image string) (execution.BackendKind, bool) {
	img := strings.ToLower(strings.TrimSpace(image))
	if img == "" {
		return "", false
	}
	if strings.HasPrefix(img, execution.BoxLiteImagePrefix) {
		return execution.BackendKind(IsolationBoxLite), true
	}
	return execution.BackendDocker, true
}

func matchesPersistedRun(rec *persistedRunRecord, id runmodel.RunIdentity) bool {
	if rec == nil {
		return false
	}
	if id.Run != "" && (rec.Identity.Run == id.Run || rec.Spec.Run == id.Run) {
		return true
	}
	if id.Container != "" && rec.Identity.Container == id.Container {
		return true
	}
	return false
}

func resolvePersistedRunBackend(runtimeDir string, id runmodel.RunIdentity) (execution.BackendKind, bool) {
	st, err := readPersistedRuntimeState(runtimeDir)
	if err != nil || st == nil || len(st.Tasks) == 0 {
		return "", false
	}
	inspectTask := func(t *persistedTaskRecord) (execution.BackendKind, bool) {
		if t == nil {
			return "", false
		}
		if matchesPersistedRun(t.Active, id) {
			if k, ok := backendKindFromImage(t.Active.Spec.Spec.Runtime.Image); ok {
				return k, true
			}
			return backendKindFromImage(t.Spec.Runtime.Image)
		}
		if matchesPersistedRun(t.LastRun, id) {
			if k, ok := backendKindFromImage(t.LastRun.Spec.Spec.Runtime.Image); ok {
				return k, true
			}
			return backendKindFromImage(t.Spec.Runtime.Image)
		}
		return "", false
	}
	if id.Task != "" {
		if t, ok := st.Tasks[string(id.Task)]; ok {
			if kind, found := inspectTask(t); found {
				return kind, true
			}
			if t.Active == nil && t.LastRun == nil {
				return backendKindFromImage(t.Spec.Runtime.Image)
			}
		}
	}
	for _, t := range st.Tasks {
		if kind, found := inspectTask(t); found {
			return kind, true
		}
	}
	return "", false
}
