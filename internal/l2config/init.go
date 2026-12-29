package l2config

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// 演示工程与固定验收器的名称。
const (
	DemoVerifierRef    = "stock"
	ProjectVerifierRef = "project-checks"
	connectionFile     = "connection.json"
	configFile         = "config.yaml"
)

// InitOptions 是 teda init 的受信登记参数。
type InitOptions struct {
	Base           string
	WorkspaceID    string
	WorkspaceLabel string
	WorkspaceRoot  string
	Demo           string
	Workspaces     []string
	ReadRoots      []string
	Checks         string
	Allow          []string
	Profiles       []string
	Image          string
	// Isolation 指定 boxlite 或显式 docker。
	Isolation string
	BoxLite   *BoxLiteConfig

	// ManagedAssertions 表示本次 --checks 由系统自动首次创建（backendlaunch 自动准备），是唯一允许
	// 写入 managed_assertions 标记的来源；命令行手工登记必须保持 false，用户侧不得提交该标记。
	ManagedAssertions bool
	// Proxy 非 nil 时为 Codex 档位登记一条显式受控出网路由；为 nil 时后台不启动任何代理。
	Proxy *ProxyRouteOptions
}

// ProxyRouteOptions 是登记 Codex 出网路由所需的两个本机事实：loopback 上的固定 HTTP 上游与
// 宿主可绑定的 Docker bridge 网关地址。它们因机器而异，不假称跨平台通用。
type ProxyRouteOptions struct {
	Upstream string
	Bind     string
}

// InitResult 是初始化结果，只含路径与引用，不含凭据。
type InitResult struct {
	Base           string
	WorkspaceID    string
	Isolation      string `json:"isolation,omitempty"`
	ConfigPath     string
	ConnectionPath string
	DemoDir        string
	Profiles       []string
	Workspaces     []string
	Verifiers      []string
}

var unsafeRefChars = regexp.MustCompile(`[^a-z0-9-]+`)

// Init 创建应用私有目录，登记受信档位、工程、只读参考与固定验收器，并生成本应用的私有连接凭据。
// 它不覆盖任何已有文件，也不改动宿主的全局配置。
func Init(opts InitOptions) (*InitResult, error) {
	return InitWithContext(context.Background(), opts)
}

