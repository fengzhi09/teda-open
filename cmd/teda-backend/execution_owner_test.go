//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"teda/internal/boxlite"
	"teda/internal/l2config"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type ownerProcessFixture struct {
	binary string
	env    []string
	init   *l2config.InitResult
}

func newOwnerProcessFixture(t *testing.T, binary string, registration *l2config.BoxLiteConfig) *ownerProcessFixture {
	t.Helper()
	root := t.TempDir()
	project, checks := filepath.Join(root, "project"), filepath.Join(root, "checks")
	for _, dir := range []string{project, checks} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		filepath.Join(project, "inventory.txt"): "zero\n",
		filepath.Join(checks, "check.js"):       "process.exit(0);\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	isolation := l2config.IsolationDocker
	if registration != nil {
		isolation = l2config.IsolationBoxLite
	}
	init, err := l2config.Init(l2config.InitOptions{
		Base: filepath.Join(root, "service"), Workspaces: []string{project},
		Profiles: []string{l2config.AgentCodex}, Checks: checks, Allow: []string{"inventory.txt"},
		Isolation: isolation, BoxLite: registration,
	})
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.Mkdir(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The out-of-scope verifier must not try to pull an image.
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte("#!/bin/sh\nexit 125\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	f := &ownerProcessFixture{binary: binary, init: init, env: []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + root,
		"XDG_DATA_HOME=" + filepath.Join(root, "data"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
	}}
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(init.Base, "execution-owner", ownerDiscovery)); err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 58*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "stop-owner", "--config", init.ConfigPath)
		cmd.Env = f.env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("stop execution owner: %v\n%s", err, out)
		}
	})
	return f
}

func (f *ownerProcessFixture) command(ctx context.Context, extra ...string) *exec.Cmd {
	args := []string{"serve", "--config", f.init.ConfigPath}
	cmd := exec.CommandContext(ctx, f.binary, append(args, extra...)...)
	cmd.Env = f.env
	return cmd
}

func (f *ownerProcessFixture) serve(t *testing.T) (readiness, *exec.Cmd, <-chan struct{}) {
	t.Helper()
	cmd := f.command(t.Context())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lineCh := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		lineCh <- line
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	select {
	case line := <-lineCh:
		var ready readiness
		if err := json.Unmarshal([]byte(line), &ready); err != nil {
			<-done
			t.Fatalf("readiness %q: %v\n%s", line, err, stderr.String())
		}
		return ready, cmd, done
	case <-time.After(35 * time.Second):
		t.Fatal("relay startup timeout")
		return readiness{}, nil, nil
	}
}

