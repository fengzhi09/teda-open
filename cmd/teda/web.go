package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"teda/internal/backendlaunch"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const webOpenTimeout = 15 * time.Second

const defaultWebAddr = "127.0.0.1:4200"

const webUsage = `用法：
  teda web [-c FILE] [-a ADDR]
  teda web -h
  teda web -v

参数：
  -c FILE  配置文件路径（JSON 或 YAML），支持 addr、projects_root、projects、backend_url、backend_config、current 可选字段
  -a ADDR  监听地址，默认 127.0.0.1:4200；例如 0.0.0.0:4200 绑定非回环地址，优先于配置文件中的 addr
  -v       打印版本信息并立即退出
  -h       打印本帮助并立即退出

说明：
  默认启动本机多工程网页工作台，启动后只向标准输出打印一行真实访问地址（http://...）。
  projects 支持 "名称=目录" 列表、{"名称": "目录"} 映射或 [{label, root}] 列表。
  本命令绝不自动打开浏览器，绝不输出原生凭据，也绝不在 URL 中携带凭据。
`

type webFlags struct {
	configFile string
	addr       string
	version    bool
}

func parseWebFlags(args []string, out io.Writer) (webFlags, bool, error) {
	set := newFlagSet("web")
	configFile := set.String("c", "", "配置文件路径（JSON 或 YAML）")
	addr := set.String("a", "", "监听地址，默认 127.0.0.1:4200")
	versionFlag := set.Bool("v", false, "打印版本信息并退出")
	helpFlag := set.Bool("h", false, "打印帮助并退出")
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(out, webUsage)
			return webFlags{}, true, nil
		}
		return webFlags{}, false, errors.New("web 参数错误，输入 teda web -h 查看用法")
	}
	if *helpFlag {
		_, _ = io.WriteString(out, webUsage)
		return webFlags{}, true, nil
	}
	if set.NArg() > 0 {
		return webFlags{}, false, errors.New("web 不接受位置参数")
	}
	return webFlags{
		configFile: strings.TrimSpace(*configFile),
		addr:       strings.TrimSpace(*addr),
		version:    *versionFlag,
	}, false, nil
}

type webProjectSpecList []webProjectSpec

type webProjectEntry struct {
	Label string `json:"label" yaml:"label"`
	Root  string `json:"root" yaml:"root"`
}

func parseWebProjectPair(value string) (webProjectSpec, error) {
	label, root, ok := strings.Cut(value, "=")
	label, root = strings.TrimSpace(label), strings.TrimSpace(root)
	if !ok || label == "" || root == "" {
		return webProjectSpec{}, errors.New("工程配置项必须为名称=目录")
	}
	return webProjectSpec{label: label, root: root}, nil
}

func (l *webProjectSpecList) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*l = nil
		return nil
	}
	if trimmed[0] == '{' {
		var m map[string]string
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return errors.New("projects 映射必须是 名称: 目录 字符串对")
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(webProjectSpecList, 0, len(keys))
		for _, k := range keys {
			spec, err := parseWebProjectPair(k + "=" + m[k])
			if err != nil {
				return err
			}
			out = append(out, spec)
		}
		*l = out
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return errors.New("projects 必须是数组或 名称: 目录 映射")
	}
	out := make(webProjectSpecList, 0, len(items))
	for _, item := range items {
		it := bytes.TrimSpace(item)
		var spec webProjectSpec
		if len(it) > 0 && it[0] == '"' {
			var s string
			if json.Unmarshal(it, &s) != nil {
				return errors.New("projects 字符串解析失败")
			}
			var err error
			spec, err = parseWebProjectPair(s)
			if err != nil {
				return err
			}
		} else {
			var entry webProjectEntry
			if err := json.Unmarshal(it, &entry); err != nil {
				return errors.New("projects 对象须含 label 和 root")
			}
			entry.Label, entry.Root = strings.TrimSpace(entry.Label), strings.TrimSpace(entry.Root)
			if entry.Label == "" || entry.Root == "" {
				return errors.New("projects 对象的 label 和 root 均不能为空")
			}
			spec = webProjectSpec{label: entry.Label, root: entry.Root}
		}
		out = append(out, spec)
	}
	*l = out
	return nil
}

