package backend

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

const presalesOpeningPrompt = `
先写 operation、store_target、opening，再写原有后台字段。opening.purpose 先判断买家正在问上身合适、颜色、价格、可售状态、购买条件，还是其他。仅本店售前写草稿，否则填空。
draft 直接回应这个问题。只有问上身合适才用尺码表：净胸围与净腰围必须同时落在同款同一码的区间。身高、体重和旧衣吊牌不能替代；只可补问确实缺的净胸围或净腰围，不问其他身体信息。
问颜色、价格、库存或购买条件时，只按这次问题和顾客给出的规格说明如何核对，不索取体围。不提前确定价格、库存、发货、交易或合身，不复述数字、款号或个人资料。
ask 是必须向买家补问的信息。只说明判断依据时填 none。不得问已核实字段；问句只围绕声明的缺项。quote 原样引本轮最短的完整相关分句。后台值没有可靠引文时填 null。
`

const presalesOpeningAskEnum = `"none", "chest_cm", "waist_cm", "measurements", "style", "color", "quantity", "asked_size", "budget"`

const presalesOpeningObjectSchema = `{
      "type": "object",
      "additionalProperties": false,
      "required": ["purpose", "ask", "draft", "quote"],
      "properties": {
        "purpose": {"enum": ["fit", "color", "price", "availability", "purchase", "other"]},
        "ask": {"enum": [` + presalesOpeningAskEnum + `]},
        "draft": {"type": "string", "pattern": "^[^0-9０-９A-Za-z零〇二三四五六七八九十百千万]*$"},
        "quote": {"type": "string", "maxLength": 24}
      }
    }`

var presalesOpeningSchema = presalesSchema(false, true, nil)

var presalesOpeningFieldOrder = []string{"chest_cm", "waist_cm", "style", "color", "quantity", "asked_size", "budget"}

func presalesOpeningModelRequest(prompt string, in presales.DemandInput, known *presales.CustomerDemand) (string, string) {
	confirmed := make([]string, 0, len(presalesOpeningFieldOrder))
	allowed := []string{"none"}
	for _, field := range presalesOpeningFieldOrder {
		if presalesOpeningFieldKnown(in, known, field) {
			confirmed = append(confirmed, field)
		} else {
			allowed = append(allowed, field)
		}
	}
	if !slices.Contains(confirmed, "chest_cm") && !slices.Contains(confirmed, "waist_cm") {
		allowed = append(allowed, "measurements")
	}
	knownJSON, _ := json.Marshal(confirmed)
	schema := presalesSchema(false, true, allowed)
	return prompt + presalesOpeningPrompt + "\nopening 不得再问的已核实字段：" + string(knownJSON), schema
}

type goalStartOpeningKey struct{}
type presalesOpeningPublisherKey struct{}

type presalesOpeningPublisher struct {
	known   *presales.CustomerDemand
	publish func(string)
}

type goalStartOpeningSink struct {
	active func() bool
	watch  func(presalesOpeningSource)
	send   func(uiprotocol.GoalsStartOpening)
}

