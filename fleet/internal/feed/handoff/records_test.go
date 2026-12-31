package handoff

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
)

var (
	_ OwnerSource       = (*ReadSet)(nil)
	_ PublicationSource = (*ReadSet)(nil)
	_ FragmentSource    = (*ReadSet)(nil)
)

const rsSecret = "synthetic-secret-token-7f3a"

func rsScope() delivery.ReadKey {
	return delivery.ReadKey{AccountID: "acc-1", SubscriptionID: "sub-1", BearerRevision: "br-1", Representation: "vless-list"}
}

func rsTime() time.Time { return time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC) }

func rsRender(profile string) delivery.RenderKey {
	return delivery.RenderKey{
		Scope:             feed.Scope{SubscriptionID: "sub-1", ProfileID: profile, ChainID: "c", Protocol: "vless", Role: "entry"},
		ConfigRef:         "cfg-" + profile,
		PublicEntryRef:    "pub-" + profile,
		PublishedRevision: "rev-1",
		ConfigFence:       feed.Fence{NodeID: "n1", AssignmentID: "a1", OperationID: "op-" + profile},
	}
}

func rsPubKey() PublicationKey {
	return PublicationKey{Scope: rsScope(), Revision: "rev-1", ObjectID: "obj-1"}
}

func rsFragKey(profile string) FragmentKey {
	return FragmentKey{Publication: rsPubKey(), Entry: rsRender(profile), RuntimeDigest: "dg-" + profile, VerifiedAt: rsTime()}
}

func rsRecords() Records {
	ack := &feed.AcceptedAck{RuntimeDigest: "dg-A", VerifiedAt: rsTime()}
	exp := rsTime().Add(time.Hour)
	return Records{
		Scope: rsScope(),
		Owner: OwnerView{
			ObjectID: "obj-1",
			Authority: feed.Authority{
				Caller: &feed.Caller{Kind: "x"},
				Receipt: &feed.Receipt{
					AccountID: "acc-1", SubscriptionID: "sub-1", BearerRevision: "br-1",
					Representation: "vless-list", Revision: "rev-1",
					Header: feed.Header{ExpiresAt: &exp},
				},
				Entitlement: feed.Entitlement{DisableReasons: []string{"r1"}},
				Context:     feed.ReadContext{Now: rsTime()},
				Profiles:    map[string]feed.Profile{"A": {AcceptedAck: ack}},
				Bindings:    map[string]feed.Binding{"cfg-A": {}},
			},
		},
		Publication: Publication{
			Key: rsPubKey(),
			Snapshot: feed.Snapshot{
				SubscriptionID: "sub-1", Revision: "rev-1",
				Entries: []feed.Candidate{{Descriptor: &feed.Descriptor{ConfigRef: "cfg-A"}}},
			},
		},
		Fragments: []Fragment{{Key: rsFragKey("A"), ClientEntry: "vless://A-" + rsSecret}},
		Missing:   []FragmentKey{rsFragKey("B")},
	}
}

func rsMust(t *testing.T, r Records) *ReadSet {
	t.Helper()
	s, err := NewReadSet(r)
	if err != nil {
		t.Fatalf("NewReadSet: %v", err)
	}
	return s
}

func TestNewReadSet_ValidReadsAllThree(t *testing.T) {
	s := rsMust(t, rsRecords())
	ctx := context.Background()

	v, err := s.ReadOwner(ctx, rsScope())
	if err != nil || v.ObjectID != "obj-1" || v.Authority.Receipt == nil || v.Authority.Receipt.Revision != "rev-1" {
		t.Fatalf("owner: %+v %v", v, err)
	}
	if v.Authority.Caller != nil || !v.Authority.Context.Now.IsZero() {
		t.Fatal("caller and clock must be cleared")
	}
	p, err := s.ReadAcknowledged(ctx, rsPubKey())
	if err != nil || p.Key != rsPubKey() || p.Snapshot.Revision != "rev-1" {
		t.Fatalf("publication: %+v %v", p, err)
	}
	// Lookup in a non-UTC zone still matches the UTC-normalized binding.
	k := rsFragKey("A")
	k.VerifiedAt = k.VerifiedAt.In(time.FixedZone("x", 3*3600))
	f, err := s.ReadVerified(ctx, k)
	if err != nil || f.ClientEntry != "vless://A-"+rsSecret || f.Key != rsFragKey("A") {
		t.Fatalf("fragment: %+v %v", f, err)
	}
}

func TestReadSet_ProfileOmittedByProjectionNeedsNoFragment(t *testing.T) {
	r := rsRecords()
	r.Fragments, r.Missing = nil, nil
	r.Owner.Authority.Profiles = map[string]feed.Profile{
		"B": {Scope: feed.Scope{ProfileID: "B"}, Availability: "unavailable"},
	}
	rsMust(t, r)
}

