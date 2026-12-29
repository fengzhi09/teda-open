package meet

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const (
	DecisionRequired    = "required"
	DecisionRecommended = "recommended"
	DecisionNone        = "none"
	RuleGovernance      = "governance"
	RuleIndustry        = "industry"
	RuleMeeting         = "meeting"

	dependencyBudget    = "budget"
	dependencyAgreement = "host-agreement"
	dependencyPositions = "required-positions"
	fieldAssignments    = "assignments"
	fieldSamples        = "verification-samples"
	fieldReviewOwner    = "review-owner"
	operationConvene    = "convene"
	operationResolve    = "resolve"
	operationReview     = "review"
	operationResolicit  = "resolicit"
)

var (
	ErrInvalid              = errors.New("meet: invalid input")
	ErrAuth                 = errors.New("meet: unauthorized")
	ErrStale                = errors.New("meet: stale authorization")
	ErrScope                = errors.New("meet: out of scope")
	ErrConflict             = errors.New("meet: command conflict")
	ErrMissingOpinion       = errors.New("meet: required opinion missing")
	ErrBorrowedSeat         = errors.New("meet: evidence request belongs to another seat")
	ErrNotFound             = errors.New("meet: not found")
	ErrIncompleteResolution = errors.New("meet: incomplete resolution")
	ErrSeatRevisionChanged  = errors.New("meet: seat revision changed; resolicit required")
)

type State struct {
	Topics   map[string]Topic
	Commands map[string]string

	CurrentAuth map[string]string
	RetiredAuth map[string]bool
}

type Binding struct {
	Space          string
	Project        string
	Goal           string
	GoalRevision   string
	Task           string
	AuthGeneration string
}

type Authorization struct {
	Allowed    bool
	Generation string
}

type Rule struct {
	Kind        string
	Stage       string
	Event       string
	Revision    string
	Enabled     bool
	Requirement string
}

type RuleHit struct {
	Kind        string
	Revision    string
	Requirement string
}

type Theme struct {
	Why          string
	WhatGoal     string
	WhatCriteria string
	Who          string
	When         string
	Where        string
	How          string
	HowMuch      string
	HowMany      string
	Verify       string
}

type Position struct {
	ID         string
	Revision   string
	Required   bool
	Dependency string
}

type Instance struct {
	ID               string
	PositionID       string
	PositionRevision string
}

type Seat struct {
	PositionID       string
	PositionRevision string
	Required         bool
	Dependency       string
}

type Report struct {
	CommandNo string
	Source    string
	Stage     string
	Object    string
	Question  string
	EventKind string
	Event     string
	Theme     Theme
	Params    string
}

type EvidenceRequest struct {
	ID               string
	TopicID          string
	PositionID       string
	PositionRevision string
	Round            int
	Dependency       string
	Evidence         []string
}

type Assignment struct {
	PositionID string
	Task       string
}

// ActionItem 是结案后回到原任务的待办，只用于追踪，不直接派工、批准或代替验收。
type ActionItem struct {
	ID         string
	TaskID     string
	PositionID string
	Work       string
}

type Objection struct {
	Source string
	Text   string
}

type PersonInvitation struct {
	Purpose   string
	PersonRef string
}

type ReviewRecord struct {
	Owner      string
	Time       string
	Evidence   []string
	Conclusion string
	CommandNo  string
	Generation string
	Round      int
}

type Topic struct {
	ID                   string
	Binding              Binding
	Stage                string
	Object               string
	Question             string
	Event                string
	Theme                Theme
	Decision             string
	Round                int
	RuleHits             []RuleHit
	Seats                []Seat
	Reports              []Report
	Requests             []EvidenceRequest
	Resolved             bool
	Resolution           string
	Assignments          []Assignment
	VerificationSamples  []string
	Objections           []Objection
	ReviewOwner          string
	Invitation           *PersonInvitation
	ResolutionCommandNo  string
	ResolutionGeneration string
	ResolutionRound      int
	Reviews              []ReviewRecord
}

type ConveneInput struct {
	Binding    Binding
	Auth       Authorization
	Rules      []Rule
	Positions  []Position
	Instances  []Instance
	Report     Report
	HostAgrees bool
	BudgetOK   bool
}

type ResolicitInput struct {
	Binding       Binding
	Auth          Authorization
	TopicID       string
	CommandNo     string
	ExpectedRound int
	Positions     []Position
	Instances     []Instance
	HostAgrees    bool
	BudgetOK      bool
}

type ConveneResult struct {
	Decision            string
	Convened            bool
	Ended               bool
	Topic               Topic
	PendingDependencies []string
}

type EvidenceInput struct {
	Binding          Binding
	Auth             Authorization
	Positions        []Position
	TopicID          string
	RequestID        string
	PositionID       string
	PositionRevision string
	Evidence         []string
}

