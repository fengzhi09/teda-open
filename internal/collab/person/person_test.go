package person_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"teda/internal/collab/person"
)

// capability 是本人 tester 在工程内公开的试玩能力。
var capability = person.Capability{PersonID: "tester", ProjectID: "project", Role: "tester", Kinds: []person.Kind{person.KindPlaytest}}

// playtest 是一个已登记能力、冻结产物并发出试玩请求的空间。
type playtest struct {
	space   *person.Space
	binding person.TaskBinding
	build   person.Artifact
	now     time.Time
}

// 本人动作及唯一推进：接手和证据各只推进一次，终态、失效和越权的答复不改变请求。
func TestRespondAdvancesOnce(t *testing.T) {
	t.Run("accept then submit the frozen build", func(t *testing.T) {
		p := newPlaytest(t)
		r, advanced, err := p.respond(p.accept(), p.now)
		if err != nil || !advanced || r.Status != person.StatusAccepted {
			t.Fatalf("accept: advanced=%v status=%s err=%v", advanced, r.Status, err)
		}
		if r, advanced, err = p.respond(p.accept(), p.now); err != nil || advanced || r.Status != person.StatusAccepted {
			t.Fatalf("accept again: advanced=%v status=%s err=%v", advanced, r.Status, err)
		}
		first := p.submit(p.build, "Finished on the phone.")
		if r, advanced, err = p.respond(first, p.now); err != nil || !advanced || r.Status != person.StatusCompleted || r.Evidence == nil {
			t.Fatalf("submit: advanced=%v status=%s evidence=%v err=%v", advanced, r.Status, r.Evidence, err)
		}
		if r, advanced, err = p.respond(first, p.now); err != nil || advanced || r.Status != person.StatusCompleted {
			t.Fatalf("same evidence again: advanced=%v status=%s err=%v", advanced, r.Status, err)
		}
		_, advanced, err = p.respond(p.submit(p.build, "Another run."), p.now)
		wantRefused(t, advanced, err, person.ErrConflict)
		if r, err = p.space.Result("request", p.binding, p.now); err != nil || r.Evidence == nil || r.Evidence.Note != "Finished on the phone." {
			t.Fatalf("first evidence was replaced: evidence=%v err=%v", r.Evidence, err)
		}
	})
	t.Run("reject closes the request", func(t *testing.T) {
		p := newPlaytest(t)
		if r, advanced, err := p.respond(p.reject(), p.now); err != nil || !advanced || r.Status != person.StatusRejected {
			t.Fatalf("reject: advanced=%v status=%s err=%v", advanced, r.Status, err)
		}
		_, advanced, err := p.respond(p.accept(), p.now)
		wantRefused(t, advanced, err, person.ErrRejected)
		_, advanced, err = p.respond(p.submit(p.build, "Too late."), p.now)
		wantRefused(t, advanced, err, person.ErrRejected)
	})
	t.Run("submit needs acceptance, the frozen build and required evidence", func(t *testing.T) {
		p := newPlaytest(t)
		_, advanced, err := p.respond(p.submit(p.build, "Skipped accept."), p.now)
		wantRefused(t, advanced, err, person.ErrNotAccepted)
		if _, advanced, err = p.respond(p.accept(), p.now); err != nil || !advanced {
			t.Fatalf("accept: advanced=%v err=%v", advanced, err)
		}
		partial := person.Answer{RequestID: "request", Action: person.ActionSubmit, Build: p.build, Evidence: person.Evidence{Note: "No log."}}
		_, advanced, err = p.respond(partial, p.now)
		wantRefused(t, advanced, err, person.ErrEvidenceIncomplete)
		_, advanced, err = p.respond(p.submit(person.Artifact{ID: p.build.ID, Digest: hexDigest("b")}, "Another build."), p.now)
		wantRefused(t, advanced, err, person.ErrBuildMismatch)
		if r, err := p.space.Result("request", p.binding, p.now); err != nil || r.Status != person.StatusAccepted || r.Evidence != nil {
			t.Fatalf("refused answers changed the request: status=%s evidence=%v err=%v", r.Status, r.Evidence, err)
		}
	})
	t.Run("only the invited person within the task scope can respond", func(t *testing.T) {
		p := newPlaytest(t)
		if _, advanced, err := p.space.Respond("other", p.accept(), p.binding, p.now); advanced || !errors.Is(err, person.ErrPerson) {
			t.Fatalf("another person: advanced=%v err=%v", advanced, err)
		}
		elsewhere := p.binding
		elsewhere.ProjectID = "another-project"
		if _, advanced, err := p.space.Respond("tester", p.accept(), elsewhere, p.now); advanced || !errors.Is(err, person.ErrCrossBinding) {
			t.Fatalf("another project: advanced=%v err=%v", advanced, err)
		}
		if r, err := p.space.Result("request", p.binding, p.now); err != nil || r.Status != person.StatusPending {
			t.Fatalf("foreign answers changed the request: status=%s err=%v", r.Status, err)
		}
	})
	t.Run("expired or revoked requests yield no valid evidence", func(t *testing.T) {
		p := newPlaytest(t)
		_, advanced, err := p.respond(p.accept(), p.now.Add(2*time.Hour))
		wantRefused(t, advanced, err, person.ErrExpired)
		if _, advanced, err = p.respond(p.accept(), p.now); err != nil || !advanced {
			t.Fatalf("accept: advanced=%v err=%v", advanced, err)
		}
		if _, advanced, err = p.respond(p.submit(p.build, "Finished."), p.now); err != nil || !advanced {
			t.Fatalf("submit: advanced=%v err=%v", advanced, err)
		}
		if err = p.space.Revoke("tester", "project", "tester", p.now); err != nil {
			t.Fatal(err)
		}
		if _, err = p.space.Bind(capability, p.now); err != nil {
			t.Fatal(err)
		}
		if r, err := p.space.Result("request", p.binding, p.now); r.Evidence != nil || !errors.Is(err, person.ErrRevoked) {
			t.Fatalf("evidence survived revocation and re-binding: evidence=%v err=%v", r.Evidence, err)
		}
	})
}