func TestReadSet_ExplicitMissingOnly(t *testing.T) {
	s := rsMust(t, rsRecords())
	f, err := s.ReadVerified(context.Background(), rsFragKey("B"))
	if err != feed.ErrUnavailable || f != (Fragment{}) {
		t.Fatalf("got %+v %v", f, err)
	}
	// Same time in another zone is the same miss.
	k := rsFragKey("B")
	k.VerifiedAt = k.VerifiedAt.In(time.FixedZone("x", -5*3600))
	if _, err := s.ReadVerified(context.Background(), k); err != feed.ErrUnavailable {
		t.Fatalf("normalized miss: %v", err)
	}
}

func TestReadSet_UnlistedAndMismatchedAreNotMisses(t *testing.T) {
	s := rsMust(t, rsRecords())
	ctx := context.Background()
	mut := map[string]func(*FragmentKey){
		"unlisted profile": func(k *FragmentKey) { *k = rsFragKey("C") },
		"digest":           func(k *FragmentKey) { k.RuntimeDigest = "other" },
		"time":             func(k *FragmentKey) { k.VerifiedAt = k.VerifiedAt.Add(time.Second) },
		"fence":            func(k *FragmentKey) { k.Entry.ConfigFence.NodeID = "n2" },
		"publication":      func(k *FragmentKey) { k.Publication.ObjectID = "obj-2" },
		"scope":            func(k *FragmentKey) { k.Publication.Scope.AccountID = "acc-2" },
		"zero":             func(k *FragmentKey) { *k = FragmentKey{} },
	}
	for name, m := range mut {
		for _, base := range []string{"A", "B"} {
			k := rsFragKey(base)
			m(&k)
			f, err := s.ReadVerified(ctx, k)
			if name == "unlisted profile" && base == "B" {
				continue // base overwritten; covered by base A
			}
			if err == nil || err == feed.ErrUnavailable || f != (Fragment{}) {
				t.Errorf("%s/%s: %+v %v", name, base, f, err)
			}
			if !errors.Is(err, feed.ErrUntrustedSnapshot) {
				t.Errorf("%s/%s: want ErrUntrustedSnapshot, got %v", name, base, err)
			}
		}
	}
}

func TestReadSet_FailClosedReads(t *testing.T) {
	s := rsMust(t, rsRecords())
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	var zero *ReadSet
	for name, s := range map[string]*ReadSet{"nil": zero, "zero": {}, "valid-cancelled": s} {
		ctx := context.Background()
		if name == "valid-cancelled" {
			ctx = cancelled
		}
		if _, err := s.ReadOwner(ctx, rsScope()); !errors.Is(err, feed.ErrUntrustedSnapshot) {
			t.Errorf("%s owner: %v", name, err)
		}
		if _, err := s.ReadAcknowledged(ctx, rsPubKey()); !errors.Is(err, feed.ErrUntrustedSnapshot) {
			t.Errorf("%s pub: %v", name, err)
		}
		if _, err := s.ReadVerified(ctx, rsFragKey("B")); !errors.Is(err, feed.ErrUntrustedSnapshot) {
			t.Errorf("%s frag: %v", name, err)
		}
	}
	other := rsScope()
	other.BearerRevision = "br-2"
	if _, err := s.ReadOwner(context.Background(), other); !errors.Is(err, feed.ErrUntrustedSnapshot) {
		t.Errorf("foreign owner key: %v", err)
	}
	pk := rsPubKey()
	pk.Revision = "rev-2"
	if _, err := s.ReadAcknowledged(context.Background(), pk); !errors.Is(err, feed.ErrUntrustedSnapshot) {
		t.Errorf("foreign pub key: %v", err)
	}
}

