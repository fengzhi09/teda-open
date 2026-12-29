package suiterun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/goalbook"
	"teda/internal/presales"
)

func answerAndContinuePresales(
	ctx context.Context,
	st *goalbook.Store,
	ans PresalesAnswerInput,
	continueCmdID string,
	opts PresalesOptions,
	provider PresalesDepsProvider,
) (goalbook.Goal, *Outcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if st == nil || strings.TrimSpace(ans.GoalID) == "" || strings.TrimSpace(ans.QuestionID) == "" || strings.TrimSpace(ans.CommandID) == "" {
		return goalbook.Goal{}, nil, fmt.Errorf("%w: store, goal_id, question_id and command_id are required", goalbook.ErrInvalidInput)
	}
	before, err := st.GetGoal(ans.GoalID)
	if err != nil {
		return goalbook.Goal{}, nil, err
	}
	var pendingKind goalbook.QuestionKind
	var pendingSubject string
	if before.PendingQuestion != nil && before.PendingQuestion.ID == ans.QuestionID {
		pendingKind = before.PendingQuestion.Kind
		pendingSubject = before.PendingQuestion.Subject
		if err := validatePresalesAnswer(before.PendingQuestion, ans); err != nil {
			return goalbook.Goal{}, nil, err
		}
	}

	answered, _, err := st.Answer(ctx, goalbook.AnswerInput{
		CommandMeta: goalbook.CommandMeta{
			CommandID:        strings.TrimSpace(ans.CommandID),
			ExpectedRevision: ans.ExpectedRevision,
		},
		GoalID:               strings.TrimSpace(ans.GoalID),
		QuestionID:           strings.TrimSpace(ans.QuestionID),
		ExpectedGoalRevision: ans.ExpectedGoalRevision,
		QuestionRevision:     ans.QuestionRevision,
		Actor:                strings.TrimSpace(ans.Actor),
		SelectedIDs:          slices.Clone(ans.SelectedIDs),
		UseCustom:            ans.UseCustom,
		CustomText:           ans.CustomText,
		Text:                 ans.Text,
		Skipped:              ans.Skipped,
		ScoreValue:           ans.ScoreValue,
		ScoreComment:         ans.ScoreComment,
		Canceled:             ans.Canceled,
	})
	if err != nil {
		return goalbook.Goal{}, nil, err
	}

	// 若是重放刚答完的问题，从历史回补题型与主题。
	if pendingKind == "" {
		if q, ok := findLast(answered.QuestionHistory, func(q goalbook.Question) bool { return q.ID == ans.QuestionID }); ok {
			pendingKind = q.Kind
			pendingSubject = q.Subject
		}
	}

	// 取消提问或回答评分题后绝不自动重跑、绝不自动发送或下单。
	if ans.Canceled || pendingKind == goalbook.QuestionScore || pendingSubject == PresalesScoreSubject {
		return answered, nil, nil
	}
	continueCmdID = strings.TrimSpace(continueCmdID)
	if continueCmdID == "" || provider == nil || !IsPresalesClarifySubject(pendingSubject) {
		return answered, nil, nil
	}

	outcome, runErr := RunPresalesWithOptions(ctx, st, answered, continueCmdID, opts, provider)
	latest, getErr := st.GetGoal(answered.ID)
	if getErr != nil {
		return answered, &outcome, runErr
	}
	return latest, &outcome, runErr
}