// 换版与恢复：同标识换摘要后旧请求和旧证据失效，换回原产物也不恢复；
// 重复登记当前产物不换代，不影响新请求。
func TestRefreezeKeepsSupersededRequestDown(t *testing.T) {
	p := newPlaytest(t)
	if _, advanced, err := p.respond(p.accept(), p.now); err != nil || !advanced {
		t.Fatalf("accept: advanced=%v err=%v", advanced, err)
	}
	if _, advanced, err := p.respond(p.submit(p.build, "Finished."), p.now); err != nil || !advanced {
		t.Fatalf("submit: advanced=%v err=%v", advanced, err)
	}
	replacement := person.Artifact{ID: p.build.ID, Digest: hexDigest("b")}
	if err := p.space.Freeze(p.binding, replacement, p.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if r, err := p.space.Result("request", p.binding, p.now); r.Evidence != nil || !errors.Is(err, person.ErrSuperseded) {
		t.Fatalf("replaced build kept old evidence valid: evidence=%v err=%v", r.Evidence, err)
	}
	_, advanced, err := p.respond(p.submit(p.build, "Late run."), p.now)
	wantRefused(t, advanced, err, person.ErrSuperseded)

	p.restart(t)
	if err := p.space.Freeze(p.binding, p.build, p.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if r, err := p.space.Result("request", p.binding, p.now); r.Evidence != nil || !errors.Is(err, person.ErrSuperseded) {
		t.Fatalf("restored build revived the old request: status=%s evidence=%v err=%v", r.Status, r.Evidence, err)
	}
	if _, created, err := p.space.Invite(p.invite("fresh"), p.binding, p.now); err != nil || !created {
		t.Fatalf("fresh invite on the restored build: created=%v err=%v", created, err)
	}
	if err := p.space.Freeze(p.binding, p.build, p.now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if r, err := p.space.Result("fresh", p.binding, p.now); err != nil || r.Status != person.StatusPending || r.Evidence != nil {
		t.Fatalf("re-registering the current build changed the fresh request: status=%s evidence=%v err=%v", r.Status, r.Evidence, err)
	}
}

// 去重回放：合并进原请求的邀请编号随原请求持久化，原请求结束后同号同参仍回到原请求，
// 同号异参冲突，都不另建请求。要求证据的成员集合不等价时拒绝合并或历史别名，且不留下别名。
func TestMergedInviteReplayStaysOnOriginal(t *testing.T) {
	t.Run("replay after rejection", func(t *testing.T) {
		p := newPlaytest(t)
		if r, created, err := p.space.Invite(p.invite("duplicate"), p.binding, p.now); err != nil || created || r.RequestID != "request" {
			t.Fatalf("second invite did not merge: id=%s created=%v err=%v", r.RequestID, created, err)
		}
		p.restart(t)
		if _, advanced, err := p.respond(p.reject(), p.now); err != nil || !advanced {
			t.Fatalf("reject: advanced=%v err=%v", advanced, err)
		}
		for _, id := range []string{"duplicate", "request"} {
			if r, created, err := p.space.Invite(p.invite(id), p.binding, p.now); err != nil || created || r.RequestID != "request" || r.Status != person.StatusRejected {
				t.Fatalf("replay %s after rejection: id=%s status=%s created=%v err=%v", id, r.RequestID, r.Status, created, err)
			}
		}
		if len(p.space.Requests) != 1 {
			t.Fatalf("replays created requests: %d", len(p.space.Requests))
		}
		other := p.invite("duplicate")
		other.Purpose = "Try another build."
		if _, _, err := p.space.Invite(other, p.binding, p.now); !errors.Is(err, person.ErrConflict) {
			t.Fatalf("merged invite with other arguments: err=%v", err)
		}
		if _, created, err := p.space.Invite(p.invite("again"), p.binding, p.now); err != nil || !created {
			t.Fatalf("new invite after rejection: created=%v err=%v", created, err)
		}
	})
	t.Run("required changes conflict without alias", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			required []string
		}{
			{"append", []string{"log", "replay"}},
			{"replace", []string{"report"}},
			{"drop", []string{}},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				p := newPlaytest(t)
				changed := p.invite("changed")
				changed.Required = tc.required
				if _, _, err := p.space.Invite(changed, p.binding, p.now); !errors.Is(err, person.ErrConflict) {
					t.Fatalf("changed requirements were merged: err=%v", err)
				}
				if len(p.space.Requests) != 1 || len(p.space.Requests[0].Aliases) != 0 {
					t.Fatalf("conflict left aliases: requests=%d aliases=%d", len(p.space.Requests), len(p.space.Requests[0].Aliases))
				}
				if got := p.space.Requests[0].Required; len(got) != 1 || got[0] != "log" {
					t.Fatalf("original required changed: %v", got)
				}
				if r, err := p.space.Result("request", p.binding, p.now); err != nil || r.RequestID != "request" || r.Status != person.StatusPending {
					t.Fatalf("original request changed: id=%s status=%s err=%v", r.RequestID, r.Status, err)
				}
				if r, created, err := p.space.Invite(p.invite("changed"), p.binding, p.now); err != nil || created || r.RequestID != "request" {
					t.Fatalf("conflicting id stayed attached: id=%s created=%v err=%v", r.RequestID, created, err)
				}
			})
		}
	})
	t.Run("reordered requirements merge", func(t *testing.T) {
		p := playtest{
			space:   &person.Space{ID: "space"},
			binding: person.TaskBinding{SpaceID: "space", ProjectID: "project", GoalID: "goal", GoalRevision: 1, TaskID: "task"},
			build:   person.Artifact{ID: "version", Digest: hexDigest("a")},
			now:     time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC),
		}
		if _, err := p.space.Bind(capability, p.now); err != nil {
			t.Fatal(err)
		}
		if err := p.space.Freeze(p.binding, p.build, p.now); err != nil {
			t.Fatal(err)
		}
		first := p.invite("request")
		first.Required = []string{"log", "replay"}
		if _, created, err := p.space.Invite(first, p.binding, p.now); err != nil || !created {
			t.Fatalf("first invite: created=%v err=%v", created, err)
		}
		reordered := p.invite("reordered")
		reordered.Required = []string{"replay", "log"}
		if r, created, err := p.space.Invite(reordered, p.binding, p.now); err != nil || created || r.RequestID != "request" {
			t.Fatalf("reordered requirements did not merge: id=%s created=%v err=%v", r.RequestID, created, err)
		}
		p.restart(t)
		if r, created, err := p.space.Invite(reordered, p.binding, p.now); err != nil || created || r.RequestID != "request" {
			t.Fatalf("reordered invite replay: id=%s created=%v err=%v", r.RequestID, created, err)
		}
		if len(p.space.Requests) != 1 || len(p.space.Requests[0].Aliases) != 1 || p.space.Requests[0].Aliases[0].InviteID != "reordered" {
			t.Fatalf("reordered merge state: requests=%d", len(p.space.Requests))
		}
	})
}

