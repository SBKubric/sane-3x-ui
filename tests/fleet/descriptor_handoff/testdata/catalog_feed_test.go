//go:build fleet_descriptor_handoff && fleet_publication_pg

// Catalog-restricted stored feed: a real finite-20 subscription created by
// catalog.Create is served through pgread.CatalogOwner -> pgread.New ->
// handoff.NewManaged. Run alone by postgres.sh on its own fresh synthetic
// database (newCatalogFeedLab). Every value is synthetic; failures print fixed
// step names only, never identifiers, stored values or database error text.
// This is a fixture check, not a claim of production acceptance.
package descriptorhandoff_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/bearer"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

const (
	catFeedRevision = "9007199254741903"
	catFeedObject   = "fixture-pg-catalog-feed-object-1"
	catFeedManual   = "MANUAL"

	// The separate synthetic JSON publication of the same account, subscription
	// and revision. The expected aggregate is an independent literal: profile A
	// then profile B (projection order), two-space indent, no trailing newline.
	catFeedJSONObject = "fixture-json-object"
	catFeedJSONA      = `{"remarks":"Default","port":443}`
	catFeedJSONB      = `{"remarks":"Route B","port":8443}`
	catFeedJSONWant   = "[\n  {\n    \"remarks\": \"Default\",\n    \"port\": 443\n  },\n" +
		"  {\n    \"remarks\": \"Route B\",\n    \"port\": 8443\n  }\n]"
)

var errCatFeedAuth = errors.New("fixture authorization withdrawn")

// catFeedAuth is the trusted, server-side authorizer injected into the store
// that CatalogOwner reads through. It accepts only the read action for the one
// subscription the fixture resolved, and only in the scope currently set.
type catFeedAuth struct {
	mu    sync.Mutex
	scope catalog.Scope
	allow string
	err   error
	calls int
	bad   int
}

func (a *catFeedAuth) fn(_ context.Context, act catalog.Action, id string) (catalog.Scope, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if act != catalog.ReadSubscription || id != a.allow {
		a.bad++
		return catalog.Scope{}, errCatFeedAuth
	}
	if a.err != nil {
		return catalog.Scope{}, a.err
	}
	return a.scope, nil
}

func (a *catFeedAuth) set(s catalog.Scope, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.scope, a.err = s, err
}

func (a *catFeedAuth) n() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func (a *catFeedAuth) unexpected() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bad
}

// catFeedBearerLookup is the synthetic trusted current source behind
// bearer.New: strict digest match, one disposable path segment.
type catFeedBearerLookup struct {
	want    bearer.Digest
	rec     bearer.Record
	current bool
	err     error
	calls   int
	failOn  int  // fail this 1-based lookup of the current request
	flip    bool // revoke right after the next successful answer
}

func (s *catFeedBearerLookup) fn(_ context.Context, d bearer.Digest) (bearer.Record, bool, error) {
	s.calls++
	if s.err != nil || (s.failOn != 0 && s.calls == s.failOn) {
		return bearer.Record{}, false, errors.New("fixture lookup unavailable")
	}
	if !hmac.Equal(d[:], s.want[:]) {
		return bearer.Record{}, false, nil
	}
	r := s.rec
	r.Digest, r.Current = s.want, s.current
	if s.flip {
		s.flip, s.current = false, false
	}
	return r, true, nil
}

// catFeedBearerPass serves the same stored 17 feed through a real ServeMux and
// a real bearer.Authenticator, in both formats. Synthetic fixture check only.
func catFeedBearerPass(t *testing.T, ctx context.Context, l *pgLab, m *managedJourney, fa *catFeedAuth,
	mk func(delivery.Authenticator, bool) http.Handler, body func(bool) string, objects *int) {
	t.Helper()
	const seg, probe, other = "synthetic-bearer-disposable-0001", "synthetic-bearer-monitor-0001", "synthetic-bearer-absent-0001"
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(0x41 + i)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("fleet/feed/subid/v1\x00" + seg))
	var want bearer.Digest
	copy(want[:], mac.Sum(nil))
	c := *m.x.j.authority.Caller
	st := &catFeedBearerLookup{want: want, current: true,
		rec: bearer.Record{AccountID: c.AccountID, SubscriptionID: c.SubscriptionID, BearerRevision: c.BearerRevision}}
	auth, err := bearer.New(key, probe, st.fn)
	pgMust(t, err, "bearer new")
	leaks := []string{seg, probe, other, hex.EncodeToString(key), hex.EncodeToString(want[:]), string(want[:]), "synthetic-bearer"}

	for _, b64 := range []bool{false, true} {
		mux := http.NewServeMux()
		mux.Handle("GET /sub/{subid}", mk(auth, b64))
		get := func(id string) *httptest.ResponseRecorder {
			m.authPaths, l.loads, l.probes, *objects, st.calls = nil, 0, nil, 0, 0
			rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
			defer rcancel()
			req := httptest.NewRequestWithContext(rctx, http.MethodGet, "/sub/"+id, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			return rec
		}
		safe := func(rec *httptest.ResponseRecorder, step string) {
			t.Helper()
			all := rec.Body.String()
			for k, v := range rec.Header() {
				all += k + strings.Join(v, "")
			}
			for _, s := range leaks {
				if strings.Contains(all, s) {
					t.Fatal("a bearer value reached a response: " + step)
				}
			}
			noProtectedIn(t, rec)
			l.noStoredIn(t, rec)
		}
		denied := func(step, id string, calls int) {
			t.Helper()
			before := fa.n()
			rec := get(id)
			r := rec.Result()
			if r.StatusCode != http.StatusUnauthorized || rec.Body.String() != `{"code":"UNAUTHENTICATED","message":"Access denied","retryable":false}` ||
				len(r.Header.Values("Subscription-Userinfo")) != 0 || r.Header.Get("Content-Type") != "application/json" ||
				r.Header.Get("Cache-Control") != "no-store, private" || len(r.Header) != 2 || strings.Contains(rec.Body.String(), "vless://") {
				t.Fatalf("expected the fixed 401: %s (status %d)", step, r.StatusCode)
			}
			safe(rec, step)
			revoked := step == "revoked between authentications"
			if st.calls != calls || (!revoked && *objects != 0) || (revoked && *objects != 1) {
				t.Fatal("unexpected lookup or object count: " + step)
			}
			if revoked {
				if l.loads != 1 || fa.n()-before != 1 {
					t.Fatal("expected exactly one load before the second authentication: " + step)
				}
			} else if l.loads != 0 || fa.n() != before {
				t.Fatal("a load ran before refusal: " + step)
			}
		}
		ok := func(step string) {
			t.Helper()
			before := fa.n()
			rec := get(seg)
			wantFinite(t, rec, body(b64))
			if l.loads != 1 || st.calls != 2 || *objects != 1 || fa.n()-before != 1 {
				t.Fatal("expected one load, two lookups and one object read: " + step)
			}
			l.wantProbes(t, true)
		}

		ok("success")
		denied("clean miss", other, 1)
		denied("technical probe", probe, 0)

		st.err = errors.New("fixture lookup unavailable")
		before := fa.n()
		rec := get(seg)
		wantUnavailable(t, rec, "UNTRUSTED_SNAPSHOT")
		safe(rec, "unavailable lookup")
		if st.calls != 1 || l.loads != 0 || *objects != 0 || fa.n() != before {
			t.Fatal("unexpected work on an unavailable lookup")
		}
		st.err = nil

		st.flip = true
		denied("revoked between authentications", seg, 2)
		if st.flip {
			t.Fatal("the mid-read revocation did not run")
		}
		st.current = true
		ok("restored")

		// Second authentication backend unavailable: the first lookup succeeds,
		// the second fails. Nothing from the stored feed may be disclosed.
		st.failOn = 2
		before = fa.n()
		rec = get(seg)
		wantUnavailable(t, rec, "UNTRUSTED_SNAPSHOT")
		safe(rec, "second lookup unavailable")
		if len(rec.Result().Header.Values("Subscription-Userinfo")) != 0 || strings.Contains(rec.Body.String(), "vless://") {
			t.Fatal("client metadata or feed body reached an unavailable response")
		}
		if st.calls != 2 || l.loads != 1 || fa.n()-before != 1 || *objects != 1 {
			t.Fatal("unexpected work on a second-lookup outage")
		}
		st.failOn = 0
		ok("recovered after second-lookup outage")
	}
}

// The synthetic directory inputs shared by the bound create and the directory
// pass. Only digests are ever stored; the key and segments are not.
const (
	catDirSeg   = "synthetic-directory-disposable-0001"
	catDirProbe = "synthetic-directory-monitor-0001"
	catDirOther = "synthetic-directory-absent-0001"
	catDirNext  = "synthetic-directory-next-0002"
)

func catDirKey() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(0x61 + i)
	}
	return key
}