func TestNewReadSet_RejectsInvalid(t *testing.T) {
	foreignFrag := func(m func(*FragmentKey)) func(*Records) {
		return func(r *Records) { m(&r.Fragments[0].Key) }
	}
	foreignMiss := func(m func(*FragmentKey)) func(*Records) {
		return func(r *Records) { m(&r.Missing[0]) }
	}
	cases := map[string]func(*Records){
		"empty scope account":      func(r *Records) { r.Scope.AccountID = "" },
		"empty scope subscription": func(r *Records) { r.Scope.SubscriptionID = "" },
		"empty scope bearer":       func(r *Records) { r.Scope.BearerRevision = "" },
		"empty scope repr":         func(r *Records) { r.Scope.Representation = "" },
		"empty object":             func(r *Records) { r.Owner.ObjectID = "" },
		"nil receipt":              func(r *Records) { r.Owner.Authority.Receipt = nil },
		"receipt account":          func(r *Records) { r.Owner.Authority.Receipt.AccountID = "x" },
		"receipt subscription":     func(r *Records) { r.Owner.Authority.Receipt.SubscriptionID = "x" },
		"receipt bearer":           func(r *Records) { r.Owner.Authority.Receipt.BearerRevision = "x" },
		"receipt representation":   func(r *Records) { r.Owner.Authority.Receipt.Representation = "x" },
		"receipt empty revision":   func(r *Records) { r.Owner.Authority.Receipt.Revision = "" },
		"pub key scope":            func(r *Records) { r.Publication.Key.Scope.AccountID = "x" },
		"pub key revision":         func(r *Records) { r.Publication.Key.Revision = "rev-2" },
		"pub key object":           func(r *Records) { r.Publication.Key.ObjectID = "obj-2" },
		"zero pub key":             func(r *Records) { r.Publication.Key = PublicationKey{} },
		"snapshot subscription":    func(r *Records) { r.Publication.Snapshot.SubscriptionID = "x" },
		"snapshot revision":        func(r *Records) { r.Publication.Snapshot.Revision = "rev-2" },
		"fragment foreign pub":     foreignFrag(func(k *FragmentKey) { k.Publication.ObjectID = "x" }),
		"fragment foreign scope":   foreignFrag(func(k *FragmentKey) { k.Publication.Scope.AccountID = "x" }),
		"fragment foreign sub":     foreignFrag(func(k *FragmentKey) { k.Entry.Scope.SubscriptionID = "x" }),
		"fragment no profile":      foreignFrag(func(k *FragmentKey) { k.Entry.Scope.ProfileID = "" }),
		"fragment no fence":        foreignFrag(func(k *FragmentKey) { k.Entry.ConfigFence = feed.Fence{} }),
		"fragment no digest":       foreignFrag(func(k *FragmentKey) { k.RuntimeDigest = "" }),
		"fragment zero time":       foreignFrag(func(k *FragmentKey) { k.VerifiedAt = time.Time{} }),
		"fragment empty payload":   func(r *Records) { r.Fragments[0].ClientEntry = "" },
		"missing foreign pub":      foreignMiss(func(k *FragmentKey) { k.Publication.Revision = "x" }),
		"missing foreign sub":      foreignMiss(func(k *FragmentKey) { k.Entry.Scope.SubscriptionID = "x" }),
		"missing zero time":        foreignMiss(func(k *FragmentKey) { k.VerifiedAt = time.Time{} }),
		"missing zero key":         foreignMiss(func(k *FragmentKey) { *k = FragmentKey{} }),
		"duplicate fragment": func(r *Records) {
			r.Fragments = append(r.Fragments, r.Fragments[0])
		},
		"duplicate fragment normalized time": func(r *Records) {
			d := r.Fragments[0]
			d.Key.VerifiedAt = d.Key.VerifiedAt.In(time.FixedZone("x", 7200))
			r.Fragments = append(r.Fragments, d)
		},
		"duplicate missing": func(r *Records) { r.Missing = append(r.Missing, r.Missing[0]) },
		"duplicate missing normalized time": func(r *Records) {
			d := r.Missing[0]
			d.VerifiedAt = d.VerifiedAt.In(time.FixedZone("x", -7200))
			r.Missing = append(r.Missing, d)
		},
		"fragment also missing": func(r *Records) { r.Missing = append(r.Missing, r.Fragments[0].Key) },
		"fragment also missing normalized": func(r *Records) {
			k := r.Fragments[0].Key
			k.VerifiedAt = k.VerifiedAt.In(time.FixedZone("x", 3600))
			r.Missing = append(r.Missing, k)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := rsRecords()
			mutate(&r)
			s, err := NewReadSet(r)
			if err == nil || s != nil {
				t.Fatalf("accepted invalid records: %v", err)
			}
			if !errors.Is(err, feed.ErrUntrustedSnapshot) {
				t.Fatalf("want ErrUntrustedSnapshot, got %v", err)
			}
			if strings.Contains(err.Error(), rsSecret) || strings.Contains(err.Error(), "obj-1") || strings.Contains(err.Error(), "acc-1") {
				t.Fatalf("error leaks data: %v", err)
			}
		})
	}
}

func TestNewReadSet_NilReceiptDoesNotPanic(t *testing.T) {
	r := rsRecords()
	r.Owner.Authority.Receipt = nil
	if _, err := NewReadSet(r); err == nil {
		t.Fatal("want error")
	}
}

