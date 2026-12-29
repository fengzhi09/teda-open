// Package pool implements the deterministic T303 domain layer for paired
// role instances and task leases. It owns no storage and performs no I/O;
// callers provide trusted bindings, authorization, time and a single
// transaction boundary around state mutations.
//
// Role catalog and permissions:
//   - RegisterTrustedBinding and RegisterRole are trusted host-side
//     configuration entry points. Deployments must not expose them to
//     ordinary runtime callers.
//   - The catalog stores one definition per (space, role id, revision).
//     RegisterRole adds that definition and explicitly grants it only to the
//     project bound to the credentials that called it; it never grants another
//     project. RegisterInstance, QueryRole, ListRoles and AcquireLease require
//     an explicit per-project grant (space, project, role id, revision), never
//     inferring permission from the shared definition or from instances.
//   - ListSpaceRoles is a trusted management query gated by the binding's
//     explicit CanViewSpaceCatalog permission, which defaults to false. It
//     returns only role ids and revisions for the caller's space; ordinary
//     project callers use ListRoles and see only their own granted roles.
//   - Catalog definitions and project grants are independent of host and
//     instance liveness. Heartbeat expiry only affects online counts and
//     executable capacity. Authorization revocation still denies reads and
//     writes, and role revisions are independent catalog entries.
//   - RevokeHost is a trusted host-side management operation that stops one
//     physical host in one space across all of its project bindings. Revoked
//     hosts fail caller and target checks with ErrHostRevoked, cannot be
//     re-registered, and stay revoked across authorization refresh and JSON
//     restore. Existing lease records remain unchanged for reconciliation.
package pool

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"
)

// Mode selects the pairing profile. The zero value is V1.0 single machine.
type Mode string

const (
	ModeV10 Mode = "v1.0"
	ModeV15 Mode = "v1.5"
)

// Config is supplied by the host. Cross-machine pairing is only available
// when the host explicitly selects V1.5 and confirms it.
type Config struct {
	Mode                Mode `json:"mode"`
	CrossMachineEnabled bool `json:"cross_machine_enabled,omitempty"`
}

// HostKind distinguishes role-capable hosts from tool-only hosts.
type HostKind string

const (
	HostKindRoleCapable HostKind = "role_capable"
	HostKindToolsOnly   HostKind = "tools_only"
)

// AccessLevel is the explicit role access granted to a trusted host. The
// zero value denies both reading and execution.
type AccessLevel string

const (
	AccessNone    AccessLevel = ""
	AccessView    AccessLevel = "view"
	AccessExecute AccessLevel = "execute"
)

type (
	SpaceID    string
	ProjectID  string
	HostID     string
	InstanceID string
	RoleID     string
	RequestID  string
	TaskID     string
	LeaseID    string
)

// TrustedBinding is the host-owned registration of a stable space, project
// and physical host. LocalPath is informational only and never an identity.
// CanViewSpaceCatalog is an explicit trusted-management permission that
// defaults to false and gates ListSpaceRoles.
type TrustedBinding struct {
	SpaceID             SpaceID     `json:"space_id"`
	ProjectID           ProjectID   `json:"project_id"`
	HostID              HostID      `json:"host_id"`
	Kind                HostKind    `json:"kind"`
	LocalPath           string      `json:"local_path,omitempty"`
	CrossMachine        bool        `json:"cross_machine,omitempty"`
	Access              AccessLevel `json:"access,omitempty"`
	CanViewSpaceCatalog bool        `json:"can_view_space_catalog,omitempty"`
}

