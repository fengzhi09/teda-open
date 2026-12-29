// Package suitemcp 基于既有的 resourceapi、goalbook 与 builtins 装配真实目标的受限套件 MCP。
// 本包强制只读与最小权限：每次列举、搜索、精读、Skill 或套件工具调用均现场核验目标状态、
// 只读绑定文件、固定目标修订、套件绑定及资源包启用/授权/修订，任一不一致立即失败关闭。
package suitemcp

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/builtins"
	"teda/internal/feedback"
	"teda/internal/goalbook"
	"teda/internal/interactionbridge"
	"teda/internal/interactionmcp"
	"teda/internal/resource"
	"teda/internal/resourceapi"
)

const (
	// ToolCodingWorkflow 是编码套件只读流程与规则查询工具名。
	ToolCodingWorkflow = "teda_coding_workflow_inspect"
	// ToolPresalesRules 是售前客服套件只读规则与分篇查询工具名。
	ToolPresalesRules = "teda_presales_rules_inspect"
	// ToolQuestionAnswer 是当前实例最近一个普通澄清答案的只读取回工具名。
	ToolQuestionAnswer = "teda_question_answer_get"

	defaultSubjectID    = "teda-suite-mcp"
	maxBindingFileBytes = 64 * 1024
)

// ActiveBinding 是受信启动器维护的只读当前目标绑定文件模型。
type ActiveBinding struct {
	Workspace        string                 `json:"workspace,omitempty"`
	WorkspaceID      string                 `json:"workspace_id,omitempty"`
	GoalID           string                 `json:"goal_id"`
	GoalRevision     uint64                 `json:"goal_revision,omitempty"`
	SpecRevision     uint64                 `json:"spec_revision,omitempty"`
	SuiteID          string                 `json:"suite_id"`
	SuiteRevision    string                 `json:"suite_revision"`
	PackageRevision  int                    `json:"package_revision,omitempty"`
	InvocationID     string                 `json:"invocation_id,omitempty"`
	StoreID          string                 `json:"store_id,omitempty"`
	BrandID          string                 `json:"brand_id,omitempty"`
	TeamID           string                 `json:"team_id,omitempty"`
	ExpiresAt        time.Time              `json:"expires_at,omitempty"`
	Revoked          bool                   `json:"revoked,omitempty"`
	SuitePin         *resource.SuitePin     `json:"suite_pin,omitempty"`
	QuestionWait     *goalbook.QuestionWait `json:"question_wait,omitempty"`
	BusinessBindings []string               `json:"business_bindings,omitempty"`
}

// InteractionConfig 配置目标模式下可选的受控动作桥接（仅暴露发现、提案与脱敏回执三工具）。
// 必须由受信启动器显式提供；普通资源模式及未配置本项的目标模式绝不授予动作提案能力。
type InteractionConfig struct {
	// ConnectionFile 是受信启动器维护的 0600 桥接连接 JSON 文件路径（必填）。
	ConnectionFile string
	// Token 可选：显式传入的专用桥接令牌（必须与模型 MCP 令牌及后台原生凭据严格分离）。
	Token string
	// TokenEnv 可选：读取专用桥接令牌的环境变量名。
	TokenEnv string
	// Timeout 可选：单次本机回环桥接请求超时，默认 10s。
	Timeout time.Duration
}

// Config 控制真实目标受限套件 MCP 的启动绑定参数。
type Config struct {
	ProjectFiles       *resourceapi.ProjectFileConfig
	WorkspaceDir       string
	WorkspaceID        string
	StateDir           string
	GoalID             string
	GoalRevision       uint64
	SuiteID            string
	SuiteRevision      string
	InvocationID       string
	BindingFile        string
	PlanningBinding    *ActiveBinding
	PlanningGrantStamp [32]byte
	AskBindingFile     string
	Token              string
	SubjectID          string
	StoreID            string
	BrandID            string
	TeamID             string
	MaxFetchBytes      int
	EnableResources    *bool
	EnableSkills       *bool
	ExpiresAt          time.Time
	Logger             *slog.Logger
	Now                func() time.Time
	Interaction        *InteractionConfig
	SuiteEntitlement   resource.SuiteEntitlementCheck
	TaskBinding        *TaskBinding
	SuiteTerms         resource.SuiteTermsLookup
	// PersonVerifyHooks 由受信启动器注入的本人验证工具钩子（默认关闭）。
	PersonVerifyHooks []resourceapi.SuiteToolHook
}

// TaskBinding 固定目标当前委托的任务与登记 Agent。
type TaskBinding struct {
	TaskID string
	Agent  string
}

// BoundSnapshot 描述本次受限套件 MCP 启动时锁定的目标、套件与包修订快照。
type BoundSnapshot struct {
	WorkspaceDir        string
	WorkspaceID         string
	StateDir            string
	GoalID              string
	GoalRevision        uint64
	SpecRevision        uint64
	SuiteID             string
	SuiteRevision       string
	PackageID           string
	PackageRevision     int
	ManifestDigest      string
	InvocationID        string
	StoreID             string
	BrandID             string
	TeamID              string
	explicitWorkspaceID bool
	SuitePin            resource.SuitePin
	suiteRefs           []resource.Ref
	businessBindings    []string
}

func (s BoundSnapshot) caller() resource.Caller {
	return resource.Caller{
		Role:        resource.RoleReader,
		WorkspaceID: s.WorkspaceID,
		StoreID:     s.StoreID,
		BrandID:     s.BrandID,
		TeamID:      s.TeamID,
	}
}

// Runtime 持有真实目标的 goalbook、可选 builtins 目录、实时授权器与统一分发器或独立受控动作通道。
type Runtime struct {
	goalStore         *goalbook.Store
	catalog           *builtins.Catalog
	authorizer        *GoalAuthorizer
	dispatcher        *resourceapi.Dispatcher
	interactionClient *interactionbridge.Client
	interactionSvc    *interactionmcp.Service
	interactionOnly   bool
	logger            *slog.Logger
	token             string
	askMu             sync.Mutex
	askFeedback       *gatewayAskFeedback
}

