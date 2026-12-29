package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/interaction/browser"
	"teda/internal/interaction/desktop"
	"teda/internal/presales"
	"teda/internal/suiterun"
	"teda/internal/uiprotocol"
)

type resolvedDeliveryProposal struct {
	Target   interaction.TargetRef
	Params   interaction.ActionParams
	Expected interaction.ExpectedOutcome
	Delivery *interaction.DeliveryBinding
}

func deliverySHA256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func normalizeDeliveryVerifyRequest(req *uiprotocol.InteractionDeliveryVerifyRequest) (*uiprotocol.InteractionDeliveryVerifyRequest, error) {
	if req == nil {
		return nil, nil
	}
	mode := strings.TrimSpace(req.Mode)
	if !uiprotocol.IsInteractionDeliveryMode(mode) {
		return nil, fmt.Errorf("%w: 不支持的交付核验模式 %q", interaction.ErrDeliveryInvalid, req.Mode)
	}
	if req.DeliveryVersion < 0 {
		return nil, fmt.Errorf("%w: delivery_version 不能为负数", interaction.ErrInvalidInput)
	}
	out := &uiprotocol.InteractionDeliveryVerifyRequest{
		Mode:            mode,
		DeliveryID:      strings.TrimSpace(req.DeliveryID),
		DeliveryVersion: req.DeliveryVersion,
		PreviewPath:     strings.TrimSpace(req.PreviewPath),
	}
	if mode == uiprotocol.InteractionDeliveryModePresalesPractice && out.PreviewPath != "" {
		return nil, fmt.Errorf("%w: presales_practice 不允许指定 preview_path", interaction.ErrInvalidInput)
	}
	return out, nil
}

