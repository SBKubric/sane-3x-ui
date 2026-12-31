package pgread_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
)

// ---------------------------------------------------------------------------
// Synthetic database/sql/driver fake. It speaks only the standard driver
// interfaces; there is no real connection, driver import or network.
// ---------------------------------------------------------------------------

var columnNames = []string{
	"account_id", "subscription_id", "bearer_revision", "representation",
	"revision", "object_id", "protected_ref",
}

const wantSQL = "SELECT account_id,subscription_id,bearer_revision,representation,revision,object_id,protected_ref " +
	"FROM fleet_feed.published_projection " +
	"WHERE account_id=$1 AND subscription_id=$2 AND bearer_revision=$3 AND representation=$4 AND revision=$5"

type queryRec struct {
	sql  string
	args []driver.NamedValue
	inTx bool
}

type fakeDB struct {
	mu      sync.Mutex
	log     []string
	begins  []driver.TxOptions
	queries []queryRec
	opened  int // successfully begun transactions
	open    int // currently open transactions

	beginErr  error
	queryErr  error
	commitErr error

	columns      []string
	rows         [][]driver.Value
	nextErr      error
	nextErrAfter int
	closeErr     error
}

func (f *fakeDB) add(ev string) {
	f.mu.Lock()
	f.log = append(f.log, ev)
	f.mu.Unlock()
}

func (f *fakeDB) count(ev string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, e := range f.log {
		if e == ev {
			n++
		}
	}
	return n
}

func (f *fakeDB) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *fakeDB) openTx() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.open
}

func (f *fakeDB) openedTx() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened
}

