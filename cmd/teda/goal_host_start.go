package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"teda/internal/backendlaunch"
	"teda/internal/goalcheck"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// Start 在用户单次确认后核验计划未被篡改，按需经 PrepareManaged 建立或复用受管共享服务，
// 再在目标执行服务实例上执行 fresh ui.goals.preview 复核身份、档位、套件、配置修订与已确认验收范围，
// 全部通过后以唯一 commandID 调用 ui.goals.start 并返回真实 IDs 与执行服务 client/caps。
func (h *goalHost) Start(ctx context.Context, plan goalPlan, commandID string) (goalStarted, error) {
	if h == nil || h.client == nil {
		return goalStarted{}, errors.New("目标执行宿主未初始化或缺少后台客户端")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return goalStarted{}, err
	}

	cmdID := strings.TrimSpace(commandID)
	if !goalCommandIDPattern.MatchString(cmdID) {
		return goalStarted{}, errors.New("command_id 不合法：必须为 1 到 64 字节，以字母或数字开头，仅允许字母、数字、. _ : -")
	}

	rec, err := h.verifyConfirmedPlan(plan)
	if err != nil {
		return goalStarted{}, err
	}

	cmdRec, prevDispatched, prevClient, prevCaps, prevPrepared, prevArgs, err := h.beginCommand(cmdID, rec.digest)
	if err != nil {
		return goalStarted{}, err
	}
	defer h.endCommand(cmdRec)

	// 已派发过 ui.goals.start 的同一 command_id：仅沿原实例与原入参核对恢复/重放，
	// 绝不新建命令、不更换实例、不盲目重复派发。
	if prevDispatched && prevClient != nil && prevArgs != nil {
		return h.recoverOrReplayStart(ctx, cmdRec, rec, prevClient, prevCaps, *prevArgs)
	}

	execClient, execCaps, preparedInfo, err := h.acquireExecutionClient(ctx, cmdRec, rec, prevClient, prevCaps, prevPrepared)
	if err != nil {
		return goalStarted{}, err
	}

	fresh, err := callFreshGoalsPreview(ctx, execClient, execCaps.InstanceID, rec.startArgs.Draft, rec.startArgs.Dimensions, rec.startArgs.Presales)
	if err != nil {
		return goalStarted{}, err
	}

	freshProfile, freshCombo, freshConfigRev, err := verifyFreshGoalsPreview(fresh, execCaps, rec, preparedInfo)
	if err != nil {
		return goalStarted{}, err
	}

	startArgs := uiprotocol.GoalsStartArgs{
		CommandID:                 cmdID,
		ExpectedBackendInstanceID: execCaps.InstanceID,
		ExpectedWorkspaceID:       rec.workspaceID,
		ExpectedConfigRevision:    freshConfigRev,
		Confirmed:                 true,
		TopicID:                   rec.startArgs.TopicID,
		TopicTitle:                rec.startArgs.TopicTitle,
		TopicSummary:              rec.startArgs.TopicSummary,
		GoalID:                    rec.startArgs.GoalID,
		ExpectedGoalRevision:      rec.startArgs.ExpectedGoalRevision,
		Draft:                     cloneGoalStartDraft(rec.startArgs.Draft),
		SuiteID:                   rec.startArgs.SuiteID,
		SuiteRevision:             rec.startArgs.SuiteRevision,
		Dimensions:                cloneBoardDimensions(rec.startArgs.Dimensions),
		Presales:                  clonePresalesDemandArgs(rec.startArgs.Presales),
		ReadRefs:                  slices.Clone(rec.startArgs.ReadRefs),
		DeadlineSeconds:           rec.startArgs.DeadlineSeconds,
	}
	if rec.mode != goalPlanModePresales {
		startArgs.ProfileRef = freshProfile.Ref
		startArgs.WorkspaceRef = freshCombo.WorkspaceRef
		startArgs.VerifierRef = freshCombo.VerifierRef
		// 仅传本次用户已展示并确认的当前提议断言（已在 verifyConfirmedPlan 与提议快照逐项核对）；
		// 既有工程自动生成的旧目标断言绝不从这里补入。
		startArgs.Assertions = cloneChatGoalAssertions(rec.startArgs.Assertions)
	}

	h.markCommandDispatched(cmdRec, execClient, execCaps, startArgs)

	var out uiprotocol.GoalsStartOut
	if err := execClient.Call(ctx, uiprotocol.FuncGoalsStart, startArgs, &out); err != nil {
		return goalStarted{}, wrapStartDispatchError(err)
	}
	if err := verifyGoalsStartOut(out, execCaps.InstanceID, cmdID, rec.workspaceID, startArgs); err != nil {
		return goalStarted{}, err
	}

	capsOut := execCaps
	if capsOut.Workspace == nil && out.Workspace != nil {
		wsCopy := *out.Workspace
		capsOut.Workspace = &wsCopy
	}
	started := goalStarted{
		Client: execClient,
		Caps:   capsOut,
		Result: out,
	}
	h.markCommandStarted(cmdRec, started)
	return started, nil
}

func (h *goalHost) verifyConfirmedPlan(plan goalPlan) (plannedGoalRecord, error) {
	if strings.TrimSpace(plan.PlanDigest) == "" {
		return plannedGoalRecord{}, errors.New("确认计划缺少摘要（PlanDigest），请先执行预览")
	}
	if !plan.Ready || len(plan.Gaps) > 0 {
		return plannedGoalRecord{}, errors.New("确认计划存在未解决缺口或尚未就绪，拒绝启动")
	}

	h.mu.Lock()
	rec, ok := h.plans[plan.PlanDigest]
	h.mu.Unlock()
	if !ok {
		return plannedGoalRecord{}, errors.New("未找到与摘要匹配的已预览计划，计划可能已被篡改或来自其他宿主，请重新预览")
	}
	if !rec.ready || (rec.mode != goalPlanModeRegistered && rec.mode != goalPlanModePrepare && rec.mode != goalPlanModePresales) {
		return plannedGoalRecord{}, errors.New("已记录的预览计划尚未就绪，拒绝启动")
	}

	paths, err := backendlaunch.LocateManaged(h.root)
	if err != nil {
		return plannedGoalRecord{}, fmt.Errorf("无法复核当前工程启动目录：%w", err)
	}
	if paths.Root != rec.canonicalRoot || paths.WorkspaceID != rec.workspaceID {
		return plannedGoalRecord{}, errors.New("当前启动目录与预览计划绑定的工程不一致，已拒绝跨工程启动")
	}
	if rec.mode != goalPlanModePresales && h.profile != rec.profile && !rec.profileRecommended {
		return plannedGoalRecord{}, errors.New("当前选定的执行 Agent 与预览计划不一致，拒绝隐式切换 Agent")
	}

	if err := verifyPlanMatchesRecord(plan, rec); err != nil {
		return plannedGoalRecord{}, err
	}
	if err := verifyPlannedAssertionsBinding(rec); err != nil {
		return plannedGoalRecord{}, err
	}
	return rec, nil
}

