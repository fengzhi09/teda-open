package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/knowledge"
	"teda/internal/knowledgeclient"
	"teda/internal/selection"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

const recoveryInputBytes = 4096

// resolveTaskRecovery rechecks the live Goal and reads only evidence explicitly
// scoped for the new coding planner, using the existing knowledge credentials.
func (s *Service) resolveTaskRecovery(ctx context.Context, view taskruntime.TaskView) ([]taskruntime.RecoveryInput, error) {
	if view.RecoveryContext == nil || view.ActiveRun == nil ||
		view.RecoveryContext.Run != view.ActiveRun.Run || view.RecoveryContext.GrantEpoch != view.GrantEpoch {
		return nil, taskruntime.ErrRevision
	}
	profile := s.tasks.steerProfileByRuntime(view.ProfileRef, view.ProfileDigest)
	if profile == nil || !profile.Available {
		return nil, fmt.Errorf("%w: 恢复输入的接收执行档位已变化", taskruntime.ErrRevision)
	}
	if prob := s.validateBoundCodingGoalActive(ctx, view); prob != nil {
		return nil, fmt.Errorf("%w: 恢复输入的目标、授权或工作区已变化", taskruntime.ErrRevision)
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return nil, taskruntime.ErrRevision
	}
	g, err := st.GetGoal(view.CodingGoalID)
	if err != nil || !codingGoalLinkMatches(g, view) || codingGoalText(g) != strings.TrimSpace(view.Goal) ||
		g.Status != goalbook.GoalActive || g.PendingQuestion != nil {
		return nil, taskruntime.ErrRevision
	}

	inputs, measurement, err := s.recoveryFacts(g, view, profile)
	if err != nil {
		return nil, err
	}
	if measurement != "" {
		entry := taskruntime.RecoveryEntry{
			Kind: "measurement_step", Source: "authorized_suite_catalog", Status: "missing",
			Reason: "未核实可选用的独立验收步骤",
		}
		if s.verifyCodingMeasurementStep(ctx, measurement) == nil {
			entry.Ref = selection.EntryCodingVerifyDAG
			entry.Revision = selection.DualSceneTaxonomyRevision
			entry.Reason = "independent_measurement_method"
			entry.Status = "selected"
		}
		inputs = append(inputs, taskruntime.RecoveryInput{Entry: entry})
	}
	var dims []boardDimEntry
	if g.Suite != nil && g.Suite.Dimensions != nil {
		dims = activeBoardDimEntries(*fromGoalbookDimensions(g.Suite.Dimensions))
	}
	required := make(map[string][]string, len(dims)+1)
	tags := make(map[string]string, len(dims))
	for _, dim := range dims {
		required[dim.key] = []string{dim.value}
		tags[dim.key] = dim.value
	}
	if len(tags) > 0 {
		data, err := json.Marshal(tags)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, selectedGoalRecoveryInput("verified_tags", "confirmed_goal_dimensions", view, string(data)))
	} else {
		inputs = append(inputs, missingRecoveryInput("verified_tags", "goalbook", "confirmed_dimensions_unavailable"))
	}
	if len(g.Constraints) > 0 || len(g.Acceptance) > 0 {
		data, err := json.Marshal(struct {
			Constraints []string `json:"constraints,omitempty"`
			Acceptance  []string `json:"acceptance,omitempty"`
		}{g.Constraints, g.Acceptance})
		if err != nil {
			return nil, err
		}
		if len(data) <= recoveryInputBytes {
			inputs = append(inputs, selectedGoalRecoveryInput("goal_constraints", "current_goal_constraints_and_acceptance", view, string(data)))
		} else {
			inputs = append(inputs, missingRecoveryInput("goal_constraints", "goalbook", "recovery_input_limit"))
		}
	}
	knowledgeInputs := s.readRecoveryKnowledge(ctx, view, required)
	latest, err := st.GetGoal(g.ID)
	if err != nil || latest.SpecRevision != g.SpecRevision || latest.Status != goalbook.GoalActive || latest.PendingQuestion != nil {
		return nil, taskruntime.ErrRevision
	}
	return append(inputs, knowledgeInputs...), nil
}

func selectedGoalRecoveryInput(kind, reason string, view taskruntime.TaskView, text string) taskruntime.RecoveryInput {
	return taskruntime.RecoveryInput{Entry: taskruntime.RecoveryEntry{
		Kind: kind, Ref: view.CodingGoalID, Revision: view.CodingGoalRevision, Source: "goalbook",
		Reason: reason, Status: "selected",
	}, Text: text}
}

func missingRecoveryInput(kind, source, reason string) taskruntime.RecoveryInput {
	return taskruntime.RecoveryInput{Entry: taskruntime.RecoveryEntry{
		Kind: kind, Source: source, Reason: reason, Status: "missing",
	}}
}

