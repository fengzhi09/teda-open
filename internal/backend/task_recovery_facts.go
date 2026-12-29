package backend

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"teda/internal/goalbook"
	"teda/internal/goalcheck"
	"teda/internal/recall"
	"teda/internal/selection"
	"teda/internal/taskruntime"
)

var recoveryFactRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
var recoveryDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type recoveryGoalRef struct {
	GoalRef  string `json:"goal_ref"`
	Revision string `json:"revision"`
}

type recoveryFact struct {
	facet   recall.W5H
	source  string
	reason  string
	unknown string
	values  map[string]any
}

// recoveryFacts describes the live planning situation. These fields are not
// used as classification labels in knowledge search or as execution grants.
func (s *Service) recoveryFacts(g goalbook.Goal, view taskruntime.TaskView, profile *TaskProfile) ([]taskruntime.RecoveryInput, string, error) {
	who := map[string]any{}
	if profile != nil && profile.Available && profile.Ref == view.ProfileRef &&
		profile.Runtime.Digest == view.ProfileDigest && recoveryFactRef.MatchString(profile.Ref) {
		who["profile_ref"] = profile.Ref
	}

	what := map[string]any{}
	if recoveryFactRef.MatchString(g.ID) && g.ID == view.CodingGoalID && view.IsCodingSOP && view.CodingGoalRevision != "" && codingGoalText(g) != "" {
		what["task_kind"] = "coding"
		ref := recoveryGoalRef{GoalRef: g.ID, Revision: view.CodingGoalRevision}
		what["objective"] = ref
		acceptance := map[string]any{"status": "missing"}
		if len(g.Acceptance) > 0 {
			acceptance = map[string]any{"status": "selected", "ref": ref, "count": len(g.Acceptance)}
		}
		what["acceptance"] = acceptance
		if len(g.RequiredChecks) > 0 && goalcheck.ValidateRequiredChecks(g.RequiredChecks) == nil {
			ids := make([]string, 0, len(g.RequiredChecks))
			for _, check := range goalcheck.CanonicalRequiredChecks(g.RequiredChecks) {
				ids = append(ids, check.ID)
			}
			what["required_checks"] = map[string]any{"ref": ref, "ids": ids}
		}
	}

	why := map[string]any{}
	if g.ID == view.CodingGoalID && g.Suite != nil && g.Suite.Dimensions != nil && g.Suite.Dimensions.Intent != "" {
		tax, err := selection.DefaultTaxonomy()
		if err != nil {
			return nil, "", err
		}
		intent := g.Suite.Dimensions.Intent
		if canonical, err := tax.Resolve("intent", intent); err == nil && canonical == intent {
			why["confirmed_intent"] = intent
		}
	}

	when := map[string]any{}
	if view.ActiveRun != nil && !view.ActiveRun.StartedAt.IsZero() {
		when["current_run_started_at"] = view.ActiveRun.StartedAt.UTC().Format(time.RFC3339)
	}

	where := map[string]any{}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	if ws != nil && recoveryFactRef.MatchString(ws.Ref) {
		where["workspace_ref"] = ws.Ref
	}

	how, measure := map[string]any{}, map[string]any{}
	var guideRef, planRef, verifierRef, verifierRevision, measurementMode string
	if run := view.ActiveRun; run != nil {
		if guide := run.CodingPrompts.Execute; recoveryDigest.MatchString(guide.SHA256) {
			guideRef = guide.SHA256
			how["execution_guide_ref"] = guideRef
		}
		if plan := view.CodingSOP; plan != nil && plan.GoalRevision == view.CodingGoalRevision &&
			recoveryDigest.MatchString(plan.PlanDigest) && recoveryFactRef.MatchString(plan.GrantID) {
			planRef = plan.PlanDigest
			how["execution_plan_ref"] = planRef
		}

		registered := strings.TrimSpace(run.RegisteredVerifierDigest)
		if ws != nil && registered != "" && run.VerifierDigest != "" && !run.InvalidGoalAssertionBinding &&
			run.VerifierDigest == view.VerifierDigest && recoveryFactRef.MatchString(view.VerifierRef) &&
			slices.Contains(s.tasks.boundVerifiers[ws.Ref], view.VerifierRef) {
			if verifier := s.tasks.verifiers[view.VerifierRef]; verifier != nil &&
				verifierRegisteredDigest(verifier.Profile) == registered {
				verifierRef, verifierRevision = view.VerifierRef, run.VerifierDigest
				measure["verifier_ref"] = verifierRef
				measurementMode = selection.MeasurementStructuredResult
				if verifier.Profile.ExitOnly && !(verifier.Profile.ManagedAssertions && run.GoalAssertionCount > 0) {
					measurementMode = selection.MeasurementProcessExitStatus
				}
				measure["verification_mode"] = measurementMode
				assertions := map[string]any{}
				if run.GoalAssertionCount > 0 && recoveryDigest.MatchString(run.VerifierDigest) {
					assertions["goal"] = map[string]any{"verifier_digest": run.VerifierDigest, "count": run.GoalAssertionCount}
				}
				if run.SteerAssertionCount > 0 && recoveryDigest.MatchString(run.SteerAssertionDigest) {
					assertions["steer"] = map[string]any{"assertion_digest": run.SteerAssertionDigest, "count": run.SteerAssertionCount}
				}
				if len(what) > 0 && len(assertions) > 0 {
					what["assertions"] = assertions
					measure["assertion_mode"] = selection.MeasurementStructuredResult
				}
			}
		}
	}

	howMuch := map[string]any{}
	if view.ExecutionDeadline > 0 {
		howMuch["execution_time_limit"] = view.ExecutionDeadline.String()
	}
	if b := view.Budget; b != nil && b.Policy != nil && b.Policy.Enabled &&
		(b.BoundRun == "" || view.ActiveRun != nil && b.BoundRun == view.ActiveRun.Run) {
		p := b.Policy
		if p.Deadline != nil && !p.Deadline.IsZero() {
			when["configured_deadline"] = p.Deadline.UTC().Format(time.RFC3339)
		}
		for field, limit := range map[string]time.Duration{
			"call_timeout": p.CallTimeout, "idle_timeout": p.IdleTimeout, "cumulative_time_limit": p.MaxCumulative,
		} {
			if limit > 0 {
				howMuch[field] = limit.String()
			}
		}
		if p.CostEnabled && p.CostLimitMicros >= 0 && (p.Currency == "USD" || p.Currency == "CNY") {
			howMuch["reference_cost_warning_micros"] = p.CostLimitMicros
			howMuch["reference_cost_currency"] = p.Currency
		}
	}

	facts := []recoveryFact{
		{recall.W5HWho, "backend_registry", "当前已登记的规划档位", "执行档位未核实", who},
		{recall.W5HWhat, "goalbook", "当前已经确认的编程目标", "任务目标未核实", what},
		{recall.W5HWhy, "goalbook", "目标中已经确认的意图", "目标意图未确认", why},
		{recall.W5HWhen, "task_runtime", "已记录的运行时间或已设截止时间", "运行时间或截止时间未核实", when},
		{recall.W5HWhere, "backend_registry", "当前登记的工程范围", "工程范围未核实", where},
		{recall.W5HHow, "task_runtime", "当前绑定的执行指南或计划", "执行方法未核实", how},
		{recall.W5HHowMuch, "task_runtime", "当前配置中的时间限制或参考费用提醒", "本轮没有已核实的数量约束", howMuch},
		{recall.W5HHowToMeasure, "backend_registry", "当前工作区与运行共同绑定的独立验收方式", "独立验收方式未核实", measure},
	}
	inputs := make([]taskruntime.RecoveryInput, 0, len(facts))
	for _, fact := range facts {
		kind := "context_" + string(fact.facet)
		if len(fact.values) == 0 {
			missing := missingRecoveryInput(kind, fact.source, fact.unknown)
			missing.Facet = fact.facet
			inputs = append(inputs, missing)
			continue
		}
		revision := fmt.Sprint(view.Revision)
		if fact.source == "goalbook" {
			revision = view.CodingGoalRevision
		}
		var ref string
		switch fact.facet {
		case recall.W5HWhat:
			ref = g.ID
		case recall.W5HHow:
			ref = guideRef
			if ref == "" {
				ref = planRef
			}
		case recall.W5HHowToMeasure:
			ref, revision = verifierRef, verifierRevision
		}
		value, err := json.Marshal(fact.values)
		if err != nil {
			return nil, "", err
		}
		inputs = append(inputs, taskruntime.RecoveryInput{
			Entry: taskruntime.RecoveryEntry{Kind: kind, Ref: ref, Source: fact.source, Revision: revision, Reason: fact.reason, Status: "selected"},
			Facet: fact.facet, Text: string(value),
		})
	}
	return inputs, measurementMode, nil
}
