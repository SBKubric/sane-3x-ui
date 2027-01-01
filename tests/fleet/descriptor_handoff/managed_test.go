//go:build fleet_descriptor_handoff

package descriptorhandoff_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

const managedID = "synthetic-list-0001"

var managedTarget = "/sub/" + managedID

// managedClientB2 is a distinct synthetic payload, so a stale read is visible.
var managedClientB2 = strings.Replace(clientB, "Route%20B", "Route%20B2", 1)

// managedJourney models the trusted owner transaction. Everything returned from
// load is assembled from independent fixture state (receipt, publications and
// provisioned fragments), never from the key that Load is called with.
type managedJourney struct {
	x         *jointHTTP
	loads     int
	loadErr   error
	authPaths []string
	missing   []handoff.FragmentKey // explicit confirmed local misses
	extra     []handoff.Fragment    // raw additions: foreign, duplicate, conflicting
	mutate    func(*handoff.Records)
}

func newManagedJourney(t *testing.T) *managedJourney {
	t.Helper()
	return &managedJourney{x: newJointHTTP(t)}
}

type managedAuth struct{ m *managedJourney }

func (a managedAuth) Authenticate(r *http.Request) (feed.Caller, error) {
	a.m.authPaths = append(a.m.authPaths, r.URL.Path)
	if r.Header.Get("Authorization") != syntheticBearer {
		return feed.Caller{}, feed.ErrUnauthenticated
	}
	return *a.m.x.j.authority.Caller, nil
}

func (m *managedJourney) load(_ context.Context, key delivery.ReadKey) (handoff.Records, error) {
	m.loads++
	if m.loadErr != nil {
		return handoff.Records{}, m.loadErr
	}
	x := m.x
	if key != x.owner.scope {
		return handoff.Records{}, feed.ErrUntrustedSnapshot
	}
	cur := handoff.PublicationKey{Scope: x.owner.scope, Revision: x.j.authority.Receipt.Revision, ObjectID: x.owner.objectID}
	pub, ok := x.publications.records[cur]
	if !ok {
		return handoff.Records{}, feed.ErrUntrustedSnapshot
	}
	var frags []handoff.Fragment
	for _, f := range x.fragments.records {
		if f.Key.Publication == cur {
			frags = append(frags, f)
		}
	}
	frags = append(frags, m.extra...)
	r := handoff.Records{
		Scope:       x.owner.scope,
		Owner:       handoff.OwnerView{Authority: x.j.authority, ObjectID: x.owner.objectID},
		Publication: pub,
		Fragments:   frags,
		Missing:     slices.Clone(m.missing),
	}
	if m.mutate != nil {
		m.mutate(&r)
	}
	return r, nil
}

// handler is the single reused managed handler of one journey.
func (m *managedJourney) handler(b64 bool) http.Handler {
	x := m.x
	return handoff.NewManaged(handoff.ManagedConfig{
		Authenticator: managedAuth{m},
		Load:          m.load,
		Query:         feed.Query{Representation: representation, Protocols: []string{"VLESS"}},
		Now:           func() time.Time { return x.j.authority.Context.Now },
		EncodeBase64:  b64,
	})
}

func (m *managedJourney) do(h http.Handler, method, target string, bearer bool) *httptest.ResponseRecorder {
	m.loads, m.authPaths = 0, nil
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, nil)
	if bearer {
		req.Header.Set("Authorization", syntheticBearer)
	}
	h.ServeHTTP(rec, req)
	return rec
}