// WorkspaceID 按与 backend.boardWorkspaceID 完全一致的规则生成工作区隔离标识。
func WorkspaceID(workspace string) (string, error) {
	if strings.TrimSpace(workspace) == "" {
		return "", resourceapi.NewProblem("InvalidQuery", "必须指定工作区根目录。")
	}
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return "", resourceapi.NewProblem("InvalidQuery", "工作区路径非法。")
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil && realPath != "" {
		abs = realPath
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return "ws-" + hex.EncodeToString(sum[:16]), nil
}

// ResolveStateDir 按与 backend.boardStateBaseDir 完全一致的优先级解析状态根目录。
func ResolveStateDir(explicit string) string {
	for _, v := range []string{explicit, os.Getenv("TEDA_STATE_DIR")} {
		if dir := strings.TrimSpace(v); dir != "" {
			return dir
		}
	}
	home, _ := os.UserHomeDir()
	cfgDir, _ := os.UserConfigDir()
	for _, base := range []struct {
		root string
		sub  []string
	}{
		{os.Getenv("XDG_DATA_HOME"), []string{"teda", "goalbook"}},
		{home, []string{".local", "share", "teda", "goalbook"}},
		{cfgDir, []string{"teda", "goalbook"}},
	} {
		if r := strings.TrimSpace(base.root); r != "" {
			return filepath.Join(append([]string{r}, base.sub...)...)
		}
	}
	return filepath.Join(os.TempDir(), "teda-goalbook")
}

// BuiltinsDir 返回预置资源库目录，与 backend.boardBuiltinsResourceDir 保持一致。
func BuiltinsDir(stateDir string) string {
	return filepath.Join(stateDir, "builtins-resources")
}

// ReadActiveBinding 只读加载受信启动器写入的 0600 目标绑定文件，拒绝符号链接、宽权限、非当前用户、超大文件与非法字段。
func ReadActiveBinding(filePath string) (ActiveBinding, error) {
	raw, err := interactionbridge.ReadPrivateRegularFile(filePath, maxBindingFileBytes, "当前目标绑定文件")
	if err != nil {
		return ActiveBinding{}, err
	}
	var ab ActiveBinding
	if err := resourceapi.StrictDecodeJSON(raw, &ab); err != nil {
		return ActiveBinding{}, resourceapi.NewProblem("AccessDenied", "目标绑定文件格式非法或存在多余内容。")
	}
	if strings.TrimSpace(ab.GoalID) == "" {
		return ActiveBinding{}, resourceapi.NewProblem("AccessDenied", "目标绑定文件缺少 goal_id。")
	}
	return ab, nil
}

func validateExplicitWorkspaceID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" || len(id) > 96 || id == "." || id == ".." || strings.Contains(id, "..") {
		return "", resourceapi.NewProblem("InvalidQuery", "workspace_id 格式非法。")
	}
	for _, r := range id {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return "", resourceapi.NewProblem("InvalidQuery", "workspace_id 包含非法字符。")
		}
	}
	return id, nil
}

func resolveOpenInputs(cfg Config, now time.Time) (bindingFile string, fileBind ActiveBinding, hasFile bool, snap BoundSnapshot, wantGoalRev uint64, err error) {
	if rawFile := strings.TrimSpace(cfg.BindingFile); rawFile != "" {
		absFile, aErr := filepath.Abs(rawFile)
		if aErr != nil {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, resourceapi.NewProblem("InvalidQuery", "goal-binding 路径非法。")
		}
		ab, rErr := ReadActiveBinding(absFile)
		if rErr != nil {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, rErr
		}
		if gErr := checkGrantActive(ab.Revoked, ab.ExpiresAt, now, "目标绑定文件"); gErr != nil {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, gErr
		}
		if ab.QuestionWait != nil && ab.ExpiresAt.IsZero() {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, resourceapi.NewProblem("InvalidQuery", "外部规划绑定文件必须指定有效期。")
		}
		bindingFile, fileBind, hasFile = absFile, ab, true
	}
	if cfg.PlanningBinding != nil {
		if hasFile || cfg.PlanningBinding.QuestionWait == nil {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, resourceapi.NewProblem("InvalidQuery", "规划问答必须使用唯一的宿主绑定。")
		}
		fileBind, hasFile = *cfg.PlanningBinding, true
		if gErr := checkGrantActive(fileBind.Revoked, fileBind.ExpiresAt, now, "规划问答授权"); gErr != nil {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, gErr
		}
	}
	var wsDir string
	for _, f := range []struct {
		name, explicit, fromFile string
		dst                      *string
	}{
		{"workspace-dir", cfg.WorkspaceDir, fileBind.Workspace, &wsDir},
		{"goal", cfg.GoalID, fileBind.GoalID, &snap.GoalID},
		{"suite", cfg.SuiteID, fileBind.SuiteID, &snap.SuiteID},
		{"suite-revision", cfg.SuiteRevision, fileBind.SuiteRevision, &snap.SuiteRevision},
		{"invocation-id", cfg.InvocationID, fileBind.InvocationID, &snap.InvocationID},
		{"store", cfg.StoreID, fileBind.StoreID, &snap.StoreID},
		{"brand", cfg.BrandID, fileBind.BrandID, &snap.BrandID},
		{"team", cfg.TeamID, fileBind.TeamID, &snap.TeamID},
	} {
		val, mErr := mergeField(f.name, f.explicit, f.fromFile)
		if mErr != nil {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, mErr
		}
		*f.dst = val
	}
	var wsID string
	if explicitWSID := strings.TrimSpace(cfg.WorkspaceID); explicitWSID != "" {
		cleanWSID, vErr := validateExplicitWorkspaceID(explicitWSID)
		if vErr != nil {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, vErr
		}
		if hasFile && strings.TrimSpace(fileBind.WorkspaceID) != "" && strings.TrimSpace(fileBind.WorkspaceID) != cleanWSID {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, resourceapi.NewProblem("AccessDenied", "目标绑定文件中的 workspace_id 与显式 workspace_id 不匹配。")
		}
		wsID = cleanWSID
		snap.explicitWorkspaceID = true
		if strings.TrimSpace(wsDir) != "" {
			snap.WorkspaceDir = filepath.Clean(wsDir)
		}
	} else {
		derivedID, wErr := WorkspaceID(wsDir)
		if wErr != nil {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, wErr
		}
		if hasFile && strings.TrimSpace(fileBind.WorkspaceID) != "" && strings.TrimSpace(fileBind.WorkspaceID) != derivedID {
			return "", ActiveBinding{}, false, BoundSnapshot{}, 0, resourceapi.NewProblem("AccessDenied", "目标绑定文件中的 workspace_id 与工作区不匹配。")
		}
		wsID = derivedID
		snap.WorkspaceDir = filepath.Clean(wsDir)
	}
	if snap.GoalID == "" {
		return "", ActiveBinding{}, false, BoundSnapshot{}, 0, resourceapi.NewProblem("InvalidQuery", "目标模式必须指定 --goal 或在 --goal-binding 中提供 goal_id。")
	}
	if cfg.GoalRevision > 0 && fileBind.GoalRevision > 0 && cfg.GoalRevision != fileBind.GoalRevision {
		return "", ActiveBinding{}, false, BoundSnapshot{}, 0, resourceapi.NewProblem("RevisionConflict", "启动参数 goal_revision 与目标绑定文件不一致。")
	}
	wantGoalRev = cfg.GoalRevision
	if wantGoalRev == 0 {
		wantGoalRev = fileBind.GoalRevision
	}
	snap.WorkspaceID = wsID
	snap.StateDir = ResolveStateDir(cfg.StateDir)
	return bindingFile, fileBind, hasFile, snap, wantGoalRev, nil
}

