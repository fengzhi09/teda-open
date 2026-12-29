package backendlaunch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/interactionbridge"
	"teda/internal/uiclient"
)

func TestInteractionMCPCanceledLaunchSettlesIssuedLease(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		name := "cancel"
		if deadline {
			name = "deadline"
		}
		for _, nativeClient := range []bool{false, true} {
			clientName := "url"
			if nativeClient {
				clientName = "client"
			}
			t.Run(name+"/"+clientName, func(t *testing.T) { testInteractionMCPCanceledLaunchSettlesIssuedLease(t, deadline, nativeClient) })
		}
	}
}

func testInteractionMCPCanceledLaunchSettlesIssuedLease(t *testing.T, deadline, nativeClient bool) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux 启动标记使用 shell")
	}
	env := newRealInteractionTestEnv(t, true)
	binary := filepath.Join(t.TempDir(), "teda-mcp")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n: > \"$0.started\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	req := interactionbridge.IssueLeaseRequest{
		ExpectedBackendInstanceID: env.svc.InstanceID(), WorkspaceID: env.wsID,
		GoalID: env.goal.ID, GoalRevision: env.goal.Revision, ClientID: "other-client",
	}
	other, err := env.svc.IssueInteractionMCPBridgeLease(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}

	issued, release, requestCanceled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	handler := env.svc.Handler(backend.HandlerOptions{})
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != interactionbridge.PathIssue {
			handler.ServeHTTP(w, r)
			return
		}
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, r)
		if reply.Code != http.StatusOK {
			w.WriteHeader(reply.Code)
			return
		}
		close(issued)
		select {
		case <-r.Context().Done():
			close(requestCanceled)
			return
		case <-release:
		}
		for k, values := range reply.Header() {
			w.Header()[k] = values
		}
		w.WriteHeader(reply.Code)
		_, _ = w.Write(reply.Body.Bytes())
	}))
	defer gate.Close()

	ctx, cancel := context.WithCancel(t.Context())
	if deadline {
		cancel()
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	}
	defer cancel()
	result := make(chan error, 1)
	opts := InteractionMCPOptions{
		NativeBackendURL: gate.URL, NativeBackendToken: testInteractionNativeToken,
		ExpectedBackendInstanceID: env.svc.InstanceID(), WorkspaceID: env.wsID,
		WorkspaceDir: env.wsDir, StateDir: env.stateDir, GoalID: env.goal.ID, GoalRevision: env.goal.Revision,
		Binary: binary, TempRoot: env.tempRoot, Transport: InteractionMCPTransportStdio,
	}
	if nativeClient {
		opts.NativeClient, err = uiclient.New(uiclient.Config{URL: gate.URL, Token: testInteractionNativeToken, InstanceID: env.svc.InstanceID()})
		if err != nil {
			t.Fatal(err)
		}
		opts.NativeBackendURL, opts.NativeBackendToken = "", ""
	}
	go func() {
		session, err := LaunchInteractionMCP(ctx, opts)
		if session != nil {
			_ = session.Close(context.Background())
		}
		result <- err
	}()
	select {
	case <-issued:
	case err := <-result:
		t.Fatalf("launch returned before server committed issue: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("issue did not reach the response barrier")
	}
	if deadline {
		<-ctx.Done()
	} else {
		cancel()
	}
	select {
	case <-requestCanceled:
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case err = <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled launch did not settle its lease")
	}
	if !env.svc.RevokeInteractionMCPBridgeLease(other.LeaseID) {
		t.Fatal("canceled launch revoked an unrelated client of the same goal")
	}
	if left := env.svc.RevokeInteractionMCPBridgeGoal(env.goal.ID); left != 0 {
		t.Fatalf("canceled launch left %d live lease(s) after the server committed issue: %v", left, err)
	}
	if _, statErr := os.Stat(binary + ".started"); !os.IsNotExist(statErr) {
		t.Fatalf("canceled launch started a child: %v", statErr)
	}
	wantErr := context.Canceled
	if deadline {
		wantErr = context.DeadlineExceeded
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("canceled opening unexpectedly returned %v", err)
	}
}

func TestInteractionMCPCloseUsesIndependentRevokeDeadline(t *testing.T) {
	env := newRealInteractionTestEnv(t, true)
	lease, err := env.svc.IssueInteractionMCPBridgeLease(t.Context(), interactionbridge.IssueLeaseRequest{
		ExpectedBackendInstanceID: env.svc.InstanceID(), WorkspaceID: env.wsID, GoalID: env.goal.ID, GoalRevision: env.goal.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	handler := env.svc.Handler(backend.HandlerOptions{})
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == interactionbridge.PathRevoke {
			<-ctx.Done()
		}
		handler.ServeHTTP(w, r)
	}))
	defer gate.Close()
	session := &InteractionMCPSession{
		nativeURL: gate.URL, nativeToken: testInteractionNativeToken,
		meta:          InteractionMCPMetadata{LeaseID: lease.LeaseID, BackendInstanceID: env.svc.InstanceID()},
		revokeTimeout: 3 * time.Second, done: make(chan struct{}),
	}
	if err := session.Close(ctx); err != nil {
		t.Fatalf("parent deadline interrupted lease cleanup: %v", err)
	}
	if left := env.svc.RevokeInteractionMCPBridgeGoal(env.goal.ID); left != 0 {
		t.Fatalf("close left %d leases", left)
	}
}

func TestInteractionMCPIssueHasIndependentTimeout(t *testing.T) {
	env := newRealInteractionTestEnv(t, true)
	handler := env.svc.Handler(backend.HandlerOptions{})
	release := make(chan struct{})
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == interactionbridge.PathIssue {
			<-release
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer gate.Close()
	defer close(release)
	done := make(chan error, 1)
	go func() {
		_, err := LaunchInteractionMCP(t.Context(), InteractionMCPOptions{
			NativeBackendURL: gate.URL, NativeBackendToken: testInteractionNativeToken,
			ExpectedBackendInstanceID: env.svc.InstanceID(), WorkspaceID: env.wsID,
			WorkspaceDir: env.wsDir, StateDir: env.stateDir, GoalID: env.goal.ID, GoalRevision: env.goal.Revision,
			Binary: env.binPath, TempRoot: env.tempRoot, ReadyTimeout: 100 * time.Millisecond,
		})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("issue timeout accepted")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("issue has no independent timeout")
	}
}

func TestInteractionMCPCloseHasIndependentTimeout(t *testing.T) {
	release := make(chan struct{})
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer gate.Close()
	defer close(release)
	session := &InteractionMCPSession{
		nativeURL: gate.URL, nativeToken: testInteractionNativeToken,
		meta:          InteractionMCPMetadata{LeaseID: "lease-stalled", BackendInstanceID: "instance-stalled"},
		revokeTimeout: 100 * time.Millisecond, done: make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() { done <- session.Close(t.Context()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("stalled revoke returned success")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("close has no independent revoke timeout")
	}
	select {
	case <-session.Done():
	default:
		t.Fatal("close did not finish local cleanup")
	}
}