// catFeedBearerDirectoryPass serves the same stored 17 feed through the real
// bearer.Postgres directory, a real ServeMux and the real CatalogOwner load, in
// both formats. The initial credential was registered by CreateWithBearer; this
// pass only writes later generations. The synthetic key is never stored.
// Failures print fixed step names only. Synthetic fixture check only.
func catFeedBearerDirectoryPass(t *testing.T, ctx context.Context, l *pgLab, m *managedJourney, fa *catFeedAuth,
	mk func(delivery.Authenticator, bool) http.Handler, body func(bool) string, objects *int, post *func(context.Context),
	replay func()) {
	t.Helper()
	const seg, probe, other, next = catDirSeg, catDirProbe, catDirOther, catDirNext
	key := catDirKey()
	derive := func(s string) bearer.Digest {
		t.Helper()
		d, err := bearer.Derive(key, s)
		pgMust(t, err, "derive digest")
		return d
	}
	want, wantNext := derive(seg), derive(next)
	c := *m.x.j.authority.Caller
	exec := func(step, q string, args ...any) {
		t.Helper()
		res, err := l.db.ExecContext(ctx, q, args...)
		pgMust(t, err, step)
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected exactly one affected row: " + step)
		}
	}
	ins := func(step string, d bearer.Digest, acct, sub, rev string, revoked bool) {
		t.Helper()
		exec(step, `INSERT INTO fleet_feed.bearer_credential (digest, account_id, subscription_id, bearer_revision, revoked)
VALUES ($1, $2, $3, $4, $5)`, d[:], acct, sub, rev, revoked)
	}
	revoke := func(step string, d bearer.Digest) {
		t.Helper()
		exec(step, `UPDATE fleet_feed.bearer_credential SET revoked = true WHERE digest = $1 AND NOT revoked`, d[:])
	}

	lk := bearer.Postgres(l.db)
	calls := 0
	counted := func(c context.Context, d bearer.Digest) (bearer.Record, bool, error) {
		calls++
		return lk(c, d)
	}
	auth, err := bearer.New(key, probe, counted)
	pgMust(t, err, "bearer new")
	leaks := []string{seg, probe, other, next, hex.EncodeToString(key), hex.EncodeToString(want[:]), string(want[:]), "synthetic-directory"}

	var muxes [2]*http.ServeMux
	for i, b64 := range []bool{false, true} {
		muxes[i] = http.NewServeMux()
		muxes[i].Handle("GET /sub/{subid}", mk(auth, b64))
	}
	get := func(i int, id string) *httptest.ResponseRecorder {
		m.authPaths, l.loads, l.probes, *objects, calls = nil, 0, nil, 0, 0
		rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
		defer rcancel()
		req := httptest.NewRequestWithContext(rctx, http.MethodGet, "/sub/"+id, nil)
		rec := httptest.NewRecorder()
		muxes[i].ServeHTTP(rec, req)
		return rec
	}
	safe := func(rec *httptest.ResponseRecorder, step string) {
		t.Helper()
		all := rec.Body.String()
		for k, v := range rec.Header() {
			all += k + strings.Join(v, "")
		}
		for _, s := range leaks {
			if strings.Contains(all, s) {
				t.Fatal("a directory value reached a response: " + step)
			}
		}
		// Protected synthetic values (the client links) are legitimate in a plain
		// success body; they must never appear in any denial.
		if rec.Result().StatusCode != http.StatusOK {
			noProtectedIn(t, rec)
		}
		l.noStoredIn(t, rec)
	}
	// refuse: the fixed 401; lookups and loads are exact, an object is read only
	// when a load ran.
	refuse := func(step string, i int, id string, lookups, loads int) {
		t.Helper()
		before := fa.n()
		rec := get(i, id)
		r := rec.Result()
		if r.StatusCode != http.StatusUnauthorized || rec.Body.String() != `{"code":"UNAUTHENTICATED","message":"Access denied","retryable":false}` ||
			len(r.Header.Values("Subscription-Userinfo")) != 0 || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Cache-Control") != "no-store, private" || len(r.Header) != 2 || strings.Contains(rec.Body.String(), "vless://") {
			t.Fatalf("expected the fixed 401: %s (status %d)", step, r.StatusCode)
		}
		safe(rec, step)
		if calls != lookups || l.loads != loads || *objects != loads || fa.n()-before != loads {
			t.Fatal("unexpected lookup, load or object count: " + step)
		}
	}
	ok := func(step string, i int) {
		t.Helper()
		before := fa.n()
		rec := get(i, seg)
		wantFinite(t, rec, body(i == 1))
		safe(rec, step)
		if l.loads != 1 || calls != 2 || *objects != 1 || fa.n()-before != 1 {
			t.Fatal("expected one load, two lookups and one object read: " + step)
		}
		l.wantProbes(t, true)
	}
	look := func(step string, d bearer.Digest, acct, sub, rev string, cur bool) {
		t.Helper()
		rec, found, err := lk(ctx, d)
		if err != nil || !found || rec.Digest != d || rec.AccountID != acct || rec.SubscriptionID != sub ||
			rec.BearerRevision != rev || rec.Current != cur {
			t.Fatal("unexpected directory record: " + step)
		}
	}
	untrusted := func(step string, d bearer.Digest) {
		t.Helper()
		rec, found, err := lk(ctx, d)
		if !errors.Is(err, feed.ErrUntrustedSnapshot) || found || rec != (bearer.Record{}) {
			t.Fatal("expected an untrusted directory refusal: " + step)
		}
	}

	// 1. Unknown: another absent segment gets the fixed 401 in both formats,
	// before any load. (The clean miss for the real digest ran before create.)
	for i := range muxes {
		refuse("unknown before load", i, other, 1, 0)
	}

	// 2. The bound create already committed the real identity; one pool
	// connection is held while a read goes through the pool, so it must use a
	// different connection (pool max 2). A clean miss still holds for another digest.
	conn, err := l.db.Conn(ctx)
	pgMust(t, err, "hold pool connection")
	var seen int
	err = l.db.QueryRowContext(ctx, `SELECT count(*) FROM fleet_feed.bearer_credential WHERE digest = $1`, want[:]).Scan(&seen)
	_ = conn.Close()
	pgMust(t, err, "read through another pool connection")
	if seen != 1 {
		t.Fatal("the inserted credential is not visible through another pool connection")
	}
	if rec, found, err := lk(ctx, derive(other)); err != nil || found || rec != (bearer.Record{}) {
		t.Fatal("expected a clean directory miss after insert")
	}
	look("real credential", want, c.AccountID, c.SubscriptionID, c.BearerRevision, true)

	// 3. Both formats succeed; changed input is refused before any load.
	for i := range muxes {
		ok("success", i)
		refuse("absent digest", i, other, 1, 0)
		refuse("changed input", i, seg+"x", 1, 0)
		refuse("technical probe", i, probe, 0, 0)
	}

	// 4. A separate writer revokes after the load and before the second
	// authentication in one format; then both formats refuse before any load.
	fired := false
	*post = func(context.Context) {
		fired = true
		revoke("revoke between authentications", want)
	}
	refuse("revoked between authentications", 0, seg, 2, 1)
	if !fired {
		t.Fatal("the mid-read revocation did not run")
	}
	for i := range muxes {
		refuse("revoked before load", i, seg, 1, 0)
	}
	look("revoked credential", want, c.AccountID, c.SubscriptionID, c.BearerRevision, false)

	// 5. A higher generation after the revoke is current; the retired one cannot
	// be revived or reappear.
	hi := "1" + strings.Repeat("0", len(c.BearerRevision))
	ins("insert next generation", wantNext, c.AccountID, c.SubscriptionID, hi, false)
	look("next generation", wantNext, c.AccountID, c.SubscriptionID, hi, true)
	look("retired generation", want, c.AccountID, c.SubscriptionID, c.BearerRevision, false)
	if _, err := l.db.ExecContext(ctx, `UPDATE fleet_feed.bearer_credential SET revoked = false WHERE digest = $1`, want[:]); err == nil {
		t.Fatal("a retired generation was revived")
	}
	look("retired generation after revive attempt", want, c.AccountID, c.SubscriptionID, c.BearerRevision, false)
	look("next generation after revive attempt", wantNext, c.AccountID, c.SubscriptionID, hi, true)
	for i := range muxes {
		refuse("retired generation request", i, seg, 1, 0)
	}

	// 5b. Replay of the original bound create after 17 spent, a mid-read
	// revocation and a newer generation: the original receipt, no revival, no reset.
	replay()
	look("retired generation after replay", want, c.AccountID, c.SubscriptionID, c.BearerRevision, false)
	look("next generation after replay", wantNext, c.AccountID, c.SubscriptionID, hi, true)
	for i := range muxes {
		refuse("retired generation request after replay", i, seg, 1, 0)
	}

	// 6. Generation order on separate disposable identities: an unrevoked lower
	// generation is inactive once any higher one is stored, even a revoked one.
	k := 0
	ident := func() (string, string) {
		k += 2
		return fmt.Sprintf("00000000-0000-4000-8000-%012x", 0xb0000+k), fmt.Sprintf("00000000-0000-4000-8000-%012x", 0xb0000+k+1)
	}
	tag := 0
	dig := func() bearer.Digest {
		tag++
		return derive(fmt.Sprintf("synthetic-directory-row-%04d", tag))
	}
	for i, p := range [][2]string{
		{"5", "6"},
		{"9", "10"},
		{"9223372036854775808", "9223372036854775809"},
		{"99999999999999999999999999", "100000000000000000000000000"},
		{"18446744073709551615", "18446744073709551616"},
	} {
		a, s := ident()
		lo, up := dig(), dig()
		if i%2 == 0 {
			ins("lower generation", lo, a, s, p[0], false)
			ins("higher revoked generation", up, a, s, p[1], true)
		} else {
			ins("higher revoked generation", up, a, s, p[1], true)
			ins("lower generation", lo, a, s, p[0], false)
		}
		look("lower inactive", lo, a, s, p[0], false)
		look("higher revoked", up, a, s, p[1], false)

		a, s = ident()
		lo, up = dig(), dig()
		ins("lower generation", lo, a, s, p[0], false)
		revoke("revoke lower generation", lo)
		ins("higher live generation", up, a, s, p[1], false)
		look("higher current", up, a, s, p[1], true)
		look("lower retired", lo, a, s, p[0], false)
	}

	// 7. Conflicting history fails closed for every row, revoked or not.
	a1, s1 := ident()
	a2, _ := ident()
	d1, d2 := dig(), dig()
	ins("same subscription first account", d1, a1, s1, "1", true)
	ins("same subscription other account", d2, a2, s1, "2", false)
	untrusted("same subscription on another account", d2)
	untrusted("same subscription on another account, revoked row", d1)
	a3, s3 := ident()
	_, s4 := ident()
	d3, d4 := dig(), dig()
	ins("same account first subscription", d3, a3, s3, "1", true)
	ins("same account other subscription", d4, a3, s4, "1", false)
	untrusted("same account on another subscription", d4)
	untrusted("same account on another subscription, revoked row", d3)
}

// catSealedStore lets the TLS helper simulate and undo a storage miss on the
// real published_sealed table (committed rename to a parked name plus an empty
// stand-in, disposable test database only; never trigger changes or history
// edits), and lists values that must never reach a failure.
type catSealedStore struct {
	leaks         []string
	drop, restore func()
}

// catFeedEndpointTLS serves the stored 17 feed through the real
// pgread.NewEndpoint over a real TLS handshake, in both formats. Boundary: this
// named fixture check proves the endpoint composition with synthetic authorities
// (source, object reader, authorizer, clock) against this disposable database,
// over httptest's loopback-only TLS listener inside the already network-less
// container. It does not activate anything in production: no production
// listener, route, origin validation, rate limit, log suppression or real
// authority exists here. Those stay integration obligations.
//
// With revoked=false it checks the served feed and every refusal, then restarts
// the TLS server with a fresh endpoint on the same database. With revoked=true
// (after the directory pass revoked the original credential) the original raw
// path must get the fixed 401 before any load or object read.
// Every server is closed before returning. Failures print fixed step names only.
func catFeedEndpointTLS(t *testing.T, ctx context.Context, l *pgLab, fa *catFeedAuth, source pgread.CurrentOwner,
	object pgread.ObjectReader, now func() time.Time, body func(bool) string, objects *int, revoked bool, st *catSealedStore) {
	t.Helper()
	const denied401 = `{"code":"UNAUTHENTICATED","message":"Access denied","retryable":false}`
	const unavailable503 = `{"code":"UNTRUSTED_SNAPSHOT","message":"Subscription unavailable","retryable":true}`
	key := catDirKey()
	leaks := append([]string{catDirSeg, catDirProbe, catDirOther, hex.EncodeToString(key), "synthetic-directory"}, st.leaks...)

	// mu is held across every ServeHTTP and whenever the client samples or
	// resets the shared counters, so handlers never race the test.
	var mu sync.Mutex
	locked := func(f func()) {
		mu.Lock()
		defer mu.Unlock()
		f()
	}
	countedSource := func(c context.Context, tx *sql.Tx, k delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
		l.loads++
		return source(c, tx, k)
	}

	run := func(b64, full bool) {
		t.Helper()
		ep, err := pgread.NewEndpoint(pgread.EndpointConfig{DB: l.db, Key: key, Probe: catDirProbe, Authorize: fa.fn,
			Source: countedSource, Object: object, Now: now, Representation: representation, EncodeBase64: b64})
		pgMust(t, err, "new endpoint")
		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			ep.ServeHTTP(w, r)
		}))
		ts.Config.ErrorLog = log.New(io.Discard, "", 0)
		ts.StartTLS()
		defer ts.Close()
		if a, ok := ts.Listener.Addr().(*net.TCPAddr); !ok || !a.IP.IsLoopback() {
			t.Fatal("the TLS fixture server is not on loopback")
		}
		cl := ts.Client()
		cl.Timeout = 4 * time.Second
		cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		tr, ok := cl.Transport.(*http.Transport)
		if !ok {
			t.Fatal("unexpected fixture transport")
		}
		tr.Proxy = nil
		defer cl.CloseIdleConnections()

		// fetch returns the status, body and headers; the URL is never printed.
		fetch := func(step, path string, hdr map[string]string) (int, string, http.Header) {
			t.Helper()
			locked(func() { l.loads, l.probes, *objects = 0, nil, 0 })
			rctx, rcancel := context.WithTimeout(ctx, 4*time.Second)
			defer rcancel()
			req, err := http.NewRequestWithContext(rctx, http.MethodGet, ts.URL+path, nil)
			if err != nil {
				t.Fatal("request build failed: " + step)
			}
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			resp, err := cl.Do(req)
			if err != nil {
				t.Fatal("TLS request failed: " + step)
			}
			defer func() { _ = resp.Body.Close() }()
			b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			if err != nil {
				t.Fatal("response read failed: " + step)
			}
			if resp.TLS == nil || len(resp.TLS.VerifiedChains) == 0 {
				t.Fatal("the response was not over verified TLS: " + step)
			}
			return resp.StatusCode, string(b), resp.Header
		}
		// sample checks the exact source, object and authorization counts of the
		// last request, under the handler lock.
		sample := func(step string, before, loads, objs, auths int) {
			t.Helper()
			locked(func() {
				if l.loads != loads || *objects != objs || fa.n()-before != auths {
					t.Fatal("unexpected source, object or authorization count: " + step)
				}
			})
		}
		refuse := func(step, path string, hdr map[string]string) {
			t.Helper()
			before := fa.n()
			code, b, h := fetch(step, path, hdr)
			if code != http.StatusUnauthorized || b != denied401 || h.Get("Content-Type") != "application/json" ||
				h.Get("Cache-Control") != "no-store, private" || len(h.Values("Subscription-Userinfo")) != 0 ||
				len(h.Values("Location")) != 0 || strings.Contains(b, "vless://") {
				t.Fatalf("expected the fixed 401: %s (status %d)", step, code)
			}
			all := b
			for k, v := range h {
				all += k + strings.Join(v, "")
			}
			for _, s := range leaks {
				if strings.Contains(all, s) {
					t.Fatal("a bearer value reached a response: " + step)
				}
			}
			sample(step, before, 0, 0, 0)
		}

		if revoked {
			refuse("revoked original path", "/sub/"+catDirSeg, nil)
			return
		}
		before := fa.n()
		code, b, h := fetch("success", "/sub/"+catDirSeg, nil)
		if code != http.StatusOK || b != body(b64) || !slices.Equal(h.Values("Subscription-Userinfo"), []string{finiteHeader}) ||
			h.Get("Content-Type") != "text/plain; charset=utf-8" || h.Get("Cache-Control") != "no-store, private" ||
			h.Get("Vary") != "User-Agent" {
			t.Fatalf("expected the exact VLESS list and the finite logical header, got status %d", code)
		}
		sample("success", before, 1, 1, 1)
		locked(func() { l.wantProbes(t, true) })
		if !full {
			return
		}
		refuse("clean miss", "/sub/"+catDirOther, nil)
		refuse("technical probe", "/sub/"+catDirProbe, nil)
		// No header, query or cookie fallback, even with valid-looking values.
		refuse("no fallback", "/sub/"+catDirOther+"?subid="+catDirSeg, map[string]string{
			"Authorization": syntheticBearer, "Cookie": "subid=" + catDirSeg, "X-Subid": catDirSeg})
		// A trailing slash is not the managed path: 404, never a redirect.
		before = fa.n()
		code, _, h = fetch("path misuse", "/sub/"+catDirSeg+"/", nil)
		if code != http.StatusNotFound || len(h.Values("Location")) != 0 {
			t.Fatalf("expected a plain 404 without a redirect (status %d)", code)
		}
		sample("path misuse", before, 0, 0, 0)

		// Storage miss: the sealed row is absent, so the reader fails closed with
		// the fixed 503 and nothing from storage or the directory is disclosed.
		st.drop()
		before = fa.n()
		code, b, h = fetch("storage miss", "/sub/"+catDirSeg, nil)
		if code != http.StatusServiceUnavailable || b != unavailable503 || h.Get("Content-Type") != "application/json" ||
			h.Get("Cache-Control") != "no-store, private" || len(h.Values("Subscription-Userinfo")) != 0 ||
			len(h.Values("Location")) != 0 || strings.Contains(b, "vless://") {
			t.Fatalf("expected the fixed 503 on a storage miss (status %d)", code)
		}
		all := b
		for k, v := range h {
			all += k + strings.Join(v, "")
		}
		for _, s := range append([]string{clientA, clientB}, leaks...) {
			if strings.Contains(all, s) {
				t.Fatal("a stored, protected or bearer value reached a storage-miss response")
			}
		}
		sample("storage miss", before, 1, 1, 1)
		locked(func() { l.wantProbes(t, true) })
		st.restore()
		before = fa.n()
		code, b, h = fetch("storage restored", "/sub/"+catDirSeg, nil)
		if code != http.StatusOK || b != body(b64) || !slices.Equal(h.Values("Subscription-Userinfo"), []string{finiteHeader}) ||
			h.Get("Content-Type") != "text/plain; charset=utf-8" || h.Get("Cache-Control") != "no-store, private" ||
			h.Get("Vary") != "User-Agent" {
			t.Fatalf("expected the exact list and header after the sealed storage was restored (status %d)", code)
		}
		sample("storage restored", before, 1, 1, 1)
		locked(func() { l.wantProbes(t, true) })
	}

	for _, b64 := range []bool{false, true} {
		run(b64, true)
		if !revoked {
			run(b64, false) // restarted handler and server, same database
		}
	}
}

