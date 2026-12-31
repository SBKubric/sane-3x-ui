package pgpublish_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgpublish"
)

// ---------------------------------------------------------------------------
// Minimal synthetic database/sql/driver fake: an in-memory table with the
// primary key, UNIQUE(object_id) and UNIQUE(protected_ref) of the E08 table,
// per-connection transactions, and fault injection. No real connection, driver
// import or network.
// ---------------------------------------------------------------------------

type row [7]string

var columnNames = []string{
	"account_id", "subscription_id", "bearer_revision", "representation",
	"revision", "object_id", "protected_ref",
}

func (r row) values() []driver.Value {
	v := make([]driver.Value, 7)
	for i, s := range r {
		v[i] = s
	}
	return v
}

func samePK(a, b row) bool {
	return a[0] == b[0] && a[1] == b[1] && a[2] == b[2] && a[3] == b[3] && a[4] == b[4]
}

type pgErr struct{ state, msg string }

func (e pgErr) Error() string    { return e.msg }
func (e pgErr) SQLState() string { return e.state }

type selBehavior struct {
	rows         [][]driver.Value // non-nil overrides the table contents
	err          error
	cols         []string
	nextErr      error
	nextErrAfter int
	closeErr     error
}

type fakeDB struct {
	mu         sync.Mutex
	log        []string // begin select insert commit rollback
	begins     []driver.TxOptions
	stmts      []stmt
	committed  []row
	open       int
	openRows   int
	selects    int
	issuedRows int
	inserts    int
	commits    int
	closes     int
	violations []string

	sel        map[int]*selBehavior
	beginErr   map[int]error // by begin index
	insertErr  error
	affected   int64
	affectedFn func() (int64, error)
	commitErr  map[int]error
	rollErr    map[int]error

	onSelect func(f *fakeDB, n int) // called with f.mu held
	onInsert func(f *fakeDB, n int)
	onCommit func(f *fakeDB, n int)
}

type stmt struct {
	sql  string
	args []driver.NamedValue
}

func (f *fakeDB) violate(format string, a ...any) {
	f.violations = append(f.violations, fmt.Sprintf(format, a...))
}

func (f *fakeDB) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *fakeDB) count(ev string) int {
	n := 0
	for _, e := range f.events() {
		if e == ev {
			n++
		}
	}
	return n
}

// settle waits for every begun transaction to end; database/sql may roll back
// asynchronously after the context is cancelled.
func (f *fakeDB) settle() {
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.mu.Lock()
		o := f.open
		f.mu.Unlock()
		if o == 0 || time.Now().After(deadline) {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

type connector struct{ f *fakeDB }

func (c connector) Connect(context.Context) (driver.Conn, error) { return &conn{f: c.f}, nil }
func (c connector) Driver() driver.Driver                        { return drv{} }

type drv struct{}

func (drv) Open(string) (driver.Conn, error) { return nil, errors.New("unsupported") }

type conn struct {
	f       *fakeDB
	pending []row
}

func (c *conn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("prepare unsupported") }
func (c *conn) Close() error                        { return nil }
func (c *conn) Begin() (driver.Tx, error)           { return nil, errors.New("plain Begin unsupported") }

func (c *conn) BeginTx(_ context.Context, o driver.TxOptions) (driver.Tx, error) {
	f := c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.begins)
	f.log = append(f.log, "begin")
	f.begins = append(f.begins, o)
	if f.open > 0 || f.openRows > 0 {
		f.violate("begin while a transaction or result set is open")
	}
	if err := f.beginErr[n]; err != nil {
		return nil, err
	}
	f.open++
	c.pending = nil
	return &tx{c: c}, nil
}

func norm(q string) string { return strings.ToLower(strings.Join(strings.Fields(q), " ")) }

func (c *conn) visible() []row {
	return append(append([]row(nil), c.f.committed...), c.pending...)
}

func (c *conn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	f := c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, "select")
	f.stmts = append(f.stmts, stmt{q, append([]driver.NamedValue(nil), args...)})
	if f.openRows > 0 {
		f.violate("select while a result set is open")
	}
	if !strings.HasPrefix(norm(q), "select") || len(args) != 5 {
		f.violate("unexpected query shape: %d args", len(args))
		return nil, errors.New("bad query")
	}
	n := f.selects
	f.selects++
	if f.onSelect != nil {
		f.onSelect(f, n)
	}
	b := f.sel[n]
	if b != nil && b.err != nil {
		return nil, b.err
	}
	var rows [][]driver.Value
	if b != nil && b.rows != nil {
		rows = b.rows
	} else {
		for _, r := range c.visible() {
			ok := true
			for i := 0; i < 5; i++ {
				if args[i].Value != r[i] {
					ok = false
				}
			}
			if ok {
				rows = append(rows, r.values())
			}
		}
	}
	cols := columnNames
	rs := &rowsFake{f: f, rows: rows}
	if b != nil {
		if b.cols != nil {
			cols = b.cols
		}
		rs.nextErr, rs.nextErrAfter, rs.closeErr = b.nextErr, b.nextErrAfter, b.closeErr
	}
	rs.cols = cols
	f.openRows++
	f.issuedRows++
	return rs, nil
}

