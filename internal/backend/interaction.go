package backend

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/uiprotocol"
)

const (
	// maxInteractionEvidenceBytes 限制经 JSON 接口回传的单份私有证据原始载荷，
	// 避免 base64 膨胀后触碰 1MiB 输出上限，同时绝不回传宿主磁盘路径。
	maxInteractionEvidenceBytes = 512 << 10
	maxInteractionCommandCache  = 1024
)

var (
	supportedInteractionScopes = []string{
		uiprotocol.InteractionScopeObserve,
		uiprotocol.InteractionScopeScreenshot,
		uiprotocol.InteractionScopeInteract,
	}
	supportedInteractionActions = []string{
		uiprotocol.InteractionActionRead,
		uiprotocol.InteractionActionScreenshot,
		uiprotocol.InteractionActionClick,
		uiprotocol.InteractionActionInput,
		uiprotocol.InteractionActionNavigate,
		uiprotocol.InteractionActionVerify,
	}
)

// InteractionConfig 是受控动作引擎的可选受信启动配置；HTTP 请求不能改变其中任何一项。
type InteractionConfig struct {
	// Drivers 为启动时登记的初始驱动列表（如 BU/CU 或测试合成驱动）。
	Drivers []interaction.Driver
	// BuiltinDrivers 为标准本机后台与受管启动模式按需装配真实 BU/CU 驱动的受信配置；
	// 为 nil 或 Enabled=false 时不自动装配内置驱动。
	BuiltinDrivers *BuiltinInteractionDriversConfig
	// DefaultProposalTTL 与 MaxProposalTTL 控制提案有效期；0 表示沿用引擎默认值。
	DefaultProposalTTL time.Duration
	MaxProposalTTL     time.Duration
	// DefaultActionTimeout 与 MaxActionTimeout 控制单次动作执行超时；0 表示沿用引擎默认值。
	DefaultActionTimeout time.Duration
	MaxActionTimeout     time.Duration
	// Now 为可选时钟注入，供确定性测试使用。
	Now func() time.Time
}

// ActionToolCaller 描述经 MCP 或套件工具接入的非受信调用方标识；
// ActionToolHost 始终强制其 Role 为 interaction.CallerTool。
type ActionToolCaller struct {
	ClientID string
}

// ActionToolProposeInput 是供后续 MCP 或套件工具提交受控动作提案的结构化入参。
// 调用方无法指定授权、主体或工作区；目标修订按真实 goalbook 校验，提案阶段绝不执行驱动。
type ActionToolProposeInput struct {
	GoalID         string
	GoalRevision   uint64
	RunID          string
	StepID         string
	DriverID       string
	DriverVersion  string
	Target         interaction.TargetRef
	Control        interaction.ControlRef
	Action         interaction.ActionKind
	Params         interaction.ActionParams
	Expected       interaction.ExpectedOutcome
	DeliveryVerify *uiprotocol.InteractionDeliveryVerifyRequest
	TTL            time.Duration
}

// ActionToolHost 是供后续 MCP（stdio / Streamable HTTP）与套件工具复用的受限动作宿主入口。
// 它与 TUI/Web 共享同一个按工作空间隔离的持久 interaction.Engine 与真实 GoalContextProvider，
// 但刻意仅开放驱动发现、结构化提案、提案/许可只读查询与脱敏模型回执查询，
// 严禁向普通工具调用方暴露授权、撤权、批准、拒绝、触发执行、停止或截图正文读取控制权。
type ActionToolHost struct {
	svc *Service
}

type backendGoalContextProvider struct {
	svc *Service
}

func (p backendGoalContextProvider) GetGoalContext(_ context.Context, goalID string) (interaction.GoalContext, error) {
	if prob := p.svc.guardInteractionWritable(); prob != nil {
		return interaction.GoalContext{}, errors.New("workspace_read_only")
	}
	st, prob := p.svc.openBoardStore()
	if prob != nil {
		return interaction.GoalContext{}, errors.New("goalbook_unavailable")
	}
	g, err := st.GetGoal(goalID)
	if err != nil {
		return interaction.GoalContext{}, err
	}
	return interaction.GoalContext{
		GoalID:       g.ID,
		GoalRevision: strconv.FormatUint(g.Revision, 10),
		ProjectID:    p.svc.boardWorkspaceID(),
		Subject:      p.svc.interactionSubject(),
		Active:       g.Status == goalbook.GoalActive,
		Paused:       g.Status == goalbook.GoalPaused,
		Canceled:     g.Status == goalbook.GoalCanceled,
	}, nil
}