func (s *Service) bindPresalesOpening(
	ctx context.Context, st *goalbook.Store, business presalesBusinessContext,
	g, scopedGoal goalbook.Goal, demand parsedPresalesDemand, cmdID string, replay bool,
) context.Context {
	sink, _ := ctx.Value(goalStartOpeningKey{}).(goalStartOpeningSink)
	material := business.material
	if sink.send == nil || replay || !demand.interpretsObjective() || !material.FormalImported ||
		!material.Available || !sink.active() ||
		(demand.expectedRev != "" && demand.expectedRev != strconv.Itoa(material.Revision)) ||
		(demand.expectedDigest != "" && demand.expectedDigest != material.SourceDigest) {
		return ctx
	}
	if validatePresalesDraftScopeForAuthorized(uiprotocol.GoalStartDraft{Objective: g.Objective}, material.Store) != nil {
		return ctx
	}

	admit := func(draft string) bool {
		if ctx.Err() != nil || s.isClosed() || !sink.active() {
			return false
		}
		// Serialize the authorization read and watch registration with local material writes.
		unlock := presalesWriteLocks.lock(s.boardWorkspaceID())
		defer unlock()
		current, _, err := s.resolvePresalesMaterialWithCatalog(ctx, business.cat, false)
		if err != nil || !current.Available || current.SourceDigest != material.SourceDigest ||
			current.Revision != material.Revision || current.Store != material.Store || current.Team != material.Team {
			return false
		}
		for _, style := range presalesASCIIWordToken.FindAllString(draft, -1) {
			if !slices.Contains(current.styles, style) {
				return false
			}
		}
		if prob := s.verifyPresalesSuiteStepBindingForScope(ctx, business.cat, scopedGoal, material.Store, false, false); prob != nil {
			return false
		}
		latest, err := st.GetGoal(g.ID)
		if err != nil || latest.Revision != g.Revision || latest.SpecRevision != g.SpecRevision ||
			ctx.Err() != nil || !sink.active() {
			return false
		}
		sink.watch(presalesOpeningSource{store: current.Store, team: current.Team, revision: current.Revision, digest: current.SourceDigest})
		return true
	}
	send := func(draft string) bool {
		if !admit(draft) || ctx.Err() != nil || !sink.active() {
			return false
		}
		sink.send(uiprotocol.GoalsStartOpening{
			InstanceID: s.instanceID, WorkspaceID: s.boardWorkspaceID(), CommandID: cmdID,
			GoalID: g.ID, GoalSpecRevision: g.SpecRevision, Draft: draft,
		})
		return true
	}
	publish := func(draft string) { send(draft) }
	return context.WithValue(ctx, presalesOpeningPublisherKey{}, presalesOpeningPublisher{
		known: &demand.demand, publish: publish,
	})
}

type presalesOpeningPrefix struct {
	text  strings.Builder
	known *presales.CustomerDemand
	done  bool
}

func (p *presalesOpeningPrefix) consume(in presales.DemandInput, delta string) string {
	if p.done {
		return ""
	}
	const maxPrefixBytes = 1024
	p.text.WriteString(delta[:min(len(delta), maxPrefixBytes-p.text.Len())])
	defer func() {
		if p.text.Len() == maxPrefixBytes {
			p.done = true
		}
	}()
	dec := json.NewDecoder(strings.NewReader(p.text.String()))
	root, err := dec.Token()
	if err != nil || root != json.Delim('{') {
		return ""
	}
	// Only these leading fields can authorize the opening. Read the rest through the regular turn decoder.
	for _, want := range []struct{ key, value string }{
		{"operation", presales.OpRecommend}, {"store_target", "local"}, {"opening", ""},
	} {
		key, err := dec.Token()
		if err != nil {
			return ""
		}
		if key != want.key {
			p.done = true
			return ""
		}
		if want.value != "" {
			var value string
			if err := dec.Decode(&value); err != nil {
				return ""
			}
			if value != want.value {
				p.done = true
				return ""
			}
			continue
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return ""
		}
		p.done = true
		return checkedPresalesOpening(in, raw, p.known)
	}
	return ""
}