type result int64

func (r result) LastInsertId() (int64, error) { return 0, errors.New("unsupported") }
func (r result) RowsAffected() (int64, error) { return int64(r), nil }

type errResult struct{}

func (errResult) LastInsertId() (int64, error) { return 0, errors.New("unsupported") }
func (errResult) RowsAffected() (int64, error) { return 0, errors.New("synthetic-leak-marker-91f2") }

func (c *conn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	f := c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, "insert")
	f.stmts = append(f.stmts, stmt{q, append([]driver.NamedValue(nil), args...)})
	if f.openRows > 0 {
		f.violate("insert while a result set is open")
	}
	if !strings.HasPrefix(norm(q), "insert") || len(args) != 7 {
		f.violate("unexpected exec shape: %d args", len(args))
		return nil, errors.New("bad exec")
	}
	n := f.inserts
	f.inserts++
	if f.onInsert != nil {
		f.onInsert(f, n)
	}
	if f.insertErr != nil {
		return nil, f.insertErr
	}
	var r row
	for i := range r {
		s, _ := args[i].Value.(string)
		r[i] = s
	}
	for _, o := range c.visible() {
		if samePK(o, r) || o[5] == r[5] || o[6] == r[6] {
			return nil, pgErr{"23505", "duplicate key value violates unique constraint synthetic-leak-marker-91f2"}
		}
	}
	c.pending = append(c.pending, r)
	if f.affectedFn != nil {
		a, err := f.affectedFn()
		if err != nil {
			return errResult{}, nil
		}
		return result(a), nil
	}
	return result(f.affected), nil
}

type tx struct{ c *conn }

func (t *tx) Commit() error {
	f := t.c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.commits
	f.commits++
	f.log = append(f.log, "commit")
	if f.openRows > 0 {
		f.violate("commit while a result set is open")
	}
	if f.onCommit != nil {
		f.onCommit(f, n)
	}
	f.open--
	if err := f.commitErr[n]; err != nil {
		t.c.pending = nil
		return err
	}
	f.committed = append(f.committed, t.c.pending...)
	t.c.pending = nil
	return nil
}

func (t *tx) Rollback() error {
	f := t.c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.count0("rollback")
	f.log = append(f.log, "rollback")
	f.open--
	t.c.pending = nil
	return f.rollErr[n]
}

func (f *fakeDB) count0(ev string) int {
	n := 0
	for _, e := range f.log {
		if e == ev {
			n++
		}
	}
	return n
}

type rowsFake struct {
	f            *fakeDB
	cols         []string
	rows         [][]driver.Value
	i            int
	nextErr      error
	nextErrAfter int
	closeErr     error
}

