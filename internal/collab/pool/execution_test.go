package pool_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/collab/pool"
)

// failedCommit stands in for a T309 commit that reports failure after fn ran
// and returned nil. What fn changed is rolled back, unless durable is set:
// then it is kept and only the answer is lost. Either way Commit fails.
type failedCommit struct {
	tx      *t309
	durable bool
}

func (c failedCommit) Commit(fn func(*pool.State, *pool.Ledger) error) error {
	c.tx.mu.Lock()
	defer c.tx.mu.Unlock()
	l, err := pool.RestoreLedger(c.tx.data)
	if err != nil {
		return err
	}
	if err := fn(c.tx.st, l); err != nil {
		return err
	}
	if c.durable {
		if c.tx.data, err = json.Marshal(l); err != nil {
			return err
		}
	}
	return errors.New("t309: commit failed")
}

func TestExecutorRunsTheCapabilityOnceAndKeepsOneArtifact(t *testing.T) {
	d := newDelegation(t)
	var runs int
	code := buildCode(&runs)
	dir := t.TempDir()
	exec := d.executorAt(t, dir, "host-tool", d.gen, code)
	ticket := d.dispatch(t, "host-src", d.cands, d.origin).Frozen
	// The tools-only host is the executor; the origin machine only delegated.
	if ticket.InitiatorHostID != "host-src" || ticket.ExecutorHostID != "host-tool" {
		t.Fatalf("delegation = %+v", ticket)
	}

	// Only the persisted record, exactly as frozen, runs; another online
	// host may not take over the original host's delegation; only the frozen
	// input and code that is pre-registered for the granted revision run.
	unknown, altered := ticket, ticket
	unknown.DispatchID = "d-x"
	altered.InputDigest = pool.DigestOf([]byte("other input"))
	if _, err := exec.Run(d.tx, d.now, unknown, d.input); !errors.Is(err, pool.ErrDelegationNotFound) {
		t.Fatalf("unknown number = %v, want not found", err)
	}
	if _, err := exec.Run(d.tx, d.now, altered, d.input); !errors.Is(err, pool.ErrDispatchConflict) {
		t.Fatalf("same number with other input = %v, want conflict", err)
	}
	other := d.executorAt(t, t.TempDir(), "host-zzz", d.gen, code)
	if _, err := other.Run(d.tx, d.now, ticket, d.input); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("other host Run = %v, want unauthorized", err)
	}
	if _, err := exec.Run(d.tx, d.now, ticket, []byte("other input")); !errors.Is(err, pool.ErrInputMismatch) {
		t.Fatalf("other input = %v, want mismatch", err)
	}
	// build revision 2 is a candidate T309 trusts this host to hold, but the
	// executor was built with revision 1 only.
	revision2 := d.request
	revision2.CapabilityRevision = 2
	unregistered, err := d.try("host-src", []pool.CapabilityCandidate{{HostID: "host-tool", Capability: "build", Revision: 2}},
		d.task("d-2", "task-2", "run-2"), revision2)
	if err != nil {
		t.Fatalf("Dispatch(d-2): %v", err)
	}
	if _, err := exec.Run(d.tx, d.now, unregistered.Frozen, d.input); !errors.Is(err, pool.ErrCapabilityNotGranted) {
		t.Fatalf("unregistered capability revision = %v, want not granted", err)
	}
	// Authorized but offline is a refusal as well.
	if _, err := exec.Run(d.tx, d.now.Add(2*time.Minute), ticket, d.input); !errors.Is(err, pool.ErrHostOffline) {
		t.Fatalf("offline Run = %v, want host offline", err)
	}
	if runs != 0 {
		t.Fatalf("capability ran %d times before it was admitted", runs)
	}
	if _, err := exec.Probe(ticket); !errors.Is(err, pool.ErrDelegationNotFound) {
		t.Fatalf("a refused run left a claim: %v", err)
	}

	// The one real run files exactly one claim, one artifact and one
	// completion record, all under the digest of the delegation and none
	// under the dispatch number; the artifact on disk hashes to the receipt.
	receipt, err := exec.Run(d.tx, d.now, ticket, d.input)
	want := d.wantArtifact()
	if err != nil || receipt.DispatchID != "d-1" || receipt.ExecutorHostID != "host-tool" ||
		receipt.ExecutionCount != 1 || receipt.Artifact == nil || *receipt.Artifact != want || runs != 1 {
		t.Fatalf("Run = %+v, %v (runs %d), want artifact %+v", receipt, err, runs, want)
	}
	name := onlyFile(t, dir, "artifacts")
	if onlyFile(t, dir, "claims") != name || onlyFile(t, dir, "results") != name {
		t.Fatalf("claim, artifact and completion are not filed under one delegation")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "artifacts", name)); err != nil || pool.DigestOf(b) != want.Digest || int64(len(b)) != want.Size {
		t.Fatalf("artifact on disk = %d bytes, %v; want %s", len(b), err, want.Digest)
	}
	if rec := d.record(t, "d-1"); rec.Status != pool.StatusDone || rec.Receipt == nil || !sameReceipt(*rec.Receipt, receipt) {
		t.Fatalf("settled record = %+v, want receipt %+v", rec, receipt)
	}

	// Neither a repeated call nor a restarted executor runs it again; both
	// read back the same result, and so do the read-only queries.
	for _, again := range []*pool.Executor{exec, d.executorAt(t, dir, "host-tool", d.gen, code)} {
		if r, err := again.Run(d.tx, d.now, ticket, d.input); err != nil || !sameReceipt(r, receipt) || runs != 1 {
			t.Fatalf("repeat Run = %+v, %v (runs %d)", r, err, runs)
		}
	}
	if c, err := exec.Probe(ticket); err != nil || !sameFrozen(c.Frozen, ticket) || !sameReceipt(c.Receipt, receipt) {
		t.Fatalf("Probe = %+v, %v", c, err)
	}
	if b, err := exec.ReadArtifact(ticket, want.Digest); err != nil || !bytes.Equal(b, []byte("artifact of synthetic input")) {
		t.Fatalf("ReadArtifact = %q, %v", b, err)
	}
	if _, err := exec.ReadArtifact(ticket, pool.DigestOf([]byte("other artifact"))); !errors.Is(err, pool.ErrArtifactMismatch) {
		t.Fatalf("ReadArtifact with another digest = %v, want mismatch", err)
	}
}

