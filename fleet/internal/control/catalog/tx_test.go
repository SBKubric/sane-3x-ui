package catalog_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/catalog"
)

// gtxDB is a synthetic driver for the caller-owned transaction only. It
// records what is observable at the driver boundary (statement count and who
// ended the transaction) and never scripts a successful catalog row: the real
// success path is covered jointly against PostgreSQL.
type gtxDB struct {
	queryErr error

	mu                         sync.Mutex
	queries, commits, rollback int
}

func (d *gtxDB) counts() (q, c, r int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.queries, d.commits, d.rollback
}

type (
	gtxDrv  struct{}
	gtxConn struct{ d *gtxDB }
	gtxTx   struct{ d *gtxDB }
	gtxRows struct{}
)

func (d *gtxDB) Connect(context.Context) (driver.Conn, error) { return gtxConn{d}, nil }
func (d *gtxDB) Driver() driver.Driver                        { return gtxDrv{} }
func (gtxDrv) Open(string) (driver.Conn, error)               { return nil, errors.New("unsupported") }
func (gtxConn) Prepare(string) (driver.Stmt, error)           { return nil, errors.New("unsupported") }
func (gtxConn) Close() error                                  { return nil }
func (c gtxConn) Begin() (driver.Tx, error)                   { return gtxTx{c.d}, nil }
func (c gtxConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return gtxTx{c.d}, nil
}
func (t gtxTx) Commit() error   { t.d.mu.Lock(); t.d.commits++; t.d.mu.Unlock(); return nil }
func (t gtxTx) Rollback() error { t.d.mu.Lock(); t.d.rollback++; t.d.mu.Unlock(); return nil }
func (c gtxConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.d.mu.Lock()
	c.d.queries++
	c.d.mu.Unlock()
	if c.d.queryErr != nil {
		return nil, c.d.queryErr
	}
	return gtxRows{}, nil // no rows: a missing subscription
}
func (gtxRows) Columns() []string         { return []string{"c"} }
func (gtxRows) Close() error              { return nil }
func (gtxRows) Next([]driver.Value) error { return io.EOF }

// gtxOpen starts the caller's REPEATABLE READ READ ONLY transaction.
func gtxOpen(t *testing.T, d *gtxDB) *sql.Tx {
	t.Helper()
	db := sql.OpenDB(d)
	t.Cleanup(func() { _ = db.Close() })
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func TestGetInTxRefusesIneligibleBeforeAuthorizeOrSQL(t *testing.T) {
	var nilCtx context.Context
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	bg := context.Background()

	cases := map[string]struct {
		store func(*sql.DB, *authProbe) *catalog.Store
		ctx   context.Context
		noTx  bool
		sub   string
		want  error
	}{
		"nil store":   {store: func(*sql.DB, *authProbe) *catalog.Store { return nil }, ctx: bg, sub: subID, want: catalog.ErrUnavailable},
		"nil db":      {store: func(_ *sql.DB, p *authProbe) *catalog.Store { return catalog.New(nil, p.fn()) }, ctx: bg, sub: subID, want: catalog.ErrUnavailable},
		"nil tx":      {store: func(db *sql.DB, p *authProbe) *catalog.Store { return catalog.New(db, p.fn()) }, ctx: bg, noTx: true, sub: subID, want: catalog.ErrUnavailable},
		"nil context": {store: func(db *sql.DB, p *authProbe) *catalog.Store { return catalog.New(db, p.fn()) }, ctx: nilCtx, sub: subID, want: catalog.ErrUnavailable},
		"canceled":    {store: func(db *sql.DB, p *authProbe) *catalog.Store { return catalog.New(db, p.fn()) }, ctx: canceled, sub: subID, want: catalog.ErrUnavailable},
		"bad id":      {store: func(db *sql.DB, p *authProbe) *catalog.Store { return catalog.New(db, p.fn()) }, ctx: bg, sub: "not-a-uuid", want: catalog.ErrInvalid},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			pool, conn := newDB(t)
			p := allow()
			d := &gtxDB{}
			var tx *sql.Tx
			if !c.noTx {
				tx = gtxOpen(t, d)
			}
			snap, err := c.store(pool, p).GetInTx(c.ctx, tx, c.sub)
			checkGetFail(t, snap, err, c.want)
			if p.calls != 0 {
				t.Fatalf("authorize called %d times before eligibility", p.calls)
			}
			if q, cm, rb := d.counts(); q != 0 || cm != 0 || rb != 0 {
				t.Fatalf("tx touched: q=%d c=%d r=%d", q, cm, rb)
			}
			if conn.n != 0 {
				t.Fatalf("pool used %d times", conn.n)
			}
		})
	}
}

