package pool_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"teda/internal/collab/pool"
)

// t309 stands in for the T309 trusted entry: the ledger only changes through
// a transaction that hands over the State it is computed with and keeps its
// bytes, so a new handle over the same bytes is a restart. failAt makes the
// n-th commit fail like a loss of durability.
type t309 struct {
	mu     sync.Mutex
	st     *pool.State
	data   []byte
	failAt int
}

func (t *t309) Commit(fn func(*pool.State, *pool.Ledger) error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failAt > 0 {
		if t.failAt--; t.failAt == 0 {
			return errors.New("t309: not durable")
		}
	}
	l, err := pool.RestoreLedger(t.data)
	if err != nil {
		return err
	}
	if err := fn(t.st, l); err != nil {
		return err
	}
	t.data, err = json.Marshal(l)
	return err
}

// delegation is a space where host-src, a tools-only machine, delegates.
// host-off is authorized but never heartbeats, host-tool a tools-only
// executor, host-zzz a role-capable one and host-view may only look. The
// candidates come in no particular order; host-tool is the first authorized
// and online host by HostID.
type delegation struct {
	*fixture
	tx      *t309
	init    pool.Credentials
	input   []byte
	origin  pool.TaskOrigin
	request pool.DispatchRequest
	cands   []pool.CapabilityCandidate
}

func newDelegation(t *testing.T) *delegation {
	t.Helper()
	f := newFixture(t, pool.Config{Mode: pool.ModeV15, CrossMachineEnabled: true},
		"space", "project", "host-zzz", "inst-host-zzz", pool.AccessExecute)
	d := &delegation{fixture: f, input: []byte("synthetic input")}
	d.tx = &t309{st: f.s}
	for _, h := range []struct {
		host   pool.HostID
		kind   pool.HostKind
		access pool.AccessLevel
		online bool
	}{
		{"host-src", pool.HostKindToolsOnly, pool.AccessExecute, true},
		{"host-off", pool.HostKindRoleCapable, pool.AccessExecute, false},
		{"host-tool", pool.HostKindToolsOnly, pool.AccessExecute, true},
		{"host-view", pool.HostKindRoleCapable, pool.AccessView, true},
	} {
		f.must(f.s.RegisterTrustedBinding(f.now, pool.TrustedBinding{
			SpaceID: f.space, ProjectID: f.proj, HostID: h.host, Kind: h.kind, CrossMachine: true, Access: h.access,
		}))
		if h.online {
			f.hostHB(h.host, 1, time.Minute)
		}
	}
	d.init = d.asHost("host-src")
	d.origin = pool.TaskOrigin{
		DispatchID: "d-1", TaskID: "task-1", RunID: "run-1", GoalID: "goal-1", GoalRevision: 1,
		InputDigest: pool.DigestOf(d.input),
	}
	d.request = pool.DispatchRequest{Capability: "build", CapabilityRevision: 1, TTL: 10 * time.Second}
	d.cands = []pool.CapabilityCandidate{
		{HostID: "host-zzz", Capability: "build", Revision: 1},
		{HostID: "host-off", Capability: "build", Revision: 1},
		{HostID: "host-tool", Capability: "build", Revision: 1},
	}
	return d
}

func (d *delegation) asHost(host pool.HostID) pool.Credentials {
	return pool.Credentials{SpaceID: d.space, ProjectID: d.proj, HostID: host, Generation: d.gen}
}