// newPlaytest 登记本人能力和冻结产物，再发出一条要求 log 证据的试玩请求。
func newPlaytest(t *testing.T) playtest {
	t.Helper()
	p := playtest{
		space:   &person.Space{ID: "space"},
		binding: person.TaskBinding{SpaceID: "space", ProjectID: "project", GoalID: "goal", GoalRevision: 1, TaskID: "task"},
		build:   person.Artifact{ID: "version", Digest: hexDigest("a")},
		now:     time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC),
	}
	if _, err := p.space.Bind(capability, p.now); err != nil {
		t.Fatal(err)
	}
	if err := p.space.Freeze(p.binding, p.build, p.now); err != nil {
		t.Fatal(err)
	}
	if _, created, err := p.space.Invite(p.invite("request"), p.binding, p.now); err != nil || !created {
		t.Fatalf("first invite: created=%v err=%v", created, err)
	}
	return p
}

// invite 是本空间对 try-build 事项的一条试玩邀请。
func (p playtest) invite(id string) person.Invite {
	return person.Invite{
		RequestID: id, Role: "tester", Kind: person.KindPlaytest, Subject: "try-build",
		Purpose: "Try the build.", Build: p.build, Required: []string{"log"}, TTL: time.Hour,
	}
}

// accept 是本人接手请求 request 的答复。
func (p playtest) accept() person.Answer {
	return person.Answer{RequestID: "request", Action: person.ActionAccept}
}

