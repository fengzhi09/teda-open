package pool

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// T304 is the delegation ledger used alongside State. State (T303) decides
// who is authorized and who is online; the ledger records which task run was
// delegated to whom and how it ended. It is serialized on its own and is read
// and changed only inside T309 transactions, which hand over the State they
// are computed with. The trusted T309 entry supplies credentials, the original
// task, the hosts that hold capability code and executor directories; a model
// only chooses the capability of a DispatchRequest.

type (
	// DispatchID is the dispatch number: the identity of one delegation.
	DispatchID string
	// RunID is the run that originated the delegated task.
	RunID string
	// GoalID is the goal the original task works towards.
	GoalID string
	// CapabilityID names a capability whose code a host pre-registered.
	CapabilityID string
	// Digest is the lowercase hex SHA-256 of a blob.
	Digest string
)

// Additional explicit error values of the delegation ledger.
var (
	ErrInvalidDigest        = errors.New("pool: invalid digest")
	ErrDelegationNotFound   = errors.New("pool: dispatch not found")
	ErrDispatchConflict     = errors.New("pool: dispatch number conflict")
	ErrTaskDispatched       = errors.New("pool: task already dispatched")
	ErrDispatchExpired      = errors.New("pool: dispatch expired")
	ErrNoExecutor           = errors.New("pool: no authorized online host offers the capability")
	ErrCapabilityNotGranted = errors.New("pool: capability not granted")
	ErrInputMismatch        = errors.New("pool: input digest mismatch")
	ErrArtifactMismatch     = errors.New("pool: artifact digest mismatch")
	ErrResultUnknown        = errors.New("pool: execution result unknown")
	ErrDispatchUnknown      = errors.New("pool: dispatch outcome unknown")
)

// DigestOf is the one digest used for inputs, artifacts and file names.
func DigestOf(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest(hex.EncodeToString(sum[:]))
}

func validDigest(d Digest) bool {
	b, err := hex.DecodeString(string(d))
	return err == nil && len(b) == sha256.Size
}

// Delegation statuses. A delegation is admitted once, by its executor inside
// the T309 transaction that makes the admission durable, and ends once, with
// its first whole receipt. The status is the one record of an admission: a
// delegation that was admitted, whatever became of it, is never run again.
const (
	StatusDispatched = "dispatched"
	StatusAdmitted   = "admitted"
	StatusDone       = "done"
)

// Frozen is what a dispatch pins for all time: the original task, its run and
// goal, the authorization generation it was made in, both hosts and the input.
// It is comparable, so a presented delegation can be checked against its
// record field by field.
type Frozen struct {
	DispatchID         DispatchID    `json:"dispatch_id"`
	SpaceID            SpaceID       `json:"space_id"`
	ProjectID          ProjectID     `json:"project_id"`
	Generation         uint64        `json:"generation"`
	InitiatorHostID    HostID        `json:"initiator_host_id"`
	ExecutorHostID     HostID        `json:"executor_host_id"`
	TaskID             TaskID        `json:"task_id"`
	RunID              RunID         `json:"run_id"`
	GoalID             GoalID        `json:"goal_id"`
	GoalRevision       uint64        `json:"goal_revision"`
	Capability         CapabilityID  `json:"capability"`
	CapabilityRevision uint64        `json:"capability_revision"`
	InputDigest        Digest        `json:"input_digest"`
	TTL                time.Duration `json:"ttl"`
	// ExpiresAt is the absolute end of validity, frozen at dispatch. Nothing
	// extends it.
	ExpiresAt time.Time `json:"expires_at"`
}

// same reports whether two frozen delegations are one and the same, field by
// field. The expiry counts as an instant, so a record that went through JSON
// is still the one that was frozen in memory.
func (f Frozen) same(o Frozen) bool {
	fe, oe := f.ExpiresAt, o.ExpiresAt
	f.ExpiresAt, o.ExpiresAt = time.Time{}, time.Time{}
	return f == o && fe.Equal(oe)
}

