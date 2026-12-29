package backend

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

type professionFixture struct {
	*webTestServer
	cookie  *http.Cookie
	session WebSessionOut
}

func newProfessionFixture(t *testing.T, config Config) professionFixture {
	t.Helper()
	svc, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	s := openManagersWeb(t, svc)
	cookie, session, _, _ := s.session(nil)
	return professionFixture{s, cookie, session}
}

func (f professionFixture) call(name string, args map[string]any, status int, dest any) {
	f.t.Helper()
	resp, raw := f.callWebAPI(f.cookie, f.session.CSRF, name, args, nil)
	if resp.StatusCode != status {
		f.t.Fatalf("%s status %d, want %d: %.400s", name, resp.StatusCode, status, raw)
	}
	if dest != nil {
		if err := uiprotocol.DecodeStrict(raw, dest); err != nil {
			f.t.Fatalf("%s: %v %.200s", name, err, raw)
		}
	}
}

func (f professionFixture) roles(goal string, args map[string]any, status int) uiprotocol.ProfessionOut {
	f.t.Helper()
	name := uiprotocol.FuncProfessionsRead
	if args["action"] != nil {
		name = uiprotocol.FuncProfessionsApply
	}
	bound := map[string]any{"goal_id": goal, "expected_workspace_id": f.svc.boardWorkspaceID(), "expected_backend_instance_id": f.session.InstanceID}
	for k, v := range args {
		bound[k] = v
	}
	var out uiprotocol.ProfessionOut
	if status == 200 {
		f.call(name, bound, status, &out)
	} else {
		f.call(name, bound, status, nil)
	}
	return out
}

func professionConfig(t *testing.T, url string) Config {
	state := t.TempDir()
	return Config{Workspace: t.TempDir(), StateDir: state, Token: webTestNativeToken, ChatGoalAdviser: true,
		BudgetSettingsPath: filepath.Join(state, "budget.json"),
		L3:                 &l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{BaseURL: url, Model: "fixture-model"}}}
}

