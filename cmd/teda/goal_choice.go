package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"teda/internal/backendlaunch"
	"teda/internal/l2config"
	"teda/internal/tui"
	"teda/internal/uiprotocol"
)

type goalExecutionCandidate struct {
	Provider        string
	ProviderLabel   string
	Model           string
	ModelLabel      string
	Destination     string
	CredentialStamp string
	MatchesDefault  bool
}

type goalExecutionChoice struct {
	Agent        string
	DefaultModel string
	DefaultName  string
	ConfigDigest string
	Impact       string
	Candidates   []goalExecutionCandidate
}

type goalExecutionChoiceSelection struct {
	ConversationRef string
	AgentRef        string
	OfferID         string
	CommandID       string
	PlanDigest      string
	ConfigDigest    string
	Provider        string
	Model           string
	CredentialStamp string
}

const mcodeExecutionChoiceImpact = "选定后会保存为 TEDA 后续未登记工程的 mcode 执行偏好，不会修改 mcode 配置，也不影响已登记工程或已有任务；选后自动重核原方案，仍需单独确认执行。"

func cloneGoalExecutionChoice(src *goalExecutionChoice) *goalExecutionChoice {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Candidates = append([]goalExecutionCandidate(nil), src.Candidates...)
	return &cp
}

func fromGoalExecutionChoice(src *goalExecutionChoice) *tui.GoalExecutionChoice {
	if src == nil {
		return nil
	}
	cands := make([]tui.GoalExecutionCandidate, len(src.Candidates))
	for i, c := range src.Candidates {
		cands[i] = tui.GoalExecutionCandidate{
			Provider:        c.Provider,
			ProviderLabel:   c.ProviderLabel,
			Model:           c.Model,
			ModelLabel:      c.ModelLabel,
			Destination:     c.Destination,
			CredentialStamp: c.CredentialStamp,
			MatchesDefault:  c.MatchesDefault,
		}
	}
	return &tui.GoalExecutionChoice{
		Agent:        src.Agent,
		DefaultModel: src.DefaultModel,
		DefaultName:  src.DefaultName,
		ConfigDigest: src.ConfigDigest,
		Impact:       src.Impact,
		Candidates:   cands,
	}
}

func toGoalExecutionChoice(src *tui.GoalExecutionChoice) *goalExecutionChoice {
	if src == nil {
		return nil
	}
	cands := make([]goalExecutionCandidate, len(src.Candidates))
	for i, c := range src.Candidates {
		cands[i] = goalExecutionCandidate{
			Provider:        c.Provider,
			ProviderLabel:   c.ProviderLabel,
			Model:           c.Model,
			ModelLabel:      c.ModelLabel,
			Destination:     c.Destination,
			CredentialStamp: c.CredentialStamp,
			MatchesDefault:  c.MatchesDefault,
		}
	}
	return &goalExecutionChoice{
		Agent:        src.Agent,
		DefaultModel: src.DefaultModel,
		DefaultName:  src.DefaultName,
		ConfigDigest: src.ConfigDigest,
		Impact:       src.Impact,
		Candidates:   cands,
	}
}

func toGoalExecutionChoiceSelection(src tui.GoalExecutionChoiceSelection) goalExecutionChoiceSelection {
	return goalExecutionChoiceSelection{
		ConversationRef: strings.TrimSpace(src.ConversationRef),
		AgentRef:        strings.TrimSpace(src.AgentRef),
		OfferID:         strings.TrimSpace(src.OfferID),
		CommandID:       strings.TrimSpace(src.CommandID),
		PlanDigest:      strings.TrimSpace(src.PlanDigest),
		ConfigDigest:    strings.TrimSpace(src.ConfigDigest),
		Provider:        strings.TrimSpace(src.Provider),
		Model:           strings.TrimSpace(src.Model),
		CredentialStamp: strings.TrimSpace(src.CredentialStamp),
	}
}

