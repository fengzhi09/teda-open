package backendlaunch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/backend"
	"teda/internal/l2config"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	managedWebHandoffProbeTimeout     = 400 * time.Millisecond
	managedWebHandoffHandshakeTimeout = 4 * time.Second
	managedWebHandoffSessionTimeout   = 5 * time.Second
	managedWebHandoffLogoutTimeout    = 2 * time.Second
	managedWebHandoffMaxBodyBytes     = uiclient.MaxResponseBytes
)

// ManagedWebHandoff 是本机受信宿主（共享临时后台模式）向 backend.HandlerOptions 注入的
// 同工程受管交接与只读准备预检实现。
//
// 安全不变量：
//   - 工程根与 workspace_id 在构造时一次性规范化并固定，绝不接受任何 HTTP 参数修改；
//   - 每次发现与交接均复用 DiscoverManaged / loadManagedBinding / verifyManagedCaps，
//     显式核验同用户私有目录与权限、同规范工程、同受管配置修订与运行中实例身份；
//   - 交接通过目标受管实例自身的 POST /internal/web/session 建立受控短时网页会话，
//     后续仅向该固定目标的 POST /web/api 派发白名单 RPC（确保目标端以 "web" 通道与完整守卫执行），
//     绝非通用代理，绝不暴露原生凭据、会话 Cookie、本机路径或任意命令。
type ManagedWebHandoff struct {
	root        string
	workspaceID string

	mu       sync.Mutex
	sessions map[*managedWebSession]struct{}

	// 测试可替换的只读/准备实现；默认指向真实实现，绝不改变生产语义。
	discover       func(context.Context) (*ManagedHandle, string, error)
	planPrepare    func(PrepareManagedOptions) (*PreparePlan, error)
	prepareManaged func(context.Context, PrepareManagedOptions) (*ManagedHandle, error)
	previewProfile func(string) (l2config.ProfileConfig, error)
}

// NewManagedWebHandoff 为指定受信工程根构造同工程受管交接器。
func NewManagedWebHandoff(root string) (*ManagedWebHandoff, error) {
	real, err := canonicalRoot(root)
	if err != nil {
		return nil, fmt.Errorf("初始化受管网页交接器失败：%w", err)
	}
	wsID, err := WorkspaceID(real)
	if err != nil {
		return nil, fmt.Errorf("计算受管网页交接工作区标识失败：%w", err)
	}
	return &ManagedWebHandoff{
		root:        real,
		workspaceID: wsID,
		sessions:    map[*managedWebSession]struct{}{},
	}, nil
}

// Close 退出时尽力注销并清理所有通过本交接器建立的下游受管网页会话。
func (h *ManagedWebHandoff) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	list := make([]*managedWebSession, 0, len(h.sessions))
	for s := range h.sessions {
		list = append(list, s)
		delete(h.sessions, s)
	}
	h.mu.Unlock()
	for _, s := range list {
		ctx, cancel := context.WithTimeout(context.Background(), managedWebHandoffLogoutTimeout)
		_ = s.logoutNoUnregister(ctx)
		cancel()
	}
}

func (h *ManagedWebHandoff) trackSession(s *managedWebSession) {
	h.mu.Lock()
	if h.sessions != nil {
		h.sessions[s] = struct{}{}
	}
	h.mu.Unlock()
}

func (h *ManagedWebHandoff) untrackSession(s *managedWebSession) {
	h.mu.Lock()
	delete(h.sessions, s)
	h.mu.Unlock()
}

// Probe 只读发现同工程受管执行服务状态（零副作用，不写配置，不拉起任何进程）。
func (h *ManagedWebHandoff) Probe(ctx context.Context, localWorkspaceID string) backend.WebManagedStatus {
	if h == nil {
		return backend.WebManagedStatus{State: backend.WebManagedStateNone}
	}
	if strings.TrimSpace(localWorkspaceID) != h.workspaceID {
		return backend.WebManagedStatus{
			State:  backend.WebManagedStateError,
			Reason: "当前服务工作空间标识与受信宿主固定工程不一致，已拒绝受管发现。",
		}
	}
	handle, cfgRev, err := h.discoverVerified(ctx)
	if err != nil {
		switch {
		case errors.Is(err, backend.ErrWebManagedNotConfigured):
			return backend.WebManagedStatus{State: backend.WebManagedStateNone}
		case errors.Is(err, backend.ErrWebManagedNotRunning):
			return backend.WebManagedStatus{
				State:  backend.WebManagedStateStopped,
				Reason: "当前工程已登记受管配置，但受管执行服务尚未运行。",
			}
		default:
			return backend.WebManagedStatus{
				State:  backend.WebManagedStateError,
				Reason: sanitizeManagedHandoffReason(err),
			}
		}
	}
	defer func() { _ = handle.Release() }()
	target := managedTargetFromHandle(handle, cfgRev)
	return backend.WebManagedStatus{
		State:  backend.WebManagedStateReady,
		Target: &target,
	}
}

