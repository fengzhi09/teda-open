package presales

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxCustomerBudgetFen 限制单件预算上限（1000 万元，分），防止异常输入溢出。
	MaxCustomerBudgetFen int64 = 1_000_000_000
	// MaxCustomerLimit 限制顾客条件中的期望款数输入上限；最终交付仍受 MaxRecommend 约束。
	MaxCustomerLimit = 20
	// maxDemandTagRunes 限制单个场合/偏好/硬性条件标签的长度。
	maxDemandTagRunes = 32
	// maxDemandTags 限制偏好或硬性条件列表条数上限。
	maxDemandTags = 16
	// maxDemandExplanationRunes 限制需求解释文本长度上限。
	maxDemandExplanationRunes = 240
)

var (
	// ErrInvalidDemand 表示顾客条件或模型语义解释结果未通过类型与约束校验。
	ErrInvalidDemand = errors.New("presales: 顾客条件或需求解释未通过类型与约束校验")

	knownOperations  = []string{OpRecommend, OpSend, OpOrder, OpAfterSales}
	knownAmbiguities = []string{"budget", "currency", "limit", "occasion", "preferences", "constraints"}
)

// AuthorizedScope 描述宿主实际核准的店铺、团队、品牌与预期资料修订边界。
// 任何顾客输入或模型语义解释都不得放宽该范围，正式模式绝不静默回退到演示数据。
type AuthorizedScope struct {
	Store            string   `json:"store"`
	Team             string   `json:"team"`
	Brands           []string `json:"brands,omitempty"`
	DefaultCurrency  string   `json:"default_currency,omitempty"`
	ExpectedRevision string   `json:"expected_revision,omitempty"`
	ExpectedDigest   string   `json:"expected_digest,omitempty"`
	SyntheticDemo    bool     `json:"synthetic_demo,omitempty"`
}

// Validate 核对宿主授权范围本身的合法性。
func (s AuthorizedScope) Validate() error {
	if !validStoreID(s.Store) {
		return fmt.Errorf("%w: 授权店铺标识 %q 非法", ErrStoreScope, s.Store)
	}
	if strings.TrimSpace(s.Team) == "" {
		return fmt.Errorf("%w: 授权团队标识不能为空", ErrStoreScope)
	}
	if cur := strings.TrimSpace(s.DefaultCurrency); cur != "" && !validCurrency(cur) {
		return fmt.Errorf("%w: 授权默认币种 %q 非法", ErrInvalidDemand, s.DefaultCurrency)
	}
	return nil
}

// DemandSource 标明结构化顾客条件的来源。
type DemandSource string

const (
	DemandSourceExplicit DemandSource = "explicit"
	DemandSourceAskUser  DemandSource = "ask_user"
	DemandSourceModel    DemandSource = "model"
)

// CustomerDemand 是可校验的结构化顾客条件与需求解释。
// 所有来自模型语义理解的结果都必须先落入该强类型结构，并经 ValidateCustomerDemand 校验后方可使用。
type CustomerDemand struct {
	Fit            *FitDemand   `json:"fit,omitempty"`
	Operation      string       `json:"operation,omitempty"`       // recommend / send / order / after_sales
	RequestedStore string       `json:"requested_store,omitempty"` // 顾客显式提及的目标店铺，用于跨店拦截
	Currency       string       `json:"currency,omitempty"`        // 3 位大写 ISO 币种，如 CNY
	BudgetFen      *int64       `json:"budget_fen,omitempty"`      // 每件最高预算（整数分）
	Limit          int          `json:"limit,omitempty"`           // 期望推荐款数
	Occasion       string       `json:"occasion,omitempty"`        // 使用场合
	Preferences    []string     `json:"preferences,omitempty"`     // 排序偏好（可选）
	Constraints    []string     `json:"constraints,omitempty"`     // 硬性条件（必须满足）
	CustomerWords  string       `json:"customer_words,omitempty"`  // 顾客原话，仅记录上下文
	Explanation    string       `json:"explanation,omitempty"`     // 结构化需求解释
	Source         DemandSource `json:"source,omitempty"`          // 条件来源
	Ambiguities    []string     `json:"ambiguities,omitempty"`     // 需进一步澄清的字段名
}