// Open 打开真实工作区目标簿与预置套件资源库，锁定本次目标、套件和包修订，并装配受限 MCP 分发器。
func Open(ctx context.Context, cfg Config) (*Runtime, error) {
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, resourceapi.NewProblem("AccessDenied", "目标模式必须绑定启动期凭据，不允许匿名访问。").WithStatus(http.StatusUnauthorized, "未认证")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	bindingFile, fileBind, hasFile, snap, wantGoalRev, err := resolveOpenInputs(cfg, now)
	if err != nil {
		return nil, err
	}

	goalStore, err := goalbook.OpenWorkspace(snap.StateDir, snap.WorkspaceID)
	if err != nil {
		return nil, resourceapi.NewProblem("DependencyUnavailable", fmt.Sprintf("打开目标簿失败: %v", err))
	}
	var catalog *builtins.Catalog
	opened := false
	defer func() {
		if !opened {
			if catalog != nil {
				_ = catalog.Close()
			}
			_ = goalStore.Close()
		}
	}()

	g, err := goalStore.GetGoal(snap.GoalID)
	if err != nil {
		return nil, mapGoalbookError(err)
	}
	var taskBinding TaskBinding
	var taskGrantStamp [32]byte
	if cfg.TaskBinding != nil {
		taskBinding = *cfg.TaskBinding
		if err := taskBinding.verify(g, snap.InvocationID); err != nil {
			return nil, err
		}
	}
	interactionOnly := g.Suite == nil && cfg.Interaction != nil
	if interactionOnly && fileBind.SuitePin != nil {
		return nil, resourceapi.NewProblem("AccessDenied", "受控动作目标没有与套件引用相符的选用记录。")
	}
	if fileBind.QuestionWait != nil {
		if interactionOnly || fileBind.SuitePin != nil || cfg.TaskBinding != nil {
			return nil, resourceapi.NewProblem("AccessDenied", "规划问答须使用独立的预置套件授权。")
		}
		wantGoalRev = 0
	}
	if err := checkGoalMatches(g, wantGoalRev, 0, snap.SuiteID, snap.SuiteRevision, interactionOnly); err != nil {
		return nil, err
	}
	snap.GoalID = g.ID
	snap.GoalRevision = g.Revision
	snap.SpecRevision = g.SpecRevision
	if !interactionOnly {
		catalog, err = builtins.Open(ctx, BuiltinsDir(snap.StateDir), snap.WorkspaceID)
		if err != nil {
			return nil, resourceapi.NewProblem("DependencyUnavailable", fmt.Sprintf("打开预置资源库失败: %v", err))
		}
		snap.SuiteID, snap.SuiteRevision = g.Suite.SuiteID, g.Suite.SuiteRevision
		if fileBind.SuitePin != nil {
			snap.SuitePin = *fileBind.SuitePin
			snap.businessBindings = slices.Clone(fileBind.BusinessBindings)
			resolved, err := resolvePinnedSuite(ctx, catalog.Service(), snap, cfg.SuiteEntitlement)
			if err != nil {
				return nil, err
			}
			if g.Suite.Digest != "" && g.Suite.Digest != resolved.PackageDigest {
				return nil, resourceapi.MapError(resource.ErrDigestMismatch)
			}
			snap.PackageID = resolved.ManifestRef.PackageID
			snap.PackageRevision = resolved.ManifestRef.Revision
			snap.ManifestDigest = resolved.PackageDigest
			snap.suiteRefs = suiteResolutionRefs(resolved)
		} else {
			pkgID, ok := builtins.PackageID(g.Suite.SuiteID)
			if !ok {
				return nil, resourceapi.NewProblem("AccessDenied", "非预置套件须由受信目标绑定固定安装与发布版本。")
			}
			pkgRev, err := strconv.Atoi(strings.TrimSpace(g.Suite.SuiteRevision))
			if err != nil || pkgRev <= 0 {
				return nil, resourceapi.NewProblem("InvalidQuery", fmt.Sprintf("目标套件修订 %q 必须为正整数。", g.Suite.SuiteRevision))
			}
			snap.PackageID, snap.PackageRevision = pkgID, pkgRev
			item, err := verifyPackageLive(ctx, catalog.Service(), snap.caller(), pkgID, pkgRev, "")
			if err != nil {
				return nil, err
			}
			snap.ManifestDigest = item.Ref.SHA256
		}
		if hasFile {
			if err := verifyBindingSnapshot(fileBind, fileBind, snap, g.Revision, now); err != nil {
				return nil, err
			}
		}
		if taskBinding.TaskID != "" || fileBind.QuestionWait != nil {
			taskGrantStamp, err = catalog.Service().WorkspaceGrantStamp(ctx, snap.caller(), snap.packageRef())
			if err != nil {
				return nil, resourceapi.MapError(err)
			}
		}
	} else {
		snap.SuiteID = ""
		snap.SuiteRevision = ""
		snap.PackageID = ""
		snap.PackageRevision = 0
		snap.ManifestDigest = ""
		if hasFile {
			if err := verifyBindingSnapshot(fileBind, fileBind, snap, g.Revision, now); err != nil {
				return nil, err
			}
		}
	}

	if cfg.PlanningGrantStamp != ([32]byte{}) && cfg.PlanningGrantStamp != taskGrantStamp {
		return nil, resourceapi.NewProblem("AccessDenied", "规划授权代次已变化。")
	}
	continuation, err := bindQuestionWait(fileBind, snap, g, now, taskGrantStamp)
	if err != nil {
		return nil, err
	}

	subject := strings.TrimSpace(cfg.SubjectID)
	redactSecrets := []string{token}
	var bridgeClient *interactionbridge.Client
	var interactionSvc *interactionmcp.Service
	var interactionHooks []resourceapi.SuiteToolHook
	if cfg.Interaction != nil {
		var bErr error
		bridgeClient, bErr = interactionbridge.OpenClient(ctx, interactionbridge.ClientConfig{
			ConnectionFile: cfg.Interaction.ConnectionFile,
			Token:          cfg.Interaction.Token,
			TokenEnv:       cfg.Interaction.TokenEnv,
			MCPToken:       token,
			Timeout:        cfg.Interaction.Timeout,
			Now:            nowFn,
		})
		if bErr != nil {
			return nil, bErr
		}
		bridgeSnap := bridgeClient.Snapshot()
		if bridgeSnap.WorkspaceID != snap.WorkspaceID {
			return nil, resourceapi.NewProblem("AccessDenied", "受控动作桥接工作空间与当前目标工作空间不一致。")
		}
		if bridgeSnap.GoalID != snap.GoalID {
			return nil, resourceapi.NewProblem("AccessDenied", "受控动作桥接目标与当前绑定目标不一致。")
		}
		if bridgeSnap.GoalRevision != snap.GoalRevision {
			return nil, resourceapi.NewProblem("RevisionConflict", "受控动作桥接目标修订与当前目标修订不一致。")
		}
		if subject != "" && subject != bridgeSnap.Subject {
			return nil, resourceapi.NewProblem("AccessDenied", "启动主体与服务端核实的受控动作主体不一致，禁止伪造或覆盖主体。")
		}
		subject = bridgeSnap.Subject
		if cfg.Interaction.Token != "" {
			redactSecrets = append(redactSecrets, strings.TrimSpace(cfg.Interaction.Token))
		} else if resolvedTok, tErr := interactionbridge.ResolveFileToken(cfg.Interaction.ConnectionFile, cfg.Interaction.TokenEnv); tErr == nil && resolvedTok != "" {
			redactSecrets = append(redactSecrets, resolvedTok)
		}
		var hookSource, hookPackageID string
		if !interactionOnly {
			hookSource = builtins.SourceBuiltin
			hookPackageID = snap.PackageID
		}
		var sErr error
		interactionSvc, sErr = interactionmcp.New(interactionmcp.Config{
			Backend:         bridgeClient,
			Resolver:        bridgeClient,
			GoalContexts:    bridgeClient,
			DefaultClientID: bridgeSnap.ClientID,
			Source:          hookSource,
			PackageID:       hookPackageID,
			Now:             nowFn,
		})
		if sErr != nil {
			return nil, sErr
		}
		if !interactionOnly && snap.SuitePin.InstallationID == "" {
			interactionHooks = interactionSvc.SuiteHooks()
		}
	}
	if subject == "" {
		subject = defaultSubjectID
	}
	expiresAt := cfg.ExpiresAt
	if hasFile && !fileBind.ExpiresAt.IsZero() && (expiresAt.IsZero() || fileBind.ExpiresAt.Before(expiresAt)) {
		expiresAt = fileBind.ExpiresAt
	}

	var resSvc *resource.Service
	if catalog != nil {
		resSvc = catalog.Service()
	}
	authz := &GoalAuthorizer{
		goalStore:        goalStore,
		resources:        resSvc,
		bindingFile:      bindingFile,
		fileSnap:         fileBind,
		tokenDigest:      resourceapi.HashToken(token),
		subjectID:        subject,
		snap:             snap,
		interactionOnly:  interactionOnly,
		maxFetchBytes:    cfg.MaxFetchBytes,
		expiresAt:        expiresAt,
		nowFn:            nowFn,
		trackedGoalRev:   g.Revision,
		continuation:     continuation,
		suiteEntitlement: cfg.SuiteEntitlement,
		taskBinding:      taskBinding,
		taskGrantStamp:   taskGrantStamp,
	}
	rt := &Runtime{
		goalStore:         goalStore,
		catalog:           catalog,
		authorizer:        authz,
		interactionClient: bridgeClient,
		interactionSvc:    interactionSvc,
		interactionOnly:   interactionOnly,
		logger:            cfg.Logger,
		token:             token,
	}
	if !interactionOnly {
		hooks := interactionHooks
		if snap.SuitePin.InstallationID == "" {
			hooks = append(rt.suiteHooks(rt.authorizer.continuation == nil), interactionHooks...)
		}
		var projectFiles *resourceapi.ProjectFileConfig
		if cfg.ProjectFiles != nil {
			if taskBinding.TaskID == "" || snap.WorkspaceDir == "" {
				return nil, resourceapi.NewProblem("AccessDenied", "项目文件配置需要已验证的目标任务与工作区。")
			}
			localFiles := *cfg.ProjectFiles
			localFiles.WorkspaceRoot = snap.WorkspaceDir
			projectFiles = &localFiles
		}
		dispatcherCfg := resourceapi.Config{
			ProjectFiles:         projectFiles,
			Resources:            catalog.Service(),
			Authorizer:           authz,
			DefaultMaxFetchBytes: cfg.MaxFetchBytes,
			EnableResources:      cfg.EnableResources,
			EnableSkills:         cfg.EnableSkills,
			SuiteHooks:           hooks,
			PersonVerifyHooks:    cfg.PersonVerifyHooks,
			SuiteEntitlement:     cfg.SuiteEntitlement,
			SuiteTerms:           cfg.SuiteTerms,
			AskUserHandler:       rt.handleAskUser,
			Logger:               cfg.Logger,
			RedactSecrets:        redactSecrets,
		}
		if cfg.AskBindingFile != "" && os.Getenv(feedback.HostConfigEnv) != "" {
			ask, err := openGatewayAskFeedback(cfg.AskBindingFile, authz, g)
			if err != nil {
				return nil, err
			}
			rt.askFeedback = ask
			dispatcherCfg.AskObservationKey = ask.key
			dispatcherCfg.RecordAskActivity = ask.record
			dispatcherCfg.ResolveAskRoute = ask.resolve
		}
		dispatcher, err := resourceapi.NewDispatcher(dispatcherCfg)
		if err != nil {
			return nil, err
		}
		rt.dispatcher = dispatcher
	}
	opened = true
	return rt, nil
}