// waitRolledBack waits for every begun transaction to have been rolled back;
// database/sql may roll back asynchronously after a context is cancelled.
func (f *fakeDB) waitRolledBack() bool {
	deadline := time.Now().Add(3 * time.Second)
	for {
		if f.count("rollback") == f.openedTx() && f.openTx() == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

type fakeConnector struct{ f *fakeDB }

func (c fakeConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeConn{f: c.f}, nil
}
func (c fakeConnector) Driver() driver.Driver { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unsupported") }

type fakeConn struct {
	f    *fakeDB
	inTx bool
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare unsupported")
}
func (c *fakeConn) Close() error              { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) { return nil, errors.New("plain Begin unsupported") }

func (c *fakeConn) BeginTx(_ context.Context, o driver.TxOptions) (driver.Tx, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.log = append(c.f.log, "begin")
	c.f.begins = append(c.f.begins, o)
	if c.f.beginErr != nil {
		return nil, c.f.beginErr
	}
	c.f.opened++
	c.f.open++
	c.inTx = true
	return &fakeTx{c: c}, nil
}

func (c *fakeConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.log = append(c.f.log, "query")
	c.f.queries = append(c.f.queries, queryRec{sql: q, args: append([]driver.NamedValue(nil), args...), inTx: c.inTx})
	if c.f.queryErr != nil {
		return nil, c.f.queryErr
	}
	cols := c.f.columns
	if cols == nil {
		cols = columnNames
	}
	return &fakeRows{
		f: c.f, cols: cols, rows: c.f.rows,
		nextErr: c.f.nextErr, nextErrAfter: c.f.nextErrAfter, closeErr: c.f.closeErr,
	}, nil
}

type fakeTx struct{ c *fakeConn }

func (t *fakeTx) Commit() error {
	t.c.f.mu.Lock()
	defer t.c.f.mu.Unlock()
	t.c.f.log = append(t.c.f.log, "commit")
	t.c.inTx = false
	t.c.f.open--
	return t.c.f.commitErr
}

func (t *fakeTx) Rollback() error {
	t.c.f.mu.Lock()
	defer t.c.f.mu.Unlock()
	t.c.f.log = append(t.c.f.log, "rollback")
	t.c.inTx = false
	t.c.f.open--
	return nil
}

type fakeRows struct {
	f            *fakeDB
	cols         []string
	rows         [][]driver.Value
	i            int
	nextErr      error
	nextErrAfter int
	closeErr     error
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error {
	r.f.add("rows-close")
	return r.closeErr
}
func (r *fakeRows) Next(dest []driver.Value) error {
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
// Synthetic fixtures.
// ---------------------------------------------------------------------------

const (
	acct      = "0b7c9d2e-4f31-4a6b-8c5d-1e2f3a4b5c6d"
	subID     = "6f1d2c3b-4a59-5e8f-9a0b-7c6d5e4f3a2b"
	otherUUID = "3c9e7a10-52bd-4f68-b1a7-90c4d2e8f651"
	refID     = "a1b2c3d4-e5f6-4789-8abc-def012345678"
	otherRef  = "d4c3b2a1-6f5e-4987-9cba-876543210fed"

	leakMarker = "synthetic-leak-marker-91f2"
)

func ts() time.Time { return time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC) }

type params struct {
	scope delivery.ReadKey
	rev   string
	obj   string
	ref   string
}

func defaultParams() params {
	return params{
		scope: delivery.ReadKey{AccountID: acct, SubscriptionID: subID, BearerRevision: "7", Representation: "vless-list"},
		rev:   "12",
		obj:   "obj-1",
		ref:   refID,
	}
}

type ctxKey struct{}

type harness struct {
	t  *testing.T
	f  *fakeDB
	db *sql.DB
	p  params

	view     handoff.OwnerView
	prot     pgread.Protected
	ownerErr error
	objErr   error

	ownerHook, objectHook func()
	nilOwner, nilObject   bool

	mu                 sync.Mutex
	ownerKeys          []delivery.ReadKey
	ownerTxs           []*sql.Tx
	objectTxs          []*sql.Tx
	objectKeys         []handoff.PublicationKey
	objectRefs         []string
	ownerOpen          []int
	objectOpen         []int
	rowsClosedAtObject []int
	ctxVals            []any
}

func newHarness(t *testing.T, p params) *harness {
	t.Helper()
	f := &fakeDB{}
	db := sql.OpenDB(fakeConnector{f})
	t.Cleanup(func() { _ = db.Close() })

	sc := p.scope
	f.rows = [][]driver.Value{{sc.AccountID, sc.SubscriptionID, sc.BearerRevision, sc.Representation, p.rev, p.obj, p.ref}}

	view := handoff.OwnerView{
		ObjectID: p.obj,
		Authority: feed.Authority{
			Caller: &feed.Caller{Kind: "edge", AccountID: sc.AccountID, SubscriptionID: sc.SubscriptionID, BearerRevision: sc.BearerRevision, CredentialCurrent: true},
			Receipt: &feed.Receipt{
				AccountID: sc.AccountID, SubscriptionID: sc.SubscriptionID, BearerRevision: sc.BearerRevision,
				Representation: sc.Representation, Revision: p.rev,
			},
			Entitlement: feed.Entitlement{SubscriptionID: sc.SubscriptionID, Enabled: true, DisableReasons: []string{"r1"}},
			Profiles:    map[string]feed.Profile{"A": {AcceptedAck: &feed.AcceptedAck{RuntimeDigest: "dg-A", VerifiedAt: ts()}}},
			Bindings:    map[string]feed.Binding{"cfg-A": {}},
		},
	}
	pub := handoff.PublicationKey{Scope: sc, Revision: p.rev, ObjectID: p.obj}
	prot := pgread.Protected{
		Ref: p.ref,
		Publication: handoff.Publication{
			Key: pub,
			Snapshot: feed.Snapshot{
				SubscriptionID: sc.SubscriptionID, Revision: p.rev,
				Entries: []feed.Candidate{{Descriptor: &feed.Descriptor{ConfigRef: "cfg-A"}}},
			},
		},
		Fragments: []handoff.Fragment{{Key: fragKey(pub, "A"), ClientEntry: "vless://synthetic-A"}},
		Missing:   []handoff.FragmentKey{fragKey(pub, "B")},
	}
	return &harness{t: t, f: f, db: db, p: p, view: view, prot: prot}
}

func fragKey(pub handoff.PublicationKey, profile string) handoff.FragmentKey {
	return handoff.FragmentKey{
		Publication: pub,
		Entry: delivery.RenderKey{
			Scope:             feed.Scope{SubscriptionID: pub.Scope.SubscriptionID, ProfileID: profile, ChainID: "c", Protocol: "vless", Role: "entry"},
			ConfigRef:         "cfg-" + profile,
			PublicEntryRef:    "pub-" + profile,
			PublishedRevision: pub.Revision,
			ConfigFence:       feed.Fence{NodeID: "n1", AssignmentID: "a1", OperationID: "op-" + profile},
		},
		RuntimeDigest: "dg-" + profile,
		VerifiedAt:    ts(),
	}
}

func (h *harness) owner(ctx context.Context, tx *sql.Tx, k delivery.ReadKey) (handoff.OwnerView, error) {
	h.f.add("owner")
	open := h.f.openTx()
	h.mu.Lock()
	h.ownerKeys = append(h.ownerKeys, k)
	h.ownerTxs = append(h.ownerTxs, tx)
	h.ownerOpen = append(h.ownerOpen, open)
	h.ctxVals = append(h.ctxVals, ctx.Value(ctxKey{}))
	h.mu.Unlock()
	if h.ownerHook != nil {
		h.ownerHook()
	}
	if h.ownerErr != nil {
		return handoff.OwnerView{}, h.ownerErr
	}
	return h.view, nil
}

func (h *harness) object(ctx context.Context, tx *sql.Tx, k handoff.PublicationKey, ref string) (pgread.Protected, error) {
	closed := h.f.count("rows-close")
	h.f.add("object")
	open := h.f.openTx()
	h.mu.Lock()
	h.objectKeys = append(h.objectKeys, k)
	h.objectRefs = append(h.objectRefs, ref)
	h.objectTxs = append(h.objectTxs, tx)
	h.objectOpen = append(h.objectOpen, open)
	h.rowsClosedAtObject = append(h.rowsClosedAtObject, closed)
	h.ctxVals = append(h.ctxVals, ctx.Value(ctxKey{}))
	h.mu.Unlock()
	if h.objectHook != nil {
		h.objectHook()
	}
	if h.objErr != nil {
		return pgread.Protected{}, h.objErr
	}
	return h.prot, nil
}

func (h *harness) load() handoff.LoadRecords {
	var o pgread.OwnerReader
	var obj pgread.ObjectReader
	if !h.nilOwner {
		o = h.owner
	}
	if !h.nilObject {
		obj = h.object
	}
	load := pgread.New(h.db, o, obj)
	if load == nil {
		h.t.Fatal("New returned nil")
	}
	return load
}

func (h *harness) call(ctx context.Context) (handoff.Records, error) {
	return h.load()(ctx, h.p.scope)
}

func (h *harness) run() (handoff.Records, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return h.call(ctx)
}

// mustReject requires the exact sentinel, zero Records, no commit and a
// rollback of any begun transaction.
func (h *harness) mustReject(rec handoff.Records, err error) {
	h.t.Helper()
	if err != feed.ErrUntrustedSnapshot {
		h.t.Fatalf("err = %v, want exactly feed.ErrUntrustedSnapshot", err)
	}
	if !reflect.DeepEqual(rec, handoff.Records{}) {
		h.t.Fatal("non-zero Records returned together with an error")
	}
	if n := h.f.count("commit"); n != 0 {
		h.t.Fatalf("commit called %d times on a rejected read", n)
	}
	if !h.f.waitRolledBack() {
		h.t.Fatalf("begun transaction was not rolled back; events=%v", h.f.events())
	}
}

func (h *harness) mustNotBegin() {
	h.t.Helper()
	if n := h.f.count("begin"); n != 0 {
		h.t.Fatalf("transaction opened %d times, want 0; events=%v", n, h.f.events())
	}
	if h.f.count("owner")+h.f.count("object")+h.f.count("query") != 0 {
		h.t.Fatalf("callbacks or query ran before validation; events=%v", h.f.events())
	}
}

func (h *harness) setCol(i int, v driver.Value) { h.f.rows[0][i] = v }

func (h *harness) mustSucceed(rec handoff.Records, err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"begin", "owner", "query", "rows-close", "object", "commit"}
	if got := h.f.events(); !reflect.DeepEqual(got, want) {
		h.t.Fatalf("events = %v, want %v", got, want)
	}
	if rec.Scope != h.p.scope {
		h.t.Fatalf("Scope = %+v, want %+v", rec.Scope, h.p.scope)
	}
	if rec.Owner.ObjectID != h.p.obj {
		h.t.Fatalf("Owner.ObjectID = %q", rec.Owner.ObjectID)
	}
	if rec.Owner.Authority.Receipt == nil || !reflect.DeepEqual(*rec.Owner.Authority.Receipt, *h.view.Authority.Receipt) {
		h.t.Fatalf("receipt differs from the verified owner receipt: %+v", rec.Owner.Authority.Receipt)
	}
	if !reflect.DeepEqual(rec.Owner.Authority.Profiles, h.view.Authority.Profiles) ||
		!reflect.DeepEqual(rec.Owner.Authority.Bindings, h.view.Authority.Bindings) ||
		!reflect.DeepEqual(rec.Owner.Authority.Entitlement, h.view.Authority.Entitlement) {
		h.t.Fatal("owner authority was not carried through")
	}
	if !reflect.DeepEqual(rec.Publication, h.prot.Publication) {
		h.t.Fatalf("publication differs: %+v", rec.Publication)
	}
	if len(rec.Fragments) != len(h.prot.Fragments) || len(rec.Missing) != len(h.prot.Missing) {
		h.t.Fatalf("fragments/missing length: %d/%d", len(rec.Fragments), len(rec.Missing))
	}
	if len(h.prot.Fragments) > 0 && !reflect.DeepEqual(rec.Fragments, h.prot.Fragments) {
		h.t.Fatalf("fragments differ: %+v", rec.Fragments)
	}
	if len(h.prot.Missing) > 0 && !reflect.DeepEqual(rec.Missing, h.prot.Missing) {
		h.t.Fatalf("missing differ: %+v", rec.Missing)
	}
	// The returned set must be acceptable to the consumer's own consistency check.
	rs, rerr := handoff.NewReadSet(rec)
	if rerr != nil {
		h.t.Fatalf("handoff.NewReadSet rejected returned records: %v", rerr)
	}
	if _, rerr := rs.ReadOwner(context.Background(), h.p.scope); rerr != nil {
		h.t.Fatalf("ReadOwner on returned records: %v", rerr)
	}
}

func squash(s string) string {
	return strings.ToLower(strings.TrimSuffix(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s), ";"))
}

func (h *harness) checkQuery(p params) {
	h.t.Helper()
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	if len(h.f.queries) != 1 {
		h.t.Fatalf("queries = %d, want exactly 1", len(h.f.queries))
	}
	q := h.f.queries[0]
	if !q.inTx {
		h.t.Fatal("query did not run inside the transaction")
	}
	if squash(q.sql) != squash(wantSQL) {
		h.t.Fatalf("query text differs:\n got %q\nwant %q", q.sql, wantSQL)
	}
	sc := p.scope
	want := []string{sc.AccountID, sc.SubscriptionID, sc.BearerRevision, sc.Representation, p.rev}
	if len(q.args) != len(want) {
		h.t.Fatalf("args = %d, want %d", len(q.args), len(want))
	}
	for i, a := range q.args {
		s, ok := a.Value.(string)
		if !ok || s != want[i] {
			h.t.Fatalf("arg %d = %#v, want string %q", i+1, a.Value, want[i])
		}
		if a.Ordinal != i+1 || a.Name != "" {
			h.t.Fatalf("arg %d is not positional: %+v", i+1, a)
		}
	}
}

// ---------------------------------------------------------------------------
// Success paths.
// ---------------------------------------------------------------------------

func TestLoad_ValidReadOrderTxOptionsAndRecords(t *testing.T) {
	h := newHarness(t, defaultParams())
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), ctxKey{}, "ctx-value"), 20*time.Second)
	defer cancel()
	rec, err := h.call(ctx)
	h.mustSucceed(rec, err)
	h.checkQuery(h.p)

	h.f.mu.Lock()
	begins := append([]driver.TxOptions(nil), h.f.begins...)
	h.f.mu.Unlock()
	wantOpts := driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelRepeatableRead), ReadOnly: true}
	if len(begins) != 1 || begins[0] != wantOpts {
		t.Fatalf("tx options = %+v, want %+v", begins, wantOpts)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ownerKeys) != 1 || h.ownerKeys[0] != h.p.scope {
		t.Fatalf("owner got key %+v", h.ownerKeys)
	}
	if len(h.ownerTxs) != 1 || len(h.objectTxs) != 1 || h.ownerTxs[0] == nil || h.ownerTxs[0] != h.objectTxs[0] {
		t.Fatal("owner and object callbacks must receive the same non-nil transaction")
	}
	if h.ownerOpen[0] != 1 || h.objectOpen[0] != 1 {
		t.Fatalf("callbacks must run while the transaction is open: %v %v", h.ownerOpen, h.objectOpen)
	}
	wantKey := handoff.PublicationKey{Scope: h.p.scope, Revision: h.p.rev, ObjectID: h.p.obj}
	if len(h.objectKeys) != 1 || h.objectKeys[0] != wantKey {
		t.Fatalf("object key = %+v, want %+v", h.objectKeys, wantKey)
	}
	if len(h.objectRefs) != 1 || h.objectRefs[0] != h.p.ref {
		t.Fatalf("object ref = %q, want the stored protected_ref", h.objectRefs)
	}
	if h.rowsClosedAtObject[0] != 1 {
		t.Fatal("rows must be closed before the object callback")
	}
	for _, v := range h.ctxVals {
		if v != "ctx-value" {
			t.Fatal("callbacks must receive a context derived from the caller's")
		}
	}
}

