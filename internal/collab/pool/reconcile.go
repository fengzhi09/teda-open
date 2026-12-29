package pool

import (
	"errors"
	"fmt"
	"time"
)

// Probe answers for the fixed executor of a delegation, read-only. T309 wires
// it to the very host the delegation names; it is never asked to run or redo
// anything.
type Probe func(f Frozen) (Completion, error)

// Reconcile establishes the outcome of one delegation for its trusted current
// initiator and recovers a lost receipt. It authorizes the caller with the
// State of the T303 transaction, reads the original record from the persisted
// ledger and asks the fixed executor through probe, every time: a receipt the
// ledger already keeps is checked against what the original host holds now
// rather than simply returned. A whole receipt that matches the record is
// written back to the ledger, once and idempotently, so a result the original
// host made durable is recovered even when its answer never arrived, and a
// record that already holds that same receipt is left as it is. Nothing is
// ever run here.
//
// Whatever cannot be established is ErrDispatchUnknown and writes nothing: the
// host answers for another project, delegation or executor, the artifact no
// longer matches its digest, the run left no whole result, or the host cannot
// be reached. An old-generation record keeps its facts but is refused with
// ErrStaleGeneration: it can never push the current task forward.
func Reconcile(tx Tx, c Credentials, now time.Time, id DispatchID, probe Probe) (Receipt, error) {
	if probe == nil {
		return Receipt{}, ErrInvalidRequest
	}
	var f Frozen
	if err := tx.Commit(func(st *State, l *Ledger) error {
		d, err := l.origin(st, c, now, id)
		if err != nil {
			return err
		}
		f = d.Frozen
		return nil
	}); err != nil {
		return Receipt{}, err
	}
	got, err := probe(f)
	if err != nil {
		return Receipt{}, unestablished(err)
	}
	if !got.Frozen.same(f) {
		return Receipt{}, unestablished(ErrDispatchConflict)
	}
	if err := got.Receipt.complete(f); err != nil {
		return Receipt{}, unestablished(err)
	}
	var kept Receipt
	if err := tx.Commit(func(st *State, l *Ledger) (err error) {
		// The same initiator, still current, and the same record as were
		// read decide what is written back. The probe re-read the artifact on
		// the original host against its receipt; a receipt already on record
		// is kept as it is when it is the very same one, and a different one
		// is refused as a conflict.
		if _, err = l.origin(st, c, now, id); err != nil {
			return err
		}
		kept, err = l.finish(f, got.Receipt)
		return err
	}); err != nil {
		return Receipt{}, err
	}
	return kept, nil
}

// origin authorizes the trusted current initiator of delegation id and
// returns its record from the persisted ledger. Only the host that made the
// delegation, under the generation it was made in, may ask for it.
//
// A host that has since been stopped by T303 stays refused with
// ErrHostRevoked, with one exception for what it already holds: a delegation
// it made to itself that was admitted, or is already done, under the
// generation it still carries, while it keeps its execute capability. That
// lets the original host be probed for the receipt it may hold; nothing new
// is handed to a stopped host this way.
func (l *Ledger) origin(st *State, c Credentials, now time.Time, id DispatchID) (*Delegation, error) {
	if err := l.ready(); err != nil {
		return nil, err
	}
	if err := st.ready(); err != nil {
		return nil, err
	}
	auth, caller, err := st.authenticateHost(c, now)
	if err != nil {
		if errors.Is(err, ErrHostRevoked) {
			return l.originHeld(st, c, id, err)
		}
		return nil, err
	}
	if !canExecute(caller.Access) {
		return nil, ErrUnauthorized
	}
	d := l.get(c.SpaceID, c.ProjectID, id)
	if d == nil {
		return nil, ErrDelegationNotFound
	}
	if d.InitiatorHostID != c.HostID {
		return nil, ErrUnauthorized
	}
	if d.Generation != auth.Generation {
		return nil, ErrStaleGeneration
	}
	return d, nil
}

// originHeld is the exception to a stopped host, and settles only the record
// the stopped host already holds. The record must be in the ledger, name the
// very host as both initiator and fixed executor, be admitted or done under
// the generation the host still carries, and the host must still hold the
// execute capability. Every other case keeps revoked.
func (l *Ledger) originHeld(st *State, c Credentials, id DispatchID, revoked error) (*Delegation, error) {
	d := l.get(c.SpaceID, c.ProjectID, id)
	if d == nil {
		return nil, revoked
	}
	if d.InitiatorHostID != c.HostID || d.ExecutorHostID != c.HostID {
		return nil, revoked
	}
	if d.Generation != c.Generation {
		return nil, revoked
	}
	if d.Status != StatusAdmitted && d.Status != StatusDone {
		return nil, revoked
	}
	host, ok := st.Hosts[hostKey(c.SpaceID, c.ProjectID, c.HostID)]
	if !ok || !canExecute(host.Access) {
		return nil, revoked
	}
	return d, nil
}

func unestablished(err error) error {
	return fmt.Errorf("%w: %w", ErrDispatchUnknown, err)
}