// verifyPlannedAssertionsBinding 核对确认快照中的启动入参断言与提议转换结果完全一致，
// 并在派发前再次做纯数据校验，防止任何界面临时数据或旧目标自动断言混入本次命令。
func verifyPlannedAssertionsBinding(rec plannedGoalRecord) error {
	if rec.mode == goalPlanModePresales {
		if len(rec.startArgs.Assertions) > 0 {
			return errors.New("售前客服套件启动参数不得携带编程核验断言，已拒绝启动")
		}
		if len(rec.assertions) > 0 {
			return errors.New("售前客服目标提议不得携带编程核验断言，已拒绝启动")
		}
		return nil
	}
	if !equalGoalCheckAssertionLists(acceptanceAssertionsFromChat(rec.startArgs.Assertions), rec.assertions) {
		return errors.New("确认计划中的启动断言与提议快照不一致，已拒绝启动")
	}
	if len(rec.assertions) > 0 {
		if err := goalcheck.ValidateAssertions(rec.assertions); err != nil {
			return fmt.Errorf("确认计划中的核验断言未通过校验：%w", err)
		}
	}
	return nil
}

func verifyPlanMatchesRecord(plan goalPlan, rec plannedGoalRecord) error {
	normOffer, _, err := normalizeAndValidateOffer(plan.Offer)
	if err != nil {
		return fmt.Errorf("确认计划中的提议已被篡改或不合法：%w", err)
	}
	if !equalChatGoalOffer(normOffer, rec.offer) {
		return errors.New("确认计划中的目标提议与预览快照不一致，已拒绝启动")
	}
	if !equalPlannedStartArgs(plan.StartArgs, rec.startArgs) {
		return errors.New("确认计划中的启动参数与预览快照不一致，已拒绝启动")
	}
	if strings.TrimSpace(plan.Preview.InstanceID) != rec.expectedInstanceID {
		return errors.New("确认计划中的预览实例标识与快照不一致，已拒绝启动")
	}
	if plan.Preview.Workspace == nil || plan.Preview.Workspace.WorkspaceID != rec.workspaceID {
		return errors.New("确认计划中的工作空间身份与快照不一致，已拒绝跨工程启动")
	}
	if !slices.Equal(plan.Gaps, rec.gaps) {
		return errors.New("确认计划中的缺口列表与预览快照不一致，已拒绝启动")
	}

	var checkProfile *uiprotocol.TaskProfileOut
	var checkCombo *uiprotocol.TaskCombinationOut
	var checkMaterials *uiprotocol.GoalsStartMaterialsOut
	checkConfigRev := ""
	switch rec.mode {
	case goalPlanModeRegistered:
		if plan.Preview.Execution == nil {
			return errors.New("确认计划缺少已登记执行快照，已拒绝启动")
		}
		checkConfigRev = strings.TrimSpace(plan.Preview.Execution.ConfigRevision)
		if checkConfigRev == "" && plan.Preview.Workspace != nil {
			checkConfigRev = strings.TrimSpace(plan.Preview.Workspace.ConfigRevision)
		}
		prof, profGaps := matchUniqueRegisteredProfile(plan.Preview.Execution.Profiles, rec.profile, true)
		if prof == nil || len(profGaps) > 0 || !equalTaskProfile(prof, rec.expectedProfile) {
			return errors.New("确认计划中的执行档位或模型指纹已被篡改，已拒绝启动")
		}
		combo, comboGaps := matchUniqueRegisteredCombination(plan.Preview.Execution.Workspaces, plan.Preview.Execution.Combinations)
		if combo == nil || len(comboGaps) > 0 || !equalTaskCombination(combo, rec.expectedCombo) {
			return errors.New("确认计划中的工程或独立验收器指纹已被篡改，已拒绝启动")
		}
		checkProfile = prof
		checkCombo = combo
	case goalPlanModePrepare:
		if rec.prepPlan == nil || rec.expectedProfile == nil {
			return errors.New("确认计划缺少已核实的本机模型绑定快照，已拒绝启动")
		}
		if plan.Preview.Execution == nil {
			return errors.New("确认计划缺少执行档位展示快照，已拒绝启动")
		}
		prof, profGaps := matchUniqueRegisteredProfile(plan.Preview.Execution.Profiles, rec.profile, true)
		if prof == nil || len(profGaps) > 0 || !equalTaskProfile(prof, rec.expectedProfile) {
			return errors.New("确认计划中的本机执行档位、模型引用或指纹已被篡改，已拒绝启动")
		}
		if rec.prepPlan.Registered {
			checkConfigRev = strings.TrimSpace(plan.Preview.Execution.ConfigRevision)
			if checkConfigRev != rec.expectedConfigRev {
				return errors.New("确认计划中的配置修订与预览快照不一致，已拒绝启动")
			}
		}
		checkProfile = prof
	case goalPlanModePresales:
		if rec.expectedMaterials == nil {
			return errors.New("确认计划缺少已核实的售前单店资料快照，已拒绝启动")
		}
		if plan.StartArgs.SuiteID != uiprotocol.SuiteCustomerServiceID || plan.StartArgs.SuiteRevision != uiprotocol.SuiteCustomerServiceRev {
			return errors.New("确认计划中的售前客服套件标识已被篡改，已拒绝启动")
		}
		if plan.StartArgs.ProfileRef != "" || plan.StartArgs.WorkspaceRef != "" || plan.StartArgs.VerifierRef != "" ||
			len(plan.StartArgs.ReadRefs) > 0 || plan.StartArgs.DeadlineSeconds != 0 {
			return errors.New("确认计划中的售前客服启动参数包含非法编程执行引用，已拒绝启动")
		}
		if plan.Preview.Workspace != nil {
			checkConfigRev = strings.TrimSpace(plan.Preview.Workspace.ConfigRevision)
		}
		if checkConfigRev != rec.expectedConfigRev {
			return errors.New("确认计划中的配置修订与预览快照不一致，已拒绝启动")
		}
		mat, matGaps := verifyPresalesPlanMaterials(plan.Preview.PresalesMaterials)
		if mat == nil || len(matGaps) > 0 || !equalPresalesMaterials(mat, rec.expectedMaterials) {
			return errors.New("确认计划中的售前单店资料、店铺范围或版本摘要已被篡改，已拒绝启动")
		}
		checkMaterials = mat
	}

	recomputed, err := computeGoalPlanDigest(goalPlanDigestInput{
		workspaceID:        rec.workspaceID,
		profile:            rec.profile,
		mode:               rec.mode,
		expectedInstanceID: rec.expectedInstanceID,
		expectedConfigRev:  checkConfigRev,
		conversationRef:    plan.Offer.ConversationRef,
		agentRef:           plan.Offer.AgentRef,
		offer:              normOffer,
		startArgs:          plan.StartArgs,
		preview:            plan.Preview,
		chosenProfile:      checkProfile,
		chosenCombo:        checkCombo,
		chosenMaterials:    checkMaterials,
		prepPlan:           rec.prepPlan,
		ready:              plan.Ready,
		gaps:               plan.Gaps,
	})
	if err != nil || recomputed != rec.digest || plan.PlanDigest != rec.digest {
		return errors.New("确认计划摘要核验未通过，计划内容与预览不一致，已拒绝启动")
	}
	return nil
}