func (r *rowsFake) Columns() []string { return r.cols }
func (r *rowsFake) Close() error {
	r.f.mu.Lock()
	r.f.openRows--
	r.f.closes++
	r.f.mu.Unlock()
	return r.closeErr
}
func (r *rowsFake) Next(dest []driver.Value) error {
	if r.nextErr != nil && r.i >= r.nextErrAfter {
		return r.nextErr
	}
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

// ---------------------------------------------------------------------------
// Fixtures and harness.
// ---------------------------------------------------------------------------

const (
	acct      = "0b7c9d2e-4f31-4a6b-8c5d-1e2f3a4b5c6d"
	subID     = "6f1d2c3b-4a59-5e8f-9a0b-7c6d5e4f3a2b"
	otherUUID = "3c9e7a10-52bd-4f68-b1a7-90c4d2e8f651"
	refID     = "a1b2c3d4-e5f6-4789-8abc-def012345678"
	otherRef  = "d4c3b2a1-6f5e-4987-9cba-876543210fed"
	marker    = "synthetic-leak-marker-91f2"
)

func baseKey() handoff.PublicationKey {
	return handoff.PublicationKey{
		Scope:    delivery.ReadKey{AccountID: acct, SubscriptionID: subID, BearerRevision: "7", Representation: "vless-list"},
		Revision: "12",
		ObjectID: "obj-" + marker,
	}
}

func rowOf(k handoff.PublicationKey, ref string) row {
	return row{k.Scope.AccountID, k.Scope.SubscriptionID, k.Scope.BearerRevision, k.Scope.Representation, k.Revision, k.ObjectID, ref}
}

type harness struct {
	t   *testing.T
	f   *fakeDB
	db  *sql.DB
	key handoff.PublicationKey
	ref string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	f := &fakeDB{affected: 1, sel: map[int]*selBehavior{}}
	db := sql.OpenDB(connector{f})
	db.SetMaxOpenConns(2)
	t.Cleanup(func() { _ = db.Close() })
	return &harness{t: t, f: f, db: db, key: baseKey(), ref: refID}
}

func (h *harness) row() row { return rowOf(h.key, h.ref) }

func (h *harness) seed(r row) {
	h.f.mu.Lock()
	h.f.committed = append(h.f.committed, r)
	h.f.mu.Unlock()
}

func (h *harness) stored() []row {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	return append([]row(nil), h.f.committed...)
}

func (h *harness) run() error { return h.runCtx(context.Background()) }

func (h *harness) runCtx(ctx context.Context) error {
	err := pgpublish.Record(ctx, h.db, h.key, h.ref)
	h.f.settle()
	h.checkInvariants()
	return err
}

func (h *harness) checkInvariants() {
	h.t.Helper()
	f := h.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.violations) > 0 {
		h.t.Errorf("protocol violations: %v", f.violations)
	}
	if f.openRows != 0 || f.closes != f.issuedRows {
		h.t.Errorf("result sets not closed: open=%d closes=%d issued=%d selects=%d", f.openRows, f.closes, f.issuedRows, f.selects)
	}
	if f.open != 0 {
		h.t.Errorf("transaction left open: %d", f.open)
	}
	values := []string{acct, subID, h.key.Scope.Representation, h.key.ObjectID, h.ref}
	for _, s := range f.stmts {
		q := norm(s.sql)
		flat := strings.ReplaceAll(q, " ", "")
		for _, bad := range []string{"on conflict", "update", "delete", "returning", "lock", "limit", "order by", "set "} {
			if strings.Contains(q, bad) {
				h.t.Errorf("forbidden construct %q in %q", bad, q)
			}
		}
		if !strings.Contains(q, "fleet_feed.published_projection") {
			h.t.Errorf("wrong table: %q", q)
		}
		for _, v := range values {
			if len(v) >= 5 && strings.Contains(q, strings.ToLower(v)) {
				h.t.Errorf("value inlined into SQL: %q", q)
			}
		}
		switch {
		case strings.HasPrefix(q, "select"):
			if !strings.Contains(flat, strings.Join(columnNames, ",")) {
				h.t.Errorf("select column order: %q", q)
			}
			if !strings.Contains(flat, "$5") || strings.Contains(flat, "$6") {
				h.t.Errorf("select must take exactly five parameters: %q", q)
			}
		case strings.HasPrefix(q, "insert"):
			if !strings.Contains(flat, "$1,$2,$3,$4,$5,$6,$7") {
				h.t.Errorf("insert parameters not in column order: %q", q)
			}
			if strings.Contains(flat, "account_id") && !strings.Contains(flat, strings.Join(columnNames, ",")) {
				h.t.Errorf("insert column list order: %q", q)
			}
		}
	}
}

func (h *harness) wantEvents(want ...string) {
	h.t.Helper()
	if got := h.f.events(); !reflect.DeepEqual(got, want) {
		h.t.Fatalf("events = %v, want %v", got, want)
	}
}

func (h *harness) mustFail(err error) {
	h.t.Helper()
	if err != feed.ErrUntrustedSnapshot { //nolint:errorlint // exact sentinel required
		h.t.Fatalf("err = %v, want exactly feed.ErrUntrustedSnapshot", err)
	}
	if errors.Unwrap(err) != nil || err.Error() != feed.ErrUntrustedSnapshot.Error() || strings.Contains(err.Error(), marker) {
		h.t.Fatalf("error carries detail: %v", err)
	}
}

func (h *harness) mustFailNoCommit(err error) {
	h.t.Helper()
	h.mustFail(err)
	if n := h.f.count("commit"); n != 0 {
		h.t.Fatalf("commit attempted %d times on failure: %v", n, h.f.events())
	}
}

func staticRows(r ...row) [][]driver.Value {
	out := [][]driver.Value{}
	for _, x := range r {
		out = append(out, x.values())
	}
	return out
}

func rwOpts() driver.TxOptions {
	return driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelReadCommitted)}
}
func roOpts() driver.TxOptions {
	return driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelReadCommitted), ReadOnly: true}
}

func strArgs(a []driver.NamedValue) []string {
	out := make([]string, len(a))
	for i, v := range a {
		s, ok := v.Value.(string)
		if !ok {
			out[i] = fmt.Sprintf("<%T>", v.Value)
			continue
		}
		out[i] = s
	}
	return out
}

