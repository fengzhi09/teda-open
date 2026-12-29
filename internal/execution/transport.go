package execution

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"

	"teda/internal/runmodel"
)

// BackendKind 标识执行传输层所属的受信后端类型。
type BackendKind string

const (
	BackendDocker BackendKind = "docker"
)

// preparedLaunch 是由 sandboxTransport.prepare 产出、传给 start 的不透明启动快照。
type preparedLaunch interface {
	launchBackend() BackendKind
}

// transportProc 抽象一个已启动的底层隔离进程（Docker 容器），
// 让 Executor 统一复用 ACP 连接、权限、规划、扩展、脱敏、取消与清理核查逻辑。
type transportProc interface {
	stdin() io.WriteCloser
	stdout() io.ReadCloser
	stderr() string
	sessionCwd() string
	prompt(ctx context.Context, spec runmodel.RunSpec) string
	startEventText(id runmodel.RunIdentity, spec runmodel.RunSpec) string
	confirmedState() runmodel.ObservedState
	teardown(ctx context.Context, id runmodel.RunIdentity, conn *acpConn, grace time.Duration, canceled bool) (exitCode int, confirmed bool, detail string)
}

// sandboxTransport 是 Executor 使用的可替换执行传输层接口。
type sandboxTransport interface {
	prepare(ctx context.Context, spec runmodel.RunSpec, id runmodel.RunIdentity, planMode bool) (preparedLaunch, error)
	start(ctx context.Context, prep preparedLaunch, creds map[string]string) (transportProc, error)
	noteNeverStarted(spec runmodel.RunSpec, id runmodel.RunIdentity)
	stop(ctx context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error)
	reconcile(ctx context.Context, id runmodel.RunIdentity) (runmodel.Observation, error)
	identityMismatchError(id runmodel.RunIdentity) error
}

// dockerTransport 实现既有 Docker 容器传输层，完整保留 Docker 原行为。
type dockerTransport struct {
	cfg    Config
	docker *dockerCLI
}

func newDockerTransport(cfg Config) *dockerTransport {
	return &dockerTransport{
		cfg:    cfg,
		docker: newDockerCLI(cfg.DockerBinary, cfg.CommandTimeout),
	}
}

type dockerPrepared struct {
	id     runmodel.RunIdentity
	spec   runmodel.RunSpec
	labels map[string]string
	mounts []string
}

func (*dockerPrepared) launchBackend() BackendKind { return BackendDocker }

func (d *dockerTransport) prepare(_ context.Context, spec runmodel.RunSpec, id runmodel.RunIdentity, planMode bool) (preparedLaunch, error) {
	if err := validateImageArgv(spec.Spec.Runtime.Image, spec.Spec.Runtime.Argv); err != nil {
		return nil, err
	}
	labels, err := identityLabels(spec)
	if err != nil {
		return nil, err
	}
	mounts, err := mountArgs(spec.Spec.Workspace.Root, spec.Spec.Workspace.ReadOnly)
	if err != nil {
		return nil, err
	}
	tmpfs, err := dockerTmpfs(d.cfg, spec.Spec.Runtime, planMode)
	if err != nil {
		return nil, err
	}
	return &dockerPrepared{
		id:     id,
		spec:   spec,
		labels: labels,
		mounts: append(tmpfs, mounts...),
	}, nil
}

func (d *dockerTransport) start(ctx context.Context, prep preparedLaunch, creds map[string]string) (transportProc, error) {
	dp, ok := prep.(*dockerPrepared)
	if !ok {
		return nil, fmt.Errorf("%w: unexpected prepared launch for docker transport", runmodel.ErrInvalid)
	}
	if existing, err := d.docker.inspect(ctx, dp.id.Container); err != nil {
		return nil, err
	} else if existing != nil {
		return nil, fmt.Errorf("execution: container %s already exists (owned=%v); leaving it untouched", dp.id.Container, existing.ownedBy(dp.id))
	}
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}

	// 凭据值只进入 docker 客户端自身的环境，由 --env NAME 按名转交容器，不进入 argv。
	extraEnv := make([]string, 0, len(creds))
	for k, v := range creds {
		extraEnv = append(extraEnv, k+"="+v)
	}
	proc, err := d.docker.startContainer(ctx, extraEnv, runArgs(d.cfg, dp.spec, dp.id.Container, dp.labels, dp.mounts, dp.spec.Spec.Runtime.CredentialEnvNames, d.cfg.UID, d.cfg.GID)...)
	if err != nil {
		return nil, err
	}
	return &dockerProc{cfg: d.cfg, docker: d.docker, proc: proc}, nil
}

func (*dockerTransport) noteNeverStarted(runmodel.RunSpec, runmodel.RunIdentity) {}