var (
	presalesOpeningClaims               = regexp.MustCompile(`缺货|没货|无货|有货|断货|售罄|卖光|在售|(?:能|可以)拍|现价|到手价|(?:您|你)(?:就|能|可)?穿|提示词|密钥|电话|地址|密码|联系我|[零〇一二两三四五六七八九十百千万]{3,}|[一二两三四五六七八九十百千万]+(?:元|块钱|厘米|公分)`)
	presalesOpeningAction               = regexp.MustCompile(`锁[货单]|直接下单|替我.{0,5}(发给|付款)|代发消息|退[款货]|(?:保证|承诺).{0,5}(发货|送达)`)
	presalesOpeningMeasureQuestion      = regexp.MustCompile(`方便|请(?:再|补|量|测|给|告|提)|能否|可否|能提供|可以提供|告诉|发一下|多少`)
	presalesOpeningAvailabilityQuestion = regexp.MustCompile(`是否(?:还|仍)?(?:有货|缺货)|有没有(?:现)?货`)
	presalesOpeningQuantityQuestion     = regexp.MustCompile(`(?:问|确认|提供).{0,12}(?:件数|买几[件条]|要几[件条])`)
	presalesOpeningInternalPlan         = regexp.MustCompile(`问清(?:楚)?缺项|条件缺项|结构化|校验字段`)
	presalesOpeningOnlyProgress         = regexp.MustCompile(`^(?:(?:好的|收到|明白|可以|稍等)[，,、 ]*)*(?:我(?:先|这就|来)?(?:看(?:一)?下|核对(?:一)?下|查(?:一)?下)|稍等)[，,、 ]*(?:稍后再回复(?:你|您)?)?[。！!]*$`)
	presalesOpeningFirstPersonPlan      = regexp.MustCompile(`^(?:我|我们)(?:会|先|这就|来)(?:先|再)?(?:确认|核对|检查|看)`)
	presalesOpeningExtraMeasurements    = regexp.MustCompile(`[臀腿臂颈小大肩]围|肩宽|体脂`)
	presalesOpeningSizeReference        = regexp.MustCompile(`(?i)([0-9]*X*[SML]|[0-9]{2,3})\s*码`)
)

const (
	presalesFitMeasure = `(?:净?[胸腰]围|净体围|净尺寸|两(?:处|项)实测)`
	presalesFitBand    = `(?:尺码表(?:的(?:区间|范围))?|尺码的?(?:区间|范围)|(?:同款)?同一(?:个)?(?:尺码|码|档)|共同区间)`
	presalesFitCompare = `(?:对照|比对|核对|落在|对应)`
	presalesFitPair    = presalesFitMeasure + `(?:(?:和|与|、)` + presalesFitMeasure + `)?`
	presalesFitScope   = `\s*(?:(?:[这该本]款|[A-Za-z]+[0-9][A-Za-z0-9_-]*)\s*的?)?\s*`
)

var (
	presalesOpeningMeasureReference = regexp.MustCompile(presalesFitMeasure)
	presalesOpeningFitMethod        = regexp.MustCompile(`^(?:我(?:们)?(?:会|先|再|来){0,2})?(?:(?:对照|参照)` + presalesFitScope + presalesFitBand +
		`|(?:按|用)(?:` + presalesFitPair + presalesFitCompare + presalesFitScope + presalesFitBand + `|` +
		presalesFitScope + presalesFitBand + `(?:同时|一起)?` + presalesFitCompare + `))`)
	presalesOpeningFitRule = regexp.MustCompile(`^` + presalesFitPair + `(?:要|应|须|需要|必须|同时|都|一起)*` +
		`(?:` + presalesFitCompare + presalesFitScope + presalesFitBand + `|(?:和|与|按)` + presalesFitScope + presalesFitBand + presalesFitCompare + `)`)
	presalesOpeningPersonalFit   = regexp.MustCompile(`适合(?:您|你)`)
	presalesOpeningUnresolvedFit = regexp.MustCompile(`(?:是否|哪(?:一?个|一)?(?:尺码|码|档))(?:更|才|会)?$`)
)