// otherSpace pairs host-src and host-zzz in a second space of their own, with
// its own authorization, and returns the credentials of host-src there.
func (d *delegation) otherSpace(t *testing.T) pool.Credentials {
	t.Helper()
	other := pool.Credentials{SpaceID: "other-space", ProjectID: d.proj, HostID: "host-src", Generation: 1}
	for _, h := range []struct {
		host pool.HostID
		kind pool.HostKind
	}{{"host-src", pool.HostKindToolsOnly}, {"host-zzz", pool.HostKindRoleCapable}} {
		d.must(d.s.RegisterTrustedBinding(d.now, pool.TrustedBinding{
			SpaceID: other.SpaceID, ProjectID: other.ProjectID, HostID: h.host, Kind: h.kind, CrossMachine: true, Access: pool.AccessExecute,
		}))
	}
	d.must(d.s.GrantAuthorization(d.now, pool.Grant{
		SpaceID: other.SpaceID, ProjectID: other.ProjectID, Generation: other.Generation, ExpiresAt: d.now.Add(time.Hour),
	}))
	for _, host := range []pool.HostID{"host-src", "host-zzz"} {
		c := other
		c.HostID = host
		d.must(d.s.HeartbeatHost(c, d.now, pool.Heartbeat{Seq: 1, TTL: time.Minute}))
	}
	return other
}

// try dispatches origin as host and returns what Dispatch said.
func (d *delegation) try(host pool.HostID, cands []pool.CapabilityCandidate, origin pool.TaskOrigin, req pool.DispatchRequest) (pool.Delegation, error) {
	return pool.Dispatch(d.tx, d.asHost(host), d.now, origin, cands, req)
}

// dispatch delegates origin as host with the request of this delegation and
// fails unless it goes through.
func (d *delegation) dispatch(t *testing.T, host pool.HostID, cands []pool.CapabilityCandidate, origin pool.TaskOrigin) pool.Delegation {
	t.Helper()
	got, err := d.try(host, cands, origin, d.request)
	if err != nil {
		t.Fatalf("Dispatch(%s): %v", origin.DispatchID, err)
	}
	return got
}

// task is the trusted origin of a delegation under number for task in run;
// the goal and the input come from d.origin.
func (d *delegation) task(number pool.DispatchID, task pool.TaskID, run pool.RunID) pool.TaskOrigin {
	origin := d.origin
	origin.DispatchID, origin.TaskID, origin.RunID = number, task, run
	return origin
}

// executorAt builds the trusted executor of host in dir under generation gen.
func (d *delegation) executorAt(t *testing.T, dir string, host pool.HostID, gen uint64, code []pool.CapabilityCode) *pool.Executor {
	t.Helper()
	c := d.asHost(host)
	c.Generation = gen
	x, err := pool.NewExecutor(dir, c, code)
	if err != nil {
		t.Fatalf("NewExecutor(%s): %v", host, err)
	}
	return x
}

// ledger returns the persisted ledger.
func (d *delegation) ledger(t *testing.T) *pool.Ledger {
	t.Helper()
	d.tx.mu.Lock()
	defer d.tx.mu.Unlock()
	l, err := pool.RestoreLedger(d.tx.data)
	if err != nil {
		t.Fatalf("RestoreLedger: %v", err)
	}
	return l
}

// record returns the persisted record of a delegation in this space, or nil.
func (d *delegation) record(t *testing.T, number pool.DispatchID) *pool.Delegation {
	t.Helper()
	for _, rec := range d.ledger(t).Delegations {
		if rec.SpaceID == d.space && rec.DispatchID == number {
			return rec
		}
	}
	return nil
}

// restart brings the State back from its bytes, as a restart of the trusted
// entry would, and keeps the ledger bytes.
func (d *delegation) restart(t *testing.T) {
	t.Helper()
	data, err := json.Marshal(d.s)
	if err != nil {
		t.Fatal(err)
	}
	if d.s, err = pool.RestoreState(data); err != nil {
		t.Fatal(err)
	}
	d.tx = &t309{st: d.s, data: d.tx.data}
}

// liveHeartbeat puts a heartbeat of the current generation on record for
// host, as one recorded before a stop would be.
func (d *delegation) liveHeartbeat(host pool.HostID) {
	for _, h := range d.s.Hosts {
		if h.SpaceID == d.space && h.ProjectID == d.proj && h.HostID == host {
			h.LastHeartbeatGen = d.gen
			h.HeartbeatExpiresAt = d.now.Add(time.Minute)
		}
	}
}

// wantErr fails unless err is want.
func wantErr(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s = %v, want %v", what, err, want)
	}
}

