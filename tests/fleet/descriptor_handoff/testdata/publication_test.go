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
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgpublish"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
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
	return freshPGLab(t, ctx, "fleet_publication_test")
}

func newFiniteLab(t *testing.T, ctx context.Context) *pgLab {
	t.Helper()
	return freshPGLab(t, ctx, "fleet_finite_test")
}

func newCatalogLab(t *testing.T, ctx context.Context) *pgLab {
	t.Helper()
	return freshPGLab(t, ctx, "fleet_catalog_test")
}

func newCatalogFeedLab(t *testing.T, ctx context.Context) *pgLab {
	t.Helper()
	return freshPGLab(t, ctx, "fleet_catalog_feed_test")
}

// Only the fixed disposable databases created by postgres.sh are allowed.
func freshPGLab(t *testing.T, ctx context.Context, expectedDB string) *pgLab {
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
	switch expectedDB {
	case "fleet_publication_test", "fleet_finite_test", "fleet_catalog_test", "fleet_catalog_feed_test":
	default:
		t.Fatal("unrecognized disposable database")
	}
	dsn := strings.Replace(pgPubDSN, "dbname=fleet_publication_test ", "dbname="+expectedDB+" ", 1)
	db, err := sql.Open("postgres", dsn)
	pgMust(t, err, "open")
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(2)

	var ok bool
	pgMust(t, db.QueryRowContext(ctx, `SELECT current_setting('server_version_num') = '170005'
 AND inet_server_addr() IS NULL AND current_setting('listen_addresses') = ''
 AND current_database() = $1 AND current_user = 'postgres' AND session_user = 'postgres'
 AND current_setting('transaction_read_only') = 'off'`, expectedDB).Scan(&ok), "fixture identity")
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

// record writes one row through the production writer, then proves an exact
// replay succeeds without adding a row.
func (l *pgLab) record(t *testing.T, pk handoff.PublicationKey, ref string) {
	t.Helper()
	pgMust(t, pgpublish.Record(l.ctx, l.db, pk, ref), "record")
	l.rows++
	l.secrets = append(l.secrets, ref, pk.ObjectID)
	before := l.count(t)
	pgMust(t, pgpublish.Record(l.ctx, l.db, pk, ref), "replay")
	if l.count(t) != before {
		t.Fatal("an exact replay changed the row count")
	}
}

// index records the matching row with the pinned ref and pins the same ref in
// the protected store.
func (l *pgLab) index(t *testing.T, pk handoff.PublicationKey, n int) {
	t.Helper()
	l.record(t, pk, pinnedRef(n))
	l.pins[pk] = pinnedRef(n)
}

// stored returns the seven stored fields of one primary-key row, or nil.
func (l *pgLab) stored(t *testing.T, pk handoff.PublicationKey) []string {
	t.Helper()
	s := pk.Scope
	var r [7]string
	err := l.db.QueryRowContext(l.ctx, `SELECT account_id::text, subscription_id::text, bearer_revision, representation, revision, object_id, protected_ref::text
FROM fleet_feed.published_projection
WHERE account_id = $1 AND subscription_id = $2 AND bearer_revision = $3 AND representation = $4 AND revision = $5`,
		s.AccountID, s.SubscriptionID, s.BearerRevision, s.Representation, pk.Revision).
		Scan(&r[0], &r[1], &r[2], &r[3], &r[4], &r[5], &r[6])
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	pgMust(t, err, "stored row")
	return r[:]
}

// usageRows counts all stored usage rows.
func (l *pgLab) usageRows(t *testing.T) int {
	t.Helper()
	var n int
	pgMust(t, l.db.QueryRowContext(l.ctx, `SELECT count(*) FROM fleet_feed.published_usage`).Scan(&n), "usage count")
	return n
}

// usageRow returns the complete stored usage row of one ref as JSON text.
func (l *pgLab) usageRow(t *testing.T, ref string) (string, bool) {
	t.Helper()
	var s string
	err := l.db.QueryRowContext(l.ctx, `SELECT to_jsonb(u)::text FROM fleet_feed.published_usage u WHERE protected_ref = $1`, ref).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	pgMust(t, err, "usage row")
	return s, true
}

// wantStoredUsage checks the stored exact receipt times, numbers and roster.
func (l *pgLab) wantStoredUsage(t *testing.T, ref string, rc feed.Receipt, epoch uint64) {
	t.Helper()
	var (
		e, up, down, obs, roster int64
		wm, asOf, until          string
		expires                  sql.NullString
	)
	pgMust(t, l.db.QueryRowContext(l.ctx, `SELECT epoch, authority_watermark, as_of_ns::text, valid_until_ns::text, expires_at_ns::text,
up_bytes, down_bytes, observed_at_ns, jsonb_array_length(reporters)
FROM fleet_feed.published_usage WHERE protected_ref = $1`, ref).Scan(&e, &wm, &asOf, &until, &expires, &up, &down, &obs, &roster), "stored usage")
	ns := func(v time.Time) string { return strconv.FormatInt(v.UnixNano(), 10) }
	if uint64(e) != epoch || wm != rc.AuthorityWatermark || asOf != ns(rc.AsOf) || until != ns(rc.ValidUntil) ||
		up != 0 || down != 17 || obs != rc.Header.Usage.ObservedAt.UnixNano() || roster != 2 ||
		expires.Valid != (rc.Header.ExpiresAt != nil) || (expires.Valid && expires.String != ns(*rc.Header.ExpiresAt)) {
		t.Fatal("the stored usage differs from the confirmed receipt")
	}
}

// recordConflicts: a conflicting write is refused with the one fixed error and
// leaves the stored row and the row count untouched.
func (l *pgLab) recordConflicts(t *testing.T) {
	t.Helper()
	scope := delivery.ReadKey{AccountID: "cf000000-0000-4000-8000-0000000000a1", SubscriptionID: pgPubSubscription, BearerRevision: pgPubBearer, Representation: representation}
	otherScope := scope
	otherScope.SubscriptionID = "ce000000-0000-4000-8000-0000000000a2"
	key := handoff.PublicationKey{Scope: scope, Revision: "18446744073709551617", ObjectID: "fixture-pg-record-001"}
	ref := pinnedRef(1001)
	l.record(t, key, ref)
	want := slices.Clone(l.stored(t, key))
	if len(want) != 7 || want[4] != key.Revision || want[5] != key.ObjectID || want[6] != ref {
		t.Fatal("the recorded row is not the one written")
	}
	next := key
	next.Revision = "18446744073709551618"
	foreign := handoff.PublicationKey{Scope: otherScope, Revision: key.Revision, ObjectID: key.ObjectID}
	for _, tc := range []struct {
		name string
		key  handoff.PublicationKey
		ref  string
	}{
		{"same_key_differing_ref", key, pinnedRef(1003)},
		{"same_key_differing_object", handoff.PublicationKey{Scope: scope, Revision: key.Revision, ObjectID: "fixture-pg-record-other"}, ref},
		{"same_key_differing_object_and_ref", handoff.PublicationKey{Scope: scope, Revision: key.Revision, ObjectID: "fixture-pg-record-other"}, pinnedRef(1003)},
		{"object_reused_at_another_revision", handoff.PublicationKey{Scope: scope, Revision: next.Revision, ObjectID: key.ObjectID}, pinnedRef(1004)},
		{"object_reused_in_another_scope", foreign, pinnedRef(1005)},
		{"ref_reused_at_another_revision", handoff.PublicationKey{Scope: scope, Revision: next.Revision, ObjectID: "fixture-pg-record-fresh"}, ref},
		{"ref_reused_in_another_scope", handoff.PublicationKey{Scope: otherScope, Revision: key.Revision, ObjectID: "fixture-pg-record-fresh"}, ref},
	} {
		before := l.count(t)
		if err := pgpublish.Record(l.ctx, l.db, tc.key, tc.ref); err != feed.ErrUntrustedSnapshot {
			t.Fatal("a conflicting write was not refused with the fixed error: " + tc.name)
		}
		if l.count(t) != before || !slices.Equal(l.stored(t, key), want) {
			t.Fatal("a refused write changed the index: " + tc.name)
		}
		// The primary key is Scope + Revision: ObjectID is not part of it.
		if (tc.key.Scope != key.Scope || tc.key.Revision != key.Revision) && l.stored(t, tc.key) != nil {
			t.Fatal("a refused write left a row: " + tc.name)
		}
	}
	pgMust(t, pgpublish.Record(l.ctx, l.db, key, ref), "exact replay")
	if !slices.Equal(l.stored(t, key), want) {
		t.Fatal("an exact replay changed the stored row")
	}
}

type pgCall struct {
	key handoff.PublicationKey
	ref string
}

// contend runs two Record calls at once. Both are held at their INSERT by a
// table lock (observed in pg_locks) and then released together. The returned
// errors are indexed like calls.
func (l *pgLab) contend(t *testing.T, calls [2]pgCall) [2]error {
	t.Helper()
	ctx, cancel := context.WithTimeout(l.ctx, 30*time.Second)
	// Deferred in this order so that, on every exit, the lock is released, the
	// writers are cancelled and joined, and the pool size is restored.
	defer l.db.SetMaxOpenConns(2)
	l.db.SetMaxOpenConns(4) // lock holder + two writers + observer
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	for _, c := range calls {
		l.secrets = append(l.secrets, c.ref, c.key.ObjectID)
	}

	lock, err := l.db.BeginTx(ctx, nil)
	pgMust(t, err, "lock transaction")
	defer func() { _ = lock.Rollback() }()
	_, err = lock.ExecContext(ctx, `LOCK TABLE fleet_feed.published_projection IN SHARE MODE`)
	pgMust(t, err, "table lock")

	type result struct {
		i   int
		err error
	}
	results := make(chan result, 2)
	for i, c := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- result{i, pgpublish.Record(ctx, l.db, c.key, c.ref)}
		}()
	}

	const blocked = `SELECT count(*) FROM pg_locks WHERE locktype = 'relation'
 AND relation = 'fleet_feed.published_projection'::regclass AND mode = 'RowExclusiveLock' AND NOT granted`
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		var n int
		pgMust(t, l.db.QueryRowContext(ctx, blocked).Scan(&n), "observe blocked writers")
		if n > 2 {
			t.Fatal("more blocked writers than started")
		}
		if n == 2 {
			break
		}
		select {
		case <-results:
			t.Fatal("a writer finished while the table was locked")
		case <-ctx.Done():
			t.Fatal("the writers never blocked on their INSERT")
		case <-tick.C:
		}
	}
	select {
	case <-results:
		t.Fatal("a writer finished while the table was locked")
	default:
	}
	for _, c := range calls {
		if l.stored(t, c.key) != nil {
			t.Fatal("a row appeared while the table was locked")
		}
	}

	pgMust(t, lock.Rollback(), "unlock")
	var errs [2]error
	for range 2 {
		select {
		case r := <-results:
			errs[r.i] = r.err
		case <-ctx.Done():
			t.Fatal("the contending writers did not finish")
		}
	}
	return errs
}