// OpenSession 显式核验同用户、同工程、同配置与运行中受管实例，
// 经目标实例的 POST /internal/web/session 建立一对一短时受控网页会话。
func (h *ManagedWebHandoff) OpenSession(ctx context.Context, localWorkspaceID, expectedInstanceID, expectedConfigRevision string) (backend.WebManagedSession, error) {
	if h == nil || strings.TrimSpace(localWorkspaceID) != h.workspaceID {
		return nil, backend.ErrWebManagedVerifyFailed
	}
	handle, cfgRev, err := h.discoverVerified(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = handle.Release() }()

	if exp := strings.TrimSpace(expectedInstanceID); exp != "" && handle.InstanceID != exp {
		return nil, backend.ErrWebManagedInstanceMismatch
	}
	if expCfg := strings.TrimSpace(expectedConfigRevision); expCfg != "" && cfgRev != expCfg {
		return nil, backend.ErrWebManagedConfigMismatch
	}

	baseURL, err := handle.Client.BaseURL()
	if err != nil || validateManagedURL(baseURL) != nil {
		return nil, backend.ErrWebManagedVerifyFailed
	}

	sessionCtx, cancel := context.WithTimeout(ctx, managedWebHandoffSessionTimeout)
	defer cancel()
	out, cookie, err := handle.Client.CreateNativeWebSession(sessionCtx)
	if err != nil {
		if isBackendChangedClientErr(err) {
			return nil, backend.ErrWebManagedInstanceMismatch
		}
		return nil, fmt.Errorf("%w: 无法建立受管实例的受限网页会话", backend.ErrWebManagedVerifyFailed)
	}
	live, cancelLive := context.WithCancel(context.Background())
	sess := &managedWebSession{
		owner:     h,
		baseURL:   baseURL,
		target:    managedTargetFromHandle(handle, cfgRev),
		cookie:    cookie,
		csrf:      out.CSRF,
		expiresAt: out.ExpiresAt,
		client:    newManagedWebHTTPClient(),
		live:      live,
		cancel:    cancelLive,
	}
	h.trackSession(sess)
	return sess, nil
}

// VerifyTarget 快速核验当前受管登记是否仍与会话绑定目标（同用户、同工程、同配置修订、同实例）一致。
func (h *ManagedWebHandoff) VerifyTarget(_ context.Context, localWorkspaceID string, target backend.WebManagedTarget) error {
	if h == nil || strings.TrimSpace(localWorkspaceID) != h.workspaceID || strings.TrimSpace(target.WorkspaceID) != h.workspaceID {
		return backend.ErrWebManagedVerifyFailed
	}
	binding, err := loadManagedBinding(h.root)
	if err != nil {
		if errors.Is(err, ErrNoManagedConfig) {
			return backend.ErrWebManagedNotConfigured
		}
		return backend.ErrWebManagedVerifyFailed
	}
	if binding.paths.WorkspaceID != h.workspaceID {
		return backend.ErrWebManagedVerifyFailed
	}
	if strings.TrimSpace(binding.conn.BackendInstanceID) == "" || binding.conn.BackendInstanceID != target.InstanceID {
		return backend.ErrWebManagedInstanceMismatch
	}
	cfgRev := strings.TrimSpace(binding.cfg.ConfigRevision())
	if cfgRev == "" || (target.ConfigRevision != "" && cfgRev != target.ConfigRevision) {
		return backend.ErrWebManagedConfigMismatch
	}
	return nil
}

