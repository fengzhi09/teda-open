package selection

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/decision"
	"teda/internal/recall"
)

const distTolerance = 1e-4

func newProposal(reqID, decisionType string, tier int, decRes decision.Result, keys []string, latency time.Duration, at time.Time) DecisionProposal {
	return DecisionProposal{
		RequestID:         reqID,
		DecisionType:      decisionType,
		Tier:              tier,
		Provider:          decRes.Provider,
		ModelID:           decRes.Model,
		CandidateSet:      keys,
		Confidence:        nil,
		ConfidenceSource:  "unsupported",
		CalibrationStatus: "uncalibrated",
		Latency:           latency,
		CreatedAt:         at,
	}
}

// SuggestTags 调用本机通用决策模型对缺失维度提出标签建议；已有事实或人工更正的维度直接跳过。
func (s *Selector) SuggestTags(ctx context.Context, req TagSuggestionRequest) (TagSuggestionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res := TagSuggestionResult{
		SkippedDims:  map[string]string{},
		RejectedDims: map[string]string{},
	}
	if strings.TrimSpace(req.State) == "" || len(req.Dimensions) == 0 {
		return res, fmt.Errorf("%w: 打标建议需要非空状态与至少一个维度", ErrInvalidRequest)
	}
	if s.opts.General == nil {
		return res, fmt.Errorf("%w: 未配置本机通用决策模型", ErrModelMissing)
	}

	questions := map[string]decision.Question{}
	allowedKeys := map[string][]string{}
	for _, spec := range req.Dimensions {
		dim := strings.TrimSpace(spec.Dimension)
		def, ok := s.tax.Dimension(dim)
		if !ok {
			res.RejectedDims[dim] = "维度未在词表中定义"
			continue
		}
		if def.Kind == recall.DimensionScalar {
			res.SkippedDims[dim] = "标量维度由原始业务事实提供，不交模型猜测"
			continue
		}
		if req.Existing != nil {
			if m, has := req.Existing.Manual[dim]; has && !m.Cleared && !m.Unknown {
				res.SkippedDims[dim] = "该维度已有人工更正，跳过模型建议"
				continue
			}
			if f, has := req.Existing.Facts[dim]; has && !f.Unknown {
				res.SkippedDims[dim] = "该维度已有确认事实，跳过模型建议"
				continue
			}
		}
		optsMap := map[string]string{UnknownTagKey: "信息不足或无法判定，保持未知"}
		keys := []string{UnknownTagKey}
		for _, raw := range spec.CandidateIDs {
			canonical, err := s.tax.Resolve(dim, raw)
			if err != nil {
				continue
			}
			if _, dup := optsMap[canonical]; dup {
				continue
			}
			optsMap[canonical] = fmt.Sprintf("维度 %s 取值 %s", dim, canonical)
			keys = append(keys, canonical)
		}
		if len(optsMap) < 2 {
			res.SkippedDims[dim] = "缺少词表内的合法候选节点，跳过建议"
			continue
		}
		rawCriteria, err := json.Marshal(optsMap)
		if err != nil {
			return res, fmt.Errorf("%w: 编码打标选项失败: %v", ErrInvalidRequest, err)
		}
		instr := strings.TrimSpace(spec.Instructions)
		if instr == "" {
			instr = fmt.Sprintf("判断维度 %s 最匹配的标签，无法确定请选择 %s。", dim, UnknownTagKey)
		}
		slices.Sort(keys)
		allowedKeys[dim] = keys
		questions[dim] = decision.Question{Type: "choice", Instructions: instr, Criteria: rawCriteria}
	}

	if len(questions) == 0 {
		res.Summary = "所有请求维度均已确定或无需模型猜测，通用决策模型调用 0 次"
		return res, nil
	}

	start := s.opts.Now()
	decRes, err := s.opts.General.Propose(ctx, decision.Input{State: req.State, Questions: questions})
	elapsed := s.opts.Now().Sub(start)
	res.Calls = 1
	res.Latency = elapsed
	if err != nil {
		res.Summary = fmt.Sprintf("本机打标建议失败：%v", err)
		return res, fmt.Errorf("%w: %v", ErrModelMissing, err)
	}
	res.Provider, res.ModelID = decRes.Provider, decRes.Model

	for _, dim := range slices.Sorted(maps.Keys(questions)) {
		ans, ok := decRes.Answers[dim]
		keys := allowedKeys[dim]
		prop := newProposal(req.RequestID, "tag_suggestion:"+dim, TierGeneralDecision, decRes, keys, elapsed, s.opts.Now())
		if !ok {
			prop.Status, prop.Reason = ProposalQuarantined, "模型响应缺少该维度分布"
			res.Proposals = append(res.Proposals, prop)
			res.RejectedDims[dim] = prop.Reason
			continue
		}
		if err := validateDistribution(ans, keys); err != nil {
			prop.Status, prop.Reason = ProposalQuarantined, err.Error()
			res.Proposals = append(res.Proposals, prop)
			res.RejectedDims[dim] = prop.Reason
			continue
		}
		prop.Distribution = maps.Clone(ans.Distribution)
		topKey, topProb, secondProb := topTwo(ans.Distribution)
		if topKey == UnknownTagKey || topProb < s.opts.TagSuggestMinProb || topProb-secondProb < s.opts.ChoiceMinMargin {
			prop.Abstained, prop.Selected, prop.Status = true, UnknownTagKey, ProposalRejected
			prop.Reason = fmt.Sprintf("维度 %s 无法确定（最高 %s=%.2f），保留未知", dim, topKey, topProb)
			res.Proposals = append(res.Proposals, prop)
			res.Suggestions = append(res.Suggestions, recall.TagInput{Dimension: dim, Unknown: true, Reason: prop.Reason})
			continue
		}
		prop.Selected, prop.Status = topKey, ProposalAccepted
		prop.Reason = fmt.Sprintf("模型建议 %s=%s（未校准分布 %.2f）", dim, topKey, topProb)
		res.Proposals = append(res.Proposals, prop)
		res.Suggestions = append(res.Suggestions, recall.TagInput{Dimension: dim, Values: []string{topKey}, Reason: prop.Reason})
	}

	if req.ApplyToSet && req.Existing != nil && len(res.Suggestions) > 0 {
		producer := strings.TrimSpace(req.ProducerID)
		if producer == "" {
			producer = decRes.Model
		}
		if _, err := req.Existing.ApplySuggestions(s.tax, res.Suggestions, producer, s.opts.Now(), true); err != nil {
			return res, err
		}
	}
	res.Summary = fmt.Sprintf("完成 %d 个维度的本地打标建议（跳过 %d，拒绝 %d），模型 %s", len(res.Suggestions), len(res.SkippedDims), len(res.RejectedDims), res.ModelID)
	return res, nil
}

