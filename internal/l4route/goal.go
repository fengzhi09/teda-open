package l4route

import (
	"context"
	"math"
	"os"
	"strings"
	"sync"

	"teda/internal/decision"
	"teda/internal/localrecall"
	"teda/internal/uiprotocol"
)

type GoalCandidate struct {
	ID        string
	Objective string
}

type GoalResult struct {
	Action string
	GoalID string
}

type goalProposer interface {
	Propose(context.Context, decision.Input) (decision.Result, error)
}

// RouteGoal proposes a destination from observable outcomes in a single project.
func RouteGoal(ctx context.Context, model goalProposer, text, answer string, candidates []GoalCandidate) GoalResult {
	ask := GoalResult{Action: uiprotocol.GoalRouteAskUser}
	if len(candidates) > 8 {
		return ask
	}

	basis := text
	if strings.TrimSpace(answer) != "" {
		basis = answer
	}
	in := goalDecisionInput(text, answer, candidates)
	proposal, err := model.Propose(ctx, in)
	if err != nil {
		return ask
	}
	forward := proposal.Answers["assignment"].Distribution
	reverse := proposal.Answers["confirmation"].Distribution
	intent := proposal.Answers["independent"].Distribution
	intentReverse := proposal.Answers["independent_reverse"].Distribution
	newLead := corroboratedGoalLead(intent, intentReverse, "A", "B")

	match, semanticNew, err := goalSemanticEvidence(ctx, basis, answer != "", candidates)
	if err != nil {
		return ask
	}
	if match >= 0 {
		key := goalCandidateKey(match)
		reverseKey := goalCandidateKey(len(candidates) - 1 - match)
		assignment := corroboratedGoalLead(forward, reverse, key, reverseKey)
		if assignment >= 0.01 || (answer != "" && (forward[key]+reverse[reverseKey])/2 >= 0.16) {
			return GoalResult{Action: uiprotocol.GoalRouteExisting, GoalID: candidates[match].ID}
		}
	}
	if semanticNew && newLead > -0.30 && (forward["A"]+reverse["B"])/2 >= 0.24 {
		return GoalResult{Action: uiprotocol.GoalRouteNew}
	}
	return ask
}

func goalDecisionInput(text, answer string, candidates []GoalCandidate) decision.Input {
	forward := map[string]string{"A": "新建独立需求", "B": "指向不明，向用户确认"}
	reverse := map[string]string{"A": forward["B"], "B": forward["A"]}
	goals := make(map[string]string, len(candidates))
	reverseGoals := make(map[string]string, len(candidates))
	for i, candidate := range candidates {
		key, reversed := goalCandidateKey(i), goalCandidateKey(len(candidates)-1-i)
		goals[key], reverseGoals[reversed] = candidate.Objective, candidate.Objective
		forward[key], reverse[reversed] = "继续已知工作 "+key, "继续已知工作 "+reversed
	}
	const independent = "单独设计或实现一个说得清楚的新功能、新模块或新成果。"
	const other = "调整已有功能，或者请求缺少必要信息。"
	const instruction = "判断当前消息是否提出可独立交付的新成果。是否位于同一工程不影响独立交付。"
	question := func(instructions string, options map[string]string) decision.Question {
		return decision.Question{Type: "choice", Instructions: instructions, Criteria: jsonValue(options)}
	}
	state := "原始消息：" + string(jsonValue(text))
	if answer != "" {
		state += "\n对归属问题的补充答复：" + string(jsonValue(answer))
	}
	return decision.Input{
		State: state,
		Questions: map[string]decision.Question{
			"assignment":          question("比对工程内已有成果。只有明确与某项成果继续时才选其编号。已知工作："+string(jsonValue(goals)), forward),
			"confirmation":        question("这条消息能明确归入哪一项？已知工作："+string(jsonValue(reverseGoals)), reverse),
			"independent":         question(instruction, map[string]string{"A": independent, "B": other}),
			"independent_reverse": question(instruction, map[string]string{"A": other, "B": independent}),
		},
	}
}

func goalCandidateKey(index int) string { return string(rune('C' + index)) }

func corroboratedGoalLead(forward, reverse map[string]float64, key, reversed string) float64 {
	lead := func(options map[string]float64, selected string) float64 {
		first := options[selected]
		var other float64
		for option, score := range options {
			if option != selected {
				other = max(other, score)
			}
		}
		return first - other
	}
	return min(lead(forward, key), lead(reverse, reversed))
}

