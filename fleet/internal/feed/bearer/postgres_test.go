package bearer_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/bearer"
)

// Scripted in-memory database/sql driver; never registered globally and
// never matching SQL text.

const (
	pgAcct = "11111111-1111-4111-8111-111111111111"
	pgSub  = "22222222-2222-4222-a222-222222222222"
	pgLeak = "LEAK-sentinel-do-not-surface"
)

var pgCols = []string{"digest", "account_id", "subscription_id", "bearer_revision", "current", "inconsistent"}

type pgScript struct {
	mu       sync.Mutex
	cols     []string
	rows     [][]driver.Value
	queryErr error
	closeErr error
	iterErr  error
	iterAt   int
	queries  int
	args     [][]driver.NamedValue
}

func (s *pgScript) Connect(context.Context) (driver.Conn, error) { return &pgConn{s}, nil }
func (s *pgScript) Driver() driver.Driver                        { return pgDriver{} }

type pgDriver struct{}

func (pgDriver) Open(string) (driver.Conn, error) { return nil, errors.New(pgLeak) }

type pgConn struct{ s *pgScript }

func (c *pgConn) Prepare(string) (driver.Stmt, error) { return &pgStmt{c.s}, nil }
func (c *pgConn) Close() error                        { return nil }
func (c *pgConn) Begin() (driver.Tx, error)           { return nil, errors.New(pgLeak) }
func (c *pgConn) QueryContext(_ context.Context, _ string, a []driver.NamedValue) (driver.Rows, error) {
	return c.s.query(a)
}

type pgStmt struct{ s *pgScript }

func (*pgStmt) Close() error  { return nil }
func (*pgStmt) NumInput() int { return -1 }
func (*pgStmt) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.New(pgLeak)
}
func (st *pgStmt) Query(v []driver.Value) (driver.Rows, error) {
	a := make([]driver.NamedValue, len(v))
	for i := range v {
		a[i] = driver.NamedValue{Ordinal: i + 1, Value: v[i]}
	}
	return st.s.query(a)
}

func (s *pgScript) query(a []driver.NamedValue) (driver.Rows, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries++
	s.args = append(s.args, a)
	if s.queryErr != nil {
		return nil, s.queryErr
	}
	return &pgRows{s: s, cols: s.cols, rows: s.rows}, nil
}

type pgRows struct {
	s    *pgScript
	cols []string
	rows [][]driver.Value
	i    int
}

