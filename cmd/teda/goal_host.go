package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"teda/internal/backendlaunch"
	"teda/internal/goalcheck"
	"teda/internal/l2config"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// goalPlan 是默认终端在用户单次确认前展示并冻结的目标启动计划。
// 后续接入 internal/tui 时将替换为 tui.GoalPlan 的类型别名，保持字段与语义完全一致。
type goalPlan struct {
	Offer           uiprotocol.ChatGoalOffer
	Preview         uiprotocol.GoalsPreviewOut
	StartArgs       uiprotocol.GoalsStartArgs
	PlanDigest      string
	Summary         []string
	Gaps            []string
	Ready           bool
	ExecutionChoice *goalExecutionChoice
	// execProfile 是本次只读预览实际绑定的 L2 执行档位（含唯一可用推荐），供入口在 Start 前核对执行器未漂移。
	execProfile string
}

// goalStarted 是用户确认后经真实执行服务完成持久目标落盘与启动的结果。
// 后续接入 internal/tui 时将替换为 tui.GoalStarted 的类型别名，保持字段与语义完全一致。
type goalStarted struct {
	Client *uiclient.Client
	Caps   uiprotocol.CapabilitiesOut
	Result uiprotocol.GoalsStartOut
}

type goalPlanMode uint8

const (
	goalPlanModeUnready goalPlanMode = iota
	goalPlanModeRegistered
	goalPlanModePrepare
	goalPlanModePresales
)

const (
	goalPlanDigestVersion     = 1
	hostModelUnreadableMarker = "host-model-unreadable"
)

// L2 执行档位来源，用于摘要展示与禁止静默替换。
const (
	l2ProfileSourceAuto        = "auto"
	l2ProfileSourceRemembered  = "remembered"
	l2ProfileSourceSession     = "session"
	l2ProfileSourceSelected    = "selected"
	l2ProfileSourceDerived     = "derived"
	l2ProfileSourceConfirmed   = "confirmed"
	l2ProfileSourceRecommended = "recommended"
	l2ProfileSourceError       = "error"
)

// goalCommandIDPattern 与后台 ui.goals.start 的 command_id 合同保持一致。
var goalCommandIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// goalHost 是默认终端的目标执行宿主：
//   - Plan 全程只读，经 ui.goals.preview 核实套件、配置、档位与可用模型，未登记时经
//     backendlaunch.PlanPrepareManaged 做本机准备预览，在用户确认前零副作用；
//   - Start 在用户单次确认后核验未篡改计划与关键指纹，按需经 PrepareManaged 建立或复用
//     受管共享服务，再通过 fresh ui.goals.preview 复核身份、档位、套件、配置修订与
//     验收范围后调用 ui.goals.start；
//   - Close 仅释放本宿主新接管的本地句柄，不关闭原对话后台，也不终止持久共享服务。
type goalHost struct {
	client  *uiclient.Client
	caps    uiprotocol.CapabilitiesOut
	root    string
	profile string
	// profileSource 说明 profile 的来源：auto（L3 未指定）、remembered/session（用户明确选择）、
	// derived（按顾问 agent_ref 派生）、confirmed（按已确认方案记住）、error（已记住选择不可读）。
	profileSource string
	// profileNotice 仅在已记住选择不可读时携带可展示的简短说明，不含路径或配置原文。
	profileNotice string
	// recommendL2 仅正式对话入口启用；避免库/测试在未隔离 HOME 时探测宿主真实配置。
	recommendL2 bool

	// 测试可替换受管准备/连接函数；默认指向 backendlaunch 真实实现。
	prepareManaged func(context.Context, backendlaunch.PrepareManagedOptions) (*backendlaunch.ManagedHandle, error)
	connectManaged func(context.Context, backendlaunch.ManagedConnectOptions) (*backendlaunch.ManagedHandle, error)

	mu             sync.Mutex
	plans          map[string]plannedGoalRecord
	commands       map[string]*goalCommandRecord
	managedHandles []*backendlaunch.ManagedHandle
}

type plannedGoalRecord struct {
	digest             string
	mode               goalPlanMode
	ready              bool
	canonicalRoot      string
	workspaceID        string
	profile            string
	profileRecommended bool
	expectedInstanceID string
	expectedConfigRev  string

	offer      uiprotocol.ChatGoalOffer
	assertions []backendlaunch.AcceptanceAssertion
	prepPlan   *backendlaunch.PreparePlan
	startArgs  uiprotocol.GoalsStartArgs

	expectedProfile   *uiprotocol.TaskProfileOut
	expectedCombo     *uiprotocol.TaskCombinationOut
	expectedMaterials *uiprotocol.GoalsStartMaterialsOut
	executionChoice   *goalExecutionChoice
	gaps              []string
}

type goalCommandRecord struct {
	planDigest string
	inFlight   bool
	dispatched bool
	execClient *uiclient.Client
	execCaps   uiprotocol.CapabilitiesOut
	prepared   *backendlaunch.PreparedInfo
	startArgs  *uiprotocol.GoalsStartArgs
	started    *goalStarted
}

// newGoalHost 构造默认终端执行宿主。
// root 必须是命令可信真实启动目录，profile 是用户选定的 L2 Agent，二者绝不取自模型输出。
func newGoalHost(client *uiclient.Client, caps uiprotocol.CapabilitiesOut, root string, profile string) *goalHost {
	source := ""
	if strings.TrimSpace(profile) != "" {
		source = l2ProfileSourceDerived
	}
	return newGoalHostWithProfileSource(client, caps, root, profile, source)
}

// newGoalHostWithProfileSource 构造带明确来源的执行宿主。
// 只有来源为 auto 且 profile 为空时，Plan 才会按当前已配置可用的执行档位做唯一推荐；其余来源绝不自动替换。
func newGoalHostWithProfileSource(client *uiclient.Client, caps uiprotocol.CapabilitiesOut, root string, profile string, source string) *goalHost {
	return &goalHost{
		client:         client,
		caps:           caps,
		root:           strings.TrimSpace(root),
		profile:        strings.TrimSpace(profile),
		profileSource:  strings.TrimSpace(source),
		prepareManaged: backendlaunch.PrepareManaged,
		connectManaged: backendlaunch.ConnectManaged,
		plans:          make(map[string]plannedGoalRecord),
		commands:       make(map[string]*goalCommandRecord),
	}
}