// ---------------------------------------------------------------------------
// Success paths.
// ---------------------------------------------------------------------------

func TestRecord_InsertsAbsentRowInOneTransaction(t *testing.T) {
	h := newHarness(t)
	if err := h.run(); err != nil {
		t.Fatalf("err = %v", err)
	}
	h.wantEvents("begin", "select", "insert", "select", "commit")
	if !reflect.DeepEqual(h.f.begins, []driver.TxOptions{rwOpts()}) {
		t.Fatalf("tx options = %+v", h.f.begins)
	}
	want := h.row()
	if got := h.stored(); !reflect.DeepEqual(got, []row{want}) {
		t.Fatalf("stored = %v", got)
	}
	k := h.key
	pk := []string{k.Scope.AccountID, k.Scope.SubscriptionID, k.Scope.BearerRevision, k.Scope.Representation, k.Revision}
	for i, s := range h.f.stmts {
		args := strArgs(s.args)
		switch i {
		case 0, 2:
			if !reflect.DeepEqual(args, pk) {
				t.Fatalf("select %d args = %v, want %v", i, args, pk)
			}
		case 1:
			if !reflect.DeepEqual(args, want[:]) {
				t.Fatalf("insert args = %v, want %v", args, want)
			}
		}
	}
}

func TestRecord_HugeDecimalsAndOpaqueTextExact(t *testing.T) {
	h := newHarness(t)
	h.key.Scope.BearerRevision = strings.Repeat("9", 80)
	h.key.Revision = "1" + strings.Repeat("0", 120)
	h.key.Scope.Representation = "  Ünï-Çase/Ω\t "
	h.key.ObjectID = " Obj ÖÅ\u00a0x "
	if err := h.run(); err != nil {
		t.Fatalf("err = %v", err)
	}
	h.wantEvents("begin", "select", "insert", "select", "commit")
	if got := h.stored(); !reflect.DeepEqual(got, []row{h.row()}) {
		t.Fatalf("stored = %v", got)
	}
	for _, s := range h.f.stmts {
		for _, a := range s.args {
			if _, ok := a.Value.(string); !ok {
				t.Fatalf("argument %T, want string", a.Value)
			}
		}
	}
	// Zero is a canonical decimal too.
	h2 := newHarness(t)
	h2.key.Scope.BearerRevision, h2.key.Revision = "0", "0"
	if err := h2.run(); err != nil {
		t.Fatalf("zero decimals: %v", err)
	}
}

func TestRecord_ExactReplayDoesNotInsert(t *testing.T) {
	h := newHarness(t)
	h.seed(h.row())
	for i := 0; i < 2; i++ {
		if err := h.run(); err != nil {
			t.Fatalf("replay %d: %v", i, err)
		}
	}
	h.wantEvents("begin", "select", "commit", "begin", "select", "commit")
	if h.f.inserts != 0 || len(h.stored()) != 1 {
		t.Fatalf("replay wrote: inserts=%d rows=%d", h.f.inserts, len(h.stored()))
	}
}

func TestRecord_SequentialSameKeyIsIdempotent(t *testing.T) {
	h := newHarness(t)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.f.inserts != 1 || len(h.stored()) != 1 {
		t.Fatalf("inserts=%d rows=%d", h.f.inserts, len(h.stored()))
	}
}

// ---------------------------------------------------------------------------
// Validation before any database access.
// ---------------------------------------------------------------------------