var standaloneGoalExamples = []string{
	"请另外做一项独立功能，展示这个功能的进度，先给我一份方案。",
	"再单独开发一个新模块，为它做独立的设计方案，并交付完整功能。",
	"想同时增加一个明确的业务结果，为该功能另起一项工作并拟出方案。",
	"要在当前工程里开发另一项能力，该能力有自己的明确交付成果和验收标准。",
	"请单独设计一项新的功能，把要实现的结果与验收办法写成方案。",
	"请在同一产品下另外实现一项用户可单独使用的业务功能。",
	"我要新增一项具体的交付成果，请先拟订一份包含功能设计的方案。",
	"独立规划并交付一个具有实际用途的新模块。",
}

var ambiguousGoalExamples = []string{
	"把之前讨论的功能改一下。",
	"继续上次的方案，调整它的参数。",
	"把单位换一下，使正在处理的东西显示另一种精度。",
	"检查以前的工作，那里有些问题，修一下。",
	"继续、暂停或恢复目前的任务。",
	"只提供一个已有项目或事项的名称，没有说明要做什么。",
	"把显示的数值换成另一种单位。",
}

var goalExampleVectors struct {
	sync.Mutex
	standalone, ambiguous [][]float32
}

func goalSemanticEvidence(ctx context.Context, text string, hasAnswer bool, candidates []GoalCandidate) (int, bool, error) {
	weight := localrecall.DefaultHostModelPath()
	if err := localrecall.CheckServerBinary(localrecall.DefaultServerBinary()); err != nil {
		return -1, false, err
	}
	if _, _, err := localrecall.VerifyWeightFile(ctx, weight, localrecall.DefaultModelSpec(), true); err != nil {
		return -1, false, err
	}
	dir, err := os.MkdirTemp("", "teda-goal-route-*")
	if err != nil {
		return -1, false, err
	}
	defer os.RemoveAll(dir)
	runtime := localrecall.NewLlamaRuntime(localrecall.RuntimeConfig{RuntimeDir: dir})
	if err := runtime.Start(ctx, weight); err != nil {
		return -1, false, err
	}
	defer runtime.Stop(context.Background())

	query, err := runtime.Embed(ctx, text)
	if err != nil {
		return -1, false, err
	}
	independent, other, err := goalRouteExamples(ctx, runtime)
	if err != nil {
		return -1, false, err
	}
	var bestNew, bestAmbiguous float64
	for _, sample := range independent {
		bestNew = max(bestNew, localrecall.DotProduct(query, sample))
	}
	for _, sample := range other {
		bestAmbiguous = max(bestAmbiguous, localrecall.DotProduct(query, sample))
	}
	best, next := 0.0, 0.0
	bestIndex := -1
	for i, candidate := range candidates {
		if strings.TrimSpace(candidate.Objective) == "" {
			continue
		}
		reference, err := runtime.Embed(ctx, candidate.Objective)
		if err != nil {
			return -1, false, err
		}
		score := localrecall.DotProduct(query, reference)
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return -1, false, decision.ErrUnavailable
		}
		if score > best {
			bestIndex, best, next = i, score, best
		} else {
			next = max(next, score)
		}
	}
	confidentNew := bestNew > bestAmbiguous+0.015 && best < bestNew+0.05
	if bestIndex >= 0 && hasAnswer && best >= 0.60 && best-next >= 0.09 {
		return bestIndex, confidentNew, nil
	}
	if bestIndex >= 0 && best >= 0.66 && best-next >= 0.12 && best >= bestAmbiguous+0.05 && best >= bestNew {
		return bestIndex, confidentNew, nil
	}
	return -1, confidentNew, nil
}

func goalRouteExamples(ctx context.Context, runtime *localrecall.LlamaRuntime) ([][]float32, [][]float32, error) {
	goalExampleVectors.Lock()
	defer goalExampleVectors.Unlock()
	if goalExampleVectors.standalone != nil {
		return goalExampleVectors.standalone, goalExampleVectors.ambiguous, nil
	}
	embed := func(examples []string) ([][]float32, error) {
		vectors := make([][]float32, 0, len(examples))
		for _, example := range examples {
			vector, err := runtime.Embed(ctx, example)
			if err != nil {
				return nil, err
			}
			vectors = append(vectors, vector)
		}
		return vectors, nil
	}
	newVectors, err := embed(standaloneGoalExamples)
	if err != nil {
		return nil, nil, err
	}
	ambiguous, err := embed(ambiguousGoalExamples)
	if err != nil {
		return nil, nil, err
	}
	goalExampleVectors.standalone, goalExampleVectors.ambiguous = newVectors, ambiguous
	return newVectors, ambiguous, nil
}
