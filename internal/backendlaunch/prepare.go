package backendlaunch

// 默认入口首次确认后的自动准备。
//
// PrepareManaged 只接受受信本机启动目录（进程 cwd）作为工程根；它不是 HTTP 或 MCP 接口，
// 也不接受模型产出的路径。调用方必须先把 PlanPrepareManaged 返回的计划展示给用户，再把
// 用户看到的 WorkspaceID 与计划摘要一并传入；任一不符、为空或上下文已取消时直接返回，
// 不创建任何文件。
//
// 准备只写用户私有数据目录中当前工程专属的受管目录，从不写入用户工程，也不要求用户先运行
// init 或显式连接。登记与拉起分两步：登记在既有文件锁内完成并核对，锁释放后再调用
// ConnectManaged 复用或拉起共享后台，避免锁递归。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"teda/internal/backend"
	"teda/internal/goalcheck"
	"teda/internal/l2config"
	"teda/internal/uiprotocol"
)

// 支持的 L2 档位；只在用户确认后登记所选的一个，不改用其他档位。
const (
	PrepareProfileMcode = l2config.AgentMcode
	PrepareProfileCodex = l2config.AgentCodex
	PrepareProfilePi    = l2config.AgentPi

	// prepareProfileStatus* 描述所选档位在登记配置中的状态。
	PrepareProfileReady        = "ready"
	PrepareProfileModelMissing = "host-model-unreadable"
	PrepareProfileUnverified   = "boxlite-unverified"

	// PrepareIsolation* 描述受管准备请求的隔离档位。
	PrepareIsolationAuto = ""

	PrepareIsolationBoxLite = l2config.IsolationBoxLite
	PrepareIsolationDocker  = l2config.IsolationDocker

	prepareCheckFile   = goalcheck.CheckFile
	preparePlanVersion = 2
	// 网页预检另留取消后回收来宾的时间。
	prepareBoxLiteProbeTimeout = 60 * time.Second
)

var (
	// ErrPrepareNotConfirmed 表示用户确认的工作区或计划摘要与本次检查不一致；没有任何副作用。
	ErrPrepareNotConfirmed = errors.New("本次准备计划与用户确认的内容不一致，未做任何改动")
	// ErrPrepareProfileInvalid 表示所选档位不是受支持的 L2 档位。
	ErrPrepareProfileInvalid = errors.New("所选 L2 档位无效，只支持 mcode、codex 或 pi（不支持 claude）")
	// ErrPrepareIsolationInvalid 表示所选隔离档位不是受支持的隔离类型。
	ErrPrepareIsolationInvalid = errors.New("所选隔离档位无效，只支持自动（留空）、boxlite 或 docker")
	// ErrPrepareIsolationMismatch 表示工程已登记的隔离档位与本次请求的隔离类型不一致；既有配置不会被覆盖或降级。
	ErrPrepareIsolationMismatch = errors.New("当前工程已登记的受管配置使用不同的隔离档位；禁止静默切换或降级，既有配置未被改动")
	// ErrPrepareProfileUnavailable 表示所选档位在宿主上没有可读的模型配置或 BoxLite 能力未就绪；不会改用其他档位，也不会登记。
	ErrPrepareProfileUnavailable = errors.New("所选 L2 档位在本机不可用，未登记也未静默降级或改用其他档位")
	// ErrPrepareProfileMismatch 表示工程已登记的配置不含所选档位；既有配置不会被覆盖。
	ErrPrepareProfileMismatch = errors.New("当前工程已登记的受管配置不包含所选 L2 档位；既有配置未被改动，请显式重新登记")
	// ErrPrepareProfileAmbiguous 表示工程已登记多个同 Agent 档位，无法唯一确定执行模型，不会自动选用第一个。
	ErrPrepareProfileAmbiguous = errors.New("当前工程已登记多个同 Agent 档位，无法唯一确定执行模型，不会自动选用第一个")
	// ErrPrepareAssertion 表示验收断言不合法；只接受普通数据与干净的相对路径。
	ErrPrepareAssertion = errors.New("验收断言不合法")
)

// 验收断言类型。它们只是数据，由固定的内置 node 脚本在验收容器内对 /candidate 的真实内容求值。
// 权威定义在 goalcheck，这里仅保留同名别名以维持既有调用方。
const (
	// AssertFileContains 要求相对文件存在且为普通文件，内容包含 Text。
	AssertFileContains = goalcheck.KindFileContains
	// AssertFileNotContains 要求相对文件存在且为普通文件，内容不包含 Text。
	AssertFileNotContains = goalcheck.KindFileNotContains
	// AssertJSONEquals 要求相对 JSON 文件中 JSONPath 指向的值与 Value 严格相等。
	AssertJSONEquals = goalcheck.KindJSONEquals
	// AssertFileRefs 要求相对 JSON 文件中 JSONPath 指向的字符串数组每一项都是候选内的干净相对路径，且指向普通文件。
	AssertFileRefs = goalcheck.KindFileRefs
	// AssertJSExportEquals 要求候选内相对路径的 JS 模块导出名为 Text 的函数，以 Value.args 调用后
	// 的实际返回值与 Value.expected 做 JSON 深比较。Text 只是单个导出名，不接受表达式或原型名；
	// Value 只允许 args 与 expected 两个键，禁止 json_path。执行只发生在隔离验收容器内的固定子进程中。
	AssertJSExportEquals = goalcheck.KindJSExportEquals
)

// AcceptanceAssertion 是一条经用户确认的声明式验收断言，与 goalcheck.Assertion 完全一致：
// Path 必须是干净的相对路径，不接受绝对路径、.. 或反斜杠；没有命令、可执行脚本或宿主执行的代码。
// js_export_equals 复用 Text 表示单个导出名、Value 表示 {"args":[...],"expected":...}；
// 其余字段必须省略，执行只发生在隔离验收容器内的固定子进程中。
type AcceptanceAssertion = goalcheck.Assertion

// PrepareConfirmation 是用户已经看到的确认依据：当前工作区身份与本次检查计划的稳定摘要。
type PrepareConfirmation struct {
	WorkspaceID string
	PlanDigest  string
}

// PreparePlan 是本次检查得到的结构化计划，可审核；Digest 是其规范化内容的稳定摘要。
// 首次登记时由 l2config.PreviewAgentProfile 绑定受信本机配置的真实 Provider/Model/ModelRef
// 与非秘密凭据指纹，并结合本机 BoxLite 能力预检给出可解释的隔离档位结论；既有登记沿用已绑定的
// 档位、隔离类型与配置修订，绝不静默降级。任何缺失或不受支持均如实标注，不伪造。
type PreparePlan struct {
	Version              int                        `json:"version"`
	Root                 string                     `json:"root"`
	WorkspaceID          string                     `json:"workspace_id"`
	Label                string                     `json:"label"`
	Registered           bool                       `json:"registered"`
	ConfigRevision       string                     `json:"config_revision,omitempty"`
	Profile              string                     `json:"profile"`
	ProfileStatus        string                     `json:"profile_status"`
	Isolation            string                     `json:"isolation,omitempty"`
	RequestedIsolation   string                     `json:"requested_isolation,omitempty"`
	RecommendedIsolation string                     `json:"recommended_isolation,omitempty"`
	IsolationReason      string                     `json:"isolation_reason,omitempty"`
	BoxLiteProbe         *l2config.BoxLitePreflight `json:"boxlite_probe,omitempty"`

	ProfileRef         string                `json:"profile_ref,omitempty"`
	ProfileLabel       string                `json:"profile_label,omitempty"`
	Provider           string                `json:"provider,omitempty"`
	Model              string                `json:"model,omitempty"`
	ModelRef           string                `json:"model_ref,omitempty"`
	CredentialStamp    string                `json:"credential_stamp,omitempty"`
	ProfileDigest      string                `json:"profile_digest,omitempty"`
	Network            bool                  `json:"network,omitempty"`
	NetworkMode        string                `json:"network_mode,omitempty"`
	Destination        string                `json:"destination,omitempty"`
	ProfileErrorKind   string                `json:"profile_error_kind,omitempty"`
	ProfileReason      string                `json:"profile_reason,omitempty"`
	ProfileRemediation string                `json:"profile_remediation,omitempty"`
	Assertions         []AcceptanceAssertion `json:"assertions"`
	ExistingVerifiers  []string              `json:"existing_verifiers,omitempty"`
	// ManagedVerifier 表示工程既有验收器是系统自动生成的固定断言验收器（managed_assertions 且
	// 固定资料身份核验通过）；只有它才允许本目标当次断言在任务验收时替代旧断言。自定义检查绝不替换。
	ManagedVerifier     bool   `json:"managed_verifier,omitempty"`
	Digest              string `json:"digest"`
	boxLiteRegistration *l2config.BoxLiteConfig
}

