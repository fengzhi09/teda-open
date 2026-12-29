package goalbook

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/filelock"
)

const (
	stateFileName        = "goalbook.json"
	lockFileName         = "goalbook.lock"
	defaultMaxStateBytes = 16 << 20
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

type goalGuard uint8

const (
	guardNone goalGuard = iota
	guardNotCanceled
	guardRunnable
)

type persisted struct {
	lifecyclePrior   map[string]*Goal
	SchemaVersion    int                       `json:"schema_version"`
	LifecycleEvents  []LifecycleEvent          `json:"lifecycle_events,omitempty"`
	LifecycleThrough uint64                    `json:"lifecycle_through,omitempty"`
	LifecycleGap     bool                      `json:"lifecycle_gap,omitempty"`
	StoreSeq         uint64                    `json:"store_seq"`
	Topics           map[string]*Topic         `json:"topics"`
	Trash            map[string]*Goal          `json:"trash,omitempty"`
	Goals            map[string]*Goal          `json:"goals"`
	Commands         map[string]CommandReceipt `json:"commands"`
}

// Store 是目标簿与受控问答的本地持久化领域入口。
// 每次读写均在进程互斥锁与 OS 文件锁内基于最新磁盘状态执行，并用临时文件原子替换。
type Store struct {
	dir    string
	cfg    storeConfig
	mu     sync.Mutex
	lock   *os.File
	closed bool
	sinkMu sync.RWMutex
	sinks  map[string]SecretSink
}

// Open 打开或初始化指定私有目录下的目标簿存储。
func Open(dir string, opts ...Option) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: directory is required", ErrInvalidInput)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("goalbook: resolve dir: %w", err)
	}
	cfg := newStoreConfig(opts)
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("goalbook: mkdir: %w", err)
	}
	_ = os.Chmod(absDir, 0o700)

	lockPath := filepath.Join(absDir, lockFileName)
	if err := checkNotSymlink(lockPath, "lock file"); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("goalbook: open lock: %w", err)
	}
	s := &Store{dir: absDir, cfg: cfg, lock: lf, sinks: map[string]SecretSink{}}
	if err := s.withLockedState(false, func(*persisted) error { return nil }); err != nil {
		_ = lf.Close()
		return nil, err
	}
	return s, nil
}

