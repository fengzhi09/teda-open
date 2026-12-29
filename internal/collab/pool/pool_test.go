package pool_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"teda/internal/collab/pool"
)

var base = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

type fixture struct {
	t     *testing.T
	s     *pool.State
	space pool.SpaceID
	proj  pool.ProjectID
	host  pool.HostID
	inst  pool.InstanceID
	gen   uint64
	now   time.Time
}

func newState(t *testing.T, cfg pool.Config) *pool.State {
	t.Helper()
	s, err := pool.NewState(cfg)
	if err != nil {
		t.Fatalf("NewState: %v", err)
	}
	return s
}

func newFixture(t *testing.T, cfg pool.Config, space pool.SpaceID, project pool.ProjectID, host pool.HostID, inst pool.InstanceID, access pool.AccessLevel) *fixture {
	t.Helper()
	s := newState(t, cfg)
	f := &fixture{t: t, s: s, space: space, proj: project, host: host, inst: inst, gen: 1, now: base}
	f.must(f.s.RegisterTrustedBinding(f.now, pool.TrustedBinding{
		SpaceID: space, ProjectID: project, HostID: host, Kind: pool.HostKindRoleCapable,
		LocalPath: "/same/local/path", Access: access,
	}))
	f.must(f.s.GrantAuthorization(f.now, pool.Grant{
		SpaceID: space, ProjectID: project, Generation: 1, ExpiresAt: f.now.Add(time.Hour),
	}))
	f.hostHB(f.host, 1, time.Minute)
	f.must(f.s.RegisterRole(f.creds(), f.now, pool.RoleRef{RoleID: "builder", Revision: 1}))
	f.must(f.s.RegisterInstance(f.creds(), f.now, pool.InstanceSpec{
		InstanceID: inst, Roles: []pool.RoleRef{{RoleID: "builder", Revision: 1}}, Capacity: 1,
	}))
	f.must(f.s.HeartbeatInstance(f.instCreds(), f.now, pool.Heartbeat{Seq: 1, TTL: time.Minute}))
	return f
}

func (f *fixture) creds() pool.Credentials {
	return pool.Credentials{SpaceID: f.space, ProjectID: f.proj, HostID: f.host, Generation: f.gen}
}
func (f *fixture) instCreds() pool.InstanceCredentials {
	return pool.InstanceCredentials{SpaceID: f.space, ProjectID: f.proj, HostID: f.host, InstanceID: f.inst, Generation: f.gen}
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatalf("unexpected error: %v", err)
	}
}

func (f *fixture) hostHB(host pool.HostID, seq uint64, ttl time.Duration) {
	f.t.Helper()
	f.must(f.s.HeartbeatHost(pool.Credentials{
		SpaceID: f.space, ProjectID: f.proj, HostID: host, Generation: f.gen,
	}, f.now, pool.Heartbeat{Seq: seq, TTL: ttl}))
}

func (f *fixture) acquire(reqID pool.RequestID, task pool.TaskID) pool.Lease {
	f.t.Helper()
	l, err := f.s.AcquireLease(f.creds(), f.now, pool.AcquireRequest{
		RequestID: reqID, TaskID: task, RoleID: "builder", Revision: 1, TTL: 10 * time.Second,
	})
	if err != nil {
		f.t.Fatalf("AcquireLease(%s): %v", reqID, err)
	}
	return l
}

