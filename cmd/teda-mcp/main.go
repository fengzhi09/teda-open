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
	"strconv"
	"strings"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/collab/ledger"
	"teda/internal/interactionbridge"
	"teda/internal/personverify"
	"teda/internal/resource"
	"teda/internal/resourceapi"
	"teda/internal/suitehost"
	"teda/internal/suitemcp"
)

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	if strings.TrimSpace(v) != "" {
		*s = append(*s, v)
	}
	return nil
}

// redactingWriter 在写入日志到 stderr 前自动脱敏任何已登记凭据，防止密钥泄漏。
type redactingWriter struct {
	dst     io.Writer
	secrets []string
}

func (w *redactingWriter) Write(p []byte) (int, error) {
	if len(w.secrets) == 0 {
		return w.dst.Write(p)
	}
	if _, err := io.WriteString(w.dst, resourceapi.RedactSecret(string(p), w.secrets...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

type commonFlags struct {
	projectFilePolicy        string
	projectFileState         string
	projectFileTask          string
	projectFileAgent         string
	projectFileWorkspaceRoot string
	root                     string
	tokenEnv                 string
	tokensFile               string
	subject                  string
	subjectExplicit          bool
	role                     string
	workspace                string
	workspaceDir             string
	workspaceID              string
	stateDir                 string
	goalBinding              string
	askBinding               string
	personVerifyConfig       string
	personVerifyState        string
	goalRevision             uint64
	suite                    string
	suiteRevision            string
	invocationID             string
	store                    string
	brand                    string
	team                     string
	goal                     string
	allowedSources           string
	allowedPackages          string
	pinnedRevisions          string
	readOnlyDir              string
	maxFetchBytes            int
	disableResources         bool
	disableSkills            bool
	importAliases            stringListFlag
	suiteImportAliases       stringListFlag
	publicSuiteImportAliases stringListFlag
	interactionConnection    string
	interactionTokenEnv      string
}

func (c commonFlags) isGoalMode() bool {
	return c.goalRevision > 0 || anyNonEmpty(
		c.workspaceDir, c.workspaceID, c.stateDir, c.goalBinding, c.suite, c.suiteRevision, c.invocationID,
	)
}

func anyNonEmpty(vals ...string) bool {
	return slices.ContainsFunc(vals, func(v string) bool { return strings.TrimSpace(v) != "" })
}

func bindCommonFlags(fs *flag.FlagSet, c *commonFlags) {
	fs.StringVar(&c.projectFilePolicy, "project-file-policy", "", "受信宿主的 0600 项目文件精确授权 JSON")
	fs.StringVar(&c.projectFileState, "project-file-state", "", "项目文件回执私有目录（0700）")
	fs.StringVar(&c.projectFileWorkspaceRoot, "project-file-workspace-root", "", "独立项目文件网关中 --workspace 对应的真实工程根目录")
	fs.StringVar(&c.projectFileTask, "project-file-task", "", "目标模式下已委托的项目文件任务")
	fs.StringVar(&c.projectFileAgent, "project-file-agent", "", "目标模式下该委托的 Agent 标识")
	fs.StringVar(&c.root, "root", "", "资源库根目录（存放 relations.db 与 packages/）")
	fs.StringVar(&c.tokenEnv, "token-env", resourceapi.DefaultTokenEnv, "读取启动期凭据的环境变量名")
	fs.StringVar(&c.tokensFile, "tokens-file", "", "可选多身份授权 JSON 文件（仅保存 token_sha256 或 token_env）")
	fs.StringVar(&c.subject, "subject", "teda-local", "单身份模式下的受信主体标识")
	fs.StringVar(&c.role, "role", string(resource.RoleReader), "单身份模式角色：reader 或 admin（目标模式仅允许 reader）")
	fs.StringVar(&c.workspace, "workspace", "default", "独立资源模式的工作区标识")
	fs.StringVar(&c.workspaceDir, "workspace-dir", "", "目标模式：真实工作区根目录（与 backend.boardWorkspaceID 一致）")
	fs.StringVar(&c.workspaceID, "workspace-id", "", "目标模式：可选显式固定工作空间标识（多工程配置时与后台 workspace_id 对齐）")
	fs.StringVar(&c.stateDir, "state-dir", "", "目标模式：goalbook 与 builtins-resources 状态根目录")
	fs.StringVar(&c.goalBinding, "goal-binding", "", "目标模式：受信启动器维护的只读当前目标绑定 JSON 文件（0600）")
	fs.StringVar(&c.askBinding, "ask-binding", "", "目标模式可选：受信启动器维护的 0600 咨询绑定 JSON 文件")
	fs.StringVar(&c.personVerifyConfig, "person-verify-config", "", "目标模式可选（默认关闭）：受信启动器维护的 0600 本人验证绑定与服务登记 JSON")
	fs.StringVar(&c.personVerifyState, "person-verify-state", "", "目标模式可选：本人验证权威账本私有目录（0700），须与 --person-verify-config 同时使用")
	fs.Uint64Var(&c.goalRevision, "goal-revision", 0, "目标模式：可选固定目标修订")
	fs.StringVar(&c.suite, "suite", "", "目标模式：可选预期套件标识（teda/coding 或 teda/customer-service）")
	fs.StringVar(&c.suiteRevision, "suite-revision", "", "目标模式：可选预期套件修订")
	fs.StringVar(&c.invocationID, "invocation-id", "", "目标模式：可选受控调用标识")
	fs.StringVar(&c.interactionConnection, "interaction-connection", "", "目标模式可选：受信启动器维护的 0600 受控动作桥接连接 JSON 文件（仅开放发现、提案与脱敏回执）")
	fs.StringVar(&c.interactionTokenEnv, "interaction-token-env", "", "目标模式可选：读取受控动作专用桥接令牌的环境变量名（与 --token-env 及后台原生凭据严格分离）")
	fs.StringVar(&c.store, "store", "", "可选店铺绑定标识")
	fs.StringVar(&c.brand, "brand", "", "可选品牌绑定标识")
	fs.StringVar(&c.team, "team", "", "可选团队绑定标识")
	fs.StringVar(&c.goal, "goal", "", "可选目标标识")
	fs.StringVar(&c.allowedSources, "allowed-sources", "", "可选目标限定套件来源，逗号分隔")
	fs.StringVar(&c.allowedPackages, "allowed-packages", "", "可选目标限定资源包，逗号分隔")
	fs.StringVar(&c.pinnedRevisions, "pinned-revisions", "", "可选目标固定修订，格式 source/pkg=rev，逗号分隔")
	fs.StringVar(&c.readOnlyDir, "readonly-dir", "", "可选限定只读目录（为空则不开放目录工具）")
	fs.IntVar(&c.maxFetchBytes, "max-fetch-bytes", 65536, "单次精读默认字节上限")
	fs.BoolVar(&c.disableResources, "disable-resources", false, "关闭 MCP resources 能力（仅工具降级模式）")
	fs.BoolVar(&c.disableSkills, "disable-skills", false, "关闭 io.modelcontextprotocol/skills 扩展")
	fs.Var(&c.importAliases, "import-alias", "受信资源导入别名，格式 alias=source:dir")
	fs.Var(&c.suiteImportAliases, "suite-import-alias", "要求权益的套件导入别名，格式 alias=publisher/source/package@revision:dir")
	fs.Var(&c.publicSuiteImportAliases, "public-suite-import-alias", "公开套件导入别名，格式 alias=publisher/source/package@revision:dir")
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("用法: teda-mcp <serve|stdio|side-talk|bu-mcp> [选项]")
	}
	switch args[0] {
	case "serve", "stdio":
		return runSubcommand(args[0], args[1:])
	case "side-talk":
		return runSideTalk(args[1:])
	case "bu-mcp":
		return runBUMCP(args[1:])
	case "-h", "--help", "help":
		fmt.Fprintln(os.Stderr, "用法: teda-mcp <serve|stdio|bu-mcp> [选项]（bu-mcp: --role verifier --allow-origin http://127.0.0.1:18766）")
		return nil
	default:
		return fmt.Errorf("未知子命令 %q，支持 serve、stdio、side-talk 或 bu-mcp", args[0])
	}
}

func runSubcommand(sub string, args []string) error {
	isStdio := sub == "stdio"
	fs := flag.NewFlagSet("teda-mcp "+sub, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var cfg commonFlags
	bindCommonFlags(fs, &cfg)
	var listen string
	if !isStdio {
		fs.StringVar(&listen, "listen", "127.0.0.1:8788", "监听地址（仅允许回环）")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "subject" {
			cfg.subjectExplicit = true
		}
	})
	if !isStdio {
		if err := resourceapi.ValidateListen(listen); err != nil {
			return err
		}
	}
	rt, err := buildRuntime(cfg, isStdio)
	if err != nil {
		return err
	}
	defer rt.cleanup()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if isStdio {
		server, err := rt.stdioServer()
		if err != nil {
			return err
		}
		return server.Run(ctx, &mcp.StdioTransport{})
	}
	handler, err := rt.routes(resourceapi.DefaultRoutesOptions(rt.logger))
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("无法监听回环地址 %s", listen)
	}
	if err := json.NewEncoder(os.Stdout).Encode(resourceapi.NewReadiness(listener.Addr())); err != nil {
		_ = listener.Close()
		return err
	}
	return resourceapi.Serve(ctx, listener, handler)
}

type builtRuntime struct {
	routes      func(resourceapi.RoutesOptions) (http.Handler, error)
	stdioServer func() (*mcp.Server, error)
	logger      *slog.Logger
	cleanup     func()
}

func newRedactingLogger(secrets []string) *slog.Logger {
	return slog.New(slog.NewTextHandler(&redactingWriter{dst: os.Stderr, secrets: secrets}, nil))
}

func requireEnvToken(envName, hint string) (string, error) {
	token := strings.TrimSpace(os.Getenv(envName))
	if token == "" {
		return "", fmt.Errorf("环境变量 %s 未设置，%s", envName, hint)
	}
	return token, nil
}

func buildRuntime(cfg commonFlags, isStdio bool) (*builtRuntime, error) {
	enableRes := !cfg.disableResources
	enableSkills := !cfg.disableSkills && enableRes
	if cfg.isGoalMode() {
		return buildGoalRuntime(cfg, enableRes, enableSkills)
	}
	files, err := cfg.projectFiles()
	if err != nil {
		return nil, err
	}
	if cfg.projectFileTask != "" || cfg.projectFileAgent != "" || (files != nil && (isStdio || cfg.tokensFile == "")) {
		return nil, errors.New("独立项目文件网关需要 --tokens-file 显式绑定任务身份")
	}
	if cfg.askBinding != "" {
		return nil, errors.New("--ask-binding 仅允许在目标绑定模式下启用")
	}
	if anyNonEmpty(cfg.personVerifyConfig, cfg.personVerifyState) {
		return nil, errors.New("本人验证仅允许在目标绑定模式下显式启用")
	}
	if anyNonEmpty(cfg.interactionConnection, cfg.interactionTokenEnv) {
		return nil, errors.New("受控动作桥接仅允许在目标绑定模式下启用，普通 reader 或 admin 资源模式禁止获得动作提案能力")
	}
	if strings.TrimSpace(cfg.root) == "" {
		return nil, errors.New("必须指定 --root，或使用 --workspace-dir/--goal-binding 进入目标绑定模式")
	}
	aliases, trustedRoots, err := parseImportAliases(cfg.importAliases)
	if err != nil {
		return nil, err
	}
	trustedRoots, err = suitehost.AddImportAliases(aliases, trustedRoots, cfg.suiteImportAliases, resource.SuiteAccessEntitled)
	if err != nil {
		return nil, err
	}
	trustedRoots, err = suitehost.AddImportAliases(aliases, trustedRoots, cfg.publicSuiteImportAliases, resource.SuiteAccessPublic)
	if err != nil {
		return nil, err
	}
	resSvc, err := resource.Open(resource.Config{
		RootDir:              cfg.root,
		TrustedImportRoots:   trustedRoots,
		DefaultMaxFetchBytes: cfg.maxFetchBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化资源服务失败: %w", err)
	}
	ready := false
	defer func() {
		if !ready {
			_ = resSvc.Close()
		}
	}()

	var (
		authz   resourceapi.Authorizer
		fixed   *resourceapi.FixedAuthorizer
		secrets []string
	)
	if cfg.tokensFile != "" && !isStdio {
		sa, sec, lErr := loadTokensFile(cfg.tokensFile, files != nil)
		if lErr != nil {
			return nil, lErr
		}
		authz, secrets = sa, sec
	} else {
		token, tErr := requireEnvToken(cfg.tokenEnv, "无法绑定受信凭据")
		if tErr != nil {
			return nil, tErr
		}
		binding, bErr := buildSingleBinding(cfg)
		if bErr != nil {
			return nil, bErr
		}
		secrets = []string{token}
		fixed = resourceapi.NewFixedAuthorizer(binding, token)
		if isStdio {
			authz = fixed
		} else {
			sa := resourceapi.NewStaticAuthorizer()
			_ = sa.RegisterToken(token, binding)
			authz = sa
		}
	}

	logger := newRedactingLogger(secrets)
	dispatcher, err := resourceapi.NewDispatcher(resourceapi.Config{
		Resources:            resSvc,
		ProjectFiles:         files,
		Authorizer:           authz,
		ImportAliases:        aliases,
		SuiteEntitlement:     suitehost.EntitlementCheck(),
		SuiteTerms:           suitehost.TermsLookup(),
		ReadOnlyDir:          cfg.readOnlyDir,
		DefaultMaxFetchBytes: cfg.maxFetchBytes,
		EnableResources:      &enableRes,
		EnableSkills:         &enableSkills,
		Logger:               logger,
		RedactSecrets:        secrets,
	})
	if err != nil {
		return nil, err
	}
	ready = true
	return &builtRuntime{
		routes:      dispatcher.Routes,
		stdioServer: func() (*mcp.Server, error) { return dispatcher.StdioServer(fixed) },
		logger:      logger,
		cleanup:     func() { _ = resSvc.Close() },
	}, nil
}

func buildGoalRuntime(cfg commonFlags, enableRes, enableSkills bool) (*builtRuntime, error) {
	files, err := cfg.projectFiles()
	if err != nil {
		return nil, err
	}
	personVerifyEnabled := anyNonEmpty(cfg.personVerifyConfig, cfg.personVerifyState)
	if personVerifyEnabled && files != nil {
		return nil, errors.New("本人验证与项目文件网关不能同时启用")
	}
	var taskBinding *suitemcp.TaskBinding
	var pvHost personverify.HostConfig
	invocationID := cfg.invocationID
	if files != nil {
		if cfg.projectFileTask == "" || cfg.projectFileAgent == "" || cfg.invocationID == "" {
			return nil, errors.New("目标项目文件网关需要已委托的任务、Agent 和调用标识")
		}
		taskBinding = &suitemcp.TaskBinding{TaskID: cfg.projectFileTask, Agent: cfg.projectFileAgent}
	} else if cfg.projectFileTask != "" || cfg.projectFileAgent != "" {
		return nil, errors.New("任务参数需要项目文件网关配置")
	}
	if personVerifyEnabled {
		pvAuth := &personverify.FileAuthority{Path: cfg.personVerifyConfig}
		hostCfg, ok := pvAuth.Current()
		if !ok || hostCfg.Binding.TaskID == "" || hostCfg.Binding.Agent == "" || hostCfg.Binding.InvocationID == "" {
			return nil, errors.New("本人验证权威配置缺少可信的任务、Agent 或调用绑定")
		}
		if invocationID != "" && invocationID != hostCfg.Binding.InvocationID {
			return nil, errors.New("本人验证请求的调用标识与权威绑定不一致")
		}
		invocationID = hostCfg.Binding.InvocationID
		taskBinding = &suitemcp.TaskBinding{TaskID: hostCfg.Binding.TaskID, Agent: hostCfg.Binding.Agent}
		pvHost = hostCfg
	}
	role := strings.TrimSpace(cfg.role)
	for _, chk := range []struct {
		bad bool
		msg string
	}{
		{role != "" && role != string(resource.RoleReader), "目标模式强制只读，禁止设置 --role 为 admin 或非 reader 角色"},
		{strings.TrimSpace(cfg.tokensFile) != "", "目标模式禁止使用 --tokens-file，必须由受信启动器经 --token-env 注入单目标令牌"},
		{len(cfg.importAliases)+len(cfg.suiteImportAliases)+len(cfg.publicSuiteImportAliases) > 0, "目标模式强制只读，禁止配置导入别名"},
		{strings.TrimSpace(cfg.root) != "", "目标模式禁止混用 --root，请仅使用 --workspace-dir、--state-dir 与 --goal/--goal-binding"},
		{strings.TrimSpace(cfg.readOnlyDir) != "", "目标模式禁止开放 --readonly-dir 宿主目录工具"},
		{anyNonEmpty(cfg.allowedSources, cfg.allowedPackages, cfg.pinnedRevisions), "目标模式范围与修订由目标簿及绑定文件固定，禁止手传 --allowed-sources/--allowed-packages/--pinned-revisions"},
		{strings.TrimSpace(cfg.interactionTokenEnv) != "" && strings.TrimSpace(cfg.interactionConnection) == "", "--interaction-token-env 必须与 --interaction-connection 同时使用"},
	} {
		if chk.bad {
			return nil, errors.New(chk.msg)
		}
	}
	var interactionCfg *suitemcp.InteractionConfig
	var secrets []string
	if connPath := strings.TrimSpace(cfg.interactionConnection); connPath != "" {
		tokEnv := strings.TrimSpace(cfg.tokenEnv)
		bridgeEnv := strings.TrimSpace(cfg.interactionTokenEnv)
		if strings.EqualFold(tokEnv, interactionbridge.BackendNativeTokenEnv) {
			return nil, errors.New("受控动作目标模式禁止使用后台原生凭据环境变量 " + interactionbridge.BackendNativeTokenEnv + " 作为 MCP 令牌")
		}
		if strings.EqualFold(bridgeEnv, interactionbridge.BackendNativeTokenEnv) {
			return nil, errors.New("禁止将后台原生凭据环境变量 " + interactionbridge.BackendNativeTokenEnv + " 用作受控动作桥接凭据")
		}
		if bridgeEnv != "" && strings.EqualFold(bridgeEnv, tokEnv) {
			return nil, errors.New("--interaction-token-env 必须与 --token-env 严格分离，禁止复用模型 MCP 令牌")
		}
		bridgeTok, bErr := interactionbridge.ResolveFileToken(connPath, bridgeEnv)
		if bErr != nil {
			return nil, bErr
		}
		secrets = append(secrets, bridgeTok)
		interactionCfg = &suitemcp.InteractionConfig{
			ConnectionFile: connPath,
			TokenEnv:       bridgeEnv,
		}
	}
	token, err := requireEnvToken(cfg.tokenEnv, "目标模式必须绑定启动期凭据")
	if err != nil {
		return nil, err
	}
	secrets = append(secrets, token)
	logger := newRedactingLogger(secrets)
	subject := ""
	if cfg.subjectExplicit {
		subject = cfg.subject
	}
	var personVerifyHooks []resourceapi.SuiteToolHook
	var personVerifyCleanup func()
	if anyNonEmpty(cfg.personVerifyConfig, cfg.personVerifyState) {
		if strings.TrimSpace(cfg.personVerifyConfig) == "" || strings.TrimSpace(cfg.personVerifyState) == "" {
			return nil, errors.New("--person-verify-config 与 --person-verify-state 必须同时提供")
		}
		// 账本身份由宿主权威配置明确指定：只用 Binding.SpaceID 打开唯一验证账本，不以工作区标识或路径代替。
		spaceID := pvHost.Binding.SpaceID
		wsID := strings.TrimSpace(cfg.workspaceID)
		if wsID == "" {
			derived, wErr := suitemcp.WorkspaceID(cfg.workspaceDir)
			if wErr != nil {
				return nil, errors.New("本人验证需要明确的受信工作区")
			}
			wsID = derived
		}
		if wsID != pvHost.Binding.WorkspaceID {
			return nil, errors.New("本人验证权威配置的工作区与网关工作区不一致")
		}
		pvStateDir, absErr := filepath.Abs(cfg.personVerifyState)
		if absErr != nil {
			return nil, errors.New("本人验证状态目录无效")
		}
		pvStore, openErr := ledger.Open(pvStateDir, spaceID)
		if openErr != nil {
			return nil, fmt.Errorf("打开本人验证权威账本失败: %w", openErr)
		}
		pvAuth := &personverify.FileAuthority{Path: cfg.personVerifyConfig}
		// 进程内固定账本空间、工作区、工程与现任委托：配置更换任一项后拒绝继续读写原账本，须重新登记并重启。
		// 工程只取启动时受信权威配置登记的值，不取自命令行参数。
		pvEngine, engErr := personverify.New(pvStore, &personverify.PinnedAuthority{Inner: pvAuth,
			SpaceID: spaceID, WorkspaceID: wsID, ProjectID: pvHost.Binding.ProjectID,
			TaskID: taskBinding.TaskID, Agent: taskBinding.Agent, InvocationID: invocationID})
		if engErr != nil {
			_ = pvStore.Close()
			return nil, engErr
		}
		personVerifyHooks = personverify.MCPHooks(pvEngine)
		personVerifyCleanup = func() { _ = pvStore.Close() }
	}
	suiteRT, err := suitemcp.Open(context.Background(), suitemcp.Config{
		WorkspaceDir:      cfg.workspaceDir,
		WorkspaceID:       cfg.workspaceID,
		StateDir:          cfg.stateDir,
		GoalID:            cfg.goal,
		GoalRevision:      cfg.goalRevision,
		SuiteID:           cfg.suite,
		SuiteRevision:     cfg.suiteRevision,
		InvocationID:      invocationID,
		BindingFile:       cfg.goalBinding,
		AskBindingFile:    cfg.askBinding,
		ProjectFiles:      files,
		TaskBinding:       taskBinding,
		Token:             token,
		SubjectID:         subject,
		StoreID:           cfg.store,
		BrandID:           cfg.brand,
		TeamID:            cfg.team,
		MaxFetchBytes:     cfg.maxFetchBytes,
		EnableResources:   &enableRes,
		EnableSkills:      &enableSkills,
		Logger:            logger,
		Interaction:       interactionCfg,
		SuiteEntitlement:  suitehost.EntitlementCheck(),
		SuiteTerms:        suitehost.TermsLookup(),
		PersonVerifyHooks: personVerifyHooks,
	})
	if err != nil {
		if personVerifyCleanup != nil {
			personVerifyCleanup()
		}
		return nil, err
	}
	return &builtRuntime{
		routes:      suiteRT.Routes,
		stdioServer: suiteRT.StdioServer,
		logger:      logger,
		cleanup: func() {
			_ = suiteRT.Close()
			if personVerifyCleanup != nil {
				personVerifyCleanup()
			}
		},
	}, nil
}

func (cfg commonFlags) projectFiles() (*resourceapi.ProjectFileConfig, error) {
	if cfg.projectFilePolicy == "" && cfg.projectFileState == "" {
		if cfg.projectFileWorkspaceRoot != "" {
			return nil, errors.New("配置 --project-file-workspace-root 需要同时启用项目文件授权")
		}
		return nil, nil
	}
	if cfg.projectFilePolicy == "" || cfg.projectFileState == "" {
		return nil, errors.New("项目文件授权需要同时配置 --project-file-policy 与 --project-file-state")
	}
	if !resourceapi.ProjectFilesSupported {
		return nil, errors.New("当前宿主不支持项目文件授权校验")
	}
	files := &resourceapi.ProjectFileConfig{PolicyFile: cfg.projectFilePolicy, StateDir: cfg.projectFileState}
	if cfg.isGoalMode() {
		if cfg.projectFileWorkspaceRoot != "" {
			return nil, errors.New("目标模式由已验证的目标绑定提供工程根目录")
		}
		return files, nil
	}
	if !filepath.IsAbs(cfg.projectFileWorkspaceRoot) || strings.TrimSpace(cfg.workspace) == "" {
		return nil, errors.New("独立项目文件网关需要 --workspace 及 --project-file-workspace-root 的绝对路径")
	}
	files.WorkspaceRoot, files.WorkspaceID = cfg.projectFileWorkspaceRoot, cfg.workspace
	return files, nil
}

func buildSingleBinding(cfg commonFlags) (resourceapi.Binding, error) {
	role := resource.Role(strings.TrimSpace(cfg.role))
	if role != resource.RoleReader && role != resource.RoleAdmin {
		return resourceapi.Binding{}, fmt.Errorf("不支持的角色 %q，仅支持 reader 或 admin", cfg.role)
	}
	pinned, err := parsePinnedRevisions(cfg.pinnedRevisions)
	if err != nil {
		return resourceapi.Binding{}, err
	}
	return resourceapi.Binding{
		SubjectID: cfg.subject,
		Caller: resource.Caller{
			Role:        role,
			WorkspaceID: cfg.workspace,
			StoreID:     cfg.store,
			BrandID:     cfg.brand,
			TeamID:      cfg.team,
		},
		GoalID:          cfg.goal,
		AllowedSources:  splitCSV(cfg.allowedSources),
		AllowedPackages: splitCSV(cfg.allowedPackages),
		PinnedRevisions: pinned,
		MaxFetchBytes:   cfg.maxFetchBytes,
		AllowAdmin:      role == resource.RoleAdmin,
	}, nil
}

type tokenFileEntry struct {
	TokenSHA256 string              `json:"token_sha256,omitempty"`
	TokenEnv    string              `json:"token_env,omitempty"`
	Binding     resourceapi.Binding `json:"binding"`
}

func loadTokensFile(filePath string, projectFiles bool) (*resourceapi.StaticAuthorizer, []string, error) {
	var data []byte
	var err error
	if projectFiles {
		data, err = interactionbridge.ReadPrivateRegularFile(filePath, 0, "项目文件凭据登记")
	} else {
		data, err = os.ReadFile(filePath)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("读取 tokens-file 失败: %w", err)
	}
	var entries []tokenFileEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, nil, fmt.Errorf("解析 tokens-file 失败: %w", err)
	}
	if len(entries) == 0 {
		return nil, nil, errors.New("tokens-file 至少包含一条受信身份")
	}
	sa := resourceapi.NewStaticAuthorizer()
	var secrets []string
	for i, e := range entries {
		switch {
		case strings.TrimSpace(e.TokenSHA256) != "":
			h, hErr := resourceapi.ParseTokenHash(e.TokenSHA256)
			if hErr != nil {
				return nil, nil, fmt.Errorf("第 %d 条 token_sha256 非法: %w", i, hErr)
			}
			sa.RegisterHash(h, e.Binding)
		case strings.TrimSpace(e.TokenEnv) != "":
			val := strings.TrimSpace(os.Getenv(e.TokenEnv))
			if val == "" {
				return nil, nil, fmt.Errorf("第 %d 条引用的环境变量 %s 未设置", i, e.TokenEnv)
			}
			secrets = append(secrets, val)
			_ = sa.RegisterToken(val, e.Binding)
		default:
			return nil, nil, fmt.Errorf("第 %d 条缺少 token_sha256 或 token_env", i)
		}
	}
	return sa, secrets, nil
}

func parseImportAliases(raw []string) (map[string]resourceapi.ImportSource, []string, error) {
	aliases := make(map[string]resourceapi.ImportSource, len(raw))
	var roots []string
	for _, spec := range raw {
		alias, rest, ok1 := strings.Cut(spec, "=")
		source, dir, ok2 := strings.Cut(rest, ":")
		alias, source, dir = strings.TrimSpace(alias), strings.TrimSpace(source), strings.TrimSpace(dir)
		if !ok1 || !ok2 || alias == "" || source == "" || dir == "" {
			return nil, nil, fmt.Errorf("import-alias %q 格式必须为 alias=source:dir", spec)
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return nil, nil, fmt.Errorf("import-alias %q 目录非法", alias)
		}
		aliases[alias] = resourceapi.ImportSource{Source: source, Dir: absDir}
		if !slices.Contains(roots, absDir) {
			roots = append(roots, absDir)
		}
	}
	return aliases, roots, nil
}

func parsePinnedRevisions(raw string) (map[string]int, error) {
	items := splitCSV(raw)
	if len(items) == 0 {
		return nil, nil
	}
	out := make(map[string]int, len(items))
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		if k = strings.TrimSpace(k); !ok || k == "" {
			return nil, fmt.Errorf("pinned-revisions 项 %q 格式必须为 source/pkg=rev", item)
		}
		rev, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || rev <= 0 {
			return nil, fmt.Errorf("pinned-revisions 项 %q 的修订号必须为正整数", item)
		}
		out[k] = rev
	}
	return out, nil
}

func splitCSV(raw string) []string {
	return resourceapi.CleanNonEmpty(strings.Split(raw, ","))
}