// onlyFile returns the single file in a private subdirectory of dir; every
// name there is a digest, never a dispatch number or caller text.
func onlyFile(t *testing.T, dir, sub string) string {
	t.Helper()
	names, err := fileNames(filepath.Join(dir, sub))
	if err != nil || len(names) != 1 {
		t.Fatalf("%s holds %v (%v); want exactly one file", sub, names, err)
	}
	if raw, err := hex.DecodeString(names[0]); err != nil || len(raw) != 32 {
		t.Fatalf("%s file is named %q; want a SHA-256 digest", sub, names[0])
	}
	return names[0]
}

func fileNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

// buildCode is synthetic capability code: build counts its runs and returns
// an artifact of the input; fail and cancel count theirs and return an error.
func buildCode(runs *int) []pool.CapabilityCode {
	count := func() { *runs++ }
	return []pool.CapabilityCode{
		{Capability: "build", Revision: 1, Run: func(input []byte) ([]byte, error) {
			count()
			return append([]byte("artifact of "), input...), nil
		}},
		{Capability: "fail", Revision: 1, Run: func([]byte) ([]byte, error) {
			count()
			return nil, errors.New("synthetic failure")
		}},
		{Capability: "cancel", Revision: 1, Run: func([]byte) ([]byte, error) {
			count()
			return nil, context.Canceled
		}},
	}
}

// wantArtifact is what build makes of the delegation input.
func (d *delegation) wantArtifact() pool.Artifact {
	out := append([]byte("artifact of "), d.input...)
	return pool.Artifact{Digest: pool.DigestOf(out), Size: int64(len(out))}
}

// sameFrozen reports whether two frozen delegations are one and the same,
// field by field, with the expiry as an instant; it is how the ledger
// compares a record that went through JSON with the ticket frozen in memory.
func sameFrozen(f, o pool.Frozen) bool {
	fe, oe := f.ExpiresAt, o.ExpiresAt
	f.ExpiresAt, o.ExpiresAt = time.Time{}, time.Time{}
	return f == o && fe.Equal(oe)
}

// sameReceipt reports whether two receipts say the same thing, with At as an
// instant.
func sameReceipt(r, o pool.Receipt) bool {
	return r.DispatchID == o.DispatchID && r.ExecutorHostID == o.ExecutorHostID &&
		r.ExecutionCount == o.ExecutionCount && r.At.Equal(o.At) &&
		(r.Artifact == nil) == (o.Artifact == nil) && (r.Artifact == nil || *r.Artifact == *o.Artifact)
}