// Preflight 执行零副作用的只读受管准备预检（供同一网页首次准备执行服务对接）。
// 仅返回非密摘要、计划指纹、缺失项与修复建议，绝不写配置、不启动进程、不泄露路径或凭据。
// Profile 留空时只枚举宿主可用的基础 Agent 候选；给出时才计算该档位与验收断言对应的准备计划摘要。
func (h *ManagedWebHandoff) Preflight(ctx context.Context, localWorkspaceID string, req backend.WebManagedPreflightRequest) backend.WebManagedPreflightOut {
	if h == nil || strings.TrimSpace(localWorkspaceID) != h.workspaceID {
		return backend.WebManagedPreflightOut{
			Ready:           false,
			UnavailableKind: "workspace_mismatch",
			Reason:          "当前工作空间标识与受信宿主固定工程不一致，已阻止预检。",
		}
	}
	assertions, convErr := convertWebManagedAssertions(req.Assertions)
	if convErr != nil {
		return backend.WebManagedPreflightOut{
			Ready:           false,
			WorkspaceID:     h.workspaceID,
			UnavailableKind: "invalid_assertions",
			Reason:          convErr.Error(),
			Remediation:     "请只提供工程内干净相对路径与普通数据形式的验收断言。",
		}
	}
	out := backend.WebManagedPreflightOut{
		WorkspaceID:      h.workspaceID,
		PersistenceScope: "仅在当前用户私有数据目录中为本工程登记受管配置、验收器与任务状态，不改动工程源码目录。",
	}

	handle, cfgRev, discoverErr := h.discoverVerified(ctx)
	if discoverErr == nil {
		out.Registered = true
		out.Running = true
		out.InstanceID = handle.InstanceID
		out.ConfigRevision = cfgRev
		out.Ready = handle.Caps.Tasks.ExecutionAvailable
		out.Reason = strings.TrimSpace(handle.Caps.Tasks.Reason)
		fillRegisteredProfileSummary(&out, handle.Config)
		// 已在运行时也产出计划摘要，避免客户端“再次准备”回传空摘要后陷入 plan_mismatch 重试循环。
		// 未指定档位时，只为唯一登记的 Agent 计算计划。
		profile := strings.TrimSpace(req.Profile)
		if profile == "" {
			if agents := uniqueSupportedAgents(handle.Config); len(agents) == 1 {
				profile = agents[0]
			}
		}
		if profile != "" {
			if plan, planErr := h.planManaged(ctx, PrepareManagedOptions{
				Root:       h.root,
				Label:      filepath.Base(h.root),
				Profile:    profile,
				Isolation:  strings.TrimSpace(req.Isolation),
				Assertions: assertions,
			}, false); planErr == nil {
				if plan.Isolation == PrepareIsolationBoxLite {
					if plan.ProfileStatus != PrepareProfileReady {
						out.Ready, out.UnavailableKind = false, plan.ProfileErrorKind
						out.Reason, out.Remediation = plan.ProfileReason, plan.ProfileRemediation
					} else if err := verifyLiveBoxLiteProfile(ctx, handle, plan); err != nil {
						out.Ready, out.UnavailableKind = false, "boxlite_unavailable"
						out.Reason = "当前执行服务未返回与该档位匹配的 BoxLite 就绪状态。"
					}
				}
				out.PlanDigest = strings.TrimSpace(plan.Digest)
				out.Agent = strings.TrimSpace(plan.Profile)
				out.AgentLabel = managedAgentLabel(plan.Profile)
				out.Model = strings.TrimSpace(plan.Model)
				out.ModelRef = strings.TrimSpace(plan.ModelRef)
				out.Provider = strings.TrimSpace(plan.Provider)
				out.Isolation = strings.TrimSpace(plan.Isolation)
				out.Reason = joinAcceptanceNote(out.Reason, managedAcceptanceNote(plan, assertions))
			} else {
				out.Ready = false
				out.UnavailableKind = "plan_unavailable"
				out.Reason = sanitizeManagedHandoffReason(planErr)
			}
		}
		if out.Agent == "" && handle.Config != nil {
			out.Candidates = registeredCandidates(handle.Config)
		}
		if out.Ready && out.Reason == "" {
			out.Reason = "同工程受管执行服务已就绪，可直接受控交接复用。"
		}
		_ = handle.Release()
		return out
	}
	if errors.Is(discoverErr, backend.ErrWebManagedProtocolMismatch) {
		out.UnavailableKind = "protocol_mismatch"
		out.Reason = "受管执行服务协议版本与当前后台不兼容，已阻止准备与交接。"
		out.Remediation = "请重启并匹配同一版本的 teda 与 teda-backend 后重试。"
		return out
	}

	profile := strings.TrimSpace(req.Profile)
	isolation := strings.TrimSpace(req.Isolation)

	// 未给出档位时先做只读候选枚举；已登记工程若恰好只有一个受支持档位，则据此给出具体计划，
	// 多个候选时绝不代选。未登记工程不调用 PlanPrepareManaged（其要求明确档位）。
	if profile == "" {
		if registered, cfg, cfgErr := h.loadRegisteredConfig(); cfgErr != nil {
			out.UnavailableKind = "plan_unavailable"
			out.Reason = "当前工程已登记受管配置，但配置无法读取或校验未通过。"
			out.Remediation = "请先修复本机受管配置后重试。"
			return out
		} else if registered {
			out.Registered = true
			out.ConfigRevision = strings.TrimSpace(cfg.ConfigRevision())
			out.Candidates = registeredCandidates(cfg)
			if agents := uniqueSupportedAgents(cfg); len(agents) == 1 {
				profile = agents[0]
			} else {
				out.UnavailableKind = "profile_required"
				out.Reason = "当前工程已登记多个基础 Agent 档位，请明确选择本次准备使用的档位。"
				out.Remediation = "请选择一个已登记且可用的基础 Agent 档位后重试。"
				return out
			}
		} else {
			out.Candidates = h.previewCandidates(isolation)
			out.UnavailableKind = "profile_required"
			out.Reason = "请选择本机基础 Agent 档位后核实具体准备计划。"
			return out
		}
	}

	plan, planErr := h.planManaged(ctx, PrepareManagedOptions{
		Root:       h.root,
		Label:      filepath.Base(h.root),
		Profile:    profile,
		Isolation:  isolation,
		Assertions: assertions,
	}, true)
	if planErr != nil {
		out.UnavailableKind = "plan_unavailable"
		out.Reason = sanitizeManagedHandoffReason(planErr)
		out.Remediation = "请先核对本机受管配置与基础 Agent 登录状态后重试。"
		return out
	}
	out.Registered = plan.Registered
	out.ConfigRevision = strings.TrimSpace(plan.ConfigRevision)
	out.PlanDigest = strings.TrimSpace(plan.Digest)
	out.Agent = strings.TrimSpace(plan.Profile)
	out.AgentLabel = managedAgentLabel(plan.Profile)
	out.Provider = strings.TrimSpace(plan.Provider)
	out.Model = strings.TrimSpace(plan.Model)
	out.ModelRef = strings.TrimSpace(plan.ModelRef)
	out.Isolation = strings.TrimSpace(plan.Isolation)
	out.UnavailableKind = strings.TrimSpace(plan.ProfileErrorKind)
	out.Reason = strings.TrimSpace(plan.ProfileReason)
	out.Remediation = strings.TrimSpace(plan.ProfileRemediation)
	if plan.ProfileStatus == PrepareProfileReady {
		if !plan.Registered && len(assertions) == 0 {
			out.Ready = false
			out.UnavailableKind = "assertions_missing"
			out.Reason = "当前工程尚未首次登记独立验收器，且目标提议缺少结构化核验断言，无法准备。"
			out.Remediation = "请先补充可检查的验收断言后再准备执行服务。"
			return out
		}
		if plan.Registered {
			switch len(plan.ExistingVerifiers) {
			case 0:
				out.Ready = false
				out.UnavailableKind = "verifier_missing"
				out.Reason = "当前工程已登记受管配置，但未绑定独立验收器，无法进入编程套件 DAG。"
				out.Remediation = "请先为当前工程绑定独立验收器后重试。"
				return out
			case 1:
				// 复用唯一既有独立验收器。
			default:
				out.Ready = false
				out.UnavailableKind = "verifier_ambiguous"
				out.Reason = fmt.Sprintf("当前工程已登记 %d 个独立验收器，存在多个合理选择，不会自动选用第一个。", len(plan.ExistingVerifiers))
				out.Remediation = "请在受管配置中明确唯一验收器后重试。"
				return out
			}
		}
		out.Ready = true
		if out.Reason == "" {
			if out.Registered {
				out.Reason = "当前工程已登记受管配置且本机条件满足，启动服务后即可受控交接。"
			} else {
				out.Reason = "当前工程具备首次准备受管执行服务条件（当前仅预检，未创建配置或启动进程）。"
			}
		}
		// 预检必须明确区分工程既有检查与本目标当次断言，单纯登记不代表新断言已执行。
		out.Reason = joinAcceptanceNote(out.Reason, managedAcceptanceNote(plan, assertions))
	} else {
		var missing []string
		if out.Agent == "" {
			missing = append(missing, "agent")
		}
		if out.Model == "" {
			missing = append(missing, "model")
		}
		if out.Isolation == "" {
			missing = append(missing, "isolation")
		}
		out.MissingFields = missing
	}
	return out
}

