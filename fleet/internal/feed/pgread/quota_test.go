package pgread

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

// Tiny scripted driver: one step per guard statement. With echo the driver
// reflects the queried subscription and epoch arguments as columns 0 and 1.
type qgStep struct {
	cols     []string
	rows     [][]driver.Value
	echo     bool
	queryErr error
	nextErr  error // returned instead of io.EOF after the rows
	closeErr error
	onRow    func() // runs when the first row is delivered
}

type qgDB struct {
	steps              []qgStep
	sqls               []string
	args               [][]driver.NamedValue
	commits, rollbacks int
}

type (
	qgConn struct{ d *qgDB }
	qgTx   struct{ d *qgDB }
	qgRows struct {
		s    qgStep
		rows [][]driver.Value
		next int
	}
)

func (d *qgDB) Connect(context.Context) (driver.Conn, error) { return qgConn{d}, nil }
func (d *qgDB) Driver() driver.Driver                        { return nil }
func (c qgConn) Prepare(string) (driver.Stmt, error)         { return nil, errors.New("unsupported") }
func (c qgConn) Close() error                                { return nil }
func (c qgConn) Begin() (driver.Tx, error)                   { return qgTx{c.d}, nil }

// BeginTx accepts only the guard's required mode: read-only repeatable read.
// A canceled begin context is refused so no tx is handed out that database/sql
// would immediately roll back from its own goroutine (which would race with
// the unsynchronized commit/rollback counters).
func (c qgConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Isolation != driver.IsolationLevel(sql.LevelRepeatableRead) {
		return nil, errors.New("qg: unexpected isolation level " + strconv.Itoa(int(opts.Isolation)))
	}
	if !opts.ReadOnly {
		return nil, errors.New("qg: tx must be read-only")
	}
	return qgTx{c.d}, nil
}
func (t qgTx) Commit() error   { t.d.commits++; return nil }
func (t qgTx) Rollback() error { t.d.rollbacks++; return nil }

func (c qgConn) QueryContext(_ context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	d := c.d
	if q == "qg ping" {
		return &qgRows{}, nil
	}
	i := len(d.sqls)
	d.sqls = append(d.sqls, q)
	d.args = append(d.args, append([]driver.NamedValue(nil), a...))
	if i >= len(d.steps) {
		return nil, errors.New("unscripted")
	}
	s := d.steps[i]
	if s.queryErr != nil {
		return nil, s.queryErr
	}
	rows := make([][]driver.Value, len(s.rows))
	for j, r := range s.rows {
		rows[j] = append([]driver.Value(nil), r...)
		if s.echo && len(a) == 2 && len(r) >= 2 {
			rows[j][0], rows[j][1] = a[0].Value, a[1].Value
		}
	}
	return &qgRows{s: s, rows: rows}, nil
}

func (r *qgRows) Columns() []string {
	if r.s.cols == nil {
		return qgCols
	}
	return r.s.cols
}
func (r *qgRows) Close() error { return r.s.closeErr }
func (r *qgRows) Next(dest []driver.Value) error {
	if r.next < len(r.rows) {
		copy(dest, r.rows[r.next])
		if r.next == 0 && r.s.onRow != nil {
			r.s.onRow()
		}
		r.next++
		return nil
	}
	if r.s.nextErr != nil {
		return r.s.nextErr
	}
	return io.EOF
}

const (
	qgSub   = "123e4567-e89b-12d3-a456-426614174000"
	qgOther = "723e4567-e89b-12d3-a456-426614174099"
	qgMax   = math.MaxInt64
)

var qgCols = []string{"subscription_id", "epoch", "quota", "spent", "reserved", "quarantined"}

func qgProof(quota string) UsageProof {
	var p UsageProof
	p.ok = true
	p.key = handoff.PublicationKey{Scope: delivery.ReadKey{SubscriptionID: qgSub}}
	p.receipt = feed.Receipt{SubscriptionID: qgSub, Header: feed.Header{QuotaBytes: quota}}
	p.epoch = 11
	return p
}