// Artifact identifies a stored work product by its content digest. The
// digest, never the dispatch number, is the identity of an artifact.
type Artifact struct {
	Digest Digest `json:"digest"`
	Size   int64  `json:"size"`
}

// Receipt is the real result of one delegation on its executor. It names its
// own dispatch number and the artifact by content digest, and counts the one
// verified run that made it.
type Receipt struct {
	DispatchID     DispatchID `json:"dispatch_id"`
	ExecutorHostID HostID     `json:"executor_host_id"`
	Artifact       *Artifact  `json:"artifact"`
	ExecutionCount int        `json:"execution_count"`
	At             time.Time  `json:"at"`
}

// same reports whether two receipts say the same thing; At counts as an
// instant.
func (r Receipt) same(o Receipt) bool {
	return r.DispatchID == o.DispatchID && r.ExecutorHostID == o.ExecutorHostID &&
		r.ExecutionCount == o.ExecutionCount && r.At.Equal(o.At) &&
		(r.Artifact == nil) == (o.Artifact == nil) && (r.Artifact == nil || *r.Artifact == *o.Artifact)
}

// complete reports whether r is a whole receipt of delegation f: made by its
// executor for its own dispatch number from exactly one run and naming an
// artifact. Anything less is not a result.
func (r Receipt) complete(f Frozen) error {
	if r.DispatchID != f.DispatchID || r.ExecutorHostID != f.ExecutorHostID ||
		r.ExecutionCount != 1 || r.Artifact == nil || !validDigest(r.Artifact.Digest) {
		return ErrDispatchUnknown
	}
	return nil
}

// Delegation is one dispatch record: the frozen delegation, its status and,
// once it ended, the whole receipt its executor made durable.
type Delegation struct {
	Frozen
	Status       string    `json:"status"`
	DispatchedAt time.Time `json:"dispatched_at"`
	Receipt      *Receipt  `json:"receipt,omitempty"`
}

// TaskOrigin is the original task a delegation is made for. The trusted T309
// entry builds it from the run it is executing and the input bytes it holds,
// and the authorization generation comes from its credentials; a model never
// reports any of these itself.
type TaskOrigin struct {
	DispatchID   DispatchID `json:"dispatch_id"`
	TaskID       TaskID     `json:"task_id"`
	RunID        RunID      `json:"run_id"`
	GoalID       GoalID     `json:"goal_id"`
	GoalRevision uint64     `json:"goal_revision"`
	InputDigest  Digest     `json:"input_digest"`
}

// DispatchRequest carries what a model may choose: the capability and the
// revision of its code, and how long the executor has to start.
type DispatchRequest struct {
	Capability         CapabilityID  `json:"capability"`
	CapabilityRevision uint64        `json:"capability_revision"`
	TTL                time.Duration `json:"ttl"`
}

// CapabilityCandidate is a host T309 trusts to hold the pre-registered code
// of one revision of one capability.
type CapabilityCandidate struct {
	HostID     HostID       `json:"host_id"`
	Capability CapabilityID `json:"capability"`
	Revision   uint64       `json:"revision"`
}

// Tx is the T309 transaction boundary around one read or change of the
// ledger. Commit hands fn the State and the Ledger of the same durable
// snapshot and makes whatever fn returned durable before it reports success;
// when it fails, neither reflects fn. There is no State from outside a
// transaction: one that outlived its snapshot could admit what is no longer
// authorized.
type Tx interface {
	Commit(fn func(*State, *Ledger) error) error
}

const ledgerVersion = 1

// Ledger is the complete JSON-encodable delegation ledger, kept and
// serialized independently of State.
type Ledger struct {
	Version     int                    `json:"version"`
	Delegations map[string]*Delegation `json:"delegations"`
}

func NewLedger() *Ledger {
	return &Ledger{Version: ledgerVersion, Delegations: make(map[string]*Delegation)}
}

// RestoreLedger decodes a ledger produced by json.Marshal. Empty data is the
// ledger T309 starts from.
func RestoreLedger(data []byte) (*Ledger, error) {
	if len(data) == 0 {
		return NewLedger(), nil
	}
	var l Ledger
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if l.Version != ledgerVersion {
		return nil, fmt.Errorf("%w: unsupported ledger version %d", ErrInvalidConfig, l.Version)
	}
	if l.Delegations == nil {
		l.Delegations = make(map[string]*Delegation)
	}
	return &l, nil
}