func TestRoleAuthorizationSeparatesVisibilityAndExecution(t *testing.T) {
	cfg := pool.Config{Mode: pool.ModeV15, CrossMachineEnabled: true}
	f := newFixture(t, cfg, "space", "project", "host-exec", "inst-exec", pool.AccessExecute)

	// Same space, second physical host registered explicitly cross-machine as view-only.
	f.must(f.s.RegisterTrustedBinding(f.now, pool.TrustedBinding{
		SpaceID: "space", ProjectID: "project", HostID: "host-view",
		Kind: pool.HostKindRoleCapable, CrossMachine: true, Access: pool.AccessView,
	}))
	viewerCreds := pool.Credentials{SpaceID: "space", ProjectID: "project", HostID: "host-view", Generation: 1}
	// A viewer may stay online and query the catalog, but cannot add execution
	// roles or instances and cannot execute leases.
	f.must(f.s.HeartbeatHost(viewerCreds, f.now, pool.Heartbeat{Seq: 1, TTL: time.Minute}))

	views, err := f.s.ListRoles(viewerCreds, f.now)
	if err != nil || len(views) != 1 || !views[0].Visible {
		t.Fatalf("viewer ListRoles = %+v, %v", views, err)
	}
	view, err := f.s.QueryRole(viewerCreds, f.now, pool.RoleRef{RoleID: "builder", Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !view.Visible || view.OnlineInstances == 0 || view.AvailableCapacity != 0 {
		t.Fatalf("viewer role view = %+v, want visible with zero executable capacity", view)
	}
	if err := f.s.RegisterRole(viewerCreds, f.now, pool.RoleRef{RoleID: "viewer-role", Revision: 1}); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("viewer RegisterRole = %v, want unauthorized", err)
	}
	if err := f.s.RegisterInstance(viewerCreds, f.now, pool.InstanceSpec{
		InstanceID: "inst-view", Roles: []pool.RoleRef{{RoleID: "builder", Revision: 1}}, Capacity: 1,
	}); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("viewer RegisterInstance = %v, want unauthorized", err)
	}
	if _, err := f.s.AcquireLease(viewerCreds, f.now, pool.AcquireRequest{
		RequestID: "viewer-req", TaskID: "viewer-task", RoleID: "builder", Revision: 1, TTL: time.Second,
	}); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("viewer AcquireLease = %v, want unauthorized", err)
	}
	// Executor cannot target a read-only host directly.
	if _, err := f.s.AcquireLease(f.creds(), f.now, pool.AcquireRequest{
		RequestID: "view-target", TaskID: "view-task", RoleID: "builder", Revision: 1,
		HostID: "host-view", InstanceID: "inst-view", TTL: time.Second,
	}); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("executor AcquireLease on view target = %v, want unauthorized", err)
	}
	// Executor only sees executable capacity from hosts it is authorized to use.
	execView, err := f.s.QueryRole(f.creds(), f.now, pool.RoleRef{RoleID: "builder", Revision: 1})
	if err != nil || execView.OnlineInstances != 1 || execView.AvailableCapacity != 1 {
		t.Fatalf("executor view before lease = %+v, %v", execView, err)
	}
	// Default registration without an access level is denied.
	f.must(f.s.RegisterTrustedBinding(f.now, pool.TrustedBinding{
		SpaceID: "space", ProjectID: "project", HostID: "host-deny",
		Kind: pool.HostKindRoleCapable, CrossMachine: true,
	}))
	denyCreds := pool.Credentials{SpaceID: "space", ProjectID: "project", HostID: "host-deny", Generation: 1}
	if _, err := f.s.QueryRole(denyCreds, f.now, pool.RoleRef{RoleID: "builder", Revision: 1}); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("default access QueryRole = %v, want unauthorized", err)
	}
	lease := f.acquire("req-1", "task-1")
	execView, err = f.s.QueryRole(f.creds(), f.now, pool.RoleRef{RoleID: "builder", Revision: 1})
	if err != nil || execView.AvailableCapacity != 0 {
		t.Fatalf("executor view after lease = %+v, %v", execView, err)
	}
	if _, err := f.s.ValidateLease(f.instCreds(), f.now, lease.LeaseID); err != nil {
		t.Fatalf("executor ValidateLease: %v", err)
	}
}