func TestLoad_QueryArgsExactIncludingLargeDecimals(t *testing.T) {
	big1 := "340282366920938463463374607431768211456"   // 2^128
	big2 := "99999999999999999999999999999999999999999" // beyond uint64/int64
	cases := map[string]func(*params){
		"zero revisions":        func(p *params) { p.scope.BearerRevision, p.rev = "0", "0" },
		"large bearer":          func(p *params) { p.scope.BearerRevision = big1 },
		"large receipt":         func(p *params) { p.rev = big2 },
		"both large":            func(p *params) { p.scope.BearerRevision, p.rev = big2, big1 },
		"uuid v1 variant b":     func(p *params) { p.scope.AccountID = "11111111-1111-1111-b111-111111111111" },
		"uuid v8 variant a":     func(p *params) { p.scope.SubscriptionID = "88888888-8888-8888-a888-888888888888" },
		"padded representation": func(p *params) { p.scope.Representation = " vless-list " },
		"unicode representation": func(p *params) {
			p.scope.Representation = "список-ß"
		},
		"nbsp inside representation":   func(p *params) { p.scope.Representation = "a\u00a0b" },
		"edge unicode space repr":      func(p *params) { p.scope.Representation = "\u3000x\u2003" },
		"unicode spaces inside object": func(p *params) { p.obj = "\u3000o b\u2003" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			p := defaultParams()
			mut(&p)
			h := newHarness(t, p)
			rec, err := h.run()
			h.mustSucceed(rec, err)
			h.checkQuery(p)
		})
	}
}

