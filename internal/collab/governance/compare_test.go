package governance

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }

func duration(v time.Duration) *time.Duration { return &v }

func allow(context.Context, Request, string) error { return nil }

func testRequest() Request {
	return Request{
		Scope:    Scope{Space: "space", Project: "project", AuthorizationGeneration: "g1"},
		Cohort:   Cohort{Class: "c", Tier: "t", Role: "r", RoleRevision: "role-1", RuleRevision: "rules-1", BSPRevision: "bsp-1", ScorerVersion: "v1", ScorerProvider: "p", ScorerModel: "m"},
		Location: time.UTC, AsOf: time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC),
		Windows: [2]Window{
			{Start: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC)},
			{Start: time.Date(2026, time.January, 8, 0, 0, 0, 0, time.UTC), End: time.Date(2026, time.January, 9, 0, 0, 0, 0, time.UTC)},
		},
		Sources: []string{"a"}, MinimumSamples: 2,
		ConfusionIncrease: f64(1), FinalResolutionDecrease: f64(0.2), ResolutionTimeIncrease: duration(5 * time.Second),
	}
}

func snapshot(req Request, index int, revision string) Snapshot {
	w := req.Windows[index]
	return Snapshot{Period: Period{
		Scope: req.Scope, Cohort: req.Cohort, Window: w, Revision: revision,
		FinalizedAt: w.Start.AddDate(0, 0, 8),
	}}
}

func observation(prefix string, seq int, accepted time.Time, meeting Meeting, score float64, resolvedIn time.Duration) Observation {
	o := Observation{
		Seq: seq, EngagementID: fmt.Sprintf("%s-e%d", prefix, seq), IssueID: fmt.Sprintf("%s-i%d", prefix, seq),
		AcceptedAt: accepted, Meeting: meeting, PeakScore: &score, FirstAcceptedAt: accepted,
	}
	if resolvedIn >= 0 {
		o.Disposition = DispositionSelfResolved
		o.ResolvedAt = accepted.Add(resolvedIn)
	}
	return o
}

func goodSnapshots(req Request) [2]Snapshot {
	snaps := [2]Snapshot{snapshot(req, 0, "rev-0"), snapshot(req, 1, "rev-1")}
	var before, after []Observation
	for j := 1; j <= 4; j++ {
		before = append(before, observation("before", j, req.Windows[0].Start.Add(10*time.Hour), MeetingHeld, 1, 10*time.Second))
		resolvedIn := 20 * time.Second
		if j >= 3 {
			resolvedIn = -1
		}
		after = append(after, observation("after", j+4, req.Windows[1].Start.Add(10*time.Hour), MeetingHeld, 3, resolvedIn))
	}
	snaps[0].Period.Batches = []Batch{{Source: "a", Complete: true, Observations: before}}
	snaps[1].Period.Batches = []Batch{{Source: "a", Complete: true, Observations: after}}
	return snaps
}

func readOf(snaps [2]Snapshot) ReadPeriod {
	index := 0
	return func(_ context.Context, _ Request, _ Window) (Snapshot, error) {
		s := snaps[index]
		index++
		return s, nil
	}
}

