package pgread_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"sync"
	"testing"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
)

// ssStep scripts one query. rowsFn (when set) is evaluated lazily so a step
// can return ciphertext captured from an earlier insert. rowsFn is invoked
// with d.mu held; it must not call d.snapshot() or otherwise lock d.mu.
type ssStep struct {
	cols     []string
	rows     [][]driver.Value
	rowsFn   func(d *ssDB) [][]driver.Value
	qerr     error
	nextErr  error
	closeErr error
}

// ssDB is a synthetic driver; it records only counts and bound arguments.
type ssDB struct {
	mu        sync.Mutex
	steps     []ssStep
	affected  []int64 // per exec, in order; missing means failure
	begins    int
	commits   int
	rollbacks int
	execs     int
	queries   int
	sealed    []byte // last []byte argument of any exec
	qargs     [][]driver.NamedValue
}

type ssConn struct{ d *ssDB }
type ssTx struct{ d *ssDB }
type ssRows struct {
	d    *ssDB
	s    ssStep
	rows [][]driver.Value
	i    int
}

func (d *ssDB) Connect(context.Context) (driver.Conn, error) { return ssConn{d}, nil }
func (d *ssDB) Driver() driver.Driver                        { return nil }
func (c ssConn) Prepare(string) (driver.Stmt, error)         { return nil, errors.New("unsupported") }
func (c ssConn) Close() error                                { return nil }
func (c ssConn) Begin() (driver.Tx, error)                   { return nil, errors.New("unsupported") }
func (c ssConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	c.d.begins++
	return ssTx{c.d}, nil
}
func (t ssTx) Commit() error {
	t.d.mu.Lock()
	defer t.d.mu.Unlock()
	t.d.commits++
	return nil
}
func (t ssTx) Rollback() error {
	t.d.mu.Lock()
	defer t.d.mu.Unlock()
	t.d.rollbacks++
	return nil
}
func (c ssConn) ExecContext(_ context.Context, _ string, a []driver.NamedValue) (driver.Result, error) {
	d := c.d
	d.mu.Lock()
	defer d.mu.Unlock()
	n := d.execs
	d.execs++
	for _, v := range a {
		if b, ok := v.Value.([]byte); ok {
			d.sealed = append([]byte(nil), b...)
		}
	}
	if n >= len(d.affected) {
		return nil, errors.New("unscripted")
	}
	return driver.RowsAffected(d.affected[n]), nil
}
func (c ssConn) QueryContext(_ context.Context, _ string, a []driver.NamedValue) (driver.Rows, error) {
	d := c.d
	d.mu.Lock()
	defer d.mu.Unlock()
	n := d.queries
	d.queries++
	d.qargs = append(d.qargs, a)
	if n >= len(d.steps) {
		return nil, errors.New("unscripted")
	}
	s := d.steps[n]
	if s.qerr != nil {
		return nil, s.qerr
	}
	rows := s.rows
	if s.rowsFn != nil {
		rows = s.rowsFn(d)
	}
	return &ssRows{d: d, s: s, rows: rows}, nil
}
func (r *ssRows) Columns() []string { return r.s.cols }
func (r *ssRows) Close() error      { return r.s.closeErr }
func (r *ssRows) Next(dest []driver.Value) error {
	if r.i < len(r.rows) {
		copy(dest, r.rows[r.i])
		r.i++
		return nil
	}
	if r.s.nextErr != nil {
		return r.s.nextErr
	}
	return io.EOF
}

func (d *ssDB) snapshot() (begins, commits, rollbacks, execs, queries int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.begins, d.commits, d.rollbacks, d.execs, d.queries
}

func ssOpen(t *testing.T, d *ssDB) *sql.DB {
	t.Helper()
	db := sql.OpenDB(d)
	t.Cleanup(func() { db.Close() })
	return db
}

// ssWorld builds real positive inputs: a proof, and an independent owner view
// and protected object for exactly the proof's publication and receipt.
func ssWorld(t *testing.T) (pgread.UsageProof, handoff.OwnerView, pgread.Protected, *harness) {
	t.Helper()
	w := stWorld()
	p := stConfirm(t, w)
	if upZero(p) {
		t.Fatal("proof")
	}
	h := newHarness(t, params{scope: w.key.Scope, rev: w.key.Revision, obj: w.key.ObjectID, ref: stRef})
	rc := w.rc
	h.view.Authority.Receipt = &rc
	return p, h.view, h.prot, h
}