func TestLoad_MinimalOwnerViewAndSnapshot(t *testing.T) {
	h := newHarness(t, defaultParams())
	sc := h.p.scope
	h.view = handoff.OwnerView{
		ObjectID: h.p.obj,
		Authority: feed.Authority{Receipt: &feed.Receipt{
			AccountID: sc.AccountID, SubscriptionID: sc.SubscriptionID, BearerRevision: sc.BearerRevision,
			Representation: sc.Representation, Revision: h.p.rev,
		}},
	}
	h.prot = pgread.Protected{
		Ref: h.p.ref,
		Publication: handoff.Publication{
			Key:      handoff.PublicationKey{Scope: sc, Revision: h.p.rev, ObjectID: h.p.obj},
			Snapshot: feed.Snapshot{SubscriptionID: sc.SubscriptionID, Revision: h.p.rev},
		},
	}
	rec, err := h.run()
	h.mustSucceed(rec, err)
}

// ---------------------------------------------------------------------------
// Validation before any transaction.
// ---------------------------------------------------------------------------

func TestLoad_RejectsBeforeTransaction(t *testing.T) {
	t.Run("nil db", func(t *testing.T) {
		h := newHarness(t, defaultParams())
		load := pgread.New(nil, h.owner, h.object)
		rec, err := load(context.Background(), h.p.scope)
		h.mustReject(rec, err)
		h.mustNotBegin()
	})
	t.Run("nil owner", func(t *testing.T) {
		h := newHarness(t, defaultParams())
		h.nilOwner = true
		rec, err := h.run()
		h.mustReject(rec, err)
		h.mustNotBegin()
	})
	t.Run("nil object", func(t *testing.T) {
		h := newHarness(t, defaultParams())
		h.nilObject = true
		rec, err := h.run()
		h.mustReject(rec, err)
		h.mustNotBegin()
	})
	t.Run("nil context", func(t *testing.T) {
		h := newHarness(t, defaultParams())
		var nilCtx context.Context
		rec, err := h.call(nilCtx)
		h.mustReject(rec, err)
		h.mustNotBegin()
	})
	t.Run("cancelled context", func(t *testing.T) {
		h := newHarness(t, defaultParams())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec, err := h.call(ctx)
		h.mustReject(rec, err)
		h.mustNotBegin()
	})
	t.Run("expired deadline", func(t *testing.T) {
		h := newHarness(t, defaultParams())
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		rec, err := h.call(ctx)
		h.mustReject(rec, err)
		h.mustNotBegin()
	})
}