// Clone 深拷贝顾客条件，防止并发或跨调用意外修改切片与指针。
func (d CustomerDemand) Clone() CustomerDemand {
	out := d
	out.Fit = d.Fit.clone()
	if d.BudgetFen != nil {
		v := *d.BudgetFen
		out.BudgetFen = &v
	}
	out.Preferences = slices.Clone(d.Preferences)
	out.Constraints = slices.Clone(d.Constraints)
	out.Ambiguities = slices.Clone(d.Ambiguities)
	return out
}

// DemandInput 交给可选模型语义解释器；不包含未授权店铺、内部回执或商品价格。
type DemandInput struct {
	CustomerWords      string         `json:"customer_words"`
	InterpretObjective bool           `json:"-"`
	Known              CustomerDemand `json:"known"`
	AuthorizedStore    string         `json:"authorized_store"`
	AuthorizedTeam     string         `json:"authorized_team"`
	CurrencyHint       string         `json:"currency_hint,omitempty"`
	AllowedOccasions   []string       `json:"allowed_occasions,omitempty"`
	AllowedTags        []string       `json:"allowed_tags,omitempty"`
	ClarifySOP         string         `json:"clarify_sop,omitempty"`
}

// DemandInterpreter 是可选的模型语义解释契约。
// 模型只能提出结构化 CustomerDemand，不能直接决定店铺、价格、库存或绕过宿主约束。
type DemandInterpreter func(ctx context.Context, in DemandInput) (CustomerDemand, error)

// ValidateCustomerDemand 对顾客条件或模型语义解释执行严格类型、枚举、边界与安全约束校验。
// 禁止在宿主用中文关键词猜意图；校验通过后返回规范化副本。
func ValidateCustomerDemand(d CustomerDemand) (CustomerDemand, error) {
	out := d.Clone()
	if err := out.Fit.validate(); err != nil {
		return CustomerDemand{}, fmt.Errorf("%w: %v", ErrInvalidDemand, err)
	}
	if out.Fit != nil && out.Fit.Quantity == 0 && out.Fit.EachStyleQuantity > 0 {
		out.Fit.Quantity = len(out.Fit.Styles) * out.Fit.EachStyleQuantity
	}
	out.Operation = strings.TrimSpace(out.Operation)
	if out.Operation != "" && !slices.Contains(knownOperations, out.Operation) {
		return CustomerDemand{}, fmt.Errorf("%w: 未知操作类型 %q", ErrInvalidDemand, out.Operation)
	}
	out.RequestedStore = strings.TrimSpace(out.RequestedStore)
	if out.RequestedStore != "" && !validStoreID(out.RequestedStore) {
		return CustomerDemand{}, fmt.Errorf("%w: 目标店铺标识 %q 格式非法", ErrInvalidDemand, out.RequestedStore)
	}
	out.Currency = strings.TrimSpace(out.Currency)
	if out.Currency != "" && !validCurrency(out.Currency) {
		return CustomerDemand{}, fmt.Errorf("%w: 币种 %q 必须为 3 位大写 ISO 代码", ErrInvalidDemand, out.Currency)
	}
	if out.BudgetFen != nil {
		if *out.BudgetFen < 0 || *out.BudgetFen > MaxCustomerBudgetFen {
			return CustomerDemand{}, fmt.Errorf("%w: 预算 %d 超出合法范围 [0, %d]", ErrInvalidDemand, *out.BudgetFen, MaxCustomerBudgetFen)
		}
	}
	if out.Limit < 0 || out.Limit > MaxCustomerLimit {
		return CustomerDemand{}, fmt.Errorf("%w: 推荐数量 %d 超出合法范围 [0, %d]", ErrInvalidDemand, out.Limit, MaxCustomerLimit)
	}
	var err error
	if out.Occasion, err = validateShortTerm(out.Occasion, "场合", maxDemandTagRunes); err != nil {
		return CustomerDemand{}, err
	}
	if out.Preferences, err = validateTermList(out.Preferences, "偏好"); err != nil {
		return CustomerDemand{}, err
	}
	if out.Constraints, err = validateTermList(out.Constraints, "硬性条件"); err != nil {
		return CustomerDemand{}, err
	}
	out.CustomerWords = strings.TrimSpace(out.CustomerWords)
	if err := validateExplanation(out.Explanation, out.Operation == "" || out.Operation == OpRecommend); err != nil {
		return CustomerDemand{}, err
	}
	out.Explanation = strings.TrimSpace(out.Explanation)
	if len(out.Ambiguities) > 0 {
		cleanAmb := make([]string, 0, len(out.Ambiguities))
		for _, a := range out.Ambiguities {
			a = strings.TrimSpace(strings.ToLower(a))
			if a == "" {
				continue
			}
			if !slices.Contains(knownAmbiguities, a) {
				return CustomerDemand{}, fmt.Errorf("%w: 未知澄清项 %q", ErrInvalidDemand, a)
			}
			if !slices.Contains(cleanAmb, a) {
				cleanAmb = append(cleanAmb, a)
			}
		}
		out.Ambiguities = cleanAmb
	}
	return out, nil
}