func TestReadSet_InputAliasingFrozen(t *testing.T) {
	r := rsRecords()
	s := rsMust(t, r)

	// Mutate every caller-held reference after construction.
	r.Owner.Authority.Receipt.Revision = "evil"
	*r.Owner.Authority.Receipt.Header.ExpiresAt = time.Unix(1, 0)
	r.Owner.Authority.Entitlement.DisableReasons[0] = "evil"
	r.Owner.Authority.Profiles["A"].AcceptedAck.RuntimeDigest = "evil"
	r.Owner.Authority.Profiles["Z"] = feed.Profile{}
	delete(r.Owner.Authority.Bindings, "cfg-A")
	r.Publication.Snapshot.Entries[0].Descriptor.ConfigRef = "evil"
	r.Publication.Snapshot.Entries[0].Availability = "evil"
	r.Fragments[0].ClientEntry = "evil"
	r.Fragments[0].Key.RuntimeDigest = "evil"
	r.Missing[0].RuntimeDigest = "evil"

	ctx := context.Background()
	v, err := s.ReadOwner(ctx, rsScope())
	if err != nil {
		t.Fatal(err)
	}
	a := v.Authority
	if a.Receipt.Revision != "rev-1" || a.Receipt.Header.ExpiresAt.Equal(time.Unix(1, 0)) ||
		a.Entitlement.DisableReasons[0] != "r1" || a.Profiles["A"].AcceptedAck.RuntimeDigest != "dg-A" ||
		len(a.Profiles) != 1 || len(a.Bindings) != 1 {
		t.Fatalf("owner view aliased input: %+v", a)
	}
	p, _ := s.ReadAcknowledged(ctx, rsPubKey())
	if p.Snapshot.Entries[0].Descriptor.ConfigRef != "cfg-A" || p.Snapshot.Entries[0].Availability != "" {
		t.Fatalf("snapshot aliased input: %+v", p.Snapshot)
	}
	if f, err := s.ReadVerified(ctx, rsFragKey("A")); err != nil || f.ClientEntry != "vless://A-"+rsSecret {
		t.Fatalf("fragment aliased input: %+v %v", f, err)
	}
	if _, err := s.ReadVerified(ctx, rsFragKey("B")); err != feed.ErrUnavailable {
		t.Fatalf("missing aliased input: %v", err)
	}
}

func TestReadSet_OutputAliasingFrozen(t *testing.T) {
	s := rsMust(t, rsRecords())
	ctx := context.Background()

	v, _ := s.ReadOwner(ctx, rsScope())
	v.Authority.Receipt.Revision = "evil"
	*v.Authority.Receipt.Header.ExpiresAt = time.Unix(1, 0)
	v.Authority.Entitlement.DisableReasons[0] = "evil"
	v.Authority.Profiles["A"].AcceptedAck.RuntimeDigest = "evil"
	delete(v.Authority.Profiles, "A")
	delete(v.Authority.Bindings, "cfg-A")

	p, _ := s.ReadAcknowledged(ctx, rsPubKey())
	p.Snapshot.Entries[0].Descriptor.ConfigRef = "evil"
	p.Snapshot.Entries[0] = feed.Candidate{}

	v2, _ := s.ReadOwner(ctx, rsScope())
	a := v2.Authority
	if a.Receipt.Revision != "rev-1" || a.Receipt.Header.ExpiresAt.Equal(time.Unix(1, 0)) ||
		a.Entitlement.DisableReasons[0] != "r1" || a.Profiles["A"].AcceptedAck == nil ||
		a.Profiles["A"].AcceptedAck.RuntimeDigest != "dg-A" || len(a.Bindings) != 1 {
		t.Fatalf("stored authority mutated via output: %+v", a)
	}
	p2, _ := s.ReadAcknowledged(ctx, rsPubKey())
	if p2.Snapshot.Entries[0].Descriptor == nil || p2.Snapshot.Entries[0].Descriptor.ConfigRef != "cfg-A" {
		t.Fatalf("stored snapshot mutated via output: %+v", p2.Snapshot)
	}
}

func TestReadSet_ConcurrentReaders(t *testing.T) {
	s := rsMust(t, rsRecords())
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			for j := 0; j < 50; j++ {
				v, err := s.ReadOwner(ctx, rsScope())
				if err != nil {
					t.Error(err)
					return
				}
				v.Authority.Profiles["A"].AcceptedAck.RuntimeDigest = "x"
				v.Authority.Entitlement.DisableReasons[0] = "x"
				p, err := s.ReadAcknowledged(ctx, rsPubKey())
				if err != nil {
					t.Error(err)
					return
				}
				p.Snapshot.Entries[0].Descriptor.ConfigRef = "x"
				if _, err := s.ReadVerified(ctx, rsFragKey("A")); err != nil {
					t.Error(err)
					return
				}
				if _, err := s.ReadVerified(ctx, rsFragKey("B")); err != feed.ErrUnavailable {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestReadSet_ErrorsCarryNoData(t *testing.T) {
	s := rsMust(t, rsRecords())
	k := rsFragKey("A")
	k.RuntimeDigest = rsSecret
	_, err := s.ReadVerified(context.Background(), k)
	if err == nil || strings.Contains(err.Error(), rsSecret) {
		t.Fatalf("error must exist and not echo lookup: %v", err)
	}
}
