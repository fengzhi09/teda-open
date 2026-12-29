package backend

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/collab/channel"
	"teda/internal/collab/person"
)

// 本人请求状态保存在协作账本的 person 键下，只由本模块合并该键。
// 客户端、CLI、网页、RPC 与模型都不能直接构造这些内部输入；调用前由受信适配器
// 在 ledger.Update 之外完成实物、授权和当前运行核对，临界段由宿主保证仍然有效。
const (
	collabPersonKey      = "person"
	collabPersonSchema   = 1
	collabPersonBuildAPK = "apk"
	collabPersonBuildWeb = "web"
	collabPersonMaxText  = 4000
	collabPersonMaxIDLen = 128
)

var (
	errCollabPersonCorrupt    = errors.New("collab person: state is corrupt or unrecognized")
	errCollabPersonCrossSpace = errors.New("collab person: state belongs to another space")
	errCollabPersonScope      = errors.New("collab person: invalid or stale action scope")
	errCollabPersonArtifact   = errors.New("collab person: verified local artifact unavailable")
)

// personActionScope 是受信适配器给出的当前作用域，字段与共享契约保持一致。
type personActionScope struct {
	Task                    person.TaskBinding
	PersonID, Role, RunID   string
	AuthorizationGeneration uint64
	ExpiresAt               time.Time
	Build                   person.Artifact
}

// personSubmission 是本人提交实测证据的内部输入。
type personSubmission struct {
	Scope     personActionScope
	RequestID string
	Evidence  person.Evidence
	Now       time.Time
}

// personSubmissionResult 是共享事务入口返回的业务结果。
type personSubmissionResult struct {
	RequestID string
	Status    person.Status
	Advanced  bool
	ResultRef string
}

// playtestPersonReadScope 是宿主核对当前只读授权后给出的范围，不含任何客户端自报凭据。
type playtestPersonReadScope struct {
	WorkspaceID    string
	SpaceID        string
	ProjectRef     string
	PersonID       string
	Role           string
	AuthGeneration uint64
	VerifyCurrent  func(taskID, runID, candidateID string, requestRevision uint64, buildKind string, build person.Artifact) bool
}

// playtestPersonItem 是共享契约约定的只读待办投影，只含有限状态，不含证据正文、身份或宿主路径。
type playtestPersonItem struct {
	TaskID          string
	RequestRef      string
	GoalID          string
	GoalRevision    uint64
	RequestRevision uint64
	Title           string
	Status          person.Status
	ExpiresAt       time.Time
	Artifact        *playtestPersonArtifact
}

// playtestPersonArtifact 是原请求所选实物的只读核对结果，仅在该条目通过全部核对后随条目给出。
// 只含构建种类（apk 或 web）、来源候选、冻结摘要与核对状态，不含收据文件名、路径、包地址或证明正文。
// 已核对只表示所查看实物与当前冻结候选及收据摘要一致，不代表交付批准、终验、交证或发布。
type playtestPersonArtifact struct {
	BuildKind   string
	CandidateID string
	Digest      string
	Status      string
}

const playtestPersonArtifactStatusVerified = "verified"

type collabPersonSource struct {
	RequestID               string    `json:"request_id"`
	WorkspaceID             string    `json:"workspace_id"`
	ProjectRef              string    `json:"project_ref"`
	RunID                   string    `json:"run_id"`
	CandidateID             string    `json:"candidate_id"`
	BuildKind               string    `json:"build_kind"`
	TaskRevision            uint64    `json:"task_revision"`
	SpecRevision            uint64    `json:"spec_revision"`
	Title                   string    `json:"title"`
	AuthorizationGeneration uint64    `json:"authorization_generation"`
	VerifiedAt              time.Time `json:"verified_at"`
}

type collabPersonPending struct {
	RequestID   string             `json:"request_id"`
	ResultRef   string             `json:"result_ref"`
	Task        person.TaskBinding `json:"task"`
	WorkspaceID string             `json:"workspace_id"`
	ProjectRef  string             `json:"project_ref"`
	RunID       string             `json:"run_id"`
	Build       person.Artifact    `json:"build"`
	QueuedAt    time.Time          `json:"queued_at"`
}

