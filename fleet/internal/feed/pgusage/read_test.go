package pgusage_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// Synthetic in-memory database/sql/driver: no real connection or driver import.
type fake struct {
	cols      []string
	rows      [][]driver.Value
	queryErr  error
	nextErr   error
	closeErr  error
	atEOF     func()
	queries   int
	args      []driver.NamedValue
	opened    int
	closed    int
	commits   int
	rollbacks int
}

type conn struct{ f *fake }
type tx struct{ f *fake }
type rows struct {
	f *fake
	i int
}

func (c *fake) Connect(context.Context) (driver.Conn, error) { return conn{c}, nil }
func (c *fake) Driver() driver.Driver                        { return nil }
func (c conn) Prepare(string) (driver.Stmt, error)           { return nil, errors.New("unsupported") }
func (c conn) Close() error                                  { return nil }
func (c conn) Begin() (driver.Tx, error)                     { return tx{c.f}, nil }
func (t tx) Commit() error                                   { t.f.commits++; return nil }
func (t tx) Rollback() error                                 { t.f.rollbacks++; return nil }
func (c conn) QueryContext(_ context.Context, _ string, a []driver.NamedValue) (driver.Rows, error) {
	c.f.queries++
	c.f.args = a
	if c.f.queryErr != nil {
		return nil, c.f.queryErr
	}
	c.f.opened++
	return &rows{f: c.f}, nil
}
func (r *rows) Columns() []string { return r.f.cols }
func (r *rows) Close() error      { r.f.closed++; return r.f.closeErr }
func (r *rows) Next(dest []driver.Value) error {
	if r.i < len(r.f.rows) {
		copy(dest, r.f.rows[r.i])
		r.i++
		return nil
	}
	if r.f.atEOF != nil {
		r.f.atEOF()
	}
	if r.f.nextErr != nil {
		return r.f.nextErr
	}
	return io.EOF
}

var cols = []string{"subscription_id", "epoch", "spent", "up", "down", "observed_at_ns"}

const (
	sub    = "123e4567-e89b-12d3-a456-426614174000"
	other  = "123e4567-e89b-12d3-a456-426614174001"
	secret = "synthetic-secret-detail"
	obsNS  = int64(1_700_000_000_000_000_000)
)

var asOf = time.Unix(2_000_000_000, 0)

func rw(s string, e, spent int64, up, down string, ts any) []driver.Value {
	return []driver.Value{s, e, spent, up, down, ts}
}

func TestRead(t *testing.T) {
	obs := time.Unix(0, obsNS).UTC()
	ok := func(spent int64, up, down string, ts any) [][]driver.Value {
		return [][]driver.Value{rw(sub, 7, spent, up, down, ts)}
	}
	max := int64(math.MaxInt64)
	maxS := "9223372036854775807"
	tests := []struct {
		name string
		f    fake
		want feed.Usage
		fail bool
	}{
		{name: "exact", f: fake{rows: ok(15, "10", "5", obsNS)}, want: feed.Usage{UpBytes: "10", DownBytes: "5", ObservedAt: obs}},
		{name: "exact observation at asOf", f: fake{rows: ok(1, "1", "0", asOf.UnixNano())}, want: feed.Usage{UpBytes: "1", DownBytes: "0", ObservedAt: asOf.UTC()}},
		{name: "exact max", f: fake{rows: ok(max, maxS, "0", obsNS)}, want: feed.Usage{UpBytes: maxS, DownBytes: "0", ObservedAt: obs}},
		{name: "usage gap", f: fake{rows: ok(20, "10", "5", obsNS)}, want: feed.Usage{Reason: "USAGE_GAP"}},
		{name: "usage gap without events", f: fake{rows: ok(5, "0", "0", nil)}, want: feed.Usage{Reason: "USAGE_GAP"}},
		{name: "not observed", f: fake{rows: ok(0, "0", "0", nil)}, want: feed.Usage{Reason: "NOT_OBSERVED"}},
		{name: "query error", f: fake{queryErr: errors.New(secret)}, fail: true},
		{name: "next error", f: fake{rows: ok(15, "10", "5", obsNS), nextErr: errors.New(secret)}, fail: true},
		{name: "close error", f: fake{rows: ok(15, "10", "5", obsNS), closeErr: errors.New(secret)}, fail: true},
		{name: "no rows", f: fake{}, fail: true},
		{name: "duplicate rows", f: fake{rows: append(ok(15, "10", "5", obsNS), ok(15, "10", "5", obsNS)...)}, fail: true},
		{name: "too few columns", f: fake{cols: cols[:5], rows: [][]driver.Value{rw(sub, 7, 0, "0", "0", nil)[:5]}}, fail: true},
		{name: "too many columns", f: fake{cols: append(append([]string{}, cols...), "x"), rows: [][]driver.Value{append(rw(sub, 7, 0, "0", "0", nil), "x")}}, fail: true},
		{name: "wrong subscription", f: fake{rows: [][]driver.Value{rw(other, 7, 0, "0", "0", nil)}}, fail: true},
		{name: "wrong epoch", f: fake{rows: [][]driver.Value{rw(sub, 8, 0, "0", "0", nil)}}, fail: true},
		{name: "epoch wrong type", f: fake{rows: [][]driver.Value{rw(sub, 0, 0, "0", "0", nil)[:1:1]}}, fail: true},
		{name: "negative spent", f: fake{rows: ok(-1, "0", "0", nil)}, fail: true},
		{name: "negative time", f: fake{rows: ok(1, "1", "0", int64(-1))}, fail: true},
		{name: "future time", f: fake{rows: ok(1, "1", "0", asOf.UnixNano()+1)}, fail: true},
		{name: "sum without time", f: fake{rows: ok(5, "1", "0", nil)}, fail: true},
		{name: "totals exceed spent", f: fake{rows: ok(14, "10", "5", obsNS)}, fail: true},
		{name: "unsigned overflow", f: fake{rows: ok(max, "18446744073709551615", "18446744073709551615", obsNS)}, fail: true},
		{name: "beyond uint64", f: fake{rows: ok(max, "18446744073709551616", "0", obsNS)}, fail: true},
		{name: "malformed gap", f: fake{rows: ok(20, "010", "5", obsNS)}, fail: true},
		{name: "malformed gap time", f: fake{rows: ok(20, "10", "5", int64(-5))}, fail: true},
		{name: "cancel after read", f: fake{rows: ok(15, "10", "5", obsNS)}, fail: true},
	}
	for _, bad := range []string{"", "01", "+1", "-1", " 1", "1 ", "1a", "1.0", "٣"} {
		tests = append(tests, struct {
			name string
			f    fake
			want feed.Usage
			fail bool
		}{name: "noncanonical " + bad, f: fake{rows: ok(15, bad, "0", obsNS)}, fail: true})
		tests = append(tests, struct {
			name string
			f    fake
			want feed.Usage
			fail bool
		}{name: "noncanonical down " + bad, f: fake{rows: ok(15, "0", bad, obsNS)}, fail: true})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.f
			if f.cols == nil {
				f.cols = cols
			}
			db := sql.OpenDB(&f)
			defer db.Close()
			db.SetMaxOpenConns(1)
			dbTx, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal("begin")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.name == "cancel after read" {
				f.atEOF = cancel
			}
			got, err := pgusage.Read(ctx, dbTx, sub, 7, asOf)
			if tc.fail {
				if err != feed.ErrUntrustedSnapshot || got != (feed.Usage{}) {
					t.Fatalf("want exact untrusted failure, got %+v / %v", got, err)
				}
				if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), sub) {
					t.Fatal("error leaks detail")
				}
			} else if err != nil || !sameUsage(got, tc.want) {
				t.Fatalf("got %+v / %v, want %+v", got, err, tc.want)
			}
			if f.queries != 1 {
				t.Fatalf("queries = %d, want 1", f.queries)
			}
			if f.opened != f.closed {
				t.Fatalf("rows opened %d closed %d", f.opened, f.closed)
			}
			if len(f.args) != 2 || f.args[0].Value != sub || f.args[1].Value != int64(7) {
				t.Fatalf("args = %+v, want [string int64]", f.args)
			}
			if f.commits != 0 || f.rollbacks != 0 {
				t.Fatal("Read must not end the transaction")
			}
			if err := dbTx.Rollback(); err != nil || f.rollbacks != 1 {
				t.Fatalf("caller must still own tx: %v", err)
			}
		})
	}
}