func TestRecord_InvalidInputNeverTouchesDatabase(t *testing.T) {
	badUUIDs := map[string]string{
		"empty": "", "upper": strings.ToUpper(acct), "nil": "00000000-0000-0000-0000-000000000000",
		"max": "ffffffff-ffff-ffff-ffff-ffffffffffff", "version 9": "0b7c9d2e-4f31-9a6b-8c5d-1e2f3a4b5c6d",
		"version 0": "0b7c9d2e-4f31-0a6b-8c5d-1e2f3a4b5c6d", "bad variant": "0b7c9d2e-4f31-4a6b-cc5d-1e2f3a4b5c6d",
		"short": acct[:35], "long": acct + "0", "no dashes": strings.ReplaceAll(acct, "-", ""),
		"braces": "{" + acct + "}", "space": acct + " ", "non hex": strings.Replace(acct, "0b", "zz", 1),
		"nul": acct[:35] + "\x00",
	}
	badDecimals := map[string]string{
		"empty": "", "leading zero": "01", "negative": "-1", "plus": "+1", "fraction": "1.0",
		"exponent": "1e3", "space": " 1", "trailing space": "1 ", "hex": "0x1", "fullwidth": "１２",
		"double zero": "00", "nul": "1\x00",
	}
	badText := map[string]string{
		"empty": "", "spaces": "   ", "tab newline": "\t\n", "nbsp": "\u00a0", "unicode spaces": "\u2003\u3000\u0085",
		"nul": "\x00", "embedded nul": "a\x00b", "invalid utf8": "ab\xff", "lone continuation": "\x80",
	}
	type field struct {
		name string
		bad  map[string]string
		set  func(h *harness, v string)
	}
	fields := []field{
		{"account", badUUIDs, func(h *harness, v string) { h.key.Scope.AccountID = v }},
		{"subscription", badUUIDs, func(h *harness, v string) { h.key.Scope.SubscriptionID = v }},
		{"ref", badUUIDs, func(h *harness, v string) { h.ref = v }},
		{"bearer revision", badDecimals, func(h *harness, v string) { h.key.Scope.BearerRevision = v }},
		{"revision", badDecimals, func(h *harness, v string) { h.key.Revision = v }},
		{"representation", badText, func(h *harness, v string) { h.key.Scope.Representation = v }},
		{"object", badText, func(h *harness, v string) { h.key.ObjectID = v }},
	}
	for _, fl := range fields {
		for name, v := range fl.bad {
			t.Run(fl.name+"/"+name, func(t *testing.T) {
				h := newHarness(t)
				fl.set(h, v)
				h.mustFail(h.run())
				if len(h.f.events()) != 0 {
					t.Fatalf("database touched: %v", h.f.events())
				}
			})
		}
	}
}

func TestRecord_ContextAndHandleValidationNeverTouchesDatabase(t *testing.T) {
	t.Run("nil context", func(t *testing.T) {
		h := newHarness(t)
		var nilCtx context.Context
		h.mustFail(pgpublish.Record(nilCtx, h.db, h.key, h.ref))
		if len(h.f.events()) != 0 {
			t.Fatal("database touched")
		}
	})
	t.Run("nil db", func(t *testing.T) {
		h := newHarness(t)
		h.mustFail(pgpublish.Record(context.Background(), nil, h.key, h.ref))
		if len(h.f.events()) != 0 {
			t.Fatal("database touched")
		}
	})
	t.Run("canceled before", func(t *testing.T) {
		h := newHarness(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		h.mustFail(h.runCtx(ctx))
		if len(h.f.events()) != 0 {
			t.Fatalf("database touched: %v", h.f.events())
		}
	})
	t.Run("deadline passed", func(t *testing.T) {
		h := newHarness(t)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		h.mustFail(h.runCtx(ctx))
		if len(h.f.events()) != 0 {
			t.Fatalf("database touched: %v", h.f.events())
		}
	})
}

// ---------------------------------------------------------------------------
// Read faults and mismatches, in the initial read, the post-insert re-read and
// the 23505 fallback read.
// ---------------------------------------------------------------------------

type readCtx struct {
	name   string
	idx    int  // select call index the fault is injected at
	insert bool // an insert is expected to have happened
	setup  func(h *harness)
}

func readContexts() []readCtx {
	return []readCtx{
		{"initial read", 0, false, func(*harness) {}},
		{"reread after insert", 1, true, func(*harness) {}},
		{"fallback read after 23505", 1, true, func(h *harness) {
			// A concurrent writer commits the identical row between our read and insert.
			h.f.onInsert = func(f *fakeDB, _ int) { f.committed = append(f.committed, h.row()) }
		}},
	}
}

func TestRecord_ReadFaultsAndMismatchesFail(t *testing.T) {
	type fault struct {
		name      string
		beh       func(h *harness) *selBehavior
		notInitia bool // not a fault for the initial read (absence is valid there)
	}
	mutate := func(i int, v string) func(h *harness) *selBehavior {
		return func(h *harness) *selBehavior {
			r := h.row()
			r[i] = v
			return &selBehavior{rows: staticRows(r)}
		}
	}
	faults := []fault{
		{"query error", func(*harness) *selBehavior { return &selBehavior{err: errors.New(marker)} }, false},
		{"iteration error before row", func(*harness) *selBehavior {
			return &selBehavior{rows: staticRows(row{}), nextErr: errors.New(marker), nextErrAfter: 0}
		}, false},
		{"iteration error after row", func(h *harness) *selBehavior {
			return &selBehavior{rows: staticRows(h.row()), nextErr: errors.New(marker), nextErrAfter: 1}
		}, false},
		{"too few columns", func(h *harness) *selBehavior {
			return &selBehavior{rows: [][]driver.Value{h.row().values()[:6]}, cols: columnNames[:6]}
		}, false},
		{"too many columns", func(h *harness) *selBehavior {
			return &selBehavior{rows: [][]driver.Value{append(h.row().values(), "x")}, cols: append(append([]string(nil), columnNames...), "x")}
		}, false},
		{"duplicate identical rows", func(h *harness) *selBehavior { return &selBehavior{rows: staticRows(h.row(), h.row())} }, false},
		{"two different rows", func(h *harness) *selBehavior {
			o := h.row()
			o[5] = "other"
			return &selBehavior{rows: staticRows(h.row(), o)}
		}, false},
		{"no row", func(*harness) *selBehavior { return &selBehavior{rows: staticRows()} }, true},
		{"account differs", mutate(0, otherUUID), false},
		{"subscription differs", mutate(1, otherUUID), false},
		{"bearer differs", mutate(2, "8"), false},
		{"representation differs", mutate(3, "vless-lisT"), false},
		{"representation padded", mutate(3, "vless-list "), false},
		{"revision differs", mutate(4, "13"), false},
		{"object differs", mutate(5, "obj-other"), false},
		{"object case differs", mutate(5, strings.ToUpper(baseKey().ObjectID)), false},
		{"ref differs", mutate(6, otherRef), false},
		{"ref uppercase", mutate(6, strings.ToUpper(refID)), false},
		{"stored ref invalid", mutate(6, "not-a-uuid"), false},
		{"stored bearer noncanonical", mutate(2, "07"), false},
		{"stored object blank", mutate(5, "  "), false},
	}
	for i, name := range columnNames {
		i := i
		faults = append(faults, fault{"NULL " + name, func(h *harness) *selBehavior {
			v := h.row().values()
			v[i] = nil
			return &selBehavior{rows: [][]driver.Value{v}}
		}, false})
	}
	for _, rc := range readContexts() {
		for _, fl := range faults {
			if rc.idx == 0 && fl.notInitia {
				continue
			}
			t.Run(rc.name+"/"+fl.name, func(t *testing.T) {
				h := newHarness(t)
				rc.setup(h)
				h.f.sel[rc.idx] = fl.beh(h)
				before := len(h.stored())
				h.mustFailNoCommit(h.run())
				if rc.insert && h.f.inserts != 1 {
					t.Fatalf("inserts = %d, want 1", h.f.inserts)
				}
				if !rc.insert && h.f.inserts != 0 {
					t.Fatalf("insert after failed read: %v", h.f.events())
				}
				if rc.idx == 0 && len(h.stored()) != before {
					t.Fatal("store changed")
				}
			})
		}
	}
}

func TestRecord_StoredMismatchLeavesRowUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(r *row)
	}{
		{"different object", func(r *row) { r[5] = "obj-other" }},
		{"different ref", func(r *row) { r[6] = otherRef }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			stored := h.row()
			tc.mut(&stored)
			h.seed(stored)
			h.mustFailNoCommit(h.run())
			if h.f.inserts != 0 || !reflect.DeepEqual(h.stored(), []row{stored}) {
				t.Fatalf("store changed: %v", h.stored())
			}
		})
	}
}