// Score 调用本机通用决策模型按给定有序量表评分，并将模型评分与人工复核物理分离。
func (s *Selector) Score(ctx context.Context, req ScoreRequest) (ScoreResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res := ScoreResult{ModelScores: map[string]ModelScoreRecord{}}
	if strings.TrimSpace(req.State) == "" || len(req.Criteria) == 0 {
		return res, fmt.Errorf("%w: 评分需要非空状态与至少一条准则", ErrInvalidRequest)
	}
	if s.opts.General == nil {
		return res, fmt.Errorf("%w: 未配置本机通用决策模型", ErrModelMissing)
	}

	questions := make(map[string]decision.Question, len(req.Criteria))
	critByID := make(map[string]ScoreCriterion, len(req.Criteria))
	for _, c := range req.Criteria {
		id := strings.TrimSpace(c.ID)
		if id == "" || strings.TrimSpace(c.Instructions) == "" || len(c.Levels) < 2 || len(c.Levels) > 10 {
			return res, fmt.Errorf("%w: 评分准则 %q 必须具备说明与 2-10 级量表", ErrInvalidRequest, id)
		}
		if _, dup := critByID[id]; dup {
			return res, fmt.Errorf("%w: 评分准则 %q 重复", ErrInvalidRequest, id)
		}
		raw, err := json.Marshal(c.Levels)
		if err != nil {
			return res, fmt.Errorf("%w: 编码评分量表失败: %v", ErrInvalidRequest, err)
		}
		critByID[id] = c
		questions[id] = decision.Question{Type: "score", Instructions: c.Instructions, Criteria: raw}
	}

	start := s.opts.Now()
	decRes, err := s.opts.General.Propose(ctx, decision.Input{State: req.State, Questions: questions})
	elapsed := s.opts.Now().Sub(start)
	res.Calls = 1
	res.Latency = elapsed
	if err != nil {
		res.Summary = fmt.Sprintf("本机评分失败：%v", err)
		return res, fmt.Errorf("%w: %v", ErrModelMissing, err)
	}
	res.Provider, res.ModelID = decRes.Provider, decRes.Model

	for _, id := range slices.Sorted(maps.Keys(critByID)) {
		c := critByID[id]
		keys := make([]string, len(c.Levels))
		for i := range c.Levels {
			keys[i] = strconv.Itoa(i)
		}
		ans, ok := decRes.Answers[id]
		if !ok {
			return res, fmt.Errorf("%w: 模型响应缺少评分项 %q", ErrModelMissing, id)
		}
		if err := validateDistribution(ans, keys); err != nil {
			return res, fmt.Errorf("%w: 评分项 %q 分布非法: %v", ErrModelMissing, id, err)
		}
		topKey, topProb, _ := topTwo(ans.Distribution)
		topIdx, _ := strconv.Atoi(topKey)
		exp := 0.0
		for i := range c.Levels {
			exp += float64(i) * ans.Distribution[strconv.Itoa(i)]
		}
		prop := newProposal(req.RequestID, "score:"+id, TierGeneralDecision, decRes, keys, elapsed, s.opts.Now())
		prop.Distribution = maps.Clone(ans.Distribution)
		prop.Selected = topKey
		prop.Status = ProposalProposed
		prop.Reason = fmt.Sprintf("准则 %s 最高档位 %s（未校准分布 %.2f，期望档位 %.2f）", id, c.Levels[topIdx], topProb, exp)
		res.ModelScores[id] = ModelScoreRecord{
			CriterionID:   id,
			Levels:        slices.Clone(c.Levels),
			Distribution:  maps.Clone(ans.Distribution),
			TopLevelIndex: topIdx,
			TopLevelLabel: c.Levels[topIdx],
			ExpectedIndex: exp,
			Proposal:      prop,
		}
	}
	res.Summary = fmt.Sprintf("完成 %d 项本机有序评分（模型 %s，未校准，与人评分开存放）", len(res.ModelScores), res.ModelID)
	return res, nil
}

