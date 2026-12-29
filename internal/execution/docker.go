package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/runmodel"
)

const (
	containerPrefix = "teda-l2-"
	labelPrefix     = "teda.l2/"
	labelManaged    = labelPrefix + "managed"
	labelTask       = labelPrefix + "task"
	labelRun        = labelPrefix + "run"
	labelGrantEpoch = labelPrefix + "grant-epoch"
	labelRuntime    = labelPrefix + "runtime-digest"

	workspaceMount = "/workspace"
	inputMountRoot = "/input"
	homeDir        = "/home/teda"
)

var (
	ErrNotOwned           = errors.New("execution: container is not owned by this run")
	ErrCleanupUnconfirmed = errors.New("execution: container cleanup unconfirmed")

	runIDPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	imageRefPat    = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*@sha256:[a-f0-9]{64}$`)
	imageIDPat     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	envNamePat     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	networkNamePat = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	printablePat   = regexp.MustCompile(`^[[:print:]]+$`)

	tmpfsOptions = "rw,nosuid,nodev,size=%d,mode=1777"
)

func containerName(run runmodel.RunID) (string, error) {
	if !runIDPattern.MatchString(string(run)) {
		return "", fmt.Errorf("%w: run id must match %s", runmodel.ErrInvalid, runIDPattern.String())
	}
	return containerPrefix + string(run), nil
}

func validateImage(image string) error {
	if imageRefPat.MatchString(image) || imageIDPat.MatchString(image) {
		return nil
	}
	return fmt.Errorf("%w: image %q must be pinned by sha256 digest", runmodel.ErrInvalid, truncate(image, 128))
}

func identityLabels(spec runmodel.RunSpec) (map[string]string, error) {
	for name, value := range map[string]string{
		labelTask: string(spec.Task), labelRun: string(spec.Run),
		labelGrantEpoch: strconv.FormatUint(spec.GrantEpoch, 10), labelRuntime: spec.Spec.Runtime.Digest,
	} {
		if value == "" || len(value) > 256 || !printablePat.MatchString(value) {
			return nil, fmt.Errorf("%w: %s is empty, too long or not printable", runmodel.ErrInvalid, name)
		}
	}
	return map[string]string{
		labelManaged: "1", labelTask: string(spec.Task), labelRun: string(spec.Run),
		labelGrantEpoch: strconv.FormatUint(spec.GrantEpoch, 10), labelRuntime: spec.Spec.Runtime.Digest,
	}, nil
}

type containerState struct {
	Name   string `json:"Name"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	State struct {
		Status   string `json:"Status"`
		Running  bool   `json:"Running"`
		ExitCode int    `json:"ExitCode"`
	} `json:"State"`
}

func (s *containerState) ownedBy(id runmodel.RunIdentity) bool {
	if s == nil || s.Name != "/"+id.Container {
		return false
	}
	want := map[string]string{
		labelManaged: "1", labelTask: string(id.Task), labelRun: string(id.Run),
		labelGrantEpoch: strconv.FormatUint(id.GrantEpoch, 10),
	}
	for k, v := range want {
		if s.Config.Labels[k] != v {
			return false
		}
	}
	return true
}

func (s *containerState) ownedByLabels(labels map[string]string) bool {
	if s == nil {
		return false
	}
	for k, v := range labels {
		if s.Config.Labels[k] != v {
			return false
		}
	}
	return true
}

type dockerCLI struct {
	binary  string
	timeout time.Duration
	env     []string
}

func newDockerCLI(binary string, timeout time.Duration) *dockerCLI {
	var env []string
	for _, kv := range os.Environ() {
		key := strings.SplitN(kv, "=", 2)[0]
		switch key {
		case "PATH", "HOME", "USER", "LANG", "XDG_RUNTIME_DIR", "DOCKER_HOST", "DOCKER_CONTEXT",
			"DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY", "DOCKER_API_VERSION":
			env = append(env, kv)
		}
	}
	return &dockerCLI{binary: binary, timeout: timeout, env: env}
}

func (d *dockerCLI) command(ctx context.Context, extraEnv []string, args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	cmd := exec.CommandContext(ctx, d.binary, args...)
	cmd.Env = append(append([]string{}, d.env...), extraEnv...)
	return cmd, cancel
}

type cmdResult struct {
	stdout   []byte
	stderr   string
	exitCode int
}

func (r *cmdResult) notFound() bool {
	return r.exitCode != 0 && (strings.Contains(r.stderr, "No such object") || strings.Contains(r.stderr, "No such container"))
}