// PrepareManagedOptions 是自动准备的受信参数。Root 只能来自受信本机启动目录。
type PrepareManagedOptions struct {
	Root      string
	Label     string
	Profile   string
	Isolation string
	BoxLite   *l2config.BoxLiteConfig

	Assertions                                                []AcceptanceAssertion
	Confirm                                                   PrepareConfirmation
	Binary                                                    string
	ReadyTimeout, ProbeTimeout, HandshakeTimeout, LockTimeout time.Duration
}

// PreparedInfo 描述本次准备实际做了什么，供默认前端如实展示。
type PreparedInfo struct {
	Plan          PreparePlan
	RegisteredNow bool
	// Acceptance 取值：declarative（本次登记了声明式断言）、existing（复用既有验收器）、
	// missing（没有任何可机器核验的验收，上层必须显式提示缺项，不得视为通过）。
	Acceptance string
	// ManagedVerifier 表示工程既有验收器是系统自动生成的固定断言验收器；只有它才允许本目标
	// 当次确认的断言在任务验收时替代旧断言执行，自定义检查继续按原登记执行且不扩范围。
	ManagedVerifier bool
	// GoalAssertionCount 是本目标当次确认的断言条数，用于如实区分“工程既有检查”与“当次目标断言”：
	// 单纯完成登记不代表新断言已被执行，必须结合 ManagedVerifier 与任务验收回执判断。
	GoalAssertionCount int
}

const (
	PrepareAcceptanceDeclarative = "declarative"
	PrepareAcceptanceExisting    = "existing"
	PrepareAcceptanceMissing     = "missing"
)

// PlanPrepareManaged 只检查并生成计划，不创建文件、不启动进程。既有登记不合法时返回错误。
func PlanPrepareManaged(opts PrepareManagedOptions) (*PreparePlan, error) {
	return planPrepareManaged(context.Background(), opts, false, true)
}

func planPrepareManaged(ctx context.Context, opts PrepareManagedOptions, firstRegistration, probe bool) (*PreparePlan, error) {
	profile, err := prepareProfile(opts.Profile)
	if err != nil {
		return nil, err
	}
	reqIso, err := prepareIsolation(opts.Isolation)
	if err != nil {
		return nil, err
	}
	if err := ValidateAssertions(opts.Assertions); err != nil {
		return nil, err
	}
	paths, err := LocateManaged(rootOrCwd(opts.Root))
	if err != nil {
		return nil, err
	}
	plan := &PreparePlan{
		Version:            preparePlanVersion,
		Root:               paths.Root,
		WorkspaceID:        paths.WorkspaceID,
		Label:              strings.TrimSpace(opts.Label),
		Profile:            profile,
		ProfileStatus:      PrepareProfileModelMissing,
		RequestedIsolation: reqIso,
		Assertions:         append([]AcceptanceAssertion(nil), opts.Assertions...),
	}
	if plan.Label == "" {
		plan.Label = filepath.Base(paths.Root)
	}
	var configErr error
	if !firstRegistration {
		_, configErr = os.Lstat(paths.ConfigPath)
	}
	if !firstRegistration && configErr == nil {
		plan.Registered = true
		binding, err := loadManagedBinding(paths.Root)
		if err != nil {
			return nil, err
		}
		plan.ConfigRevision = binding.cfg.ConfigRevision()
		plan.ExistingVerifiers = prepareVerifiers(binding.cfg)
		// 既有登记中只有固定资料身份核验通过的系统自动验收器才允许本目标断言替代旧断言。
		plan.ManagedVerifier = binding.cfg.ManagedAssertionVerifier(plan.ExistingVerifiers) != ""
		if err := applyRegisteredPrepareProfile(ctx, plan, binding.cfg, profile, reqIso, probe); err != nil {
			return nil, err
		}
	} else if firstRegistration || errors.Is(configErr, os.ErrNotExist) {
		if reqIso == PrepareIsolationAuto || reqIso == PrepareIsolationBoxLite {
			applyBoxLitePreview(ctx, plan, profile, opts.BoxLite, probe)
		} else {
			applyPreviewPrepareProfile(plan, profile)
		}
		// 首次登记由本包自动创建，固定断言验收器会带 managed_assertions 标记。
		plan.ManagedVerifier = len(plan.Assertions) > 0
	} else {
		return nil, errors.New("无法检查受管配置文件")
	}
	digest, err := prepareDigest(plan)
	if err != nil {
		return nil, err
	}
	plan.Digest = digest
	return plan, nil
}

// PrepareManaged 在用户确认后为当前工程准备受管共享后台：未登记时在锁内登记所选档位、
// 可选的声明式验收断言，然后复用或拉起真实共享后台。既有登记只核对复用，不覆盖、不停止别的实例。
func PrepareManaged(ctx context.Context, opts PrepareManagedOptions) (*ManagedHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.Confirm.WorkspaceID) == "" || strings.TrimSpace(opts.Confirm.PlanDigest) == "" {
		return nil, prepareConfirmationChanged()
	}
	paths, err := LocateManaged(rootOrCwd(opts.Root))
	if err != nil {
		return nil, err
	}
	if opts.Confirm.WorkspaceID != paths.WorkspaceID {
		return nil, prepareConfirmationChanged()
	}
	opts.Root = paths.Root
	key := prepareBatchKey{configPath: paths.ConfigPath, digest: opts.Confirm.PlanDigest}
	if batch := findPrepareBatch(key); batch != nil {
		return batch.join(ctx, paths, opts)
	}

	plan, err := planPrepareManaged(ctx, opts, false, false)
	if err != nil {
		return nil, err
	}
	if opts.Confirm.PlanDigest != plan.Digest {
		if batch := findPrepareBatch(key); batch != nil {
			return batch.join(ctx, paths, opts)
		}
		return nil, prepareConfirmationChanged()
	}
	if plan.ProfileStatus != PrepareProfileReady {
		return nil, formatPrepareUnavailableErr(plan)
	}
	if !plan.Registered {
		batch := newPrepareBatch(plan, opts)
		current, exists := prepareBatches.LoadOrStore(key, batch)
		if exists {
			return current.(*prepareBatch).join(ctx, paths, opts)
		}
		handle, err := runPreparedManaged(ctx, paths, plan, opts)
		batch.complete(key, handle)
		return handle, err
	}
	return runPreparedManaged(ctx, paths, plan, opts)
}