// Close 释放底层预置资源库与目标簿句柄。
func (r *Runtime) Close() error {
	if r == nil {
		return nil
	}
	var errs []error
	if r.catalog != nil {
		errs = append(errs, r.catalog.Close())
	}
	if r.goalStore != nil {
		errs = append(errs, r.goalStore.Close())
	}
	return errors.Join(errs...)
}

// Dispatcher 返回复用的统一 resourceapi.Dispatcher。
func (r *Runtime) Dispatcher() *resourceapi.Dispatcher { return r.dispatcher }

// Authorizer 返回实时现场校验的目标授权器。
func (r *Runtime) Authorizer() *GoalAuthorizer { return r.authorizer }

// Snapshot 返回启动时锁定的目标、套件与包修订快照。
func (r *Runtime) Snapshot() BoundSnapshot { return r.authorizer.snap }

// InteractionSnapshot 返回已接入受控动作桥接的脱敏连接快照（不含明文凭据）。
func (r *Runtime) InteractionSnapshot() (interactionbridge.ConnectionFile, bool) {
	if r == nil || r.interactionClient == nil {
		return interactionbridge.ConnectionFile{}, false
	}
	return r.interactionClient.Snapshot(), true
}

// StdioServer 构造复用 GoalAuthorizer 现场校验的受限 stdio MCP 服务。
func (r *Runtime) StdioServer() (*mcp.Server, error) {
	if r.interactionOnly {
		return r.interactionStdioServer()
	}
	return r.dispatcher.StdioServerForToken(r.token)
}

// Routes 构造受 Bearer 令牌保护的本地回环 HTTP 路由（/mcp、/api/func_routes、/healthz）。
func (r *Runtime) Routes(opts resourceapi.RoutesOptions) (http.Handler, error) {
	if r.interactionOnly {
		return r.interactionRoutes(opts)
	}
	if r.askFeedback != nil && slices.ContainsFunc(r.askFeedback.binding.Routes, func(route askRoute) bool { return route.Handoff != nil }) {
		opts.SideTalkHandler = http.HandlerFunc(r.askFeedback.handoffHTTP)
	}
	return r.dispatcher.Routes(opts)
}

type trackedQuestion struct {
	pending   goalbook.Question
	askedGoal goalbook.Goal
	answered  *goalbook.Question
}

// GoalAuthorizer 实现 resourceapi.Authorizer；每次请求前后现场核验目标状态、绑定文件、套件与包修订。
type GoalAuthorizer struct {
	goalStore       *goalbook.Store
	resources       *resource.Service
	bindingFile     string
	fileSnap        ActiveBinding
	tokenDigest     [32]byte
	subjectID       string
	snap            BoundSnapshot
	interactionOnly bool
	taskBinding     TaskBinding
	taskGrantStamp  [32]byte
	maxFetchBytes   int
	expiresAt       time.Time

	mu               sync.RWMutex
	nowFn            func() time.Time
	revoked          bool
	trackedGoalRev   uint64
	question         *trackedQuestion
	continuation     *goalbook.QuestionContinuation
	suiteEntitlement resource.SuiteEntitlementCheck
}

