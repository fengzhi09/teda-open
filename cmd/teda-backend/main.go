// Command teda-backend 是独立 JSON 后台：只监听回环，只接受结构化 JSON 请求。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"teda/internal/roleprompt"
	"time"

	"teda/internal/backend"
	"teda/internal/backendlaunch"
	"teda/internal/l2config"
	"teda/internal/l3model"
	"teda/internal/sessioncatalog"
	"teda/internal/suitebilling"
	"teda/internal/taskruntime"
)

type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("路径不能为空")
	}
	*l = append(*l, value)
	return nil
}

type presalesRegistrationFlags stringList

func (l *presalesRegistrationFlags) String() string {
	values := slices.Clone(*l)
	slices.Sort(values)
	encoded, _ := json.Marshal(values)
	return string(encoded)
}

func (l *presalesRegistrationFlags) Set(value string) error {
	if value == "" {
		return nil
	}
	return (*stringList)(l).Set(value)
}

type readiness struct {
	Address           string `json:"address"`
	HTTPURL           string `json:"http_url"`
	BackendInstanceID string `json:"backend_instance_id"`
}

func main() {
	if isProcGuardHelperInvocation(os.Args[1:]) {
		os.Exit(runProcGuardHelperMain(os.Args[2:], os.Stderr))
	}
	registerBackendProcGuardHelper()
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "teda-backend: "+err.Error())
		if errors.Is(err, taskruntime.ErrStateVersion) {
			os.Exit(exitIncompatibleTaskState)
		}
		os.Exit(1)
	}
}