func qgEnt(quota string, reasons ...string) feed.Entitlement {
	return feed.Entitlement{SubscriptionID: qgSub, EntitlementRevision: "7", QuotaBytes: quota,
		PendingDurationMs: "5", Enabled: true, DisableReasons: reasons}
}

// qgRow is an echoing step with one ledger row; quota is int64 or nil.
func qgRow(quota any, spent, reserved, quarantined int64) qgStep {
	return qgStep{echo: true, rows: [][]driver.Value{{qgSub, int64(11), quota, spent, reserved, quarantined}}}
}

func qgGuard(t *testing.T, ctx context.Context, p UsageProof, e feed.Entitlement, steps ...qgStep) (feed.Entitlement, bool, *qgDB) {
	t.Helper()
	d := &qgDB{steps: steps}
	db := sql.OpenDB(d)
	t.Cleanup(func() { db.Close() })
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := quotaGuard(ctx, tx, p, e)
	if len(d.sqls) > 1 {
		t.Fatalf("guard issued %d queries", len(d.sqls))
	}
	if d.commits != 0 || d.rollbacks != 0 {
		t.Fatalf("guard ended the caller's tx: commits=%d rollbacks=%d", d.commits, d.rollbacks)
	}
	rs, err := tx.QueryContext(context.Background(), "qg ping")
	if err != nil {
		t.Fatalf("tx unusable after guard: %v", err)
	}
	rs.Close()
	if err := tx.Rollback(); err != nil || d.rollbacks != 1 {
		t.Fatalf("caller rollback: err=%v rollbacks=%d", err, d.rollbacks)
	}
	return got, ok, d
}

func TestQuotaGuardAccepts(t *testing.T) {
	const ex = "QUOTA_EXHAUSTED"
	cases := []struct {
		name    string
		quota   string
		reasons []string
		step    qgStep
		want    []string // expected reasons
	}{
		{"finite remaining", "20", []string{"A"}, qgRow(int64(20), 10, 0, 0), []string{"A"}},
		{"finite nil reasons untouched", "20", nil, qgRow(int64(20), 19, 0, 0), nil},
		{"fully reserved not exhausted", "20", nil, qgRow(int64(20), 17, 3, 0), nil},
		{"fully quarantined not exhausted", "20", nil, qgRow(int64(20), 15, 0, 5), nil},
		{"reserved+quarantined exactly full", "20", nil, qgRow(int64(20), 0, 10, 10), nil},
		{"reserved 1 left", "20", nil, qgRow(int64(20), 19, 1, 0), nil},
		{"exhausted appends", "20", []string{"A"}, qgRow(int64(20), 20, 0, 0), []string{"A", ex}},
		{"exhausted nil reasons", "20", nil, qgRow(int64(20), 20, 0, 0), []string{ex}},
		{"exhausted already present once", "20", []string{"A", ex}, qgRow(int64(20), 20, 0, 0), []string{"A", ex}},
		{"present not cleared when not exhausted", "20", []string{ex}, qgRow(int64(20), 3, 0, 0), []string{ex}},
		{"zero quota zero spent exhausted", "0", nil, qgRow(int64(0), 0, 0, 0), []string{ex}},
		{"int64 max exhausted", strconv.FormatInt(qgMax, 10), nil, qgRow(int64(qgMax), qgMax, 0, 0), []string{ex}},
		{"int64 max one reserved", strconv.FormatInt(qgMax, 10), nil, qgRow(int64(qgMax), qgMax-1, 1, 0), nil},
		{"int64 max one quarantined", strconv.FormatInt(qgMax, 10), nil, qgRow(int64(qgMax), qgMax-1, 0, 1), nil},
		{"int64 max all reserved", strconv.FormatInt(qgMax, 10), nil, qgRow(int64(qgMax), 0, qgMax, 0), nil},
		{"unlimited", "", []string{"A"}, qgRow(nil, 12345, 0, 0), []string{"A"}},
		{"unlimited huge spent", "", nil, qgRow(nil, qgMax, 0, 0), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := qgEnt(c.quota, c.reasons...)
			if c.reasons != nil {
				e.DisableReasons = append(make([]string, 0, len(c.reasons)+3), c.reasons...)
			}
			orig := append([]string(nil), e.DisableReasons...)
			spare := e.DisableReasons[:cap(e.DisableReasons)]
			for i := len(orig); i < len(spare); i++ {
				spare[i] = "sentinel"
			}
			got, ok, d := qgGuard(t, context.Background(), qgProof(c.quota), e, c.step)
			if !ok {
				t.Fatal("refused")
			}
			if len(d.sqls) != 1 || len(d.args[0]) != 2 ||
				d.args[0][0].Value != qgSub || d.args[0][1].Value != int64(11) {
				t.Fatalf("query identity: %v %v", d.sqls, d.args)
			}
			want := e
			want.DisableReasons = c.want
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v want %+v", got, want)
			}
			if !reflect.DeepEqual(e.DisableReasons, orig) || !reflect.DeepEqual(e.DisableReasons[:cap(e.DisableReasons)][len(orig):], spare[len(orig):]) {
				t.Fatal("input reasons mutated")
			}
			for i := len(orig); i < len(spare); i++ {
				if spare[i] != "sentinel" {
					t.Fatal("spare capacity written")
				}
			}
			if len(got.DisableReasons) > 0 && len(orig) > 0 {
				got.DisableReasons[0] = "changed"
				if e.DisableReasons[0] != orig[0] {
					t.Fatal("result aliases input")
				}
			}
		})
	}
	t.Run("disabled owner stays disabled", func(t *testing.T) {
		e := qgEnt("20", "A")
		e.Enabled = false
		got, ok, _ := qgGuard(t, context.Background(), qgProof("20"), e, qgRow(int64(20), 20, 0, 0))
		if !ok || got.Enabled || !reflect.DeepEqual(got.DisableReasons, []string{"A", ex}) {
			t.Fatalf("got %+v ok=%v", got, ok)
		}
	})
}