type collabPersonState struct {
	Schema  int                   `json:"schema"`
	Space   person.Space          `json:"space"`
	Sources []collabPersonSource  `json:"sources,omitempty"`
	Pending []collabPersonPending `json:"pending,omitempty"`
}

type personActionInput struct {
	Scope     personActionScope
	RequestID string
	Action    person.Action
	Evidence  person.Evidence
	Now       time.Time
}

// personPlaytestInvite 是受信邀请入口的内部输入；调用方须先在 ledger 事务外解析实物与授权。
type personPlaytestInvite struct {
	Scope           personActionScope
	WorkspaceID     string
	CandidateID     string
	BuildKind       string
	RequestID       string
	Subject         string
	Purpose         string
	Title           string
	RequestRevision uint64
	SpecRevision    uint64
	Required        []string
	TTL             time.Duration
	Now             time.Time
}

// personCapabilityChange 是受信能力登记或撤权入口，仅供内部授权边界调用。
type personCapabilityChange struct {
	SpaceID    string
	Capability person.Capability
	Revoke     bool
	Now        time.Time
}

func validCollabPersonID(s string) bool {
	if s == "" || len(s) > collabPersonMaxIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case i > 0 && (c == '.' || c == '_' || c == ':' || c == '-'):
		default:
			return false
		}
	}
	return true
}

func validCollabPersonDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validCollabPersonText(s string) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > collabPersonMaxText {
		return false
	}
	for _, r := range s {
		if r < 0x20 && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}

func validCollabPersonTaskBinding(b person.TaskBinding) bool {
	return validCollabPersonID(b.SpaceID) && validCollabPersonID(b.ProjectID) && validCollabPersonID(b.GoalID) &&
		b.GoalRevision > 0 && validCollabPersonID(b.TaskID)
}

func validCollabPersonArtifact(a person.Artifact) bool {
	return validCollabPersonID(a.ID) && validCollabPersonDigest(a.Digest)
}

func validCollabPersonBuildKind(k string) bool {
	return k == collabPersonBuildAPK || k == collabPersonBuildWeb
}

func collabPersonSnapshotFields(current json.RawMessage) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(current)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]json.RawMessage{}, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("snapshot is not a JSON object")
	}
	return fields, nil
}

// loadCollabPersonState 只按传入的最新快照工作；缺 person 键时返回明确空间的新状态（未持久化）。
// 已存在的 person 内容必须版本可识别、空间一致、严格无未知字段，且来源与待采纳项自洽。
func loadCollabPersonState(current json.RawMessage, spaceID string) (*collabPersonState, bool, error) {
	if !validCollabPersonID(spaceID) {
		return nil, false, fmt.Errorf("%w: invalid space", errCollabPersonScope)
	}
	fields, err := collabPersonSnapshotFields(current)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", errCollabPersonCorrupt, err)
	}
	raw, ok := fields[collabPersonKey]
	if !ok {
		return &collabPersonState{Schema: collabPersonSchema, Space: person.Space{ID: spaceID}}, false, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false, fmt.Errorf("%w: person key is null", errCollabPersonCorrupt)
	}
	var st collabPersonState
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return nil, false, fmt.Errorf("%w: %v", errCollabPersonCorrupt, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, false, fmt.Errorf("%w: trailing data", errCollabPersonCorrupt)
	}
	if st.Schema != collabPersonSchema {
		return nil, false, fmt.Errorf("%w: unsupported schema", errCollabPersonCorrupt)
	}
	if !validCollabPersonID(st.Space.ID) || st.Space.ID != spaceID {
		return nil, false, fmt.Errorf("%w: %w: state space %q does not match %q", errCollabPersonCrossSpace, person.ErrCrossBinding, st.Space.ID, spaceID)
	}
	if err := st.Space.Validate(); err != nil {
		return nil, false, fmt.Errorf("%w: %v", errCollabPersonCorrupt, err)
	}
	if err := validateCollabPersonState(&st); err != nil {
		return nil, false, err
	}
	return &st, true, nil
}

func collabPersonMergeBase(current json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(current)) == 0 {
		return json.RawMessage("{}")
	}
	return current
}

func saveCollabPersonState(current json.RawMessage, st *collabPersonState) (json.RawMessage, error) {
	if err := validateCollabPersonState(st); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	return mergeCollabSnapshot(collabPersonMergeBase(current), collabPersonKey, raw)
}

