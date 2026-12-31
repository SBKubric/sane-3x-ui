//go:build fleet_descriptor_handoff && fleet_publication_pg

// Run only through postgres.sh, in a disposable, socket-only PostgreSQL 17.5
// fixture. Every value here is synthetic. Failures print fixed step names only:
// never stored values, URLs, credentials or database error text.
package descriptorhandoff_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/migrations"
	_ "github.com/lib/pq"
)

// The DSN is fixed on purpose: no environment or flag can redirect the test.
const pgPubDSN = "host=/var/run/postgresql port=5432 dbname=fleet_publication_test user=postgres sslmode=disable connect_timeout=3"

const (
	pgPubAccount      = "cf000000-0000-4000-8000-000000000001"
	pgPubSubscription = "ce000000-0000-4000-8000-000000000002"
	pgPubBearer       = "43"
	pgPubBaseRevision = "9007199254740993"
	// Higher than every revision the journey ever serves, and never owner-receipted.
	pgPubHigherRevision = "9007199254749999"
	pgPubHigherObject   = "fixture-pg-higher-without-receipt"
)

// PostgreSQL client libraries read these; any of them present could redirect
// or alter the connection, so the test refuses to run.
var pgPubAmbient = []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE",
	"PGSERVICE", "PGSERVICEFILE", "PGSSLMODE", "PGSSLCERT", "PGSSLKEY", "PGSSLROOTCERT", "PGAPPNAME", "PGCONNECT_TIMEOUT",
	"PGOPTIONS", "PGTZ", "PGCLIENTENCODING", "PGDATESTYLE", "PGGEQO", "PGSYSCONFDIR", "PGLOCALEDIR", "PGKRBSRVNAME",
	"PGREQUIRESSL", "PGTARGETSESSIONATTRS"}

const pgPubUserSchemas = `n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname !~ '^pg_(toast|temp_)'`

const pgPubEmptyCheck = `SELECT
 (SELECT count(*) FROM pg_namespace n WHERE n.nspname NOT IN ('pg_catalog','information_schema','public') AND n.nspname !~ '^pg_(toast|temp_)') = 0
 AND (SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE ` + pgPubUserSchemas + `) = 0
 AND (SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE ` + pgPubUserSchemas + `) = 0
 AND (SELECT count(*) FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE ` + pgPubUserSchemas + `) = 0
 AND (SELECT count(*) FROM pg_extension WHERE extname <> 'plpgsql') = 0
 AND (SELECT count(*) FROM pg_event_trigger) = 0`

const pgPubInsert = `INSERT INTO fleet_feed.published_projection
(account_id, subscription_id, bearer_revision, representation, revision, object_id, protected_ref)
VALUES ($1, $2, $3, $4, $5, $6, $7)`

const pgPubProbe = `SELECT pg_backend_pid(), pg_current_snapshot()::text, now()::text,
current_setting('transaction_isolation'), current_setting('transaction_read_only')`

var errPGFixture = errors.New("fixture read failed")

// pgPubHigherA is a distinct synthetic payload: selecting the higher revision
// would be visible in the served list.
var pgPubHigherA = strings.Replace(clientA, "#Default", "#Higher", 1)

// pinnedRef returns a C0 (v4, RFC variant) opaque reference chosen from the
// fixture sequence only, independent of any scope, revision or object name.
func pinnedRef(n int) string { return fmt.Sprintf("c0f00000-0000-4000-8000-%012d", n) }

func pgMust(t *testing.T, err error, step string) {
	t.Helper()
	if err != nil {
		t.Fatal("fixture step failed: " + step)
	}
}

type pgTxProbe struct {
	who, snapshot, now, isolation, readOnly string
	pid                                     int
}

type pgLab struct {
	ctx        context.Context
	db         *sql.DB
	pins       map[handoff.PublicationKey]string // independently pinned protected refs
	secrets    []string
	rows, seq  int
	baseDone   bool
	higherDone bool
	loads      int
	probes     []pgTxProbe
	lastNow    string
}