func (s *Service) initInteractionRuntime() error {
	ctx, cancelCause := context.WithCancelCause(context.Background())
	s.interactionCtx = ctx
	// 真实宿主退出必须以 ErrHostShutdown 作为取消原因，供动作引擎区分宿主关闭与
	// 普通调用方取消/驱动内部取消；后者不得写宿主关闭审计或返回 ErrClosed。
	s.interactionCancel = func() { cancelCause(interaction.ErrHostShutdown) }
	s.interactionCmds = newInteractionCommandCache()
	s.interactionCmds.drivers = newInteractionDriverHost(s)

	drivers := s.configuredInteractionDrivers()
	for _, drv := range drivers {
		if drv == nil {
			return errors.New("interaction driver 不能为空")
		}
	}
	// 仅在宿主显式提供驱动/引擎参数或持久化 interaction.db 已存在且当前工作空间可写时
	// 启动即打开持久引擎完成在途回执恢复；内置真实驱动按需探测，不在启动阶段阻塞或接触浏览器/桌面。
	if s.shouldOpenInteractionEngineOnStart(drivers) {
		if _, err := s.openInteractionEngineCore(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) configuredInteractionDrivers() []interaction.Driver {
	var out []interaction.Driver
	if len(s.cfg.InteractionDrivers) > 0 {
		out = append(out, s.cfg.InteractionDrivers...)
	}
	if s.cfg.Interaction != nil && len(s.cfg.Interaction.Drivers) > 0 {
		out = append(out, s.cfg.Interaction.Drivers...)
	}
	return out
}

func (s *Service) interactionRootDir() string {
	return filepath.Join(s.boardStateBaseDir(), s.boardWorkspaceID(), "interaction")
}

func (s *Service) interactionSubject() string {
	return "local-user:" + s.boardWorkspaceID()
}

func (s *Service) userInteractionCaller(ctx context.Context) interaction.Caller {
	return interaction.Caller{
		Role:     interaction.CallerUser,
		Subject:  s.interactionSubject(),
		ClientID: clientChannelOf(ctx),
	}
}

func (s *Service) toolInteractionCaller(caller ActionToolCaller) interaction.Caller {
	clientID := strings.TrimSpace(caller.ClientID)
	if clientID == "" {
		clientID = "mcp-tool"
	}
	return interaction.Caller{
		Role:     interaction.CallerTool,
		Subject:  s.interactionSubject(),
		ClientID: clientID,
	}
}

func (s *Service) openInteractionEngineCore() (*interaction.Engine, error) {
	s.interactionMu.Lock()
	defer s.interactionMu.Unlock()
	if s.interactionClosed || s.isClosed() {
		return nil, interaction.ErrClosed
	}
	if s.interactionEng != nil {
		return s.interactionEng, nil
	}
	cfg := interaction.Config{
		RootDir:           s.interactionRootDir(),
		GoalContexts:      backendGoalContextProvider{svc: s},
		DeliveryValidator: backendDeliveryValidator{svc: s},
	}
	if s.cfg.Interaction != nil {
		cfg.DefaultProposalTTL = s.cfg.Interaction.DefaultProposalTTL
		cfg.MaxProposalTTL = s.cfg.Interaction.MaxProposalTTL
		cfg.DefaultActionTimeout = s.cfg.Interaction.DefaultActionTimeout
		cfg.MaxActionTimeout = s.cfg.Interaction.MaxActionTimeout
		cfg.Now = s.cfg.Interaction.Now
	}
	eng, err := interaction.Open(cfg)
	if err != nil {
		return nil, err
	}
	for _, drv := range s.configuredInteractionDrivers() {
		if err := eng.RegisterDriver(drv); err != nil {
			_ = eng.Close()
			return nil, err
		}
	}
	s.interactionEng = eng
	return eng, nil
}

func (s *Service) ensureInteractionEngine() (*interaction.Engine, error) {
	s.ensureBuiltinDriversProvisioned(s.interactionCtx)
	eng, err := s.openInteractionEngineCore()
	if err != nil {
		return nil, err
	}
	if err := s.registerBuiltinDriversIfNeeded(eng); err != nil {
		return nil, err
	}
	return eng, nil
}

func (s *Service) openInteractionEngine() (*interaction.Engine, *uiprotocol.Problem) {
	eng, err := s.ensureInteractionEngine()
	if err != nil {
		return nil, interactionProblem(context.Background(), err)
	}
	return eng, nil
}

func (s *Service) stopInteraction() {
	s.interactionMu.Lock()
	if s.interactionClosed {
		s.interactionMu.Unlock()
		return
	}
	s.interactionClosed = true
	eng := s.interactionEng
	s.interactionEng = nil
	cancel := s.interactionCancel
	s.interactionMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if eng != nil {
		_ = eng.Close()
	}
	s.interactionWg.Wait()
	s.closeManagedInteractionDrivers()
	s.closeCodingPreviewRuntime()
}

// RegisterInteractionDriver 仅由进程内受信宿主向当前工作空间动作引擎登记或更新驱动。
func (s *Service) RegisterInteractionDriver(drv interaction.Driver) error {
	if prob := s.guardInteractionWritable(); prob != nil {
		return errors.New(prob.Message)
	}
	eng, err := s.ensureInteractionEngine()
	if err != nil {
		return err
	}
	return eng.RegisterDriver(drv)
}

// UnregisterInteractionDriver 仅由进程内受信宿主注销已登记驱动。
func (s *Service) UnregisterInteractionDriver(driverID string) error {
	if prob := s.guardInteractionWritable(); prob != nil {
		return errors.New(prob.Message)
	}
	eng, err := s.ensureInteractionEngine()
	if err != nil {
		return err
	}
	return eng.UnregisterDriver(driverID)
}

// SetInteractionDriverEnabled 仅由进程内受信宿主启用或停用单个驱动，不影响基础能力或其他驱动。
func (s *Service) SetInteractionDriverEnabled(driverID string, enabled bool) error {
	if prob := s.guardInteractionWritable(); prob != nil {
		return errors.New(prob.Message)
	}
	eng, err := s.ensureInteractionEngine()
	if err != nil {
		return err
	}
	return eng.SetDriverEnabled(driverID, enabled)
}

// InteractionMetrics 返回当前工作空间动作引擎的脱敏运行与安全指标。
func (s *Service) InteractionMetrics() (interaction.EngineMetrics, error) {
	s.interactionMu.Lock()
	closed := s.interactionClosed
	eng := s.interactionEng
	s.interactionMu.Unlock()
	if closed {
		return interaction.EngineMetrics{}, interaction.ErrClosed
	}
	if eng == nil {
		return interaction.EngineMetrics{}, nil
	}
	return eng.Metrics(), nil
}

// ActionToolHost 返回供后续 MCP 与套件工具层接入的受限动作宿主入口。
// 该入口共享当前工作空间的持久 Engine 与真实 GoalContextProvider，但绝不提供受信审批或授权控制权。
func (s *Service) ActionToolHost() (*ActionToolHost, error) {
	if s.isClosed() {
		return nil, interaction.ErrClosed
	}
	return &ActionToolHost{svc: s}, nil
}

// WorkspaceID 返回绑定的工作空间标识。
func (h *ActionToolHost) WorkspaceID() string {
	if h == nil || h.svc == nil {
		return ""
	}
	return h.svc.boardWorkspaceID()
}

// InstanceID 返回当前后台实例标识。
func (h *ActionToolHost) InstanceID() string {
	if h == nil || h.svc == nil {
		return ""
	}
	return h.svc.InstanceID()
}

// ListDrivers 返回当前已登记驱动的只读状态清单；无驱动时返回空列表而不报错。
func (h *ActionToolHost) ListDrivers() []interaction.DriverStatus {
	if h == nil || h.svc == nil {
		return []interaction.DriverStatus{}
	}
	if ro, _ := h.svc.isInteractionReadOnly(); ro {
		return []interaction.DriverStatus{}
	}
	h.svc.ensureBuiltinDriversProvisioned(h.svc.interactionCtx)
	h.svc.interactionMu.Lock()
	eng := h.svc.interactionEng
	h.svc.interactionMu.Unlock()
	if eng != nil {
		_ = h.svc.registerBuiltinDriversIfNeeded(eng)
		return eng.ListDrivers()
	}
	if statuses := h.svc.provisionedBuiltinDriverStatuses(); len(statuses) > 0 {
		return statuses
	}
	return []interaction.DriverStatus{}
}

// Propose 由非受信工具调用方提交并冻结结构化动作提案；绝不调用驱动执行，也不自我批准。
func (h *ActionToolHost) Propose(ctx context.Context, caller ActionToolCaller, in ActionToolProposeInput) (interaction.Proposal, error) {
	if h == nil || h.svc == nil {
		return interaction.Proposal{}, interaction.ErrClosed
	}
	if prob := h.svc.guardInteractionWritable(); prob != nil {
		return interaction.Proposal{}, fmt.Errorf("%w: %s", interaction.ErrForbidden, prob.Message)
	}
	if in.GoalRevision == 0 {
		return interaction.Proposal{}, fmt.Errorf("%w: goal_revision 必须大于 0", interaction.ErrInvalidInput)
	}
	goal, err := h.svc.verifyGoalExists(in.GoalID)
	if err != nil {
		return interaction.Proposal{}, err
	}
	eng, err := h.svc.ensureInteractionEngine()
	if err != nil {
		return interaction.Proposal{}, err
	}
	goalID := strings.TrimSpace(in.GoalID)
	driverID := strings.TrimSpace(in.DriverID)
	driverVersion := strings.TrimSpace(in.DriverVersion)
	target := in.Target
	params := in.Params
	expected := in.Expected
	var deliveryBinding *interaction.DeliveryBinding
	if in.DeliveryVerify != nil {
		normReq, nErr := normalizeDeliveryVerifyRequest(in.DeliveryVerify)
		if nErr != nil {
			return interaction.Proposal{}, nErr
		}
		resolved, rErr := h.svc.resolveDeliveryVerifyProposal(
			ctx, eng, goal, in.GoalRevision, driverID, driverVersion,
			target, in.Control, in.Action, params, expected, normReq,
		)
		if rErr != nil {
			return interaction.Proposal{}, rErr
		}
		target = resolved.Target
		params = resolved.Params
		expected = resolved.Expected
		deliveryBinding = resolved.Delivery
	}
	target, err = h.svc.validateDriverProposalInput(ctx, eng, goal, in.GoalRevision, driverID, driverVersion, target, in.Action, params)
	if err != nil {
		return interaction.Proposal{}, err
	}
	return eng.Propose(ctx, interaction.ProposeRequest{
		Caller:        h.svc.toolInteractionCaller(caller),
		GoalID:        goalID,
		GoalRevision:  strconv.FormatUint(in.GoalRevision, 10),
		Subject:       h.svc.interactionSubject(),
		ProjectID:     h.svc.boardWorkspaceID(),
		RunID:         strings.TrimSpace(in.RunID),
		StepID:        strings.TrimSpace(in.StepID),
		DriverID:      driverID,
		DriverVersion: driverVersion,
		Target:        target,
		Control:       in.Control,
		Action:        in.Action,
		Params:        params,
		Expected:      expected,
		Delivery:      deliveryBinding,
		TTL:           in.TTL,
	})
}

// GetProposal 按目标隔离读取已冻结提案（不含输入明文）。
func (h *ActionToolHost) GetProposal(ctx context.Context, caller ActionToolCaller, goalID, proposalID string) (interaction.Proposal, error) {
	if h == nil || h.svc == nil {
		return interaction.Proposal{}, interaction.ErrClosed
	}
	if _, err := h.svc.verifyGoalExists(goalID); err != nil {
		return interaction.Proposal{}, err
	}
	eng, err := h.svc.ensureInteractionEngine()
	if err != nil {
		return interaction.Proposal{}, err
	}
	return eng.GetProposal(ctx, h.svc.toolInteractionCaller(caller), strings.TrimSpace(goalID), strings.TrimSpace(proposalID))
}

// ListProposals 按目标隔离查询提案列表（不含输入明文）。
func (h *ActionToolHost) ListProposals(ctx context.Context, caller ActionToolCaller, filter interaction.ListProposalsFilter) ([]interaction.Proposal, error) {
	if h == nil || h.svc == nil {
		return nil, interaction.ErrClosed
	}
	if _, err := h.svc.verifyGoalExists(filter.GoalID); err != nil {
		return nil, err
	}
	eng, err := h.svc.ensureInteractionEngine()
	if err != nil {
		return nil, err
	}
	filter.GoalID = strings.TrimSpace(filter.GoalID)
	return eng.ListProposals(ctx, h.svc.toolInteractionCaller(caller), filter)
}

// ListGrants 按目标隔离查询当前授权只读状态。
func (h *ActionToolHost) ListGrants(ctx context.Context, caller ActionToolCaller, goalID string) ([]interaction.Grant, error) {
	if h == nil || h.svc == nil {
		return nil, interaction.ErrClosed
	}
	if _, err := h.svc.verifyGoalExists(goalID); err != nil {
		return nil, err
	}
	eng, err := h.svc.ensureInteractionEngine()
	if err != nil {
		return nil, err
	}
	gid := strings.TrimSpace(goalID)
	h.svc.invalidateStaleDesktopGrants(ctx, eng, gid)
	return eng.ListGrants(ctx, h.svc.toolInteractionCaller(caller), gid)
}

// GetModelReceipt 按目标与回执编号返回专供模型/MCP 的最小安全回执视图（不含截图字节、路径或明文）。
func (h *ActionToolHost) GetModelReceipt(ctx context.Context, caller ActionToolCaller, goalID, receiptID string) (interaction.ModelReceipt, error) {
	if h == nil || h.svc == nil {
		return interaction.ModelReceipt{}, interaction.ErrClosed
	}
	if _, err := h.svc.verifyGoalExists(goalID); err != nil {
		return interaction.ModelReceipt{}, err
	}
	eng, err := h.svc.ensureInteractionEngine()
	if err != nil {
		return interaction.ModelReceipt{}, err
	}
	return eng.GetModelReceipt(ctx, h.svc.toolInteractionCaller(caller), strings.TrimSpace(goalID), strings.TrimSpace(receiptID))
}

// GetModelReceiptByProposal 按目标与提案编号返回最小安全回执视图。
func (h *ActionToolHost) GetModelReceiptByProposal(ctx context.Context, caller ActionToolCaller, goalID, proposalID string) (interaction.ModelReceipt, error) {
	if h == nil || h.svc == nil {
		return interaction.ModelReceipt{}, interaction.ErrClosed
	}
	if _, err := h.svc.verifyGoalExists(goalID); err != nil {
		return interaction.ModelReceipt{}, err
	}
	eng, err := h.svc.ensureInteractionEngine()
	if err != nil {
		return interaction.ModelReceipt{}, err
	}
	c := h.svc.toolInteractionCaller(caller)
	rec, err := eng.GetReceiptByProposal(ctx, c, strings.TrimSpace(goalID), strings.TrimSpace(proposalID))
	if err != nil {
		return interaction.ModelReceipt{}, err
	}
	return toModelReceipt(rec), nil
}

// ListModelReceipts 按目标隔离查询最小安全回执列表。
func (h *ActionToolHost) ListModelReceipts(ctx context.Context, caller ActionToolCaller, filter interaction.ListReceiptsFilter) ([]interaction.ModelReceipt, error) {
	if h == nil || h.svc == nil {
		return nil, interaction.ErrClosed
	}
	if _, err := h.svc.verifyGoalExists(filter.GoalID); err != nil {
		return nil, err
	}
	eng, err := h.svc.ensureInteractionEngine()
	if err != nil {
		return nil, err
	}
	filter.GoalID = strings.TrimSpace(filter.GoalID)
	recs, err := eng.ListReceipts(ctx, h.svc.toolInteractionCaller(caller), filter)
	if err != nil {
		return nil, err
	}
	out := make([]interaction.ModelReceipt, 0, len(recs))
	for _, r := range recs {
		out = append(out, toModelReceipt(r))
	}
	return out, nil
}

func toModelReceipt(r interaction.Receipt) interaction.ModelReceipt {
	evIDs := make([]string, 0, len(r.BeforeEvidence)+len(r.AfterEvidence))
	for _, ev := range r.BeforeEvidence {
		evIDs = append(evIDs, ev.EvidenceID)
	}
	for _, ev := range r.AfterEvidence {
		evIDs = append(evIDs, ev.EvidenceID)
	}
	return interaction.ModelReceipt{
		ReceiptID:        r.ReceiptID,
		ProposalID:       r.ProposalID,
		GoalID:           r.GoalID,
		GoalRevision:     r.GoalRevision,
		RunID:            r.RunID,
		StepID:           r.StepID,
		DriverID:         r.DriverID,
		DriverVersion:    r.DriverVersion,
		Action:           r.Action,
		ParamsDigest:     r.ParamsDigest,
		ParamsSummary:    r.ParamsSummary,
		Delivery:         r.Delivery,
		Status:           r.Status,
		EffectStatus:     r.EffectStatus,
		StopState:        r.StopState,
		StopReason:       r.StopReason,
		NeedsReconcile:   r.NeedsReconcile,
		RollbackPromised: r.RollbackPromised,
		Summary:          r.Summary,
		ErrorCode:        r.ErrorCode,
		Assertions:       r.Assertions,
		EvidenceIDs:      evIDs,
		StartedAt:        r.StartedAt,
		FinishedAt:       r.FinishedAt,
	}
}

func (s *Service) verifyGoalExists(goalID string) (goalbook.Goal, error) {
	gid := strings.TrimSpace(goalID)
	if gid == "" {
		return goalbook.Goal{}, fmt.Errorf("%w: goal_id 不能为空", interaction.ErrInvalidInput)
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return goalbook.Goal{}, interaction.ErrClosed
	}
	g, err := st.GetGoal(gid)
	if err != nil {
		if errors.Is(err, goalbook.ErrNotFound) {
			return goalbook.Goal{}, interaction.ErrNotFound
		}
		return goalbook.Goal{}, err
	}
	return g, nil
}

func (s *Service) lookupInteractionGoal(goalID string) (goalbook.Goal, *uiprotocol.Problem) {
	gid := strings.TrimSpace(goalID)
	if gid == "" {
		return goalbook.Goal{}, problem(uiprotocol.CodeInvalidArgument, "goal_id 必填。", false)
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return goalbook.Goal{}, prob
	}
	g, err := st.GetGoal(gid)
	if err != nil {
		return goalbook.Goal{}, boardProblem(err)
	}
	return g, nil
}

// interactionCapabilities 构造当前后台受控动作引擎的能力快照；无驱动时仍可查询能力且不触碰磁盘。
func (s *Service) interactionCapabilities() uiprotocol.InteractionCapabilities {
	base := uiprotocol.InteractionCapabilities{
		Drivers:          []uiprotocol.InteractionDriverStatus{},
		SupportedScopes:  append([]string(nil), supportedInteractionScopes...),
		SupportedActions: append([]string(nil), supportedInteractionActions...),
	}
	if ro, reason := s.isInteractionReadOnly(); ro {
		base.Reason = reason
		return base
	}
	s.ensureBuiltinDriversProvisioned(s.interactionCtx)
	s.interactionMu.Lock()
	closed := s.interactionClosed
	eng := s.interactionEng
	s.interactionMu.Unlock()
	if closed {
		base.Reason = "后台动作引擎已关闭。"
		return base
	}
	base.Available = true
	var rawDrivers []interaction.DriverStatus
	if eng != nil {
		_ = s.registerBuiltinDriversIfNeeded(eng)
		rawDrivers = eng.ListDrivers()
	} else {
		rawDrivers = s.provisionedBuiltinDriverStatuses()
	}
	if len(rawDrivers) > 0 {
		base.Drivers = make([]uiprotocol.InteractionDriverStatus, 0, len(rawDrivers))
		for _, d := range rawDrivers {
			proj := fromInteractionDriver(d)
			base.Drivers = append(base.Drivers, proj)
			if proj.Enabled && proj.Available {
				base.EnabledCount++
			}
		}
		base.DriverCount = len(base.Drivers)
	}
	if base.EnabledCount > 0 {
		base.ExecutionAvailable = true
	}
	base.Reason = s.builtinDriverGapSummary(base.EnabledCount)
	return base
}

// --- 审批后异步脱离 HTTP 的受控执行派发 ---

func (s *Service) dispatchApprovedExecution(eng *interaction.Engine, goalID, proposalID, clientID string) bool {
	s.interactionMu.Lock()
	if s.interactionClosed || s.interactionEng != eng || s.interactionCtx == nil {
		s.interactionMu.Unlock()
		return false
	}
	bgCtx := s.interactionCtx
	s.interactionWg.Add(1)
	s.interactionMu.Unlock()

	go func() {
		defer s.interactionWg.Done()
		_, err := eng.ExecuteApproved(bgCtx, interaction.ExecuteApprovedRequest{
			Caller: interaction.Caller{
				Role:     interaction.CallerHost,
				Subject:  "backend-host:" + s.instanceID,
				ClientID: clientID,
			},
			GoalID:     goalID,
			ProposalID: proposalID,
		})
		if err != nil && !errors.Is(err, interaction.ErrClosed) && !errors.Is(err, context.Canceled) {
			s.logger.Warn("受控动作后台执行未正常完成",
				"goal_id", goalID,
				"proposal_id", proposalID,
				"reason", interactionProblem(bgCtx, err).Code)
		}
	}()
	return true
}

// --- 写命令幂等重放缓存（仅保存请求哈希与脱敏输出，绝不保存输入明文） ---

type interactionCmdEntry struct {
	hash      string
	createdAt time.Time
	done      chan struct{}
	result    any
	ok        bool
}

type interactionCommandCache struct {
	mu             sync.Mutex
	entries        map[string]*interactionCmdEntry
	consumedOffers map[string]actionOfferReceipt
	consumedByCmd  map[string]string
	drivers        *interactionDriverHost
}

func newInteractionCommandCache() *interactionCommandCache {
	return &interactionCommandCache{
		entries:        map[string]*interactionCmdEntry{},
		consumedOffers: map[string]actionOfferReceipt{},
		consumedByCmd:  map[string]string{},
	}
}

func (c *interactionCommandCache) lookupConsumedOffer(offerID, cmdID string) (actionOfferReceipt, bool) {
	if c == nil {
		return actionOfferReceipt{}, false
	}
	oid := strings.TrimSpace(offerID)
	cid := strings.TrimSpace(cmdID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if oid != "" {
		if rec, ok := c.consumedOffers[oid]; ok {
			return rec, true
		}
	}
	if cid != "" {
		if mappedOfferID, ok := c.consumedByCmd[cid]; ok {
			if rec, ok2 := c.consumedOffers[mappedOfferID]; ok2 {
				return rec, true
			}
		}
	}
	return actionOfferReceipt{}, false
}

func (c *interactionCommandCache) recordConsumedOffer(rec actionOfferReceipt) {
	if c == nil || strings.TrimSpace(rec.OfferID) == "" || strings.TrimSpace(rec.CommandID) == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.consumedOffers[rec.OfferID]; !exists && len(c.consumedOffers) >= actionOfferReceiptMaxEntries {
		evictOldestActionOfferReceipt(c.consumedOffers, c.consumedByCmd)
	}
	c.consumedOffers[rec.OfferID] = rec
	c.consumedByCmd[rec.CommandID] = rec.OfferID
}

func hashInteractionCommand(funcName string, args any) (string, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(funcName + "\x00" + string(raw)))
	return hex.EncodeToString(sum[:]), nil
}

// runInteractionCommand 复用统一实例校验、工作区校验、command_id 格式校验与幂等重放保护。
// 仅提交成功的脱敏结果进入缓存，失败命令不占位；重放命中时返回原结果并跳过副作用与二次派发。
func runInteractionCommand[Out any](
	s *Service,
	ctx context.Context,
	funcName string,
	meta uiprotocol.InteractionCommandMeta,
	fingerprint any,
	markReplayed func(Out) Out,
	exec func() (Out, *uiprotocol.Problem),
) (Out, *uiprotocol.Problem) {
	var zero Out
	if prob := guardInstance(s.instanceID, meta.ExpectedBackendInstanceID); prob != nil {
		return zero, prob
	}
	cmdID := strings.TrimSpace(meta.CommandID)
	if !taskCommandPattern.MatchString(cmdID) {
		return zero, problem(uiprotocol.CodeInvalidArgument, "command_id 必须是 1 到 64 字节的字母、数字、. _ : -，且以字母或数字开头。", false)
	}
	if _, prob := validateExpectedWorkspaceID(meta.ExpectedWorkspaceID, s.workspaceIdentity()); prob != nil {
		return zero, prob
	}
	if prob := s.guardInteractionWritable(); prob != nil {
		return zero, prob
	}
	reqHash, err := hashInteractionCommand(funcName, fingerprint)
	if err != nil {
		return zero, problem(uiprotocol.CodeInternal, "请求摘要计算失败。", false)
	}

	cache := s.interactionCmds
	for {
		cache.mu.Lock()
		if existing, ok := cache.entries[cmdID]; ok {
			if existing.hash != reqHash {
				cache.mu.Unlock()
				return zero, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同请求，未重新执行。", false)
			}
			done := existing.done
			cache.mu.Unlock()
			select {
			case <-done:
			case <-ctx.Done():
				return zero, mapError(ctx, ctx.Err(), "请求已取消。")
			}
			cache.mu.Lock()
			okDone := existing.ok
			res := existing.result
			cache.mu.Unlock()
			if okDone {
				if typed, ok := res.(Out); ok {
					return markReplayed(typed), nil
				}
			}
			// 先前同 command_id 请求执行失败未占位，继续重新尝试。
			continue
		}
		if len(cache.entries) >= maxInteractionCommandCache {
			evictOldestInteractionCmd(cache.entries)
		}
		entry := &interactionCmdEntry{
			hash:      reqHash,
			createdAt: time.Now(),
			done:      make(chan struct{}),
		}
		cache.entries[cmdID] = entry
		cache.mu.Unlock()

		out, prob := exec()
		cache.mu.Lock()
		if prob == nil {
			entry.result = out
			entry.ok = true
		} else {
			delete(cache.entries, cmdID)
		}
		close(entry.done)
		cache.mu.Unlock()
		return out, prob
	}
}

func evictOldestInteractionCmd(entries map[string]*interactionCmdEntry) {
	oldestKey := ""
	var oldest time.Time
	for k, v := range entries {
		select {
		case <-v.done:
		default:
			continue
		}
		if oldestKey == "" || v.createdAt.Before(oldest) {
			oldestKey, oldest = k, v.createdAt
		}
	}
	if oldestKey != "" {
		delete(entries, oldestKey)
	}
}

// --- 两端统一 RPC 处理器 ---

func (s *Service) interactionGet(ctx context.Context, args uiprotocol.InteractionGetArgs) (uiprotocol.InteractionGetOut, *uiprotocol.Problem) {
	wsIdentity := s.workspaceIdentity()
	if _, prob := validateExpectedWorkspaceID(args.ExpectedWorkspaceID, wsIdentity); prob != nil {
		return uiprotocol.InteractionGetOut{}, prob
	}
	goalID := strings.TrimSpace(args.GoalID)
	proposalID := strings.TrimSpace(args.ProposalID)
	receiptID := strings.TrimSpace(args.ReceiptID)
	deliveryID := strings.TrimSpace(args.DeliveryID)
	deliveryVersion := args.DeliveryVersion
	if deliveryVersion < 0 {
		return uiprotocol.InteractionGetOut{}, problem(uiprotocol.CodeInvalidArgument, "delivery_version 不能为负数。", false)
	}

	if ro, roReason := s.isInteractionReadOnly(); ro {
		if goalID != "" || proposalID != "" || receiptID != "" || deliveryID != "" || deliveryVersion > 0 || args.IncludeDeliveryVerifications {
			return uiprotocol.InteractionGetOut{}, problem(uiprotocol.CodeInvalidState, roReason, false)
		}
		caps := s.interactionCapabilities()
		return uiprotocol.InteractionGetOut{
			Workspace:    &wsIdentity,
			Subject:      s.interactionSubject(),
			Capabilities: caps,
			Drivers:      caps.Drivers,
		}, nil
	}

	if goalID == "" {
		if args.ExpectedGoalRevision != 0 || proposalID != "" || receiptID != "" || deliveryID != "" || deliveryVersion > 0 || args.IncludeDeliveryVerifications || len(args.ProposalStatuses) > 0 || args.IncludeAudit {
			return uiprotocol.InteractionGetOut{}, problem(uiprotocol.CodeInvalidArgument, "查询目标许可、提案、回执、交付验证或审计时必须提供 goal_id。", false)
		}
		caps := s.interactionCapabilities()
		return uiprotocol.InteractionGetOut{
			Workspace:    &wsIdentity,
			Subject:      s.interactionSubject(),
			Capabilities: caps,
			Drivers:      caps.Drivers,
		}, nil
	}

	goal, prob := s.lookupInteractionGoal(goalID)
	if prob != nil {
		return uiprotocol.InteractionGetOut{}, prob
	}
	if args.ExpectedGoalRevision != 0 && goal.Revision != args.ExpectedGoalRevision {
		return uiprotocol.InteractionGetOut{}, problem(uiprotocol.CodeRevisionMismatch, "目标修订已变更，请刷新后重试。", false)
	}
	if args.Limit < 0 || args.Limit > 200 {
		return uiprotocol.InteractionGetOut{}, problem(uiprotocol.CodeInvalidArgument, "limit 必须在 0 到 200 之间。", false)
	}
	statuses := make([]interaction.ProposalStatus, 0, len(args.ProposalStatuses))
	for _, rawSt := range args.ProposalStatuses {
		st := strings.TrimSpace(rawSt)
		if st == "" {
			return uiprotocol.InteractionGetOut{}, problem(uiprotocol.CodeInvalidArgument, "proposal_statuses 不能包含空项。", false)
		}
		statuses = append(statuses, interaction.ProposalStatus(st))
	}

	eng, prob := s.openInteractionEngine()
	if prob != nil {
		return uiprotocol.InteractionGetOut{}, prob
	}
	s.invalidateStaleDesktopGrants(ctx, eng, goal.ID)
	caller := s.userInteractionCaller(ctx)

	grants, err := eng.ListGrants(ctx, caller, goal.ID)
	if err != nil {
		return uiprotocol.InteractionGetOut{}, interactionProblem(ctx, err)
	}

	var proposals []interaction.Proposal
	if proposalID != "" {
		p, err := eng.GetProposal(ctx, caller, goal.ID, proposalID)
		if err != nil {
			return uiprotocol.InteractionGetOut{}, interactionProblem(ctx, err)
		}
		proposals = []interaction.Proposal{p}
	} else {
		proposals, err = eng.ListProposals(ctx, caller, interaction.ListProposalsFilter{
			GoalID:          goal.ID,
			Statuses:        statuses,
			DeliveryID:      deliveryID,
			DeliveryVersion: deliveryVersion,
			Limit:           args.Limit,
		})
		if err != nil {
			return uiprotocol.InteractionGetOut{}, interactionProblem(ctx, err)
		}
	}

	var receipts []interaction.Receipt
	if receiptID != "" {
		r, err := eng.GetReceipt(ctx, caller, goal.ID, receiptID)
		if err != nil {
			return uiprotocol.InteractionGetOut{}, interactionProblem(ctx, err)
		}
		receipts = []interaction.Receipt{r}
	} else {
		receipts, err = eng.ListReceipts(ctx, caller, interaction.ListReceiptsFilter{
			GoalID:          goal.ID,
			ProposalID:      proposalID,
			DeliveryID:      deliveryID,
			DeliveryVersion: deliveryVersion,
			Limit:           args.Limit,
		})
		if err != nil {
			return uiprotocol.InteractionGetOut{}, interactionProblem(ctx, err)
		}
	}

	var deliveryVerifications []uiprotocol.InteractionDeliveryVerification
	if args.IncludeDeliveryVerifications || deliveryID != "" || deliveryVersion > 0 || len(goal.Deliveries) > 0 {
		var verErr error
		deliveryVerifications, verErr = s.loadDeliveryVerificationsForGoal(ctx, eng, caller, goal, deliveryID, deliveryVersion)
		if verErr != nil {
			return uiprotocol.InteractionGetOut{}, interactionProblem(ctx, verErr)
		}
	}

	var auditOut []uiprotocol.InteractionAuditEvent
	if args.IncludeAudit {
		events, err := eng.ListAuditEvents(ctx, caller, interaction.ListAuditFilter{
			GoalID:     goal.ID,
			ProposalID: proposalID,
			Limit:      args.Limit,
		})
		if err != nil {
			return uiprotocol.InteractionGetOut{}, interactionProblem(ctx, err)
		}
		auditOut = make([]uiprotocol.InteractionAuditEvent, 0, len(events))
		for _, ev := range events {
			auditOut = append(auditOut, fromInteractionAuditEvent(ev))
		}
	}

	caps := s.interactionCapabilities()
	grantsOut := make([]uiprotocol.InteractionGrant, 0, len(grants))
	for _, g := range grants {
		grantsOut = append(grantsOut, fromInteractionGrant(g))
	}
	propsOut := make([]uiprotocol.InteractionProposal, 0, len(proposals))
	for _, p := range proposals {
		propsOut = append(propsOut, fromInteractionProposal(p))
	}
	recsOut := make([]uiprotocol.InteractionReceipt, 0, len(receipts))
	for _, r := range receipts {
		recsOut = append(recsOut, fromInteractionReceipt(r))
	}

	return uiprotocol.InteractionGetOut{
		Workspace:             &wsIdentity,
		Subject:               s.interactionSubject(),
		Capabilities:          caps,
		GoalID:                goal.ID,
		GoalRevision:          goal.Revision,
		GoalStatus:            string(goal.Status),
		Drivers:               caps.Drivers,
		BoundTargets:          s.activeBoundTargetsForGoal(goal, grants),
		Grants:                grantsOut,
		Proposals:             propsOut,
		Receipts:              recsOut,
		AuditEvents:           auditOut,
		DeliveryVerifications: deliveryVerifications,
	}, nil
}

func (s *Service) interactionGrant(ctx context.Context, args uiprotocol.InteractionGrantArgs) (uiprotocol.InteractionGrantOut, *uiprotocol.Problem) {
	fp := struct {
		GoalID         string                                       `json:"goal_id"`
		ExpectedRev    uint64                                       `json:"expected_goal_revision"`
		DriverID       string                                       `json:"driver_id"`
		DriverVersion  string                                       `json:"driver_version,omitempty"`
		Scopes         []string                                     `json:"scopes"`
		Targets        []uiprotocol.InteractionTargetScopeRule      `json:"allowed_targets"`
		TTLSeconds     int                                          `json:"ttl_seconds"`
		DeliveryVerify *uiprotocol.InteractionDeliveryVerifyRequest `json:"delivery_verify,omitempty"`
	}{
		GoalID:         strings.TrimSpace(args.GoalID),
		ExpectedRev:    args.ExpectedGoalRevision,
		DriverID:       strings.TrimSpace(args.DriverID),
		DriverVersion:  strings.TrimSpace(args.DriverVersion),
		Scopes:         args.Scopes,
		Targets:        args.AllowedTargets,
		TTLSeconds:     args.TTLSeconds,
		DeliveryVerify: args.DeliveryVerify,
	}
	return runInteractionCommand(s, ctx, uiprotocol.FuncInteractionGrant, args.InteractionCommandMeta, fp,
		func(out uiprotocol.InteractionGrantOut) uiprotocol.InteractionGrantOut {
			out.Replayed = true
			return out
		},
		func() (uiprotocol.InteractionGrantOut, *uiprotocol.Problem) {
			if args.ExpectedGoalRevision == 0 {
				return uiprotocol.InteractionGrantOut{}, problem(uiprotocol.CodeInvalidArgument, "expected_goal_revision 必须大于 0。", false)
			}
			if args.TTLSeconds <= 0 {
				return uiprotocol.InteractionGrantOut{}, problem(uiprotocol.CodeInvalidArgument, "ttl_seconds 必须大于 0。", false)
			}
			goal, prob := s.lookupInteractionGoal(args.GoalID)
			if prob != nil {
				return uiprotocol.InteractionGrantOut{}, prob
			}
			eng, prob := s.openInteractionEngine()
			if prob != nil {
				return uiprotocol.InteractionGrantOut{}, prob
			}
			s.invalidateStaleDesktopGrants(ctx, eng, goal.ID)
			caller := s.userInteractionCaller(ctx)
			driverID := strings.TrimSpace(args.DriverID)
			scopes := toInteractionScopes(args.Scopes)
			rules := toInteractionScopeRules(args.AllowedTargets)
			if args.DeliveryVerify != nil {
				resolvedRules, err := s.resolveDeliveryVerifyGrant(
					ctx, goal, args.ExpectedGoalRevision, driverID, scopes, args.AllowedTargets, args.DeliveryVerify,
				)
				if err != nil {
					return uiprotocol.InteractionGrantOut{}, interactionProblem(ctx, err)
				}
				rules = resolvedRules
			}
			preparedRules, commitDriver, rollbackDriver, prepErr := s.prepareDriverGrant(
				ctx, eng, goal, args.ExpectedGoalRevision, caller, driverID, scopes, rules,
			)
			if prepErr != nil {
				return uiprotocol.InteractionGrantOut{}, interactionProblem(ctx, prepErr)
			}
			grant, err := eng.GrantScope(ctx, interaction.GrantRequest{
				Caller:         caller,
				GoalID:         goal.ID,
				GoalRevision:   strconv.FormatUint(args.ExpectedGoalRevision, 10),
				ProjectID:      s.boardWorkspaceID(),
				Subject:        s.interactionSubject(),
				DriverID:       driverID,
				DriverVersion:  strings.TrimSpace(args.DriverVersion),
				Scopes:         scopes,
				AllowedTargets: preparedRules,
				TTL:            time.Duration(args.TTLSeconds) * time.Second,
			})
			if err != nil {
				rollbackDriver()
				return uiprotocol.InteractionGrantOut{}, interactionProblem(ctx, err)
			}
			commitDriver(grant)
			return uiprotocol.InteractionGrantOut{
				CommandID: strings.TrimSpace(args.CommandID),
				Grant:     fromInteractionGrant(grant),
			}, nil
		},
	)
}

func (s *Service) interactionRevoke(ctx context.Context, args uiprotocol.InteractionRevokeArgs) (uiprotocol.InteractionGrantOut, *uiprotocol.Problem) {
	fp := struct {
		GoalID  string `json:"goal_id"`
		GrantID string `json:"grant_id"`
		Reason  string `json:"reason,omitempty"`
	}{
		GoalID:  strings.TrimSpace(args.GoalID),
		GrantID: strings.TrimSpace(args.GrantID),
		Reason:  strings.TrimSpace(args.Reason),
	}
	return runInteractionCommand(s, ctx, uiprotocol.FuncInteractionRevoke, args.InteractionCommandMeta, fp,
		func(out uiprotocol.InteractionGrantOut) uiprotocol.InteractionGrantOut {
			out.Replayed = true
			return out
		},
		func() (uiprotocol.InteractionGrantOut, *uiprotocol.Problem) {
			goal, prob := s.lookupInteractionGoal(args.GoalID)
			if prob != nil {
				return uiprotocol.InteractionGrantOut{}, prob
			}
			eng, prob := s.openInteractionEngine()
			if prob != nil {
				return uiprotocol.InteractionGrantOut{}, prob
			}
			grant, err := eng.RevokeGrant(ctx, interaction.RevokeGrantRequest{
				Caller:  s.userInteractionCaller(ctx),
				GoalID:  goal.ID,
				GrantID: strings.TrimSpace(args.GrantID),
				Reason:  args.Reason,
			})
			if err != nil {
				return uiprotocol.InteractionGrantOut{}, interactionProblem(ctx, err)
			}
			s.onDriverGrantRevoked(ctx, eng, grant, args.Reason)
			return uiprotocol.InteractionGrantOut{
				CommandID: strings.TrimSpace(args.CommandID),
				Grant:     fromInteractionGrant(grant),
			}, nil
		},
	)
}

func (s *Service) interactionPropose(ctx context.Context, args uiprotocol.InteractionProposeArgs) (uiprotocol.InteractionProposeOut, *uiprotocol.Problem) {
	cmdID := strings.TrimSpace(args.CommandID)
	goalID := strings.TrimSpace(args.GoalID)
	rawRunID := strings.TrimSpace(args.RunID)
	runID := rawRunID
	if runID == "" {
		runID = "ui-run-" + shortHash("", cmdID+":"+goalID, 8)
	}
	rawStepID := strings.TrimSpace(args.StepID)
	stepID := rawStepID
	if stepID == "" {
		stepID = "ui-step-1"
	}
	driverID := strings.TrimSpace(args.DriverID)
	driverVersion := strings.TrimSpace(args.DriverVersion)
	actionStr := strings.TrimSpace(args.Action)
	action := interaction.ActionKind(actionStr)
	params := toInteractionParams(args.Params)
	control := toInteractionControl(args.Control)
	paramsDigest := computeInteractionActionParamsDigest(action, control.ControlID, params)
	offerRef := normalizeActionOfferRef(args.ActionOffer)
	var deliveryVerifyReq *uiprotocol.InteractionDeliveryVerifyRequest
	if args.DeliveryVerify != nil {
		cp := *args.DeliveryVerify
		cp.Mode = strings.TrimSpace(cp.Mode)
		cp.DeliveryID = strings.TrimSpace(cp.DeliveryID)
		cp.PreviewPath = strings.TrimSpace(cp.PreviewPath)
		deliveryVerifyReq = &cp
	}

	fp := struct {
		GoalID         string                                       `json:"goal_id"`
		ExpectedRev    uint64                                       `json:"expected_goal_revision"`
		RunID          string                                       `json:"run_id"`
		StepID         string                                       `json:"step_id"`
		DriverID       string                                       `json:"driver_id"`
		DriverVersion  string                                       `json:"driver_version"`
		Target         uiprotocol.InteractionTargetRef              `json:"target"`
		Control        uiprotocol.InteractionControlRef             `json:"control"`
		Action         string                                       `json:"action"`
		ParamsDigest   string                                       `json:"params_digest"`
		Sensitive      bool                                         `json:"sensitive,omitempty"`
		FullScreen     bool                                         `json:"full_screen,omitempty"`
		Expected       uiprotocol.InteractionExpectedOutcome        `json:"expected"`
		TTLSeconds     int                                          `json:"ttl_seconds,omitempty"`
		ActionOffer    *uiprotocol.ChatActionOfferRef               `json:"action_offer,omitempty"`
		DeliveryVerify *uiprotocol.InteractionDeliveryVerifyRequest `json:"delivery_verify,omitempty"`
	}{
		GoalID:         goalID,
		ExpectedRev:    args.ExpectedGoalRevision,
		RunID:          runID,
		StepID:         stepID,
		DriverID:       driverID,
		DriverVersion:  driverVersion,
		Target:         args.Target,
		Control:        args.Control,
		Action:         actionStr,
		ParamsDigest:   paramsDigest,
		Sensitive:      args.Params.Sensitive,
		FullScreen:     args.Params.FullScreen,
		Expected:       args.Expected,
		TTLSeconds:     args.TTLSeconds,
		ActionOffer:    offerRef,
		DeliveryVerify: deliveryVerifyReq,
	}
	reqDigest, err := hashInteractionCommand(uiprotocol.FuncInteractionPropose, fp)
	if err != nil {
		return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeInternal, "请求摘要计算失败。", false)
	}
	return runInteractionCommand(s, ctx, uiprotocol.FuncInteractionPropose, args.InteractionCommandMeta, fp,
		func(out uiprotocol.InteractionProposeOut) uiprotocol.InteractionProposeOut {
			out.Replayed = true
			return out
		},
		func() (uiprotocol.InteractionProposeOut, *uiprotocol.Problem) {
			if args.ExpectedGoalRevision == 0 {
				return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeInvalidArgument, "expected_goal_revision 必须大于 0。", false)
			}
			if args.TTLSeconds < 0 {
				return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeInvalidArgument, "ttl_seconds 不能为负。", false)
			}
			if goalID == "" {
				return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeInvalidArgument, "goal_id 必填。", false)
			}

			if offerRef == nil {
				// 手工提案保留原路径，但禁止复用已归属于提议消费回执的同一 command_id。
				if _, exists, _, prob := s.lookupActionOfferReceipt("", cmdID); prob != nil {
					return uiprotocol.InteractionProposeOut{}, prob
				} else if exists {
					return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同请求，未重新执行。", false)
				}
			} else {
				if prob := s.validateActionOfferRefStatic(offerRef, goalID); prob != nil {
					return uiprotocol.InteractionProposeOut{}, prob
				}
				unlockOffer := actionOfferLocks.lock(s.actionOfferLockKey(offerRef.OfferID))
				defer unlockOffer()

				// 1. 消费回执核验：同 command_id 同摘要走丢回执重放；换 command_id 或换参数一律拒绝。
				rec, exists, fromDisk, prob := s.lookupActionOfferReceipt(offerRef.OfferID, cmdID)
				if prob != nil {
					return uiprotocol.InteractionProposeOut{}, prob
				}
				if exists {
					if rec.OfferID != offerRef.OfferID {
						return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同请求，未重新执行。", false)
					}
					if rec.CommandID != cmdID {
						return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeConflict, "该受控动作提议已被消费，不能重复创建提案。", false)
					}
					if rec.RequestDigest != reqDigest ||
						rec.WorkspaceID != s.boardWorkspaceID() ||
						rec.BackendInstanceID != s.instanceID ||
						rec.GoalID != goalID ||
						rec.OfferRevision != offerRef.OfferRevision {
						return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeConflict, "同一 command_id 已用于不同请求，未重新执行。", false)
					}
					if !fromDisk {
						if saveProb := s.saveActionOfferReceipt(rec); saveProb != nil {
							return uiprotocol.InteractionProposeOut{}, saveProb
						}
					} else {
						s.interactionCmds.recordConsumedOffer(rec)
					}
					eng, openProb := s.openInteractionEngine()
					if openProb != nil {
						return uiprotocol.InteractionProposeOut{}, openProb
					}
					prop, getErr := eng.GetProposal(ctx, s.userInteractionCaller(ctx), rec.GoalID, rec.ProposalID)
					if getErr != nil {
						return uiprotocol.InteractionProposeOut{}, interactionProblem(ctx, getErr)
					}
					return uiprotocol.InteractionProposeOut{
						CommandID: cmdID,
						Replayed:  true,
						Proposal:  fromInteractionProposal(prop),
					}, nil
				}

				// 2. 依据同一 goal 实时重算当前后台可信投影，校验提议仍有效、已就绪、修订匹配且参数未被篡改。
				if s.chat == nil {
					return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodePlanStale, "受控动作提议已失效或不属于当前后台会话，请重新获取提议或重新确认。", false)
				}
				snap, ok := s.chat.CurrentActionOfferSnapshot(offerRef.ConversationRef, offerRef.CommandID, offerRef.OfferID)
				if !ok {
					return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodePlanStale, "受控动作提议已失效、已被新轮次替换或不属于当前后台会话，请重新获取提议或重新确认。", false)
				}
				proj := s.projectChatActionOffer(ctx, snap, goalID)
				if proj == nil || proj.OfferID != offerRef.OfferID || proj.CommandID != offerRef.CommandID {
					return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodePlanStale, "受控动作提议已失效，请重新获取提议或重新确认。", false)
				}
				if proj.Readiness == uiprotocol.ChatActionOfferStale {
					return uiprotocol.InteractionProposeOut{}, actionOfferNotReadyProblem(proj)
				}
				if !proj.ReadyToPropose || proj.Readiness != uiprotocol.ChatActionOfferReady {
					return uiprotocol.InteractionProposeOut{}, actionOfferNotReadyProblem(proj)
				}
				if proj.BackendInstanceID != s.instanceID || proj.WorkspaceID != s.boardWorkspaceID() {
					return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeBackendChanged, "动作提议所属的后台实例或工作空间与当前实例不一致，请重新获取提议或重新确认。", false)
				}
				if proj.OfferRevision != offerRef.OfferRevision {
					return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeRevisionMismatch, "动作提议修订已变化，请刷新提议后按最新就绪修订提交。", false)
				}
				if proj.GoalID != goalID || proj.GoalRevision != args.ExpectedGoalRevision {
					return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeRevisionMismatch, "动作提议绑定的目标或目标修订与本次提案不一致，请刷新后重试。", false)
				}
				if mismatchProb := verifyActionOfferProposalMatch(args, rawRunID, rawStepID, paramsDigest, proj); mismatchProb != nil {
					return uiprotocol.InteractionProposeOut{}, mismatchProb
				}
			}

			goal, prob := s.lookupInteractionGoal(goalID)
			if prob != nil {
				return uiprotocol.InteractionProposeOut{}, prob
			}
			eng, prob := s.openInteractionEngine()
			if prob != nil {
				return uiprotocol.InteractionProposeOut{}, prob
			}
			proposeTarget := toInteractionTarget(args.Target)
			proposeParams := params
			proposeExpected := toInteractionExpected(args.Expected)
			var deliveryBinding *interaction.DeliveryBinding
			if deliveryVerifyReq != nil {
				if offerRef != nil {
					return uiprotocol.InteractionProposeOut{}, problem(uiprotocol.CodeInvalidArgument, "delivery_verify 与 action_offer 不能同时指定。", false)
				}
				normReq, nErr := normalizeDeliveryVerifyRequest(deliveryVerifyReq)
				if nErr != nil {
					return uiprotocol.InteractionProposeOut{}, interactionProblem(ctx, nErr)
				}
				resolved, rErr := s.resolveDeliveryVerifyProposal(
					ctx, eng, goal, args.ExpectedGoalRevision, driverID, driverVersion,
					proposeTarget, control, action, proposeParams, proposeExpected, normReq,
				)
				if rErr != nil {
					return uiprotocol.InteractionProposeOut{}, interactionProblem(ctx, rErr)
				}
				proposeTarget = resolved.Target
				proposeParams = resolved.Params
				proposeExpected = resolved.Expected
				deliveryBinding = resolved.Delivery
			}
			target, valErr := s.validateDriverProposalInput(ctx, eng, goal, args.ExpectedGoalRevision, driverID, driverVersion, proposeTarget, action, proposeParams)
			if valErr != nil {
				return uiprotocol.InteractionProposeOut{}, interactionProblem(ctx, valErr)
			}
			if offerRef != nil {
				if hook := getTestActionOfferProposeHook(); hook != nil && hook.beforeEnginePropose != nil {
					if err := hook.beforeEnginePropose(cmdID, offerRef.OfferID); err != nil {
						return uiprotocol.InteractionProposeOut{}, interactionProblem(ctx, err)
					}
				}
			}
			prop, err := eng.Propose(ctx, interaction.ProposeRequest{
				Caller:        s.userInteractionCaller(ctx),
				GoalID:        goal.ID,
				GoalRevision:  strconv.FormatUint(args.ExpectedGoalRevision, 10),
				Subject:       s.interactionSubject(),
				ProjectID:     s.boardWorkspaceID(),
				RunID:         runID,
				StepID:        stepID,
				DriverID:      driverID,
				DriverVersion: driverVersion,
				Target:        target,
				Control:       control,
				Action:        action,
				Params:        proposeParams,
				Expected:      proposeExpected,
				Delivery:      deliveryBinding,
				TTL:           time.Duration(args.TTLSeconds) * time.Second,
			})
			if err != nil {
				return uiprotocol.InteractionProposeOut{}, interactionProblem(ctx, err)
			}
			if offerRef != nil {
				rec := actionOfferReceipt{
					CommandID:         cmdID,
					RequestDigest:     reqDigest,
					WorkspaceID:       s.boardWorkspaceID(),
					BackendInstanceID: s.instanceID,
					ConversationRef:   offerRef.ConversationRef,
					OfferCommandID:    offerRef.CommandID,
					OfferID:           offerRef.OfferID,
					OfferRevision:     offerRef.OfferRevision,
					GoalID:            goal.ID,
					GoalRevision:      args.ExpectedGoalRevision,
					ProposalID:        prop.ProposalID,
					ParamsDigest:      prop.ParamsDigest,
					CreatedAtUnix:     s.interactionClockNow().Unix(),
				}
				s.interactionCmds.recordConsumedOffer(rec)
				if s.chat != nil {
					_, _ = s.chat.ConsumeActionOffer(offerRef.ConversationRef, offerRef.CommandID, offerRef.OfferID)
				}
				if saveProb := s.saveActionOfferReceipt(rec); saveProb != nil {
					return uiprotocol.InteractionProposeOut{}, saveProb
				}
			}
			return uiprotocol.InteractionProposeOut{
				CommandID: cmdID,
				Proposal:  fromInteractionProposal(prop),
			}, nil
		},
	)
}