// Close 仅释放本宿主持有的本地受管句柄资源，不关闭原对话后台，也不终止持久共享后台。
func (h *goalHost) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	handles := h.managedHandles
	h.managedHandles = nil
	h.mu.Unlock()

	var firstErr error
	for _, handle := range handles {
		if handle == nil {
			continue
		}
		if err := handle.Release(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Plan 只读核实目标提议的套件、配置、档位、模型、工程身份与核验断言，不创建文件、任务或共享服务。
func (h *goalHost) Plan(ctx context.Context, offer uiprotocol.ChatGoalOffer) (goalPlan, error) {
	if h == nil || h.client == nil {
		return goalPlan{}, errors.New("目标执行宿主未初始化或缺少后台客户端")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return goalPlan{}, err
	}
	if h.root == "" {
		return goalPlan{}, errors.New("缺少可信启动目录 root，无法核实当前工程")
	}

	expectedInstanceID, err := h.resolveInitialInstanceID()
	if err != nil {
		return goalPlan{}, err
	}

	// 只读计算本机受管路径与规范工作区身份，不创建目录或文件。
	paths, err := backendlaunch.LocateManaged(h.root)
	if err != nil {
		return goalPlan{}, fmt.Errorf("无法定位当前工程目录：%w", err)
	}
	if h.caps.Workspace != nil && strings.TrimSpace(h.caps.Workspace.WorkspaceID) != "" &&
		h.caps.Workspace.WorkspaceID != paths.WorkspaceID {
		return goalPlan{}, errors.New("当前后台绑定的工作空间与启动目录不一致，已拒绝跨工程预览")
	}

	normOffer, assertions, err := normalizeAndValidateOffer(offer)
	if err != nil {
		return goalPlan{}, err
	}

	var dims *uiprotocol.BoardDimensions
	if !goalBoardDimsEmpty(normOffer.Dimensions) {
		d := normOffer.Dimensions
		dims = &d
	}

	// 1. 只读调用 ui.goals.preview 核实当前后台的套件授权、建议、手选项与执行组合。
	var preview uiprotocol.GoalsPreviewOut
	if err := h.client.Call(ctx, uiprotocol.FuncGoalsPreview, uiprotocol.GoalsPreviewArgs{
		ExpectedBackendInstanceID: expectedInstanceID,
		Draft:                     normOffer.Draft,
		Dimensions:                dims,
		Presales:                  clonePresalesDemandArgs(normOffer.Presales),
	}, &preview); err != nil {
		return goalPlan{}, fmt.Errorf("只读方案预览失败：%w", err)
	}
	if strings.TrimSpace(preview.InstanceID) != expectedInstanceID {
		return goalPlan{}, errors.New("方案预览返回的后台实例与当前连接不一致，请重新连接后重试")
	}

	var gaps []string
	addGap := func(msg string) {
		msg = safeText(strings.TrimSpace(msg))
		if msg == "" || slices.Contains(gaps, msg) {
			return
		}
		gaps = append(gaps, msg)
	}

	// 2. 核对工作空间身份（拒绝跨工程与只读/歧义空间）。
	wsLabel := sanitizeProjectLabel(filepath.Base(paths.Root))
	if preview.Workspace == nil || strings.TrimSpace(preview.Workspace.WorkspaceID) == "" {
		addGap("后台预览未返回工作空间身份，无法核实工程归属。")
	} else {
		if preview.Workspace.WorkspaceID != paths.WorkspaceID {
			return goalPlan{}, errors.New("预览返回的工作空间身份与命令启动目录不一致，已拒绝跨工程操作")
		}
		if label := strings.TrimSpace(preview.Workspace.Label); label != "" {
			wsLabel = safeText(label)
		}
		if preview.Workspace.Status == uiprotocol.WorkspaceStatusAmbiguousLegacy {
			addGap("当前工作空间存在旧多工程归属歧义，不能直接启动目标。")
		}
		if preview.Workspace.ReadOnly {
			addGap("当前工作空间处于只读状态，不能直接创建或启动目标。")
		}
	}

	// 3. 核对新建持久目标必填草稿字段。
	if normOffer.Draft.Title == "" {
		addGap("目标草稿缺少题名（draft.title），请补充后再确认。")
	}
	if normOffer.Draft.Objective == "" {
		addGap("目标草稿缺少正文（draft.objective），请补充后再确认。")
	}

	// 4. 核对套件建议与授权状态：多候选不偷偷选第一个，售前客服走正式客服工作流核实授权与单店资料。
	codingOpt, hasCodingOpt := findManualOption(preview.ManualOptions, uiprotocol.SuiteCodingID, uiprotocol.SuiteCodingRevision)
	csOpt, hasCSOpt := findManualOption(preview.ManualOptions, uiprotocol.SuiteCustomerServiceID, uiprotocol.SuiteCustomerServiceRev)

	selectedSuiteID := ""
	selectedSuiteRev := ""
	var selectedManualOpt *uiprotocol.GoalsPreviewManualOption

	presalesIntentDims := normOffer.Dimensions.Stage == "presales" || normOffer.Dimensions.Deliverable == "reviewable_reply"
	csUnauthorized := !hasCSOpt || csOpt.Status == uiprotocol.GoalsPreviewNeedsAuthorization || csOpt.Status == uiprotocol.GoalsPreviewNotOffered

	switch {
	case preview.Suggestion == nil:
		if presalesIntentDims && csUnauthorized {
			addGap("售前客服套件当前未获授权或已停用，无法启动；请先在目标看板或工作区设置中开启售前客服套件授权后重新核实。")
		} else {
			addGap("预览未返回已授权套件建议，无法确定执行套件。")
		}
	case preview.Suggestion.NeedsClarify:
		if presalesIntentDims && csUnauthorized && preview.Suggestion.Status == "empty_no_match" {
			addGap("售前客服套件当前未获授权或已停用，无法启动；请先在目标看板或工作区设置中开启售前客服套件授权后重新核实。")
		} else if prompt := strings.TrimSpace(preview.Suggestion.ClarifyPrompt); prompt != "" {
			addGap(prompt)
		} else {
			addGap("存在多个合理套件候选或需求未明确，请补充目标信息或明确套件选择，不会自动选用第一个。")
		}
	case preview.Suggestion.Recommended == uiprotocol.SuiteCustomerServiceID:
		if hasCSOpt {
			optCopy := csOpt
			selectedManualOpt = &optCopy
		}
		switch {
		case preview.Suggestion.RecommendedRev != "" && preview.Suggestion.RecommendedRev != uiprotocol.SuiteCustomerServiceRev:
			addGap(fmt.Sprintf("建议的售前客服套件修订（%s）暂不受当前执行服务支持。", preview.Suggestion.RecommendedRev))
		case csUnauthorized:
			addGap("售前客服套件当前未获授权或已停用，无法启动；请先在目标看板或工作区设置中开启售前客服套件授权后重新核实。")
		default:
			selectedSuiteID = uiprotocol.SuiteCustomerServiceID
			selectedSuiteRev = uiprotocol.SuiteCustomerServiceRev
		}
	case preview.Scope != nil && preview.Scope.Status == uiprotocol.GoalsPreviewPlanningOnly &&
		preview.Suggestion.Recommended == uiprotocol.SuiteCodingID && len(assertions) == 0:
		addGap(preview.Scope.Summary)
	case preview.Suggestion.Recommended == uiprotocol.SuiteCodingID:
		// 已校验的具体断言允许核对候选补丁方案。范围仍限于通用编程，执行需用户确认。
		if preview.Suggestion.RecommendedRev != "" && preview.Suggestion.RecommendedRev != uiprotocol.SuiteCodingRevision {
			addGap(fmt.Sprintf("建议的编程套件修订（%s）暂不受当前执行服务支持。", preview.Suggestion.RecommendedRev))
		} else if !hasCodingOpt || codingOpt.Status == uiprotocol.GoalsPreviewNeedsAuthorization || codingOpt.Status == uiprotocol.GoalsPreviewNotOffered {
			addGap("编程套件（teda/coding）当前未获授权或已停用，不能启动。")
		} else {
			selectedSuiteID = uiprotocol.SuiteCodingID
			selectedSuiteRev = uiprotocol.SuiteCodingRevision
			optCopy := codingOpt
			selectedManualOpt = &optCopy
		}
	default:
		addGap("预览未返回可执行的唯一套件建议，请补充需求后再试，不会自动选用默认套件。")
	}

	// 5. 核对选定的 L2 Agent 档位（只能来自调用方选定或唯一可用推荐，绝不从模型猜测或隐式替换）。
	// 售前客服套件不依赖 L2 编程执行档位、编程工程或独立验收器，仅非客服分支需要核对。
	isPresalesPreview := selectedSuiteID == uiprotocol.SuiteCustomerServiceID ||
		(preview.Suggestion != nil && preview.Suggestion.Recommended == uiprotocol.SuiteCustomerServiceID) ||
		(presalesIntentDims && csUnauthorized && (preview.Suggestion == nil || preview.Suggestion.Status == "empty_no_match"))
	needsCodingProfile := !isPresalesPreview && (selectedSuiteID == uiprotocol.SuiteCodingID || preview.Scope == nil || preview.Scope.Status != uiprotocol.GoalsPreviewPlanningOnly)
	registeredBackend := isRegisteredExecutionBackend(h.caps, preview.Execution)
	selectedAgent := h.profile
	profileSource := h.profileSource
	validAgent := isSupportedL2Agent(selectedAgent)
	var recommendedCandidates []string
	profileRecommended := false
	if needsCodingProfile && selectedAgent == "" && profileSource == l2ProfileSourceAuto {
		// 仅当用户未指定 L2 时，按当前已配置可用的执行档位做唯一推荐；多于一个绝不代选。
		if recommended, candidates := recommendL2ExecutionAgent(preview.Execution, registeredBackend); recommended != "" {
			selectedAgent = recommended
			profileSource = l2ProfileSourceRecommended
			profileRecommended = true
			validAgent = true
		} else {
			recommendedCandidates = candidates
		}
	}
	if needsCodingProfile && h.recommendL2 && selectedAgent != "" && profileSource == l2ProfileSourceDerived {
		// 顾问派生档位（非用户明确选择）不可用时，若当前仅有一个已配置可用档位，则带入推荐；
		// 绝不替换用户明确选择（session/remembered/confirmed 来源不会进入此分支）。
		if recommended, candidates := recommendL2ExecutionAgent(preview.Execution, registeredBackend); recommended != "" &&
			!slices.Contains(candidates, selectedAgent) {
			selectedAgent = recommended
			profileSource = l2ProfileSourceRecommended
			profileRecommended = true
			validAgent = true
		}
	}
	if needsCodingProfile {
		switch {
		case selectedAgent == "":
			if strings.TrimSpace(offer.AgentRef) == uiprotocol.ChatAgentRefL3Model {
				cands := collectL2AgentCandidates(preview.Execution)
				if len(cands) == 0 {
					cands = recommendedCandidates
				}
				switch {
				case profileSource == l2ProfileSourceError:
					notice := strings.TrimSpace(h.profileNotice)
					if notice == "" {
						notice = "已记住的 L2 执行器选择不可读"
					}
					addGap(notice + "；未自动推荐或替换；请回复“执行器选 mcode”“执行器选 codex”或“执行器选 pi”重新选择，或回复“执行器选 自动”清除后重新核实。")
				case len(cands) > 0:
					addGap(fmt.Sprintf("当前由 L3 独立模型担任顾问，尚未选定 L2 编程执行器（可选：%s）；请回复“执行器选 %s”完成独立选择，不会自动代选或把顾问当成执行器。",
						strings.Join(cands, "、"), cands[0]))
				default:
					addGap("当前由 L3 独立模型担任顾问，尚未选定 L2 编程执行器；请回复“执行器选 mcode”或“执行器选 codex”完成独立选择，不会自动代选或把顾问当成执行器。")
				}
			} else {
				addGap("未选定执行 Agent 档位（请选定 mcode、codex 或 pi）。")
			}
		case !validAgent:
			addGap(fmt.Sprintf("所选执行 Agent 档位 %q 不受支持，仅支持 mcode、codex 或 pi。", selectedAgent))
		}
	}

	// 6. 分支核对执行配置：
	//    - 编程套件：已有登记优先核对真实唯一的工程/档位/验收绑定；无执行服务登记时走 PlanPrepareManaged；
	//    - 售前客服套件：不要求编码工程/验收器/模型绑定，实时核实同工程授权单店资料、模式与政策边界。
	mode := goalPlanModeUnready
	var chosenProfile *uiprotocol.TaskProfileOut
	var chosenCombo *uiprotocol.TaskCombinationOut
	var chosenMaterials *uiprotocol.GoalsStartMaterialsOut
	var prepPlan *backendlaunch.PreparePlan
	var executionChoice *goalExecutionChoice
	configRev := ""

	if selectedSuiteID == uiprotocol.SuiteCustomerServiceID {
		mode = goalPlanModePresales
		if preview.Workspace != nil {
			configRev = strings.TrimSpace(preview.Workspace.ConfigRevision)
		}
		if csOpt.Status != uiprotocol.GoalsPreviewReady {
			addGap(formatPresalesNotReadyGap(csOpt, preview.PresalesMaterials))
		}
		if mat, matGaps := verifyPresalesPlanMaterials(preview.PresalesMaterials); len(matGaps) > 0 {
			for _, g := range matGaps {
				addGap(g)
			}
		} else {
			chosenMaterials = mat
		}
		for _, policyGap := range extractPresalesPolicyIntercepts(preview.Notes) {
			addGap(policyGap)
		}
	} else if selectedSuiteID == uiprotocol.SuiteCodingID {
		if registeredBackend {
			mode = goalPlanModeRegistered
			if preview.Execution == nil {
				addGap("编程套件当前未开放执行登记投影，无法核实档位与验收绑定。")
			} else {
				configRev = strings.TrimSpace(preview.Execution.ConfigRevision)
				if configRev == "" && preview.Workspace != nil {
					configRev = strings.TrimSpace(preview.Workspace.ConfigRevision)
				}
				prof, profGaps := matchUniqueRegisteredProfile(preview.Execution.Profiles, selectedAgent, validAgent)
				for _, g := range profGaps {
					addGap(g)
				}
				chosenProfile = prof

				combo, comboGaps := matchUniqueRegisteredCombination(preview.Execution.Workspaces, preview.Execution.Combinations)
				for _, g := range comboGaps {
					addGap(g)
				}
				chosenCombo = combo

				if !preview.Execution.Available {
					for _, g := range preview.Execution.Gaps {
						addGap(g)
					}
					if len(preview.Execution.Gaps) == 0 && strings.TrimSpace(preview.Execution.Reason) != "" {
						addGap(preview.Execution.Reason)
					}
				}
			}
		} else {
			// 未连接执行服务（例如从新工程启动的普通咨询后台）：
			// 不由缺执行服务的预览一票否决，改走只读 PlanPrepareManaged 核实本机真实模型绑定与准备方案。
			mode = goalPlanModePrepare
			if validAgent {
				planned, prepErr := backendlaunch.PlanPrepareManaged(backendlaunch.PrepareManagedOptions{
					Root:       paths.Root,
					Label:      wsLabel,
					Profile:    selectedAgent,
					Assertions: assertions,
				})
				if prepErr != nil {
					addGap(formatPreparePlanGap(selectedAgent, prepErr))
				} else {
					if planned.WorkspaceID != paths.WorkspaceID {
						return goalPlan{}, errors.New("受管准备计划的工作空间身份与启动目录不一致，已拒绝")
					}
					prepPlan = planned
					baseAgentUnavailable := false
					if chatAgent, ok := findChatAgentForProfile(h.caps.Chat.Agents, offer.AgentRef, selectedAgent); planned.Isolation == backendlaunch.PrepareIsolationDocker && ok && !chatAgent.Available {
						baseAgentUnavailable = true
						reason := strings.TrimSpace(chatAgent.UnavailableReason)
						if reason == "" {
							reason = "未通过本机基础 Agent 可用性检查"
						}
						addGap(fmt.Sprintf("所选基础 Agent（%s）当前不可用：%s。", safeText(chatAgent.Ref), reason))
					}

					if planned.Registered {
						configRev = strings.TrimSpace(planned.ConfigRevision)
					}
					if planned.ProfileStatus != backendlaunch.PrepareProfileReady {
						if choice, choiceGap := probeInitialMcodeExecutionChoice(selectedAgent, baseAgentUnavailable, planned); choice != nil {
							executionChoice = choice
							addGap(choiceGap)
						} else {
							addGap(formatPrepareUnavailableGap(selectedAgent, planned))
						}
					} else if !baseAgentUnavailable {
						// 将已核实的本机真实档位与模型通过已有公开字段返回给 tui.GoalPlan 展示，
						// 同时保持 Preview.Execution.Available=false，避免伪造已连接执行服务。
						if prof := taskProfileFromPreparePlan(planned); prof != nil {
							chosenProfile = prof
							preview = attachPreparedProfileToPreview(preview, *prof, planned)
						} else {
							addGap(formatPrepareUnavailableGap(selectedAgent, planned))
						}
					}
					if planned.Registered {
						switch len(planned.ExistingVerifiers) {
						case 0:
							addGap("当前工程已登记受管配置，但未绑定独立验收器，无法进入编程套件 DAG。")
						case 1:
							// 复用唯一既有独立验收器。
						default:
							addGap(fmt.Sprintf("当前工程已登记 %d 个独立验收器，存在多个合理选择，不会自动选用第一个。", len(planned.ExistingVerifiers)))
						}
					} else {
						// 首次登记时必须具备用户可审核的结构化核验断言，否则无法为新工程建立独立验收器绑定。
						if len(assertions) == 0 {
							addGap("当前工程尚未首次登记独立验收器，且目标提议缺少结构化核验断言（assertions），请补充后再确认。")
						}
					}
				}
			}
		}
	}

	// 7. 组装只读 StartArgs 模板（Confirmed 始终为 false、CommandID 留空，直到用户确认后在 Start 校验注入）。
	startArgs := uiprotocol.GoalsStartArgs{
		ExpectedBackendInstanceID: expectedInstanceID,
		ExpectedWorkspaceID:       paths.WorkspaceID,
		ExpectedConfigRevision:    configRev,
		Confirmed:                 false,
		TopicTitle:                normOffer.Draft.Title,
		Draft:                     cloneGoalStartDraft(normOffer.Draft),
		SuiteID:                   selectedSuiteID,
		SuiteRevision:             selectedSuiteRev,
		Dimensions:                cloneBoardDimensions(dims),
	}
	if chosenProfile != nil {
		startArgs.ProfileRef = chosenProfile.Ref
	}
	if chosenCombo != nil {
		startArgs.WorkspaceRef = chosenCombo.WorkspaceRef
		startArgs.VerifierRef = chosenCombo.VerifierRef
	}
	if selectedSuiteID == uiprotocol.SuiteCustomerServiceID && normOffer.Presales != nil {
		startArgs.Presales = clonePresalesDemandArgs(normOffer.Presales)
	}
	if selectedSuiteID == uiprotocol.SuiteCodingID {
		// 仅编程套件携带用户已确认的当前提议断言；客服套件绝不传入。
		// 这里必须与写进记录的 assertions 同源深拷贝，确保确认摘要、启动入参与验收范围逐项一致。
		startArgs.Assertions = chatGoalAssertionsFromAcceptance(assertions)
	}

	ready := len(gaps) == 0 &&
		((selectedSuiteID == uiprotocol.SuiteCodingID && (mode == goalPlanModeRegistered || mode == goalPlanModePrepare)) ||
			(selectedSuiteID == uiprotocol.SuiteCustomerServiceID && mode == goalPlanModePresales))
	if !ready {
		mode = goalPlanModeUnready
	}

	if selectedSuiteID == uiprotocol.SuiteCodingID && !registeredBackend {
		preview = reconcilePreparedCodingPreview(preview, preparedCodingReconcileInput{
			ready:         ready,
			chosenProfile: chosenProfile,
			prepPlan:      prepPlan,
			assertions:    assertions,
			gaps:          gaps,
		})
		if opt, ok := findManualOption(preview.ManualOptions, selectedSuiteID, selectedSuiteRev); ok {
			optCopy := opt
			selectedManualOpt = &optCopy
		}
	}

	summary := buildGoalPlanSummary(goalPlanSummaryInput{
		ready:             ready,
		mode:              mode,
		isPresales:        isPresalesPreview,
		registeredBackend: registeredBackend,
		workspaceID:       paths.WorkspaceID,
		workspaceLabel:    wsLabel,
		selectedAgent:     selectedAgent,
		profileSource:     profileSource,
		offerAgentRef:     strings.TrimSpace(offer.AgentRef),
		chatL3:            h.caps.Chat.L3,
		chatAgents:        h.caps.Chat.Agents,
		offer:             normOffer,
		assertions:        assertions,
		preview:           preview,
		selectedManualOpt: selectedManualOpt,
		chosenProfile:     chosenProfile,
		chosenCombo:       chosenCombo,
		chosenMaterials:   chosenMaterials,
		prepPlan:          prepPlan,
		gaps:              gaps,
	})

	plan := goalPlan{
		Offer:           normOffer,
		Preview:         preview,
		StartArgs:       startArgs,
		Summary:         summary,
		Gaps:            slices.Clone(gaps),
		Ready:           ready,
		ExecutionChoice: cloneGoalExecutionChoice(executionChoice),
		execProfile:     selectedAgent,
	}

	choiceDigest := ""
	if executionChoice != nil {
		choiceDigest = executionChoice.ConfigDigest
	}
	digest, err := computeGoalPlanDigest(goalPlanDigestInput{
		workspaceID:        paths.WorkspaceID,
		profile:            selectedAgent,
		mode:               mode,
		expectedInstanceID: expectedInstanceID,
		expectedConfigRev:  configRev,
		conversationRef:    offer.ConversationRef,
		agentRef:           offer.AgentRef,
		offer:              normOffer,
		startArgs:          startArgs,
		preview:            preview,
		chosenProfile:      chosenProfile,
		chosenCombo:        chosenCombo,
		chosenMaterials:    chosenMaterials,
		prepPlan:           prepPlan,
		choiceDigest:       choiceDigest,
		ready:              ready,
		gaps:               gaps,
	})
	if err != nil {
		return goalPlan{}, fmt.Errorf("计算计划摘要失败：%w", err)
	}
	plan.PlanDigest = digest
	// 计划携带产出提议的受信原会话与顾问身份（与摘要绑定值一致），供确认启动时逐项复核；
	// 绝不从模型输出或其他对话补齐。
	plan.Offer.ConversationRef = strings.TrimSpace(offer.ConversationRef)
	plan.Offer.AgentRef = strings.TrimSpace(offer.AgentRef)

	h.mu.Lock()
	h.plans[digest] = plannedGoalRecord{
		digest:             digest,
		mode:               mode,
		ready:              ready,
		canonicalRoot:      paths.Root,
		workspaceID:        paths.WorkspaceID,
		profile:            selectedAgent,
		profileRecommended: profileRecommended,
		expectedInstanceID: expectedInstanceID,
		expectedConfigRev:  configRev,
		offer:              cloneChatGoalOffer(normOffer),
		assertions:         cloneAcceptanceAssertions(assertions),
		prepPlan:           clonePreparePlan(prepPlan),
		startArgs:          cloneGoalsStartArgs(startArgs),
		expectedProfile:    cloneTaskProfile(chosenProfile),
		expectedCombo:      cloneTaskCombination(chosenCombo),
		expectedMaterials:  clonePresalesMaterials(chosenMaterials),
		executionChoice:    cloneGoalExecutionChoice(executionChoice),
		gaps:               slices.Clone(gaps),
	}
	h.mu.Unlock()

	return plan, nil
}

// ChooseExecutionModel 在人工明确选择首次 mcode 执行模型后，核验计划、候选与真实配置并原子落盘偏好。
func (h *goalHost) ChooseExecutionModel(ctx context.Context, offer uiprotocol.ChatGoalOffer, sel goalExecutionChoiceSelection) error {
	return h.chooseExecutionModel(ctx, offer, sel)
}

func (h *goalHost) resolveInitialInstanceID() (string, error) {
	clientInst := strings.TrimSpace(h.client.InstanceID())
	capsInst := strings.TrimSpace(h.caps.InstanceID)
	if clientInst != "" && capsInst != "" && clientInst != capsInst {
		return "", errors.New("后台客户端与能力快照的实例标识不一致，请刷新后重试")
	}
	inst := clientInst
	if inst == "" {
		inst = capsInst
	}
	if inst == "" {
		return "", errors.New("缺少后台实例标识，无法执行受信预览")
	}
	return inst, nil
}

func isSupportedL2Agent(agent string) bool {
	switch agent {
	case backendlaunch.PrepareProfileMcode,
		backendlaunch.PrepareProfileCodex,
		backendlaunch.PrepareProfilePi:
		return true
	default:
		return false
	}
}

func collectL2AgentCandidates(exec *uiprotocol.GoalsPreviewExecutionOut) []string {
	if exec == nil || len(exec.Profiles) == 0 {
		return nil
	}
	var out []string
	for _, p := range exec.Profiles {
		agent := strings.TrimSpace(p.Agent)
		if !isSupportedL2Agent(agent) || !isProfileModelUsable(p) {
			continue
		}
		if !slices.Contains(out, agent) {
			out = append(out, agent)
		}
	}
	return out
}

// recommendL2ExecutionAgent 在用户未指定 L2 时，结合当前已配置可用的执行档位给出唯一推荐。
// 有且仅有一个可用才返回推荐；零个或多个均不代选，仅返回可选清单供界面提示。
func recommendL2ExecutionAgent(exec *uiprotocol.GoalsPreviewExecutionOut, registeredBackend bool) (string, []string) {
	if registeredBackend {
		candidates := collectL2AgentCandidates(exec)
		if len(candidates) == 1 {
			return candidates[0], candidates
		}
		return "", candidates
	}
	var candidates []string
	for _, agent := range []string{backendlaunch.PrepareProfileMcode, backendlaunch.PrepareProfileCodex, backendlaunch.PrepareProfilePi} {
		prof, err := backendlaunch.PreviewPrepareAgent(agent, "")
		if err != nil || !isL2ProfileConfigured(prof, agent) {
			continue
		}
		candidates = append(candidates, agent)
	}
	if len(candidates) == 1 {
		return candidates[0], candidates
	}
	return "", candidates
}

// isL2ProfileConfigured 只读判断本机真实档位是否具备可隔离委派的完整模型绑定；不启动进程、不写配置。
func isL2ProfileConfigured(p l2config.ProfileConfig, agent string) bool {
	if strings.TrimSpace(p.Agent) != agent || strings.TrimSpace(p.Ref) == "" {
		return false
	}
	model := strings.TrimSpace(p.Model)
	modelRef := strings.TrimSpace(p.ModelRef)
	if model == "" || modelRef == "" || model == hostModelUnreadableMarker || modelRef == hostModelUnreadableMarker {
		return false
	}
	if strings.TrimSpace(p.CredentialStamp) == "" {
		return false
	}
	if agent == backendlaunch.PrepareProfileMcode && strings.TrimSpace(p.Provider) == "" {
		return false
	}
	return true
}

func formatL2ProfileSourceSuffix(source string) string {
	switch strings.TrimSpace(source) {
	case l2ProfileSourceRemembered:
		return "；来源：本项目已记住的明确选择"
	case l2ProfileSourceSession:
		return "；来源：本次会话明确选择（已按工程记住）"
	case l2ProfileSourceSelected:
		return "；来源：本次会话明确选择（当前宿主未启用跨进程记住）"
	case l2ProfileSourceConfirmed:
		return "；来源：按已确认方案记住"
	case l2ProfileSourceRecommended:
		return "；来源：自动推荐（当前唯一可用档位，可直接确认或改选）"
	case l2ProfileSourceDerived:
		return "；来源：按顾问 Agent 派生（可单独改选）"
	case l2ProfileSourceError:
		return "；来源：已记住选择不可读"
	default:
		return ""
	}
}

func isRegisteredExecutionBackend(caps uiprotocol.CapabilitiesOut, exec *uiprotocol.GoalsPreviewExecutionOut) bool {
	if caps.Tasks.ExecutionAvailable || caps.Tasks.Mode == uiprotocol.TaskModePersistent {
		return true
	}
	if exec == nil {
		return false
	}
	return exec.Available ||
		strings.TrimSpace(exec.ConfigRevision) != "" ||
		len(exec.Profiles) > 0 ||
		len(exec.Workspaces) > 0 ||
		len(exec.Verifiers) > 0 ||
		len(exec.Combinations) > 0
}

func isProfileModelUsable(p uiprotocol.TaskProfileOut) bool {
	model := strings.TrimSpace(p.Model)
	modelRef := strings.TrimSpace(p.ModelRef)
	return p.Available &&
		model != "" && modelRef != "" &&
		model != hostModelUnreadableMarker &&
		modelRef != hostModelUnreadableMarker
}

func matchUniqueRegisteredProfile(profiles []uiprotocol.TaskProfileOut, selectedAgent string, validAgent bool) (*uiprotocol.TaskProfileOut, []string) {
	if !validAgent {
		return nil, nil
	}
	var allMatched, availMatched []uiprotocol.TaskProfileOut
	for _, p := range profiles {
		if strings.TrimSpace(p.Agent) != selectedAgent {
			continue
		}
		allMatched = append(allMatched, p)
		if isProfileModelUsable(p) {
			availMatched = append(availMatched, p)
		}
	}
	switch {
	case len(allMatched) == 0:
		return nil, []string{fmt.Sprintf("已登记的执行服务中不包含所选 Agent 档位（%s），不会隐式切换其他 Agent。", selectedAgent)}
	case len(availMatched) == 0:
		reason := strings.TrimSpace(allMatched[0].UnavailableReason)
		if reason == "" {
			reason = "本机模型配置不可读或未通过可用性校验"
		}
		return nil, []string{fmt.Sprintf("所选 Agent 档位（%s）当前不可用：%s（不会隐式换用其他 Agent 或模型）。", selectedAgent, reason)}
	case len(availMatched) > 1:
		return nil, []string{fmt.Sprintf("所选 Agent（%s）存在 %d 个可用档位，无法唯一确定执行模型，不会自动选用第一个。", selectedAgent, len(availMatched))}
	default:
		out := availMatched[0]
		return &out, nil
	}
}

func matchUniqueRegisteredCombination(workspaces []uiprotocol.TaskWorkspaceOut, combinations []uiprotocol.TaskCombinationOut) (*uiprotocol.TaskCombinationOut, []string) {
	switch len(workspaces) {
	case 0:
		return nil, []string{"没有已登记的编码工程。"}
	case 1:
		wsRef := strings.TrimSpace(workspaces[0].Ref)
		var matched []uiprotocol.TaskCombinationOut
		for _, c := range combinations {
			if strings.TrimSpace(c.WorkspaceRef) == wsRef && strings.TrimSpace(c.VerifierRef) != "" {
				matched = append(matched, c)
			}
		}
		switch len(matched) {
		case 0:
			return nil, []string{"当前编码工程没有已绑定的独立验收器。"}
		case 1:
			out := cloneTaskCombinationVal(matched[0])
			return &out, nil
		default:
			return nil, []string{fmt.Sprintf("当前工程绑定了 %d 个独立验收器，存在多个合理选择，不会自动选用第一个。", len(matched))}
		}
	default:
		return nil, []string{fmt.Sprintf("当前执行服务登记了 %d 个编码工程，无法唯一确定目标工程，不会自动选用第一个。", len(workspaces))}
	}
}

func formatPreparePlanGap(agent string, err error) string {
	switch {
	case errors.Is(err, backendlaunch.ErrPrepareProfileInvalid):
		return fmt.Sprintf("所选执行 Agent 档位 %q 无效，仅支持 mcode、codex 或 pi。", agent)
	case errors.Is(err, backendlaunch.ErrPrepareProfileMismatch):
		return fmt.Sprintf("当前工程已有受管登记配置，但不包含所选 Agent 档位（%s）；不会覆盖既有配置，也不会隐式换用其他 Agent。", agent)
	case errors.Is(err, backendlaunch.ErrPrepareProfileAmbiguous):
		return fmt.Sprintf("当前工程已登记多个 %s 档位，无法唯一确定执行模型，不会自动选用第一个。", agent)
	case errors.Is(err, backendlaunch.ErrPrepareProfileUnavailable):
		return fmt.Sprintf("所选 Agent 档位（%s）在本机没有可用模型配置。", agent)
	default:
		return fmt.Sprintf("受管服务准备预览未通过：%s", safeText(err.Error()))
	}
}

func formatPrepareUnavailableGap(agent string, planned *backendlaunch.PreparePlan) string {
	if planned != nil {
		reason := strings.TrimSpace(planned.ProfileReason)
		remediation := strings.TrimSpace(planned.ProfileRemediation)
		switch {
		case reason != "" && remediation != "":
			return fmt.Sprintf("%s；%s。", reason, remediation)
		case reason != "":
			return reason + "。"
		case remediation != "":
			return remediation + "。"
		}
	}
	return fmt.Sprintf("所选 Agent 档位（%s）在本机没有可用模型配置，请先完善本机模型配置后直接重新预览并确认。", agent)
}

func taskProfileFromPreparePlan(planned *backendlaunch.PreparePlan) *uiprotocol.TaskProfileOut {
	if planned == nil || planned.ProfileStatus != backendlaunch.PrepareProfileReady {
		return nil
	}
	ref := strings.TrimSpace(planned.ProfileRef)
	agent := strings.TrimSpace(planned.Profile)
	model := strings.TrimSpace(planned.Model)
	modelRef := strings.TrimSpace(planned.ModelRef)
	if ref == "" || agent == "" || model == "" || modelRef == "" ||
		model == hostModelUnreadableMarker || modelRef == hostModelUnreadableMarker {
		return nil
	}
	if agent == backendlaunch.PrepareProfileMcode && strings.TrimSpace(planned.Provider) == "" {
		return nil
	}
	digest := strings.TrimSpace(planned.ProfileDigest)
	if digest == "" {
		digest = strings.TrimSpace(planned.CredentialStamp)
	}
	if !planned.Registered && strings.TrimSpace(planned.CredentialStamp) == "" {
		return nil
	}
	label := strings.TrimSpace(planned.ProfileLabel)
	if label == "" {
		label = agent + " · " + model
	}
	network := planned.Network
	networkMode := strings.TrimSpace(planned.NetworkMode)
	if !planned.Registered && networkMode == "" {
		network = true
		networkMode = l2config.NetworkBridge
	}
	destination := strings.TrimSpace(planned.Destination)
	if destination == "" && strings.TrimSpace(planned.Provider) != "" {
		destination = strings.TrimSpace(planned.Provider)
	}
	return &uiprotocol.TaskProfileOut{
		Ref:         ref,
		Label:       label,
		Agent:       agent,
		Model:       model,
		ModelRef:    modelRef,
		Digest:      digest,
		Network:     network,
		NetworkMode: networkMode,
		Destination: destination,
		Available:   true,
	}
}

func attachPreparedProfileToPreview(preview uiprotocol.GoalsPreviewOut, prof uiprotocol.TaskProfileOut, planned *backendlaunch.PreparePlan) uiprotocol.GoalsPreviewOut {
	var execCopy uiprotocol.GoalsPreviewExecutionOut
	if preview.Execution != nil {
		execCopy = *preview.Execution
		execCopy.Workspaces = slices.Clone(preview.Execution.Workspaces)
		execCopy.Verifiers = slices.Clone(preview.Execution.Verifiers)
		execCopy.Combinations = slices.Clone(preview.Execution.Combinations)
		execCopy.Gaps = slices.Clone(preview.Execution.Gaps)
	}
	// 尚未连接持久执行服务：保持 Available=false，仅填入已核实的本机真实档位，供 tui.GoalPlan 展示。
	execCopy.Available = false
	execCopy.Profiles = []uiprotocol.TaskProfileOut{prof}
	if planned != nil && planned.Registered && strings.TrimSpace(planned.ConfigRevision) != "" {
		execCopy.ConfigRevision = strings.TrimSpace(planned.ConfigRevision)
	}
	preview.Execution = &execCopy
	return preview
}

func findManualOption(opts []uiprotocol.GoalsPreviewManualOption, suiteID, suiteRev string) (uiprotocol.GoalsPreviewManualOption, bool) {
	for _, opt := range opts {
		if opt.SuiteID == suiteID && (suiteRev == "" || opt.SuiteRevision == suiteRev) {
			return opt, true
		}
	}
	return uiprotocol.GoalsPreviewManualOption{}, false
}

func findChatAgent(agents []uiprotocol.ChatAgent, ref string) (uiprotocol.ChatAgent, bool) {
	for _, a := range agents {
		if strings.TrimSpace(a.Ref) == ref {
			return a, true
		}
	}
	return uiprotocol.ChatAgent{}, false
}

func findChatAgentForProfile(agents []uiprotocol.ChatAgent, offerAgentRef, selectedAgent string) (uiprotocol.ChatAgent, bool) {
	if offerRef := strings.TrimSpace(offerAgentRef); offerRef != "" {
		if execProfile, ok := uiprotocol.ChatAgentExecutionProfile(offerRef); ok && execProfile == selectedAgent {
			if ca, found := findChatAgent(agents, offerRef); found {
				return ca, true
			}
		}
	}
	if ca, found := findChatAgent(agents, selectedAgent); found {
		return ca, true
	}
	if selectedAgent == backendlaunch.PrepareProfileCodex {
		return findChatAgent(agents, uiprotocol.ChatAgentRefCodexACP)
	}
	return uiprotocol.ChatAgent{}, false
}

func normalizeAndValidateOffer(offer uiprotocol.ChatGoalOffer) (uiprotocol.ChatGoalOffer, []backendlaunch.AcceptanceAssertion, error) {
	norm := uiprotocol.ChatGoalOffer{
		OfferID:   strings.TrimSpace(offer.OfferID),
		CommandID: strings.TrimSpace(offer.CommandID),
		Draft: uiprotocol.GoalStartDraft{
			Title:       strings.TrimSpace(offer.Draft.Title),
			Objective:   strings.TrimSpace(offer.Draft.Objective),
			Constraints: cleanTrimmedSlice(offer.Draft.Constraints),
			Acceptance:  cleanTrimmedSlice(offer.Draft.Acceptance),
			Note:        strings.TrimSpace(offer.Draft.Note),
		},
		Steps: cleanTrimmedSlice(offer.Steps),
		Dimensions: uiprotocol.BoardDimensions{
			Deliverable:  strings.TrimSpace(offer.Dimensions.Deliverable),
			Intent:       strings.TrimSpace(offer.Dimensions.Intent),
			Stage:        strings.TrimSpace(offer.Dimensions.Stage),
			DomainObject: strings.TrimSpace(offer.Dimensions.DomainObject),
		},
	}
	if norm.OfferID == "" {
		return uiprotocol.ChatGoalOffer{}, nil, errors.New("目标提议缺少 offer_id")
	}
	if norm.Draft.Title == "" && norm.Draft.Objective == "" {
		return uiprotocol.ChatGoalOffer{}, nil, errors.New("目标提议缺少题名与正文（draft.title / draft.objective）")
	}
	assertions, normAssertions, err := convertOfferAssertions(offer.Assertions)
	if err != nil {
		return uiprotocol.ChatGoalOffer{}, nil, err
	}
	norm.Assertions = normAssertions
	if offer.Presales != nil {
		if strings.TrimSpace(offer.Presales.RequestedStore) != "" ||
			strings.TrimSpace(offer.Presales.ExpectedSourceRevision) != "" ||
			strings.TrimSpace(offer.Presales.ExpectedSourceDigest) != "" {
			return uiprotocol.ChatGoalOffer{}, nil, errors.New("目标提议不得指定店铺授权或资料修订事实")
		}
		norm.Presales = clonePresalesDemandArgs(offer.Presales)
	}
	return norm, assertions, nil
}

// convertOfferAssertions 严格校验并转换顾问提议中的结构化核验断言，拒绝任意非契约字段组合或越界路径。
func convertOfferAssertions(in []uiprotocol.ChatGoalAssertion) ([]backendlaunch.AcceptanceAssertion, []uiprotocol.ChatGoalAssertion, error) {
	if len(in) == 0 {
		return nil, nil, nil
	}
	out := make([]backendlaunch.AcceptanceAssertion, 0, len(in))
	norm := make([]uiprotocol.ChatGoalAssertion, 0, len(in))
	for i, item := range in {
		kind := strings.TrimSpace(item.Kind)
		name := strings.TrimSpace(item.Name)
		relPath := item.Path
		var canonicalVal json.RawMessage

		switch kind {
		case uiprotocol.ChatGoalAssertionFileContains, uiprotocol.ChatGoalAssertionFileNotContains:
			if len(item.JSONPath) > 0 || len(item.Value) > 0 {
				return nil, nil, fmt.Errorf("第 %d 条核验断言不合法：%s 不能携带 json_path 或 value", i+1, kind)
			}
		case uiprotocol.ChatGoalAssertionJSONEquals:
			if item.Text != "" {
				return nil, nil, fmt.Errorf("第 %d 条核验断言不合法：%s 不能携带 text", i+1, kind)
			}
			if len(item.Value) == 0 || !json.Valid(item.Value) {
				return nil, nil, fmt.Errorf("第 %d 条核验断言不合法：%s 必须提供合法 JSON value", i+1, kind)
			}
			var decoded any
			if err := json.Unmarshal(item.Value, &decoded); err != nil {
				return nil, nil, fmt.Errorf("第 %d 条核验断言的 value 无法解析", i+1)
			}
			var err error
			canonicalVal, err = json.Marshal(decoded)
			if err != nil {
				return nil, nil, fmt.Errorf("第 %d 条核验断言的 value 规范化失败", i+1)
			}
		case uiprotocol.ChatGoalAssertionFileRefs:
			if item.Text != "" || len(item.Value) > 0 {
				return nil, nil, fmt.Errorf("第 %d 条核验断言不合法：%s 不能携带 text 或 value", i+1, kind)
			}
		case uiprotocol.ChatGoalAssertionJSExportEquals:
			if len(item.JSONPath) > 0 {
				return nil, nil, fmt.Errorf("第 %d 条核验断言不合法：%s 不能携带 json_path", i+1, kind)
			}
			if strings.TrimSpace(item.Text) == "" || strings.TrimSpace(item.Text) != item.Text {
				return nil, nil, fmt.Errorf("第 %d 条核验断言不合法：%s 需要不含首尾空白的单个导出名 text", i+1, kind)
			}
			if len(item.Value) == 0 || !json.Valid(item.Value) {
				return nil, nil, fmt.Errorf("第 %d 条核验断言不合法：%s 必须提供合法 JSON value", i+1, kind)
			}
			if err := goalcheck.ValidateJSExport(relPath, item.Text, item.Value); err != nil {
				return nil, nil, fmt.Errorf("第 %d 条核验断言不合法：%w", i+1, err)
			}
			var err error
			canonicalVal, err = canonicalJSExportAssertionValue(item.Value)
			if err != nil {
				return nil, nil, fmt.Errorf("第 %d 条核验断言的 value 规范化失败", i+1)
			}
		default:
			return nil, nil, fmt.Errorf("第 %d 条核验断言类型 %q 不受支持", i+1, kind)
		}

		jp := slices.Clone(item.JSONPath)
		out = append(out, backendlaunch.AcceptanceAssertion{
			Kind:     kind,
			Name:     name,
			Path:     relPath,
			Text:     item.Text,
			JSONPath: jp,
			Value:    canonicalVal,
		})
		norm = append(norm, uiprotocol.ChatGoalAssertion{
			Kind:     kind,
			Name:     name,
			Path:     relPath,
			Text:     item.Text,
			JSONPath: slices.Clone(jp),
			Value:    slices.Clone(canonicalVal),
		})
	}
	if err := backendlaunch.ValidateAssertions(out); err != nil {
		return nil, nil, fmt.Errorf("核验断言未通过安全校验：%w", err)
	}
	return out, norm, nil
}

// canonicalJSExportAssertionValue 用 UseNumber 规范化 js_export_equals 的 value，稳定对象键序并保留
// 数值字面量，与验收准备摘要的语义一致；这里只解析普通 JSON 数据，不读取文件或执行项目代码。
func canonicalJSExportAssertionValue(value json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(value))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("value 含尾随内容")
	}
	canonical, err := json.Marshal(decoded)
	if err != nil {
		return nil, err
	}
	return canonical, nil
}