// Prepare 在用户确认准备计划后，核验快照未变并复用 backendlaunch.PrepareManaged：
// 首次登记时只在用户私有数据目录写入所选档位与声明式验收器，随后复用或拉起受管共享后台。
// 绝不接受网页传入路径、命令或凭据；任一核验失败均零副作用（或由 PrepareManaged 回滚本次新建）。
func (h *ManagedWebHandoff) Prepare(ctx context.Context, localWorkspaceID string, req backend.WebManagedPrepareRequest) (backend.WebManagedPrepareOut, error) {
	if h == nil || strings.TrimSpace(localWorkspaceID) != h.workspaceID {
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:   "workspace_mismatch",
			Reason: "当前工作空间标识与受信宿主固定工程不一致，已阻止准备。",
		}
	}
	assertions, err := convertWebManagedAssertions(req.Assertions)
	if err != nil {
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:        "invalid_assertions",
			Reason:      err.Error(),
			Remediation: "请只提供工程内干净相对路径与普通数据形式的验收断言。",
		}
	}
	profile := strings.TrimSpace(req.Profile)
	if profile == "" {
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:        "profile_required",
			Reason:      "未选择本次准备使用的基础 Agent 档位。",
			Remediation: "请明确选择一个受支持的基础 Agent 档位后重试。",
		}
	}
	if !isSupportedL2Agent(profile) {
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:        "invalid_profile",
			Reason:      "所选基础 Agent 档位不受支持，仅支持 mcode、codex 或 pi。",
			Remediation: "请重新选择基础 Agent 档位。",
		}
	}
	plan, err := h.planManaged(ctx, PrepareManagedOptions{
		Root:       h.root,
		Label:      filepath.Base(h.root),
		Profile:    profile,
		Isolation:  strings.TrimSpace(req.Isolation),
		Assertions: assertions,
	}, false)
	if err != nil {
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:        "plan_unavailable",
			Reason:      sanitizeManagedHandoffReason(err),
			Remediation: "请先核对本机受管配置与基础 Agent 登录状态后重试。",
			Retryable:   true,
		}
	}
	if strings.TrimSpace(req.WorkspaceID) == "" || strings.TrimSpace(req.PlanDigest) == "" ||
		req.WorkspaceID != plan.WorkspaceID || req.PlanDigest != plan.Digest {
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:        "plan_mismatch",
			Reason:      "本次准备计划与用户确认的预检快照不一致，未做任何改动。",
			Remediation: "请重新预检并确认最新准备计划。",
			Retryable:   true,
		}
	}
	if plan.ProfileStatus != PrepareProfileReady {
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:        strings.TrimSpace(plan.ProfileErrorKind),
			Reason:      strings.TrimSpace(plan.ProfileReason),
			Remediation: strings.TrimSpace(plan.ProfileRemediation),
			Retryable:   true,
		}
	}
	if !plan.Registered && len(assertions) == 0 {
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:        "assertions_missing",
			Reason:      "当前工程尚未首次登记独立验收器，且目标提议缺少结构化核验断言，无法准备。",
			Remediation: "请先补充可检查的验收断言后再准备执行服务。",
		}
	}
	if plan.Registered {
		switch len(plan.ExistingVerifiers) {
		case 0:
			return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
				Kind:        "verifier_missing",
				Reason:      "当前工程已登记受管配置，但未绑定独立验收器，无法进入编程套件 DAG。",
				Remediation: "请先为当前工程绑定独立验收器后重试。",
			}
		case 1:
		default:
			return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
				Kind:        "verifier_ambiguous",
				Reason:      fmt.Sprintf("当前工程已登记 %d 个独立验收器，存在多个合理选择，不会自动选用第一个。", len(plan.ExistingVerifiers)),
				Remediation: "请在受管配置中明确唯一验收器后重试。",
			}
		}
	}

	handle, err := h.prepareManagedFunc()(ctx, PrepareManagedOptions{
		Root:       h.root,
		Label:      filepath.Base(h.root),
		Profile:    profile,
		Isolation:  strings.TrimSpace(req.Isolation),
		Assertions: assertions,
		Confirm: PrepareConfirmation{
			WorkspaceID: plan.WorkspaceID,
			PlanDigest:  plan.Digest,
		},
	})
	if err != nil {
		if errors.Is(classifyManagedDiscoverError(err), backend.ErrWebManagedProtocolMismatch) {
			return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
				Kind:        "protocol_mismatch",
				Reason:      "受管执行服务协议版本与当前后台不兼容，已拒绝准备与交接。",
				Remediation: "请重启并匹配同一版本的 teda 与 teda-backend 后重试。",
			}
		}
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:        "prepare_failed",
			Reason:      sanitizeManagedHandoffReason(err),
			Remediation: "请核对错误提示后原地重试；已有登记与配置不会被覆盖。",
			Retryable:   true,
		}
	}
	if handle == nil || strings.TrimSpace(handle.InstanceID) == "" {
		if handle != nil {
			_ = handle.Release()
		}
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:        "prepare_failed",
			Reason:      "受管共享服务未返回有效实例标识。",
			Remediation: "请原地重试准备执行服务。",
			Retryable:   true,
		}
	}
	if handle.Caps.Workspace == nil || handle.Caps.Workspace.WorkspaceID != h.workspaceID {
		_ = handle.Release()
		return backend.WebManagedPrepareOut{}, &backend.WebManagedPrepareError{
			Kind:   "workspace_mismatch",
			Reason: "受管共享服务返回的工作空间身份与当前工程不一致，已拒绝交接。",
		}
	}
	out := backend.WebManagedPrepareOut{
		Ready:            handle.Caps.Tasks.ExecutionAvailable,
		Registered:       true,
		Running:          true,
		WorkspaceID:      h.workspaceID,
		ConfigRevision:   strings.TrimSpace(handle.Config.ConfigRevision()),
		InstanceID:       handle.InstanceID,
		PlanDigest:       plan.Digest,
		Agent:            plan.Profile,
		Model:            strings.TrimSpace(plan.Model),
		Isolation:        strings.TrimSpace(plan.Isolation),
		PersistenceScope: "仅在当前用户私有数据目录中为本工程登记受管配置、验收器与任务状态，不改动工程源码目录。",
		Reason:           joinAcceptanceNote(strings.TrimSpace(handle.Caps.Tasks.Reason), managedAcceptanceNote(plan, assertions)),
	}
	_ = handle.Release()
	return out, nil
}

