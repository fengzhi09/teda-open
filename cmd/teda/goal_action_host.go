package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"teda/internal/backendlaunch"
	"teda/internal/interaction"
	"teda/internal/interactionmcp"
	"teda/internal/tui"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

var _ tui.ActionOfferMCPHost = (*goalEntryHost)(nil)

type actionGoalCommandRecord struct {
	offerID    string
	offerRev   string
	topicID    string
	goalID     string
	goalRev    uint64
	goalTitle  string
	wsID       string
	instanceID string
	client     *uiclient.Client
	caps       uiprotocol.CapabilitiesOut
	inFlight   bool
	uncertain  bool
	completed  bool
}

type actionProposeCommandRecord struct {
	offerID    string
	offerRev   string
	goalID     string
	goalRev    uint64
	runID      string
	stepID     string
	driverID   string
	action     string
	digest     string
	wsID       string
	instanceID string
	client     *uiclient.Client
	caps       uiprotocol.CapabilitiesOut
	inFlight   bool
	uncertain  bool
	proposal   *uiprotocol.InteractionProposal
}

// latestManagedExecutionBinding 只读检查底层 goalHost 是否已建立受管正式服务句柄，
// 不修改 chatGoalRun.client 或 F2 受管绑定，确保主对话首次开工存在预览服务与正式服务时优先使用正式实例。
func (h *goalEntryHost) latestManagedExecutionBinding() (*uiclient.Client, uiprotocol.CapabilitiesOut, bool) {
	h.mu.Lock()
	if h.actionManaged != nil && h.actionManaged.Client != nil {
		cli, caps := h.actionManaged.Client, h.actionManaged.Caps
		h.mu.Unlock()
		return cli, caps, true
	}
	hosts := make([]*goalHost, 0, len(h.hosts))
	for _, host := range h.hosts {
		if host != nil {
			hosts = append(hosts, host)
		}
	}
	h.mu.Unlock()

	for _, host := range hosts {
		host.mu.Lock()
		n := len(host.managedHandles)
		var last *backendlaunch.ManagedHandle
		if n > 0 {
			last = host.managedHandles[n-1]
		}
		host.mu.Unlock()
		if last != nil && last.Client != nil {
			return last.Client, last.Caps, true
		}
	}
	return nil, uiprotocol.CapabilitiesOut{}, false
}

// ResolveActionService 解析并核验主对话受控动作（BU/CU）应使用的正式服务实例：
// 1. 优先复用已有正式受管共享服务实例（含同工程通过 ConnectManaged/PrepareManaged 启动的实例）；
// 2. 若当前工程已登记受管共享服务，经 ConnectManaged 连接或拉起正式服务并核验工作区身份；
// 3. 若当前为空白未登记工程（ErrNoManagedConfig），绝不强塞 coding 或演示客服，也不要求 Docker 或 L2 资料，
//    直接核验当前工作区正式服务可写、工作区一致且实例未漂移后使用；
// 4. 若受管服务存在真实故障（端口冲突、配置损坏、只读降级、实例变化），明确拒绝，绝不静默降级到旧实例。
func (h *goalEntryHost) ResolveActionService(ctx context.Context) (tui.ActionOfferServiceBinding, error) {
	if h == nil || h.client == nil {
		return tui.ActionOfferServiceBinding{}, errors.New("目标入口宿主未初始化或缺少后台客户端")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return tui.ActionOfferServiceBinding{}, err
	}
	if h.root == "" {
		return tui.ActionOfferServiceBinding{}, errors.New("缺少可信启动目录 root，无法核实当前工程")
	}
	paths, err := backendlaunch.LocateManaged(h.root)
	if err != nil {
		return tui.ActionOfferServiceBinding{}, fmt.Errorf("无法定位当前工程目录：%w", err)
	}

	// 1. 若已有受管正式实例，先在线核对实例未变化且工作区可写匹配。
	if cli, caps, ok := h.latestManagedExecutionBinding(); ok {
		liveCaps, err := verifyFormalActionServiceClient(ctx, cli, caps.InstanceID, paths.WorkspaceID)
		if err == nil {
			return tui.ActionOfferServiceBinding{Client: cli, Caps: liveCaps}, nil
		}
		// 若已缓存的受管句柄实例已变化或不可达，清理 actionManaged 缓存后重新核验，绝不静默沿用旧实例。
		h.mu.Lock()
		if h.actionManaged != nil && h.actionManaged.Client == cli {
			old := h.actionManaged
			h.actionManaged = nil
			h.mu.Unlock()
			_ = old.Release()
		} else {
			h.mu.Unlock()
		}
		if isBackendChangedErr(err) {
			return tui.ActionOfferServiceBinding{}, fmt.Errorf("正式受管服务实例已变化，旧实例不可再用，请重新核对：%w", err)
		}
	}

	// 2. 尝试接入当前工程既有受管共享服务（若存在）。
	connectFn := h.connectManaged
	if connectFn == nil {
		connectFn = backendlaunch.ConnectManaged
	}
	handle, err := connectFn(ctx, backendlaunch.ManagedConnectOptions{Root: paths.Root})
	if err == nil {
		if handle == nil || handle.Client == nil {
			if handle != nil {
				_ = handle.Release()
			}
			return tui.ActionOfferServiceBinding{}, errors.New("受管共享服务未返回有效客户端")
		}
		liveCaps, verifyErr := verifyFormalActionServiceClient(ctx, handle.Client, handle.Caps.InstanceID, paths.WorkspaceID)
		if verifyErr != nil {
			_ = handle.Release()
			return tui.ActionOfferServiceBinding{}, verifyErr
		}
		h.mu.Lock()
		if h.actionManaged != nil && h.actionManaged != handle {
			_ = h.actionManaged.Release()
		}
		h.actionManaged = handle
		h.mu.Unlock()
		return tui.ActionOfferServiceBinding{Client: handle.Client, Caps: liveCaps}, nil
	}
	if !errors.Is(err, backendlaunch.ErrNoManagedConfig) {
		return tui.ActionOfferServiceBinding{}, fmt.Errorf("受管共享服务不可用，拒绝回退旧预览实例：%w", err)
	}

	// 3. 空白未登记工程（无受管配置）：无需 coding/客服套件、无需 Docker/L2 资料，核验当前工作区正式服务。
	expectedInst, err := h.resolveExpectedInstanceID()
	if err != nil {
		return tui.ActionOfferServiceBinding{}, err
	}
	liveCaps, err := verifyFormalActionServiceClient(ctx, h.client, expectedInst, paths.WorkspaceID)
	if err != nil {
		return tui.ActionOfferServiceBinding{}, err
	}
	return tui.ActionOfferServiceBinding{Client: h.client, Caps: liveCaps}, nil
}