// InitWithContext stops runtime preflight if the caller cancels registration.
func InitWithContext(ctx context.Context, opts InitOptions) (*InitResult, error) {
	if opts.Base == "" {
		return nil, configErr("必须用 --base 指定应用私有目录")
	}
	// flag 分别收集数组，一次登记无法得知每个 --read-root 属于哪个 --workspace；不静默绑给最后一个。
	if len(opts.Workspaces) > 1 && len(opts.ReadRoots) > 0 {
		return nil, configErr("一次登记多个 --workspace 时无法确定 --read-root 的归属：请只登记一个 --workspace，或直接编辑 config.yaml 中各 workspace 的 read_only")
	}
	base, err := filepath.Abs(opts.Base)
	if err != nil || !filepath.IsAbs(base) {
		return nil, configErr("应用私有目录无法解析")
	}
	isolation := strings.TrimSpace(opts.Isolation)
	if !validIsolation(isolation) {
		return nil, configErr("未知的 --isolation，只接受 boxlite 或 docker")
	}
	if isolation == "" {
		isolation = IsolationBoxLite
	}
	res := &InitResult{
		Base:           base,
		Isolation:      isolation,
		ConfigPath:     filepath.Join(base, configFile),
		ConnectionPath: filepath.Join(base, connectionFile),
	}
	for _, p := range []string{res.ConfigPath, res.ConnectionPath} {
		if _, err := os.Lstat(p); err == nil {
			return nil, configErr("文件已存在，不覆盖：" + filepath.Base(p))
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, configErr("无法检查目标文件：" + filepath.Base(p))
		}
	}
	var demo, demoChecks string
	if opts.Demo != "" {
		demo, err = filepath.Abs(opts.Demo)
		if err != nil {
			return nil, configErr("演示工程路径无法解析")
		}
		demoChecks = filepath.Join(base, "checks", "demo")
		if _, err := checkDemoDirs(base, demo); err != nil {
			return nil, err
		}
		if err := checkEmptyRealDir(demoChecks, "固定验收测试树", "check.js"); err != nil {
			return nil, err
		}
	}
	cfg := Config{Version: 1, Isolation: isolation, Image: DefaultImage, VerifierImage: DefaultImage, Network: NetworkBridge,
		base: base}
	if opts.Image != "" {
		cfg.Image, cfg.VerifierImage = opts.Image, opts.Image
	}
	if isolation == IsolationBoxLite {
		if opts.BoxLite == nil {
			opts.BoxLite, err = LoadBoxLiteRegistration("")
			if err != nil {
				return nil, err
			}
		}
		cfg.BoxLite, cfg.Network = opts.BoxLite, NetworkNone
		agents := slices.Clone(opts.Profiles)
		if len(agents) == 0 {
			for _, agent := range []string{AgentMcode, AgentCodex} {
				if _, exists := cfg.BoxLite.Models[agent]; exists {
					agents = append(agents, agent)
				}
			}
		}
		if len(agents) == 0 {
			return nil, configErr("BoxLite 缺少已登记的 Agent 和模型路由")
		}
		for _, agent := range agents {
			p, err := BoxLiteProfilePreview(cfg.BoxLite, strings.TrimSpace(agent))
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(base, 0o700); err != nil {
				return nil, err
			}
			if _, err := PreflightBoxLite(ctx, cfg.BoxLite, base, p); err != nil {
				return nil, err
			}
			cfg.Profiles = append(cfg.Profiles, p)
			res.Profiles = append(res.Profiles, p.Ref)
		}
	} else {
		home, _ := os.UserHomeDir()
		presets, err := profilePresets(home, opts.Profiles)
		if err != nil {
			return nil, err
		}
		cfg.Profiles = presets
		for _, p := range cfg.Profiles {
			res.Profiles = append(res.Profiles, p.Ref)
		}
	}
	if opts.Proxy != nil {
		if opts.Proxy.Upstream == "" || opts.Proxy.Bind == "" {
			return nil, configErr("--codex-proxy-upstream 与 --codex-proxy-bind 必须同时给出")
		}
		cfg.ProxyRoutes = []ProxyRouteConfig{{Ref: DefaultProxyRef, Upstream: opts.Proxy.Upstream, Bind: opts.Proxy.Bind, AllowedHosts: DefaultProxyAllowedHosts}}
		for i := range cfg.Profiles {
			if cfg.Profiles[i].Agent != AgentCodex {
				continue
			}
			iso := cfg.ProfileIsolation(cfg.Profiles[i])
			_, mode := profileNetwork(&cfg, cfg.Profiles[i])
			if iso == IsolationDocker && mode == NetworkBridge {
				cfg.Profiles[i].ProxyRoute = DefaultProxyRef
			}
		}
	}
	usedWorkspace := map[string]bool{}
	nextRef := func(name string) string {
		ref := safeRef(name)
		for i := 2; usedWorkspace[ref]; i++ {
			ref = fmt.Sprintf("%s-%d", safeRef(name), i)
		}
		usedWorkspace[ref] = true
		return ref
	}
	var demoRef string
	if opts.Demo != "" {
		res.DemoDir = demo
		demoRef = nextRef("demo")
		cfg.Workspaces = append(cfg.Workspaces, WorkspaceConfig{Ref: demoRef, Label: filepath.Base(demo), Path: demo,
			VerifierRefs: []string{DemoVerifierRef},
			ReadOnly:     []ReadRootConfig{{Ref: "notes", Label: "演示说明", Path: demo + "-notes"}}})
		cfg.Verifiers = append(cfg.Verifiers, VerifierConfig{Ref: DemoVerifierRef, WorkspaceRef: demoRef, Label: "库存：小于 5 返回 low，其余返回 ok",
			Argv: fixedCheckArgv(), ReadRoot: demoChecks, AllowedPaths: []string{"stock.js"}})
		res.Verifiers = append(res.Verifiers, DemoVerifierRef)
	}
	var lastWorkspace *WorkspaceConfig
	for _, ws := range opts.Workspaces {
		path, err := filepath.Abs(ws)
		if err != nil || !filepath.IsAbs(path) {
			return nil, configErr("工程路径无法解析")
		}
		if err := cfg.checkDir(path); err != nil {
			return nil, err
		}
		cfg.Workspaces = append(cfg.Workspaces, WorkspaceConfig{Ref: nextRef(filepath.Base(path)), Label: filepath.Base(path), Path: path})
		lastWorkspace = &cfg.Workspaces[len(cfg.Workspaces)-1]
		res.Workspaces = append(res.Workspaces, lastWorkspace.Ref)
	}
	if len(opts.ReadRoots) > 0 && lastWorkspace == nil && len(cfg.Workspaces) > 0 {
		lastWorkspace = &cfg.Workspaces[0]
	}
	for i, rr := range opts.ReadRoots {
		if lastWorkspace == nil {
			return nil, configErr("--read-root 必须写在对应的 --workspace 之后")
		}
		path, err := filepath.Abs(rr)
		if err != nil || !filepath.IsAbs(path) {
			return nil, configErr("只读参考路径无法解析")
		}
		if err := cfg.checkDir(path); err != nil {
			return nil, err
		}
		lastWorkspace.ReadOnly = append(lastWorkspace.ReadOnly, ReadRootConfig{Ref: fmt.Sprintf("read-%d", i+1), Label: filepath.Base(path), Path: path})
	}
	if opts.Checks != "" {
		if lastWorkspace == nil {
			return nil, configErr("--checks 必须写在对应的 --workspace 之后")
		}
		checks, err := filepath.Abs(opts.Checks)
		if err != nil || !filepath.IsAbs(checks) {
			return nil, configErr("测试树路径无法解析")
		}
		if err := cfg.checkDir(checks); err != nil {
			return nil, err
		}
		if len(opts.Allow) == 0 {
			return nil, configErr("固定验收器必须用 --allow 写明允许改动的相对路径")
		}
		lastWorkspace.VerifierRefs = append(lastWorkspace.VerifierRefs, ProjectVerifierRef)
		cfg.Verifiers = append(cfg.Verifiers, VerifierConfig{Ref: ProjectVerifierRef, WorkspaceRef: lastWorkspace.Ref, Label: "工程固定验收：" + filepath.Base(checks),
			Argv: fixedCheckArgv(), ReadRoot: checks, AllowedPaths: opts.Allow, ManagedAssertions: opts.ManagedAssertions})
		res.Verifiers = append(res.Verifiers, ProjectVerifierRef)
	}
	// 显式固定工作空间身份：单工程沿用原工程看板身份，无工程或多工程使用应用私有独立空间，重排工程不再串看板。
	wsLabel := strings.TrimSpace(opts.WorkspaceLabel)
	switch {
	case strings.TrimSpace(opts.WorkspaceID) != "" || strings.TrimSpace(opts.WorkspaceRoot) != "":
		wsRoot := strings.TrimSpace(opts.WorkspaceRoot)
		if wsRoot != "" {
			var absErr error
			wsRoot, absErr = filepath.Abs(wsRoot)
			if absErr != nil {
				return nil, configErr("工作空间路径无法解析")
			}
		}
		cfg.Workspace = &BoardWorkspaceConfig{ID: strings.TrimSpace(opts.WorkspaceID), Label: wsLabel, Root: wsRoot}
	case len(cfg.Workspaces) == 1:
		if wsLabel == "" {
			wsLabel = cfg.Workspaces[0].Label
		}
		cfg.Workspace = &BoardWorkspaceConfig{ID: WorkspaceIDForPath(cfg.Workspaces[0].Path), Label: wsLabel}
	default:
		if wsLabel == "" {
			wsLabel = filepath.Base(base)
		}
		cfg.Workspace = &BoardWorkspaceConfig{ID: WorkspaceIDForPath(filepath.Join(base, "workspace")), Label: wsLabel}
	}
	// 写盘前先校验完整配置（跳过尚未创建的 demo 目录与 demo 验收器），确保配置非法时不落任何 demo 文件。
	if err := precheckInitConfig(cfg, demoRef); err != nil {
		return nil, err
	}
	if err := mkdirPrivate(base); err != nil {
		return nil, err
	}
	for _, sub := range []string{"runtime", "artifacts", "checks", "workspace"} {
		if err := mkdirPrivate(filepath.Join(base, sub)); err != nil {
			return nil, err
		}
	}
	if opts.Demo != "" {
		if err := writeDemo(base, demo); err != nil {
			return nil, err
		}
		if err := writeDemoChecks(demoChecks); err != nil {
			return nil, err
		}
	}
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	res.WorkspaceID = cfg.ResolveWorkspace().ID
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&cfg); err != nil {
		return nil, configErr("受信配置无法序列化")
	}
	_ = enc.Close()
	if err := writeNew(res.ConfigPath, buf.Bytes()); err != nil {
		return nil, err
	}
	token, err := NewToken()
	if err != nil {
		return nil, err
	}
	if err := writeNew(res.ConnectionPath, mustJSON(Connection{Token: token})); err != nil {
		return nil, err
	}
	return res, nil
}