func newStoreConfig(opts []Option) storeConfig {
	cfg := storeConfig{
		now:           func() time.Time { return time.Now().UTC() },
		maxStateBytes: defaultMaxStateBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// OpenWorkspace 在 baseDir 下按 workspaceID 打开隔离的私有子目录，拒绝路径穿越。
func OpenWorkspace(baseDir, workspaceID string, opts ...Option) (*Store, error) {
	dir, err := workspaceStoreDir(baseDir, workspaceID)
	if err != nil {
		return nil, err
	}
	return Open(dir, opts...)
}

// ReadWorkspaceGoal 从原子替换的状态快照读取目标，无需初始化存储。
func ReadWorkspaceGoal(baseDir, workspaceID, goalID string, opts ...Option) (Goal, error) {
	state, err := readWorkspaceState(baseDir, workspaceID, opts)
	if err != nil {
		return Goal{}, err
	}
	if state == nil {
		return Goal{}, ErrNotFound
	}
	if state.Trash[goalID] != nil {
		return Goal{}, fmt.Errorf("%w: %w", ErrNotFound, ErrGoalTrashed)
	}
	return lookupEntity(state.Goals, "goal", goalID, false)
}

// ReadWorkspaceReceipt 从原子替换的状态快照按命令号读取回执，无需初始化存储或创建锁文件。
func ReadWorkspaceReceipt(baseDir, workspaceID, commandID string, opts ...Option) (CommandReceipt, error) {
	if strings.TrimSpace(commandID) == "" {
		return CommandReceipt{}, fmt.Errorf("%w: command_id is required", ErrInvalidInput)
	}
	state, err := readWorkspaceState(baseDir, workspaceID, opts)
	if err != nil {
		return CommandReceipt{}, err
	}
	if state == nil {
		return CommandReceipt{}, fmt.Errorf("%w: command %q", ErrNotFound, commandID)
	}
	rec, ok := state.Commands[commandID]
	if !ok {
		return CommandReceipt{}, fmt.Errorf("%w: command %q", ErrNotFound, commandID)
	}
	return rec, nil
}

// ReadWorkspaceGoalReceipts 在同一个原子快照中读取目标及其关联命令回执，不初始化存储、不创建锁文件或写入业务。
func ReadWorkspaceGoalReceipts(baseDir, workspaceID, goalID string, opts ...Option) (Goal, map[string]CommandReceipt, error) {
	state, err := readWorkspaceState(baseDir, workspaceID, opts)
	if err != nil {
		return Goal{}, nil, err
	}
	if state == nil {
		return Goal{}, nil, ErrNotFound
	}
	if state.Trash[goalID] != nil {
		return Goal{}, nil, fmt.Errorf("%w: %w", ErrNotFound, ErrGoalTrashed)
	}
	g, err := lookupEntity(state.Goals, "goal", goalID, false)
	if err != nil {
		return Goal{}, nil, err
	}
	receipts := make(map[string]CommandReceipt)
	for commandID, rec := range state.Commands {
		if rec.TargetID == g.ID {
			receipts[commandID] = rec
		}
	}
	return g, receipts, nil
}

// ReadWorkspaceGoals 读取单个工作区的目标快照和序号，无需创建或打开可写目标簿。
func ReadWorkspaceGoals(baseDir, workspaceID string, opts ...Option) ([]Goal, uint64, error) {
	state, err := readWorkspaceState(baseDir, workspaceID, opts)
	if err != nil || state == nil {
		return nil, 0, err
	}
	goals := make([]Goal, 0, len(state.Goals))
	for _, goal := range state.Goals {
		goals = append(goals, *goal)
	}
	sortByTimeAndID(goals, func(g Goal) time.Time { return g.CreatedAt }, func(g Goal) string { return g.ID })
	return goals, state.StoreSeq, nil
}

func readWorkspaceState(baseDir, workspaceID string, opts []Option) (*persisted, error) {
	dir, err := workspaceStoreDir(baseDir, workspaceID)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: workspace directory invalid", ErrCorrupt)
	}
	store := Store{dir: dir, cfg: newStoreConfig(opts)}
	return store.loadState()
}

// ReadWorkspaceGoalCounts 统计当前工作空间的原子状态快照，包含终态目标。
func ReadWorkspaceGoalCounts(baseDir, workspaceID string, opts ...Option) (map[GoalStatus]int, error) {
	counts := make(map[GoalStatus]int)
	state, err := readWorkspaceState(baseDir, workspaceID, opts)
	if err != nil || state == nil {
		return counts, err
	}
	for _, goal := range state.Goals {
		counts[goal.Status]++
	}
	return counts, nil
}

func workspaceStoreDir(baseDir, workspaceID string) (string, error) {
	if strings.TrimSpace(baseDir) == "" || !idPattern.MatchString(workspaceID) || strings.Contains(workspaceID, "..") {
		return "", fmt.Errorf("%w: invalid workspace path", ErrInvalidInput)
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("goalbook: resolve baseDir: %w", err)
	}
	target := filepath.Join(absBase, workspaceID)
	rel, err := filepath.Rel(absBase, target)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: workspace path escapes baseDir", ErrInvalidInput)
	}
	return target, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.sinkMu.Lock()
	clear(s.sinks)
	s.sinkMu.Unlock()
	if s.lock == nil {
		return nil
	}
	err := s.lock.Close()
	s.lock = nil
	return err
}

func (s *Store) Dir() string { return s.dir }

// Now 返回当前目标簿时钟（UTC），供宿主按与存储一致的时钟检查待答过期状态。
func (s *Store) Now() time.Time { return s.cfg.now().UTC() }