func isDisallowedCodingPreviewControl(c interaction.ControlRef) bool {
	role := strings.ToLower(strings.TrimSpace(c.Role))
	if role == "link" || role == "submit" || role == "menuitem" {
		return true
	}
	loc := strings.ToLower(strings.TrimSpace(c.Locator))
	if strings.Contains(loc, "href") || strings.HasPrefix(loc, "a[") || loc == "a" || strings.Contains(loc, " a ") || strings.Contains(loc, ">a") || strings.Contains(loc, "type=\"submit\"") || strings.Contains(loc, "type='submit'") || strings.Contains(loc, "type=submit") {
		return true
	}
	combined := strings.ToLower(strings.TrimSpace(c.ControlID + " " + c.Label + " " + c.Locator))
	for _, kw := range []string{"send", "submit", "发送", "发出", "提交", "群发", "外链", "http://", "https://"} {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

func isCodingDeliveryRecord(d goalbook.Delivery) bool {
	return d.Kind != "presales_draft"
}

func isPresalesDeliveryRecord(d goalbook.Delivery) bool {
	return d.Kind == "presales_draft"
}

func extractDeliveryPatchDigest(d goalbook.Delivery) string {
	for _, art := range d.Artifacts {
		if art.Kind == "patch" && strings.TrimSpace(art.Digest) != "" {
			return strings.TrimSpace(art.Digest)
		}
	}
	return ""
}

// latestDeliveryForMode 按交付模式定位目标的最新交付记录（按版本号最高、同版本取最晚记录），
// 绝不跳过已撤回（withdrawn）记录，避免仅最新交付被撤回时静默回退到更早版本。
func latestDeliveryForMode(g goalbook.Goal, mode string) (latest *goalbook.Delivery, found bool) {
	bestIdx := -1
	for i := len(g.Deliveries) - 1; i >= 0; i-- {
		d := g.Deliveries[i]
		var match bool
		switch mode {
		case uiprotocol.InteractionDeliveryModeCodingPreview:
			match = isCodingDeliveryRecord(d)
		case uiprotocol.InteractionDeliveryModePresalesPractice:
			match = isPresalesDeliveryRecord(d)
		}
		if !match {
			continue
		}
		if bestIdx < 0 || d.Version > g.Deliveries[bestIdx].Version {
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return nil, false
	}
	cp := g.Deliveries[bestIdx]
	return &cp, true
}

func formatDeliveryWithdrawnReason(d goalbook.Delivery) string {
	return interaction.SanitizeSummary(goalbook.DeliveryWithdrawnReason(d))
}

func findDeliveryByID(g goalbook.Goal, deliveryID string) (goalbook.Delivery, bool) {
	for i := len(g.Deliveries) - 1; i >= 0; i-- {
		if g.Deliveries[i].ID == deliveryID {
			return g.Deliveries[i], true
		}
	}
	return goalbook.Delivery{}, false
}

func validateRequestedDeliveryMatchesLatest(g goalbook.Goal, latest goalbook.Delivery, wantID string, wantVer int) error {
	if latest.Status == goalbook.DeliveryWithdrawn {
		if reason := formatDeliveryWithdrawnReason(latest); reason != "" {
			return fmt.Errorf("%w: 目标最新交付 %s v%d 已撤回（不自动回退更早版本），禁止核验：%s", interaction.ErrDeliveryWithdrawn, latest.ID, latest.Version, reason)
		}
		return fmt.Errorf("%w: 目标最新交付 %s v%d 已撤回（不自动回退更早版本），禁止核验", interaction.ErrDeliveryWithdrawn, latest.ID, latest.Version)
	}
	if latest.Status != goalbook.DeliveryReady {
		if reason := formatDeliveryWithdrawnReason(latest); reason != "" {
			return fmt.Errorf("%w: 目标最新交付 %s v%d 当前状态为 %s，不可核验：%s", interaction.ErrDeliveryInvalid, latest.ID, latest.Version, latest.Status, reason)
		}
		return fmt.Errorf("%w: 目标最新交付 %s v%d 当前状态为 %s，不可核验", interaction.ErrDeliveryInvalid, latest.ID, latest.Version, latest.Status)
	}
	if wantID != "" && wantID != latest.ID {
		if prev, ok := findDeliveryByID(g, wantID); ok {
			if prev.Status == goalbook.DeliveryWithdrawn {
				if reason := formatDeliveryWithdrawnReason(prev); reason != "" {
					return fmt.Errorf("%w: 交付 %s v%d 已撤回，禁止核验：%s", interaction.ErrDeliveryWithdrawn, prev.ID, prev.Version, reason)
				}
				return fmt.Errorf("%w: 交付 %s v%d 已撤回，禁止核验", interaction.ErrDeliveryWithdrawn, prev.ID, prev.Version)
			}
			return fmt.Errorf("%w: 交付 %s v%d 已过时，请核验最新有效交付 %s v%d", interaction.ErrDeliveryStale, prev.ID, prev.Version, latest.ID, latest.Version)
		}
		return fmt.Errorf("%w: 目标 %s 中不存在交付 %q", interaction.ErrDeliveryInvalid, g.ID, wantID)
	}
	if wantVer > 0 && wantVer != latest.Version {
		return fmt.Errorf("%w: 请求交付版本 v%d 已过时，当前最新有效版本为 v%d", interaction.ErrDeliveryStale, wantVer, latest.Version)
	}
	return nil
}

// resolveDeliveryVerifyGrant 由服务端从真实目标最新有效交付与受信独立副本预览生成精确授权作用域，
// 拒绝客户端夹带任意用户地址或宽泛 allowed_targets。
func (s *Service) resolveDeliveryVerifyGrant(
	ctx context.Context,
	goal goalbook.Goal,
	expectedGoalRevision uint64,
	driverID string,
	scopes []interaction.Scope,
	rawTargets []uiprotocol.InteractionTargetScopeRule,
	req *uiprotocol.InteractionDeliveryVerifyRequest,
) ([]interaction.TargetScopeRule, error) {
	normReq, err := normalizeDeliveryVerifyRequest(req)
	if err != nil {
		return nil, err
	}
	if normReq == nil || normReq.Mode != uiprotocol.InteractionDeliveryModeCodingPreview {
		return nil, fmt.Errorf("%w: delivery_verify 授权仅支持 coding_preview 模式", interaction.ErrDeliveryInvalid)
	}
	if len(rawTargets) > 0 {
		return nil, fmt.Errorf("%w: coding_preview 授权目标必须由服务端根据最新交付和受信预览生成，禁止手动指定 allowed_targets", interaction.ErrInvalidInput)
	}
	if goal.Status != goalbook.GoalActive {
		return nil, fmt.Errorf("%w: 目标当前非活跃状态，无法签发交付核验授权", interaction.ErrGoalStopped)
	}
	if expectedGoalRevision == 0 || goal.Revision != expectedGoalRevision {
		return nil, fmt.Errorf("%w: 目标修订已变更，请刷新后重试", interaction.ErrRevisionConflict)
	}
	if !isCodingSuiteBound(goal) {
		return nil, fmt.Errorf("%w: 当前目标未绑定编程套件，不能签发编程交付预览核验授权", interaction.ErrDeliveryInvalid)
	}
	if len(scopes) == 0 {
		return nil, fmt.Errorf("%w: scopes 不能为空", interaction.ErrInvalidInput)
	}
	for _, sc := range scopes {
		if sc != interaction.ScopeObserve && sc != interaction.ScopeScreenshot && sc != interaction.ScopeInteract {
			return nil, fmt.Errorf("%w: coding_preview 授权仅允许 observe/screenshot/interact 作用域", interaction.ErrInvalidInput)
		}
	}

	latest, ok := latestDeliveryForMode(goal, uiprotocol.InteractionDeliveryModeCodingPreview)
	if !ok {
		return nil, fmt.Errorf("%w: 当前目标尚无有效的编程交付可供预览核验授权", interaction.ErrDeliveryInvalid)
	}
	if err := validateRequestedDeliveryMatchesLatest(goal, *latest, normReq.DeliveryID, normReq.DeliveryVersion); err != nil {
		return nil, err
	}
	patchDigest := extractDeliveryPatchDigest(*latest)
	if patchDigest == "" {
		return nil, fmt.Errorf("%w: 编程交付 %s 缺少冻结补丁摘要", interaction.ErrDeliveryInvalid, latest.ID)
	}
	if strings.TrimSpace(latest.TaskID) == "" || strings.TrimSpace(latest.RunID) == "" {
		return nil, fmt.Errorf("%w: 编程交付 %s 缺少真实任务或运行引用", interaction.ErrDeliveryInvalid, latest.ID)
	}

	provider, err := s.codingPreviewProvider()
	if err != nil {
		return nil, err
	}
	previewTarget, err := provider.ResolvePreview(ctx, CodingDeliveryPreviewResolveRequest{
		GoalID:          goal.ID,
		WorkspaceID:     s.boardWorkspaceID(),
		DeliveryID:      latest.ID,
		DeliveryVersion: latest.Version,
		TaskID:          latest.TaskID,
		RunID:           latest.RunID,
		PatchDigest:     patchDigest,
		PreviewPath:     normReq.PreviewPath,
	})
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(previewTarget.PreviewURL) == "" || strings.TrimSpace(previewTarget.PreviewDigest) == "" {
		return nil, fmt.Errorf("%w: 预览提供器未返回有效的独立副本预览地址与摘要", interaction.ErrDeliveryInvalid)
	}
	normOrigin, normURL, err := normalizePreviewOriginAndURL(previewTarget.PreviewURL)
	if err != nil {
		return nil, fmt.Errorf("%w: 预览地址非法: %v", interaction.ErrDeliveryInvalid, err)
	}
	parsedURL, err := url.Parse(normURL)
	if err != nil || strings.TrimSpace(parsedURL.Path) == "" || parsedURL.Path == "/" {
		return nil, fmt.Errorf("%w: 预览地址缺少精确路径", interaction.ErrDeliveryInvalid)
	}
	return []interaction.TargetScopeRule{{
		Kind:       interaction.TargetSite,
		SiteOrigin: normOrigin,
		PathPrefix: parsedURL.Path,
	}}, nil
}

// resolveDeliveryVerifyProposal 由服务端从真实目标解析最新有效交付、绑定摘要并生成权威提案输入，
// 严禁前端伪造交付绑定、冒充任意预览 URL 或注入客服草稿正文。
func (s *Service) resolveDeliveryVerifyProposal(
	ctx context.Context,
	eng *interaction.Engine,
	goal goalbook.Goal,
	expectedGoalRevision uint64,
	driverID string,
	driverVersion string,
	target interaction.TargetRef,
	control interaction.ControlRef,
	action interaction.ActionKind,
	params interaction.ActionParams,
	expected interaction.ExpectedOutcome,
	req *uiprotocol.InteractionDeliveryVerifyRequest,
) (resolvedDeliveryProposal, error) {
	if goal.Status != goalbook.GoalActive {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 目标当前非活跃状态，无法发起交付核验", interaction.ErrGoalStopped)
	}
	if expectedGoalRevision == 0 || goal.Revision != expectedGoalRevision {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 目标修订已变更，请刷新后重试", interaction.ErrRevisionConflict)
	}

	switch req.Mode {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		return s.resolveCodingPreviewProposal(ctx, goal, target, control, action, params, expected, req)
	case uiprotocol.InteractionDeliveryModePresalesPractice:
		return s.resolvePresalesPracticeProposal(ctx, eng, goal, expectedGoalRevision, driverID, driverVersion, target, control, action, params, expected, req)
	default:
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 不支持的交付核验模式 %q", interaction.ErrDeliveryInvalid, req.Mode)
	}
}

func (s *Service) resolveCodingPreviewProposal(
	ctx context.Context,
	goal goalbook.Goal,
	target interaction.TargetRef,
	control interaction.ControlRef,
	action interaction.ActionKind,
	params interaction.ActionParams,
	expected interaction.ExpectedOutcome,
	req *uiprotocol.InteractionDeliveryVerifyRequest,
) (resolvedDeliveryProposal, error) {
	if !isCodingSuiteBound(goal) {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 当前目标未绑定编程套件，不能发起编程交付预览核验", interaction.ErrDeliveryInvalid)
	}
	switch action {
	case interaction.ActionRead, interaction.ActionVerify, interaction.ActionScreenshot, interaction.ActionInput, interaction.ActionClick:
	default:
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 编程交付预览核验仅允许只读、截图、定向输入或点击动作", interaction.ErrForbidden)
	}
	if action == interaction.ActionInput || action == interaction.ActionClick {
		if control.Sensitive {
			return resolvedDeliveryProposal{}, fmt.Errorf("%w: 禁止操作敏感控件", interaction.ErrSensitiveTargetRejected)
		}
		if strings.TrimSpace(control.ControlID) == "" && strings.TrimSpace(control.Locator) == "" {
			return resolvedDeliveryProposal{}, fmt.Errorf("%w: 编程交付预览交互动作必须绑定明确控件", interaction.ErrInvalidInput)
		}
		if action == interaction.ActionInput && params.Sensitive {
			return resolvedDeliveryProposal{}, fmt.Errorf("%w: 禁止在交付预览中输入敏感内容", interaction.ErrSensitiveTargetRejected)
		}
		if isDisallowedCodingPreviewControl(control) {
			return resolvedDeliveryProposal{}, fmt.Errorf("%w: 禁止在编程交付预览中点击外链或触发提交/发消息控件", interaction.ErrForbidden)
		}
	}
	if target.Kind != "" && target.Kind != interaction.TargetSite {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 编程交付预览核验仅支持 site 站点目标", interaction.ErrDeliveryInvalid)
	}

	latest, ok := latestDeliveryForMode(goal, uiprotocol.InteractionDeliveryModeCodingPreview)
	if !ok {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 当前目标尚无有效的编程交付可供预览核验", interaction.ErrDeliveryInvalid)
	}
	if err := validateRequestedDeliveryMatchesLatest(goal, *latest, req.DeliveryID, req.DeliveryVersion); err != nil {
		return resolvedDeliveryProposal{}, err
	}
	patchDigest := extractDeliveryPatchDigest(*latest)
	if patchDigest == "" {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 编程交付 %s 缺少冻结补丁摘要", interaction.ErrDeliveryInvalid, latest.ID)
	}
	if strings.TrimSpace(latest.TaskID) == "" || strings.TrimSpace(latest.RunID) == "" {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 编程交付 %s 缺少真实任务或运行引用", interaction.ErrDeliveryInvalid, latest.ID)
	}

	provider, err := s.codingPreviewProvider()
	if err != nil {
		return resolvedDeliveryProposal{}, err
	}
	previewTarget, err := provider.ResolvePreview(ctx, CodingDeliveryPreviewResolveRequest{
		GoalID:          goal.ID,
		WorkspaceID:     s.boardWorkspaceID(),
		DeliveryID:      latest.ID,
		DeliveryVersion: latest.Version,
		TaskID:          latest.TaskID,
		RunID:           latest.RunID,
		PatchDigest:     patchDigest,
		PreviewPath:     req.PreviewPath,
	})
	if err != nil {
		return resolvedDeliveryProposal{}, err
	}
	if strings.TrimSpace(previewTarget.PreviewURL) == "" || strings.TrimSpace(previewTarget.PreviewDigest) == "" {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 预览提供器未返回有效的独立副本预览地址与摘要", interaction.ErrDeliveryInvalid)
	}
	normOrigin, normURL, err := normalizePreviewOriginAndURL(previewTarget.PreviewURL)
	if err != nil {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 预览地址非法: %v", interaction.ErrDeliveryInvalid, err)
	}

	// 严格禁止任意 URL 冒充：若调用方提供了 URL 或 SiteOrigin，必须与服务端解析出的受控独立副本预览完全一致。
	if strings.TrimSpace(target.SiteOrigin) != "" {
		gotOrigin, _, oErr := browser.NormalizeOrigin(target.SiteOrigin)
		if oErr != nil || gotOrigin != normOrigin {
			return resolvedDeliveryProposal{}, fmt.Errorf("%w: 禁止使用非独立副本预览站点 %q 冒充编程交付预览", interaction.ErrTargetOutOfScope, target.SiteOrigin)
		}
	}
	if strings.TrimSpace(target.URL) != "" {
		_, gotURL, uErr := normalizePreviewOriginAndURL(target.URL)
		if uErr != nil || gotURL != normURL {
			return resolvedDeliveryProposal{}, fmt.Errorf("%w: 禁止使用任意 URL 冒充独立副本预览", interaction.ErrTargetOutOfScope)
		}
	}

	resolvedTarget := target
	resolvedTarget.Kind = interaction.TargetSite
	resolvedTarget.SiteOrigin = normOrigin
	resolvedTarget.URL = normURL

	suiteID := latest.SuiteID
	if suiteID == "" && goal.Suite != nil {
		suiteID = goal.Suite.SuiteID
	}
	suiteRev := latest.SuiteRevision
	if suiteRev == "" && goal.Suite != nil {
		suiteRev = goal.Suite.SuiteRevision
	}

	contentDigest := deliverySHA256Hex(patchDigest + ":" + previewTarget.PreviewDigest + ":" + normURL)
	binding := &interaction.DeliveryBinding{
		Mode:            interaction.DeliveryModeCodingPreview,
		DeliveryID:      latest.ID,
		DeliveryVersion: latest.Version,
		DeliveryKind:    latest.Kind,
		SuiteID:         suiteID,
		SuiteRevision:   suiteRev,
		GoalID:          goal.ID,
		WorkspaceID:     s.boardWorkspaceID(),
		TaskID:          latest.TaskID,
		SourceRunID:     latest.RunID,
		CandidateID:     previewTarget.CandidateID,
		ApplyID:         previewTarget.ApplyID,
		ContentDigest:   contentDigest,
		PatchDigest:     patchDigest,
		VerifierDigest:  previewTarget.VerifierDigest,
		PreviewDigest:   previewTarget.PreviewDigest,
		PreviewPath:     previewTarget.PreviewPath,
		PreviewURL:      normURL,
		SourceRevision:  latest.SourceRevision,
		Summary:         interaction.SanitizeSummary(fmt.Sprintf("编程交付 %s v%d 独立副本预览 (%s)", latest.ID, latest.Version, previewTarget.PreviewPath)),
	}
	if strings.TrimSpace(expected.Summary) == "" {
		expected.Summary = fmt.Sprintf("只读核验交付 %s v%d 独立副本预览效果", latest.ID, latest.Version)
	}
	return resolvedDeliveryProposal{
		Target:   resolvedTarget,
		Params:   params,
		Expected: expected,
		Delivery: binding,
	}, nil
}

func (s *Service) resolvePresalesPracticeProposal(
	ctx context.Context,
	eng *interaction.Engine,
	goal goalbook.Goal,
	expectedGoalRevision uint64,
	driverID string,
	driverVersion string,
	target interaction.TargetRef,
	control interaction.ControlRef,
	action interaction.ActionKind,
	params interaction.ActionParams,
	expected interaction.ExpectedOutcome,
	req *uiprotocol.InteractionDeliveryVerifyRequest,
) (resolvedDeliveryProposal, error) {
	if goal.Suite == nil || goal.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 当前目标未绑定客服套件，不能发起客服草稿练习窗口填充", interaction.ErrDeliveryInvalid)
	}
	if action != interaction.ActionInput {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 客服草稿填入练习窗口仅允许定向输入动作，禁止发送或点击其他控件", interaction.ErrForbidden)
	}
	if params.Text != "" {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 客服草稿核验禁止客户端注入输入正文，正文只能由服务端从最新有效草稿提取", interaction.ErrInvalidInput)
	}
	if target.Kind != interaction.TargetWindow {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 客服草稿仅允许填入已绑定的本地练习窗口", interaction.ErrPracticeWindowRequired)
	}
	if strings.TrimSpace(control.ControlID) == "" {
		return resolvedDeliveryProposal{}, fmt.Errorf("%w: 填入练习窗口必须指定明确的输入控件 control_id", interaction.ErrInvalidInput)
	}
	for _, a := range expected.Assertions {
		kind := strings.ToLower(strings.TrimSpace(a.Kind))
		if strings.Contains(kind, "text") {
			return resolvedDeliveryProposal{}, fmt.Errorf("%w: 客服练习窗口提案禁止客户端注入文本断言，防止草稿正文泄漏或内容伪造", interaction.ErrInvalidInput)
		}
	}

	latest, store, draftText, err := s.verifyLatestAuthorizedPresalesDraft(ctx, goal.ID, req.DeliveryID, req.DeliveryVersion)
	if err != nil {
		return resolvedDeliveryProposal{}, err
	}

	// 核验目标窗口已具备当前进程有效的 PracticeWindow 练习窗口授权（仅允许获准练习窗口，不接受普通窗口）。
	if err := s.requireActivePracticeWindowGrant(ctx, eng, goal.ID, strconv.FormatUint(expectedGoalRevision, 10), driverID, driverVersion, target); err != nil {
		return resolvedDeliveryProposal{}, err
	}

	resolvedParams := params
	resolvedParams.Text = draftText
	resolvedParams.Sensitive = false
	resolvedParams.FullScreen = false

	// 构造不含草稿正文的安全预期与非正文断言（桌面驱动 executeInput 仍会内部核验精确回读一致性）。
	resolvedExpected := interaction.ExpectedOutcome{
		Summary: fmt.Sprintf("仅将获准单店 %s 的客服草稿 %s v%d 对客正文填入已绑定练习窗口（不发送，证据不记正文）", store, latest.ID, latest.Version),
		Assertions: []interaction.OutcomeAssertion{
			{
				ID:            "practice_window_focused",
				Kind:          "window_focused",
				ExpectedValue: "true",
			},
			{
				ID:            "practice_input_editable",
				Kind:          "control_state",
				ControlID:     strings.TrimSpace(control.ControlID),
				ExpectedValue: "editable",
			},
		},
	}

	suiteID := latest.SuiteID
	if suiteID == "" && goal.Suite != nil {
		suiteID = goal.Suite.SuiteID
	}
	suiteRev := latest.SuiteRevision
	if suiteRev == "" && goal.Suite != nil {
		suiteRev = goal.Suite.SuiteRevision
	}

	binding := &interaction.DeliveryBinding{
		Mode:            interaction.DeliveryModePresalesPractice,
		DeliveryID:      latest.ID,
		DeliveryVersion: latest.Version,
		DeliveryKind:    latest.Kind,
		SuiteID:         suiteID,
		SuiteRevision:   suiteRev,
		GoalID:          goal.ID,
		WorkspaceID:     s.boardWorkspaceID(),
		SourceRunID:     latest.RunID,
		ContentDigest:   deliverySHA256Hex(draftText),
		SourceRevision:  latest.SourceRevision,
		Store:           store,
		PracticeWindow:  true,
		Summary:         interaction.SanitizeSummary(fmt.Sprintf("获准单店 %s 客服草稿 %s v%d（仅对客正文，不发送）", store, latest.ID, latest.Version)),
	}
	return resolvedDeliveryProposal{
		Target:   target,
		Params:   resolvedParams,
		Expected: resolvedExpected,
		Delivery: binding,
	}, nil
}

// verifyLatestAuthorizedPresalesDraft 只读实时核验：
// 1. 当前工作空间必须持有获准正式单店授权（严禁演示模式、未授权、已撤权）；
// 2. 目标最新客服草稿有效且属于该获准单店（严禁旧版本、已撤回、跨店或演示草稿，且撤回后绝不自动回退更早版本）；
// 3. 通过既有 VerifyDelivery(ReadOnly=true) 只读实时复核价格/库存/时效/话术/授权（绝不调用 WithdrawDelivery 污染或改写原交付及验收历史，不增加套件调用次数）；
// 4. 只提取对客草稿正文（delivery.Draft），绝不拼接内部依据或待核实项。
func (s *Service) verifyLatestAuthorizedPresalesDraft(
	ctx context.Context,
	goalID string,
	wantDeliveryID string,
	wantDeliveryVersion int,
) (goalbook.Delivery, string, string, error) {
	cat, deps, matRef, openErr := s.openAuthorizedPresalesContext(ctx, "", "")
	if cat != nil {
		defer func() { _ = cat.Close() }()
	}
	if openErr != nil || !matRef.Available {
		reason := "当前工作空间缺少有效的获准单店客服授权，禁止填入练习窗口"
		if pr := strings.TrimSpace(matRef.ProblemReason); pr != "" {
			reason = pr
		} else if openErr != nil {
			reason = interaction.SanitizeSummary(openErr.Error())
		}
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: %s", interaction.ErrDeliveryWithdrawn, reason)
	}
	if matRef.Mode != uiprotocol.PresalesModeFormal {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 仅获准正式单店的有效客服草稿可填入练习窗口，拒绝演示模式草稿", interaction.ErrForbidden)
	}
	activeStore := strings.TrimSpace(matRef.Store)
	activeTeam := strings.TrimSpace(matRef.Team)
	if activeStore == "" || activeTeam == "" {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 当前客服授权缺少有效单店或团队标识", interaction.ErrDeliveryWithdrawn)
	}

	st, prob := s.openBoardStore()
	if prob != nil {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: %s", interaction.ErrDeliveryInvalid, prob.Message)
	}
	g, err := st.GetGoal(goalID)
	if err != nil {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 无法读取目标交付: %v", interaction.ErrDeliveryInvalid, err)
	}
	latest, ok := latestPresalesDelivery(g)
	if !ok {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 当前目标尚无有效客服草稿交付", interaction.ErrDeliveryInvalid)
	}
	if err := validateRequestedDeliveryMatchesLatest(g, *latest, wantDeliveryID, wantDeliveryVersion); err != nil {
		return goalbook.Delivery{}, "", "", err
	}
	manifest, hasManifest := parsePresalesDeliveryManifest(*latest)
	if !hasManifest || manifest.Synthetic {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 仅获准正式单店签发的有效草稿可填入练习窗口，拒绝演示或无来源草稿", interaction.ErrForbidden)
	}
	if strings.TrimSpace(manifest.Store) != activeStore {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 草稿所属店铺 %q 与当前获准单店 %q 不一致，拒绝跨店填入", interaction.ErrDeliveryWithdrawn, manifest.Store, activeStore)
	}
	if strings.TrimSpace(manifest.Team) != activeTeam {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 草稿所属团队 %q 与当前获准团队 %q 不一致，拒绝跨团队填入", interaction.ErrDeliveryWithdrawn, manifest.Team, activeTeam)
	}

	deps.Source = enrichPresalesSourceMetadata(deps.Source, matRef)
	verifyScope := presales.AuthorizedScope{
		Store:           activeStore,
		Team:            activeTeam,
		Brands:          slices.Clone(matRef.Brands),
		DefaultCurrency: strings.TrimSpace(matRef.Currency),
		SyntheticDemo:   false,
	}
	chk, vErr := presalesWorkflow.VerifyDelivery(ctx, st, suiterun.PresalesVerifyDeliveryInput{
		GoalID:     g.ID,
		DeliveryID: latest.ID,
		Scope:      verifyScope,
		ReadOnly:   true,
	}, func(context.Context) (presales.Deps, func() error, error) {
		return deps, nil, nil
	})
	if vErr != nil {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 客服草稿只读实时复核失败: %s", interaction.ErrDeliveryWithdrawn, interaction.SanitizeSummary(vErr.Error()))
	}
	if !chk.Valid || chk.Withdrawn {
		reason := "草稿已失效或被撤回"
		if strings.TrimSpace(chk.Summary) != "" {
			reason = interaction.SanitizeSummary(chk.Summary)
		}
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: %s", interaction.ErrDeliveryWithdrawn, reason)
	}

	// 重读目标确认只读复核期间原交付仍为最新 Ready 且未被外部并发撤回或替换。
	gAfter, err := st.GetGoal(goalID)
	if err != nil {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 无法复读目标交付: %v", interaction.ErrDeliveryInvalid, err)
	}
	latestAfter, ok := latestPresalesDelivery(gAfter)
	if !ok {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 客服草稿已不存在，禁止继续", interaction.ErrDeliveryWithdrawn)
	}
	if err := validateRequestedDeliveryMatchesLatest(gAfter, *latestAfter, latest.ID, latest.Version); err != nil {
		return goalbook.Delivery{}, "", "", err
	}

	draftText := strings.TrimSpace(latestAfter.Draft)
	if draftText == "" {
		return goalbook.Delivery{}, "", "", fmt.Errorf("%w: 客服草稿缺少有效对客正文", interaction.ErrDeliveryInvalid)
	}
	return *latestAfter, activeStore, draftText, nil
}

func (s *Service) requireActivePracticeWindowGrant(
	ctx context.Context,
	eng *interaction.Engine,
	goalID string,
	goalRevision string,
	driverID string,
	driverVersion string,
	target interaction.TargetRef,
) error {
	grants, err := eng.ListGrants(ctx, s.userInteractionCaller(ctx), goalID)
	if err != nil {
		return err
	}
	now := s.interactionClockNow()
	normWID := strings.TrimSpace(target.WindowID)
	if h := s.driverHost(); h != nil && h.lookupDesktopDriver(driverID) != nil {
		if n, nErr := desktop.NormalizeWindowID(normWID); nErr == nil {
			normWID = n
		}
	}
	for _, g := range grants {
		if g.Status != interaction.GrantActive || !now.Before(g.ExpiresAt) {
			continue
		}
		if g.GoalRevision != goalRevision || g.DriverID != driverID {
			continue
		}
		if g.DriverVersion != "" && driverVersion != "" && g.DriverVersion != driverVersion {
			continue
		}
		if !slices.Contains(g.Scopes, interaction.ScopeInteract) {
			continue
		}
		for _, r := range g.AllowedTargets {
			if r.Kind != interaction.TargetWindow || !r.PracticeWindow {
				continue
			}
			if r.AppID != strings.TrimSpace(target.AppID) {
				continue
			}
			if r.ProcessID > 0 && target.ProcessID > 0 && r.ProcessID != target.ProcessID {
				continue
			}
			if r.WindowID != "" {
				rw := strings.TrimSpace(r.WindowID)
				if rw != normWID && rw != strings.TrimSpace(target.WindowID) {
					continue
				}
			}
			if r.WindowTitlePrefix != "" && strings.TrimSpace(target.WindowTitle) != "" && !strings.HasPrefix(target.WindowTitle, r.WindowTitlePrefix) {
				continue
			}
			return nil
		}
	}
	return fmt.Errorf("%w: 必须先为目标指定并授予带 practice_window=true 的已绑定练习窗口交互授权", interaction.ErrPracticeWindowRequired)
}

type backendDeliveryValidator struct {
	svc *Service
}

// ValidateDelivery 在审批前和执行派发前实时重查交付绑定：
// 撤销、旧版本、重启、失焦、内容篡改、跨店或授权失效均返回明确错误，驱动调用数为 0。
func (v backendDeliveryValidator) ValidateDelivery(ctx context.Context, proposal interaction.Proposal, inputText string) error {
	if proposal.Delivery == nil {
		return nil
	}
	s := v.svc
	if s == nil || s.isClosed() {
		return interaction.ErrClosed
	}
	if prob := s.guardInteractionWritable(); prob != nil {
		return fmt.Errorf("%w: %s", interaction.ErrForbidden, prob.Message)
	}
	if proposal.Delivery.WorkspaceID != s.boardWorkspaceID() {
		return fmt.Errorf("%w: 交付绑定所属工作空间与当前实例不符", interaction.ErrDeliveryInvalid)
	}

	st, prob := s.openBoardStore()
	if prob != nil {
		return fmt.Errorf("%w: %s", interaction.ErrDeliveryInvalid, prob.Message)
	}
	goal, err := st.GetGoal(proposal.GoalID)
	if err != nil {
		return fmt.Errorf("%w: 关联目标不存在", interaction.ErrDeliveryInvalid)
	}
	if goal.Status != goalbook.GoalActive {
		return fmt.Errorf("%w: 关联目标当前非活跃状态", interaction.ErrGoalStopped)
	}
	if strconv.FormatUint(goal.Revision, 10) != proposal.GoalRevision {
		return fmt.Errorf("%w: 关联目标修订已变化", interaction.ErrRevisionConflict)
	}

	switch proposal.Delivery.Mode {
	case interaction.DeliveryModeCodingPreview:
		if !isCodingSuiteBound(goal) {
			return fmt.Errorf("%w: 目标已切换绑定套件，旧编程交付绑定失效", interaction.ErrDeliveryStale)
		}
		latest, ok := latestDeliveryForMode(goal, uiprotocol.InteractionDeliveryModeCodingPreview)
		if !ok {
			return fmt.Errorf("%w: 目标已无有效编程交付", interaction.ErrDeliveryWithdrawn)
		}
		if err := validateRequestedDeliveryMatchesLatest(goal, *latest, proposal.Delivery.DeliveryID, proposal.Delivery.DeliveryVersion); err != nil {
			return err
		}
		patchDigest := extractDeliveryPatchDigest(*latest)
		if patchDigest == "" || patchDigest != proposal.Delivery.PatchDigest {
			return fmt.Errorf("%w: 编程交付补丁摘要已漂移或被篡改", interaction.ErrDeliveryTampered)
		}
		provider, err := s.codingPreviewProvider()
		if err != nil {
			return err
		}
		return provider.VerifyPreview(ctx, CodingDeliveryPreviewTarget{
			GoalID:          goal.ID,
			WorkspaceID:     proposal.Delivery.WorkspaceID,
			DeliveryID:      proposal.Delivery.DeliveryID,
			DeliveryVersion: proposal.Delivery.DeliveryVersion,
			TaskID:          proposal.Delivery.TaskID,
			RunID:           proposal.Delivery.SourceRunID,
			CandidateID:     proposal.Delivery.CandidateID,
			ApplyID:         proposal.Delivery.ApplyID,
			PatchDigest:     proposal.Delivery.PatchDigest,
			VerifierDigest:  proposal.Delivery.VerifierDigest,
			PreviewPath:     proposal.Delivery.PreviewPath,
			PreviewDigest:   proposal.Delivery.PreviewDigest,
			PreviewURL:      proposal.Delivery.PreviewURL,
			SiteOrigin:      proposal.Target.SiteOrigin,
		})

	case interaction.DeliveryModePresalesPractice:
		if goal.Suite == nil || goal.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
			return fmt.Errorf("%w: 目标已切换绑定套件，旧客服草稿绑定失效", interaction.ErrDeliveryStale)
		}
		latest, store, draftText, err := s.verifyLatestAuthorizedPresalesDraft(ctx, goal.ID, proposal.Delivery.DeliveryID, proposal.Delivery.DeliveryVersion)
		if err != nil {
			return err
		}
		if store != proposal.Delivery.Store {
			return fmt.Errorf("%w: 获准单店已切换，旧单店草稿不可继续填入", interaction.ErrDeliveryWithdrawn)
		}
		latestDigest := deliverySHA256Hex(draftText)
		if latestDigest != proposal.Delivery.ContentDigest || deliverySHA256Hex(inputText) != proposal.Delivery.ContentDigest {
			return fmt.Errorf("%w: 客服草稿对客正文已变化或被篡改，禁止继续填入", interaction.ErrDeliveryTampered)
		}
		if latest.ID != proposal.Delivery.DeliveryID || latest.Version != proposal.Delivery.DeliveryVersion {
			return fmt.Errorf("%w: 客服草稿已有更新版本，旧版本禁止填入", interaction.ErrDeliveryStale)
		}
		// 若使用内置原生桌面驱动，确保当前进程绑定仍有效（重启后绑定清空即立刻阻断）。
		if h := s.driverHost(); h != nil && h.lookupDesktopDriver(proposal.DriverID) != nil {
			if eng, err := s.ensureInteractionEngine(); err == nil {
				if err := s.verifyDriverApprovalPreconditions(ctx, eng, goal, proposal); err != nil {
					return err
				}
			}
		}
		return nil

	default:
		return fmt.Errorf("%w: 未知交付核验模式 %q", interaction.ErrDeliveryInvalid, proposal.Delivery.Mode)
	}
}

func normalizePreviewOriginAndURL(raw string) (string, string, error) {
	origin, u, err := browser.NormalizeOrigin(raw)
	if err != nil {
		return "", "", err
	}
	clean := &url.URL{
		Scheme:   u.Scheme,
		Host:     u.Host,
		Path:     u.Path,
		RawQuery: u.RawQuery,
	}
	if clean.Path == "" {
		clean.Path = "/"
	}
	return origin, clean.String(), nil
}

const deliveryVerificationQueryPageSize = 64

func latestDeliveryIndicesByMode(deliveries []goalbook.Delivery) (latestCodingIdx, latestPresalesIdx int) {
	latestCodingIdx = -1
	latestPresalesIdx = -1
	for i := len(deliveries) - 1; i >= 0; i-- {
		d := deliveries[i]
		if isCodingDeliveryRecord(d) && (latestCodingIdx < 0 || d.Version > deliveries[latestCodingIdx].Version) {
			latestCodingIdx = i
		}
		if isPresalesDeliveryRecord(d) && (latestPresalesIdx < 0 || d.Version > deliveries[latestPresalesIdx].Version) {
			latestPresalesIdx = i
		}
	}
	return latestCodingIdx, latestPresalesIdx
}

// loadDeliveryVerificationsForGoal 通过受控动作引擎的按交付精确索引与有界 keyset 分页查询聚合独立验证状态：
// 1. 不依赖前端列表 args.Limit 或前 100/200 条截断窗口；
// 2. 跳过无关普通读取/空 verify 日志，不无界加载整段历史回执；
// 3. 按主键精确回查失配回执关联的原始提案，确保确定性与完整审计轨迹。
func (s *Service) loadDeliveryVerificationsForGoal(
	ctx context.Context,
	eng *interaction.Engine,
	caller interaction.Caller,
	goal goalbook.Goal,
	filterDeliveryID string,
	filterDeliveryVersion int,
) ([]uiprotocol.InteractionDeliveryVerification, error) {
	if len(goal.Deliveries) == 0 {
		return nil, nil
	}
	latestCodingIdx, latestPresalesIdx := latestDeliveryIndicesByMode(goal.Deliveries)
	out := make([]uiprotocol.InteractionDeliveryVerification, 0, len(goal.Deliveries))
	for i := len(goal.Deliveries) - 1; i >= 0; i-- {
		d := goal.Deliveries[i]
		if filterDeliveryID != "" && d.ID != filterDeliveryID {
			continue
		}
		if filterDeliveryVersion > 0 && d.Version != filterDeliveryVersion {
			continue
		}

		isLatest := (i == latestCodingIdx) || (i == latestPresalesIdx)
		var (
			prop    interaction.Proposal
			hasProp bool
			sel     deliveryVerificationSelection
		)
		if strings.TrimSpace(d.ID) != "" && d.Version > 0 {
			snap, err := eng.GetDeliveryLatestSnapshot(ctx, caller, goal.ID, d.ID, d.Version)
			if err != nil {
				return nil, err
			}
			if snap.LatestProposal != nil {
				prop = *snap.LatestProposal
				hasProp = true
			}
			if snap.LatestReceipt != nil {
				ev := newDeliveryMismatchEvaluator()
				ev.observeLatest(*snap.LatestReceipt)

				var (
					misCursor      *interaction.DeliveryReceiptCursor
					earliestMis    interaction.DeliveryReceiptCursor
					hasAnyMismatch bool
				)
				for {
					page, err := eng.ListDeliveryMismatchReceiptsPage(ctx, caller, interaction.DeliveryReceiptPageFilter{
						GoalID:          goal.ID,
						DeliveryID:      d.ID,
						DeliveryVersion: d.Version,
						After:           misCursor,
						PageSize:        deliveryVerificationQueryPageSize,
					})
					if err != nil {
						return nil, err
					}
					if len(page.Receipts) > 0 {
						if !hasAnyMismatch {
							earliestMis = interaction.ReceiptCursor(page.Receipts[0])
							hasAnyMismatch = true
						}
						propIDs := make([]string, 0, len(page.Receipts))
						for _, m := range page.Receipts {
							if m.ProposalID != "" {
								propIDs = append(propIDs, m.ProposalID)
							}
						}
						propsByID, err := eng.GetProposalsByIDs(ctx, caller, goal.ID, propIDs)
						if err != nil {
							return nil, err
						}
						for _, m := range page.Receipts {
							ev.addMismatch(m, propsByID)
						}
					}
					if !page.HasMore || page.NextCursor == nil {
						break
					}
					misCursor = page.NextCursor
				}

				if !hasAnyMismatch {
					sel = deliveryVerificationSelection{
						receipt:    *snap.LatestReceipt,
						hasReceipt: true,
					}
				} else {
					candCursor := &earliestMis
					for {
						page, err := eng.ListDeliveryAssertedPassReceiptsPage(ctx, caller, interaction.DeliveryReceiptPageFilter{
							GoalID:          goal.ID,
							DeliveryID:      d.ID,
							DeliveryVersion: d.Version,
							After:           candCursor,
							PageSize:        deliveryVerificationQueryPageSize,
						})
						if err != nil {
							return nil, err
						}
						for _, c := range page.Receipts {
							ev.applyCandidate(c)
						}
						if !page.HasMore || page.NextCursor == nil {
							break
						}
						candCursor = page.NextCursor
					}
					sel = ev.finalize()
				}
			}
		}
		out = append(out, buildDeliveryVerificationItem(d, isLatest, prop, hasProp, sel, sel.hasReceipt))
	}
	return out, nil
}

// buildDeliveryVerificationsForGoal 从真实 goalbook 交付与受控动作提案/回执聚合独立验证状态视图，
// 绝不修改原交付历史、原评分或套件运行记录，并明确区分原交付态与外部验证态。
func buildDeliveryVerificationsForGoal(
	goal goalbook.Goal,
	proposals []interaction.Proposal,
	receipts []interaction.Receipt,
	filterDeliveryID string,
	filterDeliveryVersion int,
) []uiprotocol.InteractionDeliveryVerification {
	if len(goal.Deliveries) == 0 {
		return nil
	}

	latestCodingIdx, latestPresalesIdx := latestDeliveryIndicesByMode(goal.Deliveries)

	type dlvKey struct {
		id  string
		ver int
	}
	proposalsByID := make(map[string]interaction.Proposal, len(proposals))
	latestProp := map[dlvKey]interaction.Proposal{}
	for _, p := range proposals {
		if p.ProposalID != "" {
			proposalsByID[p.ProposalID] = p
		}
		if p.Delivery == nil {
			continue
		}
		k := dlvKey{id: p.Delivery.DeliveryID, ver: p.Delivery.DeliveryVersion}
		if cur, ok := latestProp[k]; !ok || proposalTimeAfter(p, cur) {
			latestProp[k] = p
		}
	}
	latestSel := map[dlvKey]deliveryVerificationSelection{}
	recsByKey := map[dlvKey][]interaction.Receipt{}
	for _, r := range receipts {
		if r.Delivery == nil {
			continue
		}
		k := dlvKey{id: r.Delivery.DeliveryID, ver: r.Delivery.DeliveryVersion}
		recsByKey[k] = append(recsByKey[k], r)
	}
	for k, group := range recsByKey {
		if sel := selectDeliveryVerificationSelection(group, proposalsByID); sel.hasReceipt {
			latestSel[k] = sel
		}
	}

	out := make([]uiprotocol.InteractionDeliveryVerification, 0, len(goal.Deliveries))
	for i := len(goal.Deliveries) - 1; i >= 0; i-- {
		d := goal.Deliveries[i]
		if filterDeliveryID != "" && d.ID != filterDeliveryID {
			continue
		}
		if filterDeliveryVersion > 0 && d.Version != filterDeliveryVersion {
			continue
		}

		isLatest := (i == latestCodingIdx) || (i == latestPresalesIdx)
		k := dlvKey{id: d.ID, ver: d.Version}
		prop, hasProp := latestProp[k]
		sel, hasRec := latestSel[k]
		out = append(out, buildDeliveryVerificationItem(d, isLatest, prop, hasProp, sel, hasRec))
	}
	return out
}

func buildDeliveryVerificationItem(
	d goalbook.Delivery,
	isLatest bool,
	prop interaction.Proposal,
	hasProp bool,
	sel deliveryVerificationSelection,
	hasRec bool,
) uiprotocol.InteractionDeliveryVerification {
	var store string
	if isPresalesDeliveryRecord(d) {
		if m, ok := parsePresalesDeliveryManifest(d); ok {
			store = m.Store
		}
	}
	item := uiprotocol.InteractionDeliveryVerification{
		DeliveryID:            d.ID,
		DeliveryVersion:       d.Version,
		DeliveryKind:          d.Kind,
		DeliveryStatus:        string(d.Status),
		DeliverySummary:       interaction.SanitizeSummary(d.Summary),
		SuiteID:               d.SuiteID,
		TaskID:                d.TaskID,
		SourceRunID:           d.RunID,
		PatchDigest:           extractDeliveryPatchDigest(d),
		Store:                 store,
		IsLatest:              isLatest,
		VerificationStatus:    uiprotocol.InteractionDeliveryVerifyNotVerified,
		PreservesSuiteHistory: true,
		SuiteCallCountDelta:   0,
	}
	if isCodingDeliveryRecord(d) {
		item.Mode = uiprotocol.InteractionDeliveryModeCodingPreview
	} else {
		item.Mode = uiprotocol.InteractionDeliveryModePresalesPractice
	}

	if hasProp {
		item.LatestProposalID = prop.ProposalID
		item.LatestProposalStatus = string(prop.Status)
		if prop.Delivery != nil {
			item.Mode = string(prop.Delivery.Mode)
			if item.CandidateID == "" {
				item.CandidateID = prop.Delivery.CandidateID
			}
			if item.Store == "" {
				item.Store = prop.Delivery.Store
			}
		}
	}

	if hasRec {
		rec := sel.receipt
		item.LatestReceiptID = rec.ReceiptID
		item.LatestReceiptStatus = string(rec.Status)
		item.EffectStatus = string(rec.EffectStatus)
		item.Summary = rec.Summary
		if rec.Delivery != nil {
			item.Mode = string(rec.Delivery.Mode)
			if item.CandidateID == "" {
				item.CandidateID = rec.Delivery.CandidateID
			}
		}
		for _, ev := range rec.BeforeEvidence {
			item.EvidenceIDs = append(item.EvidenceIDs, ev.EvidenceID)
		}
		for _, ev := range rec.AfterEvidence {
			item.EvidenceIDs = append(item.EvidenceIDs, ev.EvidenceID)
		}
		var checked time.Time
		if rec.FinishedAt != nil {
			checked = rec.FinishedAt.UTC()
		} else {
			checked = rec.StartedAt.UTC()
		}
		item.CheckedAt = &checked

		switch {
		case rec.EffectStatus == interaction.EffectVerificationMismatch:
			item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyMismatch
			item.Mismatch = true
			item.MismatchReason = formatDeliveryMismatchReason(sel)
		case rec.NeedsReconcile || rec.Status == interaction.ReceiptInterrupted || rec.Status == interaction.ReceiptTimedOut || rec.Status == interaction.ReceiptDisconnected || rec.Status == interaction.ReceiptUnknown:
			item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyNeedsReconcile
		case rec.Status == interaction.ReceiptRunning:
			item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyRunning
		case rec.Status == interaction.ReceiptSucceeded && (rec.EffectStatus == interaction.EffectConfirmed || rec.EffectStatus == interaction.EffectReconciledApplied):
			item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyVerified
		case rec.Status == interaction.ReceiptCanceled || rec.Status == interaction.ReceiptRevoked || rec.ErrorCode == "delivery_invalid_before_dispatch":
			item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyBlocked
		default:
			item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyFailed
		}
	} else if hasProp {
		switch prop.Status {
		case interaction.ProposalPending, interaction.ProposalApproved, interaction.ProposalClaimed:
			item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyPendingApproval
			item.Summary = prop.ImpactPreview.Summary
		case interaction.ProposalRejected, interaction.ProposalCanceled, interaction.ProposalExpired:
			item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyBlocked
			item.Summary = fmt.Sprintf("提案 %s 当前状态为 %s", prop.ProposalID, prop.Status)
		}
	}

	// 若原交付已撤回或已被新版本替代且之前未出现证据失配，显式标识外部验证已过时（同时保留原交付态与验证态分离展示）。
	if d.Status == goalbook.DeliveryWithdrawn {
		if item.VerificationStatus == uiprotocol.InteractionDeliveryVerifyNotVerified ||
			item.VerificationStatus == uiprotocol.InteractionDeliveryVerifyPendingApproval ||
			item.VerificationStatus == uiprotocol.InteractionDeliveryVerifyVerified {
			item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyStale
		}
		withdrawReason := formatDeliveryWithdrawnReason(d)
		if withdrawReason != "" {
			if item.Summary == "" {
				item.Summary = fmt.Sprintf("原交付已撤回（不自动回退更早版本）：%s", withdrawReason)
			} else if !strings.Contains(item.Summary, withdrawReason) && item.VerificationStatus == uiprotocol.InteractionDeliveryVerifyStale {
				item.Summary = fmt.Sprintf("原交付已撤回（不自动回退更早版本）：%s（历史记录：%s）", withdrawReason, item.Summary)
			}
		} else if item.Summary == "" {
			item.Summary = "原交付已撤回（不自动回退更早版本），不可继续核验。"
		}
	} else if (d.Status == goalbook.DeliverySuperseded || !isLatest) &&
		item.VerificationStatus == uiprotocol.InteractionDeliveryVerifyPendingApproval {
		item.VerificationStatus = uiprotocol.InteractionDeliveryVerifyStale
	}

	return item
}

func proposalTimeAfter(a, b interaction.Proposal) bool {
	if a.CreatedAt.After(b.CreatedAt) {
		return true
	}
	if a.CreatedAt.Before(b.CreatedAt) {
		return false
	}
	return a.ProposalID > b.ProposalID
}

func receiptTimeAfter(a, b interaction.Receipt) bool {
	if a.StartedAt.After(b.StartedAt) {
		return true
	}
	if a.StartedAt.Before(b.StartedAt) {
		return false
	}
	if a.FinishedAt != nil && b.FinishedAt != nil {
		if a.FinishedAt.After(*b.FinishedAt) {
			return true
		}
		if a.FinishedAt.Before(*b.FinishedAt) {
			return false
		}
	} else if a.FinishedAt != nil && b.FinishedAt == nil {
		return true
	} else if a.FinishedAt == nil && b.FinishedAt != nil {
		return false
	}
	return a.ReceiptID > b.ReceiptID
}

type assertionRequirement struct {
	kind      string
	controlID string
}

type mismatchRequirementSet struct {
	reqs            []assertionRequirement
	missingEvidence bool
	missingGrant    bool
}

type deliveryVerificationSelection struct {
	receipt              interaction.Receipt
	hasReceipt           bool
	unresolvedCount      int
	missingEvidence      bool
	missingGrant         bool
	unresolvedReqs       []assertionRequirement
	unresolvedReceiptIDs []string
}

func isControlScopedAssertionKind(kind string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(kind)), "control_")
}

