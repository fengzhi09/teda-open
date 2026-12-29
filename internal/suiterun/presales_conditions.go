package suiterun

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/presales"
)

const presalesNoneOptionID = "__none__"

// PresalesConditionState 记录当前目标最新 SpecRevision 下经 ask_user 确认的顾客条件与已答标记。
type PresalesConditionState struct {
	Demand              presales.CustomerDemand
	PreferencesAnswered bool
	ConstraintsAnswered bool
}

// ExtractPresalesConditions 仅从当前目标同 GoalID、同 SpecRevision 的有效 ask_user 答复中提取结构化顾客条件。
// 绝不从自由聊天正文做中文关键词猜测，也绝不读取其他目标或旧规格修订的答复。
func ExtractPresalesConditions(g goalbook.Goal) PresalesConditionState {
	var state PresalesConditionState
	state.Demand.Source = presales.DemandSourceAskUser

	for _, q := range g.QuestionHistory {
		if q.GoalID != "" && q.GoalID != g.ID {
			continue
		}
		if q.SpecRevision != g.SpecRevision || q.Status != goalbook.QuestionAnswered || q.Answer == nil || q.Answer.Canceled {
			continue
		}
		ans := q.Answer
		if field := presalesFitField(q.Subject); field != "" {
			if !ans.Skipped {
				if state.Demand.Fit == nil {
					state.Demand.Fit = &presales.FitDemand{}
				}
				_ = applyFitAnswer(state.Demand.Fit, field, ans.Text)
			}
			continue
		}
		switch q.Subject {
		case PresalesBudgetSubject:
			if ans.Skipped {
				continue
			}
			if fen, cur, ok := parseBudgetFromAnswer(ans); ok {
				state.Demand.BudgetFen = &fen
				if cur != "" && state.Demand.Currency == "" {
					state.Demand.Currency = cur
				}
			}
		case PresalesCurrencySubject:
			if ans.Skipped {
				continue
			}
			if raw := singleOrTextAnswer(ans); raw != "" {
				if cur, err := ParseCurrencyAnswer(raw); err == nil {
					state.Demand.Currency = cur
				}
			}
		case PresalesLimitSubject:
			if ans.Skipped {
				continue
			}
			if raw := singleOrTextAnswer(ans); raw != "" {
				if lim, err := ParseLimitAnswer(raw); err == nil {
					state.Demand.Limit = lim
				}
			}
		case PresalesOccasionSubject:
			if ans.Skipped {
				continue
			}
			if raw := singleOrTextAnswer(ans); raw != "" {
				state.Demand.Occasion = raw
			}
		case PresalesPreferenceSubject:
			state.PreferencesAnswered = true
			if ans.Skipped {
				state.Demand.Preferences = nil
				continue
			}
			state.Demand.Preferences = parseMultiTermsFromAnswer(ans)
		case PresalesConstraintSubject:
			state.ConstraintsAnswered = true
			if ans.Skipped {
				state.Demand.Constraints = nil
				continue
			}
			state.Demand.Constraints = splitTermInput(ans.Text)
		}
	}
	return state
}

func parseBudgetFromAnswer(ans *goalbook.AnswerRecord) (int64, string, bool) {
	if ans == nil {
		return 0, "", false
	}
	if raw := strings.TrimSpace(ans.Text); raw != "" {
		if fen, cur, err := ParseBudgetFenWithCurrency(raw); err == nil {
			return fen, cur, true
		}
	}
	if ans.UsedCustom {
		if raw := strings.TrimSpace(ans.CustomText); raw != "" {
			if fen, cur, err := ParseBudgetFenWithCurrency(raw); err == nil {
				return fen, cur, true
			}
		}
	}
	if len(ans.SelectedIDs) == 1 {
		id := strings.TrimSpace(ans.SelectedIDs[0])
		if fen, err := ParseBudgetFen(id + "分"); err == nil {
			return fen, "", true
		}
		if fen, cur, err := ParseBudgetFenWithCurrency(id); err == nil {
			return fen, cur, true
		}
	}
	return 0, "", false
}