func newPGLab(t *testing.T, ctx context.Context) *pgLab {
	t.Helper()
	if os.Getenv("FLEET_PUBLICATION_TEST_PG") != "yes" {
		t.Fatal("isolated PG fixture required")
	}
	for _, name := range pgPubAmbient {
		if _, set := os.LookupEnv(name); set {
			t.Fatal("ambient PostgreSQL configuration is not allowed")
		}
	}
	if !filepath.IsAbs(os.Getenv("HANDOFF_CONTRACTS_V1")) {
		t.Fatal("an absolute contract fixture root is required")
	}
	if !pgBounded(ctx) {
		t.Fatal("test context must be bounded")
	}
	db, err := sql.Open("postgres", pgPubDSN)
	pgMust(t, err, "open")
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(2)

	var ok bool
	pgMust(t, db.QueryRowContext(ctx, `SELECT current_setting('server_version_num') = '170005'
 AND inet_server_addr() IS NULL AND current_setting('listen_addresses') = ''
 AND current_database() = 'fleet_publication_test' AND current_user = 'postgres' AND session_user = 'postgres'
 AND current_setting('transaction_read_only') = 'off'`).Scan(&ok), "fixture identity")
	if !ok {
		t.Fatal("unexpected DB fixture")
	}
	pgMust(t, db.QueryRowContext(ctx, pgPubEmptyCheck).Scan(&ok), "emptiness")
	if !ok {
		t.Fatal("refusing a nonempty database")
	}

	// First write: the registered migrations, exactly once.
	script, err := migrations.RegisteredBootstrapSQL()
	pgMust(t, err, "bootstrap script")
	_, err = db.ExecContext(ctx, script)
	pgMust(t, err, "bootstrap")

	l := &pgLab{ctx: ctx, db: db, pins: make(map[handoff.PublicationKey]string)}
	if l.count(t) != 0 {
		t.Fatal("publication index must start empty")
	}
	return l
}

func pgBounded(ctx context.Context) bool {
	d, ok := ctx.Deadline()
	return ok && ctx.Err() == nil && time.Until(d) <= 5*time.Minute
}

func (l *pgLab) count(t *testing.T) int {
	t.Helper()
	var n int
	pgMust(t, l.db.QueryRowContext(l.ctx, `SELECT count(*) FROM fleet_feed.published_projection`).Scan(&n), "count")
	return n
}

// insert adds one immutable index row. Rows are never changed afterwards.
func (l *pgLab) insert(t *testing.T, s delivery.ReadKey, revision, object, ref string) {
	t.Helper()
	_, err := l.db.ExecContext(l.ctx, pgPubInsert, s.AccountID, s.SubscriptionID, s.BearerRevision, s.Representation, revision, object, ref)
	pgMust(t, err, "insert")
	l.rows++
	l.secrets = append(l.secrets, ref, object)
}

// stage publishes a new acknowledged object in the synthetic owner and
// protected stores (but not in the PostgreSQL index) and returns its key.
func (l *pgLab) stage(m *managedJourney, states [2]string, texts map[string]string, missing ...string) (handoff.PublicationKey, int) {
	l.seq++
	rev := strconv.FormatUint(9007199254740993+uint64(l.seq), 10)
	obj := fmt.Sprintf("fixture-pg-object-%03d", l.seq)
	m.publish(rev, obj, states, texts, missing...)
	// Scan failures for the staged object and its expected opaque ref even when
	// no index row is ever written for them.
	l.secrets = append(l.secrets, obj, pinnedRef(l.seq))
	return handoff.PublicationKey{Scope: m.x.owner.scope, Revision: rev, ObjectID: obj}, l.seq
}

// index records the matching row with the pinned ref and pins the same ref in
// the protected store.
func (l *pgLab) index(t *testing.T, pk handoff.PublicationKey, n int) {
	t.Helper()
	l.insert(t, pk.Scope, pk.Revision, pk.ObjectID, pinnedRef(n))
	l.pins[pk] = pinnedRef(n)
}