func prepareConfirmationChanged() error {
	return fmt.Errorf("%w：请按当前计划重新确认", ErrPrepareNotConfirmed)
}

func runPreparedManaged(ctx context.Context, paths ManagedPaths, plan *PreparePlan, opts PrepareManagedOptions) (*ManagedHandle, error) {
	info, err := verifyPrepareRegistration(ctx, paths, plan, opts)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	handle, err := ConnectManaged(ctx, managedPrepareConnectOptions(opts))
	return finishPreparedConnection(ctx, handle, info, err)
}

func verifyPrepareRegistration(ctx context.Context, paths ManagedPaths, plan *PreparePlan, opts PrepareManagedOptions) (*PreparedInfo, error) {
	info := &PreparedInfo{Plan: *plan}
	if err := prepareRegister(ctx, paths, plan, opts, info, durationOr(opts.LockTimeout, DefaultManagedLockTimeout)); err != nil {
		return nil, err
	}
	// 如实区分“工程既有检查”与“本目标当次断言”：登记完成不等于当次断言已被执行。
	info.ManagedVerifier = plan.ManagedVerifier
	info.GoalAssertionCount = len(plan.Assertions)
	return info, nil
}

func managedPrepareConnectOptions(opts PrepareManagedOptions) ManagedConnectOptions {
	return ManagedConnectOptions{
		Root: opts.Root, Binary: opts.Binary,
		ReadyTimeout: opts.ReadyTimeout, ProbeTimeout: opts.ProbeTimeout,
		HandshakeTimeout: opts.HandshakeTimeout, LockTimeout: opts.LockTimeout,
	}
}

func finishPreparedConnection(ctx context.Context, handle *ManagedHandle, info *PreparedInfo, err error) (*ManagedHandle, error) {
	if err != nil {
		return nil, err
	}
	if err := verifyPreparedHandle(ctx, handle, info); err != nil {
		_ = handle.Release()
		return nil, err
	}
	handle.Prepared = info
	return handle, nil
}

// prepareRegister 在文件锁内登记并核对模型绑定与配置修订；锁在返回前释放，后续 ConnectManaged 自行加锁。
func prepareRegister(ctx context.Context, paths ManagedPaths, plan *PreparePlan, opts PrepareManagedOptions, info *PreparedInfo, lockTimeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if plan.ProfileStatus != PrepareProfileReady {
		return formatPrepareUnavailableErr(plan)
	}
	if err := EnsureManagedDir(paths); err != nil {
		return err
	}
	lock, err := acquireManagedLock(ctx, paths.LockPath, lockTimeout)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	// 锁内重新检查：既有登记必须严格匹配确认快照，并发完成的首登也必须与本次确认完全一致。
	binding, err := loadManagedBinding(paths.Root)
	switch {
	case err == nil:
		if !plan.Registered {
			if plan.ConfigRevision == "" {
				return fmt.Errorf("%w：已有其他登记完成，请重新预览并确认", ErrPrepareNotConfirmed)
			}
			if err := verifyFirstPrepareSource(plan, opts); err != nil {
				return err
			}
		}
		return verifyExistingBindingInLock(binding, paths, plan, info)
	case !errors.Is(err, ErrNoManagedConfig):
		return err
	}
	if plan.Registered || plan.ConfigRevision != "" {
		return fmt.Errorf("%w：既有受管配置已消失，请重新预览并确认", ErrPrepareNotConfirmed)
	}
	// 登记前在锁内再次读取受信本机配置，阻止确认与落盘之间换模型、换提供方或改非密指纹。
	if err := verifyFirstPrepareSource(plan, opts); err != nil {
		return err
	}
	created, err := prepareInit(ctx, paths, plan, opts)
	if err != nil {
		created.rollback()
		return err
	}
	binding, err = loadManagedBinding(paths.Root)
	if err != nil {
		created.rollback()
		return err
	}
	bound, tp, err := verifyRegisteredProfileMatch(binding.cfg, plan)
	if err != nil {
		created.rollback()
		return err
	}
	info.RegisteredNow = true
	applyVerifiedProfileToPlan(&info.Plan, binding.cfg, bound, tp)
	info.Plan.ExistingVerifiers = prepareVerifiers(binding.cfg)
	plan.ManagedVerifier = binding.cfg.ManagedAssertionVerifier(info.Plan.ExistingVerifiers) != ""
	info.Plan.ManagedVerifier = plan.ManagedVerifier
	info.Acceptance = prepareAcceptance(binding.cfg, paths)
	return nil
}

// The first preview binds the currently selected model or BoxLite registration.
func verifyFirstPrepareSource(plan *PreparePlan, opts PrepareManagedOptions) error {
	if plan.Isolation == PrepareIsolationBoxLite {
		reg := opts.BoxLite
		if reg == nil {
			var err error
			reg, err = l2config.LoadBoxLiteRegistration("")
			if err != nil {
				return prepareConfirmationChanged()
			}
		}
		if registrationFingerprint(reg) != registrationFingerprint(plan.boxLiteRegistration) {
			return prepareConfirmationChanged()
		}
		profile, err := l2config.BoxLiteProfilePreview(reg, plan.Profile)
		if err != nil || !profileMatchesPreparePlan(profile, plan) {
			return prepareConfirmationChanged()
		}
		return nil
	}
	liveProf, err := l2config.PreviewAgentProfile(plan.Profile)
	if err != nil {
		reason, remediation := describePrepareProfileFailure(plan.Profile, l2SourceErrorKind(err))
		return fmt.Errorf("%w：%s；%s", ErrPrepareNotConfirmed, reason, remediation)
	}
	if !profileMatchesPreparePlan(liveProf, plan) {
		return fmt.Errorf("%w：本机 %s 的模型、提供方或凭据源指纹与确认快照不一致，请重新预览并确认", ErrPrepareNotConfirmed, plan.Profile)
	}
	return nil
}

func verifyExistingBindingInLock(binding *managedBinding, paths ManagedPaths, plan *PreparePlan, info *PreparedInfo) error {
	if plan.ConfigRevision != "" && binding.cfg.ConfigRevision() != plan.ConfigRevision {
		return fmt.Errorf("%w：受管配置修订已变化，请重新预览并确认", ErrPrepareNotConfirmed)
	}
	if plan.Registered {
		if !slices.Equal(prepareVerifiers(binding.cfg), plan.ExistingVerifiers) {
			return fmt.Errorf("%w：受管验收器绑定已变化，请重新预览并确认", ErrPrepareNotConfirmed)
		}
	} else if len(plan.Assertions) > 0 {
		// 并发首次登记复用：验证另一位调用者登记的验收范围与本次确认断言完全一致。
		if prepareAcceptance(binding.cfg, paths) != PrepareAcceptanceDeclarative {
			return fmt.Errorf("%w：并发登记的受管验收配置与本次确认不一致，请重新预览并确认", ErrPrepareNotConfirmed)
		}
		wantPaths := AssertionPaths(plan.Assertions)
		matchedScope := false
		for _, v := range binding.cfg.Verifiers {
			if v.ReadRoot == prepareChecksDir(paths) {
				gotPaths := append([]string(nil), v.AllowedPaths...)
				sort.Strings(gotPaths)
				if slices.Equal(gotPaths, wantPaths) {
					// 路径相同不代表内容相同：完整固定检查文件必须与本次断言生成的资料逐字节一致，
					// 文本或 js_export_equals 期望值不同都要求用户核对新状态，绝不偷偷覆盖或沿用。
					if err := verifyConcurrentManagedChecks(v.ReadRoot, plan.Assertions); err != nil {
						return err
					}
					matchedScope = true
					break
				}
			}
		}
		if !matchedScope {
			return fmt.Errorf("%w：并发登记的验收允许路径与本次确认断言不一致，请重新预览并确认", ErrPrepareNotConfirmed)
		}
	}
	bound, tp, err := verifyRegisteredProfileMatch(binding.cfg, plan)
	if err != nil {
		return err
	}
	if plan.ProfileDigest != "" && tp.Runtime.Digest != plan.ProfileDigest {
		return fmt.Errorf("%w：受管档位指纹与确认快照不一致，请重新预览并确认", ErrPrepareNotConfirmed)
	}
	applyVerifiedProfileToPlan(&info.Plan, binding.cfg, bound, tp)
	info.Plan.ExistingVerifiers = prepareVerifiers(binding.cfg)
	// 以锁内实际登记资料为准重新核对自动验收器身份，避免预览与登记之间固定资料被改动后回执失真。
	plan.ManagedVerifier = binding.cfg.ManagedAssertionVerifier(info.Plan.ExistingVerifiers) != ""
	info.Plan.ManagedVerifier = plan.ManagedVerifier
	info.Acceptance = prepareAcceptance(binding.cfg, paths)
	return nil
}