func validateCollabPersonState(st *collabPersonState) error {
	if st == nil || st.Schema != collabPersonSchema || !validCollabPersonID(st.Space.ID) {
		return fmt.Errorf("%w: person state header", errCollabPersonCorrupt)
	}
	if err := st.Space.Validate(); err != nil {
		return fmt.Errorf("%w: %v", errCollabPersonCorrupt, err)
	}
	for _, b := range st.Space.Builds {
		if b.SpaceID != st.Space.ID {
			return fmt.Errorf("%w: build belongs to another space", errCollabPersonCorrupt)
		}
	}
	sources := make(map[string]*collabPersonSource, len(st.Sources))
	for i := range st.Sources {
		src := &st.Sources[i]
		if !validCollabPersonID(src.RequestID) {
			return fmt.Errorf("%w: source request id", errCollabPersonCorrupt)
		}
		if _, dup := sources[src.RequestID]; dup {
			return fmt.Errorf("%w: duplicate source", errCollabPersonCorrupt)
		}
		sources[src.RequestID] = src
	}
	requests := make(map[string]*person.Request, len(st.Space.Requests))
	covered := make(map[string]bool, len(st.Space.Requests))
	completed := 0
	for i := range st.Space.Requests {
		r := &st.Space.Requests[i]
		if r.SpaceID != st.Space.ID {
			return fmt.Errorf("%w: request belongs to another space", errCollabPersonCorrupt)
		}
		src := sources[r.ID]
		if src == nil {
			return fmt.Errorf("%w: request source is missing", errCollabPersonCorrupt)
		}
		covered[r.ID] = true
		if err := validateCollabPersonSource(src, r); err != nil {
			return err
		}
		requests[r.ID] = r
		if r.Status == person.StatusCompleted {
			completed++
		}
	}
	if len(covered) != len(sources) {
		return fmt.Errorf("%w: source without request", errCollabPersonCorrupt)
	}
	pending := make(map[string]*collabPersonPending, len(st.Pending))
	refs := make(map[string]struct{}, len(st.Pending))
	for i := range st.Pending {
		p := &st.Pending[i]
		if _, dup := pending[p.RequestID]; dup {
			return fmt.Errorf("%w: duplicate pending adoption", errCollabPersonCorrupt)
		}
		if _, dup := refs[p.ResultRef]; dup {
			return fmt.Errorf("%w: duplicate result reference", errCollabPersonCorrupt)
		}
		r := requests[p.RequestID]
		if r == nil || r.Status != person.StatusCompleted || r.Evidence == nil {
			return fmt.Errorf("%w: pending adoption without completed request", errCollabPersonCorrupt)
		}
		src := sources[r.ID]
		if src == nil || p.ResultRef != collabPersonResultRef(r, src) || p.Task != r.TaskBinding ||
			p.WorkspaceID != src.WorkspaceID || p.ProjectRef != src.ProjectRef || p.RunID != src.RunID ||
			p.Build != r.Build || p.QueuedAt.IsZero() {
			return fmt.Errorf("%w: pending adoption mismatch", errCollabPersonCorrupt)
		}
		pending[r.ID] = p
		refs[p.ResultRef] = struct{}{}
	}
	if len(pending) != completed {
		return fmt.Errorf("%w: completed request lacks pending adoption", errCollabPersonCorrupt)
	}
	return nil
}

func validateCollabPersonSource(src *collabPersonSource, r *person.Request) error {
	if !validCollabPersonID(src.WorkspaceID) || !validCollabPersonID(src.ProjectRef) ||
		src.ProjectRef != r.ProjectID || !validCollabPersonID(src.RunID) || !validCollabPersonID(src.CandidateID) ||
		!validCollabPersonBuildKind(src.BuildKind) || src.TaskRevision == 0 || src.SpecRevision == 0 ||
		!validCollabPersonText(src.Title) || strings.TrimSpace(src.Title) == "" ||
		src.AuthorizationGeneration == 0 || src.VerifiedAt.IsZero() {
		return fmt.Errorf("%w: request source fields", errCollabPersonCorrupt)
	}
	return nil
}

func collabPersonGrant(sp *person.Space, personID, projectID, role string) (person.Grant, bool) {
	for _, g := range sp.Grants {
		if g.PersonID == personID && g.ProjectID == projectID && g.Role == role {
			return g, true
		}
	}
	return person.Grant{}, false
}