func TestCatalogFeed(t *testing.T) { runCatalogFeed(t, false) }

// TestCatalogUsageRefresh runs the same journey in a separate fresh container,
// then performs the paired 17 -> 19 usage refresh instead of the later controls.
func TestCatalogUsageRefresh(t *testing.T) { runCatalogFeed(t, true) }

func runCatalogFeed(t *testing.T, refresh bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 170*time.Second)
	defer cancel()
	l := newCatalogFeedLab(t, ctx)

	// 1. The finite-20 subscription is created by the catalog itself: the catalog
	// opens the one epoch-1 ledger, so no ledger is ever opened here.
	scope := catalog.Scope{OwnerID: catOwnerA, TargetID: catTargetA}
	creator := &catAuth{scope: scope}
	// The initial bearer is registered in the same catalog transaction through the
	// real bound API; no binding is injected by SQL. The clean miss for its digest
	// is checked before the create.
	dirKey := catDirKey()
	dirAuth, err := bearer.New(dirKey, catDirProbe, bearer.Postgres(l.db))
	pgMust(t, err, "bearer new for create")
	initial, err := dirAuth.PrepareInitial(catDirSeg)
	pgMust(t, err, "prepare initial")
	dirDigest, err := bearer.Derive(dirKey, catDirSeg)
	pgMust(t, err, "derive digest")
	if got, ok := initial.Digest(); !ok || got != dirDigest {
		t.Fatal("fixture step failed: prepared initial")
	}
	if rec, found, err := bearer.Postgres(l.db)(ctx, dirDigest); err != nil || found || rec != (bearer.Record{}) {
		t.Fatal("expected a clean directory miss before create")
	}
	req := catalog.Request{DisplayName: "fixture", QuotaBytes: "20"}
	crc, replayed, err := catalog.New(l.db, creator.fn).CreateWithBearer(ctx, catKey(101), req, initial)
	if err != nil || replayed || !catUUID.MatchString(crc.AccountID) || !catUUID.MatchString(crc.SubscriptionID) ||
		!catUUID.MatchString(crc.OperationID) || crc.AccountID == crc.SubscriptionID {
		t.Fatal("fixture step failed: catalog create")
	}
	if act, id := creator.last(); act != catalog.CreateBoundSubscription || id != "" {
		t.Fatal("fixture step failed: bound create authorization")
	}
	l.secrets = append(l.secrets, crc.OperationID, crc.AccountID, crc.SubscriptionID, catOwnerA, catTargetA, catTargetB, catKey(101), catFeedObject)
	sub := crc.SubscriptionID
	snap, err := catalog.New(l.db, creator.fn).Get(ctx, sub)
	if err != nil || snap.Receipt != crc || snap.QuotaBytes != "20" || snap.ExpiresAt != nil || snap.Revision != 1 ||
		snap.Epoch != 1 || !snap.Active || !snap.Enabled || snap.Revoked {
		t.Fatal("unexpected created catalog snapshot")
	}
	const epoch = 1

	// 2. The journey carries the created IDs, revision 1, an unlimited feed
	// template, epoch 1 and the same 0/17 A+B owner. Only the feed quota moves to 20.
	m := newCatalogJourney(t, crc)
	x := m.x
	if x.owner.scope.AccountID != crc.AccountID || x.owner.scope.SubscriptionID != sub ||
		x.j.authority.Entitlement.SubscriptionID != sub || x.j.authority.Entitlement.EntitlementRevision != "1" ||
		x.j.authority.Entitlement.QuotaBytes != "" || x.j.authority.Receipt.Header.QuotaBytes != "" {
		t.Fatal("unexpected catalog journey")
	}
	x.j.authority.Entitlement.QuotaBytes = "20"
	x.j.authority.Receipt.Header.QuotaBytes = "20"
	base := x.publications.records[x.pub]
	base.Snapshot.Header.QuotaBytes = "20"
	x.publications.records[x.pub] = base
	m.publish(catFeedRevision, catFeedObject, [2]string{}, nil)
	pk := handoff.PublicationKey{Scope: x.owner.scope, Revision: catFeedRevision, ObjectID: catFeedObject}
	ref := pinnedRef(1903)
	l.pins[pk] = ref
	l.secrets = append(l.secrets, ref)

	at := time.Date(2026, time.December, 24, 11, 0, 0, 0, time.UTC)
	rc := *x.j.authority.Receipt
	ent := x.j.authority.Entitlement
	if rc.Revision != catFeedRevision || rc.AccountID != crc.AccountID || rc.SubscriptionID != sub ||
		rc.Header.QuotaBytes != "20" || rc.Header.ExpiresAt != nil || rc.Header.PendingDurationMs != "" ||
		rc.Header.Usage.UpBytes != "0" || rc.Header.Usage.DownBytes != "17" || rc.Header.Usage.Reason != "" ||
		!rc.Header.Usage.ObservedAt.Equal(at) || ent.QuotaBytes != "20" || ent.ExpiresAt != nil || !ent.Enabled ||
		len(ent.DisableReasons) != 0 || ent.PendingDurationMs != "" {
		t.Fatal("unexpected finite catalog owner fixture")
	}

	// 3. Two real grants of 10 under distinct issuers, 17 spent.
	store := pgstore.New(l.db)
	type real struct {
		is    accounting.Issuer
		local string
		grant accounting.Receipt
	}
	reals := map[int]*real{}
	for _, n := range []int{901, 902} {
		is := accounting.Issuer{Chain: usageID(1, n), Node: usageID(2, n), Assignment: usageID(3, n), Generation: 1, Incarnation: usageID(4, n)}
		c, err := store.Claim(ctx, pgstore.ClaimScope{Issuer: is, Policy: accounting.Policy{Subscription: sub, Epoch: epoch,
			Quota: accounting.Quota{Bytes: 20}, AllowClaims: true}},
			accounting.ClaimRequest{Subscription: sub, Epoch: epoch, Key: usageID(5, n), Desired: 10}, at)
		if err != nil || c.Pending || c.Grant.ID == "" || c.Grant.Amount != 10 {
			t.Fatal("expected a real granted claim")
		}
		reals[n] = &real{is: is, local: "fixture-catalog-feed-local", grant: c.Grant}
	}
	balance := func(step string, spent, reserved int64) {
		t.Helper()
		var q, s, r, qu int64
		pgMust(t, l.db.QueryRowContext(ctx, `SELECT quota, spent, reserved, quarantined FROM fleet_accounting.ledger
WHERE subscription_id = $1 AND epoch = $2`, sub, epoch).Scan(&q, &s, &r, &qu), "ledger "+step)
		if q != 20 || s != spent || r != reserved || qu != 0 {
			t.Fatal("unexpected ledger balance: " + step)
		}
	}
	var ledgers int
	pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM fleet_accounting.ledger WHERE subscription_id = $1`, sub).Scan(&ledgers), "ledger count")
	if ledgers != 1 {
		t.Fatal("expected exactly the catalog's one ledger")
	}
	balance("two grants", 0, 20)
	apply := func(n int, seq, down uint64) {
		t.Helper()
		r := reals[n]
		b := pgstore.UsageBinding{Subscription: sub, Epochs: []uint64{epoch}}
		e := accounting.Event{Subscription: sub, Epoch: epoch, Down: down, ObservedAt: at, GrantID: r.grant.ID,
			LocalCredential: r.local, Seq: seq}
		ack, err := store.ApplyUsage(ctx, pgstore.UsageScope{Issuer: r.is, Bindings: map[string]pgstore.UsageBinding{r.local: b}},
			accounting.Batch{Incarnation: r.is.Incarnation, FirstSeq: seq, Events: []accounting.Event{e}})
		if err != nil || ack != seq {
			t.Fatal("unexpected usage acknowledgement")
		}
	}
	apply(901, 1, 7)
	apply(902, 1, 10)
	balance("at 17", 17, 3)

	rep := func(n int, minAck uint64) pgusage.Reporter {
		is := reals[n].is
		return pgusage.Reporter{Chain: is.Chain, Incarnation: is.Incarnation, Node: is.Node, Assignment: is.Assignment,
			Generation: is.Generation, MinAck: minAck}
	}
	floor := uint64(1)
	covEpoch := uint64(epoch)
	cover := func() pgusage.Coverage {
		return pgusage.Coverage{Subscription: sub, Epoch: covEpoch, VerifiedAt: rc.AsOf, ValidUntil: rc.ValidUntil.Add(time.Hour),
			Reporters: []pgusage.Reporter{rep(901, floor), rep(902, 1)}}
	}

	// Confirmed and recorded only at 17.
	tx, err := l.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	pgMust(t, err, "begin read transaction")
	proof, err := pgread.ConfirmUsage(ctx, tx, pk, &rc, cover())
	_ = tx.Rollback()
	pgMust(t, err, "confirm usage")

	// Sealed preparation, before anything is recorded: the current owner and the
	// earlier object provider run in one disposable read transaction, and the
	// dedicated synthetic sealing keys are distinct from every bearer key. The
	// proof and the independent owner carry the same receipt.
	sealKey := make([]byte, 32)
	wrongKey := make([]byte, 32)
	for i := range sealKey {
		sealKey[i], wrongKey[i] = byte(0xc0+i), byte(0xe0+i)
	}
	sealer, err := pgread.NewObjectCodec(sealKey)
	pgMust(t, err, "new sealing codec")
	wrongSealer, err := pgread.NewObjectCodec(wrongKey)
	pgMust(t, err, "new wrong codec")
	ptx, err := l.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	pgMust(t, err, "begin preparation transaction")
	prepView, prepErr := l.owner(m)(ctx, ptx, pk.Scope)
	var prepObj pgread.Protected
	if prepErr == nil {
		prepObj, prepErr = l.object(m)(ctx, ptx, pk, ref)
	}
	_ = ptx.Rollback()
	pgMust(t, prepErr, "prepare sealed inputs")
	l.probes = nil
	if prepObj.Ref != ref {
		t.Fatal("fixture step failed: prepared reference")
	}

	// poolCounts reads the three stored counts through the pool; it is only a
	// pool check, not proof of a separate session.
	poolCounts := func() (n [3]int) {
		t.Helper()
		conn, err := l.db.Conn(ctx)
		pgMust(t, err, "fresh session")
		defer func() { _ = conn.Close() }()
		pgMust(t, conn.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM fleet_feed.published_projection),
(SELECT count(*) FROM fleet_feed.published_usage), (SELECT count(*) FROM fleet_feed.published_sealed)`).
			Scan(&n[0], &n[1], &n[2]), "stored counts")
		return n
	}
	poolReadSealed := func() []byte {
		t.Helper()
		var b []byte
		err := l.db.QueryRowContext(ctx, `SELECT sealed FROM fleet_feed.published_sealed WHERE protected_ref = $1`, ref).Scan(&b)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		pgMust(t, err, "read stored ciphertext")
		return slices.Clone(b)
	}
	setup := func(step, q string) {
		t.Helper()
		_, err := l.db.ExecContext(ctx, q)
		pgMust(t, err, step)
	}
	hits := func() int64 {
		t.Helper()
		var last int64
		var called bool
		pgMust(t, l.db.QueryRowContext(ctx, `SELECT last_value, is_called FROM public.fleet_sealed_probe_hits`).Scan(&last, &called), "trigger hits")
		if !called {
			return 0
		}
		return last
	}
	refused := func(step string, c *pgread.ObjectCodec, wantHits int64) {
		t.Helper()
		if err := c.RecordSealed(ctx, l.db, proof, prepView, prepObj); err != feed.ErrUntrustedSnapshot {
			t.Fatal("expected the fixed refusal: " + step)
		}
		if hits() != wantHits {
			t.Fatal("the insert was not reached exactly once: " + step)
		}
		if poolCounts() != [3]int{0, 0, 0} {
			t.Fatal("a failed record left a row: " + step)
		}
		balance("after "+step, 17, 3)
	}

	// Disposable BEFORE INSERT triggers on the real table (dropped, never
	// disabled): one suppresses the sealed row, one substitutes invalid bytes.
	// Each must roll back the projection and usage as well.
	setup("probe sequence", `CREATE SEQUENCE public.fleet_sealed_probe_hits`)
	setup("probe suppress", `CREATE FUNCTION public.fleet_sealed_probe_suppress() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN PERFORM nextval('public.fleet_sealed_probe_hits'); RETURN NULL; END $$`)
	setup("probe swap", `CREATE FUNCTION public.fleet_sealed_probe_swap() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN PERFORM nextval('public.fleet_sealed_probe_hits'); NEW.sealed := decode(repeat('01', 64), 'hex'); RETURN NEW; END $$`)
	setup("suppress trigger", `CREATE TRIGGER fleet_sealed_probe BEFORE INSERT ON fleet_feed.published_sealed
FOR EACH ROW EXECUTE FUNCTION public.fleet_sealed_probe_suppress()`)
	refused("suppressed sealed row", sealer, 1)
	setup("drop suppress trigger", `DROP TRIGGER fleet_sealed_probe ON fleet_feed.published_sealed`)
	setup("swap trigger", `CREATE TRIGGER fleet_sealed_probe BEFORE INSERT ON fleet_feed.published_sealed
FOR EACH ROW EXECUTE FUNCTION public.fleet_sealed_probe_swap()`)
	refused("substituted sealed row", sealer, 2)
	setup("drop swap trigger", `DROP TRIGGER fleet_sealed_probe ON fleet_feed.published_sealed`)

	// Clean retry records exactly one of each.
	// A caller connection is reserved first (2 pool slots: this one and the
	// writer's transaction), and the post-write counts and ciphertext are read
	// through it, then it is closed before any further helper runs.
	reserved, err := l.db.Conn(ctx)
	pgMust(t, err, "reserve caller connection")
	recErr := sealer.RecordSealed(ctx, l.db, proof, prepView, prepObj)
	var got [3]int
	var sealed []byte
	var readErr error
	if recErr == nil {
		readErr = reserved.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM fleet_feed.published_projection),