func (h *goalHost) beginCommand(cmdID, planDigest string) (*goalCommandRecord, bool, *uiclient.Client, uiprotocol.CapabilitiesOut, *backendlaunch.PreparedInfo, *uiprotocol.GoalsStartArgs, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	rec, exists := h.commands[cmdID]
	if exists {
		if rec.planDigest != planDigest {
			return nil, false, nil, uiprotocol.CapabilitiesOut{}, nil, nil, errors.New("同一 command_id 已用于其他目标计划，拒绝重用；请使用新的 command_id")
		}
		if rec.inFlight {
			return nil, false, nil, uiprotocol.CapabilitiesOut{}, nil, nil, errors.New("同一 command_id 正在执行中，请勿并发重复派发")
		}
		rec.inFlight = true
		var argsCopy *uiprotocol.GoalsStartArgs
		if rec.startArgs != nil {
			cp := cloneGoalsStartArgs(*rec.startArgs)
			argsCopy = &cp
		}
		return rec, rec.dispatched, rec.execClient, rec.execCaps, clonePreparedInfo(rec.prepared), argsCopy, nil
	}

	rec = &goalCommandRecord{
		planDigest: planDigest,
		inFlight:   true,
	}
	h.commands[cmdID] = rec
	return rec, false, nil, uiprotocol.CapabilitiesOut{}, nil, nil, nil
}

func (h *goalHost) endCommand(rec *goalCommandRecord) {
	if h == nil || rec == nil {
		return
	}
	h.mu.Lock()
	rec.inFlight = false
	h.mu.Unlock()
}

func (h *goalHost) markCommandClient(rec *goalCommandRecord, client *uiclient.Client, caps uiprotocol.CapabilitiesOut, prepared *backendlaunch.PreparedInfo) {
	h.mu.Lock()
	rec.execClient = client
	rec.execCaps = caps
	rec.prepared = clonePreparedInfo(prepared)
	h.mu.Unlock()
}

func (h *goalHost) markCommandDispatched(rec *goalCommandRecord, client *uiclient.Client, caps uiprotocol.CapabilitiesOut, args uiprotocol.GoalsStartArgs) {
	cp := cloneGoalsStartArgs(args)
	h.mu.Lock()
	rec.execClient = client
	rec.execCaps = caps
	rec.startArgs = &cp
	rec.dispatched = true
	h.mu.Unlock()
}

func (h *goalHost) markCommandStarted(rec *goalCommandRecord, started goalStarted) {
	cp := started
	h.mu.Lock()
	rec.started = &cp
	h.mu.Unlock()
}

func (h *goalHost) acquireExecutionClient(
	ctx context.Context,
	cmdRec *goalCommandRecord,
	rec plannedGoalRecord,
	prevClient *uiclient.Client,
	prevCaps uiprotocol.CapabilitiesOut,
	prevPrepared *backendlaunch.PreparedInfo,
) (*uiclient.Client, uiprotocol.CapabilitiesOut, *backendlaunch.PreparedInfo, error) {
	if prevClient != nil && strings.TrimSpace(prevCaps.InstanceID) != "" {
		return prevClient, prevCaps, prevPrepared, nil
	}
	if rec.mode == goalPlanModeRegistered || rec.mode == goalPlanModePresales {
		if clientInst := strings.TrimSpace(h.client.InstanceID()); clientInst != "" && clientInst != rec.expectedInstanceID {
			return nil, uiprotocol.CapabilitiesOut{}, nil, errors.New("后台客户端实例标识已变化，请重新预览并确认")
		}
		h.markCommandClient(cmdRec, h.client, h.caps, nil)
		return h.client, h.caps, nil, nil
	}

	if rec.prepPlan == nil || strings.TrimSpace(rec.prepPlan.WorkspaceID) == "" || strings.TrimSpace(rec.prepPlan.Digest) == "" {
		return nil, uiprotocol.CapabilitiesOut{}, nil, errors.New("缺少受管准备确认依据，请重新预览")
	}

	// 准备执行前再次只读核对本机模型、提供方、非密指纹与配置修订，防止确认后漂移先开工后报错。
	livePlan, err := backendlaunch.PlanPrepareManaged(backendlaunch.PrepareManagedOptions{
		Root:       rec.canonicalRoot,
		Label:      rec.prepPlan.Label,
		Profile:    rec.profile,
		Assertions: cloneAcceptanceAssertions(rec.assertions),
	})
	if err != nil {
		return nil, uiprotocol.CapabilitiesOut{}, nil, fmt.Errorf("确认后本机受管配置状态已变化，请重新预览并确认：%w", err)
	}
	if livePlan.WorkspaceID != rec.prepPlan.WorkspaceID || livePlan.Digest != rec.prepPlan.Digest {
		return nil, uiprotocol.CapabilitiesOut{}, nil, errors.New("确认后本机模型、提供方、凭据源指纹或配置修订已变化，与确认快照不一致，请重新预览并确认")
	}
	if livePlan.ProfileStatus != backendlaunch.PrepareProfileReady {
		return nil, uiprotocol.CapabilitiesOut{}, nil, errors.New(formatPrepareUnavailableGap(rec.profile, livePlan))
	}

	handle, err := h.prepareManaged(ctx, backendlaunch.PrepareManagedOptions{
		Root:       rec.canonicalRoot,
		Label:      rec.prepPlan.Label,
		Profile:    rec.profile,
		Assertions: cloneAcceptanceAssertions(rec.assertions),
		Confirm: backendlaunch.PrepareConfirmation{
			WorkspaceID: rec.prepPlan.WorkspaceID,
			PlanDigest:  rec.prepPlan.Digest,
		},
	})
	if err != nil {
		return nil, uiprotocol.CapabilitiesOut{}, nil, fmt.Errorf("准备或连接受管共享服务失败：%w", err)
	}
	if handle == nil || handle.Client == nil || strings.TrimSpace(handle.Caps.InstanceID) == "" {
		if handle != nil {
			_ = handle.Release()
		}
		return nil, uiprotocol.CapabilitiesOut{}, nil, errors.New("受管共享服务未返回有效的客户端或实例标识")
	}
	if handle.Caps.Workspace == nil || handle.Caps.Workspace.WorkspaceID != rec.workspaceID {
		_ = handle.Release()
		return nil, uiprotocol.CapabilitiesOut{}, nil, errors.New("受管共享服务返回的工作空间身份与当前工程不一致，已拒绝跨工程执行")
	}
	if err := verifyPreparedHandleBinding(handle, rec); err != nil {
		_ = handle.Release()
		return nil, uiprotocol.CapabilitiesOut{}, nil, err
	}

	h.mu.Lock()
	h.managedHandles = append(h.managedHandles, handle)
	h.mu.Unlock()

	preparedCopy := clonePreparedInfo(handle.Prepared)
	h.markCommandClient(cmdRec, handle.Client, handle.Caps, preparedCopy)
	return handle.Client, handle.Caps, preparedCopy, nil
}