func (r *pgRows) Columns() []string { return r.cols }
func (r *pgRows) Close() error      { return r.s.closeErr }
func (r *pgRows) Next(dest []driver.Value) error {
	if r.s.iterErr != nil && r.i == r.s.iterAt {
		return r.s.iterErr
	}
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

func pgRow(d bearer.Digest, acct, sub, rev string, current, inconsistent bool) []driver.Value {
	return []driver.Value{append([]byte(nil), d[:]...), acct, sub, rev, current, inconsistent}
}

func pgSetup(t *testing.T, rows ...[]driver.Value) (*pgScript, bearer.Lookup) {
	t.Helper()
	s := &pgScript{cols: pgCols, rows: rows, iterAt: -1}
	db := sql.OpenDB(s)
	t.Cleanup(func() { _ = db.Close() })
	return s, bearer.Postgres(db)
}

func pgDigest(seg string) bearer.Digest {
	d, err := bearer.Derive(testKey(), seg)
	if err != nil {
		panic("derive")
	}
	return d
}

func pgUntrusted(t *testing.T, name string, rec bearer.Record, found bool, err error) {
	t.Helper()
	if rec != (bearer.Record{}) || found || err != feed.ErrUntrustedSnapshot {
		t.Fatalf("%s: want zero record, not found, exact ErrUntrustedSnapshot", name)
	}
}

func TestBearerPostgresCleanMiss(t *testing.T) {
	s, l := pgSetup(t)
	d := pgDigest("miss")
	rec, found, err := l(context.Background(), d)
	if rec != (bearer.Record{}) || found || err != nil {
		t.Fatal("clean miss must be zero, false, nil")
	}
	if s.queries != 1 || len(s.args[0]) != 1 {
		t.Fatal("want one statement with one parameter")
	}
	got, ok := s.args[0][0].Value.([]byte)
	if !ok || string(got) != string(d[:]) {
		t.Fatal("parameter must be the exact digest bytes")
	}
}

func TestBearerPostgresTrustedMatchAndInactive(t *testing.T) {
	d := pgDigest("match")
	const rev = "123456789012345678901234567890"
	for _, current := range []bool{true, false} {
		_, l := pgSetup(t, pgRow(d, pgAcct, pgSub, rev, current, false))
		rec, found, err := l(context.Background(), d)
		want := bearer.Record{Digest: d, AccountID: pgAcct, SubscriptionID: pgSub, BearerRevision: rev, Current: current}
		if err != nil || !found || rec != want {
			t.Fatalf("match current=%v: unexpected result", current)
		}
	}
}

func TestBearerPostgresNoCrossCallCache(t *testing.T) {
	d := pgDigest("fresh")
	s, l := pgSetup(t, pgRow(d, pgAcct, pgSub, "1", true, false))
	for i, current := range []bool{true, false} {
		s.rows = [][]driver.Value{pgRow(d, pgAcct, pgSub, "1", current, false)}
		rec, found, err := l(context.Background(), d)
		if err != nil || !found || rec.Current != current {
			t.Fatalf("call %d: stale or wrong result", i)
		}
	}
	if s.queries != 2 {
		t.Fatal("each call must issue its own statement")
	}
}

func TestBearerPostgresDuplicateRows(t *testing.T) {
	d := pgDigest("dup")
	r := pgRow(d, pgAcct, pgSub, "1", true, false)
	_, l := pgSetup(t, r, r)
	rec, found, err := l(context.Background(), d)
	pgUntrusted(t, "duplicate", rec, found, err)
}

func TestBearerPostgresMalformedRows(t *testing.T) {
	d := pgDigest("bad")
	good := func() []driver.Value { return pgRow(d, pgAcct, pgSub, "7", true, false) }
	mut := func(i int, v driver.Value) []driver.Value { r := good(); r[i] = v; return r }
	cases := map[string][]driver.Value{
		"null digest":       mut(0, nil),
		"null account":      mut(1, nil),
		"null sub":          mut(2, nil),
		"null revision":     mut(3, nil),
		"null current":      mut(4, nil),
		"null inconsistent": mut(5, nil),
		"digest type":       mut(0, int64(5)),
		"account type":      mut(1, int64(7)),
		"sub type":          mut(2, int64(7)),
		"revision type":     mut(3, true),
		"current type":      mut(4, "maybe"),
		"inconsistent type": mut(5, "maybe"),
		"short digest":      mut(0, d[:31]),
		"long digest":       mut(0, append(append([]byte(nil), d[:]...), 0)),
		"empty digest":      mut(0, []byte{}),
		"short row":         good()[:5],
	}
	for name, row := range cases {
		_, l := pgSetup(t, row)
		rec, found, err := l(context.Background(), d)
		pgUntrusted(t, name, rec, found, err)
	}
	// Wrong column count.
	s, l := pgSetup(t, good()[:5])
	s.cols = pgCols[:5]
	rec, found, err := l(context.Background(), d)
	pgUntrusted(t, "column count", rec, found, err)
}

func TestBearerPostgresWrongDigestIdentityRevisionAndHistory(t *testing.T) {
	d := pgDigest("ident")
	other := pgDigest("other")
	cases := map[string][]driver.Value{
		"wrong digest":       pgRow(other, pgAcct, pgSub, "1", true, false),
		"same ids":           pgRow(d, pgAcct, pgAcct, "1", true, false),
		"uppercase account":  pgRow(d, "11111111-1111-4111-8111-11111111111A", pgSub, "1", true, false),
		"bad version":        pgRow(d, "11111111-1111-9111-8111-111111111111", pgSub, "1", true, false),
		"bad variant":        pgRow(d, pgAcct, "22222222-2222-4222-c222-222222222222", "1", true, false),
		"braced uuid":        pgRow(d, "{"+pgAcct+"}", pgSub, "1", true, false),
		"empty account":      pgRow(d, "", pgSub, "1", true, false),
		"empty revision":     pgRow(d, pgAcct, pgSub, "", true, false),
		"leading zero":       pgRow(d, pgAcct, pgSub, "01", true, false),
		"signed revision":    pgRow(d, pgAcct, pgSub, "-1", true, false),
		"plus revision":      pgRow(d, pgAcct, pgSub, "+1", true, false),
		"decimal point":      pgRow(d, pgAcct, pgSub, "1.0", true, false),
		"non-digit revision": pgRow(d, pgAcct, pgSub, "1a", true, false),
		"history conflict":   pgRow(d, pgAcct, pgSub, "1", true, true),
		"conflict inactive":  pgRow(d, pgAcct, pgSub, "1", false, true),
	}
	for name, row := range cases {
		_, l := pgSetup(t, row)
		rec, found, err := l(context.Background(), d)
		pgUntrusted(t, name, rec, found, err)
	}
}

func TestBearerPostgresNilDBAndBadContext(t *testing.T) {
	d := pgDigest("ctx")
	rec, found, err := bearer.Postgres(nil)(context.Background(), d)
	pgUntrusted(t, "nil db", rec, found, err)

	_, l := pgSetup(t, pgRow(d, pgAcct, pgSub, "1", true, false))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec, found, err = l(ctx, d)
	pgUntrusted(t, "canceled", rec, found, err)

	var nilCtx context.Context
	rec, found, err = l(nilCtx, d)
	pgUntrusted(t, "nil ctx", rec, found, err)
}

func TestBearerPostgresQueryCloseAndIterationErrors(t *testing.T) {
	d := pgDigest("err")
	row := pgRow(d, pgAcct, pgSub, "1", true, false)
	type tc struct {
		name string
		set  func(*pgScript)
		rows [][]driver.Value
	}
	cases := []tc{
		{"query", func(s *pgScript) { s.queryErr = errors.New(pgLeak) }, nil},
		{"close after match", func(s *pgScript) { s.closeErr = errors.New(pgLeak) }, [][]driver.Value{row}},
		{"close after miss", func(s *pgScript) { s.closeErr = errors.New(pgLeak) }, nil},
		{"iteration before first", func(s *pgScript) { s.iterErr, s.iterAt = errors.New(pgLeak), 0 }, nil},
		{"iteration after row", func(s *pgScript) { s.iterErr, s.iterAt = errors.New(pgLeak), 1 }, [][]driver.Value{row}},
	}
	for _, c := range cases {
		s, l := pgSetup(t, c.rows...)
		c.set(s)
		rec, found, err := l(context.Background(), d)
		pgUntrusted(t, c.name, rec, found, err)
		if err != nil && err.Error() != feed.ErrUntrustedSnapshot.Error() {
			t.Fatalf("%s: error text must be fixed", c.name)
		}
	}
}
