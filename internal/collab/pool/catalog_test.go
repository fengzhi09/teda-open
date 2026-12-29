package pool_test

import (
	"errors"
	"testing"
	"time"

	"teda/internal/collab/pool"
)

func TestSpaceCatalogSharedDefinitionAndProjectGrants(t *testing.T) {
	s := newState(t, pool.Config{Mode: pool.ModeV15, CrossMachineEnabled: true})
	now := base
	space := pool.SpaceID("space")
	builder := pool.RoleRef{RoleID: "builder", Revision: 1}

	bind := func(host pool.HostID, project pool.ProjectID, access pool.AccessLevel, canViewCatalog bool) pool.Credentials {
		t.Helper()
		if err := s.RegisterTrustedBinding(now, pool.TrustedBinding{
			SpaceID: space, ProjectID: project, HostID: host,
			Kind: pool.HostKindRoleCapable, CrossMachine: true, Access: access,
			CanViewSpaceCatalog: canViewCatalog,
		}); err != nil {
			t.Fatalf("RegisterTrustedBinding(%s/%s): %v", host, project, err)
		}
		if err := s.GrantAuthorization(now, pool.Grant{
			SpaceID: space, ProjectID: project, Generation: 1, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatalf("GrantAuthorization(%s/%s): %v", host, project, err)
		}
		return pool.Credentials{SpaceID: space, ProjectID: project, HostID: host, Generation: 1}
	}

	credsA := bind("host-a", "project-a", pool.AccessExecute, false)
	credsB := bind("host-b", "project-b", pool.AccessExecute, false)
	admin := bind("host-a", "project-admin", pool.AccessView, true)

	// Hosts use independent sequence spaces and TTLs.
	if err := s.HeartbeatHost(credsA, now, pool.Heartbeat{Seq: 1, TTL: time.Minute}); err != nil {
		t.Fatalf("HeartbeatHost(A): %v", err)
	}
	if err := s.HeartbeatHost(credsB, now, pool.Heartbeat{Seq: 7, TTL: 5 * time.Minute}); err != nil {
		t.Fatalf("HeartbeatHost(B): %v", err)
	}

	// Project A defines the shared role revision and grants only itself.
	if err := s.RegisterRole(credsA, now, builder); err != nil {
		t.Fatalf("RegisterRole(A): %v", err)
	}
	if views, err := s.ListRoles(credsB, now); err != nil || len(views) != 0 {
		t.Fatalf("ListRoles(B before grant) = %+v, %v", views, err)
	}
	if _, err := s.QueryRole(credsB, now, builder); !errors.Is(err, pool.ErrRoleNotFound) {
		t.Fatalf("QueryRole(B before grant) = %v, want role not found", err)
	}
	if _, err := s.AcquireLease(credsB, now, pool.AcquireRequest{
		RequestID: "b-before", TaskID: "b-before", RoleID: "builder", Revision: 1, TTL: time.Second,
	}); !errors.Is(err, pool.ErrRoleNotFound) {
		t.Fatalf("AcquireLease(B before grant) = %v, want role not found", err)
	}
	if _, err := s.ListSpaceRoles(credsA, now); !errors.Is(err, pool.ErrUnauthorized) {
		t.Fatalf("ListSpaceRoles(ordinary A) = %v, want unauthorized", err)
	}
	if refs, err := s.ListSpaceRoles(admin, now); err != nil || len(refs) != 1 || refs[0] != builder {
		t.Fatalf("ListSpaceRoles(admin) = %+v, %v", refs, err)
	}

	// B's explicit registration shares the single definition, while each
	// project keeps its own instance capacity.
	if err := s.RegisterRole(credsB, now, builder); err != nil {
		t.Fatalf("RegisterRole(B): %v", err)
	}
	if err := s.RegisterInstance(credsA, now, pool.InstanceSpec{
		InstanceID: "inst-a", Roles: []pool.RoleRef{builder}, Capacity: 1,
	}); err != nil {
		t.Fatalf("RegisterInstance(A): %v", err)
	}
	if err := s.RegisterInstance(credsB, now, pool.InstanceSpec{
		InstanceID: "inst-b", Roles: []pool.RoleRef{builder}, Capacity: 2,
	}); err != nil {
		t.Fatalf("RegisterInstance(B): %v", err)
	}
	instA := pool.InstanceCredentials{SpaceID: space, ProjectID: "project-a", HostID: "host-a", InstanceID: "inst-a", Generation: 1}
	instB := pool.InstanceCredentials{SpaceID: space, ProjectID: "project-b", HostID: "host-b", InstanceID: "inst-b", Generation: 1}
	if err := s.HeartbeatInstance(instA, now, pool.Heartbeat{Seq: 2, TTL: time.Minute}); err != nil {
		t.Fatalf("HeartbeatInstance(A): %v", err)
	}
	if err := s.HeartbeatInstance(instB, now, pool.Heartbeat{Seq: 9, TTL: 5 * time.Minute}); err != nil {
		t.Fatalf("HeartbeatInstance(B): %v", err)
	}
	if viewA, err := s.QueryRole(credsA, now, builder); err != nil || !viewA.Visible || viewA.OnlineInstances != 1 || viewA.AvailableCapacity != 1 {
		t.Fatalf("QueryRole(A) = %+v, %v", viewA, err)
	}
	if viewB, err := s.QueryRole(credsB, now, builder); err != nil || !viewB.Visible || viewB.OnlineInstances != 1 || viewB.AvailableCapacity != 2 {
		t.Fatalf("QueryRole(B) = %+v, %v", viewB, err)
	}
	if refs, err := s.ListSpaceRoles(admin, now); err != nil || len(refs) != 1 || refs[0] != builder {
		t.Fatalf("ListSpaceRoles(admin after B grant) = %+v, %v", refs, err)
	}

	// Host A's shorter heartbeat expires while host B keeps serving capacity;
	// catalog definitions and visibility are unchanged.
	later := now.Add(2 * time.Minute)
	if viewA, err := s.QueryRole(credsA, later, builder); err != nil || !viewA.Visible || viewA.OnlineInstances != 0 || viewA.AvailableCapacity != 0 {
		t.Fatalf("QueryRole(A expired) = %+v, %v", viewA, err)
	}
	if viewB, err := s.QueryRole(credsB, later, builder); err != nil || !viewB.Visible || viewB.OnlineInstances != 1 || viewB.AvailableCapacity != 2 {
		t.Fatalf("QueryRole(B while A expired) = %+v, %v", viewB, err)
	}
	if refs, err := s.ListSpaceRoles(admin, later); err != nil || len(refs) != 1 || refs[0] != builder {
		t.Fatalf("ListSpaceRoles(admin while A expired) = %+v, %v", refs, err)
	}

	// Project revocation still denies only that project.
	if err := s.RevokeAuthorization(later, space, "project-b", 1); err != nil {
		t.Fatalf("RevokeAuthorization(B): %v", err)
	}
	if _, err := s.ListRoles(credsB, later); !errors.Is(err, pool.ErrAuthorizationRevoked) {
		t.Fatalf("ListRoles(B revoked) = %v, want authorization revoked", err)
	}
	if views, err := s.ListRoles(credsA, later); err != nil || len(views) != 1 || !views[0].Visible {
		t.Fatalf("ListRoles(A after B revoke) = %+v, %v", views, err)
	}
}

func TestLegacyV1RoleSnapshotRestoreKeepsOriginalGrants(t *testing.T) {
	legacyJSON := `{
  "version": 1,
  "config": {"mode": "v1.0"},
  "roles": {
    "4:role12:legacy-space8:legacy-a7:builder1:1": {"space_id":"legacy-space","project_id":"legacy-a","role_id":"builder","revision":1,"origin_host":"host-a"},
    "4:role12:legacy-space8:legacy-b7:builder1:1": {"space_id":"legacy-space","project_id":"legacy-b","role_id":"builder","revision":1,"origin_host":"host-b"}
  }
}`
	restored, err := pool.RestoreState([]byte(legacyJSON))
	if err != nil {
		t.Fatalf("RestoreState(legacy v1): %v", err)
	}
	now := base
	builder := pool.RoleRef{RoleID: "builder", Revision: 1}
	bind := func(project pool.ProjectID, access pool.AccessLevel, canViewCatalog bool) pool.Credentials {
		t.Helper()
		if err := restored.RegisterTrustedBinding(now, pool.TrustedBinding{
			SpaceID: "legacy-space", ProjectID: project, HostID: "legacy-host",
			Kind: pool.HostKindRoleCapable, Access: access,
			CanViewSpaceCatalog: canViewCatalog,
		}); err != nil {
			t.Fatalf("legacy RegisterTrustedBinding(%s): %v", project, err)
		}
		if err := restored.GrantAuthorization(now, pool.Grant{
			SpaceID: "legacy-space", ProjectID: project, Generation: 1, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatalf("legacy GrantAuthorization(%s): %v", project, err)
		}
		return pool.Credentials{SpaceID: "legacy-space", ProjectID: project, HostID: "legacy-host", Generation: 1}
	}
	rA := bind("legacy-a", pool.AccessExecute, false)
	rB := bind("legacy-b", pool.AccessExecute, false)
	rC := bind("legacy-c", pool.AccessExecute, false)
	rAdmin := bind("legacy-admin", pool.AccessView, true)

	if refs, err := restored.ListSpaceRoles(rAdmin, now); err != nil || len(refs) != 1 || refs[0] != builder {
		t.Fatalf("legacy ListSpaceRoles(admin) = %+v, %v", refs, err)
	}
	for _, creds := range []pool.Credentials{rA, rB} {
		if views, err := restored.ListRoles(creds, now); err != nil || len(views) != 1 || !views[0].Visible {
			t.Fatalf("legacy ListRoles(%s) = %+v, %v", creds.ProjectID, views, err)
		}
	}
	if views, err := restored.ListRoles(rC, now); err != nil || len(views) != 0 {
		t.Fatalf("legacy ListRoles(C) = %+v, %v", views, err)
	}
	if _, err := restored.QueryRole(rC, now, builder); !errors.Is(err, pool.ErrRoleNotFound) {
		t.Fatalf("legacy QueryRole(C) = %v, want role not found", err)
	}
	if err := restored.RegisterInstance(rC, now, pool.InstanceSpec{
		InstanceID: "inst-c", Roles: []pool.RoleRef{builder}, Capacity: 1,
	}); !errors.Is(err, pool.ErrRoleNotRegistered) {
		t.Fatalf("legacy RegisterInstance(C) = %v, want role not registered", err)
	}
}