func (l *Ledger) ready() error {
	if l == nil || l.Version != ledgerVersion || l.Delegations == nil {
		return ErrInvalidConfig
	}
	return nil
}

func delegationKey(space SpaceID, project ProjectID, id DispatchID) string {
	return encodeKey("disp", string(space), string(project), string(id))
}

func (l *Ledger) get(space SpaceID, project ProjectID, id DispatchID) *Delegation {
	return l.Delegations[delegationKey(space, project, id)]
}

// forTask lists every delegation a task was given in one space and project,
// whatever became of them, in dispatch-number order. A task of another space
// or project is another task, however its ids are spelled.
func (l *Ledger) forTask(space SpaceID, project ProjectID, task TaskID) []*Delegation {
	var out []*Delegation
	for _, d := range l.Delegations {
		if d.SpaceID == space && d.ProjectID == project && d.TaskID == task {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DispatchID < out[j].DispatchID })
	return out
}

// Dispatch freezes and persists a new delegation. The initiator is checked
// with its project credentials and the original task is the one the trusted
// entry supplies; the executor is chosen, by HostID, among the candidates
// that offer the requested capability and revision and are authorized and
// online, tools-only hosts included. The record exists only once the T309
// transaction has committed it, and the returned frozen delegation is the
// ticket an executor presents. An existing number is never dispatched again;
// a task gets a new number only once every record it has ended with a
// receipt, and only for a run that issued none of them.
func Dispatch(tx Tx, c Credentials, now time.Time, origin TaskOrigin, candidates []CapabilityCandidate, req DispatchRequest) (Delegation, error) {
	var out Delegation
	if err := tx.Commit(func(st *State, l *Ledger) error {
		d, err := l.dispatch(st, c, now, origin, candidates, req)
		if err != nil {
			return err
		}
		out = *d
		return nil
	}); err != nil {
		return Delegation{}, err
	}
	return out, nil
}

func (l *Ledger) dispatch(st *State, c Credentials, now time.Time, origin TaskOrigin, candidates []CapabilityCandidate, req DispatchRequest) (*Delegation, error) {
	if err := l.ready(); err != nil {
		return nil, err
	}
	if err := st.ready(); err != nil {
		return nil, err
	}
	auth, caller, err := st.authenticateHost(c, now)
	if err != nil {
		return nil, err
	}
	if !canExecute(caller.Access) {
		return nil, ErrUnauthorized
	}
	if !validText(string(origin.DispatchID)) || !validText(string(origin.TaskID)) || !validText(string(origin.RunID)) ||
		!validText(string(origin.GoalID)) || origin.GoalRevision == 0 || !validText(string(req.Capability)) ||
		req.CapabilityRevision == 0 || req.TTL <= 0 {
		return nil, ErrInvalidRequest
	}
	if !validDigest(origin.InputDigest) {
		return nil, ErrInvalidDigest
	}
	// An existing number is never dispatched again: the same parameters
	// replay the frozen record, any other conflicts with it.
	if prev := l.get(c.SpaceID, c.ProjectID, origin.DispatchID); prev != nil {
		if prev.InitiatorHostID != c.HostID {
			return nil, ErrUnauthorized
		}
		// A record frozen in another generation is not replayed as this
		// caller's ticket, whatever is asked under the number.
		if prev.Generation != auth.Generation {
			return nil, ErrStaleGeneration
		}
		if !prev.sameRequest(origin, req) {
			return nil, ErrDispatchConflict
		}
		return prev, nil
	}
	// Every number the task already has is examined. A record that is not
	// settled yet keeps the task from a new number, and so does a record that
	// came from the same run: a run never gets a second number for a task,
	// whatever became of the first. A caller that does not know those records
	// gets the first of them back as an error, never a second dispatch. Only
	// a task whose records all ended with a receipt is delegated again, and
	// only for a run that issued none of them, to whatever capability is
	// approved then.
	for _, prev := range l.forTask(c.SpaceID, c.ProjectID, origin.TaskID) {
		if prev.Receipt == nil || prev.RunID == origin.RunID {
			return nil, fmt.Errorf("%w: %s", ErrTaskDispatched, prev.DispatchID)
		}
	}
	executor, err := st.selectExecutor(c, now, CapabilityRef{Capability: req.Capability, Revision: req.CapabilityRevision}, candidates)
	if err != nil {
		return nil, err
	}
	d := &Delegation{Frozen: Frozen{
		DispatchID: origin.DispatchID, SpaceID: c.SpaceID, ProjectID: c.ProjectID,
		Generation: auth.Generation, InitiatorHostID: c.HostID, ExecutorHostID: executor.HostID,
		TaskID: origin.TaskID, RunID: origin.RunID, GoalID: origin.GoalID, GoalRevision: origin.GoalRevision,
		Capability: req.Capability, CapabilityRevision: req.CapabilityRevision,
		InputDigest: origin.InputDigest, TTL: req.TTL, ExpiresAt: now.Add(req.TTL),
	}, Status: StatusDispatched, DispatchedAt: now}
	l.Delegations[delegationKey(c.SpaceID, c.ProjectID, origin.DispatchID)] = d
	return d, nil
}