func (d *dockerCLI) output(ctx context.Context, args ...string) (*cmdResult, error) {
	cmd, cancel := d.command(ctx, nil, args...)
	defer cancel()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := &cmdResult{stdout: out.Bytes(), stderr: errb.String()}
	if err == nil {
		return res, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.exitCode = ee.ExitCode()
		return res, nil
	}
	return res, fmt.Errorf("execution: docker %s: %w", args[0], err)
}

func (d *dockerCLI) inspect(ctx context.Context, name string) (*containerState, error) {
	res, err := d.output(ctx, "container", "inspect", name)
	if err != nil {
		return nil, err
	}
	if res.exitCode != 0 {
		if res.notFound() {
			return nil, nil
		}
		return nil, fmt.Errorf("execution: docker inspect %s failed (exit %d): %s", name, res.exitCode, truncate(res.stderr, 400))
	}
	var states []containerState
	if err := json.Unmarshal(res.stdout, &states); err != nil || len(states) != 1 {
		return nil, fmt.Errorf("execution: docker inspect %s returned %d records", name, len(states))
	}
	return &states[0], nil
}

func (d *dockerCLI) removeOwned(ctx context.Context, id runmodel.RunIdentity) error {
	st, err := d.inspect(ctx, id.Container)
	if err != nil {
		return err
	}
	if st == nil {
		return nil
	}
	if !st.ownedBy(id) {
		return fmt.Errorf("%w: %s", ErrNotOwned, id.Container)
	}
	res, err := d.output(ctx, "rm", "-f", id.Container)
	if err != nil {
		return err
	}
	if res.exitCode != 0 && !res.notFound() {
		return fmt.Errorf("execution: docker rm %s failed (exit %d): %s", id.Container, res.exitCode, truncate(res.stderr, 400))
	}
	return nil
}

func validateImageArgv(image string, argv []string) error {
	if err := validateImage(image); err != nil {
		return err
	}
	if len(argv) == 0 {
		return fmt.Errorf("%w: runtime argv is empty", runmodel.ErrInvalid)
	}
	for _, a := range argv {
		if strings.ContainsRune(a, '\x00') || strings.ContainsAny(a, "\r\n") {
			return fmt.Errorf("%w: runtime argv contains control characters", runmodel.ErrInvalid)
		}
	}
	return nil
}

// validateMountRoot 要求绝对目录路径，根本身不能是符号链接；父路径中的符号链接被解析成真实路径，
// 交给 Docker 的 src 与重叠判断都使用该真实路径，避免校验后父路径被改指。
func validateMountRoot(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: mount root %q must be absolute", runmodel.ErrInvalid, truncate(path, 128))
	}
	clean := filepath.Clean(path)
	if strings.ContainsAny(clean, ",\r\n\x00") {
		return "", fmt.Errorf("%w: mount root %q contains a reserved character", runmodel.ErrInvalid, truncate(path, 128))
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("execution: mount root %q: %w", truncate(clean, 128), err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: mount root %q is not a directory or is a symlink", runmodel.ErrInvalid, truncate(clean, 128))
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("execution: mount root %q: %w", truncate(clean, 128), err)
	}
	return real, nil
}

// overlaps 报告两个已清理的真实路径是否相同或互为祖先。
func overlaps(a, b string) bool {
	return containsPath(a, b) || containsPath(b, a)
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return true
	}
	up := ".." + string(filepath.Separator)
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, up))
}

func mountArgs(root string, readOnly []string) ([]string, error) {
	cleanRoot, err := validateMountRoot(root)
	if err != nil {
		return nil, err
	}
	seen := []string{cleanRoot}
	// bind-recursive=disabled 不透出挂载根之下的子挂载，只读参考里的嵌套挂载点不会变成可写入口。
	args := []string{"--mount", "type=bind,bind-recursive=disabled,src=" + cleanRoot + ",dst=" + workspaceMount}
	for i, ro := range readOnly {
		clean, err := validateMountRoot(ro)
		if err != nil {
			return nil, err
		}
		for _, s := range seen {
			if overlaps(clean, s) {
				return nil, fmt.Errorf("%w: mount %q overlaps %q", runmodel.ErrInvalid, truncate(clean, 128), truncate(s, 128))
			}
		}
		seen = append(seen, clean)
		args = append(args, "--mount", fmt.Sprintf("type=bind,bind-recursive=disabled,src=%s,dst=%s/%d,ro", clean, inputMountRoot, i))
	}
	return args, nil
}

type containerProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *boundedBuffer
	wait   chan error
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = b.buf[len(b.buf)-b.max:]
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func (d *dockerCLI) startContainer(ctx context.Context, extraEnv []string, args ...string) (*containerProc, error) {
	// The container outlives any single caller request and has no client-side deadline;
	// teardown owns its lifetime.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), d.binary, args...)
	cmd.Env = append(append([]string{}, d.env...), extraEnv...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &boundedBuffer{max: 8192}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("execution: docker run: %w", err)
	}
	p := &containerProc{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr, wait: make(chan error, 1)}
	go func() {
		p.wait <- cmd.Wait()
	}()
	return p, nil
}

// Docker 默认给 tmpfs 加 noexec。mcode 会在启动 bash 前安装并核验 shims/rm，
// 缺少执行位时会拒绝运行。仅在执行阶段从 /tmp 原预算中划出该私有子挂载。
func dockerTmpfs(cfg Config, profile runmodel.RuntimeProfile, planMode bool) ([]string, error) {
	tmpfs := fmt.Sprintf(tmpfsOptions, cfg.TmpfsBytes)
	registered, ok := cfg.DockerMcodeProfiles[profile.Ref]
	if !ok || planMode {
		return []string{"--tmpfs", "/tmp:" + tmpfs, "--tmpfs", homeDir + ":" + tmpfs}, nil
	}
	if registered.Ref != profile.Ref || registered.Digest != profile.Digest || registered.Image != profile.Image ||
		registered.Model != profile.Model || registered.Network != profile.Network ||
		!slices.Equal(registered.CredentialEnvNames, profile.CredentialEnvNames) ||
		!slices.Equal(registered.Argv, profile.Argv) || cfg.Env["MINIMAX_DATA_DIR"] != "/tmp/mdata" {
		return nil, fmt.Errorf("%w: mcode Docker profile or data directory mismatch", runmodel.ErrInvalid)
	}
	const dataBytes, shimBytes = 32 << 20, 256 << 10
	remaining := cfg.TmpfsBytes - dataBytes - shimBytes
	if remaining <= 0 || cfg.UID <= 0 || cfg.GID <= 0 {
		return nil, fmt.Errorf("%w: invalid mcode tmpfs budget or owner", runmodel.ErrInvalid)
	}
	owner := fmt.Sprintf(",mode=0700,uid=%d,gid=%d", cfg.UID, cfg.GID)
	return []string{
		"--tmpfs", "/tmp:" + fmt.Sprintf(tmpfsOptions, remaining) + ",noexec",
		"--tmpfs", homeDir + ":" + tmpfs + ",noexec",
		"--tmpfs", fmt.Sprintf("/tmp/mdata:rw,nosuid,nodev,noexec,size=%d", dataBytes) + owner,
		"--tmpfs", fmt.Sprintf("/tmp/mdata/shims:rw,nosuid,nodev,exec,size=%d", shimBytes) + owner,
	}, nil
}

func runArgs(cfg Config, spec runmodel.RunSpec, name string, labels map[string]string, mounts []string, credNames []string, uid, gid int) []string {
	// --init 让 PID 1 负责转发信号与回收僵尸进程。
	args := []string{"run", "-i", "--init", "--name", name, "--pull", "never"}
	for _, k := range []string{labelManaged, labelTask, labelRun, labelGrantEpoch, labelRuntime} {
		args = append(args, "--label", k+"="+labels[k])
	}
	args = append(args,
		"--user", fmt.Sprintf("%d:%d", uid, gid),
		"--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--pids-limit", strconv.FormatInt(cfg.PidsLimit, 10),
		"--memory", strconv.FormatInt(cfg.MemoryBytes, 10),
		"--memory-swap", strconv.FormatInt(cfg.MemoryBytes, 10),
		"--cpus", strconv.FormatFloat(cfg.CPUs, 'f', 2, 64),
		"--workdir", workspaceMount,
	)
	args = append(args, mounts...)
	if spec.Spec.Runtime.Network {
		args = append(args, "--network", cfg.NetworkName)
	} else {
		args = append(args, "--network", "none")
	}
	fixed := map[string]string{
		"HOME": homeDir, "TMPDIR": "/tmp", "LANG": "C.UTF-8",
		"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
	for k, v := range cfg.Env {
		fixed[k] = v
	}
	for k, v := range fixed {
		args = append(args, "--env", k+"="+v)
	}
	for _, name := range credNames {
		args = append(args, "--env", name)
	}
	argv := spec.Spec.Runtime.Argv
	args = append(args, "--entrypoint", argv[0], spec.Spec.Runtime.Image)
	return append(args, argv[1:]...)
}