func TestGetInTxAuthorizationFailuresBeforeSQL(t *testing.T) {
	ctx, cancelHook := context.WithCancel(context.Background())
	defer cancelHook()

	cases := map[string]struct {
		mk   func(p *authProbe) *authProbe
		nilA bool
		ctx  context.Context
		want error
	}{
		"callback error":  {mk: func(p *authProbe) *authProbe { p.err = errors.New(leakWord); return p }, ctx: context.Background(), want: catalog.ErrDenied},
		"bad owner scope": {mk: func(p *authProbe) *authProbe { p.scope.OwnerID = "x"; return p }, ctx: context.Background(), want: catalog.ErrDenied},
		"bad target":      {mk: func(p *authProbe) *authProbe { p.scope.TargetID = ""; return p }, ctx: context.Background(), want: catalog.ErrDenied},
		"canceled in cb":  {mk: func(p *authProbe) *authProbe { p.hook = cancelHook; return p }, ctx: ctx, want: catalog.ErrUnavailable},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			pool, conn := newDB(t)
			d := &gtxDB{}
			tx := gtxOpen(t, d)
			p := c.mk(allow())
			snap, err := catalog.New(pool, p.fn()).GetInTx(c.ctx, tx, subID)
			checkGetFail(t, snap, err, c.want)
			if p.calls != 1 || p.actions[0] != catalog.ReadSubscription || p.ids[0] != subID {
				t.Fatalf("authorize calls=%d actions=%v ids=%v", p.calls, p.actions, p.ids)
			}
			if q, cm, rb := d.counts(); q != 0 || cm != 0 || rb != 0 {
				t.Fatalf("SQL or tx end before authorization: q=%d c=%d r=%d", q, cm, rb)
			}
			if conn.n != 0 {
				t.Fatalf("pool used %d times", conn.n)
			}
		})
	}

	t.Run("nil authorizer", func(t *testing.T) {
		pool, conn := newDB(t)
		d := &gtxDB{}
		snap, err := catalog.New(pool, nil).GetInTx(context.Background(), gtxOpen(t, d), subID)
		checkGetFail(t, snap, err, catalog.ErrDenied)
		if q, _, _ := d.counts(); q != 0 || conn.n != 0 {
			t.Fatalf("q=%d pool=%d", q, conn.n)
		}
	})
}

func TestGetInTxFailuresLeaveCallerOwnedTxOpenAndNeverUsePool(t *testing.T) {
	cases := map[string]struct {
		queryErr error
		want     error
	}{
		"sql error":       {queryErr: errors.New(leakWord), want: catalog.ErrUnavailable},
		"missing or held": {want: catalog.ErrNotFound},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			pool, conn := newDB(t)
			p := allow()
			d := &gtxDB{queryErr: c.queryErr}
			tx := gtxOpen(t, d)
			s := catalog.New(pool, p.fn())
			for i := 1; i <= 2; i++ {
				snap, err := s.GetInTx(context.Background(), tx, subID)
				checkGetFail(t, snap, err, c.want)
				if p.calls != i { // one fresh authorization per call, none cached
					t.Fatalf("call %d: authorize calls = %d", i, p.calls)
				}
			}
			if _, cm, rb := d.counts(); cm != 0 || rb != 0 {
				t.Fatalf("callee ended the caller's tx: commits=%d rollbacks=%d", cm, rb)
			}
			if conn.n != 0 {
				t.Fatalf("pool used %d times", conn.n)
			}
			if err := tx.Rollback(); err != nil { // still the caller's to end
				t.Fatalf("caller tx not usable: %v", err)
			}
		})
	}
}

func TestGetInTxClosedTxIsUnavailable(t *testing.T) {
	for name, end := range map[string]func(*sql.Tx) error{
		"committed":   (*sql.Tx).Commit,
		"rolled back": (*sql.Tx).Rollback,
	} {
		t.Run(name, func(t *testing.T) {
			pool, conn := newDB(t)
			p := allow()
			d := &gtxDB{}
			tx := gtxOpen(t, d)
			if err := end(tx); err != nil {
				t.Fatal(err)
			}
			snap, err := catalog.New(pool, p.fn()).GetInTx(context.Background(), tx, subID)
			checkGetFail(t, snap, err, catalog.ErrUnavailable)
			if q, _, _ := d.counts(); q != 0 {
				t.Fatalf("closed tx reached the driver: %d", q)
			}
			if conn.n != 0 {
				t.Fatalf("pool fallback used %d times", conn.n)
			}
		})
	}
}