func reopenPresalesGoal(ctx context.Context, st *goalbook.Store, in PresalesReopenInput) (goalbook.Goal, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmdID := strings.TrimSpace(in.CommandID)
	goalID := strings.TrimSpace(in.GoalID)
	if st == nil || goalID == "" || cmdID == "" {
		return goalbook.Goal{}, fmt.Errorf("%w: store, goal_id and command_id are required", goalbook.ErrInvalidInput)
	}
	unlock, err := acquirePresalesGoalLock(ctx, st.Dir()+"\x00"+goalID)
	if err != nil {
		return goalbook.Goal{}, err
	}
	defer unlock()

	g, err := st.GetGoal(goalID)
	if err != nil {
		return goalbook.Goal{}, err
	}
	if in.ExpectedRevision > 0 && g.Revision != in.ExpectedRevision {
		return goalbook.Goal{}, fmt.Errorf("%w: goal %q expected revision %d, current %d", goalbook.ErrConflict, g.ID, in.ExpectedRevision, g.Revision)
	}
	if g.Status == goalbook.GoalCanceled {
		return goalbook.Goal{}, fmt.Errorf("%w: 已取消的目标不能重开", goalbook.ErrGoalCanceled)
	}
	if g.Status == goalbook.GoalPaused {
		return goalbook.Goal{}, fmt.Errorf("%w: 已暂停的目标请先恢复", goalbook.ErrGoalPaused)
	}

	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "客服在原目标重开，准备按最新条件重新核实与起草"
	}

	// 1. 若原目标处于 completed 或 draft，恢复为 active，保留原目标 ID 与全部历史。
	if g.Status == goalbook.GoalCompleted || g.Status == goalbook.GoalDraft {
		reopened, _, err := st.ReopenGoal(goalbook.TransitionInput{
			CommandMeta: goalbook.CommandMeta{CommandID: cmdID + ":reopen", ExpectedRevision: g.Revision},
			GoalID:      g.ID,
			Reason:      reason,
		})
		if err != nil {
			return goalbook.Goal{}, err
		}
		g = reopened
	}

	// 2. 若仍有挂起未答的旧评分题，先取消该评分题避免阻塞新一轮条件提问或运行（已答评分永久保留）。
	if g.PendingQuestion != nil && (g.PendingQuestion.Kind == goalbook.QuestionScore || g.PendingQuestion.Subject == PresalesScoreSubject) {
		canceled, _, err := st.CancelQuestion(goalbook.CancelQuestionInput{
			CommandMeta: goalbook.CommandMeta{CommandID: cmdID + ":cancel-score", ExpectedRevision: g.Revision},
			GoalID:      g.ID,
			QuestionID:  g.PendingQuestion.ID,
			Reason:      reason,
		})
		if err != nil {
			return goalbook.Goal{}, err
		}
		g = canceled
	}

	// 3. 如需撤回当前待审旧稿，标记为 withdrawn 并保留原交付版本与证据。
	if in.WithdrawActiveDraft {
		for i, d := range g.Deliveries {
			if d.Kind != "presales_draft" || (d.Status != goalbook.DeliveryReady && d.Status != goalbook.DeliveryDraft) {
				continue
			}
			withdrawn, _, err := st.WithdrawDelivery(goalbook.WithdrawDeliveryInput{
				CommandMeta: goalbook.CommandMeta{CommandID: fmt.Sprintf("%s:withdraw:%d", cmdID, i), ExpectedRevision: g.Revision},
				GoalID:      g.ID,
				DeliveryID:  d.ID,
				Reason:      reason,
			})
			if err != nil {
				return goalbook.Goal{}, err
			}
			g = withdrawn
		}
	}

	// 4. 若提供了新的顾客需求或硬性约束，更新原目标（递增 SpecRevision，自动令旧条件失效）。
	if in.Objective != nil || in.ReplaceConstraints || len(in.Constraints) > 0 {
		upd := goalbook.UpdateGoalInput{
			CommandMeta:       goalbook.CommandMeta{CommandID: cmdID + ":update", ExpectedRevision: g.Revision},
			GoalID:            g.ID,
			Objective:         in.Objective,
			Constraints:       slices.Clone(in.Constraints),
			ReplaceConstraint: in.ReplaceConstraints,
			AppendNote:        "原目标重开：" + reason,
			Author:            "presales",
		}
		updated, _, err := st.UpdateGoal(upd)
		if err != nil {
			return goalbook.Goal{}, err
		}
		g = updated
	}

	return g, nil
}

func formatInactivePresalesDeliverySummary(dlv goalbook.Delivery) string {
	if dlv.Status == goalbook.DeliveryWithdrawn {
		if reason := goalbook.DeliveryWithdrawnReason(dlv); reason != "" {
			return fmt.Sprintf("草稿 %s v%d 已撤回（不自动回退更早版本），不可沿用：%s", dlv.ID, dlv.Version, reason)
		}
		return fmt.Sprintf("草稿 %s v%d 已撤回（不自动回退更早版本），不可沿用。", dlv.ID, dlv.Version)
	}
	return fmt.Sprintf("草稿 %s v%d 当前状态为 %s，不可沿用。", dlv.ID, dlv.Version, dlv.Status)
}