// probeInitialMcodeExecutionChoice 仅在未登记工程、首次 mcode 执行、无既有 TEDA 执行偏好且
// 当前官方默认模型不能直接隔离委派时，只读收集受校验的 custom_provider 候选。
func probeInitialMcodeExecutionChoice(
	selectedAgent string,
	baseAgentUnavailable bool,
	planned *backendlaunch.PreparePlan,
) (*goalExecutionChoice, string) {
	if selectedAgent != backendlaunch.PrepareProfileMcode || baseAgentUnavailable || planned == nil {
		return nil, ""
	}
	if planned.Registered || planned.ProfileStatus == backendlaunch.PrepareProfileReady {
		return nil, ""
	}
	switch strings.TrimSpace(planned.ProfileErrorKind) {
	case "default_model_unsupported", "model_not_configured":
	default:
		return nil, ""
	}

	catalog, err := l2config.ListMcodeExecutionCandidates()
	if err != nil || len(catalog.Candidates) == 0 {
		return nil, ""
	}

	cands := make([]goalExecutionCandidate, len(catalog.Candidates))
	for i, c := range catalog.Candidates {
		cands[i] = goalExecutionCandidate{
			Provider:        c.Provider,
			ProviderLabel:   c.ProviderLabel,
			Model:           c.Model,
			ModelLabel:      c.ModelLabel,
			Destination:     c.Destination,
			CredentialStamp: c.CredentialStamp,
			MatchesDefault:  c.MatchesDefault,
		}
	}
	choice := &goalExecutionChoice{
		Agent:        l2config.AgentMcode,
		DefaultModel: catalog.DefaultModel,
		DefaultName:  catalog.DefaultName,
		ConfigDigest: catalog.ConfigDigest,
		Impact:       mcodeExecutionChoiceImpact,
		Candidates:   cands,
	}

	var gap string
	if catalog.DefaultModel != "" {
		gap = fmt.Sprintf("mcode 当前默认模型（%s）不能直接隔离委派，且尚未设置 TEDA 执行模型偏好；请查看下方候选并直接回复“执行模型选 <provider>/<model>”完成首次选择。",
			safeText(catalog.DefaultModel))
	} else {
		gap = "mcode 尚未配置可直接隔离委派的执行模型，且尚未设置 TEDA 执行模型偏好；请查看下方候选并直接回复“执行模型选 <provider>/<model>”完成首次选择。"
	}
	return choice, gap
}