func collabPersonFindRequest(sp *person.Space, id string) *person.Request {
	for i := range sp.Requests {
		if sp.Requests[i].ID == id {
			return &sp.Requests[i]
		}
	}
	return nil
}

func collabPersonInvited(sp *person.Space, inviteID string) *person.Request {
	for i := range sp.Requests {
		r := &sp.Requests[i]
		if r.ID == inviteID {
			return r
		}
		for _, al := range r.Aliases {
			if al.InviteID == inviteID {
				return r
			}
		}
	}
	return nil
}

func collabPersonFindSource(st *collabPersonState, requestID string) *collabPersonSource {
	for i := range st.Sources {
		if st.Sources[i].RequestID == requestID {
			return &st.Sources[i]
		}
	}
	return nil
}

func collabPersonFindPending(st *collabPersonState, requestID string) *collabPersonPending {
	for i := range st.Pending {
		if st.Pending[i].RequestID == requestID {
			return &st.Pending[i]
		}
	}
	return nil
}

func collabPersonResultRef(r *person.Request, src *collabPersonSource) string {
	payload := struct {
		Task        person.TaskBinding `json:"task"`
		RequestID   string             `json:"request_id"`
		PersonID    string             `json:"person_id"`
		Role        string             `json:"role"`
		Build       person.Artifact    `json:"build"`
		Evidence    *person.Evidence   `json:"evidence,omitempty"`
		WorkspaceID string             `json:"workspace_id"`
		ProjectRef  string             `json:"project_ref"`
		RunID       string             `json:"run_id"`
		CandidateID string             `json:"candidate_id"`
	}{
		Task: r.TaskBinding, RequestID: r.ID, PersonID: r.PersonID, Role: r.Role, Build: r.Build, Evidence: r.Evidence,
		WorkspaceID: src.WorkspaceID, ProjectRef: src.ProjectRef, RunID: src.RunID, CandidateID: src.CandidateID,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic("collab person: marshal result ref: " + err.Error())
	}
	sum := sha256.Sum256(append([]byte("teda-person-result\x00"), raw...))
	return "pres-" + hex.EncodeToString(sum[:])
}

func validatePersonActionScope(scope personActionScope, now time.Time) error {
	if now.IsZero() || !validCollabPersonTaskBinding(scope.Task) || !validCollabPersonID(scope.PersonID) ||
		!validCollabPersonID(scope.Role) || !validCollabPersonID(scope.RunID) || scope.AuthorizationGeneration == 0 ||
		scope.ExpiresAt.IsZero() || !validCollabPersonArtifact(scope.Build) {
		return fmt.Errorf("%w: %w: incomplete scope", errCollabPersonScope, person.ErrInvalid)
	}
	if !now.Before(scope.ExpiresAt) {
		return fmt.Errorf("%w: %w", errCollabPersonScope, person.ErrExpired)
	}
	return nil
}

func checkCollabPersonActionScope(st *collabPersonState, r *person.Request, src *collabPersonSource, scope personActionScope, now time.Time) error {
	if scope.Task != r.TaskBinding {
		return fmt.Errorf("%w: %s", person.ErrCrossBinding, r.ID)
	}
	if scope.PersonID != r.PersonID {
		return fmt.Errorf("%w: %s", person.ErrPerson, scope.PersonID)
	}
	if scope.Role != r.Role {
		return fmt.Errorf("%w: role does not match request", errCollabPersonScope)
	}
	if scope.RunID != src.RunID {
		return fmt.Errorf("%w: run is not the original request run", person.ErrSuperseded)
	}
	if scope.Build != r.Build {
		return fmt.Errorf("%w: build does not match request", person.ErrBuildMismatch)
	}
	if src.AuthorizationGeneration != scope.AuthorizationGeneration {
		return fmt.Errorf("%w: %s", person.ErrRevoked, r.ID)
	}
	g, ok := collabPersonGrant(&st.Space, r.PersonID, r.ProjectID, r.Role)
	if !ok || g.RevokedAt != nil || !slices.Contains(g.Kinds, person.KindPlaytest) {
		return fmt.Errorf("%w: %s", person.ErrRevoked, r.ID)
	}
	if !now.Before(scope.ExpiresAt) {
		return fmt.Errorf("%w: %w", errCollabPersonScope, person.ErrExpired)
	}
	return nil
}