func (s *Service) readRecoveryKnowledge(ctx context.Context, view taskruntime.TaskView, required map[string][]string) []taskruntime.RecoveryInput {
	kinds := []string{knowledge.ResourceKindKnowledge, knowledge.ResourceKindExperience}
	source := "knowledge_service"
	missing := func(reason string) []taskruntime.RecoveryInput {
		return []taskruntime.RecoveryInput{missingRecoveryInput(kinds[0], source, reason), missingRecoveryInput(kinds[1], source, reason)}
	}
	// Recovery sends evidence to this specific planning profile. Ordinary UI
	// retrieval grants and grants for other tasks or profiles cannot authorize it.
	k := s.knowledge
	if k == nil || !k.configured() {
		return missing("source_unavailable")
	}
	if k.taskID != view.ID || k.purpose != "coding_recovery:"+view.ProfileRef {
		return missing("recovery_delivery_not_authorized")
	}
	if len(required) == 0 {
		return missing("confirmed_dimensions_unavailable")
	}

	pools := make([]knowledge.SearchOutput, len(kinds))
	for i, kind := range kinds {
		dimensions := maps.Clone(required)
		dimensions[knowledge.DimensionResourceKind] = []string{kind}
		out, err := k.client.SearchWithOptions(ctx, knowledgeclient.SearchOptions{
			Query:              truncateRunesUTF8(view.Goal, resourceQueryMaxRunes),
			RequiredDimensions: dimensions,
			ObjectScope:        map[string]string{"goal_id": view.CodingGoalID},
			Limit:              3,
		})
		if err != nil {
			return missing(recoveryLookupGap(err))
		}
		if i != 0 && !sameKnowledgeViewRevision(out.View, pools[0].View) {
			return missing("authorization_or_catalog_changed")
		}
		pools[i] = out
	}

	var inputs []taskruntime.RecoveryInput
	for i, kind := range kinds {
		hits := pools[i]
		j := slices.IndexFunc(hits.Items, func(h knowledge.Hit) bool {
			return knowledgeHitEligibleForSuggestion(h, true) &&
				slices.Contains(h.MatchedDimensions, knowledge.DimensionResourceKind) &&
				matchesRecoveryDimensions(h, required)
		})
		if j < 0 {
			inputs = append(inputs, missingRecoveryInput(kind, source, "verified_match_unavailable"))
			continue
		}
		h := hits.Items[j]
		fetched, err := k.client.Fetch(ctx, h, hits.View)
		if err != nil {
			return missing(recoveryLookupGap(err))
		}
		if len(fetched.Text) > recoveryInputBytes {
			inputs = append(inputs, missingRecoveryInput(kind, source, "recovery_input_limit"))
			continue
		}
		inputs = append(inputs, taskruntime.RecoveryInput{
			Entry: taskruntime.RecoveryEntry{
				Kind: kind, Ref: shortHash("evidence-", fetched.EvidenceRef+"\x00"+fetched.Source.SpanDigest, 32),
				Revision: fmt.Sprintf("item-%d:auth-%d:binding-%d:policy-%d", h.Revision, hits.View.AuthorizationRevision, hits.View.TaskBindingRevision, hits.View.DeliveryPolicyRevision),
				Source:   source, Reason: "verified_scope_and_confirmed_dimensions", Status: "selected",
			}, Text: fetched.Text,
		})
	}
	return inputs
}

func matchesRecoveryDimensions(hit knowledge.Hit, required map[string][]string) bool {
	for key := range required {
		if !slices.Contains(hit.MatchedDimensions, key) {
			return false
		}
	}
	return true
}

func recoveryLookupGap(err error) string {
	var p *knowledgeclient.Error
	if errors.As(err, &p) {
		switch p.Code {
		case "AccessDenied":
			return "recovery_delivery_not_authorized"
		case "StaleSelection", "CursorStale":
			return "authorization_or_catalog_changed"
		case "EvidenceUnavailable", "NeedsRestore":
			return "verified_match_unavailable"
		}
	}
	return "source_unavailable"
}

func projectRecoveryContext(in *taskruntime.RecoveryContext) *uiprotocol.TaskRecoveryContextOut {
	if in == nil {
		return nil
	}
	out := &uiprotocol.TaskRecoveryContextOut{
		GoalID: in.GoalID, GoalRevision: in.GoalRevision, SourceRun: string(in.SourceRun),
		Run: string(in.Run), GrantEpoch: in.GrantEpoch, Status: in.Status, Dispatch: string(in.Dispatch),
		Entries: make([]uiprotocol.TaskRecoveryEntryOut, 0, len(in.Entries)),
	}
	for _, e := range in.Entries {
		out.Entries = append(out.Entries, uiprotocol.TaskRecoveryEntryOut(e))
	}
	return out
}

func (s *Service) registeredRecoveryInputs(view taskruntime.TaskView) bool {
	if len(view.SourceReadOnly) == 0 {
		return true
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	if ws == nil {
		return false
	}
	for _, source := range view.SourceReadOnly {
		if !slices.ContainsFunc(ws.ReadOnly, func(r TaskReadRoot) bool {
			return cleanRealPath(r.Path) == source
		}) {
			return false
		}
	}
	return true
}