func (f *ownerProcessFixture) owner(t *testing.T) executionOwnerRecord {
	t.Helper()
	owner, err := readExecutionOwnerRecord(filepath.Join(f.init.Base, "execution-owner"))
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

func (f *ownerProcessFixture) client(t *testing.T) *uiclient.Client {
	t.Helper()
	conn, err := l2config.ReadConnection(f.init.ConnectionPath)
	if err != nil {
		t.Fatal(err)
	}
	c, err := uiclient.New(uiclient.Config{
		URL: conn.URL, Token: conn.Token, InstanceID: conn.BackendInstanceID, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func expectOwnerCommandFailure(t *testing.T, cmd *exec.Cmd, reason string) {
	t.Helper()
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), reason) {
		t.Fatalf("expected start rejection %q: %v\n%s", reason, err, out)
	}
}

func TestManagedExecutionOwner(t *testing.T) {
	if !executionOwnerSupported {
		t.Skip("private Unix owner channel")
	}
	binary := filepath.Join(t.TempDir(), "teda-backend")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build backend: %v\n%s", err, out)
	}
	t.Run("identity-and-reconnect", func(t *testing.T) {
		f := newOwnerProcessFixture(t, binary, nil)
		ready, relay, done := f.serve(t)
		owner := f.owner(t)
		if owner.PID == relay.Process.Pid || owner.Instance != ready.BackendInstanceID {
			t.Fatalf("distinct process identity required: owner=%d relay=%d", owner.PID, relay.Process.Pid)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		expectOwnerCommandFailure(t, f.command(ctx), "连接代理锁")
		client := f.client(t)
		var caps uiprotocol.CapabilitiesOut
		if err := client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
			t.Fatal(err)
		}
		instance, err := client.OpenWeb(ctx)
		if err != nil || instance != owner.Instance {
			t.Fatalf("native browser authorization through public host: %q, %v", instance, err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+ready.Address+ownerControlPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(ownerAuthHeader, owner.Nonce)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("public control path status %d", resp.StatusCode)
		}
		if err := relay.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		<-done
		ownerPath := filepath.Join(f.init.Base, "execution-owner", ownerDiscovery)
		raw, err := os.ReadFile(ownerPath)
		if err != nil {
			t.Fatal(err)
		}
		heldPath := ownerPath + ".held"
		if err := os.Rename(ownerPath, heldPath); err != nil {
			t.Fatal(err)
		}
		defer os.Rename(heldPath, ownerPath)
		expectOwnerCommandFailure(t, f.command(ctx), "登记不可核对")
		if err := os.Rename(heldPath, ownerPath); err != nil {
			t.Fatal(err)
		}
		foreign := owner
		foreign.Instance += "-foreign"
		bad, err := json.Marshal(foreign)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ownerPath, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if current, err := readExecutionOwnerRecord(filepath.Dir(ownerPath)); err == nil && current == foreign {
				_ = os.WriteFile(ownerPath, raw, 0o600)
			}
		})
		expectOwnerCommandFailure(t, f.command(ctx), "身份不可核对")
		if err := os.WriteFile(ownerPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		reconnected, relay2, done2 := f.serve(t)
		if reconnected != ready || f.owner(t) != owner {
			t.Fatalf("reconnect moved the original owner: before=%+v after=%+v", ready, reconnected)
		}
		if err := client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
			t.Fatal(err)
		}
		if err := relay2.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		<-done2
		if f.owner(t) != owner {
			t.Fatal("graceful relay shutdown stopped the owner")
		}
		expectOwnerCommandFailure(t, f.command(ctx, "--chat-turn-timeout", "1m"), "拒绝接入")
		// Changing the connection credential revokes the old owner even with no relay left.
		conn, err := l2config.ReadConnection(f.init.ConnectionPath)
		if err != nil {
			t.Fatal(err)
		}
		conn.Token, err = l2config.NewToken()
		if err != nil {
			t.Fatal(err)
		}
		if err := l2config.WriteConnection(f.init.ConnectionPath, conn); err != nil {
			t.Fatal(err)
		}
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			if _, err := os.Stat(ownerPath); errors.Is(err, os.ErrNotExist) {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("connection revocation did not retire the owner")
			case <-tick.C:
			}
		}
		replacement, _, _ := f.serve(t)
		if replacement.BackendInstanceID == owner.Instance || f.owner(t).PID == owner.PID {
			t.Fatal("old authorization received a new relay attachment")
		}
		t.Logf("owner PID %d survived relay SIGKILL and SIGTERM; missing identity, foreign identity, conflicting flags and concurrent relays refused", owner.PID)
	})
	t.Run("owner-suspension-and-crash", func(t *testing.T) {
		f := newOwnerProcessFixture(t, binary, nil)
		ready, relay, done := f.serve(t)
		owner := f.owner(t)
		proc, err := os.FindProcess(owner.PID)
		if err != nil {
			t.Fatal(err)
		}
		if err := proc.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		defer proc.Signal(syscall.SIGCONT)
		select {
		case <-done:
			t.Fatal("unresponsive owner caused the relay to exit")
		case <-time.After(2200 * time.Millisecond):
		}
		if err := proc.Signal(syscall.SIGCONT); err != nil {
			t.Fatal(err)
		}
		client := f.client(t)
		var caps uiprotocol.CapabilitiesOut
		if err := client.Call(t.Context(), uiprotocol.FuncCapabilitiesGet, nil, &caps); err != nil {
			t.Fatal(err)
		}
		if err := proc.Kill(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
			if relay.ProcessState == nil || relay.ProcessState.ExitCode() == 0 {
				t.Fatalf("owner crash exited as normal shutdown: %v", relay.ProcessState)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("relay still occupying the public endpoint after owner crash")
		}
		replacement, cleanRelay, cleanDone := f.serve(t)
		if ready.BackendInstanceID == replacement.BackendInstanceID {
			t.Fatal("new owner reused crashed identity")
		}
		stop := exec.CommandContext(t.Context(), f.binary, "stop-owner", "--config", f.init.ConfigPath)
		stop.Env = f.env
		if out, err := stop.CombinedOutput(); err != nil {
			t.Fatalf("stop owner: %v\n%s", err, out)
		}
		select {
		case <-cleanDone:
			if !cleanRelay.ProcessState.Success() {
				t.Fatalf("normal owner stop reported a failure: %v", cleanRelay.ProcessState)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("relay still serving after confirmed owner retirement")
		}
	})

	t.Run("boxlite-single-command", func(t *testing.T) { testBoxLiteSingleCommand(t, binary) })

	t.Run("boxlite-in-flight", func(t *testing.T) {
		path := os.Getenv("TEDA_BOXLITE_TEST_REGISTRATION")
		if path == "" {
			t.Skip("set TEDA_BOXLITE_TEST_REGISTRATION to a local pinned BoxLite registration")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var reg boxlite.Registration
		if err := json.Unmarshal(raw, &reg); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int32
		entered, release, answered := make(chan struct{}), make(chan struct{}), make(chan struct{})
		releaseOpen := true
		defer func() {
			if releaseOpen {
				close(release)
			}
		}()
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload struct {
				Model string `json:"model"`
			}
			if r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Model != "teda-owner-fixture" {
				t.Error("unexpected local model request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if n := calls.Add(1); n != 1 {
				t.Errorf("original model request was repeated: %d", n)
				w.WriteHeader(http.StatusConflict)
				return
			}
			close(entered)
			select {
			case <-r.Context().Done():
				t.Error("in-flight model request canceled when the relay exited")
				return
			case <-release:
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"owner-fixture\"}}\n\n")
			fmt.Fprint(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"id\":\"answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"RUN-SURVIVED-RELAY-DEATH\"}]}}\n\n")
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"owner-fixture\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
			close(answered)
		}))
		t.Cleanup(model.Close)
		f := newOwnerProcessFixture(t, binary, &l2config.BoxLiteConfig{
			Runtime: reg, Models: map[string]l2config.BoxLiteModel{
				l2config.AgentCodex: {Endpoint: model.URL + "/v1/responses", Model: "teda-owner-fixture"},
			},
		})
		ready, relay, done := f.serve(t)
		client := f.client(t)
		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Second)
		defer cancel()
		var task uiprotocol.TaskDetailOut
		args := uiprotocol.TasksSubmitArgs{
			CommandID: "owner-inflight", Goal: "Reply RUN-SURVIVED-RELAY-DEATH. Leave the workspace files as is.",
			GoalMode: uiprotocol.TaskGoalHost, ProfileRef: f.init.Profiles[0], WorkspaceRef: f.init.Workspaces[0],
			VerifierRef: f.init.Verifiers[0], DeadlineSeconds: 80, ExpectedBackendInstanceID: ready.BackendInstanceID,
			ReadRefs: []string{},
		}
		if err := client.Call(ctx, uiprotocol.FuncTasksSubmit, args, &task); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-ctx.Done():
			_ = client.Call(t.Context(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: task.TaskID}, &task)
			t.Fatalf("BoxLite model request did not arrive, task=%+v", task)
		}
		var before uiprotocol.TasksEventsOut
		if err := client.Call(ctx, uiprotocol.FuncTasksEvents, uiprotocol.TasksEventsArgs{TaskID: task.TaskID, Limit: 200}, &before); err != nil {
			t.Fatal(err)
		}
		owner := f.owner(t)
		if err := relay.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		<-done
		close(release)
		releaseOpen = false
		select {
		case <-answered:
		case <-ctx.Done():
			t.Fatal("owner did not receive model reply while relay was down")
		}
		reconnected, _, _ := f.serve(t)
		if reconnected != ready || f.owner(t) != owner {
			t.Fatal("original runtime identity changed")
		}
		wrong := args
		wrong.ExpectedBackendInstanceID += "-foreign"
		var ignored uiprotocol.TaskDetailOut
		err = client.Call(ctx, uiprotocol.FuncTasksSubmit, wrong, &ignored)
		var rejected *uiclient.Error
		if !errors.As(err, &rejected) || rejected.Code != uiprotocol.CodeBackendChanged {
			t.Fatalf("foreign backend identity accepted: %v", err)
		}
		var after uiprotocol.TasksEventsOut
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			if err := client.Call(ctx, uiprotocol.FuncTasksEvents, uiprotocol.TasksEventsArgs{TaskID: task.TaskID, AfterSeq: before.NextSeq, Limit: 200}, &after); err != nil {
				t.Fatal(err)
			}
			completed := false
			for _, event := range after.Events {
				if event.Seq <= before.NextSeq || event.Run != task.Runs[0].Run || event.Epoch != task.GrantEpoch {
					t.Fatalf("foreign or repeated event after reconnect: %+v", event)
				}
				if event.Dispatch != nil && event.Dispatch.Status == "reported" {
					completed = true
				}
			}
			if completed {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("no completion receipt from original dispatch: %+v", after)
			case <-tick.C:
			}
		}
		var replay uiprotocol.TaskDetailOut
		if err := client.Call(ctx, uiprotocol.FuncTasksSubmit, args, &replay); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 1 || replay.TaskID != task.TaskID || replay.Attempts != 1 ||
			len(replay.Runs) != 1 || replay.Runs[0].Run != task.Runs[0].Run || replay.Runs[0].GrantEpoch != task.GrantEpoch {
			t.Fatalf("original delegation changed or repeated: calls=%d task=%+v", calls.Load(), replay)
		}
		t.Logf("owner PID %d, original task %s and run %s, cursor %d recovered through %d with one model request", owner.PID, task.TaskID, replay.Runs[0].Run, before.NextSeq, after.NextSeq)
	})
}