func TestLoad_MalformedRequestScopeNeverOpensTransaction(t *testing.T) {
	up := strings.ToUpper(acct)
	bad := map[string]func(*delivery.ReadKey){
		"empty account":           func(k *delivery.ReadKey) { k.AccountID = "" },
		"uppercase account":       func(k *delivery.ReadKey) { k.AccountID = up },
		"version 0":               func(k *delivery.ReadKey) { k.AccountID = "0b7c9d2e-4f31-0a6b-8c5d-1e2f3a4b5c6d" },
		"version 9":               func(k *delivery.ReadKey) { k.AccountID = "0b7c9d2e-4f31-9a6b-8c5d-1e2f3a4b5c6d" },
		"variant c":               func(k *delivery.ReadKey) { k.AccountID = "0b7c9d2e-4f31-4a6b-cc5d-1e2f3a4b5c6d" },
		"variant 7":               func(k *delivery.ReadKey) { k.AccountID = "0b7c9d2e-4f31-4a6b-7c5d-1e2f3a4b5c6d" },
		"no hyphens":              func(k *delivery.ReadKey) { k.AccountID = strings.ReplaceAll(acct, "-", "") },
		"braced":                  func(k *delivery.ReadKey) { k.AccountID = "{" + acct + "}" },
		"urn":                     func(k *delivery.ReadKey) { k.AccountID = "urn:uuid:" + acct },
		"trailing space":          func(k *delivery.ReadKey) { k.AccountID = acct + " " },
		"leading newline":         func(k *delivery.ReadKey) { k.AccountID = "\n" + acct },
		"short":                   func(k *delivery.ReadKey) { k.AccountID = acct[:35] },
		"non hex":                 func(k *delivery.ReadKey) { k.AccountID = "g" + acct[1:] },
		"embedded NUL":            func(k *delivery.ReadKey) { k.AccountID = acct[:10] + "\x00" + acct[11:] },
		"empty subscription":      func(k *delivery.ReadKey) { k.SubscriptionID = "" },
		"uppercase subscription":  func(k *delivery.ReadKey) { k.SubscriptionID = strings.ToUpper(subID) },
		"garbage subscription":    func(k *delivery.ReadKey) { k.SubscriptionID = "sub-1" },
		"empty bearer":            func(k *delivery.ReadKey) { k.BearerRevision = "" },
		"leading zero bearer":     func(k *delivery.ReadKey) { k.BearerRevision = "07" },
		"negative bearer":         func(k *delivery.ReadKey) { k.BearerRevision = "-1" },
		"plus bearer":             func(k *delivery.ReadKey) { k.BearerRevision = "+1" },
		"fractional bearer":       func(k *delivery.ReadKey) { k.BearerRevision = "1.0" },
		"exponent bearer":         func(k *delivery.ReadKey) { k.BearerRevision = "1e3" },
		"padded bearer":           func(k *delivery.ReadKey) { k.BearerRevision = " 7" },
		"non ascii digit":         func(k *delivery.ReadKey) { k.BearerRevision = "٧" },
		"text bearer":             func(k *delivery.ReadKey) { k.BearerRevision = "br-1" },
		"empty representation":    func(k *delivery.ReadKey) { k.Representation = "" },
		"blank representation":    func(k *delivery.ReadKey) { k.Representation = " \t " },
		"nbsp representation":     func(k *delivery.ReadKey) { k.Representation = "\u00a0" },
		"em space representation": func(k *delivery.ReadKey) { k.Representation = "\u2003" },
		"ideographic repr":        func(k *delivery.ReadKey) { k.Representation = "\u3000" },
		"mixed space repr":        func(k *delivery.ReadKey) { k.Representation = " \u00a0\t\u2003\n\u3000" },
		"NUL representation":      func(k *delivery.ReadKey) { k.Representation = "vless\x00list" },
		"invalid UTF-8":           func(k *delivery.ReadKey) { k.Representation = "vless\xff" },
		"zero key":                func(k *delivery.ReadKey) { *k = delivery.ReadKey{} },
	}
	for name, mut := range bad {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, defaultParams())
			mut(&h.p.scope)
			rec, err := h.run()
			h.mustReject(rec, err)
			h.mustNotBegin()
		})
	}
}

// ---------------------------------------------------------------------------
// Owner receipt validation.
// ---------------------------------------------------------------------------

