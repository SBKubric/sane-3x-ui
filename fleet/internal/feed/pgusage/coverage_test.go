package pgusage_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// Scripted synthetic database/sql driver: one step per statement, in order.
type cvStep struct {
	cols                        []string
	rows                        [][]driver.Value
	queryErr, nextErr, closeErr error
	onEOF                       func()
}

type cvDB struct {
	steps              []cvStep
	sqls               []string
	args               [][]driver.NamedValue
	events             []string
	commits, rollbacks int
}

type cvConn struct{ d *cvDB }
type cvTx struct{ d *cvDB }
type cvRows struct {
	d    *cvDB
	s    cvStep
	next int
}

func (d *cvDB) Connect(context.Context) (driver.Conn, error) { return cvConn{d}, nil }
func (d *cvDB) Driver() driver.Driver                        { return nil }
func (c cvConn) Prepare(string) (driver.Stmt, error)         { return nil, errors.New("unsupported") }
func (c cvConn) Close() error                                { return nil }
func (c cvConn) Begin() (driver.Tx, error)                   { return cvTx{c.d}, nil }
func (t cvTx) Commit() error                                 { t.d.commits++; return nil }
func (t cvTx) Rollback() error                               { t.d.rollbacks++; return nil }
func (c cvConn) QueryContext(_ context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	d := c.d
	i := len(d.sqls)
	d.sqls = append(d.sqls, q)
	d.args = append(d.args, a)
	d.events = append(d.events, "query")
	if i >= len(d.steps) {
		return nil, errors.New("unscripted")
	}
	if d.steps[i].queryErr != nil {
		return nil, d.steps[i].queryErr
	}
	return &cvRows{d: d, s: d.steps[i]}, nil
}
func (r *cvRows) Columns() []string { return r.s.cols }
func (r *cvRows) Close() error      { r.d.events = append(r.d.events, "close"); return r.s.closeErr }
func (r *cvRows) Next(dest []driver.Value) error {
	if r.next < len(r.s.rows) {
		copy(dest, r.s.rows[r.next])
		r.next++
		return nil
	}
	if r.s.onEOF != nil {
		r.s.onEOF()
	}
	if r.s.nextErr != nil {
		return r.s.nextErr
	}
	return io.EOF
}

const (
	cvSub   = "123e4567-e89b-12d3-a456-426614174000"
	cvChain = "223e4567-e89b-12d3-a456-426614174001"
	cvInc   = "323e4567-e89b-12d3-a456-426614174002"
	cvNode  = "423e4567-e89b-12d3-a456-426614174003"
	cvAsg   = "523e4567-e89b-12d3-a456-426614174004"
	cvInc2  = "323e4567-e89b-12d3-a456-426614174005"
)

var (
	cvAsOf     = time.Unix(2_000_000_000, 0)
	cvCovCols  = []string{"covered"}
	cvReadCols = []string{"subscription_id", "epoch", "spent", "up", "down", "observed_at_ns"}
)

func cvCov() pgusage.Coverage {
	return pgusage.Coverage{
		Subscription: cvSub, Epoch: 7,
		VerifiedAt: cvAsOf.Add(-time.Second), ValidUntil: cvAsOf.Add(time.Second),
		Reporters: []pgusage.Reporter{{Chain: cvChain, Incarnation: cvInc, Node: cvNode, Assignment: cvAsg, Generation: 3, MinAck: 5}},
	}
}

func cvCovered(v driver.Value) cvStep { return cvStep{cols: cvCovCols, rows: [][]driver.Value{{v}}} }
func cvReadOK() cvStep {
	return cvStep{cols: cvReadCols, rows: [][]driver.Value{{cvSub, int64(7), int64(0), "0", "0", nil}}}
}

func cvRun(t *testing.T, ctx context.Context, steps []cvStep, c pgusage.Coverage, asOf time.Time) (feed.Usage, error, *cvDB) {
	t.Helper()
	d := &cvDB{steps: steps}
	db := sql.OpenDB(d)
	defer db.Close()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	u, err := pgusage.ReadCovered(ctx, tx, c, asOf)
	if d.commits != 0 || d.rollbacks != 0 {
		t.Fatalf("tx ended by callee: %d/%d", d.commits, d.rollbacks)
	}
	if rerr := tx.Rollback(); rerr != nil {
		t.Fatalf("caller rollback failed: %v", rerr)
	}
	if d.commits != 0 || d.rollbacks != 1 {
		t.Fatalf("caller rollback not exactly once: %d/%d", d.commits, d.rollbacks)
	}
	return u, err, d
}

func cvRefused(t *testing.T, u feed.Usage, err error) {
	t.Helper()
	if !errors.Is(err, feed.ErrUntrustedSnapshot) || err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(u, feed.Usage{}) {
		t.Fatalf("want exact refusal, got %#v, %v", u, err)
	}
}