func verifyFormalActionServiceClient(
	ctx context.Context,
	client *uiclient.Client,
	expectedInstanceID string,
	expectedWorkspaceID string,
) (uiprotocol.CapabilitiesOut, error) {
	if client == nil {
		return uiprotocol.CapabilitiesOut{}, errors.New("缺少正式后台客户端")
	}
	var liveCaps uiprotocol.CapabilitiesOut
	if err := client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &liveCaps); err != nil {
		if isBackendChangedErr(err) {
			return uiprotocol.CapabilitiesOut{}, fmt.Errorf("后台实例已变化，旧实例不可继续提交：%w", err)
		}
		return uiprotocol.CapabilitiesOut{}, fmt.Errorf("核验正式后台能力失败：%w", err)
	}
	liveInst := strings.TrimSpace(liveCaps.InstanceID)
	if liveInst == "" {
		liveInst = strings.TrimSpace(client.InstanceID())
	}
	if liveInst == "" {
		return uiprotocol.CapabilitiesOut{}, errors.New("后台未返回有效实例标识")
	}
	expInst := strings.TrimSpace(expectedInstanceID)
	if expInst != "" && liveInst != expInst {
		return uiprotocol.CapabilitiesOut{}, errors.New("后台实例标识与预期不一致，已拒绝跨实例操作")
	}
	if clientInst := strings.TrimSpace(client.InstanceID()); clientInst != "" && clientInst != liveInst {
		return uiprotocol.CapabilitiesOut{}, errors.New("后台客户端固定实例已变化，已拒绝旧实例")
	}
	if !liveCaps.Board.Available {
		reason := strings.TrimSpace(liveCaps.Board.Reason)
		if reason == "" {
			reason = "当前后台不支持持久目标看板"
		}
		return uiprotocol.CapabilitiesOut{}, errors.New(reason)
	}
	if liveCaps.Workspace != nil {
		if liveCaps.Workspace.ReadOnly {
			reason := strings.TrimSpace(liveCaps.Workspace.Reason)
			if reason == "" {
				reason = "当前工作区处于只读模式，禁止受控动作写入"
			}
			return uiprotocol.CapabilitiesOut{}, errors.New(reason)
		}
		wsID := strings.TrimSpace(liveCaps.Workspace.WorkspaceID)
		if expectedWorkspaceID != "" && wsID != "" && wsID != expectedWorkspaceID {
			return uiprotocol.CapabilitiesOut{}, errors.New("后台绑定的工作空间与当前工程不一致，已拒绝跨工程操作")
		}
	}
	liveCaps.InstanceID = liveInst
	return liveCaps, nil
}

// verifyLiveActionOffer 通过原对话客户端 ui.chat.get 复核当前 ActionOffer 未过期、未漂移且未被篡改。
func (h *goalEntryHost) verifyLiveActionOffer(
	ctx context.Context,
	offer uiprotocol.ChatActionOffer,
	goalID string,
) (uiprotocol.ChatActionOffer, error) {
	convRef := strings.TrimSpace(offer.ConversationRef)
	offerID := strings.TrimSpace(offer.OfferID)
	commandID := strings.TrimSpace(offer.CommandID)
	offerRev := strings.TrimSpace(offer.OfferRevision)

	if convRef == "" || offerID == "" || commandID == "" || offerRev == "" {
		return uiprotocol.ChatActionOffer{}, errors.New("受控动作提议缺少会话、提议编号、命令编号或修订指纹，已拒绝")
	}
	expectedInst, err := h.resolveExpectedInstanceID()
	if err != nil {
		return uiprotocol.ChatActionOffer{}, err
	}

	var chatOut uiprotocol.ChatOut
	if err := h.client.Call(ctx, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{
		ConversationRef:       convRef,
		SupportsDraftQuestion: true,
		GoalID:                strings.TrimSpace(goalID),
	}, &chatOut); err != nil {
		return uiprotocol.ChatActionOffer{}, fmt.Errorf("通过原对话核实动作提议失败：%w", err)
	}
	if liveInst := strings.TrimSpace(h.client.InstanceID()); liveInst != "" && liveInst != expectedInst {
		return uiprotocol.ChatActionOffer{}, errors.New("原对话后台实例已变化，旧动作提议不可复用")
	}
	if outInst := strings.TrimSpace(chatOut.InstanceID); outInst != "" && outInst != expectedInst {
		return uiprotocol.ChatActionOffer{}, errors.New("原对话回执所属后台实例与预期不一致，旧动作提议不可复用")
	}
	if strings.TrimSpace(chatOut.ConversationRef) != convRef {
		return uiprotocol.ChatActionOffer{}, errors.New("原对话返回的会话标识与动作提议不一致，已拒绝")
	}
	if chatOut.Stage != "idle" || chatOut.ActionOffer == nil {
		return uiprotocol.ChatActionOffer{}, errors.New("当前对话中的受控动作提议已过期或已被新轮次替代，请重新核对")
	}

	live := *chatOut.ActionOffer
	if strings.TrimSpace(live.OfferID) != offerID || strings.TrimSpace(live.CommandID) != commandID {
		return uiprotocol.ChatActionOffer{}, errors.New("受控动作提议已过期或轮次不匹配，已拒绝旧提议")
	}
	liveBackendInst := strings.TrimSpace(live.BackendInstanceID)
	if liveBackendInst == "" {
		return uiprotocol.ChatActionOffer{}, errors.New("受控动作提议缺少后台实例绑定标识，已拒绝")
	}
	if liveBackendInst != expectedInst {
		return uiprotocol.ChatActionOffer{}, errors.New("受控动作提议绑定的后台实例与原对话实例不一致，已拒绝")
	}
	if offerInst := strings.TrimSpace(offer.BackendInstanceID); offerInst != "" && offerInst != liveBackendInst {
		return uiprotocol.ChatActionOffer{}, errors.New("受控动作提议绑定的后台实例与原对话快照不一致，已拒绝")
	}
	if offerWS := strings.TrimSpace(offer.WorkspaceID); offerWS != "" && strings.TrimSpace(live.WorkspaceID) != "" &&
		offerWS != strings.TrimSpace(live.WorkspaceID) {
		return uiprotocol.ChatActionOffer{}, errors.New("受控动作提议所属工作空间与原对话快照不一致，已拒绝")
	}
	if live.Readiness == uiprotocol.ChatActionOfferStale {
		return uiprotocol.ChatActionOffer{}, errors.New(firstNonEmptyActionText(strings.TrimSpace(live.BlockReason), "目标修订、驱动或授权已变化，旧动作提议已失效"))
	}
	if strings.TrimSpace(live.OfferRevision) != offerRev {
		return uiprotocol.ChatActionOffer{}, errors.New("受控动作提议的修订指纹已变化（目标、驱动或权限有更新），请先核实最新状态")
	}
	if strings.TrimSpace(live.Action) != strings.TrimSpace(offer.Action) ||
		strings.TrimSpace(live.RequiredScope) != strings.TrimSpace(offer.RequiredScope) ||
		strings.TrimSpace(live.ParamsDigest) != strings.TrimSpace(offer.ParamsDigest) ||
		strings.TrimSpace(live.Target.Kind) != strings.TrimSpace(offer.Target.Kind) ||
		strings.TrimSpace(live.Target.SiteOrigin) != strings.TrimSpace(offer.Target.SiteOrigin) ||
		strings.TrimSpace(live.Target.URL) != strings.TrimSpace(offer.Target.URL) ||
		strings.TrimSpace(live.Target.AppID) != strings.TrimSpace(offer.Target.AppID) ||
		strings.TrimSpace(live.Target.WindowID) != strings.TrimSpace(offer.Target.WindowID) ||
		strings.TrimSpace(live.Control.ControlID) != strings.TrimSpace(offer.Control.ControlID) {
		return uiprotocol.ChatActionOffer{}, errors.New("受控动作内容或参数摘要与原对话实时快照不一致，已拒绝")
	}
	return live, nil
}

