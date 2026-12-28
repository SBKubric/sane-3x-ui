package usage

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

const (
	chainA      = "ce000000-0000-4000-8000-000000000004"
	chainB      = "ce000000-0000-4000-8000-000000000014"
	nodeA       = "ce000000-0000-4000-8000-000000000005"
	nodeB       = "ce000000-0000-4000-8000-000000000015"
	assignmentA = "ce000000-0000-4000-8000-000000000009"
	assignmentB = "ce000000-0000-4000-8000-000000000019"
	incA        = "ce000000-0000-4000-8000-000000000006"
	incB        = "ce000000-0000-4000-8000-000000000016"
	incC        = "ce000000-0000-4000-8000-000000000026"
	subA        = "ce000000-0000-4000-8000-000000000002"
	grantA      = "ce000000-0000-4000-8000-000000000007"
	grantB      = "ce000000-0000-4000-8000-000000000017"
)

func canonicalIssuer() Issuer {
	return Issuer{Chain: chainA, Node: nodeA, Assignment: assignmentA, Incarnation: incA, Generation: 7}
}

func TestC0IdentityValidation(t *testing.T) {
	i := canonicalIssuer()
	if !(Reader{Issuer: i, ID: "fixture/reader"}).valid() {
		t.Fatal("canonical issuer rejected with an opaque reader ID")
	}
	for name, invalidate := range map[string]func(*Issuer){
		"chain":       func(i *Issuer) { i.Chain = "chain-a" },
		"node":        func(i *Issuer) { i.Node = "node-a" },
		"assignment":  func(i *Issuer) { i.Assignment = "assignment-a" },
		"incarnation": func(i *Issuer) { i.Incarnation = "inc-a" },
	} {
		t.Run(name, func(t *testing.T) {
			j := i
			invalidate(&j)
			if j.valid() {
				t.Fatal("admitted non-C0 issuer")
			}
		})
	}
	for _, id := range []string{
		"", "CE000000-0000-4000-8000-000000000006", "ce000000000040008000000000000006",
		"ce000000-0000-0000-8000-000000000006", "ce000000-0000-9000-8000-000000000006",
		"ce000000-0000-4000-7000-000000000006", "ce00000g-0000-4000-8000-000000000006",
		"00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff", incA + "\n",
	} {
		j := i
		j.Incarnation = id
		if j.valid() {
			t.Errorf("admitted non-C0 incarnation %q", id)
		}
	}
	for _, id := range []string{"ce000000-0000-1000-9000-000000000006", "ce000000-0000-8000-b000-000000000006"} {
		j := i
		j.Incarnation = id
		if !j.valid() {
			t.Errorf("rejected C0 incarnation %q", id)
		}
	}
}

func TestC0DeltaValidationPreservesOpaqueIDsAndGrantOmission(t *testing.T) {
	i := canonicalIssuer()
	at := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	d := Delta{SourceID: "reader/42", Subscription: subA, LocalBinding: "11", Epoch: 9, ObservedAt: at}
	b := Binding{Issuer: i, Subscription: subA, LocalBinding: d.LocalBinding, Epoch: d.Epoch, Mode: Unlimited}
	if err := validateDelta(i, d, b, at); err != nil {
		t.Fatal(err)
	}
	invalidD, invalidB := d, b
	invalidD.Subscription, invalidB.Subscription = "subscription-a", "subscription-a"
	if err := validateDelta(i, invalidD, invalidB, at); !errors.Is(err, ErrInvalid) {
		t.Errorf("non-C0 subscription: %v", err)
	}
	g := Grant{ID: grantA, Subscription: subA, Issuer: i, Epoch: d.Epoch, Amount: 10, NotBefore: at, NotAfter: at.Add(time.Hour)}
	b.Mode, b.Grant, d.GrantID = Finite, &g, g.ID
	if err := validateDelta(i, d, b, at); err != nil {
		t.Fatal(err)
	}
	d.GrantID, g.ID = "grant-a", "grant-a"
	if err := validateDelta(i, d, b, at); !errors.Is(err, ErrInvalid) {
		t.Errorf("non-C0 grant: %v", err)
	}
	d.GrantID, g.ID, g.Issuer.Node = grantA, grantA, "node-a"
	if err := validateDelta(i, d, b, at); !errors.Is(err, ErrInvalid) {
		t.Errorf("non-C0 grant issuer: %v", err)
	}
}