type ResolveInput struct {
	Binding             Binding
	Auth                Authorization
	TopicID             string
	CommandNo           string
	Round               int
	Resolution          string
	Assignments         []Assignment
	VerificationSamples []string
	Objections          []Objection
	ReviewOwner         string
	Invitation          *PersonInvitation
}

type ResolveResult struct {
	Resolved            bool
	MissingDependencies []string
	MissingFields       []string
	Topic               Topic
	Invitation          *PersonInvitation
	ActionItems         []ActionItem
}

type ReviewInput struct {
	Binding    Binding
	Auth       Authorization
	TopicID    string
	CommandNo  string
	Round      int
	Owner      string
	Time       string
	Evidence   []string
	Conclusion string
}

type ReviewResult struct {
	Topic  Topic
	Review ReviewRecord
}

func check(b Binding, a Authorization) error {
	if b.Space == "" || b.Project == "" || b.Goal == "" || b.GoalRevision == "" || b.Task == "" || b.AuthGeneration == "" {
		return ErrInvalid
	}
	if !a.Allowed || a.Generation == "" {
		return ErrAuth
	}
	if b.AuthGeneration != a.Generation {
		return ErrStale
	}
	return nil
}

func sameScope(a, b Binding) bool {
	return a.Space == b.Space &&
		a.Project == b.Project &&
		a.Goal == b.Goal &&
		a.GoalRevision == b.GoalRevision &&
		a.Task == b.Task
}

func validReport(r Report) bool {
	return r.CommandNo != "" &&
		r.Source != "" &&
		r.Stage != "" &&
		r.Object != "" &&
		r.Question != "" &&
		r.EventKind != "" &&
		r.Event != "" &&
		r.Theme.WhatGoal != ""
}

func classify(rules []Rule, stage, eventKind string) (string, []RuleHit, error) {
	decision := DecisionNone
	hits := make([]RuleHit, 0, len(rules))
	seen := make(map[string]bool, len(rules))

	for _, r := range rules {
		if r.Kind != RuleGovernance && r.Kind != RuleIndustry && r.Kind != RuleMeeting {
			return "", nil, ErrInvalid
		}
		if r.Revision == "" ||
			(r.Requirement != DecisionRequired &&
				r.Requirement != DecisionRecommended &&
				r.Requirement != DecisionNone) {
			return "", nil, ErrInvalid
		}
		if !r.Enabled || r.Stage != stage || r.Event != eventKind {
			continue
		}

		hit := RuleHit{Kind: r.Kind, Revision: r.Revision, Requirement: r.Requirement}
		k := key(hit.Kind, hit.Revision, hit.Requirement)
		if !seen[k] {
			seen[k] = true
			hits = append(hits, hit)
		}

		switch r.Requirement {
		case DecisionRequired:
			decision = DecisionRequired
		case DecisionRecommended:
			if decision != DecisionRequired {
				decision = DecisionRecommended
			}
		}
	}

	slices.SortFunc(hits, func(a, b RuleHit) int {
		return cmp.Or(
			cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.Revision, b.Revision),
			cmp.Compare(a.Requirement, b.Requirement),
		)
	})
	return decision, hits, nil
}

func key(parts ...string) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(strconv.Itoa(len(p)))
		b.WriteByte(':')
		b.WriteString(p)
	}
	return b.String()
}

func id(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key(parts...))))
}

func scopeSig(b Binding) string {
	return key(b.Space, b.Project, b.Goal, b.GoalRevision, b.Task)
}

func reportCommandKey(b Binding, commandNo string) string {
	return key("report-command", scopeSig(b), operationConvene, commandNo)
}

func securedCommandKey(b Binding, operation, commandNo string) string {
	return key("secured-command", scopeSig(b), b.AuthGeneration, operation, commandNo)
}

func authStateKey(b Binding, generation string) string {
	return key(scopeSig(b), generation)
}

func isRetiredAuth(s *State, b Binding) bool {
	if s == nil || s.RetiredAuth == nil {
		return false
	}
	return s.RetiredAuth[authStateKey(b, b.AuthGeneration)]
}

func ensureActiveAuth(s *State, b Binding) error {
	if isRetiredAuth(s, b) {
		return ErrStale
	}
	if s != nil && s.CurrentAuth != nil {
		if cur, ok := s.CurrentAuth[scopeSig(b)]; ok && cur != b.AuthGeneration {
			return ErrStale
		}
	}
	return nil
}

func commitAuth(s *State, b Binding) {
	if s.CurrentAuth == nil {
		s.CurrentAuth = make(map[string]string)
	}
	if s.RetiredAuth == nil {
		s.RetiredAuth = make(map[string]bool)
	}
	sk := scopeSig(b)
	if cur, ok := s.CurrentAuth[sk]; ok && cur != b.AuthGeneration {
		s.RetiredAuth[authStateKey(b, cur)] = true
	}
	s.CurrentAuth[sk] = b.AuthGeneration
}