// ssFetchRows is the stored projection+usage join result for stWorld.
func ssFetchRows() [][]driver.Value {
	w := stWorld()
	var out [][]driver.Value
	for _, r := range upReporters() {
		out = append(out, []driver.Value{stRef, int64(11), "5", "1000", nil,
			itoa(w.rc.AsOf.UnixNano()), itoa(w.rc.ValidUntil.UnixNano()), itoa(w.rc.Header.ExpiresAt.UnixNano()),
			int64(10), int64(7), upObs.UnixNano(),
			r.Chain, r.Incarnation, r.Node, r.Assignment, int64(r.Generation), int64(r.MinAck)})
	}
	return out
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func ssFetchStep() ssStep {
	return ssStep{cols: make([]string, 17), rows: ssFetchRows()}
}

func ssSealedStep(fn func(d *ssDB) [][]driver.Value) ssStep {
	return ssStep{cols: []string{"sealed"}, rowsFn: fn}
}

func ssRow(b []byte) func(*ssDB) [][]driver.Value {
	return func(*ssDB) [][]driver.Value { return [][]driver.Value{{b}} }
}

func ssCaptured(d *ssDB) [][]driver.Value { return [][]driver.Value{{d.sealed}} }

func ssMustFail(t *testing.T, name string, err error) {
	t.Helper()
	if err != feed.ErrUntrustedSnapshot {
		t.Errorf("%s: got %v, want exactly ErrUntrustedSnapshot", name, err)
	}
}

func TestSealedStoreRefusedBeforeDB(t *testing.T) {
	c := ocCodec(t, 0)
	p, view, prot, _ := ssWorld(t)
	bg := context.Background()

	// Positive control: the same inputs do reach the database.
	ctl := &ssDB{}
	ssMustFail(t, "control (unscripted db)", c.RecordSealed(bg, ssOpen(t, ctl), p, view, prot))
	if b, _, _, _, _ := ctl.snapshot(); b != 1 {
		t.Fatalf("positive control did not reach the database: begins=%d", b)
	}

	canceled, cancel := context.WithCancel(bg)
	cancel()

	// A proof for another publication.
	w2 := stWorld()
	w2.key.Revision, w2.rc.Revision, w2.key.ObjectID = "8", "8", "obj-8"
	other := stConfirm(t, w2)

	type in struct {
		c    *pgread.ObjectCodec
		ctx  context.Context
		nodb bool
		p    pgread.UsageProof
		v    handoff.OwnerView
		o    pgread.Protected
	}
	mut := func(f func(*in)) in {
		x := in{c: c, ctx: bg, p: p, v: view, o: prot}
		f(&x)
		return x
	}
	recv := func(f func(r *feed.Receipt)) handoff.OwnerView {
		v := view
		r := *view.Authority.Receipt
		f(&r)
		v.Authority.Receipt = &r
		return v
	}
	cases := map[string]in{
		"nil codec":       mut(func(x *in) { x.c = nil }),
		"zero codec":      mut(func(x *in) { x.c = &pgread.ObjectCodec{} }),
		"nil ctx":         mut(func(x *in) { x.ctx = upNilCtx }),
		"canceled ctx":    mut(func(x *in) { x.ctx = canceled }),
		"nil db":          mut(func(x *in) { x.nodb = true }),
		"zero proof":      mut(func(x *in) { x.p = pgread.UsageProof{} }),
		"other proof":     mut(func(x *in) { x.p = other }),
		"nil receipt":     mut(func(x *in) { x.v.Authority.Receipt = nil }),
		"receipt differs": mut(func(x *in) { x.v = recv(func(r *feed.Receipt) { r.AuthorityWatermark = "6" }) }),
		"header differs":  mut(func(x *in) { x.v = recv(func(r *feed.Receipt) { r.Header.QuotaBytes = "999" }) }),
		"owner object":    mut(func(x *in) { x.v.ObjectID = "obj-2" }),
		"zero object":     mut(func(x *in) { x.o = pgread.Protected{} }),
		"empty ref":       mut(func(x *in) { x.o.Ref = "" }),
		"bad ref":         mut(func(x *in) { x.o.Ref = "not-a-uuid" }),
		"object key":      mut(func(x *in) { x.o.Publication.Key.ObjectID = "obj-2" }),
		"object revision": mut(func(x *in) { x.o.Publication.Key.Revision = "10" }),
		"unsealable":      mut(func(x *in) { x.o.Fragments = []handoff.Fragment{{Key: x.o.Missing[0], ClientEntry: "x"}} }),
	}
	for name, x := range cases {
		d := &ssDB{}
		var db *sql.DB
		if !x.nodb {
			db = ssOpen(t, d)
		}
		ssMustFail(t, name, x.c.RecordSealed(x.ctx, db, x.p, x.v, x.o))
		if b, cm, rb, e, q := d.snapshot(); b+cm+rb+e+q != 0 {
			t.Errorf("%s: database touched", name)
		}
	}
}

func TestSealedStoreFreshInsertAndSameTxVerification(t *testing.T) {
	c := ocCodec(t, 0)
	p, view, prot, _ := ssWorld(t)
	d := &ssDB{affected: []int64{1, 1, 1}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssCaptured)}}
	if err := c.RecordSealed(context.Background(), ssOpen(t, d), p, view, prot); err != nil {
		t.Fatalf("fresh: %v", err)
	}
	_, cm, rb, e, q := d.snapshot()
	if cm != 1 || rb != 0 || e != 3 || q != 2 {
		t.Fatalf("commits=%d rollbacks=%d execs=%d queries=%d", cm, rb, e, q)
	}
	got, err := c.Open(ocPK(&harness{p: params{scope: prot.Publication.Key.Scope, rev: prot.Publication.Key.Revision, obj: prot.Publication.Key.ObjectID}}), prot.Ref, d.sealed)
	if err != nil || !reflect.DeepEqual(got, prot) {
		t.Fatalf("inserted ciphertext does not reopen to the object: %v", err)
	}
	if bytes.Contains(d.sealed, []byte("vless://synthetic-A")) {
		t.Fatal("plaintext stored")
	}
}