// RegisterSecretSink 在进程内登记受信凭据回调，凭据原值仅通过此回调交付。
func (s *Store) RegisterSecretSink(sinkID string, sink SecretSink) error {
	if !idPattern.MatchString(sinkID) || sink == nil {
		return fmt.Errorf("%w: valid sink id and handler are required", ErrInvalidInput)
	}
	s.sinkMu.Lock()
	s.sinks[sinkID] = sink
	s.sinkMu.Unlock()
	return nil
}

func (s *Store) UnregisterSecretSink(sinkID string) {
	s.sinkMu.Lock()
	delete(s.sinks, sinkID)
	s.sinkMu.Unlock()
}

func (s *Store) getSecretSink(sinkID string) (SecretSink, bool) {
	s.sinkMu.RLock()
	fn, ok := s.sinks[sinkID]
	s.sinkMu.RUnlock()
	return fn, ok
}

func (s *Store) GetReceipt(commandID string) (CommandReceipt, error) {
	if strings.TrimSpace(commandID) == "" {
		return CommandReceipt{}, fmt.Errorf("%w: command_id is required", ErrInvalidInput)
	}
	var out CommandReceipt
	err := s.withLockedState(false, func(st *persisted) error {
		rec, ok := st.Commands[commandID]
		if !ok {
			return fmt.Errorf("%w: command %q", ErrNotFound, commandID)
		}
		out = rec
		return nil
	})
	return out, err
}

func (s *Store) withLockedState(exclusive bool, fn func(st *persisted) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	lockFn := filelock.LockShared
	if exclusive {
		lockFn = filelock.LockExclusive
	}
	if err := lockFn(s.lock); err != nil {
		return fmt.Errorf("goalbook: lock: %w", err)
	}
	defer func() { _ = filelock.Unlock(s.lock) }()
	st, err := s.loadState()
	if err != nil {
		return err
	}
	return fn(st)
}

func topicMap(st *persisted) map[string]*Topic { return st.Topics }
func goalMap(st *persisted) map[string]*Goal   { return st.Goals }

func viewEntity[T any](s *Store, kind, id string, clone bool, getMap func(*persisted) map[string]*T) (T, error) {
	var out T
	err := s.withLockedState(false, func(st *persisted) error {
		v, err := lookupEntity(getMap(st), kind, id, clone)
		out = v
		return err
	})
	return out, err
}

func lookupEntity[T any](m map[string]*T, kind, id string, clone bool) (T, error) {
	var zero T
	v, ok := m[id]
	if !ok {
		return zero, fmt.Errorf("%w: %s %q", ErrNotFound, kind, id)
	}
	if clone {
		return cloneValue(*v), nil
	}
	return *v, nil
}

func mutateEntity[T any](
	s *Store,
	commandID, operation, kind string,
	clone bool,
	reqFingerprint any,
	getMap func(*persisted) map[string]*T,
	fn func(st *persisted, now time.Time) (targetID, resultID string, rev uint64, summary string, err error),
) (T, CommandReceipt, error) {
	var zero, out T
	reqHash, err := hashRequest(operation, reqFingerprint)
	if err != nil {
		return zero, CommandReceipt{}, err
	}
	var rec CommandReceipt
	err = s.withLockedState(true, func(st *persisted) error {
		if existing, ok, err := replayReceipt(st, commandID, operation, reqHash); err != nil {
			return err
		} else if ok {
			rec = existing
			out, err = lookupEntity(getMap(st), kind, rec.TargetID, clone)
			return err
		}
		now := s.cfg.now().UTC()
		targetID, resultID, rev, summary, err := fn(st, now)
		if err != nil {
			return err
		}
		st.StoreSeq++
		rec = CommandReceipt{
			CommandID: commandID, Operation: operation, TargetID: targetID,
			ResultID: resultID, Revision: rev, RequestHash: reqHash, Summary: summary, CreatedAt: now,
		}
		if commandID != "" {
			st.Commands[commandID] = rec
		}
		if err := validateState(st); err != nil {
			return err
		}
		if err := s.persistState(st); err != nil {
			return err
		}
		out, err = lookupEntity(getMap(st), kind, rec.TargetID, clone)
		return err
	})
	if err != nil {
		return zero, CommandReceipt{}, err
	}
	return out, rec, nil
}

