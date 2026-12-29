package backend

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/collab/channel"
	"teda/internal/collab/ledger"
	"teda/internal/collab/person"
	"teda/internal/personverify"
)

// personAccessPurposeRead 是阶段一唯一允许的本人用途。
const (
	personAccessPurposeRead = "person_items.read"
	personVerifyConfigName  = "personverify.json"
)

var (
	errPersonAccessDenied = errors.New("person access denied")
	errPersonNotReady     = errors.New("person site not ready")
)

// personAccessEntry 是受信宿主写入 person_access 的预登记。浏览器不能创建或修改它。
type personAccessEntry struct {
	PersonID        string     `json:"person_id"`
	UserHandle      string     `json:"user_handle"`
	CredentialID    string     `json:"credential_id"`
	PublicKey       string     `json:"public_key"`
	AAGUID          string     `json:"aaguid,omitempty"`
	SignCount       uint32     `json:"sign_count,omitempty"`
	AttestationType string     `json:"attestation_type,omitempty"`
	Transports      []string   `json:"transports,omitempty"`
	BackupEligible  bool       `json:"backup_eligible,omitempty"`
	BackupState     bool       `json:"backup_state,omitempty"`
	WorkspaceID     string     `json:"workspace_id"`
	SpaceID         string     `json:"space_id"`
	ProjectRef      string     `json:"project_ref"`
	Role            string     `json:"role"`
	RoleRevision    uint64     `json:"role_revision"`
	EntryID         string     `json:"entry_id"`
	EntryGeneration uint64     `json:"entry_generation"`
	AuthGeneration  uint64     `json:"auth_generation"`
	ExpiresAt       time.Time  `json:"expires_at"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
	// ChannelBinding 与 VerifyConfig 只由受信预登记写入，浏览器不能提供或修改。
	ChannelBinding *channel.BindingRef `json:"channel_binding,omitempty"`
	VerifyConfig   string              `json:"verify_config,omitempty"`
}

type personAccessLedger struct {
	Version int                 `json:"version"`
	Entries []personAccessEntry `json:"entries"`
}

func (e personAccessEntry) active(now time.Time) bool {
	return e.RevokedAt == nil && e.ExpiresAt.After(now)
}

func decodeB64URL(v string) ([]byte, error) {
	if strings.TrimSpace(v) == "" || strings.TrimSpace(v) != v {
		return nil, errPersonAccessDenied
	}
	return base64.RawURLEncoding.DecodeString(v)
}

func encodeB64URL(v []byte) string { return base64.RawURLEncoding.EncodeToString(v) }

func validPersonID(v string) bool {
	if v == "" || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case i > 0 && (c == '.' || c == '_' || c == ':' || c == '-'):
		default:
			return false
		}
	}
	return true
}

func validatePersonAccessLedger(l *personAccessLedger) error {
	if l == nil || l.Version != 1 || len(l.Entries) > 256 {
		return errPersonAccessDenied
	}
	creds := map[string]bool{}
	gens := map[string]map[uint64]bool{}
	handles := map[string]string{}
	for _, e := range l.Entries {
		if !validPersonID(e.PersonID) || !validPersonID(e.Role) || !validPersonID(e.ProjectRef) ||
			!validPersonID(e.WorkspaceID) || !validPersonID(e.SpaceID) || !validPersonID(e.EntryID) ||
			e.RoleRevision == 0 || e.EntryGeneration == 0 || e.AuthGeneration == 0 || e.ExpiresAt.IsZero() {
			return errPersonAccessDenied
		}
		rawID, err := decodeB64URL(e.CredentialID)
		if err != nil || len(rawID) == 0 || len(rawID) > 1023 {
			return errPersonAccessDenied
		}
		pub, err := decodeB64URL(e.PublicKey)
		if err != nil || len(pub) == 0 || len(pub) > 4096 {
			return errPersonAccessDenied
		}
		uh, err := decodeB64URL(e.UserHandle)
		if err != nil || len(uh) == 0 || len(uh) > 64 {
			return errPersonAccessDenied
		}
		if creds[e.CredentialID] {
			return errPersonAccessDenied
		}
		creds[e.CredentialID] = true
		if prev, ok := handles[e.UserHandle]; ok && prev != e.PersonID {
			return errPersonAccessDenied
		}
		handles[e.UserHandle] = e.PersonID
		if gens[e.EntryID] == nil {
			gens[e.EntryID] = map[uint64]bool{}
		}
		if gens[e.EntryID][e.EntryGeneration] {
			return errPersonAccessDenied
		}
		gens[e.EntryID][e.EntryGeneration] = true
		if e.ChannelBinding != nil {
			b := e.ChannelBinding
			if b.SpaceID != e.SpaceID || b.Generation == 0 ||
				strings.TrimSpace(b.Entry.Instance) == "" || strings.TrimSpace(b.Entry.Account) == "" {
				return errPersonAccessDenied
			}
		}
		if e.VerifyConfig != "" && !validPersonVerifyConfigRef(e.VerifyConfig) {
			return errPersonAccessDenied
		}
	}
	return nil
}

// validPersonVerifyConfigRef 只接受受信宿主私有目录中的固定文件名，拒绝客户端路径。
func validPersonVerifyConfigRef(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && filepath.Base(path) == personVerifyConfigName
}

func decodePersonAccess(raw json.RawMessage) (*personAccessLedger, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errPersonAccessDenied
	}
	var out personAccessLedger
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return nil, errPersonAccessDenied
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errPersonAccessDenied
	}
	if err := validatePersonAccessLedger(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func roleConfigured(cfg collabConfig, role string, revision uint64) bool {
	for _, r := range cfg.Roles {
		if r.RoleID == role && r.Revision == revision {
			return true
		}
	}
	return false
}

// personLedgerDir 与 reconcileCollabPool 使用同一空间账本目录，不另建第二业务账本。
func personLedgerDir(collabConfigPath, spaceID string) string {
	return filepath.Join(filepath.Dir(collabConfigPath), collabLedgerDirName, spaceID)
}

// readPersonLedger 只读既有账本；缺失、关闭或失权时拒绝，不创建目录或数据库。
func readPersonLedger(ctx context.Context, collabConfigPath, spaceID string) (json.RawMessage, error) {
	store, err := ledger.ReadExisting(personLedgerDir(collabConfigPath, spaceID), spaceID)
	if err != nil {
		return nil, errPersonNotReady
	}
	defer store.Close()
	raw, err := store.View(ctx)
	if err != nil {
		return nil, errPersonNotReady
	}
	return raw, nil
}

// PreRegisterPersonAccess 是受信宿主私有管理函数：在绑定空间的账本内合并 person_access。
// 它不注册任何网络入口，未知同级键通过 mergeCollabSnapshot 原样保留。
type PersonAccessRegistration struct {
	PersonID        string
	UserHandle      []byte
	CredentialID    []byte
	PublicKey       []byte
	AAGUID          []byte
	SignCount       uint32
	AttestationType string
	Transports      []string
	BackupEligible  bool
	BackupState     bool
	EntryID         string
	Role            string
	RoleRevision    uint64
	EntryGeneration uint64
	ExpiresAt       time.Time
	// ChannelBinding 与 VerifyConfig 是受信宿主可选提供的只读投影授权输入。
	ChannelBinding *channel.BindingRef
	VerifyConfig   string
}

func PreRegisterPersonAccess(ctx context.Context, collabConfigPath string, reg PersonAccessRegistration) error {
	if !filepath.IsAbs(collabConfigPath) || checkCollabPrivateDir(filepath.Dir(collabConfigPath)) != nil {
		return errPersonAccessDenied
	}
	cfg, err := readCollabConfigFile(collabConfigPath)
	if err != nil || !cfg.Enabled || cfg.SpaceID == "" || cfg.WorkspaceID == "" || cfg.ProjectRef == "" || cfg.Generation == 0 {
		return errPersonAccessDenied
	}
	if !roleConfigured(cfg, reg.Role, reg.RoleRevision) || reg.EntryGeneration == 0 || len(reg.UserHandle) == 0 ||
		len(reg.CredentialID) == 0 || len(reg.PublicKey) == 0 || !reg.ExpiresAt.After(time.Now()) {
		return errPersonAccessDenied
	}
	if reg.ChannelBinding != nil {
		b := reg.ChannelBinding
		if b.SpaceID != cfg.SpaceID || b.Generation == 0 ||
			strings.TrimSpace(b.Entry.Instance) == "" || strings.TrimSpace(b.Entry.Account) == "" {
			return errPersonAccessDenied
		}
	}
	if reg.VerifyConfig != "" {
		if !validPersonVerifyConfigRef(reg.VerifyConfig) || checkCollabPrivateDir(filepath.Dir(reg.VerifyConfig)) != nil {
			return errPersonAccessDenied
		}
	}
	now := time.Now().UTC()
	dir := personLedgerDir(collabConfigPath, cfg.SpaceID)
	store, err := ledger.Open(dir, cfg.SpaceID)
	if err != nil {
		return errPersonAccessDenied
	}
	defer store.Close()
	return store.Update(ctx, func(current json.RawMessage) (json.RawMessage, error) {
		var pl personAccessLedger
		if raw := snapshotField(current, "person_access"); len(raw) > 0 {
			parsed, err := decodePersonAccess(raw)
			if err != nil {
				return nil, err
			}
			pl = *parsed
		} else {
			pl = personAccessLedger{Version: 1}
		}
		var channelBinding *channel.BindingRef
		if reg.ChannelBinding != nil {
			b := *reg.ChannelBinding
			channelBinding = &b
		}
		entry := personAccessEntry{
			PersonID: reg.PersonID, UserHandle: encodeB64URL(reg.UserHandle),
			CredentialID: encodeB64URL(reg.CredentialID), PublicKey: encodeB64URL(reg.PublicKey),
			AAGUID: encodeB64URL(reg.AAGUID), SignCount: reg.SignCount, AttestationType: reg.AttestationType,
			Transports: append([]string(nil), reg.Transports...), BackupEligible: reg.BackupEligible, BackupState: reg.BackupState,
			WorkspaceID: cfg.WorkspaceID, SpaceID: cfg.SpaceID, ProjectRef: cfg.ProjectRef,
			Role: reg.Role, RoleRevision: reg.RoleRevision, EntryID: reg.EntryID,
			EntryGeneration: reg.EntryGeneration, AuthGeneration: cfg.Generation, ExpiresAt: reg.ExpiresAt.UTC(),
			ChannelBinding: channelBinding, VerifyConfig: reg.VerifyConfig,
		}
		for _, old := range pl.Entries {
			if old.CredentialID == entry.CredentialID || old.CredentialID == encodeB64URL(reg.CredentialID) {
				return nil, errPersonAccessDenied
			}
			if old.UserHandle == entry.UserHandle && old.PersonID != entry.PersonID {
				return nil, errPersonAccessDenied
			}
			if old.EntryID == entry.EntryID && reg.EntryGeneration <= old.EntryGeneration {
				return nil, errPersonAccessDenied
			}
		}
		for i := range pl.Entries {
			if pl.Entries[i].EntryID == entry.EntryID && pl.Entries[i].RevokedAt == nil {
				at := now
				pl.Entries[i].RevokedAt = &at
			}
		}
		pl.Entries = append(pl.Entries, entry)
		if err := validatePersonAccessLedger(&pl); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(pl)
		if err != nil {
			return nil, err
		}
		return mergeCollabSnapshot(current, "person_access", raw)
	})
}

func RevokePersonAccess(ctx context.Context, collabConfigPath, entryID string) error {
	cfg, err := readCollabConfigFile(collabConfigPath)
	if err != nil || !cfg.Enabled || cfg.SpaceID == "" || !filepath.IsAbs(collabConfigPath) {
		return errPersonAccessDenied
	}
	store, err := ledger.Open(personLedgerDir(collabConfigPath, cfg.SpaceID), cfg.SpaceID)
	if err != nil {
		return errPersonAccessDenied
	}
	defer store.Close()
	now := time.Now().UTC()
	return store.Update(ctx, func(current json.RawMessage) (json.RawMessage, error) {
		parsed, err := decodePersonAccess(snapshotField(current, "person_access"))
		if err != nil {
			return nil, err
		}
		found := false
		for i := range parsed.Entries {
			if parsed.Entries[i].EntryID == entryID && parsed.Entries[i].RevokedAt == nil {
				at := now
				parsed.Entries[i].RevokedAt = &at
				found = true
			}
		}
		if !found {
			return nil, errPersonAccessDenied
		}
		raw, err := json.Marshal(parsed)
		if err != nil {
			return nil, err
		}
		return mergeCollabSnapshot(current, "person_access", raw)
	})
}

func snapshotField(current json.RawMessage, key string) json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(current, &fields); err != nil || fields == nil {
		return nil
	}
	return fields[key]
}

// verifiedPerson 是本人站点通过 WebAuthn 后形成的私有活会话标识；不序列化、不跨实例。
type verifiedPerson struct {
	tokenHash [32]byte
}

type personScope struct {
	WorkspaceID, SpaceID, ProjectRef, PersonID    string
	Role, Purpose, EntryID                        string
	RoleRevision, AuthGeneration, EntryGeneration uint64
}

type personItemRef struct {
	TaskID, RequestRef string
}

type personItem struct {
	TaskID, RequestRef            string
	GoalID                        string
	GoalRevision, RequestRevision uint64
	Title, Status                 string
	ExpiresAt                     time.Time
	Reminder                      string
	Verification                  *personItemVerification
	// Artifact 只由 T305 待办投影在实物核对通过后给出；T314 独立卡没有实物，保持为空。
	Artifact *playtestPersonArtifact
}

// personItemVerification 是原验证引擎返回的脱敏只读状态，不含绑定细节或服务响应。
type personItemVerification struct {
	RequestRef  string
	ServiceName string
	Method      string
	Purpose     string
	Status      string
	ExpiresAt   time.Time
}

// resolvePerson 从活会话和当前账本、受管后台配置与当前规则解析本人只读范围。
func (s *Service) resolvePerson(ctx context.Context, identity verifiedPerson, purpose string) (personScope, error) {
	if purpose != personAccessPurposeRead {
		return personScope{}, errPersonAccessDenied
	}
	rt := personRuntimeFor(s)
	rt.mu.Lock()
	sess := rt.sessions[identity.tokenHash]
	if sess != nil && !time.Now().Before(sess.expiresAt) {
		delete(rt.sessions, identity.tokenHash)
		sess = nil
	}
	var cp *personSession
	if sess != nil {
		c := *sess
		cp = &c
	}
	rt.mu.Unlock()
	if cp == nil {
		return personScope{}, errPersonAccessDenied
	}
	return s.resolveSessionScope(ctx, cp, purpose)
}

func (s *Service) resolveSessionScope(ctx context.Context, sess *personSession, purpose string) (personScope, error) {
	if sess == nil || purpose != personAccessPurposeRead {
		return personScope{}, errPersonAccessDenied
	}
	now := time.Now()
	if !now.Before(sess.expiresAt) || sess.instanceID != s.instanceID {
		return personScope{}, errPersonAccessDenied
	}
	cfg, err := loadCollabConfig(s.cfg.CollabConfigPath)
	if err != nil {
		return personScope{}, errPersonAccessDenied
	}
	if err := validateCollabConfig(cfg, now); err != nil {
		return personScope{}, errPersonAccessDenied
	}
	project := s.collabProject(cfg.ProjectRef)
	if project == nil || cfg.WorkspaceID != s.boardWorkspaceID() || !cfg.ExpiresAt.After(now) {
		return personScope{}, errPersonAccessDenied
	}
	if sess.workspaceID != cfg.WorkspaceID || sess.spaceID != cfg.SpaceID || sess.projectRef != cfg.ProjectRef ||
		sess.authGeneration != cfg.Generation || sess.roleRevision == 0 {
		return personScope{}, errPersonAccessDenied
	}
	raw, err := readPersonLedger(ctx, s.cfg.CollabConfigPath, cfg.SpaceID)
	if err != nil {
		return personScope{}, errPersonAccessDenied
	}
	pl, err := decodePersonAccess(snapshotField(raw, "person_access"))
	if err != nil {
		return personScope{}, errPersonAccessDenied
	}
	var entry *personAccessEntry
	for i := range pl.Entries {
		e := &pl.Entries[i]
		if e.CredentialID == sess.credentialID && e.PersonID == sess.personID &&
			e.EntryID == sess.entryID && e.EntryGeneration == sess.entryGeneration &&
			e.AuthGeneration == cfg.Generation && e.WorkspaceID == cfg.WorkspaceID &&
			e.SpaceID == cfg.SpaceID && e.ProjectRef == cfg.ProjectRef &&
			e.Role == sess.role && e.RoleRevision == sess.roleRevision &&
			e.active(now) && roleConfigured(cfg, e.Role, e.RoleRevision) {
			if entry != nil {
				return personScope{}, errPersonAccessDenied
			}
			entry = e
		}
	}
	if entry == nil {
		return personScope{}, errPersonAccessDenied
	}
	return personScope{
		WorkspaceID: cfg.WorkspaceID, SpaceID: cfg.SpaceID, ProjectRef: cfg.ProjectRef,
		PersonID: entry.PersonID, Role: entry.Role, Purpose: purpose, EntryID: entry.EntryID,
		RoleRevision: entry.RoleRevision, AuthGeneration: cfg.Generation, EntryGeneration: entry.EntryGeneration,
	}, nil
}

func (s *Service) validateScopeStillLive(ctx context.Context, scope personScope, now time.Time) (json.RawMessage, *ledger.Store, *collabConfig, *personAccessEntry, error) {
	if scope.Purpose != personAccessPurposeRead || scope.WorkspaceID == "" || scope.SpaceID == "" ||
		scope.ProjectRef == "" || scope.PersonID == "" || scope.Role == "" || scope.EntryID == "" ||
		scope.RoleRevision == 0 || scope.AuthGeneration == 0 || scope.EntryGeneration == 0 {
		return nil, nil, nil, nil, errPersonAccessDenied
	}
	cfg, err := loadCollabConfig(s.cfg.CollabConfigPath)
	if err != nil {
		return nil, nil, nil, nil, errPersonAccessDenied
	}
	if err := validateCollabConfig(cfg, now); err != nil {
		return nil, nil, nil, nil, errPersonAccessDenied
	}
	if cfg.WorkspaceID != s.boardWorkspaceID() || cfg.WorkspaceID != scope.WorkspaceID ||
		cfg.SpaceID != scope.SpaceID || cfg.ProjectRef != scope.ProjectRef ||
		cfg.Generation != scope.AuthGeneration || !cfg.ExpiresAt.After(now) ||
		s.collabProject(cfg.ProjectRef) == nil || !roleConfigured(cfg, scope.Role, scope.RoleRevision) {
		return nil, nil, nil, nil, errPersonAccessDenied
	}
	store, err := ledger.ReadExisting(personLedgerDir(s.cfg.CollabConfigPath, cfg.SpaceID), cfg.SpaceID)
	if err != nil {
		return nil, nil, nil, nil, errPersonAccessDenied
	}
	deny := func() (json.RawMessage, *ledger.Store, *collabConfig, *personAccessEntry, error) {
		_ = store.Close()
		return nil, nil, nil, nil, errPersonAccessDenied
	}
	raw, err := store.View(ctx)
	if err != nil {
		return deny()
	}
	pl, err := decodePersonAccess(snapshotField(raw, "person_access"))
	if err != nil {
		return deny()
	}
	var entry *personAccessEntry
	for i := range pl.Entries {
		e := &pl.Entries[i]
		if e.PersonID == scope.PersonID && e.EntryID == scope.EntryID &&
			e.EntryGeneration == scope.EntryGeneration && e.Role == scope.Role &&
			e.RoleRevision == scope.RoleRevision && e.AuthGeneration == scope.AuthGeneration &&
			e.WorkspaceID == scope.WorkspaceID && e.SpaceID == scope.SpaceID &&
			e.ProjectRef == scope.ProjectRef && e.active(now) {
			if entry != nil {
				return deny()
			}
			entry = e
		}
	}
	if entry == nil {
		return deny()
	}
	return raw, store, &cfg, entry, nil
}

type personVerifySourceKey struct {
	TaskID, RunID, CandidateID, BuildKind, ArtifactID, ArtifactDigest string
	RequestRevision                                                   uint64
}

type personVerifySource struct {
	Task         person.TaskBinding
	SpecRevision uint64
}

// personVerifySources 只解析一次账本快照，供回调核对同一请求锁定的 source 规格修订与原 TaskBinding。
func personVerifySources(raw json.RawMessage, scope personScope) map[personVerifySourceKey]personVerifySource {
	st, _, err := loadCollabPersonState(raw, scope.SpaceID)
	if err != nil {
		return nil
	}
	out := map[personVerifySourceKey]personVerifySource{}
	for i := range st.Space.Requests {
		r := &st.Space.Requests[i]
		if r.PersonID != scope.PersonID || r.Role != scope.Role || r.ProjectID != scope.ProjectRef || r.SpaceID != scope.SpaceID {
			continue
		}
		src := collabPersonFindSource(st, r.ID)
		if src == nil {
			continue
		}
		k := personVerifySourceKey{
			TaskID: r.TaskID, RunID: src.RunID, CandidateID: src.CandidateID, BuildKind: src.BuildKind,
			ArtifactID: r.Build.ID, ArtifactDigest: r.Build.Digest, RequestRevision: src.TaskRevision,
		}
		v := personVerifySource{Task: r.TaskBinding, SpecRevision: src.SpecRevision}
		if prev, ok := out[k]; ok {
			if prev != v {
				out[k] = personVerifySource{}
			}
			continue
		}
		out[k] = v
	}
	return out
}

// personVerifyCurrent 用宿主现有实物解析核对当前任务、运行、候选、请求修订、同版摘要、规格修订与原 TaskBinding。
func (s *Service) personVerifyCurrent(ctx context.Context, scope personScope, sources map[personVerifySourceKey]personVerifySource) func(taskID, runID, candidateID string, requestRevision uint64, buildKind string, build person.Artifact) bool {
	return func(taskID, runID, candidateID string, requestRevision uint64, buildKind string, build person.Artifact) bool {
		artifact, err := s.resolveLocalPlaytestArtifact(ctx, taskID, runID, candidateID, buildKind)
		if err != nil {
			return false
		}
		src, ok := sources[personVerifySourceKey{
			TaskID: taskID, RunID: runID, CandidateID: candidateID, BuildKind: buildKind,
			ArtifactID: build.ID, ArtifactDigest: build.Digest, RequestRevision: requestRevision,
		}]
		if !ok || src.SpecRevision == 0 {
			return false
		}
		return artifact.WorkspaceID == scope.WorkspaceID &&
			artifact.ProjectRef == scope.ProjectRef &&
			artifact.Task.ProjectID == scope.ProjectRef &&
			artifact.Task.TaskID == taskID &&
			artifact.Task.GoalID == src.Task.GoalID &&
			artifact.Task.GoalRevision == src.Task.GoalRevision &&
			artifact.Task.GoalRevision > 0 &&
			artifact.GoalSpecRevision == src.SpecRevision &&
			artifact.RunID == runID &&
			artifact.CandidateID == candidateID &&
			artifact.RequestRevision == requestRevision &&
			artifact.BuildKind == buildKind &&
			artifact.Build == build
	}
}

type personVerifyState struct {
	Host       personverify.HostConfig
	Projection personverify.Projection
}

func personVerifyHostMatches(h personverify.HostConfig, scope personScope, now time.Time) bool {
	b := h.Binding
	if b.Revoked || b.WorkspaceID != scope.WorkspaceID || b.SpaceID != scope.SpaceID ||
		b.ProjectID != scope.ProjectRef || b.PersonID != scope.PersonID ||
		b.Role != scope.Role || b.RoleRevision != scope.RoleRevision ||
		b.AuthGeneration != scope.AuthGeneration || b.GoalID == "" || b.TaskID == "" ||
		b.GoalRevision == 0 || b.RequestRef == "" {
		return false
	}
	if !b.ExpiresAt.IsZero() && !now.Before(b.ExpiresAt) {
		return false
	}
	return h.Service.Purpose == b.Purpose && h.Service.Method == b.Method
}

// loadPersonVerifyState 用原服务自己的 RequestRef 调只读投影；配置缺失、失配、撤权或过期时保持隐藏。
func (s *Service) loadPersonVerifyState(ctx context.Context, store *ledger.Store, configPath string, scope personScope, now time.Time) (personVerifyState, bool) {
	if store == nil || !validPersonVerifyConfigRef(configPath) || checkCollabPrivateDir(filepath.Dir(configPath)) != nil {
		return personVerifyState{}, false
	}
	auth := &personverify.FileAuthority{Path: configPath, Clock: func() time.Time { return now }}
	h, ok := auth.Current()
	if !ok || !personVerifyHostMatches(h, scope, now) {
		return personVerifyState{}, false
	}
	engine, err := personverify.New(store, auth)
	if err != nil {
		return personVerifyState{}, false
	}
	b := h.Binding
	proj, ok := engine.Project(ctx, personverify.PersonScope{
		PersonID: scope.PersonID, GoalID: b.GoalID, GoalRevision: b.GoalRevision, TaskID: b.TaskID,
	}, b.RequestRef, now)
	if !ok {
		return personVerifyState{}, false
	}
	// 再次读取当前宿主，避免检查与投影之间权威文件变化：完整原绑定与登记服务都须一致，而非只对三个 ID。
	current, ok := auth.Current()
	if !ok || !personVerifyHostMatches(current, scope, now) || !personverify.SameHostConfig(h, current) {
		return personVerifyState{}, false
	}
	if proj.RequestRef != b.RequestRef || proj.GoalID != b.GoalID || proj.GoalRevision != b.GoalRevision ||
		proj.TaskID != b.TaskID || proj.Status == personverify.StatusExpired || !now.Before(proj.ExpiresAt) {
		return personVerifyState{}, false
	}
	return personVerifyState{Host: h, Projection: proj}, true
}

func personVerifyCard(vs personVerifyState) *personItemVerification {
	p := vs.Projection
	return &personItemVerification{
		RequestRef: p.RequestRef, ServiceName: p.ServiceName, Method: p.Method,
		Purpose: p.Purpose, Status: p.Status, ExpiresAt: p.ExpiresAt,
	}
}

// personVerifyAuthorityCurrent 以现行 TaskLink 与 Goal.SpecRevision 核对权威任务/目标修订；
// T305 附带验证与 T314 独立卡共用同一次结果。
func (s *Service) personVerifyAuthorityCurrent(ctx context.Context, b personverify.Binding, scope personScope) (string, uint64, bool) {
	if b.ProjectID != scope.ProjectRef || s.collabProject(b.ProjectID) == nil || s.tasks == nil {
		return "", 0, false
	}
	view, prob := s.tasks.loadTask(ctx, b.TaskID)
	if prob != nil {
		return "", 0, false
	}
	ws := s.tasks.workspaceForRoot(view.SourceRoot)
	if ws == nil || ws.Ref != b.ProjectID || codingTaskGoalID(view) != b.GoalID {
		return "", 0, false
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return "", 0, false
	}
	g, err := st.GetGoal(b.GoalID)
	if err != nil || !isCodingSuiteBound(g) {
		return "", 0, false
	}
	link, ok := g.ActiveTaskLink()
	if !ok || link.TaskID != b.TaskID || g.SpecRevision == 0 || link.SpecRevision == 0 || link.SpecRevision != g.SpecRevision {
		return "", 0, false
	}
	// 宿主登记的现任委托事实须与当前目标簿一致：现任链接修订、规格修订及 Agent/调用标识任一失效即隐藏旧卡。
	if b.TaskLinkGoalRevision != link.GoalRevision || b.SpecRevision != g.SpecRevision ||
		b.Agent != link.Agent || b.InvocationID != link.InvocationID {
		return "", 0, false
	}
	boundRev, boundSpecRev, parsed := parseCodingGoalRevision(codingTaskGoalRevision(view))
	if !parsed || boundRev == 0 || boundRev > link.GoalRevision || boundRev > g.Revision {
		return "", 0, false
	}
	if boundSpecRev == 0 || boundSpecRev != g.SpecRevision {
		return "", 0, false
	}
	if b.GoalRevision > link.GoalRevision || b.GoalRevision > g.Revision || b.GoalRevision != boundRev {
		return "", 0, false
	}
	title := strings.TrimSpace(g.Title)
	if title == "" || !validCollabPersonText(title) {
		return "", 0, false
	}
	return title, uint64(view.Revision), true
}

func (s *Service) projectPersonItems(ctx context.Context, raw json.RawMessage, store *ledger.Store, scope personScope, entry personAccessEntry, now time.Time) ([]personItem, error) {
	readScope := playtestPersonReadScope{
		WorkspaceID: scope.WorkspaceID, SpaceID: scope.SpaceID, ProjectRef: scope.ProjectRef,
		PersonID: scope.PersonID, Role: scope.Role, AuthGeneration: scope.AuthGeneration,
		VerifyCurrent: s.personVerifyCurrent(ctx, scope, personVerifySources(raw, scope)),
	}
	items, err := projectPlaytestPersonItems(raw, readScope, now)
	if err != nil {
		return nil, errPersonAccessDenied
	}
	var vs personVerifyState
	verifyOK := false
	// 现任委托只核对一次：T305 附带验证与 T314 独立卡共用同一结果，委托已变化时不再向旧卡附验证。
	authorityTitle, authorityRequestRevision, authorityOK := "", uint64(0), false
	if entry.VerifyConfig != "" {
		vs, verifyOK = s.loadPersonVerifyState(ctx, store, entry.VerifyConfig, scope, now)
	}
	if verifyOK {
		authorityTitle, authorityRequestRevision, authorityOK = s.personVerifyAuthorityCurrent(ctx, vs.Host.Binding, scope)
	}
	t305Tasks := map[string]bool{}
	out := make([]personItem, 0, len(items))
	for _, it := range items {
		t305Tasks[it.TaskID] = true
		item := personItem{
			TaskID: it.TaskID, RequestRef: it.RequestRef, GoalID: it.GoalID,
			GoalRevision: it.GoalRevision, RequestRevision: it.RequestRevision,
			Title: it.Title, Status: string(it.Status), ExpiresAt: it.ExpiresAt,
			Artifact: it.Artifact,
		}
		if entry.ChannelBinding != nil {
			reminder, ok, err := projectChannelReminder(raw, channelLedgerAccess{
				PersonID:     scope.PersonID,
				Binding:      *entry.ChannelBinding,
				Scope:        channel.Scope{ProjectID: scope.ProjectRef, Role: scope.Role},
				Task:         person.TaskBinding{SpaceID: scope.SpaceID, ProjectID: scope.ProjectRef, GoalID: it.GoalID, GoalRevision: it.GoalRevision, TaskID: it.TaskID},
				RequestID:    it.RequestRef,
				RequestState: it.Status,
			})
			if err == nil && ok && reminder.RequestID == it.RequestRef {
				item.Reminder = reminder.Text
			}
		}
		if verifyOK && authorityOK {
			b := vs.Host.Binding
			p := vs.Projection
			if b.GoalID == item.GoalID && b.GoalRevision == item.GoalRevision && b.TaskID == item.TaskID &&
				p.GoalID == item.GoalID && p.GoalRevision == item.GoalRevision && p.TaskID == item.TaskID {
				item.Verification = personVerifyCard(vs)
			}
		}
		out = append(out, item)
	}
	// T314 独立待办：仅当同一任务没有 T305 待办，且现行 TaskLink 与 Goal.SpecRevision 能完成权威校核时显示独立只读卡。
	if verifyOK && authorityOK && !t305Tasks[vs.Host.Binding.TaskID] {
		p := vs.Projection
		out = append(out, personItem{
			TaskID: p.TaskID, RequestRef: p.RequestRef, GoalID: p.GoalID,
			GoalRevision: p.GoalRevision, RequestRevision: authorityRequestRevision,
			Title: authorityTitle, Status: p.Status, ExpiresAt: p.ExpiresAt,
			Verification: personVerifyCard(vs),
		})
	}
	return out, nil
}

func (s *Service) listPersonItems(ctx context.Context, scope personScope) ([]personItem, error) {
	now := time.Now()
	raw, store, _, entry, err := s.validateScopeStillLive(ctx, scope, now)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	return s.projectPersonItems(ctx, raw, store, scope, *entry, now)
}

func (s *Service) getPersonItem(ctx context.Context, scope personScope, ref personItemRef) (personItem, bool, error) {
	if ref.TaskID == "" || ref.RequestRef == "" {
		return personItem{}, false, nil
	}
	items, err := s.listPersonItems(ctx, scope)
	if err != nil {
		return personItem{}, false, err
	}
	for _, it := range items {
		if it.TaskID == ref.TaskID && it.RequestRef == ref.RequestRef {
			return it, true, nil
		}
	}
	return personItem{}, false, nil
}