// database/sql discards a driver Rows.Close error that follows EOF, so it may
// not be observable. Either the call fails with the sentinel, or the result set
// was closed before any later operation (checkInvariants enforces the latter).
func TestRecord_RowsCloseError(t *testing.T) {
	for _, idx := range []int{0, 1} {
		h := newHarness(t)
		h.f.sel[idx] = &selBehavior{closeErr: errors.New(marker)}
		if idx == 0 {
			h.seed(h.row())
		}
		if err := h.run(); err != nil {
			h.mustFailNoCommit(err)
		}
	}
}

func TestRecord_BeginFailure(t *testing.T) {
	h := newHarness(t)
	h.f.beginErr = map[int]error{0: errors.New(marker)}
	h.mustFail(h.run())
	h.wantEvents("begin")
}

// ---------------------------------------------------------------------------
// Insert faults.
// ---------------------------------------------------------------------------

func TestRecord_InsertAffectedCountMustBeExactlyOne(t *testing.T) {
	for _, n := range []int64{0, 2, -1, 1 << 40} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			h := newHarness(t)
			h.f.affected = n
			h.mustFailNoCommit(h.run())
			if h.f.inserts != 1 || len(h.stored()) != 0 {
				t.Fatalf("inserts=%d rows=%d", h.f.inserts, len(h.stored()))
			}
		})
	}
	t.Run("rows affected error", func(t *testing.T) {
		h := newHarness(t)
		h.f.affectedFn = func() (int64, error) { return 0, errors.New(marker) }
		h.mustFailNoCommit(h.run())
	})
}