func (l *pgLab) journey(t *testing.T) (*managedJourney, [2]http.Handler) {
	t.Helper()
	m := newManagedJourney(t)
	x := m.x
	want := delivery.ReadKey{AccountID: pgPubAccount, SubscriptionID: pgPubSubscription, BearerRevision: pgPubBearer, Representation: representation}
	if x.owner.scope != want || x.pub.Revision != pgPubBaseRevision || x.pub.ObjectID != confirmedObject {
		t.Fatal("unexpected fixture identifiers")
	}
	if !l.baseDone {
		l.insert(t, x.owner.scope, x.pub.Revision, x.pub.ObjectID, pinnedRef(0))
		l.pins[x.pub] = pinnedRef(0)
		l.baseDone = true
	}
	// A higher revision exists in the index and in the protected store, with
	// distinct bytes, but no owner receipt ever points at it.
	hk := handoff.PublicationKey{Scope: x.owner.scope, Revision: pgPubHigherRevision, ObjectID: pgPubHigherObject}
	if !l.higherDone {
		l.insert(t, hk.Scope, hk.Revision, hk.ObjectID, pinnedRef(900))
		l.pins[hk] = pinnedRef(900)
		l.higherDone = true
	}
	s := x.publications.records[x.pub].Snapshot
	s.Revision = hk.Revision
	s.Entries = slices.Clone(s.Entries)
	x.publications.records[hk] = handoff.Publication{Key: hk, Snapshot: s}
	for i, label := range []string{"A", "B"} {
		fk := x.provisioned(hk, label)
		x.fragments.records[fk] = handoff.Fragment{Key: fk, ClientEntry: []string{pgPubHigherA, managedClientB2}[i]}
	}
	return m, [2]http.Handler{l.handler(m, false), l.handler(m, true)}
}

func (l *pgLab) handler(m *managedJourney, b64 bool) http.Handler {
	x := m.x
	load := pgread.New(l.db, l.owner(m), l.object(m))
	return handoff.NewManaged(handoff.ManagedConfig{
		Authenticator: managedAuth{m},
		Load: func(ctx context.Context, key delivery.ReadKey) (handoff.Records, error) {
			l.loads++
			return load(ctx, key)
		},
		Query:        feed.Query{Representation: representation, Protocols: []string{"VLESS"}},
		Now:          func() time.Time { return x.j.authority.Context.Now },
		EncodeBase64: b64,
	})
}

func (l *pgLab) probe(ctx context.Context, tx *sql.Tx, who string) error {
	if !pgBounded(ctx) {
		return errPGFixture
	}
	p := pgTxProbe{who: who}
	if err := tx.QueryRowContext(ctx, pgPubProbe).Scan(&p.pid, &p.snapshot, &p.now, &p.isolation, &p.readOnly); err != nil {
		return errPGFixture
	}
	l.probes = append(l.probes, p)
	return nil
}

// owner is the synthetic current-owner authority. It reads the journey's own
// authority state and returns owned copies; it never builds a result from key.
func (l *pgLab) owner(m *managedJourney) pgread.OwnerReader {
	return func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (handoff.OwnerView, error) {
		if err := l.probe(ctx, tx, "owner"); err != nil {
			return handoff.OwnerView{}, err
		}
		x := m.x
		if key != x.owner.scope || x.j.authority.Receipt == nil {
			return handoff.OwnerView{}, errPGFixture
		}
		a := x.j.authority
		rc := *a.Receipt
		a.Receipt = &rc
		a.Profiles = maps.Clone(a.Profiles)
		a.Bindings = maps.Clone(a.Bindings)
		return handoff.OwnerView{Authority: a, ObjectID: x.owner.objectID}, nil
	}
}

// object is the synthetic protected store. The returned ref, publication and
// fragment keys are the stored ones; the arguments are used only to find them.
func (l *pgLab) object(m *managedJourney) pgread.ObjectReader {
	return func(ctx context.Context, tx *sql.Tx, pk handoff.PublicationKey, _ string) (pgread.Protected, error) {
		if err := l.probe(ctx, tx, "object"); err != nil {
			return pgread.Protected{}, err
		}
		x := m.x
		pub, found := x.publications.records[pk]
		ref, pinned := l.pins[pk]
		if !found || !pinned {
			return pgread.Protected{}, errPGFixture
		}
		var frags []handoff.Fragment
		for _, f := range x.fragments.records {
			if f.Key.Publication == pk {
				frags = append(frags, f)
			}
		}
		slices.SortFunc(frags, func(a, b handoff.Fragment) int { return strings.Compare(a.Key.RuntimeDigest, b.Key.RuntimeDigest) })
		return pgread.Protected{Ref: ref, Publication: pub, Fragments: frags, Missing: slices.Clone(m.missing)}, nil
	}
}