func (h *ManagedWebHandoff) planManaged(ctx context.Context, opts PrepareManagedOptions, probe bool) (*PreparePlan, error) {
	if h != nil && h.planPrepare != nil {
		return h.planPrepare(opts)
	}
	return planPrepareManaged(ctx, opts, false, probe)
}

func (h *ManagedWebHandoff) prepareManagedFunc() func(context.Context, PrepareManagedOptions) (*ManagedHandle, error) {
	if h != nil && h.prepareManaged != nil {
		return h.prepareManaged
	}
	return PrepareManaged
}

func (h *ManagedWebHandoff) previewProfileFunc(isolation string) func(string) (l2config.ProfileConfig, error) {
	if h != nil && h.previewProfile != nil {
		return h.previewProfile
	}
	return func(agent string) (l2config.ProfileConfig, error) {
		return PreviewPrepareAgent(agent, isolation)
	}
}

func (h *ManagedWebHandoff) discoverFunc() func(context.Context) (*ManagedHandle, string, error) {
	if h != nil && h.discover != nil {
		return h.discover
	}
	return h.discoverVerifiedManaged
}

func (h *ManagedWebHandoff) loadRegisteredConfig() (bool, *l2config.Config, error) {
	paths, err := LocateManaged(h.root)
	if err != nil {
		return false, nil, err
	}
	if _, err := os.Lstat(paths.ConfigPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil, nil
		}
		return false, nil, err
	}
	// 与严格加载器保持同一权限与工作区边界，避免预检对将被拒绝的配置报出可用候选。
	if err := checkPrivateDir(paths.ManagedRoot); err != nil {
		return true, nil, err
	}
	if err := checkPrivateDir(paths.Dir); err != nil {
		return true, nil, err
	}
	if err := checkPrivateFile(paths.ConfigPath, "配置文件"); err != nil {
		return true, nil, err
	}
	cfg, err := l2config.Load(paths.ConfigPath)
	if err != nil {
		return true, nil, err
	}
	if err := verifyManagedWorkspace(cfg, paths); err != nil {
		return true, nil, err
	}
	return true, cfg, nil
}

func (h *ManagedWebHandoff) previewCandidates(isolation string) []backend.WebManagedCandidate {
	out := make([]backend.WebManagedCandidate, 0, 3)
	for _, agent := range []string{PrepareProfileMcode, PrepareProfileCodex, PrepareProfilePi} {
		cand := backend.WebManagedCandidate{Agent: agent, AgentLabel: managedAgentLabel(agent)}
		prof, err := h.previewProfileFunc(isolation)(agent)
		if err == nil && isUsablePreviewProfile(prof, agent) {
			cand.Available = true
			cand.Provider = strings.TrimSpace(prof.Provider)
			cand.Model = strings.TrimSpace(prof.Model)
			cand.ModelRef = strings.TrimSpace(prof.ModelRef)
		} else {
			cand.Reason = fmt.Sprintf("本机尚未配置可用的 %s 档位。", managedAgentLabel(agent))
			if err != nil {
				cand.Reason = sanitizeManagedHandoffReason(err)
			}
		}
		out = append(out, cand)
	}
	return out
}

func registeredCandidates(cfg *l2config.Config) []backend.WebManagedCandidate {
	if cfg == nil {
		return nil
	}
	var out []backend.WebManagedCandidate
	for _, p := range cfg.Profiles {
		if !isSupportedL2Agent(strings.TrimSpace(p.Agent)) {
			continue
		}
		cand := backend.WebManagedCandidate{
			Agent:      strings.TrimSpace(p.Agent),
			AgentLabel: managedAgentLabel(p.Agent),
			Provider:   strings.TrimSpace(p.Provider),
			Model:      strings.TrimSpace(p.Model),
			ModelRef:   strings.TrimSpace(p.ModelRef),
			Available:  isUsableRegisteredProfile(p),
		}
		if !cand.Available {
			cand.Reason = "已登记档位的本机模型或凭据配置当前不可用。"
		}
		out = append(out, cand)
	}
	return out
}