func assertionKindSatisfies(gotKind, reqKind string) bool {
	if reqKind == "" || gotKind == "" {
		return false
	}
	if gotKind == reqKind {
		return true
	}
	// 精确相等断言比包含断言更严格，可在同一控件或窗口上满足原包含断言要求。
	switch reqKind {
	case "control_text_contains":
		return gotKind == "control_text_equals"
	case "control_label_contains":
		return gotKind == "control_label_equals"
	case "window_title_contains":
		return gotKind == "window_title_equals"
	default:
		return false
	}
}

func assertionSatisfiesRequirement(got interaction.AssertionResult, req assertionRequirement) bool {
	if !got.Passed {
		return false
	}
	gotKind := strings.ToLower(strings.TrimSpace(got.Kind))
	if req.kind == "" || gotKind == "" {
		return false
	}
	if !assertionKindSatisfies(gotKind, req.kind) {
		return false
	}
	if isControlScopedAssertionKind(req.kind) {
		if req.controlID == "" {
			return false
		}
		return strings.TrimSpace(got.ControlID) == req.controlID
	}
	if req.controlID != "" && strings.TrimSpace(got.ControlID) != req.controlID {
		return false
	}
	return true
}

func allReceiptAssertionsPassed(assertions []interaction.AssertionResult) bool {
	if len(assertions) == 0 {
		return false
	}
	for _, a := range assertions {
		if !a.Passed || strings.TrimSpace(a.Kind) == "" {
			return false
		}
	}
	return true
}