func (d *dockerTransport) stop(ctx context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	receipt := runmodel.StopReceipt{Identity: id, At: time.Now()}
	state, err := d.docker.inspect(ctx, id.Container)
	if err != nil {
		receipt.Reason = "inspect failed; observed=unknown"
		return receipt, err
	}
	if state != nil && !state.ownedBy(id) {
		receipt.Reason = "container name matches but identity labels differ; observed=unknown"
		return receipt, fmt.Errorf("%w: %s", ErrNotOwned, id.Container)
	}
	if state != nil {
		if err := d.docker.removeOwned(ctx, id); err != nil {
			receipt.Reason = "remove failed; observed=unknown"
			return receipt, err
		}
	}
	after, err := d.docker.inspect(ctx, id.Container)
	if err != nil {
		receipt.Reason = "confirm inspect failed; observed=unknown"
		return receipt, err
	}
	if after != nil {
		receipt.Reason = "container still present after rm -f; observed=unknown"
		return receipt, fmt.Errorf("%w: %s status=%s", ErrCleanupUnconfirmed, id.Container, after.State.Status)
	}
	receipt.Stopped, receipt.Reason = true, "container absent; stopped"
	return receipt, nil
}

func (d *dockerTransport) reconcile(ctx context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	obs := runmodel.Observation{Identity: id, At: time.Now()}
	state, err := d.docker.inspect(ctx, id.Container)
	if err != nil {
		obs.State, obs.Detail = runmodel.ObservedUnknown, "inspect failed: "+err.Error()
		return obs, err
	}
	if state == nil {
		obs.State, obs.Detail = runmodel.ObservedMissing, "no container with this name"
		return obs, nil
	}
	if !state.ownedBy(id) {
		obs.State, obs.Detail = runmodel.ObservedUnknown, "container exists but identity labels do not match"
		return obs, fmt.Errorf("%w: %s", ErrNotOwned, id.Container)
	}
	obs.ExitCode = state.State.ExitCode
	switch {
	case state.State.Running:
		obs.State, obs.Detail = runmodel.ObservedRunning, "running"
	case state.State.Status == "exited" || state.State.Status == "dead":
		obs.State, obs.Detail = runmodel.ObservedTerminated, "exited"
	default:
		obs.State, obs.Detail = runmodel.ObservedUnknown, "status="+state.State.Status
	}
	return obs, nil
}

func (*dockerTransport) identityMismatchError(id runmodel.RunIdentity) error {
	return fmt.Errorf("%w: %s", ErrNotOwned, id.Container)
}

type dockerProc struct {
	cfg    Config
	docker *dockerCLI
	proc   *containerProc
}

func (p *dockerProc) stdin() io.WriteCloser { return p.proc.stdin }
func (p *dockerProc) stdout() io.ReadCloser { return p.proc.stdout }
func (p *dockerProc) stderr() string        { return p.proc.stderr.String() }
func (*dockerProc) sessionCwd() string      { return workspaceMount }
func (*dockerProc) prompt(ctx context.Context, spec runmodel.RunSpec) string {
	return buildPrompt(ctx, spec)
}
func (*dockerProc) confirmedState() runmodel.ObservedState {
	return runmodel.ObservedMissing
}

func (p *dockerProc) startEventText(id runmodel.RunIdentity, spec runmodel.RunSpec) string {
	return fmt.Sprintf("container=%s image=%s network=%s model=%s readonly_inputs=%d uid=%d",
		id.Container, truncate(spec.Spec.Runtime.Image, 160), networkName(p.cfg, spec), modelLabel(spec.Spec.Runtime.Model), len(spec.Spec.Workspace.ReadOnly), p.cfg.UID)
}

func (p *dockerProc) teardown(ctx context.Context, id runmodel.RunIdentity, conn *acpConn, grace time.Duration, _ bool) (int, bool, string) {
	if conn != nil {
		if err := conn.close(); err != nil {
			return 0, false, err.Error()
		}
	} else {
		_ = p.proc.stdin.Close()
	}
	exitCode := 0
	procExit := func(d time.Duration) bool {
		select {
		case err := <-p.proc.wait:
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				exitCode = ee.ExitCode()
			}
			return true
		case <-time.After(d):
			return false
		}
	}
	if !procExit(grace) {
		_ = p.proc.cmd.Process.Kill()
		procExit(grace)
	}
	state, err := p.docker.inspect(ctx, id.Container)
	if err != nil {
		return exitCode, false, "inspect failed: " + err.Error()
	}
	if state != nil {
		if !state.ownedBy(id) {
			return exitCode, false, fmt.Sprintf("container %s exists but its identity labels do not match; not touching it", id.Container)
		}
		if !state.State.Running && state.State.Status == "exited" {
			exitCode = state.State.ExitCode
		}
		if err := p.docker.removeOwned(ctx, id); err != nil {
			return exitCode, false, "remove failed: " + err.Error()
		}
	}
	after, err := p.docker.inspect(ctx, id.Container)
	if err != nil {
		return exitCode, false, "confirm inspect failed: " + err.Error()
	}
	if after != nil {
		return exitCode, false, fmt.Sprintf("container %s still present after rm -f (status=%s)", id.Container, after.State.Status)
	}
	return exitCode, true, ""
}

const maxTrackedOwners = 2048
