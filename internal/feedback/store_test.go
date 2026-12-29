package feedback

import (
	"context"
	"encoding/csv"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testConfig(t *testing.T) Config {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "feedback")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return Config{PrivateDir: dir, Scope: Scope{"workspace", "project", "permission", "scorer-v1"},
		Authorize: func(context.Context, Scope, Action) error { return nil }}
}

func openTest(t *testing.T, cfg Config) *Store {
	t.Helper()
	store, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func sampleFacts() []Fact {
	firstDay := time.Date(2026, 12, 1, 23, 0, 0, 0, time.UTC)
	makeFact := func(id string, day int) Fact {
		return Fact{EventID: id, EvidenceID: "ref-" + id, At: firstDay.AddDate(0, 0, day)}
	}
	l2 := Handling{ID: "handling-2", IssueID: "issue", TaskID: "task", RunID: "run-2", Layer: "L2",
		ActorID: "actor-2", ActorVersion: "v1", GoalRevision: "goal-v1", BSPID: "bsp", BSPRevision: "v1",
		Industry: "零售", Profession: "售后", Category: "库存"}
	l3, l4 := l2, l2
	l3.ID, l3.Layer, l3.ActorID, l3.RunID = "handling-3", "L3", "actor-3", "run-3"
	l4.ID, l4.Layer, l4.ActorID, l4.RunID = "handling-4", "L4", "actor-4", "run-4"
	accept := makeFact("accept", 0)
	accept.Handling = &l2
	first := makeFact("first", 0)
	zero := 0.0
	first.Decision = &Decision{HandlingID: l2.ID, PointID: "route", Order: 1, Score: &zero}
	repeat := makeFact("repeat", 1)
	high := 90.0
	repeat.Decision = &Decision{HandlingID: l2.ID, PointID: "route", Order: 2, Score: &high}
	late := makeFact("late", 3)
	late.Decision = &Decision{HandlingID: l2.ID, PointID: "verify", Order: 1, Score: &high}
	entry := makeFact("entry", 0)
	entry.Ask = &Ask{HandlingID: l2.ID, Tool: "ask_l3", TargetRef: l3.ActorID, CommandID: "question", Phase: "entry"}
	retry := makeFact("retry", 1)
	retry.Ask = entry.Ask
	sent := makeFact("sent", 1)
	value := *entry.Ask
	value.Phase = "sent"
	sent.Ask = &value
	to3 := makeFact("accept-3", 1)
	to3.Transfer = &Transfer{FromID: l2.ID, Receiver: l3}
	to4 := makeFact("accept-4", 2)
	to4.Transfer = &Transfer{FromID: l3.ID, Receiver: l4}
	disposition := makeFact("close", 4)
	disposition.Disposition = &Disposition{HandlingID: l4.ID, Outcome: "direct"}
	incoming := makeFact("incoming", 0)
	incoming.Delegation = &Delegation{
		TaskID: "package", RunID: "run", FromLayer: "L4", ToLayer: "L3", FromID: "actor-4", ToID: l3.ActorID,
		BSPID: l3.BSPID, BSPRevision: l3.BSPRevision, Industry: l3.Industry, Profession: l3.Profession, ActorVersion: "v1",
	}
	outgoing := makeFact("outgoing", 0)
	outgoing.Delegation = &Delegation{
		TaskID: "delegated", RunID: "run", FromLayer: "L3", ToLayer: "L2", FromID: l3.ActorID, ToID: l2.ActorID,
		BSPID: l2.BSPID, BSPRevision: l2.BSPRevision, Industry: l2.Industry, Profession: l3.Profession, ActorVersion: "v1",
	}
	return []Fact{accept, first, repeat, late, entry, retry, sent, to3, to4, disposition, incoming, outgoing}
}

func TestCrossDayProjection(t *testing.T) {
	ctx := context.Background()
	store := openTest(t, testConfig(t))
	facts := sampleFacts()
	if err := store.Record(ctx, facts[:7]...); err != nil {
		t.Fatal(err)
	}
	opts := ExportOptions{Batch: "trusted-batch", Location: time.FixedZone("host", 8*3600)}
	before, err := store.Export(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(before.Points), ",transfer,") {
		t.Fatal("consultation changed responsibility")
	}
	if err := store.Record(ctx, facts[7:]...); err != nil {
		t.Fatal(err)
	}
	got, err := store.Export(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	points := readCSV(t, got.Points)
	if len(points) != 6 || points[1][1] != "2026-12-02" || points[1][12] != "0" ||
		points[2][18] != "2026-12-03" || points[3][18] != "2026-12-05" ||
		points[4][1] != "2026-12-03" || points[4][11] != "transfer" || points[4][12] != "" ||
		points[5][1] != "2026-12-04" || points[5][11] != "open" {
		t.Fatalf("unexpected points: %v", points)
	}
	if points[1][15] != "1" || len(readCSV(t, got.Asks)) != 4 {
		t.Fatalf("logical retry and send mismatch: %s", got.Asks)
	}
	if links := readCSV(t, got.Links); len(links) != 3 || links[1][8] != "incoming" || links[2][8] != "outgoing" {
		t.Fatalf("unexpected delegation: %v", links)
	}
	if updates := readCSV(t, got.Updates); len(updates) != 2 || updates[1][3] != "2026-12-06" {
		t.Fatalf("unexpected disposition: %v", updates)
	}
}

func readCSV(t *testing.T, data []byte) [][]string {
	t.Helper()
	rows, err := csv.NewReader(strings.NewReader(string(data))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestConcurrentReplayAndAtomicConflict(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	first, second := openTest(t, cfg), openTest(t, cfg)
	facts := sampleFacts()
	var group sync.WaitGroup
	for _, store := range []*Store{first, second} {
		group.Add(1)
		go func(store *Store) {
			defer group.Done()
			if err := store.Record(ctx, facts[:2]...); err != nil {
				t.Error(err)
			}
		}(store)
	}
	group.Wait()
	corrupt := facts[1]
	corrupt.EvidenceID = "conflict"
	if err := first.Record(ctx, facts[2], corrupt); !errors.Is(err, ErrConflict) {
		t.Fatalf("wanted conflict, got %v", err)
	}
	replayed, err := second.Page(ctx, 0, 10)
	if err != nil || len(replayed) != 2 {
		t.Fatalf("partial commit or duplicate: %v, %v", replayed, err)
	}
	next, err := second.Page(ctx, replayed[0].Sequence, 1)
	if err != nil || len(next) != 1 || next[0].Fact.EventID != facts[1].EventID {
		t.Fatalf("cursor failed: %v, %v", next, err)
	}
}

func TestScopeAndRevocation(t *testing.T) {
	cfg := testConfig(t)
	var revoked atomic.Bool
	cfg.Authorize = func(_ context.Context, scope Scope, _ Action) error {
		if revoked.Load() || scope != cfg.Scope {
			return ErrDenied
		}
		return nil
	}
	store := openTest(t, cfg)
	ctx := context.Background()
	if err := store.Record(ctx, sampleFacts()[0]); err != nil {
		t.Fatal(err)
	}
	other := cfg
	other.Scope.ProjectID = "other-project"
	other.Authorize = func(context.Context, Scope, Action) error { return nil }
	if opened, err := Open(ctx, other); !errors.Is(err, ErrDenied) {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("wrong scope error: %v", err)
	}
	revoked.Store(true)
	if _, err := store.Export(ctx, ExportOptions{Batch: "batch", Location: time.UTC}); !errors.Is(err, ErrDenied) {
		t.Fatalf("export after revocation: %v", err)
	}
	if _, err := store.Page(ctx, 0, 10); !errors.Is(err, ErrDenied) {
		t.Fatalf("page after revocation: %v", err)
	}
	if err := store.Record(ctx, sampleFacts()[1]); !errors.Is(err, ErrDenied) {
		t.Fatalf("write after revocation: %v", err)
	}
}