func (h *goalHost) chooseExecutionModel(
	ctx context.Context,
	liveOffer uiprotocol.ChatGoalOffer,
	sel goalExecutionChoiceSelection,
) error {
	if h == nil || h.client == nil {
		return errors.New("目标执行宿主未初始化或缺少后台客户端")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.root == "" {
		return errors.New("缺少可信启动目录 root，无法核实当前工程")
	}
	if sel.PlanDigest == "" || sel.ConfigDigest == "" || sel.Provider == "" || sel.Model == "" || sel.CredentialStamp == "" {
		return errors.New("执行模型选择请求缺少必要绑定字段，未写入配置")
	}

	normLive, assertions, err := normalizeAndValidateOffer(liveOffer)
	if err != nil {
		return fmt.Errorf("当前目标提议未通过校验，未写入配置：%w", err)
	}

	h.mu.Lock()
	rec, ok := h.plans[sel.PlanDigest]
	h.mu.Unlock()
	if !ok {
		return errors.New("未找到匹配的已预览方案，方案可能已过期或来自其他宿主，未写入配置")
	}
	if rec.ready || rec.profile != backendlaunch.PrepareProfileMcode || rec.prepPlan == nil || rec.prepPlan.Registered || rec.executionChoice == nil {
		return errors.New("当前方案不处于未登记工程的首次 mcode 执行模型选择状态，未写入配置")
	}
	if rec.offer.OfferID != normLive.OfferID || rec.offer.CommandID != normLive.CommandID || !equalChatGoalOffer(normLive, rec.offer) {
		return errors.New("目标提议已变更，与展示候选时的原方案不一致，未写入配置")
	}
	if rec.executionChoice.ConfigDigest != sel.ConfigDigest {
		return errors.New("执行模型候选快照摘要不匹配，候选已过期，未写入配置")
	}

	var matched *goalExecutionCandidate
	for i := range rec.executionChoice.Candidates {
		c := &rec.executionChoice.Candidates[i]
		if c.Provider == sel.Provider && c.Model == sel.Model {
			matched = c
			break
		}
	}
	if matched == nil || matched.CredentialStamp != sel.CredentialStamp {
		return errors.New("所选渠道或模型不在已核验的候选快照内，或凭据指纹已漂移，未写入配置")
	}

	paths, err := backendlaunch.LocateManaged(h.root)
	if err != nil {
		return fmt.Errorf("无法复核当前工程目录，未写入配置：%w", err)
	}
	if paths.WorkspaceID != rec.workspaceID {
		return errors.New("当前工程工作空间身份已变化，未写入配置")
	}

	freshPrep, prepErr := backendlaunch.PlanPrepareManaged(backendlaunch.PrepareManagedOptions{
		Root:       paths.Root,
		Label:      rec.prepPlan.Label,
		Profile:    rec.profile,
		Assertions: assertions,
	})
	if prepErr != nil {
		return fmt.Errorf("实时复核工程登记状态失败，未写入配置：%w", prepErr)
	}
	if freshPrep.Registered {
		return errors.New("当前工程已变为已登记状态，不再允许首次执行模型选择，未写入配置")
	}
	if freshPrep.ProfileStatus == backendlaunch.PrepareProfileReady {
		return errors.New("宿主 mcode 执行模型已就绪（可能已存在偏好或配置已更新），未写入配置；请按 Ctrl+R 重新核实方案")
	}

	_, err = l2config.SaveInitialMcodeExecutionPreference(l2config.McodeExecutionChoiceRequest{
		Provider:                sel.Provider,
		Model:                   sel.Model,
		ExpectedCredentialStamp: sel.CredentialStamp,
		ExpectedConfigDigest:    sel.ConfigDigest,
	})
	if err != nil {
		return formatSaveExecutionChoiceError(err)
	}
	return nil
}

func (h *goalEntryHost) chooseExecutionModel(
	ctx context.Context,
	offer uiprotocol.ChatGoalOffer,
	selection tui.GoalExecutionChoiceSelection,
) (tui.GoalPlan, error) {
	if h == nil || h.client == nil {
		return tui.GoalPlan{}, errors.New("目标入口宿主未初始化或缺少后台客户端")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return tui.GoalPlan{}, err
	}
	if h.root == "" {
		return tui.GoalPlan{}, errors.New("缺少可信启动目录 root，无法核实当前工程")
	}

	sel := toGoalExecutionChoiceSelection(selection)
	if sel.PlanDigest == "" || sel.ConversationRef == "" || sel.AgentRef == "" ||
		sel.OfferID == "" || sel.CommandID == "" || sel.ConfigDigest == "" ||
		sel.Provider == "" || sel.Model == "" || sel.CredentialStamp == "" {
		return tui.GoalPlan{}, errors.New("执行模型选择请求缺少必要身份绑定，未写入配置")
	}

	h.mu.Lock()
	planRec, hasPlan := h.plans[sel.PlanDigest]
	h.mu.Unlock()
	if !hasPlan || planRec.host == nil {
		return tui.GoalPlan{}, errors.New("未找到与摘要匹配的已预览方案，可能已过期或来自其他宿主，未写入配置")
	}
	if planRec.execProfile != l2config.AgentMcode {
		return tui.GoalPlan{}, errors.New("仅未登记工程首次 mcode 执行支持此模型选择，未写入配置")
	}
	if sel.AgentRef != planRec.agentRef ||
		sel.ConversationRef != planRec.convRef ||
		sel.OfferID != planRec.offerID ||
		sel.CommandID != planRec.commandID {
		return tui.GoalPlan{}, errors.New("选择请求绑定的会话、Agent 或提议标识与预览记录不一致，已拒绝写入配置")
	}
	if strings.TrimSpace(offer.AgentRef) != planRec.agentRef ||
		strings.TrimSpace(offer.ConversationRef) != planRec.convRef ||
		strings.TrimSpace(offer.OfferID) != planRec.offerID ||
		strings.TrimSpace(offer.CommandID) != planRec.commandID {
		return tui.GoalPlan{}, errors.New("当前提议标识与已预览记录不一致，已拒绝写入配置")
	}

	liveOffer, err := h.verifyLiveChatOffer(ctx, offer)
	if err != nil {
		return tui.GoalPlan{}, err
	}

	if err := planRec.host.ChooseExecutionModel(ctx, liveOffer, sel); err != nil {
		return tui.GoalPlan{}, err
	}

	refreshed, err := h.Plan(ctx, liveOffer)
	if err != nil {
		return tui.GoalPlan{}, fmt.Errorf("已保存 TEDA 执行模型偏好（%s/%s），但自动重核原方案失败，请按 Ctrl+R 重新核实后再确认执行：%w",
			safeText(sel.Provider), safeText(sel.Model), err)
	}
	return refreshed, nil
}

func formatSaveExecutionChoiceError(err error) error {
	var se *l2config.SourceError
	if !errors.As(err, &se) {
		return errors.New("保存 TEDA 执行模型偏好失败，未覆盖任何既有配置")
	}
	switch se.Kind {
	case "execution_preference_already_set":
		return errors.New("本机已存在 TEDA 执行模型偏好（可能刚由其他会话写入），已保留既有偏好未覆盖；请按 Ctrl+R 重新核实方案")
	case "execution_choice_stale":
		return errors.New("宿主 mcode 自定义渠道、白名单或模型配置已变化，原候选项已过期（未写入配置）；请按 Ctrl+R 刷新最新候选")
	case "default_model_already_custom":
		return errors.New("宿主 mcode 默认模型已变更为自定义渠道（未写入配置）；请按 Ctrl+R 重新核实方案")
	case "execution_preference_path_unsafe", "execution_preference_unreadable", "execution_preference_malformed":
		return fmt.Errorf("本机 TEDA 执行偏好路径不安全或已有损坏文件（%s），已拒绝写入，未覆盖任何文件", se.Kind)
	case "execution_choice_invalid":
		return errors.New("执行模型选择参数不合法，未写入配置")
	default:
		return fmt.Errorf("保存 TEDA 执行模型偏好失败（%s），未覆盖任何文件", se.Kind)
	}
}