func (s *Service) interactionApprove(ctx context.Context, args uiprotocol.InteractionApproveArgs) (uiprotocol.InteractionDecisionOut, *uiprotocol.Problem) {
	fp := struct {
		GoalID             string `json:"goal_id"`
		ProposalID         string `json:"proposal_id"`
		ExpectedRev        uint64 `json:"expected_goal_revision"`
		PresentationDigest string `json:"presentation_digest"`
		Reason             string `json:"reason,omitempty"`
	}{
		GoalID:             strings.TrimSpace(args.GoalID),
		ProposalID:         strings.TrimSpace(args.ProposalID),
		ExpectedRev:        args.ExpectedGoalRevision,
		PresentationDigest: strings.TrimSpace(args.PresentationDigest),
		Reason:             strings.TrimSpace(args.Reason),
	}
	return runInteractionCommand(s, ctx, uiprotocol.FuncInteractionApprove, args.InteractionCommandMeta, fp,
		func(out uiprotocol.InteractionDecisionOut) uiprotocol.InteractionDecisionOut {
			out.Replayed = true
			return out
		},
		func() (uiprotocol.InteractionDecisionOut, *uiprotocol.Problem) {
			if args.ExpectedGoalRevision == 0 {
				return uiprotocol.InteractionDecisionOut{}, problem(uiprotocol.CodeInvalidArgument, "expected_goal_revision 必须大于 0。", false)
			}
			goal, prob := s.lookupInteractionGoal(args.GoalID)
			if prob != nil {
				return uiprotocol.InteractionDecisionOut{}, prob
			}
			eng, prob := s.openInteractionEngine()
			if prob != nil {
				return uiprotocol.InteractionDecisionOut{}, prob
			}
			s.invalidateStaleDesktopGrants(ctx, eng, goal.ID)
			caller := s.userInteractionCaller(ctx)
			propID := strings.TrimSpace(args.ProposalID)
			if prop, pErr := eng.GetProposal(ctx, caller, goal.ID, propID); pErr == nil && prop.Status == interaction.ProposalPending {
				if strconv.FormatUint(args.ExpectedGoalRevision, 10) == prop.GoalRevision &&
					strings.TrimSpace(args.PresentationDigest) == prop.PresentationDigest {
					if vErr := s.verifyDriverApprovalPreconditions(ctx, eng, goal, prop); vErr != nil {
						return uiprotocol.InteractionDecisionOut{}, interactionProblem(ctx, vErr)
					}
				}
			}
			apr, err := eng.Approve(ctx, interaction.ApproveRequest{
				Caller:             caller,
				GoalID:             goal.ID,
				ProposalID:         propID,
				GoalRevision:       strconv.FormatUint(args.ExpectedGoalRevision, 10),
				PresentationDigest: strings.TrimSpace(args.PresentationDigest),
				Reason:             args.Reason,
			})
			if err != nil {
				return uiprotocol.InteractionDecisionOut{}, interactionProblem(ctx, err)
			}
			// 审批成功后脱离当前短 HTTP 请求在后台执行 ExecuteApproved，重启或断线绝不重放。
			dispatched := s.dispatchApprovedExecution(eng, goal.ID, apr.ProposalID, caller.ClientID)
			return uiprotocol.InteractionDecisionOut{
				CommandID:  strings.TrimSpace(args.CommandID),
				Approval:   fromInteractionApproval(apr),
				Dispatched: dispatched,
			}, nil
		},
	)
}