func verifyPresalesDelivery(
	ctx context.Context,
	st *goalbook.Store,
	in PresalesVerifyDeliveryInput,
	provider PresalesDepsProvider,
) (PresalesDeliveryCheckResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmdID := strings.TrimSpace(in.CommandID)
	goalID := strings.TrimSpace(in.GoalID)
	if st == nil || goalID == "" || (!in.ReadOnly && cmdID == "") || provider == nil {
		return PresalesDeliveryCheckResult{}, fmt.Errorf("%w: store, goal_id, command_id and provider are required", goalbook.ErrInvalidInput)
	}
	if err := in.Scope.Validate(); err != nil {
		return PresalesDeliveryCheckResult{}, err
	}

	if !in.ReadOnly {
		unlock, err := acquirePresalesGoalLock(ctx, st.Dir()+"\x00"+goalID)
		if err != nil {
			return PresalesDeliveryCheckResult{}, err
		}
		defer unlock()
	}

	g, err := st.GetGoal(goalID)
	if err != nil {
		return PresalesDeliveryCheckResult{}, err
	}
	wantDeliveryID := strings.TrimSpace(in.DeliveryID)
	if in.ExpectedRevision > 0 && g.Revision != in.ExpectedRevision {
		// 若同 command_id 此前已完成撤回导致目标修订递增，则按原撤回结果幂等回放，避免重试误报冲突。
		if !in.ReadOnly && cmdID != "" {
			if rec, recErr := st.GetReceipt(cmdID + ":withdraw"); recErr == nil &&
				rec.Operation == "withdraw_delivery" &&
				rec.TargetID == g.ID &&
				(wantDeliveryID == "" || rec.ResultID == wantDeliveryID) {
				if dlv, ok := locatePresalesDelivery(g, rec.ResultID); ok && dlv.Status == goalbook.DeliveryWithdrawn {
					return PresalesDeliveryCheckResult{
						GoalID:          g.ID,
						DeliveryID:      dlv.ID,
						DeliveryVersion: dlv.Version,
						Valid:           false,
						Withdrawn:       true,
						PriorRevision:   dlv.SourceRevision,
						Summary:         formatInactivePresalesDeliverySummary(dlv),
						Revision:        g.Revision,
					}, nil
				}
			}
		}
		return PresalesDeliveryCheckResult{}, fmt.Errorf("%w: goal %q expected revision %d, current %d", goalbook.ErrConflict, g.ID, in.ExpectedRevision, g.Revision)
	}

	dlv, ok := locatePresalesDelivery(g, wantDeliveryID)
	if !ok {
		return PresalesDeliveryCheckResult{}, fmt.Errorf("%w: 未找到待复核的客服草稿交付", goalbook.ErrNotFound)
	}
	if wantDeliveryID != "" && dlv.Kind == "presales_draft" {
		if latest, hasLatest := locatePresalesDelivery(g, ""); hasLatest && latest.ID != dlv.ID {
			if latest.Status == goalbook.DeliveryWithdrawn {
				summary := fmt.Sprintf("最新草稿 %s v%d 已撤回（不自动回退更早版本），旧版草稿 %s v%d 不可沿用。", latest.ID, latest.Version, dlv.ID, dlv.Version)
				if reason := goalbook.DeliveryWithdrawnReason(latest); reason != "" {
					summary = fmt.Sprintf("最新草稿 %s v%d 已撤回（不自动回退更早版本），旧版草稿 %s v%d 不可沿用：%s", latest.ID, latest.Version, dlv.ID, dlv.Version, reason)
				}
				return PresalesDeliveryCheckResult{
					GoalID:          g.ID,
					DeliveryID:      latest.ID,
					DeliveryVersion: latest.Version,
					Valid:           false,
					Withdrawn:       true,
					PriorRevision:   latest.SourceRevision,
					Summary:         summary,
					Revision:        g.Revision,
				}, nil
			}
			summary := fmt.Sprintf("草稿 %s v%d 已过时，当前最新草稿为 %s v%d，不可沿用旧版。", dlv.ID, dlv.Version, latest.ID, latest.Version)
			if dlv.Status == goalbook.DeliveryWithdrawn {
				summary = formatInactivePresalesDeliverySummary(dlv)
			}
			return PresalesDeliveryCheckResult{
				GoalID:          g.ID,
				DeliveryID:      dlv.ID,
				DeliveryVersion: dlv.Version,
				Valid:           false,
				Withdrawn:       dlv.Status == goalbook.DeliveryWithdrawn,
				PriorRevision:   dlv.SourceRevision,
				Summary:         summary,
				Revision:        g.Revision,
			}, nil
		}
	}
	res := PresalesDeliveryCheckResult{
		GoalID:          g.ID,
		DeliveryID:      dlv.ID,
		DeliveryVersion: dlv.Version,
		PriorRevision:   dlv.SourceRevision,
		Revision:        g.Revision,
	}
	if dlv.Status != goalbook.DeliveryReady && dlv.Status != goalbook.DeliveryDraft {
		res.Valid = false
		res.Withdrawn = dlv.Status == goalbook.DeliveryWithdrawn
		res.Summary = formatInactivePresalesDeliverySummary(dlv)
		return res, nil
	}

	failVerify := func(reason presales.Reason, withdrawSummary, readOnlySummary string, conflicts []presales.Conflict, curRev string) (PresalesDeliveryCheckResult, error) {
		res.Valid = false
		res.Reason = reason
		res.Conflicts = conflicts
		res.CurrentRevision = curRev
		if in.ReadOnly {
			res.Withdrawn = false
			res.Summary = readOnlySummary
			if strings.TrimSpace(res.Summary) == "" {
				res.Summary = withdrawSummary
			}
			res.Revision = g.Revision
			return res, nil
		}
		res.Summary = withdrawSummary
		withdrawn, _, wErr := st.WithdrawDelivery(goalbook.WithdrawDeliveryInput{
			CommandMeta: goalbook.CommandMeta{CommandID: cmdID + ":withdraw", ExpectedRevision: g.Revision},
			GoalID:      g.ID,
			DeliveryID:  dlv.ID,
			Reason:      withdrawSummary,
		})
		if wErr != nil {
			return res, wErr
		}
		res.Withdrawn = true
		res.Revision = withdrawn.Revision
		return res, nil
	}

	deps, closeFn, err := provider(ctx)
	if err != nil {
		reason := classifyVerifyErr(err)
		withdrawSummary := fmt.Sprintf("交付复核失败（%s），已撤回旧草稿：%v", reason, err)
		readOnlySummary := fmt.Sprintf("交付只读复核未通过（%s），当前草稿已失效不可继续使用：%v", reason, err)
		return failVerify(reason, withdrawSummary, readOnlySummary, []presales.Conflict{{Kind: string(reason), Detail: err.Error()}}, "")
	}
	if closeFn != nil {
		defer closeFn()
	}
	if _, err := resolveAuthorizedScope(&in.Scope, deps); err != nil {
		withdrawSummary := "授权模式冲突，禁止拿演示替代正式店铺，已撤回旧草稿：" + err.Error()
		readOnlySummary := "授权模式冲突，禁止拿演示替代正式店铺，当前草稿不可继续使用：" + err.Error()
		return failVerify(presales.ReasonScopeMismatch, withdrawSummary, readOnlySummary, []presales.Conflict{{Kind: string(presales.ReasonScopeMismatch), Detail: err.Error()}}, "")
	}

	manifest, hasManifest := parseDeliveryManifest(dlv)
	if !hasManifest {
		detail := "草稿缺少可核验的来源清单（店铺/团队/商品事实），不可继续使用"
		return failVerify(
			presales.ReasonScopeMismatch,
			"草稿缺少可核验来源清单，已撤回旧草稿："+detail,
			"草稿缺少可核验来源清单，当前草稿不可继续使用："+detail,
			[]presales.Conflict{{Kind: string(presales.ReasonScopeMismatch), Detail: detail}},
			"",
		)
	}
	if manifest.Synthetic != in.Scope.SyntheticDemo {
		if manifest.Synthetic {
			detail := "合成演示草稿不可在正式单店模式下沿用"
			return failVerify(
				presales.ReasonSyntheticDisallowed,
				"演示草稿与当前正式单店授权不符，已撤回："+detail,
				"演示草稿与当前正式单店授权不符，不可继续使用："+detail,
				[]presales.Conflict{{Kind: string(presales.ReasonSyntheticDisallowed), Detail: detail}},
				"",
			)
		}
		detail := "正式单店草稿不可在合成演示模式下沿用"
		return failVerify(
			presales.ReasonScopeMismatch,
			"正式店铺草稿与当前演示模式不符，已撤回："+detail,
			"正式店铺草稿与当前演示模式不符，不可继续使用："+detail,
			[]presales.Conflict{{Kind: "cross_store", Detail: detail}},
			"",
		)
	}
	if strings.TrimSpace(manifest.Store) == "" || strings.TrimSpace(manifest.Team) == "" ||
		manifest.Store != in.Scope.Store || manifest.Team != in.Scope.Team {
		detail := fmt.Sprintf("旧草稿绑定店铺 %s/团队 %s 与当前授权 %s/%s 不符", manifest.Store, manifest.Team, in.Scope.Store, in.Scope.Team)
		return failVerify(
			presales.ReasonScopeMismatch,
			"跨店或跨团队草稿不可沿用，已撤回："+detail,
			"跨店或跨团队草稿不可继续使用："+detail,
			[]presales.Conflict{{Kind: "cross_store", Detail: detail}},
			"",
		)
	}

	if err := verifyPresalesStockRefreshTrace(manifest, dlv.InvocationID); err != nil {
		detail := err.Error()
		return failVerify(presales.ReasonSourceInvalid, "已撤回旧草稿："+detail, detail,
			[]presales.Conflict{{Kind: "stock_refresh_trace", Detail: detail}}, "")
	}

	now := time.Now()
	if deps.Now != nil {
		now = deps.Now()
	}
	query := presales.Query{
		Scope: presales.Scope{
			InvocationID: dlv.InvocationID,
			GoalRevision: strconv.FormatUint(g.Revision, 10),
			Suite:        deps.Suite,
			Store:        in.Scope.Store,
			Team:         in.Scope.Team,
			Brands:       slices.Clone(in.Scope.Brands),
			At:           now,
		},
		Purpose: presales.PurposeReview,
	}
	if manifest.Fit != nil {
		query.Styles = slices.Clone(manifest.Fit.Styles)
		if !in.Scope.SyntheticDemo {
			deps.Source = presales.RestrictStoreStyles(deps.Source, query.Styles)
		}
		query.Currency, query.Occasion = manifest.Currency, manifest.Occasion
	}
	snap, err := deps.Source.Query(ctx, query)
	if err != nil {
		reason := classifyVerifyErr(err)
		withdrawSummary := fmt.Sprintf("交付前实时查验失败（%s），旧草稿已撤回：%v", reason, err)
		readOnlySummary := fmt.Sprintf("交付前只读实时查验未通过（%s），当前草稿已失效不可继续使用：%v", reason, err)
		return failVerify(reason, withdrawSummary, readOnlySummary, []presales.Conflict{{Kind: string(reason), Detail: err.Error()}}, "")
	}

	if snap.Synthetic && !in.Scope.SyntheticDemo {
		detail := "正式店铺复核收到合成演示数据，禁止继续使用旧草稿"
		return failVerify(presales.ReasonSyntheticDisallowed, detail, detail, []presales.Conflict{{Kind: string(presales.ReasonSyntheticDisallowed), Detail: detail}}, snap.Revision)
	}
	if snap.Store != in.Scope.Store || snap.Team != in.Scope.Team {
		detail := fmt.Sprintf("数据源返回店铺 %s/团队 %s 与授权 %s/%s 不符", snap.Store, snap.Team, in.Scope.Store, in.Scope.Team)
		return failVerify(presales.ReasonScopeMismatch, detail, detail, []presales.Conflict{{Kind: "cross_store", Detail: detail}}, snap.Revision)
	}
	if snap.ExpiresAt != nil && !snap.ExpiresAt.IsZero() && !now.Before(*snap.ExpiresAt) {
		detail := fmt.Sprintf("店铺 %s 资料修订 %s 已过期", snap.Store, snap.Revision)
		return failVerify(
			presales.ReasonSourceExpired,
			detail+"，旧草稿已撤回。",
			detail+"，当前草稿已失效不可继续使用。",
			[]presales.Conflict{{Kind: "expired", Detail: detail}},
			snap.Revision,
		)
	}

	var conflicts []presales.Conflict
	var primaryReason presales.Reason
	recordConflict := func(reason presales.Reason, c presales.Conflict) {
		if primaryReason == "" {
			primaryReason = reason
		}
		conflicts = append(conflicts, c)
	}

	priorRev := strings.TrimSpace(dlv.SourceRevision)
	if priorRev == "" && hasManifest {
		priorRev = strings.TrimSpace(manifest.SourceRevision)
	}
	if priorRev != "" && strings.TrimSpace(snap.Revision) != priorRev {
		recordConflict(presales.ReasonRevisionDrifted, presales.Conflict{
			Kind:   "revision_drifted",
			Detail: fmt.Sprintf("资料修订已从 %s 变为 %s", priorRev, snap.Revision),
		})
	}
	priorDig := strings.TrimSpace(dlv.SourceDigest)
	if priorDig == "" && hasManifest {
		priorDig = strings.TrimSpace(manifest.SourceDigest)
	}
	if priorDig != "" && strings.TrimSpace(snap.SourceDigest) != "" && strings.TrimSpace(snap.SourceDigest) != priorDig {
		recordConflict(presales.ReasonRevisionDrifted, presales.Conflict{
			Kind:   "revision_drifted",
			Detail: "资料源摘要已变化",
		})
	}
	if strings.TrimSpace(snap.TeamRule) == "" {
		recordConflict(presales.ReasonTeamRuleMissing, presales.Conflict{
			Kind:   string(presales.ReasonTeamRuleMissing),
			Detail: "当前缺少客服组话术原则",
		})
	} else if hasManifest && strings.TrimSpace(manifest.TeamRule) != "" && strings.TrimSpace(snap.TeamRule) != strings.TrimSpace(manifest.TeamRule) {
		recordConflict(presales.ReasonFactsChanged, presales.Conflict{
			Kind:   "team_rule_changed",
			Detail: "客服组话术原则已变化",
		})
	}

	if manifest.Fit != nil {
		req := presales.Request{
			Store: in.Scope.Store, Team: in.Scope.Team, Brands: slices.Clone(in.Scope.Brands), Fit: manifest.Fit,
			Currency: manifest.Currency, BudgetFen: manifest.BudgetFen, Limit: manifest.Limit,
			Occasion: manifest.Occasion, StrictOccasion: manifest.Occasion != "",
			Preferences: manifest.Preferences, Constraints: manifest.Constraints,
		}
		if err := presales.CheckFitDraft(req, snap, manifest.FitProof, dlv.Draft); err != nil {
			recordConflict(presales.ReasonFactsChanged, presales.Conflict{Kind: "fit_facts_changed", Detail: err.Error()})
		}
	}

	if hasManifest {
		bySKU := make(map[string]presales.Product, len(snap.Products))
		for _, p := range snap.Products {
			if p.Store == in.Scope.Store && p.OnSale {
				bySKU[p.SKU] = p
			}
		}
		guides := make(map[string]presales.Guide, len(snap.Guides))
		for _, gd := range snap.Guides {
			guides[gd.ID] = gd
		}
		for _, item := range manifest.Items {
			cur, exists := bySKU[item.SKU]
			if !exists {
				recordConflict(presales.ReasonFactsChanged, presales.Conflict{
					Kind: "not_on_sale", SKU: item.SKU, Receipt: item.Receipt,
					Detail: fmt.Sprintf("已推荐款 %s (%s) 已下架或不在本店在售名录", item.Name, item.SKU),
				})
				continue
			}
			if cur.PriceFen == nil {
				recordConflict(presales.ReasonMissingPrice, presales.Conflict{
					Kind: "missing_price", SKU: item.SKU, Receipt: cur.Receipt,
					Detail: fmt.Sprintf("款式 %s 当前价格未知，须重新核实", item.SKU),
				})
			} else if *cur.PriceFen != item.PriceFen || cur.Currency != item.Currency {
				recordConflict(presales.ReasonFactsChanged, presales.Conflict{
					Kind: "price_changed", SKU: item.SKU, Receipt: cur.Receipt,
					Detail: fmt.Sprintf("款式 %s 现价由 %s 变为 %s", item.SKU, FormatMoneyFen(item.Currency, item.PriceFen), FormatMoneyFen(cur.Currency, *cur.PriceFen)),
				})
			}
			if cur.Stock == nil {
				recordConflict(presales.ReasonMissingStock, presales.Conflict{
					Kind: "missing_stock", SKU: item.SKU, Receipt: cur.Receipt,
					Detail: fmt.Sprintf("款式 %s 当前库存未知，须重新核实", item.SKU),
				})
			} else if *cur.Stock <= 0 {
				recordConflict(presales.ReasonFactsChanged, presales.Conflict{
					Kind: "out_of_stock", SKU: item.SKU, Receipt: cur.Receipt,
					Detail: fmt.Sprintf("款式 %s 当前已无货（库存=%d）", item.SKU, *cur.Stock),
				})
			}
			gd, hasGuide := guides[cur.Guide]
			if !hasGuide || strings.TrimSpace(gd.Text) == "" {
				recordConflict(presales.ReasonGuideMissing, presales.Conflict{
					Kind: "guide_missing", SKU: item.SKU, Receipt: cur.Receipt,
					Detail: fmt.Sprintf("款式 %s 缺少品牌指南 %s", item.SKU, cur.Guide),
				})
			} else if gd.Brand != cur.Brand {
				recordConflict(presales.ReasonGuideMismatch, presales.Conflict{
					Kind: "guide_mismatch", SKU: item.SKU, Receipt: cur.Receipt,
					Detail: fmt.Sprintf("款式 %s 品牌 %s 与指南品牌 %s 不符", item.SKU, cur.Brand, gd.Brand),
				})
			} else if item.GuideID != "" && (cur.Guide != item.GuideID || gd.Revision != item.GuideRevision || gd.Text != item.GuideText) {
				recordConflict(presales.ReasonFactsChanged, presales.Conflict{
					Kind: "guide_changed", SKU: item.SKU, Receipt: cur.Receipt,
					Detail: fmt.Sprintf("款式 %s 品牌指南已变更", item.SKU),
				})
			}
		}
	}

	if len(conflicts) > 0 {
		details := make([]string, len(conflicts))
		for i, c := range conflicts {
			details[i] = c.Detail
		}
		joined := strings.Join(details, "；")
		withdrawSummary := fmt.Sprintf("复核发现资料或商品事实已变更，旧草稿 %s 已撤回：%s", dlv.ID, joined)
		readOnlySummary := fmt.Sprintf("复核发现资料或商品事实已变更，草稿 %s 已失效不可继续使用：%s", dlv.ID, joined)
		return failVerify(primaryReason, withdrawSummary, readOnlySummary, conflicts, snap.Revision)
	}

	res.Valid = true
	res.Withdrawn = false
	res.CurrentRevision = snap.Revision
	decision := "仍待客服复核"
	if dlv.Review != nil && dlv.Review.Decision == goalbook.DeliveryAccepted {
		decision = "客服已采纳此版本，未外发"
	}
	res.Summary = fmt.Sprintf("草稿 %s 与当前资料修订 %s、单价、库存及授权一致，%s。", dlv.ID, snap.Revision, decision)
	return res, nil
}