// The capture endpoint checks the actual outgoing message boundary; role tokens
// in a receipt alone would not detect leaked, missing or duplicated instructions.
func TestProfessionPerGoalTurnAndRollback(t *testing.T) {
	requests := make(chan string, 8)
	release := make(chan struct{}, 1)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content, _ := io.ReadAll(r.Body)
		requests <- string(content)
		select {
		case <-r.Context().Done():
			return
		case <-release:
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"fixture-model","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"检查完毕。"}}]}`)
	}))
	t.Cleanup(model.Close)
	cfg := professionConfig(t, model.URL)
	f := newProfessionFixture(t, cfg)
	_, a := newChatProposalGoal(t, f.svc, nil)
	_, b := newChatProposalGoal(t, f.svc, nil)
	c := f.roles(a.ID, nil, 200)
	if c.Model != "fixture-model" || c.Active != nil || len(c.Versions) != 2 {
		t.Fatalf("unexpected initial catalog: %+v", c)
	}
	const first = "甲版岗位-检验"
	const second = "乙版岗位-检验"
	serial := 0
	apply := func(action string, v uiprotocol.ProfessionVersion, text string) {
		t.Helper()
		serial++
		args := map[string]any{"action": action, "command_id": fmt.Sprint("apply-", serial), "confirmed": true, "expected_revision": c.Revision, "package_id": v.PackageID}
		if action == "import" {
			args["text"], args["source"], args["name"] = text, "SOUL.md", "核查员"
		} else {
			args["sha256"] = v.SHA256
		}
		c = f.roles(a.ID, args, 200)
	}
	apply("import", uiprotocol.ProfessionVersion{}, first)
	if c.Imported == nil || c.Imported.Version != 1 || c.Active != nil || c.Text != "" {
		t.Fatal(c)
	}
	v1 := *c.Imported
	apply("activate", v1, "")
	apply("import", v1, second)
	v2 := *c.Imported
	if v2.Version != 2 || *c.Active != v1 {
		t.Fatal(c)
	}
	apply("import", v1, first)
	if *c.Imported != v1 || len(c.Versions) != 4 {
		t.Fatal("duplicate was not identified", c)
	}
	other := f.roles(b.ID, nil, 200)
	if other.Active != nil || other.LastUsed != nil {
		t.Fatal("goal leaked")
	}
	turn := func(goal, ref, text, want, forbid string, onStart func()) uiprotocol.ChatOut {
		t.Helper()
		var out uiprotocol.ChatOut
		f.call(uiprotocol.FuncChatSend, map[string]any{"goal_id": goal, "conversation_ref": ref, "agent_ref": "l3-model", "text": text, "command_id": "turn-" + text, "expected_backend_instance_id": f.session.InstanceID}, 200, &out)
		select {
		case req := <-requests:
			if onStart != nil {
				onStart()
			}
			release <- struct{}{}
			if (want != "" && strings.Count(req, want) != 1) || strings.Contains(req, forbid) || (want == "" && strings.Contains(req, "岗位-检验")) {
				t.Fatalf("unexpected instructions for %s", text)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("turn not sent, %+v", out)
		}
		deadline := time.Now().Add(4 * time.Second)
		for {
			var next uiprotocol.ChatOut
			f.call(uiprotocol.FuncChatGet, map[string]any{"goal_id": goal, "conversation_ref": out.ConversationRef}, 200, &next)
			out = next
			if out.Stage == "idle" {
				break
			}
			if out.Stage == "failed" || time.Now().After(deadline) {
				t.Fatalf("turn failed: %+v", out)
			}
			time.Sleep(5 * time.Millisecond)
		}
		raw, _ := json.Marshal(out)
		if bytes.Contains(raw, []byte("岗位-检验")) || (want == "") != (out.Profession == nil) || (want != "" && out.Profession.SHA256 != professionSHA(want)) {
			t.Fatalf("wrong receipt: %+v", out)
		}
		return out
	}
	start := turn(a.ID, "", "ONE", first, second, func() { apply("activate", v2, "") })
	turn(a.ID, start.ConversationRef, "TWO", second, "ONE", nil)
	turn(b.ID, "", "OTHER", "", second, nil)
	apply("activate", v1, "")
	turn(a.ID, start.ConversationRef, "THREE", first, "TWO", nil)
	apply("disable", v1, "")
	turn(a.ID, start.ConversationRef, "FOUR", "", "THREE", nil)
	if c = f.roles(a.ID, nil, 200); c.LastUsed == nil || *c.LastUsed != v1 || c.Active != nil {
		t.Fatal(c)
	}
	reopened := newProfessionFixture(t, cfg)
	reloaded := reopened.roles(a.ID, map[string]any{"sha256": v2.SHA256, "package_id": v2.PackageID}, 200)
	if reloaded.Text != second || len(reloaded.Versions) != 4 || reloaded.Active != nil || *reloaded.LastUsed != v1 {
		t.Fatal("restart lost the original version")
	}
	dir, err := f.svc.professionDirectory(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, v1.SHA256+".md"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if c = f.roles(a.ID, map[string]any{"sha256": v2.SHA256}, 200); c.Text != second {
		t.Fatal("did not isolate inactive content")
	}
	f.roles(a.ID, map[string]any{"sha256": v1.SHA256}, 409)
}

// Imports and model calls are independent explicit operations. A malformed
// upload, another workspace, a stale revision and a remote L3 must all fail closed.
func TestProfessionAdmissionAndPrivateStorage(t *testing.T) {
	cfg := professionConfig(t, "https://example.invalid/v1")
	f := newProfessionFixture(t, cfg)
	_, g := newChatProposalGoal(t, f.svc, nil)
	before := f.roles(g.ID, nil, 200)
	if before.Model != "" {
		t.Fatal("non-local model offered")
	}
	f.roles(g.ID, map[string]any{"expected_workspace_id": "another-workspace"}, 403)
	f.roles(g.ID, map[string]any{"expected_backend_instance_id": "different-instance"}, 409)
	f.roles(g.ID, map[string]any{"action": "import", "expected_revision": before.Revision}, 400)
	args := map[string]any{"action": "import", "name": "客服", "command_id": "role", "source": "support-responder.md", "confirmed": true, "expected_revision": before.Revision}
	for _, input := range []string{"  ", "nul\x00", strings.Repeat("x", 32769), "\ufffd", "password=not-a-role"} {
		args["text"] = input
		f.roles(g.ID, args, 400)
	}
	args["text"] = "---\nname: support\n---\n# 中文接待参考"
	args["source"] = "../SOUL.md"
	f.roles(g.ID, args, 400)
	args["source"] = "support-responder.md"
	imported := f.roles(g.ID, args, 200)
	if imported.Active != nil || len(imported.Versions) != 3 || imported.Imported == nil {
		t.Fatal("import did not remain inactive")
	}
	f.roles(g.ID, args, 409)
	v := *imported.Imported
	f.roles(g.ID, map[string]any{"action": "activate", "expected_revision": imported.Revision, "command_id": "activate", "package_id": v.PackageID, "sha256": v.SHA256, "confirmed": true}, statusFor(uiprotocol.CodeCapabilityUnavailable))
	copyConfig := cfg
	copyConfig.Workspace = t.TempDir()
	copyConfig.WorkspaceID = f.svc.boardWorkspaceID()
	other := newProfessionFixture(t, copyConfig)
	if got := other.roles(g.ID, nil, 200); len(got.Versions) != 2 {
		t.Fatal("reused logical workspace ID leaked a private role into another project")
	}
	dir, err := f.svc.professionDirectory(false)
	if err != nil {
		t.Fatal(err)
	}
	if stat, err := os.Stat(filepath.Join(dir, v.SHA256+".md")); err != nil || !stat.Mode().IsRegular() {
		t.Fatalf("missing immutable snapshot: %v", err)
	}
	inside := cfg
	inside.StateDir = filepath.Join(cfg.Workspace, ".teda")
	local := newProfessionFixture(t, inside)
	_, unsafeGoal := newChatProposalGoal(t, local.svc, nil)
	local.roles(unsafeGoal.ID, nil, 409)
}