// selectExecutor picks the executor of a capability among the hosts T309
// trusts to hold its code. Only candidates for exactly the requested name and
// revision count, and among them only hosts that authenticate in this space
// and project under the current generation, may execute and are online; a
// stopped host never counts, whatever its heartbeat says. The choice is
// stable: the lowest HostID wins, whatever order the candidates came in.
func (st *State) selectExecutor(c Credentials, now time.Time, want CapabilityRef, candidates []CapabilityCandidate) (*HostState, error) {
	seen := make(map[HostID]bool, len(candidates))
	hosts := make([]HostID, 0, len(candidates))
	for _, cand := range candidates {
		if cand.Capability != want.Capability || cand.Revision != want.Revision ||
			!validText(string(cand.HostID)) || seen[cand.HostID] {
			continue
		}
		seen[cand.HostID] = true
		hosts = append(hosts, cand.HostID)
	}
	sort.Slice(hosts, func(i, j int) bool { return hosts[i] < hosts[j] })
	for _, id := range hosts {
		auth, h, err := st.authenticateHost(Credentials{
			SpaceID: c.SpaceID, ProjectID: c.ProjectID, HostID: id, Generation: c.Generation,
		}, now)
		if err != nil || !canExecute(h.Access) || !st.hostOnline(h, auth, now) {
			continue
		}
		return h, nil
	}
	return nil, ErrNoExecutor
}

func (d *Delegation) sameRequest(origin TaskOrigin, req DispatchRequest) bool {
	return d.TaskID == origin.TaskID && d.RunID == origin.RunID && d.GoalID == origin.GoalID &&
		d.GoalRevision == origin.GoalRevision && d.InputDigest == origin.InputDigest &&
		d.Capability == req.Capability && d.CapabilityRevision == req.CapabilityRevision && d.TTL == req.TTL
}

// finish records the first whole receipt of a delegation, whichever trusted
// path brings it: the executor that made it or the initiator that recovered
// it from the original host. A record that already has a receipt keeps it; a
// different one is never a second result. It is the only way a delegation
// ends.
func (l *Ledger) finish(f Frozen, r Receipt) (Receipt, error) {
	if err := l.ready(); err != nil {
		return Receipt{}, err
	}
	d := l.get(f.SpaceID, f.ProjectID, f.DispatchID)
	if d == nil || !d.Frozen.same(f) {
		return Receipt{}, ErrDelegationNotFound
	}
	if d.Receipt != nil {
		if !d.Receipt.same(r) {
			return Receipt{}, ErrDispatchConflict
		}
		return *d.Receipt, nil
	}
	if err := r.complete(f); err != nil {
		return Receipt{}, err
	}
	d.Status = StatusDone
	d.Receipt = &r
	return r, nil
}