func recordCommand(s *State, ck, sig string) {
	if s.Commands == nil {
		s.Commands = make(map[string]string)
	}
	s.Commands[ck] = sig
}

func reportSig(r Report) string {
	th := r.Theme
	return key(
		r.Source, r.Stage, r.Object, r.Question, r.EventKind, r.Event, r.Params,
		th.Why, th.WhatGoal, th.WhatCriteria, th.Who, th.When, th.Where,
		th.How, th.HowMuch, th.HowMany, th.Verify,
	)
}

func topicID(b Binding, r Report) string {
	return id(
		"topic",
		b.Space, b.Project, b.Goal, b.GoalRevision, b.Task,
		r.Stage, r.Object, r.Question, r.Event,
	)
}

func requestID(topicID, posID, posRev string, round int) string {
	return id("request", topicID, posID, posRev, strconv.Itoa(round))
}

func buildSeats(positions []Position, instances []Instance) ([]Seat, error) {
	seen := make(map[string]bool, len(positions))
	revisions := make(map[string]string, len(positions))
	seats := make([]Seat, 0, len(positions))

	for _, p := range positions {
		if p.ID == "" || p.Revision == "" {
			return nil, ErrInvalid
		}
		if rev, ok := revisions[p.ID]; ok && rev != p.Revision {
			return nil, ErrConflict
		}
		revisions[p.ID] = p.Revision
		seen[key(p.ID, p.Revision)] = true
		seats = append(seats, Seat{
			PositionID:       p.ID,
			PositionRevision: p.Revision,
			Required:         p.Required,
			Dependency:       p.Dependency,
		})
	}

	for _, in := range instances {
		if in.ID == "" || in.PositionID == "" || in.PositionRevision == "" {
			return nil, ErrInvalid
		}
		if !seen[key(in.PositionID, in.PositionRevision)] {
			return nil, ErrScope
		}
	}

	return mergeSeats(nil, seats)
}

func hasRequiredSeat(seats []Seat) bool {
	return slices.ContainsFunc(seats, func(s Seat) bool { return s.Required })
}

func checkSeatRevisionChange(existing, incoming []Seat) error {
	for _, old := range existing {
		for _, next := range incoming {
			if old.PositionID == next.PositionID && old.PositionRevision != next.PositionRevision {
				return ErrSeatRevisionChanged
			}
		}
	}
	return nil
}

func mergeSeats(a, b []Seat) ([]Seat, error) {
	all := append(slices.Clone(a), b...)
	slices.SortFunc(all, func(x, y Seat) int {
		return cmp.Or(
			cmp.Compare(x.PositionID, y.PositionID),
			cmp.Compare(x.PositionRevision, y.PositionRevision),
			cmp.Compare(x.Dependency, y.Dependency),
		)
	})

	out := make([]Seat, 0, len(all))
	for i := 0; i < len(all); {
		j := i + 1
		for j < len(all) &&
			all[j].PositionID == all[i].PositionID &&
			all[j].PositionRevision == all[i].PositionRevision {
			j++
		}

		merged := all[i]
		for _, s := range all[i+1 : j] {
			if !s.Required {
				if merged.Dependency == "" {
					merged.Dependency = s.Dependency
				}
				continue
			}
			if merged.Required && merged.Dependency != "" && s.Dependency != "" && merged.Dependency != s.Dependency {
				return nil, ErrConflict
			}
			merged.Required = true
			if s.Dependency != "" {
				merged.Dependency = s.Dependency
			}
		}
		out = append(out, merged)
		i = j
	}
	return out, nil
}

func mergeHits(dst, add []RuleHit) []RuleHit {
	out := append(slices.Clone(dst), add...)
	slices.SortFunc(out, func(a, b RuleHit) int {
		return cmp.Or(
			cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.Revision, b.Revision),
			cmp.Compare(a.Requirement, b.Requirement),
		)
	})
	return slices.Compact(out)
}

func addRequests(t *Topic, seats []Seat) {
	round := topicRound(*t)
	roundKey := strconv.Itoa(round)
	seen := make(map[string]bool, len(t.Requests))
	for _, r := range t.Requests {
		seen[key(r.PositionID, r.PositionRevision, strconv.Itoa(r.Round))] = true
	}
	for _, seat := range seats {
		if !seat.Required {
			continue
		}
		k := key(seat.PositionID, seat.PositionRevision, roundKey)
		if seen[k] {
			continue
		}
		seen[k] = true
		t.Requests = append(t.Requests, EvidenceRequest{
			ID:               requestID(t.ID, seat.PositionID, seat.PositionRevision, round),
			TopicID:          t.ID,
			PositionID:       seat.PositionID,
			PositionRevision: seat.PositionRevision,
			Round:            round,
			Dependency:       seat.Dependency,
		})
	}
	slices.SortFunc(t.Requests, func(a, b EvidenceRequest) int {
		return cmp.Or(
			cmp.Compare(a.PositionID, b.PositionID),
			cmp.Compare(a.PositionRevision, b.PositionRevision),
			cmp.Compare(a.Round, b.Round),
		)
	})
}