// proposeChoice 在给定的有限授权候选集合内发起带弃选选项的单选，并严格校验输出边界。
func (s *Selector) proposeChoice(
	ctx context.Context,
	p Proposer,
	tier int,
	requestID string,
	state string,
	instructions string,
	pool []recall.Candidate,
	synthetic bool,
	expectedIndustryModel string,
) (DecisionProposal, string, error) {
	now := s.opts.Now()
	keys := make([]string, 0, len(pool)+1)
	criteria := make(map[string]string, len(pool)+1)
	poolSet := make(map[string]struct{}, len(pool))
	for _, c := range pool {
		keys = append(keys, c.EntryID)
		poolSet[c.EntryID] = struct{}{}
		desc := strings.TrimSpace(c.Title)
		if desc == "" {
			desc = c.EntryID
		}
		if c.Kind != "" {
			desc = fmt.Sprintf("[%s] %s", c.Kind, desc)
		}
		criteria[c.EntryID] = desc
	}
	keys = append(keys, AbstainKey)
	criteria[AbstainKey] = "现有候选均不匹配或信息不足，放弃选择并交人工确认"
	slices.Sort(keys)

	rawCriteria, err := json.Marshal(criteria)
	if err != nil {
		return DecisionProposal{}, "", fmt.Errorf("%w: 编码单选候选失败: %v", ErrInvalidRequest, err)
	}
	if strings.TrimSpace(state) == "" {
		state = "请在给定获准候选中判断最匹配的入口。"
	}

	start := s.opts.Now()
	decRes, err := p.Propose(ctx, decision.Input{
		State: state,
		Questions: map[string]decision.Question{
			"select_entry": {Type: "choice", Instructions: instructions, Criteria: rawCriteria},
		},
	})
	elapsed := s.opts.Now().Sub(start)

	prop := newProposal(requestID, "entry_selection", tier, decRes, keys, elapsed, now)
	prop.Synthetic = synthetic
	if err != nil {
		prop.Status = ProposalRejected
		prop.Reason = fmt.Sprintf("模型调用失败：%v", err)
		return prop, "", err
	}
	if tier == TierIndustryDecision {
		actual := strings.TrimSpace(decRes.Model)
		if actual == "" {
			actual = expectedIndustryModel
			prop.ModelID = actual
		}
		if decision.IsLocalGeneralModelID(actual) {
			prop.Status = ProposalQuarantined
			prop.Reason = "拒绝以通用决策模型冒充第 3 级行业微调模型"
			return prop, "", errors.New(prop.Reason)
		}
		if actual != strings.TrimSpace(expectedIndustryModel) {
			prop.Status = ProposalQuarantined
			prop.Reason = "行业微调模型与已登记的模型标识不符，已隔离"
			return prop, "", errors.New(prop.Reason)
		}
	}

	ans, ok := decRes.Answers["select_entry"]
	if !ok {
		prop.Status = ProposalQuarantined
		prop.Reason = "模型返回缺少 select_entry 答案，已隔离"
		return prop, "", errors.New(prop.Reason)
	}
	if err := validateDistribution(ans, keys); err != nil {
		prop.Status = ProposalQuarantined
		prop.Reason = fmt.Sprintf("模型输出分布非法已隔离：%v", err)
		return prop, "", err
	}
	prop.Distribution = maps.Clone(ans.Distribution)

	topKey, topProb, secondProb := topTwo(ans.Distribution)
	abstainProb := ans.Distribution[AbstainKey]
	if topKey == AbstainKey || abstainProb >= s.opts.ChoiceAbstainLimit {
		prop.Abstained = true
		prop.Selected = AbstainKey
		prop.Status = ProposalRejected
		prop.Reason = fmt.Sprintf("模型判定信息不足或无明确匹配而弃选（弃选分布 %.2f，最高 %s=%.2f）", abstainProb, topKey, topProb)
		return prop, "", nil
	}
	if _, valid := poolSet[topKey]; !valid {
		prop.Status = ProposalQuarantined
		prop.Reason = "模型选出候选集合外的未知入口，已隔离"
		return prop, "", errors.New(prop.Reason)
	}
	if topProb < s.opts.ChoiceMinProb || topProb-secondProb < s.opts.ChoiceMinMargin {
		prop.Abstained = true
		prop.Selected = ""
		prop.Status = ProposalRejected
		prop.Reason = fmt.Sprintf("模型分布未达明确阈值（最高 %s=%.2f，次高=%.2f），不强选", topKey, topProb, secondProb)
		return prop, "", nil
	}

	prop.Selected = topKey
	prop.Status = ProposalAccepted
	prop.Reason = fmt.Sprintf("模型在 %d 个获准候选中建议 %s（未校准分布 %.2f，次高 %.2f）", len(pool), topKey, topProb, secondProb)
	return prop, topKey, nil
}

