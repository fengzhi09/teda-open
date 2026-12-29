package pool_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/collab/pool"
)

func TestReconcileAsksTheOriginalHostEveryTime(t *testing.T) {
	d := newDelegation(t)
	var runs int
	code := buildCode(&runs)
	dir := t.TempDir()
	exec := d.executorAt(t, dir, "host-tool", d.gen, code)
	ticket := d.dispatch(t, "host-src", d.cands, d.origin).Frozen
	// probe counts how often the original host is asked.
	asked := 0
	probe := func(f pool.Frozen) (pool.Completion, error) {
		asked++
		return exec.Probe(f)
	}

	// Contact is lost after the artifact is durable but before its receipt
	// is: the capability ran once, the ledger holds the admission and no
	// receipt.
	d.tx.failAt = 2
	if _, err := exec.Run(d.tx, d.now, ticket, d.input); err == nil || runs != 1 {
		t.Fatalf("Run = %v (runs %d); want one run and a failed receipt commit", err, runs)
	}
	if rec := d.record(t, "d-1"); rec.Status != pool.StatusAdmitted || rec.Receipt != nil {
		t.Fatalf("record after the lost receipt = %+v", rec)
	}
	// Without a receipt the task stays open instead of being dispatched again.
	if _, err := d.try("host-src", d.cands, d.task("d-2", "task-1", "run-2"), d.request); !errors.Is(err, pool.ErrTaskDispatched) {
		t.Fatalf("second number without a receipt = %v, want already dispatched", err)
	}

	// Another host cannot answer for the original one, neither in this space
	// nor under the same host id in another space, and nothing is written.
	other := d.executorAt(t, t.TempDir(), "host-zzz", d.gen, code)
	if _, err := pool.Reconcile(d.tx, d.init, d.now, "d-1", other.Probe); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("Reconcile by another host = %v, want unauthorized", err)
	}
	strangerCreds := d.asHost("host-tool")
	strangerCreds.SpaceID = "other-space"
	stranger, err := pool.NewExecutor(t.TempDir(), strangerCreds, code)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Reconcile(d.tx, d.init, d.now, "d-1", stranger.Probe); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("Reconcile by the same host in another space = %v, want unauthorized", err)
	}
	if rec := d.record(t, "d-1"); rec.Receipt != nil || asked != 0 {
		t.Fatalf("record = %+v after %d answers of the original host", rec, asked)
	}

	// The original host answers: the receipt it made durable is recovered,
	// once, and nothing runs again. Only now does the task take a new
	// number, and only for another run.
	want := d.wantArtifact()
	r, err := pool.Reconcile(d.tx, d.init, d.now, "d-1", probe)
	if err != nil || r.Artifact == nil || *r.Artifact != want || asked != 1 || runs != 1 {
		t.Fatalf("Reconcile = %+v, %v (asked %d, runs %d)", r, err, asked, runs)
	}
	if rec := d.record(t, "d-1"); rec.Status != pool.StatusDone || rec.Receipt == nil || !sameReceipt(*rec.Receipt, r) {
		t.Fatalf("record after recovery = %+v", rec)
	}
	if _, err := d.try("host-src", d.cands, d.task("d-2", "task-1", "run-1"), d.request); !errors.Is(err, pool.ErrTaskDispatched) {
		t.Fatalf("second number for the same run after recovery = %v, want already dispatched", err)
	}
	d.dispatch(t, "host-src", d.cands, d.task("d-2", "task-1", "run-2"))

	// A receipt already on record is not simply returned: the original host
	// is asked again and its artifact read back as it is now, and the same
	// answer leaves the record as it is.
	again, err := pool.Reconcile(d.tx, d.init, d.now, "d-1", probe)
	if err != nil || !sameReceipt(again, r) || asked != 2 || runs != 1 {
		t.Fatalf("Reconcile over an old receipt = %+v, %v (asked %d, runs %d)", again, err, asked, runs)
	}
	if rec := d.record(t, "d-1"); rec.Status != pool.StatusDone || !sameReceipt(*rec.Receipt, r) {
		t.Fatalf("record after a repeated reconciliation = %+v", rec)
	}

	// The record holds only while the original host really holds the
	// artifact: a replaced artifact is refused, and the receipt is left as
	// it was until the artifact is back.
	blob := filepath.Join(dir, "artifacts", onlyFile(t, dir, "artifacts"))
	original, err := os.ReadFile(blob)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Reconcile(d.tx, d.init, d.now, "d-1", probe)
	wantErr(t, "Reconcile over a replaced artifact", err, pool.ErrArtifactMismatch)
	wantErr(t, "Reconcile over a replaced artifact", err, pool.ErrDispatchUnknown)
	if asked != 3 || runs != 1 {
		t.Fatalf("replaced artifact: asked %d, runs %d; want the host asked and nothing run", asked, runs)
	}
	if rec := d.record(t, "d-1"); rec.Status != pool.StatusDone || !sameReceipt(*rec.Receipt, r) {
		t.Fatalf("a refused reconciliation changed the record to %+v", rec)
	}
	if err := os.WriteFile(blob, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if back, err := pool.Reconcile(d.tx, d.init, d.now, "d-1", probe); err != nil || !sameReceipt(back, r) || asked != 4 {
		t.Fatalf("Reconcile after the artifact is back = %+v, %v (asked %d)", back, err, asked)
	}

	// Only the trusted current initiator may ask, and the original host is
	// not asked for anyone else; an old generation is refused as readily for
	// old credentials as for an old record.
	for _, tc := range []struct {
		what string
		c    pool.Credentials
		id   pool.DispatchID
		want error
	}{
		{"another host", d.asHost("host-tool"), "d-1", pool.ErrUnauthorized},
		{"an unknown host", pool.Credentials{SpaceID: d.space, ProjectID: d.proj, HostID: "host-nobody", Generation: d.gen}, "d-1", pool.ErrHostNotRegistered},
		{"an unknown delegation", d.init, "d-none", pool.ErrDelegationNotFound},
	} {
		if _, err := pool.Reconcile(d.tx, tc.c, d.now, tc.id, probe); !errors.Is(err, tc.want) {
			t.Fatalf("Reconcile by %s = %v, want %v", tc.what, err, tc.want)
		}
	}
	if _, err := pool.Reconcile(d.tx, d.init, d.now, "d-1", nil); !errors.Is(err, pool.ErrInvalidRequest) {
		t.Fatalf("Reconcile without a probe = %v, want invalid request", err)
	}
	d.must(d.s.RevokeAuthorization(d.now, d.space, d.proj, d.gen))
	d.must(d.s.GrantAuthorization(d.now, pool.Grant{
		SpaceID: d.space, ProjectID: d.proj, Generation: 2, ExpiresAt: d.now.Add(time.Hour),
	}))
	current := d.init
	current.Generation = 2
	for _, c := range []pool.Credentials{d.init, current} {
		if _, err := pool.Reconcile(d.tx, c, d.now, "d-1", probe); !errors.Is(err, pool.ErrStaleGeneration) {
			t.Fatalf("Reconcile under generation %d = %v, want stale", c.Generation, err)
		}
	}
	if asked != 4 || runs != 1 {
		t.Fatalf("refused reconciliations asked the host %d times (runs %d); want 4 and 1", asked, runs)
	}
}