func pendingDeps(t Topic) ([]string, bool) {
	round := topicRound(t)
	missing := false
	seen := make(map[string]bool)
	var deps []string
	for _, r := range t.Requests {
		if r.Round != round {
			continue
		}
		if len(r.Evidence) > 0 {
			continue
		}
		missing = true
		if r.Dependency != "" && !seen[r.Dependency] {
			seen[r.Dependency] = true
			deps = append(deps, r.Dependency)
		}
	}
	slices.Sort(deps)
	return deps, missing
}

func cloneReview(r ReviewRecord) ReviewRecord {
	r.Evidence = slices.Clone(r.Evidence)
	return r
}

func cloneInvitation(inv *PersonInvitation) *PersonInvitation {
	if inv == nil {
		return nil
	}
	out := *inv
	return &out
}

func cloneTopic(t Topic) Topic {
	t.RuleHits = slices.Clone(t.RuleHits)
	t.Seats = slices.Clone(t.Seats)
	t.Reports = slices.Clone(t.Reports)
	t.Requests = slices.Clone(t.Requests)
	for i := range t.Requests {
		t.Requests[i].Evidence = slices.Clone(t.Requests[i].Evidence)
	}
	t.Assignments = slices.Clone(t.Assignments)
	t.VerificationSamples = slices.Clone(t.VerificationSamples)
	t.Objections = slices.Clone(t.Objections)
	t.Invitation = cloneInvitation(t.Invitation)
	t.Reviews = slices.Clone(t.Reviews)
	for i := range t.Reviews {
		t.Reviews[i] = cloneReview(t.Reviews[i])
	}
	return t
}

func topicRound(t Topic) int {
	if t.Round > 0 {
		return t.Round
	}
	return 1
}

func Convene(s *State, in ConveneInput) (ConveneResult, error) {
	if s == nil {
		return ConveneResult{}, ErrInvalid
	}
	if err := check(in.Binding, in.Auth); err != nil {
		return ConveneResult{}, err
	}
	if isRetiredAuth(s, in.Binding) {
		return ConveneResult{}, ErrStale
	}
	if !validReport(in.Report) {
		return ConveneResult{}, ErrInvalid
	}

	ck := reportCommandKey(in.Binding, in.Report.CommandNo)
	sig := reportSig(in.Report)
	if prev, ok := s.Commands[ck]; ok && prev != sig {
		return ConveneResult{}, ErrConflict
	}

	tid := topicID(in.Binding, in.Report)
	if t, ok := s.Topics[tid]; ok {
		if !sameScope(t.Binding, in.Binding) {
			return ConveneResult{}, ErrScope
		}
		if t.Resolved {
			out := cloneTopic(t)
			changed := false
			if out.Binding.AuthGeneration != in.Binding.AuthGeneration {
				out.Binding.AuthGeneration = in.Binding.AuthGeneration
				changed = true
			}
			if changed {
				s.Topics[tid] = out
			}
			recordCommand(s, ck, sig)
			commitAuth(s, in.Binding)
			return ConveneResult{Decision: out.Decision, Ended: true, Topic: cloneTopic(out)}, nil
		}
	}

	decision, hits, err := classify(in.Rules, in.Report.Stage, in.Report.EventKind)
	if err != nil {
		return ConveneResult{}, err
	}

	res := ConveneResult{Decision: decision}
	if decision == DecisionNone {
		recordCommand(s, ck, sig)
		commitAuth(s, in.Binding)
		return res, nil
	}

	if decision == DecisionRequired {
		if !in.BudgetOK {
			res.PendingDependencies = []string{dependencyBudget}
			recordCommand(s, ck, sig)
			commitAuth(s, in.Binding)
			return res, nil
		}
	} else if decision == DecisionRecommended {
		if !in.HostAgrees {
			res.PendingDependencies = append(res.PendingDependencies, dependencyAgreement)
		}
		if !in.BudgetOK {
			res.PendingDependencies = append(res.PendingDependencies, dependencyBudget)
		}
		if len(res.PendingDependencies) > 0 {
			recordCommand(s, ck, sig)
			commitAuth(s, in.Binding)
			return res, nil
		}
	}

	seats, err := buildSeats(in.Positions, in.Instances)
	if err != nil {
		return ConveneResult{}, err
	}
	if decision == DecisionRequired && !hasRequiredSeat(seats) {
		res.PendingDependencies = []string{dependencyPositions}
		recordCommand(s, ck, sig)
		commitAuth(s, in.Binding)
		return res, nil
	}

	if s.Topics == nil {
		s.Topics = make(map[string]Topic)
	}
	t, ok := s.Topics[tid]
	if ok {
		if err := checkSeatRevisionChange(t.Seats, seats); err != nil {
			return ConveneResult{}, err
		}
		t = cloneTopic(t)
		t.Binding.AuthGeneration = in.Binding.AuthGeneration
		if t.Decision == "" || decision == DecisionRequired {
			t.Decision = decision
		}
		t.Seats, err = mergeSeats(t.Seats, seats)
		if err != nil {
			return ConveneResult{}, err
		}
	} else {
		t = Topic{
			ID:       tid,
			Binding:  in.Binding,
			Stage:    in.Report.Stage,
			Object:   in.Report.Object,
			Question: in.Report.Question,
			Event:    in.Report.Event,
			Theme:    in.Report.Theme,
			Decision: decision,
			Round:    1,
			Seats:    slices.Clone(seats),
		}
	}

	addRequests(&t, t.Seats)
	t.RuleHits = mergeHits(t.RuleHits, hits)

	seenReport := slices.ContainsFunc(t.Reports, func(r Report) bool {
		return r.CommandNo == in.Report.CommandNo && r.Source == in.Report.Source
	})
	if !seenReport {
		t.Reports = append(t.Reports, in.Report)
	}

	s.Topics[tid] = t
	recordCommand(s, ck, sig)
	commitAuth(s, in.Binding)
	res.Convened = true
	res.Topic = cloneTopic(t)
	res.PendingDependencies, _ = pendingDeps(t)
	return res, nil
}