func replayReceipt(st *persisted, commandID, operation, reqHash string) (CommandReceipt, bool, error) {
	existing, ok := st.Commands[commandID]
	if commandID == "" || !ok {
		return CommandReceipt{}, false, nil
	}
	if existing.Operation != operation || existing.RequestHash != reqHash {
		return CommandReceipt{}, false, fmt.Errorf("%w: %q", ErrIdempotencyMismatch, commandID)
	}
	existing.Replayed = true
	return existing, true, nil
}

// mutateGoal 封装目标查询、期望修订与状态前置校验、修订递增、时间戳更新及幂等重放。
func (s *Store) mutateGoal(
	commandID, operation, goalID string,
	expectedRev uint64,
	guard goalGuard,
	reqFingerprint any,
	fn func(st *persisted, g *Goal, now time.Time) (resultID, summary string, err error),
) (Goal, CommandReceipt, error) {
	if strings.TrimSpace(goalID) == "" {
		return Goal{}, CommandReceipt{}, fmt.Errorf("%w: goal_id is required", ErrInvalidInput)
	}
	return mutateEntity(s, commandID, operation, "goal", true, reqFingerprint, goalMap, func(st *persisted, now time.Time) (string, string, uint64, string, error) {
		g, ok := st.Goals[goalID]
		if !ok {
			return "", "", 0, "", fmt.Errorf("%w: goal %q", ErrNotFound, goalID)
		}
		if err := checkExpectedRevision(expectedRev, g.Revision, "goal", g.ID); err != nil {
			return "", "", 0, "", err
		}
		if guard != guardNone {
			if g.Status == GoalCanceled {
				return "", "", 0, "", fmt.Errorf("%w: goal %q", ErrGoalCanceled, g.ID)
			}
			if guard == guardRunnable && g.Status == GoalPaused {
				return "", "", 0, "", fmt.Errorf("%w: goal %q", ErrGoalPaused, g.ID)
			}
		}
		st.trackLifecycle(g.ID)
		resID, summary, err := fn(st, g, now)
		if err != nil {
			return "", "", 0, "", err
		}
		g.Revision++
		g.UpdatedAt = now
		return g.ID, resID, g.Revision, summary, nil
	})
}