func TestReadCoveredSuccessAndQueryShape(t *testing.T) {
	c := cvCov()
	c.Reporters = append(c.Reporters, pgusage.Reporter{Chain: cvChain, Incarnation: cvInc2, Node: cvNode, Assignment: cvAsg, Generation: 1, MinAck: 1})
	before := append([]pgusage.Reporter(nil), c.Reporters...)
	u, err, d := cvRun(t, context.Background(), []cvStep{cvCovered(true), cvReadOK()}, c, cvAsOf)
	if err != nil || u.Reason != "NOT_OBSERVED" {
		t.Fatalf("got %#v, %v", u, err)
	}
	if !reflect.DeepEqual(d.events, []string{"query", "close", "query", "close"}) {
		t.Fatalf("events %v", d.events)
	}
	q := d.sqls[0]
	if !strings.Contains(q, "jsonb_to_recordset") || !strings.Contains(q, "$3") || strings.Contains(q, cvSub) || strings.Contains(q, cvChain) {
		t.Fatalf("bad sql %q", q)
	}
	a := d.args[0]
	if len(a) != 3 || a[0].Value != cvSub || a[1].Value != int64(7) {
		t.Fatalf("args %#v", a)
	}
	js, ok := a[2].Value.(string)
	if !ok {
		t.Fatalf("roster arg type %T", a[2].Value)
	}
	var got []map[string]any
	if err := json.Unmarshal([]byte(js), &got); err != nil || len(got) != 2 {
		t.Fatalf("roster %q: %v", js, err)
	}
	want := map[string]any{"chain": cvChain, "incarnation": cvInc, "node": cvNode, "assignment": cvAsg, "generation": float64(3), "min_ack": float64(5)}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("roster[0] %v", got[0])
	}
	if !reflect.DeepEqual(c.Reporters, before) {
		t.Fatal("caller roster mutated")
	}
}

func TestReadCoveredDelegatesRead(t *testing.T) {
	obs := int64(1_700_000_000_000_000_000)
	u, err, _ := cvRun(t, context.Background(), []cvStep{cvCovered(true),
		{cols: cvReadCols, rows: [][]driver.Value{{cvSub, int64(7), int64(10), "4", "6", obs}}}}, cvCov(), cvAsOf)
	if err != nil || u.UpBytes != "4" || u.DownBytes != "6" || !u.ObservedAt.Equal(time.Unix(0, obs)) {
		t.Fatalf("got %#v, %v", u, err)
	}
	u, err, _ = cvRun(t, context.Background(), []cvStep{cvCovered(true),
		{cols: cvReadCols, rows: [][]driver.Value{{cvSub, int64(7), int64(10), "1", "1", obs}}}}, cvCov(), cvAsOf)
	if err != nil || u.Reason != "USAGE_GAP" {
		t.Fatalf("got %#v, %v", u, err)
	}
	// Read failure is refused exactly.
	u, err, _ = cvRun(t, context.Background(), []cvStep{cvCovered(true), {cols: cvReadCols}}, cvCov(), cvAsOf)
	cvRefused(t, u, err)
}

func TestReadCoveredBoundariesAccepted(t *testing.T) {
	c := cvCov()
	c.Epoch = math.MaxInt64
	c.VerifiedAt = cvAsOf // VerifiedAt == asOf
	c.Reporters = []pgusage.Reporter{
		{Chain: cvChain, Incarnation: cvInc, Node: cvNode, Assignment: cvAsg, Generation: math.MaxInt64, MinAck: math.MaxInt64},
		{Chain: cvChain, Incarnation: cvInc2, Node: cvNode, Assignment: cvAsg, Generation: 0, MinAck: 1},
	}
	read := cvStep{cols: cvReadCols, rows: [][]driver.Value{{cvSub, int64(math.MaxInt64), int64(0), "0", "0", nil}}}
	u, err, d := cvRun(t, context.Background(), []cvStep{cvCovered(true), read}, c, cvAsOf)
	if err != nil || u.Reason != "NOT_OBSERVED" {
		t.Fatalf("got %#v, %v", u, err)
	}
	if d.args[0][1].Value != int64(math.MaxInt64) {
		t.Fatalf("epoch arg %v", d.args[0][1].Value)
	}
}