func (s *Service) interactionReject(ctx context.Context, args uiprotocol.InteractionRejectArgs) (uiprotocol.InteractionDecisionOut, *uiprotocol.Problem) {
	fp := struct {
		GoalID     string `json:"goal_id"`
		ProposalID string `json:"proposal_id"`
		Reason     string `json:"reason,omitempty"`
	}{
		GoalID:     strings.TrimSpace(args.GoalID),
		ProposalID: strings.TrimSpace(args.ProposalID),
		Reason:     strings.TrimSpace(args.Reason),
	}
	return runInteractionCommand(s, ctx, uiprotocol.FuncInteractionReject, args.InteractionCommandMeta, fp,
		func(out uiprotocol.InteractionDecisionOut) uiprotocol.InteractionDecisionOut {
			out.Replayed = true
			return out
		},
		func() (uiprotocol.InteractionDecisionOut, *uiprotocol.Problem) {
			goal, prob := s.lookupInteractionGoal(args.GoalID)
			if prob != nil {
				return uiprotocol.InteractionDecisionOut{}, prob
			}
			eng, prob := s.openInteractionEngine()
			if prob != nil {
				return uiprotocol.InteractionDecisionOut{}, prob
			}
			apr, err := eng.Reject(ctx, interaction.RejectRequest{
				Caller:     s.userInteractionCaller(ctx),
				GoalID:     goal.ID,
				ProposalID: strings.TrimSpace(args.ProposalID),
				Reason:     args.Reason,
			})
			if err != nil {
				return uiprotocol.InteractionDecisionOut{}, interactionProblem(ctx, err)
			}
			return uiprotocol.InteractionDecisionOut{
				CommandID: strings.TrimSpace(args.CommandID),
				Approval:  fromInteractionApproval(apr),
			}, nil
		},
	)
}

