package governance

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Scope struct {
	Space, Project, AuthorizationGeneration string
}

type Cohort struct {
	Class, Tier, Role, RoleRevision, RuleRevision, BSPRevision string
	ScorerVersion, ScorerProvider, ScorerModel                 string
}

type Window struct {
	Start, End time.Time
}

func (w Window) contains(t time.Time) bool {
	return !t.Before(w.Start) && t.Before(w.End)
}

func sameWindow(a, b Window) bool {
	return a.Start.Equal(b.Start) && a.End.Equal(b.End)
}

type Request struct {
	Scope       Scope
	Cohort      Cohort
	Location    *time.Location
	AsOf        time.Time
	Windows     [2]Window
	Sources     []string
	MultiSource bool

	MinimumSamples          int
	ConfusionIncrease       *float64
	FinalResolutionDecrease *float64
	ResolutionTimeIncrease  *time.Duration
}

type Authorize func(context.Context, Request, string) error
type ReadPeriod func(context.Context, Request, Window) (Snapshot, error)

type Meeting uint8

const (
	MeetingUnknown Meeting = iota
	MeetingHeld
	MeetingNotHeld
)

type Disposition uint8

const (
	DispositionUnresolved Disposition = iota
	DispositionSelfResolved
	DispositionEscalated
	DispositionFailed
)

type Observation struct {
	Seq             int
	EngagementID    string
	IssueID         string
	AcceptedAt      time.Time
	Meeting         Meeting
	Disposition     Disposition
	PeakScore       *float64
	FirstAcceptedAt time.Time
	ResolvedAt      time.Time // 未解决时为零值。
}

type Batch struct {
	Source       string
	Complete     bool
	Observations []Observation
}

type Period struct {
	Scope       Scope
	Cohort      Cohort
	Window      Window
	Revision    string
	FinalizedAt time.Time
	Batches     []Batch
}

type Snapshot struct {
	Period Period
}

type PeriodStats struct {
	Window      Window
	Revision    string
	FinalizedAt time.Time

	Held, NotHeld, Unknown int
	MissingSources         []string

	ConfusionScoreSum                float64
	ConfusionScoreCount, Engagements int
	SelfResolved                     int
	FinallyResolved, Issues          int

	ResolutionMedian time.Duration
	ResolutionValid  int

	Unresolved, Escalated, Failed int
}

type Metrics struct {
	ConfusionMean       float64
	FinalResolutionRate float64
	ResolutionMedian    time.Duration
}

type Investigation struct {
	Revisions  [2]string
	Finalized  [2]time.Time
	Periods    [2]PeriodStats
	Metrics    [2]Metrics
	Confusion  float64
	RateDrop   float64
	TimeChange time.Duration
}

type Gap struct {
	Period int // -1 表示跨期缺口。
	Source string
	Reason string
}

type Comparison struct {
	Periods       [2]PeriodStats
	Gaps          []Gap
	Investigation *Investigation
}

type dataset struct {
	period     Period
	seen       map[string]bool
	reported   map[string]bool
	incomplete map[string]bool
	obs        map[string]map[int]Observation
	ordered    map[string][]Observation
}

type observationKey struct {
	source string
	seq    int
}

func civilDay(t time.Time) int64 {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400
}

func naturalDays(w Window, loc *time.Location) int {
	s, e := w.Start.In(loc), w.End.In(loc)
	if s.Hour() != 0 || s.Minute() != 0 || s.Second() != 0 || s.Nanosecond() != 0 ||
		e.Hour() != 0 || e.Minute() != 0 || e.Second() != 0 || e.Nanosecond() != 0 {
		return 0
	}
	return int(civilDay(e) - civilDay(s))
}