func verifyPreparedHandleBinding(handle *backendlaunch.ManagedHandle, rec plannedGoalRecord) error {
	if handle == nil || rec.prepPlan == nil {
		return nil
	}
	if handle.Prepared != nil {
		got := handle.Prepared.Plan
		if got.WorkspaceID != rec.workspaceID ||
			got.Profile != rec.profile ||
			got.ProfileStatus != backendlaunch.PrepareProfileReady ||
			strings.TrimSpace(got.ProfileRef) != strings.TrimSpace(rec.prepPlan.ProfileRef) ||
			strings.TrimSpace(got.Provider) != strings.TrimSpace(rec.prepPlan.Provider) ||
			strings.TrimSpace(got.Model) != strings.TrimSpace(rec.prepPlan.Model) ||
			strings.TrimSpace(got.ModelRef) != strings.TrimSpace(rec.prepPlan.ModelRef) ||
			strings.TrimSpace(got.CredentialStamp) != strings.TrimSpace(rec.prepPlan.CredentialStamp) {
			return errors.New("受管准备结果中的档位、提供方、模型或凭据源指纹与确认快照不一致，拒绝隐式切换，请重新预览并确认")
		}
		if rec.prepPlan.Registered && rec.expectedConfigRev != "" &&
			strings.TrimSpace(got.ConfigRevision) != "" &&
			strings.TrimSpace(got.ConfigRevision) != rec.expectedConfigRev {
			return errors.New("受管准备结果的配置修订与确认快照不一致，请重新预览并确认")
		}
		if strings.TrimSpace(rec.prepPlan.ProfileDigest) != "" &&
			strings.TrimSpace(got.ProfileDigest) != "" &&
			strings.TrimSpace(got.ProfileDigest) != strings.TrimSpace(rec.prepPlan.ProfileDigest) {
			return errors.New("受管准备结果的档位指纹与确认快照不一致，请重新预览并确认")
		}
	}
	if handle.Config != nil {
		if rec.prepPlan.Registered && rec.expectedConfigRev != "" &&
			handle.Config.ConfigRevision() != rec.expectedConfigRev {
			return errors.New("受管配置文件的修订与确认快照不一致，请重新预览并确认")
		}
		matched := false
		for _, p := range handle.Config.Profiles {
			if p.Agent == rec.profile &&
				strings.TrimSpace(p.Ref) == strings.TrimSpace(rec.prepPlan.ProfileRef) &&
				strings.TrimSpace(p.Provider) == strings.TrimSpace(rec.prepPlan.Provider) &&
				strings.TrimSpace(p.Model) == strings.TrimSpace(rec.prepPlan.Model) &&
				strings.TrimSpace(p.ModelRef) == strings.TrimSpace(rec.prepPlan.ModelRef) &&
				strings.TrimSpace(p.CredentialStamp) == strings.TrimSpace(rec.prepPlan.CredentialStamp) {
				matched = true
				break
			}
		}
		if !matched {
			return errors.New("受管配置文件中的档位、提供方、模型或凭据源指纹与确认快照不一致，已拒绝启动")
		}
	}
	return nil
}