(SELECT count(*) FROM fleet_feed.published_usage), (SELECT count(*) FROM fleet_feed.published_sealed)`).
			Scan(&got[0], &got[1], &got[2])
		if readErr == nil {
			var b []byte
			readErr = reserved.QueryRowContext(ctx, `SELECT sealed FROM fleet_feed.published_sealed WHERE protected_ref = $1`, ref).Scan(&b)
			sealed = slices.Clone(b)
		}
	}
	// Real StoredObject check: a bounded read-only repeatable-read transaction
	// on the only other pool connection (max 2) while the reserved one is held;
	// the result must equal the prepared value exactly. The transaction is
	// closed before anything else runs.
	var verifyErr error
	var verified pgread.Protected
	if recErr == nil && readErr == nil {
		func() {
			vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			vtx, err := l.db.BeginTx(vctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
			if err != nil {
				verifyErr = err
				return
			}
			verified, verifyErr = sealer.StoredObject()(vctx, vtx, pk, ref)
			if err := vtx.Rollback(); verifyErr == nil && err != nil {
				verifyErr = err
			}
		}()
	}
	pgMust(t, reserved.Close(), "close reserved connection")
	pgMust(t, recErr, "record sealed")
	pgMust(t, verifyErr, "verify stored object")
	if !reflect.DeepEqual(verified, prepObj) {
		t.Fatal("stored object differs from the prepared value")
	}
	pgMust(t, readErr, "read through reserved connection")
	if got != [3]int{1, 1, 1} {
		t.Fatal("expected exactly one projection, usage and sealed row")
	}
	if len(sealed) <= 28 {
		t.Fatal("unexpected stored ciphertext size")
	}
	// Exact replay keeps the original ciphertext; the legacy writer still replays;
	// the wrong dedicated key fails without mutation.
	// A counting BEFORE INSERT trigger (existing nontransactional probe sequence,
	// returns NEW) is placed after the fresh success and covers both attempts:
	// neither may try to insert a sealed row.
	setup("count function", `CREATE FUNCTION public.fleet_sealed_probe_count() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN PERFORM nextval('public.fleet_sealed_probe_hits'); RETURN NEW; END $$`)
	setup("count trigger", `CREATE TRIGGER fleet_sealed_probe BEFORE INSERT ON fleet_feed.published_sealed
FOR EACH ROW EXECUTE FUNCTION public.fleet_sealed_probe_count()`)
	hitsBefore := hits()
	pgMust(t, sealer.RecordSealed(ctx, l.db, proof, prepView, prepObj), "replay sealed")
	pgMust(t, pgread.RecordUsage(ctx, l.db, proof, ref), "legacy replay")
	if err := wrongSealer.RecordSealed(ctx, l.db, proof, prepView, prepObj); err != feed.ErrUntrustedSnapshot {
		t.Fatal("expected the fixed refusal for the wrong key")
	}
	if hits() != hitsBefore {
		t.Fatal("a replay or wrong-key attempt tried to insert sealed content")
	}
	if poolCounts() != [3]int{1, 1, 1} || !slices.Equal(poolReadSealed(), sealed) {
		t.Fatal("a replay or wrong-key attempt changed storage")
	}
	balance("after sealed record", 17, 3)
	setup("drop count trigger", `DROP TRIGGER fleet_sealed_probe ON fleet_feed.published_sealed`)
	setup("drop probe functions", `DROP FUNCTION public.fleet_sealed_probe_count(); DROP FUNCTION public.fleet_sealed_probe_suppress(); DROP FUNCTION public.fleet_sealed_probe_swap();