func safeRef(name string) string {
	ref := unsafeRefChars.ReplaceAllString(strings.ToLower(filepath.Base(name)), "-")
	ref = strings.Trim(ref, "-")
	if len(ref) > 24 {
		ref = ref[:24]
	}
	if ref == "" {
		ref = "project"
	}
	return ref
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func mkdirPrivate(path string) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
			return configErr("私有目录必须是 0700 的真实目录：" + filepath.Base(path))
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return configErr("无法创建私有目录：" + filepath.Base(path))
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return configErr("无法创建私有目录：" + filepath.Base(path))
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return configErr("私有目录必须是 0700 的真实目录：" + filepath.Base(path))
	}
	return nil
}

func writeNew(path string, data []byte) error {
	return writeNewMode(path, data, 0o600)
}

func writeNewMode(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return configErr("文件已存在，不覆盖：" + filepath.Base(path))
		}
		return configErr("无法写入：" + filepath.Base(path))
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return configErr("无法写入：" + filepath.Base(path))
	}
	if err := f.Close(); err != nil {
		return configErr("无法写入：" + filepath.Base(path))
	}
	return nil
}

func checkEmptyRealDir(dir, label string, files ...string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return configErr("无法检查" + label)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return configErr(label + "不能是符号链接")
	}
	if !info.IsDir() {
		return configErr(label + "必须为空目录，不能是已有文件")
	}
	for _, name := range files {
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return configErr("目标文件不能是符号链接：" + name)
			}
			return configErr("文件已存在，不覆盖：" + name)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return configErr("无法检查目标文件：" + name)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return configErr("无法读取" + label)
	}
	if len(entries) > 0 {
		return configErr(label + "必须为空，不覆盖已有文件")
	}
	return nil
}