func (s *Service) interactionStop(ctx context.Context, args uiprotocol.InteractionStopArgs) (uiprotocol.InteractionStopOut, *uiprotocol.Problem) {
	fp := struct {
		GoalID     string `json:"goal_id"`
		ProposalID string `json:"proposal_id,omitempty"`
		Reason     string `json:"reason,omitempty"`
	}{
		GoalID:     strings.TrimSpace(args.GoalID),
		ProposalID: strings.TrimSpace(args.ProposalID),
		Reason:     strings.TrimSpace(args.Reason),
	}
	return runInteractionCommand(s, ctx, uiprotocol.FuncInteractionStop, args.InteractionCommandMeta, fp,
		func(out uiprotocol.InteractionStopOut) uiprotocol.InteractionStopOut {
			out.Replayed = true
			return out
		},
		func() (uiprotocol.InteractionStopOut, *uiprotocol.Problem) {
			goal, prob := s.lookupInteractionGoal(args.GoalID)
			if prob != nil {
				return uiprotocol.InteractionStopOut{}, prob
			}
			eng, prob := s.openInteractionEngine()
			if prob != nil {
				return uiprotocol.InteractionStopOut{}, prob
			}
			res, err := eng.RequestStop(ctx, interaction.StopRequest{
				Caller:     s.userInteractionCaller(ctx),
				GoalID:     goal.ID,
				ProposalID: strings.TrimSpace(args.ProposalID),
				Reason:     args.Reason,
			})
			if err != nil {
				return uiprotocol.InteractionStopOut{}, interactionProblem(ctx, err)
			}
			if strings.TrimSpace(args.ProposalID) == "" {
				s.onDriverGoalStopped(goal.ID)
			}
			return uiprotocol.InteractionStopOut{
				CommandID: strings.TrimSpace(args.CommandID),
				Stop:      fromInteractionStopResult(res),
			}, nil
		},
	)
}