func validateRequest(r Request) error {
	if r.Location == nil || r.AsOf.IsZero() {
		return errors.New("location and as-of are required")
	}
	for _, value := range []string{
		r.Scope.Space, r.Scope.Project, r.Scope.AuthorizationGeneration,
		r.Cohort.Class, r.Cohort.Tier, r.Cohort.Role, r.Cohort.RoleRevision,
		r.Cohort.RuleRevision, r.Cohort.BSPRevision,
		r.Cohort.ScorerVersion, r.Cohort.ScorerProvider, r.Cohort.ScorerModel,
	} {
		if strings.TrimSpace(value) == "" {
			return errors.New("scope and cohort fields are required")
		}
	}
	if r.MinimumSamples < 2 {
		return errors.New("minimum samples must be at least 2")
	}
	if len(r.Sources) == 0 || (!r.MultiSource && len(r.Sources) > 1) {
		return errors.New("sources conflict with multi-source setting")
	}
	seen := make(map[string]bool, len(r.Sources))
	for _, source := range r.Sources {
		if strings.TrimSpace(source) == "" || seen[source] {
			return errors.New("sources must be non-empty and unique")
		}
		seen[source] = true
	}
	days := make([]int, 2)
	for i, w := range r.Windows {
		if w.Start.IsZero() || w.End.IsZero() {
			return errors.New("window bounds are required")
		}
		days[i] = naturalDays(w, r.Location)
		if days[i] < 1 {
			return errors.New("windows must be whole natural days")
		}
	}
	if days[0] != days[1] || r.Windows[0].End.After(r.Windows[1].Start) {
		return errors.New("windows must be ordered, disjoint, and equally long")
	}
	for _, v := range []*float64{r.ConfusionIncrease, r.FinalResolutionDecrease} {
		if v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0) {
			return errors.New("invalid change threshold")
		}
	}
	if r.ResolutionTimeIncrease != nil && *r.ResolutionTimeIncrease <= 0 {
		return errors.New("invalid duration threshold")
	}
	return nil
}

func checkSources(ctx context.Context, r Request, authorize Authorize) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, source := range r.Sources {
		if err := authorize(ctx, r, source); err != nil {
			return fmt.Errorf("authorize source %q: %w", source, err)
		}
	}
	return nil
}

func Compare(ctx context.Context, req Request, authorize Authorize, read ReadPeriod) (Comparison, error) {
	if ctx == nil {
		return Comparison{}, errors.New("nil context")
	}
	if err := validateRequest(req); err != nil {
		return Comparison{}, err
	}
	if authorize == nil || read == nil {
		return Comparison{}, errors.New("authorize and read are required")
	}

	var snapshots [2]Snapshot
	for i, window := range req.Windows {
		if err := checkSources(ctx, req, authorize); err != nil {
			return Comparison{}, err
		}
		snapshot, err := read(ctx, req, window)
		if err != nil {
			return Comparison{}, fmt.Errorf("read period %d: %w", i+1, err)
		}
		if !sameWindow(snapshot.Period.Window, window) {
			return Comparison{}, fmt.Errorf("read period %d: response window mismatch", i+1)
		}
		snapshots[i] = snapshot
	}

	keyPeriods := make(map[observationKey]int)
	engagementKeys := make(map[string]observationKey)
	var data [2]*dataset
	for i, snapshot := range snapshots {
		var err error
		data[i], err = validatePeriod(req, i, snapshot.Period, keyPeriods, engagementKeys)
		if err != nil {
			return Comparison{}, fmt.Errorf("validate period %d: %w", i+1, err)
		}
	}

	result := Comparison{}
	var sums [2]*big.Rat
	for i, d := range data {
		stats, gaps, scoreSum := summarize(req, i, d)
		result.Periods[i] = stats
		result.Gaps = append(result.Gaps, gaps...)
		sums[i] = scoreSum
	}

	if len(result.Gaps) == 0 {
		if req.ConfusionIncrease == nil || req.FinalResolutionDecrease == nil || req.ResolutionTimeIncrease == nil {
			result.Gaps = append(result.Gaps, Gap{Period: -1, Reason: "thresholds_unavailable"})
		} else {
			before, beforeMean, beforeRate := metrics(result.Periods[0], sums[0])
			after, afterMean, afterRate := metrics(result.Periods[1], sums[1])
			confusion := new(big.Rat).Sub(afterMean, beforeMean)
			rateDrop := new(big.Rat).Sub(beforeRate, afterRate)
			timeChange := after.ResolutionMedian - before.ResolutionMedian
			if confusion.Cmp(decimalRat(*req.ConfusionIncrease)) < 0 || rateDrop.Cmp(decimalRat(*req.FinalResolutionDecrease)) < 0 ||
				timeChange < *req.ResolutionTimeIncrease {
				result.Gaps = append(result.Gaps, Gap{Period: -1, Reason: "change_thresholds_not_met"})
			} else {
				result.Investigation = &Investigation{
					Revisions: [2]string{result.Periods[0].Revision, result.Periods[1].Revision},
					Finalized: [2]time.Time{result.Periods[0].FinalizedAt, result.Periods[1].FinalizedAt},
					Periods:   result.Periods,
					Metrics:   [2]Metrics{before, after},
					Confusion: project(confusion), RateDrop: project(rateDrop), TimeChange: timeChange,
				}
			}
		}
	}

	if err := checkSources(ctx, req, authorize); err != nil {
		return Comparison{}, err
	}
	return result, nil
}