type goalPlanSummaryInput struct {
	ready             bool
	mode              goalPlanMode
	isPresales        bool
	registeredBackend bool
	workspaceID       string
	workspaceLabel    string
	selectedAgent     string
	profileSource     string
	offerAgentRef     string
	chatL3            *uiprotocol.ChatL3Capability
	chatAgents        []uiprotocol.ChatAgent
	offer             uiprotocol.ChatGoalOffer
	assertions        []backendlaunch.AcceptanceAssertion
	preview           uiprotocol.GoalsPreviewOut
	selectedManualOpt *uiprotocol.GoalsPreviewManualOption
	chosenProfile     *uiprotocol.TaskProfileOut
	chosenCombo       *uiprotocol.TaskCombinationOut
	chosenMaterials   *uiprotocol.GoalsStartMaterialsOut
	prepPlan          *backendlaunch.PreparePlan
	gaps              []string
}

func buildGoalPlanSummary(in goalPlanSummaryInput) []string {
	if in.isPresales {
		return buildPresalesGoalPlanSummary(in)
	}
	var lines []string

	// 1. 摘要
	switch {
	case in.ready && in.mode == goalPlanModeRegistered:
		lines = append(lines, "摘要：已就绪，确认后将复用已登记执行服务创建持久 Topic/Goal 并进入编程套件 DAG 与独立验收。")
	case in.ready && in.mode == goalPlanModePrepare && in.prepPlan != nil && in.prepPlan.Registered:
		lines = append(lines, "摘要：已就绪，确认后将连接/拉起当前工程已登记的受管共享服务，复核配置后创建持久 Topic/Goal 并进入编程套件 DAG。")
	case in.ready && in.mode == goalPlanModePrepare:
		lines = append(lines, "摘要：已就绪，确认后将完成当前工程首次受管登记并拉起共享执行服务，复核配置后进入编程套件 DAG 与独立验收（确认前零副作用）。")
	default:
		lines = append(lines, fmt.Sprintf("摘要：暂不可启动，存在 %d 项缺口待补齐（确认前未创建任何文件、任务或共享服务）。", len(in.gaps)))
	}

	// 2. 目标
	goalLine := fmt.Sprintf("目标：%s（提议 %s）", safeText(in.offer.Draft.Title), safeText(in.offer.OfferID))
	if in.offer.Draft.Objective != "" {
		goalLine += " — " + safeText(in.offer.Draft.Objective)
	}
	lines = append(lines, goalLine)
	if len(in.offer.Draft.Constraints) > 0 {
		lines = append(lines, "约束："+safeText(strings.Join(in.offer.Draft.Constraints, "；")))
	}
	if len(in.offer.Draft.Acceptance) > 0 {
		lines = append(lines, "验收条件："+safeText(strings.Join(in.offer.Draft.Acceptance, "；")))
	}

	// 3. 工程
	projectLine := fmt.Sprintf("工程：%s（工作空间 %s）", safeText(in.workspaceLabel), safeText(in.workspaceID))
	switch {
	case in.chosenCombo != nil:
		projectLine += fmt.Sprintf("；已登记工程 %s（%s），隔离副本执行不回写原件", safeText(in.chosenCombo.WorkspaceLabel), safeText(in.chosenCombo.WorkspaceRef))
	case in.prepPlan != nil && in.prepPlan.Registered:
		projectLine += "；将复用私有目录中的既有受管登记，不改动工程源码"
	case in.prepPlan != nil:
		projectLine += fmt.Sprintf("；首次确认后登记至私有受管目录（准备摘要 %s），不改动工程源码", safeText(in.prepPlan.Digest))
	case !in.registeredBackend:
		projectLine += "；当前尚未连接执行服务"
	}
	lines = append(lines, projectLine)

	// 4. 计划
	if len(in.offer.Steps) > 0 {
		stepParts := make([]string, 0, len(in.offer.Steps))
		for i, s := range in.offer.Steps {
			stepParts = append(stepParts, fmt.Sprintf("%d.%s", i+1, safeText(s)))
		}
		lines = append(lines, "计划："+strings.Join(stepParts, "；"))
	} else {
		lines = append(lines, "计划：未在提议中提供分步实施清单，将按目标正文与验收条件进入编程 DAG。")
	}

	// 5. 套件和选择原因
	lines = append(lines, formatSuiteSummaryLine(in.preview, in.selectedManualOpt))

	// 6. 工具
	if in.selectedManualOpt != nil && len(in.selectedManualOpt.Required) > 0 {
		lines = append(lines, "工具：套件要求 "+safeText(strings.Join(in.selectedManualOpt.Required, "、")))
	} else {
		lines = append(lines, "工具：以当前已授权套件清单为准，未额外开放未登记工具。")
	}
	if resLine := formatGoalHostResourceSummaryLine(previewResources(in.preview)); resLine != "" {
		lines = append(lines, resLine)
	}

	// 6.5 L3 顾问（与 L2 执行 Agent 明确分离）
	if adviserLine := formatL3AdviserSummaryLine(in); adviserLine != "" {
		lines = append(lines, adviserLine)
	}

	// 7. 执行 Agent
	sourceSuffix := formatL2ProfileSourceSuffix(in.profileSource)
	switch {
	case in.chosenProfile != nil:
		agentLine := fmt.Sprintf("执行 Agent：%s（档位 %s · %s",
			safeText(in.chosenProfile.Agent), safeText(in.chosenProfile.Ref), safeText(in.chosenProfile.Label))
		if in.prepPlan != nil && strings.TrimSpace(in.prepPlan.Provider) != "" {
			agentLine += " · 提供方 " + safeText(in.prepPlan.Provider)
		}
		agentLine += "）" + sourceSuffix
		lines = append(lines, agentLine)
	case in.selectedAgent != "":
		if ca, ok := findChatAgentForProfile(in.chatAgents, in.offerAgentRef, in.selectedAgent); ok {
			status := "基础 Agent 可用"
			if !ca.Available {
				status = "基础 Agent 不可用：" + safeText(ca.UnavailableReason)
			}
			lines = append(lines, fmt.Sprintf("执行 Agent：%s（%s，%s）%s",
				safeText(in.selectedAgent), safeText(ca.Label), status, sourceSuffix))
		} else {
			lines = append(lines, fmt.Sprintf("执行 Agent：%s（确认后按该选定档位登记与核实，不隐式切换）%s",
				safeText(in.selectedAgent), sourceSuffix))
		}
	default:
		lines = append(lines, "执行 Agent：未选定（需用户显式选定 mcode、codex 或 pi）。")
	}

	// 8. 模型引用（绝不使用固定模型或假数据）
	switch {
	case in.chosenProfile != nil:
		modelLine := fmt.Sprintf("模型引用：%s（模型 %s",
			safeText(in.chosenProfile.ModelRef), safeText(in.chosenProfile.Model))
		if in.prepPlan != nil {
			if prov := strings.TrimSpace(in.prepPlan.Provider); prov != "" {
				modelLine += " · 提供方 " + safeText(prov)
			}
			if stamp := strings.TrimSpace(in.prepPlan.CredentialStamp); stamp != "" {
				short := stamp
				if len(short) > 12 {
					short = short[:12]
				}
				modelLine += " · 配置指纹 " + safeText(short)
			}
		}
		modelLine += "）"
		lines = append(lines, modelLine)
	case in.prepPlan != nil && in.prepPlan.ProfileStatus != backendlaunch.PrepareProfileReady:
		reason := strings.TrimSpace(in.prepPlan.ProfileReason)
		if reason == "" {
			reason = "本机未配置可用模型"
		}
		lines = append(lines, "模型引用：不可用（"+safeText(reason)+"）")
	case in.selectedAgent != "":
		lines = append(lines, "模型引用：未确定（本机尚未核实可用执行档位，不伪造已配置）。")
	default:
		lines = append(lines, "模型引用：未确定（尚未选定执行 Agent 档位）。")
	}

	// 9. 风险与外发
	var riskParts []string
	if in.selectedManualOpt != nil && len(in.selectedManualOpt.Effects) > 0 {
		riskParts = append(riskParts, safeText(strings.Join(in.selectedManualOpt.Effects, "、")))
	}
	if in.chosenProfile != nil {
		if in.chosenProfile.Network {
			dest := strings.TrimSpace(in.chosenProfile.Destination)
			if dest == "" {
				dest = strings.TrimSpace(in.chosenProfile.NetworkMode)
			}
			riskParts = append(riskParts, "模型/网络外发："+safeText(dest))
		} else {
			riskParts = append(riskParts, "容器隔离执行（按已登记网络策略："+safeText(in.chosenProfile.NetworkMode)+"）")
		}
		if !in.registeredBackend {
			riskParts = append(riskParts, "确认后拉起本机受管共享服务并在隔离副本执行")
		}
	} else {
		riskParts = append(riskParts, "确认后拉起本机受管共享服务并在隔离副本执行，模型调用可能按本机 Agent 真实配置外发")
	}
	riskParts = append(riskParts, "本次确认仅覆盖目标启动，不授予后续步骤自动批准权限")
	lines = append(lines, "风险与外发："+strings.Join(riskParts, "；"))

	// 10. 用量
	lines = append(lines, "用量：当前尚未启动执行，实际耗时与费用为 0（以启动后按目标累计的真实记录为准，不虚构报价）。")

	// 11. 核验断言
	lines = append(lines, formatAssertionSummaryLine(in.assertions, in.chosenCombo, in.prepPlan))

	return lines
}

