package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"teda/internal/backendlaunch"
	"teda/internal/l2config"
	"teda/internal/tui"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const version = "0.7.0-dev.20"

// handshakeTimeout 是 capabilities 握手的期限。
const handshakeTimeout = 15 * time.Second

const usage = `TEDA —— 统一对话、受控编码目标执行、本机网页工作台、会话只读查看与诊断、本机知识检索

默认入口（teda / teda chat）：
  直接输入自然语言提问或描述需求（不支持直接任选任意模型，
  不列举历史、无需先手工配置工程，发送可能联网）。
  新建任务时，直接描述需要完成的工作：
  1. 本机顾问先整理方案与执行组合，供你在对话中审阅并确认任务（方案阶段拒绝原生工具权限，但基础 Agent 子进程并非操作系统沙箱）；
  2. 可随时补充或修改任务。核对后，手动输入“确认执行”并发送，TEDA 才自动准备并接入当前工程的受管后台，
     创建或推进持久议题与目标。
     队列、自动重试、历史与复制内容都不会替你授权；若缺少真实配置、工具或权限会如实提示，绝不冒充就绪。
  3. 编码目标走编程套件（teda/coding）真实 13 节点流水线，执行计划与必要工具权限均须用户显式审批
     （不支持无人值守自动审批），在隔离副本中运行并经独立验收，最终交付候选补丁与验收报告，
     不会自动合入用户工程。
  4. 退出终端界面后，受管后台上的持久目标继续运行，重新进入同工程即可查看进度与产物；
     查看只读历史会话请用 teda inspect。

后台与连接方式：
  自动接入受管后台（默认）
      在当前工程运行 teda 时，若已登记受管共享后台则直接重连或自动拉起；
      若尚未准备，则先以本机临时后台进入顾问对话（退出时随之关闭，不改配置），
      待你在原对话确认执行方案后自动准备并接入当前工程受管后台，无需另开终端先手工初始化。
  自动模式（inspect / diagnose）
      本进程启动同级 teda-backend 子进程（或 TEDA_BACKEND_BINARY 指定的绝对路径），
      参数为 serve --workspace 当前目录 --listen 127.0.0.1:0 --parent-control。
      给了 --session PATH 时只追加该精确文件的 --allow-file，不扩大到父目录，也不读其内容；
      凭据随机生成，只经环境 TEDA_BACKEND_TOKEN 传给子进程；本进程退出时后台随之退出。
  显式连接（高级）
      --backend URL，或为默认命令设置 TEDA_BACKEND_URL，连接已经在运行的后台。
      凭据只读环境 TEDA_BACKEND_TOKEN；握手后固定后台实例。
      --backend-config PATH，读取私有 connection.json 连接已有共享后台并固定实例；
      与 --backend URL 互斥，不能同时指定。
      本进程退出只释放自己的快照并关闭本界面建立的对话，不终止共享后台上的持久目标。
      显式连接不能用客户端路径登记来源，请用 --source REF 传后台给出的 source_ref。

用法：
  teda [--backend-config PATH | --backend URL]
                                    默认：进入统一对话界面，直接说需求并确认方案即可自动接入受管后台
  teda chat [--backend-config PATH | --backend URL]
                                    显式进入统一对话界面，参数与默认 teda 一致
  teda web [-c FILE] [-a ADDR]       网页工作台（仅 -c 配置文件、-a 监听地址、-v 版本、-h 帮助四个参数），输出一行 http:// 地址直达看板；
                                     需含 webui 资源的后台构建，不输出原生凭据，同源 HttpOnly 会话支持持久看板、基础对话、套件选用、
                                     新建任务、确认执行、待答与审批、浏览器与桌面授权，以及任务和产物查看；
                                     未登记工程使用本机临时服务，可确认方案后准备并切换至同工程受管服务
  teda inspect                      自动模式：选择当前工作区的会话（只读入口）
  teda inspect --session PATH       自动模式：打开指定会话文件（只读，不修改原文件）
  teda inspect [--backend URL] [--source REF]
  teda diagnose --session PATH [--turn N] [--json] [--model --allow-model]
                                    自动模式诊断；加 --model --allow-model 才请求语义分析
  teda diagnose --backend URL --source REF [--turn N] [--json] [--model --allow-model]
                                    显式连接诊断
  teda prompts --dir DIR --role ROLE  只读预览角色提示词快照（输出 JSON，不发起请求）
  teda prompts --admin --dir DIR [--port N]
                                    本机管理员 Web Markdown 编辑器：启动时在管理员终端提供链接；保存不改变运行中会话
  teda knowledge init --dir DIR     创建新目录和合成 catalog.json（不覆盖已有文件）
  teda knowledge serve --catalog PATH [--listen 127.0.0.1:8787]
                                    本机受控检索服务：HTTP /api/func_routes 与 MCP /mcp
  teda knowledge mcp --catalog PATH [--credential-env TEDA_RETRIEVAL_TOKEN]
                                    stdio MCP 服务，stdout 仅协议，日志在 stderr
  teda knowledge experience bind|propose|publish|grant|revoke
  teda init --base DIR [--isolation boxlite|docker] [--demo DIR]
                      [--workspace DIR --read-root DIR --checks DIR --allow PATH]...
                                    可选高级命令：手工登记自定义受信配置、多工程或合成演示工程
                                    （日常使用无需先运行；给出 --read-root 时只登记单个 --workspace）
  teda governance help              管理异步治理、人工审核和候选独立复核
  teda feedback help               导出受信登记下的私有反馈数据
  teda project-file help           核对、读取或复制本任务获准文件
  teda suite-billing help          核对和管理本机套件权益与账单预览
  teda collab [--task ID]          查看当前工程受管后台的协作岗位视图并输出 JSON；
                                    需工程已登记受管后台且后台已启用协作，岗位与主机不接受参数指定
  teda backend ARGS                 可选高级命令：转发给同级 teda-backend
  teda suite help                   查看发布版、预检并管理本机套件及业务绑定
  teda version                      显示版本
  teda help                         显示本帮助

看板与业务套件：
  在统一界面按 F2 打开议题与目标看板（t 新建议题、g 新建目标、u 手选套件、r 打开建议面板、b 受控工具、
  w 确认执行、a 答复待答，Esc 返回对话并保留原草稿）。
  看板中选中已绑定套件的目标按 d 可查看受控资料目录与章节正文（只读，不发模型）；
  在建议面板（r）中按 d/i（以及 s/o，0 重置）可纠正交付物、意图等维度后按 r 补查（仅建议，确认后才绑定）。
  浏览器与桌面等受控工具可在看板按 b 或在网页端使用：须先核对范围授权再对单次冻结提案显式审批，
  可撤权、停止并核对脱敏回执与证据，绝不静默执行。
  售前客服套件按已授权单店资料或显式选用的本机合成示例生成待复核草稿与出处，不外发、不建单、不扣费
  正式资料可在终端看板按 s 打开「单店客服资料管理」，或在网页工作台打开「客服门店资料」，预检获准目录并确认发布。
  受管编程默认用 BoxLite 隔离工程副本，通过 acpx 接入已登记的 mcode 或 codex 档位。
  Docker 仅用于显式配置的档位，也可登记 pi。编程套件运行真实 13 节点流程，独立验收后交付候选补丁和报告，
  不会自动合入用户工程。所有计划与必要工具权限均须显式审批。

编码目标与快捷入口：
  没有 teda task 子命令。编码目标可直接在默认对话中提出并在审阅方案后确认启动；
  受管执行服务就绪后，也可在同一界面通过默认输入框（G/add、G/edit、G/off、G/on、G/esc、
  N@task、L@task、U@agent）或 Ctrl+G 管理目标，按 Ctrl+P 逐项处理待批准权限，并查看增量、历史目标与冻结产物；
  对话中按 Esc 可收起面板、停止当前轮或对运行中目标发起受控停止（保留草稿与历史）。
  teda inspect 只做只读会话查看与诊断，不修改原会话文件，不创建持久目标。

诊断选项：
  --session PATH   会话 .jsonl 文件路径（自动模式必填）
  --backend URL    已运行后台的地址，例如 http://127.0.0.1:8787
  --source REF     后台给出的 source_ref，仅配合 --backend
  --turn N         只诊断第 N 回合，缺省为全快照；回合是否存在由后台校验
  --json           以 JSON 输出报告
  --model          使用后台已配置的模型做语义分析
  --allow-model    明确同意把已展示的限定证据摘录发送给模型

模型与知识库配置（TEDA_MODEL_BASE_URL、TEDA_MODEL_NAME、TEDA_MODEL_API_KEY、
TEDA_KNOWLEDGE_URL、TEDA_RETRIEVAL_TOKEN、TEDA_TASK_ID）由后台读取，本进程只转交。
选择器语法：L@ 即时给出对象候选（task、agent、session、suite 等），支持 L@task、N@task、V@task#id、
U@agent、L@session、L@suite、V@suite、U@suite、V@file#名称、U@skill#名称、V@kg 关键词。
N/E/L/U/C/X/V/H/I 分别为新建、编辑、列出、选用、关闭、移除、查看、帮助、安装。
未接入或未支持的选择器组合会明确提示，不会误发给聊天模型。
内部开发版 ` + version + `（套件与计量开发预览，仍在联验，非正式发布）。
套件计量和账单仅在本机预览，不扣费。
预算提醒目前只覆盖对话发送（任务级预算控制尚待接线），对话估价与任务参考用量均按用户自填的参考单价估算，
仅供参考、非全额费用统计、不是扣款；
当前以单元自测与离线/合成夹具验证为主，真实厂商模型及目标平台运行由使用方验收。
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "错误："+safeText(err.Error()))
		os.Exit(1)
	}
}

// 默认命令（无子命令或直接带标志）进入统一对话界面；inspect 仍是显式的只读会话入口。
func run(args []string) error {
	if len(args) == 0 {
		return runChat(nil)
	}
	switch args[0] {
	case "knowledge":
		return runKnowledge(args[1:])
	case "suite":
		return runSuite(args[1:])
	case "chat":
		return runChat(args[1:])
	case "web":
		return runWeb(args[1:])
	case "inspect":
		return runInspect(args[1:])
	case "diagnose":
		return runDiagnose(args[1:])
	case "governance":
		return runGovernance(args[1:])
	case "prompts":
		return runPrompts(args[1:])
	case "init":
		return runInit(args[1:])
	case "feedback":
		return runFeedback(context.Background(), args[1:], os.Stdout)
	case "project-file":
		return runProjectFile(context.Background(), args[1:], os.Stdout)
	case "suite-billing":
		return runSuiteBilling(context.Background(), args[1:], os.Stdout)
	case "collab":
		if len(args) > 1 && (args[1] == "enable" || args[1] == "view") {
			return runCollabOnboarding(context.Background(), args[1], args[2:], os.Stdout)
		}
		return runCollab(context.Background(), args[1:], os.Stdout)
	case "backend":
		return runBackend(args[1:])
	case "version", "--version", "-v":
		fmt.Println("teda " + version)
		return nil
	case "help", "--help", "-h":
		fmt.Print(usage)
		return nil
	default:
		if strings.HasPrefix(args[0], "-") {
			return runChat(args)
		}
		return errors.New("未知命令，输入 teda help 查看用法")
	}
}

func newFlagSet(name string) *flag.FlagSet {
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	return set
}

// parseArgs 统一处理 --help 与多余位置参数。
func parseArgs(set *flag.FlagSet, args []string) (bool, error) {
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(usage)
			return true, nil
		}
		return false, fmt.Errorf("%s 参数错误，输入 teda help 查看用法", set.Name())
	}
	if set.NArg() > 0 {
		return false, fmt.Errorf("%s 不接受位置参数", set.Name())
	}
	return false, nil
}

// errExplicitWithSession 说明显式连接不能借客户端路径登记来源。
var errExplicitWithSession = errors.New("显式连接后台时不能用客户端路径登记来源：请去掉 --session，改用 --source 传后台给出的 source_ref；或去掉 --backend 使用自动模式")

func runInspect(args []string) error {
	set := newFlagSet("inspect")
	session := set.String("session", "", "会话文件路径（仅自动模式）")
	backendURL := set.String("backend", "", "已运行后台的地址，例如 http://127.0.0.1:8787")
	source := set.String("source", "", "后台给出的 source_ref，仅配合 --backend")
	helped, err := parseArgs(set, args)
	if helped {
		return nil
	}
	if err != nil {
		return err
	}
	explicit := explicitBackendURL(*backendURL)
	switch {
	case explicit != "" && strings.TrimSpace(*session) != "":
		return errExplicitWithSession
	case explicit == "" && *source != "":
		return errors.New("--source 只能与 --backend 一起使用")
	}
	return runConnected(explicit, *session, func(client *uiclient.Client, caps uiprotocol.CapabilitiesOut) error {
		// 显式连接原样转交 --source；自动模式按 --session 核对唯一精确来源。快照由 tui.Run 释放。
		initial := *source
		if strings.TrimSpace(*session) != "" {
			var err error
			if initial, err = soleInitialSource(caps); err != nil {
				return err
			}
		}
		return tui.Run(client, initial, caps)
	})
}

// errBackendMutex 说明 --backend-config 与 --backend URL 互斥。
var errBackendMutex = errors.New("--backend-config 与 --backend 不能同时使用，请只选择一种连接方式")

type chatFlags struct {
	backendURL    string
	backendConfig string
}

func parseChatFlags(args []string) (chatFlags, bool, error) {
	set := newFlagSet("chat")
	backendURL := set.String("backend", "", "已运行后台的地址，例如 http://127.0.0.1:8787")
	backendConfig := set.String("backend-config", "", "共享后台的私有 connection.json")
	helped, err := parseArgs(set, args)
	if helped || err != nil {
		return chatFlags{}, helped, err
	}
	hasURL, hasConfig := false, false
	set.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "backend":
			hasURL = true
		case "backend-config":
			hasConfig = true
		}
	})
	if hasURL && hasConfig {
		return chatFlags{}, false, errBackendMutex
	}
	cfg := strings.TrimSpace(*backendConfig)
	if hasConfig && cfg == "" {
		return chatFlags{}, false, errors.New("--backend-config 不能为空")
	}
	return chatFlags{backendURL: strings.TrimSpace(*backendURL), backendConfig: cfg}, false, nil
}

// runChat 进入统一界面：无连接参数时优先复用或拉起当前工程登记的受管共享后台，
// 没有登记则走自动后台直接提问；给定 --backend-config 时读取私有连接文件连接共享后台并固定实例。
// 共享后台不由本进程终止，界面退出时只关闭自己建立的对话。
func runChat(args []string) error {
	opts, helped, err := parseChatFlags(args)
	if helped || err != nil {
		return err
	}
	if opts.backendConfig != "" {
		client, caps, err := connectBackendConfig(opts.backendConfig)
		if err != nil {
			return err
		}
		return chatEntry(client, caps)
	}
	if explicit := explicitBackendURL(opts.backendURL); explicit != "" {
		// 显式连接保持原行为：失败直接报错，不换用受管服务，也不回退自动模式。
		client, caps, err := connectExplicit(explicit)
		if err != nil {
			return err
		}
		return chatEntry(client, caps)
	}
	return runManagedChat()
}

// chatEntry 是统一界面的入口；测试替换它以核对默认命令把哪个后台交给了界面。
var chatEntry = runChatWithGoals

// runManagedChat 是默认入口：当前工程登记了受信本机执行服务时，复用或拉起共享后台并连接；
// 没有登记配置时发现并共享同用户同规范工程的唯一临时回环后台（不写受管配置、不授权 L2 执行，
// 只要仍有活跃端连接即保持存活，最后持有者释放后自动优雅退出并清理）；
// 发现或拉起受管服务失败时保留普通咨询入口，并在进入界面前向终端写出真实状态。
func runManagedChat() error {
	root, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("无法读取启动工作目录：%w", err)
	}
	handle, err := backendlaunch.ConnectManaged(context.Background(), backendlaunch.ManagedConnectOptions{
		Root: root,
	})
	if err == nil {
		defer func() { _ = handle.Release() }()
		return chatEntry(handle.Client, handle.Caps)
	}
	if errors.Is(err, backendlaunch.ErrNoManagedConfig) {
		shared, sErr := backendlaunch.ConnectSharedEphemeral(context.Background(), backendlaunch.SharedEphemeralConnectOptions{
			Root: root,
		})
		if sErr != nil {
			return fmt.Errorf("启动后台失败：%w", sErr)
		}
		defer func() { _ = shared.Release() }()
		return chatEntry(shared.Client, shared.Caps)
	}
	fmt.Fprintf(os.Stderr, "提示：受管共享后台不可用（%s），本次改为普通咨询入口；持久编码目标不可用，修复后重新运行 teda 即可。\n",
		safeText(err.Error()))
	return runConnected("", "", func(client *uiclient.Client, caps uiprotocol.CapabilitiesOut) error {
		return chatEntry(client, caps)
	})
}

// explicitBackendURL 取显式后台地址：标志优先，其次 TEDA_BACKEND_URL；为空走自动模式。
func explicitBackendURL(flagValue string) string {
	if explicit := strings.TrimSpace(flagValue); explicit != "" {
		return explicit
	}
	return strings.TrimSpace(os.Getenv("TEDA_BACKEND_URL"))
}

// runConnected 按显式或自动模式建立客户端后交给界面。显式连接不终止共享后台；
// 自动模式启动自有后台（寿命与本进程一致），sessionPath 非空时只追加该精确文件的授权。
func runConnected(explicit, sessionPath string, open func(*uiclient.Client, uiprotocol.CapabilitiesOut) error) error {
	if explicit != "" {
		client, caps, err := connectExplicit(explicit)
		if err != nil {
			return err
		}
		return open(client, caps)
	}
	backend, err := backendlaunch.Start(context.Background(), backendlaunch.Options{SessionPath: sessionPath})
	if err != nil {
		return fmt.Errorf("启动后台失败：%w", err)
	}
	defer func() {
		if err := backend.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "提示："+safeText(err.Error()))
		}
	}()
	client, err := backend.Client()
	if err != nil {
		return fmt.Errorf("连接后台失败：%w", err)
	}
	caps, err := capabilities(client)
	if err != nil {
		return err
	}
	return open(client, caps)
}

// soleInitialSource 取启动时登记的唯一精确文件引用；多个或没有时拒绝猜测。
func soleInitialSource(caps uiprotocol.CapabilitiesOut) (string, error) {
	switch len(caps.InitialSourceRefs) {
	case 1:
		return caps.InitialSourceRefs[0], nil
	case 0:
		return "", errors.New("后台没有登记该会话文件")
	default:
		return "", errors.New("后台登记了多个初始来源，无法确定要打开的会话")
	}
}

// connectPinned 与已运行后台完成一次握手并固定实例，之后的响应都须来自同一实例。
// 本函数不创建、也不终止任何进程。
func connectPinned(baseURL, token string) (*uiclient.Client, uiprotocol.CapabilitiesOut, error) {
	var caps uiprotocol.CapabilitiesOut
	probe, err := uiclient.New(uiclient.Config{URL: baseURL, Token: token})
	if err != nil {
		return nil, caps, fmt.Errorf("后台地址或凭据不合法：%w", err)
	}
	caps, err = capabilities(probe)
	if err != nil {
		return nil, caps, err
	}
	client, err := uiclient.New(uiclient.Config{URL: baseURL, Token: token, InstanceID: caps.InstanceID})
	if err != nil {
		return nil, caps, fmt.Errorf("无法固定后台实例：%w", err)
	}
	return client, caps, nil
}

// connectExplicit 通过环境变量凭据连接已运行的后台并固定实例。
func connectExplicit(baseURL string) (*uiclient.Client, uiprotocol.CapabilitiesOut, error) {
	token := os.Getenv("TEDA_BACKEND_TOKEN")
	if strings.TrimSpace(token) == "" {
		return nil, uiprotocol.CapabilitiesOut{}, errors.New("显式连接后台需要环境变量 TEDA_BACKEND_TOKEN")
	}
	return connectPinned(baseURL, token)
}

// connectBackendConfig 读取私有连接文件并共用握手流程连接共享后台、固定实例。
func connectBackendConfig(path string) (*uiclient.Client, uiprotocol.CapabilitiesOut, error) {
	var caps uiprotocol.CapabilitiesOut
	conn, err := l2config.ReadConnection(path)
	if err != nil {
		return nil, caps, fmt.Errorf("读取后台连接配置失败：%w", err)
	}
	if strings.TrimSpace(conn.URL) == "" {
		return nil, caps, errors.New("共享后台尚未启动：先运行 teda-backend serve --config <受信配置>，再用 teda --backend-config PATH 连接")
	}
	client, caps, err := connectPinned(conn.URL, conn.Token)
	if err != nil {
		return nil, caps, fmt.Errorf("无法连接共享后台（可能未启动或端口已变化）：%w", err)
	}
	return client, caps, nil
}

// capabilities 完成一次有界握手；客户端自身不重试。
func capabilities(client *uiclient.Client) (uiprotocol.CapabilitiesOut, error) {
	var caps uiprotocol.CapabilitiesOut
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	if err := client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
		return caps, fmt.Errorf("后台握手失败：%w", err)
	}
	if caps.InstanceID == "" {
		return caps, errors.New("后台握手失败：响应缺少实例标识")
	}
	return caps, nil
}

// runInit 登记受信配置并生成私有连接文件；它不启动任何进程，也不输出凭据。
func runInit(args []string) error {
	set := newFlagSet("init")
	base := set.String("base", "", "应用私有目录")
	demo := set.String("demo", "", "在新的空目录生成合成库存工程")
	image := set.String("image", "", "固定镜像 ID")
	checks := set.String("checks", "", "最近一个 --workspace 的受信测试树")
	isolation := set.String("isolation", l2config.IsolationBoxLite, "隔离档位，boxlite 或显式 docker")
	boxLiteRegistration := set.String("boxlite-registration", "", "BoxLite 和宿主模型路由的受信 JSON 登记路径")
	var workspaces, readRoots, profiles, allow repeatedFlags
	set.Var(&workspaces, "workspace", "可写工程的源目录，可重复")
	set.Var(&readRoots, "read-root", "单个 --workspace 的只读参考目录，可重复；给出时只登记一个 --workspace，多个工程请直接编辑 config.yaml")
	set.Var(&allow, "allow", "固定验收允许改动的相对路径，可重复")
	set.Var(&profiles, "profile", "只登记指定 Agent，可重复。BoxLite 支持 mcode 或 codex，Docker 支持 mcode、codex 或 pi")
	helped, err := parseArgs(set, args)
	if helped {
		return nil
	}
	if err != nil {
		return err
	}
	var reg *l2config.BoxLiteConfig
	if strings.TrimSpace(*isolation) == l2config.IsolationBoxLite {
		reg, err = l2config.LoadBoxLiteRegistration(*boxLiteRegistration)
		if err != nil {
			return err
		}
	}
	res, err := l2config.Init(l2config.InitOptions{Base: *base, Demo: *demo, Workspaces: workspaces,
		Isolation: strings.TrimSpace(*isolation), BoxLite: reg,
		ReadRoots: readRoots, Checks: *checks, Allow: allow, Profiles: profiles, Image: *image})
	if err != nil {
		return err
	}
	fmt.Printf("已登记受信配置：%s\n连接文件：%s\n档位：%s\n验收器：%s\n", res.ConfigPath, res.ConnectionPath,
		strings.Join(res.Profiles, ", "), strings.Join(res.Verifiers, ", "))
	if res.DemoDir != "" {
		fmt.Printf("演示工程：%s\n下一步：teda-backend serve --config %s\n", res.DemoDir, res.ConfigPath)
	}
	return nil
}

type repeatedFlags []string

func (l *repeatedFlags) String() string { return strings.Join(*l, ",") }

func (l *repeatedFlags) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("值不能为空")
	}
	*l = append(*l, value)
	return nil
}

// runBackend 把参数原样转给同级 teda-backend；共享后台由此显式启动，不由界面隐式派生。
func runBackend(args []string) error {
	bin := strings.TrimSpace(os.Getenv("TEDA_BACKEND_BINARY"))
	if bin == "" {
		var err error
		bin, err = backendlaunch.SiblingBackend()
		if err != nil {
			return err
		}
	} else if _, err := os.Stat(bin); err != nil {
		return errors.New("找不到 TEDA_BACKEND_BINARY 指定的后台可执行文件")
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
