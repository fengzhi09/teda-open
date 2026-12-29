package channel

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestRegistryBindingLifecycle(t *testing.T) {
	registry, err := NewRegistry("space-binding")
	if err != nil {
		t.Fatal(err)
	}
	entry := Entry{Instance: "phone", Account: "account-a"}
	scope := Scope{ProjectID: "project-a", Role: "owner"}

	ref, err := registry.Bind(entry, "person-a", scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Bind(entry, "person-b", scope); !errors.Is(err, ErrConflict) {
		t.Fatalf("overwriting an active account = %v, want conflict", err)
	}
	retry, err := registry.Bind(entry, "person-a", scope)
	if err != nil {
		t.Fatalf("idempotent bind: %v", err)
	}
	if retry != ref {
		t.Fatalf("retry ref = %#v, want %#v", retry, ref)
	}
	personID, err := registry.Resolve(ref, scope)
	if err != nil {
		t.Fatal(err)
	}
	if personID != "person-a" {
		t.Fatalf("resolved person = %q", personID)
	}

	wrongRole := Scope{ProjectID: scope.ProjectID, Role: "member"}
	if _, err := registry.Resolve(ref, wrongRole); !errors.Is(err, ErrScope) {
		t.Fatalf("wrong role error = %v, want scope", err)
	}
	if err := registry.Revoke(ref); err != nil {
		t.Fatal(err)
	}
	if err := registry.Revoke(ref); err != nil {
		t.Fatalf("repeated revoke: %v", err)
	}
	if _, err := registry.Resolve(ref, scope); !errors.Is(err, ErrIdentity) {
		t.Fatalf("revoked resolve error = %v, want identity", err)
	}

	rebound, err := registry.Bind(entry, "person-a", scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Resolve(ref, scope); !errors.Is(err, ErrIdentity) {
		t.Fatalf("old binding activated on rebind = %v", err)
	}
	if err := registry.Revoke(ref); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale revoke error = %v, want conflict", err)
	}
	if personID, err = registry.Resolve(rebound, scope); err != nil || personID != "person-a" {
		t.Fatalf("resolve after stale revoke = %q, %v", personID, err)
	}
}

func TestRegistryJSONAndEntryIsolation(t *testing.T) {
	registry, err := NewRegistry("space-json")
	if err != nil {
		t.Fatal(err)
	}
	first := Entry{Instance: "a:b", Account: "c"}
	second := Entry{Instance: "a", Account: "b:c"}
	scope := Scope{ProjectID: "project-a", Role: "owner"}
	firstRef, err := registry.Bind(first, "person-a", scope)
	if err != nil {
		t.Fatal(err)
	}
	secondRef, err := registry.Bind(second, "person-a", scope)
	if err != nil {
		t.Fatalf("unambiguous entries should coexist: %v", err)
	}

	otherSpace, err := NewRegistry("space-other")
	if err != nil {
		t.Fatal(err)
	}
	otherRef, err := otherSpace.Bind(first, "person-b", scope)
	if err != nil {
		t.Fatalf("same entry should be isolated by space: %v", err)
	}
	if personID, err := otherSpace.Resolve(otherRef, scope); err != nil || personID != "person-b" {
		t.Fatalf("other space resolve = %q, %v", personID, err)
	}

	if _, err := otherSpace.Resolve(firstRef, scope); !errors.Is(err, ErrScope) {
		t.Fatalf("foreign reference resolved after binding the same account: %v", err)
	}
	if err := otherSpace.Revoke(firstRef); !errors.Is(err, ErrScope) {
		t.Fatalf("foreign reference revoked the local binding: %v", err)
	}
	if _, err := registry.Bind(Entry{Instance: "phone", Account: string([]byte{0xff})}, "person-a", scope); !errors.Is(err, ErrIdentity) {
		t.Fatalf("invalid account bytes accepted into JSON state: %v", err)
	}

	data, err := json.Marshal(registry)
	if err != nil {
		t.Fatal(err)
	}
	var restored Registry
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if personID, err := restored.Resolve(firstRef, scope); err != nil || personID != "person-a" {
		t.Fatalf("restored first resolve = %q, %v", personID, err)
	}
	if personID, err := restored.Resolve(secondRef, scope); err != nil || personID != "person-a" {
		t.Fatalf("restored second resolve = %q, %v", personID, err)
	}
	retry, err := restored.Bind(first, "person-a", scope)
	if err != nil || retry != firstRef {
		t.Fatalf("restored retry = %#v, %v", retry, err)
	}
}