func validatePeriod(req Request, period int, p Period, keyPeriods map[observationKey]int, engagementKeys map[string]observationKey) (*dataset, error) {
	if p.Scope != req.Scope || p.Cohort != req.Cohort || !sameWindow(p.Window, req.Windows[period]) {
		return nil, errors.New("period scope, cohort, or window mismatch")
	}
	if strings.TrimSpace(p.Revision) == "" || p.FinalizedAt.IsZero() || p.FinalizedAt.After(req.AsOf) {
		return nil, errors.New("invalid finalization")
	}

	d := &dataset{
		period: p, seen: map[string]bool{}, reported: map[string]bool{},
		incomplete: map[string]bool{}, obs: map[string]map[int]Observation{}, ordered: map[string][]Observation{},
	}
	for _, source := range req.Sources {
		d.obs[source] = map[int]Observation{}
	}
	issueFacts := make(map[string]Observation)

	for _, batch := range p.Batches {
		if _, ok := d.obs[batch.Source]; !ok {
			return nil, fmt.Errorf("unexpected source %q", batch.Source)
		}
		d.seen[batch.Source] = true
		if batch.Complete {
			if !d.incomplete[batch.Source] {
				d.reported[batch.Source] = true
			}
		} else {
			d.incomplete[batch.Source] = true
			d.reported[batch.Source] = false
		}

		for _, o := range batch.Observations {
			if o.Seq <= 0 || strings.TrimSpace(o.EngagementID) == "" || strings.TrimSpace(o.IssueID) == "" ||
				o.Meeting > MeetingNotHeld || o.Disposition > DispositionFailed ||
				o.PeakScore != nil && (math.IsNaN(*o.PeakScore) || math.IsInf(*o.PeakScore, 0) || *o.PeakScore < 0 || *o.PeakScore > 100) ||
				o.FirstAcceptedAt.IsZero() || o.FirstAcceptedAt.After(o.AcceptedAt) || !p.Window.contains(o.AcceptedAt) ||
				!o.ResolvedAt.IsZero() && (o.ResolvedAt.Before(o.FirstAcceptedAt) || o.ResolvedAt.After(p.FinalizedAt)) {
				return nil, errors.New("invalid observation")
			}

			key := observationKey{source: batch.Source, seq: o.Seq}
			if owner, ok := keyPeriods[key]; ok && owner != period {
				return nil, fmt.Errorf("source sequence %q/%d belongs to another period", batch.Source, o.Seq)
			}
			keyPeriods[key] = period
			if old, ok := engagementKeys[o.EngagementID]; ok && old != key {
				return nil, fmt.Errorf("engagement %q reported under multiple keys", o.EngagementID)
			}
			engagementKeys[o.EngagementID] = key

			bucket := d.obs[batch.Source]
			if previous, ok := bucket[o.Seq]; ok {
				if !sameObservation(previous, o) {
					return nil, fmt.Errorf("conflicting observation %q/%d", batch.Source, o.Seq)
				}
				continue
			}
			bucket[o.Seq] = o
			d.ordered[batch.Source] = append(d.ordered[batch.Source], o)

			fact, ok := issueFacts[o.IssueID]
			if ok && (!fact.FirstAcceptedAt.Equal(o.FirstAcceptedAt) || !fact.ResolvedAt.Equal(o.ResolvedAt)) {
				return nil, fmt.Errorf("conflicting facts for issue %q", o.IssueID)
			}
			if !ok {
				issueFacts[o.IssueID] = o
			}
		}
	}

	if p.FinalizedAt.Before(p.Window.End.In(req.Location).AddDate(0, 0, 6)) {
		return nil, errors.New("finalization precedes window end day + 6")
	}
	return d, nil
}