// MergeCustomerDemand 按安全优先级合并顾客条件：askUser（最新澄清）> explicit（显式输入）> model（模型解释）。
// 任何来源识别到受禁操作或显式跨店意图时，必须保留以交由宿主拒绝，不得被低优先级覆盖或静默丢弃。
func MergeCustomerDemand(explicit, askUser, model *CustomerDemand) CustomerDemand {
	var merged CustomerDemand
	apply := func(src *CustomerDemand) {
		if src == nil {
			return
		}
		if src.Operation != "" {
			// 非 recommend 的拒绝意图一旦出现不可被后续普通 recommend 冲掉。
			if merged.Operation == "" || merged.Operation == OpRecommend || src.Operation != OpRecommend {
				merged.Operation = src.Operation
			}
		}
		if src.RequestedStore != "" {
			merged.RequestedStore = src.RequestedStore
		}
		if src.Currency != "" {
			merged.Currency = src.Currency
		}
		if src.BudgetFen != nil {
			v := *src.BudgetFen
			merged.BudgetFen = &v
		}
		if src.Limit > 0 {
			merged.Limit = src.Limit
		}
		if src.Occasion != "" {
			merged.Occasion = src.Occasion
		}
		if len(src.Preferences) > 0 {
			merged.Preferences = slices.Clone(src.Preferences)
		}
		if len(src.Constraints) > 0 {
			merged.Constraints = slices.Clone(src.Constraints)
		}
		if src.CustomerWords != "" {
			merged.CustomerWords = src.CustomerWords
		}
		if src.Explanation != "" {
			merged.Explanation = src.Explanation
		}
		if src.Source != "" {
			merged.Source = src.Source
		}
		if len(src.Ambiguities) > 0 {
			merged.Ambiguities = slices.Clone(src.Ambiguities)
		}
	}
	// 优先级从低到高依次覆盖：model -> explicit -> askUser
	apply(model)
	apply(explicit)
	apply(askUser)
	if explicit != nil {
		merged.Fit = explicit.Fit.clone()
	}
	if merged.Fit == nil && model != nil && model.Fit != nil {
		merged.Fit = model.Fit.clone()
		if model.Source != "" {
			merged.Source = model.Source
		}
		if askUser != nil && askUser.Fit != nil {
			confirmed := askUser.Fit.clone()
			confirmed.fillMissing(merged.Fit)
			confirmed.AskedSize = merged.Fit.AskedSize
			if confirmed.PrimaryColor == merged.Fit.PrimaryColor {
				confirmed.FallbackColors = merged.Fit.FallbackColors
			}
			merged.Fit = confirmed
			if askUser.Source != "" {
				merged.Source = askUser.Source
			}
		}
	} else if merged.Fit != nil {
		if askUser != nil && askUser.Fit != nil {
			merged.Fit.fillMissing(askUser.Fit)
		}
		if model != nil && model.Source == DemandSourceModel && model.Fit != nil {
			merged.Fit.fillMissing(model.Fit)
		}
	}
	// 若 askUser 已明确补齐字段，从待澄清列表中移除对应项。
	if len(merged.Ambiguities) > 0 {
		filtered := merged.Ambiguities[:0]
		for _, a := range merged.Ambiguities {
			switch a {
			case "budget":
				if merged.BudgetFen != nil {
					continue
				}
			case "currency":
				if merged.Currency != "" {
					continue
				}
			case "limit":
				if merged.Limit > 0 {
					continue
				}
			case "occasion":
				if merged.Occasion != "" {
					continue
				}
			case "preferences":
				if len(merged.Preferences) > 0 {
					continue
				}
			case "constraints":
				if len(merged.Constraints) > 0 {
					continue
				}
			}
			filtered = append(filtered, a)
		}
		merged.Ambiguities = filtered
	}
	return merged
}