func ensureRealDir(dir, label string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return configErr("无法创建" + label)
	}
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return configErr(label + "不能是符号链接")
	}
	return nil
}

func checkDemoDirs(base, demo string) (string, error) {
	demo = filepath.Clean(demo)
	notes := demo + "-notes"
	if overlaps(filepath.Join(base, "runtime"), demo) || overlaps(base, demo) || overlaps(base, notes) {
		return "", configErr("演示工程与说明目录不能放在应用私有目录内")
	}
	if err := checkEmptyRealDir(demo, "演示工程目录", "stock.js", "readme.md"); err != nil {
		return "", err
	}
	if err := checkEmptyRealDir(notes, "演示说明目录", "notes.md"); err != nil {
		return "", err
	}
	return notes, nil
}

const (
	demoStock  = "module.exports = (n) => \"ok\";\n"
	demoReadme = "# 库存示例\n\nstock(n) 目前对任何输入都返回 \"ok\"；目标规则为库存小于 5 返回 \"low\"，其余返回 \"ok\"。\n"
	demoNotes  = "# 业务规则（只读参考）\n\n库存小于 5 时缺货风险高，应返回 \"low\"；其余库存返回 \"ok\"。\n"
	demoCheck  = `const stock = require('/candidate/stock.js');
const cases = [1, 4, 5, 9].map((n) => [n, stock(n)]);
const ok = stock(1) === 'low' && stock(4) === 'low' && stock(5) === 'ok' && stock(9) === 'ok';
console.log(JSON.stringify({ ok, cases }));
process.exit(ok ? 0 : 1);
`
)

// writeDemo 只在新的空目录生成合成工程与一份只读说明，不触碰任何已有文件。
func writeDemo(base, demo string) error {
	demo = filepath.Clean(demo)
	notes, err := checkDemoDirs(base, demo)
	if err != nil {
		return err
	}
	if err := ensureRealDir(demo, "演示工程目录"); err != nil {
		return err
	}
	if err := writeNewMode(filepath.Join(demo, "stock.js"), []byte(demoStock), 0o644); err != nil {
		return err
	}
	if err := writeNewMode(filepath.Join(demo, "readme.md"), []byte(demoReadme), 0o644); err != nil {
		return err
	}
	if err := ensureRealDir(notes, "演示说明目录"); err != nil {
		return err
	}
	if err := writeNewMode(filepath.Join(notes, "notes.md"), []byte(demoNotes), 0o644); err != nil {
		return err
	}
	return nil
}