// applyPersonAction 复用的通用本人动作入口：只接收整份快照，只合并 person 键。
// 任何字段校验或领域校验失败都返回原快照与零结果。
func applyPersonAction(current json.RawMessage, in personActionInput) (json.RawMessage, personSubmissionResult, error) {
	fail := func(err error) (json.RawMessage, personSubmissionResult, error) {
		return current, personSubmissionResult{}, err
	}
	if err := validatePersonActionScope(in.Scope, in.Now); err != nil {
		return fail(err)
	}
	if !validCollabPersonID(in.RequestID) {
		return fail(fmt.Errorf("%w: request id", person.ErrInvalid))
	}
	st, _, err := loadCollabPersonState(current, in.Scope.Task.SpaceID)
	if err != nil {
		return fail(err)
	}
	r := collabPersonFindRequest(&st.Space, in.RequestID)
	if r == nil {
		return fail(fmt.Errorf("%w: %s", person.ErrNotFound, in.RequestID))
	}
	src := collabPersonFindSource(st, r.ID)
	if src == nil {
		return fail(fmt.Errorf("%w: request source missing", errCollabPersonCorrupt))
	}
	if err := checkCollabPersonActionScope(st, r, src, in.Scope, in.Now); err != nil {
		return fail(err)
	}
	answer := person.Answer{RequestID: r.ID, Action: in.Action}
	switch in.Action {
	case person.ActionSubmit:
		answer.Build = in.Scope.Build
		answer.Evidence = in.Evidence
	case person.ActionAccept, person.ActionReject:
		if in.Evidence.Note != "" || len(in.Evidence.Refs) != 0 {
			return fail(fmt.Errorf("%w: only submit carries evidence", person.ErrInvalid))
		}
	default:
		return fail(fmt.Errorf("%w: action", person.ErrInvalid))
	}
	before := r.Status
	res, respondedAdvanced, err := st.Space.Respond(in.Scope.PersonID, answer, in.Scope.Task, in.Now)
	if err != nil {
		return fail(err)
	}
	changed := before != res.Status
	out := personSubmissionResult{RequestID: r.ID, Status: res.Status}
	if in.Action == person.ActionSubmit {
		pending := collabPersonFindPending(st, r.ID)
		if respondedAdvanced && res.Status == person.StatusCompleted {
			if pending != nil {
				return fail(fmt.Errorf("%w: pending adoption already exists", errCollabPersonCorrupt))
			}
			entry := collabPersonPending{
				RequestID: r.ID, ResultRef: collabPersonResultRef(r, src), Task: r.TaskBinding,
				WorkspaceID: src.WorkspaceID, ProjectRef: src.ProjectRef, RunID: src.RunID,
				Build: r.Build, QueuedAt: in.Now.UTC(),
			}
			st.Pending = append(st.Pending, entry)
			pending = &st.Pending[len(st.Pending)-1]
			changed = true
			out.Advanced = true
		}
		if pending == nil {
			return fail(fmt.Errorf("%w: completed request lacks pending adoption", errCollabPersonCorrupt))
		}
		out.ResultRef = pending.ResultRef
	}
	if !changed {
		return current, out, nil
	}
	next, err := saveCollabPersonState(current, st)
	if err != nil {
		return fail(err)
	}
	return next, out, nil
}

// applyPersonSubmission 是共享契约的本人交证入口；只在首次有效交证时推进并记录稳定待采纳引用。
func applyPersonSubmission(current json.RawMessage, in personSubmission) (json.RawMessage, personSubmissionResult, error) {
	return applyPersonAction(current, personActionInput{
		Scope: in.Scope, RequestID: in.RequestID, Action: person.ActionSubmit, Evidence: in.Evidence, Now: in.Now,
	})
}