func Resolicit(s *State, in ResolicitInput) (ConveneResult, error) {
	if s == nil {
		return ConveneResult{}, ErrInvalid
	}
	if err := check(in.Binding, in.Auth); err != nil {
		return ConveneResult{}, err
	}
	if err := ensureActiveAuth(s, in.Binding); err != nil {
		return ConveneResult{}, err
	}
	if in.TopicID == "" || in.CommandNo == "" {
		return ConveneResult{}, ErrInvalid
	}

	ck := securedCommandKey(in.Binding, operationResolicit, in.CommandNo)
	sig := resolicitSig(in.Binding, in)
	if prev, ok := s.Commands[ck]; ok {
		if prev != sig {
			return ConveneResult{}, ErrConflict
		}
		t, ok := s.Topics[in.TopicID]
		if !ok {
			return ConveneResult{}, ErrNotFound
		}
		if !sameScope(t.Binding, in.Binding) {
			return ConveneResult{}, ErrScope
		}
		if topicRound(t) != in.ExpectedRound+1 {
			return ConveneResult{}, ErrConflict
		}
		if t.Resolved {
			return ConveneResult{Decision: t.Decision, Ended: true, Topic: cloneTopic(t)}, nil
		}
		res := ConveneResult{Decision: t.Decision, Convened: true, Topic: cloneTopic(t)}
		res.PendingDependencies, _ = pendingDeps(t)
		return res, nil
	}

	t, ok := s.Topics[in.TopicID]
	if !ok {
		return ConveneResult{}, ErrNotFound
	}
	if !sameScope(t.Binding, in.Binding) {
		return ConveneResult{}, ErrScope
	}
	if t.Resolved {
		return ConveneResult{}, ErrConflict
	}
	if topicRound(t) != in.ExpectedRound {
		return ConveneResult{}, ErrConflict
	}
	if !in.HostAgrees || !in.BudgetOK {
		res := ConveneResult{Decision: t.Decision}
		if !in.HostAgrees {
			res.PendingDependencies = append(res.PendingDependencies, dependencyAgreement)
		}
		if !in.BudgetOK {
			res.PendingDependencies = append(res.PendingDependencies, dependencyBudget)
		}
		return res, nil
	}

	seats, err := buildSeats(in.Positions, in.Instances)
	if err != nil {
		return ConveneResult{}, err
	}
	if err := validateResolicitCatalog(t.Seats, seats); err != nil {
		return ConveneResult{}, err
	}

	t = cloneTopic(t)
	t.Round = topicRound(t) + 1
	t.Binding.AuthGeneration = in.Binding.AuthGeneration
	t.Seats = slices.Clone(seats)
	addRequests(&t, t.Seats)
	s.Topics[in.TopicID] = t
	recordCommand(s, ck, sig)
	commitAuth(s, in.Binding)
	res := ConveneResult{Decision: t.Decision, Convened: true, Topic: cloneTopic(t)}
	res.PendingDependencies, _ = pendingDeps(t)
	return res, nil
}