// Grant authorizes a space/project scope at a monotonically increasing
// generation. Validity is half-open: [issued, ExpiresAt).
type Grant struct {
	SpaceID    SpaceID   `json:"space_id"`
	ProjectID  ProjectID `json:"project_id"`
	Generation uint64    `json:"generation"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// Credentials authenticate a host within a space and project.
type Credentials struct {
	SpaceID    SpaceID   `json:"space_id"`
	ProjectID  ProjectID `json:"project_id"`
	HostID     HostID    `json:"host_id"`
	Generation uint64    `json:"generation"`
}

// InstanceCredentials authenticate a specific instance on a host.
type InstanceCredentials struct {
	SpaceID    SpaceID    `json:"space_id"`
	ProjectID  ProjectID  `json:"project_id"`
	HostID     HostID     `json:"host_id"`
	InstanceID InstanceID `json:"instance_id"`
	Generation uint64     `json:"generation"`
}

type RoleRef struct {
	RoleID   RoleID `json:"role_id"`
	Revision uint64 `json:"revision"`
}

type InstanceSpec struct {
	InstanceID InstanceID `json:"instance_id"`
	Roles      []RoleRef  `json:"roles"`
	Capacity   int        `json:"capacity"`
}

type Heartbeat struct {
	Seq uint64        `json:"seq"`
	TTL time.Duration `json:"ttl"`
}

type AcquireRequest struct {
	RequestID  RequestID     `json:"request_id"`
	TaskID     TaskID        `json:"task_id"`
	RoleID     RoleID        `json:"role_id"`
	Revision   uint64        `json:"revision"`
	HostID     HostID        `json:"host_id,omitempty"`
	InstanceID InstanceID    `json:"instance_id,omitempty"`
	TTL        time.Duration `json:"ttl"`
}

// RoleView separates authorization visibility from online instances and
// executable capacity.
type RoleView struct {
	RoleID            RoleID `json:"role_id"`
	Revision          uint64 `json:"revision"`
	Visible           bool   `json:"visible"`
	OnlineInstances   int    `json:"online_instances"`
	AvailableCapacity int    `json:"available_capacity"`
}

// Lease is bound to a request, task, instance and authorization generation.
type Lease struct {
	LeaseID           LeaseID       `json:"lease_id"`
	RequestID         RequestID     `json:"request_id"`
	InitiatorHostID   HostID        `json:"initiator_host_id,omitempty"`
	RequestHostID     HostID        `json:"request_host_id,omitempty"`
	RequestInstanceID InstanceID    `json:"request_instance_id,omitempty"`
	SpaceID           SpaceID       `json:"space_id"`
	ProjectID         ProjectID     `json:"project_id"`
	HostID            HostID        `json:"host_id"`
	InstanceID        InstanceID    `json:"instance_id"`
	RoleID            RoleID        `json:"role_id"`
	Revision          uint64        `json:"revision"`
	TaskID            TaskID        `json:"task_id"`
	Generation        uint64        `json:"generation"`
	TTL               time.Duration `json:"ttl"`
	IssuedAt          time.Time     `json:"issued_at"`
	ExpiresAt         time.Time     `json:"expires_at"`
	ReleasedAt        *time.Time    `json:"released_at,omitempty"`
	Status            string        `json:"status"`
}

const (
	leaseActive   = "active"
	leaseReleased = "released"
)

// Explicit error values. Callers can test them with errors.Is.
var (
	ErrInvalidConfig        = errors.New("pool: invalid config")
	ErrCrossMachineDisabled = errors.New("pool: cross-machine pairing disabled")
	ErrInvalidIdentity      = errors.New("pool: invalid identity")
	ErrInvalidValidity      = errors.New("pool: invalid validity")
	ErrInvalidRequest       = errors.New("pool: invalid request")
	ErrHostNotRegistered    = errors.New("pool: host not registered")
	ErrHostBindingConflict  = errors.New("pool: host binding conflict")
	ErrToolsOnlyHost        = errors.New("pool: tools-only host cannot create roles")
	ErrUnauthorized         = errors.New("pool: unauthorized")
	ErrStaleGeneration      = errors.New("pool: stale authorization generation")
	ErrAuthorizationRevoked = errors.New("pool: authorization revoked")
	ErrAuthorizationExpired = errors.New("pool: authorization expired")
	ErrHostRevoked          = errors.New("pool: host revoked")
	ErrStaleHeartbeat       = errors.New("pool: stale heartbeat sequence")
	ErrRoleNotRegistered    = errors.New("pool: role not registered")
	ErrRoleNotFound         = errors.New("pool: role not found")
	ErrInstanceNotFound     = errors.New("pool: instance not found")
	ErrInstanceConflict     = errors.New("pool: instance conflict")
	ErrHostOffline          = errors.New("pool: host offline")
	ErrInstanceOffline      = errors.New("pool: instance offline")
	ErrNoCapacity           = errors.New("pool: no executable capacity")
	ErrRequestConflict      = errors.New("pool: request conflict")
	ErrTaskAlreadyActive    = errors.New("pool: task already has an active lease")
	ErrLeaseNotFound        = errors.New("pool: lease not found")
	ErrLeaseInactive        = errors.New("pool: lease inactive")
	ErrLeaseExpired         = errors.New("pool: lease expired")
	ErrLeaseReleased        = errors.New("pool: lease released")
)

const stateVersion = 1

type HostState struct {
	SpaceID             SpaceID     `json:"space_id"`
	ProjectID           ProjectID   `json:"project_id"`
	HostID              HostID      `json:"host_id"`
	Kind                HostKind    `json:"kind"`
	LocalPath           string      `json:"local_path,omitempty"`
	CrossMachine        bool        `json:"cross_machine,omitempty"`
	Access              AccessLevel `json:"access,omitempty"`
	CanViewSpaceCatalog bool        `json:"can_view_space_catalog,omitempty"`
	Revoked             bool        `json:"revoked,omitempty"`
	LastHeartbeatSeq    uint64      `json:"last_heartbeat_seq"`
	LastHeartbeatGen    uint64      `json:"last_heartbeat_generation"`
	HeartbeatExpiresAt  time.Time   `json:"heartbeat_expires_at"`
}

type AuthState struct {
	SpaceID    SpaceID   `json:"space_id"`
	ProjectID  ProjectID `json:"project_id"`
	Generation uint64    `json:"generation"`
	ExpiresAt  time.Time `json:"expires_at"`
	Revoked    bool      `json:"revoked"`
	GrantedAt  time.Time `json:"granted_at"`
}

// RoleState is one space-level catalog definition keyed by (space, role id,
// revision). ProjectID is retained only to decode v1 snapshots that stored a
// separate definition per project.
type RoleState struct {
	SpaceID    SpaceID   `json:"space_id"`
	ProjectID  ProjectID `json:"project_id,omitempty"`
	RoleID     RoleID    `json:"role_id"`
	Revision   uint64    `json:"revision"`
	OriginHost HostID    `json:"origin_host"`
}

type InstanceState struct {
	SpaceID            SpaceID    `json:"space_id"`
	ProjectID          ProjectID  `json:"project_id"`
	HostID             HostID     `json:"host_id"`
	InstanceID         InstanceID `json:"instance_id"`
	Roles              []RoleRef  `json:"roles"`
	Capacity           int        `json:"capacity"`
	LastHeartbeatSeq   uint64     `json:"last_heartbeat_seq"`
	LastHeartbeatGen   uint64     `json:"last_heartbeat_generation"`
	HeartbeatExpiresAt time.Time  `json:"heartbeat_expires_at"`
}

// State is the complete JSON-encodable domain state. All map keys are
// collision-free length-prefixed encodings of their composite identities.
type State struct {
	Version    int                       `json:"version"`
	Config     Config                    `json:"config"`
	Hosts      map[string]*HostState     `json:"hosts"`
	Auths      map[string]*AuthState     `json:"auths"`
	Roles      map[string]*RoleState     `json:"roles"`
	RoleGrants map[string]bool           `json:"role_grants"`
	Instances  map[string]*InstanceState `json:"instances"`
	Leases     map[string]*Lease         `json:"leases"`
}

// NewState validates the host configuration and creates empty state.
func NewState(cfg Config) (*State, error) {
	mode := cfg.Mode
	if mode == "" {
		mode = ModeV10
	}
	switch mode {
	case ModeV10:
		if cfg.CrossMachineEnabled {
			return nil, fmt.Errorf("%w: cross-machine flag requires %s", ErrInvalidConfig, ModeV15)
		}
	case ModeV15:
		if !cfg.CrossMachineEnabled {
			return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, ErrCrossMachineDisabled)
		}
	default:
		return nil, fmt.Errorf("%w: unknown mode %q", ErrInvalidConfig, cfg.Mode)
	}
	return &State{
		Version:    stateVersion,
		Config:     Config{Mode: mode, CrossMachineEnabled: cfg.CrossMachineEnabled},
		Hosts:      make(map[string]*HostState),
		Auths:      make(map[string]*AuthState),
		Roles:      make(map[string]*RoleState),
		RoleGrants: make(map[string]bool),
		Instances:  make(map[string]*InstanceState),
		Leases:     make(map[string]*Lease),
	}, nil
}

// RestoreState decodes state produced by json.Marshal and validates its
// envelope. It does not reset generations, heartbeat sequences or leases.
func RestoreState(data []byte) (*State, error) {
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if s.Version != stateVersion {
		return nil, fmt.Errorf("%w: unsupported state version %d", ErrInvalidConfig, s.Version)
	}
	mode := s.Config.Mode
	if mode == "" {
		mode = ModeV10
	}
	if mode == ModeV15 && !s.Config.CrossMachineEnabled {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, ErrCrossMachineDisabled)
	}
	if mode != ModeV10 && mode != ModeV15 {
		return nil, fmt.Errorf("%w: unknown mode %q", ErrInvalidConfig, s.Config.Mode)
	}
	if mode == ModeV10 && s.Config.CrossMachineEnabled {
		return nil, fmt.Errorf("%w: cross-machine flag requires %s", ErrInvalidConfig, ModeV15)
	}
	s.Config.Mode = mode
	if s.Hosts == nil {
		s.Hosts = make(map[string]*HostState)
	}
	if s.Auths == nil {
		s.Auths = make(map[string]*AuthState)
	}
	if s.Roles == nil {
		s.Roles = make(map[string]*RoleState)
	}
	if s.RoleGrants == nil {
		s.RoleGrants = make(map[string]bool)
	}
	if s.Instances == nil {
		s.Instances = make(map[string]*InstanceState)
	}
	if s.Leases == nil {
		s.Leases = make(map[string]*Lease)
	}
	s.migrateLegacyRoles()
	return &s, nil
}

// migrateLegacyRoles converts v1 snapshots that stored one RoleState per
// project into shared (space, role, revision) definitions plus explicit
// grants for exactly the projects present in the snapshot. Duplicate
// definitions merge deterministically, and no project gains permission it
// did not have.
func (s *State) migrateLegacyRoles() {
	defs := make(map[string]*RoleState, len(s.Roles))
	keys := make([]string, 0, len(s.Roles))
	for k := range s.Roles {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := s.Roles[k]
		if r == nil {
			continue
		}
		ck := roleKey(r.SpaceID, r.RoleID, r.Revision)
		if r.ProjectID != "" {
			if _, ok := defs[ck]; !ok {
				defs[ck] = &RoleState{
					SpaceID: r.SpaceID, RoleID: r.RoleID,
					Revision: r.Revision, OriginHost: r.OriginHost,
				}
			}
			s.RoleGrants[roleGrantKey(r.SpaceID, r.ProjectID, r.RoleID, r.Revision)] = true
			continue
		}
		if _, ok := defs[ck]; !ok {
			defs[ck] = r
		}
	}
	s.Roles = defs
}

func (s *State) ready() error {
	if s == nil || s.Version != stateVersion {
		return ErrInvalidConfig
	}
	return nil
}

// encodeKey creates a collision-free map key from arbitrary string parts.
func encodeKey(parts ...string) string {
	out := ""
	for _, p := range parts {
		out += strconv.Itoa(len(p)) + ":" + p
	}
	return out
}

func authKey(space SpaceID, project ProjectID) string {
	return encodeKey("auth", string(space), string(project))
}

func hostKey(space SpaceID, project ProjectID, host HostID) string {
	return encodeKey("host", string(space), string(project), string(host))
}

func roleKey(space SpaceID, role RoleID, rev uint64) string {
	return encodeKey("role", string(space), string(role), strconv.FormatUint(rev, 10))
}

func roleGrantKey(space SpaceID, project ProjectID, role RoleID, rev uint64) string {
	return encodeKey("role-grant", string(space), string(project), string(role), strconv.FormatUint(rev, 10))
}

func instanceKey(space SpaceID, project ProjectID, host HostID, inst InstanceID) string {
	return encodeKey("inst", string(space), string(project), string(host), string(inst))
}

func requestKey(space SpaceID, project ProjectID, req RequestID) string {
	return encodeKey("req", string(space), string(project), string(req))
}

func validText(v string) bool { return v != "" }

// expired implements the half-open validity rule: equal to the expiry
// instant is already expired.
func expired(now, expiresAt time.Time) bool {
	return !now.Before(expiresAt)
}

func normalizeKind(kind HostKind) (HostKind, error) {
	if kind == "" {
		return HostKindRoleCapable, nil
	}
	switch kind {
	case HostKindRoleCapable, HostKindToolsOnly:
		return kind, nil
	default:
		return "", ErrInvalidIdentity
	}
}

func validateAccess(a AccessLevel) error {
	switch a {
	case AccessNone, AccessView, AccessExecute:
		return nil
	default:
		return ErrInvalidIdentity
	}
}

func canView(a AccessLevel) bool {
	return a == AccessView || a == AccessExecute
}

func canExecute(a AccessLevel) bool {
	return a == AccessExecute
}

// RegisterTrustedBinding performs explicit host-side pairing. It is the only
// operation that creates a space/project/host binding; later runtime inputs
// cannot grant themselves visibility or authorization. A zero-value State is
// lazily initialized as V1.0 on the first trusted registration.
func (s *State) RegisterTrustedBinding(now time.Time, b TrustedBinding) error {
	if s == nil {
		return ErrInvalidConfig
	}
	isZero := s.Version == 0
	if isZero {
		if s.Config.Mode != "" || s.Config.CrossMachineEnabled ||
			len(s.Hosts) != 0 || len(s.Auths) != 0 || len(s.Roles) != 0 ||
			len(s.RoleGrants) != 0 || len(s.Instances) != 0 || len(s.Leases) != 0 {
			return ErrInvalidConfig
		}
	} else if err := s.ready(); err != nil {
		return err
	}
	if !validText(string(b.SpaceID)) || !validText(string(b.ProjectID)) || !validText(string(b.HostID)) {
		return ErrInvalidIdentity
	}
	kind, err := normalizeKind(b.Kind)
	if err != nil {
		return err
	}
	if err := validateAccess(b.Access); err != nil {
		return err
	}
	access := b.Access
	mode := s.Config.Mode
	if isZero {
		mode = ModeV10
	}
	if b.CrossMachine && (mode != ModeV15 || !s.Config.CrossMachineEnabled) {
		return ErrCrossMachineDisabled
	}
	// Physical host identity is (space, host id). A second distinct host may
	// only join the same stable space in V1.5 with this explicit cross-machine
	// registration. The same physical host may be reused by trusted projects
	// in the same space.
	for _, existing := range s.Hosts {
		if existing.SpaceID != b.SpaceID || existing.HostID != b.HostID {
			if existing.SpaceID == b.SpaceID && existing.HostID != b.HostID &&
				(mode != ModeV15 || !s.Config.CrossMachineEnabled || !b.CrossMachine) {
				return fmt.Errorf("%w: %w", ErrHostBindingConflict, ErrCrossMachineDisabled)
			}
			continue
		}
		if existing.Revoked {
			return ErrHostRevoked
		}
		if existing.Kind != kind || existing.CrossMachine != b.CrossMachine {
			return ErrHostBindingConflict
		}
	}
	key := hostKey(b.SpaceID, b.ProjectID, b.HostID)
	if existing, ok := s.Hosts[key]; ok {
		if existing.Revoked {
			return ErrHostRevoked
		}
		if existing.Kind != kind || existing.CrossMachine != b.CrossMachine ||
			existing.Access != access || existing.CanViewSpaceCatalog != b.CanViewSpaceCatalog {
			return ErrHostBindingConflict
		}
		return nil
	}
	if isZero {
		s.Version = stateVersion
		s.Config = Config{Mode: ModeV10}
		s.Hosts = make(map[string]*HostState)
		s.Auths = make(map[string]*AuthState)
		s.Roles = make(map[string]*RoleState)
		s.RoleGrants = make(map[string]bool)
		s.Instances = make(map[string]*InstanceState)
		s.Leases = make(map[string]*Lease)
	}
	s.Hosts[key] = &HostState{
		SpaceID:             b.SpaceID,
		ProjectID:           b.ProjectID,
		HostID:              b.HostID,
		Kind:                kind,
		LocalPath:           b.LocalPath,
		CrossMachine:        b.CrossMachine,
		Access:              access,
		CanViewSpaceCatalog: b.CanViewSpaceCatalog,
	}
	return nil
}

// GrantAuthorization installs a strictly newer authorization generation for
// a paired space/project. It invalidates live heartbeats and old leases.
func (s *State) GrantAuthorization(now time.Time, g Grant) error {
	if err := s.ready(); err != nil {
		return err
	}
	if !validText(string(g.SpaceID)) || !validText(string(g.ProjectID)) || g.Generation == 0 {
		return ErrInvalidIdentity
	}
	if !g.ExpiresAt.After(now) {
		return ErrInvalidValidity
	}
	hasHost := false
	for _, h := range s.Hosts {
		if h.SpaceID == g.SpaceID && h.ProjectID == g.ProjectID {
			hasHost = true
			break
		}
	}
	if !hasHost {
		return ErrHostNotRegistered
	}
	key := authKey(g.SpaceID, g.ProjectID)
	if prev, ok := s.Auths[key]; ok && g.Generation <= prev.Generation {
		return ErrStaleGeneration
	}
	s.Auths[key] = &AuthState{
		SpaceID:    g.SpaceID,
		ProjectID:  g.ProjectID,
		Generation: g.Generation,
		ExpiresAt:  g.ExpiresAt,
		GrantedAt:  now,
	}
	// A new generation must not inherit liveness from an older generation.
	for _, h := range s.Hosts {
		if h.SpaceID == g.SpaceID && h.ProjectID == g.ProjectID {
			h.HeartbeatExpiresAt = time.Time{}
			h.LastHeartbeatGen = 0
		}
	}
	for _, inst := range s.Instances {
		if inst.SpaceID == g.SpaceID && inst.ProjectID == g.ProjectID {
			inst.HeartbeatExpiresAt = time.Time{}
			inst.LastHeartbeatGen = 0
		}
	}
	return nil
}

// RevokeAuthorization revokes the current generation. Existing leases and
// heartbeats cannot be used or revived afterwards.
func (s *State) RevokeAuthorization(now time.Time, space SpaceID, project ProjectID, generation uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if !validText(string(space)) || !validText(string(project)) {
		return ErrInvalidIdentity
	}
	key := authKey(space, project)
	auth, ok := s.Auths[key]
	if !ok {
		return ErrUnauthorized
	}
	if generation != auth.Generation || generation == 0 {
		return ErrStaleGeneration
	}
	if auth.Revoked {
		return ErrAuthorizationRevoked
	}
	auth.Revoked = true
	for _, h := range s.Hosts {
		if h.SpaceID == space && h.ProjectID == project {
			h.HeartbeatExpiresAt = time.Time{}
			h.LastHeartbeatGen = 0
		}
	}
	for _, inst := range s.Instances {
		if inst.SpaceID == space && inst.ProjectID == project {
			inst.HeartbeatExpiresAt = time.Time{}
			inst.LastHeartbeatGen = 0
		}
	}
	return nil
}

func (s *State) authorize(space SpaceID, project ProjectID, generation uint64, now time.Time) (*AuthState, error) {
	if !validText(string(space)) || !validText(string(project)) || generation == 0 {
		return nil, ErrInvalidIdentity
	}
	auth, ok := s.Auths[authKey(space, project)]
	if !ok {
		return nil, ErrUnauthorized
	}
	if generation != auth.Generation {
		return nil, ErrStaleGeneration
	}
	if auth.Revoked {
		return nil, ErrAuthorizationRevoked
	}
	if expired(now, auth.ExpiresAt) {
		return nil, ErrAuthorizationExpired
	}
	return auth, nil
}

func (s *State) authenticateHost(c Credentials, now time.Time) (*AuthState, *HostState, error) {
	if !validText(string(c.HostID)) {
		return nil, nil, ErrInvalidIdentity
	}
	auth, err := s.authorize(c.SpaceID, c.ProjectID, c.Generation, now)
	if err != nil {
		return nil, nil, err
	}
	h, ok := s.Hosts[hostKey(c.SpaceID, c.ProjectID, c.HostID)]
	if !ok {
		return nil, nil, ErrHostNotRegistered
	}
	if h.Revoked {
		return nil, nil, ErrHostRevoked
	}
	return auth, h, nil
}

func (s *State) authenticateInstance(c InstanceCredentials, now time.Time) (*AuthState, *HostState, *InstanceState, error) {
	if !validText(string(c.InstanceID)) {
		return nil, nil, nil, ErrInvalidIdentity
	}
	auth, h, err := s.authenticateHost(Credentials{
		SpaceID: c.SpaceID, ProjectID: c.ProjectID, HostID: c.HostID, Generation: c.Generation,
	}, now)
	if err != nil {
		return nil, nil, nil, err
	}
	inst, ok := s.Instances[instanceKey(c.SpaceID, c.ProjectID, c.HostID, c.InstanceID)]
	if !ok {
		return nil, nil, nil, ErrInstanceNotFound
	}
	return auth, h, inst, nil
}

// HeartbeatHost records an ordered host heartbeat under current authorization.
func (s *State) HeartbeatHost(c Credentials, now time.Time, hb Heartbeat) error {
	if err := s.ready(); err != nil {
		return err
	}
	auth, h, err := s.authenticateHost(c, now)
	if err != nil {
		return err
	}
	if !canView(h.Access) {
		return ErrUnauthorized
	}
	if hb.TTL <= 0 {
		return ErrInvalidValidity
	}
	if hb.Seq == 0 || hb.Seq <= h.LastHeartbeatSeq {
		return ErrStaleHeartbeat
	}
	expires := now.Add(hb.TTL)
	if h.LastHeartbeatGen == auth.Generation && h.HeartbeatExpiresAt.After(expires) {
		expires = h.HeartbeatExpiresAt
	}
	h.LastHeartbeatSeq = hb.Seq
	h.LastHeartbeatGen = auth.Generation
	h.HeartbeatExpiresAt = expires
	return nil
}

// HeartbeatInstance records an ordered instance heartbeat under current
// authorization. Old generations and sequence rollbacks never revive it.
func (s *State) HeartbeatInstance(c InstanceCredentials, now time.Time, hb Heartbeat) error {
	if err := s.ready(); err != nil {
		return err
	}
	auth, h, inst, err := s.authenticateInstance(c, now)
	if err != nil {
		return err
	}
	if !canView(h.Access) {
		return ErrUnauthorized
	}
	if hb.TTL <= 0 {
		return ErrInvalidValidity
	}
	if hb.Seq == 0 || hb.Seq <= inst.LastHeartbeatSeq {
		return ErrStaleHeartbeat
	}
	expires := now.Add(hb.TTL)
	if inst.LastHeartbeatGen == auth.Generation && inst.HeartbeatExpiresAt.After(expires) {
		expires = inst.HeartbeatExpiresAt
	}
	inst.LastHeartbeatSeq = hb.Seq
	inst.LastHeartbeatGen = auth.Generation
	inst.HeartbeatExpiresAt = expires
	return nil
}

// RegisterRole is a trusted host-side configuration entry point. It adds or
// reuses the single space-level catalog definition (space, role id, revision)
// and explicitly grants that role revision only to the project bound to c.
// It never grants another project. Deployments must not expose this
// configuration entry to ordinary runtime callers.
func (s *State) RegisterRole(c Credentials, now time.Time, role RoleRef) error {
	if err := s.ready(); err != nil {
		return err
	}
	_, h, err := s.authenticateHost(c, now)
	if err != nil {
		return err
	}
	if !canExecute(h.Access) {
		return ErrUnauthorized
	}
	if h.Kind == HostKindToolsOnly {
		return ErrToolsOnlyHost
	}
	if !validText(string(role.RoleID)) || role.Revision == 0 {
		return ErrInvalidIdentity
	}
	key := roleKey(c.SpaceID, role.RoleID, role.Revision)
	if _, ok := s.Roles[key]; !ok {
		s.Roles[key] = &RoleState{
			SpaceID: c.SpaceID, RoleID: role.RoleID,
			Revision: role.Revision, OriginHost: c.HostID,
		}
	}
	s.RoleGrants[roleGrantKey(c.SpaceID, c.ProjectID, role.RoleID, role.Revision)] = true
	return nil
}

// RegisterInstance registers a stable instance on a paired host and binds it
// to already registered role revisions.
func (s *State) RegisterInstance(c Credentials, now time.Time, spec InstanceSpec) error {
	if err := s.ready(); err != nil {
		return err
	}
	_, h, err := s.authenticateHost(c, now)
	if err != nil {
		return err
	}
	if len(spec.Roles) > 0 {
		if !canExecute(h.Access) {
			return ErrUnauthorized
		}
	} else if !canView(h.Access) {
		return ErrUnauthorized
	}
	if !validText(string(spec.InstanceID)) || spec.Capacity <= 0 {
		return ErrInvalidRequest
	}
	if h.Kind == HostKindToolsOnly && len(spec.Roles) > 0 {
		return ErrToolsOnlyHost
	}
	seen := make(map[RoleRef]bool, len(spec.Roles))
	for _, r := range spec.Roles {
		if !validText(string(r.RoleID)) || r.Revision == 0 {
			return ErrInvalidIdentity
		}
		if seen[r] {
			return ErrInvalidRequest
		}
		seen[r] = true
		if _, ok := s.Roles[roleKey(c.SpaceID, r.RoleID, r.Revision)]; !ok ||
			!s.RoleGrants[roleGrantKey(c.SpaceID, c.ProjectID, r.RoleID, r.Revision)] {
			return ErrRoleNotRegistered
		}
	}
	key := instanceKey(c.SpaceID, c.ProjectID, c.HostID, spec.InstanceID)
	if existing, ok := s.Instances[key]; ok {
		if existing.Capacity != spec.Capacity || !sameRoles(existing.Roles, spec.Roles) {
			return ErrInstanceConflict
		}
		return nil
	}
	roles := append([]RoleRef(nil), spec.Roles...)
	s.Instances[key] = &InstanceState{
		SpaceID: c.SpaceID, ProjectID: c.ProjectID,
		HostID: c.HostID, InstanceID: spec.InstanceID,
		Roles: roles, Capacity: spec.Capacity,
	}
	return nil
}

func sameRoles(a, b []RoleRef) bool {
	if len(a) != len(b) {
		return false
	}
	as := append([]RoleRef(nil), a...)
	bs := append([]RoleRef(nil), b...)
	sort.Slice(as, func(i, j int) bool {
		if as[i].RoleID != as[j].RoleID {
			return as[i].RoleID < as[j].RoleID
		}
		return as[i].Revision < as[j].Revision
	})
	sort.Slice(bs, func(i, j int) bool {
		if bs[i].RoleID != bs[j].RoleID {
			return bs[i].RoleID < bs[j].RoleID
		}
		return bs[i].Revision < bs[j].Revision
	})
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}

func (s *State) hostOnline(h *HostState, auth *AuthState, now time.Time) bool {
	return !h.Revoked &&
		h.LastHeartbeatGen == auth.Generation && !h.HeartbeatExpiresAt.IsZero() && !expired(now, h.HeartbeatExpiresAt)
}

func (s *State) instanceOnline(h *HostState, inst *InstanceState, auth *AuthState, now time.Time) bool {
	return s.hostOnline(h, auth, now) &&
		inst.LastHeartbeatGen == auth.Generation &&
		!inst.HeartbeatExpiresAt.IsZero() &&
		!expired(now, inst.HeartbeatExpiresAt)
}

func hasRole(inst *InstanceState, role RoleID, rev uint64) bool {
	for _, r := range inst.Roles {
		if r.RoleID == role && r.Revision == rev {
			return true
		}
	}
	return false
}

// activeLeaseCount counts only leases that still hold capacity for the
// current authorization generation and have not expired or been released.
func (s *State) activeLeaseCount(space SpaceID, project ProjectID, host HostID, inst InstanceID, generation uint64, now time.Time) int {
	n := 0
	for _, l := range s.Leases {
		if l.SpaceID != space || l.ProjectID != project || l.HostID != host || l.InstanceID != inst {
			continue
		}
		if l.Status != leaseActive || l.Generation != generation || l.ReleasedAt != nil {
			continue
		}
		if expired(now, l.ExpiresAt) {
			continue
		}
		n++
	}
	return n
}

// QueryRole returns role visibility and executable capacity separately.
func (s *State) QueryRole(c Credentials, now time.Time, role RoleRef) (RoleView, error) {
	if err := s.ready(); err != nil {
		return RoleView{}, err
	}
	auth, callerHost, err := s.authenticateHost(c, now)
	if err != nil {
		return RoleView{}, err
	}
	callerAccess := callerHost.Access
	if !canView(callerAccess) {
		return RoleView{}, ErrUnauthorized
	}
	rk := roleKey(c.SpaceID, role.RoleID, role.Revision)
	if _, ok := s.Roles[rk]; !ok ||
		!s.RoleGrants[roleGrantKey(c.SpaceID, c.ProjectID, role.RoleID, role.Revision)] {
		return RoleView{}, ErrRoleNotFound
	}
	view := RoleView{RoleID: role.RoleID, Revision: role.Revision, Visible: true}
	for _, h := range s.Hosts {
		if h.SpaceID != c.SpaceID || h.ProjectID != c.ProjectID {
			continue
		}
		if !s.hostOnline(h, auth, now) {
			continue
		}
		for _, inst := range s.Instances {
			if inst.SpaceID != c.SpaceID || inst.ProjectID != c.ProjectID || inst.HostID != h.HostID {
				continue
			}
			if !hasRole(inst, role.RoleID, role.Revision) {
				continue
			}
			if !s.instanceOnline(h, inst, auth, now) {
				continue
			}
			view.OnlineInstances++
			if canExecute(callerAccess) && canExecute(h.Access) {
				free := inst.Capacity - s.activeLeaseCount(c.SpaceID, c.ProjectID, inst.HostID, inst.InstanceID, auth.Generation, now)
				if free > 0 {
					view.AvailableCapacity += free
				}
			}
		}
	}
	return view, nil
}

// ListRoles returns all catalog roles for the authorized scope in a
// deterministic order.
func (s *State) ListRoles(c Credentials, now time.Time) ([]RoleView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	_, h, err := s.authenticateHost(c, now)
	if err != nil {
		return nil, err
	}
	if !canView(h.Access) {
		return nil, ErrUnauthorized
	}
	refs := make([]RoleRef, 0)
	for _, r := range s.Roles {
		if r.SpaceID == c.SpaceID &&
			s.RoleGrants[roleGrantKey(c.SpaceID, c.ProjectID, r.RoleID, r.Revision)] {
			refs = append(refs, RoleRef{RoleID: r.RoleID, Revision: r.Revision})
		}
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].RoleID != refs[j].RoleID {
			return refs[i].RoleID < refs[j].RoleID
		}
		return refs[i].Revision < refs[j].Revision
	})
	views := make([]RoleView, 0, len(refs))
	for _, r := range refs {
		v, err := s.QueryRole(c, now, r)
		if err != nil {
			return nil, err
		}
		views = append(views, v)
	}
	return views, nil
}

// ListSpaceRoles is a trusted management query returning only role ids and
// revisions defined in the caller's space, in stable order. It requires a
// current authorization plus a trusted binding with CanViewSpaceCatalog set
// explicitly; the default is false. It returns no project, host, capacity,
// session or task data, and definition visibility is independent of host and
// instance liveness. Ordinary project callers must use ListRoles.
func (s *State) ListSpaceRoles(c Credentials, now time.Time) ([]RoleRef, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	_, h, err := s.authenticateHost(c, now)
	if err != nil {
		return nil, err
	}
	if !canView(h.Access) || !h.CanViewSpaceCatalog {
		return nil, ErrUnauthorized
	}
	refs := make([]RoleRef, 0)
	for _, r := range s.Roles {
		if r.SpaceID == c.SpaceID {
			refs = append(refs, RoleRef{RoleID: r.RoleID, Revision: r.Revision})
		}
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].RoleID != refs[j].RoleID {
			return refs[i].RoleID < refs[j].RoleID
		}
		return refs[i].Revision < refs[j].Revision
	})
	return refs, nil
}

// AcquireLease obtains a task lease for a role revision. Replaying the same
// request with identical parameters returns the same valid lease without
// consuming another capacity slot; reusing the request id with different
// parameters conflicts.
func (s *State) AcquireLease(c Credentials, now time.Time, req AcquireRequest) (Lease, error) {
	if err := s.ready(); err != nil {
		return Lease{}, err
	}
	auth, callerHost, err := s.authenticateHost(c, now)
	if err != nil {
		return Lease{}, err
	}
	if !canExecute(callerHost.Access) {
		return Lease{}, ErrUnauthorized
	}
	if !validText(string(req.RequestID)) || !validText(string(req.TaskID)) ||
		!validText(string(req.RoleID)) || req.Revision == 0 || req.TTL <= 0 ||
		(req.InstanceID != "" && req.HostID == "") {
		return Lease{}, ErrInvalidRequest
	}
	key := requestKey(c.SpaceID, c.ProjectID, req.RequestID)
	if existing, ok := s.Leases[key]; ok {
		if existing.InitiatorHostID != c.HostID {
			return Lease{}, ErrUnauthorized
		}
		if !sameAcquireParams(existing, req) {
			return Lease{}, ErrRequestConflict
		}
		if err := s.validateLeaseObject(existing, c.SpaceID, c.ProjectID, req.HostID, req.InstanceID, c.Generation, now); err != nil {
			return Lease{}, err
		}
		return *existing, nil
	}
	// Role must exist in the catalog and be explicitly granted to this project.
	if _, ok := s.Roles[roleKey(c.SpaceID, req.RoleID, req.Revision)]; !ok ||
		!s.RoleGrants[roleGrantKey(c.SpaceID, c.ProjectID, req.RoleID, req.Revision)] {
		return Lease{}, ErrRoleNotFound
	}
	// Enforce one active task lease per task in the current generation.
	for _, l := range s.Leases {
		if l.SpaceID != c.SpaceID || l.ProjectID != c.ProjectID || l.TaskID != req.TaskID {
			continue
		}
		if l.Status == leaseActive && l.Generation == auth.Generation && !expired(now, l.ExpiresAt) {
			return Lease{}, ErrTaskAlreadyActive
		}
	}

	var candidates []*InstanceState
	hosts := make(map[HostID]*HostState)
	for _, h := range s.Hosts {
		if h.SpaceID == c.SpaceID && h.ProjectID == c.ProjectID {
			hosts[h.HostID] = h
		}
	}
	if req.HostID != "" {
		h := hosts[req.HostID]
		if h == nil {
			return Lease{}, ErrHostNotRegistered
		}
		if h.Revoked {
			return Lease{}, ErrHostRevoked
		}
		if !canExecute(h.Access) {
			return Lease{}, ErrUnauthorized
		}
	}
	for _, inst := range s.Instances {
		if inst.SpaceID != c.SpaceID || inst.ProjectID != c.ProjectID {
			continue
		}
		if req.HostID != "" && inst.HostID != req.HostID {
			continue
		}
		if req.InstanceID != "" && inst.InstanceID != req.InstanceID {
			continue
		}
		h := hosts[inst.HostID]
		if h == nil || h.Revoked || !canExecute(h.Access) {
			continue
		}
		if !hasRole(inst, req.RoleID, req.Revision) {
			continue
		}
		candidates = append(candidates, inst)
	}
	if req.InstanceID != "" {
		// Instance ids are only unique within a host, so the host is mandatory.
		h := hosts[req.HostID]
		if h == nil {
			return Lease{}, ErrHostNotRegistered
		}
		if h.Revoked {
			return Lease{}, ErrHostRevoked
		}
		found := s.Instances[instanceKey(c.SpaceID, c.ProjectID, req.HostID, req.InstanceID)]
		if found == nil {
			return Lease{}, ErrInstanceNotFound
		}
		if !hasRole(found, req.RoleID, req.Revision) {
			return Lease{}, ErrRoleNotFound
		}
		if !s.hostOnline(h, auth, now) {
			return Lease{}, ErrHostOffline
		}
		if !s.instanceOnline(h, found, auth, now) {
			return Lease{}, ErrInstanceOffline
		}
		if s.activeLeaseCount(c.SpaceID, c.ProjectID, found.HostID, found.InstanceID, auth.Generation, now) >= found.Capacity {
			return Lease{}, ErrNoCapacity
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].HostID != candidates[j].HostID {
			return candidates[i].HostID < candidates[j].HostID
		}
		return candidates[i].InstanceID < candidates[j].InstanceID
	})
	var chosen *InstanceState
	var chosenHost *HostState
	for _, inst := range candidates {
		h := hosts[inst.HostID]
		if h == nil || h.Revoked || !canExecute(h.Access) || !s.instanceOnline(h, inst, auth, now) {
			continue
		}
		if s.activeLeaseCount(c.SpaceID, c.ProjectID, inst.HostID, inst.InstanceID, auth.Generation, now) >= inst.Capacity {
			continue
		}
		chosen = inst
		chosenHost = h
		break
	}
	if chosen == nil || chosenHost == nil {
		return Lease{}, ErrNoCapacity
	}
	deadline := now.Add(req.TTL)
	if chosenHost.HeartbeatExpiresAt.Before(deadline) {
		deadline = chosenHost.HeartbeatExpiresAt
	}
	if chosen.HeartbeatExpiresAt.Before(deadline) {
		deadline = chosen.HeartbeatExpiresAt
	}
	if auth.ExpiresAt.Before(deadline) {
		deadline = auth.ExpiresAt
	}
	lease := &Lease{
		LeaseID:           LeaseID("lease:" + key),
		RequestID:         req.RequestID,
		InitiatorHostID:   c.HostID,
		RequestHostID:     req.HostID,
		RequestInstanceID: req.InstanceID,
		SpaceID:           c.SpaceID,
		ProjectID:         c.ProjectID,
		HostID:            chosen.HostID,
		InstanceID:        chosen.InstanceID,
		RoleID:            req.RoleID,
		Revision:          req.Revision,
		TaskID:            req.TaskID,
		Generation:        auth.Generation,
		TTL:               req.TTL,
		IssuedAt:          now,
		ExpiresAt:         deadline,
		Status:            leaseActive,
	}
	s.Leases[key] = lease
	return *lease, nil
}

func sameAcquireParams(l *Lease, req AcquireRequest) bool {
	return l.RequestID == req.RequestID &&
		l.TaskID == req.TaskID &&
		l.RoleID == req.RoleID &&
		l.Revision == req.Revision &&
		l.RequestHostID == req.HostID &&
		l.RequestInstanceID == req.InstanceID &&
		l.TTL == req.TTL
}

func findLease(s *State, id LeaseID) *Lease {
	for _, l := range s.Leases {
		if l.LeaseID == id {
			return l
		}
	}
	return nil
}

func (s *State) validateLeaseObject(l *Lease, space SpaceID, project ProjectID, host HostID, inst InstanceID, generation uint64, now time.Time) error {
	if l.SpaceID != space || l.ProjectID != project || l.Generation != generation {
		if l.SpaceID != space || l.ProjectID != project {
			return ErrLeaseNotFound
		}
		return ErrStaleGeneration
	}
	auth, err := s.authorize(space, project, generation, now)
	if err != nil {
		return err
	}
	if host != "" && l.HostID != host {
		return ErrUnauthorized
	}
	if inst != "" && l.InstanceID != inst {
		return ErrUnauthorized
	}
	if l.Status == leaseReleased || l.ReleasedAt != nil {
		return fmt.Errorf("%w: %w", ErrLeaseInactive, ErrLeaseReleased)
	}
	if l.Status != leaseActive {
		return ErrLeaseInactive
	}
	if expired(now, l.ExpiresAt) {
		return fmt.Errorf("%w: %w", ErrLeaseInactive, ErrLeaseExpired)
	}
	h, ok := s.Hosts[hostKey(l.SpaceID, l.ProjectID, l.HostID)]
	if !ok {
		return ErrHostNotRegistered
	}
	if h.Revoked {
		return ErrHostRevoked
	}
	if !canExecute(h.Access) {
		return ErrUnauthorized
	}
	ist, ok := s.Instances[instanceKey(l.SpaceID, l.ProjectID, l.HostID, l.InstanceID)]
	if !ok {
		return ErrInstanceNotFound
	}
	if !s.hostOnline(h, auth, now) {
		return ErrHostOffline
	}
	if !s.instanceOnline(h, ist, auth, now) {
		return ErrInstanceOffline
	}
	return nil
}

// ValidateLease verifies that a lease may be used for a new action by the
// bound instance under current authorization and liveness.
func (s *State) ValidateLease(c InstanceCredentials, now time.Time, id LeaseID) (Lease, error) {
	if err := s.ready(); err != nil {
		return Lease{}, err
	}
	_, h, _, err := s.authenticateInstance(c, now)
	if err != nil {
		return Lease{}, err
	}
	if !canExecute(h.Access) {
		return Lease{}, ErrUnauthorized
	}
	l := findLease(s, id)
	if l == nil || l.SpaceID != c.SpaceID || l.ProjectID != c.ProjectID {
		return Lease{}, ErrLeaseNotFound
	}
	if err := s.validateLeaseObject(l, c.SpaceID, c.ProjectID, c.HostID, c.InstanceID, c.Generation, now); err != nil {
		return Lease{}, err
	}
	return *l, nil
}

// ReleaseLease releases an active lease and immediately reclaims its slot.
func (s *State) ReleaseLease(c InstanceCredentials, now time.Time, id LeaseID) error {
	if err := s.ready(); err != nil {
		return err
	}
	_, h, _, err := s.authenticateInstance(c, now)
	if err != nil {
		return err
	}
	if !canExecute(h.Access) {
		return ErrUnauthorized
	}
	l := findLease(s, id)
	if l == nil || l.SpaceID != c.SpaceID || l.ProjectID != c.ProjectID {
		return ErrLeaseNotFound
	}
	if l.HostID != c.HostID || l.InstanceID != c.InstanceID || l.Generation != c.Generation {
		return ErrUnauthorized
	}
	if l.Status == leaseReleased || l.ReleasedAt != nil {
		return nil
	}
	t := now
	l.ReleasedAt = &t
	l.Status = leaseReleased
	return nil
}