func TestCapacityDuplicateOccupancyAndReplayIdentity(t *testing.T) {
	cfg := pool.Config{Mode: pool.ModeV15, CrossMachineEnabled: true}
	f := newFixture(t, cfg, "space", "project", "host-a", "inst", pool.AccessExecute)
	first := f.acquire("req-1", "task-1")

	// Replaying the same request from the initiating host does not consume a slot.
	again, err := f.s.AcquireLease(f.creds(), f.now, pool.AcquireRequest{
		RequestID: "req-1", TaskID: "task-1", RoleID: "builder", Revision: 1, TTL: 10 * time.Second,
	})
	if err != nil || again.LeaseID != first.LeaseID {
		t.Fatalf("idempotent replay = %+v, %v", again, err)
	}
	// Same request id from another host is not accepted as a replay.
	f.must(f.s.RegisterTrustedBinding(f.now, pool.TrustedBinding{
		SpaceID: "space", ProjectID: "project", HostID: "host-b",
		Kind: pool.HostKindRoleCapable, CrossMachine: true, Access: pool.AccessExecute,
	}))
	otherCreds := pool.Credentials{SpaceID: "space", ProjectID: "project", HostID: "host-b", Generation: 1}
	if _, err := f.s.AcquireLease(otherCreds, f.now, pool.AcquireRequest{
		RequestID: "req-1", TaskID: "task-1", RoleID: "builder", Revision: 1, TTL: 10 * time.Second,
	}); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("cross-host replay = %v, want unauthorized", err)
	}
	// Same request id with different parameters conflicts.
	if _, err := f.s.AcquireLease(f.creds(), f.now, pool.AcquireRequest{
		RequestID: "req-1", TaskID: "task-2", RoleID: "builder", Revision: 1, TTL: 10 * time.Second,
	}); !errors.Is(err, pool.ErrRequestConflict) {
		t.Fatalf("request conflict = %v", err)
	}
	// Capacity of one is occupied by the active lease.
	if _, err := f.s.AcquireLease(f.creds(), f.now, pool.AcquireRequest{
		RequestID: "req-2", TaskID: "task-2", RoleID: "builder", Revision: 1, TTL: 10 * time.Second,
	}); !errors.Is(err, pool.ErrNoCapacity) {
		t.Fatalf("capacity full = %v", err)
	}
	// Explicit instance selection must name the owning host.
	if _, err := f.s.AcquireLease(f.creds(), f.now, pool.AcquireRequest{
		RequestID: "req-3", TaskID: "task-3", RoleID: "builder", Revision: 1, InstanceID: "inst", TTL: 10 * time.Second,
	}); !errors.Is(err, pool.ErrInvalidRequest) {
		t.Fatalf("instance without host = %v, want invalid request", err)
	}
}