// Revoke 立即撤销本目标绑定授权，后续及在途复核立即失败关闭。
func (a *GoalAuthorizer) Revoke() {
	a.mu.Lock()
	a.revoked = true
	a.mu.Unlock()
}

// SetNowFunc 供测试控制时钟验证过期行为。
func (a *GoalAuthorizer) SetNowFunc(fn func() time.Time) {
	a.mu.Lock()
	if fn == nil {
		fn = time.Now
	}
	a.nowFn = fn
	a.mu.Unlock()
}

func (a *GoalAuthorizer) ask(store *goalbook.Store, in goalbook.AskInput) (goalbook.Goal, goalbook.CommandReceipt, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.continuation != nil {
		in.ExpectedRevision = a.continuation.OriginalRevision
		in.Continuation = a.continuation
		if in.CommandID == "" {
			return goalbook.Goal{}, goalbook.CommandReceipt{}, goalbook.ErrInvalidInput
		}
		in.CommandID = scopedQuestionCommand(a.continuation.GrantDigest, in.CommandID)
		if !a.fileSnap.ExpiresAt.IsZero() {
			in.ExpiresAt = &a.fileSnap.ExpiresAt
		}
		return store.Ask(in)
	}
	in.ExpectedRevision = a.trackedGoalRev
	if in.CommandID != "" {
		if rec, err := store.GetReceipt(in.CommandID); err == nil {
			in.ExpectedRevision = rec.Revision - 1
		}
	}
	g, rec, err := store.Ask(in)
	if err != nil || rec.Replayed {
		return g, rec, err
	}
	if g.Revision != a.trackedGoalRev+1 || g.PendingQuestion == nil ||
		g.PendingQuestion.GoalRevision != g.Revision ||
		g.SpecRevision != a.snap.SpecRevision || g.Suite == nil ||
		g.Suite.SuiteID != a.snap.SuiteID || g.Suite.SuiteRevision != a.snap.SuiteRevision {
		return goalbook.Goal{}, goalbook.CommandReceipt{}, resourceapi.NewProblem("RevisionConflict", "提问后的目标状态与授权快照不一致。")
	}
	a.trackedGoalRev = g.Revision
	a.question = &trackedQuestion{pending: *g.PendingQuestion, askedGoal: g}
	return g, rec, nil
}

func (a *GoalAuthorizer) reconcileQuestion(g goalbook.Goal) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()

	q := a.question
	if q == nil || q.answered != nil || q.pending.GoalRevision != a.trackedGoalRev ||
		g.Revision != q.pending.GoalRevision+1 || g.PendingQuestion != nil ||
		len(g.QuestionHistory) != len(q.askedGoal.QuestionHistory)+1 {
		return a.trackedGoalRev
	}
	done := g.QuestionHistory[len(g.QuestionHistory)-1]
	expected := q.pending
	expected.Status = goalbook.QuestionAnswered
	expected.Answer = done.Answer
	expected.ResolvedAt = done.ResolvedAt
	prevLen := len(q.askedGoal.QuestionHistory)
	if done.Status == goalbook.QuestionAnswered && done.Answer != nil && !done.Answer.Canceled &&
		isPlainQuestion(done.Kind) && reflect.DeepEqual(done, expected) &&
		(prevLen == 0 || reflect.DeepEqual(g.QuestionHistory[:prevLen], q.askedGoal.QuestionHistory)) &&
		sameGoalContent(g, q.askedGoal) {
		q.answered = &done
		a.trackedGoalRev = g.Revision
	}
	return a.trackedGoalRev
}

func (a *GoalAuthorizer) answeredQuestion() (goalbook.Question, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.question == nil || a.question.answered == nil {
		return goalbook.Question{}, false
	}
	return *a.question.answered, true
}

func isPlainQuestion(kind goalbook.QuestionKind) bool {
	return kind == goalbook.QuestionText || kind == goalbook.QuestionSingle || kind == goalbook.QuestionMulti
}

func sameGoalContent(a, b goalbook.Goal) bool {
	a.Revision, b.Revision = 0, 0
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	a.PendingQuestion, b.PendingQuestion = nil, nil
	a.QuestionHistory, b.QuestionHistory = nil, nil
	return reflect.DeepEqual(a, b)
}

// ResolveToken 校验凭据摘要并执行全量现场校验，构造严格只读且目标固定的 Binding。
func (a *GoalAuthorizer) ResolveToken(ctx context.Context, token string) (resourceapi.Binding, [32]byte, error) {
	var zero [32]byte
	if strings.TrimSpace(token) == "" {
		return resourceapi.Binding{}, zero, resourceapi.NewProblem("AccessDenied", "缺少受信凭据。").WithStatus(http.StatusUnauthorized, "未认证")
	}
	presented := resourceapi.HashToken(token)
	if subtle.ConstantTimeCompare(presented[:], a.tokenDigest[:]) != 1 {
		return resourceapi.Binding{}, zero, resourceapi.NewProblem("AccessDenied", "凭据不匹配。").WithStatus(http.StatusUnauthorized, "未认证")
	}
	b, _, err := a.verifyLive(ctx)
	if err != nil {
		return resourceapi.Binding{}, zero, err
	}
	return b, a.tokenDigest, nil
}

// Reverify 在工具或资源执行完毕后再次现场校验凭据、目标、绑定文件、套件与包修订，防止请求期间漂移。
func (a *GoalAuthorizer) Reverify(ctx context.Context, digest [32]byte, expected resourceapi.Binding) (resourceapi.Binding, error) {
	if subtle.ConstantTimeCompare(digest[:], a.tokenDigest[:]) != 1 {
		return resourceapi.Binding{}, resourceapi.NewProblem("AccessDenied", "凭据摘要不匹配。").WithStatus(http.StatusUnauthorized, "授权失效")
	}
	fresh, _, err := a.verifyLive(ctx)
	if err != nil {
		return resourceapi.Binding{}, err
	}
	if !sameLockedBinding(expected, fresh) {
		return resourceapi.Binding{}, resourceapi.NewProblem("AccessDenied", "目标绑定作用域在请求期间发生变化，结果已丢弃。")
	}
	return fresh, nil
}