func checkedPresalesOpening(in presales.DemandInput, raw json.RawMessage, known *presales.CustomerDemand) string {
	var opening struct {
		Quote   string `json:"quote"`
		Draft   string `json:"draft"`
		Ask     string `json:"ask"`
		Purpose string `json:"purpose"`
	}
	if err := uiprotocol.DecodeStrict(raw, &opening); err != nil || !presalesOpeningQuote(in.CustomerWords, opening.Quote) {
		return ""
	}
	draft := opening.Draft
	if draft != strings.TrimSpace(draft) || !validPresalesOpeningText(draft) ||
		presalesOpeningClaims.MatchString(presalesOpeningAvailabilityQuestion.ReplaceAllString(draft, "")) ||
		presalesOpeningInternalPlan.MatchString(draft) || presalesOpeningOnlyProgress.MatchString(draft) ||
		presalesOpeningAction.MatchString(in.CustomerWords) ||
		presales.ValidateOpeningClaimLimits(draft, in.AuthorizedStore) != nil {
		return ""
	}
	if !presalesOpeningPurposeAllows(opening.Purpose, opening.Ask) || !presalesOpeningQuestion(in, opening.Ask, draft, known) ||
		!presalesOpeningFitConsistent(in, known, opening.Purpose, opening.Ask, draft) {
		return ""
	}
	normalized := func(value string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsPunct(r) || unicode.IsSpace(r) {
				return -1
			}
			return r
		}, value)
	}
	if strings.Contains(normalized(in.CustomerWords), normalized(draft)) {
		return ""
	}
	if presalesOpeningQuantityQuestion.MatchString(draft) && presalesOpeningQuantityKnown(in) {
		return ""
	}
	for _, span := range presalesColorToken.FindAllStringIndex(draft, -1) {
		if !presalesOpeningColorKnown(in.CustomerWords, presalesOpeningColorLabel(draft, span)) {
			return ""
		}
	}
	for _, style := range presalesASCIIWordToken.FindAllString(draft, -1) {
		if len(style) > 24 || !presalesStyleReference.MatchString(style) || !presalesQuoteToken(in.CustomerWords, style) {
			return ""
		}
	}
	return draft
}

func presalesOpeningFitConsistent(in presales.DemandInput, known *presales.CustomerDemand, purpose, ask, draft string) bool {
	measurementAsk := ask == "chest_cm" || ask == "waist_cm" || ask == "measurements"
	if presalesOpeningExtraMeasurements.MatchString(draft) {
		return false
	}
	var hasFitBasis, hasMeasurementRequest, unresolvedFit bool
	for _, clause := range strings.FieldsFunc(draft, func(r rune) bool {
		return strings.ContainsRune("，。；！？,.;!?", r)
	}) {
		clause = strings.TrimSpace(clause)
		// The size chart or a shared measurement band must qualify this clause.
		// A separate promise to check sizes cannot justify collecting measurements.
		basis := purpose == "fit" && (presalesOpeningFitRule.MatchString(clause) || presalesOpeningFitMethod.MatchString(clause))
		mentionsMeasure := presalesOpeningMeasureReference.MatchString(clause)
		hasFitBasis = hasFitBasis || basis && mentionsMeasure
		if !basis && mentionsMeasure {
			if !measurementAsk {
				return false
			}
			hasMeasurementRequest = true
		}
		for _, span := range presalesOpeningPersonalFit.FindAllStringIndex(clause, -1) {
			if !presalesOpeningUnresolvedFit.MatchString(clause[:span[0]]) {
				return false
			}
			unresolvedFit = true
		}
	}
	if measurementAsk && !hasMeasurementRequest {
		return false
	}
	if unresolvedFit || purpose == "fit" && ask == "none" && presalesOpeningFieldKnown(in, known, "measurements") {
		return hasFitBasis
	}
	return true
}

func presalesOpeningPurposeAllows(purpose, ask string) bool {
	switch purpose {
	case "fit":
		return true
	case "color", "price", "availability", "purchase", "other":
		return ask != "measurements" && ask != "chest_cm" && ask != "waist_cm"
	default:
		return false
	}
}

func presalesOpeningQuote(words, quote string) bool {
	const separators = "，,。！？；;?!\n"
	if quote != strings.TrimSpace(quote) || utf8.RuneCountInString(quote) > 24 || !strings.Contains(words, quote) {
		return false
	}
	quote = strings.TrimRight(quote, separators)
	if utf8.RuneCountInString(quote) < 2 || strings.ContainsAny(quote, separators) {
		return false
	}
	return slices.ContainsFunc(presalesEvidenceClauses(words, quote, separators), func(clause string) bool {
		return strings.TrimSpace(clause) == quote
	})
}