func formatSuiteSummaryLine(preview uiprotocol.GoalsPreviewOut, manualOpt *uiprotocol.GoalsPreviewManualOption) string {
	if preview.Suggestion == nil {
		return "套件和选择原因：当前无可用套件建议（授权目录为空或预置套件未授权）。"
	}
	sug := preview.Suggestion
	if sug.NeedsClarify {
		var candNames []string
		for _, c := range sug.Candidates {
			name := c.Name
			if name == "" {
				name = c.SuiteID
			}
			candNames = append(candNames, fmt.Sprintf("%s（%s）", safeText(name), safeText(c.SuiteID)))
		}
		base := "套件和选择原因：尚未定案（存在歧义或无唯一匹配，不会自动选第一个）"
		if len(candNames) > 0 {
			base += "；候选：" + strings.Join(candNames, "、")
		}
		if strings.TrimSpace(sug.Reason) != "" {
			base += "；原因：" + safeText(sug.Reason)
		}
		return base
	}
	name := sug.Recommended
	if manualOpt != nil && strings.TrimSpace(manualOpt.Name) != "" {
		name = manualOpt.Name
	}
	line := fmt.Sprintf("套件和选择原因：%s（%s@%s）", safeText(name), safeText(sug.Recommended), safeText(sug.RecommendedRev))
	if strings.TrimSpace(sug.DecidedBy) != "" {
		line += "；来源：" + safeText(sug.DecidedBy)
	}
	if strings.TrimSpace(sug.Reason) != "" {
		line += "；原因：" + safeText(sug.Reason)
	}
	if preview.Dimensions != nil && !goalBoardDimsEmpty(*preview.Dimensions) {
		line += "；维度：" + formatDimensionsLabel(*preview.Dimensions)
	}
	return line
}