func singleOrTextAnswer(ans *goalbook.AnswerRecord) string {
	if ans == nil {
		return ""
	}
	if ans.UsedCustom && strings.TrimSpace(ans.CustomText) != "" {
		return strings.TrimSpace(ans.CustomText)
	}
	if len(ans.SelectedIDs) == 1 {
		if id := strings.TrimSpace(ans.SelectedIDs[0]); id != "" && id != presalesNoneOptionID {
			return id
		}
	}
	return strings.TrimSpace(ans.Text)
}

func parseMultiTermsFromAnswer(ans *goalbook.AnswerRecord) []string {
	if ans == nil {
		return nil
	}
	var out []string
	for _, id := range ans.SelectedIDs {
		id = strings.TrimSpace(id)
		if id == "" || id == presalesNoneOptionID {
			continue
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if ans.UsedCustom {
		for _, t := range splitTermInput(ans.CustomText) {
			if !slices.Contains(out, t) {
				out = append(out, t)
			}
		}
	}
	return out
}

func splitTermInput(raw string) []string {
	var out []string
	for _, seg := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == '、' || r == '，' || r == ',' || r == ';' || r == '；' || r == '\n' || r == '\r'
	}) {
		s := strings.TrimSpace(seg)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// validatePresalesAnswer 在提交到 goalbook.Store.Answer 前核验结构化客服条件答案的类型与范围。
func validatePresalesAnswer(q *goalbook.Question, ans PresalesAnswerInput) error {
	if q == nil || ans.Canceled || ans.Skipped {
		return nil
	}
	if field := presalesFitField(q.Subject); field != "" {
		return applyFitAnswer(&presales.FitDemand{}, field, ans.Text)
	}
	switch q.Subject {
	case PresalesBudgetSubject:
		rec := &goalbook.AnswerRecord{
			SelectedIDs: ans.SelectedIDs,
			UsedCustom:  ans.UseCustom,
			CustomText:  ans.CustomText,
			Text:        ans.Text,
		}
		if _, _, ok := parseBudgetFromAnswer(rec); !ok {
			return ErrInvalidBudget
		}
	case PresalesCurrencySubject:
		raw := singleOrTextAnswer(&goalbook.AnswerRecord{
			SelectedIDs: ans.SelectedIDs,
			UsedCustom:  ans.UseCustom,
			CustomText:  ans.CustomText,
			Text:        ans.Text,
		})
		if _, err := ParseCurrencyAnswer(raw); err != nil {
			return fmt.Errorf("%w: %v", goalbook.ErrInvalidInput, err)
		}
	case PresalesLimitSubject:
		raw := singleOrTextAnswer(&goalbook.AnswerRecord{
			SelectedIDs: ans.SelectedIDs,
			UsedCustom:  ans.UseCustom,
			CustomText:  ans.CustomText,
			Text:        ans.Text,
		})
		if _, err := ParseLimitAnswer(raw); err != nil {
			return fmt.Errorf("%w: %v", goalbook.ErrInvalidInput, err)
		}
	case PresalesOccasionSubject:
		raw := singleOrTextAnswer(&goalbook.AnswerRecord{
			SelectedIDs: ans.SelectedIDs,
			UsedCustom:  ans.UseCustom,
			CustomText:  ans.CustomText,
			Text:        ans.Text,
		})
		if _, err := presales.ValidateCustomerDemand(presales.CustomerDemand{Occasion: raw}); err != nil {
			return fmt.Errorf("%w: %v", goalbook.ErrInvalidInput, err)
		}
	case PresalesPreferenceSubject:
		prefs := parseMultiTermsFromAnswer(&goalbook.AnswerRecord{
			SelectedIDs: ans.SelectedIDs,
			UsedCustom:  ans.UseCustom,
			CustomText:  ans.CustomText,
		})
		if _, err := presales.ValidateCustomerDemand(presales.CustomerDemand{Preferences: prefs}); err != nil {
			return fmt.Errorf("%w: %v", goalbook.ErrInvalidInput, err)
		}
	case PresalesConstraintSubject:
		cons := splitTermInput(ans.Text)
		if _, err := presales.ValidateCustomerDemand(presales.CustomerDemand{Constraints: cons}); err != nil {
			return fmt.Errorf("%w: %v", goalbook.ErrInvalidInput, err)
		}
	}
	return nil
}

func buildClarifyQuestionSpec(
	g goalbook.Goal,
	reason presales.Reason,
	ask *presales.Question,
	opts PresalesOptions,
	structuredMode bool,
) (goalbook.QuestionSpec, string, error) {
	purpose := ""
	if ask != nil {
		purpose = strings.TrimSpace(ask.Purpose)
	}
	co := opts.ClarifyOptions
	switch reason {
	case presales.ReasonMissingFit:
		subject := "presales_fit_" + ask.ID
		return goalbook.QuestionSpec{
			Subject: subject, RequestID: fmt.Sprintf("%s:%s:%d", subject, g.ID, g.SpecRevision),
			Kind: goalbook.QuestionText, Prompt: ask.Prompt, Purpose: ask.Purpose, MinLength: 1, MaxLength: 96,
		}, "需确认顾客本轮的款式条件，确认前未查询商品。", nil
	case presales.ReasonMissingBudget:
		if !structuredMode {
			return goalbook.QuestionSpec{
				Subject:   PresalesBudgetSubject,
				RequestID: fmt.Sprintf("presales-budget:%s:%d", g.ID, g.SpecRevision),
				Kind:      goalbook.QuestionText,
				Prompt:    "请输入每件最高预算（人民币元，例如 300 或 299.50，预算未知前不查询商品）：",
				MinLength: 1, MaxLength: 32, Purpose: purpose,
			}, presalesAskBudgetMsg, nil
		}
		budgetOpts := []goalbook.QuestionOption{
			{ID: "20000", Label: "200 元"},
			{ID: "30000", Label: "300 元"},
			{ID: "50000", Label: "500 元"},
		}
		if co != nil && len(co.BudgetOptions) > 0 {
			budgetOpts = slices.Clone(co.BudgetOptions)
		}
		return goalbook.QuestionSpec{
			Subject:     PresalesBudgetSubject,
			RequestID:   fmt.Sprintf("presales-budget:%s:%d", g.ID, g.SpecRevision),
			Kind:        goalbook.QuestionSingle,
			Prompt:      "每件最高预算是多少？（可单选常用档位或自填金额，预算未知前不查询商品）",
			Options:     budgetOpts,
			AllowCustom: true,
			MinLength:   1,
			MaxLength:   32,
			Purpose:     nonEmpty(purpose, "预算未知时不查询商品"),
		}, presalesAskBudgetMsg, nil

	case presales.ReasonMissingCurrency:
		curOpts := []goalbook.QuestionOption{
			{ID: "CNY", Label: "人民币（CNY）"},
			{ID: "USD", Label: "美元（USD）"},
			{ID: "HKD", Label: "港币（HKD）"},
		}
		if co != nil && len(co.CurrencyOptions) > 0 {
			curOpts = slices.Clone(co.CurrencyOptions)
		}
		return goalbook.QuestionSpec{
			Subject:     PresalesCurrencySubject,
			RequestID:   fmt.Sprintf("presales-currency:%s:%d", g.ID, g.SpecRevision),
			Kind:        goalbook.QuestionSingle,
			Prompt:      "预算按哪种币种计？（可单选或自填 3 位 ISO 币种代码）",
			Options:     curOpts,
			AllowCustom: true,
			MinLength:   3,
			MaxLength:   8,
			Purpose:     nonEmpty(purpose, "币种未知时无法核对现价"),
		}, "缺少预算币种，已发起客服币种问答（确认前未查询商品）。", nil

	case presales.ReasonMissingLimit:
		return goalbook.QuestionSpec{
			Subject:   PresalesLimitSubject,
			RequestID: fmt.Sprintf("presales-limit:%s:%d", g.ID, g.SpecRevision),
			Kind:      goalbook.QuestionSingle,
			Prompt:    "顾客希望看几款？（最多推荐 2 款，不凑数）",
			Options: []goalbook.QuestionOption{
				{ID: "1", Label: "一款"},
				{ID: "2", Label: "两款"},
			},
			Purpose: nonEmpty(purpose, "确认推荐款数上限，避免凑数"),
		}, "缺少期望推荐款数，已发起客服数量问答（确认前未查询商品）。", nil

	case presales.ReasonMissingOccasion:
		occOpts := []goalbook.QuestionOption{
			{ID: "通勤", Label: "通勤"},
			{ID: "约会", Label: "约会"},
			{ID: "休闲", Label: "休闲"},
			{ID: "宴会", Label: "宴会"},
		}
		if co != nil && len(co.OccasionOptions) > 0 {
			occOpts = slices.Clone(co.OccasionOptions)
		}
		return goalbook.QuestionSpec{
			Subject:     PresalesOccasionSubject,
			RequestID:   fmt.Sprintf("presales-occasion:%s:%d", g.ID, g.SpecRevision),
			Kind:        goalbook.QuestionSingle,
			Prompt:      "顾客主要在什么场合穿？（可单选或自填）",
			Options:     occOpts,
			AllowCustom: true,
			MinLength:   1,
			MaxLength:   32,
			Purpose:     nonEmpty(purpose, "明确使用场合后再按授权目录筛选"),
		}, "缺少使用场合，已发起客服场合问答（确认前未查询商品）。", nil

	default:
		return goalbook.QuestionSpec{}, "", errors.New("未知的客服澄清原因：" + string(reason))
	}
}

func buildOptionalClarifyQuestionSpec(g goalbook.Goal, subject string, opts PresalesOptions) (goalbook.QuestionSpec, string) {
	co := opts.ClarifyOptions
	switch subject {
	case PresalesPreferenceSubject:
		prefOpts := []goalbook.QuestionOption{
			{ID: "纯色", Label: "纯色"},
			{ID: "有口袋", Label: "有口袋"},
			{ID: "长袖", Label: "长袖"},
			{ID: presalesNoneOptionID, Label: "无特殊偏好", Exclusive: true},
		}
		if co != nil && len(co.PreferenceOptions) > 0 {
			prefOpts = slices.Clone(co.PreferenceOptions)
		}
		return goalbook.QuestionSpec{
			Subject:     PresalesPreferenceSubject,
			RequestID:   fmt.Sprintf("presales-preferences:%s:%d", g.ID, g.SpecRevision),
			Kind:        goalbook.QuestionMulti,
			Prompt:      "顾客对款式有什么偏好？（可多选、补充或选“无特殊偏好”）",
			Options:     prefOpts,
			AllowCustom: true,
			AllowEmpty:  true,
			MinLength:   1,
			MaxLength:   64,
			Purpose:     "仅用于对合格款式排序，不放宽预算与库存硬约束",
		}, "等待确认款式偏好，已发起多选问答（确认前未查询商品）。"
	default:
		return goalbook.QuestionSpec{
			Subject:    PresalesConstraintSubject,
			RequestID:  fmt.Sprintf("presales-constraints:%s:%d", g.ID, g.SpecRevision),
			Kind:       goalbook.QuestionText,
			Prompt:     "还有哪些必须满足的硬性条件？（多项用逗号分隔，可留空跳过）",
			AllowEmpty: true,
			MaxLength:  128,
			Purpose:    "确认硬性筛选条件，按已核实商品标签核对",
		}, "等待确认额外硬性条件，已发起文本问答（确认前未查询商品）。"
	}
}

func nonEmpty(s, fallback string) string {
	if s = strings.TrimSpace(s); s != "" {
		return s
	}
	return fallback
}

func IsPresalesClarifySubject(subject string) bool {
	if presalesFitField(subject) != "" {
		return true
	}
	switch subject {
	case PresalesBudgetSubject, PresalesCurrencySubject, PresalesLimitSubject,
		PresalesOccasionSubject, PresalesPreferenceSubject, PresalesConstraintSubject:
		return true
	default:
		return false
	}
}

func presalesFitField(subject string) string {
	field, ok := strings.CutPrefix(subject, "presales_fit_")
	if ok && slices.Contains([]string{"styles", "primary_color", "chest_cm", "waist_cm", "measurements", "fit_quantity", "fit_each_quantity"}, field) {
		return field
	}
	return ""
}

var (
	presalesFitMeasurePair = regexp.MustCompile(`(?i)^([0-9]+)\s*(?:厘米|公分|cm)?\s*[,，]\s*([0-9]+)\s*(?:厘米|公分|cm)?$`)
	presalesFitMeasureOne  = regexp.MustCompile(`(?i)^(净胸围|胸围|净腰围|腰围)\s*[:：=]?\s*([0-9]+)\s*(?:厘米|公分|cm)?$`)
)

func parsePresalesFitMeasurements(raw string) (chest, waist int, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, 0, errors.New("请填写顾客确认的净体围")
	}
	parseValue := func(number string) (int, error) {
		val, convErr := strconv.Atoi(number)
		if convErr != nil || val <= 0 || val > 300 {
			return 0, errors.New("净体围须为 1 到 300 的厘米整数")
		}
		return val, nil
	}
	if m := presalesFitMeasurePair.FindStringSubmatch(raw); m != nil {
		first, parseErr := parseValue(m[1])
		if parseErr != nil {
			return 0, 0, parseErr
		}
		second, parseErr := parseValue(m[2])
		if parseErr != nil {
			return 0, 0, parseErr
		}
		return first, second, nil
	}
	if m := presalesFitMeasureOne.FindStringSubmatch(raw); m != nil {
		val, parseErr := parseValue(m[2])
		if parseErr != nil {
			return 0, 0, parseErr
		}
		if strings.Contains(m[1], "胸") {
			return val, 0, nil
		}
		return 0, val, nil
	}
	return 0, 0, errors.New("只接受“净胸围/净腰围 整数”或“88,72”格式的厘米整数")
}

func applyFitAnswer(fit *presales.FitDemand, field, raw string) error {
	raw = strings.TrimSpace(raw)
	answer := *fit
	switch field {
	case "styles":
		answer.Styles = splitTermInput(raw)
	case "primary_color":
		answer.PrimaryColor = raw
	case "measurements":
		chest, waist, err := parsePresalesFitMeasurements(raw)
		if err != nil {
			return fmt.Errorf("%w: %v", goalbook.ErrInvalidInput, err)
		}
		if chest > 0 {
			if answer.ChestCM > 0 && answer.ChestCM != chest {
				return fmt.Errorf("%w: 净胸围与已确认数值矛盾", goalbook.ErrInvalidInput)
			}
			answer.ChestCM = chest
		}
		if waist > 0 {
			if answer.WaistCM > 0 && answer.WaistCM != waist {
				return fmt.Errorf("%w: 净腰围与已确认数值矛盾", goalbook.ErrInvalidInput)
			}
			answer.WaistCM = waist
		}
		if answer.ChestCM == 0 && answer.WaistCM == 0 {
			return fmt.Errorf("%w: 请填写净胸围或净腰围", goalbook.ErrInvalidInput)
		}
	default:
		val, err := strconv.Atoi(raw)
		if err != nil || val <= 0 {
			return fmt.Errorf("%w: 请填写已确认的正整数", goalbook.ErrInvalidInput)
		}
		switch field {
		case "chest_cm":
			answer.ChestCM = val
		case "waist_cm":
			answer.WaistCM = val
		case "fit_quantity":
			answer.Quantity = val
		case "fit_each_quantity":
			answer.EachStyleQuantity = val
		}
	}
	if field != "measurements" && slices.Contains(answer.Missing(), field) {
		return fmt.Errorf("%w: 顾客条件不能为空", goalbook.ErrInvalidInput)
	}
	if _, err := presales.ValidateCustomerDemand(presales.CustomerDemand{Fit: &answer}); err != nil {
		return fmt.Errorf("%w: %v", goalbook.ErrInvalidInput, err)
	}
	*fit = answer
	return nil
}

// ValidatePresalesFitAnswer validates the plain-text answer to a structured fit question.
func ValidatePresalesFitAnswer(subject, text string) error {
	field := presalesFitField(subject)
	if field == "" || applyFitAnswer(&presales.FitDemand{}, field, text) == nil {
		return nil
	}
	switch field {
	case "measurements":
		return errors.New("请按厘米填写顾客确认的净胸围和净腰围（例如 88,72）；只补一项时须标明净胸围或净腰围，例如 净腰围 72。")
	case "chest_cm":
		return errors.New("请填写顾客确认的净胸围，只输入 1 到 300 的厘米整数，例如 88。")
	case "waist_cm":
		return errors.New("请填写顾客确认的净腰围，只输入 1 到 300 的厘米整数，例如 72。")
	case "fit_quantity":
		return errors.New("请填写顾客确认的购买件数，只输入 1 到 100 的整数。")
	case "fit_each_quantity":
		return errors.New("请填写顾客确认的每款等量件数，只输入正整数。")
	case "styles":
		return errors.New("请填写顾客明确提到的款号，最多两款，用逗号分隔。")
	default:
		return errors.New("请填写顾客确认的首选颜色，例如 白。")
	}
}