func TestDispatchGivesATaskANewNumberOnlyOnceItsRecordsEnded(t *testing.T) {
	d := newDelegation(t)
	got := d.dispatch(t, "host-src", d.cands, d.origin)
	ticket := got.Frozen
	want := pool.Frozen{
		DispatchID: "d-1", SpaceID: "space", ProjectID: "project", Generation: 1,
		InitiatorHostID: "host-src",
		// host-off sorts first but is offline; host-tool, tools-only, is the
		// first authorized and online host.
		ExecutorHostID: "host-tool", TaskID: "task-1", RunID: "run-1", GoalID: "goal-1", GoalRevision: 1,
		Capability: "build", CapabilityRevision: 1, InputDigest: pool.DigestOf(d.input),
		TTL: 10 * time.Second, ExpiresAt: d.now.Add(10 * time.Second),
	}
	if !sameFrozen(ticket, want) || got.Status != pool.StatusDispatched || got.Receipt != nil {
		t.Fatalf("Dispatch = %+v", got)
	}
	if rec := d.record(t, "d-1"); rec == nil || !sameFrozen(rec.Frozen, want) {
		t.Fatalf("persisted record = %+v, want the frozen ticket", rec)
	}

	// The same number replays the record; other conditions under it conflict.
	again, err := d.try("host-src", d.cands, d.origin, d.request)
	if err != nil || !sameFrozen(again.Frozen, ticket) {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	otherRequest, otherInput := d.request, d.origin
	otherRequest.CapabilityRevision = 2
	otherInput.InputDigest = pool.DigestOf([]byte("other input"))
	if _, err := d.try("host-src", d.cands, d.origin, otherRequest); !errors.Is(err, pool.ErrDispatchConflict) {
		t.Fatalf("same number with another revision = %v, want conflict", err)
	}
	if _, err := d.try("host-src", d.cands, otherInput, d.request); !errors.Is(err, pool.ErrDispatchConflict) {
		t.Fatalf("same number with another input = %v, want conflict", err)
	}

	// A record without its receipt keeps the task from a new number, for the
	// run that made it and for any other run. A restart changes nothing, and
	// the old record itself is only returned, expired or not.
	d.now = d.now.Add(time.Second)
	blocked := []pool.TaskOrigin{d.task("d-2", "task-1", "run-1"), d.task("d-2", "task-1", "run-2")}
	for _, origin := range blocked {
		if _, err := d.try("host-src", d.cands, origin, d.request); !errors.Is(err, pool.ErrTaskDispatched) {
			t.Fatalf("second number for %s while unsettled = %v, want already dispatched", origin.RunID, err)
		}
	}
	d.restart(t)
	for _, origin := range blocked {
		if _, err := d.try("host-src", d.cands, origin, d.request); !errors.Is(err, pool.ErrTaskDispatched) {
			t.Fatalf("second number for %s after restart = %v, want already dispatched", origin.RunID, err)
		}
	}
	if old, err := d.try("host-src", d.cands, d.origin, d.request); err != nil || !sameFrozen(old.Frozen, ticket) {
		t.Fatalf("old record after restart = %+v, %v", old, err)
	}

	// None of this crosses spaces: the very same number, task and run are
	// free in another space, which holds no record of them.
	other := d.otherSpace(t)
	buildZZZ := []pool.CapabilityCandidate{{HostID: "host-zzz", Capability: "build", Revision: 1}}
	there, err := pool.Dispatch(d.tx, other, d.now, d.origin, buildZZZ, d.request)
	if err != nil || there.SpaceID != "other-space" || there.InitiatorHostID != "host-src" || there.ExecutorHostID != "host-zzz" {
		t.Fatalf("the same task in another space = %+v, %v", there, err)
	}
	if rec := d.record(t, "d-1"); !sameFrozen(rec.Frozen, ticket) || rec.Receipt != nil {
		t.Fatalf("the record of this space after a dispatch in another = %+v", rec)
	}
	if n := len(d.ledger(t).Delegations); n != 2 {
		t.Fatalf("ledger holds %d delegations, want one per space", n)
	}

	// The original host ends d-1 with its receipt. Only then does the task
	// take a new number: for another run and for another approved capability,
	// never for the run that already has one.
	var runs int
	exec := d.executorAt(t, t.TempDir(), "host-tool", d.gen, buildCode(&runs))
	if _, err := exec.Run(d.tx, d.now, ticket, d.input); err != nil || runs != 1 {
		t.Fatalf("Run = %v (runs %d)", err, runs)
	}
	if rec := d.record(t, "d-1"); rec.Status != pool.StatusDone || rec.Receipt == nil {
		t.Fatalf("settled record = %+v", rec)
	}
	if _, err := d.try("host-src", d.cands, d.task("d-2", "task-1", "run-1"), d.request); !errors.Is(err, pool.ErrTaskDispatched) {
		t.Fatalf("second number for the same run after the receipt = %v, want already dispatched", err)
	}
	paint := d.request
	paint.Capability = "paint"
	next, err := d.try("host-src", []pool.CapabilityCandidate{{HostID: "host-zzz", Capability: "paint", Revision: 1}}, d.task("d-2", "task-1", "run-2"), paint)
	if err != nil || next.InitiatorHostID != "host-src" || next.ExecutorHostID != "host-zzz" ||
		next.Capability != "paint" || next.RunID != "run-2" || next.Status != pool.StatusDispatched {
		t.Fatalf("a new run after the receipt = %+v, %v", next, err)
	}

	// The origin machine is stopped. It issues nothing, and a heartbeat still
	// on record does not get around that; the records stay as they are, and
	// no other host issues under its number.
	d.must(d.s.RevokeHost(d.now, d.space, "host-src"))
	d.liveHeartbeat("host-src")
	n := len(d.ledger(t).Delegations)
	for _, origin := range []pool.TaskOrigin{d.task("d-3", "task-3", "run-3"), d.origin} {
		if _, err := d.try("host-src", d.cands, origin, d.request); !errors.Is(err, pool.ErrHostRevoked) {
			t.Fatalf("stopped origin Dispatch(%s) = %v, want revoked", origin.DispatchID, err)
		}
	}
	if _, err := d.try("host-zzz", d.cands, d.origin, d.request); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("other host under the old number = %v, want unauthorized", err)
	}
	if rec := d.record(t, "d-1"); len(d.ledger(t).Delegations) != n || rec.Status != pool.StatusDone ||
		rec.Receipt == nil || !sameFrozen(rec.Frozen, ticket) {
		t.Fatalf("old record after the stop = %+v", rec)
	}

	// A second, still authorized machine takes work of its own, and the work
	// goes on to another machine.
	third := d.dispatch(t, "host-tool", buildZZZ, d.task("d-3", "task-3", "run-3"))
	if third.InitiatorHostID != "host-tool" || third.ExecutorHostID != "host-zzz" || third.TaskID != "task-3" {
		t.Fatalf("dispatch by the second machine = %+v", third.Frozen)
	}

	// The original executor is stopped as well. It takes nothing new,
	// whatever heartbeat is on record: another machine is chosen over it, and
	// it refuses the delegation it already ended.
	d.must(d.s.RevokeHost(d.now, d.space, "host-tool"))
	d.liveHeartbeat("host-tool")
	if next := d.dispatch(t, "host-zzz", d.cands, d.task("d-4", "task-4", "run-4")); next.ExecutorHostID != "host-zzz" {
		t.Fatalf("dispatch with a stopped candidate went to %s", next.ExecutorHostID)
	}
	if _, err := exec.Run(d.tx, d.now, ticket, d.input); !errors.Is(err, pool.ErrHostRevoked) {
		t.Fatalf("stopped executor Run = %v, want revoked", err)
	}
	if runs != 1 {
		t.Fatalf("capability ran %d times, want once", runs)
	}

	// A view-only host dispatches nothing, and without an authorized and
	// online candidate offering exactly the capability and revision nothing
	// is dispatched.
	if _, err := d.try("host-view", d.cands, d.task("d-5", "task-5", "run-5"), d.request); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("viewer Dispatch = %v, want unauthorized", err)
	}
	for _, cands := range [][]pool.CapabilityCandidate{
		{{HostID: "host-view", Capability: "build", Revision: 1}, {HostID: "host-off", Capability: "build", Revision: 1}},
		{{HostID: "host-tool", Capability: "build", Revision: 1}},
		{{HostID: "nobody", Capability: "build", Revision: 1}},
		{{HostID: "host-zzz", Capability: "build", Revision: 2}, {HostID: "host-zzz", Capability: "paint", Revision: 1}},
		nil,
	} {
		if _, err := d.try("host-zzz", cands, d.task("d-5", "task-5", "run-5"), d.request); !errors.Is(err, pool.ErrNoExecutor) {
			t.Fatalf("Dispatch with candidates %v = %v, want no executor", cands, err)
		}
	}

	// A transaction that does not commit dispatches nothing.
	d.tx.failAt = 1
	if got, err := d.try("host-zzz", d.cands, d.task("d-6", "task-6", "run-6"), d.request); err == nil || got.DispatchID != "" {
		t.Fatalf("Dispatch without a durable commit = %+v, %v", got, err)
	}
	if n := len(d.ledger(t).Delegations); n != 5 {
		t.Fatalf("ledger after a failed commit has %d delegations, want 5", n)
	}
}