func (l *webProjectSpecList) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == 0 || node.Tag == "!!null" {
		*l = nil
		return nil
	}
	if node.Kind == yaml.MappingNode {
		out := make(webProjectSpecList, 0, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			var k, v string
			if node.Content[i].Decode(&k) != nil || node.Content[i+1].Decode(&v) != nil {
				return errors.New("projects 映射必须是 名称: 目录 字符串对")
			}
			spec, err := parseWebProjectPair(k + "=" + v)
			if err != nil {
				return err
			}
			out = append(out, spec)
		}
		*l = out
		return nil
	}
	if node.Kind != yaml.SequenceNode {
		return errors.New("projects 必须是数组或 名称: 目录 映射")
	}
	out := make(webProjectSpecList, 0, len(node.Content))
	for _, item := range node.Content {
		var spec webProjectSpec
		if item.Kind == yaml.ScalarNode {
			var s string
			if item.Decode(&s) != nil {
				return errors.New("projects 字符串解析失败")
			}
			var err error
			spec, err = parseWebProjectPair(s)
			if err != nil {
				return err
			}
		} else {
			var entry webProjectEntry
			if err := item.Decode(&entry); err != nil {
				return errors.New("projects 对象须含 label 和 root")
			}
			entry.Label, entry.Root = strings.TrimSpace(entry.Label), strings.TrimSpace(entry.Root)
			if entry.Label == "" || entry.Root == "" {
				return errors.New("projects 对象的 label 和 root 均不能为空")
			}
			spec = webProjectSpec{label: entry.Label, root: entry.Root}
		}
		out = append(out, spec)
	}
	*l = out
	return nil
}

type webLaunchConfig struct {
	Addr          string
	Projects      []webProjectSpec
	ProjectsRoot  string
	BackendURL    string
	BackendConfig string
	Current       bool
}

func resolveWebAddr(cliAddr, configAddr string) (string, error) {
	addr := strings.TrimSpace(cliAddr)
	if addr == "" {
		addr = strings.TrimSpace(configAddr)
	}
	if addr == "" {
		addr = defaultWebAddr
	}
	if err := validateWebListenAddr(addr); err != nil {
		return "", err
	}
	return addr, nil
}

func validateWebListenAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || strings.TrimSpace(host) == "" || strings.ContainsAny(host, " \r\n\t") {
		return errors.New("监听地址必须是有效的 host:port（例如 127.0.0.1:4200）")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return errors.New("监听端口必须是 0 到 65535 之间的整数")
	}
	return nil
}