// wantRow requires the stored row of c's primary key to be exactly c's values.
func (l *pgLab) wantRow(t *testing.T, c pgCall) {
	t.Helper()
	row := l.stored(t, c.key)
	s := c.key.Scope
	want := []string{s.AccountID, s.SubscriptionID, s.BearerRevision, s.Representation, c.key.Revision, c.key.ObjectID, c.ref}
	if !slices.Equal(row, want) {
		t.Fatal("the stored row is not the one written")
	}
}

// recordContention: identical writers of one fresh key both succeed with one
// row; conflicting writers of one fresh primary key (different object and ref)
// yield exactly one success, one refusal, and the winner's own row.
func (l *pgLab) recordContention(t *testing.T) {
	t.Helper()
	scope := delivery.ReadKey{AccountID: "cf000000-0000-4000-8000-0000000000b1", SubscriptionID: pgPubSubscription, BearerRevision: pgPubBearer, Representation: representation}
	same := pgCall{handoff.PublicationKey{Scope: scope, Revision: "18446744073709551619", ObjectID: "fixture-pg-record-race"}, pinnedRef(1002)}
	before := l.count(t)
	for _, err := range l.contend(t, [2]pgCall{same, same}) {
		pgMust(t, err, "contending record")
	}
	l.rows++
	if l.count(t) != before+1 {
		t.Fatal("identical contention did not add exactly one row")
	}
	l.wantRow(t, same)
	pgMust(t, pgpublish.Record(l.ctx, l.db, same.key, same.ref), "replay after contention")

	scope.AccountID = "cf000000-0000-4000-8000-0000000000b2"
	const revision = "18446744073709551620"
	calls := [2]pgCall{
		{handoff.PublicationKey{Scope: scope, Revision: revision, ObjectID: "fixture-pg-record-race-x"}, pinnedRef(1006)},
		{handoff.PublicationKey{Scope: scope, Revision: revision, ObjectID: "fixture-pg-record-race-y"}, pinnedRef(1007)},
	}
	before = l.count(t)
	errs := l.contend(t, calls)
	win := -1
	for i, err := range errs {
		switch {
		case err == nil && win < 0:
			win = i
		case err == feed.ErrUntrustedSnapshot && i != win:
		default:
			t.Fatal("conflicting contention must yield one success and one refusal")
		}
	}
	if win < 0 || errs[1-win] != feed.ErrUntrustedSnapshot {
		t.Fatal("conflicting contention must yield one success and one refusal")
	}
	l.rows++
	l.wantRow(t, calls[win])
	if err := pgpublish.Record(l.ctx, l.db, calls[1-win].key, calls[1-win].ref); err != feed.ErrUntrustedSnapshot {
		t.Fatal("the losing writer's replay was not refused")
	}
	l.wantRow(t, calls[win])
	if l.count(t) != before+1 {
		t.Fatal("conflicting contention did not add exactly one row")
	}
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
		l.record(t, x.pub, pinnedRef(0))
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
	for _, s := range append(slices.Clone(l.secrets), pgPubAccount, pgPubSubscription, "fleet_feed", "fleet_publication_test", "fleet_finite_test", "fleet_catalog_test", "fleet_catalog_feed_test", "/var/run") {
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

// coveredFeed serves the saved 0/17 publication through the production
// pgread.ConfirmUsage and pgread.CoveredOwner, with real PostgreSQL ledgers.
func (l *pgLab) coveredFeed(t *testing.T) {
	ctx := l.ctx
	m, _ := l.journey(t)
	x := m.x
	rc := *x.j.authority.Receipt // independently held base receipt, by value
	if rc.Header.Usage.UpBytes != "0" || rc.Header.Usage.DownBytes != "17" || rc.Header.Usage.Reason != "" {
		t.Fatal("unexpected base receipt usage")
	}
	const epoch = 11
	at := time.Date(2026, time.December, 24, 11, 0, 0, 0, time.UTC)
	if !rc.Header.Usage.ObservedAt.Equal(at) {
		t.Fatal("unexpected base receipt fixture timestamp")
	}
	store := pgstore.New(l.db)
	stream := func(n int) accounting.Issuer {
		return accounting.Issuer{Chain: usageID(1, n), Node: usageID(2, n), Assignment: usageID(3, n), Generation: 1, Incarnation: usageID(4, n)}
	}
	apply := func(n int, down uint64, when time.Time) {
		t.Helper()
		is := stream(n)
		b := pgstore.UsageBinding{Subscription: pgPubSubscription, Epochs: []uint64{epoch}, UnlimitedEpochs: []uint64{epoch}}
		e := accounting.Event{Subscription: pgPubSubscription, Epoch: epoch, Down: down, ObservedAt: when, LocalCredential: "fixture-covered-local", Seq: 1}
		ack, err := store.ApplyUsage(ctx, pgstore.UsageScope{Issuer: is, Bindings: map[string]pgstore.UsageBinding{"fixture-covered-local": b}},
			accounting.Batch{Incarnation: is.Incarnation, FirstSeq: 1, Events: []accounting.Event{e}})
		if err != nil || ack != 1 {
			t.Fatal("fixture step failed: apply covered usage")
		}
	}
	rep := func(n int, minAck uint64) pgusage.Reporter {
		is := stream(n)
		return pgusage.Reporter{Chain: is.Chain, Incarnation: is.Incarnation, Node: is.Node, Assignment: is.Assignment, Generation: is.Generation, MinAck: minAck}
	}
	cover := func(rs ...pgusage.Reporter) pgusage.Coverage {
		return pgusage.Coverage{Subscription: pgPubSubscription, Epoch: epoch, VerifiedAt: rc.AsOf, ValidUntil: rc.ValidUntil.Add(time.Hour), Reporters: rs}
	}
	begin := func() *sql.Tx {
		t.Helper()
		tx, err := l.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		pgMust(t, err, "begin covered transaction")
		return tx
	}
	confirm := func(c pgusage.Coverage, r feed.Receipt) (pgread.UsageProof, error) {
		t.Helper()
		tx := begin()
		defer func() { _ = tx.Rollback() }()
		return pgread.ConfirmUsage(ctx, tx, x.pub, &r, c)
	}
	refuseProof := func(step string, p pgread.UsageProof, err error) {
		t.Helper()
		if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(p, pgread.UsageProof{}) {
			t.Fatal("expected a fixed proof refusal: " + step)
		}
	}

	pgMust(t, store.OpenUnlimited(ctx, pgPubSubscription, epoch, 0), "open covered epoch")
	apply(601, 7, at.Add(-time.Minute))
	p, err := confirm(cover(rep(601, 1), rep(602, 1)), rc)
	refuseProof("stream 602 not yet written", p, err)
	apply(602, 10, at)
	proof, err := confirm(cover(rep(601, 1), rep(602, 1)), rc)
	pgMust(t, err, "confirm usage")

	// The trusted source: current owner from the journey, the saved proof, and an
	// independently set roster; owner and handler share one trusted clock.
	roster := []pgusage.Reporter{rep(601, 1), rep(602, 1)}
	clock := x.j.authority.Context.Now
	coverUntil := rc.ValidUntil.Add(time.Hour)
	source := func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (handoff.OwnerView, pgread.UsageProof, pgusage.Coverage, error) {
		v, err := l.owner(m)(ctx, tx, key)
		if err != nil {
			return handoff.OwnerView{}, pgread.UsageProof{}, pgusage.Coverage{}, err
		}
		c := cover(slices.Clone(roster)...)
		c.ValidUntil = coverUntil
		return v, proof, c, nil
	}
	objects := 0
	protected := l.object(m)
	counted := func(ctx context.Context, tx *sql.Tx, pk handoff.PublicationKey, s string) (pgread.Protected, error) {
		objects++
		return protected(ctx, tx, pk, s)
	}
	now := func() time.Time { return clock } // one injected clock for owner and handler
	var hs [2]http.Handler
	for i, b64 := range []bool{false, true} {
		load := pgread.New(l.db, pgread.CoveredOwner(source, now), counted)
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
	served := func(step string) {
		t.Helper()
		for i, b64 := range []bool{false, true} {
			objects = 0
			l.wantServed(t, m, hs[i], b64, clientA, clientB) // exact saved header and body
			if objects != 1 {
				t.Fatal("expected exactly one object read: " + step)
			}
		}
	}
	refused := func(step string) {
		t.Helper()
		objects = 0
		l.wantFailure(t, m, hs, false, "UNTRUSTED_SNAPSHOT")
		if objects != 0 {
			t.Fatal("an object callback ran before refusal: " + step)
		}
	}

	served("first")
	apply(602, 10, at) // identical replay of the already-acknowledged batch
	tx := begin()
	u, err := pgusage.ReadCovered(ctx, tx, cover(roster...), clock)
	pgMust(t, tx.Rollback(), "rollback")
	if err != nil || u.UpBytes != "0" || u.DownBytes != "17" || u.Reason != "" || !u.ObservedAt.Equal(at) {
		t.Fatal("replay must leave the independently read usage at 17")
	}
	served("replay")
	roster = []pgusage.Reporter{rep(601, 1)}
	refused("omitted reporter")
	roster = []pgusage.Reporter{rep(601, 1), rep(602, 1), rep(603, 1)}
	refused("late reporter")
	roster = []pgusage.Reporter{rep(601, 1), rep(602, 2)}
	refused("raised floor beyond ack")
	roster = []pgusage.Reporter{rep(602, 1), rep(601, 1)} // reordered
	served("reordered")

	// stored_feed runs at 17, on its own journey and a fresh pool. It advances the
	// shared ledger to 22 itself (apply 603), so the outer apply(603) below is then
	// an identical replay; it is the same batch whether or not this subtest ran.
	t.Run("stored_feed", func(t *testing.T) {
		m2, _ := l.journey(t)
		// A fixed sequence makes this second process repeatable without discovering
		// any identifier from the database.
		if l.seq >= 849 {
			t.Fatal("the fixture sequence is already past the fixed stored_feed position")
		}
		l.seq = 849
		pk, n := l.stage(m2, [2]string{}, nil) // active A and B at a new revision and object
		if pk.Revision != "9007199254741843" || pk.ObjectID != "fixture-pg-object-850" || n != 850 {
			t.Fatal("unexpected fixed stored_feed identifiers")
		}
		ref := pinnedRef(n)
		l.pins[pk] = ref
		l.secrets = append(l.secrets, ref)
		// A different NEW object, indexed with its own ref: the ref a conflicting
		// write for pk must be refused against.
		m3, _ := l.journey(t)
		pk3, n3 := l.stage(m3, [2]string{}, nil)
		l.index(t, pk3, n3)
		other := pinnedRef(n3)
		if other == ref || pk3.ObjectID == pk.ObjectID {
			t.Fatal("the different object must have its own ref")
		}
		rc2 := *m2.x.j.authority.Receipt
		if rc2.Revision != pk.Revision || rc2.Header.Usage.DownBytes != "17" || rc2.Header.Usage.UpBytes != "0" {
			t.Fatal("unexpected staged receipt")
		}
		denied := func(step string, err error) {
			t.Helper()
			if err != feed.ErrUntrustedSnapshot {
				t.Fatal("expected the fixed refusal: " + step)
			}
		}
		confirm2 := func(r feed.Receipt, rs ...pgusage.Reporter) pgread.UsageProof {
			t.Helper()
			tx := begin()
			defer func() { _ = tx.Rollback() }()
			p, err := pgread.ConfirmUsage(ctx, tx, pk, &r, cover(rs...))
			pgMust(t, err, "confirm stored usage")
			return p
		}
		p1 := confirm2(rc2, rep(601, 1), rep(602, 1))
		p2 := confirm2(rc2, rep(602, 1), rep(601, 1)) // same roster, reordered
		rcx := rc2
		rcx.ValidUntil = rc2.ValidUntil.Add(time.Second)
		px := confirm2(rcx, rep(601, 1), rep(602, 1)) // a different receipt for the same key
		race := func(calls [2]func() error) [2]error {
			var res [2]error
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range calls {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					res[i] = calls[i]()
				}()
			}
			close(start)
			wg.Wait()
			return res
		}
		same := func(step string, proj, use int) {
			t.Helper()
			if l.count(t) != proj || l.usageRows(t) != use {
				t.Fatal("row counts changed: " + step)
			}
		}

		// The original indexed 17 has no usage row and is never backfilled.
		proj0, use0 := l.count(t), l.usageRows(t)
		if _, ok := l.usageRow(t, pinnedRef(0)); ok {
			t.Fatal("the original row must start without usage")
		}
		denied("old row", pgread.RecordUsage(ctx, l.db, proof, pinnedRef(0)))
		if _, ok := l.usageRow(t, pinnedRef(0)); ok {
			t.Fatal("the original row was backfilled")
		}
		same("old row", proj0, use0)
		denied("zero proof", pgread.RecordUsage(ctx, l.db, pgread.UsageProof{}, ref))
		denied("malformed ref", pgread.RecordUsage(ctx, l.db, p1, "not-a-reference"))
		same("validation", proj0, use0)

		// A failing usage insert (disposable fixture trigger) rolls back both tables.
		drop := func() {
			_, _ = l.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS fixture_suppress_usage ON fleet_feed.published_usage`)
			_, _ = l.db.ExecContext(ctx, `DROP FUNCTION IF EXISTS public.fixture_suppress_usage()`)
		}
		t.Cleanup(drop)
		for _, q := range []string{
			`CREATE FUNCTION public.fixture_suppress_usage() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`,
			`CREATE TRIGGER fixture_suppress_usage BEFORE INSERT ON fleet_feed.published_usage FOR EACH ROW EXECUTE FUNCTION public.fixture_suppress_usage()`,
		} {
			_, err := l.db.ExecContext(ctx, q)
			pgMust(t, err, "create suppression fixture")
		}
		denied("suppressed usage insert", pgread.RecordUsage(ctx, l.db, p1, ref))
		same("suppressed usage insert", proj0, use0)
		drop()
		var left int
		pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname = 'fixture_suppress_usage'`).Scan(&left), "fixture removal")
		if left != 0 {
			t.Fatal("the suppression trigger was not removed")
		}
		pgMust(t, l.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE n.nspname = 'public' AND p.proname = 'fixture_suppress_usage'`).Scan(&left), "fixture function removal")
		if left != 0 {
			t.Fatal("the suppression function was not removed")
		}

		// The production writer alone creates the pair. Two goroutines are started
		// together; this does not prove database-level contention. Identical writers
		// must both succeed.
		res := race([2]func() error{
			func() error { return pgread.RecordUsage(ctx, l.db, p1, ref) },
			func() error { return pgread.RecordUsage(ctx, l.db, p2, ref) },
		})
		if res[0] != nil || res[1] != nil {
			t.Fatal("identical concurrent writes must both succeed")
		}
		l.rows++
		l.secrets = append(l.secrets, pk.ObjectID)
		same("first write", proj0+1, use0+1)
		stored, ok := l.usageRow(t, ref)
		if !ok {
			t.Fatal("the written usage row is missing")
		}
		l.wantStoredUsage(t, ref, rc2, epoch)

		// Replays (also reordered) are exact; every conflict is refused, bytes stay.
		pgMust(t, pgread.RecordUsage(ctx, l.db, p1, ref), "exact replay")
		pgMust(t, pgread.RecordUsage(ctx, l.db, p2, ref), "reordered replay")
		denied("ref of a different new object", pgread.RecordUsage(ctx, l.db, p1, other))
		if reflect.DeepEqual(px, p1) {
			t.Fatal("the changed receipt must yield a different proof")
		}
		denied("changed receipt versus the previous one", pgread.RecordUsage(ctx, l.db, px, ref))
		if _, ok := l.usageRow(t, other); ok {
			t.Fatal("a usage row appeared for the different object's ref")
		}
		res = race([2]func() error{
			func() error { return pgread.RecordUsage(ctx, l.db, p1, ref) },
			func() error { return pgread.RecordUsage(ctx, l.db, px, ref) },
		})
		if res[0] != nil {
			t.Fatal("the identical racer must succeed")
		}
		denied("conflicting racer", res[1])
		same("replays and conflicts", proj0+1, use0+1)
		if again, _ := l.usageRow(t, ref); again != stored {
			t.Fatal("a conflict changed the stored bytes")
		}

		// A fresh pool on the same fixture, no saved proof: the stored pair alone.
		db2, err := sql.Open("postgres", pgPubDSN)
		pgMust(t, err, "open fresh pool")
		t.Cleanup(func() { _ = db2.Close() })
		db2.SetMaxOpenConns(2)
		pgMust(t, db2.PingContext(ctx), "ping fresh pool")
		roster2 := []pgusage.Reporter{rep(601, 1), rep(602, 1)}
		clock2 := m2.x.j.authority.Context.Now
		now2 := func() time.Time { return clock2 }
		source2 := func(ctx context.Context, tx *sql.Tx, key delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
			v, err := l.owner(m2)(ctx, tx, key)
			if err != nil {
				return handoff.OwnerView{}, pgusage.Coverage{}, err
			}
			c := cover(slices.Clone(roster2)...)
			c.ValidUntil = coverUntil
			return v, c, nil
		}
		objects2 := 0
		protected2 := l.object(m2)
		counted2 := func(ctx context.Context, tx *sql.Tx, k handoff.PublicationKey, s string) (pgread.Protected, error) {
			objects2++
			return protected2(ctx, tx, k, s)
		}
		var hs2 [2]http.Handler
		for i, b64 := range []bool{false, true} {
			load := pgread.New(db2, pgread.StoredOwner(source2, now2), counted2)
			hs2[i] = handoff.NewManaged(handoff.ManagedConfig{
				Authenticator: managedAuth{m2},
				Load: func(ctx context.Context, key delivery.ReadKey) (handoff.Records, error) {
					l.loads++
					return load(ctx, key)
				},
				Query:        feed.Query{Representation: representation, Protocols: []string{"VLESS"}},
				Now:          now2,
				EncodeBase64: b64,
			})
		}
		served2 := func(step string) {
			t.Helper()
			for i, b64 := range []bool{false, true} {
				objects2 = 0
				l.wantServed(t, m2, hs2[i], b64, clientA, clientB)
				if objects2 != 1 {
					t.Fatal("expected exactly one object read: " + step)
				}
			}
		}
		refused2 := func(step string) {
			t.Helper()
			objects2 = 0
			l.wantFailure(t, m2, hs2, false, "UNTRUSTED_SNAPSHOT")
			if objects2 != 0 {
				t.Fatal("an object callback ran before refusal: " + step)
			}
		}
		served2("stored proof")
		roster2 = []pgusage.Reporter{rep(601, 1)}
		refused2("omitted stream")
		roster2 = []pgusage.Reporter{rep(602, 1), rep(601, 1)}
		served2("reordered roster")
		clock2 = rc2.ValidUntil
		refused2("receipt expiry")
		clock2 = m2.x.j.authority.Context.Now
		m2.x.j.authority.Receipt.Header.Usage.DownBytes = "18"
		refused2("changed owner header")
		m2.x.j.authority.Receipt.Header.Usage.DownBytes = "17"
		served2("restored owner header")

		// The ledger grows to 22; the stored 17 is still served, from new connections.
		apply(603, 5, at)
		db2.SetMaxIdleConns(0)
		refused2("unlisted contributor")
		roster2 = []pgusage.Reporter{rep(601, 1), rep(602, 1), rep(603, 1)}
		served2("grown ledger")
		pgMust(t, pgread.RecordUsage(ctx, l.db, p1, ref), "replay after growth")
		if again, _ := l.usageRow(t, ref); again != stored {
			t.Fatal("the stored usage changed")
		}
		same("after growth", proj0+1, use0+1)
	})

	// A third stream adds 5 at the same time: 22 is proven independently, and the
	// old proof still serves the saved 17 once the roster lists the new stream.
	apply(603, 5, at)
	roster = []pgusage.Reporter{rep(601, 1), rep(602, 1)}
	refused("unlisted contributor")
	roster = []pgusage.Reporter{rep(601, 1), rep(602, 1), rep(603, 1)}
	tx = begin()
	u, err = pgusage.ReadCovered(ctx, tx, cover(roster...), clock)
	pgMust(t, tx.Rollback(), "rollback")
	if err != nil || u.UpBytes != "0" || u.DownBytes != "22" || u.Reason != "" || !u.ObservedAt.Equal(at) {
		t.Fatal("unexpected current coverage usage")
	}
	served("grown ledger")

	// The saved 17 cannot be reminted from the changed ledger, with or without a
	// legitimately higher floor.
	p, err = confirm(cover(roster...), rc)
	refuseProof("remint 17 from 22", p, err)
	p, err = confirm(cover(rep(601, 1), rep(602, 1)), rc)
	refuseProof("remint 17 without new stream", p, err)
	p, err = confirm(cover(rep(601, 2), rep(602, 1), rep(603, 1)), rc)
	refuseProof("floor beyond observed ack", p, err)
	roster = []pgusage.Reporter{rep(601, 2), rep(602, 1), rep(603, 1)}
	refused("served floor beyond observed ack")

	// At the exact receipt expiry only the receipt, not the coverage, is over.
	roster = []pgusage.Reporter{rep(601, 1), rep(602, 1), rep(603, 1)}
	tx = begin()
	u, err = pgusage.ReadCovered(ctx, tx, cover(roster...), rc.ValidUntil)
	pgMust(t, tx.Rollback(), "rollback")
	if err != nil || u.DownBytes != "22" {
		t.Fatal("coverage must outlast the receipt")
	}
	clock = rc.ValidUntil
	refused("receipt expiry")
	clock = x.j.authority.Context.Now
	served("restored clock")
}

func TestPublicationPostgresJourney(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	l := newPGLab(t, ctx)
	t.Run("directional_usage", func(t *testing.T) { usageJourney(t, l.db) })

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

	t.Run("record_conflicts_and_contention", func(t *testing.T) {
		l.recordConflicts(t)
		l.recordContention(t)
	})

	t.Run("covered_feed", l.coveredFeed)

	// Rows were only ever inserted by this test; nothing was changed or removed.
	if got := l.count(t); got != l.rows {
		t.Fatalf("index row count %d, want %d", got, l.rows)
	}
	t.Log("PG17.5 socket-only fixture; pgread.New -> handoff.NewManaged; one repeatable-read read-only transaction per request")
}
