// Package l4route assigns a submitted objective to a project using the local decision engine.
package l4route

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"unicode"

	"teda/internal/decision"
)

const (
	maxProjects      = 8
	DefaultThreshold = 75

	actionNew      = "new"
	actionExisting = "existing"
	actionAsk      = "ask"

	newKey         = "A"
	askKey         = "B"
	preferred      = "preferred"
	confirmation   = "confirmation"
	action         = "action"
	reversedAction = "reversed_action"
)

type Project struct {
	ID       string
	Label    string
	Revision uint64
}

type Result struct {
	Action    string   `json:"action"`
	ProjectID string   `json:"project_id,omitempty"`
	Confusion *float64 `json:"confusion,omitempty"`
	Threshold int      `json:"threshold"`
	Reason    string   `json:"reason"`
	Provider  string   `json:"provider"`
	Model     string   `json:"model,omitempty"`
}

// Route reads only the submitted objective and the host's authorized project snapshot.
func Route(ctx context.Context, engine *decision.Engine, objective string, projects []Project, threshold int) Result {
	if ctx == nil {
		ctx = context.Background()
	}
	return route(ctx, engine.Propose, hasIndependentObjective, objective, projects, threshold)
}

func route(
	ctx context.Context,
	propose func(context.Context, decision.Input) (decision.Result, error),
	checkObjective func(context.Context, string) (bool, error),
	objective string,
	projects []Project,
	threshold int,
) Result {
	if len(projects) > maxProjects {
		return Result{
			Action: actionAsk, Threshold: threshold, Provider: "none",
			Reason: "当前工程清单的候选过多，请指定已有项目或选择新建。",
		}
	}

	mentions := namedProjects(objective, projects)
	input := decisionInput(objective, projects, len(mentions) > 0)
	model, err := propose(ctx, input)
	if err != nil || !decision.IsLocalGeneralModel(model.Provider, model.Model) || model.FallbackReason != "" || ctx.Err() != nil {
		return unavailable(model, threshold)
	}
	winner, lead := bestOption(model.Answers[preferred].Distribution)
	confusion := confusionFromLead(lead)
	result := Result{
		Action: actionAsk, Confusion: &confusion, Threshold: threshold,
		Reason:   "本机决策模型对照当前工程清单后，归属信号仍然接近，请选择项目。",
		Provider: model.Provider, Model: model.Model,
	}
	if winner == askKey {
		confusion = 100
		result.Reason = "本机决策模型对照当前工程清单后建议确认项目归属。"
		return result
	}
	if len(mentions) > 0 {
		result = resolveNamedProject(result, winner, mentions, projects, model.Answers[confirmation].Distribution, objective)
		if result.Action != actionExisting {
			return result
		}
		if model.Provider == "valen" {
			intent, err := propose(ctx, continuationInput(objective))
			if err != nil || ctx.Err() != nil || !sameDecisionModel(model, intent) {
				return unavailable(model, threshold)
			}
			forward := intent.Answers[action].Distribution[newKey]
			reversed := intent.Answers[reversedAction].Distribution[askKey]
			confusion := combinedActionConfusion(*result.Confusion, forward, reversed)
			result.Confusion = &confusion
			if confusion >= float64(result.Threshold) {
				result.Action, result.ProjectID = actionAsk, ""
				result.Reason = "尚未确认原始需求包含明确动作，请补充要处理的工作。"
				return result
			}
			result.Reason = "本机决策模型确认需求包含明确动作，且两道归属题均指向同一工程。"
		}
		independent, err := checkObjective(ctx, objective)
		switch {
		case err != nil || ctx.Err() != nil:
			result.Action, result.ProjectID = actionAsk, ""
			result.Reason = "本机语义模型未能核对原始目标，请选择项目。"
		case independent:
			result.Action, result.ProjectID = actionAsk, ""
			result.Reason = "请确认要继续同名的已有项目，还是新建独立项目。"
		}
		return result
	}
	if winner != newKey {
		result.Reason = "本机决策模型判断需求可能属于已有项目，但原始需求未明确指认唯一工程，请选择项目。"
		return result
	}
	intent, err := propose(ctx, actionInput(objective))
	if err != nil || ctx.Err() != nil || !sameDecisionModel(model, intent) {
		return unavailable(model, threshold)
	}
	result = resolveNewProject(result, intent.Answers[action].Distribution[newKey], intent.Answers[reversedAction].Distribution[askKey])
	independent, err := checkObjective(ctx, objective)
	switch {
	case err != nil || ctx.Err() != nil:
		result.Action = actionAsk
		result.Reason = "本机语义模型未能核对新目标，请选择已有项目或确认新建。"
	case !independent:
		result.Action = actionAsk
		result.Reason = "原始需求尚未明确独立的新交付目标，请选择项目。"
	}
	return result
}