func verifyPreparedHandle(ctx context.Context, handle *ManagedHandle, info *PreparedInfo) error {
	if handle == nil || handle.Config == nil {
		return errors.New("受管服务未返回有效配置")
	}
	if info.Plan.ConfigRevision != "" && handle.Config.ConfigRevision() != info.Plan.ConfigRevision {
		return fmt.Errorf("%w：受管配置修订在连接后台后发生变化，请重新预览并确认", ErrPrepareNotConfirmed)
	}
	bound, tp, err := verifyRegisteredProfileMatch(handle.Config, &info.Plan)
	if err != nil {
		return err
	}
	if info.Plan.ProfileDigest != "" && tp.Runtime.Digest != info.Plan.ProfileDigest {
		return fmt.Errorf("%w：受管档位指纹在连接后台后发生变化，请重新预览并确认", ErrPrepareNotConfirmed)
	}
	if handle.Caps.Workspace != nil {
		if capRev := strings.TrimSpace(handle.Caps.Workspace.ConfigRevision); capRev != "" &&
			info.Plan.ConfigRevision != "" && capRev != info.Plan.ConfigRevision {
			return fmt.Errorf("%w：受管后台运行中的配置修订与当前登记配置不一致，请重新预览并确认", ErrPrepareNotConfirmed)
		}
	}
	applyVerifiedProfileToPlan(&info.Plan, handle.Config, bound, tp)
	if info.Plan.Isolation == PrepareIsolationBoxLite {
		return verifyLiveBoxLiteProfile(ctx, handle, &info.Plan)
	}
	return nil
}

// The backend's startup probe owns runtime readiness. Recheck its live report
// against the current binding before relying on that probe.
func verifyLiveBoxLiteProfile(ctx context.Context, handle *ManagedHandle, plan *PreparePlan) error {
	if handle.Client == nil || handle.InstanceID == "" || plan.ConfigRevision == "" ||
		plan.ProfileDigest == "" {
		return ErrPrepareProfileUnavailable
	}
	var options uiprotocol.TasksOptionsOut
	if err := handle.Client.Call(ctx, uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{}, &options); err != nil {
		return fmt.Errorf("无法核对受管后台的 BoxLite 档位：%w", err)
	}
	if options.InstanceID != handle.InstanceID || options.Workspace == nil ||
		options.Workspace.WorkspaceID != plan.WorkspaceID ||
		options.Workspace.ConfigRevision != plan.ConfigRevision {
		return prepareConfirmationChanged()
	}
	for _, profile := range options.Profiles {
		if profile.Ref != plan.ProfileRef {
			continue
		}
		if profile.Digest == "" || profile.Digest != plan.ProfileDigest ||
			profile.Agent != plan.Profile || profile.Model != plan.Model || profile.ModelRef != plan.ModelRef ||
			profile.Network || profile.NetworkMode != l2config.NetworkNone {
			return prepareConfirmationChanged()
		}
		if !profile.Available || !options.Capabilities.ExecutionAvailable {
			return fmt.Errorf("%w：%s", ErrPrepareProfileUnavailable, profile.UnavailableReason)
		}
		return nil
	}
	return ErrPrepareProfileMismatch
}

// prepareCreated 记录本次调用新建的私有文件，失败时只回收这些文件。
type prepareCreated struct {
	paths  ManagedPaths
	checks bool
	config bool
}

func (c prepareCreated) rollback() {
	if c.config {
		_ = os.Remove(c.paths.ConfigPath)
		_ = os.Remove(c.paths.ConnectionPath)
	}
	if c.config || c.checks {
		_ = os.RemoveAll(prepareChecksDir(c.paths))
	}
}

func prepareChecksDir(paths ManagedPaths) string {
	return l2config.ManagedChecksDir(paths.Dir)
}

// prepareInit 用 l2config.Init 在私有目录登记当前工程、所选档位、隔离类型与固定验收器，不触碰用户工程。
func prepareInit(ctx context.Context, paths ManagedPaths, plan *PreparePlan, opts PrepareManagedOptions) (prepareCreated, error) {
	created := prepareCreated{paths: paths}
	if err := ctx.Err(); err != nil {
		return created, err
	}
	for _, p := range []string{paths.ConfigPath, paths.ConnectionPath} {
		if _, err := os.Lstat(p); err == nil {
			return created, errors.New("受管配置文件在登记过程中出现，未覆盖")
		}
	}
	initOpts := l2config.InitOptions{
		Base: paths.Dir, WorkspaceID: paths.WorkspaceID, WorkspaceLabel: plan.Label,
		Workspaces: []string{paths.Root}, Profiles: []string{plan.Profile},
		Isolation: plan.Isolation, BoxLite: plan.boxLiteRegistration,
	}
	if len(plan.Assertions) > 0 {
		checks := prepareChecksDir(paths)
		if err := writePrepareCheck(checks, plan.Assertions); err != nil {
			return created, err
		}
		created.checks = true
		initOpts.Checks = checks
		initOpts.Allow = AssertionPaths(plan.Assertions)
		// 只有本包的自动首次创建可写入 managed_assertions：表示该验收器由系统生成，
		// 其断言允许被本目标当次确认的断言替代；命令行手工登记绝不设置。
		initOpts.ManagedAssertions = true
	}
	if err := ctx.Err(); err != nil {
		return created, err
	}
	created.config = true
	if _, err := l2config.InitWithContext(ctx, initOpts); err != nil {
		return created, fmt.Errorf("无法登记受管服务配置：%w", err)
	}
	return created, nil
}

func prepareProfile(agent string) (string, error) {
	switch strings.TrimSpace(agent) {
	case PrepareProfileMcode:
		return PrepareProfileMcode, nil
	case PrepareProfileCodex:
		return PrepareProfileCodex, nil
	case PrepareProfilePi:
		return PrepareProfilePi, nil
	}
	return "", fmt.Errorf("%w：%q", ErrPrepareProfileInvalid, agent)
}