func TestRecord_NonUniqueInsertErrorsFailWithoutFallback(t *testing.T) {
	errs := map[string]error{
		"plain":              errors.New(marker),
		"23505 text only":    errors.New("23505 " + marker),
		"foreign key":        pgErr{"23503", marker},
		"serialization":      pgErr{"40001", marker},
		"deadlock":           pgErr{"40P01", marker},
		"empty state":        pgErr{"", marker},
		"padded unique":      pgErr{" 23505", marker},
		"suffixed unique":    pgErr{"23505x", marker},
		"lowercase variant":  pgErr{"2350", marker},
		"permission denied":  pgErr{"42501", marker},
		"connection failure": pgErr{"08006", marker},
	}
	for name, e := range errs {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.f.insertErr = e
			h.mustFailNoCommit(h.run())
			if len(h.f.begins) != 1 || h.f.inserts != 1 {
				t.Fatalf("retry or second write: %v", h.f.events())
			}
			h.wantEvents("begin", "select", "insert", "rollback")
		})
	}
}

// ---------------------------------------------------------------------------
// 23505: concurrent writer fallback.
// ---------------------------------------------------------------------------

func TestRecord_UniqueViolationWithIdenticalConcurrentRowSucceedsWithoutSecondWrite(t *testing.T) {
	h := newHarness(t)
	h.f.onInsert = func(f *fakeDB, _ int) { f.committed = append(f.committed, h.row()) }
	if err := h.run(); err != nil {
		t.Fatalf("err = %v", err)
	}
	h.wantEvents("begin", "select", "insert", "rollback", "begin", "select", "commit")
	if !reflect.DeepEqual(h.f.begins, []driver.TxOptions{rwOpts(), roOpts()}) {
		t.Fatalf("tx options = %+v", h.f.begins)
	}
	if h.f.inserts != 1 || !reflect.DeepEqual(h.stored(), []row{h.row()}) {
		t.Fatalf("inserts=%d stored=%v", h.f.inserts, h.stored())
	}
	wantRow := h.row()
	if got, want := strArgs(h.f.stmts[2].args), wantRow[:5]; !reflect.DeepEqual(got, want[:]) {
		t.Fatalf("fallback args = %v", got)
	}
}

func TestRecord_UniqueViolationWithConflictingReadbackFails(t *testing.T) {
	cases := map[string]func(h *harness) row{
		"same key different object": func(h *harness) row { r := h.row(); r[5] = "obj-other"; return r },
		"same key different ref":    func(h *harness) row { r := h.row(); r[6] = otherRef; return r },
		"same key case variant":     func(h *harness) row { r := h.row(); r[5] = strings.ToUpper(r[5]); return r },
		"same object other revision": func(h *harness) row {
			r := h.row()
			r[4] = "99"
			r[6] = otherRef
			return r
		},
		"same ref other scope": func(h *harness) row {
			r := h.row()
			r[2] = "8"
			r[5] = "obj-elsewhere"
			return r
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.f.onInsert = func(f *fakeDB, _ int) { f.committed = append(f.committed, mk(h)) }
			before := len(h.stored())
			h.mustFailNoCommit(h.run())
			if h.f.inserts != 1 {
				t.Fatalf("second write: %v", h.f.events())
			}
			if len(h.stored()) != before+1 {
				t.Fatalf("store = %v", h.stored())
			}
			h.wantEvents("begin", "select", "insert", "rollback", "begin", "select", "rollback")
		})
	}
}

func TestRecord_GlobalUniquenessConflictsFailWithoutOverwrite(t *testing.T) {
	for name, mut := range map[string]func(r *row){
		"object id":     func(r *row) { r[6] = otherRef },
		"protected ref": func(r *row) { r[5] = "obj-other" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			other := h.row()
			other[4] = "99" // different primary key, one colliding unique column
			mut(&other)
			h.seed(other)
			h.mustFailNoCommit(h.run())
			if !reflect.DeepEqual(h.stored(), []row{other}) || h.f.inserts != 1 {
				t.Fatalf("stored=%v inserts=%d", h.stored(), h.f.inserts)
			}
		})
	}
}

func TestRecord_UniqueViolationFallbackFailures(t *testing.T) {
	setup := func(h *harness) {
		h.f.onInsert = func(f *fakeDB, _ int) { f.committed = append(f.committed, h.row()) }
	}
	t.Run("rollback failure", func(t *testing.T) {
		h := newHarness(t)
		setup(h)
		h.f.rollErr = map[int]error{0: errors.New(marker)}
		h.mustFailNoCommit(h.run())
		if len(h.f.begins) != 1 {
			t.Fatalf("second transaction after failed rollback: %v", h.f.events())
		}
	})
	t.Run("second begin failure", func(t *testing.T) {
		h := newHarness(t)
		setup(h)
		h.f.beginErr = map[int]error{1: errors.New(marker)}
		h.mustFailNoCommit(h.run())
	})
	t.Run("fallback commit failure", func(t *testing.T) {
		h := newHarness(t)
		setup(h)
		h.f.commitErr = map[int]error{0: errors.New(marker)}
		h.mustFail(h.run())
		if h.f.inserts != 1 || len(h.f.begins) != 2 {
			t.Fatalf("events = %v", h.f.events())
		}
	})
	t.Run("fallback sees nothing", func(t *testing.T) {
		h := newHarness(t)
		h.f.onInsert = func(f *fakeDB, _ int) { f.committed = append(f.committed, h.row()) }
		h.f.sel[1] = &selBehavior{rows: staticRows()}
		h.mustFailNoCommit(h.run())
	})
}