func run(argv []string) error {
	if len(argv) > 0 && argv[0] == "criterion-receipt-import" {
		return runImportCriterionReceipt(argv[1:], os.Stdin)
	}
	if len(argv) > 0 && argv[0] == "candidate-export" {
		return runCandidateExport(argv[1:], os.Stdin, os.Stdout)
	}
	if len(argv) > 0 && argv[0] == "stop-owner" {
		return stopExecutionOwner(argv[1:])
	}
	if len(argv) > 0 && argv[0] == "init" {
		return runInit(argv[1:])
	}
	if len(argv) > 0 && argv[0] == "preflight" {
		return runPreflight(argv[1:], os.Stdout)
	}
	if len(argv) == 0 || argv[0] != "serve" {
		return errors.New("用法：teda-backend init --base DIR [--isolation boxlite|docker] [--demo DIR] [--workspace DIR]... | teda-backend preflight [--config PATH] [--profile mcode|codex] | teda-backend serve --config PATH | teda-backend serve --workspace DIR [--read-root DIR]... --listen 127.0.0.1:0")
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	workspace := fs.String("workspace", "", "固定工作区根目录")
	listen := fs.String("listen", "127.0.0.1:0", "回环监听地址")
	parentControl := fs.Bool("parent-control", false, "显式启用后，父进程关闭 stdin 时退出")
	configPath := fs.String("config", "", "受信配置文件；给出后进入共享任务后台模式")
	connectionPath := fs.String("connection", "", "私有连接文件，默认为 --config 同目录的 connection.json")
	ownerAddress := fs.String("execution-owner-address", "", "内部：独立所有者使用的公开连接地址")
	holderLock := fs.String("holder-lock", "", "可选：未登记共享临时后台的持有者锁文件路径（须与 --server-lock、--runtime-lock、--discovery-file 同用）")
	serverLock := fs.String("server-lock", "", "可选：未登记共享临时后台的服务存活锁文件路径")
	runtimeLock := fs.String("runtime-lock", "", "可选：未登记共享临时后台的运行时互斥锁文件路径")
	discoveryFile := fs.String("discovery-file", "", "可选：未登记共享临时后台的私有发现文件路径")
	var presalesRegistrations presalesRegistrationFlags
	fs.Var(&presalesRegistrations, "presales-suite-registration", "受信账本私有目录中的外来售前委托登记 JSON，可重复")
	suiteBillingDir := fs.String("suite-billing-dir", os.Getenv(suitebilling.HostDirEnv), "可选：启用本机套件账单预览的受信私有状态目录")
	l3ConfigPath := fs.String("l3-config", "", "可选：显式指定 L3 独立模型或固定顾问配置文件路径")
	chatTurnTimeout := fs.Duration("chat-turn-timeout", 0, "可选：聊天单轮显式时限（如 10m）；0 表示不设默认截断，仅由取消与上下文控制")
	adviserSandboxMode := fs.String("adviser-sandbox", "", "可选：顾问/基础 Agent 操作系统沙箱策略（auto|off|optional|required）")

	adviserToolBoundary := fs.String("adviser-tool-boundary", "", "可选：顾问工具边界策略（compat 兼容默认并披露风险 | strict 未核实边界硬拒绝）")
	trustedSecretConfigPath := fs.String("trusted-secret-config", "", "可选：显式启用本机受信凭据私有管道的 0600 JSON 配置文件路径（默认关闭）")
	trustedSecretFD := fs.Int("trusted-secret-fd", 0, "可选：部署者预先连接的本机 AF_UNIX 受信凭据管道文件描述符（>=3，须与 --trusted-secret-config 同用）")
	var readRoots, allowFiles, skillRoots stringList
	fs.Var(&readRoots, "read-root", "额外的只读根目录，可重复")
	fs.Var(&allowFiles, "allow-file", "精确单文件授权，可重复")
	fs.Var(&skillRoots, "skill-root", "技能根目录，可重复")

	if err := fs.Parse(argv[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("serve 不接受位置参数")
	}
	if *ownerAddress != "" && (*configPath == "" || !executionOwnerSupported) {
		return errors.New("独立执行所有者必须使用受管配置")
	}
	if *chatTurnTimeout < 0 {
		return errors.New("--chat-turn-timeout 不能为负")
	}
	// 共享任务后台模式：任务寿命属于后台进程，不随某个界面退出；--parent-control 不得与之同用。
	var opened *l2config.Opened
	var connPath string
	var conn l2config.Connection
	var owner *executionOwner
	openedClosed := false
	token := os.Getenv("TEDA_BACKEND_TOKEN")
	sharedOpts := sharedEphemeralOptions{
		HolderLock:    *holderLock,
		ServerLock:    *serverLock,
		RuntimeLock:   *runtimeLock,
		DiscoveryFile: *discoveryFile,
	}
	if *configPath != "" {
		if *workspace != "" || len(readRoots) > 0 || len(allowFiles) > 0 || len(skillRoots) > 0 || *parentControl || sharedOpts.enabled() {
			return errors.New("--config 模式不能与 --workspace、--read-root、--allow-file、--skill-root、--parent-control 或未登记共享锁参数同用")
		}
		cfg, err := l2config.Load(*configPath)
		if err != nil {
			return err
		}
		connPath = *connectionPath
		if connPath == "" {
			connPath = filepath.Join(cfg.Base(), "connection.json")
		}
		conn, err = l2config.ReadConnection(connPath)
		if err != nil {
			return err
		}
		token = conn.Token
		if executionOwnerSupported {
			binding, err := loadExecutionOwnerBinding(cfg, connPath, token, fs)
			if err != nil {
				return err
			}
			if *ownerAddress == "" {
				return serveExecutionRelay(binding, argv, *listen, *trustedSecretFD)
			}
			owner, err = openExecutionOwner(binding, *ownerAddress)
			if err != nil {
				return err
			}
			defer owner.close()
		}
		opened, err = l2config.Open(cfg)
		if err != nil {
			return err
		}
		// Open 之后的任何退出路径都先有界停运行时、再关 broker relay；正常收尾路径置位后不再重复。
		defer func() {
			if opened != nil && !openedClosed {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 45*time.Second)
				defer stopCancel()
				if err := opened.Close(stopCtx); err != nil {
					fmt.Fprintln(os.Stderr, "teda-backend: task runtime stop unconfirmed: "+err.Error())
				}
			}
		}()
	}
	var sharedLife *sharedEphemeralLifecycle
	if sharedOpts.enabled() {
		if *parentControl || len(allowFiles) > 0 || strings.TrimSpace(*connectionPath) != "" || strings.TrimSpace(*workspace) == "" {
			return errors.New("未登记共享临时后台模式必须指定 --workspace，且不能与 --config、--connection、--parent-control 或 --allow-file 同用")
		}
		var err error
		sharedLife, err = openSharedEphemeralLifecycle(sharedOpts)
		if err != nil {
			return err
		}
		defer sharedLife.cleanup()
	}
	if len(token) < 12 || len(token) > 24 {
		return errors.New("TEDA_BACKEND_TOKEN 必须是 12 到 24 个不透明字符")
	}
	if !strings.HasPrefix(*listen, "127.0.0.1:") && !strings.HasPrefix(*listen, "[::1]:") && !strings.HasPrefix(*listen, "localhost:") {
		return errors.New("只允许回环监听地址")
	}

	if len(skillRoots) == 0 {
		for _, path := range sessioncatalog.SkillRootsFromEnv() {
			if st, err := os.Stat(path); err == nil && st.IsDir() {
				skillRoots = append(skillRoots, path)
			}
		}
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	var backendCfg backend.Config
	if opened != nil {
		backendCfg = backendConfigFromOpened(opened, token, skillRoots, logger)
	} else {
		backendCfg = backendConfigForWorkspace(*workspace, readRoots, allowFiles, skillRoots, token, logger)
	}
	backendCfg.ChatTurnTimeout = *chatTurnTimeout
	ledger, _, err := prepareBackendSuiteBilling(context.Background(), backendCfg, *suiteBillingDir)
	if err != nil {
		return err
	}
	if ledger != nil {
		defer ledger.Close()
		backendCfg.SuiteBilling = ledger
	}
	if len(presalesRegistrations) > 0 && ledger == nil {
		return errors.New("外来售前委托登记需要启用受信套件账本")
	}
	for _, path := range presalesRegistrations {
		registration, err := backend.LoadPresalesSuiteRegistration(path, ledger.Directory())
		if err != nil {
			return err
		}
		backendCfg.PresalesSuiteRegistrations = append(backendCfg.PresalesSuiteRegistrations, registration)
	}
	l3ErrMsg := prepareBackendL3Config(&backendCfg, *l3ConfigPath, os.Getenv)
	if _, err := prepareBackendAdviserSandbox(context.Background(), opened, &backendCfg, adviserSandboxCLIOptions{
		Mode: *adviserSandboxMode, ToolBoundary: *adviserToolBoundary,
	}, os.Getenv); err != nil {
		return err
	}
	if err := prepareBackendTrustedSecretConfig(&backendCfg, *trustedSecretConfigPath, *trustedSecretFD, allowFiles); err != nil {
		return err
	}
	if err := roleprompt.Configure(os.Getenv("TEDA_PROMPT_DIR")); err != nil {
		return err
	}
	svc, err := backend.New(backendCfg)
	if err != nil {
		return err
	}
	adviserSandboxCfg := svc.ChatSandbox()
	logger.Info("adviser boundary policy configured",
		"mode", adviserSandboxCfg.EffectiveMode(),
		"boxlite_adviser_registered", len(adviserSandboxCfg.BoxLiteAgents),
		"tool_boundary_strict", adviserSandboxCfg.RequireVerifiedToolBoundary,
	)
	if l3ErrMsg != "" {
		svc.SetL3ConfigError(l3ErrMsg)
		logger.Warn("L3 配置存在错误，已阻止静默外发并就地暴露状态", "reason", l3ErrMsg)
	}
	svcClosed := false
	defer func() {
		if !svcClosed {
			svc.Close()
		}
	}()

	var listener net.Listener
	address := *ownerAddress
	if owner != nil {
		listener = owner.listener
	} else {
		listener, err = net.Listen("tcp", *listen)
		if err != nil {
			return errors.New("无法监听回环地址")
		}
		address = listener.Addr().String()
	}
	defer listener.Close()
	svc.SetInteractionSelfAddress(address)
	handlerOpts := backend.HandlerOptions{Address: address}
	if sharedLife != nil && opened == nil && strings.TrimSpace(*workspace) != "" {
		webHandoff, hErr := backendlaunch.NewManagedWebHandoff(*workspace)
		if hErr != nil {
			_ = listener.Close()
			return hErr
		}
		defer webHandoff.Close()
		handlerOpts.WebManagedHandoff = webHandoff
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	handler := svc.Handler(handlerOpts)
	if owner != nil {
		handler = owner.handler(handler, svc.InstanceID(), cancel)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: backend.ReadTimeout,
		ReadTimeout:       backend.ReadTimeout,
		WriteTimeout:      0,
		IdleTimeout:       60 * time.Second,
	}

	if *parentControl {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			cancel()
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(listener)
	}()

	out, err := json.Marshal(readiness{
		Address:           address,
		HTTPURL:           "http://" + address + "/api/func_routes",
		BackendInstanceID: svc.InstanceID(),
	})
	if err != nil {
		_ = server.Close()
		return errors.New("readiness 序列化失败")
	}
	if owner != nil {
		if err := owner.publish(svc.InstanceID()); err != nil {
			_ = server.Close()
			return err
		}
		go owner.watchBinding(ctx, cancel)
	} else if opened != nil {
		conn.URL = "http://" + address
		conn.BackendInstanceID = svc.InstanceID()
		if err := l2config.WriteConnection(connPath, conn); err != nil {
			_ = server.Close()
			return err
		}
	}
	if sharedLife != nil {
		if err := sharedLife.writeDiscovery(listener.Addr().String(), token, svc.InstanceID(), svc.WorkspaceID()); err != nil {
			_ = server.Close()
			return err
		}
	}
	if owner == nil {
		fmt.Fprintln(os.Stdout, string(out))
	}
	if sharedLife != nil {
		sharedLife.startWatchdog(ctx, cancel)
	}

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return errors.New("HTTP 服务异常退出")
		}
	case <-ctx.Done():
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = server.Shutdown(shutdownCtx)
	_ = server.Close()
	svc.Close()
	svcClosed = true
	if rep := svc.LastChatCloseReport(); !rep.Confirmed {
		logger.Error("adviser process stop unconfirmed", "unconfirmed", len(rep.Unconfirmed), "summary", rep.Summary)
	}
	if opened != nil {
		// 先停止 HTTP 与本机交互驱动，再有界地停止任务；无论运行时是否确认停止，都关闭全部代理 relay。
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 45*time.Second)
		if err := opened.Close(stopCtx); err != nil {
			logger.Error("task runtime stop unconfirmed", "err", err)
		}
		stopCancel()
		openedClosed = true
	}
	if sharedLife != nil {
		// HTTP 与 svc.Close() 完全结束后再释放 server 锁并清理自身发现记录，避免与后继实例重叠读写状态库。
		sharedLife.cleanup()
	}
	logger.Info("backend stopped", "instance", svc.InstanceID())
	return nil
}

// runInit 登记受信档位、工程与固定验收器，并生成本应用的私有连接凭据；输出不含凭据。
func runInit(argv []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	base := fs.String("base", "", "应用私有目录（0700），状态与产物放在源工程之外")
	workspaceID := fs.String("workspace-id", "", "可选：显式固定工作空间标识，独立于已登记编码工程")
	workspaceLabel := fs.String("workspace-label", "", "可选：工作空间脱敏显示名")
	demo := fs.String("demo", "", "在新的空目录生成合成库存工程并登记固定验收器")
	image := fs.String("image", "", "固定镜像 ID，默认为已验收的本地镜像")
	isolation := fs.String("isolation", l2config.IsolationBoxLite, "隔离档位类型，boxlite（默认）或显式 docker")
	boxLiteRegistration := fs.String("boxlite-registration", "", "BoxLite 和宿主模型路由的受信 JSON 登记路径")

	checks := fs.String("checks", "", "最近一个 --workspace 的受信测试树，内含 check.js")
	var workspaces, readRoots, profiles, allow stringList
	fs.Var(&workspaces, "workspace", "可写工程的源目录，可重复；模型只改执行副本")
	fs.Var(&readRoots, "read-root", "单个 --workspace 的只读参考目录，可重复；给出时只登记一个 --workspace，多个工程请直接编辑 config.yaml")
	fs.Var(&allow, "allow", "固定验收允许改动的相对路径，可重复，配合 --checks")
	fs.Var(&profiles, "profile", "只登记指定 Agent：mcode、codex、pi（不支持 claude），可重复；缺省三家全部登记")

	proxyUpstream := fs.String("codex-proxy-upstream", "", "Codex 出网经宿主 loopback 上的固定 HTTP 代理，如 http://127.0.0.1:7897；须与 --codex-proxy-bind 同用")
	proxyBind := fs.String("codex-proxy-bind", "", "宿主可绑定的 Docker bridge 网关地址，如 172.17.0.1；这是本机事实，不跨平台通用")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	var proxy *l2config.ProxyRouteOptions
	if *proxyUpstream != "" || *proxyBind != "" {
		proxy = &l2config.ProxyRouteOptions{Upstream: *proxyUpstream, Bind: *proxyBind}
	}
	var boxLite *l2config.BoxLiteConfig
	if strings.TrimSpace(*isolation) == l2config.IsolationBoxLite {
		var err error
		boxLite, err = l2config.LoadBoxLiteRegistration(*boxLiteRegistration)
		if err != nil {
			return err
		}
	}
	res, err := l2config.Init(l2config.InitOptions{
		Base: *base, WorkspaceID: *workspaceID, WorkspaceLabel: *workspaceLabel,
		Demo: *demo, Workspaces: workspaces, ReadRoots: readRoots, Checks: *checks,
		Allow: allow, Profiles: profiles, Image: *image,
		Isolation: strings.TrimSpace(*isolation), BoxLite: boxLite,
		Proxy: proxy,
	})
	if err != nil {
		return err
	}
	out, err := json.Marshal(res)
	if err != nil {
		return errors.New("初始化结果序列化失败")
	}
	fmt.Fprintln(os.Stdout, string(out))
	return nil
}

type configPreflightProfileOut struct {
	Ref               string                     `json:"ref"`
	Agent             string                     `json:"agent"`
	Isolation         string                     `json:"isolation"`
	NetworkMode       string                     `json:"network_mode"`
	Available         bool                       `json:"available"`
	UnavailableReason string                     `json:"unavailable_reason,omitempty"`
	BoxLite           *l2config.BoxLitePreflight `json:"boxlite,omitempty"`
}

type configPreflightOut struct {
	ConfigPath string `json:"config_path"`

	Profiles []configPreflightProfileOut `json:"profiles"`
}

// runPreflight 用来宾和宿主合成模型核查已登记的 BoxLite 能力。
func runPreflight(argv []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "核查受信配置文件")
	boxLiteRegistration := fs.String("boxlite-registration", "", "单独核查 BoxLite JSON 运行登记")
	profile := fs.String("profile", l2config.AgentMcode, "未指定 --config 时探测的 Agent：mcode、codex、pi（不支持 claude）")

	if err := fs.Parse(argv); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	if strings.TrimSpace(*configPath) != "" {
		cfg, err := l2config.Load(*configPath)
		if err != nil {
			return err
		}
		built, err := l2config.BuildWithOptions(ctx, cfg, l2config.BuildOptions{})
		if err != nil {
			return err
		}
		defer built.Close()

		resp := configPreflightOut{
			ConfigPath: cfg.Path(),

			Profiles: make([]configPreflightProfileOut, 0, len(built.Profiles)),
		}
		for _, tp := range built.Profiles {
			iso := l2config.IsolationDocker
			for _, pc := range cfg.Profiles {
				if pc.Ref == tp.Ref {
					iso = cfg.ProfileIsolation(pc)
					break
				}
			}
			item := configPreflightProfileOut{
				Ref:               tp.Ref,
				Agent:             tp.Agent,
				Isolation:         iso,
				NetworkMode:       tp.NetworkMode,
				Available:         tp.Available,
				UnavailableReason: tp.UnavailableReason,
			}
			if rep, ok := built.BoxLitePreflight[tp.Ref]; ok {
				item.BoxLite = &rep
			}

			resp.Profiles = append(resp.Profiles, item)
		}
		raw, err := json.Marshal(resp)
		if err != nil {
			return errors.New("预检结果序列化失败")
		}
		_, err = fmt.Fprintln(stdout, string(raw))
		return err
	}

	reg, err := l2config.LoadBoxLiteRegistration(*boxLiteRegistration)
	if err != nil {
		return err
	}
	identity, err := l2config.BoxLiteProfilePreview(reg, strings.TrimSpace(*profile))
	if err != nil {
		return err
	}
	base, err := os.MkdirTemp("", "teda-boxlite-preflight-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(base)
	report, err := l2config.PreflightBoxLite(ctx, reg, base, identity)
	if writeErr := json.NewEncoder(stdout).Encode(report); writeErr != nil {
		return writeErr
	}
	return err
}

func splitCommaList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// backendConfigFromOpened 将受信共享配置显式映射为后台启动配置，严格区分工作空间身份与已登记编码工程，
// 绝不凭 Workspaces[0].Path 选择工作区。已登记共享服务启用正式顾问提议与按需受控 BU/CU 驱动装配。
// 协作岗位视图的受信配置固定取自私有目录下的 collab.json；该文件由宿主维护，其他启动方式不注入。
func backendConfigFromOpened(opened *l2config.Opened, token string, skillRoots []string, logger *slog.Logger) backend.Config {
	return backend.Config{
		Workspace:             opened.Workspace.Root,
		WorkspaceID:           opened.Workspace.ID,
		WorkspaceLabel:        opened.Workspace.Label,
		WorkspaceMode:         opened.Workspace.Mode,
		LegacyWorkspaceProbes: opened.Workspace.LegacyProbes,
		SkillRoots:            skillRoots,
		Token:                 token,
		Logger:                logger,
		Tasks:                 &opened.Tasks,
		ChatGoalAdviser:       true,
		Interaction:           defaultBuiltinInteractionConfig(),
		CollabConfigPath:      filepath.Join(opened.Config.Base(), "collab.json"),
	}
}

// backendConfigForWorkspace 构造非共享模式的本地后台配置：
// 当前工程可对话模式启用正式顾问提议（只读投影 GoalOffer）与按需受控 BU/CU 驱动装配，
// 单文件 inspect（--allow-file）保持纯只读不启用顾问提议与交互驱动。
func backendConfigForWorkspace(workspace string, readRoots, allowFiles, skillRoots []string, token string, logger *slog.Logger) backend.Config {
	var interCfg *backend.InteractionConfig
	if allowBuiltinInteractionDrivers(allowFiles) {
		interCfg = defaultBuiltinInteractionConfig()
	}
	return backend.Config{
		Workspace:       workspace,
		ReadRoots:       readRoots,
		AllowFiles:      allowFiles,
		SkillRoots:      skillRoots,
		Token:           token,
		Logger:          logger,
		ChatGoalAdviser: allowChatGoalAdviser(allowFiles),
		Interaction:     interCfg,
	}
}

// allowChatGoalAdviser 判断本地工作区后台是否启用正式顾问提议模式：
// 排除单文件 inspect（--allow-file），避免在非对话纯只读检查场景启用顾问提议。
func allowChatGoalAdviser(allowFiles []string) bool {
	return len(allowFiles) == 0
}

// allowBuiltinInteractionDrivers 判断本地工作区后台是否允许按需装配本机受控 BU/CU 驱动：
// 诊断单文件只读（--allow-file）绝不启用任何交互驱动。
func allowBuiltinInteractionDrivers(allowFiles []string) bool {
	return len(allowFiles) == 0
}

// defaultBuiltinInteractionConfig 返回生产默认按需 BU/CU 驱动装配配置（绝不放开回环或私有网络访问）。
func defaultBuiltinInteractionConfig() *backend.InteractionConfig {
	return &backend.InteractionConfig{
		BuiltinDrivers: &backend.BuiltinInteractionDriversConfig{
			Enabled: true,
		},
	}
}

// prepareBackendL3Config 在启动后台前按配置路径与受信环境变量预校验 L3 配置：
//   - 若配置有效，则把 L3ConfigPath 交给 backend.New 保留真实来源（xdg/env/default），密钥仅在调用客户端内存中持有；
//   - 若显式配置路径不存在、JSON/URL/字段有误，或独立模型显式声明的 api_key_env 未设置/为空，
//     则回退到空 L3 客户端（不崩溃整个后台、绝不静默外发），并返回脱敏错误供 Capabilities.Chat.L3 就地提示。
func prepareBackendL3Config(cfg *backend.Config, explicitPath string, getenv func(string) string) string {
	if cfg == nil {
		return ""
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	path := strings.TrimSpace(explicitPath)
	envPath := strings.TrimSpace(getenv(l3model.EnvConfigPath))
	checkPath := path
	if checkPath == "" {
		checkPath = envPath
	}
	if checkPath != "" {
		if st, err := os.Stat(checkPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				cfg.L3 = &l3model.Config{Mode: l3model.ModeDefault}
				return "l3model: 指定的 L3 配置文件不存在，已阻止静默外发"
			}
			cfg.L3 = &l3model.Config{Mode: l3model.ModeDefault}
			return "l3model: 无法读取指定的 L3 配置文件，已阻止静默外发"
		} else if st.IsDir() {
			cfg.L3 = &l3model.Config{Mode: l3model.ModeDefault}
			return "l3model: 指定的 L3 配置路径是目录而非配置文件，已阻止静默外发"
		}
	}
	loaded, err := l3model.Load(l3model.LoadOptions{
		ConfigPath: path,
		Getenv:     getenv,
	})
	if err != nil {
		cfg.L3 = &l3model.Config{Mode: l3model.ModeDefault}
		return err.Error()
	}
	if loaded.Mode == l3model.ModeIndependent && loaded.Model.APIKeyEnv != "" && loaded.Model.APIKey == "" {
		cfg.L3 = &l3model.Config{Mode: l3model.ModeDefault}
		return fmt.Sprintf("l3model: 独立推理模型指定的密钥环境变量 %s 未设置或为空，已阻止外发请求", sanitizeL3EnvName(loaded.Model.APIKeyEnv))
	}
	cfg.L3ConfigPath = path
	return ""
}

func sanitizeL3EnvName(name string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "API_KEY_ENV"
	}
	if b.Len() > 64 {
		return b.String()[:64]
	}
	return b.String()
}