func prepareIsolation(isolation string) (string, error) {
	if strings.TrimSpace(isolation) == "" {
		isolation = os.Getenv("TEDA_CODING_ISOLATION")
	}
	switch strings.TrimSpace(isolation) {
	case PrepareIsolationAuto:
		return PrepareIsolationAuto, nil
	case PrepareIsolationBoxLite:
		return PrepareIsolationBoxLite, nil
	case PrepareIsolationDocker:
		return PrepareIsolationDocker, nil
	}
	return "", fmt.Errorf("%w：%q", ErrPrepareIsolationInvalid, isolation)
}

// PreviewPrepareAgent reads the registered model for the requested isolation mode without launching it.
func PreviewPrepareAgent(agent, isolation string) (l2config.ProfileConfig, error) {
	selected, err := prepareIsolation(isolation)
	if err != nil {
		return l2config.ProfileConfig{}, err
	}
	if selected == PrepareIsolationDocker {
		return l2config.PreviewAgentProfile(agent)
	}
	reg, err := l2config.LoadBoxLiteRegistration("")
	if err != nil {
		return l2config.ProfileConfig{}, err
	}
	return l2config.BoxLiteProfilePreview(reg, agent)
}

func applyBoxLitePreview(ctx context.Context, plan *PreparePlan, agent string, reg *l2config.BoxLiteConfig, probe bool) {
	plan.Isolation, plan.RecommendedIsolation = PrepareIsolationBoxLite, PrepareIsolationBoxLite
	plan.NetworkMode = l2config.NetworkNone
	var err error
	if reg == nil {
		reg, err = l2config.LoadBoxLiteRegistration("")
	}
	if err != nil {
		setBoxLitePreviewUnavailable(plan, l2config.BoxLitePreflight{Failure: l2config.BoxLiteRegistrationUnavailable})
		return
	}
	profile, err := l2config.BoxLiteProfilePreview(reg, agent)
	if err != nil {
		setBoxLitePreviewUnavailable(plan, l2config.BoxLitePreflight{Failure: l2config.BoxLiteRouteUnavailable})
		if agent == PrepareProfilePi {
			plan.ProfileReason = "BoxLite 当前支持 mcode 和 codex，Pi 请使用 Docker 或宿主档位。"
			plan.ProfileRemediation = "请选择本机已登记的兼容 Agent 或切换隔离档位，再重新核对方案。"
			plan.IsolationReason = plan.ProfileReason
		}
		return
	}
	plan.ProfileRef, plan.ProfileLabel = profile.Ref, profile.Label
	plan.Provider, plan.Model, plan.ModelRef = profile.Provider, profile.Model, profile.ModelRef
	plan.CredentialStamp = profile.CredentialStamp
	plan.boxLiteRegistration = reg
	plan.Destination = "宿主登记模型 · " + profile.Model
	plan.IsolationReason = "已找到所选 Agent 的 BoxLite 执行登记"
	if probe {
		ctx, cancel := context.WithTimeout(ctx, prepareBoxLiteProbeTimeout)
		defer cancel()
		stage, err := os.MkdirTemp("", "teda-boxlite-preflight-")
		if err != nil {
			setBoxLitePreviewUnavailable(plan, l2config.BoxLitePreflight{Failure: l2config.BoxLiteOfflineFailed})
			return
		}
		defer os.RemoveAll(stage)
		report, err := l2config.PreflightBoxLite(ctx, reg, stage, profile)
		plan.BoxLiteProbe = &report
		if err != nil {
			setBoxLitePreviewUnavailable(plan, report)
			return
		}
		plan.IsolationReason = "BoxLite 离线隔离和 acpx 合成首轮已核实，真实模型调用待运行"
	}
	plan.ProfileStatus = PrepareProfileReady
}

func setBoxLitePreviewUnavailable(plan *PreparePlan, report l2config.BoxLitePreflight) {
	plan.ProfileStatus = PrepareProfileUnverified
	plan.ProfileErrorKind = string(report.Failure)
	plan.ProfileReason = report.FailureReason()
	plan.ProfileRemediation = "请重新核对方案。"
	switch report.Failure {
	case l2config.BoxLiteRegistrationUnavailable:
		plan.ProfileRemediation = "请管理员核对本机 BoxLite 运行登记，再重新核对方案。"
	case l2config.BoxLiteRouteUnavailable:
		plan.ProfileRemediation = "请管理员核对所选 Agent 的宿主模型路由，再重新核对方案。"
	case l2config.BoxLiteCredentialUnavailable:
		plan.ProfileRemediation = "请管理员核对宿主模型凭据，再重新核对方案。"
	}
	plan.IsolationReason = plan.ProfileReason
}

func applyPreviewPrepareProfile(plan *PreparePlan, agent string) {
	plan.Isolation = PrepareIsolationDocker
	plan.IsolationReason = "已明确选择独立 Docker 档位"

	prof, err := l2config.PreviewAgentProfile(agent)
	if err != nil {
		kind := l2SourceErrorKind(err)
		reason, remediation := describePrepareProfileFailure(agent, kind)
		setPlanProfileUnavailable(plan, kind, reason, remediation)
		return
	}
	if !isUsablePreviewProfile(prof, agent) {
		reason, remediation := describePrepareProfileFailure(agent, "model_not_configured")
		setPlanProfileUnavailable(plan, "model_not_configured", reason, remediation)
		return
	}
	plan.ProfileStatus = PrepareProfileReady
	plan.ProfileRef = strings.TrimSpace(prof.Ref)
	plan.ProfileLabel = strings.TrimSpace(prof.Label)
	plan.Provider = strings.TrimSpace(prof.Provider)
	plan.Model = strings.TrimSpace(prof.Model)
	plan.ModelRef = strings.TrimSpace(prof.ModelRef)
	plan.CredentialStamp = strings.TrimSpace(prof.CredentialStamp)
	plan.Network = true
	plan.NetworkMode = l2config.NetworkBridge
	plan.Destination = plan.Provider

	plan.ProfileErrorKind = ""
	plan.ProfileReason = ""
	plan.ProfileRemediation = ""
}