// channelPersonSubmission 供 T306 在同一账本事务内适配收件回调；外层不做 I/O 或嵌套事务。
func channelPersonSubmission(in personSubmission) func(json.RawMessage, string) (json.RawMessage, channel.Disposition, error) {
	return func(current json.RawMessage, personID string) (json.RawMessage, channel.Disposition, error) {
		if personID == "" || personID != in.Scope.PersonID {
			return current, "", fmt.Errorf("%w: callback person does not match submission scope", errCollabPersonScope)
		}
		outer := json.RawMessage("{}")
		trimmed := bytes.TrimSpace(current)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var err error
			outer, err = mergeCollabSnapshot(json.RawMessage("{}"), collabPersonKey, current)
			if err != nil {
				return current, "", fmt.Errorf("%w: %v", errCollabPersonCorrupt, err)
			}
		}
		next, res, err := applyPersonSubmission(outer, in)
		if err != nil {
			if disp, known := collabPersonChannelDisposition(err); known {
				return nil, disp, nil
			}
			return current, "", err
		}
		if res.Advanced && res.Status == person.StatusCompleted && res.ResultRef != "" {
			fields, err := collabPersonSnapshotFields(next)
			if err != nil {
				return current, "", fmt.Errorf("%w: %v", errCollabPersonCorrupt, err)
			}
			personValue, ok := fields[collabPersonKey]
			if !ok {
				return current, "", fmt.Errorf("%w: updated person state missing", errCollabPersonCorrupt)
			}
			return personValue, channel.DispositionApplied, nil
		}
		if res.Status == person.StatusCompleted {
			return nil, channel.DispositionDuplicate, nil
		}
		return nil, channel.DispositionRejected, nil
	}
}

func collabPersonChannelDisposition(err error) (channel.Disposition, bool) {
	switch {
	case errors.Is(err, errCollabPersonCorrupt):
		return "", false
	case errors.Is(err, person.ErrPerson), errors.Is(err, person.ErrCrossBinding),
		errors.Is(err, person.ErrNoCapability), errors.Is(err, errCollabPersonCrossSpace):
		return "", false
	case errors.Is(err, person.ErrConflict), errors.Is(err, person.ErrBuildMismatch):
		return channel.DispositionConflict, true
	case errors.Is(err, person.ErrExpired), errors.Is(err, person.ErrSuperseded), errors.Is(err, person.ErrRevoked), errors.Is(err, person.ErrNotFound):
		return channel.DispositionArchived, true
	case errors.Is(err, errCollabPersonScope), errors.Is(err, person.ErrInvalid),
		errors.Is(err, person.ErrRejected), errors.Is(err, person.ErrClosed), errors.Is(err, person.ErrNotAccepted),
		errors.Is(err, person.ErrEvidenceIncomplete), errors.Is(err, person.ErrAmbiguous):
		return channel.DispositionRejected, true
	default:
		return "", false
	}
}

// projectPlaytestPersonItems 是供 T316 以已核权快照与已核实身份调用的只读待办投影。
// 缺少当前实物/运行/任务版本的可信比较回调、看不到、越权、跨空间或过期时返回空列表，不泄漏条数或标题；
// 账本损坏时返回通用错误。通过全部核对的条目附带已核对实物视图，未通过者整条不出现。本函数只读，不写回任何状态。
func projectPlaytestPersonItems(current json.RawMessage, scope playtestPersonReadScope, now time.Time) ([]playtestPersonItem, error) {
	items := []playtestPersonItem{}
	if scope.VerifyCurrent == nil || now.IsZero() || !validCollabPersonID(scope.WorkspaceID) || !validCollabPersonID(scope.SpaceID) ||
		!validCollabPersonID(scope.ProjectRef) || !validCollabPersonID(scope.PersonID) || !validCollabPersonID(scope.Role) ||
		scope.AuthGeneration == 0 {
		return items, nil
	}
	st, existed, err := loadCollabPersonState(current, scope.SpaceID)
	if err != nil {
		if errors.Is(err, errCollabPersonCrossSpace) {
			return items, nil
		}
		return nil, err
	}
	if !existed {
		return items, nil
	}
	g, ok := collabPersonGrant(&st.Space, scope.PersonID, scope.ProjectRef, scope.Role)
	if !ok || g.RevokedAt != nil || !slices.Contains(g.Kinds, person.KindPlaytest) {
		return items, nil
	}
	for i := range st.Space.Requests {
		r := &st.Space.Requests[i]
		if r.Kind != person.KindPlaytest || r.PersonID != scope.PersonID || r.Role != scope.Role ||
			r.ProjectID != scope.ProjectRef || r.SpaceID != scope.SpaceID {
			continue
		}
		if r.Status != person.StatusPending && r.Status != person.StatusAccepted {
			continue
		}
		src := collabPersonFindSource(st, r.ID)
		if src == nil || src.WorkspaceID != scope.WorkspaceID || src.ProjectRef != scope.ProjectRef ||
			src.AuthorizationGeneration != scope.AuthGeneration || src.VerifiedAt.IsZero() || src.Title == "" {
			continue
		}
		if !scope.VerifyCurrent(r.TaskID, src.RunID, src.CandidateID, src.TaskRevision, src.BuildKind, r.Build) {
			continue
		}
		res, err := st.Space.Result(r.ID, r.TaskBinding, now)
		if err != nil || (res.Status != person.StatusPending && res.Status != person.StatusAccepted) {
			continue
		}
		items = append(items, playtestPersonItem{
			TaskID: r.TaskID, RequestRef: r.ID, GoalID: r.GoalID, GoalRevision: r.GoalRevision,
			RequestRevision: src.TaskRevision, Title: src.Title, Status: res.Status, ExpiresAt: r.ExpiresAt,
			// 种类与候选取自请求来源，摘要取自冻结的 Build；以上核对已保证它与当前实物收据一致。
			Artifact: &playtestPersonArtifact{
				BuildKind: src.BuildKind, CandidateID: src.CandidateID, Digest: r.Build.Digest,
				Status: playtestPersonArtifactStatusVerified,
			},
		})
	}
	slices.SortFunc(items, func(a, b playtestPersonItem) int {
		if a.ExpiresAt.Before(b.ExpiresAt) {
			return -1
		}
		if a.ExpiresAt.After(b.ExpiresAt) {
			return 1
		}
		return strings.Compare(a.RequestRef, b.RequestRef)
	})
	return items, nil
}