func (s *Store) loadState() (*persisted, error) {
	p := filepath.Join(s.dir, stateFileName)
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return &persisted{
			SchemaVersion: SchemaVersion,
			Topics:        map[string]*Topic{},
			Goals:         map[string]*Goal{},
			Commands:      map[string]CommandReceipt{},
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("goalbook: stat state: %w", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > s.cfg.maxStateBytes {
		return nil, fmt.Errorf("%w: state file invalid or oversized", ErrCorrupt)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("goalbook: open state: %w", err)
	}
	defer f.Close()

	st, err := decodeState(io.LimitReader(f, s.cfg.maxStateBytes+1))
	if err != nil {
		return nil, err
	}
	return st, nil
}

// StateSummary 是按加载契约只读解码状态文件后得到的摘要。
type StateSummary struct {
	TopicCount int
	GoalCount  int
	UpdatedAt  time.Time
}

// DecodeStateSummary 严格按与 Store 加载完全相同的契约解码 goalbook 状态文件字节：
// 版本不符、JSON 损坏、含尾随内容、缺失必需映射或任一条目非法均返回错误。
// 该函数不触碰磁盘、不加锁、不创建文件，也不做任何迁移，仅供只读探测复用同一解码口径。
func DecodeStateSummary(raw []byte) (StateSummary, error) {
	if int64(len(raw)) > defaultMaxStateBytes {
		return StateSummary{}, fmt.Errorf("%w: state file invalid or oversized", ErrCorrupt)
	}
	st, err := decodeState(bytes.NewReader(raw))
	if err != nil {
		return StateSummary{}, err
	}
	return summarizeState(st), nil
}

// decodeState 是 Store 加载与只读探测共用的唯一解码入口。
func decodeState(r io.Reader) (*persisted, error) {
	var st persisted
	type businessState persisted
	decoded := struct {
		*businessState
		Events  json.RawMessage `json:"lifecycle_events"`
		Through json.RawMessage `json:"lifecycle_through"`
		Gap     json.RawMessage `json:"lifecycle_gap"`
	}{businessState: (*businessState)(&st)}
	dec := json.NewDecoder(r)
	if err := dec.Decode(&decoded); err != nil || dec.More() || st.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%w: invalid state format or schema version", ErrCorrupt)
	}
	if err := validateState(&st); err != nil {
		return nil, err
	}
	st.loadLifecycle(decoded.Events, decoded.Through, decoded.Gap)
	return &st, nil
}

func summarizeState(st *persisted) StateSummary {
	out := StateSummary{TopicCount: len(st.Topics), GoalCount: len(st.Goals)}
	for _, t := range st.Topics {
		if t != nil && t.UpdatedAt.After(out.UpdatedAt) {
			out.UpdatedAt = t.UpdatedAt
		}
	}
	for _, g := range st.Goals {
		if g != nil && g.UpdatedAt.After(out.UpdatedAt) {
			out.UpdatedAt = g.UpdatedAt
		}
	}
	return out
}

func (s *Store) persistState(st *persisted) error {
	next := *st
	next.captureLifecycle()
	next.SchemaVersion = SchemaVersion
	raw, err := s.encodeState(&next)
	if err != nil {
		return err
	}
	statePath := filepath.Join(s.dir, stateFileName)
	if err := checkNotSymlink(statePath, "state path"); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, "state-*.tmp")
	if err != nil {
		return fmt.Errorf("goalbook: create temp state: %w", err)
	}
	tmpName := tmp.Name()
	closed, cleanup := false, true
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, statePath); err != nil {
		return fmt.Errorf("goalbook: rename state: %w", err)
	}
	cleanup = false
	st.LifecycleEvents, st.LifecycleThrough, st.LifecycleGap = next.LifecycleEvents, next.LifecycleThrough, next.LifecycleGap
	for id := range st.lifecyclePrior {
		st.lifecyclePrior[id] = cloneValue(st.Goals[id])
	}
	return filelock.SyncDir(s.dir)
}

func checkNotSymlink(path, label string) error {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symlink", ErrCorrupt, label)
	}
	return nil
}

func validateQuestionSecretDelivery(q *Question, pending bool) error {
	if q == nil || q.SecretDelivery == nil {
		return nil
	}
	if q.Kind != QuestionSecret || strings.TrimSpace(q.SecretDelivery.DeliveryID) == "" {
		return errors.New("secret delivery metadata invalid")
	}
	switch q.SecretDelivery.State {
	case SecretDeliveryUncertain:
		return nil
	case SecretDeliveryDelivered:
		if pending {
			return errors.New("pending secret question cannot be marked delivered")
		}
		return nil
	default:
		return errors.New("unknown secret delivery state")
	}
}

func validateState(st *persisted) error {
	if st.Topics == nil || st.Goals == nil || st.Commands == nil {
		return fmt.Errorf("%w: missing state maps", ErrCorrupt)
	}
	for id, t := range st.Topics {
		if t == nil || t.ID != id || !idPattern.MatchString(id) || t.Revision < 1 || strings.TrimSpace(t.Title) == "" {
			return fmt.Errorf("%w: invalid topic %q", ErrCorrupt, id)
		}
	}
	for id, g := range st.Trash {
		if g == nil || g.DeletedAt == nil || g.DeletedAt.IsZero() || st.Goals[id] != nil {
			return fmt.Errorf("%w: invalid trashed goal %q", ErrCorrupt, id)
		}
	}
	for id, g := range st.Goals {
		if g != nil && g.DeletedAt != nil {
			return fmt.Errorf("%w: active goal %q has deletion time", ErrCorrupt, id)
		}
	}
	for id, g := range st.Goals {
		if err := validateStoredGoal(st, id, g); err != nil {
			return err
		}
	}
	for id, g := range st.Trash {
		if err := validateStoredGoal(st, id, g); err != nil {
			return err
		}
	}
	return nil
}