func resolicitSig(b Binding, in ResolicitInput) string {
	positions := slices.Clone(in.Positions)
	slices.SortFunc(positions, func(a, b Position) int {
		return cmp.Or(
			cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.Revision, b.Revision),
			cmp.Compare(strconv.FormatBool(a.Required), strconv.FormatBool(b.Required)),
			cmp.Compare(a.Dependency, b.Dependency),
		)
	})
	instances := slices.Clone(in.Instances)
	slices.SortFunc(instances, func(a, b Instance) int {
		return cmp.Or(
			cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.PositionID, b.PositionID),
			cmp.Compare(a.PositionRevision, b.PositionRevision),
		)
	})
	parts := []string{
		scopeSig(b),
		b.AuthGeneration,
		in.TopicID,
		strconv.Itoa(in.ExpectedRound),
		strconv.FormatBool(in.HostAgrees),
		strconv.FormatBool(in.BudgetOK),
	}
	for _, p := range positions {
		parts = append(parts, key("position", p.ID, p.Revision, strconv.FormatBool(p.Required), p.Dependency))
	}
	for _, i := range instances {
		parts = append(parts, key("instance", i.ID, i.PositionID, i.PositionRevision))
	}
	return key(parts...)
}

func validateResolicitCatalog(old, next []Seat) error {
	nextByPosition := make(map[string]Seat, len(next))
	for _, s := range next {
		if prev, ok := nextByPosition[s.PositionID]; ok && prev.PositionRevision != s.PositionRevision {
			return ErrConflict
		}
		nextByPosition[s.PositionID] = s
	}

	changed := false
	for _, oldSeat := range old {
		nextSeat, ok := nextByPosition[oldSeat.PositionID]
		if !ok {
			if oldSeat.Required {
				return ErrConflict
			}
			continue
		}
		if oldSeat.Required && !nextSeat.Required {
			return ErrConflict
		}
		if oldSeat.PositionRevision != nextSeat.PositionRevision {
			changed = true
		}
	}
	if !changed {
		return ErrConflict
	}
	return nil
}

func SubmitEvidence(s *State, in EvidenceInput) (EvidenceRequest, error) {
	if s == nil {
		return EvidenceRequest{}, ErrInvalid
	}
	if err := check(in.Binding, in.Auth); err != nil {
		return EvidenceRequest{}, err
	}
	if err := ensureActiveAuth(s, in.Binding); err != nil {
		return EvidenceRequest{}, err
	}
	if in.TopicID == "" || in.RequestID == "" || in.PositionID == "" || in.PositionRevision == "" || len(in.Evidence) == 0 {
		return EvidenceRequest{}, ErrInvalid
	}
	for _, e := range in.Evidence {
		if e == "" {
			return EvidenceRequest{}, ErrInvalid
		}
	}

	avail := make(map[string]bool, len(in.Positions))
	for _, p := range in.Positions {
		if p.ID == "" || p.Revision == "" {
			return EvidenceRequest{}, ErrInvalid
		}
		avail[key(p.ID, p.Revision)] = true
	}

	topic, ok := s.Topics[in.TopicID]
	if !ok {
		return EvidenceRequest{}, ErrNotFound
	}
	if !sameScope(topic.Binding, in.Binding) {
		return EvidenceRequest{}, ErrScope
	}

	reqIndex := -1
	for i, r := range topic.Requests {
		if r.ID == in.RequestID {
			reqIndex = i
			break
		}
	}
	if reqIndex < 0 {
		return EvidenceRequest{}, ErrNotFound
	}

	req := topic.Requests[reqIndex]
	if req.TopicID != in.TopicID || req.PositionID != in.PositionID || req.PositionRevision != in.PositionRevision {
		return EvidenceRequest{}, ErrBorrowedSeat
	}
	if req.Round != topicRound(topic) {
		return EvidenceRequest{}, ErrConflict
	}
	if !avail[key(req.PositionID, req.PositionRevision)] {
		return EvidenceRequest{}, ErrScope
	}

	if topic.Resolved {
		seen := make(map[string]bool, len(req.Evidence))
		for _, e := range req.Evidence {
			seen[e] = true
		}
		for _, e := range in.Evidence {
			if !seen[e] {
				return EvidenceRequest{}, ErrConflict
			}
		}
		out := req
		out.Evidence = slices.Clone(req.Evidence)
		return out, nil
	}

	topic = cloneTopic(topic)
	ev := topic.Requests[reqIndex].Evidence
	seen := make(map[string]bool, len(ev))
	for _, e := range ev {
		seen[e] = true
	}
	for _, e := range in.Evidence {
		if !seen[e] {
			seen[e] = true
			ev = append(ev, e)
		}
	}
	topic.Requests[reqIndex].Evidence = ev
	s.Topics[in.TopicID] = topic

	out := topic.Requests[reqIndex]
	out.Evidence = slices.Clone(out.Evidence)
	return out, nil
}

func invitationSig(inv *PersonInvitation) string {
	if inv == nil {
		return key("invitation", "none")
	}
	return key("invitation", "present", inv.Purpose, inv.PersonRef)
}