// verifyLive 现场核验撤权、时效、只读绑定文件、目标状态/修订/套件绑定以及资源包启用/授权/修订。
func (a *GoalAuthorizer) verifyLive(ctx context.Context) (resourceapi.Binding, goalbook.Goal, error) {
	a.mu.RLock()
	revoked, now := a.revoked, a.nowFn()
	a.mu.RUnlock()
	if err := checkGrantActive(revoked, a.expiresAt, now, "当前目标授权"); err != nil {
		return resourceapi.Binding{}, goalbook.Goal{}, err
	}
	g, err := a.goalStore.GetGoal(a.snap.GoalID)
	if err != nil {
		return resourceapi.Binding{}, goalbook.Goal{}, mapGoalbookError(err)
	}
	if err := checkGoalMatches(g, 0, a.snap.SpecRevision, a.snap.SuiteID, a.snap.SuiteRevision, a.interactionOnly); err != nil {
		return resourceapi.Binding{}, goalbook.Goal{}, err
	}
	var taskLink goalbook.TaskLink
	taskPinnedRev := uint64(0)
	if a.taskBinding.TaskID != "" {
		var err error
		if taskLink, err = a.taskBinding.verifiedLink(g, a.snap.InvocationID); err != nil {
			return resourceapi.Binding{}, goalbook.Goal{}, err
		}
		taskPinnedRev = trustedTaskPinnedRevision(a.goalStore, g, taskLink)
	}
	trackedRev := a.reconcileQuestion(g)
	if a.continuation != nil {
		trackedRev = a.continuation.OriginalRevision
		if _, ok := g.QuestionAtWait(*a.continuation, now); ok {
			trackedRev = g.Revision
		}
	}
	if a.bindingFile != "" {
		ab, rErr := ReadActiveBinding(a.bindingFile)
		if rErr != nil {
			return resourceapi.Binding{}, goalbook.Goal{}, rErr
		}
		if err := verifyBindingSnapshot(ab, a.fileSnap, a.snap, trackedRev, now); err != nil {
			return resourceapi.Binding{}, goalbook.Goal{}, err
		}
	}
	if g.Revision != trackedRev {
		return resourceapi.Binding{}, goalbook.Goal{}, resourceapi.NewProblem("RevisionConflict", fmt.Sprintf("固定目标修订 %d 与最新修订 %d 不一致，旧引用已失效。", trackedRev, g.Revision))
	}
	caller := a.snap.caller()
	if a.interactionOnly {
		return resourceapi.Binding{
			SubjectID:       a.subjectID,
			Caller:          caller,
			GoalID:          a.snap.GoalID,
			AllowedSources:  []string{interactionOnlySentinelScope},
			AllowedPackages: []string{interactionOnlySentinelScope},
			MaxFetchBytes:   a.maxFetchBytes,
			ExpiresAt:       a.expiresAt,
		}, g, nil
	}
	if a.snap.SuitePin.InstallationID != "" {
		resolved, err := resolvePinnedSuite(ctx, a.resources, a.snap, a.suiteEntitlement)
		if err != nil {
			return resourceapi.Binding{}, goalbook.Goal{}, err
		}
		if resolved.PackageDigest != a.snap.ManifestDigest || !slices.Equal(suiteResolutionRefs(resolved), a.snap.suiteRefs) {
			return resourceapi.Binding{}, goalbook.Goal{}, resourceapi.MapError(resource.ErrDigestMismatch)
		}
		pin := a.snap.SuitePin
		return resourceapi.Binding{
			SubjectID: a.subjectID, Caller: caller, GoalID: a.snap.GoalID, TaskID: a.taskBinding.TaskID, GoalRevision: projectFileGoalRevision(a.taskBinding, g.Revision),
			TaskLinkGoalRevision: taskLink.GoalRevision, GoalSpecRevision: g.SpecRevision, TaskPinnedGoalRevision: taskPinnedRev,
			AllowedSources: []string{interactionOnlySentinelScope}, AllowedPackages: []string{interactionOnlySentinelScope},
			SuitePin: &pin, SuiteRefs: slices.Clone(a.snap.suiteRefs), BusinessBindings: slices.Clone(a.snap.businessBindings),
			MaxFetchBytes: a.maxFetchBytes, ExpiresAt: a.expiresAt,
		}, g, nil
	}
	if a.taskBinding.TaskID != "" || a.continuation != nil {
		stamp, err := a.resources.WorkspaceGrantStamp(ctx, caller, a.snap.packageRef())
		if err != nil || stamp != a.taskGrantStamp {
			return resourceapi.Binding{}, goalbook.Goal{}, resourceapi.NewProblem("AccessDenied", "当前运行的资源授权或生效修订已变化。")
		}
	} else if _, err := verifyPackageLive(ctx, a.resources, caller, a.snap.PackageID, a.snap.PackageRevision, a.snap.ManifestDigest); err != nil {
		return resourceapi.Binding{}, goalbook.Goal{}, err
	}
	pkgKey := builtins.SourceBuiltin + "/" + a.snap.PackageID
	suiteKey := builtins.SourceBuiltin + "/" + builtins.SuiteManifestPackageID(a.snap.PackageID)
	packages := []string{pkgKey}
	revisions := map[string]int{pkgKey: a.snap.PackageRevision}
	if a.taskBinding.TaskID == "" {
		packages = append(packages, suiteKey)
		revisions[suiteKey] = a.snap.PackageRevision
	}
	// 现任委托修订与规格修订独立于 GoalRevision：前者来自已核实的 TaskLink，不随目标记录修订推进。
	// TaskPinnedGoalRevision 另由受信回执还原，不取自现任链接修订，也不改变 GoalRevision 的 project-file 语义。
	return resourceapi.Binding{
		SubjectID:              a.subjectID,
		Caller:                 caller,
		GoalID:                 a.snap.GoalID,
		TaskID:                 a.taskBinding.TaskID,
		GoalRevision:           projectFileGoalRevision(a.taskBinding, g.Revision),
		TaskLinkGoalRevision:   taskLink.GoalRevision,
		GoalSpecRevision:       g.SpecRevision,
		TaskPinnedGoalRevision: taskPinnedRev,
		AllowedSources:         []string{builtins.SourceBuiltin},
		AllowedPackages:        packages,
		PinnedRevisions:        revisions,
		MaxFetchBytes:          a.maxFetchBytes,
		ExpiresAt:              a.expiresAt,
	}, g, nil
}

func projectFileGoalRevision(binding TaskBinding, revision uint64) uint64 {
	if binding.TaskID == "" {
		return 0
	}
	return revision
}

// 编码任务启动写入目标簿的受信标识约定：现任委托 InvocationID 为 coding:<cmd>，固定修订回执命令为 coding-link:<cmd>。
const (
	codingInvocationPrefix  = "coding:"
	codingLinkCommandPrefix = "coding-link:"
)

// trustedTaskPinnedRevision 从目标簿受信回执独立还原编码任务的固定修订。启动编码任务时 backend 以同一
// BoardGoalRevision 作为任务固定值和 LinkTask 的 ExpectedRevision，mutateGoal 的回执记录提交后修订，因此
// 相同目标、相同任务、operation=link_task 的回执满足 Revision>1 时，固定值即 Revision-1。
// 现任 TaskLink.GoalRevision 会随后续运行重新关联而推进，只能证明"不晚于"，不能代替固定值。
// 回执写入后不可变，复用 goalbook 既有共享读锁读回即可；调用标识不是编码委托或回执缺失、不符时返回 0，
// 由本人验证工具拒绝，项目文件网关不使用该值。
func trustedTaskPinnedRevision(st *goalbook.Store, g goalbook.Goal, link goalbook.TaskLink) uint64 {
	cmd, ok := strings.CutPrefix(link.InvocationID, codingInvocationPrefix)
	if !ok || cmd == "" {
		return 0
	}
	rec, err := st.GetReceipt(codingLinkCommandPrefix + cmd)
	if err != nil || rec.Operation != "link_task" || rec.TargetID != g.ID || rec.ResultID != link.TaskID || rec.Revision <= 1 {
		return 0
	}
	return rec.Revision - 1
}