func TestSealedStoreReplayIsNotCiphertextEquality(t *testing.T) {
	c := ocCodec(t, 0)
	p, view, prot, _ := ssWorld(t)
	// The stored row was sealed by an earlier call: different random bytes,
	// same object. The replay inserts only the conflicting projection attempt.
	orig, err := c.Seal(view, prot)
	if err != nil {
		t.Fatal(err)
	}
	d := &ssDB{affected: []int64{0}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssRow(orig))}}
	if err := c.RecordSealed(context.Background(), ssOpen(t, d), p, view, prot); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if _, cm, rb, e, _ := d.snapshot(); cm != 1 || rb != 0 || e != 1 {
		t.Fatalf("commits=%d rollbacks=%d execs=%d (replay must not insert or update)", cm, rb, e)
	}
}

func TestSealedStoreFailuresRollBack(t *testing.T) {
	c := ocCodec(t, 0)
	p, view, prot, _ := ssWorld(t)
	orig, _ := c.Seal(view, prot)

	changed := prot
	changed.Fragments = []handoff.Fragment{{Key: prot.Fragments[0].Key, ClientEntry: "vless://synthetic-other"}}
	diff, err := c.Seal(view, changed)
	if err != nil {
		t.Fatalf("seal changed: %v", err)
	}
	wrongKey, _ := ocCodec(t, 1).Seal(view, prot)
	boom := errors.New("boom")

	cases := map[string]*ssDB{
		"projection exec error":  {affected: nil, steps: []ssStep{ssFetchStep()}},
		"projection affected 2":  {affected: []int64{2}, steps: []ssStep{ssFetchStep()}},
		"usage not inserted":     {affected: []int64{1, 0}, steps: []ssStep{ssFetchStep()}},
		"sealed not inserted":    {affected: []int64{1, 1, 0}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssCaptured)}},
		"sealed affected 2":      {affected: []int64{1, 1, 2}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssCaptured)}},
		"pair fetch fails":       {affected: []int64{1, 1, 1}, steps: []ssStep{{qerr: boom}}},
		"pair fetch empty":       {affected: []int64{1, 1, 1}, steps: []ssStep{{cols: make([]string, 17)}}},
		"stored query fails":     {affected: []int64{1, 1, 1}, steps: []ssStep{ssFetchStep(), {qerr: boom}}},
		"stored row missing":     {affected: []int64{1, 1, 1}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssRow(nil))}},
		"substituted ciphertext": {affected: []int64{1, 1, 1}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssRow([]byte("substitute-not-sealed-bytes-0123456789")))}},
		"stored other content":   {affected: []int64{1, 1, 1}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssRow(diff))}},
		"stored other key":       {affected: []int64{1, 1, 1}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssRow(wrongKey))}},
		"replay other content":   {affected: []int64{0}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssRow(diff))}},
		"replay other key":       {affected: []int64{0}, steps: []ssStep{ssFetchStep(), ssSealedStep(ssRow(wrongKey))}},
		"replay without sealed":  {affected: []int64{0}, steps: []ssStep{ssFetchStep(), {cols: []string{"sealed"}}}},
		"legacy pair, no sealed": {affected: []int64{0}, steps: []ssStep{ssFetchStep(), {cols: []string{"sealed"}}}},
		"replay duplicates":      {affected: []int64{0}, steps: []ssStep{ssFetchStep(), {cols: []string{"sealed"}, rows: [][]driver.Value{{orig}, {orig}}}}},
	}
	for name, d := range cases {
		err := c.RecordSealed(context.Background(), ssOpen(t, d), p, view, prot)
		ssMustFail(t, name, err)
		if err != nil && errors.Is(err, boom) {
			t.Errorf("%s: cause leaked", name)
		}
		if b, cm, rb, e, _ := d.snapshot(); cm != 0 || rb != 1 || b != 1 || e > 3 {
			t.Errorf("%s: begins=%d commits=%d rollbacks=%d execs=%d", name, b, cm, rb, e)
		}
	}
}