func appendUniqueAssertionReq(reqs []assertionRequirement, seen map[assertionRequirement]struct{}, req assertionRequirement) []assertionRequirement {
	if _, exists := seen[req]; exists {
		return reqs
	}
	seen[req] = struct{}{}
	return append(reqs, req)
}

func resolveProposalExpectedRequirements(prop interaction.Proposal) ([]assertionRequirement, bool) {
	if len(prop.Expected.Assertions) == 0 {
		return nil, false
	}
	defaultCtrl := strings.TrimSpace(prop.Control.ControlID)
	var reqs []assertionRequirement
	seen := map[assertionRequirement]struct{}{}
	for _, exp := range prop.Expected.Assertions {
		kind := strings.ToLower(strings.TrimSpace(exp.Kind))
		if kind == "" {
			return nil, false
		}
		cid := strings.TrimSpace(exp.ControlID)
		if cid == "" && isControlScopedAssertionKind(kind) {
			cid = defaultCtrl
		}
		if isControlScopedAssertionKind(kind) && cid == "" {
			return nil, false
		}
		reqs = appendUniqueAssertionReq(reqs, seen, assertionRequirement{kind: kind, controlID: cid})
	}
	return reqs, len(reqs) > 0
}

func resolveAssertionResultRequirements(a interaction.AssertionResult, prop interaction.Proposal, hasProp bool) ([]assertionRequirement, bool) {
	kind := strings.ToLower(strings.TrimSpace(a.Kind))
	cid := strings.TrimSpace(a.ControlID)
	wantID := strings.TrimSpace(a.ID)
	defaultCtrl := ""
	if hasProp {
		defaultCtrl = strings.TrimSpace(prop.Control.ControlID)
	}

	if kind == "" {
		if !hasProp || wantID == "" {
			return nil, false
		}
		var reqs []assertionRequirement
		seen := map[assertionRequirement]struct{}{}
		matchedAny := false
		for _, exp := range prop.Expected.Assertions {
			if strings.TrimSpace(exp.ID) != wantID {
				continue
			}
			matchedAny = true
			expKind := strings.ToLower(strings.TrimSpace(exp.Kind))
			if expKind == "" {
				return nil, false
			}
			expCID := strings.TrimSpace(exp.ControlID)
			if expCID == "" && isControlScopedAssertionKind(expKind) {
				expCID = defaultCtrl
			}
			if isControlScopedAssertionKind(expKind) && expCID == "" {
				return nil, false
			}
			reqs = appendUniqueAssertionReq(reqs, seen, assertionRequirement{kind: expKind, controlID: expCID})
		}
		if !matchedAny || len(reqs) == 0 {
			return nil, false
		}
		return reqs, true
	}

	if !isControlScopedAssertionKind(kind) {
		return []assertionRequirement{{kind: kind, controlID: cid}}, true
	}
	if cid != "" {
		return []assertionRequirement{{kind: kind, controlID: cid}}, true
	}
	if !hasProp {
		return nil, false
	}

	if wantID != "" {
		var reqs []assertionRequirement
		seen := map[assertionRequirement]struct{}{}
		matchedAny := false
		for _, exp := range prop.Expected.Assertions {
			if strings.TrimSpace(exp.ID) != wantID {
				continue
			}
			matchedAny = true
			expCID := strings.TrimSpace(exp.ControlID)
			if expCID == "" {
				expCID = defaultCtrl
			}
			if expCID == "" {
				return nil, false
			}
			reqs = appendUniqueAssertionReq(reqs, seen, assertionRequirement{kind: kind, controlID: expCID})
		}
		if matchedAny {
			return reqs, len(reqs) > 0
		}
	}

	// 同断言类型在提案中映射到多个控件时绝不降级为空控件，保守要求该类型在提案中涉及的全部控件均通过复验。
	var byKind []assertionRequirement
	seen := map[assertionRequirement]struct{}{}
	matchedByKind := false
	for _, exp := range prop.Expected.Assertions {
		if strings.ToLower(strings.TrimSpace(exp.Kind)) != kind {
			continue
		}
		matchedByKind = true
		expCID := strings.TrimSpace(exp.ControlID)
		if expCID == "" {
			expCID = defaultCtrl
		}
		if expCID == "" {
			return nil, false
		}
		byKind = appendUniqueAssertionReq(byKind, seen, assertionRequirement{kind: kind, controlID: expCID})
	}
	if matchedByKind {
		return byKind, len(byKind) > 0
	}
	if defaultCtrl != "" {
		return []assertionRequirement{{kind: kind, controlID: defaultCtrl}}, true
	}
	return nil, false
}

