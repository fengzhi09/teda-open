// Package governance runs an asynchronous, local maintenance workflow over authorized task receipts.
package governance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"teda/internal/filelock"
	"teda/internal/roleprompt"
)

type State string

const (
	Queued         State = "queued"
	Running        State = "running"
	Observed       State = "observed"
	AwaitingReview State = "awaiting_review"
	Approved       State = "approved"
	AwaitingVerify State = "awaiting_verify"
	Completed      State = "completed"
	Rejected       State = "rejected"
	TimedOut       State = "timed_out"
	Unknown        State = "unknown"
	Revoked        State = "revoked"
)

var roles = []string{"l5", "l4-route", "l3-debug", "l3-adviser", "l3-fix", "l3-verify"}
var idPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

type Request struct {
	ID        string          `json:"id"`
	Workspace string          `json:"workspace"`
	Instance  string          `json:"instance"`
	PromptDir string          `json:"prompt_dir"`
	Target    string          `json:"target"`
	Tasks     []string        `json:"tasks"`
	Controls  []string        `json:"controls,omitempty"`
	Feedback  string          `json:"feedback,omitempty"`
	Model     string          `json:"model_digest"`
	DueAt     time.Time       `json:"due_at"`
	Budget    time.Duration   `json:"budget"`
	Project   string          `json:"watch_project,omitempty"`
	Expected  []SourceVersion `json:"watch_sources,omitempty"`
}

type Evidence struct {
	Ref               string             `json:"ref"`
	Control           bool               `json:"control,omitempty"`
	Stage             string             `json:"stage"`
	Failure           string             `json:"failure,omitempty"`
	Verdict           string             `json:"verdict,omitempty"`
	Baseline          bool               `json:"used_target_baseline,omitempty"`
	Gap               bool               `json:"event_gap,omitempty"`
	Events            []Event            `json:"events"`
	Steps             []Step             `json:"steps,omitempty"`
	ObservedDeviation *ObservedDeviation `json:"observed_deviation,omitempty"`
	TaskID            string             `json:"-"`
	Revision          uint64             `json:"-"`
	GrantEpoch        uint64             `json:"-"`
}

type Event struct {
	Seq      uint64 `json:"seq"`
	Kind     string `json:"kind"`
	Dispatch string `json:"dispatch,omitempty"`
	Tool     string `json:"tool,omitempty"`
}

type Step struct {
	Ref    string `json:"ref"`
	Kind   string `json:"kind"`
	Stage  string `json:"stage"`
	Status string `json:"status"`
	Result string `json:"result,omitempty"`
}

type ObservedDeviation struct {
	Kind           string `json:"kind"`
	Step           string `json:"step"`
	Responsibility string `json:"responsibility"`
}

type Deviation struct {
	Kind           string `json:"kind,omitempty"`
	Task           string `json:"task"`
	EventSeq       uint64 `json:"event_seq,omitempty"`
	Step           string `json:"step,omitempty"`
	Responsibility string `json:"responsibility"`
	Counterexample string `json:"counterexample"`
}

type SourceVersion struct {
	TaskID        string `json:"task_id"`
	Run           string `json:"run,omitempty"`
	Revision      uint64 `json:"revision"`
	GrantEpoch    uint64 `json:"grant_epoch"`
	FirstEventSeq uint64 `json:"first_event_seq,omitempty"`
}

type Edit struct {
	Before string `json:"before"`
	After  string `json:"after"`
}

type Assessment struct {
	Role       string     `json:"role"`
	Status     string     `json:"status"`
	Summary    string     `json:"summary"`
	Evidence   []string   `json:"evidence"`
	Scope      string     `json:"scope,omitempty"`
	Risk       string     `json:"risk,omitempty"`
	Validation string     `json:"validation,omitempty"`
	Rollback   string     `json:"rollback,omitempty"`
	Edit       *Edit      `json:"edit,omitempty"`
	Deviation  *Deviation `json:"first_deviation,omitempty"`
}

type Approval struct {
	Decision string    `json:"decision"`
	Digest   string    `json:"proposal_sha256"`
	By       string    `json:"by"`
	At       time.Time `json:"at"`
}