func resolutionPayloadSig(text string, assignments []Assignment, samples []string, objections []Objection, owner string, invitation *PersonInvitation) string {
	assignParts := make([]string, 0, len(assignments)*2)
	for _, a := range assignments {
		assignParts = append(assignParts, a.PositionID, a.Task)
	}
	objectionParts := make([]string, 0, len(objections)*2)
	for _, o := range objections {
		objectionParts = append(objectionParts, o.Source, o.Text)
	}
	return key(text, key(assignParts...), key(samples...), key(objectionParts...), owner, invitationSig(invitation))
}

func topicResolutionSig(t Topic) string {
	return resolutionPayloadSig(t.Resolution, t.Assignments, t.VerificationSamples, t.Objections, t.ReviewOwner, t.Invitation)
}

func validResolutionInput(in ResolveInput) bool {
	if in.TopicID == "" || in.Resolution == "" {
		return false
	}
	for _, a := range in.Assignments {
		if a.PositionID == "" || a.Task == "" {
			return false
		}
	}
	for _, s := range in.VerificationSamples {
		if s == "" {
			return false
		}
	}
	for _, o := range in.Objections {
		if o.Source == "" || o.Text == "" {
			return false
		}
	}
	if in.Invitation != nil && (in.Invitation.Purpose == "" || in.Invitation.PersonRef == "") {
		return false
	}
	return true
}

// missingResolutionFields 返回必开会议结案输入中缺失或无效的分工、样本引用与复查责任人。
func missingResolutionFields(t Topic, in ResolveInput) []string {
	blank := func(s string) bool { return strings.TrimSpace(s) == "" }
	positions := make(map[string]bool, len(t.Seats))
	for _, seat := range t.Seats {
		positions[seat.PositionID] = true
	}
	assignments := len(in.Assignments) > 0 && !slices.ContainsFunc(in.Assignments, func(a Assignment) bool {
		return blank(a.PositionID) || blank(a.Task) || !positions[a.PositionID]
	})
	samples := len(in.VerificationSamples) > 0 && !slices.ContainsFunc(in.VerificationSamples, blank)
	var missing []string
	if !assignments {
		missing = append(missing, fieldAssignments)
	}
	if !samples {
		missing = append(missing, fieldSamples)
	}
	if blank(in.ReviewOwner) {
		missing = append(missing, fieldReviewOwner)
	}
	return missing
}

// actionItems 把结案分工整理为回到原任务的待办，同一岗位与工作说明的组合只生成一个。
func actionItems(t Topic) []ActionItem {
	var items []ActionItem
	seen := make(map[string]bool)
	for _, a := range t.Assignments {
		k := key(a.PositionID, a.Task)
		if seen[k] {
			continue
		}
		seen[k] = true
		items = append(items, ActionItem{
			ID:         id("action-item", t.ID, k),
			TaskID:     t.Binding.Task,
			PositionID: a.PositionID,
			Work:       a.Task,
		})
	}
	return items
}

func resolvedResult(t Topic) ResolveResult {
	return ResolveResult{
		Resolved:    true,
		Topic:       cloneTopic(t),
		Invitation:  cloneInvitation(t.Invitation),
		ActionItems: actionItems(t),
	}
}

func Resolve(s *State, in ResolveInput) (ResolveResult, error) {
	if s == nil {
		return ResolveResult{}, ErrInvalid
	}
	if err := check(in.Binding, in.Auth); err != nil {
		return ResolveResult{}, err
	}
	if err := ensureActiveAuth(s, in.Binding); err != nil {
		return ResolveResult{}, err
	}
	if !validResolutionInput(in) {
		return ResolveResult{}, ErrInvalid
	}

	topic, ok := s.Topics[in.TopicID]
	if !ok {
		return ResolveResult{}, ErrNotFound
	}
	if !sameScope(topic.Binding, in.Binding) {
		return ResolveResult{}, ErrScope
	}

	round := in.Round
	if round == 0 {
		round = topicRound(topic)
	}
	if round != topicRound(topic) {
		return ResolveResult{}, ErrConflict
	}

	payload := resolutionPayloadSig(in.Resolution, in.Assignments, in.VerificationSamples, in.Objections, in.ReviewOwner, in.Invitation)
	var ck, sig string
	hasCommand := in.CommandNo != ""
	if hasCommand {
		ck = securedCommandKey(in.Binding, operationResolve, in.CommandNo)
		sig = key(
			scopeSig(in.Binding), in.Binding.AuthGeneration, in.TopicID, strconv.Itoa(round),
			payload,
		)
		if prev, ok := s.Commands[ck]; ok && prev != sig {
			return ResolveResult{}, ErrConflict
		}
	}

	if topic.Resolved {
		if topicResolutionSig(topic) != payload {
			return ResolveResult{}, ErrConflict
		}
		if hasCommand {
			recordCommand(s, ck, sig)
		}
		return resolvedResult(topic), nil
	}

	if topic.Decision == DecisionRequired && len(topic.Requests) == 0 {
		return ResolveResult{
			Resolved:            false,
			MissingDependencies: []string{dependencyPositions},
		}, ErrMissingOpinion
	}

	deps, missing := pendingDeps(topic)
	if missing {
		return ResolveResult{Resolved: false, MissingDependencies: deps}, ErrMissingOpinion
	}

	if topic.Decision == DecisionRequired {
		if fields := missingResolutionFields(topic, in); len(fields) > 0 {
			return ResolveResult{Resolved: false, MissingFields: fields}, ErrIncompleteResolution
		}
	}

	topic = cloneTopic(topic)
	topic.Round = round
	topic.Resolved = true
	topic.Resolution = in.Resolution
	topic.Assignments = slices.Clone(in.Assignments)
	topic.VerificationSamples = slices.Clone(in.VerificationSamples)
	topic.Objections = slices.Clone(in.Objections)
	topic.ReviewOwner = in.ReviewOwner
	topic.Invitation = cloneInvitation(in.Invitation)
	topic.ResolutionCommandNo = in.CommandNo
	topic.ResolutionGeneration = in.Binding.AuthGeneration
	topic.ResolutionRound = round
	s.Topics[in.TopicID] = topic
	if hasCommand {
		recordCommand(s, ck, sig)
	}
	return resolvedResult(topic), nil
}