// CreateActionGoal 在空工程根据后台校验过的 GoalDraft，经正式/受管服务与 ui.board.apply
// 创建持久 Topic 与 Goal，绝不强塞 coding 或演示客服套件，绝不要求 Docker 或 L2 资料。
func (h *goalEntryHost) CreateActionGoal(
	ctx context.Context,
	offer uiprotocol.ChatActionOffer,
	commandID string,
) (tui.ActionOfferGoalCreated, error) {
	if h == nil || h.client == nil {
		return tui.ActionOfferGoalCreated{}, errors.New("目标入口宿主未初始化或缺少后台客户端")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return tui.ActionOfferGoalCreated{}, err
	}
	cmdID := strings.TrimSpace(commandID)
	if !goalCommandIDPattern.MatchString(cmdID) || len(cmdID) > 60 {
		return tui.ActionOfferGoalCreated{}, errors.New("命令编号不合法，无法创建持久目标")
	}

	// 若同一 command_id 已登记过，核对同一提议并在原正式实例按幂等编号恢复，绝不重复新建。
	h.mu.Lock()
	prev, hasPrev := h.actionGoalCmds[cmdID]
	alreadyInFlight := hasPrev && prev.inFlight
	sameOffer := hasPrev && prev.offerID == strings.TrimSpace(offer.OfferID) && prev.offerRev == strings.TrimSpace(offer.OfferRevision)
	if hasPrev && sameOffer && !prev.inFlight && !prev.completed {
		prev.inFlight = true
		h.actionGoalCmds[cmdID] = prev
	}
	h.mu.Unlock()
	if hasPrev {
		if !sameOffer {
			return tui.ActionOfferGoalCreated{}, errors.New("同一命令编号已用于其他动作提议，拒绝重用")
		}
		if alreadyInFlight {
			return tui.ActionOfferGoalCreated{}, errors.New("该持久目标正在创建中，未重复发送")
		}
		if prev.completed && prev.goalID != "" {
			return tui.ActionOfferGoalCreated{
				Client:       prev.client,
				Caps:         prev.caps,
				TopicID:      prev.topicID,
				GoalID:       prev.goalID,
				GoalRevision: prev.goalRev,
				GoalTitle:    prev.goalTitle,
				WorkspaceID:  prev.wsID,
				Replayed:     true,
			}, nil
		}
		clearGoalInFlight := func() {
			h.mu.Lock()
			if cur, ok := h.actionGoalCmds[cmdID]; ok {
				cur.inFlight = false
				h.actionGoalCmds[cmdID] = cur
			}
			h.mu.Unlock()
		}
		if prev.client == nil {
			clearGoalInFlight()
			return tui.ActionOfferGoalCreated{}, errors.New("原命令绑定的正式服务实例不可用，无法核对恢复")
		}
		if _, err := verifyFormalActionServiceClient(ctx, prev.client, prev.instanceID, prev.wsID); err != nil {
			clearGoalInFlight()
			return tui.ActionOfferGoalCreated{}, err
		}
		if offer.GoalDraft == nil {
			clearGoalInFlight()
			return tui.ActionOfferGoalCreated{}, errors.New("缺少空工程目标草稿，无法恢复创建")
		}
		return h.applyActionGoalDraft(ctx, prev.client, prev.caps, prev.wsID, offer, cmdID)
	}

	live, err := h.verifyLiveActionOffer(ctx, offer, "")
	if err != nil {
		return tui.ActionOfferGoalCreated{}, err
	}
	if live.Readiness != uiprotocol.ChatActionOfferNeedsGoal || live.GoalDraft == nil {
		return tui.ActionOfferGoalCreated{}, errors.New("当前动作提议不处于空工程建目标状态，未创建新目标")
	}
	if live.GoalDraft.RequiresSuiteBinding {
		return tui.ActionOfferGoalCreated{}, errors.New("空工程受控动作草稿不得要求绑定编程或演示客服套件")
	}

	svc, err := h.ResolveActionService(ctx)
	if err != nil {
		return tui.ActionOfferGoalCreated{}, err
	}
	wsID := strings.TrimSpace(live.WorkspaceID)
	if svc.Caps.Workspace != nil && strings.TrimSpace(svc.Caps.Workspace.WorkspaceID) != "" {
		if wsID != "" && wsID != strings.TrimSpace(svc.Caps.Workspace.WorkspaceID) {
			return tui.ActionOfferGoalCreated{}, errors.New("正式服务工作空间与动作提议工作空间不一致，已拒绝")
		}
		wsID = strings.TrimSpace(svc.Caps.Workspace.WorkspaceID)
	}

	// 只读核验正式服务上是否已有活动目标，避免预览服务视图滞后导致重复建目标。
	var boardOut uiprotocol.BoardOut
	if err := svc.Client.Call(ctx, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{}, &boardOut); err != nil {
		return tui.ActionOfferGoalCreated{}, fmt.Errorf("核验正式服务活动目标失败：%w", err)
	}
	for _, g := range boardOut.Goals {
		if g.Status == "active" {
			return tui.ActionOfferGoalCreated{}, errors.New("正式服务上已存在活动目标，请先刷新并选择已有目标，未重复新建")
		}
	}

	h.mu.Lock()
	if _, exists := h.actionGoalCmds[cmdID]; exists {
		h.mu.Unlock()
		return tui.ActionOfferGoalCreated{}, errors.New("同一命令编号正在处理中，未重复创建持久目标")
	}
	h.actionGoalCmds[cmdID] = actionGoalCommandRecord{
		offerID:    live.OfferID,
		offerRev:   live.OfferRevision,
		wsID:       wsID,
		instanceID: svc.Caps.InstanceID,
		client:     svc.Client,
		caps:       svc.Caps,
		inFlight:   true,
	}
	h.mu.Unlock()

	return h.applyActionGoalDraft(ctx, svc.Client, svc.Caps, wsID, live, cmdID)
}