type ReviewGrant struct {
	TaskID     string `json:"task_id"`
	Run        string `json:"run"`
	Revision   uint64 `json:"revision"`
	GrantEpoch uint64 `json:"grant_epoch"`
	Workspace  string `json:"workspace"`
	Instance   string `json:"instance"`
	Candidate  string `json:"candidate_sha256"`
}

type Verification struct {
	TaskID    string `json:"task_id"`
	Run       string `json:"run"`
	ApplyID   string `json:"apply_id"`
	Report    string `json:"report_digest"`
	Candidate string `json:"candidate_digest"`
	Verdict   string `json:"verdict"`
}

type observationDispatch string

const (
	observationUnsent           observationDispatch = "unsent"
	observationDispatchPossible observationDispatch = "dispatch_possible"
)

type Job struct {
	Request
	WorkInstance string                         `json:"work_instance,omitempty"`
	State        State                          `json:"state"`
	Reason       string                         `json:"reason,omitempty"`
	Revisions    map[string]roleprompt.Revision `json:"role_revisions"`
	Baseline     string                         `json:"baseline_sha256"`
	Evidence     []Evidence                     `json:"evidence,omitempty"`
	Sources      []SourceVersion                `json:"sources,omitempty"`
	Reports      []Assessment                   `json:"reports,omitempty"`
	Proposal     string                         `json:"proposal_sha256,omitempty"`
	ReviewGrants []ReviewGrant                  `json:"authorized_review_tasks,omitempty"`
	Approval     *Approval                      `json:"approval,omitempty"`
	Candidate    string                         `json:"candidate_sha256,omitempty"`
	CandidateAt  time.Time                      `json:"candidate_at,omitzero"`
	Verification *Verification                  `json:"verification,omitempty"`
	Prompts      map[string]roleprompt.Snapshot `json:"prompts,omitempty"`

	ObservationDispatch observationDispatch `json:"observation_dispatch,omitempty"`
}

func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func LoadPrompt(dir, role string) (roleprompt.Snapshot, error) {
	if !filepath.IsAbs(dir) || !slices.Contains(append(slices.Clone(roles), roleprompt.CodingPlan, roleprompt.CodingExecute, "l2-summary", "l3-experience"), role) {
		return roleprompt.Snapshot{}, errors.New("治理角色或受信目录无效")
	}
	info, err := os.Lstat(filepath.Join(dir, role+".md"))
	if err != nil || !info.Mode().IsRegular() {
		return roleprompt.Snapshot{}, errors.New("治理需要受信 Markdown 角色稿")
	}
	s, err := roleprompt.Load(dir, role)
	if err != nil {
		return s, err
	}
	return s, roleprompt.Validate(s.Text)
}

func Enqueue(req Request) (*Job, error) {
	if !idPattern.MatchString(req.ID) || req.Workspace == "" || req.Instance == "" || req.Model == "" ||
		(req.Target != roleprompt.CodingPlan && req.Target != roleprompt.CodingExecute) ||
		req.Budget <= 0 || len(req.Tasks) == 0 || len(req.Tasks)+len(req.Controls) > 8 {
		return nil, errors.New("治理任务标识、范围、目标或领取预算无效")
	}
	seen := map[string]bool{}
	for _, id := range append(slices.Clone(req.Tasks), req.Controls...) {
		if !idPattern.MatchString(id) || seen[id] {
			return nil, errors.New("任务引用无效或重叠")
		}
		seen[id] = true
	}
	switch req.Feedback {
	case "", "regression", "false_positive", "false_negative", "expected":
	default:
		return nil, errors.New("未知反馈分类")
	}
	j := &Job{Request: req, State: Queued, Prompts: map[string]roleprompt.Snapshot{}, Revisions: map[string]roleprompt.Revision{}}
	for _, role := range append(slices.Clone(roles), req.Target) {
		s, err := LoadPrompt(req.PromptDir, role)
		if err != nil {
			return nil, err
		}
		j.Prompts[role] = s
		j.Revisions[role] = roleprompt.Revision{Version: "markdown@1", SHA256: s.SHA256}
	}
	j.Baseline = j.Revisions[req.Target].SHA256
	return j, nil
}