// applyRegisteredPrepareProfile 仅用于既有登记：严格沿用 config.yaml 中已绑定的同 Agent 与隔离类型档位，
// 不隐式切换到其它档位、默认模型或隔离后端，同时核对宿主凭据源、登记指纹及 BoxLite 真实预检仍有效。
func applyRegisteredPrepareProfile(ctx context.Context, plan *PreparePlan, cfg *l2config.Config, agent, reqIso string, probe bool) error {
	if cfg == nil {
		return errors.New("受管配置为空")
	}
	allAgentCfg := matchingProfileConfigs(cfg, agent, "")
	if len(allAgentCfg) == 0 {
		return fmt.Errorf("%w：%s", ErrPrepareProfileMismatch, agent)
	}
	matchedCfg := matchingProfileConfigs(cfg, agent, reqIso)
	if len(matchedCfg) == 0 {
		return fmt.Errorf("%w：请求 %s（%s），已登记档位未绑定该隔离类型", ErrPrepareIsolationMismatch, agent, reqIso)
	}
	taskProfiles, reports, err := resolveRegisteredTaskProfiles(ctx, cfg, matchedCfg, probe)
	if err != nil {
		return fmt.Errorf("无法核对已登记档位的本机配置：%w", err)
	}
	byRef := make(map[string]backend.TaskProfile, len(taskProfiles))
	for _, tp := range taskProfiles {
		byRef[tp.Ref] = tp
	}

	var availCfg []l2config.ProfileConfig
	var availTP []backend.TaskProfile
	for _, p := range matchedCfg {
		tp, ok := byRef[p.Ref]
		if !ok {
			continue
		}
		if tp.Available && isUsableRegisteredProfile(p) {
			availCfg = append(availCfg, p)
			availTP = append(availTP, tp)
		}
	}
	if len(availCfg) > 1 {
		return fmt.Errorf("%w：%s（共 %d 个可用档位）", ErrPrepareProfileAmbiguous, agent, len(availCfg))
	}
	if len(availCfg) == 1 {
		applyVerifiedProfileToPlan(plan, cfg, availCfg[0], availTP[0])
		return nil
	}

	// 没有可用绑定档位：如实列明原因与修复建议，绝不伪造已配置或静默降级。
	first := matchedCfg[0]
	plan.Isolation = cfg.ProfileIsolation(first)
	if plan.Isolation == PrepareIsolationBoxLite {
		report, ok := reports[first.Ref]
		if !ok || report.Failure == "" {
			report.Failure, _ = l2config.CheckBoxLiteModelBinding(cfg.BoxLite, first)
			if report.Failure == "" {
				report.Failure = l2config.BoxLiteRouteUnavailable
			}
		}
		if report.RouteConfigured || report.Failure == l2config.BoxLiteCredentialUnavailable {
			applyVerifiedProfileToPlan(plan, cfg, first, byRef[first.Ref])
		}
		setBoxLitePreviewUnavailable(plan, report)
		return nil
	}
	if isPrepareModelUnreadable(first.Model, first.ModelRef) || strings.TrimSpace(first.Model) == "" || strings.TrimSpace(first.ModelRef) == "" {
		if _, previewErr := l2config.PreviewAgentProfile(agent); previewErr != nil {
			kind := l2SourceErrorKind(previewErr)
			reason, remediation := describePrepareProfileFailure(agent, kind)
			setPlanProfileUnavailable(plan, kind, reason, remediation)
		} else {
			setPlanProfileUnavailable(
				plan,
				"model_not_configured",
				fmt.Sprintf("当前工程已登记的 %s 档位缺少模型绑定（登记时本机未配置可用模型）", agent),
				fmt.Sprintf("请更新当前工程受管配置中的 %s 档位以绑定本机可用模型，完成后直接重新预览并确认", agent),
			)
		}
		return nil
	}
	tp := byRef[first.Ref]
	kind := classifyBrokerUnavailableKind(tp.UnavailableReason)
	reason, remediation := describePrepareProfileFailure(agent, kind)
	setPlanProfileUnavailable(plan, kind, reason, remediation)
	return nil
}

func resolveRegisteredTaskProfiles(ctx context.Context, cfg *l2config.Config, matched []l2config.ProfileConfig, probe bool) ([]backend.TaskProfile, map[string]l2config.BoxLitePreflight, error) {
	if probe && slices.ContainsFunc(matched, func(p l2config.ProfileConfig) bool {
		return cfg.ProfileIsolation(p) == l2config.IsolationBoxLite
	}) {
		ctx, cancel := context.WithTimeout(ctx, prepareBoxLiteProbeTimeout)
		defer cancel()
		built, err := l2config.BuildWithOptions(ctx, cfg, l2config.BuildOptions{})
		if err != nil {
			return nil, nil, err
		}
		defer built.Close()
		return built.Profiles, built.BoxLitePreflight, nil
	}
	profiles, err := readRegisteredTaskProfiles(cfg)
	return profiles, nil, err
}

func readRegisteredTaskProfiles(cfg *l2config.Config) ([]backend.TaskProfile, error) {
	broker := l2config.NewBroker()
	defer broker.Close()
	return broker.Profiles(cfg)
}

func verifyRegisteredProfileMatch(cfg *l2config.Config, plan *PreparePlan) (l2config.ProfileConfig, backend.TaskProfile, error) {
	if cfg == nil {
		return l2config.ProfileConfig{}, backend.TaskProfile{}, errors.New("受管配置为空")
	}
	matchedCfg := matchingProfileConfigs(cfg, plan.Profile, plan.RequestedIsolation)
	if len(matchedCfg) == 0 {
		if plan.RequestedIsolation != "" && len(matchingProfileConfigs(cfg, plan.Profile, "")) > 0 {
			return l2config.ProfileConfig{}, backend.TaskProfile{}, fmt.Errorf("%w：%s（%s）", ErrPrepareIsolationMismatch, plan.Profile, plan.RequestedIsolation)
		}
		return l2config.ProfileConfig{}, backend.TaskProfile{}, fmt.Errorf("%w：%s", ErrPrepareProfileMismatch, plan.Profile)
	}
	var bound l2config.ProfileConfig
	found := false
	for _, p := range matchedCfg {
		if p.Ref == plan.ProfileRef {
			bound = p
			found = true
			break
		}
	}
	if !found {
		return l2config.ProfileConfig{}, backend.TaskProfile{}, fmt.Errorf("%w：受管配置中的 %s 档位引用与确认快照不一致，请重新预览并确认", ErrPrepareNotConfirmed, plan.Profile)
	}
	if plan.Isolation != "" && cfg.ProfileIsolation(bound) != plan.Isolation {
		return l2config.ProfileConfig{}, backend.TaskProfile{}, fmt.Errorf("%w：受管配置中的 %s 隔离档位与确认快照不一致，请重新预览并确认", ErrPrepareNotConfirmed, plan.Profile)
	}
	if !profileMatchesPreparePlan(bound, plan) {
		return l2config.ProfileConfig{}, backend.TaskProfile{}, fmt.Errorf("%w：受管配置中的 %s 模型、提供方或凭据源指纹与确认快照不一致，请重新预览并确认", ErrPrepareNotConfirmed, plan.Profile)
	}
	taskProfiles, err := readRegisteredTaskProfiles(cfg)
	if err != nil {
		return l2config.ProfileConfig{}, backend.TaskProfile{}, fmt.Errorf("无法核对已登记档位：%w", err)
	}
	for _, tp := range taskProfiles {
		if tp.Ref != bound.Ref {
			continue
		}
		if !tp.Available {
			if cfg.ProfileIsolation(bound) == PrepareIsolationBoxLite {
				return l2config.ProfileConfig{}, backend.TaskProfile{}, fmt.Errorf("%w：%s", ErrPrepareProfileUnavailable, tp.UnavailableReason)
			}
			kind := classifyBrokerUnavailableKind(tp.UnavailableReason)
			reason, remediation := describePrepareProfileFailure(plan.Profile, kind)
			return l2config.ProfileConfig{}, backend.TaskProfile{}, fmt.Errorf("%w：%s；%s", ErrPrepareProfileUnavailable, reason, remediation)
		}
		return bound, tp, nil
	}
	return l2config.ProfileConfig{}, backend.TaskProfile{}, fmt.Errorf("%w：%s", ErrPrepareProfileMismatch, plan.Profile)
}

func matchingProfileConfigs(cfg *l2config.Config, agent, isolation string) []l2config.ProfileConfig {
	var out []l2config.ProfileConfig
	for _, p := range cfg.Profiles {
		if p.Agent != agent {
			continue
		}
		if isolation != "" && cfg.ProfileIsolation(p) != isolation {
			continue
		}
		out = append(out, p)
	}
	return out
}

func isUsablePreviewProfile(p l2config.ProfileConfig, agent string) bool {
	if p.Agent != agent || strings.TrimSpace(p.Ref) == "" {
		return false
	}
	if strings.TrimSpace(p.Model) == "" || strings.TrimSpace(p.ModelRef) == "" || isPrepareModelUnreadable(p.Model, p.ModelRef) {
		return false
	}
	if strings.TrimSpace(p.CredentialStamp) == "" {
		return false
	}
	if agent == PrepareProfileMcode && strings.TrimSpace(p.Provider) == "" {
		return false
	}
	return true
}