func (l *pgLab) get(m *managedJourney, h http.Handler) *httptest.ResponseRecorder {
	m.authPaths, l.loads, l.probes = nil, 0, nil
	ctx, cancel := context.WithTimeout(l.ctx, 20*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, managedTarget, nil)
	req.Header.Set("Authorization", syntheticBearer)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// wantProbes: both callbacks (when the object callback ran) saw one and the
// same repeatable-read, read-only transaction, and a new request got a new one.
func (l *pgLab) wantProbes(t *testing.T, object bool) {
	t.Helper()
	want := 1
	if object {
		want = 2
	}
	if len(l.probes) != want || l.probes[0].who != "owner" || (object && l.probes[1].who != "object") {
		t.Fatalf("want %d transaction probes, got %d", want, len(l.probes))
	}
	first := l.probes[0]
	for _, p := range l.probes {
		if p.isolation != "repeatable read" || p.readOnly != "on" {
			t.Fatal("the read transaction must be repeatable read and read-only")
		}
		if p.pid != first.pid || p.snapshot != first.snapshot || p.now != first.now {
			t.Fatal("owner and protected callbacks did not share one transaction")
		}
	}
	if first.now == l.lastNow {
		t.Fatal("a request reused an earlier transaction")
	}
	l.lastNow = first.now
}

func (l *pgLab) wantServed(t *testing.T, m *managedJourney, h http.Handler, b64 bool, lines ...string) {
	t.Helper()
	body := strings.Join(lines, "\n") + "\n"
	if b64 {
		body = base64.StdEncoding.EncodeToString([]byte(body))
	}
	rec := l.get(m, h)
	wantVLESS(t, rec, body)
	if l.loads != 1 || !slices.Equal(m.authPaths, []string{managedTarget, managedTarget}) {
		t.Fatalf("want one load and two authentications of the original path, got %d loads, %d auth calls", l.loads, len(m.authPaths))
	}
	l.wantProbes(t, true)
}

func (l *pgLab) noStoredIn(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	all := rec.Body.String()
	for k, v := range rec.Header() {
		all += k + strings.Join(v, "")
	}
	for _, s := range append(slices.Clone(l.secrets), pgPubAccount, pgPubSubscription, "fleet_feed", "fleet_publication_test", "/var/run") {
		if strings.Contains(all, s) {
			t.Fatal("a stored or database value reached a failure response")
		}
	}
}

func (l *pgLab) wantFailure(t *testing.T, m *managedJourney, hs [2]http.Handler, object bool, codes ...string) {
	t.Helper()
	for _, h := range hs {
		rec := l.get(m, h)
		wantSafeFailure(t, rec, codes...)
		noProtectedIn(t, rec)
		l.noStoredIn(t, rec)
		if l.loads != 1 {
			t.Fatalf("want exactly one load, got %d", l.loads)
		}
		l.wantProbes(t, object)
	}
}

func TestPublicationPostgresJourney(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	l := newPGLab(t, ctx)

	t.Run("served_from_postgres_index", func(t *testing.T) {
		logs := captureLogs(t)
		m, hs := l.journey(t)
		each := func(lines ...string) {
			t.Helper()
			for i, b64 := range []bool{false, true} {
				l.wantServed(t, m, hs[i], b64, lines...)
			}
		}
		// Exact A+B at the base revision, with a higher indexed row ignored.
		each(clientA, clientB)

		// B unavailable in the next acknowledged publication: A alone.
		pk, n := l.stage(m, [2]string{"", "UNAVAILABLE"}, nil)
		l.index(t, pk, n)
		each(clientA)

		// Fresh read across a revision change: both again, fresh B bytes.
		pk, n = l.stage(m, [2]string{}, map[string]string{"B": managedClientB2})
		l.index(t, pk, n)
		each(clientA, managedClientB2)

		// Explicit confirmed local B miss: A only, no substitution.
		pk, n = l.stage(m, [2]string{}, nil, "B")
		l.index(t, pk, n)
		each(clientA)

		// A absent, B healthy.
		pk, n = l.stage(m, [2]string{"UNKNOWN", ""}, nil)
		l.index(t, pk, n)
		each(clientB)

		// Both confirmed misses: the existing 503 and no aggregate.
		pk, n = l.stage(m, [2]string{}, nil, "A", "B")
		l.index(t, pk, n)
		for _, h := range hs {
			rec := l.get(m, h)
			wantUnavailable(t, rec, "UNAVAILABLE")
			noProtectedIn(t, rec)
			l.noStoredIn(t, rec)
			if l.loads != 1 {
				t.Fatalf("want one load for the all-missing request, got %d", l.loads)
			}
			l.wantProbes(t, true)
		}

		// Back to the base revision through the owner receipt alone: the old
		// immutable object is still read exactly, never "the latest" row.
		m2, hs2 := l.journey(t)
		for i, b64 := range []bool{false, true} {
			l.wantServed(t, m2, hs2[i], b64, clientA, clientB)
		}
		logs()
	})

	t.Run("failures_are_whole_request_and_leave_no_aggregate", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			object bool // the protected callback is reached
			codes  []string
			setup  func(*testing.T, *managedJourney) // owner receipt moves to a staged revision first
		}{
			{"no_indexed_row_despite_higher_and_foreign_rows", false, []string{"UNTRUSTED_SNAPSHOT"}, func(t *testing.T, m *managedJourney) {
				pk, n := l.stage(m, [2]string{}, nil)
				l.pins[pk] = pinnedRef(n)
				foreignBearer, foreignRepr := pk.Scope, pk.Scope
				foreignBearer.BearerRevision = "44"
				foreignRepr.Representation = "fixture-other-representation"
				l.insert(t, foreignBearer, pk.Revision, fmt.Sprintf("fixture-pg-foreign-bearer-%03d", n), pinnedRef(n+300))
				l.insert(t, foreignRepr, pk.Revision, fmt.Sprintf("fixture-pg-foreign-repr-%03d", n), pinnedRef(n+600))
			}},
			{"stored_ref_differs_from_pinned_ref", true, []string{"UNTRUSTED_SNAPSHOT"}, func(t *testing.T, m *managedJourney) {
				pk, n := l.stage(m, [2]string{}, nil)
				l.insert(t, pk.Scope, pk.Revision, pk.ObjectID, pinnedRef(n))
				l.pins[pk] = pinnedRef(n + 700)
			}},
			{"stored_object_differs_from_owner_object", false, []string{"UNTRUSTED_SNAPSHOT"}, func(t *testing.T, m *managedJourney) {
				pk, n := l.stage(m, [2]string{}, nil)
				l.insert(t, pk.Scope, pk.Revision, fmt.Sprintf("fixture-pg-other-object-%03d", n), pinnedRef(n))
				l.pins[pk] = pinnedRef(n)
			}},
			{"unconfirmed_miss_of_B", true, []string{"UNAVAILABLE"}, func(t *testing.T, m *managedJourney) {
				pk, n := l.stage(m, [2]string{}, nil)
				l.index(t, pk, n)
				delete(m.x.fragments.records, m.x.provisioned(pk, "B"))
			}},
			{"unconfirmed_miss_of_A", true, []string{"UNAVAILABLE"}, func(t *testing.T, m *managedJourney) {
				pk, n := l.stage(m, [2]string{}, nil)
				l.index(t, pk, n)
				delete(m.x.fragments.records, m.x.provisioned(pk, "A"))
			}},
			{"miss_confirmed_for_wrong_outcome", true, []string{"UNAVAILABLE"}, func(t *testing.T, m *managedJourney) {
				pk, n := l.stage(m, [2]string{}, nil)
				l.index(t, pk, n)
				b := m.x.provisioned(pk, "B")
				delete(m.x.fragments.records, b)
				b.RuntimeDigest = "another-outcome"
				m.missing = []handoff.FragmentKey{b}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				logs := captureLogs(t)
				m, hs := l.journey(t)
				tc.setup(t, m)
				l.wantFailure(t, m, hs, tc.object, tc.codes...)
				logs()
			})
		}
	})

	// Rows were only ever inserted by this test; nothing was changed or removed.
	if got := l.count(t); got != l.rows {
		t.Fatalf("index row count %d, want %d", got, l.rows)
	}
	t.Log("PG17.5 socket-only fixture; pgread.New -> handoff.NewManaged; one repeatable-read read-only transaction per request")
}