func (s *Service) interactionReconcile(ctx context.Context, args uiprotocol.InteractionReconcileArgs) (uiprotocol.InteractionReconcileOut, *uiprotocol.Problem) {
	fp := struct {
		GoalID    string `json:"goal_id"`
		ReceiptID string `json:"receipt_id"`
	}{
		GoalID:    strings.TrimSpace(args.GoalID),
		ReceiptID: strings.TrimSpace(args.ReceiptID),
	}
	return runInteractionCommand(s, ctx, uiprotocol.FuncInteractionReconcile, args.InteractionCommandMeta, fp,
		func(out uiprotocol.InteractionReconcileOut) uiprotocol.InteractionReconcileOut {
			out.Replayed = true
			return out
		},
		func() (uiprotocol.InteractionReconcileOut, *uiprotocol.Problem) {
			goal, prob := s.lookupInteractionGoal(args.GoalID)
			if prob != nil {
				return uiprotocol.InteractionReconcileOut{}, prob
			}
			eng, prob := s.openInteractionEngine()
			if prob != nil {
				return uiprotocol.InteractionReconcileOut{}, prob
			}
			rec, err := eng.Reconcile(ctx, interaction.ReconcileRequest{
				Caller:    s.userInteractionCaller(ctx),
				GoalID:    goal.ID,
				ReceiptID: strings.TrimSpace(args.ReceiptID),
			})
			if err != nil {
				return uiprotocol.InteractionReconcileOut{}, interactionProblem(ctx, err)
			}
			return uiprotocol.InteractionReconcileOut{
				CommandID: strings.TrimSpace(args.CommandID),
				Receipt:   fromInteractionReceipt(rec),
			}, nil
		},
	)
}

func (s *Service) interactionEvidence(ctx context.Context, args uiprotocol.InteractionEvidenceArgs) (uiprotocol.InteractionEvidenceOut, *uiprotocol.Problem) {
	wsIdentity := s.workspaceIdentity()
	if _, prob := validateExpectedWorkspaceID(args.ExpectedWorkspaceID, wsIdentity); prob != nil {
		return uiprotocol.InteractionEvidenceOut{}, prob
	}
	if ro, roReason := s.isInteractionReadOnly(); ro {
		return uiprotocol.InteractionEvidenceOut{}, problem(uiprotocol.CodeInvalidState, roReason, false)
	}
	goal, prob := s.lookupInteractionGoal(args.GoalID)
	if prob != nil {
		return uiprotocol.InteractionEvidenceOut{}, prob
	}
	evidenceID := strings.TrimSpace(args.EvidenceID)
	if evidenceID == "" {
		return uiprotocol.InteractionEvidenceOut{}, problem(uiprotocol.CodeInvalidArgument, "evidence_id 必填。", false)
	}
	eng, prob := s.openInteractionEngine()
	if prob != nil {
		return uiprotocol.InteractionEvidenceOut{}, prob
	}
	s.invalidateStaleDesktopGrants(ctx, eng, goal.ID)
	res, err := eng.ReadEvidence(ctx, interaction.ReadEvidenceRequest{
		Caller:     s.userInteractionCaller(ctx),
		GoalID:     goal.ID,
		EvidenceID: evidenceID,
	})
	if err != nil {
		return uiprotocol.InteractionEvidenceOut{}, interactionProblem(ctx, err)
	}
	if len(res.Payload) > maxInteractionEvidenceBytes {
		return uiprotocol.InteractionEvidenceOut{}, problem(uiprotocol.CodeBudgetExceeded, "证据正文超过单次读取上限。", false)
	}

	out := uiprotocol.InteractionEvidenceOut{
		Evidence: fromInteractionEvidenceRef(res.Ref),
	}
	if res.Ref.Kind == interaction.EvidenceObservation && isUTF8TextMediaType(res.Ref.MediaType) && utf8.Valid(res.Payload) {
		out.Encoding = uiprotocol.InteractionEvidenceEncodingUTF8
		out.Text = string(res.Payload)
		out.SafeControls = extractSafeControlsFromObservationJSON(res.Payload)
	} else {
		out.Encoding = uiprotocol.InteractionEvidenceEncodingBase64
		out.ContentBase64 = base64.StdEncoding.EncodeToString(res.Payload)
	}
	return out, nil
}

