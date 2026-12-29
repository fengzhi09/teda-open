package backend

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/collab/channel"
	"teda/internal/collab/ledger"
	"teda/internal/collab/person"
)

func TestChannelLedgerKeepsDeliveryAndPersonOutcomesSeparate(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	task := person.TaskBinding{SpaceID: "space", ProjectID: "project", GoalID: "goal", GoalRevision: 1, TaskID: "task"}
	build := person.Artifact{ID: "build", Digest: strings.Repeat("a", 64)}
	people := person.Space{ID: task.SpaceID}
	if _, err := people.Bind(person.Capability{
		PersonID: "owner", ProjectID: task.ProjectID, Role: "tester", Kinds: []person.Kind{person.KindPlaytest},
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := people.Freeze(task, build, now); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"q7", "q8"} {
		if _, created, err := people.Invite(person.Invite{
			RequestID: id, Role: "tester", Kind: person.KindPlaytest, Subject: id,
			Purpose: "Try the build.", Build: build, Required: []string{"report"}, TTL: time.Hour,
		}, task, now); err != nil || !created {
			t.Fatalf("invite %s: %t, %v", id, created, err)
		}
	}
	if _, accepted, err := people.Respond("owner", person.Answer{
		RequestID: "q8", Action: person.ActionAccept,
	}, task, now); err != nil || !accepted {
		t.Fatalf("accept q8: %t, %v", accepted, err)
	}

	temp := t.TempDir()
	if err := os.Chmod(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := ledger.Open(filepath.Join(temp, "collab"), task.SpaceID)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rawPeople, err := people.Encode()
	if err != nil {
		t.Fatal(err)
	}
	const future = `{"other":[7,{"receipt":"keep"}]}`
	seed := func(json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(map[string]json.RawMessage{"person": rawPeople, "future": json.RawMessage(future)})
	}
	if err := store.Update(ctx, seed); err != nil {
		t.Fatal(err)
	}
	if _, err := bindChannelLedger(ctx, store, task.SpaceID, nil); err == nil {
		t.Fatal("binding without a verified adapter was accepted")
	}

	// The resolver is injected only in this isolated test. Production has no generic route to it.
	access := channelLedgerAccess{
		PersonID: "owner", Task: task, Scope: channel.Scope{ProjectID: task.ProjectID, Role: "tester"},
		Binding: channel.BindingRef{SpaceID: task.SpaceID, Entry: channel.Entry{Instance: "local", Account: "owner"}},
	}
	authorize := func(json.RawMessage) (channelLedgerAccess, error) { return access, nil }
	ref, err := bindChannelLedger(ctx, store, task.SpaceID, authorize)
	if err != nil {
		t.Fatal(err)
	}
	access.Binding = ref
	access.RequestID, access.RequestState = "q7", person.StatusPending
	current, err := store.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reminder, found, err := projectChannelReminder(current, access)
	if err != nil || !found || reminder.RequestID != "q7" || reminder.Text == "" {
		t.Fatalf("verified local projection: %#v %t %v", reminder, found, err)
	}
	other := access
	other.PersonID = "another"
	otherReminder, found, err := projectChannelReminder(current, other)
	if err != nil || found || otherReminder != (channelReminder{}) {
		t.Fatalf("unbound person can read the reminder: %#v %t %v", otherReminder, found, err)
	}
	afterRead, err := store.View(ctx)
	if err != nil || string(afterRead) != string(current) {
		t.Fatalf("checking a reminder changed the ledger: %v", err)
	}
	first, fresh, err := enqueueChannelLedger(ctx, store, task.SpaceID, "local-notice", authorize)
	if err != nil || !fresh || first.Status != channel.DeliveryStatusUnknown {
		t.Fatalf("register local notice: %#v %t %v", first, fresh, err)
	}
	report := channel.DeliveryReport{
		NotificationID: "local-notice", Target: ref, Status: channel.DeliveryDelivered, Receipt: "fixture-observed",
	}
	if receipt, fresh, err := reconcileChannelLedger(ctx, store, task.SpaceID, report, authorize); err != nil || !fresh || receipt.Status != channel.DeliveryDelivered {
		t.Fatalf("confirm local delivery: %#v %t %v", receipt, fresh, err)
	}
	readPerson := func() *person.Space {
		t.Helper()
		current, err := store.View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(current, &fields); err != nil {
			t.Fatal(err)
		}
		if string(fields["future"]) != future {
			t.Fatalf("another module's record changed: %s", fields["future"])
		}
		p, err := person.Decode(fields["person"])
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if q, err := readPerson().Result("q7", task, now); err != nil || q.Status != person.StatusPending || q.Evidence != nil {
		t.Fatalf("delivery changed q7: %#v %v", q, err)
	}

	receive := func(id, message string, a person.Answer) (channel.Receipt, bool, error) {
		access.RequestID = id
		incoming := channel.Incoming{
			Message: channel.MessageRef{Source: ref, MessageID: message},
			Request: channel.RequestRef{Task: task, Scope: access.Scope, RequestID: id, Fingerprint: message},
		}
		return receiveChannelLedger(ctx, store, task.SpaceID, incoming, authorize,
			func(current json.RawMessage, actor string) (json.RawMessage, channel.Disposition, error) {
				p, err := person.Decode(current)
				if err != nil {
					return nil, "", err
				}
				r, advanced, err := p.Respond(actor, a, task, now)
				if errors.Is(err, person.ErrConflict) {
					return nil, channel.DispositionConflict, nil
				}
				if err != nil {
					return nil, "", err
				}
				if !advanced {
					return nil, channel.DispositionDuplicate, nil
				}
				next, err := p.Encode()
				if r.Status == person.StatusRejected {
					return next, channel.DispositionRejected, err
				}
				return next, channel.DispositionApplied, err
			})
	}
	rejected := person.Answer{RequestID: "q7", Action: person.ActionReject}
	if receipt, fresh, err := receive("q7", "reject", rejected); err != nil || !fresh || receipt.Disposition != channel.DispositionRejected {
		t.Fatalf("reject: %#v %t %v", receipt, fresh, err)
	}
	if receipt, fresh, err := receive("q7", "reject", rejected); err != nil || fresh || receipt.Disposition != channel.DispositionRejected {
		t.Fatalf("reject replay: %#v %t %v", receipt, fresh, err)
	}
	if q, err := readPerson().Result("q7", task, now); err != nil || q.Status != person.StatusRejected || q.Evidence != nil {
		t.Fatalf("q7 reject state: %#v %v", q, err)
	}
	access.RequestState = person.StatusAccepted
	answer := person.Answer{RequestID: "q8", Action: person.ActionSubmit, Build: build, Evidence: person.Evidence{
		Note: "first evidence", Refs: []person.EvidenceRef{{Key: "report", Digest: strings.Repeat("b", 64)}},
	}}
	if receipt, fresh, err := receive("q8", "first", answer); err != nil || !fresh || receipt.Disposition != channel.DispositionApplied {
		t.Fatalf("first evidence: %#v %t %v", receipt, fresh, err)
	}
	answer.Evidence.Note = "different evidence"
	if receipt, fresh, err := receive("q8", "second", answer); err != nil || !fresh || receipt.Disposition != channel.DispositionConflict {
		t.Fatalf("conflict: %#v %t %v", receipt, fresh, err)
	}
	if q, err := readPerson().Result("q8", task, now); err != nil || q.Status != person.StatusCompleted || q.Evidence == nil || q.Evidence.Note != "first evidence" {
		t.Fatalf("q8 lost the first evidence: %#v %v", q, err)
	}
}