func (h *goalHost) recoverOrReplayStart(
	ctx context.Context,
	cmdRec *goalCommandRecord,
	rec plannedGoalRecord,
	execClient *uiclient.Client,
	prevCaps uiprotocol.CapabilitiesOut,
	prevArgs uiprotocol.GoalsStartArgs,
) (goalStarted, error) {
	// 先核对原执行服务实例仍可达且未换实例；绝不因连接丢失换实例或生成新 command_id。
	var liveCaps uiprotocol.CapabilitiesOut
	if err := execClient.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &liveCaps); err != nil {
		if isBackendChangedErr(err) {
			return goalStarted{}, fmt.Errorf("原执行服务实例已变化，不能盲目向新实例重复派发同一命令，请核对目标看板与任务状态：%w", err)
		}
		if isTransportOrTimeoutErr(err) {
			return goalStarted{}, fmt.Errorf("与原执行服务连接中断，未创建新命令也未盲目重复派发，恢复连接后可用同一 command_id 核对恢复：%w", err)
		}
		return goalStarted{}, fmt.Errorf("核对原执行服务状态失败，未创建新命令：%w", err)
	}
	if strings.TrimSpace(liveCaps.InstanceID) != prevArgs.ExpectedBackendInstanceID {
		return goalStarted{}, errors.New("原执行服务实例标识已变化，拒绝向新实例盲目重复派发原命令")
	}
	if liveCaps.Workspace != nil && strings.TrimSpace(liveCaps.Workspace.WorkspaceID) != "" &&
		liveCaps.Workspace.WorkspaceID != rec.workspaceID {
		return goalStarted{}, errors.New("执行服务工作空间身份与原确认工程不一致，拒绝恢复")
	}
	// 重放必须绑定与原命令完全相同的断言集合；换断言即视为另一条命令，拒绝复用原 command_id。
	wantAssertions := rec.assertions
	if rec.mode == goalPlanModePresales {
		wantAssertions = nil
	}
	if !equalGoalCheckAssertionLists(acceptanceAssertionsFromChat(prevArgs.Assertions), wantAssertions) {
		return goalStarted{}, errors.New("原命令的核验断言与确认快照不一致，拒绝重放该命令")
	}

	var out uiprotocol.GoalsStartOut
	if err := execClient.Call(ctx, uiprotocol.FuncGoalsStart, prevArgs, &out); err != nil {
		return goalStarted{}, wrapStartDispatchError(err)
	}
	if err := verifyGoalsStartOut(out, prevArgs.ExpectedBackendInstanceID, prevArgs.CommandID, rec.workspaceID, prevArgs); err != nil {
		return goalStarted{}, err
	}

	capsOut := liveCaps
	if strings.TrimSpace(capsOut.InstanceID) == "" {
		capsOut = prevCaps
	}
	if capsOut.Workspace == nil && prevCaps.Workspace != nil {
		wsCopy := *prevCaps.Workspace
		capsOut.Workspace = &wsCopy
	}
	if capsOut.Workspace == nil && out.Workspace != nil {
		wsCopy := *out.Workspace
		capsOut.Workspace = &wsCopy
	}
	started := goalStarted{
		Client: execClient,
		Caps:   capsOut,
		Result: out,
	}
	h.markCommandStarted(cmdRec, started)
	return started, nil
}

func callFreshGoalsPreview(
	ctx context.Context,
	client *uiclient.Client,
	expectedInstanceID string,
	draft uiprotocol.GoalStartDraft,
	dims *uiprotocol.BoardDimensions,
	presales *uiprotocol.PresalesDemandArgs,
) (uiprotocol.GoalsPreviewOut, error) {
	var fresh uiprotocol.GoalsPreviewOut
	err := client.Call(ctx, uiprotocol.FuncGoalsPreview, uiprotocol.GoalsPreviewArgs{
		ExpectedBackendInstanceID: expectedInstanceID,
		Draft:                     cloneGoalStartDraft(draft),
		Dimensions:                cloneBoardDimensions(dims),
		Presales:                  clonePresalesDemandArgs(presales),
	}, &fresh)
	if err != nil {
		return uiprotocol.GoalsPreviewOut{}, fmt.Errorf("执行前复核预览失败：%w", err)
	}
	return fresh, nil
}