func uniqueSupportedAgents(cfg *l2config.Config) []string {
	if cfg == nil {
		return nil
	}
	var out []string
	for _, p := range cfg.Profiles {
		agent := strings.TrimSpace(p.Agent)
		if !isSupportedL2Agent(agent) || slices.Contains(out, agent) {
			continue
		}
		out = append(out, agent)
	}
	return out
}

func fillRegisteredProfileSummary(out *backend.WebManagedPreflightOut, cfg *l2config.Config) {
	if out == nil || cfg == nil {
		return
	}
	for _, p := range cfg.Profiles {
		agent := strings.TrimSpace(p.Agent)
		if !isSupportedL2Agent(agent) {
			continue
		}
		if out.Agent != "" && out.Agent != agent {
			// 多个已登记档位时不代选，仅保留候选给界面显式选择。
			out.Agent = ""
			out.AgentLabel = ""
			out.Model = ""
			out.ModelRef = ""
			out.Provider = ""
			return
		}
		out.Agent = agent
		out.AgentLabel = managedAgentLabel(agent)
		out.Provider = strings.TrimSpace(p.Provider)
		out.Model = strings.TrimSpace(p.Model)
		out.ModelRef = strings.TrimSpace(p.ModelRef)
		out.Isolation = strings.TrimSpace(cfg.ProfileIsolation(p))
	}
}

func isSupportedL2Agent(agent string) bool {
	switch strings.TrimSpace(agent) {
	case PrepareProfileMcode, PrepareProfileCodex, PrepareProfilePi:
		return true
	default:
		return false
	}
}

func managedAgentLabel(agent string) string {
	switch strings.TrimSpace(agent) {
	case PrepareProfileMcode:
		return "mcode（MiniMax）"
	case PrepareProfileCodex:
		return "Codex"
	case PrepareProfilePi:
		return "Pi"
	default:
		return strings.TrimSpace(agent)
	}
}

// managedAcceptanceNote 用一句话明确区分“工程既有检查”与“本目标当次断言”：
//   - 未登记：固定断言验收器由系统自动登记，当次断言按任务独立验收绑定；
//   - 已登记且为系统自动验收器：既有检查保持原登记不变，当次断言绑定到该任务的独立验收；
//   - 已登记但为工程自定义验收器：自定义检查按原登记继续执行且不扩范围，当次断言不替换它。
//
// 任何情形都不把“完成登记”说成“当次断言已执行”。
func managedAcceptanceNote(plan *PreparePlan, assertions []AcceptanceAssertion) string {
	if plan == nil {
		return ""
	}
	count := len(assertions)
	switch {
	case !plan.Registered && count > 0:
		return fmt.Sprintf("工程既有检查将由系统自动登记；本目标当次确认的 %d 条断言按任务独立验收绑定，登记本身不代表已执行。", count)
	case plan.Registered && plan.ManagedVerifier && count > 0:
		return fmt.Sprintf("工程既有检查保持原登记不变；本目标当次确认的 %d 条断言绑定到该任务的独立验收执行，登记本身不代表已执行。", count)
	case plan.Registered && plan.ManagedVerifier:
		return "复用工程既有系统自动验收器；本目标未提供新的结构化断言。"
	case plan.Registered && count > 0:
		return fmt.Sprintf("工程既有自定义验收器按原登记继续执行且不扩范围；本目标当次确认的 %d 条断言不替换该自定义检查，登记本身不代表已执行。", count)
	case plan.Registered:
		return "复用工程既有自定义验收器。"
	default:
		return ""
	}
}

func joinAcceptanceNote(reason, note string) string {
	reason = strings.TrimSpace(reason)
	note = strings.TrimSpace(note)
	switch {
	case reason == "":
		return note
	case note == "":
		return reason
	default:
		return reason + " " + note
	}
}

func convertWebManagedAssertions(in []backend.WebManagedAssertion) ([]AcceptanceAssertion, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]AcceptanceAssertion, 0, len(in))
	for _, a := range in {
		out = append(out, AcceptanceAssertion{
			Kind:     strings.TrimSpace(a.Kind),
			Name:     strings.TrimSpace(a.Name),
			Path:     strings.TrimSpace(a.Path),
			Text:     a.Text,
			JSONPath: append([]string(nil), a.JSONPath...),
			Value:    append(json.RawMessage(nil), a.Value...),
		})
	}
	if err := ValidateAssertions(out); err != nil {
		return nil, err
	}
	return out, nil
}