func (h *goalEntryHost) applyActionGoalDraft(
	ctx context.Context,
	client *uiclient.Client,
	caps uiprotocol.CapabilitiesOut,
	wsID string,
	offer uiprotocol.ChatActionOffer,
	cmdID string,
) (tui.ActionOfferGoalCreated, error) {
	draft := offer.GoalDraft
	var topicOut uiprotocol.BoardOut
	if err := client.Call(ctx, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		Action:                    uiprotocol.BoardActionCreateTopic,
		CommandID:                 cmdID + "-t",
		Title:                     draft.TopicTitle,
		Summary:                   draft.TopicSummary,
		ExpectedBackendInstanceID: caps.InstanceID,
	}, &topicOut); err != nil {
		h.mu.Lock()
		if isActionHostUncertainErr(err) {
			rec := h.actionGoalCmds[cmdID]
			rec.inFlight = false
			rec.uncertain = true
			h.actionGoalCmds[cmdID] = rec
		} else {
			delete(h.actionGoalCmds, cmdID)
		}
		var staleHandle *backendlaunch.ManagedHandle
		if isBackendChangedErr(err) && h.actionManaged != nil && h.actionManaged.Client == client {
			staleHandle = h.actionManaged
			h.actionManaged = nil
		}
		h.mu.Unlock()
		if staleHandle != nil {
			_ = staleHandle.Release()
		}
		return tui.ActionOfferGoalCreated{}, fmt.Errorf("经正式服务创建持久议题失败：%w", err)
	}
	topicID := ""
	if topicOut.Receipt != nil {
		topicID = strings.TrimSpace(topicOut.Receipt.TargetID)
	}
	if topicID == "" {
		for _, tp := range topicOut.Topics {
			if tp.Title == draft.TopicTitle {
				topicID = tp.ID
				break
			}
		}
	}
	if topicID == "" {
		h.mu.Lock()
		rec := h.actionGoalCmds[cmdID]
		rec.inFlight = false
		rec.uncertain = true
		h.actionGoalCmds[cmdID] = rec
		h.mu.Unlock()
		return tui.ActionOfferGoalCreated{}, errors.New("创建持久议题后未返回有效议题标识")
	}

	h.mu.Lock()
	rec := h.actionGoalCmds[cmdID]
	rec.topicID = topicID
	h.actionGoalCmds[cmdID] = rec
	h.mu.Unlock()

	var goalOut uiprotocol.BoardOut
	if err := client.Call(ctx, uiprotocol.FuncBoardApply, uiprotocol.BoardApplyArgs{
		Action:                    uiprotocol.BoardActionCreateGoal,
		CommandID:                 cmdID + "-g",
		TopicID:                   topicID,
		Title:                     draft.Draft.Title,
		Objective:                 draft.Draft.Objective,
		Constraints:               append([]string(nil), draft.Draft.Constraints...),
		Acceptance:                append([]string(nil), draft.Draft.Acceptance...),
		Note:                      draft.Draft.Note,
		ExpectedBackendInstanceID: caps.InstanceID,
	}, &goalOut); err != nil {
		h.mu.Lock()
		rec := h.actionGoalCmds[cmdID]
		rec.inFlight = false
		rec.uncertain = isActionHostUncertainErr(err)
		h.actionGoalCmds[cmdID] = rec
		var staleHandle *backendlaunch.ManagedHandle
		if isBackendChangedErr(err) && h.actionManaged != nil && h.actionManaged.Client == client {
			staleHandle = h.actionManaged
			h.actionManaged = nil
		}
		h.mu.Unlock()
		if staleHandle != nil {
			_ = staleHandle.Release()
		}
		return tui.ActionOfferGoalCreated{}, fmt.Errorf("经正式服务创建持久目标失败：%w", err)
	}
	goalID := ""
	if goalOut.Receipt != nil {
		goalID = strings.TrimSpace(goalOut.Receipt.TargetID)
	}
	var goalRev uint64
	goalTitle := draft.Draft.Title
	for _, g := range goalOut.Goals {
		if (goalID != "" && g.ID == goalID) || (goalID == "" && g.TopicID == topicID && g.Title == draft.Draft.Title) {
			goalID = g.ID
			goalRev = g.Revision
			goalTitle = g.Title
			break
		}
	}
	if goalID == "" {
		h.mu.Lock()
		rec := h.actionGoalCmds[cmdID]
		rec.inFlight = false
		rec.uncertain = true
		h.actionGoalCmds[cmdID] = rec
		h.mu.Unlock()
		return tui.ActionOfferGoalCreated{}, errors.New("创建持久目标后未返回有效目标标识")
	}

	h.mu.Lock()
	h.actionGoalCmds[cmdID] = actionGoalCommandRecord{
		offerID:    offer.OfferID,
		offerRev:   offer.OfferRevision,
		topicID:    topicID,
		goalID:     goalID,
		goalRev:    goalRev,
		goalTitle:  goalTitle,
		wsID:       wsID,
		instanceID: caps.InstanceID,
		client:     client,
		caps:       caps,
		inFlight:   false,
		uncertain:  false,
		completed:  true,
	}
	h.mu.Unlock()

	if h.hasInteractionMCPBackend() {
		nativeConnPath := ""
		h.mu.Lock()
		if h.actionManaged != nil {
			nativeConnPath = strings.TrimSpace(h.actionManaged.Paths.ConnectionPath)
		}
		h.mu.Unlock()
		runID := firstNonEmptyActionText(offer.RunID, draft.RunID)
		stepID := firstNonEmptyActionText(offer.StepID, draft.StepID)
		h.interactionMCP.RecordStartedGoalWithContext(ctx, goalStarted{
			Client: client,
			Caps:   caps,
			Result: uiprotocol.GoalsStartOut{
				TopicID:      topicID,
				GoalID:       goalID,
				GoalRevision: goalRev,
			},
		}, cmdID, nativeConnPath, GoalL3StageHint{
			Title:       goalTitle,
			Objective:   strings.TrimSpace(draft.Draft.Objective),
			Constraints: append([]string(nil), draft.Draft.Constraints...),
			Acceptance:  append([]string(nil), draft.Draft.Acceptance...),
			RunID:       runID,
			StepID:      stepID,
		})
	}

	return tui.ActionOfferGoalCreated{
		Client:       client,
		Caps:         caps,
		TopicID:      topicID,
		GoalID:       goalID,
		GoalRevision: goalRev,
		GoalTitle:    goalTitle,
		WorkspaceID:  wsID,
		Replayed:     goalOut.Receipt != nil && goalOut.Receipt.Replayed,
	}, nil
}