func TestLoad_OwnerViewRejectedBeforeQuery(t *testing.T) {
	cases := map[string]func(*handoff.OwnerView){
		"nil receipt":            func(v *handoff.OwnerView) { v.Authority.Receipt = nil },
		"account differs":        func(v *handoff.OwnerView) { v.Authority.Receipt.AccountID = otherUUID },
		"account uppercase":      func(v *handoff.OwnerView) { v.Authority.Receipt.AccountID = strings.ToUpper(acct) },
		"subscription differs":   func(v *handoff.OwnerView) { v.Authority.Receipt.SubscriptionID = otherUUID },
		"bearer differs":         func(v *handoff.OwnerView) { v.Authority.Receipt.BearerRevision = "8" },
		"bearer empty":           func(v *handoff.OwnerView) { v.Authority.Receipt.BearerRevision = "" },
		"representation differs": func(v *handoff.OwnerView) { v.Authority.Receipt.Representation = "other" },
		"representation case":    func(v *handoff.OwnerView) { v.Authority.Receipt.Representation = "VLESS-LIST" },
		"representation padded":  func(v *handoff.OwnerView) { v.Authority.Receipt.Representation = " vless-list" },
		"revision empty":         func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "" },
		"revision leading zero":  func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "012" },
		"revision negative":      func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "-12" },
		"revision fractional":    func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "1.5" },
		"revision text":          func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "rev-1" },
		"revision padded":        func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = " 12" },
		"revision non ascii":     func(v *handoff.OwnerView) { v.Authority.Receipt.Revision = "１２" },
		"object empty":           func(v *handoff.OwnerView) { v.ObjectID = "" },
		"object blank":           func(v *handoff.OwnerView) { v.ObjectID = " \t" },
		"object nbsp":            func(v *handoff.OwnerView) { v.ObjectID = "\u00a0" },
		"object em space":        func(v *handoff.OwnerView) { v.ObjectID = "\u2003" },
		"object ideographic":     func(v *handoff.OwnerView) { v.ObjectID = "\u3000" },
		"object mixed space":     func(v *handoff.OwnerView) { v.ObjectID = " \u00a0\t\u2003\n\u3000" },
		"object NUL":             func(v *handoff.OwnerView) { v.ObjectID = "obj\x00-1" },
		"object invalid UTF-8":   func(v *handoff.OwnerView) { v.ObjectID = "obj\xff" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, defaultParams())
			rc := *h.view.Authority.Receipt // do not mutate shared pointer targets
			h.view.Authority.Receipt = &rc
			mut(&h.view)
			rec, err := h.run()
			h.mustReject(rec, err)
			if n := h.f.count("query"); n != 0 {
				t.Fatalf("query ran %d times for an invalid owner view", n)
			}
			if n := h.f.count("object"); n != 0 {
				t.Fatalf("object callback ran for an invalid owner view")
			}
			if n := h.f.count("owner"); n != 1 {
				t.Fatalf("owner called %d times, want 1", n)
			}
		})
	}
}

func TestLoad_OwnerErrorsFailClosedWithoutFallback(t *testing.T) {
	for name, oe := range map[string]error{
		"generic":     errors.New(leakMarker),
		"unavailable": feed.ErrUnavailable,
		"scope":       feed.ErrScopeDenied,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, defaultParams())
			h.ownerErr = oe
			rec, err := h.run()
			h.mustReject(rec, err)
			if strings.Contains(err.Error(), leakMarker) {
				t.Fatal("error leaked callback detail")
			}
			if h.f.count("owner") != 1 || h.f.count("query") != 0 || h.f.count("object") != 0 || h.f.count("begin") != 1 {
				t.Fatalf("unexpected events: %v", h.f.events())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Stored row validation.
// ---------------------------------------------------------------------------

func TestLoad_StoredRowRejected(t *testing.T) {
	up := strings.ToUpper(refID)
	cases := map[string]func(*harness){
		"no rows":       func(h *harness) { h.f.rows = nil },
		"duplicate row": func(h *harness) { h.f.rows = append(h.f.rows, append([]driver.Value(nil), h.f.rows[0]...)) },
		"extra other row": func(h *harness) {
			r := append([]driver.Value(nil), h.f.rows[0]...)
			r[5], r[6] = "obj-2", otherRef
			h.f.rows = append(h.f.rows, r)
		},
		"short row":              func(h *harness) { h.f.columns = columnNames[:6] },
		"account differs":        func(h *harness) { h.setCol(0, otherUUID) },
		"subscription differs":   func(h *harness) { h.setCol(1, otherUUID) },
		"bearer differs":         func(h *harness) { h.setCol(2, "8") },
		"representation differs": func(h *harness) { h.setCol(3, "other") },
		"representation case":    func(h *harness) { h.setCol(3, "VLESS-LIST") },
		"representation padded":  func(h *harness) { h.setCol(3, "vless-list ") },
		"revision differs":       func(h *harness) { h.setCol(4, "13") },
		"revision leading zero":  func(h *harness) { h.setCol(4, "012") },
		"revision numeric text":  func(h *harness) { h.setCol(4, "12.0") },
		"object differs":         func(h *harness) { h.setCol(5, "obj-2") },
		"object padded":          func(h *harness) { h.setCol(5, " obj-1") },
		"null account":           func(h *harness) { h.setCol(0, nil) },
		"null subscription":      func(h *harness) { h.setCol(1, nil) },
		"null bearer":            func(h *harness) { h.setCol(2, nil) },
		"null representation":    func(h *harness) { h.setCol(3, nil) },
		"null revision":          func(h *harness) { h.setCol(4, nil) },
		"null object":            func(h *harness) { h.setCol(5, nil) },
		"null ref":               func(h *harness) { h.setCol(6, nil) },
		"ref uppercase echoed": func(h *harness) {
			h.setCol(6, up)
			h.prot.Ref = up
		},
		"ref empty echoed": func(h *harness) {
			h.setCol(6, "")
			h.prot.Ref = ""
		},
		"ref not uuid echoed": func(h *harness) {
			h.setCol(6, "ref-1")
			h.prot.Ref = "ref-1"
		},
		"ref version 0 echoed": func(h *harness) {
			v := "a1b2c3d4-e5f6-0789-8abc-def012345678"
			h.setCol(6, v)
			h.prot.Ref = v
		},
		"ref version 9 echoed": func(h *harness) {
			v := "a1b2c3d4-e5f6-9789-8abc-def012345678"
			h.setCol(6, v)
			h.prot.Ref = v
		},
		"ref variant echoed": func(h *harness) {
			v := "a1b2c3d4-e5f6-4789-cabc-def012345678"
			h.setCol(6, v)
			h.prot.Ref = v
		},
		"ref padded echoed": func(h *harness) {
			v := refID + " "
			h.setCol(6, v)
			h.prot.Ref = v
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, defaultParams())
			mut(h)
			rec, err := h.run()
			h.mustReject(rec, err)
			if n := h.f.count("query"); n != 1 {
				t.Fatalf("queries = %d, want exactly 1 (no retry or fallback)", n)
			}
			if h.f.count("object") != 0 {
				t.Fatal("object callback must not run for an invalid stored row")
			}
		})
	}
}