func writeDemoChecks(path string) error {
	if err := checkEmptyRealDir(path, "固定验收测试树", "check.js"); err != nil {
		return err
	}
	if err := ensureRealDir(path, "固定验收测试树"); err != nil {
		return err
	}
	return writeNewMode(filepath.Join(path, "check.js"), []byte(demoCheck), 0o644)
}

// fixedCheckArgv 给出固定验收命令。验收 Argv 约定是容器内的完整命令：argv[0] 由 verifier 显式设为 entrypoint，
// 不依赖镜像自带的 ENTRYPOINT，也不按镜像引用猜测。任何镜像（含显式裸 ID 或新构建 ID）都写成 node 加脚本路径。
func fixedCheckArgv() []string {
	return []string{"node", verifierCheckScript}
}

const hostModelUnreadable = "host-model-unreadable"

func isModelUnconfigured(model, modelRef string) bool {
	return model == "" || modelRef == "" || model == hostModelUnreadable || modelRef == hostModelUnreadable
}

func precheckInitConfig(cfg Config, demoRef string) error {
	pre := cfg
	pre.Profiles = make([]ProfileConfig, len(cfg.Profiles))
	for i, p := range cfg.Profiles {
		pre.Profiles[i] = p
	}
	pre.ProxyRoutes = append([]ProxyRouteConfig(nil), cfg.ProxyRoutes...)
	if cfg.Workspace != nil {
		ws := *cfg.Workspace
		pre.Workspace = &ws
	}
	pre.Workspaces = make([]WorkspaceConfig, 0, len(cfg.Workspaces))
	for _, w := range cfg.Workspaces {
		if demoRef != "" && w.Ref == demoRef {
			continue
		}
		pre.Workspaces = append(pre.Workspaces, w)
	}
	pre.Verifiers = make([]VerifierConfig, 0, len(cfg.Verifiers))
	for _, v := range cfg.Verifiers {
		if demoRef != "" && v.WorkspaceRef == demoRef {
			continue
		}
		pre.Verifiers = append(pre.Verifiers, v)
	}
	return pre.normalize()
}

// profilePresets 给出所请求的 Agent 档位。模型、供应商与非秘密凭据指纹均直接取自宿主现有配置的
// 非秘密字段，与 PreviewAgentProfile 走同一选择逻辑，不做替换、猜测或枚举；缺失或不受支持时以
// host-model-unreadable 占位标记不可用，不阻断其它档位或无关咨询。
func profilePresets(home string, want []string) ([]ProfileConfig, error) {
	agents := []string{AgentMcode, AgentCodex, AgentPi}
	if len(want) > 0 {
		agents = make([]string, 0, len(want))
		for _, name := range want {
			agent, ok := canonicalPresetAgent(name)
			if !ok {
				return nil, configErr("未知的 --profile，只接受 mcode、codex、pi（不支持 claude）")
			}
			agents = append(agents, agent)
		}
	}
	out := make([]ProfileConfig, 0, len(agents))
	for _, agent := range agents {
		if prof, err := resolveHostAgentProfile(home, agent); err == nil {
			out = append(out, prof)
			continue
		}
		out = append(out, unconfiguredProfilePreset(agent))
	}
	return out, nil
}

// Connection 是界面连接共享后台所需的私有配置。Token 是本应用生成的授权，不是任何模型的 API Key。
type Connection struct {
	URL               string `json:"url"`
	Token             string `json:"token"`
	BackendInstanceID string `json:"backend_instance_id"`
}

// NewToken 生成 24 个十六进制字符的本应用后台凭据。
func NewToken() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", configErr("随机数不可用")
	}
	return hex.EncodeToString(buf), nil
}

// ReadConnection 读取 0600 的连接文件；权限过宽即拒绝，避免凭据被其他用户读取。
func ReadConnection(path string) (Connection, error) {
	var c Connection
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return c, configErr("连接文件必须是 0600 的普通文件")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c, configErr("无法读取连接文件")
	}
	if err := json.Unmarshal(data, &c); err != nil || len(c.Token) < 12 || len(c.Token) > 24 {
		return c, configErr("连接文件内容不合法")
	}
	return c, nil
}

// WriteConnection 原子更新连接文件，保持 0600。
func WriteConnection(path string, c Connection) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, mustJSON(c), 0o600); err != nil {
		return configErr("无法写入连接文件")
	}
	if err := os.Chmod(tmp, 0o600); err != nil || os.Rename(tmp, path) != nil {
		return configErr("无法更新连接文件")
	}
	return nil
}