// applyPersonCapability 供受信授权边界登记或收回本人角色能力，普通入口无调用路径。
func applyPersonCapability(current json.RawMessage, in personCapabilityChange) (json.RawMessage, person.Grant, error) {
	fail := func(err error) (json.RawMessage, person.Grant, error) {
		return current, person.Grant{}, err
	}
	if !validCollabPersonID(in.SpaceID) || in.Now.IsZero() || !validCollabPersonID(in.Capability.PersonID) ||
		!validCollabPersonID(in.Capability.ProjectID) || !validCollabPersonID(in.Capability.Role) {
		return fail(fmt.Errorf("%w: %w: capability scope", errCollabPersonScope, person.ErrInvalid))
	}
	for _, k := range in.Capability.Kinds {
		if !k.Known() {
			return fail(fmt.Errorf("%w: %w: capability kind", errCollabPersonScope, person.ErrInvalid))
		}
	}
	st, _, err := loadCollabPersonState(current, in.SpaceID)
	if err != nil {
		return fail(err)
	}
	var g person.Grant
	if in.Revoke {
		if err := st.Space.Revoke(in.Capability.PersonID, in.Capability.ProjectID, in.Capability.Role, in.Now); err != nil {
			return fail(err)
		}
	} else {
		g, err = st.Space.Bind(in.Capability, in.Now)
		if err != nil {
			return fail(err)
		}
	}
	next, err := saveCollabPersonState(current, st)
	if err != nil {
		return fail(err)
	}
	return next, g, nil
}

func collabPersonInviteTitle(in personPlaytestInvite) string {
	if title := strings.TrimSpace(in.Title); title != "" {
		return title
	}
	if title := strings.TrimSpace(in.Subject); title != "" {
		return title
	}
	return strings.TrimSpace(in.Purpose)
}

func collabPersonInviteSourceMatches(src *collabPersonSource, req *person.Request, in personPlaytestInvite, title string) bool {
	return src != nil && req != nil && req.ID == src.RequestID && req.PersonID == in.Scope.PersonID &&
		req.TaskBinding == in.Scope.Task && req.Build == in.Scope.Build && req.Role == in.Scope.Role &&
		src.WorkspaceID == in.WorkspaceID && src.ProjectRef == in.Scope.Task.ProjectID &&
		src.RunID == in.Scope.RunID && src.CandidateID == in.CandidateID && src.BuildKind == in.BuildKind &&
		src.TaskRevision == in.RequestRevision && src.SpecRevision == in.SpecRevision && src.Title == title &&
		src.AuthorizationGeneration == in.Scope.AuthorizationGeneration
}