func resolveRequirementsFromReconciliations(recs []interaction.ReconciliationRecord, prop interaction.Proposal, hasProp bool) ([]assertionRequirement, bool) {
	if len(recs) == 0 {
		return nil, false
	}
	ordered := make([]interaction.ReconciliationRecord, len(recs))
	copy(ordered, recs)
	slices.SortFunc(ordered, func(a, b interaction.ReconciliationRecord) int {
		if a.CheckedAt.After(b.CheckedAt) {
			return -1
		}
		if a.CheckedAt.Before(b.CheckedAt) {
			return 1
		}
		return strings.Compare(b.ReconcileID, a.ReconcileID)
	})
	for _, rec := range ordered {
		if len(rec.Assertions) == 0 {
			continue
		}
		var target []interaction.AssertionResult
		for _, a := range rec.Assertions {
			if !a.Passed {
				target = append(target, a)
			}
		}
		if len(target) == 0 && rec.EffectStatus == interaction.EffectReconciledApplied {
			target = rec.Assertions
		}
		if len(target) == 0 {
			continue
		}
		var reqs []assertionRequirement
		seen := map[assertionRequirement]struct{}{}
		allResolved := true
		for _, a := range target {
			resolved, ok := resolveAssertionResultRequirements(a, prop, hasProp)
			if !ok || len(resolved) == 0 {
				allResolved = false
				break
			}
			for _, r := range resolved {
				reqs = appendUniqueAssertionReq(reqs, seen, r)
			}
		}
		if allResolved && len(reqs) > 0 {
			return reqs, true
		}
	}
	return nil, false
}