func verifyFreshGoalsPreview(
	fresh uiprotocol.GoalsPreviewOut,
	execCaps uiprotocol.CapabilitiesOut,
	rec plannedGoalRecord,
	preparedInfo *backendlaunch.PreparedInfo,
) (*uiprotocol.TaskProfileOut, *uiprotocol.TaskCombinationOut, string, error) {
	if strings.TrimSpace(fresh.InstanceID) != strings.TrimSpace(execCaps.InstanceID) {
		return nil, nil, "", errors.New("复核预览返回的后台实例标识与执行服务连接不一致，已拒绝启动")
	}
	if (rec.mode == goalPlanModeRegistered || rec.mode == goalPlanModePresales) && fresh.InstanceID != rec.expectedInstanceID {
		return nil, nil, "", errors.New("后台服务实例在确认后发生变化，请重新预览并确认")
	}
	if fresh.Workspace == nil || strings.TrimSpace(fresh.Workspace.WorkspaceID) == "" {
		return nil, nil, "", errors.New("复核预览缺少工作空间身份，已拒绝启动")
	}
	if fresh.Workspace.WorkspaceID != rec.workspaceID {
		return nil, nil, "", errors.New("复核预览的工作空间身份与确认工程不一致，已拒绝跨工程启动")
	}
	if fresh.Workspace.ReadOnly || fresh.Workspace.Status == uiprotocol.WorkspaceStatusAmbiguousLegacy {
		return nil, nil, "", errors.New("复核预览显示工作空间处于只读或歧义状态，已拒绝启动")
	}

	// 复核套件授权与建议，拒绝隐式换套件或启用未授权套件。
	suiteOpt, hasSuite := findManualOption(fresh.ManualOptions, rec.startArgs.SuiteID, rec.startArgs.SuiteRevision)
	if !hasSuite || suiteOpt.Status != uiprotocol.GoalsPreviewReady {
		if rec.mode == goalPlanModePresales {
			return nil, nil, "", errors.New("复核预览显示售前客服套件或单店资料当前未获授权或未就绪，已拒绝启动；请先在目标看板或单店资料管理中核实授权与资料状态后重新确认")
		}
		return nil, nil, "", errors.New("复核预览显示编程套件当前未就绪或未获授权，已拒绝启动")
	}
	if fresh.Suggestion != nil {
		if fresh.Suggestion.NeedsClarify {
			return nil, nil, "", errors.New("复核预览存在套件选择歧义，已拒绝自动选用")
		}
		if fresh.Suggestion.Recommended != "" &&
			(fresh.Suggestion.Recommended != rec.startArgs.SuiteID ||
				(fresh.Suggestion.RecommendedRev != "" && fresh.Suggestion.RecommendedRev != rec.startArgs.SuiteRevision)) {
			return nil, nil, "", errors.New("复核预览推荐套件与已确认套件不一致，已拒绝启动")
		}
	}

	// 售前客服套件不依赖编程执行服务、档位或代码验收器，但必须严格复核授权单店资料、版本、摘要与政策拦截。
	if rec.mode == goalPlanModePresales {
		freshConfigRev := strings.TrimSpace(fresh.Workspace.ConfigRevision)
		if rec.expectedConfigRev != "" && freshConfigRev != rec.expectedConfigRev {
			return nil, nil, "", errors.New("复核预览发现受信配置修订已变化，与确认快照不符，请重新预览并确认")
		}
		if rec.expectedMaterials == nil {
			return nil, nil, "", errors.New("缺少售前单店资料确认快照，已拒绝启动")
		}
		freshMat, matGaps := verifyPresalesPlanMaterials(fresh.PresalesMaterials)
		if freshMat == nil || len(matGaps) > 0 {
			msg := "复核预览显示售前单店资料当前不可用（不会回退到演示资料），已拒绝启动"
			if len(matGaps) > 0 {
				msg = "复核预览未通过：" + strings.Join(matGaps, "；")
			}
			return nil, nil, "", errors.New(msg)
		}
		if !equalPresalesMaterials(freshMat, rec.expectedMaterials) {
			return nil, nil, "", errors.New("复核预览发现授权单店、资料版本、摘要或模式在确认后发生变化，已拒绝隐式切换，请重新预览并确认")
		}
		if policyGaps := extractPresalesPolicyIntercepts(fresh.Notes); len(policyGaps) > 0 {
			return nil, nil, "", errors.New("复核预览触发售前政策拦截：" + strings.Join(policyGaps, "；"))
		}
		return nil, nil, freshConfigRev, nil
	}

	if fresh.Execution == nil || !fresh.Execution.Available {
		reason := "执行配置未就绪"
		if fresh.Execution != nil {
			if len(fresh.Execution.Gaps) > 0 {
				reason = strings.Join(fresh.Execution.Gaps, "、")
			} else if strings.TrimSpace(fresh.Execution.Reason) != "" {
				reason = fresh.Execution.Reason
			}
		}
		return nil, nil, "", fmt.Errorf("复核预览显示执行服务未就绪：%s", safeText(reason))
	}

	freshConfigRev := strings.TrimSpace(fresh.Execution.ConfigRevision)
	if freshConfigRev == "" {
		freshConfigRev = strings.TrimSpace(fresh.Workspace.ConfigRevision)
	}
	capsConfigRev := ""
	if execCaps.Workspace != nil {
		capsConfigRev = strings.TrimSpace(execCaps.Workspace.ConfigRevision)
	}
	switch rec.mode {
	case goalPlanModeRegistered:
		if rec.expectedConfigRev != "" && freshConfigRev != rec.expectedConfigRev {
			return nil, nil, "", errors.New("复核预览发现受信配置修订已变化，与确认快照不符，请重新预览并确认")
		}
	case goalPlanModePrepare:
		if rec.prepPlan != nil && rec.prepPlan.Registered && rec.expectedConfigRev != "" && freshConfigRev != rec.expectedConfigRev {
			return nil, nil, "", errors.New("复核预览发现受信配置修订已变化，与确认快照不符，请重新预览并确认")
		}
		if preparedInfo != nil {
			if wantRev := strings.TrimSpace(preparedInfo.Plan.ConfigRevision); wantRev != "" && freshConfigRev != wantRev {
				return nil, nil, "", errors.New("复核预览发现受信配置修订与刚刚登记的配置不一致，请重新预览并确认")
			}
		}
		if capsConfigRev != "" && freshConfigRev != capsConfigRev {
			return nil, nil, "", errors.New("复核预览发现执行服务配置修订在握手后发生变化，请重新预览并确认")
		}
	}

	// 复核唯一执行 Agent 与真实模型引用，拒绝隐式换 Agent、换档位、换提供方或换模型。
	freshProfile, profGaps := matchUniqueRegisteredProfile(fresh.Execution.Profiles, rec.profile, true)
	if freshProfile == nil || len(profGaps) > 0 {
		msg := "执行档位复核失败"
		if len(profGaps) > 0 {
			msg = strings.Join(profGaps, "；")
		}
		return nil, nil, "", errors.New(msg)
	}
	if freshProfile.Agent != rec.profile {
		return nil, nil, "", errors.New("复核预览返回了不同的执行 Agent，拒绝隐式切换")
	}
	switch rec.mode {
	case goalPlanModeRegistered:
		if !equalTaskProfile(freshProfile, rec.expectedProfile) {
			return nil, nil, "", errors.New("复核预览的执行档位、模型引用或指纹与确认快照不一致，拒绝隐式换 Agent 或模型")
		}
	case goalPlanModePrepare:
		if rec.prepPlan == nil {
			return nil, nil, "", errors.New("缺少受管准备快照，无法复核模型与档位绑定")
		}
		if err := verifyPreparedFreshProfile(freshProfile, rec.prepPlan, preparedInfo); err != nil {
			return nil, nil, "", err
		}
	}

	// 复核唯一工程与独立验收器绑定及已确认的验收范围，拒绝跨工程与隐式换验收器。
	freshCombo, comboGaps := matchUniqueRegisteredCombination(fresh.Execution.Workspaces, fresh.Execution.Combinations)
	if freshCombo == nil || len(comboGaps) > 0 {
		msg := "编码工程或独立验收器复核失败"
		if len(comboGaps) > 0 {
			msg = strings.Join(comboGaps, "；")
		}
		return nil, nil, "", errors.New(msg)
	}

	switch rec.mode {
	case goalPlanModeRegistered:
		if !equalTaskCombination(freshCombo, rec.expectedCombo) {
			return nil, nil, "", errors.New("复核预览的工程、验收器或验收范围与确认快照不一致，拒绝隐式换验收器")
		}
	case goalPlanModePrepare:
		if rec.prepPlan == nil {
			return nil, nil, "", errors.New("缺少受管准备快照，无法复核验收范围")
		}
		if rec.prepPlan.Registered {
			if len(rec.prepPlan.ExistingVerifiers) != 1 || freshCombo.VerifierRef != rec.prepPlan.ExistingVerifiers[0] {
				return nil, nil, "", errors.New("复核预览绑定的独立验收器与确认计划中的既有验收器不一致，已拒绝启动")
			}
		} else {
			wantPaths := backendlaunch.AssertionPaths(rec.assertions)
			gotPaths := sortedStringsCopy(freshCombo.AllowedPaths)
			if len(wantPaths) == 0 || !slices.Equal(gotPaths, wantPaths) {
				return nil, nil, "", errors.New("复核预览的独立验收允许路径与已确认核验断言范围不符，已拒绝启动")
			}
		}
	}

	return freshProfile, freshCombo, freshConfigRev, nil
}