func loadWebLaunchConfig(path string) (webLaunchConfig, error) {
	var cfg webLaunchConfig
	f, err := os.Open(path)
	if err != nil {
		return cfg, fmt.Errorf("无法读取 web 配置文件：%w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return cfg, errors.New("web 配置文件无法读取或超过 1MB 上限")
	}
	var fileCfg struct {
		Addr          string             `json:"addr" yaml:"addr"`
		ProjectsRoot  string             `json:"projects_root" yaml:"projects_root"`
		Projects      webProjectSpecList `json:"projects" yaml:"projects"`
		BackendURL    string             `json:"backend_url" yaml:"backend_url"`
		BackendConfig string             `json:"backend_config" yaml:"backend_config"`
		Current       bool               `json:"current" yaml:"current"`
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return cfg, errors.New("web 配置文件为空")
	}
	if trimmed[0] == '{' {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		if err := dec.Decode(&fileCfg); err != nil {
			return cfg, fmt.Errorf("web JSON 配置解析失败：%w", err)
		}
		if dec.Decode(new(any)) != io.EOF {
			return cfg, errors.New("web JSON 配置包含多余内容")
		}
	} else if err := yaml.Unmarshal(trimmed, &fileCfg); err != nil {
		return cfg, fmt.Errorf("web YAML 配置解析失败：%w", err)
	}
	cfg = webLaunchConfig{
		Addr:          strings.TrimSpace(fileCfg.Addr),
		Projects:      []webProjectSpec(fileCfg.Projects),
		ProjectsRoot:  strings.TrimSpace(fileCfg.ProjectsRoot),
		BackendURL:    strings.TrimSpace(fileCfg.BackendURL),
		BackendConfig: strings.TrimSpace(fileCfg.BackendConfig),
		Current:       fileCfg.Current,
	}
	if cfg.Addr != "" {
		if err := validateWebListenAddr(cfg.Addr); err != nil {
			return cfg, err
		}
	}
	if cfg.Current && (cfg.BackendURL != "" || cfg.BackendConfig != "" || len(cfg.Projects) > 0 || cfg.ProjectsRoot != "") {
		return cfg, errors.New("current 不能与 backend_url、backend_config、projects 或 projects_root 同时配置")
	}
	if cfg.BackendURL != "" && cfg.BackendConfig != "" {
		return cfg, errBackendMutex
	}
	if len(cfg.Projects) > 0 && (cfg.ProjectsRoot != "" || cfg.BackendURL != "" || cfg.BackendConfig != "" || cfg.Current) {
		return cfg, errors.New("projects 不能与 projects_root、backend_url、backend_config 或 current 同时配置")
	}
	if cfg.ProjectsRoot != "" && (cfg.BackendURL != "" || cfg.BackendConfig != "" || cfg.Current) {
		return cfg, errors.New("projects_root 不能与 backend_url、backend_config 或 current 同时配置")
	}
	return cfg, nil
}

// webRunOptions 控制 teda web 的运行上下文与输出，便于独立测试而不影响真实用户目录或进程。
type webRunOptions struct {
	Root         string
	Out          io.Writer
	OnReady      func(info uiclient.WebAccessInfo, mode string, ephemeral bool)
	WaitSignal   func(ctx context.Context)
	Binary       string
	ReadyTimeout time.Duration
	hostConfig   webHostConfig
	addr         string
}

// runWeb 是 teda web 子命令入口。绝不自动打开浏览器，绝不输出原生凭据，绝不在 URL 中携带凭据。
func runWeb(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runWebWithOptions(ctx, args, webRunOptions{
		Out: os.Stdout,
	})
}

func runWebWithOptions(ctx context.Context, args []string, runOpts webRunOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	out := runOpts.Out
	if out == nil {
		out = os.Stdout
	}
	opts, helped, err := parseWebFlags(args, out)
	if helped || err != nil {
		return err
	}
	if opts.version {
		fmt.Fprintln(out, "teda "+version)
		return nil
	}
	var launch webLaunchConfig
	if opts.configFile != "" {
		launch, err = loadWebLaunchConfig(opts.configFile)
		if err != nil {
			return err
		}
	}
	addr, err := resolveWebAddr(opts.addr, launch.Addr)
	if err != nil {
		return err
	}

	backendURL := explicitBackendURL(launch.BackendURL)
	root := strings.TrimSpace(runOpts.Root)
	singleProject := launch.Current || launch.BackendConfig != "" || backendURL != "" ||
		(len(launch.Projects) == 0 && launch.ProjectsRoot == "" && root != "")
	if !singleProject {
		cfg, err := loadWebHostConfig()
		if err != nil {
			return err
		}
		runOpts.hostConfig = cfg
		runOpts.addr = addr
		return runWebProjects(ctx, launch.Projects, launch.ProjectsRoot, out, runOpts)
	}

	var (
		client    *uiclient.Client
		modeLabel string
		ephemeral bool
		cleanup   func()
	)
	defer func() {
		if cleanup != nil {
			cleanup()
		}
	}()

	switch {
	case launch.BackendConfig != "":
		client, _, err = connectBackendConfig(launch.BackendConfig)
		if err != nil {
			return err
		}
		modeLabel = "共享后台（backend_config）"

	case backendURL != "":
		client, _, err = connectExplicit(backendURL)
		if err != nil {
			return err
		}
		modeLabel = "显式后台（backend_url）"

	default:
		if root == "" {
			root, err = os.Getwd()
			if err != nil {
				return fmt.Errorf("无法读取当前工作目录：%w", err)
			}
		}
		project, pErr := connectWebProject(ctx, root, runOpts)
		if pErr != nil {
			return pErr
		}
		client, modeLabel, ephemeral, cleanup = project.client, project.mode, project.ephemeral, project.release
	}

	openCtx, cancel := context.WithTimeout(ctx, webOpenTimeout)
	defer cancel()
	info, err := client.PrepareWebAccess(openCtx)
	if err != nil {
		return err
	}

	fmt.Fprintln(out, info.URL)
	if runOpts.OnReady != nil {
		runOpts.OnReady(info, modeLabel, ephemeral)
	}
	if ephemeral {
		if runOpts.WaitSignal != nil {
			runOpts.WaitSignal(ctx)
		} else {
			<-ctx.Done()
		}
	}
	return nil
}

type webProjectConnection struct {
	client    *uiclient.Client
	caps      uiprotocol.CapabilitiesOut
	mode      string
	ephemeral bool
	release   func()
}

func connectWebProject(ctx context.Context, root string, runOpts webRunOptions) (webProjectConnection, error) {
	handle, err := backendlaunch.ConnectManaged(ctx, backendlaunch.ManagedConnectOptions{
		Root: root, Binary: runOpts.Binary, ReadyTimeout: runOpts.ReadyTimeout,
	})
	if err == nil {
		mode := "受管共享后台（复用运行中服务）"
		if handle.Started {
			mode = "受管共享后台（已自动启动）"
		}
		return webProjectConnection{client: handle.Client, caps: handle.Caps, mode: mode, release: func() { _ = handle.Release() }}, nil
	}
	if !errors.Is(err, backendlaunch.ErrNoManagedConfig) {
		return webProjectConnection{}, fmt.Errorf("无法连接当前工程已登记的受管共享后台：%w", err)
	}
	shared, err := backendlaunch.ConnectSharedEphemeral(ctx, backendlaunch.SharedEphemeralConnectOptions{
		Root: root, Binary: runOpts.Binary, ReadyTimeout: runOpts.ReadyTimeout,
		BoxLiteRegistration: runOpts.hostConfig.boxLiteRegistration,
	})
	if err != nil {
		return webProjectConnection{}, fmt.Errorf("启动本机临时网页后台失败：%w", err)
	}
	mode := "临时本机服务（复用运行中同工程共享服务）"
	if shared.Started {
		mode = "临时本机服务（当前工程未登记）"
	}
	return webProjectConnection{client: shared.Client, caps: shared.Caps, mode: mode, ephemeral: true, release: func() { _ = shared.Release() }}, nil
}