// publish records a new acknowledged publication and moves the owner to it.
// states[i] != "" makes entry i (0=A, 1=B) an unavailable candidate; it then has
// no fragment. Labels in missing get an explicit Missing binding and no fragment.
func (m *managedJourney) publish(rev, object string, states [2]string, texts map[string]string, missing ...string) {
	x := m.x
	next := x.pub
	next.Revision, next.ObjectID = rev, object
	s := x.publications.records[x.pub].Snapshot
	s.Revision = rev
	s.Entries = slices.Clone(s.Entries)
	for i, state := range states {
		if state != "" {
			s.Entries[i] = feed.Candidate{Scope: s.Entries[i].Scope, Availability: state}
		}
	}
	x.publications.records[next] = handoff.Publication{Key: next, Snapshot: s}
	x.owner.objectID, x.j.authority.Receipt.Revision = object, rev
	m.missing, m.extra = nil, nil
	for i, label := range []string{"A", "B"} {
		if states[i] != "" {
			continue
		}
		key := x.provisioned(next, label)
		if slices.Contains(missing, label) {
			m.missing = append(m.missing, key)
			continue
		}
		text := map[string]string{"A": clientA, "B": clientB}[label]
		if t, ok := texts[label]; ok {
			text = t
		}
		x.fragments.records[key] = handoff.Fragment{Key: key, ClientEntry: text}
	}
}

func (m *managedJourney) wantServed(t *testing.T, rec *httptest.ResponseRecorder, b64 bool, target string, lines ...string) {
	t.Helper()
	body := strings.Join(lines, "\n") + "\n"
	if b64 {
		body = base64.StdEncoding.EncodeToString([]byte(body))
	}
	wantVLESS(t, rec, body)
	if m.loads != 1 || !slices.Equal(m.authPaths, []string{target, target}) {
		t.Fatalf("want one load and two authentications of the original path, got %d loads, %d auth calls", m.loads, len(m.authPaths))
	}
}

// wantSafeFailure accepts the fixed 503 decisions only. Which of the two codes
// is produced depends on the boundary that rejected the read.
func wantSafeFailure(t *testing.T, rec *httptest.ResponseRecorder, codes ...string) {
	t.Helper()
	got := rec.Body.String()
	for _, code := range codes {
		if got == `{"code":"`+code+`","message":"Subscription unavailable","retryable":true}` {
			wantUnavailable(t, rec, code)
			return
		}
	}
	t.Fatalf("expected a fixed safe failure %v, got HTTP %d", codes, rec.Code)
}

var managedProtected = []string{clientA, clientB, managedClientB2, confirmedObject, "synthetic-e08", "fixture-local-outcome",
	"edge-a.example", "edge-b.example", "fixture-confirmed", "fixture-cf-v1"}

func captureLogs(t *testing.T) func() {
	t.Helper()
	var buf bytes.Buffer
	old, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old); log.SetFlags(flags) })
	return func() {
		t.Helper()
		for _, s := range managedProtected {
			if strings.Contains(buf.String(), s) {
				t.Fatal("a protected synthetic value reached the process log")
			}
		}
	}
}

func noProtectedIn(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	all := rec.Body.String()
	for k, v := range rec.Header() {
		all += k + v[0]
	}
	for _, s := range managedProtected {
		if strings.Contains(all, s) {
			t.Fatal("a protected synthetic value reached a failure response")
		}
	}
	if rec.Header().Get("Location") != "" {
		t.Fatal("managed surface must never redirect")
	}
}

func TestManagedJourneyOneListThroughOneHandler(t *testing.T) {
	for _, mode := range []struct {
		name string
		b64  bool
	}{{"raw", false}, {"base64", true}} {
		t.Run(mode.name, func(t *testing.T) {
			logs := captureLogs(t)
			m := newManagedJourney(t)
			h := m.handler(mode.b64)
			get := func() *httptest.ResponseRecorder { return m.do(h, http.MethodGet, managedTarget, true) }

			// A (Default) and B served from the real E05 ACK joint fixtures.
			m.wantServed(t, get(), mode.b64, managedTarget, clientA, clientB)

			// Default remains; B is an unavailable candidate in the new publication.
			m.publish("9007199254740994", "fixture-confirmed-a-only", [2]string{"", "UNAVAILABLE"}, nil)
			m.wantServed(t, get(), mode.b64, managedTarget, clientA)

			// A newly acknowledged publication brings back both, once each, with fresh B bytes.
			m.publish("9007199254740995", "fixture-confirmed-a-and-b", [2]string{}, map[string]string{"B": managedClientB2})
			m.wantServed(t, get(), mode.b64, managedTarget, clientA, managedClientB2)

			// Explicit confirmed local B miss: only A, no substitution.
			m.publish("9007199254740996", "fixture-confirmed-b-miss", [2]string{}, nil, "B")
			m.wantServed(t, get(), mode.b64, managedTarget, clientA)

			// A absent, B healthy.
			m.publish("9007199254740997", "fixture-confirmed-b-only", [2]string{"UNKNOWN", ""}, nil)
			m.wantServed(t, get(), mode.b64, managedTarget, clientB)

			// Both confirmed local misses: the existing 503, no aggregate.
			m.publish("9007199254740998", "fixture-confirmed-both-miss", [2]string{}, nil, "A", "B")
			rec := get()
			wantUnavailable(t, rec, "UNAVAILABLE")
			noProtectedIn(t, rec)
			if m.loads != 1 {
				t.Fatalf("want one load for the all-missing request, got %d", m.loads)
			}

			// Both removed by projection: same existing 503.
			m.publish("9007199254740999", "fixture-confirmed-none", [2]string{"UNAVAILABLE", "UNAVAILABLE"}, nil)
			rec = get()
			wantUnavailable(t, rec, "UNAVAILABLE")
			noProtectedIn(t, rec)
			logs()
		})
	}
}