func TestLoad_QueryAndIterationErrors(t *testing.T) {
	cases := map[string]func(*harness){
		"query error":       func(h *harness) { h.f.queryErr = errors.New(leakMarker) },
		"query unavailable": func(h *harness) { h.f.queryErr = feed.ErrUnavailable },
		"iteration error before row": func(h *harness) {
			h.f.nextErr, h.f.nextErrAfter = errors.New(leakMarker), 0
		},
		"iteration error after row": func(h *harness) {
			h.f.nextErr, h.f.nextErrAfter = errors.New(leakMarker), 1
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, defaultParams())
			mut(h)
			rec, err := h.run()
			h.mustReject(rec, err)
			if strings.Contains(err.Error(), leakMarker) {
				t.Fatal("error leaked SQL detail")
			}
			if n := h.f.count("query"); n != 1 {
				t.Fatalf("queries = %d, want 1", n)
			}
			if h.f.count("object") != 0 {
				t.Fatal("object callback must not run")
			}
		})
	}
}

func TestLoad_BeginFailure(t *testing.T) {
	h := newHarness(t, defaultParams())
	h.f.beginErr = errors.New(leakMarker)
	rec, err := h.run()
	h.mustReject(rec, err)
	if strings.Contains(err.Error(), leakMarker) {
		t.Fatal("error leaked driver detail")
	}
	if h.f.count("owner")+h.f.count("query")+h.f.count("object") != 0 {
		t.Fatalf("nothing may run without a transaction: %v", h.f.events())
	}
}

// database/sql itself discards a driver Rows.Close error that follows EOF, so
// a close failure may not be observable to the caller. Whatever happens, rows
// must be closed before the object callback, and an observed failure must be
// reported as the exact sentinel with zero Records.
func TestLoad_RowsCloseErrorHandling(t *testing.T) {
	h := newHarness(t, defaultParams())
	h.f.closeErr = errors.New(leakMarker)
	rec, err := h.run()
	if err != nil {
		h.mustReject(rec, err)
		return
	}
	events := h.f.events()
	closeAt, objectAt := -1, -1
	for i, e := range events {
		switch e {
		case "rows-close":
			closeAt = i
		case "object":
			objectAt = i
		}
	}
	if closeAt < 0 || objectAt < 0 || closeAt > objectAt {
		t.Fatalf("rows not closed before the object callback: %v", events)
	}
}

// ---------------------------------------------------------------------------
// Protected object provenance.
// ---------------------------------------------------------------------------