func TestQuotaGuardRefuses(t *testing.T) {
	q := strconv.FormatInt(qgMax, 10)
	cases := []struct {
		name string
		p    func(*UsageProof)
		e    func(*feed.Entitlement)
		step qgStep
	}{
		{"row subscription differs", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.echo = false; s.rows[0][0] = qgOther; return s }()},
		{"row subscription upper-case", nil, nil, func() qgStep {
			s := qgRow(int64(20), 1, 0, 0)
			s.echo = false
			s.rows[0][0] = strings.ToUpper(qgSub)
			return s
		}()},
		{"row epoch differs", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.echo = false; s.rows[0][1] = int64(12); return s }()},
		{"row quota differs from owner", nil, nil, qgRow(int64(21), 1, 0, 0)},
		{"row quota differs lower", nil, nil, qgRow(int64(19), 1, 0, 0)},
		{"finite owner NULL row quota", nil, nil, qgRow(nil, 1, 0, 0)},
		{"unlimited owner finite row", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "" }, func(e *feed.Entitlement) { e.QuotaBytes = "" }, qgRow(int64(20), 1, 0, 0)},
		{"unlimited reserved", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "" }, func(e *feed.Entitlement) { e.QuotaBytes = "" }, qgRow(nil, 1, 1, 0)},
		{"unlimited quarantined", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "" }, func(e *feed.Entitlement) { e.QuotaBytes = "" }, qgRow(nil, 1, 0, 1)},
		{"receipt quota differs from owner", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "21" }, nil, qgRow(int64(20), 1, 0, 0)},
		{"receipt unlimited owner finite", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "" }, nil, qgRow(int64(20), 1, 0, 0)},
		{"receipt finite owner unlimited", nil, func(e *feed.Entitlement) { e.QuotaBytes = "" }, qgRow(nil, 1, 0, 0)},
		{"owner subscription differs", nil, func(e *feed.Entitlement) { e.SubscriptionID = qgOther }, qgRow(int64(20), 1, 0, 0)},
		{"owner subscription empty", nil, func(e *feed.Entitlement) { e.SubscriptionID = "" }, qgRow(int64(20), 1, 0, 0)},
		{"receipt subscription differs", func(p *UsageProof) { p.receipt.SubscriptionID = qgOther }, nil, qgRow(int64(20), 1, 0, 0)},
		{"key subscription differs", func(p *UsageProof) { p.key.Scope.SubscriptionID = qgOther }, nil, qgRow(int64(20), 1, 0, 0)},
		{"proof not ok", func(p *UsageProof) { p.ok = false }, nil, qgRow(int64(20), 1, 0, 0)},
		{"epoch beyond int64", func(p *UsageProof) { p.epoch = 1 << 63 }, nil, qgRow(int64(20), 1, 0, 0)},
		{"owner quota plus sign", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "+20" }, func(e *feed.Entitlement) { e.QuotaBytes = "+20" }, qgRow(int64(20), 1, 0, 0)},
		{"owner quota fraction", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "20.0" }, func(e *feed.Entitlement) { e.QuotaBytes = "20.0" }, qgRow(int64(20), 1, 0, 0)},
		{"owner quota exponent", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "2e1" }, func(e *feed.Entitlement) { e.QuotaBytes = "2e1" }, qgRow(int64(20), 1, 0, 0)},
		{"owner quota negative", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "-1" }, func(e *feed.Entitlement) { e.QuotaBytes = "-1" }, qgRow(int64(-1), 0, 0, 0)},
		{"owner quota beyond int64", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "9223372036854775808" }, func(e *feed.Entitlement) { e.QuotaBytes = "9223372036854775808" }, qgRow(int64(qgMax), 0, 0, 0)},
		{"negative quota row", nil, nil, qgRow(int64(-20), 0, 0, 0)},
		{"negative spent", nil, nil, qgRow(int64(20), -1, 0, 0)},
		{"negative reserved", nil, nil, qgRow(int64(20), 1, -1, 0)},
		{"negative quarantined", nil, nil, qgRow(int64(20), 1, 0, -1)},
		{"spent above quota", nil, nil, qgRow(int64(20), 21, 0, 0)},
		{"spent+reserved above quota", nil, nil, qgRow(int64(20), 15, 6, 0)},
		{"spent+quarantined above quota", nil, nil, qgRow(int64(20), 15, 0, 6)},
		{"reserved+quarantined above quota", nil, nil, qgRow(int64(20), 0, 11, 10)},
		{"all three above quota", nil, nil, qgRow(int64(20), 7, 7, 7)},
		{"max spent plus one reserved", func(p *UsageProof) { p.receipt.Header.QuotaBytes = q }, func(e *feed.Entitlement) { e.QuotaBytes = q }, qgRow(int64(qgMax), qgMax, 1, 0)},
		{"max reserved plus max quarantined overflow", func(p *UsageProof) { p.receipt.Header.QuotaBytes = q }, func(e *feed.Entitlement) { e.QuotaBytes = q }, qgRow(int64(qgMax), 0, qgMax, qgMax)},
		{"max all overflow", func(p *UsageProof) { p.receipt.Header.QuotaBytes = q }, func(e *feed.Entitlement) { e.QuotaBytes = q }, qgRow(int64(qgMax), qgMax, qgMax, qgMax)},
		{"unlimited negative spent", func(p *UsageProof) { p.receipt.Header.QuotaBytes = "" }, func(e *feed.Entitlement) { e.QuotaBytes = "" }, qgRow(nil, -1, 0, 0)},
		{"NULL spent", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.rows[0][3] = nil; return s }()},
		{"NULL reserved", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.rows[0][4] = nil; return s }()},
		{"NULL quarantined", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.rows[0][5] = nil; return s }()},
		{"float quota", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.rows[0][2] = float64(20); return s }()},
		{"float spent", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.rows[0][3] = float64(1); return s }()},
		{"string spent", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.rows[0][3] = "abc"; return s }()},
		{"bool reserved", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.rows[0][4] = true; return s }()},
		{"no row", nil, nil, qgStep{}},
		{"two identical rows", nil, nil, func() qgStep {
			s := qgRow(int64(20), 1, 0, 0)
			s.rows = append(s.rows, append([]driver.Value(nil), s.rows[0]...))
			return s
		}()},
		{"two differing rows", nil, nil, func() qgStep {
			s := qgRow(int64(20), 1, 0, 0)
			s.echo = false
			s.rows[0][1] = int64(11)
			s.rows = append(s.rows, []driver.Value{qgSub, int64(12), int64(20), int64(1), int64(0), int64(0)})
			return s
		}()},
		{"too few columns", nil, nil, qgStep{cols: qgCols[:5], rows: [][]driver.Value{{qgSub, int64(11), int64(20), int64(1), int64(0)}}}},
		{"too many columns", nil, nil, qgStep{cols: append(append([]string(nil), qgCols...), "x"), rows: [][]driver.Value{{qgSub, int64(11), int64(20), int64(1), int64(0), int64(0), int64(0)}}}},
		{"query error", nil, nil, qgStep{queryErr: errors.New("boom")}},
		{"iteration error after row", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.nextErr = errors.New("boom"); return s }()},
		{"iteration error no row", nil, nil, qgStep{nextErr: errors.New("boom")}},
		{"close error", nil, nil, func() qgStep { s := qgRow(int64(20), 1, 0, 0); s.closeErr = errors.New("boom"); return s }()},
		{"close error exhausted", nil, nil, func() qgStep { s := qgRow(int64(20), 20, 0, 0); s.closeErr = errors.New("boom"); return s }()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, e := qgProof("20"), qgEnt("20", "A")
			if c.p != nil {
				c.p(&p)
			}
			if c.e != nil {
				c.e(&e)
			}
			got, ok, _ := qgGuard(t, context.Background(), p, e, c.step)
			if ok || !reflect.DeepEqual(got, feed.Entitlement{}) {
				t.Fatalf("not refused: %+v %v", got, ok)
			}
		})
	}
	t.Run("nil query step unscripted", func(t *testing.T) {
		got, ok, _ := qgGuard(t, context.Background(), qgProof("20"), qgEnt("20"))
		if ok || !reflect.DeepEqual(got, feed.Entitlement{}) {
			t.Fatalf("not refused: %+v %v", got, ok)
		}
	})
}