func isUsableRegisteredProfile(p l2config.ProfileConfig) bool {
	if strings.TrimSpace(p.Ref) == "" || strings.TrimSpace(p.Agent) == "" {
		return false
	}
	if strings.TrimSpace(p.Model) == "" || strings.TrimSpace(p.ModelRef) == "" || isPrepareModelUnreadable(p.Model, p.ModelRef) {
		return false
	}
	if p.Agent == PrepareProfileMcode && strings.TrimSpace(p.Provider) == "" {
		return false
	}
	return true
}

func profileMatchesPreparePlan(p l2config.ProfileConfig, plan *PreparePlan) bool {
	if plan == nil {
		return false
	}
	if p.Agent != plan.Profile ||
		strings.TrimSpace(p.Ref) != strings.TrimSpace(plan.ProfileRef) ||
		strings.TrimSpace(p.Provider) != strings.TrimSpace(plan.Provider) ||
		strings.TrimSpace(p.Model) != strings.TrimSpace(plan.Model) ||
		strings.TrimSpace(p.ModelRef) != strings.TrimSpace(plan.ModelRef) ||
		strings.TrimSpace(p.CredentialStamp) != strings.TrimSpace(plan.CredentialStamp) {
		return false
	}
	if strings.TrimSpace(p.Model) == "" || strings.TrimSpace(p.ModelRef) == "" || isPrepareModelUnreadable(p.Model, p.ModelRef) {
		return false
	}
	if !plan.Registered && strings.TrimSpace(p.CredentialStamp) == "" {
		return false
	}
	return true
}

func applyVerifiedProfileToPlan(plan *PreparePlan, cfg *l2config.Config, bound l2config.ProfileConfig, tp backend.TaskProfile) {
	if cfg != nil {
		plan.ConfigRevision = cfg.ConfigRevision()
		plan.Isolation = cfg.ProfileIsolation(bound)
		if plan.IsolationReason == "" {
			if plan.Isolation == PrepareIsolationBoxLite {
				plan.IsolationReason = "已沿用工程已登记的 BoxLite 和 acpx 档位"
			} else {
				plan.IsolationReason = "已沿用当前工程已登记的独立 Docker 档位"
			}
		}
	}
	plan.ProfileStatus = PrepareProfileReady
	plan.ProfileRef = strings.TrimSpace(bound.Ref)
	plan.ProfileLabel = strings.TrimSpace(bound.Label)
	plan.Provider = strings.TrimSpace(bound.Provider)
	plan.Model = strings.TrimSpace(bound.Model)
	plan.ModelRef = strings.TrimSpace(bound.ModelRef)
	plan.CredentialStamp = strings.TrimSpace(bound.CredentialStamp)
	plan.ProfileDigest = strings.TrimSpace(tp.Runtime.Digest)
	plan.Network = tp.Runtime.Network
	plan.NetworkMode = strings.TrimSpace(tp.NetworkMode)
	plan.Destination = strings.TrimSpace(tp.Destination)
	plan.ProfileErrorKind = ""
	plan.ProfileReason = ""
	plan.ProfileRemediation = ""
}

func setPlanProfileUnavailable(plan *PreparePlan, kind, reason, remediation string) {
	plan.ProfileStatus = PrepareProfileModelMissing
	plan.ProfileRef = ""
	plan.ProfileLabel = ""
	plan.Provider = ""
	plan.Model = ""
	plan.ModelRef = ""
	plan.CredentialStamp = ""
	plan.ProfileDigest = ""
	plan.Network = false
	plan.NetworkMode = ""
	plan.Destination = ""
	plan.ProfileErrorKind = kind
	plan.ProfileReason = reason
	plan.ProfileRemediation = remediation
}

func formatPrepareUnavailableErr(plan *PreparePlan) error {
	if plan == nil {
		return ErrPrepareProfileUnavailable
	}
	switch {
	case plan.ProfileReason != "" && plan.ProfileRemediation != "":
		return fmt.Errorf("%w：%s；%s", ErrPrepareProfileUnavailable, plan.ProfileReason, plan.ProfileRemediation)
	case plan.ProfileReason != "":
		return fmt.Errorf("%w：%s", ErrPrepareProfileUnavailable, plan.ProfileReason)
	default:
		return fmt.Errorf("%w：%s", ErrPrepareProfileUnavailable, plan.Profile)
	}
}

func l2SourceErrorKind(err error) string {
	var se *l2config.SourceError
	if errors.As(err, &se) && strings.TrimSpace(se.Kind) != "" {
		return strings.TrimSpace(se.Kind)
	}
	return "credential_source_unreadable"
}

func classifyBrokerUnavailableKind(reason string) string {
	const prefix = "凭据源不可用（"
	if idx := strings.Index(reason, prefix); idx >= 0 {
		rest := reason[idx+len(prefix):]
		if end := strings.Index(rest, "）"); end > 0 {
			return strings.TrimSpace(rest[:end])
		}
	}
	if strings.Contains(reason, "与登记时不一致") {
		return "credential_source_changed"
	}
	return "model_not_configured"
}

func prepareHostConfigFile(agent string) string {
	switch agent {
	case PrepareProfileMcode:
		return "~/.minimax/config.yaml"
	case PrepareProfileCodex:
		return "~/.codex/config.toml"
	case PrepareProfilePi:
		return "~/.pi/agent/settings.json"
	default:
		return "本机 Agent 配置文件"
	}
}