func requiredAssertionsForMismatch(mismatch interaction.Receipt, proposalsByID map[string]interaction.Proposal) mismatchRequirementSet {
	missingGrant := strings.TrimSpace(mismatch.GrantID) == ""
	prop, hasProp := proposalsByID[mismatch.ProposalID]

	var target []interaction.AssertionResult
	for _, a := range mismatch.Assertions {
		if !a.Passed {
			target = append(target, a)
		}
	}
	if len(target) == 0 && len(mismatch.Assertions) > 0 {
		target = mismatch.Assertions
	}

	if len(target) > 0 {
		var reqs []assertionRequirement
		seen := map[assertionRequirement]struct{}{}
		allResolved := true
		for _, a := range target {
			resolved, ok := resolveAssertionResultRequirements(a, prop, hasProp)
			if !ok || len(resolved) == 0 {
				allResolved = false
				break
			}
			for _, r := range resolved {
				reqs = appendUniqueAssertionReq(reqs, seen, r)
			}
		}
		if allResolved && len(reqs) > 0 {
			return mismatchRequirementSet{
				reqs:         reqs,
				missingGrant: missingGrant,
			}
		}
		if hasProp {
			if propReqs, ok := resolveProposalExpectedRequirements(prop); ok {
				for _, r := range propReqs {
					reqs = appendUniqueAssertionReq(reqs, seen, r)
				}
				return mismatchRequirementSet{
					reqs:         reqs,
					missingGrant: missingGrant,
				}
			}
		}
		if recReqs, ok := resolveRequirementsFromReconciliations(mismatch.Reconciliations, prop, hasProp); ok {
			return mismatchRequirementSet{
				reqs:         recReqs,
				missingGrant: missingGrant,
			}
		}
		return mismatchRequirementSet{
			missingEvidence: true,
			missingGrant:    missingGrant,
		}
	}

	if hasProp {
		if propReqs, ok := resolveProposalExpectedRequirements(prop); ok {
			return mismatchRequirementSet{
				reqs:         propReqs,
				missingGrant: missingGrant,
			}
		}
	}
	if recReqs, ok := resolveRequirementsFromReconciliations(mismatch.Reconciliations, prop, hasProp); ok {
		return mismatchRequirementSet{
			reqs:         recReqs,
			missingGrant: missingGrant,
		}
	}
	return mismatchRequirementSet{
		missingEvidence: true,
		missingGrant:    missingGrant,
	}
}

