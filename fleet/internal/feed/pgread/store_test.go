package pgread_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

const stRef = "123e4567-e89b-12d3-a456-426614174099"

// stDB is a synthetic driver for the writer's own transaction. Behaviour of
// statements is injected; it records only what is observable at the driver
// boundary, not any query shape.
type stDB struct {
	beginErr  error
	commitErr error
	exec      func(q string, n int) (int64, error)
	query     func(q string, n int) ([]string, [][]driver.Value, error)

	// mu guards the counters: database/sql may roll back asynchronously from
	// its own goroutine when the context is canceled. stmts is only written by
	// the goroutine executing statements and read after the call returns.
	mu                         sync.Mutex
	begins, commits, rollbacks int
	opened                     int // successful begins only
	level                      driver.IsolationLevel
	stmts                      []string
	canceledAtBegin            bool
	closed                     int
}

type stCounts struct{ begins, opened, commits, rollbacks int }

func (d *stDB) counts() stCounts {
	d.mu.Lock()
	defer d.mu.Unlock()
	return stCounts{d.begins, d.opened, d.commits, d.rollbacks}
}

// waitRollback waits for the (possibly asynchronous) rollback of an opened tx.
func (d *stDB) waitRollback(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for d.counts().rollbacks == 0 {
		if time.Now().After(deadline) {
			t.Fatal("transaction never rolled back")
		}
		time.Sleep(time.Millisecond)
	}
}

type stConn struct{ d *stDB }
type stTx struct{ d *stDB }
type stRows struct {
	cols []string
	rows [][]driver.Value
	i    int
}