func formatDimensionsLabel(d uiprotocol.BoardDimensions) string {
	var parts []string
	if d.Deliverable != "" {
		parts = append(parts, "deliverable="+safeText(d.Deliverable))
	}
	if d.Intent != "" {
		parts = append(parts, "intent="+safeText(d.Intent))
	}
	if d.Stage != "" {
		parts = append(parts, "stage="+safeText(d.Stage))
	}
	if d.DomainObject != "" {
		parts = append(parts, "domain_object="+safeText(d.DomainObject))
	}
	return strings.Join(parts, ",")
}

func formatAssertionSummaryLine(assertions []backendlaunch.AcceptanceAssertion, combo *uiprotocol.TaskCombinationOut, prep *backendlaunch.PreparePlan) string {
	var parts []string
	if combo != nil {
		label := fmt.Sprintf("已绑定验收器 %s（%s）", safeText(combo.VerifierLabel), safeText(combo.VerifierRef))
		if len(combo.AllowedPaths) > 0 {
			label += "，允许路径：" + safeText(strings.Join(combo.AllowedPaths, "、"))
		}
		parts = append(parts, label)
	} else if prep != nil && prep.Registered && len(prep.ExistingVerifiers) > 0 {
		parts = append(parts, "复用既有验收器："+safeText(strings.Join(prep.ExistingVerifiers, "、")))
	}
	if len(assertions) > 0 {
		var items []string
		for _, a := range assertions {
			items = append(items, formatAssertionDetail(a))
		}
		parts = append(parts, fmt.Sprintf("声明式核验断言 %d 条：%s", len(assertions), strings.Join(items, "；")))
		if prep != nil && prep.Registered {
			if prep.ManagedVerifier {
				parts = append(parts, "本次断言由系统固定断言验收器按本目标核对，不沿用旧目标的自动断言")
			} else {
				parts = append(parts, "既有工程自定义检查继续执行；新断言另行核对，不以旧检查通过替代")
			}
		}
		if (prep == nil || prep.Registered) && hasJSExportAssertion(assertions) {
			parts = append(parts, "注意：既有验收器是否支持 js_export_equals 未核实；本计划不会把旧验收器当作该行为检查，需确认验收器已支持或改用声明式独立验收")
		}
	}
	if len(parts) == 0 {
		return "核验断言：无（缺少可机器核验的独立验收绑定）。"
	}
	return "核验断言：" + strings.Join(parts, "；")
}

// hasJSExportAssertion 判断计划是否包含命名导出行为断言，用于避免把既有验收器误报为已覆盖该行为。
func hasJSExportAssertion(assertions []backendlaunch.AcceptanceAssertion) bool {
	for _, a := range assertions {
		if a.Kind == backendlaunch.AssertJSExportEquals {
			return true
		}
	}
	return false
}

// formatAssertionDetail 生成终端确认摘要中的单条断言说明，明确区分逐字文本检查与命名导出行为检查。
// js_export_equals 只展示隔离验收将调用的导出名、入参与预期返回值，不在预览中执行任何脚本。
func formatAssertionDetail(a backendlaunch.AcceptanceAssertion) string {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = a.Kind
	}
	switch a.Kind {
	case backendlaunch.AssertFileContains:
		return fmt.Sprintf("文本检查 %s（%s 包含 %q）", safeText(name), safeText(a.Path), a.Text)
	case backendlaunch.AssertFileNotContains:
		return fmt.Sprintf("文本检查 %s（%s 不包含 %q）", safeText(name), safeText(a.Path), a.Text)
	case backendlaunch.AssertJSONEquals:
		return fmt.Sprintf("值检查 %s（%s 字段 %s = %s）", safeText(name), safeText(a.Path),
			safeText(strings.Join(a.JSONPath, ".")), safeText(string(a.Value)))
	case backendlaunch.AssertFileRefs:
		return fmt.Sprintf("引用检查 %s（%s 字段 %s）", safeText(name), safeText(a.Path),
			safeText(strings.Join(a.JSONPath, ".")))
	case backendlaunch.AssertJSExportEquals:
		var value struct {
			Args     []json.RawMessage `json:"args"`
			Expected json.RawMessage   `json:"expected"`
		}
		if err := json.Unmarshal(a.Value, &value); err != nil {
			return fmt.Sprintf("行为检查 %s（%s 导出 %s；入参与预期不可解析）", safeText(name), safeText(a.Path), safeText(a.Text))
		}
		args := make([]string, 0, len(value.Args))
		for _, arg := range value.Args {
			args = append(args, string(arg))
		}
		return fmt.Sprintf("行为检查 %s（%s 导出 %s；入参 [%s]；预期 %s；仅隔离验收容器内调用，预览不执行）",
			safeText(name), safeText(a.Path), safeText(a.Text), safeText(strings.Join(args, ", ")), safeText(string(value.Expected)))
	default:
		return safeText(name + "（" + a.Kind + ":" + a.Path + "）")
	}
}

type goalPlanDigestInput struct {
	workspaceID        string
	profile            string
	mode               goalPlanMode
	expectedInstanceID string
	expectedConfigRev  string
	// conversationRef 与 agentRef 是产出提议的受信原会话与顾问身份，纳入摘要后
	// 不同对话或不同顾问即使提议内容完全相同也绝不可能共用同一摘要。
	conversationRef string
	agentRef        string
	offer           uiprotocol.ChatGoalOffer
	startArgs       uiprotocol.GoalsStartArgs
	preview         uiprotocol.GoalsPreviewOut
	chosenProfile   *uiprotocol.TaskProfileOut
	chosenCombo     *uiprotocol.TaskCombinationOut
	chosenMaterials *uiprotocol.GoalsStartMaterialsOut
	prepPlan        *backendlaunch.PreparePlan
	choiceDigest    string
	ready           bool
	gaps            []string
}