func TestExecutorAdmissionFollowsItsCommit(t *testing.T) {
	d := newDelegation(t)
	var runs int
	code := buildCode(&runs)
	dir := t.TempDir()
	exec := d.executorAt(t, dir, "host-tool", d.gen, code)
	ticket := d.dispatch(t, "host-src", d.cands, d.origin).Frozen

	// The admission went through and its commit was then rolled back. The
	// call fails and nothing runs; nothing is filed on the host and the
	// ledger holds no admission: the rollback took the whole of it back.
	if _, err := exec.Run(failedCommit{tx: d.tx}, d.now, ticket, d.input); err == nil || runs != 0 {
		t.Fatalf("Run over a rolled-back commit = %v (runs %d); want a failure and nothing run", err, runs)
	}
	if rec := d.record(t, "d-1"); rec.Status != pool.StatusDispatched || rec.Receipt != nil {
		t.Fatalf("record after the rollback = %+v; want a delegation that was never admitted", rec)
	}
	for _, sub := range []string{"claims", "artifacts", "results"} {
		if names, err := fileNames(filepath.Join(dir, sub)); err != nil || len(names) != 0 {
			t.Fatalf("%s holds %v (%v) after the rollback; want nothing", sub, names, err)
		}
	}
	if _, err := exec.Probe(ticket); !errors.Is(err, pool.ErrDelegationNotFound) {
		t.Fatalf("Probe after the rollback = %v, want not found", err)
	}

	// The ledger is reopened and the original host runs the same number
	// again, once: it files one claim, one artifact and one completion, and
	// the record ends with the receipt.
	d.restart(t)
	exec = d.executorAt(t, dir, "host-tool", d.gen, code)
	receipt, err := exec.Run(d.tx, d.now, ticket, d.input)
	want := d.wantArtifact()
	if err != nil || receipt.DispatchID != "d-1" || receipt.ExecutorHostID != "host-tool" ||
		receipt.ExecutionCount != 1 || receipt.Artifact == nil || *receipt.Artifact != want || runs != 1 {
		t.Fatalf("Run after the rollback = %+v, %v (runs %d), want artifact %+v", receipt, err, runs, want)
	}
	name := onlyFile(t, dir, "artifacts")
	if onlyFile(t, dir, "claims") != name || onlyFile(t, dir, "results") != name {
		t.Fatalf("claim, artifact and completion are not filed under one delegation")
	}
	if rec := d.record(t, "d-1"); rec.Status != pool.StatusDone || rec.Receipt == nil || !sameReceipt(*rec.Receipt, receipt) {
		t.Fatalf("settled record = %+v, want receipt %+v", rec, receipt)
	}

	// Another delegation is admitted and its commit makes that durable, but
	// the answer says it failed. Run runs nothing on a failed commit and
	// files nothing; the admission stays on record.
	second := d.dispatch(t, "host-src", d.cands, d.task("d-2", "task-2", "run-2")).Frozen
	var more int
	exec = d.executorAt(t, dir, "host-tool", d.gen, buildCode(&more))
	if _, err := exec.Run(failedCommit{tx: d.tx, durable: true}, d.now, second, d.input); err == nil || more != 0 {
		t.Fatalf("Run over a lost answer = %v (runs %d); want a failure and nothing run", err, more)
	}
	if rec := d.record(t, "d-2"); rec.Status != pool.StatusAdmitted || rec.Receipt != nil {
		t.Fatalf("record after the lost answer = %+v; want an admitted delegation", rec)
	}

	// Reopened, it is admitted without a result: that stays unknown, to a
	// restarted executor as well. Nothing runs again and nothing is filed:
	// a failed answer never clears the admission.
	d.restart(t)
	for _, x := range []*pool.Executor{exec, d.executorAt(t, dir, "host-tool", d.gen, buildCode(&more))} {
		if _, err := x.Run(d.tx, d.now, second, d.input); !errors.Is(err, pool.ErrResultUnknown) || more != 0 {
			t.Fatalf("repeat Run over a lost answer = %v (runs %d); want unknown and nothing run", err, more)
		}
	}
	if _, err := exec.Probe(second); !errors.Is(err, pool.ErrDelegationNotFound) {
		t.Fatalf("Probe after a lost answer = %v, want not found", err)
	}
	if onlyFile(t, dir, "claims") != name || onlyFile(t, dir, "artifacts") != name || onlyFile(t, dir, "results") != name {
		t.Fatalf("the second delegation filed something; only the first may be on record")
	}
}