DROP SEQUENCE public.fleet_sealed_probe_hits`)
	l.secrets = append(l.secrets, hex.EncodeToString(sealKey), hex.EncodeToString(wrongKey), hex.EncodeToString(sealed),
		base64.StdEncoding.EncodeToString(sealed))
	storedBefore := slices.Clone(l.stored(t, pk))
	if len(storedBefore) != 7 || l.count(t) != 1 || l.usageRows(t) != 1 {
		t.Fatal("expected exactly the one recorded publication")
	}

	// 4. Real CatalogOwner over a trusted current source, for both formats.
	fa := &catFeedAuth{scope: scope, allow: sub}
	clock := x.j.authority.Context.Now
	now := func() time.Time { return clock }
	source := func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
		v, err := l.owner(m)(ctx, tx, key)
		if err != nil {
			return handoff.OwnerView{}, pgusage.Coverage{}, err
		}
		return v, cover(), nil
	}
	objects := 0
	protected := l.object(m)
	counted := func(ctx context.Context, tx *sql.Tx, k handoff.PublicationKey, s string) (pgread.Protected, error) {
		objects++
		return protected(ctx, tx, k, s)
	}
	catStore := catalog.New(l.db, fa.fn)
	var hs [2]http.Handler
	for i, b64 := range []bool{false, true} {
		load := pgread.New(l.db, pgread.CatalogOwner(source, catStore, now), counted)
		hs[i] = handoff.NewManaged(handoff.ManagedConfig{
			Authenticator: managedAuth{m},
			Load: func(ctx context.Context, key delivery.ReadKey) (handoff.Records, error) {
				l.loads++
				return load(ctx, key)
			},
			Query:        feed.Query{Representation: representation, Protocols: []string{"VLESS"}},
			Now:          now,
			EncodeBase64: b64,
		})
	}
	body := func(b64 bool) string {
		s := clientA + "\n" + clientB + "\n"
		if b64 {
			s = base64.StdEncoding.EncodeToString([]byte(s))
		}
		return s
	}
	wantOne := func(step string, before int) {
		t.Helper()
		if fa.n()-before != 1 {
			t.Fatal("expected exactly one fresh authorization per read: " + step)
		}
	}
	served := func(step string) {
		t.Helper()
		for i, b64 := range []bool{false, true} {
			objects = 0
			before := fa.n()
			rec := l.get(m, hs[i])
			wantFinite(t, rec, body(b64))
			if l.loads != 1 || !slices.Equal(m.authPaths, []string{managedTarget, managedTarget}) || objects != 1 {
				t.Fatal("expected one load, two authentications and one object read: " + step)
			}
			l.wantProbes(t, true)
			wantOne(step, before)
		}
	}
	forbidden := func(step string) {
		t.Helper()
		for i := range hs {
			before := fa.n()
			rec := l.get(m, hs[i])
			r := rec.Result()
			if r.StatusCode != http.StatusForbidden || rec.Body.String() != finiteDenied ||
				len(r.Header.Values("Subscription-Userinfo")) != 0 || r.Header.Get("Content-Type") != "application/json" ||
				r.Header.Get("Cache-Control") != "no-store, private" || len(r.Header) != 2 ||
				strings.Contains(rec.Body.String(), "vless://") {
				t.Fatalf("expected the fixed 403 without client metadata: %s (status %d)", step, r.StatusCode)
			}
			noProtectedIn(t, rec)
			l.noStoredIn(t, rec)
			if l.loads != 1 {
				t.Fatal("expected exactly one load: " + step)
			}
			wantOne(step, before)
		}
	}
	// unavailable is the fixed 503 before any object access.
	unavailable := func(step string) {
		t.Helper()
		objects = 0
		before := fa.n()
		l.wantFailure(t, m, hs, false, "UNTRUSTED_SNAPSHOT")
		if objects != 0 {
			t.Fatal("an object callback ran before refusal: " + step)
		}
		if fa.n()-before != 2 {
			t.Fatal("expected one fresh authorization per read: " + step)
		}
	}
	exec := func(step, q string, args ...any) {
		t.Helper()
		_, err := l.db.ExecContext(ctx, q, args...)
		pgMust(t, err, step)
	}

	// 5. Pool probe: one pool connection is held, leaving exactly one for the
	// request's own transaction. A pool query from any callback would wait for a
	// second connection and hit the short deadline.
	pinned := func(step string) {
		t.Helper()
		conn, err := l.db.Conn(ctx)
		pgMust(t, err, "hold pool connection")
		defer func() { _ = conn.Close() }()
		for i, b64 := range []bool{false, true} {
			m.authPaths, l.loads, l.probes, objects = nil, 0, nil, 0
			before := fa.n()
			rctx, rcancel := context.WithTimeout(ctx, 3*time.Second)
			req := httptest.NewRequestWithContext(rctx, http.MethodGet, managedTarget, nil)
			req.Header.Set("Authorization", syntheticBearer)
			rec := httptest.NewRecorder()
			hs[i].ServeHTTP(rec, req)
			rcancel()
			wantFinite(t, rec, body(b64))
			if l.loads != 1 || objects != 1 {
				t.Fatal("expected one load and one object read: " + step)
			}
			l.wantProbes(t, true)
			wantOne(step, before)
		}
	}

	served("at 17")

	// Sealed storage for the TLS passes: the ciphertext recorded above by
	// RecordSealed is reopened by a separate codec through StoredObject on the
	// supplied transaction; one probe and one count per object lookup.
	opener, err := pgread.NewObjectCodec(sealKey)
	pgMust(t, err, "new opening codec")
	storedObject := opener.StoredObject()
	sealedObject := func(c context.Context, tx *sql.Tx, k handoff.PublicationKey, r string) (pgread.Protected, error) {
		objects++
		if err := l.probe(c, tx, "object"); err != nil {
			return pgread.Protected{}, err
		}
		return storedObject(c, tx, k, r)
	}
	// A storage miss is a committed rename of the real table to a parked name
	// plus an empty stand-in (plain LIKE); restore proves the stand-in is still
	// empty, drops only it and renames the original back. No trigger is ever
	// disabled and no stored row is modified.
	sst := &catSealedStore{
		leaks: []string{hex.EncodeToString(sealKey), hex.EncodeToString(sealed),
			base64.StdEncoding.EncodeToString(sealed), ref, catFeedObject},
		drop: func() {
			t.Helper()
			tx, err := l.db.BeginTx(ctx, nil)
			pgMust(t, err, "begin park")
			defer func() { _ = tx.Rollback() }()
			for _, q := range []string{`ALTER TABLE fleet_feed.published_sealed RENAME TO published_sealed_parked`,
				`CREATE TABLE fleet_feed.published_sealed (LIKE fleet_feed.published_sealed_parked)`} {
				_, err := tx.ExecContext(ctx, q)
				pgMust(t, err, "park sealed storage")
			}
			pgMust(t, tx.Commit(), "commit park")
			// The committed empty stand-in cannot retrofit the legacy pair: the
			// same identity and proof are refused and the stand-in stays empty.
			if err := sealer.RecordSealed(ctx, l.db, proof, prepView, prepObj); err != feed.ErrUntrustedSnapshot {
				t.Fatal("expected the fixed refusal for a missing sealed row on an existing pair")
			}
			var standIn int
			pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM fleet_feed.published_sealed`).Scan(&standIn), "count stand-in after refusal")
			if standIn != 0 {
				t.Fatal("a missing sealed row was retrofitted")
			}
		},
		restore: func() {
			t.Helper()
			tx, err := l.db.BeginTx(ctx, nil)
			pgMust(t, err, "begin restore")
			defer func() { _ = tx.Rollback() }()
			var n int
			pgMust(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM fleet_feed.published_sealed`).Scan(&n), "count stand-in")
			if n != 0 {
				t.Fatal("the stand-in is not empty")
			}
			for _, q := range []string{`DROP TABLE fleet_feed.published_sealed`,
				`ALTER TABLE fleet_feed.published_sealed_parked RENAME TO published_sealed`} {
				_, err := tx.ExecContext(ctx, q)
				pgMust(t, err, "restore sealed storage")
			}
			pgMust(t, tx.Commit(), "commit restore")
		},
	}
	// tlsPass sets the in-memory publications aside for the whole pass, so any
	// fallback to the earlier provider would fail; they are restored afterwards.
	tlsPass := func(revoked bool) {
		t.Helper()
		saved := x.publications.records
		x.publications.records = nil
		catFeedEndpointTLS(t, ctx, l, fa, source, sealedObject, now, body, &objects, revoked, sst)
		x.publications.records = saved
	}

	// Real endpoint over loopback TLS with the still-current directory credential,
	// before any revocation.
	tlsPass(false)

	// E08: independent current owner. Runs after the last successful TLS and
	// storage-miss controls of the in-process owner and before the bearer is
	// revoked. The fixture grants checkpoint INSERT to a separate role. Inputs
	// remain synthetic and the fixture owner retains administrative privileges.
	// Evidence excludes bearer credentials, bearer digests and client bodies.
	// JSON publication state: set only once, by the block below.
	var (
		jsonDone   bool
		jpk        handoff.PublicationKey
		jRef       string
		jRow       []string
		jSealed    []byte
		sealedByRf = func(r string) []byte {
			t.Helper()
			var b []byte
			err := l.db.QueryRowContext(ctx, `SELECT sealed FROM fleet_feed.published_sealed WHERE protected_ref = $1`, r).Scan(&b)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			pgMust(t, err, "read stored ciphertext")
			return slices.Clone(b)
		}
	)
	// stable: the original list row, usage and ciphertext are unchanged; before
	// the JSON publication exactly one of each exists, afterwards exactly two of
	// each, and the JSON projection and ciphertext are unchanged as well.
	stable := func(step string) {
		t.Helper()
		want := 1
		if jsonDone {
			want = 2
		}
		if !slices.Equal(l.stored(t, pk), storedBefore) || l.count(t) != want || l.usageRows(t) != want ||
			poolCounts() != [3]int{want, want, want} || !slices.Equal(poolReadSealed(), sealed) {
			t.Fatal("a stored list publication changed: " + step)
		}
		if jsonDone && (!slices.Equal(l.stored(t, jpk), jRow) || !slices.Equal(sealedByRf(jRef), jSealed)) {
			t.Fatal("the stored JSON publication changed: " + step)
		}
	}

	func() {
		ckKey := pk.Scope
		ckOnline := true
		ckOwner := pgread.CheckpointOwner(now, func(context.Context) bool { return ckOnline })
		// One owner probe per request keeps the two-probe transaction check; the
		// earlier l.owner is never called on this path.
		ckSource := func(c context.Context, tx *sql.Tx, k delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
			v, cov, err := ckOwner(c, tx, k)
			if err != nil {
				return handoff.OwnerView{}, pgusage.Coverage{}, err
			}
			if err := l.probe(c, tx, "owner"); err != nil {
				return handoff.OwnerView{}, pgusage.Coverage{}, err
			}
			return v, cov, nil
		}
		// Independent copy modelling a separately approved online state; the
		// earlier fixture view (WriterOnline=false) is not mutated.
		ckView := prepView
		rcp := *prepView.Authority.Receipt
		ckView.Authority.Receipt = &rcp
		ckView.Authority.Caller = &feed.Caller{Kind: "FEED_BEARER", AccountID: ckKey.AccountID,
			SubscriptionID: ckKey.SubscriptionID, BearerRevision: ckKey.BearerRevision, CredentialCurrent: true}
		ckView.Authority.Profiles = maps.Clone(prepView.Authority.Profiles)
		ckView.Authority.Bindings = maps.Clone(prepView.Authority.Bindings)
		ckView.Authority.Entitlement.DisableReasons = slices.Clone(prepView.Authority.Entitlement.DisableReasons)
		ckView.Authority.Context.WriterOnline = true
		ckView.Authority.Context.OfflineEntitlementConfirmed = false

		begin := func(step string) *sql.Tx {
			t.Helper()
			tx, err := l.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
			pgMust(t, err, step)
			return tx
		}
		refused := func(step string, tx *sql.Tx) {
			t.Helper()
			v, c, err := ckOwner(ctx, tx, ckKey)
			if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(v, handoff.OwnerView{}) || !reflect.DeepEqual(c, pgusage.Coverage{}) {
				t.Fatal("expected the fixed refusal with zero outputs: " + step)
			}
		}
		positive := func(step string, tx *sql.Tx) {
			t.Helper()
			v, c, err := ckOwner(ctx, tx, ckKey)
			a := v.Authority
			if err != nil || a.Caller == nil || *a.Caller != *ckView.Authority.Caller || a.Receipt == nil ||
				a.Receipt.SubscriptionID != ckKey.SubscriptionID || a.Receipt.BearerRevision != ckKey.BearerRevision ||
				!a.Context.WriterOnline || a.Context.OfflineEntitlementConfirmed || !a.Context.Now.Equal(now()) ||
				c.Subscription != sub || c.Epoch != covEpoch || !reflect.DeepEqual(c.Reporters, cover().Reporters) {
				t.Fatal("expected the provisioned current owner: " + step)
			}
		}
		fresh := func(step string, want bool) {
			t.Helper()
			tx := begin("begin " + step)
			defer func() { _ = tx.Rollback() }()
			if want {
				positive(step, tx)
			} else {
				refused(step, tx)
			}
		}
		authorityDB := feedRoles(t, ctx, l.db)
		insert := func(step, rep string, seq int64, withdrawn bool, ev []byte) {
			t.Helper()
			var arg any
			if !withdrawn {
				arg = ev
			}
			result, err := authorityDB.ExecContext(ctx, `INSERT INTO fleet_feed.owner_checkpoint (account_id, subscription_id, bearer_revision, representation, sequence_no, withdrawn, evidence)
VALUES ($1, $2, $3, $4, $5, $6, $7)`, ckKey.AccountID, ckKey.SubscriptionID, ckKey.BearerRevision, rep, seq, withdrawn, arg)
			pgMust(t, err, step)
			n, err := result.RowsAffected()
			if err != nil || n != 1 {
				t.Fatal("expected exactly one authority record")
			}
		}

		// No fallback: the complete sealed publication exists, yet there is no
		// checkpoint, so both a direct read and a full load refuse.
		fresh("miss before provisioning", false)
		ckLoad := pgread.New(l.db, pgread.CatalogOwner(ckSource, catStore, now), counted)
		objects = 0
		if _, err := ckLoad(ctx, ckKey); err != feed.ErrUntrustedSnapshot || objects != 0 {
			t.Fatal("expected the fixed refusal before provisioning")
		}

		// The fixture deliberately carries a foreign binding. The full unfiltered
		// copy must be rejected by the encoder with nil output.
		if raw, err := pgread.EncodeCheckpoint(ckView, cover(), 1); raw != nil || err != feed.ErrUntrustedSnapshot {
			t.Fatal("expected the unfiltered copy with foreign evidence to be rejected")
		}
		// Remove exactly one foreign subscription binding from the copy only.
		foreign := ""
		for k, b := range ckView.Authority.Bindings {
			if b.Scope.SubscriptionID != ckKey.SubscriptionID {
				if foreign != "" {
					t.Fatal("expected exactly one foreign binding in the fixture")
				}
				foreign = k
			}
		}
		if foreign == "" {
			t.Fatal("expected one foreign binding in the fixture")
		}
		delete(ckView.Authority.Bindings, foreign)
		if _, ok := prepView.Authority.Bindings[foreign]; !ok ||
			len(prepView.Authority.Bindings) != len(ckView.Authority.Bindings)+1 {
			t.Fatal("expected the original fixture bindings to be unchanged")
		}

		ev1, err := pgread.EncodeCheckpoint(ckView, cover(), 1)
		pgMust(t, err, "encode checkpoint 1")
		insert("provision sequence 1", ckKey.Representation, 1, false, ev1)
		fresh("provisioned", true)

		// Wrong transaction modes deny with zero outputs and no object load.
		objects = 0
		for _, o := range []struct {
			step string
			opts sql.TxOptions
		}{
			{"read committed read-only", sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true}},
			{"repeatable read writable", sql.TxOptions{Isolation: sql.LevelRepeatableRead}},
		} {
			o := o
			wtx, err := l.db.BeginTx(ctx, &o.opts)
			pgMust(t, err, "begin "+o.step)
			refused(o.step, wtx)
			pgMust(t, wtx.Rollback(), "end "+o.step)
		}
		if objects != 0 {
			t.Fatal("expected no object load for denied transaction modes")
		}

		// Service policy: no live online policy, no read.
		ckOnline = false
		fresh("offline policy", false)
		objects = 0
		if _, err := ckLoad(ctx, ckKey); err != feed.ErrUntrustedSnapshot || objects != 0 {
			t.Fatal("expected the fixed refusal while offline")
		}
		ckOnline = true
		fresh("online again", true)

		// Real TLS endpoint, both formats and restart. The earlier owner and
		// publication providers are removed for the pass (l.owner would fail).
		sr, sc, sp, sb := x.publications.records, x.j.authority.Receipt, x.j.authority.Profiles, x.j.authority.Bindings
		x.publications.records, x.j.authority.Receipt, x.j.authority.Profiles, x.j.authority.Bindings = nil, nil, nil, nil
		catFeedEndpointTLS(t, ctx, l, fa, ckSource, sealedObject, now, body, &objects, false, sst)
		// A separate executable reconstructs the feed using a read-only role.
		// No authority or publication is sent over the startup pipe.
		for _, b64 := range []bool{false, true} {
			check, stop := startFeedProcess(t, ctx, sub, sealKey, clock, b64, body(b64))
			check(http.StatusOK)
			stop()
		}
		// One dual child (same scope and clock) stays alive through the later
		// sequences; its list checks are the earlier ones.
		userinfo := finiteHeader
		list, config, stop := startUsageFeedProcess(t, ctx, sub, sealKey, clock, false, func() string { return userinfo })
		defer stop()
		// check keeps every earlier list check: the full A+B body on 200, none otherwise.
		check := func(code int) {
			t.Helper()
			w := ""
			if code == http.StatusOK {
				w = body(false)
			}
			list(code, w)
		}
		check(http.StatusOK)
		t.Log("isolated reader: verified both encodings and plain restart")

		// The JSON representation is not published yet: refused, list unaffected.
		config(http.StatusServiceUnavailable, "")
		check(http.StatusOK)
		stable("before JSON publication")
		t.Log("dual feed: unpublished JSON refused")

		// A separate JSON publication of the same account, subscription and
		// revision, recorded by the dedicated publisher role (not the DB owner).
		jScope := pk.Scope
		jScope.Representation = handoff.JSONRepresentation
		jpk = handoff.PublicationKey{Scope: jScope, Revision: catFeedRevision, ObjectID: catFeedJSONObject}
		jRef = pinnedRef(1904)
		if !catUUID.MatchString(jRef) || jRef == ref || jpk.ObjectID == pk.ObjectID || jpk.Scope == pk.Scope {
			t.Fatal("fixture step failed: JSON identity")
		}
		l.secrets = append(l.secrets, jRef, catFeedJSONObject, catFeedJSONA, catFeedJSONB)
		jrc := *ckView.Authority.Receipt
		jrc.Representation = handoff.JSONRepresentation
		jview := ckView
		jview.ObjectID = catFeedJSONObject
		jview.Authority.Receipt = &jrc
		jcaller := *ckView.Authority.Caller
		jview.Authority.Caller = &jcaller
		jview.Authority.Profiles = maps.Clone(ckView.Authority.Profiles)
		jview.Authority.Bindings = maps.Clone(ckView.Authority.Bindings)
		jview.Authority.Entitlement.DisableReasons = slices.Clone(ckView.Authority.Entitlement.DisableReasons)
		jpub := handoff.Publication{Key: jpk, Snapshot: prepObj.Publication.Snapshot}
		jpub.Snapshot.Entries = slices.Clone(prepObj.Publication.Snapshot.Entries)
		var jfrags []handoff.Fragment
		for _, f := range []struct{ label, text string }{{"A", catFeedJSONA}, {"B", catFeedJSONB}} {
			jfrags = append(jfrags, handoff.Fragment{Key: x.provisioned(jpk, f.label), ClientEntry: f.text})
		}
		jobj := pgread.Protected{Ref: jRef, Publication: jpub, Fragments: jfrags, Missing: slices.Clone(prepObj.Missing)}
		var jproof pgread.UsageProof
		func() {
			cctx, ccancel := context.WithTimeout(ctx, 30*time.Second)
			defer ccancel()
			ctx2, err := l.db.BeginTx(cctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
			pgMust(t, err, "begin JSON confirmation")
			var cerr error
			jproof, cerr = pgread.ConfirmUsage(cctx, ctx2, jpk, &jrc, cover())
			_ = ctx2.Rollback()
			pgMust(t, cerr, "confirm JSON usage")
		}()
		pgMust(t, sealer.RecordSealed(ctx, frlConnect(t, frlPublisher), jproof, jview, jobj), "record JSON sealed")
		jsonDone = true
		jRow = l.stored(t, jpk)
		jSealed = sealedByRf(jRef)
		if len(jRow) != 7 || jRow[6] != jRef || len(jSealed) <= 28 || slices.Equal(jSealed, sealed) {
			t.Fatal("unexpected stored JSON publication")
		}
		l.secrets = append(l.secrets, hex.EncodeToString(jSealed), base64.StdEncoding.EncodeToString(jSealed))
		stable("after JSON publication")

		// Published but without current authority: still refused, list unaffected.
		config(http.StatusServiceUnavailable, "")
		check(http.StatusOK)

		ejv, err := pgread.EncodeCheckpoint(jview, cover(), 1)
		pgMust(t, err, "encode JSON checkpoint 1")
		insert("provision JSON sequence 1", handoff.JSONRepresentation, 1, false, ejv)
		check(http.StatusOK)
		config(http.StatusOK, catFeedJSONWant)
		stable("after JSON authority")

		// Restart with a Base64 list: the JSON body stays plain.
		for _, b64 := range []bool{true, false} {
			rl, rc2, rstop := startDualFeedProcess(t, ctx, sub, sealKey, clock, b64, body(b64))
			rl(http.StatusOK)
			rc2(http.StatusOK, catFeedJSONWant)
			rstop()
		}
		t.Log("dual feed: both formats after restart")

		// Paired availability change for profile B, before the earlier providers
		// are restored. Only the authority pool writes; the owner pool only runs fixture DDL.
		bid := x.provisioned(jpk, "B").Entry.Scope.ProfileID
		onlyA := "{\n  \"remarks\": \"Default\",\n  \"port\": 443\n}"
		bodyA := func(b64 bool) string {
			s := clientA + "\n"
			if b64 {
				s = base64.StdEncoding.EncodeToString([]byte(s))
			}
			return s
		}
		mark := func(v handoff.OwnerView, avail string) handoff.OwnerView {
			t.Helper()
			out := v
			out.Authority.Profiles = maps.Clone(v.Authority.Profiles)
			found := 0
			for k, p := range out.Authority.Profiles {
				if p.Scope.ProfileID == bid {
					p.Availability = avail
					out.Authority.Profiles[k] = p
					found++
				}
			}
			if found != 1 {
				t.Fatal("expected exactly one profile B in the fixture view")
			}
			return out
		}
		setAvail := func(step string, lv, cv handoff.OwnerView, exp int64, target string, want error) {
			t.Helper()
			actx, acancel := context.WithTimeout(ctx, 30*time.Second)
			defer acancel()
			if err := pgread.SetProfileAvailability(actx, authorityDB, lv, cv, cover(), exp, bid, target, clock); err != want {
				t.Fatal("unexpected availability result: " + step)
			}
		}
		seqRows := func(seq int64) int {
			t.Helper()
			var n int
			pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM fleet_feed.owner_checkpoint WHERE subscription_id = $1 AND sequence_no = $2`,
				ckKey.SubscriptionID, seq).Scan(&n), "count sequence rows")
			return n
		}
		repStat := func(rep string) (n, max int64) {
			t.Helper()
			pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*), COALESCE(max(sequence_no), 0) FROM fleet_feed.owner_checkpoint WHERE subscription_id = $1 AND representation = $2`,
				ckKey.SubscriptionID, rep).Scan(&n, &max), "count representation rows")
			return n, max
		}
		if ckView.Authority.Profiles == nil || seqRows(1) != 2 {
			t.Fatal("expected both provisioned current views")
		}

		// Failed second INSERT: a fixture-only BEFORE INSERT trigger suppresses the
		// JSON sequence 2 row and counts (non-transactionally) that it was reached.
		avSetup := func(step, q string) {
			t.Helper()
			_, err := l.db.ExecContext(ctx, q)
			pgMust(t, err, step)
		}
		avSetup("availability probe sequence", `CREATE SEQUENCE public.fleet_avail_probe_hits`)
		avSetup("availability probe function", `CREATE FUNCTION public.fleet_avail_probe() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS
$fn$ BEGIN IF NEW.sequence_no = 2 AND NEW.representation = $rep$managed-json-v1$rep$ THEN
PERFORM pg_catalog.nextval('public.fleet_avail_probe_hits'::pg_catalog.regclass); RETURN NULL; END IF; RETURN NEW; END $fn$`)
		avSetup("availability probe revoke", `REVOKE ALL ON FUNCTION public.fleet_avail_probe() FROM PUBLIC`)
		avSetup("availability probe trigger", `CREATE TRIGGER fleet_avail_probe BEFORE INSERT ON fleet_feed.owner_checkpoint
FOR EACH ROW EXECUTE FUNCTION public.fleet_avail_probe()`)
		if refresh {
			const newRev = "9007199254741904"
			const h19 = "upload=0; download=19; total=20; expire=0"
			pub := frlConnect(t, frlPublisher)
			bef := pgread.UsageGeneration{List: ckView, Config: jview, Coverage: cover()}
			oldRefs := [2]string{ref, jRef}
			newRefs := [2]string{pinnedRef(1911), pinnedRef(1912)}
			l.secrets = append(l.secrets, newRefs[0], newRefs[1])

			// Real usage 17 -> 19 (one exact event replay); the old approvals stay at 17.
			apply(901, 2, 2)
			apply(901, 2, 2)
			balance("refresh at 19", 19, 1)
			floor = 2
			check(http.StatusOK)
			config(http.StatusOK, catFeedJSONWant)

			mkAfter := func(v handoff.OwnerView, k handoff.PublicationKey, obj string) (handoff.OwnerView, handoff.PublicationKey) {
				t.Helper()
				out := v
				rcp := *v.Authority.Receipt
				rcp.Revision = newRev
				rcp.AsOf = clock
				rcp.Header.Usage.DownBytes = "19"
				out.Authority.Receipt = &rcp
				out.ObjectID = obj
				nk := k
				nk.Revision, nk.ObjectID = newRev, obj
				return out, nk
			}
			aL, nkL := mkAfter(ckView, pk, "fixture-pg-catalog-feed-object-2")
			aJ, nkJ := mkAfter(jview, jpk, "fixture-json-object-2")
			l.secrets = append(l.secrets, aL.ObjectID, aJ.ObjectID)
			aft := pgread.UsageGeneration{List: aL, Config: aJ, Coverage: cover()}

			var proofs [2]pgread.UsageProof
			func() {
				cctx, ccancel := context.WithTimeout(ctx, 30*time.Second)
				defer ccancel()
				ctx3, err := l.db.BeginTx(cctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
				pgMust(t, err, "begin refresh confirmation")
				defer func() { _ = ctx3.Rollback() }()
				var e1, e2 error
				proofs[0], e1 = pgread.ConfirmUsage(cctx, ctx3, nkL, aL.Authority.Receipt, cover())
				proofs[1], e2 = pgread.ConfirmUsage(cctx, ctx3, nkJ, aJ.Authority.Receipt, cover())
				pgMust(t, e1, "confirm refresh list usage")
				pgMust(t, e2, "confirm refresh JSON usage")
			}()
			stage := func(p [2]pgread.UsageProof) (pgread.UsageRefresh, error) {
				t.Helper()
				sctx, scancel := context.WithTimeout(ctx, 60*time.Second)
				defer scancel()
				return sealer.StageUsageRefresh(sctx, pub, bef, aft, p, oldRefs, newRefs, 1, clock)
			}
			counts := func(step string, want int) {
				t.Helper()
				if poolCounts() != [3]int{want, want, want} {
					t.Fatal("unexpected publication table counts: " + step)
				}
			}
			for step, p := range map[string][2]pgread.UsageProof{
				"zero proofs":    {},
				"swapped proofs": {proofs[1], proofs[0]},
			} {
				tok, err := stage(p)
				if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(tok, pgread.UsageRefresh{}) {
					t.Fatal("expected the fixed staging refusal: " + step)
				}
				counts(step, 2)
			}
			tok, err := stage(proofs)
			pgMust(t, err, "stage refresh")
			if _, err := stage(proofs); err != nil {
				t.Fatal("exact staging retry failed")
			}
			counts("staged", 4)
			newRows := [][]string{l.stored(t, nkL), l.stored(t, nkJ)}
			newSealed := [][]byte{sealedByRf(newRefs[0]), sealedByRf(newRefs[1])}
			sameStored := func(step string) {
				t.Helper()
				if !slices.Equal(l.stored(t, pk), storedBefore) || !slices.Equal(l.stored(t, jpk), jRow) ||
					!slices.Equal(sealedByRf(ref), sealed) || !slices.Equal(sealedByRf(jRef), jSealed) ||
					!slices.Equal(l.stored(t, nkL), newRows[0]) || !slices.Equal(l.stored(t, nkJ), newRows[1]) ||
					!slices.Equal(sealedByRf(newRefs[0]), newSealed[0]) || !slices.Equal(sealedByRf(newRefs[1]), newSealed[1]) {
					t.Fatal("a stored publication changed: " + step)
				}
			}
			sameStored("staged")
			check(http.StatusOK)
			config(http.StatusOK, catFeedJSONWant)
			balance("refresh staged", 19, 1)
			t.Log("refresh: staged at 17")

			reader := frlConnect(t, frlReader)
			authStore := catalog.New(reader, fa.fn)
			fixedClock := func() time.Time { return clock }
			liveOnline := func(context.Context) bool { return ckOnline }
			actWith := func(c context.Context, ad, rd *sql.DB, st *catalog.Store, now func() time.Time, on func(context.Context) bool) error {
				return pgread.ActivateUsageRefresh(c, ad, rd, st, tok, now, on)
			}
			act := func() error {
				actx, acancel := context.WithTimeout(ctx, 30*time.Second)
				defer acancel()
				return actWith(actx, authorityDB, reader, authStore, fixedClock, liveOnline)
			}
			// Second insert suppressed by the existing trigger: the pair rolls back.
			if err := act(); err != feed.ErrUntrustedSnapshot {
				t.Fatal("expected the failed activation to be refused")
			}
			var rh int64
			var rcalled bool
			pgMust(t, l.db.QueryRowContext(ctx, `SELECT last_value, is_called FROM public.fleet_avail_probe_hits`).Scan(&rh, &rcalled), "availability trigger hits")
			avSetup("drop availability trigger", `DROP TRIGGER fleet_avail_probe ON fleet_feed.owner_checkpoint`)
			avSetup("drop availability function", `DROP FUNCTION public.fleet_avail_probe()`)
			avSetup("drop availability sequence", `DROP SEQUENCE public.fleet_avail_probe_hits`)
			if !rcalled || rh != 1 || seqRows(2) != 0 {
				t.Fatal("the failing second insert was not reached exactly once or left a partial write")
			}
			check(http.StatusOK)
			config(http.StatusOK, catFeedJSONWant)
			sameStored("rolled back")
			t.Log("refresh: pair rolled back")

			// The rollback left both endpoints, stored rows and counts untouched.
			counts("after trigger rollback", 4)
			check(http.StatusOK)
			config(http.StatusOK, catFeedJSONWant)

			// Guard controls: each failure is the fixed error and publishes nothing at 2.
			refuse := func(step string, c context.Context, ad, rd *sql.DB, st *catalog.Store, now func() time.Time, on func(context.Context) bool) {
				t.Helper()
				if err := actWith(c, ad, rd, st, now, on); err != feed.ErrUntrustedSnapshot {
					t.Fatal("expected the fixed activation refusal: " + step)
				}
				if seqRows(2) != 0 {
					t.Fatal("a refused activation published a checkpoint: " + step)
				}
			}
			gctx, gcancel := context.WithTimeout(ctx, 60*time.Second)
			defer gcancel()
			ckOnline = false
			refuse("writer offline", gctx, authorityDB, reader, authStore, fixedClock, liveOnline)
			ckOnline = true
			scope0 := catalog.Scope{OwnerID: catOwnerA, TargetID: catTargetA}
			fa.set(scope0, errCatFeedAuth)
			refuse("authorizer denial", gctx, authorityDB, reader, authStore, fixedClock, liveOnline)
			fa.set(scope0, nil)
			refuse("callback panic", gctx, authorityDB, reader, authStore, fixedClock, func(context.Context) bool { panic("fixture") })
			samples := 0
			refuse("late online loss", gctx, authorityDB, reader, authStore, fixedClock, func(context.Context) bool {
				samples++
				return samples < 4
			})
			if samples != 4 {
				t.Fatal("expected exactly four online samples before the late loss")
			}
			ticks := 0
			refuse("clock rollback", gctx, authorityDB, reader, authStore, func() time.Time {
				ticks++
				if ticks == 1 {
					return clock
				}
				return clock.Add(-time.Nanosecond)
			}, liveOnline)
			cctx, ccancel := context.WithCancel(gctx)
			refuse("cancellation in callback", cctx, authorityDB, reader, authStore, fixedClock, func(context.Context) bool {
				ccancel()
				return true
			})
			ccancel()
			refuse("nil reader", gctx, authorityDB, nil, authStore, fixedClock, liveOnline)
			refuse("same pool", gctx, authorityDB, authorityDB, authStore, fixedClock, liveOnline)
			refuse("token expiry", gctx, authorityDB, reader, authStore, func() time.Time { return aL.Authority.Receipt.ValidUntil }, liveOnline)
			refuse("no deadline", context.Background(), authorityDB, reader, authStore, fixedClock, liveOnline)
			refuse("nil online", gctx, authorityDB, reader, authStore, fixedClock, nil)
			refuse("nil clock", gctx, authorityDB, reader, authStore, nil, liveOnline)
			refuse("nil store", gctx, authorityDB, reader, nil, fixedClock, liveOnline)
			lctx, lcancel := context.WithCancel(gctx)
			lsamples := 0
			refuse("cancellation on second online sample", lctx, authorityDB, reader, authStore, fixedClock, func(context.Context) bool {
				lsamples++
				if lsamples == 2 {
					lcancel()
				}
				return true
			})
			lcancel()
			if lsamples < 2 {
				t.Fatal("expected the second online sample before the cancellation")
			}
			// A currently disabled subscription is refused before any fresh activation.
			const disableSub = `UPDATE fleet_core.subscription SET enabled = false WHERE id = $1`
			const enableSub = `UPDATE fleet_core.subscription SET enabled = true WHERE id = $1`
			_, derr := l.db.ExecContext(ctx, disableSub, sub)
			pgMust(t, derr, "disable subscription before activation")
			disBefore := fa.n()
			refuse("disabled subscription", gctx, authorityDB, reader, authStore, fixedClock, liveOnline)
			disAuths := fa.n() - disBefore
			_, rerr := l.db.ExecContext(ctx, enableSub, sub)
			pgMust(t, rerr, "restore subscription after activation refusal")
			if disAuths < 1 {
				t.Fatal("expected at least one independent catalog authorization for the disabled subscription")
			}
			counts("after refused activations", 4)
			check(http.StatusOK)
			config(http.StatusOK, catFeedJSONWant)
			sameStored("after refused activations")
			balance("refresh refused", 19, 1)
			var refusedLedger int
			pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM fleet_accounting.ledger WHERE subscription_id = $1`, sub).Scan(&refusedLedger), "ledger count")
			if refusedLedger != 1 {
				t.Fatal("expected exactly one ledger")
			}
			t.Log("refresh guard: live checks and late rollback")

			authBefore := fa.n()
			pgMust(t, act(), "activate refresh")
			if fa.n()-authBefore != 2 || fa.unexpected() != 0 {
				t.Fatal("expected exactly two fresh authorizations on activation")
			}
			if seqRows(2) != 2 {
				t.Fatal("expected exactly two rows at sequence 2")
			}
			userinfo = h19
			check(http.StatusOK)
			config(http.StatusOK, catFeedJSONWant)
			fa.set(scope0, errCatFeedAuth)
			if err := act(); err != feed.ErrUntrustedSnapshot {
				t.Fatal("a replay bypassed the fresh authorizer")
			}
			fa.set(scope0, nil)
			pgMust(t, act(), "replay activation")
			if seqRows(2) != 2 || seqRows(3) != 0 {
				t.Fatal("a replayed activation changed the checkpoints")
			}
			t.Log("refresh guard: replay reauthorized")
			rl, rc3, rstop := startUsageFeedProcess(t, ctx, sub, sealKey, clock, true, func() string { return h19 })
			rl(http.StatusOK, body(true))
			rc3(http.StatusOK, catFeedJSONWant)
			rstop()
			balance("refresh at 19 after activation", 19, 1)
			t.Log("refresh: both at 19")

			// Availability B advances on the AFTER views; the consumed token is stale.
			setAvail("refresh mark B unavailable", aL, aJ, 2, "UNAVAILABLE", nil)
			if seqRows(3) != 2 {
				t.Fatal("expected exactly two rows at sequence 3")
			}
			list(http.StatusOK, bodyA(false))
			config(http.StatusOK, onlyA)
			if err := act(); err != feed.ErrUntrustedSnapshot {
				t.Fatal("expected the stale activation to be refused")
			}
			if seqRows(2) != 2 || seqRows(3) != 2 || seqRows(4) != 0 {
				t.Fatal("a stale activation changed the checkpoints")
			}
			list(http.StatusOK, bodyA(false))
			config(http.StatusOK, onlyA)
			var nl int
			pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM fleet_accounting.ledger WHERE subscription_id = $1`, sub).Scan(&nl), "ledger count")
			if nl != 1 {
				t.Fatal("expected exactly one ledger")
			}
			balance("refresh final", 19, 1)
			counts("final", 4)
			sameStored("final")
			t.Log("refresh: stale activation refused")
			return
		}
		setAvail("failed second insert", ckView, jview, 1, "UNAVAILABLE", feed.ErrUntrustedSnapshot)
		var probeHits int64
		var probeCalled bool
		pgMust(t, l.db.QueryRowContext(ctx, `SELECT last_value, is_called FROM public.fleet_avail_probe_hits`).Scan(&probeHits, &probeCalled), "availability trigger hits")
		avSetup("drop availability trigger", `DROP TRIGGER fleet_avail_probe ON fleet_feed.owner_checkpoint`)
		avSetup("drop availability function", `DROP FUNCTION public.fleet_avail_probe()`)
		avSetup("drop availability sequence", `DROP SEQUENCE public.fleet_avail_probe_hits`)
		if !probeCalled || probeHits != 1 {
			t.Fatal("the failing second insert was not reached exactly once")
		}
		if seqRows(2) != 0 {
			t.Fatal("a failed pair left a partial write")
		}
		check(http.StatusOK)
		config(http.StatusOK, catFeedJSONWant)
		stable("failed availability pair")
		t.Log("availability: failed pair rolled back")

		// A repeatable-read snapshot reserved at sequence 1 stays positive through
		// every later record; new snapshots see only the newest sequence. It is
		// taken after the trigger DDL and before the first real change.
		held := begin("begin held")
		defer func() { _ = held.Rollback() }()
		positive("held before changes", held)

		setAvail("mark B unavailable", ckView, jview, 1, "UNAVAILABLE", nil)
		setAvail("identical replay", ckView, jview, 1, "UNAVAILABLE", nil)
		if seqRows(2) != 2 {
			t.Fatal("expected exactly two rows at sequence 2")
		}
		stable("after availability change")
		balance("after availability change", 17, 3)
		list(http.StatusOK, bodyA(false))
		config(http.StatusOK, onlyA)
		func() {
			bl, bc, bstop := startVariableFeedProcess(t, ctx, sub, sealKey, clock, true)
			defer bstop()
			bl(http.StatusOK, bodyA(true))
			bc(http.StatusOK, onlyA)
		}()
		t.Log("availability: default alone in both formats")

		// Recovery from the exact BEFORE views that mark B unavailable.
		setAvail("recover B", mark(ckView, "UNAVAILABLE"), mark(jview, "UNAVAILABLE"), 2, "AVAILABLE", nil)
		if seqRows(3) != 2 {
			t.Fatal("expected exactly two rows at sequence 3")
		}
		check(http.StatusOK)
		config(http.StatusOK, catFeedJSONWant)
		stable("after availability recovery")
		balance("after availability recovery", 17, 3)
		// The old sequence 1 pair cannot be replayed.
		setAvail("stale replay", ckView, jview, 1, "UNAVAILABLE", feed.ErrUntrustedSnapshot)
		if seqRows(2) != 2 || seqRows(3) != 2 || seqRows(4) != 0 {
			t.Fatal("a stale replay changed the checkpoints")
		}
		check(http.StatusOK)
		config(http.StatusOK, catFeedJSONWant)
		positive("held after recovery", held)
		t.Log("availability: restored without stale replay")
		x.publications.records, x.j.authority.Receipt, x.j.authority.Profiles, x.j.authority.Bindings = sr, sc, sp, sb
		jN, jMax := repStat(handoff.JSONRepresentation)
		if jN != 3 || jMax != 3 {
			t.Fatal("unexpected JSON checkpoint history")
		}
		// sees requires the provisioned current owner with an exact receipt
		// header DownBytes value.
		sees := func(step string, tx *sql.Tx, down string) {
			t.Helper()
			v, _, err := ckOwner(ctx, tx, ckKey)
			a := v.Authority
			if err != nil || a.Caller == nil || *a.Caller != *ckView.Authority.Caller || a.Receipt == nil ||
				a.Receipt.Header.Usage.DownBytes != down {
				t.Fatal("expected the receipt header usage " + down + ": " + step)
			}
		}

		// Sequence 2 is a copy with exactly one changed, otherwise valid receipt
		// header value: DownBytes 17 -> 18. The original copy is not mutated.
		if ckView.Authority.Receipt.Header.Usage.DownBytes != "17" {
			t.Fatal("expected the provisioned receipt header to carry 17")
		}
		changed := ckView
		crcp := *ckView.Authority.Receipt
		crcp.Header.Usage.DownBytes = "18"
		changed.Authority.Receipt = &crcp
		if ckView.Authority.Receipt.Header.Usage.DownBytes != "17" {
			t.Fatal("expected the provisioned copy to be unchanged")
		}
		ev2, err := pgread.EncodeCheckpoint(changed, cover(), 4)
		pgMust(t, err, "encode checkpoint 4")
		insert("changed header sequence 4", ckKey.Representation, 4, false, ev2)
		check(http.StatusServiceUnavailable)
		config(http.StatusOK, catFeedJSONWant)

		// The owner alone accepts the changed header, but the complete load
		// fails closed because stored usage evidence is still 17.
		fresh2 := begin("begin changed")
		sees("new snapshot sees 18", fresh2, "18")
		pgMust(t, fresh2.Rollback(), "end changed")
		objects = 0
		if _, err := ckLoad(ctx, ckKey); err != feed.ErrUntrustedSnapshot || objects != 0 {
			t.Fatal("expected the fixed refusal for the mismatched stored usage")
		}
		stable("stored usage evidence")
		sees("held keeps 17", held, "17")

		// A later malformed newest sequence never falls back to sequence 2 or 1.
		insert("malformed sequence 5", ckKey.Representation, 5, false, []byte(`{}`))
		check(http.StatusServiceUnavailable)
		config(http.StatusOK, catFeedJSONWant)
		fresh("malformed newest sequence 3", false)
		objects = 0
		if _, err := ckLoad(ctx, ckKey); err != feed.ErrUntrustedSnapshot || objects != 0 {
			t.Fatal("expected the fixed refusal for a malformed newest sequence")
		}
		sees("held after malformed", held, "17")

		// Withdrawal is final: a later independently valid record cannot revive.
		insert("withdraw sequence 6", ckKey.Representation, 6, true, nil)
		check(http.StatusServiceUnavailable)
		config(http.StatusOK, catFeedJSONWant)
		positive("held after withdrawal", held)
		fresh("new snapshot after withdrawal", false)
		// A paired update after the list withdrawal is denied and changes nothing.
		lN, lMax := repStat(ckKey.Representation)
		setAvail("paired update after withdrawal", ckView, jview, 3, "UNAVAILABLE", feed.ErrUntrustedSnapshot)
		if n, m2 := repStat(ckKey.Representation); n != lN || m2 != lMax {
			t.Fatal("a denied paired update changed the list checkpoints")
		}
		if n, m2 := repStat(handoff.JSONRepresentation); n != jN || m2 != jMax {
			t.Fatal("a denied paired update changed the JSON checkpoints")
		}
		config(http.StatusOK, catFeedJSONWant)
		ev5, err := pgread.EncodeCheckpoint(ckView, cover(), 7)
		pgMust(t, err, "encode checkpoint 7")
		insert("later valid sequence 7", ckKey.Representation, 7, false, ev5)
		check(http.StatusServiceUnavailable)
		config(http.StatusOK, catFeedJSONWant)
		t.Log("isolated reader: mismatched, malformed and withdrawn authority refused")
		t.Log("dual feed: independent withdrawal")
		fresh("sequence 5 after withdrawal", false)
		objects = 0
		if _, err := ckLoad(ctx, ckKey); err != feed.ErrUntrustedSnapshot || objects != 0 {
			t.Fatal("expected the fixed refusal after withdrawal")
		}
		sees("held after sequence 5", held, "17")
		pgMust(t, held.Rollback(), "end held")
	}()
	if refresh {
		return
	}
	catFeedBearerPass(t, ctx, l, m, fa, func(a delivery.Authenticator, b64 bool) http.Handler {
		return handoff.NewManaged(handoff.ManagedConfig{
			Authenticator: a,
			Load: func(ctx context.Context, key delivery.ReadKey) (handoff.Records, error) {
				l.loads++
				return pgread.New(l.db, pgread.CatalogOwner(source, catStore, now), counted)(ctx, key)
			},
			Query:        feed.Query{Representation: representation, Protocols: []string{"VLESS"}},
			Now:          now,
			EncodeBase64: b64,
		})
	}, body, &objects)
	var dirPost func(context.Context)
	catFeedBearerDirectoryPass(t, ctx, l, m, fa, func(a delivery.Authenticator, b64 bool) http.Handler {
		return handoff.NewManaged(handoff.ManagedConfig{
			Authenticator: a,
			Load: func(ctx context.Context, key delivery.ReadKey) (handoff.Records, error) {
				l.loads++
				recs, err := pgread.New(l.db, pgread.CatalogOwner(source, catStore, now), counted)(ctx, key)
				// Controlled test writer: commits after the load, before the
				// second authentication.
				if p := dirPost; err == nil && p != nil {
					dirPost = nil
					p(ctx)
				}
				return recs, err
			},
			Query:        feed.Query{Representation: representation, Protocols: []string{"VLESS"}},
			Now:          now,
			EncodeBase64: b64,
		})
	}, body, &objects, &dirPost, func() {
		t.Helper()
		rp, again, err := catalog.New(l.db, creator.fn).CreateWithBearer(ctx, catKey(101), req, initial)
		if err != nil || !again || rp != crc {
			t.Fatal("expected the original receipt on a bound replay")
		}
		balance("after bound replay", 17, 3)
		var ledgers int
		pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM fleet_accounting.ledger WHERE subscription_id = $1`, sub).Scan(&ledgers), "ledger count after replay")
		if ledgers != 1 {
			t.Fatal("a bound replay changed the ledger count")
		}
	})
	// The original raw path is refused by the same endpoint after the revoke.
	tlsPass(true)
	for _, b64 := range []bool{false, true} {
		list, config, stop := startDualFeedProcess(t, ctx, sub, sealKey, clock, b64, body(b64))
		list(http.StatusUnauthorized)
		config(http.StatusUnauthorized, "")
		stop()
	}
	t.Log("isolated reader: revoked credential refused on restart")
	t.Log("dual feed: shared revocation")
	balance("after bearer directory", 17, 3)
	stable("after the bearer directory pass")
	pinned("one free pool connection")

	// A wrong target and a withdrawn authorization are both refused before any
	// object access; restoring each serves again.
	fa.set(catalog.Scope{OwnerID: catOwnerA, TargetID: catTargetB}, nil)
	unavailable("wrong target")
	fa.set(scope, nil)
	served("target restored")
	fa.set(scope, errCatFeedAuth)
	unavailable("denied catalog")
	fa.set(scope, nil)
	served("authorization restored")

	// An independent manual reason is never removed by a matching positive catalog.
	x.j.authority.Entitlement.DisableReasons = []string{catFeedManual}
	forbidden("manual reason")
	x.j.authority.Entitlement.DisableReasons = nil
	served("manual reason removed")

	// Revocation, disable and retirement individually; each keeps revision 1.
	for _, tc := range []struct{ step, bad, good, table string }{
		{"revoked", `UPDATE fleet_core.subscription SET revoked = true WHERE id = $1`, `UPDATE fleet_core.subscription SET revoked = false WHERE id = $1`, "s"},
		{"disabled", `UPDATE fleet_core.subscription SET enabled = false WHERE id = $1`, `UPDATE fleet_core.subscription SET enabled = true WHERE id = $1`, "s"},
		{"retired", `UPDATE fleet_core.account SET state = 'RETIRED' WHERE id = $1`, `UPDATE fleet_core.account SET state = 'ACTIVE' WHERE id = $1`, "a"},
	} {
		id := sub
		if tc.table == "a" {
			id = crc.AccountID
		}
		exec("break "+tc.step, tc.bad, id)
		forbidden(tc.step)
		exec("restore "+tc.step, tc.good, id)
		served(tc.step + " restored")
	}

	// A positive active catalog whose revision differs from the owner's is stale.
	exec("advance revision", `UPDATE fleet_core.subscription SET revision = 2 WHERE id = $1`, sub)
	unavailable("stale entitlement revision")
	exec("restore revision", `UPDATE fleet_core.subscription SET revision = 1 WHERE id = $1`, sub)
	served("revision restored")

	// Isolated mismatches at 17, each restored before the next. No subscription
	// or ledger is inserted; only one synthetic same-owner account is, and it is
	// the only row removed afterwards.
	// a) A valid future catalog expiry while the receipt header stays null.
	exec("set catalog expiry", `UPDATE fleet_core.subscription SET expires_at_ns = 4102444800000000000::numeric WHERE id = $1`, sub)
	unavailable("catalog expiry differs from null header")
	exec("restore catalog expiry", `UPDATE fleet_core.subscription SET expires_at_ns = NULL WHERE id = $1`, sub)
	served("catalog expiry restored")

	// b) The subscription points at another active account of the same owner.
	const otherAccount = "00000000-0000-4000-8000-0000000c0a02"
	exec("insert synthetic account", `INSERT INTO fleet_core.account (id, owner_id, display_name, state, revision)
VALUES ($1, $2, 'fixture-other', 'ACTIVE', 1)`, otherAccount, catOwnerA)
	exec("move account", `UPDATE fleet_core.subscription SET account_id = $2 WHERE id = $1`, sub, otherAccount)
	unavailable("catalog account differs")
	exec("restore account", `UPDATE fleet_core.subscription SET account_id = $2 WHERE id = $1`, sub, crc.AccountID)
	exec("remove synthetic account", `DELETE FROM fleet_core.account WHERE id = $1 AND id <> $2`, otherAccount, crc.AccountID)
	served("catalog account restored")

	// c) Only the coverage epoch differs; refused before any object access.
	covEpoch = epoch + 1
	unavailable("coverage epoch differs")
	covEpoch = epoch
	served("coverage epoch restored")

	// d) The owner alone carries a pending duration the catalog does not have.
	x.j.authority.Entitlement.PendingDurationMs = "5"
	unavailable("owner-only pending duration")
	x.j.authority.Entitlement.PendingDurationMs = ""
	served("pending duration removed")

	// 19 is still the stored 17; only exhaustion at 20 refuses.
	apply(901, 2, 2)
	balance("at 19", 19, 1)
	floor = 2
	served("at 19")
	apply(901, 3, 1)
	apply(901, 3, 1) // exact replay
	balance("exhausted", 20, 0)
	floor = 3
	forbidden("exhausted")
	balance("unchanged after reads", 20, 0)

	// 6. Nothing changed: no unexpected authorization, published rows and the
	// synthetic entitlement are exactly as first recorded.
	if fa.unexpected() != 0 {
		t.Fatal("an authorization was requested for another action or subscription")
	}
	if !jsonDone || l.count(t) != 2 || l.usageRows(t) != 2 {
		t.Fatal("expected exactly two published rows and two usage rows")
	}
	stable("a published row")
	if poolCounts() != [3]int{2, 2, 2} || !slices.Equal(poolReadSealed(), sealed) || !slices.Equal(sealedByRf(jRef), jSealed) {
		t.Fatal("the sealed storage changed")
	}
	if x.j.authority.Entitlement.QuotaBytes != "20" || x.j.authority.Entitlement.ExpiresAt != nil ||
		!x.j.authority.Entitlement.Enabled || len(x.j.authority.Entitlement.DisableReasons) != 0 ||
		x.j.authority.Entitlement.EntitlementRevision != "1" {
		t.Fatal("the synthetic entitlement changed")
	}
	final, err := catalog.New(l.db, creator.fn).Get(ctx, sub)
	if err != nil || final.Receipt != crc || final.QuotaBytes != "20" || final.Revision != 1 || !final.Active || !final.Enabled || final.Revoked {
		t.Fatal("the catalog row was not restored")
	}
}