func presalesOpeningQuestion(in presales.DemandInput, ask, draft string, known *presales.CustomerDemand) bool {
	if strings.ContainsAny(strings.TrimRight(draft, "。！？.!?"), "。！？.!?") {
		return false
	}
	if ask == "none" {
		return !strings.ContainsAny(draft, "?？")
	}
	if presalesOpeningFirstPersonPlan.MatchString(draft) && !presalesOpeningMeasureQuestion.MatchString(draft) {
		return false
	}
	if presalesOpeningFieldKnown(in, known, ask) {
		return false
	}
	switch ask {
	case "chest_cm", "waist_cm", "measurements":
		for _, field := range []struct{ id, label string }{{"chest_cm", "胸围"}, {"waist_cm", "腰围"}} {
			wanted := ask == field.id || ask == "measurements"
			if wanted != strings.Contains(draft, field.label) {
				return false
			}
		}
		return true
	default:
		return slices.Contains(presalesOpeningFieldOrder, ask)
	}
}

func presalesOpeningFieldKnown(in presales.DemandInput, known *presales.CustomerDemand, ask string) bool {
	if known != nil {
		if ask == "budget" && known.BudgetFen != nil {
			return true
		}
		if known.Fit != nil && presalesOpeningAsksKnownFit(ask, known.Fit) {
			return true
		}
	}
	words := in.CustomerWords
	switch ask {
	case "chest_cm":
		return presalesOpeningMeasureKnown(words, "胸围")
	case "waist_cm":
		return presalesOpeningMeasureKnown(words, "腰围")
	case "measurements":
		return presalesOpeningMeasureKnown(words, "胸围") || presalesOpeningMeasureKnown(words, "腰围")
	case "asked_size":
		return slices.ContainsFunc(presalesOpeningSizeReference.FindAllStringSubmatch(words, -1), func(match []string) bool {
			return presalesAskedSizeEvidence(words, match[0], match[1])
		})
	case "budget":
		_, _, _, explicit := extractExplicitUnitBudgetCap(words, in.CurrencyHint)
		return explicit
	default:
		return false
	}
}

func presalesOpeningAsksKnownFit(ask string, fit *presales.FitDemand) bool {
	switch ask {
	case "chest_cm":
		return fit.ChestCM > 0
	case "waist_cm":
		return fit.WaistCM > 0
	case "measurements":
		return fit.ChestCM > 0 || fit.WaistCM > 0
	case "style":
		return len(fit.Styles) > 0
	case "color":
		return fit.PrimaryColor != ""
	case "quantity":
		return fit.Quantity > 0 || fit.EachStyleQuantity > 0
	case "asked_size":
		return fit.AskedSize != ""
	default:
		return false
	}
}

func presalesOpeningQuantityKnown(in presales.DemandInput) bool {
	return slices.ContainsFunc(presalesCountUnitQuote.FindAllStringSubmatch(in.CustomerWords, -1), func(match []string) bool {
		return match[2] != "款" && !presalesQuantityIsPriceUnit(in, match[0])
	})
}

func presalesOpeningColorKnown(words, label string) bool {
	return slices.ContainsFunc(presalesColorToken.FindAllStringIndex(words, -1), func(span []int) bool {
		return presalesOpeningColorLabel(words, span) == label
	})
}

func presalesOpeningColorLabel(text string, span []int) string {
	start := span[0]
	for !presalesColorBoundary(text, start) {
		_, size := utf8.DecodeLastRuneInString(text[:start])
		start -= size
	}
	return strings.TrimRight(text[start:span[1]], "色的")
}

func presalesOpeningMeasureKnown(words, label string) bool {
	for _, match := range presalesMeasureQuote.FindAllStringSubmatch(words, -1) {
		if !strings.HasSuffix(match[1], label) {
			continue
		}
		value, err := strconv.Atoi(match[2])
		if err != nil || value <= 0 || value > 300 {
			continue
		}
		if valid, _ := presalesMeasureEvidence(words, match[0], label, value); valid {
			return true
		}
	}
	return false
}

func validPresalesOpeningText(draft string) bool {
	count := utf8.RuneCountInString(draft)
	return count >= 6 && count <= 80 && strings.IndexFunc(draft, func(r rune) bool {
		return !unicode.Is(unicode.Han, r) && !strings.ContainsRune(" ，、。！？；（）,.!?-_", r) &&
			!(r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)))
	}) < 0
}