type goalPlanDigestPayload struct {
	Version            int                                `json:"version"`
	WorkspaceID        string                             `json:"workspace_id"`
	Profile            string                             `json:"profile"`
	Mode               goalPlanMode                       `json:"mode"`
	ExpectedInstanceID string                             `json:"expected_instance_id"`
	ExpectedConfigRev  string                             `json:"expected_config_rev,omitempty"`
	ConversationRef    string                             `json:"conversation_ref,omitempty"`
	AgentRef           string                             `json:"agent_ref,omitempty"`
	Offer              uiprotocol.ChatGoalOffer           `json:"offer"`
	StartArgs          goalStartArgsDigestPayload         `json:"start_args"`
	PreviewInstanceID  string                             `json:"preview_instance_id"`
	PreviewWorkspace   *uiprotocol.WorkspaceIdentityOut   `json:"preview_workspace,omitempty"`
	PreviewScope       *uiprotocol.GoalsPreviewScopeOut   `json:"preview_scope,omitempty"`
	PreviewSuggestion  *goalSuggestionDigestPayload       `json:"preview_suggestion,omitempty"`
	ChosenProfile      *uiprotocol.TaskProfileOut         `json:"chosen_profile,omitempty"`
	ChosenCombo        *uiprotocol.TaskCombinationOut     `json:"chosen_combo,omitempty"`
	ChosenMaterials    *uiprotocol.GoalsStartMaterialsOut `json:"chosen_materials,omitempty"`
	PreparePlan        *goalPrepareDigestPayload          `json:"prepare_plan,omitempty"`
	ChoiceDigest       string                             `json:"choice_digest,omitempty"`
	Ready              bool                               `json:"ready"`
	Gaps               []string                           `json:"gaps,omitempty"`
}

