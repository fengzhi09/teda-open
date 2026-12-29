package pool_test

import (
	"errors"
	"testing"

	"teda/internal/collab/pool"
)

type stopProbeLostReceipt struct {
	authority pool.Tx
	commits   int
}

func (tx *stopProbeLostReceipt) Commit(change func(*pool.State, *pool.Ledger) error) error {
	tx.commits++
	if tx.commits == 2 {
		return errors.New("synthetic loss before central receipt commit")
	}
	return tx.authority.Commit(change)
}

func TestT304StoppedLocalOriginalRecoversUnrecordedReceipt(t *testing.T) {
	d := newDelegation(t)
	candidates := []pool.CapabilityCandidate{{HostID: d.init.HostID, Capability: d.request.Capability, Revision: d.request.CapabilityRevision}}
	ticket := d.dispatch(t, d.init.HostID, candidates, d.origin).Frozen
	unadmitted := d.dispatch(t, d.init.HostID, candidates, d.task("unadmitted", "pending-task", "pending-run")).Frozen
	var runs int
	dir := t.TempDir()
	exec := d.executorAt(t, dir, d.init.HostID, d.gen, buildCode(&runs))
	if _, err := exec.Run(&stopProbeLostReceipt{authority: d.tx}, d.now, ticket, d.input); err == nil || runs != 1 {
		t.Fatalf("lost receipt: err=%v runs=%d", err, runs)
	}
	if record := d.record(t, ticket.DispatchID); record == nil || record.Status != pool.StatusAdmitted || record.Receipt != nil {
		t.Fatalf("central record before stop = %+v", record)
	}
	d.must(d.s.RevokeHost(d.now, d.space, d.init.HostID))
	d.restart(t)
	reopened := d.executorAt(t, dir, d.init.HostID, d.gen, buildCode(&runs))
	for range 2 {
		receipt, err := pool.Reconcile(d.tx, d.init, d.now, ticket.DispatchID, reopened.Probe)
		if err != nil || runs != 1 || receipt.Artifact == nil || *receipt.Artifact != d.wantArtifact() {
			t.Fatalf("original receipt: receipt=%+v err=%v runs=%d", receipt, err, runs)
		}
	}
	if _, err := pool.Reconcile(d.tx, d.init, d.now, unadmitted.DispatchID, reopened.Probe); !errors.Is(err, pool.ErrHostRevoked) {
		t.Fatalf("stopped host may query unadmitted dispatch: %v", err)
	}
	stale := d.init
	stale.Generation++
	if _, err := pool.Reconcile(d.tx, stale, d.now, ticket.DispatchID, reopened.Probe); !errors.Is(err, pool.ErrStaleGeneration) {
		t.Fatalf("stale generation may query stopped host receipt: %v", err)
	}
}