// ---------------------------------------------------------------------------
// Commit failures.
// ---------------------------------------------------------------------------

func TestRecord_CommitFailuresFail(t *testing.T) {
	t.Run("after insert", func(t *testing.T) {
		h := newHarness(t)
		h.f.commitErr = map[int]error{0: errors.New(marker)}
		h.mustFail(h.run())
		if h.f.inserts != 1 || len(h.f.begins) != 1 || h.f.count("commit") != 1 {
			t.Fatalf("commit failure retried or rewritten: %v", h.f.events())
		}
	})
	t.Run("after insert, unique-looking commit error", func(t *testing.T) {
		h := newHarness(t)
		h.f.commitErr = map[int]error{0: pgErr{"23505", marker}}
		h.mustFail(h.run())
		if h.f.inserts != 1 || len(h.f.begins) != 1 {
			t.Fatalf("commit failure triggered fallback: %v", h.f.events())
		}
	})
	t.Run("after replay", func(t *testing.T) {
		h := newHarness(t)
		h.seed(h.row())
		h.f.commitErr = map[int]error{0: errors.New(marker)}
		h.mustFail(h.run())
		if h.f.inserts != 0 || len(h.f.begins) != 1 {
			t.Fatalf("events = %v", h.f.events())
		}
	})
}

// ---------------------------------------------------------------------------
// Context cancellation mid-operation.
// ---------------------------------------------------------------------------

func TestRecord_CancellationMidOperationFails(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(h *harness, cancel func())
		noCommt bool
	}{
		{"during initial read", func(h *harness, c func()) {
			h.f.onSelect = func(_ *fakeDB, n int) {
				if n == 0 {
					c()
				}
			}
		}, true},
		{"during insert", func(h *harness, c func()) {
			h.f.onInsert = func(*fakeDB, int) { c() }
		}, true},
		{"during reread", func(h *harness, c func()) {
			h.f.onSelect = func(_ *fakeDB, n int) {
				if n == 1 {
					c()
				}
			}
		}, true},
		{"during replay read", func(h *harness, c func()) {
			h.seed(h.row())
			h.f.onSelect = func(*fakeDB, int) { c() }
		}, true},
		{"during fallback read", func(h *harness, c func()) {
			h.f.onInsert = func(f *fakeDB, _ int) { f.committed = append(f.committed, h.row()) }
			h.f.onSelect = func(_ *fakeDB, n int) {
				if n == 1 {
					c()
				}
			}
		}, true},
		// The commit may already have happened: the error must not claim otherwise.
		{"during commit", func(h *harness, c func()) {
			h.f.onCommit = func(*fakeDB, int) { c() }
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.setup(h, cancel)
			err := h.runCtx(ctx)
			if tc.noCommt {
				h.mustFailNoCommit(err)
			} else {
				h.mustFail(err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// No leaks, no cross-call state.
// ---------------------------------------------------------------------------

func TestRecord_NoDriverOrValueDetailLeaks(t *testing.T) {
	h := newHarness(t)
	h.f.insertErr = pgErr{"23503", "detail: Key (" + h.key.ObjectID + ", " + h.ref + ") " + marker}
	err := h.run()
	h.mustFail(err)
	for _, s := range []string{marker, h.ref, h.key.ObjectID, acct, subID, "23503"} {
		if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), s) {
			t.Fatalf("error leaks %q", s)
		}
	}
}

func TestRecord_NoStateBetweenCalls(t *testing.T) {
	h := newHarness(t)
	h.f.insertErr = errors.New(marker)
	h.mustFail(h.run())
	h.f.insertErr = nil
	if err := h.run(); err != nil {
		t.Fatalf("second call poisoned by first: %v", err)
	}
	if !reflect.DeepEqual(h.stored(), []row{h.row()}) {
		t.Fatalf("stored = %v", h.stored())
	}
}

func TestRecord_DistinctKeysCoexist(t *testing.T) {
	h := newHarness(t)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	h.key.Revision, h.key.ObjectID, h.ref = "13", "obj-second", otherRef
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if len(h.stored()) != 2 {
		t.Fatalf("rows = %v", h.stored())
	}
}