// ProposeAction 在用户显式确认后复核原对话动作提议修订未漂移，并经正式服务实例提交真实 ui.interaction.propose。
// 绝不自动批准、绝不向旧实例或新实例盲目重发。
func (h *goalEntryHost) ProposeAction(
	ctx context.Context,
	offer uiprotocol.ChatActionOffer,
	commandID string,
) (tui.ActionOfferProposalResult, error) {
	if h == nil || h.client == nil {
		return tui.ActionOfferProposalResult{}, errors.New("目标入口宿主未初始化或缺少后台客户端")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return tui.ActionOfferProposalResult{}, err
	}
	cmdID := strings.TrimSpace(commandID)
	if !goalCommandIDPattern.MatchString(cmdID) {
		return tui.ActionOfferProposalResult{}, errors.New("命令编号不合法，无法提交受控动作提案")
	}

	// 若同一 command_id 已派发过，仅允许在原正式实例只读核对，绝不盲目重发或换实例。
	offerID := strings.TrimSpace(offer.OfferID)
	h.mu.Lock()
	prev, hasPrev := h.actionPropCmds[cmdID]
	var dupCmdID string
	var dupRec actionProposeCommandRecord
	if !hasPrev && offerID != "" {
		for existingCmd, rec := range h.actionPropCmds {
			if rec.offerID == offerID {
				dupCmdID = existingCmd
				dupRec = rec
				break
			}
		}
	}
	h.mu.Unlock()
	if hasPrev {
		if prev.offerID != offerID || prev.offerRev != strings.TrimSpace(offer.OfferRevision) ||
			prev.goalID != strings.TrimSpace(offer.GoalID) {
			return tui.ActionOfferProposalResult{}, errors.New("同一命令编号已用于其他动作提案，拒绝重用")
		}
		if prev.inFlight {
			return tui.ActionOfferProposalResult{}, errors.New("该受控动作提案正在提交中，未重复发送")
		}
		if prev.proposal != nil {
			return tui.ActionOfferProposalResult{
				Client:       prev.client,
				Caps:         prev.caps,
				Proposal:     *prev.proposal,
				GoalID:       prev.goalID,
				GoalRevision: prev.goalRev,
				WorkspaceID:  prev.wsID,
				Replayed:     true,
			}, nil
		}
		if prev.client == nil {
			return tui.ActionOfferProposalResult{}, errors.New("原命令绑定的正式服务实例不可用，请按 Ctrl+R 只读核对")
		}
		if _, err := verifyFormalActionServiceClient(ctx, prev.client, prev.instanceID, prev.wsID); err != nil {
			return tui.ActionOfferProposalResult{}, err
		}
		iOut, err := prev.client.InteractionGet(ctx, uiprotocol.InteractionGetArgs{
			ExpectedWorkspaceID:  prev.wsID,
			GoalID:               prev.goalID,
			ExpectedGoalRevision: prev.goalRev,
			IncludeAudit:         true,
			Limit:                50,
		})
		if err != nil {
			return tui.ActionOfferProposalResult{}, fmt.Errorf("只读核对上次动作提案状态失败：%w", err)
		}
		for i := range iOut.Proposals {
			p := iOut.Proposals[i]
			if p.GoalID == prev.goalID && p.DriverID == prev.driverID && p.Action == prev.action &&
				p.RunID == prev.runID && p.StepID == prev.stepID && p.ParamsDigest == prev.digest {
				pCopy := p
				h.mu.Lock()
				rec := h.actionPropCmds[cmdID]
				rec.inFlight = false
				rec.uncertain = false
				rec.proposal = &pCopy
				h.actionPropCmds[cmdID] = rec
				h.mu.Unlock()
				return tui.ActionOfferProposalResult{
					Client:       prev.client,
					Caps:         prev.caps,
					Proposal:     pCopy,
					GoalID:       prev.goalID,
					GoalRevision: prev.goalRev,
					WorkspaceID:  prev.wsID,
					Replayed:     true,
				}, nil
			}
		}
		return tui.ActionOfferProposalResult{}, errors.New("未在原正式服务发现上次命令对应的提案，为避免重复发送未自动重发，请核对后重新确认")
	}
	if dupCmdID != "" {
		switch {
		case dupRec.inFlight:
			return tui.ActionOfferProposalResult{}, errors.New("该受控动作提议正在提交中，不能重复创建提案")
		case dupRec.proposal != nil:
			return tui.ActionOfferProposalResult{}, errors.New("该受控动作提议已提交过待审提案，不能重复创建提案")
		case dupRec.uncertain:
			return tui.ActionOfferProposalResult{}, fmt.Errorf("该受控动作提议上次提交（命令 %s）回执未确认，不能换新命令重复提交，请先按 Ctrl+R 只读核对", dupCmdID)
		}
	}

	// 1. 经原对话客户端实时核验提议未过期、未漂移且仍处于 ready。
	live, err := h.verifyLiveActionOffer(ctx, offer, offer.GoalID)
	if err != nil {
		return tui.ActionOfferProposalResult{}, err
	}
	if live.Readiness != uiprotocol.ChatActionOfferReady || !live.ReadyToPropose {
		return tui.ActionOfferProposalResult{}, errors.New(firstNonEmptyActionText(strings.TrimSpace(live.BlockReason), "当前受控动作提议未就绪，已拒绝提交"))
	}
	previewInst := strings.TrimSpace(live.BackendInstanceID)

	// 2. 获取并核验正式服务实例（存在预览服务与正式服务时强制使用正式实例，绝不错用预览实例）。
	svc, err := h.ResolveActionService(ctx)
	if err != nil {
		return tui.ActionOfferProposalResult{}, err
	}
	wsID := strings.TrimSpace(live.WorkspaceID)
	if svc.Caps.Workspace != nil && strings.TrimSpace(svc.Caps.Workspace.WorkspaceID) != "" {
		if wsID != "" && wsID != strings.TrimSpace(svc.Caps.Workspace.WorkspaceID) {
			return tui.ActionOfferProposalResult{}, errors.New("正式服务工作空间与动作提议工作空间不一致，已拒绝跨工程提案")
		}
		wsID = strings.TrimSpace(svc.Caps.Workspace.WorkspaceID)
	}

	// 3. 在正式服务上只读复核目标修订、可用驱动与有效授权一致（防预览与正式实例修订或权限漂移）。
	iSnap, err := svc.Client.InteractionGet(ctx, uiprotocol.InteractionGetArgs{
		ExpectedWorkspaceID:  wsID,
		GoalID:               live.GoalID,
		ExpectedGoalRevision: live.GoalRevision,
		IncludeAudit:         false,
		Limit:                50,
	})
	if err != nil {
		return tui.ActionOfferProposalResult{}, fmt.Errorf("在正式服务复核目标修订与授权快照失败：%w", err)
	}
	if iSnap.GoalID != live.GoalID || iSnap.GoalRevision != live.GoalRevision {
		return tui.ActionOfferProposalResult{}, errors.New("正式服务上的目标修订与动作提议不一致，旧提议已失效，请先核实最新状态")
	}
	if !liveSnapshotHasAvailableDriver(iSnap, live.DriverID, live.DriverVersion) {
		return tui.ActionOfferProposalResult{}, errors.New("正式服务上原匹配的受控动作驱动当前不可用或版本不匹配，拒绝提交")
	}
	if !liveSnapshotHasActiveGrant(iSnap, live.MatchedGrantID, live.DriverID, live.DriverVersion) {
		return tui.ActionOfferProposalResult{}, errors.New("正式服务上原匹配的受控动作授权已失效或不存在，拒绝借用其他授权，请重新核对")
	}

	// 4. 由后台校验过的 ChatActionOffer 构造真实 ui.interaction.propose 入参并提交（仅落盘 pending，绝不自动批准）：
	//    - 同实例（空白工程直接服务或原对话已连接受管正式服务）：必须通过 BuildInteractionProposeArgs 携带完整强类型 ActionOffer 绑定引用；
	//    - 跨进程预览→受管正式实例切换（previewInst != svc.Caps.InstanceID）：先按 previewInst 完整通过 BuildInteractionProposeArgs 零放宽校验，
	//      再由受信宿主在已核验同工作区、同目标修订与有效授权的正式受管实例发起用户显式确认提案（不伪造 ActionOffer.BackendInstanceID，仍须正式实例单独校验与单次审批）。
	propArgs, ok := live.BuildInteractionProposeArgs(cmdID, svc.Caps.InstanceID)
	if !ok {
		if previewInst != "" && svc.Caps.InstanceID != previewInst {
			previewArgs, previewOK := live.BuildInteractionProposeArgs(cmdID, previewInst)
			if !previewOK || previewArgs.ActionOffer == nil {
				return tui.ActionOfferProposalResult{}, errors.New("受控动作提议缺少有效目标、窗口或驱动绑定参数，无法提交提案")
			}
			if wsID != "" && previewArgs.ActionOffer.WorkspaceID != wsID {
				return tui.ActionOfferProposalResult{}, errors.New("受控动作提议工作空间绑定与正式服务不一致，已拒绝")
			}
			propArgs = previewArgs
			propArgs.ExpectedBackendInstanceID = svc.Caps.InstanceID
			propArgs.ExpectedWorkspaceID = wsID
			propArgs.ActionOffer = nil
		} else {
			return tui.ActionOfferProposalResult{}, errors.New("受控动作提议缺少有效目标、窗口或驱动绑定参数，无法提交提案")
		}
	} else {
		propArgs.ExpectedWorkspaceID = wsID
	}

	// 5. 在发起网络写入前加锁登记在途命令，防止并发或重复提议二次提交。
	h.mu.Lock()
	if _, exists := h.actionPropCmds[cmdID]; exists {
		h.mu.Unlock()
		return tui.ActionOfferProposalResult{}, errors.New("同一命令编号正在处理或已使用，未重复提交")
	}
	for existingCmd, rec := range h.actionPropCmds {
		if rec.offerID == live.OfferID && existingCmd != cmdID {
			h.mu.Unlock()
			return tui.ActionOfferProposalResult{}, errors.New("该受控动作提议已被占用或提交，不能重复创建提案")
		}
	}
	h.actionPropCmds[cmdID] = actionProposeCommandRecord{
		offerID:    live.OfferID,
		offerRev:   live.OfferRevision,
		goalID:     live.GoalID,
		goalRev:    live.GoalRevision,
		runID:      live.RunID,
		stepID:     live.StepID,
		driverID:   live.DriverID,
		action:     live.Action,
		digest:     live.ParamsDigest,
		wsID:       wsID,
		instanceID: svc.Caps.InstanceID,
		client:     svc.Client,
		caps:       svc.Caps,
		inFlight:   true,
	}
	h.mu.Unlock()

	var (
		pCopy    uiprotocol.InteractionProposal
		replayed bool
	)
	if h.hasInteractionMCPBackend() {
		// 经真实宿主 L3 MCP 消费链路执行：发现 → 确定性工具与作用域选择 → ProposeGoalActionViaMCP（确认前零执行）。
		// 一旦进入 MCP 路径，任何缺失 teda-mcp、拒批、撤权、作用域不足或实例变更均显式返回原因，绝不静默降级直调。
		h.ensureActionGoalBoundForMCP(ctx, svc, live.GoalID, live.GoalRevision, propArgs.RunID, propArgs.StepID, cmdID, "")
		grantAuth := &GoalInteractionProposalAuth{
			Kind:    backendlaunch.InteractionAuthGrant,
			GrantID: strings.TrimSpace(live.MatchedGrantID),
		}
		mcpCtx := h.CurrentL3MCPContext()
		needDiscover := mcpCtx.Status != GoalL3MCPActive ||
			mcpCtx.Discovery == nil ||
			len(mcpCtx.DiscoveredTools) == 0 ||
			mcpCtx.GoalID != live.GoalID ||
			mcpCtx.GoalRevision != live.GoalRevision ||
			!mcpCtx.ProposalEligible ||
			mcpCtx.BoundGrantID != grantAuth.GrantID
		if needDiscover {
			var discErr error
			mcpCtx, discErr = h.DiscoverGoalToolsViaMCP(ctx, GoalL3DiscoverRequest{
				GoalID:               live.GoalID,
				ExpectedGoalRevision: live.GoalRevision,
				RunID:                propArgs.RunID,
				StepID:               propArgs.StepID,
				AllowedDrivers:       []string{live.DriverID},
				ProposalAuth:         grantAuth,
			})
			if discErr != nil {
				// 发现阶段发生在发送提案之前，未落盘任何提案，绝不误判为“回执丢失/可能已创建”。
				h.clearActionProposeCertainFailure(cmdID, svc.Client, discErr)
				return tui.ActionOfferProposalResult{}, errors.New(redactSafeText(discErr.Error()))
			}
		}
		sel := h.SelectGoalInteractionTool(GoalL3ToolSelectionRequest{
			DriverID: live.DriverID,
			Action:   interaction.ActionKind(live.Action),
		})
		if !sel.Selected || !sel.CanProposeNow {
			selErr := errors.New(firstNonEmptyActionText(sel.Reason, "当前目标受控动作未通过 MCP 工具与作用域核验，已拒绝提交"))
			h.clearActionProposeInFlight(cmdID, svc.Client, selErr)
			return tui.ActionOfferProposalResult{}, selErr
		}
		mcpOut, mcpErr := h.ProposeGoalActionViaMCP(ctx, GoalL3ProposeRequest{
			GoalID:               live.GoalID,
			ExpectedGoalRevision: live.GoalRevision,
			RunID:                propArgs.RunID,
			StepID:               propArgs.StepID,
			ProposalAuth:         grantAuth,
			Input:                buildMCPProposeInput(propArgs),
		})
		if mcpErr != nil {
			h.clearActionProposeInFlight(cmdID, svc.Client, mcpErr)
			return tui.ActionOfferProposalResult{}, mcpErr
		}
		// 仅只读核取同一后台刚落盘的 pending 提案详情供 TUI 人工审批，绝不重复提交。
		afterSnap, getErr := svc.Client.InteractionGet(ctx, uiprotocol.InteractionGetArgs{
			ExpectedWorkspaceID:  wsID,
			GoalID:               live.GoalID,
			ExpectedGoalRevision: live.GoalRevision,
			IncludeAudit:         false,
			Limit:                50,
		})
		if getErr != nil {
			h.markActionProposeUncertain(cmdID)
			return tui.ActionOfferProposalResult{}, fmt.Errorf("MCP 提案已提交（%s），但只读核取提案详情失败，未重复发送：%w", mcpOut.ProposalID, getErr)
		}
		found := false
		for i := range afterSnap.Proposals {
			if afterSnap.Proposals[i].ProposalID == mcpOut.ProposalID {
				pCopy = afterSnap.Proposals[i]
				found = true
				break
			}
		}
		if !found {
			h.markActionProposeUncertain(cmdID)
			return tui.ActionOfferProposalResult{}, fmt.Errorf("MCP 提案 %s 未在同实例快照中检出，未重复发送，请按 Ctrl+R 只读核对", mcpOut.ProposalID)
		}
	} else {
		out, err := svc.Client.InteractionPropose(ctx, propArgs)
		if err != nil {
			h.clearActionProposeInFlight(cmdID, svc.Client, err)
			return tui.ActionOfferProposalResult{}, err
		}
		if strings.TrimSpace(out.InstanceID) != "" && strings.TrimSpace(out.InstanceID) != svc.Caps.InstanceID {
			h.markActionProposeUncertain(cmdID)
			return tui.ActionOfferProposalResult{}, errors.New("提案回执来自非预期后台实例，已拒绝")
		}
		pCopy = out.Proposal
		replayed = out.Replayed
	}
	h.mu.Lock()
	rec := h.actionPropCmds[cmdID]
	rec.inFlight = false
	rec.uncertain = false
	rec.proposal = &pCopy
	h.actionPropCmds[cmdID] = rec
	h.mu.Unlock()

	return tui.ActionOfferProposalResult{
		Client:       svc.Client,
		Caps:         svc.Caps,
		Proposal:     pCopy,
		GoalID:       live.GoalID,
		GoalRevision: live.GoalRevision,
		WorkspaceID:  wsID,
		Replayed:     replayed,
	}, nil
}