func TestManagedRejectsContradictionsWithoutPartialSuccess(t *testing.T) {
	wrongB := func(change func(*handoff.FragmentKey)) func(*managedJourney) {
		return func(m *managedJourney) {
			b := m.x.provisioned(m.x.pub, "B")
			f := m.x.fragments.records[b]
			change(&f.Key)
			m.x.fragments.records[b] = f
		}
	}
	older := func(k handoff.PublicationKey) handoff.PublicationKey { k.ObjectID = "older-object"; return k }
	for _, tc := range []struct {
		name  string
		setup func(*managedJourney)
		codes []string
	}{
		{"unlisted_B", func(m *managedJourney) {
			delete(m.x.fragments.records, m.x.provisioned(m.x.pub, "B"))
		}, []string{"UNAVAILABLE", "UNTRUSTED_SNAPSHOT"}},
		{"miss_listed_for_wrong_digest", func(m *managedJourney) {
			b := m.x.provisioned(m.x.pub, "B")
			delete(m.x.fragments.records, b)
			b.RuntimeDigest = "another-outcome"
			m.missing = []handoff.FragmentKey{b}
		}, []string{"UNAVAILABLE", "UNTRUSTED_SNAPSHOT"}},
		{"miss_listed_for_foreign_publication", func(m *managedJourney) {
			b := m.x.provisioned(m.x.pub, "B")
			delete(m.x.fragments.records, b)
			b.Publication = older(b.Publication)
			m.missing = []handoff.FragmentKey{b}
		}, []string{"UNAVAILABLE", "UNTRUSTED_SNAPSHOT"}},
		{"miss_contradicts_present_fragment", func(m *managedJourney) {
			m.missing = []handoff.FragmentKey{m.x.provisioned(m.x.pub, "B")}
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"foreign_publication_fragment", func(m *managedJourney) {
			f := m.x.fragments.records[m.x.provisioned(m.x.pub, "B")]
			f.Key.Publication = older(f.Key.Publication)
			m.extra = []handoff.Fragment{f}
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"duplicate_fragment", func(m *managedJourney) {
			m.extra = []handoff.Fragment{m.x.fragments.records[m.x.provisioned(m.x.pub, "A")]}
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"conflicting_duplicate_fragment", func(m *managedJourney) {
			f := m.x.fragments.records[m.x.provisioned(m.x.pub, "A")]
			f.ClientEntry = managedClientB2
			m.extra = []handoff.Fragment{f}
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"duplicate_after_time_normalization", func(m *managedJourney) {
			f := m.x.fragments.records[m.x.provisioned(m.x.pub, "A")]
			f.Key.VerifiedAt = f.Key.VerifiedAt.In(time.FixedZone("synthetic", 3*3600))
			m.extra = []handoff.Fragment{f}
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"empty_payload", func(m *managedJourney) {
			b := m.x.provisioned(m.x.pub, "B")
			f := m.x.fragments.records[b]
			f.ClientEntry = ""
			m.x.fragments.records[b] = f
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"wrong_edge", wrongB(func(k *handoff.FragmentKey) { k.Entry.PublicEntryRef = "different-edge" }), []string{"UNAVAILABLE", "UNTRUSTED_SNAPSHOT"}},
		{"wrong_fence", wrongB(func(k *handoff.FragmentKey) { k.Entry.ConfigFence.RevocationRevision += "x" }), []string{"UNAVAILABLE", "UNTRUSTED_SNAPSHOT"}},
		{"wrong_outcome", wrongB(func(k *handoff.FragmentKey) { k.RuntimeDigest = "older-outcome" }), []string{"UNAVAILABLE", "UNTRUSTED_SNAPSHOT"}},
		{"wrong_verified_time", wrongB(func(k *handoff.FragmentKey) { k.VerifiedAt = k.VerifiedAt.Add(time.Nanosecond) }), []string{"UNAVAILABLE", "UNTRUSTED_SNAPSHOT"}},
		{"wrong_scope", wrongB(func(k *handoff.FragmentKey) { k.Entry.Scope.ProfileID = "other-profile" }), []string{"UNAVAILABLE", "UNTRUSTED_SNAPSHOT"}},
		{"wrong_publication_identity", func(m *managedJourney) {
			m.mutate = func(r *handoff.Records) { r.Publication.Key.ObjectID = "same-fields-but-unacknowledged-object" }
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"wrong_owner_object", func(m *managedJourney) {
			m.mutate = func(r *handoff.Records) { r.Owner.ObjectID = "other-confirmed-object" }
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"nil_receipt", func(m *managedJourney) {
			m.mutate = func(r *handoff.Records) { r.Owner.Authority.Receipt = nil }
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"foreign_scope", func(m *managedJourney) {
			m.mutate = func(r *handoff.Records) { r.Scope.SubscriptionID = "other-subscription" }
		}, []string{"UNTRUSTED_SNAPSHOT"}},
		{"load_reports_unavailable", func(m *managedJourney) { m.loadErr = feed.ErrUnavailable }, []string{"UNTRUSTED_SNAPSHOT"}},
		{"load_fails", func(m *managedJourney) { m.loadErr = errors.New("synthetic-failure-with-clientA " + clientA) }, []string{"UNTRUSTED_SNAPSHOT"}},
		{"load_cancelled", func(m *managedJourney) { m.loadErr = context.Canceled }, []string{"UNTRUSTED_SNAPSHOT"}},
	} {
		for _, b64 := range []bool{false, true} {
			name := tc.name + "/raw"
			if b64 {
				name = tc.name + "/base64"
			}
			t.Run(name, func(t *testing.T) {
				logs := captureLogs(t)
				m := newManagedJourney(t)
				tc.setup(m)
				rec := m.do(m.handler(b64), http.MethodGet, managedTarget, true)
				wantSafeFailure(t, rec, tc.codes...)
				noProtectedIn(t, rec)
				if m.loads != 1 {
					t.Fatalf("want exactly one load, got %d", m.loads)
				}
				logs()
			})
		}
	}
}

func TestManagedRejectsUnsupportedRequestsBeforeLoad(t *testing.T) {
	logs := captureLogs(t)
	m := newManagedJourney(t)
	h := m.handler(false)
	for _, target := range []string{"/", "/sub", "/sub/", managedTarget + "/", managedTarget + "/extra", "/sub//" + managedID,
		"/sub/.", "/sub/..", "/sub/../sub/" + managedID, "/sub/%2e%2e", "/sub/a%2Fb", "/sub/a%5Cb", "/SUB/" + managedID,
		"/other/" + managedID, "/json/" + managedID} {
		rec := m.do(h, http.MethodGet, target, true)
		if rec.Code == http.StatusOK || m.loads != 0 {
			t.Fatalf("path %q must not reach protected reads (HTTP %d, %d loads)", target, rec.Code, m.loads)
		}
		noProtectedIn(t, rec)
		if strings.Contains(rec.Body.String(), managedID) {
			t.Fatalf("path %q was echoed", target)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead, http.MethodOptions} {
		rec := m.do(h, method, managedTarget, true)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet || m.loads != 0 {
			t.Fatalf("%s: want 405 with Allow: GET and no load, got %d (%d loads)", method, rec.Code, m.loads)
		}
		noProtectedIn(t, rec)
	}
	rec := m.do(h, http.MethodGet, managedTarget, false)
	if rec.Code != http.StatusUnauthorized || m.loads != 0 ||
		rec.Body.String() != `{"code":"UNAUTHENTICATED","message":"Access denied","retryable":false}` {
		t.Fatalf("unauthenticated request: want 401 and no load, got %d (%d loads)", rec.Code, m.loads)
	}
	if len(m.authPaths) == 0 || m.authPaths[0] != managedTarget {
		t.Fatal("the authenticator did not see the original, unrewritten request path")
	}
	noProtectedIn(t, rec)

	// The same handler is still usable afterwards and holds nothing between requests.
	m.wantServed(t, m.do(h, http.MethodGet, managedTarget, true), false, managedTarget, clientA, clientB)
	logs()
}

func TestManagedRepeatReadsCurrentOwnerAndNeverReusesRecords(t *testing.T) {
	for _, b64 := range []bool{false, true} {
		m := newManagedJourney(t)
		h := m.handler(b64)
		x := m.x
		get := func() *httptest.ResponseRecorder { return m.do(h, http.MethodGet, managedTarget, true) }

		m.wantServed(t, get(), b64, managedTarget, clientA, clientB)
		m.wantServed(t, get(), b64, managedTarget, clientA, clientB)

		// Only the current owner authority changes: A is revoked. The identical
		// publication and fragments would still serve A if anything were cached.
		a := x.j.current("A")
		a.Access, a.Fence.RevocationRevision = "DENY", "12"
		x.j.setCurrent(a)
		m.wantServed(t, get(), b64, managedTarget, clientB)

		// Stored text changes without any new publication identity in Load's output.
		b := x.provisioned(x.pub, "B")
		x.fragments.records[b] = handoff.Fragment{Key: b, ClientEntry: managedClientB2}
		m.wantServed(t, get(), b64, managedTarget, managedClientB2)

		x.j.authority.Context.CurrentAuthorityWatermark = "42"
		rec := get()
		wantUnavailable(t, rec, "UNTRUSTED_SNAPSHOT")
		noProtectedIn(t, rec)
		if m.loads != 1 {
			t.Fatalf("want one load for the failed request, got %d", m.loads)
		}
	}
}

// ---- managed JSON representation (synthetic, already prepared objects) ----

const (
	managedJSONTarget = "/json/" + managedID

	jsonObjA = `{"remarks":"Default","port":443}`
	jsonObjB = `{"remarks":"Route \u00e9","id":9007199254740993,"rate":1.50}`

	// Independent literal expectations: two-space indent, no trailing newline.
	jsonWantA  = "{\n  \"remarks\": \"Default\",\n  \"port\": 443\n}"
	jsonWantB  = "{\n  \"remarks\": \"Route \\u00e9\",\n  \"id\": 9007199254740993,\n  \"rate\": 1.50\n}"
	jsonWantAB = "[\n  {\n    \"remarks\": \"Default\",\n    \"port\": 443\n  },\n" +
		"  {\n    \"remarks\": \"Route \\u00e9\",\n    \"id\": 9007199254740993,\n    \"rate\": 1.50\n  }\n]"
)

func jsonTexts(a, b string) map[string]string { return map[string]string{"A": a, "B": b} }

// listScopePub is the same publication identity under the legacy list scope.
func listScopePub(k handoff.PublicationKey) handoff.PublicationKey {
	k.Scope.Representation = representation
	return k
}

// newManagedJSONJourney moves the independent owner scope, the receipt
// representation and the publication key to the JSON representation, and then
// stores prepared JSON objects as fragments of that publication.
func newManagedJSONJourney(t *testing.T) *managedJourney {
	t.Helper()
	m := newManagedJourney(t)
	x := m.x
	old := x.pub
	scope := x.owner.scope
	scope.Representation = handoff.JSONRepresentation
	x.owner.scope = scope
	x.j.authority.Receipt.Representation = handoff.JSONRepresentation

	next := old
	next.Scope = scope
	pub := x.publications.records[old]
	pub.Key = next
	x.publications.records[next] = pub // the old snapshot is copied, the list record stays
	x.pub = next

	x.fragments.records = make(map[handoff.FragmentKey]handoff.Fragment)
	for label, text := range jsonTexts(jsonObjA, jsonObjB) {
		key := x.provisioned(next, label)
		x.fragments.records[key] = handoff.Fragment{Key: key, ClientEntry: text}
	}
	return m
}

func (m *managedJourney) jsonHandler() http.Handler {
	x := m.x
	return handoff.NewManagedJSON(handoff.ManagedConfig{
		Authenticator: managedAuth{m},
		Load:          m.load,
		Query:         feed.Query{Representation: handoff.JSONRepresentation, Protocols: []string{"VLESS"}},
		Now:           func() time.Time { return x.j.authority.Context.Now },
	})
}

func (m *managedJourney) wantJSON(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	wantVLESS(t, rec, want)
	if m.loads != 1 || !slices.Equal(m.authPaths, []string{managedJSONTarget, managedJSONTarget}) {
		t.Fatalf("want one load and two authentications of the original path, got %d loads, %d auth calls", m.loads, len(m.authPaths))
	}
}

func noJSONIn(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	noProtectedIn(t, rec)
	all := rec.Body.String()
	for _, s := range []string{"Default", "Route", "9007199254740993", "remarks", "port"} {
		if strings.Contains(all, s) {
			t.Fatal("prepared JSON content reached a failure response")
		}
	}
}

func TestManagedJSONServesAggregateThenSingle(t *testing.T) {
	logs := captureLogs(t)
	m := newManagedJSONJourney(t)
	h := m.jsonHandler()
	get := func() *httptest.ResponseRecorder { return m.do(h, http.MethodGet, managedJSONTarget, true) }

	m.wantJSON(t, get(), jsonWantAB)

	// Query and client headers never select another representation.
	m.loads, m.authPaths = 0, nil
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, managedJSONTarget+"?representation="+representation+"&format=sub&flag=clash", nil)
	req.Header.Set("Authorization", syntheticBearer)
	req.Header.Set("Accept", "application/yaml")
	req.Header.Set("User-Agent", "clash")
	req.Header.Set("X-Representation", representation)
	h.ServeHTTP(rec, req)
	wantVLESS(t, rec, jsonWantAB)
	if m.loads != 1 {
		t.Fatalf("want one load, got %d", m.loads)
	}

	// B is an unavailable candidate: one object, not an array.
	m.publish("9007199254740994", "fixture-confirmed-a-only", [2]string{"", "UNAVAILABLE"}, jsonTexts(jsonObjA, jsonObjB))
	m.wantJSON(t, get(), jsonWantA)

	// Explicit confirmed miss of A: only B.
	m.publish("9007199254740995", "fixture-confirmed-a-miss", [2]string{}, jsonTexts(jsonObjA, jsonObjB), "A")
	m.wantJSON(t, get(), jsonWantB)

	// Both back, same order.
	m.publish("9007199254740996", "fixture-confirmed-both", [2]string{}, jsonTexts(jsonObjA, jsonObjB))
	m.wantJSON(t, get(), jsonWantAB)

	// Every entry missing: existing 503, no aggregate.
	m.publish("9007199254740997", "fixture-confirmed-all-miss", [2]string{}, nil, "A", "B")
	rec = get()
	wantUnavailable(t, rec, "UNAVAILABLE")
	noJSONIn(t, rec)
	if m.loads != 1 {
		t.Fatalf("want one load for the all-missing request, got %d", m.loads)
	}
	logs()
}

func TestManagedJSONRejectsBadObjectsWithoutPartialSuccess(t *testing.T) {
	for name, bad := range map[string]string{
		"not_json":         `not json`,
		"empty_object":     `{}`,
		"array":            `[{"a":1}]`,
		"scalar":           `"x"`,
		"link":             clientB,
		"duplicate_key":    `{"a":1,"a":2}`,
		"escaped_dup":      `{"a":1,"\u0061":2}`,
		"nested_duplicate": `{"o":{"k":1,"k":2}}`,
		"trailing_data":    `{"a":1} {"b":2}`,
		"trailing_garbage": `{"a":1}x`,
		"deep":             strings.Repeat(`{"a":`, 70) + `1` + strings.Repeat(`}`, 70),
		"invalid_utf8":     "{\"a\":\"\xff\"}",
		"empty":            ``,
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			m := newManagedJSONJourney(t)
			m.publish("9007199254740994", "fixture-confirmed-bad", [2]string{}, jsonTexts(jsonObjA, bad))
			rec := m.do(m.jsonHandler(), http.MethodGet, managedJSONTarget, true)
			wantSafeFailure(t, rec, "UNAVAILABLE", "UNTRUSTED_SNAPSHOT")
			noJSONIn(t, rec)
			if m.loads != 1 {
				t.Fatalf("want exactly one load, got %d", m.loads)
			}
			logs()
		})
	}
}

func TestManagedJSONRefusesForeignReceiptAndObjectScope(t *testing.T) {
	list := func(k handoff.PublicationKey) handoff.PublicationKey { return listScopePub(k) }
	for _, tc := range []struct {
		name  string
		setup func(*managedJourney)
	}{
		{"receipt_for_list_representation", func(m *managedJourney) { m.x.j.authority.Receipt.Representation = representation }},
		{"receipt_without_representation", func(m *managedJourney) { m.x.j.authority.Receipt.Representation = "" }},
		{"list_scope_publication_same_revision", func(m *managedJourney) {
			m.mutate = func(r *handoff.Records) {
				// A list-scope publication with the same revision and object id.
				r.Publication = handoff.Publication{Key: list(m.x.pub), Snapshot: r.Publication.Snapshot}
			}
		}},
		{"publication_object_scope", func(m *managedJourney) {
			m.mutate = func(r *handoff.Records) { r.Publication.Key.Scope.Representation = representation }
		}},
		{"owner_object_scope", func(m *managedJourney) {
			m.mutate = func(r *handoff.Records) { r.Owner.ObjectID = "other-confirmed-object" }
		}},
		{"fragments_of_list_scope", func(m *managedJourney) {
			m.mutate = func(r *handoff.Records) {
				for i := range r.Fragments {
					r.Fragments[i].Key.Publication = list(r.Fragments[i].Key.Publication)
				}
			}
		}},
		{"record_scope_is_list", func(m *managedJourney) {
			m.mutate = func(r *handoff.Records) { r.Scope.Representation = representation }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			m := newManagedJSONJourney(t)
			tc.setup(m)
			rec := m.do(m.jsonHandler(), http.MethodGet, managedJSONTarget, true)
			wantSafeFailure(t, rec, "UNAVAILABLE", "UNTRUSTED_SNAPSHOT")
			noJSONIn(t, rec)
			if m.loads != 1 {
				t.Fatalf("want exactly one load, got %d", m.loads)
			}
			logs()
		})
	}
}

func TestManagedJSONRejectsUnsupportedRequestsBeforeLoad(t *testing.T) {
	logs := captureLogs(t)
	m := newManagedJSONJourney(t)
	h := m.jsonHandler()
	for _, target := range []string{"/", "/json", "/json/", managedJSONTarget + "/", managedJSONTarget + "/extra", "/json//" + managedID,
		"/json/.", "/json/..", "/json/../json/" + managedID, "/json/%2e%2e", "/json/a%2Fb", "/json/a%5Cb", "/JSON/" + managedID,
		"/other/" + managedID, "/sub/" + managedID, "/sub", "/sub/"} {
		rec := m.do(h, http.MethodGet, target, true)
		if rec.Code == http.StatusOK || m.loads != 0 || len(m.authPaths) > 0 && rec.Code != http.StatusUnauthorized && rec.Code != http.StatusNotFound {
			t.Fatalf("path %q must not reach protected reads (HTTP %d, %d loads)", target, rec.Code, m.loads)
		}
		noJSONIn(t, rec)
		if strings.Contains(rec.Body.String(), managedID) {
			t.Fatalf("path %q was echoed", target)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead, http.MethodOptions} {
		rec := m.do(h, method, managedJSONTarget, true)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet || m.loads != 0 {
			t.Fatalf("%s: want 405 with Allow: GET and no load, got %d (%d loads)", method, rec.Code, m.loads)
		}
	}
	rec := m.do(h, http.MethodGet, managedJSONTarget, false)
	if rec.Code != http.StatusUnauthorized || m.loads != 0 ||
		rec.Body.String() != `{"code":"UNAUTHENTICATED","message":"Access denied","retryable":false}` {
		t.Fatalf("unauthenticated request: want 401 and no load, got %d (%d loads)", rec.Code, m.loads)
	}
	if len(m.authPaths) == 0 || m.authPaths[0] != managedJSONTarget {
		t.Fatal("the authenticator did not see the original, unrewritten request path")
	}
	noJSONIn(t, rec)

	// The list handler never serves the JSON path, nor the JSON handler the list path.
	if rec := m.do(m.handler(false), http.MethodGet, managedJSONTarget, true); rec.Code == http.StatusOK || m.loads != 0 {
		t.Fatalf("list handler served /json (HTTP %d, %d loads)", rec.Code, m.loads)
	}

	// The same handler is still usable afterwards.
	m.wantJSON(t, m.do(h, http.MethodGet, managedJSONTarget, true), jsonWantAB)
	logs()
}

func TestManagedJSONRejectsWrongConfigBeforeLoad(t *testing.T) {
	m := newManagedJSONJourney(t)
	x := m.x
	now := func() time.Time { return x.j.authority.Context.Now }
	for name, h := range map[string]http.Handler{
		"list_representation": handoff.NewManagedJSON(handoff.ManagedConfig{Authenticator: managedAuth{m}, Load: m.load,
			Query: feed.Query{Representation: representation, Protocols: []string{"VLESS"}}, Now: now}),
		"empty_representation": handoff.NewManagedJSON(handoff.ManagedConfig{Authenticator: managedAuth{m}, Load: m.load,
			Query: feed.Query{Protocols: []string{"VLESS"}}, Now: now}),
		"no_protocols": handoff.NewManagedJSON(handoff.ManagedConfig{Authenticator: managedAuth{m}, Load: m.load,
			Query: feed.Query{Representation: handoff.JSONRepresentation}, Now: now}),
		"two_protocols": handoff.NewManagedJSON(handoff.ManagedConfig{Authenticator: managedAuth{m}, Load: m.load,
			Query: feed.Query{Representation: handoff.JSONRepresentation, Protocols: []string{"VLESS", "VMESS"}}, Now: now}),
		"other_protocol": handoff.NewManagedJSON(handoff.ManagedConfig{Authenticator: managedAuth{m}, Load: m.load,
			Query: feed.Query{Representation: handoff.JSONRepresentation, Protocols: []string{"TROJAN"}}, Now: now}),
		"base64": handoff.NewManagedJSON(handoff.ManagedConfig{Authenticator: managedAuth{m}, Load: m.load,
			Query: feed.Query{Representation: handoff.JSONRepresentation, Protocols: []string{"VLESS"}}, Now: now, EncodeBase64: true}),
		// The reserved representation is never accepted by the legacy list handler.
		"list_handler_reserved": handoff.NewManaged(handoff.ManagedConfig{Authenticator: managedAuth{m}, Load: m.load,
			Query: feed.Query{Representation: handoff.JSONRepresentation, Protocols: []string{"VLESS"}}, Now: now}),
	} {
		for _, target := range []string{managedJSONTarget, managedTarget} {
			rec := m.do(h, http.MethodGet, target, true)
			if rec.Code != http.StatusNotFound || m.loads != 0 || rec.Body.Len() != 0 ||
				!strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
				t.Fatalf("%s %q: want an empty no-store 404 and no load, got %d (%d loads)", name, target, rec.Code, m.loads)
			}
			if rec.Header().Get("Subscription-Userinfo") != "" {
				t.Fatalf("%s: unexpected quota header", name)
			}
		}
	}
}