func locatePresalesDelivery(g goalbook.Goal, deliveryID string) (goalbook.Delivery, bool) {
	if deliveryID != "" {
		return findLast(g.Deliveries, func(d goalbook.Delivery) bool { return d.ID == deliveryID })
	}
	// 严格按最新交付版本定位（不跳过已撤回版本），避免仅有最新交付被撤回时自动回退更早版本。
	var best goalbook.Delivery
	found := false
	for _, d := range g.Deliveries {
		if d.Kind != "presales_draft" {
			continue
		}
		if !found || d.Version >= best.Version {
			best = d
			found = true
		}
	}
	return best, found
}

func parseDeliveryManifest(dlv goalbook.Delivery) (presalesDeliveryManifest, bool) {
	for _, a := range dlv.Artifacts {
		if a.Kind != presalesManifestKind || strings.TrimSpace(a.Summary) == "" {
			continue
		}
		var m presalesDeliveryManifest
		if err := json.Unmarshal([]byte(a.Summary), &m); err == nil {
			return m, true
		}
	}
	return presalesDeliveryManifest{}, false
}

func classifyVerifyErr(err error) presales.Reason {
	switch {
	case errors.Is(err, presales.ErrForbidden):
		return presales.ReasonAccessDenied
	case errors.Is(err, presales.ErrStoreExpired):
		return presales.ReasonSourceExpired
	case errors.Is(err, presales.ErrStoreScope):
		return presales.ReasonScopeMismatch
	case errors.Is(err, presales.ErrStoreInvalid), errors.Is(err, presales.ErrStoreChanged):
		return presales.ReasonSourceInvalid
	default:
		return presales.ReasonSourceError
	}
}