func (h *ManagedWebHandoff) discoverVerifiedManaged(ctx context.Context) (*ManagedHandle, string, error) {
	handle, err := DiscoverManaged(ctx, ManagedConnectOptions{
		Root:             h.root,
		ProbeTimeout:     managedWebHandoffProbeTimeout,
		HandshakeTimeout: managedWebHandoffHandshakeTimeout,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrNoManagedConfig):
			return nil, "", backend.ErrWebManagedNotConfigured
		case errors.Is(err, ErrManagedNotRunning):
			return nil, "", backend.ErrWebManagedNotRunning
		default:
			if classified := classifyManagedDiscoverError(err); errors.Is(classified, backend.ErrWebManagedProtocolMismatch) {
				return nil, "", classified
			}
			return nil, "", fmt.Errorf("%w: %v", backend.ErrWebManagedVerifyFailed, err)
		}
	}
	if handle.Paths.WorkspaceID != h.workspaceID ||
		handle.Caps.Workspace == nil ||
		handle.Caps.Workspace.WorkspaceID != h.workspaceID {
		_ = handle.Release()
		return nil, "", backend.ErrWebManagedVerifyFailed
	}
	if strings.TrimSpace(handle.Caps.APIVersion) != uiprotocol.APIVersion {
		_ = handle.Release()
		return nil, "", backend.ErrWebManagedProtocolMismatch
	}
	expectedCfgRev := ""
	if handle.Config != nil {
		expectedCfgRev = strings.TrimSpace(handle.Config.ConfigRevision())
	}
	observedCfgRev := strings.TrimSpace(handle.Caps.Workspace.ConfigRevision)
	if expectedCfgRev == "" || observedCfgRev == "" || expectedCfgRev != observedCfgRev {
		_ = handle.Release()
		return nil, "", backend.ErrWebManagedConfigMismatch
	}
	return handle, observedCfgRev, nil
}

// classifyManagedDiscoverError 把目标握手返回的协议版本不兼容错误归类为稳定错误，
// 供交接与预检给出“重启匹配版本”的可操作提示；其他错误原样返回。
func classifyManagedDiscoverError(err error) error {
	if err == nil {
		return nil
	}
	var uerr *uiclient.Error
	if errors.As(err, &uerr) && strings.EqualFold(strings.TrimSpace(uerr.Code), uiprotocol.CodeVersionUnsupported) {
		return backend.ErrWebManagedProtocolMismatch
	}
	return err
}

// discoverVerified 统一走可替换的发现实现，并在返回前复核目标协议版本；
// 测试桩与生产路径在此处共享同一分类，避免协议不兼容被误报为普通核验失败。
func (h *ManagedWebHandoff) discoverVerified(ctx context.Context) (*ManagedHandle, string, error) {
	if h == nil {
		return nil, "", backend.ErrWebManagedVerifyFailed
	}
	handle, cfgRev, err := h.discoverFunc()(ctx)
	if err != nil {
		return nil, "", classifyManagedDiscoverError(err)
	}
	if handle == nil {
		return nil, "", backend.ErrWebManagedVerifyFailed
	}
	if strings.TrimSpace(handle.Caps.APIVersion) != uiprotocol.APIVersion {
		_ = handle.Release()
		return nil, "", backend.ErrWebManagedProtocolMismatch
	}
	return handle, cfgRev, nil
}

func managedTargetFromHandle(handle *ManagedHandle, cfgRev string) backend.WebManagedTarget {
	return backend.WebManagedTarget{
		InstanceID:     handle.InstanceID,
		WorkspaceID:    handle.Paths.WorkspaceID,
		ConfigRevision: cfgRev,
		TaskMode:       strings.TrimSpace(handle.Caps.Tasks.Mode),
		ExecutionReady: handle.Caps.Tasks.ExecutionAvailable,
		Reason:         strings.TrimSpace(handle.Caps.Tasks.Reason),
	}
}

func sanitizeManagedHandoffReason(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	switch {
	case errors.Is(err, ErrNoManagedConfig), errors.Is(err, backend.ErrWebManagedNotConfigured):
		return "当前工程尚未登记受管配置。"
	case errors.Is(err, ErrManagedNotRunning), errors.Is(err, backend.ErrWebManagedNotRunning):
		return "当前工程受管执行服务尚未运行。"
	case errors.Is(err, backend.ErrWebManagedConfigMismatch):
		return "受管执行服务配置修订与当前工程登记不一致，已拒绝交接。"
	case errors.Is(err, backend.ErrWebManagedInstanceMismatch):
		return "受管执行服务实例标识不一致，已拒绝交接。"
	case errors.Is(err, backend.ErrWebManagedProtocolMismatch):
		return "受管执行服务协议版本与当前后台不兼容，请重启并匹配同一版本的 teda 与 teda-backend。"
	case isUnverifiedManagedListener(err):
		return "受管端口监听者身份无法核实，已拒绝交接。"
	case strings.Contains(msg, "权限") || strings.Contains(msg, "符号链接") || strings.Contains(msg, "属主"):
		return "受管配置目录或文件权限核验未通过，已拒绝交接。"
	case strings.Contains(msg, "工作区") || strings.Contains(msg, "工程"):
		return "受管配置登记的工作区与当前工程不一致，已拒绝交接。"
	default:
		return "受管执行服务核验未通过，已保留原临时服务。"
	}
}

func isBackendChangedClientErr(err error) bool {
	var ce *uiclient.Error
	if errors.As(err, &ce) {
		return strings.EqualFold(strings.TrimSpace(ce.Code), uiprotocol.CodeBackendChanged)
	}
	return false
}

func newManagedWebHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
}

type managedWebSession struct {
	owner     *ManagedWebHandoff
	baseURL   string
	target    backend.WebManagedTarget
	cookie    *http.Cookie
	csrf      string
	expiresAt time.Time
	client    *http.Client

	live   context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	closed  bool
	revoked bool
}

var _ backend.WebManagedSession = (*managedWebSession)(nil)
var _ backend.WebManagedCandidateSession = (*managedWebSession)(nil)

func (s *managedWebSession) Target() backend.WebManagedTarget {
	return s.target
}

func (s *managedWebSession) ExpiresAt() time.Time {
	return s.expiresAt
}