func verifyPreparedFreshProfile(
	freshProfile *uiprotocol.TaskProfileOut,
	prepPlan *backendlaunch.PreparePlan,
	preparedInfo *backendlaunch.PreparedInfo,
) error {
	if strings.TrimSpace(freshProfile.Ref) != strings.TrimSpace(prepPlan.ProfileRef) {
		return errors.New("复核预览的执行档位引用与确认快照不一致，拒绝隐式换档位，请重新预览并确认")
	}
	if strings.TrimSpace(freshProfile.Agent) != strings.TrimSpace(prepPlan.Profile) {
		return errors.New("复核预览的执行 Agent 与确认快照不一致，拒绝隐式换 Agent")
	}
	if strings.TrimSpace(freshProfile.Model) != strings.TrimSpace(prepPlan.Model) {
		return errors.New("复核预览的模型与确认快照不一致，拒绝隐式换模型，请重新预览并确认")
	}
	if strings.TrimSpace(freshProfile.ModelRef) != strings.TrimSpace(prepPlan.ModelRef) {
		return errors.New("复核预览的模型引用与确认快照不一致，拒绝隐式换模型或换提供方，请重新预览并确认")
	}
	if !destinationMatchesProvider(freshProfile.Destination, prepPlan.Provider) {
		return errors.New("复核预览的模型提供方与确认快照不一致，拒绝隐式换提供方，请重新预览并确认")
	}
	expectedDigest := strings.TrimSpace(prepPlan.ProfileDigest)
	if expectedDigest == "" && preparedInfo != nil {
		expectedDigest = strings.TrimSpace(preparedInfo.Plan.ProfileDigest)
	}
	if expectedDigest != "" && strings.TrimSpace(freshProfile.Digest) != expectedDigest {
		return errors.New("复核预览的执行档位指纹与已确认配置不一致，拒绝隐式换档位、换提供方或换模型，请重新预览并确认")
	}
	return nil
}

func destinationMatchesProvider(destination, provider string) bool {
	provider = strings.TrimSpace(provider)
	destination = strings.TrimSpace(destination)
	if provider == "" || destination == "" {
		return true
	}
	return destination == provider || strings.HasPrefix(destination, provider+" · ")
}

func verifyGoalsStartOut(
	out uiprotocol.GoalsStartOut,
	expectedInstanceID string,
	expectedCommandID string,
	expectedWorkspaceID string,
	sent uiprotocol.GoalsStartArgs,
) error {
	if strings.TrimSpace(out.InstanceID) != strings.TrimSpace(expectedInstanceID) {
		return errors.New("目标启动返回的后台实例标识与执行服务不一致")
	}
	if strings.TrimSpace(out.CommandID) != expectedCommandID {
		return errors.New("目标启动返回的命令标识与请求不一致")
	}
	if out.Workspace != nil && strings.TrimSpace(out.Workspace.WorkspaceID) != "" &&
		out.Workspace.WorkspaceID != expectedWorkspaceID {
		return errors.New("目标启动返回的工作空间身份与当前工程不一致")
	}
	if strings.TrimSpace(out.ConfigRevision) != "" && strings.TrimSpace(sent.ExpectedConfigRevision) != "" &&
		strings.TrimSpace(out.ConfigRevision) != strings.TrimSpace(sent.ExpectedConfigRevision) {
		return errors.New("目标启动返回的配置修订与确认复核的配置修订不一致")
	}
	if strings.TrimSpace(out.TopicID) == "" || strings.TrimSpace(out.GoalID) == "" {
		return errors.New("目标启动未返回完整的持久议题与目标标识")
	}
	if out.SuiteID != sent.SuiteID || out.SuiteRevision != sent.SuiteRevision {
		return errors.New("目标启动返回的套件标识与确认套件不一致")
	}
	if sent.SuiteID == uiprotocol.SuiteCustomerServiceID {
		if strings.TrimSpace(out.TaskID) != "" || out.Task != nil {
			return errors.New("售前客服目标启动结果不得携带编程任务标识")
		}
		if out.Presales == nil {
			return errors.New("售前客服目标启动结果缺少结构化售前状态")
		}
		if out.Presales.Sent {
			return errors.New("售前客服目标违反禁止外发约束，已拒绝结果")
		}
		if strings.TrimSpace(out.Presales.Status) == "" {
			return errors.New("售前客服目标启动结果缺少明确业务状态")
		}
		if out.Presales.Status == uiprotocol.GoalsStartPresalesStatusAskUser && out.Presales.PendingQuestion == nil {
			return errors.New("售前客服待补充条件状态缺少待答问题")
		}
		if out.Presales.Status == uiprotocol.GoalsStartPresalesStatusDraft && out.Presales.Delivery == nil {
			return errors.New("售前客服草稿状态缺少待复核交付物")
		}
		return nil
	}
	if strings.TrimSpace(out.TaskID) == "" {
		return errors.New("目标启动未返回完整的持久任务标识")
	}
	return nil
}

func wrapStartDispatchError(err error) error {
	if isBackendChangedErr(err) {
		return fmt.Errorf("执行服务实例已变化，目标启动未执行，请重新预览并确认：%w", err)
	}
	if isTransportOrTimeoutErr(err) {
		return fmt.Errorf("与执行服务连接中断，未能确认目标启动结果；未新建命令也未盲目重复派发，恢复后可用同一 command_id 核对恢复：%w", err)
	}
	return fmt.Errorf("目标启动失败：%w", err)
}

func isTransportOrTimeoutErr(err error) bool {
	var uerr *uiclient.Error
	if errors.As(err, &uerr) {
		return uerr.Code == uiclient.CodeTransport || uerr.Code == uiclient.CodeTimeout
	}
	return errors.Is(err, context.DeadlineExceeded)
}

func isBackendChangedErr(err error) bool {
	var uerr *uiclient.Error
	return errors.As(err, &uerr) && uerr.Code == uiprotocol.CodeBackendChanged
}

func equalChatGoalOffer(a, b uiprotocol.ChatGoalOffer) bool {
	if a.OfferID != b.OfferID || a.CommandID != b.CommandID {
		return false
	}
	if !equalGoalStartDraft(a.Draft, b.Draft) {
		return false
	}
	if !slices.Equal(a.Steps, b.Steps) || a.Dimensions != b.Dimensions || !equalPresalesDemandArgsPtr(a.Presales, b.Presales) {
		return false
	}
	if len(a.Assertions) != len(b.Assertions) {
		return false
	}
	for i := range a.Assertions {
		x, y := a.Assertions[i], b.Assertions[i]
		if x.Kind != y.Kind || x.Name != y.Name || x.Path != y.Path || x.Text != y.Text ||
			!slices.Equal(x.JSONPath, y.JSONPath) || !bytes.Equal(x.Value, y.Value) {
			return false
		}
	}
	return true
}

func equalGoalStartDraft(a, b uiprotocol.GoalStartDraft) bool {
	return a.Title == b.Title &&
		a.Objective == b.Objective &&
		a.Note == b.Note &&
		slices.Equal(a.Constraints, b.Constraints) &&
		slices.Equal(a.Acceptance, b.Acceptance)
}