func TestReadCoveredRejectsBeforeSQL(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	var nilCtx context.Context
	mut := func(f func(*pgusage.Coverage)) pgusage.Coverage {
		c := cvCov()
		c.Reporters = append([]pgusage.Reporter(nil), c.Reporters...)
		f(&c)
		return c
	}
	rep := func(f func(*pgusage.Reporter)) pgusage.Coverage {
		return mut(func(c *pgusage.Coverage) { f(&c.Reporters[0]) })
	}
	dup := pgusage.Reporter{Chain: cvChain, Incarnation: cvInc, Node: cvInc2, Assignment: cvInc2, Generation: 9, MinAck: 9}
	cases := []struct {
		name  string
		ctx   context.Context
		c     pgusage.Coverage
		asOf  time.Time
		nilTx bool
	}{
		{"nil ctx", nilCtx, cvCov(), cvAsOf, false},
		{"nil tx", context.Background(), cvCov(), cvAsOf, true},
		{"canceled", canceled, cvCov(), cvAsOf, false},
		{"bad subscription", context.Background(), mut(func(c *pgusage.Coverage) { c.Subscription = strings.ToUpper(cvSub) }), cvAsOf, false},
		{"bad chain", context.Background(), rep(func(r *pgusage.Reporter) { r.Chain = "x" }), cvAsOf, false},
		{"bad incarnation", context.Background(), rep(func(r *pgusage.Reporter) { r.Incarnation = "x" }), cvAsOf, false},
		{"bad node", context.Background(), rep(func(r *pgusage.Reporter) { r.Node = "" }), cvAsOf, false},
		{"bad assignment", context.Background(), rep(func(r *pgusage.Reporter) { r.Assignment = cvAsg + "0" }), cvAsOf, false},
		{"epoch too big", context.Background(), mut(func(c *pgusage.Coverage) { c.Epoch = math.MaxInt64 + 1 }), cvAsOf, false},
		{"generation too big", context.Background(), rep(func(r *pgusage.Reporter) { r.Generation = math.MaxInt64 + 1 }), cvAsOf, false},
		{"min ack zero", context.Background(), rep(func(r *pgusage.Reporter) { r.MinAck = 0 }), cvAsOf, false},
		{"min ack too big", context.Background(), rep(func(r *pgusage.Reporter) { r.MinAck = math.MaxInt64 + 1 }), cvAsOf, false},
		{"zero verified", context.Background(), mut(func(c *pgusage.Coverage) { c.VerifiedAt = time.Time{} }), cvAsOf, false},
		{"pre-unix verified", context.Background(), mut(func(c *pgusage.Coverage) { c.VerifiedAt = time.Unix(-1, 0) }), cvAsOf, false},
		{"zero valid until", context.Background(), mut(func(c *pgusage.Coverage) { c.ValidUntil = time.Time{} }), cvAsOf, false},
		{"pre-unix valid until", context.Background(), mut(func(c *pgusage.Coverage) { c.ValidUntil = time.Unix(-1, 0) }), cvAsOf, false},
		{"zero asOf", context.Background(), cvCov(), time.Time{}, false},
		{"pre-unix asOf", context.Background(), cvCov(), time.Unix(-1, 0), false},
		{"asOf before verified", context.Background(), cvCov(), cvAsOf.Add(-2 * time.Second), false},
		{"asOf at valid until", context.Background(), cvCov(), cvAsOf.Add(time.Second), false},
		{"asOf after valid until", context.Background(), cvCov(), cvAsOf.Add(time.Hour), false},
		{"empty roster", context.Background(), mut(func(c *pgusage.Coverage) { c.Reporters = nil }), cvAsOf, false},
		{"duplicate stream", context.Background(), mut(func(c *pgusage.Coverage) { c.Reporters = append(c.Reporters, dup) }), cvAsOf, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &cvDB{steps: []cvStep{cvCovered(true), cvReadOK()}}
			db := sql.OpenDB(d)
			defer db.Close()
			tx, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if tc.nilTx {
				tx = nil
			}
			u, err := pgusage.ReadCovered(tc.ctx, tx, tc.c, tc.asOf)
			cvRefused(t, u, err)
			if len(d.sqls) != 0 {
				t.Fatalf("issued %d statements", len(d.sqls))
			}
		})
	}
}

func TestReadCoveredRefusesUntrustedCoverageResult(t *testing.T) {
	boom := errors.New("synthetic-secret-detail")
	cancelCtx, cancel := context.WithCancel(context.Background())
	cases := []struct {
		name string
		step cvStep
		ctx  context.Context
	}{
		{"false", cvCovered(false), nil},
		{"null", cvCovered(nil), nil},
		{"non-bool", cvCovered("maybe"), nil},
		{"no rows", cvStep{cols: cvCovCols}, nil},
		{"two rows", cvStep{cols: cvCovCols, rows: [][]driver.Value{{true}, {true}}}, nil},
		{"extra column", cvStep{cols: []string{"a", "b"}, rows: [][]driver.Value{{true, true}}}, nil},
		{"query error", cvStep{queryErr: boom}, nil},
		{"iterate error", cvStep{cols: cvCovCols, rows: [][]driver.Value{{true}}, nextErr: boom}, nil},
		{"close error", cvStep{cols: cvCovCols, rows: [][]driver.Value{{true}}, closeErr: boom}, nil},
		{"canceled while reading", cvStep{cols: cvCovCols, rows: [][]driver.Value{{true}}, onEOF: cancel}, cancelCtx},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			u, err, d := cvRun(t, ctx, []cvStep{tc.step, cvReadOK()}, cvCov(), cvAsOf)
			cvRefused(t, u, err)
			if strings.Contains(err.Error(), boom.Error()) {
				t.Fatal("leaked detail")
			}
			if len(d.sqls) != 1 {
				t.Fatalf("Read ran after refused coverage: %d statements", len(d.sqls))
			}
		})
	}
}