func validateDistribution(ans decision.Answer, expectedKeys []string) error {
	if ans.Probability != nil {
		return errors.New("分布题不应包含布尔 probability 字段")
	}
	if len(ans.Distribution) != len(expectedKeys) {
		return fmt.Errorf("分布键数 %d 与候选数 %d 不一致", len(ans.Distribution), len(expectedKeys))
	}
	sum := 0.0
	for _, k := range expectedKeys {
		v, ok := ans.Distribution[k]
		if !ok {
			return fmt.Errorf("缺少候选键 %q", k)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
			return fmt.Errorf("候选 %q 概率值 %v 非法", k, v)
		}
		sum += v
	}
	if math.Abs(sum-1.0) > distTolerance {
		return fmt.Errorf("分布之和 %.6f 未归一化", sum)
	}
	return nil
}

func topTwo(dist map[string]float64) (string, float64, float64) {
	type kv struct {
		k string
		v float64
	}
	items := make([]kv, 0, len(dist))
	for k, v := range dist {
		items = append(items, kv{k: k, v: v})
	}
	slices.SortStableFunc(items, func(a, b kv) int {
		return cmp.Or(cmp.Compare(b.v, a.v), cmp.Compare(a.k, b.k))
	})
	if len(items) == 0 {
		return "", 0, 0
	}
	if len(items) == 1 {
		return items[0].k, items[0].v, 0
	}
	return items[0].k, items[0].v, items[1].v
}