// RevokeLocal 在切换或撤回时立即标记本地授权失效，阻断尚未发出的旧写入；
// 不执行网络注销，后续 Logout 仍可正常注销目标侧会话。
func (s *managedWebSession) RevokeLocal() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.revoked = true
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// OpenCandidate 只向已核验目标的固定三类候选路径发出受控 POST，响应体以流式返回给唯一调用方；
// 拒绝重定向、不转发凭据，流与本地撤权/注销绑定。
func (s *managedWebSession) OpenCandidate(ctx context.Context, kind string, args uiprotocol.WebCandidateDownloadRequest, revision string) (*http.Response, error) {
	path := ""
	switch kind {
	case "source":
		path = uiprotocol.WebCandidateSourcePath
	case "apk":
		path = uiprotocol.WebCandidateAPKPath
	case "web":
		path = uiprotocol.WebCandidateWebPath
	default:
		return nil, backend.ErrWebManagedVerifyFailed
	}
	s.mu.Lock()
	if s.closed || s.revoked {
		s.mu.Unlock()
		return nil, backend.ErrWebManagedSessionExpired
	}
	if args.InstanceID != s.target.InstanceID || args.WorkspaceID != s.target.WorkspaceID {
		s.mu.Unlock()
		return nil, backend.ErrWebManagedInstanceMismatch
	}
	cookie := &http.Cookie{Name: s.cookie.Name, Value: s.cookie.Value}
	csrf, baseURL, live := s.csrf, s.baseURL, s.live
	s.mu.Unlock()

	payload, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	stopLive := func() bool { return false }
	if live != nil {
		if live.Err() != nil {
			cancel()
			return nil, backend.ErrWebManagedSessionExpired
		}
		stopLive = context.AfterFunc(live, cancel)
	}
	req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, baseURL+path, bytes.NewReader(payload))
	if err != nil {
		stopLive()
		cancel()
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(backend.WebCSRFHeader, csrf)
	if strings.TrimSpace(revision) != "" {
		req.Header.Set(uiprotocol.UIRevisionHeader, revision)
	}
	req.AddCookie(cookie)
	resp, err := s.client.Do(req)
	if err != nil {
		stopLive()
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, backend.ErrWebManagedSessionExpired
	}
	resp.Body = &managedCandidateBody{ReadCloser: resp.Body, cancel: cancel, stop: stopLive}
	return resp, nil
}

type managedCandidateBody struct {
	io.ReadCloser
	cancel context.CancelFunc
	stop   func() bool
}

func (b *managedCandidateBody) Close() error {
	err := b.ReadCloser.Close()
	if b.stop != nil {
		b.stop()
	}
	if b.cancel != nil {
		b.cancel()
	}
	return err
}

func (s *managedWebSession) CallAPI(ctx context.Context, funcName string, funcArgs json.RawMessage, uiRevision string) (int, []byte, error) {
	s.mu.Lock()
	if s.closed || s.revoked {
		s.mu.Unlock()
		return 0, nil, backend.ErrWebManagedSessionExpired
	}
	cookie := &http.Cookie{Name: s.cookie.Name, Value: s.cookie.Value}
	csrf := s.csrf
	baseURL := s.baseURL
	s.mu.Unlock()

	payload, err := json.Marshal(struct {
		FuncName string          `json:"func_name"`
		FuncArgs json.RawMessage `json:"func_args"`
	}{
		FuncName: funcName,
		FuncArgs: funcArgs,
	})
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/web/api", bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(backend.WebCSRFHeader, csrf)
	if ref := backend.GoalRouteProjectRef(ctx); ref != "" {
		req.Header.Set(uiprotocol.ProjectRouteRefHeader, ref)
	}
	if strings.TrimSpace(uiRevision) != "" {
		req.Header.Set(uiprotocol.UIRevisionHeader, uiRevision)
	}
	req.AddCookie(cookie)

	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, backend.ErrWebManagedSessionExpired
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, managedWebHandoffMaxBodyBytes+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(raw) > managedWebHandoffMaxBodyBytes {
		return resp.StatusCode, nil, errors.New("受管实例响应超过长度上限")
	}
	return resp.StatusCode, raw, nil
}

func (s *managedWebSession) CheckAlive(ctx context.Context) error {
	s.mu.Lock()
	if s.closed || s.revoked {
		s.mu.Unlock()
		return backend.ErrWebManagedSessionExpired
	}
	cookie := &http.Cookie{Name: s.cookie.Name, Value: s.cookie.Value}
	baseURL := s.baseURL
	expectedInst := s.target.InstanceID
	s.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/web/session", bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(cookie)

	resp, err := s.client.Do(req)
	if err != nil {
		return backend.ErrWebManagedSessionExpired
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil || resp.StatusCode != http.StatusOK {
		return backend.ErrWebManagedSessionExpired
	}
	var out backend.WebSessionOut
	if err := json.Unmarshal(raw, &out); err != nil {
		return backend.ErrWebManagedSessionExpired
	}
	if strings.TrimSpace(out.InstanceID) != expectedInst {
		return backend.ErrWebManagedInstanceMismatch
	}
	return nil
}

func (s *managedWebSession) Logout(ctx context.Context) error {
	if s.owner != nil {
		s.owner.untrackSession(s)
	}
	return s.logoutNoUnregister(ctx)
}

func (s *managedWebSession) logoutNoUnregister(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.mu.Lock()
	cookie := &http.Cookie{Name: s.cookie.Name, Value: s.cookie.Value}
	csrf := s.csrf
	baseURL := s.baseURL
	s.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/web/logout", bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(backend.WebCSRFHeader, csrf)
	req.AddCookie(cookie)

	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	_ = resp.Body.Close()
	return nil
}
