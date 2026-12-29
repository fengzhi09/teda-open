package pool

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// CapabilityRef names one revision of pre-registered host code.
type CapabilityRef struct {
	Capability CapabilityID
	Revision   uint64
}

// CapabilityCode is host code registered when the executor is built, keyed
// strictly by capability name and revision. Run is the only thing that can
// ever run for a delegation: no caller chooses a command, a script or a path.
type CapabilityCode struct {
	Capability CapabilityID
	Revision   uint64
	Run        func(input []byte) (artifact []byte, err error)
}

// Completion is the record an executor makes durable once a delegation is
// finished on it: the frozen delegation it belongs to and its receipt. It is
// written last and atomically, so it only ever exists whole.
type Completion struct {
	Frozen  Frozen  `json:"frozen"`
	Receipt Receipt `json:"receipt"`
}

// Executor is the trusted executor of one host, bound by its host
// credentials rather than by any role instance. dir is the private directory
// of that host on its own machine; it holds the durable claims, artifacts and
// completion records and is never derived from any input.
type Executor struct {
	creds Credentials
	dir   string
	code  map[CapabilityRef]CapabilityCode
}

func NewExecutor(dir string, c Credentials, code []CapabilityCode) (*Executor, error) {
	if dir == "" || !validText(string(c.HostID)) || len(code) == 0 {
		return nil, ErrInvalidRequest
	}
	x := &Executor{creds: c, dir: dir, code: make(map[CapabilityRef]CapabilityCode, len(code))}
	for _, cc := range code {
		ref := CapabilityRef{Capability: cc.Capability, Revision: cc.Revision}
		if _, dup := x.code[ref]; dup || cc.Run == nil || !validText(string(cc.Capability)) || cc.Revision == 0 {
			return nil, ErrInvalidRequest
		}
		x.code[ref] = cc
	}
	for _, sub := range []string{"claims", "artifacts", "results"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	return x, nil
}

// current authenticates this host under the T303 authorization that is
// current now. Not authorized (unknown, stale, stopped or expired) and
// authorized but offline are different answers and stay different: a stopped
// host fails with ErrHostRevoked, whatever heartbeat is on record.
func (x *Executor) current(st *State, now time.Time) (*AuthState, *HostState, error) {
	auth, h, err := st.authenticateHost(x.creds, now)
	if err != nil {
		return nil, nil, err
	}
	if !canExecute(h.Access) {
		return nil, nil, ErrUnauthorized
	}
	if !st.hostOnline(h, auth, now) {
		return nil, nil, ErrHostOffline
	}
	return auth, h, nil
}

// Run executes a presented delegation at most once on this host and returns
// the receipt the ledger keeps. Every admission is decided with the State of
// the same T303 transaction as the ledger: only a persisted record, exactly
// as frozen, that names this host, has not expired and whose initiator and
// executor are both still authorized and not stopped may begin here. The
// capability and the input digest are decided in that same transaction too,
// and so is the admission: the record changes to StatusAdmitted there and
// nothing else marks it. Nothing is filed and nothing runs inside the
// transaction, so a commit that fails invokes nothing: rolled back, the
// number is free to be run again; not rolled back, the admission stands and
// the number is never run again. Exactly the one call whose admission the
// commit confirmed files the claim of the original host and invokes the
// handler, after the transaction and outside the lock. Any later call only
// reads back what an earlier one made durable, and only for the frozen
// input: a different input is a mismatch whatever is on record. An admission
// without a whole result, and a handler that failed or was cancelled, leaves
// the result unknown: no failure is recorded and nothing is run again. A
// claim filed by an earlier build, before the ledger recorded admissions,
// counts as an admission as well.
func (x *Executor) Run(tx Tx, now time.Time, ticket Frozen, input []byte) (Receipt, error) {
	// The digest is taken over a private copy of the input, and the handler
	// is given that same copy: nothing outside can change the bytes between.
	in := slices.Clone(input)
	sum := DigestOf(in)
	// A claim already on record was filed by an earlier build, inside its
	// transaction. It is read here, before this one and without writing
	// anything, and it is kept: such a delegation is never run again.
	legacy := x.claimed(ticket)
	var (
		done     bool
		recorded Receipt
		artifact Artifact
		code     CapabilityCode
		first    bool
	)
	if err := tx.Commit(func(st *State, l *Ledger) (err error) {
		d, err := l.admit(x, st, now, ticket)
		if err != nil {
			return err
		}
		// The input is checked before anything on record is consulted: a
		// different input is a mismatch, never a read-back.
		if sum != ticket.InputDigest {
			return ErrInputMismatch
		}
		if d.Receipt != nil {
			// Only copies of the values leave the transaction; the record
			// itself stays with the snapshot it was read in.
			recorded, done = *d.Receipt, true
			if recorded.Artifact != nil {
				artifact = *recorded.Artifact
				recorded.Artifact = &artifact
			}
			return nil // a real result is recorded: never run again
		}
		if d.Status != StatusDispatched || legacy {
			return nil // admitted already, by the record or by a claim of an earlier build: only read back
		}
		var ok bool
		code, ok = x.code[CapabilityRef{Capability: ticket.Capability, Revision: ticket.CapabilityRevision}]
		if !ok {
			return ErrCapabilityNotGranted
		}
		// The admission is made here, as the status of the record: the
		// commit alone makes it durable, and nothing is filed and nothing
		// runs before it confirms.
		d.Status = StatusAdmitted
		first = true
		return nil
	}); err != nil {
		return Receipt{}, err // a failed commit, rolled back or not, runs nothing
	}
	if done {
		return recorded, nil // a real result is recorded: never run again
	}
	if !first {
		// An earlier call was admitted. This one may only read back.
		r, err := x.readBack(ticket)
		if errors.Is(err, ErrDelegationNotFound) {
			// Admitted on record with no claim filed: the call that was
			// admitted did not get that far, and nothing runs in its place.
			return Receipt{}, fmt.Errorf("%w: admitted, but no claim is on record", ErrResultUnknown)
		}
		return r, err
	}
	// The commit confirmed the admission. Only now is the claim filed, as
	// the evidence of the original host, and only then does the handler
	// run, outside the lock.
	if err := x.claim(ticket); err != nil {
		return Receipt{}, unknown(err)
	}
	receipt, err := x.execute(ticket, code, in, now)
	if err != nil {
		return Receipt{}, err
	}
	var kept Receipt
	if err := tx.Commit(func(_ *State, l *Ledger) (err error) {
		kept, err = l.finish(ticket, receipt)
		return err
	}); err != nil {
		return Receipt{}, err
	}
	return kept, nil
}

// admit is the admission of a presented delegation on this host, decided
// with the State of the same T303 transaction as the persisted ledger. The
// ticket must name the space, project and host the executor was built with,
// and the record must exist exactly as presented and name this very host; an
// old generation, an expired delegation, a stopped initiator or a stopped
// executor are each refused before anything is written.
func (l *Ledger) admit(x *Executor, st *State, now time.Time, ticket Frozen) (*Delegation, error) {
	if ticket.SpaceID != x.creds.SpaceID || ticket.ProjectID != x.creds.ProjectID || ticket.ExecutorHostID != x.creds.HostID {
		return nil, ErrUnauthorized
	}
	if err := l.ready(); err != nil {
		return nil, err
	}
	if err := st.ready(); err != nil {
		return nil, err
	}
	auth, h, err := x.current(st, now)
	if err != nil {
		return nil, err
	}
	d := l.get(ticket.SpaceID, ticket.ProjectID, ticket.DispatchID)
	switch {
	case d == nil:
		return nil, ErrDelegationNotFound
	case !d.Frozen.same(ticket):
		return nil, ErrDispatchConflict
	case d.ExecutorHostID != h.HostID:
		return nil, ErrUnauthorized
	case d.Generation != auth.Generation:
		return nil, ErrStaleGeneration
	case expired(now, d.ExpiresAt):
		return nil, ErrDispatchExpired
	}
	// The initiator is checked as well: a delegation whose source host was
	// stopped is stopped with it, and that refusal comes from T303 and is
	// not softened by this host being online.
	_, initiator, err := st.authenticateHost(Credentials{
		SpaceID: d.SpaceID, ProjectID: d.ProjectID, HostID: d.InitiatorHostID, Generation: auth.Generation,
	}, now)
	if err != nil {
		return nil, err
	}
	if !canExecute(initiator.Access) {
		return nil, ErrUnauthorized
	}
	return d, nil
}

// execute is the single real run. The handler is invoked once; its output is
// made the durable artifact and read back from disk to take its digest and
// size, and only then is the completion record written, atomically and last.
// Any failure from the handler on leaves the result unknown: the claim stays,
// so nothing runs again, and no failure is ever recorded.
func (x *Executor) execute(f Frozen, code CapabilityCode, input []byte, now time.Time) (Receipt, error) {
	out, err := code.Run(input)
	if err != nil {
		return Receipt{}, unknown(err)
	}
	if err := writeAtomic(x.path("artifacts", f), out); err != nil {
		return Receipt{}, unknown(err)
	}
	// The durable file is the artifact: its digest and size come from
	// reading it back, not from what the handler held in memory.
	b, err := os.ReadFile(x.path("artifacts", f))
	if err != nil {
		return Receipt{}, unknown(err)
	}
	a := Artifact{Digest: DigestOf(b), Size: int64(len(b))}
	if a.Digest != DigestOf(out) {
		return Receipt{}, unknown(ErrArtifactMismatch)
	}
	r := Receipt{DispatchID: f.DispatchID, ExecutorHostID: f.ExecutorHostID, Artifact: &a, ExecutionCount: 1, At: now}
	data, err := json.Marshal(Completion{Frozen: f, Receipt: r})
	if err != nil {
		return Receipt{}, unknown(err)
	}
	if err := writeAtomic(x.path("results", f), data); err != nil {
		return Receipt{}, unknown(err)
	}
	return r, nil
}

// Probe is the read-only query to the original host of a delegation. It
// never executes, never writes and never consults the current authorization:
// a result the host already made durable is reported even after the
// initiating host lost its right to issue new orders.
func (x *Executor) Probe(f Frozen) (Completion, error) {
	r, err := x.readBack(f)
	return Completion{Frozen: f, Receipt: r}, err
}

// ReadArtifact returns the artifact this host made durable for a delegation,
// as read-only as Probe: nothing is executed or written and the current
// authorization is not consulted. It goes through the same read-back, so the
// claim must be bound to exactly the delegation presented and a whole result
// must be on disk, and the bytes are returned only when their digest, taken
// from the file as it is now, is both the one the caller expects and the one
// the receipt recorded.
func (x *Executor) ReadArtifact(f Frozen, expected Digest) ([]byte, error) {
	r, err := x.readBack(f)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(x.path("artifacts", f))
	if err != nil {
		return nil, unknown(err)
	}
	if got := DigestOf(b); got != expected || got != r.Artifact.Digest {
		return nil, ErrArtifactMismatch
	}
	return b, nil
}

// readBack reports, without writing anything, what an earlier call of this
// host left for a delegation: no claim, a claim that made no whole result
// durable, or the result it stored. It answers only for a delegation that
// names this very space, project and host, and only when the claim on disk is
// bound to exactly the delegation presented; the artifact is read back and
// checked against the receipt.
func (x *Executor) readBack(f Frozen) (Receipt, error) {
	if f.SpaceID != x.creds.SpaceID || f.ProjectID != x.creds.ProjectID || f.ExecutorHostID != x.creds.HostID {
		return Receipt{}, ErrUnauthorized
	}
	claim, err := os.ReadFile(x.path("claims", f))
	if os.IsNotExist(err) {
		return Receipt{}, ErrDelegationNotFound
	}
	if err != nil {
		return Receipt{}, err
	}
	var claimed Frozen
	if err := json.Unmarshal(claim, &claimed); err != nil {
		return Receipt{}, unknown(err)
	}
	if !claimed.same(f) {
		return Receipt{}, ErrDispatchConflict
	}
	data, err := os.ReadFile(x.path("results", f))
	if os.IsNotExist(err) {
		return Receipt{}, ErrResultUnknown // claimed, but no whole result is durable
	}
	if err != nil {
		return Receipt{}, unknown(err)
	}
	var c Completion
	if err := json.Unmarshal(data, &c); err != nil {
		return Receipt{}, unknown(err)
	}
	if !c.Frozen.same(f) || c.Receipt.complete(f) != nil {
		return Receipt{}, unknown(ErrArtifactMismatch)
	}
	b, err := os.ReadFile(x.path("artifacts", f))
	if err != nil {
		return Receipt{}, unknown(err)
	}
	if DigestOf(b) != c.Receipt.Artifact.Digest || int64(len(b)) != c.Receipt.Artifact.Size {
		return Receipt{}, unknown(ErrArtifactMismatch)
	}
	return c.Receipt, nil
}

// claimed reports, without writing anything, whether a claim is on record
// for f. Only a missing file says no: when the answer cannot be read, a
// claim is assumed, so that nothing runs on a doubt.
func (x *Executor) claimed(f Frozen) bool {
	_, err := os.Stat(x.path("claims", f))
	return !errors.Is(err, os.ErrNotExist)
}

// claim files the durable evidence that this host took the delegation: the
// frozen delegation, once. It is written only after the transaction made the
// admission durable, and it fails with os.ErrExist when a claim is already
// there.
func (x *Executor) claim(f Frozen) error {
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return createExclusive(x.path("claims", f), append(data, '\n'))
}

// path is the only way to a file below dir. Every name is the digest of the
// bound space, project and host and the dispatch number; no input, artifact
// content or caller-supplied text ever takes part in it.
func (x *Executor) path(sub string, f Frozen) string {
	key := encodeKey("disp", string(f.SpaceID), string(f.ProjectID), string(f.ExecutorHostID), string(f.DispatchID))
	return filepath.Join(x.dir, sub, string(DigestOf([]byte(key))))
}

func unknown(err error) error {
	return fmt.Errorf("%w: %w", ErrResultUnknown, err)
}

// createExclusive durably creates path with data and fails with os.ErrExist
// when it is already there.
func createExclusive(path string, data []byte) error {
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := fh.Write(data); err == nil {
		err = fh.Sync()
	}
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// writeAtomic durably puts data at path as a whole: data goes to a temporary
// file beside it that is synced and then renamed over path, so a reader finds
// either nothing or the whole file, never a partial write.
func writeAtomic(path string, data []byte) error {
	fh, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := fh.Name()
	if _, err := fh.Write(data); err == nil {
		err = fh.Sync()
	}
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncDir makes a creation or rename in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