func extractSafeControlsFromObservationJSON(raw []byte) []uiprotocol.InteractionControlRef {
	if len(raw) == 0 {
		return nil
	}
	var doc struct {
		SafeControls []interaction.ControlRef `json:"safe_controls"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.SafeControls) == 0 {
		return nil
	}
	out := make([]uiprotocol.InteractionControlRef, 0, len(doc.SafeControls))
	for _, c := range doc.SafeControls {
		cid := strings.TrimSpace(c.ControlID)
		if c.Sensitive || cid == "" {
			continue
		}
		out = append(out, uiprotocol.InteractionControlRef{
			ControlID: cid,
			Role:      strings.TrimSpace(c.Role),
			Locator:   strings.TrimSpace(c.Locator),
			Label:     strings.TrimSpace(c.Label),
			Sensitive: false,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func isUTF8TextMediaType(raw string) bool {
	mt, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return strings.HasPrefix(mt, "text/") || mt == "application/json"
}

// --- 稳定错误映射（绝不透传底层路径、凭据或原始错误文本） ---

var interactionProblemTable = []errorProblemRow{
	{interaction.ErrInvalidInput, uiprotocol.CodeInvalidArgument, "受控动作请求参数不合法。", false},
	{interaction.ErrNotFound, uiprotocol.CodeNotFound, "请求的授权、提案、回执或证据不存在。", false},
	{interaction.ErrUntrustedCaller, uiprotocol.CodeAccessDenied, "当前调用方无权执行该受信操作。", false},
	{interaction.ErrForbidden, uiprotocol.CodeAccessDenied, "操作违反安全边界或主体不匹配，已拒绝。", false},
	{interaction.ErrScopeDenied, uiprotocol.CodeAccessDenied, "当前目标缺少执行该动作所需的独立权限作用域。", false},
	{interaction.ErrTargetOutOfScope, uiprotocol.CodeAccessDenied, "目标站点或应用窗口超出当前授权范围。", false},
	{interaction.ErrCrossGoal, uiprotocol.CodeAccessDenied, "禁止跨目标复用授权、提案、回执或读取证据。", false},
	{interaction.ErrSensitiveTargetRejected, uiprotocol.CodeAccessDenied, "拒绝操作敏感控件、敏感明文或全屏截图。", false},
	{interaction.ErrCredentialLeakBlocked, uiprotocol.CodeAccessDenied, "参数或地址疑似包含凭据或密钥，已拦截。", false},
	{interaction.ErrGrantRevoked, uiprotocol.CodeAccessDenied, "关联授权已撤销。", false},
	{interaction.ErrGrantExpired, uiprotocol.CodeAccessDenied, "关联授权已过期。", false},
	{interaction.ErrPermissionRevoked, uiprotocol.CodeAccessDenied, "权限已撤销或失效，无法读取受保护证据或继续操作。", false},
	{interaction.ErrDriverUnavailable, uiprotocol.CodeCapabilityUnavailable, "目标动作驱动未登记或当前不可用。", false},
	{interaction.ErrDriverDisabled, uiprotocol.CodeCapabilityUnavailable, "目标动作驱动已停用。", false},
	{interaction.ErrCapabilityUnsupported, uiprotocol.CodeCapabilityUnavailable, "目标驱动不支持该动作或权限作用域。", false},
	{interaction.ErrDriverMismatch, uiprotocol.CodeRegistrationChanged, "驱动版本或运行实例已变化，原提案已失效，请重新提出。", false},
	{interaction.ErrDriverDisconnected, uiprotocol.CodeDependencyUnavailable, "与受控动作驱动连接中断，结果未知。", true},
	{interaction.ErrProposalExpired, uiprotocol.CodePlanStale, "提案已过期，请重新提出并确认。", false},
	{interaction.ErrProposalRejected, uiprotocol.CodeInvalidState, "提案已被拒绝，不可批准或执行。", false},
	{interaction.ErrProposalCanceled, uiprotocol.CodeInvalidState, "提案已取消或停止。", false},
	{interaction.ErrAlreadyDecided, uiprotocol.CodeInvalidState, "提案已完成审批决定，不能重复操作。", false},
	{interaction.ErrApprovalBindingMismatch, uiprotocol.CodePlanMismatch, "批准提交的展示摘要或目标修订与冻结提案不符。", false},
	{interaction.ErrRevisionConflict, uiprotocol.CodeRevisionMismatch, "目标修订已变更，请刷新后重新提出与确认。", false},
	{interaction.ErrContextDrifted, uiprotocol.CodeRevisionMismatch, "目标对象或上下文已漂移，请重新观察后确认。", false},
	{interaction.ErrGoalStopped, uiprotocol.CodeInvalidState, "目标或动作已停止，禁止继续派发。", false},
	{interaction.ErrAlreadyClaimed, uiprotocol.CodeInvalidState, "提案已被领取，禁止重复执行。", false},
	{interaction.ErrNotApproved, uiprotocol.CodeConsentRequired, "提案尚未获得受信用户批准。", false},
	{interaction.ErrNotReconcilable, uiprotocol.CodeInvalidState, "当前回执状态不需要或不支持只读核对。", false},
	{interaction.ErrDeliveryInvalid, uiprotocol.CodeInvalidArgument, "交付核验请求无效或当前目标缺少有效交付。", false},
	{interaction.ErrDeliveryWithdrawn, uiprotocol.CodeInvalidState, "关联交付已撤回、失效或授权已撤销，禁止继续操作。", false},
	{interaction.ErrDeliveryStale, uiprotocol.CodeRevisionMismatch, "关联交付已过时或已被更新版本替代，请核验最新有效交付。", false},
	{interaction.ErrDeliveryTampered, uiprotocol.CodeInvalidState, "交付正文、冻结补丁或独立副本预览已被篡改，已阻止动作派发。", false},
	{interaction.ErrDeliveryVerificationMismatch, uiprotocol.CodeInvalidState, "当前交付版本已出现外部核验不一致，已停止同授权后续动作；请先核对证据并在确认后重新授权开启新一轮验证。", false},
	{interaction.ErrPracticeWindowRequired, uiprotocol.CodeAccessDenied, "目标窗口未显式绑定为获准练习窗口，拒绝填入客服草稿。", false},
	{interaction.ErrClosed, uiprotocol.CodeInvalidState, "后台动作引擎已关闭。", false},
}

func interactionProblem(ctx context.Context, err error) *uiprotocol.Problem {
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return problem(uiprotocol.CodeCanceled, "请求已取消。", true)
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return problem(uiprotocol.CodeTimeout, "受控动作请求超时。", true)
	}
	return matchErrorProblem(err, interactionProblemTable, uiprotocol.CodeDependencyUnavailable, "受控动作引擎暂时不可用。", true)
}

// --- 协议 DTO 双向投影（隔离业务包，不含宿主路径与明文） ---

func parseGoalRev(raw string) uint64 {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func toInteractionScopes(in []string) []interaction.Scope {
	out := make([]interaction.Scope, 0, len(in))
	for _, s := range in {
		out = append(out, interaction.Scope(strings.TrimSpace(s)))
	}
	return out
}

func toInteractionScopeRules(in []uiprotocol.InteractionTargetScopeRule) []interaction.TargetScopeRule {
	out := make([]interaction.TargetScopeRule, 0, len(in))
	for _, r := range in {
		out = append(out, interaction.TargetScopeRule{
			Kind:              interaction.TargetKind(strings.TrimSpace(r.Kind)),
			SiteOrigin:        r.SiteOrigin,
			PathPrefix:        r.PathPrefix,
			AppID:             r.AppID,
			ProcessID:         r.ProcessID,
			WindowID:          r.WindowID,
			WindowTitlePrefix: r.WindowTitlePrefix,
			PracticeWindow:    r.PracticeWindow,
		})
	}
	return out
}

func toInteractionTarget(in uiprotocol.InteractionTargetRef) interaction.TargetRef {
	return interaction.TargetRef{
		Kind:        interaction.TargetKind(strings.TrimSpace(in.Kind)),
		ContextID:   in.ContextID,
		SiteOrigin:  in.SiteOrigin,
		URL:         in.URL,
		AppID:       in.AppID,
		ProcessID:   in.ProcessID,
		WindowID:    in.WindowID,
		WindowTitle: in.WindowTitle,
		ObservationRef: interaction.ObservationRef{
			ObservationID: in.ObservationRef.ObservationID,
			Revision:      in.ObservationRef.Revision,
			Digest:        in.ObservationRef.Digest,
			ObservedAt:    in.ObservationRef.ObservedAt,
		},
	}
}

func toInteractionControl(in uiprotocol.InteractionControlRef) interaction.ControlRef {
	return interaction.ControlRef{
		ControlID: in.ControlID,
		Role:      in.Role,
		Locator:   in.Locator,
		Label:     in.Label,
		Sensitive: in.Sensitive,
	}
}

func toInteractionParams(in uiprotocol.InteractionActionParams) interaction.ActionParams {
	var region *interaction.Region
	if in.Region != nil {
		region = &interaction.Region{
			X:      in.Region.X,
			Y:      in.Region.Y,
			Width:  in.Region.Width,
			Height: in.Region.Height,
		}
	}
	return interaction.ActionParams{
		Text:       in.Text,
		Sensitive:  in.Sensitive,
		ClearFirst: in.ClearFirst,
		URL:        in.URL,
		Attribute:  in.Attribute,
		Region:     region,
		FullScreen: in.FullScreen,
		MaxBytes:   in.MaxBytes,
		TimeoutMS:  in.TimeoutMS,
	}
}

func toInteractionExpected(in uiprotocol.InteractionExpectedOutcome) interaction.ExpectedOutcome {
	assertions := make([]interaction.OutcomeAssertion, 0, len(in.Assertions))
	for _, a := range in.Assertions {
		assertions = append(assertions, interaction.OutcomeAssertion{
			ID:            a.ID,
			Kind:          a.Kind,
			ControlID:     a.ControlID,
			ExpectedValue: a.ExpectedValue,
		})
	}
	return interaction.ExpectedOutcome{
		Summary:    in.Summary,
		Assertions: assertions,
	}
}

func fromInteractionCaller(c interaction.Caller) uiprotocol.InteractionCaller {
	return uiprotocol.InteractionCaller{
		Role:     string(c.Role),
		Subject:  c.Subject,
		ClientID: c.ClientID,
	}
}

func fromInteractionDriver(d interaction.DriverStatus) uiprotocol.InteractionDriverStatus {
	actions := make([]string, 0, len(d.Descriptor.Actions))
	for _, a := range d.Descriptor.Actions {
		actions = append(actions, string(a))
	}
	scopes := make([]string, 0, len(d.Descriptor.Scopes))
	for _, sc := range d.Descriptor.Scopes {
		scopes = append(scopes, string(sc))
	}
	return uiprotocol.InteractionDriverStatus{
		ID:         d.Descriptor.ID,
		Kind:       string(d.Descriptor.Kind),
		Version:    d.Descriptor.Version,
		InstanceID: d.Descriptor.InstanceID,
		Title:      d.Descriptor.Title,
		Summary:    d.Descriptor.Summary,
		Actions:    actions,
		Scopes:     scopes,
		Enabled:    d.Enabled,
		Available:  d.Available,
	}
}

func fromInteractionObservationRef(ref interaction.ObservationRef) uiprotocol.InteractionObservationRef {
	return uiprotocol.InteractionObservationRef{
		ObservationID: ref.ObservationID,
		Revision:      ref.Revision,
		Digest:        ref.Digest,
		ObservedAt:    ref.ObservedAt,
	}
}

func fromInteractionGrant(g interaction.Grant) uiprotocol.InteractionGrant {
	scopes := make([]string, 0, len(g.Scopes))
	for _, sc := range g.Scopes {
		scopes = append(scopes, string(sc))
	}
	rules := make([]uiprotocol.InteractionTargetScopeRule, 0, len(g.AllowedTargets))
	for _, r := range g.AllowedTargets {
		rules = append(rules, uiprotocol.InteractionTargetScopeRule{
			Kind:              string(r.Kind),
			SiteOrigin:        r.SiteOrigin,
			PathPrefix:        r.PathPrefix,
			AppID:             r.AppID,
			ProcessID:         r.ProcessID,
			WindowID:          r.WindowID,
			WindowTitlePrefix: r.WindowTitlePrefix,
			PracticeWindow:    r.PracticeWindow,
		})
	}
	var revBy *uiprotocol.InteractionCaller
	if g.RevokedBy != nil {
		c := fromInteractionCaller(*g.RevokedBy)
		revBy = &c
	}
	return uiprotocol.InteractionGrant{
		GrantID:        g.GrantID,
		GoalID:         g.GoalID,
		GoalRevision:   parseGoalRev(g.GoalRevision),
		Subject:        g.Subject,
		DriverID:       g.DriverID,
		DriverVersion:  g.DriverVersion,
		Scopes:         scopes,
		AllowedTargets: rules,
		Status:         string(g.Status),
		GrantedBy:      fromInteractionCaller(g.GrantedBy),
		CreatedAt:      g.CreatedAt,
		ExpiresAt:      g.ExpiresAt,
		RevokedAt:      g.RevokedAt,
		RevokedBy:      revBy,
		RevokedReason:  g.RevokedReason,
	}
}

func fromInteractionProposal(p interaction.Proposal) uiprotocol.InteractionProposal {
	var region *uiprotocol.InteractionRegion
	if p.NormalizedParams.Region != nil {
		region = &uiprotocol.InteractionRegion{
			X:      p.NormalizedParams.Region.X,
			Y:      p.NormalizedParams.Region.Y,
			Width:  p.NormalizedParams.Region.Width,
			Height: p.NormalizedParams.Region.Height,
		}
	}
	assertions := make([]uiprotocol.InteractionOutcomeAssertion, 0, len(p.Expected.Assertions))
	for _, a := range p.Expected.Assertions {
		assertions = append(assertions, uiprotocol.InteractionOutcomeAssertion{
			ID:            a.ID,
			Kind:          a.Kind,
			ControlID:     a.ControlID,
			ExpectedValue: a.ExpectedValue,
		})
	}
	return uiprotocol.InteractionProposal{
		ProposalID:       p.ProposalID,
		GoalID:           p.GoalID,
		GoalRevision:     parseGoalRev(p.GoalRevision),
		Subject:          p.Subject,
		RunID:            p.RunID,
		StepID:           p.StepID,
		DriverID:         p.DriverID,
		DriverVersion:    p.DriverVersion,
		DriverInstanceID: p.DriverInstanceID,
		Target: uiprotocol.InteractionTargetRef{
			Kind:           string(p.Target.Kind),
			ContextID:      p.Target.ContextID,
			SiteOrigin:     p.Target.SiteOrigin,
			URL:            p.Target.URL,
			AppID:          p.Target.AppID,
			ProcessID:      p.Target.ProcessID,
			WindowID:       p.Target.WindowID,
			WindowTitle:    p.Target.WindowTitle,
			ObservationRef: fromInteractionObservationRef(p.Target.ObservationRef),
		},
		Control: uiprotocol.InteractionControlRef{
			ControlID: p.Control.ControlID,
			Role:      p.Control.Role,
			Locator:   p.Control.Locator,
			Label:     p.Control.Label,
			Sensitive: p.Control.Sensitive,
		},
		Action:        string(p.Action),
		RequiredScope: string(p.RequiredScope),
		NormalizedParams: uiprotocol.InteractionActionParams{
			// 公开提案 DTO 严禁回传输入明文。
			ClearFirst: p.NormalizedParams.ClearFirst,
			URL:        p.NormalizedParams.URL,
			Attribute:  p.NormalizedParams.Attribute,
			Region:     region,
			MaxBytes:   p.NormalizedParams.MaxBytes,
			TimeoutMS:  p.NormalizedParams.TimeoutMS,
		},
		ParamsDigest:  p.ParamsDigest,
		ParamsSummary: p.ParamsSummary,
		ImpactPreview: uiprotocol.InteractionImpactPreview{
			Title:            p.ImpactPreview.Title,
			Summary:          p.ImpactPreview.Summary,
			TargetLabel:      p.ImpactPreview.TargetLabel,
			ControlLabel:     p.ImpactPreview.ControlLabel,
			ActionSummary:    p.ImpactPreview.ActionSummary,
			InputPreview:     p.ImpactPreview.InputPreview,
			SideEffectLevel:  string(p.ImpactPreview.SideEffectLevel),
			IrreversibleNote: p.ImpactPreview.IrreversibleNote,
		},
		Expected: uiprotocol.InteractionExpectedOutcome{
			Summary:    p.Expected.Summary,
			Assertions: assertions,
		},
		Delivery:           fromInteractionDeliveryBinding(p.Delivery),
		PresentationDigest: p.PresentationDigest,
		Status:             string(p.Status),
		ProposedBy:         fromInteractionCaller(p.ProposedBy),
		CreatedAt:          p.CreatedAt,
		ExpiresAt:          p.ExpiresAt,
		DecidedAt:          p.DecidedAt,
	}
}

func fromInteractionApproval(a interaction.ApprovalReceipt) uiprotocol.InteractionApprovalReceipt {
	return uiprotocol.InteractionApprovalReceipt{
		ApprovalID:         a.ApprovalID,
		ProposalID:         a.ProposalID,
		GoalID:             a.GoalID,
		GoalRevision:       parseGoalRev(a.GoalRevision),
		Subject:            a.Subject,
		GrantID:            a.GrantID,
		Decision:           string(a.Decision),
		PresentationDigest: a.PresentationDigest,
		Delivery:           fromInteractionDeliveryBinding(a.Delivery),
		AllowedScope:       string(a.AllowedScope),
		Reason:             a.Reason,
		DecidedBy:          fromInteractionCaller(a.DecidedBy),
		DecidedAt:          a.DecidedAt,
		ClaimID:            a.ClaimID,
		ClaimedAt:          a.ClaimedAt,
	}
}

func fromInteractionEvidenceRef(ev interaction.EvidenceRef) uiprotocol.InteractionEvidenceRef {
	return uiprotocol.InteractionEvidenceRef{
		EvidenceID:     ev.EvidenceID,
		GoalID:         ev.GoalID,
		ProposalID:     ev.ProposalID,
		ReceiptID:      ev.ReceiptID,
		Kind:           string(ev.Kind),
		MediaType:      ev.MediaType,
		ByteSize:       ev.ByteSize,
		SHA256:         ev.SHA256,
		Summary:        ev.Summary,
		ObservationRef: fromInteractionObservationRef(ev.ObservationRef),
		CapturedAt:     ev.CapturedAt,
	}
}

func fromInteractionAssertions(in []interaction.AssertionResult) []uiprotocol.InteractionAssertionResult {
	if len(in) == 0 {
		return nil
	}
	out := make([]uiprotocol.InteractionAssertionResult, 0, len(in))
	for _, a := range in {
		out = append(out, uiprotocol.InteractionAssertionResult{
			ID:          a.ID,
			Kind:        a.Kind,
			ControlID:   a.ControlID,
			Passed:      a.Passed,
			Summary:     a.Summary,
			ActualHash:  a.ActualHash,
			EvaluatedAt: a.EvaluatedAt,
		})
	}
	return out
}

func fromInteractionReceipt(r interaction.Receipt) uiprotocol.InteractionReceipt {
	var beforeEv, afterEv []uiprotocol.InteractionEvidenceRef
	if len(r.BeforeEvidence) > 0 {
		beforeEv = make([]uiprotocol.InteractionEvidenceRef, 0, len(r.BeforeEvidence))
		for _, ev := range r.BeforeEvidence {
			beforeEv = append(beforeEv, fromInteractionEvidenceRef(ev))
		}
	}
	if len(r.AfterEvidence) > 0 {
		afterEv = make([]uiprotocol.InteractionEvidenceRef, 0, len(r.AfterEvidence))
		for _, ev := range r.AfterEvidence {
			afterEv = append(afterEv, fromInteractionEvidenceRef(ev))
		}
	}
	var recs []uiprotocol.InteractionReconciliationRecord
	if len(r.Reconciliations) > 0 {
		recs = make([]uiprotocol.InteractionReconciliationRecord, 0, len(r.Reconciliations))
		for _, rc := range r.Reconciliations {
			var ev *uiprotocol.InteractionEvidenceRef
			if rc.Evidence != nil {
				proj := fromInteractionEvidenceRef(*rc.Evidence)
				ev = &proj
			}
			recs = append(recs, uiprotocol.InteractionReconciliationRecord{
				ReconcileID:      rc.ReconcileID,
				ReceiptID:        rc.ReceiptID,
				GoalID:           rc.GoalID,
				CheckedBy:        fromInteractionCaller(rc.CheckedBy),
				CheckedAt:        rc.CheckedAt,
				EffectStatus:     string(rc.EffectStatus),
				Summary:          rc.Summary,
				Evidence:         ev,
				Assertions:       fromInteractionAssertions(rc.Assertions),
				RollbackPromised: rc.RollbackPromised,
			})
		}
	}
	return uiprotocol.InteractionReceipt{
		ReceiptID:            r.ReceiptID,
		ProposalID:           r.ProposalID,
		ApprovalID:           r.ApprovalID,
		ClaimID:              r.ClaimID,
		DriverReceiptID:      r.DriverReceiptID,
		GoalID:               r.GoalID,
		GoalRevision:         parseGoalRev(r.GoalRevision),
		Subject:              r.Subject,
		RunID:                r.RunID,
		StepID:               r.StepID,
		DriverID:             r.DriverID,
		DriverVersion:        r.DriverVersion,
		DriverInstanceID:     r.DriverInstanceID,
		Action:               string(r.Action),
		RequiredScope:        string(r.RequiredScope),
		ParamsDigest:         r.ParamsDigest,
		ParamsSummary:        r.ParamsSummary,
		Delivery:             fromInteractionDeliveryBinding(r.Delivery),
		Status:               string(r.Status),
		EffectStatus:         string(r.EffectStatus),
		StopState:            string(r.StopState),
		StopReason:           r.StopReason,
		NeedsReconcile:       r.NeedsReconcile,
		RollbackPromised:     r.RollbackPromised,
		Summary:              r.Summary,
		ErrorCode:            r.ErrorCode,
		ErrorMessage:         r.ErrorMessage,
		BeforeEvidence:       beforeEv,
		AfterEvidence:        afterEv,
		Assertions:           fromInteractionAssertions(r.Assertions),
		Reconciliations:      recs,
		ApprovalToDispatchMS: r.ApprovalToDispatchMS,
		DuplicateReceiptHits: r.DuplicateReceiptHits,
		StartedAt:            r.StartedAt,
		FinishedAt:           r.FinishedAt,
	}
}

func fromInteractionAuditEvent(ev interaction.AuditEvent) uiprotocol.InteractionAuditEvent {
	return uiprotocol.InteractionAuditEvent{
		EventID:    ev.EventID,
		GoalID:     ev.GoalID,
		ProposalID: ev.ProposalID,
		ReceiptID:  ev.ReceiptID,
		GrantID:    ev.GrantID,
		Kind:       ev.Kind,
		ActorRole:  string(ev.ActorRole),
		ActorID:    ev.ActorID,
		ClientID:   ev.ClientID,
		Action:     string(ev.Action),
		Status:     ev.Status,
		Summary:    ev.Summary,
		CreatedAt:  ev.CreatedAt,
	}
}

func fromInteractionStopResult(res interaction.StopResult) uiprotocol.InteractionStopResult {
	return uiprotocol.InteractionStopResult{
		GoalID:            res.GoalID,
		ProposalID:        res.ProposalID,
		StopState:         string(res.StopState),
		CanceledProposals: res.CanceledProposals,
		StoppedClaims:     res.StoppedClaims,
		PendingStopClaims: res.PendingStopClaims,
		Reason:            res.Reason,
	}
}