// reject 是本人拒绝请求 request 的答复。
func (p playtest) reject() person.Answer {
	return person.Answer{RequestID: "request", Action: person.ActionReject}
}

// submit 是针对 build 的交证答复，带一份 log 证据。
func (p playtest) submit(build person.Artifact, note string) person.Answer {
	return person.Answer{
		RequestID: "request", Action: person.ActionSubmit, Build: build,
		Evidence: person.Evidence{Note: note, Refs: []person.EvidenceRef{{Key: "log", Digest: hexDigest("c")}}},
	}
}

// respond 以本人 tester 的身份答复请求 request。
func (p playtest) respond(a person.Answer, at time.Time) (person.Result, bool, error) {
	return p.space.Respond("tester", a, p.binding, at)
}

// restart 让状态经 JSON 往返，模拟宿主重启后继续使用。
func (p *playtest) restart(t *testing.T) {
	t.Helper()
	raw, err := p.space.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if p.space, err = person.Decode(raw); err != nil {
		t.Fatal(err)
	}
}

// hexDigest 返回由同一字符组成的合成 SHA-256 摘要。
func hexDigest(c string) string {
	return strings.Repeat(c, 64)
}

// wantRefused 断言答复没有推进请求，并以 target 报错。
func wantRefused(t *testing.T, advanced bool, err, target error) {
	t.Helper()
	if advanced || !errors.Is(err, target) {
		t.Fatalf("advanced=%v err=%v, want no advance with %v", advanced, err, target)
	}
}