func liveSnapshotHasAvailableDriver(snap uiprotocol.InteractionGetOut, driverID, driverVersion string) bool {
	did := strings.TrimSpace(driverID)
	dver := strings.TrimSpace(driverVersion)
	if did == "" {
		return false
	}
	drivers := snap.Drivers
	if len(drivers) == 0 {
		drivers = snap.Capabilities.Drivers
	}
	for _, d := range drivers {
		if d.ID == did && (dver == "" || d.Version == dver) && d.Enabled && d.Available {
			return true
		}
	}
	return false
}

func isActionHostUncertainErr(err error) bool {
	if err == nil {
		return false
	}
	var uerr *uiclient.Error
	if errors.As(err, &uerr) {
		switch uerr.Code {
		case uiclient.CodeTransport, uiclient.CodeTimeout, uiclient.CodeCanceled, uiclient.CodeProtocol, uiclient.CodeHTTP:
			return true
		default:
			return false
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func liveSnapshotHasActiveGrant(snap uiprotocol.InteractionGetOut, grantID, driverID, driverVersion string) bool {
	gid := strings.TrimSpace(grantID)
	if gid == "" {
		return false
	}
	for _, g := range snap.Grants {
		if g.GrantID == gid && g.Status == "active" &&
			(driverID == "" || g.DriverID == driverID) &&
			(driverVersion == "" || g.DriverVersion == driverVersion) {
			return true
		}
	}
	return false
}

func firstNonEmptyActionText(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// CurrentActionMCPBrief 实现 tui.ActionOfferMCPHost：向 TUI 暴露当前宿主 L3 MCP 发现、作用域与脱敏回执摘要。
func (h *goalEntryHost) CurrentActionMCPBrief() tui.ActionOfferMCPBrief {
	if h == nil || h.interactionMCP == nil {
		return tui.ActionOfferMCPBrief{}
	}
	c := h.CurrentL3MCPContext()
	if c.Status == "" || c.Status == GoalL3MCPIdle {
		return tui.ActionOfferMCPBrief{Status: string(c.Status)}
	}
	return tui.ActionOfferMCPBrief{
		Status:       string(c.Status),
		Brief:        c.RenderContextBrief(),
		CanPropose:   c.ProposalEligible,
		ToolCount:    len(c.DiscoveredTools),
		GapCount:     len(c.Gaps),
		ReceiptCount: len(c.ConsumedReceipts),
	}
}

// RefreshActionMCPContext 实现 tui.ActionOfferMCPHost：支持当前目标按需刷新 MCP 工具清单、授权范围及真实缺口。
func (h *goalEntryHost) RefreshActionMCPContext(ctx context.Context, goalID string, goalRevision uint64) (tui.ActionOfferMCPBrief, error) {
	if h == nil || h.interactionMCP == nil {
		return tui.ActionOfferMCPBrief{}, errors.New("宿主受控动作 MCP 管理器未初始化")
	}
	if !h.hasInteractionMCPBackend() {
		return h.CurrentActionMCPBrief(), nil
	}
	gid := strings.TrimSpace(goalID)
	if gid != "" {
		if svc, err := h.ResolveActionService(ctx); err == nil && svc.Client != nil {
			h.ensureActionGoalBoundForMCP(ctx, svc, gid, goalRevision, "", "", "", "")
		}
	}
	c, err := h.DiscoverGoalToolsViaMCP(ctx, GoalL3DiscoverRequest{
		GoalID:               gid,
		ExpectedGoalRevision: goalRevision,
	})
	if err != nil {
		return h.CurrentActionMCPBrief(), err
	}
	return tui.ActionOfferMCPBrief{
		Status:       string(c.Status),
		Brief:        c.RenderContextBrief(),
		CanPropose:   c.ProposalEligible,
		ToolCount:    len(c.DiscoveredTools),
		GapCount:     len(c.Gaps),
		ReceiptCount: len(c.ConsumedReceipts),
	}, nil
}

func (h *goalEntryHost) ensureActionGoalBoundForMCP(
	ctx context.Context,
	svc tui.ActionOfferServiceBinding,
	goalID string,
	goalRev uint64,
	runID string,
	stepID string,
	commandID string,
	title string,
) {
	if h == nil || h.interactionMCP == nil || svc.Client == nil || strings.TrimSpace(goalID) == "" || goalRev == 0 {
		return
	}
	nativeConnPath := ""
	h.mu.Lock()
	if h.actionManaged != nil && h.actionManaged.Client == svc.Client {
		nativeConnPath = strings.TrimSpace(h.actionManaged.Paths.ConnectionPath)
	}
	h.mu.Unlock()
	if nativeConnPath == "" {
		h.mu.Lock()
		hosts := make([]*goalHost, 0, len(h.hosts))
		for _, gh := range h.hosts {
			if gh != nil {
				hosts = append(hosts, gh)
			}
		}
		h.mu.Unlock()
		for _, gh := range hosts {
			if p := findManagedConnectionPathForClient(gh, svc.Client); p != "" {
				nativeConnPath = p
				break
			}
		}
	}

	h.interactionMCP.mu.Lock()
	cur := h.interactionMCP.activeStarted
	sameBinding := cur != nil &&
		cur.client == svc.Client &&
		cur.goalID == strings.TrimSpace(goalID) &&
		cur.goalRevision == goalRev &&
		(strings.TrimSpace(runID) == "" || cur.runID == strings.TrimSpace(runID))
	h.interactionMCP.mu.Unlock()
	if sameBinding {
		return
	}
	h.interactionMCP.RecordStartedGoalWithContext(ctx, goalStarted{
		Client: svc.Client,
		Caps:   svc.Caps,
		Result: uiprotocol.GoalsStartOut{
			GoalID:       strings.TrimSpace(goalID),
			GoalRevision: goalRev,
		},
	}, commandID, nativeConnPath, GoalL3StageHint{
		Title:  strings.TrimSpace(title),
		RunID:  strings.TrimSpace(runID),
		StepID: strings.TrimSpace(stepID),
	})
}

func (h *goalEntryHost) hasInteractionMCPBackend() bool {
	if h == nil || h.interactionMCP == nil {
		return false
	}
	h.interactionMCP.mu.Lock()
	opts := h.interactionMCP.opts
	hasActive := h.interactionMCP.activeStarted != nil
	h.interactionMCP.mu.Unlock()
	if opts.RequireMCP ||
		opts.NativeClient != nil ||
		strings.TrimSpace(opts.NativeConnectionPath) != "" ||
		strings.TrimSpace(opts.NativeBackendURL) != "" {
		return true
	}
	if hasActive {
		return true
	}
	h.mu.Lock()
	managedConn := ""
	if h.actionManaged != nil {
		managedConn = strings.TrimSpace(h.actionManaged.Paths.ConnectionPath)
	}
	h.mu.Unlock()
	if managedConn != "" {
		if _, err := os.Stat(managedConn); err == nil {
			return true
		}
	}
	return false
}

func (h *goalEntryHost) clearActionProposeCertainFailure(cmdID string, cli *uiclient.Client, err error) {
	h.mu.Lock()
	delete(h.actionPropCmds, cmdID)
	var staleHandle *backendlaunch.ManagedHandle
	if isBackendChangedErr(err) && h.actionManaged != nil && h.actionManaged.Client == cli {
		staleHandle = h.actionManaged
		h.actionManaged = nil
	}
	h.mu.Unlock()
	if staleHandle != nil {
		_ = staleHandle.Release()
	}
}

func (h *goalEntryHost) clearActionProposeInFlight(cmdID string, cli *uiclient.Client, err error) {
	h.mu.Lock()
	if isActionHostUncertainErr(err) {
		rec := h.actionPropCmds[cmdID]
		rec.inFlight = false
		rec.uncertain = true
		h.actionPropCmds[cmdID] = rec
	} else {
		delete(h.actionPropCmds, cmdID)
	}
	var staleHandle *backendlaunch.ManagedHandle
	if isBackendChangedErr(err) && h.actionManaged != nil && h.actionManaged.Client == cli {
		staleHandle = h.actionManaged
		h.actionManaged = nil
	}
	h.mu.Unlock()
	if staleHandle != nil {
		_ = staleHandle.Release()
	}
}

func (h *goalEntryHost) markActionProposeUncertain(cmdID string) {
	h.mu.Lock()
	rec := h.actionPropCmds[cmdID]
	rec.inFlight = false
	rec.uncertain = true
	h.actionPropCmds[cmdID] = rec
	h.mu.Unlock()
}

func buildMCPProposeInput(args uiprotocol.InteractionProposeArgs) interactionmcp.ProposeInput {
	in := interactionmcp.ProposeInput{
		DriverID:      strings.TrimSpace(args.DriverID),
		DriverVersion: strings.TrimSpace(args.DriverVersion),
		Action:        interaction.ActionKind(strings.TrimSpace(args.Action)),
		Target: interactionmcp.TargetInput{
			Kind:        interaction.TargetKind(strings.TrimSpace(args.Target.Kind)),
			ContextID:   strings.TrimSpace(args.Target.ContextID),
			SiteOrigin:  strings.TrimSpace(args.Target.SiteOrigin),
			URL:         strings.TrimSpace(args.Target.URL),
			AppID:       strings.TrimSpace(args.Target.AppID),
			ProcessID:   args.Target.ProcessID,
			WindowID:    strings.TrimSpace(args.Target.WindowID),
			WindowTitle: strings.TrimSpace(args.Target.WindowTitle),
		},
		Expected: interactionmcp.ExpectedInput{
			Summary: strings.TrimSpace(args.Expected.Summary),
		},
		TTLSeconds: args.TTLSeconds,
	}
	if strings.TrimSpace(args.Target.ObservationRef.ObservationID) != "" ||
		strings.TrimSpace(args.Target.ObservationRef.Revision) != "" ||
		strings.TrimSpace(args.Target.ObservationRef.Digest) != "" {
		in.Target.ObservationRef = &interactionmcp.ObservationRefInput{
			ObservationID: strings.TrimSpace(args.Target.ObservationRef.ObservationID),
			Revision:      strings.TrimSpace(args.Target.ObservationRef.Revision),
			Digest:        strings.TrimSpace(args.Target.ObservationRef.Digest),
		}
	}
	if strings.TrimSpace(args.Control.ControlID) != "" ||
		strings.TrimSpace(args.Control.Role) != "" ||
		strings.TrimSpace(args.Control.Locator) != "" ||
		strings.TrimSpace(args.Control.Label) != "" {
		in.Control = &interactionmcp.ControlInput{
			ControlID: strings.TrimSpace(args.Control.ControlID),
			Role:      strings.TrimSpace(args.Control.Role),
			Locator:   strings.TrimSpace(args.Control.Locator),
			Label:     strings.TrimSpace(args.Control.Label),
		}
	}
	if strings.TrimSpace(args.Params.Text) != "" ||
		args.Params.ClearFirst ||
		strings.TrimSpace(args.Params.URL) != "" ||
		strings.TrimSpace(args.Params.Attribute) != "" ||
		args.Params.Region != nil ||
		args.Params.MaxBytes > 0 ||
		args.Params.TimeoutMS > 0 {
		p := &interactionmcp.ParamsInput{
			Text:       args.Params.Text,
			ClearFirst: args.Params.ClearFirst,
			URL:        strings.TrimSpace(args.Params.URL),
			Attribute:  strings.TrimSpace(args.Params.Attribute),
			MaxBytes:   args.Params.MaxBytes,
			TimeoutMS:  args.Params.TimeoutMS,
		}
		if args.Params.Region != nil {
			p.Region = &interactionmcp.RegionInput{
				X:      args.Params.Region.X,
				Y:      args.Params.Region.Y,
				Width:  args.Params.Region.Width,
				Height: args.Params.Region.Height,
			}
		}
		in.Params = p
	}
	if len(args.Expected.Assertions) > 0 {
		in.Expected.Assertions = make([]interactionmcp.AssertionInput, 0, len(args.Expected.Assertions))
		for _, a := range args.Expected.Assertions {
			in.Expected.Assertions = append(in.Expected.Assertions, interactionmcp.AssertionInput{
				ID:            strings.TrimSpace(a.ID),
				Kind:          strings.TrimSpace(a.Kind),
				ControlID:     strings.TrimSpace(a.ControlID),
				ExpectedValue: strings.TrimSpace(a.ExpectedValue),
			})
		}
	}
	return in
}