func TestCompareThresholdBoundaries(t *testing.T) {
	req := testRequest()
	snaps := [2]Snapshot{snapshot(req, 0, "rev-0"), snapshot(req, 1, "rev-1")}
	scores := [2][2]float64{{0.7, 0.9}, {0.8, 1.0}}
	resolved := [2]int{7, 6}
	times := [2]time.Duration{2 * time.Hour, 8 * time.Hour}
	for period, window := range req.Windows {
		batch := Batch{Source: "a", Complete: true}
		for i := range 10 {
			elapsed := time.Duration(-1)
			if i < resolved[period] {
				elapsed = times[period]
			}
			batch.Observations = append(batch.Observations, observation(
				"boundary", period*10+i+1, window.Start.Add(time.Hour), MeetingNotHeld, scores[period][i%2], elapsed))
		}
		snaps[period].Period.Batches = []Batch{batch}
	}

	const durationDelta = 6 * time.Hour
	below, above := math.Nextafter(0.1, 0), math.Nextafter(0.1, 1)
	for _, tc := range []struct {
		name              string
		confusion, rate   float64
		durationThreshold time.Duration
		wantInvestigation bool
	}{
		{"all equal", 0.1, 0.1, durationDelta, true},
		{"confusion threshold just below", below, 0.1, durationDelta, true},
		{"confusion threshold just above", above, 0.1, durationDelta, false},
		{"rate threshold just below", 0.1, below, durationDelta, true},
		{"rate threshold just above", 0.1, above, durationDelta, false},
		{"duration threshold one nanosecond below", 0.1, 0.1, durationDelta - time.Nanosecond, true},
		{"duration threshold one nanosecond above", 0.1, 0.1, durationDelta + time.Nanosecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := req
			req.ConfusionIncrease = &tc.confusion
			req.FinalResolutionDecrease = &tc.rate
			req.ResolutionTimeIncrease = &tc.durationThreshold
			got, err := Compare(context.Background(), req, allow, readOf(snaps))
			if err != nil {
				t.Fatal(err)
			}
			if (got.Investigation != nil) != tc.wantInvestigation {
				t.Fatalf("investigation present = %t, want %t; gaps = %v",
					got.Investigation != nil, tc.wantInvestigation, got.Gaps)
			}
		})
	}
}

func TestDuplicateSourcesNotHeldAndMissingSourceDoNotPropose(t *testing.T) {
	req := testRequest()
	req.Sources = []string{"a", "b"}
	req.MultiSource = true

	before := []Observation{
		observation("dup-before", 1, req.Windows[0].Start.Add(10*time.Hour), MeetingHeld, 1, 10*time.Second),
		observation("dup-before", 2, req.Windows[0].Start.Add(11*time.Hour), MeetingHeld, 1, 10*time.Second),
	}
	after := []Observation{
		observation("dup-after", 3, req.Windows[1].Start.Add(10*time.Hour), MeetingNotHeld, 1, 10*time.Second),
		observation("dup-after", 4, req.Windows[1].Start.Add(11*time.Hour), MeetingHeld, 1, 10*time.Second),
	}
	snaps := [2]Snapshot{snapshot(req, 0, "rev-0"), snapshot(req, 1, "rev-1")}
	snaps[0].Period.Batches = []Batch{{Source: "a", Complete: true, Observations: before}}
	snaps[1].Period.Batches = []Batch{
		{Source: "a", Complete: true, Observations: after},
		{Source: "a", Complete: true, Observations: []Observation{after[0]}},
	}

	got, err := Compare(context.Background(), req, allow, readOf(snaps))
	if err != nil {
		t.Fatalf("Compare() error = %v", err)
	}
	second := got.Periods[1]
	if second.Engagements != 2 || second.Held != 1 || second.NotHeld != 1 || second.ConfusionScoreCount != 2 || second.ConfusionScoreSum != 2 {
		t.Fatalf("unexpected deduplicated stats: %+v", second)
	}
	if len(second.MissingSources) != 1 || second.MissingSources[0] != "b" {
		t.Fatalf("missing sources = %v", second.MissingSources)
	}
	if got.Investigation != nil || len(got.Gaps) == 0 {
		t.Fatalf("investigation = %#v, gaps = %v", got.Investigation, got.Gaps)
	}
}

func TestSufficientDeteriorationProposesInvestigation(t *testing.T) {
	req := testRequest()
	got, err := Compare(context.Background(), req, allow, readOf(goodSnapshots(req)))
	if err != nil {
		t.Fatalf("Compare() error = %v", err)
	}
	if len(got.Gaps) != 0 || got.Investigation == nil {
		t.Fatalf("gaps = %v, investigation = %#v", got.Gaps, got.Investigation)
	}
	inv := got.Investigation
	if inv.Revisions != [2]string{"rev-0", "rev-1"} {
		t.Fatalf("revisions = %v", inv.Revisions)
	}
	if inv.Metrics[0].ConfusionMean != 1 || inv.Metrics[1].ConfusionMean != 3 ||
		inv.Metrics[0].FinalResolutionRate != 1 || inv.Metrics[1].FinalResolutionRate != 0.5 ||
		inv.TimeChange != 10*time.Second {
		t.Fatalf("unexpected investigation basis: %+v", inv)
	}
}