func TestLoad_ProtectedObjectRejected(t *testing.T) {
	mutKey := func(f func(*handoff.PublicationKey)) func(*harness) {
		return func(h *harness) { f(&h.prot.Publication.Key) }
	}
	cases := map[string]func(*harness){
		"ref empty":             func(h *harness) { h.prot.Ref = "" },
		"ref other":             func(h *harness) { h.prot.Ref = otherRef },
		"ref uppercase":         func(h *harness) { h.prot.Ref = strings.ToUpper(refID) },
		"ref padded":            func(h *harness) { h.prot.Ref = refID + " " },
		"key zero":              func(h *harness) { h.prot.Publication.Key = handoff.PublicationKey{} },
		"key account":           mutKey(func(k *handoff.PublicationKey) { k.Scope.AccountID = otherUUID }),
		"key subscription":      mutKey(func(k *handoff.PublicationKey) { k.Scope.SubscriptionID = otherUUID }),
		"key bearer":            mutKey(func(k *handoff.PublicationKey) { k.Scope.BearerRevision = "8" }),
		"key representation":    mutKey(func(k *handoff.PublicationKey) { k.Scope.Representation = "other" }),
		"key revision":          mutKey(func(k *handoff.PublicationKey) { k.Revision = "13" }),
		"key object":            mutKey(func(k *handoff.PublicationKey) { k.ObjectID = "obj-2" }),
		"snapshot subscription": func(h *harness) { h.prot.Publication.Snapshot.SubscriptionID = otherUUID },
		"snapshot revision":     func(h *harness) { h.prot.Publication.Snapshot.Revision = "13" },
		"duplicate fragment": func(h *harness) {
			h.prot.Fragments = append(h.prot.Fragments, h.prot.Fragments[0])
		},
		"empty client entry": func(h *harness) { h.prot.Fragments[0].ClientEntry = "" },
		"fragment other publication": func(h *harness) {
			h.prot.Fragments[0].Key.Publication.ObjectID = "obj-2"
		},
		"duplicate missing": func(h *harness) {
			h.prot.Missing = append(h.prot.Missing, h.prot.Missing[0])
		},
		"missing conflicts with fragment": func(h *harness) {
			h.prot.Missing = append(h.prot.Missing, h.prot.Fragments[0].Key)
		},
		"missing other publication": func(h *harness) {
			h.prot.Missing[0].Publication.Revision = "13"
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, defaultParams())
			// Do not alias slices of the default fixture across subtests.
			h.prot.Fragments = append([]handoff.Fragment(nil), h.prot.Fragments...)
			h.prot.Missing = append([]handoff.FragmentKey(nil), h.prot.Missing...)
			mut(h)
			rec, err := h.run()
			h.mustReject(rec, err)
			if h.f.count("object") != 1 || h.f.count("query") != 1 {
				t.Fatalf("object/query calls: %v", h.f.events())
			}
		})
	}
}

func TestLoad_ObjectErrorsAreNeverConfirmedMissing(t *testing.T) {
	for name, oe := range map[string]error{
		"generic":     errors.New(leakMarker),
		"unavailable": feed.ErrUnavailable,
		"untrusted":   feed.ErrUntrustedSnapshot,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, defaultParams())
			h.objErr = oe
			// Even a partially filled value alongside an error must not leak.
			rec, err := h.run()
			h.mustReject(rec, err)
			if strings.Contains(err.Error(), leakMarker) {
				t.Fatal("error leaked callback detail")
			}
			if h.f.count("object") != 1 || h.f.count("query") != 1 {
				t.Fatalf("no second read or fallback allowed: %v", h.f.events())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Commit, cancellation and request isolation.
// ---------------------------------------------------------------------------

func TestLoad_CommitFailureReturnsNothing(t *testing.T) {
	h := newHarness(t, defaultParams())
	h.f.commitErr = errors.New(leakMarker)
	rec, err := h.run()
	if err != feed.ErrUntrustedSnapshot {
		t.Fatalf("err = %v, want exact feed.ErrUntrustedSnapshot", err)
	}
	if !reflect.DeepEqual(rec, handoff.Records{}) {
		t.Fatal("records returned although commit failed")
	}
	if h.f.count("commit") != 1 || h.f.count("object") != 1 {
		t.Fatalf("events = %v", h.f.events())
	}
}

func TestLoad_CancellationDuringCallbacks(t *testing.T) {
	t.Run("in owner", func(t *testing.T) {
		h := newHarness(t, defaultParams())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.ownerHook = cancel
		rec, err := h.call(ctx)
		h.mustReject(rec, err)
	})
	t.Run("in object", func(t *testing.T) {
		h := newHarness(t, defaultParams())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.objectHook = cancel
		rec, err := h.call(ctx)
		if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(rec, handoff.Records{}) {
			t.Fatalf("got %v / %+v, want sentinel and zero records", err, rec)
		}
		if !h.f.waitRolledBack() && h.f.count("commit") == 0 {
			t.Fatal("transaction neither committed nor rolled back")
		}
	})
}

func TestLoad_NoCrossRequestStateAndOneReadPerCall(t *testing.T) {
	h := newHarness(t, defaultParams())
	load := h.load()
	ctx := context.Background()

	rec1, err := load(ctx, h.p.scope)
	h.mustSucceed(rec1, err)

	// A failing request in between must not poison or be served from the first.
	h.objErr = errors.New(leakMarker)
	rec2, err := load(ctx, h.p.scope)
	if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(rec2, handoff.Records{}) {
		t.Fatalf("second call: %v / %+v", err, rec2)
	}
	h.objErr = nil

	rec3, err := load(ctx, h.p.scope)
	if err != nil {
		t.Fatalf("third call: %v", err)
	}
	if !reflect.DeepEqual(rec1, rec3) {
		t.Fatal("equal inputs must give equal records without shared state")
	}
	for ev, want := range map[string]int{"begin": 3, "owner": 3, "query": 3, "object": 3} {
		if got := h.f.count(ev); got != want {
			t.Fatalf("%s = %d, want %d (one read per call, no caching)", ev, got, want)
		}
	}
}

func TestLoad_ConcurrentCallsAreIndependent(t *testing.T) {
	h := newHarness(t, defaultParams())
	load := h.load()
	const n = 8
	var wg sync.WaitGroup
	recs := make([]handoff.Records, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			recs[i], errs[i] = load(ctx, h.p.scope)
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if !reflect.DeepEqual(recs[0], recs[i]) {
			t.Fatalf("call %d returned different records", i)
		}
	}
	for ev, want := range map[string]int{"begin": n, "owner": n, "query": n, "object": n, "commit": n} {
		if got := h.f.count(ev); got != want {
			t.Fatalf("%s = %d, want %d", ev, got, want)
		}
	}
}