type Store struct{ dir string }

func Open(dir string) (Store, error) {
	if !filepath.IsAbs(dir) {
		return Store{}, errors.New("治理状态目录必须是绝对路径")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Store{}, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return Store{}, errors.New("治理状态目录必须为私有目录")
	}
	return Store{dir: dir}, nil
}

func (s Store) Do(ctx context.Context, id string, update func(*Job) (*Job, error)) (*Job, error) {
	if !idPattern.MatchString(id) {
		return nil, errors.New("治理任务编号无效")
	}
	lock, err := filelock.AcquireExclusive(ctx, filepath.Join(s.dir, id+".lock"))
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	j, err := s.Read(id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return update(j)
}

func (s Store) Read(id string) (*Job, error) {
	if !idPattern.MatchString(id) {
		return nil, errors.New("治理任务编号无效")
	}
	path := filepath.Join(s.dir, id+".json")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 1<<20 {
		return nil, errors.New("治理记录不是有界私有文件")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var j Job
	if err := json.Unmarshal(raw, &j); err != nil || j.ID != id {
		return nil, errors.New("治理记录身份或格式无效")
	}
	return &j, nil
}

func (s Store) Save(j *Job) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return s.write(j.ID+".json", raw)
}

func (s Store) CandidatePath(j *Job) string {
	return filepath.Join(s.dir, j.ID+".candidate.md")
}

func (s Store) CheckCandidate(j *Job) error {
	path := s.CandidatePath(j)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 64<<10 {
		return errors.New("治理候选文件不可核对")
	}
	raw, err := os.ReadFile(path)
	if err != nil || Digest(raw) != j.Candidate {
		return errors.New("治理候选文件摘要已变化")
	}
	return nil
}

func (s Store) SaveCandidate(j *Job, text string) error {
	if err := s.write(j.ID+".candidate.md", []byte(text)); err != nil {
		return err
	}
	j.Candidate, j.CandidateAt = Digest([]byte(text)), time.Now().UTC()
	return nil
}

func (s Store) write(name string, data []byte) error {
	file, err := os.CreateTemp(s.dir, ".governance-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(s.dir, name)); err != nil {
		return err
	}
	return filelock.SyncDir(s.dir)
}

func (j *Job) Approve(digest, reviewer string, reject bool) error {
	if j.State != AwaitingReview || digest == "" || digest != j.Proposal || digest != j.planHash() || reviewer == "" {
		return errors.New("治理提案或人工审核绑定不符")
	}
	if reject {
		j.Approval = &Approval{Decision: "rejected", Digest: digest, By: reviewer, At: time.Now().UTC()}
		j.State, j.Reason = Rejected, "human_rejected"
		return nil
	}
	if err := j.CheckBaseline(); err != nil {
		return err
	}
	j.Approval = &Approval{Decision: "approved", Digest: digest, By: reviewer, At: time.Now().UTC()}
	j.State = Approved
	return nil
}

func (j *Job) CheckBaseline() error {
	s, err := LoadPrompt(j.PromptDir, j.Target)
	if err != nil || s.SHA256 != j.Baseline {
		return errors.New("治理目标角色原稿已经变化，须重新审核")
	}
	return nil
}

func (j *Job) planHash() string {
	data, _ := json.Marshal(struct {
		Request
		Baseline string
		Reports  []Assessment
		Sources  []SourceVersion
		Versions map[string]roleprompt.Revision
	}{j.Request, j.Baseline, j.Reports, j.Sources, j.Revisions})
	return Digest(data)
}

func (j *Job) Public() Job {
	out := *j
	out.Prompts = nil
	return out
}

func (j *Job) checkPrompt(role string) (string, error) {
	s := j.Prompts[role]
	if s.Role != role || s.SHA256 != j.Revisions[role].SHA256 || Digest([]byte(s.Text)) != s.SHA256 {
		return "", errors.New("治理角色原快照无法核对")
	}
	return s.Text, nil
}

func strictJSON(text string, out any) error {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("治理模型输出不符合 JSON 契约")
	}
	return nil
}