// describePrepareProfileFailure 只依据错误类别生成具体原因和修复建议，绝不输出凭据原文，也不要求用户手动运行额外命令。
func describePrepareProfileFailure(agent, kind string) (string, string) {
	cfgFile := prepareHostConfigFile(agent)
	switch kind {
	case "credential_source_missing":
		switch agent {
		case PrepareProfileMcode:
			return "本机未找到 mcode 配置文件（~/.minimax/config.yaml），当前无法确定可用的供应商与默认模型",
				"请先在本机创建 ~/.minimax/config.yaml，配置已启用的 custom_provider（含 baseURL 与 models）及 defaultModel，完成后直接重新预览并确认"
		case PrepareProfileCodex:
			return "本机未找到 codex 配置文件（~/.codex/config.toml），当前无法确定可用的默认模型",
				"请先在本机 ~/.codex/config.toml 中配置 model 与受支持的认证设置，完成后直接重新预览并确认"
		case PrepareProfilePi:
			return "本机未找到 pi 配置文件（~/.pi/agent/settings.json），当前无法确定可用的默认模型",
				"请先在本机完成 pi 初始化配置（~/.pi/agent/settings.json 与 auth.json），完成后直接重新预览并确认"
		}
	case "credential_source_unreadable":
		return fmt.Sprintf("无法读取本机 %s 配置文件（%s），可能是权限受限、符号链接或文件过大", agent, cfgFile),
			fmt.Sprintf("请确认 %s 为当前用户可读的普通文件且体积正常，修复后直接重新预览并确认", cfgFile)
	case "credential_source_malformed":
		return fmt.Sprintf("本机 %s 配置文件（%s）格式损坏或无法解析", agent, cfgFile),
			fmt.Sprintf("请修正 %s 的语法格式，完成后直接重新预览并确认", cfgFile)
	case "model_not_configured":
		switch agent {
		case PrepareProfileMcode:
			return "本机 ~/.minimax/config.yaml 未配置可用的 defaultModel，或所指向的 custom_provider 缺少 baseURL、未声明该模型或不在白名单内",
				"请在 ~/.minimax/config.yaml 中补齐 defaultModel 以及对应 custom_provider 的 baseURL、models 与白名单声明，完成后直接重新预览并确认"
		case PrepareProfileCodex:
			return "本机 ~/.codex/config.toml 未配置有效的 model 字段",
				"请在 ~/.codex/config.toml 中设置有效的 model，完成后直接重新预览并确认"
		case PrepareProfilePi:
			return "本机 ~/.pi/agent/settings.json 未配置有效的模型或认证信息",
				"请在 ~/.pi/agent/settings.json 与 auth.json 中完成配置，完成后直接重新预览并确认"
		}
	case "default_model_unsupported":
		return "本机 ~/.minimax/config.yaml 的 defaultModel 格式不受支持（仅支持 custom_provider:<provider>/<model> 或对应的 ACP 模型引用）",
			"请将 ~/.minimax/config.yaml 中的 defaultModel 调整为 custom_provider:<provider>/<model> 格式并指向已配置的 custom_provider，完成后直接重新预览并确认"
	case "provider_not_configured":
		return "本机 ~/.minimax/config.yaml 的 defaultModel 指向的 custom_provider 尚未配置",
			"请在 ~/.minimax/config.yaml 的 custom_provider 中补齐该供应商的 baseURL 与 models 定义，完成后直接重新预览并确认"
	case "provider_disabled":
		return "本机 ~/.minimax/config.yaml 中 defaultModel 指向的 custom_provider 已被禁用（enabled: false）",
			"请启用该 custom_provider（移除 enabled: false 或设为 true）或将 defaultModel 改为已启用的供应商模型，完成后直接重新预览并确认"
	case "model_variant_unsupported":
		return "本机 ~/.minimax/config.yaml 中 defaultModel 指定的模型变体未被该模型的 reasoning 或 variants 声明支持",
			"请在该模型定义中开启对应的 reasoning 或 variants 声明，或移除 defaultModel 中不支持的变体，完成后直接重新预览并确认"
	case "provider_env_auth_unsupported":
		return "本机 ~/.codex/config.toml 中所选 model_provider 依赖宿主环境变量鉴权，无法安全注入到隔离执行容器",
			"请在 ~/.codex/config.toml 中改用受支持的本机认证配置，完成后直接重新预览并确认"
	case "credential_source_changed":
		return fmt.Sprintf("本机 %s 的供应商、端点或模型配置与当前工程登记时的指纹不一致，原绑定档位已停用", agent),
			fmt.Sprintf("请将 %s 恢复为登记时的供应商与模型配置，或更新工程的受管配置后直接重新预览并确认", cfgFile)
	}
	return fmt.Sprintf("本机 %s 档位的模型配置不可用（%s）", agent, kind),
		fmt.Sprintf("请先检查并完善 %s 中的模型与供应商配置，完成后直接重新预览并确认", cfgFile)
}

// 与 l2config 写入的宿主模型不可读占位一致；只用于如实报告，不做任何替换。
func isPrepareModelUnreadable(model, modelRef string) bool {
	const hostModelUnreadable = "host-model-unreadable"
	return model == hostModelUnreadable || modelRef == hostModelUnreadable
}

func prepareVerifiers(cfg *l2config.Config) []string {
	if cfg == nil || len(cfg.Workspaces) != 1 {
		return nil
	}
	refs := cfg.BoundVerifiers(cfg.Workspaces[0].Ref)
	return append([]string(nil), refs...)
}

// prepareAcceptance 区分系统自动登记的声明式断言验收器（测试树固定在私有目录 checks/project，
// 且固定资料身份核验通过）与外部显式登记的构建/测试验证器；两者都不是时如实报告缺项，由上层提示，
// 不视为通过。仅凭配置里的 managed_assertions 标记或路径相同不算自动资料。
func prepareAcceptance(cfg *l2config.Config, paths ManagedPaths) string {
	refs := prepareVerifiers(cfg)
	if len(refs) == 0 {
		return PrepareAcceptanceMissing
	}
	if cfg.ManagedAssertionVerifier(refs) != "" {
		return PrepareAcceptanceDeclarative
	}
	return PrepareAcceptanceExisting
}

// ValidateAssertions 只接受普通数据：固定类型、干净相对路径、有界的文本与 JSON 值。
// 权威实现在 goalcheck；这里只把错误换成本包既有哨兵，保持 errors.Is 与中文文案不变。
func ValidateAssertions(assertions []AcceptanceAssertion) error {
	return adaptAssertionError(goalcheck.ValidateAssertions(assertions))
}

// PrepareRelPath 校验候选内相对路径：非空、无绝对路径、无 .. 段、无反斜杠与控制字符。
func PrepareRelPath(p string) error {
	return adaptAssertionError(goalcheck.ValidateRelPath(p))
}

// AssertionPaths 返回断言涉及的候选相对路径（去重排序），作为固定验收器的 allowed_paths。
func AssertionPaths(assertions []AcceptanceAssertion) []string {
	return goalcheck.AssertionPaths(assertions)
}

// prepareDigest 对计划中影响确认的字段做规范化摘要：覆盖工程身份、登记状态、配置修订、
// 所选档位、真实 Provider/Model/ModelRef 与非密指纹、既有验收器及声明式断言；展示用的 Label 不参与。
func prepareDigest(plan *PreparePlan) (string, error) {
	assertions, err := goalcheck.CanonicalAssertions(plan.Assertions)
	if err != nil {
		return "", adaptAssertionError(err)
	}
	raw, err := json.Marshal(struct {
		Version            int                   `json:"version"`
		Root               string                `json:"root"`
		WorkspaceID        string                `json:"workspace_id"`
		Registered         bool                  `json:"registered"`
		ConfigRevision     string                `json:"config_revision,omitempty"`
		Profile            string                `json:"profile"`
		ProfileStatus      string                `json:"profile_status"`
		Isolation          string                `json:"isolation,omitempty"`
		RequestedIsolation string                `json:"requested_isolation,omitempty"`
		ProfileRef         string                `json:"profile_ref,omitempty"`
		Provider           string                `json:"provider,omitempty"`
		Model              string                `json:"model,omitempty"`
		ModelRef           string                `json:"model_ref,omitempty"`
		CredentialStamp    string                `json:"credential_stamp,omitempty"`
		ProfileDigest      string                `json:"profile_digest,omitempty"`
		Network            bool                  `json:"network,omitempty"`
		NetworkMode        string                `json:"network_mode,omitempty"`
		ProfileErrorKind   string                `json:"profile_error_kind,omitempty"`
		ExistingVerifiers  []string              `json:"existing_verifiers,omitempty"`
		Assertions         []AcceptanceAssertion `json:"assertions"`
	}{
		plan.Version, plan.Root, plan.WorkspaceID, plan.Registered, plan.ConfigRevision,
		plan.Profile, plan.ProfileStatus, plan.Isolation, plan.RequestedIsolation,
		plan.ProfileRef, plan.Provider, plan.Model, plan.ModelRef, plan.CredentialStamp,
		plan.ProfileDigest, plan.Network, plan.NetworkMode, plan.ProfileErrorKind,
		plan.ExistingVerifiers, assertions,
	})
	if err != nil {
		return "", ErrPrepareAssertion
	}
	sum := sha256.Sum256(raw)
	return "pp-" + hex.EncodeToString(sum[:16]), nil
}