func TestQuotaGuardContextAndTx(t *testing.T) {
	zero := feed.Entitlement{}
	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, ok, d := qgGuard(t, ctx, qgProof("20"), qgEnt("20"), qgRow(int64(20), 20, 0, 0))
		if ok || !reflect.DeepEqual(got, zero) {
			t.Fatalf("not refused: %+v %v", got, ok)
		}
		_ = d
	})
	t.Run("canceled while reading", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := qgRow(int64(20), 20, 0, 0)
		s.onRow = cancel
		got, ok, _ := qgGuard(t, ctx, qgProof("20"), qgEnt("20"), s)
		if ok || !reflect.DeepEqual(got, zero) {
			t.Fatalf("not refused: %+v %v", got, ok)
		}
	})
	t.Run("nil context", func(t *testing.T) {
		var ctx context.Context
		got, ok, d := qgGuard(t, ctx, qgProof("20"), qgEnt("20"), qgRow(int64(20), 1, 0, 0))
		if ok || !reflect.DeepEqual(got, zero) || len(d.sqls) != 0 {
			t.Fatalf("not refused: %+v %v", got, ok)
		}
	})
	t.Run("nil tx", func(t *testing.T) {
		got, ok := quotaGuard(context.Background(), nil, qgProof("20"), qgEnt("20"))
		if ok || !reflect.DeepEqual(got, zero) {
			t.Fatalf("not refused: %+v %v", got, ok)
		}
	})
	t.Run("zero proof", func(t *testing.T) {
		got, ok, d := qgGuard(t, context.Background(), UsageProof{}, qgEnt("20"), qgRow(int64(20), 1, 0, 0))
		if ok || !reflect.DeepEqual(got, zero) || len(d.sqls) != 0 {
			t.Fatalf("not refused: %+v %v", got, ok)
		}
	})
}