func TestSealedStoreCanceledDuringWorkRollsBack(t *testing.T) {
	c := ocCodec(t, 0)
	p, view, prot, _ := ssWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	step := ssSealedStep(func(d *ssDB) [][]driver.Value { cancel(); return ssCaptured(d) })
	d := &ssDB{affected: []int64{1, 1, 1}, steps: []ssStep{ssFetchStep(), step}}
	ssMustFail(t, "canceled", c.RecordSealed(ctx, ssOpen(t, d), p, view, prot))
	if _, cm, _, _, _ := d.snapshot(); cm != 0 {
		t.Fatal("committed after cancellation")
	}
}

func TestSealedStoreCommitOnlyAfterVerification(t *testing.T) {
	c := ocCodec(t, 0)
	p, view, prot, _ := ssWorld(t)
	d := &ssDB{affected: []int64{1, 1, 1}, steps: []ssStep{ssFetchStep(), ssSealedStep(func(d *ssDB) [][]driver.Value {
		// rowsFn runs from ssConn.QueryContext with d.mu already held, so it
		// must read d.commits directly; d.snapshot() would re-lock and deadlock.
		if d.commits != 0 {
			t.Error("committed before the stored ciphertext was verified")
		}
		return ssCaptured(d)
	})}}
	if err := c.RecordSealed(context.Background(), ssOpen(t, d), p, view, prot); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// StoredObject
// ---------------------------------------------------------------------------

func ssReader(t *testing.T, c *pgread.ObjectCodec, s ...ssStep) (*ssDB, *sql.Tx) {
	t.Helper()
	d := &ssDB{steps: s}
	tx, err := ssOpen(t, d).BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return d, tx
}

func TestSealedStoreStoredObjectSuccessOnCallerTx(t *testing.T) {
	c := ocCodec(t, 0)
	_, view, prot, h := ssWorld(t)
	sealed, err := c.Seal(view, prot)
	if err != nil {
		t.Fatal(err)
	}
	// A separate codec with the same dedicated key reads it.
	rd := ocCodec(t, 0).StoredObject()
	d, tx := ssReader(t, c, ssSealedStep(ssRow(sealed)))
	pk := ocPK(h)
	got, err := rd(context.Background(), tx, pk, prot.Ref)
	if err != nil || !reflect.DeepEqual(got, prot) {
		t.Fatalf("read: %v", err)
	}
	_, cm, rb, e, q := d.snapshot()
	if q != 1 || e != 0 || cm != 0 || rb != 0 {
		t.Fatalf("queries=%d execs=%d commits=%d rollbacks=%d", q, e, cm, rb)
	}
	// All seven coordinates are bound.
	s := pk.Scope
	want := []string{s.AccountID, s.SubscriptionID, s.BearerRevision, s.Representation, pk.Revision, pk.ObjectID, prot.Ref}
	for _, w := range want {
		found := false
		for _, a := range d.qargs[0] {
			if v, ok := a.Value.(string); ok && v == w {
				found = true
			}
		}
		if !found {
			t.Error("a coordinate is not bound as a parameter")
		}
	}
	if len(d.qargs[0]) != 7 {
		t.Errorf("bound %d parameters, want 7", len(d.qargs[0]))
	}
}

func TestSealedStoreStoredObjectFailures(t *testing.T) {
	c := ocCodec(t, 0)
	_, view, prot, h := ssWorld(t)
	sealed, _ := c.Seal(view, prot)
	boom := errors.New("boom")
	one := func(v driver.Value) ssStep { return ssStep{cols: []string{"sealed"}, rows: [][]driver.Value{{v}}} }
	tooBig := make([]byte, 4194332+1)

	cases := map[string]ssStep{
		"query error":     {qerr: boom},
		"no row":          {cols: []string{"sealed"}},
		"duplicate rows":  {cols: []string{"sealed"}, rows: [][]driver.Value{{sealed}, {sealed}}},
		"two columns":     {cols: []string{"a", "b"}, rows: [][]driver.Value{{sealed, sealed}}},
		"no columns":      {rows: [][]driver.Value{{}}},
		"string value":    one(string(sealed)),
		"int value":       one(int64(1)),
		"null":            one(nil),
		"bool value":      one(true),
		"garbage bytes":   one([]byte("not sealed")),
		"empty bytes":     one([]byte{}),
		"oversized bytes": one(tooBig),
		"iteration error": {cols: []string{"sealed"}, rows: [][]driver.Value{{sealed}}, nextErr: boom},
		"close error":     {cols: []string{"sealed"}, rows: [][]driver.Value{{sealed}}, closeErr: boom},
	}
	pk := ocPK(h)
	for name, s := range cases {
		d, tx := ssReader(t, c, s)
		got, err := c.StoredObject()(context.Background(), tx, pk, prot.Ref)
		ocRejectOpen(t, name, got, err)
		if _, cm, rb, _, _ := d.snapshot(); cm != 0 || rb != 0 {
			t.Errorf("%s: reader ended the caller's transaction", name)
		}
	}

	// Wrong codec key, wrong reference and invalid inputs never succeed.
	d, tx := ssReader(t, c, one(sealed), one(sealed), one(sealed))
	got, err := ocCodec(t, 1).StoredObject()(context.Background(), tx, pk, prot.Ref)
	ocRejectOpen(t, "wrong key", got, err)
	got, err = c.StoredObject()(context.Background(), tx, pk, otherRef)
	ocRejectOpen(t, "other ref", got, err)
	got, err = (*pgread.ObjectCodec)(nil).StoredObject()(context.Background(), tx, pk, prot.Ref)
	ocRejectOpen(t, "nil codec", got, err)
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err = c.StoredObject()(cctx, tx, pk, prot.Ref)
	ocRejectOpen(t, "canceled", got, err)
	got, err = c.StoredObject()(context.Background(), nil, pk, prot.Ref)
	ocRejectOpen(t, "nil tx", got, err)
	if _, cm, rb, _, _ := d.snapshot(); cm != 0 || rb != 0 {
		t.Error("reader ended the caller's transaction")
	}
}

func TestSealedStoreStoredObjectWorksWithNew(t *testing.T) {
	// The exported reader plugs into New like any other ObjectReader.
	c := ocCodec(t, 0)
	if c.StoredObject() == nil {
		t.Fatal("nil reader")
	}
}