func (d *stDB) Connect(context.Context) (driver.Conn, error) { return stConn{d}, nil }
func (d *stDB) Driver() driver.Driver                        { return nil }
func (c stConn) Prepare(string) (driver.Stmt, error)         { return nil, errors.New("unsupported") }
func (c stConn) Close() error {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	c.d.closed++
	return nil
}
func (c stConn) Begin() (driver.Tx, error) { return nil, errors.New("unsupported") }
func (c stConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	c.d.begins++
	c.d.level = driver.IsolationLevel(o.Isolation)
	c.d.canceledAtBegin = ctx.Err() != nil
	if c.d.beginErr != nil {
		return nil, c.d.beginErr
	}
	c.d.opened++
	return stTx{c.d}, nil
}
func (t stTx) Commit() error {
	t.d.mu.Lock()
	defer t.d.mu.Unlock()
	t.d.commits++
	return t.d.commitErr
}
func (t stTx) Rollback() error {
	t.d.mu.Lock()
	defer t.d.mu.Unlock()
	t.d.rollbacks++
	return nil
}
func (c stConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	n := len(c.d.stmts)
	c.d.stmts = append(c.d.stmts, q)
	if c.d.exec == nil {
		return nil, errors.New("unscripted")
	}
	a, err := c.d.exec(q, n)
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(a), nil
}
func (c stConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	n := len(c.d.stmts)
	c.d.stmts = append(c.d.stmts, q)
	if c.d.query == nil {
		return nil, errors.New("unscripted")
	}
	cols, rows, err := c.d.query(q, n)
	if err != nil {
		return nil, err
	}
	return &stRows{cols: cols, rows: rows}, nil
}
func (r *stRows) Columns() []string { return r.cols }
func (r *stRows) Close() error      { return nil }
func (r *stRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

func stOpen(t *testing.T, d *stDB) *sql.DB {
	t.Helper()
	db := sql.OpenDB(d)
	t.Cleanup(func() { db.Close() })
	return db
}

// stWorld is upBase() with a header the writer accepts: expiry present, so the
// pending duration must be empty (upBase's "0" plus expiry is an invalid
// combination that RecordUsage correctly refuses).
func stWorld() upWorld {
	w := upBase()
	w.rc.Header.PendingDurationMs = ""
	return w
}

// stConfirm confirms a (possibly invalid) world; the proof may be zero if
// ConfirmUsage itself refuses it.
func stConfirm(t *testing.T, w upWorld) pgread.UsageProof {
	t.Helper()
	_, tx := upOpen(t, upConfirmSteps("10", "7")...)
	p, _ := pgread.ConfirmUsage(context.Background(), tx, w.key, &w.rc, w.cov)
	return p
}

func stProof(t *testing.T) pgread.UsageProof {
	t.Helper()
	w := stWorld()
	_, tx := upOpen(t, upConfirmSteps("10", "7")...)
	p, err := pgread.ConfirmUsage(context.Background(), tx, w.key, &w.rc, w.cov)
	if err != nil || upZero(p) {
		t.Fatalf("proof: %v", err)
	}
	return p
}

var (
	stMutating   = regexp.MustCompile(`(?i)\b(update|delete|truncate|upsert|merge)\b|do\s+update|insert\s+or\s+replace`)
	stInsert     = regexp.MustCompile(`(?i)\binsert\b`)
	stProjection = regexp.MustCompile(`(?i)\bpublished_projection\b`)
	stUsage      = regexp.MustCompile(`(?i)\bpublished_usage\b`)
	stDoNothing  = regexp.MustCompile(`(?i)on\s+conflict\b[^;]*?\bdo\s+nothing\b`)
)

// stIsProjectionInsert / stIsUsageInsert classify by target table only.
func stIsProjectionInsert(q string) bool {
	return stInsert.MatchString(q) && stProjection.MatchString(q)
}
func stIsUsageInsert(q string) bool { return stInsert.MatchString(q) && stUsage.MatchString(q) }

// stNoOverwrite forbids any mutation and requires every projection insert to
// be ON CONFLICT DO NOTHING. The usage insert is deliberately not required to
// carry ON CONFLICT: it may only run after a NEW projection insert.
func stNoOverwrite(t *testing.T, d *stDB) {
	t.Helper()
	for _, q := range d.stmts {
		if stMutating.MatchString(q) {
			t.Errorf("mutating statement: %s", q)
		}
		if stIsProjectionInsert(q) && !stDoNothing.MatchString(q) {
			t.Errorf("projection insert without ON CONFLICT DO NOTHING: %s", q)
		}
	}
}

func stFailed(t *testing.T, name string, err error) {
	t.Helper()
	if err != feed.ErrUntrustedSnapshot {
		t.Errorf("%s: got %v, want exactly ErrUntrustedSnapshot", name, err)
	}
}

func TestRecordUsageDeniedBeforeDB(t *testing.T) {
	good := stProof(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	d := &stDB{}
	db := stOpen(t, d)
	bg := context.Background()
	cases := map[string]func() error{
		"nil ctx":       func() error { return pgread.RecordUsage(upNilCtx, db, good, stRef) },
		"nil db":        func() error { return pgread.RecordUsage(bg, nil, good, stRef) },
		"canceled":      func() error { return pgread.RecordUsage(canceled, db, good, stRef) },
		"zero proof":    func() error { return pgread.RecordUsage(bg, db, pgread.UsageProof{}, stRef) },
		"empty ref":     func() error { return pgread.RecordUsage(bg, db, good, "") },
		"blank ref":     func() error { return pgread.RecordUsage(bg, db, good, " ") },
		"upper ref":     func() error { return pgread.RecordUsage(bg, db, good, strings.ToUpper(stRef)) },
		"braced ref":    func() error { return pgread.RecordUsage(bg, db, good, "{"+stRef+"}") },
		"no dashes ref": func() error { return pgread.RecordUsage(bg, db, good, strings.ReplaceAll(stRef, "-", "")) },
		"padded ref":    func() error { return pgread.RecordUsage(bg, db, good, stRef+" ") },
		"newline ref":   func() error { return pgread.RecordUsage(bg, db, good, stRef+"\n") },
		"nil uuid ref":  func() error { return pgread.RecordUsage(bg, db, good, "00000000-0000-0000-0000-000000000000") },
		"bad version":   func() error { return pgread.RecordUsage(bg, db, good, "123e4567-e89b-92d3-a456-426614174099") },
		"bad variant":   func() error { return pgread.RecordUsage(bg, db, good, "123e4567-e89b-12d3-c456-426614174099") },
		"non-hex ref":   func() error { return pgread.RecordUsage(bg, db, good, "g23e4567-e89b-12d3-a456-426614174099") },
		"short ref":     func() error { return pgread.RecordUsage(bg, db, good, stRef[:35]) },
	}
	for name, f := range cases {
		stFailed(t, name, f())
	}
	if c := d.counts(); c != (stCounts{}) || len(d.stmts) != 0 {
		t.Fatalf("db touched: %+v stmts=%d", c, len(d.stmts))
	}
}

// Unwritable headers are refused before any DB work: no begin at all.
func TestRecordUsageRefusesInvalidHeaderWithoutBegin(t *testing.T) {
	year10000 := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := map[string]func(*upWorld){
		"original invalid combo (pending 0 + expiry)": func(w *upWorld) { w.rc.Header.PendingDurationMs = "0" },
		"zero quota":                   func(w *upWorld) { w.rc.Header.QuotaBytes = "0" },
		"zero pending alone":           func(w *upWorld) { w.rc.Header.PendingDurationMs = "0"; w.rc.Header.ExpiresAt = nil },
		"positive pending with expiry": func(w *upWorld) { w.rc.Header.PendingDurationMs = "1000" },
		"expiry past year 9999":        func(w *upWorld) { w.rc.Header.ExpiresAt = &year10000 },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			w := stWorld()
			mut(&w)
			p := stConfirm(t, w) // may itself be zero; either way the writer must refuse
			d := &stDB{}
			stFailed(t, name, pgread.RecordUsage(context.Background(), stOpen(t, d), p, stRef))
			if c := d.counts(); c != (stCounts{}) || len(d.stmts) != 0 {
				t.Fatalf("db touched: %+v stmts=%d", c, len(d.stmts))
			}
		})
	}
}

