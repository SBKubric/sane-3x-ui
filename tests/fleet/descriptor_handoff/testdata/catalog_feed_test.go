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
	"net/http"
	"net/http/httptest"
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

func TestCatalogFeed(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	l := newCatalogFeedLab(t, ctx)

	// 1. The finite-20 subscription is created by the catalog itself: the catalog
	// opens the one epoch-1 ledger, so no ledger is ever opened here.
	scope := catalog.Scope{OwnerID: catOwnerA, TargetID: catTargetA}
	creator := &catAuth{scope: scope}
	crc, replayed, err := catalog.New(l.db, creator.fn).Create(ctx, catKey(101), catalog.Request{DisplayName: "fixture", QuotaBytes: "20"})
	if err != nil || replayed || !catUUID.MatchString(crc.AccountID) || !catUUID.MatchString(crc.SubscriptionID) ||
		!catUUID.MatchString(crc.OperationID) || crc.AccountID == crc.SubscriptionID {
		t.Fatal("fixture step failed: catalog create")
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
	pgMust(t, pgread.RecordUsage(ctx, l.db, proof, ref), "record usage")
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
	if !slices.Equal(l.stored(t, pk), storedBefore) || l.count(t) != 1 || l.usageRows(t) != 1 {
		t.Fatal("a published row changed")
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
