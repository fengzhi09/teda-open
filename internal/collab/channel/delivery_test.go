package channel

import (
	"encoding/json"
	"errors"
	"testing"

	"teda/internal/collab/person"
)

func deliveryTestState(t *testing.T) (*Registry, *DeliveryLog, DeliveryRequest) {
	t.Helper()
	registry, err := NewRegistry("space-delivery")
	if err != nil {
		t.Fatal(err)
	}
	log, err := NewDeliveryLog(registry.SpaceID)
	if err != nil {
		t.Fatal(err)
	}
	target, err := registry.Bind(
		Entry{Instance: "phone", Account: "account-a"},
		"person-a",
		Scope{ProjectID: "project-a", Role: "owner"},
	)
	if err != nil {
		t.Fatal(err)
	}
	req := DeliveryRequest{
		NotificationID:   "notice-1",
		Target:           target,
		Task:             person.TaskBinding{SpaceID: registry.SpaceID, ProjectID: "project-a", GoalID: "goal-a", GoalRevision: 1, TaskID: "task-a"},
		Scope:            Scope{ProjectID: "project-a", Role: "owner"},
		RequestID:        "request-1",
		ExpectedPersonID: "person-a",
	}
	return registry, log, req
}

func TestDeliveryEnqueueReconcileAndReplay(t *testing.T) {
	registry, log, req := deliveryTestState(t)
	if _, fresh, err := log.Enqueue(registry, req, false); !errors.Is(err, ErrIdentity) || fresh {
		t.Fatalf("unauthorized enqueue = %v, %t", err, fresh)
	}
	wrongPerson := req
	wrongPerson.ExpectedPersonID = "person-b"
	if _, fresh, err := log.Enqueue(registry, wrongPerson, true); !errors.Is(err, ErrIdentity) || fresh {
		t.Fatalf("notice accepted for someone other than the bound recipient: %v, %t", err, fresh)
	}
	report := DeliveryReport{NotificationID: req.NotificationID, Target: req.Target, Status: DeliveryDelivered, Receipt: "receipt-1"}
	if _, _, err := log.Reconcile(report); !errors.Is(err, ErrConflict) {
		t.Fatalf("unregistered reconcile error = %v, want conflict", err)
	}

	first, fresh, err := log.Enqueue(registry, req, true)
	if err != nil || !fresh || first.Status != DeliveryStatusUnknown {
		t.Fatalf("first enqueue = %#v, %t, %v", first, fresh, err)
	}
	replay, fresh, err := log.Enqueue(registry, req, true)
	if err != nil || fresh || replay != first {
		t.Fatalf("exact replay = %#v, %t, %v", replay, fresh, err)
	}

	otherTarget, err := registry.Bind(
		Entry{Instance: "board", Account: "account-a"},
		"person-a",
		req.Scope,
	)
	if err != nil {
		t.Fatal(err)
	}
	changed := req
	changed.Target = otherTarget
	if _, fresh, err := log.Enqueue(registry, changed, true); !errors.Is(err, ErrConflict) || fresh {
		t.Fatalf("target switch with same notice = %v, %t", err, fresh)
	}
	separate := changed
	separate.NotificationID = "notice-2"
	if _, fresh, err := log.Enqueue(registry, separate, true); err != nil || !fresh {
		t.Fatalf("separately approved notice = %t, %v", fresh, err)
	}

	wrongEntry := report
	wrongEntry.Target = otherTarget
	if _, fresh, err := log.Reconcile(wrongEntry); !errors.Is(err, ErrConflict) || fresh {
		t.Fatalf("wrong entry reconcile = %v, %t", err, fresh)
	}
	delivered, fresh, err := log.Reconcile(report)
	if err != nil || !fresh || delivered.Status != DeliveryDelivered || delivered.Receipt != "receipt-1" {
		t.Fatalf("delivered reconcile = %#v, %t, %v", delivered, fresh, err)
	}
	same, fresh, err := log.Reconcile(report)
	if err != nil || fresh || same != delivered {
		t.Fatalf("same result replay = %#v, %t, %v", same, fresh, err)
	}
	anotherReceipt := report
	anotherReceipt.Receipt = "receipt-2"
	same, fresh, err = log.Reconcile(anotherReceipt)
	if !errors.Is(err, ErrConflict) || fresh || same != delivered {
		t.Fatalf("same result with another receipt = %#v, %t, %v", same, fresh, err)
	}
	opposite := report
	opposite.Status = DeliveryFailed
	if kept, fresh, err := log.Reconcile(opposite); !errors.Is(err, ErrConflict) || fresh || kept != delivered {
		t.Fatalf("opposite terminal result = %#v, %t, %v", kept, fresh, err)
	}

	data, err := json.Marshal(log)
	if err != nil {
		t.Fatal(err)
	}
	var restored DeliveryLog
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	replayed, fresh, err := restored.Enqueue(registry, req, true)
	if err != nil || fresh || replayed != delivered {
		t.Fatalf("restored replay = %#v, %t, %v", replayed, fresh, err)
	}
}

func TestDeliveryRevocationAllowsReconcileButNotNewEnqueue(t *testing.T) {
	registry, log, req := deliveryTestState(t)
	if _, fresh, err := log.Enqueue(registry, req, true); err != nil || !fresh {
		t.Fatalf("initial enqueue = %t, %v", fresh, err)
	}
	if err := registry.Revoke(req.Target); err != nil {
		t.Fatal(err)
	}
	report := DeliveryReport{NotificationID: req.NotificationID, Target: req.Target, Status: DeliveryDelivered, Receipt: "receipt-old"}
	delivered, fresh, err := log.Reconcile(report)
	if err != nil || !fresh || delivered.Status != DeliveryDelivered {
		t.Fatalf("historical reconcile = %#v, %t, %v", delivered, fresh, err)
	}
	if replay, fresh, err := log.Enqueue(registry, req, true); !errors.Is(err, ErrIdentity) || fresh {
		t.Fatalf("revoked entry can replay enqueue: %#v, %t, %v", replay, fresh, err)
	}
	newReq := req
	newReq.NotificationID = "notice-new"
	if _, fresh, err := log.Enqueue(registry, newReq, true); !errors.Is(err, ErrIdentity) || fresh {
		t.Fatalf("new enqueue after revoke = %v, %t", err, fresh)
	}
}