func TestRecordUsageNegativeRowsAffectedAbortsImmediately(t *testing.T) {
	var execs, queries int
	d := &stDB{
		exec: func(string, int) (int64, error) { execs++; return -1, nil },
		query: func(string, int) ([]string, [][]driver.Value, error) {
			queries++
			return nil, nil, nil
		},
	}
	stFailed(t, "rows affected -1", pgread.RecordUsage(context.Background(), stOpen(t, d), stProof(t), stRef))
	if execs != 1 || queries != 0 || len(d.stmts) != 1 {
		t.Fatalf("continued after -1: execs=%d queries=%d stmts=%d", execs, queries, len(d.stmts))
	}
	if c := d.counts(); c.begins != 1 || c.commits != 0 || c.rollbacks != 1 {
		t.Fatalf("counts %+v", c)
	}
	stNoOverwrite(t, d)
}

func TestRecordUsageOwnsReadCommittedTx(t *testing.T) {
	d := &stDB{exec: func(string, int) (int64, error) { return 0, errors.New("stop") }}
	db := stOpen(t, d)
	stFailed(t, "exec fails", pgread.RecordUsage(context.Background(), db, stProof(t), stRef))
	c := d.counts()
	if c.begins != 1 || d.level != driver.IsolationLevel(sql.LevelReadCommitted) {
		t.Fatalf("begins=%d level=%v", c.begins, d.level)
	}
	if c.commits != 0 || c.rollbacks != 1 {
		t.Fatalf("commits=%d rollbacks=%d", c.commits, c.rollbacks)
	}
}

func TestRecordUsageFailuresRollBackWithFixedError(t *testing.T) {
	boom := errors.New("boom secret cause")
	empty := func(string, int) ([]string, [][]driver.Value, error) { return nil, nil, nil }
	ins := func(n int64) func(string, int) (int64, error) {
		return func(string, int) (int64, error) { return n, nil }
	}
	cases := map[string]*stDB{
		"begin error":       {beginErr: boom},
		"exec error":        {exec: func(string, int) (int64, error) { return 0, boom }, query: empty},
		"query error":       {exec: ins(1), query: func(string, int) ([]string, [][]driver.Value, error) { return nil, nil, boom }},
		"nothing scripted":  {},
		"no row to verify":  {exec: ins(1), query: empty},
		"replay finds none": {exec: ins(0), query: empty},
		"garbage row": {exec: ins(1), query: func(string, int) ([]string, [][]driver.Value, error) {
			return []string{"x"}, [][]driver.Value{{"x"}}, nil
		}},
		"garbage dup rows": {exec: ins(0), query: func(string, int) ([]string, [][]driver.Value, error) {
			return []string{"x"}, [][]driver.Value{{"x"}, {"x"}}, nil
		}},
		"weird rows affectd": {exec: ins(7), query: empty},
		// Deferred: a "commit failure is ambiguous" case needs a scripted
		// result that passes full verification, which depends on the real
		// statement shape. An empty result never reaches commit, so it would
		// be vacuous here; the PostgreSQL owner covers it once shapes are known.
	}
	for name, d := range cases {
		t.Run(name, func(t *testing.T) {
			db := stOpen(t, d)
			err := pgread.RecordUsage(context.Background(), db, stProof(t), stRef)
			stFailed(t, name, err)
			if errors.Is(err, boom) || strings.Contains(err.Error(), "secret") {
				t.Fatal("cause leaked")
			}
			stNoOverwrite(t, d)
			// None of these scripted databases can satisfy verification, so
			// nothing may ever commit.
			c := d.counts()
			if c.commits != 0 {
				t.Fatalf("committed after failure: %d", c.commits)
			}
			if name == "begin error" {
				// A failed BeginTx has no transaction to roll back or commit.
				if c.opened != 0 || c.rollbacks != 0 {
					t.Fatalf("opened=%d rollbacks=%d on begin failure", c.opened, c.rollbacks)
				}
			} else if c.opened != 1 || c.rollbacks != 1 {
				t.Fatalf("opened=%d rollbacks=%d", c.opened, c.rollbacks)
			}
		})
	}
}

func TestRecordUsageCanceledDuringWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &stDB{
		exec:  func(string, int) (int64, error) { cancel(); return 1, nil },
		query: func(string, int) ([]string, [][]driver.Value, error) { return nil, nil, nil },
	}
	db := stOpen(t, d)
	stFailed(t, "canceled mid-flight", pgread.RecordUsage(ctx, db, stProof(t), stRef))
	// database/sql rolls back asynchronously on cancellation; wait for it
	// instead of racing, then check the settled counters.
	d.waitRollback(t)
	if c := d.counts(); c.commits != 0 || c.rollbacks != 1 {
		t.Fatalf("commits=%d rollbacks=%d", c.commits, c.rollbacks)
	}
	stNoOverwrite(t, d)
}

func TestRecordUsageNoUsageInsertWithoutNewProjection(t *testing.T) {
	// A projection insert affecting 0 rows is a conflict/replay: the writer
	// may verify but must never insert usage, and must not commit this script.
	d := &stDB{
		exec: func(q string, _ int) (int64, error) {
			if stIsProjectionInsert(q) {
				return 0, nil
			}
			return 1, nil
		},
		query: func(string, int) ([]string, [][]driver.Value, error) { return nil, nil, nil },
	}
	db := stOpen(t, d)
	stFailed(t, "conflicting projection", pgread.RecordUsage(context.Background(), db, stProof(t), stRef))
	for _, q := range d.stmts {
		if stIsUsageInsert(q) && !stIsProjectionInsert(q) {
			t.Errorf("usage insert after conflicting projection: %s", q)
		}
		if stIsUsageInsert(q) && stIsProjectionInsert(q) {
			t.Errorf("single statement inserts usage with projection; cannot prove new-row gating: %s", q)
		}
	}
	if c := d.counts(); c.commits != 0 || c.rollbacks != 1 {
		t.Fatalf("commits=%d rollbacks=%d", c.commits, c.rollbacks)
	}
	stNoOverwrite(t, d)
}

func TestRecordUsageDoesNotTouchCallerTx(t *testing.T) {
	// The proof's own confirmation transaction must stay untouched and open.
	w := stWorld()
	ud, tx := upOpen(t, upConfirmSteps("10", "7")...)
	p, err := pgread.ConfirmUsage(context.Background(), tx, w.key, &w.rc, w.cov)
	if err != nil || upZero(p) {
		t.Fatalf("proof: %v", err)
	}
	d := &stDB{}
	stFailed(t, "unscripted", pgread.RecordUsage(context.Background(), stOpen(t, d), p, stRef))
	// The writer must really have begun its own transaction (not merely been
	// refused up front), otherwise this test proves nothing.
	if c := d.counts(); c.begins != 1 || c.opened != 1 || c.commits != 0 {
		t.Fatalf("writer did not own a tx: %+v", c)
	}
	if len(ud.sqls) != 2 || ud.commits != 0 || ud.rollbacks != 0 {
		t.Fatalf("confirm tx used: sqls=%d commits=%d rollbacks=%d", len(ud.sqls), ud.commits, ud.rollbacks)
	}
}

func TestStoredOwnerFailsClosedWithoutDependencies(t *testing.T) {
	d, tx := upOpen(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	src := func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error) {
		t.Error("source called")
		return handoff.OwnerView{}, pgusage.Coverage{}, nil
	}
	w := upBase()
	clock := func() time.Time { return upT0 }
	bg := context.Background()
	r := pgread.StoredOwner(src, clock)
	bad := delivery.ReadKey{AccountID: "x", SubscriptionID: w.key.Scope.SubscriptionID, BearerRevision: "3", Representation: "plain"}
	for name, f := range map[string]func() (handoff.OwnerView, error){
		"nil ctx":    func() (handoff.OwnerView, error) { return r(upNilCtx, tx, w.key.Scope) },
		"nil tx":     func() (handoff.OwnerView, error) { return r(bg, nil, w.key.Scope) },
		"canceled":   func() (handoff.OwnerView, error) { return r(canceled, tx, w.key.Scope) },
		"bad key":    func() (handoff.OwnerView, error) { return r(bg, tx, bad) },
		"nil source": func() (handoff.OwnerView, error) { return pgread.StoredOwner(nil, clock)(bg, tx, w.key.Scope) },
		"nil clock":  func() (handoff.OwnerView, error) { return pgread.StoredOwner(src, nil)(bg, tx, w.key.Scope) },
	} {
		v, err := f()
		stFailed(t, name, err)
		if !reflect.DeepEqual(v, handoff.OwnerView{}) {
			t.Errorf("%s: non-zero view", name)
		}
	}
	if len(d.sqls) != 0 || d.commits != 0 || d.rollbacks != 0 {
		t.Fatalf("queries=%d", len(d.sqls))
	}
}
