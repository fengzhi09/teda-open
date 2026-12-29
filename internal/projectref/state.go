// Package projectref 维护宿主独立核验过的资料授权元数据与状态机；不读用户原件、不存正文、不调用来宾。
package projectref

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// Scope 是授权隔离的真实范围；Workspace 是宿主稳定的工程标识，不同工程必须不同。
type Scope struct{ Subject, Workspace string }

// Target 是宿主选定的当前目标及其规格修订。
type Target struct{ GoalID, SpecRevision string }

// FileFact 是宿主提供的规范相对路径、精确摘要和稳定文件身份。
type FileFact struct{ Path, Digest, Identity string }

// Observation 是宿主当前事实；Valid=false 表示目标或文件缺失、失效或不可核验。
type Observation struct {
	Valid  bool
	Target Target
	File   FileFact
}

// Status 是授权记录状态；Revoked、Superseded、Invalidated 为不可复活的终止态。
type Status string

const (
	StatusPending     Status = "pending"
	StatusActive      Status = "active"
	StatusRevoked     Status = "revoked"
	StatusSuperseded  Status = "superseded"
	StatusInvalidated Status = "invalidated"
)

// Terminal 报告状态是否为终止态。
func (s Status) Terminal() bool {
	return s == StatusRevoked || s == StatusSuperseded || s == StatusInvalidated
}
func (s Status) valid() bool { return s == StatusPending || s == StatusActive || s.Terminal() }

// Record 是一次选件与授权记录；File.Path 从 pending 起受保护并在终止后保留。
type Record struct {
	ID, Ref             string
	Generation, Version uint64
	Status              Status
	Target              Target
	File                FileFact
}

// Outcome 是操作结果；Changed=false 表示幂等重放或无变化。
type Outcome struct {
	Record  Record
	Changed bool
}

// ProposeCmd 创建 pending 记录；新记录须使用新 ID，且 Generation 在作用域内严格递增。
type ProposeCmd struct {
	Scope      Scope
	ID         string
	Generation uint64
	Target     Target
	File       FileFact
}

// ApproveCmd 用显示中的引用和当前事实批准 pending 记录。
type ApproveCmd struct {
	Scope           Scope
	ID, Ref         string
	ExpectedVersion uint64
	Observed        Observation
}

// RevokeCmd 撤回未终止记录并保留受保护路径。
type RevokeCmd struct {
	Scope           Scope
	ID              string
	ExpectedVersion uint64
}

// RefreshCmd 记录宿主观察；换版或失效会持久化为终止态。
type RefreshCmd struct {
	Scope           Scope
	ID              string
	ExpectedVersion uint64
	Observed        Observation
}

var (
	ErrInvalid     = errors.New("projectref: invalid input")
	ErrCorrupt     = errors.New("projectref: corrupt state")
	ErrNotFound    = errors.New("projectref: record not found")
	ErrConflict    = errors.New("projectref: record conflict")
	ErrRefMismatch = errors.New("projectref: pending reference mismatch")
	ErrTerminal    = errors.New("projectref: record is terminal")
	ErrSuperseded  = errors.New("projectref: observed target or file version changed")
	ErrInvalidated = errors.New("projectref: observed target or file invalid")
	ErrGeneration  = errors.New("projectref: new record requires a higher generation")
)

const stateSchema = 1

type state struct {
	Schema        int
	Scope         Scope
	MaxGeneration uint64
	Records       map[string]*Record
}

func newState(scope Scope) state {
	return state{Schema: stateSchema, Scope: scope, Records: map[string]*Record{}}
}
func pendingRef(id string, generation uint64) string { return fmt.Sprintf("%s@%d", id, generation) }
func text(s string) bool                             { return strings.TrimSpace(s) != "" }
func (s Scope) valid() bool                          { return text(s.Subject) && text(s.Workspace) }
func (t Target) valid() bool                         { return text(t.GoalID) && text(t.SpecRevision) }
func (f FileFact) valid() bool {
	return f.Path != "" && !strings.HasPrefix(f.Path, "/") && path.Clean(f.Path) == f.Path && f.Path != "." && f.Path != ".." && !strings.HasPrefix(f.Path, "../") && !strings.ContainsAny(f.Path, "\\\x00") && text(f.Digest) && text(f.Identity)
}
func (o Observation) valid() bool { return !o.Valid || (o.Target.valid() && o.File.valid()) }
func (o Observation) matches(r *Record) bool {
	return o.Valid && o.Target == r.Target && o.File == r.File
}
func (c ProposeCmd) valid() bool {
	return c.Scope.valid() && text(c.ID) && c.Generation > 0 && c.Target.valid() && c.File.valid()
}
func (c ApproveCmd) valid() bool {
	return c.Scope.valid() && text(c.ID) && text(c.Ref) && c.Observed.valid()
}
func (c RevokeCmd) valid() bool  { return c.Scope.valid() && text(c.ID) }
func (c RefreshCmd) valid() bool { return c.Scope.valid() && text(c.ID) && c.Observed.valid() }

func observe(rec *Record, obs Observation) bool {
	if obs.matches(rec) {
		return false
	}
	if obs.Valid && obs.Target.GoalID == rec.Target.GoalID && obs.File.Path == rec.File.Path {
		rec.Status = StatusSuperseded
	} else {
		rec.Status = StatusInvalidated
	}
	rec.Version++
	return true
}