func validReviewInput(in ReviewInput) bool {
	if in.TopicID == "" || in.CommandNo == "" || in.Owner == "" || in.Time == "" ||
		in.Conclusion == "" || len(in.Evidence) == 0 {
		return false
	}
	for _, e := range in.Evidence {
		if e == "" {
			return false
		}
	}
	return true
}

func reviewPayloadSig(owner, at string, evidence []string, conclusion string) string {
	return key(owner, at, key(evidence...), conclusion)
}

func sameReview(a, b ReviewRecord) bool {
	return a.Owner == b.Owner &&
		a.Time == b.Time &&
		a.Conclusion == b.Conclusion &&
		a.CommandNo == b.CommandNo &&
		a.Generation == b.Generation &&
		a.Round == b.Round &&
		slices.Equal(a.Evidence, b.Evidence)
}

func Review(s *State, in ReviewInput) (ReviewResult, error) {
	if s == nil {
		return ReviewResult{}, ErrInvalid
	}
	if err := check(in.Binding, in.Auth); err != nil {
		return ReviewResult{}, err
	}
	if err := ensureActiveAuth(s, in.Binding); err != nil {
		return ReviewResult{}, err
	}
	if !validReviewInput(in) {
		return ReviewResult{}, ErrInvalid
	}

	topic, ok := s.Topics[in.TopicID]
	if !ok {
		return ReviewResult{}, ErrNotFound
	}
	if !sameScope(topic.Binding, in.Binding) {
		return ReviewResult{}, ErrScope
	}

	round := in.Round
	if round == 0 {
		round = topicRound(topic)
	}
	if round != topicRound(topic) {
		return ReviewResult{}, ErrConflict
	}

	if !topic.Resolved {
		return ReviewResult{}, ErrConflict
	}
	if topic.ReviewOwner != "" && in.Owner != topic.ReviewOwner {
		return ReviewResult{}, ErrAuth
	}

	ck := securedCommandKey(in.Binding, operationReview, in.CommandNo)
	sig := key(
		scopeSig(in.Binding), in.Binding.AuthGeneration, in.TopicID, strconv.Itoa(round),
		reviewPayloadSig(in.Owner, in.Time, in.Evidence, in.Conclusion),
	)
	replayed := false
	if prev, ok := s.Commands[ck]; ok {
		if prev != sig {
			return ReviewResult{}, ErrConflict
		}
		replayed = true
	}

	if replayed {
		want := ReviewRecord{
			Owner:      in.Owner,
			Time:       in.Time,
			Evidence:   in.Evidence,
			Conclusion: in.Conclusion,
			CommandNo:  in.CommandNo,
			Generation: in.Binding.AuthGeneration,
			Round:      round,
		}
		for _, r := range topic.Reviews {
			if sameReview(r, want) {
				return ReviewResult{Topic: cloneTopic(topic), Review: cloneReview(r)}, nil
			}
		}
	}

	topic = cloneTopic(topic)
	topic.Round = round
	record := ReviewRecord{
		Owner:      in.Owner,
		Time:       in.Time,
		Evidence:   slices.Clone(in.Evidence),
		Conclusion: in.Conclusion,
		CommandNo:  in.CommandNo,
		Generation: in.Binding.AuthGeneration,
		Round:      round,
	}
	topic.Reviews = append(topic.Reviews, record)
	s.Topics[in.TopicID] = topic
	recordCommand(s, ck, sig)
	return ReviewResult{Topic: cloneTopic(topic), Review: cloneReview(record)}, nil
}