func formatAssertionRequirements(reqs []assertionRequirement) string {
	if len(reqs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(reqs))
	for _, r := range reqs {
		if r.controlID != "" {
			parts = append(parts, fmt.Sprintf("%s(%s)", r.kind, r.controlID))
		} else {
			parts = append(parts, r.kind)
		}
	}
	return strings.Join(parts, "、")
}

func formatDeliveryMismatchReason(sel deliveryVerificationSelection) string {
	baseReason := strings.TrimSpace(sel.receipt.ErrorMessage)
	switch {
	case sel.missingEvidence:
		detail := "缺少原失配断言证据，无法从失配回执及关联提案还原失败控件与断言要求，已拒绝由其他控件或无关断言覆盖失配。恢复途径：请先对该失配回执执行只读核对（Reconcile）补齐具体断言证据后再新授权复验；若原提案与断言证据均已缺失，请撤回当前版本并生成新版本交付后重新核验。"
		if sel.unresolvedCount > 1 {
			detail = fmt.Sprintf("%s（尚有 %d 条未解除失配回执：%s）", detail, sel.unresolvedCount, strings.Join(sel.unresolvedReceiptIDs, ", "))
		}
		if baseReason != "" {
			return fmt.Sprintf("%s（原记录：%s）", detail, baseReason)
		}
		return detail
	case sel.missingGrant:
		detail := "缺少原失配授权标识（grant_id），无法确认新旧授权隔离，已拒绝覆盖失配。恢复途径：请撤回当前版本并生成新版本交付后重新核验。"
		if sel.unresolvedCount > 1 {
			detail = fmt.Sprintf("%s（尚有 %d 条未解除失配回执：%s）", detail, sel.unresolvedCount, strings.Join(sel.unresolvedReceiptIDs, ", "))
		}
		if baseReason != "" {
			return fmt.Sprintf("%s（原记录：%s）", detail, baseReason)
		}
		return detail
	case sel.unresolvedCount > 1:
		reqDesc := formatAssertionRequirements(sel.unresolvedReqs)
		if baseReason == "" {
			baseReason = "外部验证证据与原交付预期不一致，已停止后续动作。"
		}
		if reqDesc != "" {
			return fmt.Sprintf("%s（尚有 %d 条未解除失配回执：%s；待新授权复核要求：%s）",
				baseReason, sel.unresolvedCount, strings.Join(sel.unresolvedReceiptIDs, ", "), reqDesc)
		}
		return fmt.Sprintf("%s（尚有 %d 条未解除失配回执：%s）",
			baseReason, sel.unresolvedCount, strings.Join(sel.unresolvedReceiptIDs, ", "))
	default:
		if baseReason == "" {
			return "外部验证证据与原交付预期不一致，已停止后续动作。"
		}
		return baseReason
	}
}