func sameUsage(a, b feed.Usage) bool {
	return a.UpBytes == b.UpBytes && a.DownBytes == b.DownBytes && a.Reason == b.Reason &&
		a.ObservedAt.Equal(b.ObservedAt) && (a.ObservedAt.IsZero() || a.ObservedAt.Location() == time.UTC)
}

func TestReadEpochZeroAndTimestampZero(t *testing.T) {
	f := &fake{cols: cols, rows: [][]driver.Value{rw(sub, 0, 3, "3", "0", int64(0))}}
	db := sql.OpenDB(f)
	defer db.Close()
	dbTx, _ := db.BeginTx(context.Background(), nil)
	defer dbTx.Rollback()
	got, err := pgusage.Read(context.Background(), dbTx, sub, 0, time.Unix(0, 0))
	want := feed.Usage{UpBytes: "3", DownBytes: "0", ObservedAt: time.Unix(0, 0).UTC()}
	if err != nil || !sameUsage(got, want) || got.ObservedAt.IsZero() {
		t.Fatalf("got %+v / %v", got, err)
	}
	if f.args[1].Value != int64(0) {
		t.Fatal("epoch arg")
	}
}

func TestReadRejectsBeforeSQL(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	var nilCtx context.Context
	f := &fake{cols: cols}
	db := sql.OpenDB(f)
	defer db.Close()
	dbTx, _ := db.BeginTx(context.Background(), nil)
	defer dbTx.Rollback()
	bg := context.Background()
	tests := []struct {
		name  string
		ctx   context.Context
		tx    *sql.Tx
		sub   string
		epoch uint64
		asOf  time.Time
	}{
		{"nil ctx", nilCtx, dbTx, sub, 1, asOf},
		{"canceled", canceled, dbTx, sub, 1, asOf},
		{"nil tx", bg, nil, sub, 1, asOf},
		{"empty subscription", bg, dbTx, "", 1, asOf},
		{"uppercase", bg, dbTx, strings.ToUpper(sub), 1, asOf},
		{"braced", bg, dbTx, "{" + sub + "}", 1, asOf},
		{"no hyphens", bg, dbTx, strings.ReplaceAll(sub, "-", ""), 1, asOf},
		{"version 0", bg, dbTx, "123e4567-e89b-02d3-a456-426614174000", 1, asOf},
		{"version 9", bg, dbTx, "123e4567-e89b-92d3-a456-426614174000", 1, asOf},
		{"epoch too large", bg, dbTx, sub, math.MaxInt64 + 1, asOf},
		{"zero time", bg, dbTx, sub, 1, time.Time{}},
		{"before unix epoch", bg, dbTx, sub, 1, time.Unix(-1, 0)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pgusage.Read(tc.ctx, tc.tx, tc.sub, tc.epoch, tc.asOf)
			if err != feed.ErrUntrustedSnapshot || got != (feed.Usage{}) {
				t.Fatalf("got %+v / %v", got, err)
			}
			if f.queries != 0 {
				t.Fatal("SQL issued before validation")
			}
		})
	}
}