func validateStoredGoal(st *persisted, id string, g *Goal) error {
	if g == nil || g.ID != id || !idPattern.MatchString(id) || g.Revision < 1 || g.SpecRevision < 1 || !g.Status.Known() {
		return fmt.Errorf("%w: invalid goal %q", ErrCorrupt, id)
	}
	if _, ok := st.Topics[g.TopicID]; !ok {
		return fmt.Errorf("%w: goal %q references missing topic %q", ErrCorrupt, id, g.TopicID)
	}
	if q := g.PendingQuestion; q != nil {
		if g.Status == GoalCanceled || q.ID == "" || q.GoalID != g.ID || q.TopicID != g.TopicID || q.Status != QuestionPending || !q.Kind.Known() {
			return fmt.Errorf("%w: goal %q pending question inconsistent", ErrCorrupt, id)
		}
		if err := validateQuestionSecretDelivery(q, true); err != nil {
			return fmt.Errorf("%w: goal %q pending question %s", ErrCorrupt, id, err.Error())
		}
	}
	for i := range g.QuestionHistory {
		if err := validateQuestionSecretDelivery(&g.QuestionHistory[i], false); err != nil {
			return fmt.Errorf("%w: goal %q question history %s", ErrCorrupt, id, err.Error())
		}
	}
	prevVer := 0
	for _, d := range g.Deliveries {
		if d.ID == "" || d.Version <= prevVer {
			return fmt.Errorf("%w: goal %q delivery version out of order", ErrCorrupt, id)
		}
		prevVer = d.Version
	}
	return nil
}

func hashRequest(op string, payload any) (string, error) {
	b, err := json.Marshal(struct {
		Op      string `json:"op"`
		Payload any    `json:"payload"`
	}{Op: op, Payload: payload})
	if err != nil {
		return "", fmt.Errorf("goalbook: hash request: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func validOptionalID(id string) bool { return id == "" || idPattern.MatchString(id) }

func resolveID(id, prefix string) string {
	if id != "" {
		return id
	}
	return newID(prefix)
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Errorf("goalbook: crypto/rand unavailable: %w", err))
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func checkExpectedRevision(expected, current uint64, kind, id string) error {
	if expected > 0 && expected != current {
		return fmt.Errorf("%w: %s %q expected revision %d, current %d", ErrConflict, kind, id, expected, current)
	}
	return nil
}

func cloneValue[T any](v T) T {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		return v
	}
	return out
}

func copyPtr[T any](v *T) *T {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func sortByTimeAndID[T any](items []T, getTime func(T) time.Time, getID func(T) string) {
	slices.SortFunc(items, func(a, b T) int {
		if c := getTime(a).Compare(getTime(b)); c != 0 {
			return c
		}
		return cmp.Compare(getID(a), getID(b))
	})
}

func (s *Store) encodeState(st *persisted) ([]byte, error) {
	for {
		raw, err := json.MarshalIndent(st, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("goalbook: marshal state: %w", err)
		}
		if int64(len(raw)) <= s.cfg.maxStateBytes {
			return raw, nil
		}
		if s.cfg.strictStateLimit {
			break
		}
		if len(st.LifecycleEvents) > 0 {
			st.LifecycleGap = true
			st.LifecycleEvents = st.LifecycleEvents[(len(st.LifecycleEvents)+1)/2:]
			continue
		}
		// Keep the sequence watermark even when the business snapshot uses the
		// indentation space that would ordinarily hold the observation metadata.
		business := *st
		business.LifecycleThrough, business.LifecycleGap = 0, false
		raw, err = json.MarshalIndent(&business, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("goalbook: marshal state: %w", err)
		}
		if int64(len(raw)) <= s.cfg.maxStateBytes {
			raw, err = json.Marshal(st)
			if err != nil {
				return nil, fmt.Errorf("goalbook: marshal state: %w", err)
			}
			if int64(len(raw)) <= s.cfg.maxStateBytes {
				return raw, nil
			}
		}
		break
	}
	return nil, fmt.Errorf("%w: encoded state exceeds limit", ErrCorrupt)
}