func receiptTimeCompare(a, b interaction.Receipt) int {
	if receiptTimeAfter(a, b) {
		return 1
	}
	if receiptTimeAfter(b, a) {
		return -1
	}
	return 0
}

type trackedDeliveryMismatch struct {
	receipt        interaction.Receipt
	reqSet         mismatchRequirementSet
	grantSatisfied map[string][]bool
	resolved       bool
	resolvedBy     interaction.Receipt
}

// deliveryMismatchEvaluator 按同一交付版本的确定性时间顺序追踪所有未解除的失配回执：
// 1. 后续不同的失配不会覆盖先前尚未解除的失配要求；
// 2. 已触发失配的授权自失配时刻起不再具备解除任何失配的资格；
// 3. 每个失配回执仅能被晚于它的某个未污染新授权通过真实断言全部复核后逐一解除。
type deliveryMismatchEvaluator struct {
	latestRec            interaction.Receipt
	hasLatest            bool
	mismatches           []*trackedDeliveryMismatch
	firstMismatchByGrant map[string]interaction.Receipt
}

func newDeliveryMismatchEvaluator() *deliveryMismatchEvaluator {
	return &deliveryMismatchEvaluator{
		firstMismatchByGrant: map[string]interaction.Receipt{},
	}
}

func (e *deliveryMismatchEvaluator) observeLatest(r interaction.Receipt) {
	if !e.hasLatest || receiptTimeAfter(r, e.latestRec) {
		e.latestRec = r
		e.hasLatest = true
	}
}

func (e *deliveryMismatchEvaluator) addMismatch(m interaction.Receipt, proposalsByID map[string]interaction.Proposal) {
	e.observeLatest(m)
	if m.GrantID != "" {
		if existing, ok := e.firstMismatchByGrant[m.GrantID]; !ok || receiptTimeAfter(existing, m) {
			e.firstMismatchByGrant[m.GrantID] = m
		}
	}
	e.mismatches = append(e.mismatches, &trackedDeliveryMismatch{
		receipt: m,
		reqSet:  requiredAssertionsForMismatch(m, proposalsByID),
	})
}

func (e *deliveryMismatchEvaluator) isGrantTaintedAt(grantID string, at interaction.Receipt) bool {
	if grantID == "" {
		return true
	}
	firstMis, ok := e.firstMismatchByGrant[grantID]
	if !ok {
		return false
	}
	// 仅严格早于该授权首次触发失配时刻的回执视为未受该次失配污染。
	return !receiptTimeAfter(firstMis, at)
}

func (e *deliveryMismatchEvaluator) applyCandidate(c interaction.Receipt) {
	if len(e.mismatches) == 0 {
		return
	}
	if c.Status != interaction.ReceiptSucceeded {
		return
	}
	if c.EffectStatus != interaction.EffectConfirmed &&
		c.EffectStatus != interaction.EffectReconciledApplied {
		return
	}
	if c.GrantID == "" || !allReceiptAssertionsPassed(c.Assertions) {
		return
	}
	if e.isGrantTaintedAt(c.GrantID, c) {
		return
	}

	for _, tm := range e.mismatches {
		if !receiptTimeAfter(c, tm.receipt) {
			continue
		}
		if tm.reqSet.missingGrant || tm.reqSet.missingEvidence || len(tm.reqSet.reqs) == 0 {
			continue
		}
		if tm.receipt.GrantID == "" || c.GrantID == tm.receipt.GrantID {
			continue
		}
		if tm.grantSatisfied == nil {
			tm.grantSatisfied = map[string][]bool{}
		}
		sat := tm.grantSatisfied[c.GrantID]
		if len(sat) != len(tm.reqSet.reqs) {
			sat = make([]bool, len(tm.reqSet.reqs))
			tm.grantSatisfied[c.GrantID] = sat
		}
		allDone := true
		for i, req := range tm.reqSet.reqs {
			if !sat[i] {
				for _, got := range c.Assertions {
					if assertionSatisfiesRequirement(got, req) {
						sat[i] = true
						break
					}
				}
			}
			if !sat[i] {
				allDone = false
			}
		}
		if allDone {
			if !tm.resolved || receiptTimeAfter(c, tm.resolvedBy) {
				tm.resolved = true
				tm.resolvedBy = c
			}
		}
	}
}

func (e *deliveryMismatchEvaluator) finalize() deliveryVerificationSelection {
	if len(e.mismatches) == 0 {
		return deliveryVerificationSelection{receipt: e.latestRec, hasReceipt: e.hasLatest}
	}
	slices.SortFunc(e.mismatches, func(a, b *trackedDeliveryMismatch) int {
		return receiptTimeCompare(a.receipt, b.receipt)
	})

	var (
		unresolved           []*trackedDeliveryMismatch
		missingEvidence      bool
		missingGrant         bool
		unresolvedReqs       []assertionRequirement
		unresolvedReqSeen    = map[assertionRequirement]struct{}{}
		unresolvedReceiptIDs []string
		latestVerified       interaction.Receipt
		hasVerified          bool
	)
	for _, tm := range e.mismatches {
		if !tm.resolved {
			unresolved = append(unresolved, tm)
			if tm.reqSet.missingEvidence {
				missingEvidence = true
			}
			if tm.reqSet.missingGrant {
				missingGrant = true
			}
			for _, req := range tm.reqSet.reqs {
				unresolvedReqs = appendUniqueAssertionReq(unresolvedReqs, unresolvedReqSeen, req)
			}
			unresolvedReceiptIDs = append(unresolvedReceiptIDs, tm.receipt.ReceiptID)
			continue
		}
		if !hasVerified || receiptTimeAfter(tm.resolvedBy, latestVerified) {
			latestVerified = tm.resolvedBy
			hasVerified = true
		}
	}

	if len(unresolved) > 0 {
		selected := unresolved[len(unresolved)-1]
		return deliveryVerificationSelection{
			receipt:              selected.receipt,
			hasReceipt:           true,
			unresolvedCount:      len(unresolved),
			missingEvidence:      missingEvidence,
			missingGrant:         missingGrant,
			unresolvedReqs:       unresolvedReqs,
			unresolvedReceiptIDs: unresolvedReceiptIDs,
		}
	}

	if e.hasLatest && receiptTimeAfter(e.latestRec, latestVerified) &&
		!e.isGrantTaintedAt(e.latestRec.GrantID, e.latestRec) &&
		(e.latestRec.Status == interaction.ReceiptRunning || e.latestRec.NeedsReconcile) {
		return deliveryVerificationSelection{receipt: e.latestRec, hasReceipt: true}
	}
	return deliveryVerificationSelection{receipt: latestVerified, hasReceipt: true}
}

func selectDeliveryVerificationSelection(group []interaction.Receipt, proposalsByID map[string]interaction.Proposal) deliveryVerificationSelection {
	if len(group) == 0 {
		return deliveryVerificationSelection{}
	}
	ordered := make([]interaction.Receipt, len(group))
	copy(ordered, group)
	slices.SortFunc(ordered, receiptTimeCompare)

	ev := newDeliveryMismatchEvaluator()
	for _, r := range ordered {
		if r.EffectStatus == interaction.EffectVerificationMismatch {
			ev.addMismatch(r, proposalsByID)
		} else {
			ev.observeLatest(r)
		}
	}
	if len(ev.mismatches) == 0 {
		return ev.finalize()
	}
	for _, r := range ordered {
		ev.applyCandidate(r)
	}
	return ev.finalize()
}

func fromInteractionDeliveryBinding(b *interaction.DeliveryBinding) *uiprotocol.InteractionDeliveryBinding {
	if b == nil {
		return nil
	}
	return &uiprotocol.InteractionDeliveryBinding{
		Mode:            string(b.Mode),
		DeliveryID:      b.DeliveryID,
		DeliveryVersion: b.DeliveryVersion,
		DeliveryKind:    b.DeliveryKind,
		SuiteID:         b.SuiteID,
		SuiteRevision:   b.SuiteRevision,
		GoalID:          b.GoalID,
		WorkspaceID:     b.WorkspaceID,
		TaskID:          b.TaskID,
		SourceRunID:     b.SourceRunID,
		CandidateID:     b.CandidateID,
		ApplyID:         b.ApplyID,
		ContentDigest:   b.ContentDigest,
		PatchDigest:     b.PatchDigest,
		VerifierDigest:  b.VerifierDigest,
		PreviewDigest:   b.PreviewDigest,
		PreviewPath:     b.PreviewPath,
		PreviewURL:      b.PreviewURL,
		SourceRevision:  b.SourceRevision,
		Store:           b.Store,
		PracticeWindow:  b.PracticeWindow,
		Summary:         b.Summary,
	}
}