// ResolveCustomerDemand 先分别校验显式条件、ask_user 回答和可选模型语义解释，再按优先级合并并最终核验。
// 模型语义解释器若返回不合法类型或越界值，直接返回 ErrInvalidDemand，绝不静默接受。
func ResolveCustomerDemand(
	ctx context.Context,
	auth AuthorizedScope,
	explicit, askUser *CustomerDemand,
	interpreter DemandInterpreter,
	input DemandInput,
) (CustomerDemand, error) {
	if err := auth.Validate(); err != nil {
		return CustomerDemand{}, err
	}
	var validExplicit, validAsk, validModel *CustomerDemand
	if explicit != nil {
		v, err := ValidateCustomerDemand(*explicit)
		if err != nil {
			return CustomerDemand{}, err
		}
		if v.Source == "" {
			v.Source = DemandSourceExplicit
		}
		validExplicit = &v
	}
	if askUser != nil {
		v, err := ValidateCustomerDemand(*askUser)
		if err != nil {
			return CustomerDemand{}, err
		}
		if v.Source == "" {
			v.Source = DemandSourceAskUser
		}
		validAsk = &v
	}
	if interpreter != nil && (input.InterpretObjective || validExplicit == nil || validExplicit.Fit == nil) {
		in := input
		in.AuthorizedStore = auth.Store
		in.AuthorizedTeam = auth.Team
		if in.CurrencyHint == "" {
			in.CurrencyHint = auth.DefaultCurrency
		}
		in.Known = MergeCustomerDemand(validExplicit, validAsk, nil)
		rawModel, err := interpreter(ctx, in)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return CustomerDemand{}, err
			}
			return CustomerDemand{}, fmt.Errorf("%w: 模型需求解释失败: %w", ErrInvalidDemand, err)
		}
		v, err := ValidateCustomerDemand(rawModel)
		if err != nil {
			return CustomerDemand{}, fmt.Errorf("%w: 模型需求解释未通过校验: %v", ErrInvalidDemand, err)
		}
		v.Source = DemandSourceModel
		validModel = &v
	}
	merged := MergeCustomerDemand(validExplicit, validAsk, validModel)
	for _, source := range []*CustomerDemand{validExplicit, validAsk, validModel} {
		if source != nil && source.RequestedStore != "" && source.RequestedStore != auth.Store {
			merged.RequestedStore = source.RequestedStore
			break
		}
	}
	if merged.Operation == "" {
		merged.Operation = OpRecommend
	}
	return ValidateCustomerDemand(merged)
}

func validateShortTerm(raw, label string, maxRunes int) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if utf8.RuneCountInString(s) > maxRunes {
		return "", fmt.Errorf("%w: %s %q 超过 %d 字上限", ErrInvalidDemand, label, s, maxRunes)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: %s 含非法控制字符", ErrInvalidDemand, label)
		}
	}
	return s, nil
}

func validateTermList(items []string, label string) ([]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(items))
	for _, raw := range items {
		s, err := validateShortTerm(raw, label, maxDemandTagRunes)
		if err != nil {
			return nil, err
		}
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
		if len(out) > maxDemandTags {
			return nil, fmt.Errorf("%w: %s 数量超过 %d 条上限", ErrInvalidDemand, label, maxDemandTags)
		}
	}
	return out, nil
}

func validateExplanation(raw string, enforceNoProhibited bool) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if utf8.RuneCountInString(s) > maxDemandExplanationRunes {
		return fmt.Errorf("%w: 需求解释超过 %d 字上限", ErrInvalidDemand, maxDemandExplanationRunes)
	}
	for _, r := range s {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return fmt.Errorf("%w: 需求解释含非法控制字符", ErrInvalidDemand)
		}
	}
	if enforceNoProhibited {
		if err := checkProhibitedClaims(s); err != nil {
			return fmt.Errorf("%w: 需求解释含不允许的交易或承诺表述: %v", ErrInvalidDemand, err)
		}
	}
	return nil
}