func TestReplacementGenerationUsesNextTupleHighWater(t *testing.T) {
	i := canonicalIssuer()
	i.Incarnation = incC
	type key struct{ chain, node, assignment string }
	history := map[key]dbUint{
		{chainA, nodeA, assignmentA}: 7,
		{chainA, nodeB, assignmentA}: 99,
		{chainA, nodeA, assignmentB}: 98,
		{chainB, nodeA, assignmentA}: 97,
	}
	lookup := func(chain, node, assignment string) (dbUint, error) {
		if v, ok := history[key{chain, node, assignment}]; ok {
			return v, nil
		}
		return 0, sql.ErrNoRows
	}
	for _, tc := range []struct {
		generation uint64
		want       error
	}{{6, ErrStale}, {7, nil}, {8, nil}, {^uint64(0), nil}} {
		i.Generation = tc.generation
		if err := checkGeneration(i, lookup); !errors.Is(err, tc.want) {
			t.Errorf("generation %d: %v; want %v", i.Generation, err, tc.want)
		}
	}
	i.Chain, i.Node, i.Generation = chainB, nodeB, 0
	if err := checkGeneration(i, lookup); err != nil {
		t.Fatalf("initial generation for unused tuple: %v", err)
	}
	broken := errors.New("fixture history read failure")
	if err := checkGeneration(i, func(string, string, string) (dbUint, error) { return 0, broken }); !errors.Is(err, broken) {
		t.Fatalf("lookup error = %v; want %v", err, broken)
	}
}

func TestRecoveryPlanAndPinnedHandoffKeepAckDeferred(t *testing.T) {
	c := cursor{last: 2}
	first := planRange(c, 1, false)
	if first != (batchRange{first: 1, count: 1}) || planRange(c, 1, true) != first {
		t.Fatalf("before any MarkSent: pending=%v recovery=%v", first, planRange(c, 1, true))
	}
	b := Batch{FirstSeq: 1, Events: []Event{{Seq: 1}}, selected: first}
	forged := b
	forged.Events = []Event{{Seq: 1}, {Seq: 2}}
	if err := checkSentRange(c, forged); !errors.Is(err, ErrConflict) {
		t.Fatalf("extended batch: %v", err)
	}
	if err := checkSentRange(c, b); err != nil {
		t.Fatal(err)
	}
	c.sent = 1
	shifted := b
	shifted.FirstSeq, shifted.Events = 2, []Event{{Seq: 2}}
	if err := checkSentRange(c, shifted); !errors.Is(err, ErrConflict) {
		t.Fatalf("shifted batch when 2 is otherwise sendable: %v", err)
	}
	if advance, err := checkAck(c, 2); advance || !errors.Is(err, ErrConflict) {
		t.Fatalf("ACK2 when sent=1: advance=%v err=%v", advance, err)
	}
	if retry := planRange(c, 1, false); retry != first {
		t.Fatalf("pending stopped retrying event 1: %v", retry)
	}
	second := planRange(c, 1, true)
	if second != (batchRange{first: 2, count: 1}) {
		t.Fatalf("recovery should select only event 2: %v", second)
	}
	b = Batch{FirstSeq: 2, Events: []Event{{Seq: 2}}, selected: second}
	if err := checkSentRange(c, b); err != nil {
		t.Fatal(err)
	}
	c.sent = 2
	if advance, err := checkAck(c, 2); !advance || err != nil {
		t.Fatalf("ACK2 when sent=2: advance=%v err=%v", advance, err)
	}
	if none := planRange(c, 1, true); none != (batchRange{}) {
		t.Fatalf("unexpected unsent suffix: %v", none)
	}
	if all := planRange(c, 5, false); all != (batchRange{first: 1, count: 2}) {
		t.Fatalf("selecting or marking sent removed an unacknowledged event: %v", all)
	}
	c.ack = 2
	if advance, err := checkAck(c, 2); advance || err != nil {
		t.Fatalf("repeated ACK2: advance=%v err=%v", advance, err)
	}
	if advance, err := checkAck(c, 1); advance || !errors.Is(err, ErrStale) {
		t.Fatalf("stale ACK1: advance=%v err=%v", advance, err)
	}
	if none := planRange(c, 1, false); none != (batchRange{}) {
		t.Fatalf("unexpected pending events after ACK: %v", none)
	}
	max := ^dbUint(0)
	if final := planRange(cursor{last: max, sent: max - 1}, 42, true); final != (batchRange{first: max, count: 1}) {
		t.Fatalf("last uint64 event: %v", final)
	}
	if none := planRange(cursor{last: max, sent: max}, 42, true); none != (batchRange{}) {
		t.Fatalf("unsent range wrapped after MaxUint64: %v", none)
	}
}
