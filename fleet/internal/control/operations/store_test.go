package operations

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"
)

func TestFingerprintUsesVersionedCanonicalBytes(t *testing.T) {
	const canonical = `{"expectedRevision":"9007199254740993"}`
	if got := Fingerprint([]byte(canonical)); got != RequestHash(sha256.Sum256([]byte("fleet:E02:operation-request:v1\x00"+canonical))) {
		t.Fatal("fingerprint encoding differs from the E02 v1 byte contract")
	}
	if Fingerprint([]byte(canonical)) == Fingerprint([]byte(strings.Replace(canonical, "993", "992", 1))) {
		t.Fatal("distinct revisions must retain their exact canonical digits")
	}
}

func TestStoreRejectsInvalidInputsBeforeQuery(t *testing.T) {
	const id = "a0000000-0000-4000-8000-000000000001"
	store := New(nil) // Any accidental DB access in these cases panics.
	ctx := context.Background()
	scope := Scope{OwnerID: id, TargetID: id, Kind: EdgeMove}
	invalidScope := scope
	invalidScope.Kind = "unknown-kind"
	valid := Operation{ID: id, Revision: 1, State: State{Phase: "PLAN", Status: "PENDING"}}
	next := State{Phase: "RESERVED", Status: "RUNNING"}
	for _, key := range []string{"", id + "\n", strings.ToUpper(id), "00000000-0000-0000-0000-000000000000", "a0000000-0000-4000-7000-000000000001", "fixture-secret"} {
		if op, replayed, err := store.Start(ctx, scope, key, Fingerprint(nil)); err != ErrInvalid || op != (Operation{}) || replayed {
			t.Fatal("malformed key was not rejected without disclosing details")
		}
	}
	if op, replayed, err := store.Start(ctx, scope, id, RequestHash{}); err != ErrInvalid || op != (Operation{}) || replayed {
		t.Fatal("missing request hash was not rejected")
	}
	if _, err := store.Get(ctx, invalidScope, valid.ID); err != ErrInvalid {
		t.Fatal("invalid scope was not rejected")
	}
	for _, invalid := range []struct {
		actor string
		from  Operation
		to    State
	}{
		{"", valid, next},
		{id, Operation{ID: id, State: valid.State}, next},
		{id, valid, State{Phase: "COMMITTED", Status: "RUNNING"}},
		{id, valid, State{Phase: "PLAN", Status: "SUCCEEDED"}},
		{id, valid, State{Phase: "PLAN", Status: "fixture-secret"}},
		{id, valid, valid.State},
	} {
		if op, err := store.Advance(ctx, scope, invalid.actor, invalid.from, invalid.to); err != ErrInvalid || op != (Operation{}) {
			t.Fatal("invalid transition was not rejected without disclosing details")
		}
	}
}