func (st *state) propose(cmd ProposeCmd) (Outcome, bool, error) {
	if !cmd.valid() {
		return Outcome{}, false, ErrInvalid
	}
	if rec, ok := st.Records[cmd.ID]; ok {
		if rec.Generation == cmd.Generation && rec.Target == cmd.Target && rec.File == cmd.File {
			return Outcome{Record: *rec}, false, nil
		}
		return Outcome{}, false, fmt.Errorf("%w: id %s", ErrConflict, cmd.ID)
	}
	if cmd.Generation <= st.MaxGeneration {
		return Outcome{}, false, fmt.Errorf("%w: got %d, max %d", ErrGeneration, cmd.Generation, st.MaxGeneration)
	}
	st.MaxGeneration = cmd.Generation
	rec := &Record{ID: cmd.ID, Ref: pendingRef(cmd.ID, cmd.Generation), Generation: cmd.Generation, Version: 1, Status: StatusPending, Target: cmd.Target, File: cmd.File}
	st.Records[cmd.ID] = rec
	return Outcome{Record: *rec, Changed: true}, true, nil
}

func (st *state) approve(cmd ApproveCmd) (Outcome, bool, error) {
	if !cmd.valid() {
		return Outcome{}, false, ErrInvalid
	}
	rec, ok := st.Records[cmd.ID]
	if !ok {
		return Outcome{}, false, fmt.Errorf("%w: %s", ErrNotFound, cmd.ID)
	}
	if rec.Status.Terminal() {
		return Outcome{Record: *rec}, false, fmt.Errorf("%w: %s is %s", ErrTerminal, rec.ID, rec.Status)
	}
	if rec.Ref != cmd.Ref {
		return Outcome{}, false, fmt.Errorf("%w: %s", ErrRefMismatch, rec.ID)
	}
	if rec.Status == StatusActive && cmd.Observed.matches(rec) {
		return Outcome{Record: *rec}, false, nil
	}
	if rec.Version != cmd.ExpectedVersion {
		return Outcome{}, false, fmt.Errorf("%w: have %d, expected %d", ErrConflict, rec.Version, cmd.ExpectedVersion)
	}
	if observe(rec, cmd.Observed) {
		err := ErrInvalidated
		if rec.Status == StatusSuperseded {
			err = ErrSuperseded
		}
		return Outcome{Record: *rec, Changed: true}, true, fmt.Errorf("%w: %s", err, rec.ID)
	}
	rec.Status, rec.Version = StatusActive, rec.Version+1
	return Outcome{Record: *rec, Changed: true}, true, nil
}

func (st *state) revoke(cmd RevokeCmd) (Outcome, bool, error) {
	if !cmd.valid() {
		return Outcome{}, false, ErrInvalid
	}
	rec, ok := st.Records[cmd.ID]
	if !ok {
		return Outcome{}, false, fmt.Errorf("%w: %s", ErrNotFound, cmd.ID)
	}
	if rec.Status == StatusRevoked {
		return Outcome{Record: *rec}, false, nil
	}
	if rec.Status.Terminal() {
		return Outcome{Record: *rec}, false, fmt.Errorf("%w: %s is %s", ErrTerminal, rec.ID, rec.Status)
	}
	if rec.Version != cmd.ExpectedVersion {
		return Outcome{}, false, fmt.Errorf("%w: have %d, expected %d", ErrConflict, rec.Version, cmd.ExpectedVersion)
	}
	rec.Status, rec.Version = StatusRevoked, rec.Version+1
	return Outcome{Record: *rec, Changed: true}, true, nil
}

func (st *state) refresh(cmd RefreshCmd) (Outcome, bool, error) {
	if !cmd.valid() {
		return Outcome{}, false, ErrInvalid
	}
	rec, ok := st.Records[cmd.ID]
	if !ok {
		return Outcome{}, false, fmt.Errorf("%w: %s", ErrNotFound, cmd.ID)
	}
	if rec.Status.Terminal() {
		return Outcome{Record: *rec}, false, nil
	}
	if rec.Version != cmd.ExpectedVersion {
		return Outcome{}, false, fmt.Errorf("%w: have %d, expected %d", ErrConflict, rec.Version, cmd.ExpectedVersion)
	}
	if !observe(rec, cmd.Observed) {
		return Outcome{Record: *rec}, false, nil
	}
	return Outcome{Record: *rec, Changed: true}, true, nil
}

func (st *state) validate(scope Scope) error {
	if st.Schema != stateSchema || st.Scope != scope || st.Records == nil {
		return fmt.Errorf("%w: schema or scope mismatch", ErrCorrupt)
	}
	for id, rec := range st.Records {
		if rec == nil || rec.ID != id || !text(rec.ID) || rec.Generation == 0 || rec.Version == 0 || rec.Generation > st.MaxGeneration || rec.Ref != pendingRef(rec.ID, rec.Generation) || !rec.Status.valid() || !rec.Target.valid() || !rec.File.valid() {
			return fmt.Errorf("%w: invalid record %q", ErrCorrupt, id)
		}
	}
	return nil
}

func (st state) protectedPaths() []string {
	paths := make([]string, 0, len(st.Records))
	for _, r := range st.Records {
		paths = append(paths, r.File.Path)
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}