func TestRevocationAndConflictReject(t *testing.T) {
	t.Run("revoked before return", func(t *testing.T) {
		req := testRequest()
		snaps := goodSnapshots(req)
		revoked := false
		reads := 0
		authorize := func(_ context.Context, _ Request, _ string) error {
			if revoked {
				return errors.New("revoked")
			}
			return nil
		}
		read := func(_ context.Context, _ Request, _ Window) (Snapshot, error) {
			s := snaps[reads]
			reads++
			if reads == 2 {
				revoked = true
			}
			return s, nil
		}

		got, err := Compare(context.Background(), req, authorize, read)
		if err == nil || !reflect.DeepEqual(got, Comparison{}) {
			t.Fatalf("Compare() = %#v, %v", got, err)
		}
	})

	t.Run("conflicting duplicate", func(t *testing.T) {
		req := testRequest()
		snaps := goodSnapshots(req)
		bad := snaps[0].Period.Batches[0].Observations[0]
		bad.PeakScore = f64(99)
		snaps[0].Period.Batches = append(snaps[0].Period.Batches,
			Batch{Source: "a", Complete: true, Observations: []Observation{bad}})

		got, err := Compare(context.Background(), req, allow, readOf(snaps))
		if err == nil || !reflect.DeepEqual(got, Comparison{}) {
			t.Fatalf("Compare() = %#v, %v", got, err)
		}
	})

	t.Run("wrong window", func(t *testing.T) {
		req := testRequest()
		snaps := goodSnapshots(req)
		wrong := snapshot(req, 0, "rev-wrong")
		var observations []Observation
		for j := 5; j <= 8; j++ {
			observations = append(observations, observation("wrong", j, req.Windows[0].Start.Add(10*time.Hour), MeetingHeld, 3, 20*time.Second))
		}
		wrong.Period.Batches = []Batch{{Source: "a", Complete: true, Observations: observations}}
		snaps[1] = wrong

		got, err := Compare(context.Background(), req, allow, readOf(snaps))
		if err == nil || !reflect.DeepEqual(got, Comparison{}) {
			t.Fatalf("Compare() = %#v, %v", got, err)
		}
	})

	t.Run("empty period finalization", func(t *testing.T) {
		req := testRequest()
		snaps := goodSnapshots(req)
		empty := snapshot(req, 1, "rev-1")
		empty.Period.Batches = []Batch{{Source: "a", Complete: true}}
		empty.Period.FinalizedAt = req.Windows[1].End.In(req.Location).AddDate(0, 0, 5)
		snaps[1] = empty

		got, err := Compare(context.Background(), req, allow, readOf(snaps))
		if err == nil || !reflect.DeepEqual(got, Comparison{}) {
			t.Fatalf("early finalization Compare() = %#v, %v", got, err)
		}

		empty.Period.FinalizedAt = req.Windows[1].End.In(req.Location).AddDate(0, 0, 6)
		snaps[1] = empty
		if _, err := Compare(context.Background(), req, allow, readOf(snaps)); err != nil {
			t.Fatalf("boundary finalization error = %v", err)
		}
	})

	t.Run("cross period sequence reuse", func(t *testing.T) {
		req := testRequest()
		snaps := goodSnapshots(req)
		snaps[1].Period.Batches[0].Observations[0].Seq = snaps[0].Period.Batches[0].Observations[0].Seq

		got, err := Compare(context.Background(), req, allow, readOf(snaps))
		if err == nil || !reflect.DeepEqual(got, Comparison{}) {
			t.Fatalf("Compare() = %#v, %v", got, err)
		}
	})
}
