package channel

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"teda/internal/collab/person"
)

func replyTestState(t *testing.T) (*Registry, *Inbox, Incoming) {
	t.Helper()
	registry, err := NewRegistry("space-reply")
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := NewInbox(registry.SpaceID)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := registry.Bind(
		Entry{Instance: "phone", Account: "account-a"},
		"person-a",
		Scope{ProjectID: "project-a", Role: "owner"},
	)
	if err != nil {
		t.Fatal(err)
	}
	in := Incoming{
		Message: MessageRef{Source: ref, MessageID: "message-1"},
		Request: RequestRef{
			Task:        person.TaskBinding{SpaceID: registry.SpaceID, ProjectID: "project-a", GoalID: "goal-a", GoalRevision: 1, TaskID: "task-a"},
			Scope:       Scope{ProjectID: "project-a", Role: "owner"},
			RequestID:   "request-1",
			Fingerprint: "fingerprint-1",
		},
	}
	return registry, inbox, in
}

func TestInboxReturnsCrossEntryConflictToOriginalRequest(t *testing.T) {
	registry, inbox, in := replyTestState(t)
	board, err := registry.Bind(Entry{Instance: "board", Account: "account-a"}, "person-a", in.Request.Scope)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	task := in.Request.Task
	build := person.Artifact{ID: "version-1", Digest: strings.Repeat("a", 64)}
	people := person.Space{ID: task.SpaceID}
	if _, err := people.Bind(person.Capability{
		PersonID: "person-a", ProjectID: task.ProjectID, Role: in.Request.Scope.Role,
		Kinds: []person.Kind{person.KindPlaytest},
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := people.Freeze(task, build, now); err != nil {
		t.Fatal(err)
	}
	if _, created, err := people.Invite(person.Invite{
		RequestID: in.Request.RequestID, Role: in.Request.Scope.Role, Kind: person.KindPlaytest,
		Subject: "try-build", Purpose: "Try the build.", TTL: time.Hour, Build: build,
		Required: []string{"log"},
	}, task, now); err != nil || !created {
		t.Fatalf("invite: created=%t err=%v", created, err)
	}
	if _, advanced, err := people.Respond("person-a", person.Answer{
		RequestID: in.Request.RequestID, Action: person.ActionAccept,
	}, task, now); err != nil || !advanced {
		t.Fatalf("accept: advanced=%t err=%v", advanced, err)
	}

	submit := func(note string) func(string) (Disposition, error) {
		return func(personID string) (Disposition, error) {
			_, advanced, err := people.Respond(personID, person.Answer{
				RequestID: in.Request.RequestID, Action: person.ActionSubmit, Build: build,
				Evidence: person.Evidence{Note: note, Refs: []person.EvidenceRef{{
					Key: "log", Digest: strings.Repeat("b", 64),
				}}},
			}, task, now)
			if errors.Is(err, person.ErrConflict) {
				return DispositionConflict, nil
			}
			if err != nil {
				return "", err
			}
			if !advanced {
				return DispositionDuplicate, nil
			}
			return DispositionApplied, nil
		}
	}

	first, fresh, err := inbox.Receive(registry, in, submit("First evidence"))
	if err != nil || !fresh || first.Disposition != DispositionApplied {
		t.Fatalf("phone submission = %#v, fresh=%t, err=%v", first, fresh, err)
	}
	second := in
	second.Message = MessageRef{Source: board, MessageID: in.Message.MessageID}
	second.Request.Fingerprint = "fingerprint-other"
	conflict, fresh, err := inbox.Receive(registry, second, submit("Conflicting evidence"))
	if err != nil || !fresh || conflict.Disposition != DispositionConflict {
		t.Fatalf("board submission = %#v, fresh=%t, err=%v", conflict, fresh, err)
	}
	got, err := people.Result(in.Request.RequestID, task, now)
	if err != nil || got.Status != person.StatusCompleted || got.Evidence == nil || got.Evidence.Note != "First evidence" {
		t.Fatalf("first evidence was lost: %#v, err=%v", got, err)
	}

	data, err := json.Marshal(inbox)
	if err != nil {
		t.Fatal(err)
	}
	var restored Inbox
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if replay, fresh, err := restored.Receive(registry, second, nil); err != nil || fresh || replay != conflict {
		t.Fatalf("conflict replay after reload = %#v, fresh=%t, err=%v", replay, fresh, err)
	}
	changed := in
	changed.Request.Fingerprint = "fingerprint-changed"
	if _, fresh, err := restored.Receive(registry, changed, nil); !errors.Is(err, ErrConflict) || fresh {
		t.Fatalf("source reused a message ID for different content: fresh=%t, err=%v", fresh, err)
	}
	if err := registry.Revoke(in.Message.Source); err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := restored.Receive(registry, in, nil); !errors.Is(err, ErrIdentity) || fresh {
		t.Fatalf("revoked entry replayed an effective reply: fresh=%t, err=%v", fresh, err)
	}
}

func TestInboxCanRetryAfterTransactionAbort(t *testing.T) {
	registry, inbox, in := replyTestState(t)
	abort := errors.New("transaction aborted")
	if _, fresh, err := inbox.Receive(registry, in, func(string) (Disposition, error) {
		return "", abort
	}); !errors.Is(err, abort) || fresh {
		t.Fatalf("failed attempt: fresh=%t, err=%v", fresh, err)
	}
	receipt, fresh, err := inbox.Receive(registry, in, func(string) (Disposition, error) {
		return DispositionApplied, nil
	})
	if err != nil || !fresh || receipt.Disposition != DispositionApplied {
		t.Fatalf("retry = %#v, fresh=%t, err=%v", receipt, fresh, err)
	}
}