func equalBoardDimensionsPtr(a, b *uiprotocol.BoardDimensions) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func equalPlannedStartArgs(a, b uiprotocol.GoalsStartArgs) bool {
	return a.ExpectedBackendInstanceID == b.ExpectedBackendInstanceID &&
		a.ExpectedWorkspaceID == b.ExpectedWorkspaceID &&
		a.ExpectedConfigRevision == b.ExpectedConfigRevision &&
		a.TopicID == b.TopicID &&
		a.TopicTitle == b.TopicTitle &&
		a.TopicSummary == b.TopicSummary &&
		a.GoalID == b.GoalID &&
		a.ExpectedGoalRevision == b.ExpectedGoalRevision &&
		equalGoalStartDraft(a.Draft, b.Draft) &&
		a.SuiteID == b.SuiteID &&
		a.SuiteRevision == b.SuiteRevision &&
		equalBoardDimensionsPtr(a.Dimensions, b.Dimensions) &&
		equalPresalesDemandArgsPtr(a.Presales, b.Presales) &&
		a.ProfileRef == b.ProfileRef &&
		a.WorkspaceRef == b.WorkspaceRef &&
		a.VerifierRef == b.VerifierRef &&
		slices.Equal(a.ReadRefs, b.ReadRefs) &&
		a.DeadlineSeconds == b.DeadlineSeconds &&
		equalChatGoalAssertionLists(a.Assertions, b.Assertions)
}

// cloneChatGoalAssertions 深拷贝协议 DTO 断言及其嵌套 JSONPath 与 Value，避免计划、确认快照与
// 重放入参共享底层数据后被界面或并发流程改动。
func cloneChatGoalAssertions(in []uiprotocol.ChatGoalAssertion) []uiprotocol.ChatGoalAssertion {
	if len(in) == 0 {
		return nil
	}
	out := make([]uiprotocol.ChatGoalAssertion, len(in))
	for i, a := range in {
		out[i] = uiprotocol.ChatGoalAssertion{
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

// chatGoalAssertionsFromAcceptance 将受管验收断言转换为协议 DTO 的只读副本，字段与 JSON 标签同形。
func chatGoalAssertionsFromAcceptance(in []backendlaunch.AcceptanceAssertion) []uiprotocol.ChatGoalAssertion {
	if len(in) == 0 {
		return nil
	}
	out := make([]uiprotocol.ChatGoalAssertion, len(in))
	for i, a := range in {
		out[i] = uiprotocol.ChatGoalAssertion{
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

// acceptanceAssertionsFromChat 将协议 DTO 断言转换为受管验收断言的深拷贝，供摘要与 goalcheck 校验使用。
func acceptanceAssertionsFromChat(in []uiprotocol.ChatGoalAssertion) []backendlaunch.AcceptanceAssertion {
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

// equalChatGoalAssertionLists 深比较两份协议 DTO 断言：路径、文本、JSONPath 与原始 JSON 值都必须逐项一致。
func equalChatGoalAssertionLists(a, b []uiprotocol.ChatGoalAssertion) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Kind != y.Kind || x.Name != y.Name || x.Path != y.Path || x.Text != y.Text ||
			!slices.Equal(x.JSONPath, y.JSONPath) || !bytes.Equal(x.Value, y.Value) {
			return false
		}
	}
	return true
}

// equalGoalCheckAssertionLists 深比较两份声明式断言：路径、文本、JSONPath 与原始 JSON 值都必须逐项一致。
func equalGoalCheckAssertionLists(a, b []goalcheck.Assertion) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Kind != y.Kind || x.Name != y.Name || x.Path != y.Path || x.Text != y.Text ||
			!slices.Equal(x.JSONPath, y.JSONPath) || !bytes.Equal(x.Value, y.Value) {
			return false
		}
	}
	return true
}

func equalPresalesDemandArgsPtr(a, b *uiprotocol.PresalesDemandArgs) bool {
	if a == nil || b == nil {
		return a == b
	}
	if (a.BudgetFen == nil) != (b.BudgetFen == nil) {
		return false
	}
	if a.BudgetFen != nil && *a.BudgetFen != *b.BudgetFen {
		return false
	}
	return a.Operation == b.Operation &&
		a.RequestedStore == b.RequestedStore &&
		a.Currency == b.Currency &&
		a.BudgetText == b.BudgetText &&
		a.Limit == b.Limit &&
		a.Occasion == b.Occasion &&
		slices.Equal(a.Preferences, b.Preferences) &&
		slices.Equal(a.Constraints, b.Constraints) &&
		a.Explanation == b.Explanation &&
		a.AskPreferences == b.AskPreferences &&
		a.AskConstraints == b.AskConstraints &&
		a.ExpectedSourceRevision == b.ExpectedSourceRevision &&
		a.ExpectedSourceDigest == b.ExpectedSourceDigest
}

func equalPresalesMaterials(a, b *uiprotocol.GoalsStartMaterialsOut) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Kind == b.Kind &&
		a.Source == b.Source &&
		a.Revision == b.Revision &&
		a.Synthetic == b.Synthetic &&
		a.FormalImported == b.FormalImported &&
		a.Store == b.Store &&
		a.Team == b.Team &&
		slices.Equal(sortedStringsCopy(a.Brands), sortedStringsCopy(b.Brands)) &&
		a.SourceDigest == b.SourceDigest &&
		a.Currency == b.Currency &&
		a.CollectedAt == b.CollectedAt &&
		a.ExpiresAt == b.ExpiresAt
}

func equalTaskProfile(a, b *uiprotocol.TaskProfileOut) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Ref == b.Ref &&
		a.Agent == b.Agent &&
		a.Model == b.Model &&
		a.ModelRef == b.ModelRef &&
		a.Digest == b.Digest &&
		a.Network == b.Network &&
		a.NetworkMode == b.NetworkMode &&
		a.Destination == b.Destination &&
		a.Available == b.Available
}

func equalTaskCombination(a, b *uiprotocol.TaskCombinationOut) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.WorkspaceRef == b.WorkspaceRef &&
		a.VerifierRef == b.VerifierRef &&
		a.VerifierDigest == b.VerifierDigest &&
		slices.Equal(sortedStringsCopy(a.AllowedPaths), sortedStringsCopy(b.AllowedPaths)) &&
		slices.Equal(sortedStringsCopy(a.Checks), sortedStringsCopy(b.Checks))
}