func sameObservation(a, b Observation) bool {
	sameScore := (a.PeakScore == nil && b.PeakScore == nil) ||
		(a.PeakScore != nil && b.PeakScore != nil && *a.PeakScore == *b.PeakScore)
	return a.Seq == b.Seq && a.EngagementID == b.EngagementID && a.IssueID == b.IssueID &&
		a.AcceptedAt.Equal(b.AcceptedAt) && a.Meeting == b.Meeting && a.Disposition == b.Disposition &&
		sameScore && a.FirstAcceptedAt.Equal(b.FirstAcceptedAt) && a.ResolvedAt.Equal(b.ResolvedAt)
}

func summarize(req Request, period int, d *dataset) (PeriodStats, []Gap, *big.Rat) {
	stats := PeriodStats{
		Window: d.period.Window, Revision: d.period.Revision, FinalizedAt: d.period.FinalizedAt,
	}
	scoreSum := new(big.Rat)
	var gaps []Gap
	issues := make(map[string]Observation)
	var issueOrder []string
	var durations []time.Duration

	for _, source := range req.Sources {
		if !d.reported[source] {
			stats.MissingSources = append(stats.MissingSources, source)
			reason := "missing_batch"
			if d.seen[source] {
				reason = "incomplete_batch"
			}
			gaps = append(gaps, Gap{Period: period, Source: source, Reason: reason})
			if !d.seen[source] {
				continue
			}
		}
		for _, o := range d.ordered[source] {
			stats.Engagements++
			switch o.Meeting {
			case MeetingHeld:
				stats.Held++
			case MeetingNotHeld:
				stats.NotHeld++
			default:
				stats.Unknown++
			}
			switch o.Disposition {
			case DispositionSelfResolved:
				stats.SelfResolved++
			case DispositionEscalated:
				stats.Escalated++
			case DispositionFailed:
				stats.Failed++
			default:
				stats.Unresolved++
			}
			if o.PeakScore != nil {
				scoreSum.Add(scoreSum, decimalRat(*o.PeakScore))
				stats.ConfusionScoreCount++
			}
			if _, ok := issues[o.IssueID]; !ok {
				issues[o.IssueID] = o
				issueOrder = append(issueOrder, o.IssueID)
			}
		}
	}

	for _, id := range issueOrder {
		fact := issues[id]
		stats.Issues++
		if !fact.ResolvedAt.IsZero() {
			stats.FinallyResolved++
			durations = append(durations, fact.ResolvedAt.Sub(fact.FirstAcceptedAt))
		}
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	stats.ResolutionValid = len(durations)
	if len(durations) > 0 {
		n := len(durations)
		if n%2 == 1 {
			stats.ResolutionMedian = durations[n/2]
		} else {
			low, high := durations[n/2-1], durations[n/2]
			stats.ResolutionMedian = low + (high-low)/2
		}
	}

	if stats.Unknown > 0 {
		gaps = append(gaps, Gap{Period: period, Reason: "unknown_meeting"})
	}
	if stats.ConfusionScoreCount != stats.Engagements {
		gaps = append(gaps, Gap{Period: period, Reason: "missing_scores"})
	}
	if stats.Engagements < req.MinimumSamples || stats.Issues < req.MinimumSamples || stats.ResolutionValid < req.MinimumSamples {
		gaps = append(gaps, Gap{Period: period, Reason: "low_sample"})
	}
	stats.ConfusionScoreSum, _ = scoreSum.Float64()
	return stats, gaps, scoreSum
}

func metrics(s PeriodStats, sum *big.Rat) (Metrics, *big.Rat, *big.Rat) {
	mean, rate := new(big.Rat), new(big.Rat)
	if s.ConfusionScoreCount > 0 {
		mean.Quo(sum, big.NewRat(int64(s.ConfusionScoreCount), 1))
	}
	if s.Issues > 0 {
		rate = big.NewRat(int64(s.FinallyResolved), int64(s.Issues))
	}
	m := Metrics{ResolutionMedian: s.ResolutionMedian, ConfusionMean: project(mean), FinalResolutionRate: project(rate)}
	return m, mean, rate
}

func project(r *big.Rat) float64 {
	f, _ := r.Float64()
	return f
}

// decimalRat 将已通过有限校验的 float64 按最短十进制字面量精确转为分数，
// 分数聚合与门槛比较共用这一固定十进制语义，不引入二进制近似。
func decimalRat(v float64) *big.Rat {
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(v, 'g', -1, 64))
	return r
}
