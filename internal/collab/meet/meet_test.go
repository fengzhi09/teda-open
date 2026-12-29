package meet

import (
	"errors"
	"slices"
	"testing"
)

func sampleTheme() Theme {
	return Theme{
		Why:          "synthetic why",
		WhatGoal:     "synthetic goal",
		WhatCriteria: "synthetic criteria",
		Who:          "synthetic team",
		When:         "synthetic window",
		Where:        "synthetic site",
		How:          "synthetic method",
		HowMuch:      "synthetic budget",
		HowMany:      "synthetic volume",
		Verify:       "synthetic verification",
	}
}

func TestConveneDedupeSeatsAndResolve(t *testing.T) {
	var st State
	binding := Binding{Space: "space-a", Project: "project-a", Goal: "goal-a", GoalRevision: "rev-1", Task: "task-a", AuthGeneration: "gen-1"}
	auth := Authorization{Allowed: true, Generation: "gen-1"}
	rules := []Rule{
		{Kind: RuleGovernance, Stage: "build", Event: "kickoff", Revision: "gov-1", Enabled: true, Requirement: DecisionRequired},
		{Kind: RuleIndustry, Stage: "build", Event: "kickoff", Revision: "ind-1", Enabled: true, Requirement: DecisionRecommended},
		{Kind: RuleMeeting, Stage: "build", Event: "kickoff", Revision: "meet-1", Enabled: true, Requirement: DecisionNone},
	}
	positions := []Position{
		{ID: "planning", Revision: "r1", Required: true, Dependency: "dependency-planning"},
		{ID: "program", Revision: "r1", Required: true, Dependency: "dependency-program"},
	}
	instances := []Instance{
		{ID: "planning-a", PositionID: "planning", PositionRevision: "r1"},
		{ID: "planning-b", PositionID: "planning", PositionRevision: "r1"},
		{ID: "program-a", PositionID: "program", PositionRevision: "r1"},
		{ID: "program-b", PositionID: "program", PositionRevision: "r1"},
	}
	report := Report{CommandNo: "cmd-1", Source: "host-a", Stage: "build", Object: "artifact", Question: "ready", EventKind: "kickoff", Event: "evt-1", Theme: sampleTheme(), Params: "budget=1"}
	in := ConveneInput{Binding: binding, Auth: auth, Rules: rules, Positions: positions, Instances: instances, Report: report, HostAgrees: true, BudgetOK: true}
	first, err := Convene(&st, in)
	if err != nil {
		t.Fatalf("Convene() error = %v", err)
	}
	if first.Decision != DecisionRequired || !first.Convened {
		t.Fatalf("first result = %+v, want required and convened", first)
	}
	if len(first.Topic.Seats) != 2 {
		t.Fatalf("seats = %d, want 2", len(first.Topic.Seats))
	}
	report2 := report
	report2.CommandNo = "cmd-2"
	report2.Source = "host-b"
	report2.Params = "budget=2"
	second, err := Convene(&st, ConveneInput{Binding: binding, Auth: auth, Rules: rules, Positions: positions, Instances: instances, Report: report2, HostAgrees: true, BudgetOK: true})
	if err != nil {
		t.Fatalf("second Convene() error = %v", err)
	}
	if second.Topic.ID != first.Topic.ID {
		t.Fatalf("same event created a new topic: %q vs %q", first.Topic.ID, second.Topic.ID)
	}
	if len(second.Topic.Reports) != 2 || second.Topic.Reports[0].CommandNo != "cmd-1" || second.Topic.Reports[1].Source != "host-b" {
		t.Fatalf("reports = %+v, want preserved commands and sources", second.Topic.Reports)
	}
	res, err := Resolve(&st, ResolveInput{Binding: binding, Auth: auth, TopicID: first.Topic.ID, Resolution: "synthetic resolution"})
	if !errors.Is(err, ErrMissingOpinion) {
		t.Fatalf("Resolve() error = %v, want ErrMissingOpinion", err)
	}
	if res.Resolved {
		t.Fatal("Resolve() marked topic resolved without required opinions")
	}
	if len(res.MissingDependencies) != 2 || res.MissingDependencies[0] != "dependency-planning" || res.MissingDependencies[1] != "dependency-program" {
		t.Fatalf("missing dependencies = %v, want original task dependencies", res.MissingDependencies)
	}
	var oldPlanning, oldProgram EvidenceRequest
	for _, req := range second.Topic.Requests {
		switch req.PositionID {
		case "planning":
			oldPlanning = req
		case "program":
			oldProgram = req
		}
	}
	if oldPlanning.ID == "" || oldProgram.ID == "" {
		t.Fatalf("requests = %+v, want planning and program requests", second.Topic.Requests)
	}
	if _, err := SubmitEvidence(&st, EvidenceInput{
		Binding: binding, Auth: auth, Positions: positions, TopicID: first.Topic.ID,
		RequestID: oldPlanning.ID, PositionID: oldPlanning.PositionID, PositionRevision: oldPlanning.PositionRevision,
		Evidence: []string{"evidence:planning"},
	}); err != nil {
		t.Fatalf("SubmitEvidence(planning) error = %v", err)
	}

	nextPositions := []Position{
		{ID: "planning", Revision: "r1", Required: true, Dependency: "dependency-planning"},
		{ID: "program", Revision: "r2", Required: true, Dependency: "dependency-program"},
	}
	nextInstances := []Instance{
		{ID: "planning-a", PositionID: "planning", PositionRevision: "r1"},
		{ID: "planning-b", PositionID: "planning", PositionRevision: "r1"},
		{ID: "program-a", PositionID: "program", PositionRevision: "r2"},
		{ID: "program-b", PositionID: "program", PositionRevision: "r2"},
	}
	report3 := report
	report3.CommandNo = "cmd-3"
	report3.Source = "host-c"
	if _, err := Convene(&st, ConveneInput{Binding: binding, Auth: auth, Rules: rules, Positions: nextPositions, Instances: nextInstances, Report: report3, HostAgrees: true, BudgetOK: true}); !errors.Is(err, ErrSeatRevisionChanged) {
		t.Fatalf("Convene() with changed revision error = %v, want ErrSeatRevisionChanged", err)
	}

	resolicit := ResolicitInput{
		Binding: binding, Auth: auth, TopicID: first.Topic.ID, CommandNo: "resolicit-1",
		ExpectedRound: 1, Positions: nextPositions, Instances: nextInstances,
		HostAgrees: true, BudgetOK: true,
	}
	deniedAuth := auth
	deniedAuth.Allowed = false
	denied := resolicit
	denied.Auth = deniedAuth
	if _, err := Resolicit(&st, denied); !errors.Is(err, ErrAuth) {
		t.Fatalf("Resolicit() with denied auth error = %v, want ErrAuth", err)
	}
	continued, err := Resolicit(&st, resolicit)
	if err != nil {
		t.Fatalf("Resolicit() error = %v", err)
	}
	if !continued.Convened || continued.Topic.Round != 2 || len(continued.Topic.Requests) != 4 {
		t.Fatalf("Resolicit() = %+v, want convened round 2 with four requests", continued)
	}

	var oldPlan, oldProg, newPlan, newProg EvidenceRequest
	oldOpinionPreserved := false
	for _, req := range continued.Topic.Requests {
		switch {
		case req.Round == 1 && req.PositionID == "planning":
			oldPlan = req
			if slices.Equal(req.Evidence, []string{"evidence:planning"}) {
				oldOpinionPreserved = true
			}
		case req.Round == 1 && req.PositionID == "program":
			oldProg = req
		case req.Round == 2 && req.PositionID == "planning":
			newPlan = req
		case req.Round == 2 && req.PositionID == "program":
			newProg = req
		}
	}
	if !oldOpinionPreserved || oldPlan.ID == "" || oldProg.ID == "" || newPlan.ID == "" || newProg.ID == "" ||
		newPlan.ID == oldPlan.ID || newPlan.PositionRevision != "r1" || newProg.PositionRevision != "r2" {
		t.Fatalf("resolicited requests = %+v, want old and new rounds preserved", continued.Topic.Requests)
	}

	missing, err := Resolve(&st, ResolveInput{Binding: binding, Auth: auth, TopicID: first.Topic.ID, Resolution: "synthetic resolution"})
	if !errors.Is(err, ErrMissingOpinion) || len(missing.MissingDependencies) != 2 ||
		missing.MissingDependencies[0] != "dependency-planning" || missing.MissingDependencies[1] != "dependency-program" {
		t.Fatalf("Resolve() after resolicit = %+v, %v; want two current dependencies", missing, err)
	}

	replayed, err := Resolicit(&st, resolicit)
	if err != nil || !replayed.Convened || replayed.Topic.Round != 2 || len(replayed.Topic.Requests) != 4 {
		t.Fatalf("replayed Resolicit() = %+v, %v; want round 2 unchanged", replayed, err)
	}
	conflicting := resolicit
	conflicting.ExpectedRound = 2
	if _, err := Resolicit(&st, conflicting); !errors.Is(err, ErrConflict) {
		t.Fatalf("Resolicit() with same command and changed params error = %v, want ErrConflict", err)
	}

	if _, err := Convene(&st, ConveneInput{Binding: binding, Auth: auth, Rules: rules, Positions: positions, Instances: instances, Report: report2, HostAgrees: true, BudgetOK: true}); !errors.Is(err, ErrSeatRevisionChanged) {
		t.Fatalf("replayed old Convene() error = %v, want ErrSeatRevisionChanged", err)
	}

	for _, req := range []EvidenceRequest{oldPlan, oldProg} {
		_, err := SubmitEvidence(&st, EvidenceInput{
			Binding: binding, Auth: auth, Positions: nextPositions, TopicID: first.Topic.ID,
			RequestID: req.ID, PositionID: req.PositionID, PositionRevision: req.PositionRevision,
			Evidence: []string{"evidence:late"},
		})
		if err == nil {
			t.Fatalf("SubmitEvidence() accepted old round request %+v", req)
		}
	}
	for _, req := range []EvidenceRequest{newPlan, newProg} {
		_, err := SubmitEvidence(&st, EvidenceInput{
			Binding: binding, Auth: auth, Positions: nextPositions, TopicID: first.Topic.ID,
			RequestID: req.ID, PositionID: req.PositionID, PositionRevision: req.PositionRevision,
			Evidence: []string{"evidence:" + req.PositionID + "-r2"},
		})
		if err != nil {
			t.Fatalf("SubmitEvidence(%s round 2) error = %v", req.PositionID, err)
		}
	}
	minutes := ResolveInput{
		Binding: binding, Auth: auth, TopicID: first.Topic.ID, CommandNo: "resolve-1",
		Resolution: "synthetic resolution",
	}
	empty, err := Resolve(&st, minutes)
	if !errors.Is(err, ErrIncompleteResolution) {
		t.Fatalf("Resolve() error = %v, want ErrIncompleteResolution", err)
	}
	if empty.Resolved {
		t.Fatal("Resolve() marked topic resolved without assignments, samples and review owner")
	}
	if want := []string{"assignments", "verification-samples", "review-owner"}; !slices.Equal(empty.MissingFields, want) {
		t.Fatalf("missing fields = %v, want %v", empty.MissingFields, want)
	}
	minutes.Assignments = []Assignment{
		{PositionID: "planning", Task: "publish plan"},
		{PositionID: "program", Task: "publish program"},
		{PositionID: "planning", Task: "publish plan"},
	}
	minutes.VerificationSamples = []string{"sample-plan", "sample-program"}
	minutes.ReviewOwner = "host-a"
	done, err := Resolve(&st, minutes)
	if err != nil || !done.Resolved {
		t.Fatalf("Resolve() = %+v, %v; want resolved", done, err)
	}
	want := []ActionItem{
		{TaskID: "task-a", PositionID: "planning", Work: "publish plan"},
		{TaskID: "task-a", PositionID: "program", Work: "publish program"},
	}
	if len(done.ActionItems) != len(want) {
		t.Fatalf("action items = %+v, want one per distinct position and work", done.ActionItems)
	}
	for i, item := range done.ActionItems {
		if item.ID == "" || item.TaskID != want[i].TaskID || item.PositionID != want[i].PositionID || item.Work != want[i].Work {
			t.Fatalf("action item = %+v, want %+v with a stable ID", item, want[i])
		}
	}
	replay, err := Resolve(&st, minutes)
	if err != nil || !replay.Resolved {
		t.Fatalf("replayed Resolve() = %+v, %v; want resolved", replay, err)
	}
	if !slices.Equal(replay.ActionItems, done.ActionItems) {
		t.Fatalf("replayed action items = %+v, want %+v", replay.ActionItems, done.ActionItems)
	}
	ended, err := Resolicit(&st, resolicit)
	if err != nil || ended.Convened || !ended.Ended || ended.Topic.Round != 2 || len(ended.Topic.Requests) != 4 {
		t.Fatalf("Resolicit() after resolution = %+v, %v; want ended receipt for round 2", ended, err)
	}
}