func (s BoundSnapshot) packageRef() resource.Ref {
	return resource.Ref{Source: builtins.SourceBuiltin, PackageID: s.PackageID, Revision: s.PackageRevision, SHA256: s.ManifestDigest}
}

func (b TaskBinding) verify(g goalbook.Goal, invocation string) error {
	_, err := b.verifiedLink(g, invocation)
	return err
}

// verifiedLink 核对现任委托后返回目标簿当前的 TaskLink，供只读绑定暴露独立的链接修订事实。
func (b TaskBinding) verifiedLink(g goalbook.Goal, invocation string) (goalbook.TaskLink, error) {
	link, found := g.ActiveTaskLink()
	if !found || g.Suite == nil || b.TaskID == "" || b.Agent == "" || invocation == "" ||
		link.TaskID != b.TaskID || link.Agent != b.Agent || link.InvocationID != invocation ||
		link.SpecRevision != g.SpecRevision || link.SuiteID != g.Suite.SuiteID || link.SuiteRevision != g.Suite.SuiteRevision {
		return goalbook.TaskLink{}, resourceapi.NewProblem("AccessDenied", "目标当前委托与受管任务的身份或规格不一致。")
	}
	return link, nil
}

func verifyBindingSnapshot(ab, fileSnap ActiveBinding, snap BoundSnapshot, trackedRev uint64, now time.Time) error {
	if err := checkGrantActive(ab.Revoked, ab.ExpiresAt, now, "当前目标绑定文件"); err != nil {
		return err
	}
	if strings.TrimSpace(ab.Workspace) != "" {
		if snap.explicitWorkspaceID {
			if snap.WorkspaceDir != "" && filepath.Clean(ab.Workspace) != snap.WorkspaceDir {
				return resourceapi.NewProblem("AccessDenied", "目标绑定文件已切换到其他工作区，旧引用已失效。")
			}
		} else if wsID, wsErr := WorkspaceID(ab.Workspace); wsErr != nil || wsID != snap.WorkspaceID {
			return resourceapi.NewProblem("AccessDenied", "目标绑定文件已切换到其他工作区，旧引用已失效。")
		}
	}
	if strings.TrimSpace(ab.WorkspaceID) != "" && strings.TrimSpace(ab.WorkspaceID) != snap.WorkspaceID {
		return resourceapi.NewProblem("AccessDenied", "目标绑定文件工作区标识已变更，旧引用已失效。")
	}
	if strings.TrimSpace(ab.GoalID) != snap.GoalID {
		return resourceapi.NewProblem("AccessDenied", "宿主已切换到其他目标，旧目标绑定与引用已失效。")
	}
	for _, chk := range []struct {
		cur, initial, locked string
		code, detail         string
	}{
		{ab.SuiteID, fileSnap.SuiteID, snap.SuiteID, "RevisionConflict", "目标绑定文件套件或套件修订已变更，旧引用已失效。"},
		{ab.SuiteRevision, fileSnap.SuiteRevision, snap.SuiteRevision, "RevisionConflict", "目标绑定文件套件或套件修订已变更，旧引用已失效。"},
		{ab.InvocationID, fileSnap.InvocationID, snap.InvocationID, "AccessDenied", "调用标识已变更，旧调用引用已失效。"},
		{ab.StoreID, fileSnap.StoreID, snap.StoreID, "AccessDenied", "目标绑定文件的业务作用域已变更，旧引用已失效。"},
		{ab.BrandID, fileSnap.BrandID, snap.BrandID, "AccessDenied", "目标绑定文件的业务作用域已变更，旧引用已失效。"},
		{ab.TeamID, fileSnap.TeamID, snap.TeamID, "AccessDenied", "目标绑定文件的业务作用域已变更，旧引用已失效。"},
	} {
		if !matchOptionalBindingField(chk.cur, chk.initial, chk.locked) {
			return resourceapi.NewProblem(chk.code, chk.detail)
		}
	}
	if !reflect.DeepEqual(ab.QuestionWait, fileSnap.QuestionWait) || !sameActiveSuitePin(ab.SuitePin, fileSnap.SuitePin) || !slices.Equal(ab.BusinessBindings, fileSnap.BusinessBindings) {
		return resourceapi.MapError(resource.ErrRevisionConflict)
	}
	if fileSnap.QuestionWait != nil && !reflect.DeepEqual(ab, fileSnap) {
		return resourceapi.MapError(resource.ErrRevisionConflict)
	}
	if err := checkPinnedRev(ab.GoalRevision, fileSnap.GoalRevision, snap.GoalRevision, trackedRev, "目标修订"); err != nil && fileSnap.QuestionWait == nil {
		return err
	}
	if err := checkPinnedRev(ab.SpecRevision, fileSnap.SpecRevision, snap.SpecRevision, snap.SpecRevision, "规格修订"); err != nil {
		return err
	}
	return checkPinnedRev(ab.PackageRevision, fileSnap.PackageRevision, snap.PackageRevision, snap.PackageRevision, "包修订")
}

func checkGrantActive(revoked bool, expiresAt, now time.Time, subject string) error {
	if revoked {
		return resourceapi.NewProblem("AccessDenied", subject+"已被撤销。").WithStatus(http.StatusUnauthorized, "授权已撤销")
	}
	if !expiresAt.IsZero() && !now.Before(expiresAt) {
		return resourceapi.NewProblem("AccessDenied", subject+"已过期。").WithStatus(http.StatusUnauthorized, "授权已过期")
	}
	return nil
}

func checkPinnedRev[T ~int | ~uint64](cur, initial, locked, alt T, label string) error {
	if cur > 0 && cur != locked && cur != alt {
		return resourceapi.NewProblem("RevisionConflict", "目标绑定文件"+label+"已变更，旧引用已失效。")
	}
	if initial > 0 && cur == 0 {
		return resourceapi.NewProblem("RevisionConflict", "目标绑定文件缺失已锁定的"+label+"，旧引用已失效。")
	}
	return nil
}

func checkGoalMatches(g goalbook.Goal, wantGoalRev, wantSpecRev uint64, wantSuiteID, wantSuiteRev string, allowNoSuite bool) error {
	if err := checkGoalRunnable(g); err != nil {
		return err
	}
	if g.Suite == nil {
		if !allowNoSuite {
			return resourceapi.NewProblem("AccessDenied", "当前目标尚未绑定套件，拒绝访问套件 MCP。")
		}
		if wantSuiteID != "" || wantSuiteRev != "" {
			return resourceapi.NewProblem("RevisionConflict", "当前目标尚未绑定套件，与预期套件或套件修订不一致，旧引用已失效。")
		}
	} else {
		if allowNoSuite && wantSuiteID == "" && wantSuiteRev == "" {
			return resourceapi.NewProblem("RevisionConflict", "当前目标套件绑定状态已变更，旧引用已失效。")
		}
		if (wantSuiteID != "" && g.Suite.SuiteID != wantSuiteID) || (wantSuiteRev != "" && g.Suite.SuiteRevision != wantSuiteRev) {
			return resourceapi.NewProblem("RevisionConflict", "当前目标绑定的套件或套件修订与预期不一致，旧引用已失效。")
		}
	}
	if wantGoalRev > 0 && g.Revision != wantGoalRev {
		return resourceapi.NewProblem("RevisionConflict", fmt.Sprintf("固定目标修订 %d 与当前目标修订 %d 不一致。", wantGoalRev, g.Revision))
	}
	if wantSpecRev > 0 && g.SpecRevision != wantSpecRev {
		return resourceapi.NewProblem("RevisionConflict", fmt.Sprintf("目标规格修订 %d 与预期 %d 不一致。", g.SpecRevision, wantSpecRev))
	}
	return nil
}