func TestOldLeaseStateTransitionsAndRestore(t *testing.T) {
	f := newFixture(t, pool.Config{}, "space", "project", "host", "inst", pool.AccessExecute)
	lease := f.acquire("req-1", "task-1")

	// JSON round trip keeps the old lease and its replay bound to the same host.
	data, err := json.Marshal(f.s)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := pool.RestoreState(data)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := restored.AcquireLease(f.creds(), f.now, pool.AcquireRequest{
		RequestID: "req-1", TaskID: "task-1", RoleID: "builder", Revision: 1, TTL: 10 * time.Second,
	})
	if err != nil || replay.LeaseID != lease.LeaseID {
		t.Fatalf("restored replay = %+v, %v", replay, err)
	}

	// Release transitions the lease inactive and reclaims its slot.
	f.must(f.s.ReleaseLease(f.instCreds(), f.now, lease.LeaseID))
	if _, err := f.s.ValidateLease(f.instCreds(), f.now, lease.LeaseID); !errors.Is(err, pool.ErrLeaseInactive) || !errors.Is(err, pool.ErrLeaseReleased) {
		t.Fatalf("released lease validation = %v", err)
	}

	// Revocation invalidates active leases, and regrant cannot revive them.
	live := f.acquire("req-2", "task-2")
	f.must(f.s.RevokeAuthorization(f.now, f.space, f.proj, 1))
	if _, err := f.s.ValidateLease(f.instCreds(), f.now, live.LeaseID); !errors.Is(err, pool.ErrAuthorizationRevoked) {
		t.Fatalf("lease after revoke = %v", err)
	}
	f.must(f.s.GrantAuthorization(f.now.Add(2*time.Second), pool.Grant{
		SpaceID: f.space, ProjectID: f.proj, Generation: 2, ExpiresAt: f.now.Add(time.Hour),
	}))
	newCreds := pool.Credentials{SpaceID: f.space, ProjectID: f.proj, HostID: f.host, Generation: 2}
	newInst := pool.InstanceCredentials{SpaceID: f.space, ProjectID: f.proj, HostID: f.host, InstanceID: f.inst, Generation: 2}
	if _, err := f.s.ValidateLease(newInst, f.now.Add(2*time.Second), live.LeaseID); !errors.Is(err, pool.ErrStaleGeneration) {
		t.Fatalf("old lease after regrant = %v", err)
	}

	// A lease never outlives heartbeat or authorization deadlines. A new
	// heartbeat after the offline deadline enables new leases only.
	f.now = f.now.Add(2 * time.Second)
	f.must(f.s.HeartbeatHost(newCreds, f.now, pool.Heartbeat{Seq: 2, TTL: time.Minute}))
	f.must(f.s.HeartbeatInstance(newInst, f.now, pool.Heartbeat{Seq: 2, TTL: 30 * time.Second}))
	capped, err := f.s.AcquireLease(newCreds, f.now, pool.AcquireRequest{
		RequestID: "req-3", TaskID: "task-3", RoleID: "builder", Revision: 1, TTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if capped.ExpiresAt.After(f.now.Add(30 * time.Second)) {
		t.Fatalf("lease expires %v beyond instance heartbeat", capped.ExpiresAt)
	}
	// A shorter same-generation heartbeat must not shorten the already
	// committed online deadline.
	f.now = f.now.Add(time.Second)
	f.must(f.s.HeartbeatHost(newCreds, f.now, pool.Heartbeat{Seq: 3, TTL: time.Second}))
	f.must(f.s.HeartbeatInstance(newInst, f.now, pool.Heartbeat{Seq: 3, TTL: time.Second}))
	f.now = f.now.Add(time.Second)
	if _, err := f.s.ValidateLease(newInst, f.now, capped.LeaseID); err != nil {
		t.Fatalf("capped lease after short heartbeat = %v", err)
	}
	f.now = f.now.Add(28 * time.Second)
	f.must(f.s.HeartbeatInstance(newInst, f.now, pool.Heartbeat{Seq: 4, TTL: time.Minute}))
	if _, err := f.s.ValidateLease(newInst, f.now, capped.LeaseID); !errors.Is(err, pool.ErrLeaseInactive) || !errors.Is(err, pool.ErrLeaseExpired) {
		t.Fatalf("old capped lease after new heartbeat = %v, want expired", err)
	}
}

func TestHostRevocationStopsOnlyTargetAndSurvivesRestoreAndRefresh(t *testing.T) {
	cfg := pool.Config{Mode: pool.ModeV15, CrossMachineEnabled: true}
	s := newState(t, cfg)
	now := base
	space := pool.SpaceID("space")
	hostA := pool.HostID("host-a")
	hostB := pool.HostID("host-b")
	builder := pool.RoleRef{RoleID: "builder", Revision: 1}

	granted := make(map[pool.ProjectID]bool)
	bind := func(project pool.ProjectID, host pool.HostID) pool.Credentials {
		t.Helper()
		if err := s.RegisterTrustedBinding(now, pool.TrustedBinding{
			SpaceID: space, ProjectID: project, HostID: host,
			Kind: pool.HostKindRoleCapable, CrossMachine: true, Access: pool.AccessExecute,
		}); err != nil {
			t.Fatalf("RegisterTrustedBinding(%s/%s): %v", host, project, err)
		}
		if !granted[project] {
			if err := s.GrantAuthorization(now, pool.Grant{
				SpaceID: space, ProjectID: project, Generation: 1, ExpiresAt: now.Add(time.Hour),
			}); err != nil {
				t.Fatalf("GrantAuthorization(%s/%s): %v", host, project, err)
			}
			granted[project] = true
		}
		return pool.Credentials{SpaceID: space, ProjectID: project, HostID: host, Generation: 1}
	}
	credsA := bind("project", hostA)
	credsB := bind("project", hostB)
	otherBindingA := bind("project-other", hostA)
	for _, creds := range []pool.Credentials{credsA, credsB, otherBindingA} {
		if err := s.HeartbeatHost(creds, now, pool.Heartbeat{Seq: 1, TTL: time.Minute}); err != nil {
			t.Fatalf("HeartbeatHost(%s/%s): %v", creds.HostID, creds.ProjectID, err)
		}
	}
	if err := s.RegisterRole(credsA, now, builder); err != nil {
		t.Fatalf("RegisterRole: %v", err)
	}
	if err := s.RegisterInstance(credsA, now, pool.InstanceSpec{
		InstanceID: "inst-a", Roles: []pool.RoleRef{builder}, Capacity: 1,
	}); err != nil {
		t.Fatalf("RegisterInstance(A): %v", err)
	}
	if err := s.RegisterInstance(credsB, now, pool.InstanceSpec{
		InstanceID: "inst-b", Roles: []pool.RoleRef{builder}, Capacity: 1,
	}); err != nil {
		t.Fatalf("RegisterInstance(B): %v", err)
	}
	instCredsA := pool.InstanceCredentials{SpaceID: space, ProjectID: "project", HostID: hostA, InstanceID: "inst-a", Generation: 1}
	instCredsB := pool.InstanceCredentials{SpaceID: space, ProjectID: "project", HostID: hostB, InstanceID: "inst-b", Generation: 1}
	if err := s.HeartbeatInstance(instCredsA, now, pool.Heartbeat{Seq: 1, TTL: time.Minute}); err != nil {
		t.Fatalf("HeartbeatInstance(A): %v", err)
	}
	if err := s.HeartbeatInstance(instCredsB, now, pool.Heartbeat{Seq: 1, TTL: time.Minute}); err != nil {
		t.Fatalf("HeartbeatInstance(B): %v", err)
	}
	oldReq := pool.AcquireRequest{
		RequestID: "old", TaskID: "task-old", RoleID: "builder", Revision: 1,
		HostID: hostA, InstanceID: "inst-a", TTL: time.Minute,
	}
	oldLease, err := s.AcquireLease(credsA, now, oldReq)
	if err != nil {
		t.Fatalf("AcquireLease(old): %v", err)
	}

	// Revoking host A stops all of its bindings in this space and is
	// retryable with the same arguments; unknown hosts fail.
	if err := s.RevokeHost(now, space, hostA); err != nil {
		t.Fatalf("RevokeHost: %v", err)
	}
	if err := s.RevokeHost(now, space, hostA); err != nil {
		t.Fatalf("RevokeHost retry: %v", err)
	}
	if err := s.RevokeHost(now, space, "unknown-host"); !errors.Is(err, pool.ErrHostNotRegistered) {
		t.Fatalf("RevokeHost(unknown) = %v, want host not registered", err)
	}
	if err := s.HeartbeatHost(otherBindingA, now, pool.Heartbeat{Seq: 2, TTL: time.Minute}); !errors.Is(err, pool.ErrHostRevoked) {
		t.Fatalf("HeartbeatHost(other project binding) = %v, want host revoked", err)
	}
	targetReq := pool.AcquireRequest{
		RequestID: "target-revoked", TaskID: "task-target", RoleID: "builder", Revision: 1,
		HostID: hostA, InstanceID: "inst-a", TTL: time.Minute,
	}
	if _, err := s.AcquireLease(credsB, now, targetReq); !errors.Is(err, pool.ErrHostRevoked) {
		t.Fatalf("AcquireLease(target revoked host) = %v, want host revoked", err)
	}

	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := pool.RestoreState(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.HeartbeatHost(credsA, now, pool.Heartbeat{Seq: 100, TTL: time.Minute}); !errors.Is(err, pool.ErrHostRevoked) {
		t.Fatalf("late HeartbeatHost(revoked) = %v, want host revoked", err)
	}
	if _, err := restored.ValidateLease(instCredsA, now, oldLease.LeaseID); !errors.Is(err, pool.ErrHostRevoked) {
		t.Fatalf("ValidateLease(old revoked host) = %v, want host revoked", err)
	}
	if _, err := restored.AcquireLease(credsA, now, oldReq); !errors.Is(err, pool.ErrHostRevoked) {
		t.Fatalf("replay AcquireLease(old revoked host) = %v, want host revoked", err)
	}
	if err := restored.RegisterTrustedBinding(now, pool.TrustedBinding{
		SpaceID: space, ProjectID: "project-new", HostID: hostA,
		Kind: pool.HostKindRoleCapable, CrossMachine: true, Access: pool.AccessExecute,
	}); !errors.Is(err, pool.ErrHostRevoked) {
		t.Fatalf("re-register revoked binding = %v, want host revoked", err)
	}

	// Host B still serves capacity; the old task stays single-active until
	// its lease expires, while a new task can run on host B.
	if view, err := restored.QueryRole(credsB, now, builder); err != nil || view.OnlineInstances != 1 || view.AvailableCapacity != 1 {
		t.Fatalf("QueryRole(host B after revoke) = %+v, %v", view, err)
	}
	if _, err := restored.AcquireLease(credsB, now, pool.AcquireRequest{
		RequestID: "redispatch-old", TaskID: "task-old", RoleID: "builder", Revision: 1,
		HostID: hostB, InstanceID: "inst-b", TTL: time.Minute,
	}); !errors.Is(err, pool.ErrTaskAlreadyActive) {
		t.Fatalf("redispatch old task = %v, want task already active", err)
	}
	newLease, err := restored.AcquireLease(credsB, now, pool.AcquireRequest{
		RequestID: "fresh", TaskID: "task-fresh", RoleID: "builder", Revision: 1,
		HostID: hostB, InstanceID: "inst-b", TTL: time.Minute,
	})
	if err != nil || newLease.HostID != hostB {
		t.Fatalf("AcquireLease(host B new task) = %+v, %v", newLease, err)
	}

	// Authorization refresh does not clear revocation.
	refreshedAt := now.Add(2 * time.Second)
	if err := restored.GrantAuthorization(refreshedAt, pool.Grant{
		SpaceID: space, ProjectID: "project", Generation: 2, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("GrantAuthorization(gen 2): %v", err)
	}
	credsA2 := pool.Credentials{SpaceID: space, ProjectID: "project", HostID: hostA, Generation: 2}
	if err := restored.HeartbeatHost(credsA2, refreshedAt, pool.Heartbeat{Seq: 200, TTL: time.Minute}); !errors.Is(err, pool.ErrHostRevoked) {
		t.Fatalf("HeartbeatHost(revoked after refresh) = %v, want host revoked", err)
	}
	credsB2 := pool.Credentials{SpaceID: space, ProjectID: "project", HostID: hostB, Generation: 2}
	instCredsB2 := pool.InstanceCredentials{SpaceID: space, ProjectID: "project", HostID: hostB, InstanceID: "inst-b", Generation: 2}
	if err := restored.HeartbeatHost(credsB2, refreshedAt, pool.Heartbeat{Seq: 2, TTL: time.Minute}); err != nil {
		t.Fatalf("HeartbeatHost(B after refresh): %v", err)
	}
	if err := restored.HeartbeatInstance(instCredsB2, refreshedAt, pool.Heartbeat{Seq: 2, TTL: time.Minute}); err != nil {
		t.Fatalf("HeartbeatInstance(B after refresh): %v", err)
	}
	if lease, err := restored.AcquireLease(credsB2, refreshedAt, pool.AcquireRequest{
		RequestID: "after-refresh", TaskID: "task-after-refresh", RoleID: "builder", Revision: 1,
		HostID: hostB, InstanceID: "inst-b", TTL: time.Minute,
	}); err != nil || lease.HostID != hostB {
		t.Fatalf("AcquireLease(host B after refresh) = %+v, %v", lease, err)
	}
}