func decisionInput(objective string, projects []Project, named bool) decision.Input {
	aliases := make(map[string]string, len(projects))
	labels := make([]string, 0, len(projects))
	options := map[string]string{newKey: "为完整的独立工作目标新建项目", askKey: "请求信息不足，等待澄清"}
	confirm := map[string]string{newKey: "需要为独立需求新建项目", askKey: "请求用户澄清项目归属"}
	for index, project := range projects {
		key := projectKey(index)
		if named {
			labels = append(labels, project.Label)
			option := "继续已有项目「" + project.Label + "」"
			options[key], confirm[key] = option, option
		} else {
			// Long display names can contain earlier objectives. Keep them in the state
			// and use their aliases in the options so they do not repeat as action text.
			aliases[key] = project.Label
			options[key] = "继续已有项目 " + key
		}
	}
	questions := map[string]decision.Question{
		preferred: {Type: "choice", Instructions: "把用户的请求分配给适当的项目。", Criteria: jsonValue(options)},
	}
	projectState := jsonValue(aliases)
	if named {
		projectState = jsonValue(labels)
		questions[confirmation] = decision.Question{
			Type: "choice", Instructions: "这个需求明确属于什么？", Criteria: jsonValue(confirm),
		}
	}
	return decision.Input{
		State: "用户原话：" + string(jsonValue(objective)) + "\n已有项目：" + string(projectState), Questions: questions,
	}
}

func actionInput(objective string) decision.Input {
	const newWork = "规划或开发具有明确用途的新项目。"
	const existingWork = "整理、修改、移动或询问已有成果。"
	const instructions = "请给用户当前要求执行的动作分类。"
	return pairedActionInput(objective, instructions, newWork, existingWork)
}

func continuationInput(objective string) decision.Input {
	const instructions = "用户原话是否明确提出要做的事？"
	const work = "明确要求一项操作，例如修改已有功能、整理资料或回答问题。"
	const title = "只提供名称、标题、日期或说明，没有要求执行操作。"
	return pairedActionInput(objective, instructions, work, title)
}

func pairedActionInput(objective, instructions, preferredAction, otherAction string) decision.Input {
	return decision.Input{
		State: "用户原话：" + string(jsonValue(objective)),
		Questions: map[string]decision.Question{
			action: {
				Type: "choice", Instructions: instructions,
				Criteria: jsonValue(map[string]string{newKey: preferredAction, askKey: otherAction}),
			},
			reversedAction: {
				Type: "choice", Instructions: instructions,
				Criteria: jsonValue(map[string]string{newKey: otherAction, askKey: preferredAction}),
			},
		},
	}
}

func projectKey(index int) string { return string(rune('C' + index)) }

func jsonValue(value any) json.RawMessage {
	raw, _ := json.Marshal(value)
	return raw
}