func matchOptionalBindingField(cur, initialFile, locked string) bool {
	c, initF, l := strings.TrimSpace(cur), strings.TrimSpace(initialFile), strings.TrimSpace(locked)
	if initF != "" {
		return c == initF && c == l
	}
	return c == "" || c == l
}

var blockedGoalStatusReasons = map[goalbook.GoalStatus]string{
	goalbook.GoalPaused:    "当前目标已暂停，拒绝继续访问套件能力。",
	goalbook.GoalCanceled:  "当前目标已取消，旧绑定已失效。",
	goalbook.GoalCompleted: "当前目标已完成，旧绑定已失效。",
}

func checkGoalRunnable(g goalbook.Goal) error {
	if g.Status == goalbook.GoalActive || g.Status == goalbook.GoalDraft {
		return nil
	}
	if msg, ok := blockedGoalStatusReasons[g.Status]; ok {
		return resourceapi.NewProblem("AccessDenied", msg)
	}
	return resourceapi.NewProblem("AccessDenied", "当前目标状态不可运行。")
}

func resolvePinnedSuite(ctx context.Context, svc *resource.Service, snap BoundSnapshot, entitlement resource.SuiteEntitlementCheck) (*resource.SuiteResolution, error) {
	pin := snap.SuitePin
	version := pin.Version
	canonicalID := version.PublisherID + "/" + version.SuiteID
	if pin.InstallationID == "" || snap.SuiteID != canonicalID ||
		snap.SuiteRevision != strconv.Itoa(version.Revision) {
		return nil, resourceapi.MapError(resource.ErrRevisionConflict)
	}
	resolved, err := svc.ResolveSuite(ctx, snap.caller(), resource.SuiteResolveRequest{
		Capability: version.Entry, Pin: &pin, BusinessBindings: snap.businessBindings, CheckEntitlement: entitlement,
	})
	if err != nil {
		return nil, resourceapi.MapError(err)
	}
	return resolved, nil
}

func suiteResolutionRefs(resolved *resource.SuiteResolution) []resource.Ref {
	refs := []resource.Ref{resolved.ManifestRef}
	for _, dependency := range resolved.Dependencies {
		refs = append(refs, dependency.Ref)
	}
	return refs
}

func sameActiveSuitePin(a, b *resource.SuitePin) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func verifyPackageLive(
	ctx context.Context,
	svc *resource.Service,
	caller resource.Caller,
	pkgID string,
	pinnedRev int,
	expectedDigest string,
) (resource.SearchItem, error) {
	items, err := svc.Search(ctx, caller, resource.SearchRequest{
		Source:    builtins.SourceBuiltin,
		PackageID: pkgID,
	})
	if err != nil {
		return resource.SearchItem{}, resourceapi.MapError(err)
	}
	if len(items) == 0 {
		return resource.SearchItem{}, resourceapi.NewProblem("AccessDenied", "当前目标绑定的套件资源包未获授权、已撤权或已停用。")
	}
	item := items[0]
	if item.Ref.Revision != pinnedRev {
		return resource.SearchItem{}, resourceapi.NewProblem("RevisionConflict", fmt.Sprintf("套件资源包生效修订已变为 %d，与固定修订 %d 不一致。", item.Ref.Revision, pinnedRev))
	}
	if expectedDigest != "" && !strings.EqualFold(item.Ref.SHA256, expectedDigest) {
		return resource.SearchItem{}, resourceapi.NewProblem("DigestMismatch", "套件资源包清单摘要已变化，已拒绝继续使用。")
	}
	return item, nil
}

func sameLockedBinding(a, b resourceapi.Binding) bool {
	return a.SubjectID == b.SubjectID &&
		a.Caller == b.Caller &&
		a.GoalID == b.GoalID && a.TaskID == b.TaskID &&
		a.TaskLinkGoalRevision == b.TaskLinkGoalRevision && a.GoalSpecRevision == b.GoalSpecRevision &&
		a.TaskPinnedGoalRevision == b.TaskPinnedGoalRevision &&
		!a.AllowAdmin && !b.AllowAdmin &&
		slices.Equal(a.AllowedSources, b.AllowedSources) &&
		slices.Equal(a.AllowedPackages, b.AllowedPackages) &&
		maps.Equal(a.PinnedRevisions, b.PinnedRevisions) &&
		sameActiveSuitePin(a.SuitePin, b.SuitePin) &&
		slices.Equal(a.SuiteRefs, b.SuiteRefs) &&
		slices.Equal(a.BusinessBindings, b.BusinessBindings)
}

func mergeField(name, explicit, fromFile string) (string, error) {
	a, b := strings.TrimSpace(explicit), strings.TrimSpace(fromFile)
	if a != "" && b != "" && a != b {
		return "", resourceapi.NewProblem("InvalidQuery", fmt.Sprintf("参数 %s 与目标绑定文件不一致。", name))
	}
	if a != "" {
		return a, nil
	}
	return b, nil
}

var goalbookErrMappings = []struct {
	targets []error
	code    string
	detail  string
}{
	{[]error{goalbook.ErrNotFound}, "EvidenceUnavailable", "目标或记录不存在。"},
	{[]error{goalbook.ErrGoalPaused, goalbook.ErrGoalCanceled, goalbook.ErrUntrustedSecret}, "AccessDenied", "当前目标状态不允许该操作或无权发起敏感提问。"},
	{[]error{goalbook.ErrQuestionPending}, "RevisionConflict", "当前目标已有待答问题，请先在看板（F2）回答后再继续。"},
	{[]error{goalbook.ErrConflict, goalbook.ErrStaleQuestion, goalbook.ErrQuestionExpired, goalbook.ErrIdempotencyMismatch}, "RevisionConflict", "目标修订或命令幂等校验冲突。"},
	{[]error{goalbook.ErrInvalidInput}, "InvalidQuery", "问题参数不符合目标簿校验规则。"},
}

func mapGoalbookError(err error) error {
	if err == nil {
		return nil
	}
	for _, m := range goalbookErrMappings {
		if slices.ContainsFunc(m.targets, func(t error) bool { return errors.Is(err, t) }) {
			return resourceapi.NewProblem(m.code, m.detail)
		}
	}
	return resourceapi.NewProblem("DependencyUnavailable", "目标簿读写异常。")
}
