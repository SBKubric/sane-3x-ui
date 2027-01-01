//go:build fleet_descriptor_handoff

package descriptorhandoff_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/profileack"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

const (
	clientA         = "vless://11111111-1111-4111-8111-111111111111@edge-a.example:443?security=tls&type=tcp#Default"
	clientB         = "vless://22222222-2222-4222-8222-222222222222@edge-b.example:443?mode=auto&path=%2Fshare&security=tls&type=xhttp#DE%20/%20Route%20B"
	logicalHeader   = "upload=0; download=17; total=0; expire=0"
	syntheticBearer = "Bearer synthetic-e08-http-only"
	confirmedObject = "fixture-confirmed-publication-a-b"
)

type httpJointAuth struct{ j *joint }

func (a httpJointAuth) Authenticate(r *http.Request) (feed.Caller, error) {
	if r.Header.Get("Authorization") != syntheticBearer {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	return *a.j.authority.Caller, nil
}

type jointOwner struct {
	j        *joint
	scope    delivery.ReadKey
	objectID string
	reads    int
}

func (o *jointOwner) ReadOwner(_ context.Context, key delivery.ReadKey) (handoff.OwnerView, error) {
	o.reads++
	if key != o.scope {
		return handoff.OwnerView{}, feed.ErrUntrustedSnapshot
	}
	return handoff.OwnerView{Authority: o.j.authority, ObjectID: o.objectID}, nil
}

type jointPublications struct {
	records map[handoff.PublicationKey]handoff.Publication
	lookups []handoff.PublicationKey
}

func (p *jointPublications) ReadAcknowledged(_ context.Context, key handoff.PublicationKey) (handoff.Publication, error) {
	p.lookups = append(p.lookups, key)
	record, ok := p.records[key]
	if !ok {
		return handoff.Publication{}, feed.ErrUntrustedSnapshot
	}
	return record, nil
}

type jointFragments struct {
	records map[handoff.FragmentKey]handoff.Fragment
	lookups []handoff.FragmentKey
}

func (s *jointFragments) ReadVerified(_ context.Context, key handoff.FragmentKey) (handoff.Fragment, error) {
	s.lookups = append(s.lookups, key)
	f, ok := s.records[key]
	if !ok {
		return handoff.Fragment{}, feed.ErrUnavailable
	}
	return f, nil
}

type jointHTTP struct {
	j            *joint
	owner        jointOwner
	publications jointPublications
	fragments    jointFragments
	pub          handoff.PublicationKey
}

func newJointHTTP(t *testing.T) *jointHTTP {
	t.Helper()
	return newJointHTTPFor(t, newJoint(t))
}

// newJointHTTPFor wraps an already issued joint in the protected fixture stores.
func newJointHTTPFor(t *testing.T, j *joint) *jointHTTP {
	t.Helper()
	caller := j.fixtures.Feed.Caller
	key := delivery.ReadKey{AccountID: caller.AccountID, SubscriptionID: caller.SubscriptionID,
		BearerRevision: caller.BearerRevision, Representation: representation}
	pub := handoff.PublicationKey{Scope: key, Revision: j.fixtures.Feed.Owner.Revision, ObjectID: confirmedObject}
	x := &jointHTTP{j: j, owner: jointOwner{j: j, scope: key, objectID: confirmedObject}, pub: pub}
	x.publications.records = map[handoff.PublicationKey]handoff.Publication{pub: {Key: pub, Snapshot: j.snapshot}}
	x.fragments.records = make(map[handoff.FragmentKey]handoff.Fragment)
	for i, label := range []string{"A", "B"} {
		// The protected fixture store is populated from independent provisioning
		// inputs, not from Accept's result, the candidate, or lookup arguments.
		key := x.provisioned(pub, label)
		x.fragments.records[key] = handoff.Fragment{Key: key, ClientEntry: []string{clientA, clientB}[i]}
	}
	return x
}

func (x *jointHTTP) provisioned(pub handoff.PublicationKey, label string) handoff.FragmentKey {
	p := x.j.fixtures.Feed.Profiles[label]
	return handoff.FragmentKey{Publication: pub, Entry: delivery.RenderKey{
		Scope: p.Scope, ConfigRef: p.ConfigRef, PublicEntryRef: p.Path.PublicEntryRef,
		PublishedRevision: p.Path.PublishedRevision, ConfigFence: x.j.fixtures.Bindings[p.ConfigRef].Fence,
	}, RuntimeDigest: "fixture-local-outcome-" + label, VerifiedAt: x.j.fixtures.Ack.IssuedAt.Add(time.Second).UTC()}
}

func (x *jointHTTP) handler(base64 bool) http.Handler {
	return handoff.New(handoff.Config{
		Authenticator: httpJointAuth{x.j}, Owner: &x.owner, Publication: &x.publications, Fragments: &x.fragments,
		Query: feed.Query{Representation: representation, Protocols: []string{"VLESS"}},
		Now:   func() time.Time { return x.j.authority.Context.Now }, EncodeBase64: base64,
	})
}

func deliveryResponse(h http.Handler) *httptest.ResponseRecorder {
	r := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", syntheticBearer)
	h.ServeHTTP(r, req)
	return r
}

func wantVLESS(t *testing.T, rec *httptest.ResponseRecorder, body string) {
	t.Helper()
	r := rec.Result()
	if r.StatusCode != http.StatusOK || rec.Body.String() != body ||
		!slices.Equal(r.Header.Values("Subscription-Userinfo"), []string{logicalHeader}) ||
		r.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
		r.Header.Get("Vary") != "User-Agent" || r.Header.Get("Cache-Control") != "no-store, private" {
		t.Fatalf("expected the exact VLESS list and one logical header, got status %d", r.StatusCode)
	}
	if len(r.Header) != 4 {
		t.Fatalf("unexpected metadata in profile list response: %d header names", len(r.Header))
	}
}

func TestDescriptorHTTPDelivery(t *testing.T) {
	const body = clientA + "\n" + clientB + "\n"
	for _, tc := range []struct {
		name, body string
		base64     bool
	}{
		{"raw", body, false},
		{"base64", base64.StdEncoding.EncodeToString([]byte(body)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newJointHTTP(t)
			wantVLESS(t, deliveryResponse(x.handler(tc.base64)), tc.body)
			if x.owner.reads != 1 || !slices.Equal(x.publications.lookups, []handoff.PublicationKey{x.pub}) ||
				!slices.Equal(x.fragments.lookups, []handoff.FragmentKey{x.provisioned(x.pub, "A"), x.provisioned(x.pub, "B")}) {
				t.Fatal("expected one pinned read and independent A/B lookups in publication order")
			}
		})
	}
}

func TestDescriptorHTTPKeepsBWhenNewAcknowledgedPublicationHasNoA(t *testing.T) {
	for _, state := range []string{"UNAVAILABLE", "UNKNOWN"} {
		t.Run(state, func(t *testing.T) {
			x := newJointHTTP(t)
			h := x.handler(true)
			wantVLESS(t, deliveryResponse(h), base64.StdEncoding.EncodeToString([]byte(clientA+"\n"+clientB+"\n")))

			// Simulate separately acknowledged publisher and owner records. Only
			// the new publication changes A; B retains its actual verified ACK.
			next := x.pub
			next.Revision, next.ObjectID = "9007199254740994", "fixture-confirmed-without-a"
			p := x.publications.records[x.pub].Snapshot
			p.Revision = "9007199254740994"
			p.Entries = slices.Clone(p.Entries)
			p.Entries[0] = feed.Candidate{Scope: p.Entries[0].Scope, Availability: state}
			x.publications.records[next] = handoff.Publication{Key: next, Snapshot: p}
			x.owner.objectID, x.j.authority.Receipt.Revision = "fixture-confirmed-without-a", "9007199254740994"
			b := x.provisioned(next, "B")
			x.fragments.records[b] = handoff.Fragment{Key: b, ClientEntry: clientB}

			x.fragments.lookups = nil
			wantVLESS(t, deliveryResponse(h), base64.StdEncoding.EncodeToString([]byte(clientB+"\n")))
			if !slices.Equal(x.publications.lookups, []handoff.PublicationKey{x.pub, next}) ||
				!slices.Equal(x.fragments.lookups, []handoff.FragmentKey{b}) {
				t.Fatal("wanted the new acknowledged object and only B's exact fragment lookup")
			}
		})
	}
}

func wantUnavailable(t *testing.T, rec *httptest.ResponseRecorder, code string) {
	t.Helper()
	r := rec.Result()
	want := `{"code":"` + code + `","message":"Subscription unavailable","retryable":true}`
	if r.StatusCode != http.StatusServiceUnavailable || rec.Body.String() != want ||
		len(r.Header.Values("Subscription-Userinfo")) != 0 || r.Header.Get("Content-Type") != "application/json" ||
		r.Header.Get("Cache-Control") != "no-store, private" || len(r.Header) != 2 {
		t.Fatalf("want only the safe %s response, got HTTP %d", code, r.StatusCode)
	}
}

func TestDescriptorHTTPRejectsAggregateWithoutPartialResponse(t *testing.T) {
	t.Run("candidate_mismatch", func(t *testing.T) {
		x := newJointHTTP(t)
		p := x.publications.records[x.pub]
		p.Snapshot.Header.Usage.DownBytes = "18"
		x.publications.records[x.pub] = p
		wantUnavailable(t, deliveryResponse(x.handler(false)), "UNTRUSTED_SNAPSHOT")
		if len(x.fragments.lookups) != 0 {
			t.Fatal("untrusted aggregate reached the protected fragment store")
		}
	})
	t.Run("trusted_but_unrepresentable", func(t *testing.T) {
		x := newJointHTTP(t)
		x.j.authority.Receipt.Header.Usage = feed.Usage{Reason: "NOT_OBSERVED"}
		p := x.publications.records[x.pub]
		p.Snapshot.Header.Usage = feed.Usage{Reason: "NOT_OBSERVED"}
		x.publications.records[x.pub] = p
		wantUnavailable(t, deliveryResponse(x.handler(true)), "UNAVAILABLE")
		if !slices.Equal(x.fragments.lookups, []handoff.FragmentKey{x.provisioned(x.pub, "A"), x.provisioned(x.pub, "B")}) {
			t.Fatal("expected both genuine receipts to reach resolution before the formatter rejects the aggregate")
		}
	})
}

func TestDescriptorHTTPRepeatReadsCurrentAuthority(t *testing.T) {
	x := newJointHTTP(t)
	j := x.j
	h := x.handler(false)
	a, current := j.agents["A"], j.current("A")
	accepted, err := profileack.Accept(a.exported, j.descriptorEvidence(current, a.runtime.outcome))
	if err != nil || accepted == nil || *accepted != *current.AcceptedAck {
		t.Fatal("control requires a currently valid repeat of E05's exported ACK")
	}
	const both = clientA + "\n" + clientB + "\n"
	wantVLESS(t, deliveryResponse(h), both)
	wantVLESS(t, deliveryResponse(h), both)

	// Retain the acknowledged publication, issued binding, accepted ALLOW,
	// still-active runtime and independent probe. Only current owner authority
	// changes, with the same clock, so a cached read would still serve A.
	current.Access, current.Fence.RevocationRevision = "DENY", "12"
	j.setCurrent(current)
	rejectACK(t, a.exported, j.descriptorEvidence(current, a.runtime.outcome), profileack.ErrStaleRevision)
	x.fragments.lookups = nil
	wantVLESS(t, deliveryResponse(h), clientB+"\n")
	wantVLESS(t, deliveryResponse(h), clientB+"\n")
	b := x.provisioned(x.pub, "B")
	if !slices.Equal(x.fragments.lookups, []handoff.FragmentKey{b, b}) || x.owner.reads != 4 {
		t.Fatal("repeat reused a stale owner view or tried to resolve revoked A")
	}

	j.authority.Context.CurrentAuthorityWatermark = "42"
	x.fragments.lookups = nil
	wantUnavailable(t, deliveryResponse(h), "UNTRUSTED_SNAPSHOT")
	if x.owner.reads != 5 || len(x.fragments.lookups) != 0 {
		t.Fatal("a current watermark mismatch must discard the whole last publication")
	}
}

func TestDescriptorHTTPBaseACKDoesNotAuthorizeFragment(t *testing.T) {
	x := newJointHTTP(t)
	j := x.j
	p, a := j.current("A"), j.agents["A"]
	accepted, err := profileack.Accept(a.ack, j.evidence(p, j.ct[baseCase], a.runtime.outcome))
	if err != nil || accepted != nil {
		t.Fatal("existing acceptor must accept bare CE ACK without a CF receipt")
	}
	p.AcceptedAck = accepted
	j.setCurrent(p)
	wantVLESS(t, deliveryResponse(x.handler(false)), clientB+"\n")
	if !slices.Equal(x.fragments.lookups, []handoff.FragmentKey{x.provisioned(x.pub, "B")}) {
		t.Fatal("candidate or probe substituted for A's missing accepted CF receipt")
	}
}

func TestDescriptorHTTPRejectsWrongPublicationIdentity(t *testing.T) {
	x := newJointHTTP(t)
	p := x.publications.records[x.pub]
	// Keep the exact same candidate including revisions and aggregate. Only
	// the protected identity of the returned publication is different.
	p.Key.ObjectID = "same-fields-but-unacknowledged-object"
	x.publications.records[x.pub] = p
	wantUnavailable(t, deliveryResponse(x.handler(false)), "UNTRUSTED_SNAPSHOT")
	if len(x.fragments.lookups) != 0 {
		t.Fatal("an independently mismatched publication reached fragment resolution")
	}
}

func TestDescriptorHTTPRejectsWrongStoredFragmentBinding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*handoff.FragmentKey)
	}{
		{"different_publication", func(k *handoff.FragmentKey) { k.Publication.ObjectID = "older-object" }},
		{"different_edge", func(k *handoff.FragmentKey) { k.Entry.PublicEntryRef = "different-edge-in-same-revision" }},
		{"different_runtime_outcome", func(k *handoff.FragmentKey) { k.RuntimeDigest = "older-outcome" }},
		{"different_verified_time", func(k *handoff.FragmentKey) { k.VerifiedAt = k.VerifiedAt.Add(time.Nanosecond) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newJointHTTP(t)
			b := x.provisioned(x.pub, "B")
			fragment := x.fragments.records[b]
			tc.change(&fragment.Key)
			x.fragments.records[b] = fragment
			wantUnavailable(t, deliveryResponse(x.handler(false)), "UNAVAILABLE")
			if !slices.Equal(x.fragments.lookups, []handoff.FragmentKey{x.provisioned(x.pub, "A"), b}) {
				t.Fatal("the renderer did not reach the mismatched B binding after resolving A")
			}
		})
	}
}