func resolveNamedProject(result Result, winner string, mentions []int, projects []Project, confirmation map[string]float64, objective string) Result {
	confirmed, lead := bestOption(confirmation)
	if winner != confirmed {
		confusion := 100.0
		result.Confusion = &confusion
		result.Reason = "本机决策模型对照当前工程清单的两道归属题结论不一致，请选择项目。"
		return result
	}

	confusion := max(*result.Confusion, confusionFromLead(lead))
	result.Confusion = &confusion
	if len(mentions) != 1 || winner != projectKey(mentions[0]) {
		result.Reason = "本机决策模型的判断与原始需求中提到的工程未能确认同一归属，请选择项目。"
		return result
	}
	project := projects[mentions[0]]
	if !moreThanTitle(objective, project.Label) {
		result.Reason = "原始需求只有工程名称，请补充要处理的工作。"
		return result
	}
	if confusion < float64(result.Threshold) {
		result.Action, result.ProjectID = actionExisting, project.ID
		result.Reason = "本机决策模型的两道归属题均指向原始需求中唯一提到的工程。"
	}
	return result
}

func resolveNewProject(result Result, forward, reversed float64) Result {
	confusion := combinedActionConfusion(*result.Confusion, forward, reversed)
	result.Confusion = &confusion
	if confusion < float64(result.Threshold) {
		result.Action = actionNew
		result.Reason = "本机决策模型对照当前工程清单和原始需求的动作后，判断这是一项独立的新工作。"
	} else {
		result.Reason = "本机决策模型尚未确认原始需求包含独立的新交付目标，请选择项目。"
	}
	return result
}

func combinedActionConfusion(candidateConfusion, forward, reversed float64) float64 {
	// Average the support under both option assignments. An even split carries
	// no evidence for new work. A 50-point lead saturates the action signal.
	support := (forward + reversed) / 2
	actionLead := max(0, min(1, (2*support-1)/0.50))
	if min(forward, reversed) <= 0.5 {
		actionLead = 0
	}
	return max(candidateConfusion, confusionFromLead(actionLead))
}

func confusionFromLead(lead float64) float64 {
	return math.Round(10000*(1-lead)) / 100
}

// bestOption measures the relative lead over the runner-up. A lead of one fifth
// of their combined support saturates the lead signal.
func bestOption(distribution map[string]float64) (string, float64) {
	var key string
	var first, second float64
	for id, score := range distribution {
		switch {
		case score > first:
			key, first, second = id, score, first
		case score > second:
			second = score
		}
	}
	if first == second {
		return askKey, 0
	}
	return key, min(1, (first-second)/((first+second)*0.20))
}

func namedProjects(objective string, projects []Project) []int {
	objective = strings.ToLower(objective)
	var matches []int
	for index, project := range projects {
		label := strings.ToLower(strings.TrimSpace(project.Label))
		if label != "" && strings.Contains(objective, label) {
			matches = append(matches, index)
		}
	}
	return matches
}

func moreThanTitle(objective, label string) bool {
	remainder := strings.ReplaceAll(strings.ToLower(objective), strings.ToLower(strings.TrimSpace(label)), "")
	return strings.ContainsFunc(remainder, func(r rune) bool {
		return unicode.IsLetter(r)
	})
}

func sameDecisionModel(first, second decision.Result) bool {
	return first.Provider == second.Provider && first.Model == second.Model && second.FallbackReason == ""
}

func unavailable(model decision.Result, threshold int) Result {
	result := Result{
		Action: actionAsk, Threshold: threshold, Provider: "none",
		Reason: "本机决策模型未返回有效评分，请指定已有项目或选择新建。",
	}
	if decision.IsLocalGeneralModel(model.Provider, model.Model) {
		result.Provider, result.Model = model.Provider, model.Model
	}
	return result
}

// ChangedProjects discards a proposal made against an outdated candidate snapshot.
func ChangedProjects(result Result) Result {
	result.Action, result.ProjectID, result.Confusion = actionAsk, "", nil
	result.Reason = "评分期间当前工程清单发生变化，请重新检查归属或选择项目。"
	return result
}

// ChangedThreshold discards a proposal scored before a threshold change.
func ChangedThreshold(result Result, threshold int) Result {
	result.Action, result.ProjectID, result.Confusion = actionAsk, "", nil
	result.Threshold = threshold
	result.Reason = "评分期间归属评分阈值发生变化，请重新检查归属或选择项目。"
	return result
}