type goalStartArgsDigestPayload struct {
	ExpectedBackendInstanceID string                         `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string                         `json:"expected_workspace_id,omitempty"`
	ExpectedConfigRevision    string                         `json:"expected_config_revision,omitempty"`
	TopicID                   string                         `json:"topic_id,omitempty"`
	TopicTitle                string                         `json:"topic_title,omitempty"`
	TopicSummary              string                         `json:"topic_summary,omitempty"`
	GoalID                    string                         `json:"goal_id,omitempty"`
	ExpectedGoalRevision      uint64                         `json:"expected_goal_revision,omitempty"`
	Draft                     uiprotocol.GoalStartDraft      `json:"draft"`
	SuiteID                   string                         `json:"suite_id"`
	SuiteRevision             string                         `json:"suite_revision"`
	Dimensions                *uiprotocol.BoardDimensions    `json:"dimensions,omitempty"`
	Presales                  *uiprotocol.PresalesDemandArgs `json:"presales,omitempty"`
	ProfileRef                string                         `json:"profile_ref,omitempty"`
	WorkspaceRef              string                         `json:"workspace_ref,omitempty"`
	VerifierRef               string                         `json:"verifier_ref,omitempty"`
	ReadRefs                  []string                       `json:"read_refs,omitempty"`
	DeadlineSeconds           int                            `json:"deadline_seconds,omitempty"`
	Assertions                []goalcheck.Assertion          `json:"assertions,omitempty"`
}

type goalSuggestionDigestPayload struct {
	Recommended    string `json:"recommended,omitempty"`
	RecommendedRev string `json:"recommended_rev,omitempty"`
	Status         string `json:"status,omitempty"`
	NeedsClarify   bool   `json:"needs_clarify,omitempty"`
}

type goalPrepareDigestPayload struct {
	WorkspaceID       string   `json:"workspace_id"`
	Registered        bool     `json:"registered"`
	ConfigRevision    string   `json:"config_revision,omitempty"`
	Profile           string   `json:"profile"`
	ProfileStatus     string   `json:"profile_status"`
	ProfileRef        string   `json:"profile_ref,omitempty"`
	Provider          string   `json:"provider,omitempty"`
	Model             string   `json:"model,omitempty"`
	ModelRef          string   `json:"model_ref,omitempty"`
	CredentialStamp   string   `json:"credential_stamp,omitempty"`
	ProfileDigest     string   `json:"profile_digest,omitempty"`
	Digest            string   `json:"digest"`
	ExistingVerifiers []string `json:"existing_verifiers,omitempty"`
}

func computeGoalPlanDigest(in goalPlanDigestInput) (string, error) {
	payload := goalPlanDigestPayload{
		Version:            goalPlanDigestVersion,
		WorkspaceID:        in.workspaceID,
		Profile:            in.profile,
		Mode:               in.mode,
		ExpectedInstanceID: in.expectedInstanceID,
		ExpectedConfigRev:  in.expectedConfigRev,
		ConversationRef:    strings.TrimSpace(in.conversationRef),
		AgentRef:           strings.TrimSpace(in.agentRef),
		Offer:              in.offer,
		StartArgs: goalStartArgsDigestPayload{
			ExpectedBackendInstanceID: in.startArgs.ExpectedBackendInstanceID,
			ExpectedWorkspaceID:       in.startArgs.ExpectedWorkspaceID,
			ExpectedConfigRevision:    in.startArgs.ExpectedConfigRevision,
			TopicID:                   in.startArgs.TopicID,
			TopicTitle:                in.startArgs.TopicTitle,
			TopicSummary:              in.startArgs.TopicSummary,
			GoalID:                    in.startArgs.GoalID,
			ExpectedGoalRevision:      in.startArgs.ExpectedGoalRevision,
			Draft:                     in.startArgs.Draft,
			SuiteID:                   in.startArgs.SuiteID,
			SuiteRevision:             in.startArgs.SuiteRevision,
			Dimensions:                in.startArgs.Dimensions,
			Presales:                  in.startArgs.Presales,
			ProfileRef:                in.startArgs.ProfileRef,
			WorkspaceRef:              in.startArgs.WorkspaceRef,
			VerifierRef:               in.startArgs.VerifierRef,
			ReadRefs:                  in.startArgs.ReadRefs,
			DeadlineSeconds:           in.startArgs.DeadlineSeconds,
			Assertions:                acceptanceAssertionsFromChat(in.startArgs.Assertions),
		},
		PreviewInstanceID: in.preview.InstanceID,
		PreviewWorkspace:  in.preview.Workspace,
		PreviewScope:      in.preview.Scope,
		ChosenProfile:     in.chosenProfile,
		ChosenCombo:       in.chosenCombo,
		ChosenMaterials:   in.chosenMaterials,
		ChoiceDigest:      in.choiceDigest,
		Ready:             in.ready,
		Gaps:              in.gaps,
	}
	if in.preview.Suggestion != nil {
		payload.PreviewSuggestion = &goalSuggestionDigestPayload{
			Recommended:    in.preview.Suggestion.Recommended,
			RecommendedRev: in.preview.Suggestion.RecommendedRev,
			Status:         in.preview.Suggestion.Status,
			NeedsClarify:   in.preview.Suggestion.NeedsClarify,
		}
	}
	if in.prepPlan != nil {
		payload.PreparePlan = &goalPrepareDigestPayload{
			WorkspaceID:       in.prepPlan.WorkspaceID,
			Registered:        in.prepPlan.Registered,
			ConfigRevision:    in.prepPlan.ConfigRevision,
			Profile:           in.prepPlan.Profile,
			ProfileStatus:     in.prepPlan.ProfileStatus,
			ProfileRef:        in.prepPlan.ProfileRef,
			Provider:          in.prepPlan.Provider,
			Model:             in.prepPlan.Model,
			ModelRef:          in.prepPlan.ModelRef,
			CredentialStamp:   in.prepPlan.CredentialStamp,
			ProfileDigest:     in.prepPlan.ProfileDigest,
			Digest:            in.prepPlan.Digest,
			ExistingVerifiers: in.prepPlan.ExistingVerifiers,
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "gp-" + hex.EncodeToString(sum[:16]), nil
}

func cleanTrimmedSlice(items []string) []string {
	var out []string
	for _, s := range items {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func goalBoardDimsEmpty(d uiprotocol.BoardDimensions) bool {
	return d.Deliverable == "" && d.Intent == "" && d.Stage == "" && d.DomainObject == ""
}

func sanitizeProjectLabel(raw string) string {
	s := safeText(strings.TrimSpace(raw))
	if s == "" || s == "." || s == "/" {
		return "workspace"
	}
	return s
}

func cloneGoalStartDraft(d uiprotocol.GoalStartDraft) uiprotocol.GoalStartDraft {
	return uiprotocol.GoalStartDraft{
		Title:       d.Title,
		Objective:   d.Objective,
		Constraints: slices.Clone(d.Constraints),
		Acceptance:  slices.Clone(d.Acceptance),
		Note:        d.Note,
	}
}

func cloneBoardDimensions(d *uiprotocol.BoardDimensions) *uiprotocol.BoardDimensions {
	if d == nil {
		return nil
	}
	cp := *d
	return &cp
}

func cloneChatGoalOffer(o uiprotocol.ChatGoalOffer) uiprotocol.ChatGoalOffer {
	out := uiprotocol.ChatGoalOffer{
		OfferID:    o.OfferID,
		CommandID:  o.CommandID,
		Draft:      cloneGoalStartDraft(o.Draft),
		Steps:      slices.Clone(o.Steps),
		Dimensions: o.Dimensions,
		Presales:   clonePresalesDemandArgs(o.Presales),
	}
	if len(o.Assertions) > 0 {
		out.Assertions = make([]uiprotocol.ChatGoalAssertion, len(o.Assertions))
		for i, a := range o.Assertions {
			out.Assertions[i] = uiprotocol.ChatGoalAssertion{
				Kind:     a.Kind,
				Name:     a.Name,
				Path:     a.Path,
				Text:     a.Text,
				JSONPath: slices.Clone(a.JSONPath),
				Value:    slices.Clone(a.Value),
			}
		}
	}
	return out
}

func cloneAcceptanceAssertions(in []backendlaunch.AcceptanceAssertion) []backendlaunch.AcceptanceAssertion {
	if len(in) == 0 {
		return nil
	}
	out := make([]backendlaunch.AcceptanceAssertion, len(in))
	for i, a := range in {
		out[i] = backendlaunch.AcceptanceAssertion{
			Kind:     a.Kind,
			Name:     a.Name,
			Path:     a.Path,
			Text:     a.Text,
			JSONPath: slices.Clone(a.JSONPath),
			Value:    slices.Clone(a.Value),
		}
	}
	return out
}

func clonePreparePlan(p *backendlaunch.PreparePlan) *backendlaunch.PreparePlan {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Assertions = cloneAcceptanceAssertions(p.Assertions)
	cp.ExistingVerifiers = slices.Clone(p.ExistingVerifiers)
	return &cp
}

func clonePreparedInfo(in *backendlaunch.PreparedInfo) *backendlaunch.PreparedInfo {
	if in == nil {
		return nil
	}
	cp := *in
	if cloned := clonePreparePlan(&in.Plan); cloned != nil {
		cp.Plan = *cloned
	}
	return &cp
}

func cloneGoalsStartArgs(a uiprotocol.GoalsStartArgs) uiprotocol.GoalsStartArgs {
	cp := a
	cp.Draft = cloneGoalStartDraft(a.Draft)
	cp.Dimensions = cloneBoardDimensions(a.Dimensions)
	cp.Presales = clonePresalesDemandArgs(a.Presales)
	cp.ReadRefs = slices.Clone(a.ReadRefs)
	cp.Assertions = cloneChatGoalAssertions(a.Assertions)
	return cp
}

func cloneTaskProfile(p *uiprotocol.TaskProfileOut) *uiprotocol.TaskProfileOut {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneTaskCombinationVal(c uiprotocol.TaskCombinationOut) uiprotocol.TaskCombinationOut {
	cp := c
	cp.ReadOnly = slices.Clone(c.ReadOnly)
	cp.AllowedPaths = slices.Clone(c.AllowedPaths)
	cp.Checks = slices.Clone(c.Checks)
	return cp
}

func cloneTaskCombination(c *uiprotocol.TaskCombinationOut) *uiprotocol.TaskCombinationOut {
	if c == nil {
		return nil
	}
	cp := cloneTaskCombinationVal(*c)
	return &cp
}

func sortedStringsCopy(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

const presalesPolicyInterceptPrefix = "顾客条件政策预检拦截："

// verifyPresalesPlanMaterials 核验预览返回的售前单店资料是否真实可用，绝不静默回退到演示资料。
func verifyPresalesPlanMaterials(m *uiprotocol.GoalsStartMaterialsOut) (*uiprotocol.GoalsStartMaterialsOut, []string) {
	if m == nil {
		return nil, []string{"未能核实当前工作区的售前单店资料状态，暂不可启动（不会自动使用演示资料）；请先在单店资料管理（终端按 F2 进入，或网页工作台）完成资料目录预检并确认发布后重新核实。"}
	}
	switch m.Kind {
	case uiprotocol.GoalsStartMaterialsFormal:
		if !m.FormalImported || m.Synthetic || strings.TrimSpace(m.Store) == "" || strings.TrimSpace(m.Team) == "" {
			return nil, []string{"正式单店资料元数据不完整或状态异常，无法启动（不会自动使用演示资料）；请先在单店资料管理中重新预检并确认发布。"}
		}
		return clonePresalesMaterials(m), nil
	case uiprotocol.GoalsStartMaterialsDemo:
		if !m.Synthetic || m.FormalImported {
			return nil, []string{"演示资料状态异常，无法启动；请先在单店资料管理中核实正式单店资料或重新确认演练模式。"}
		}
		return clonePresalesMaterials(m), nil
	default:
		var out []string
		for _, g := range m.Gaps {
			if clean := sanitizePresalesUserGap(g); clean != "" && !slices.Contains(out, clean) {
				out = append(out, clean)
			}
		}
		if len(out) == 0 {
			out = []string{"当前工作区尚未配置可用的正式单店资料，暂不可启动（不会自动使用演示资料）；请先在单店资料管理（终端按 F2 进入，或网页工作台）完成资料目录预检并确认发布。"}
		}
		return nil, out
	}
}

func formatPresalesNotReadyGap(opt uiprotocol.GoalsPreviewManualOption, m *uiprotocol.GoalsStartMaterialsOut) string {
	if m != nil && m.Kind != uiprotocol.GoalsStartMaterialsFormal && m.Kind != uiprotocol.GoalsStartMaterialsDemo {
		for _, g := range m.Gaps {
			if clean := sanitizePresalesUserGap(g); clean != "" {
				return clean
			}
		}
	}
	if clean := sanitizePresalesUserGap(opt.Reason); clean != "" {
		return clean
	}
	return "当前工作区尚未配置可用的正式单店资料，暂不可启动（不会自动使用演示资料）；请先在单店资料管理（终端按 F2 进入，或网页工作台）完成资料目录预检并确认发布。"
}

func extractPresalesPolicyIntercepts(notes []string) []string {
	var out []string
	for _, note := range notes {
		trimmed := strings.TrimSpace(note)
		if !strings.HasPrefix(trimmed, presalesPolicyInterceptPrefix) {
			continue
		}
		msg := sanitizePresalesUserGap(strings.TrimPrefix(trimmed, presalesPolicyInterceptPrefix))
		if msg != "" && !slices.Contains(out, msg) {
			out = append(out, msg)
		}
	}
	return out
}

func sanitizePresalesUserGap(raw string) string {
	s := safeText(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if strings.Contains(s, "T62") || strings.Contains(s, "OpenAuthorizedPresalesDeps") || strings.Contains(s, "suiterun") {
		return "请先在单店资料管理（终端按 F2 进入，或网页工作台）核实并发布正式单店资料后重试。"
	}
	replacer := strings.NewReplacer(
		"ui.presales.preflight/publish", "单店资料管理预检与发布",
		"ui.presales.preflight 与 ui.presales.publish", "单店资料管理预检与发布",
		"ui.presales.preflight", "单店资料预检",
		"ui.presales.publish", "单店资料发布",
		"ui.presales.select", "单店资料选择",
		"ui.goals.start", "确认执行",
		"ui.goals.preview", "查看任务详情",
	)
	return strings.TrimSpace(replacer.Replace(s))
}

func buildPresalesGoalPlanSummary(in goalPlanSummaryInput) []string {
	var lines []string

	// 1. 摘要
	switch {
	case in.ready && in.chosenMaterials != nil && in.chosenMaterials.FormalImported && !in.chosenMaterials.Synthetic:
		lines = append(lines, "摘要：已就绪，确认后将使用当前授权单店正式资料创建持久议题与售前目标，缺项将在原目标追问澄清，仅交付待人工复核草稿（绝不自动外发或下单）。")
	case in.ready && in.chosenMaterials != nil && in.chosenMaterials.Synthetic:
		lines = append(lines, "摘要：已就绪（当前为用户显式选择的合成演示模式，非真实门店事实），确认后将创建持久议题与售前目标，仅用于人工复核演练（绝不自动外发或下单）。")
	default:
		lines = append(lines, fmt.Sprintf("摘要：暂不可启动，存在 %d 项缺口待补齐（确认前未创建目标、未查询商品，也未回退到演示资料）。", len(in.gaps)))
	}

	// 2. 目标
	goalLine := fmt.Sprintf("目标：%s（提议 %s）", safeText(in.offer.Draft.Title), safeText(in.offer.OfferID))
	if in.offer.Draft.Objective != "" {
		goalLine += " — " + safeText(in.offer.Draft.Objective)
	}
	lines = append(lines, goalLine)
	if len(in.offer.Draft.Constraints) > 0 {
		lines = append(lines, "约束："+safeText(strings.Join(in.offer.Draft.Constraints, "；")))
	}
	if len(in.offer.Draft.Acceptance) > 0 {
		lines = append(lines, "验收条件："+safeText(strings.Join(in.offer.Draft.Acceptance, "；")))
	}

	// 3. 工程与工作空间
	lines = append(lines, fmt.Sprintf("工程：%s（工作空间 %s）；售前客服套件直接使用当前工作区持久化目标簿与单店资料，不要求编程工程副本或容器服务",
		safeText(in.workspaceLabel), safeText(in.workspaceID)))

	// 4. 单店资料与授权
	mat := in.chosenMaterials
	if mat == nil {
		mat = in.preview.PresalesMaterials
	}
	switch {
	case mat != nil && mat.Kind == uiprotocol.GoalsStartMaterialsFormal && mat.FormalImported && !mat.Synthetic:
		matLine := fmt.Sprintf("单店资料：正式单店 %s / 团队 %s", safeText(mat.Store), safeText(mat.Team))
		if mat.Revision != "" {
			matLine += " · 版本 v" + safeText(mat.Revision)
		}
		if mat.Source != "" {
			matLine += " · 来源 " + safeText(mat.Source)
		}
		if mat.Currency != "" {
			matLine += " · 币种 " + safeText(mat.Currency)
		}
		if mat.ExpiresAt != "" {
			matLine += " · 有效期至 " + safeText(mat.ExpiresAt)
		}
		lines = append(lines, matLine)
	case mat != nil && mat.Kind == uiprotocol.GoalsStartMaterialsDemo && mat.Synthetic:
		lines = append(lines, "单店资料：用户显式选择的合成演示资料（非真实门店事实，仅用于人工审核演练）。")
	default:
		lines = append(lines, "单店资料：当前不可用（不会自动回退演示资料；请先在单店资料管理中预检并确认发布）。")
	}

	// 5. 顾客可核实条件与缺项
	if d := in.preview.PresalesDemand; d != nil {
		var parts []string
		if d.BudgetFen != nil && *d.BudgetFen > 0 {
			cur := strings.TrimSpace(d.Currency)
			if cur == "" {
				cur = "CNY"
			}
			parts = append(parts, fmt.Sprintf("预算上限 %s %.2f", safeText(cur), float64(*d.BudgetFen)/100.0))
		}
		if d.Occasion != "" {
			parts = append(parts, "场合 "+safeText(d.Occasion))
		}
		if d.Limit > 0 {
			parts = append(parts, fmt.Sprintf("款数 %d", d.Limit))
		}
		if len(d.Preferences) > 0 {
			parts = append(parts, "偏好 "+safeText(strings.Join(d.Preferences, "、")))
		}
		if len(d.Missing) > 0 {
			parts = append(parts, "待原目标追问缺项："+formatPresalesMissingLabels(d.Missing)+"（确认前不查询商品）")
		}
		if len(parts) > 0 {
			lines = append(lines, "顾客条件："+strings.Join(parts, "；"))
		}
	}

	// 6. 计划
	if len(in.offer.Steps) > 0 {
		stepParts := make([]string, 0, len(in.offer.Steps))
		for i, s := range in.offer.Steps {
			stepParts = append(stepParts, fmt.Sprintf("%d.%s", i+1, safeText(s)))
		}
		lines = append(lines, "计划："+strings.Join(stepParts, "；"))
	} else {
		lines = append(lines, "计划：按当前授权单店资料核实顾客条件，缺项在原目标追问澄清后起草待人工复核回复草稿。")
	}

	// 7. 套件与工具
	lines = append(lines, formatSuiteSummaryLine(in.preview, in.selectedManualOpt))
	if in.selectedManualOpt != nil && len(in.selectedManualOpt.Required) > 0 {
		lines = append(lines, "工具：套件要求 "+safeText(strings.Join(in.selectedManualOpt.Required, "、")))
	} else {
		lines = append(lines, "工具：以当前已授权售前客服资料清单为准，未额外开放外部发送或交易工具。")
	}
	if resLine := formatGoalHostResourceSummaryLine(previewResources(in.preview)); resLine != "" {
		lines = append(lines, resLine)
	}
	if adviserLine := formatL3AdviserSummaryLine(in); adviserLine != "" {
		lines = append(lines, adviserLine)
	}

	// 8. 执行方式（明确不要求编程模型/工程/验收器绑定）
	lines = append(lines, "执行方式：售前客服草稿工作流（无需绑定编程执行 Agent、模型档位或独立代码验收器）。")

	// 9. 风险与外发
	lines = append(lines, "风险与外发：仅限当前授权单店在售有货资料，严禁跨店借货；仅生成待人工复核草稿，系统绝不自动外发消息、代下单、收款或办理售后；本次确认仅覆盖目标启动，不授予后续步骤自动批准权限。")

	// 10. 用量
	lines = append(lines, "用量：当前尚未启动，未查询商品，实际调用次数为 0。")

	return lines
}

func formatPresalesMissingLabels(missing []string) string {
	labels := make([]string, 0, len(missing))
	for _, field := range missing {
		switch strings.TrimSpace(field) {
		case "budget":
			labels = append(labels, "单件预算")
		case "currency":
			labels = append(labels, "币种")
		case "limit":
			labels = append(labels, "推荐款数")
		case "occasion":
			labels = append(labels, "使用场合")
		default:
			if t := safeText(strings.TrimSpace(field)); t != "" {
				labels = append(labels, t)
			}
		}
	}
	return strings.Join(labels, "、")
}

func clonePresalesMaterials(m *uiprotocol.GoalsStartMaterialsOut) *uiprotocol.GoalsStartMaterialsOut {
	if m == nil {
		return nil
	}
	cp := *m
	cp.Brands = slices.Clone(m.Brands)
	cp.Gaps = slices.Clone(m.Gaps)
	return &cp
}

func clonePresalesDemandArgs(d *uiprotocol.PresalesDemandArgs) *uiprotocol.PresalesDemandArgs {
	if d == nil {
		return nil
	}
	cp := *d
	if d.BudgetFen != nil {
		v := *d.BudgetFen
		cp.BudgetFen = &v
	}
	cp.Preferences = slices.Clone(d.Preferences)
	cp.Constraints = slices.Clone(d.Constraints)
	return &cp
}

func formatL3AdviserSummaryLine(in goalPlanSummaryInput) string {
	if in.offerAgentRef == uiprotocol.ChatAgentRefL3Model {
		modelName := ""
		if in.chatL3 != nil && strings.TrimSpace(in.chatL3.Model) != "" {
			modelName = strings.TrimSpace(in.chatL3.Model)
		} else if ca, ok := findChatAgent(in.chatAgents, uiprotocol.ChatAgentRefL3Model); ok {
			modelName = strings.TrimSpace(ca.DefaultModel)
		}
		if modelName != "" {
			return fmt.Sprintf("L3 顾问：独立推理模型（%s，与 L2 执行 Agent 独立）", safeText(modelName))
		}
		return "L3 顾问：独立推理模型（l3-model，与 L2 执行 Agent 独立）"
	}
	if in.chatL3 != nil && in.chatL3.Mode == uiprotocol.ChatL3ModeFixedAdviser &&
		in.offerAgentRef == in.chatL3.AdviserAgent && strings.TrimSpace(in.chatL3.Model) != "" {
		return fmt.Sprintf("L3 顾问：固定顾问 %s（模型 %s）", safeText(in.offerAgentRef), safeText(in.chatL3.Model))
	}
	return ""
}

func previewResources(preview uiprotocol.GoalsPreviewOut) *uiprotocol.ResourceSuggestions {
	if preview.Resources != nil {
		return preview.Resources
	}
	if preview.Suggestion != nil && preview.Suggestion.Resources != nil {
		return preview.Suggestion.Resources
	}
	return nil
}

// formatGoalHostResourceSummaryLine 将只读资源/工具召回压缩为一行可选参考摘要：
// 严格区分未配置（未检索）与已检索无匹配、区分就绪工具与不可用工具，不把可选缺项混作阻塞原因。
func formatGoalHostResourceSummaryLine(res *uiprotocol.ResourceSuggestions) string {
	if res == nil {
		return ""
	}
	groups := []struct {
		label string
		group uiprotocol.ResourceSuggestionGroup
	}{
		{"知识", res.Knowledge},
		{"核验经验", res.Experiences},
		{"工具", res.Tools},
	}
	parts := make([]string, 0, len(groups))
	for _, g := range groups {
		parts = append(parts, formatGoalHostResourceGroupShort(g.label, g.group))
	}
	return "资源与工具参考（可选，不阻断启动；不自动安装、授权或外发私有上下文）：" + strings.Join(parts, " · ")
}

func formatGoalHostResourceGroupShort(label string, g uiprotocol.ResourceSuggestionGroup) string {
	status := strings.TrimSpace(g.Status)
	total := len(g.Candidates)
	readyCnt := 0
	autoPrepCnt := 0
	for _, c := range g.Candidates {
		if c.Available && strings.TrimSpace(c.Status) == uiprotocol.ResourceCandidateReady {
			readyCnt++
		} else if isGoalHostAutoPrepareCandidate(c) {
			autoPrepCnt++
		}
	}
	unavailCnt := total - readyCnt - autoPrepCnt
	switch {
	case !g.Configured:
		return label + " 未配置(未检索)"
	case status == uiprotocol.ResourceCandidateNeedsAuthorization:
		return label + " 待授权(已拦截)"
	case !g.Available && g.Degraded && total == 0:
		return label + " 不可用(通道故障)"
	case status == uiprotocol.ResourceCandidateUnavailable:
		if total > 0 {
			return fmt.Sprintf("%s 不可用 %d 项", label, total)
		}
		return label + " 不可用"
	case status == uiprotocol.ResourceCandidateUnverified:
		return label + " 未核验"
	case total == 0:
		if !g.Available && status == uiprotocol.ResourceCandidateNeedsConfig {
			return label + " 待配置(不可用)"
		}
		if status == uiprotocol.ResourceCandidateEmpty {
			return label + " 已查无匹配"
		}
		if lbl := safeText(strings.TrimSpace(g.StatusLabel)); lbl != "" {
			return label + " " + lbl
		}
		return label + " 无候选"
	case readyCnt > 0 && autoPrepCnt > 0 && unavailCnt > 0:
		return fmt.Sprintf("%s 已就绪 %d / 确认后自动准备 %d / 不可用 %d", label, readyCnt, autoPrepCnt, unavailCnt)
	case readyCnt > 0 && autoPrepCnt > 0:
		return fmt.Sprintf("%s 已就绪 %d / 确认后自动准备 %d", label, readyCnt, autoPrepCnt)
	case readyCnt > 0 && unavailCnt > 0:
		return fmt.Sprintf("%s 已就绪 %d / 不可用 %d", label, readyCnt, unavailCnt)
	case readyCnt > 0:
		return fmt.Sprintf("%s 已就绪 %d 项", label, readyCnt)
	case autoPrepCnt > 0 && unavailCnt > 0:
		return fmt.Sprintf("%s 确认后自动准备 %d / 待配置 %d", label, autoPrepCnt, unavailCnt)
	case autoPrepCnt > 0:
		return fmt.Sprintf("%s 确认后自动准备 %d 项", label, autoPrepCnt)
	case status == uiprotocol.ResourceCandidateNeedsConfig:
		if lbl := safeText(strings.TrimSpace(g.StatusLabel)); strings.Contains(lbl, "自动准备") || strings.Contains(lbl, "待启动") {
			return fmt.Sprintf("%s %s %d 项", label, lbl, total)
		}
		return fmt.Sprintf("%s 待配置 %d 项", label, total)
	default:
		return fmt.Sprintf("%s 不可用 %d 项", label, unavailCnt)
	}
}

func isGoalHostAutoPrepareCandidate(c uiprotocol.SuggestedResourceCandidate) bool {
	if c.Available || strings.TrimSpace(c.Status) != uiprotocol.ResourceCandidateNeedsConfig {
		return false
	}
	lbl := strings.TrimSpace(c.StatusLabel)
	return strings.Contains(lbl, "自动准备") || strings.Contains(lbl, "待启动")
}

type preparedCodingReconcileInput struct {
	ready         bool
	chosenProfile *uiprotocol.TaskProfileOut
	prepPlan      *backendlaunch.PreparePlan
	assertions    []backendlaunch.AcceptanceAssertion
	gaps          []string
}

// reconcilePreparedCodingPreview 在未连接持久化执行服务的咨询后台预览基础上，
// 将本机 PlanPrepareManaged 的真实预检结论对齐到 Execution、ManualOptions 与 Resources 中：
// - 始终保持 Execution.Available=false（不伪造已连接执行服务）；
// - 若本机已核实真实执行档位（如 mcode + glm），消除咨询后台遗留的“没有实际可用的执行档位”等矛盾缺口；
// - 若仍存在真实缺口（缺模型、缺断言或基础 Agent 不可用），如实披露真实缺口，绝不伪造可用。
func reconcilePreparedCodingPreview(preview uiprotocol.GoalsPreviewOut, in preparedCodingReconcileInput) uiprotocol.GoalsPreviewOut {
	profileReady := in.chosenProfile != nil
	profileDesc := ""
	if profileReady {
		agent := firstNonEmptyGoalText(in.chosenProfile.Agent, in.chosenProfile.Ref)
		model := firstNonEmptyGoalText(in.chosenProfile.Model, in.chosenProfile.ModelRef)
		if model != "" {
			profileDesc = fmt.Sprintf("%s（模型 %s）", safeText(agent), safeText(model))
		} else {
			profileDesc = safeText(agent)
		}
	}

	verifierReady := false
	verifierNote := ""
	if in.prepPlan != nil {
		if in.prepPlan.Registered {
			if len(in.prepPlan.ExistingVerifiers) == 1 {
				verifierReady = true
				verifierNote = "唯一既有独立验收器"
			}
		} else if len(in.assertions) > 0 {
			verifierReady = true
			verifierNote = fmt.Sprintf("%d 条核验断言", len(in.assertions))
		}
	}

	autoPrepareReady := profileReady && in.prepPlan != nil && verifierReady && in.ready

	realCodingGaps := make([]string, 0, len(in.gaps))
	if !autoPrepareReady {
		for _, g := range in.gaps {
			if clean := safeText(strings.TrimSpace(g)); clean != "" && !slices.Contains(realCodingGaps, clean) {
				realCodingGaps = append(realCodingGaps, clean)
			}
		}
		if !profileReady && len(realCodingGaps) == 0 {
			realCodingGaps = append(realCodingGaps, "没有实际可用的执行档位（Agent/模型）")
		}
	}

	var codingStatusLabel, codingStatusReason string
	if autoPrepareReady {
		codingStatusLabel = "确认后自动准备"
		if in.prepPlan.Registered {
			codingStatusReason = fmt.Sprintf("本机预检已核实既有受管配置、执行档位 %s、%s；执行服务尚未启动，确认后自动连接拉起，仅在隔离副本执行且不改动原工程。",
				profileDesc, verifierNote)
		} else {
			codingStatusReason = fmt.Sprintf("本机预检已核实执行档位 %s、%s；执行服务尚未启动，首次确认后自动登记至私有受管目录并拉起，仅在隔离副本执行且不改动原工程。",
				profileDesc, verifierNote)
		}
	} else {
		codingStatusLabel = "待配置"
		gapJoined := strings.Join(realCodingGaps, "；")
		switch {
		case profileReady && gapJoined != "":
			codingStatusReason = fmt.Sprintf("本机预检已核实执行档位 %s，但尚有真实缺口未补齐：%s", profileDesc, gapJoined)
		case gapJoined != "":
			codingStatusReason = "编程套件已授权，但当前存在真实缺口：" + gapJoined
		default:
			codingStatusReason = "编程套件已授权，但本机执行条件尚未齐备。"
		}
	}

	// 1. 对齐 preview.Execution（始终维持 Available=false，不伪造已连接执行服务）。
	if preview.Execution != nil {
		execCopy := *preview.Execution
		execCopy.Profiles = slices.Clone(preview.Execution.Profiles)
		execCopy.Workspaces = slices.Clone(preview.Execution.Workspaces)
		execCopy.Verifiers = slices.Clone(preview.Execution.Verifiers)
		execCopy.Combinations = slices.Clone(preview.Execution.Combinations)
		execCopy.Available = false
		if autoPrepareReady {
			execCopy.Gaps = nil
			execCopy.Reason = codingStatusReason
		} else if len(realCodingGaps) > 0 {
			execCopy.Gaps = slices.Clone(realCodingGaps)
			execCopy.Reason = codingStatusReason
		} else {
			execCopy.Gaps = filterReconciledExecGaps(preview.Execution.Gaps, profileReady, in.prepPlan != nil, verifierReady)
		}
		preview.Execution = &execCopy
	}

	// 2. 对齐 preview.ManualOptions 中的编程套件说明与核实 Agent。
	if len(preview.ManualOptions) > 0 {
		opts := make([]uiprotocol.GoalsPreviewManualOption, len(preview.ManualOptions))
		for i, opt := range preview.ManualOptions {
			cp := opt
			cp.Required = slices.Clone(opt.Required)
			cp.Effects = slices.Clone(opt.Effects)
			cp.Agents = slices.Clone(opt.Agents)
			if cp.SuiteID == uiprotocol.SuiteCodingID &&
				cp.Status != uiprotocol.GoalsPreviewNeedsAuthorization &&
				cp.Status != uiprotocol.GoalsPreviewNotOffered {
				if profileReady && in.chosenProfile.Agent != "" && !slices.Contains(cp.Agents, in.chosenProfile.Agent) {
					cp.Agents = append(cp.Agents, in.chosenProfile.Agent)
				}
				cp.Status = uiprotocol.GoalsPreviewNeedsConfig
				cp.StatusLabel = codingStatusLabel
				cp.Reason = codingStatusReason
			}
			opts[i] = cp
		}
		preview.ManualOptions = opts
	}

	// 3. 对齐 preview.Resources（及 Suggestion.Resources）中的编程执行工具候选与缺口。
	res := previewResources(preview)
	if res != nil {
		updatedRes := cloneGoalHostResourceSuggestions(res)
		reconcilePreparedCodingToolGroup(&updatedRes.Tools, autoPrepareReady, profileDesc, verifierNote, codingStatusReason, realCodingGaps)
		if preview.Resources != nil {
			preview.Resources = updatedRes
		}
		if preview.Suggestion != nil {
			sugCopy := *preview.Suggestion
			sugCopy.Candidates = slices.Clone(preview.Suggestion.Candidates)
			sugCopy.ChannelNotes = slices.Clone(preview.Suggestion.ChannelNotes)
			if preview.Suggestion.Resources != nil {
				sugCopy.Resources = cloneGoalHostResourceSuggestions(updatedRes)
			}
			preview.Suggestion = &sugCopy
		}
	}

	return preview
}

func filterReconciledExecGaps(gaps []string, profileReady, workspacePlanned, verifierReady bool) []string {
	out := make([]string, 0, len(gaps))
	for _, g := range gaps {
		if profileReady && strings.Contains(g, "没有实际可用的执行档位") {
			continue
		}
		if workspacePlanned && strings.Contains(g, "没有已登记的编码工程") {
			continue
		}
		if verifierReady && strings.Contains(g, "没有与工程绑定的独立验收器") {
			continue
		}
		out = append(out, g)
	}
	return out
}

func reconcilePreparedCodingToolGroup(
	group *uiprotocol.ResourceSuggestionGroup,
	autoPrepareReady bool,
	profileDesc string,
	verifierNote string,
	codingStatusReason string,
	realCodingGaps []string,
) {
	if group == nil {
		return
	}
	codingMatched := false
	readyCnt := 0
	autoPrepCnt := 0
	for i := range group.Candidates {
		cand := &group.Candidates[i]
		if cand.Source.Ref == "tool:teda/coding/dag" {
			codingMatched = true
			if !cand.Available {
				cand.Status = uiprotocol.ResourceCandidateNeedsConfig
				if autoPrepareReady {
					cand.StatusLabel = "待启动（确认后自动准备）"
				} else {
					cand.StatusLabel = "待配置"
				}
				prefix := preserveCodingToolRecallPrefix(cand.Reason)
				if prefix != "" {
					cand.Reason = prefix + "；" + codingStatusReason
				} else {
					cand.Reason = codingStatusReason
				}
			}
		}
		if cand.Available && strings.TrimSpace(cand.Status) == uiprotocol.ResourceCandidateReady {
			readyCnt++
		} else if isGoalHostAutoPrepareCandidate(*cand) {
			autoPrepCnt++
		}
	}

	// 清除咨询后台遗留的旧“编程执行工具缺口：...”，仅保留真实未解决的编程缺口（不伪造、不遗漏）。
	filteredGaps := make([]string, 0, len(group.Gaps)+len(realCodingGaps))
	for _, g := range group.Gaps {
		if strings.HasPrefix(strings.TrimSpace(g), "编程执行工具缺口：") {
			continue
		}
		filteredGaps = append(filteredGaps, g)
	}
	if !autoPrepareReady {
		for _, g := range realCodingGaps {
			entry := "编程执行工具缺口：" + g
			if !slices.Contains(filteredGaps, entry) {
				filteredGaps = append(filteredGaps, entry)
			}
		}
	}
	group.Gaps = filteredGaps

	otherUnavailCnt := len(group.Candidates) - readyCnt - autoPrepCnt
	if codingMatched && readyCnt == 0 && len(group.Candidates) > 0 {
		group.Available = false
		group.Status = uiprotocol.ResourceCandidateNeedsConfig
		switch {
		case autoPrepareReady && otherUnavailCnt == 0:
			group.StatusLabel = "确认后自动准备"
			group.Reason = fmt.Sprintf("命中 %d 项任务相关工具：本机预检已核实编码执行档位 %s、%s；执行服务尚未启动，确认后自动准备（确认前不执行、不写工程）。",
				len(group.Candidates), profileDesc, verifierNote)
		case autoPrepareReady:
			group.StatusLabel = "部分确认后自动准备"
			group.Reason = fmt.Sprintf("命中 %d 项任务相关工具：编码执行工具已通过本机预检（%s、%s），确认后自动准备；另有 %d 项辅助工具待配置，已逐项标明。",
				len(group.Candidates), profileDesc, verifierNote, otherUnavailCnt)
		default:
			group.StatusLabel = "待配置"
			group.Reason = fmt.Sprintf("命中 %d 项任务相关工具，当前存在真实缺口待补齐，已逐项标明。", len(group.Candidates))
		}
	}
}

func preserveCodingToolRecallPrefix(reason string) string {
	trimmed := strings.TrimSpace(reason)
	if idx := strings.Index(trimmed, "；编程套件已授权"); idx >= 0 {
		return strings.TrimSpace(trimmed[:idx])
	}
	if strings.HasPrefix(trimmed, "编程套件已授权") {
		return ""
	}
	return ""
}

func firstNonEmptyGoalText(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func cloneGoalHostResourceSuggestions(src *uiprotocol.ResourceSuggestions) *uiprotocol.ResourceSuggestions {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Knowledge = cloneGoalHostResourceGroup(src.Knowledge)
	cp.Experiences = cloneGoalHostResourceGroup(src.Experiences)
	cp.Tools = cloneGoalHostResourceGroup(src.Tools)
	return &cp
}

func cloneGoalHostResourceGroup(src uiprotocol.ResourceSuggestionGroup) uiprotocol.ResourceSuggestionGroup {
	cp := src
	cp.Gaps = slices.Clone(src.Gaps)
	cp.ChannelNotes = slices.Clone(src.ChannelNotes)
	if len(src.Candidates) > 0 {
		cp.Candidates = make([]uiprotocol.SuggestedResourceCandidate, len(src.Candidates))
		for i, c := range src.Candidates {
			cc := c
			cc.EvidenceTags = slices.Clone(c.EvidenceTags)
			cc.RecallSources = slices.Clone(c.RecallSources)
			cc.Requires = slices.Clone(c.Requires)
			cc.Effects = slices.Clone(c.Effects)
			cc.Scope.Actions = slices.Clone(c.Scope.Actions)
			cc.Scope.Scopes = slices.Clone(c.Scope.Scopes)
			if c.Validity.Validation != nil {
				v := *c.Validity.Validation
				cc.Validity.Validation = &v
			}
			cp.Candidates[i] = cc
		}
	}
	return cp
}