// applyPersonPlaytestInvite 是受信邀请入口：先核对当前能力与实物，再绑定作用域与请求来源。
// 同号重放只按原请求核对，不会借重放回退冻结代次或绕过撤权、改版与证据要求冲突。
func applyPersonPlaytestInvite(current json.RawMessage, in personPlaytestInvite) (json.RawMessage, person.Result, error) {
	fail := func(err error) (json.RawMessage, person.Result, error) {
		return current, person.Result{}, err
	}
	if err := validatePersonActionScope(in.Scope, in.Now); err != nil {
		return fail(err)
	}
	title := collabPersonInviteTitle(in)
	if !validCollabPersonID(in.WorkspaceID) || !validCollabPersonID(in.CandidateID) ||
		!validCollabPersonBuildKind(in.BuildKind) || !validCollabPersonID(in.RequestID) ||
		in.RequestRevision == 0 || in.SpecRevision == 0 || in.TTL <= 0 || in.TTL > person.MaxRequestTTL ||
		!validCollabPersonText(title) || strings.TrimSpace(title) == "" {
		return fail(fmt.Errorf("%w: %w: invite fields", errCollabPersonScope, person.ErrInvalid))
	}
	st, _, err := loadCollabPersonState(current, in.Scope.Task.SpaceID)
	if err != nil {
		return fail(err)
	}
	g, ok := collabPersonGrant(&st.Space, in.Scope.PersonID, in.Scope.Task.ProjectID, in.Scope.Role)
	if !ok {
		return fail(fmt.Errorf("%w: %s in %s", person.ErrNoCapability, in.Scope.Role, in.Scope.Task.ProjectID))
	}
	if g.RevokedAt != nil || !slices.Contains(g.Kinds, person.KindPlaytest) {
		return fail(fmt.Errorf("%w: %s", person.ErrRevoked, in.Scope.PersonID))
	}
	inv := person.Invite{
		RequestID: in.RequestID, Role: in.Scope.Role, Kind: person.KindPlaytest,
		Subject: in.Subject, Purpose: in.Purpose, Build: in.Scope.Build,
		Required: slices.Clone(in.Required), TTL: in.TTL,
	}
	if existing := collabPersonInvited(&st.Space, in.RequestID); existing != nil {
		res, _, err := st.Space.Invite(inv, in.Scope.Task, in.Now)
		if err != nil {
			return fail(err)
		}
		canonical := collabPersonFindRequest(&st.Space, res.RequestID)
		src := collabPersonFindSource(st, res.RequestID)
		if canonical == nil || src == nil || !collabPersonInviteSourceMatches(src, canonical, in, title) {
			return fail(fmt.Errorf("%w: %s", person.ErrConflict, in.RequestID))
		}
		return current, res, nil
	}
	if err := st.Space.Freeze(in.Scope.Task, in.Scope.Build, in.Now); err != nil {
		return fail(err)
	}
	res, created, err := st.Space.Invite(inv, in.Scope.Task, in.Now)
	if err != nil {
		return fail(err)
	}
	canonical := collabPersonFindRequest(&st.Space, res.RequestID)
	src := collabPersonFindSource(st, res.RequestID)
	if !created {
		if canonical == nil || src == nil || !collabPersonInviteSourceMatches(src, canonical, in, title) {
			return fail(fmt.Errorf("%w: %s", person.ErrConflict, in.RequestID))
		}
		next, err := saveCollabPersonState(current, st)
		if err != nil {
			return fail(err)
		}
		return next, res, nil
	}
	if canonical == nil || src != nil {
		return fail(fmt.Errorf("%w: invite state", errCollabPersonCorrupt))
	}
	st.Sources = append(st.Sources, collabPersonSource{
		RequestID: res.RequestID, WorkspaceID: in.WorkspaceID, ProjectRef: in.Scope.Task.ProjectID,
		RunID: in.Scope.RunID, CandidateID: in.CandidateID, BuildKind: in.BuildKind,
		TaskRevision: in.RequestRevision, SpecRevision: in.SpecRevision, Title: title,
		AuthorizationGeneration: in.Scope.AuthorizationGeneration, VerifiedAt: in.Now.UTC(),
	})
	next, err := saveCollabPersonState(current, st)
	if err != nil {
		return fail(err)
	}
	return next, res, nil
}
