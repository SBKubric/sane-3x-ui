package pgread_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgread"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/pgusage"
)

// Scripted synthetic driver: one step per statement, in order. A successful
// pgusage.ReadCovered issues exactly two: the coverage boolean, then the
// six-column usage row.
type upStep struct {
	cols     []string
	rows     [][]driver.Value
	queryErr error
	onEOF    func()
}

type upDB struct {
	steps              []upStep
	sqls               []string
	args               [][]driver.NamedValue
	commits, rollbacks int
}

type upConn struct{ d *upDB }
type upTx struct{ d *upDB }
type upRows struct {
	d    *upDB
	s    upStep
	next int
}

func (d *upDB) Connect(context.Context) (driver.Conn, error) { return upConn{d}, nil }
func (d *upDB) Driver() driver.Driver                        { return nil }
func (c upConn) Prepare(string) (driver.Stmt, error)         { return nil, errors.New("unsupported") }
func (c upConn) Close() error                                { return nil }
func (c upConn) Begin() (driver.Tx, error)                   { return upTx{c.d}, nil }
func (t upTx) Commit() error                                 { t.d.commits++; return nil }
func (t upTx) Rollback() error                               { t.d.rollbacks++; return nil }
func (c upConn) QueryContext(_ context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	d := c.d
	i := len(d.sqls)
	d.sqls = append(d.sqls, q)
	d.args = append(d.args, a)
	if i >= len(d.steps) {
		return nil, errors.New("unscripted")
	}
	if d.steps[i].queryErr != nil {
		return nil, d.steps[i].queryErr
	}
	return &upRows{d: d, s: d.steps[i]}, nil
}
func (r *upRows) Columns() []string { return r.s.cols }
func (r *upRows) Close() error      { return nil }
func (r *upRows) Next(dest []driver.Value) error {
	if r.next < len(r.s.rows) {
		copy(dest, r.s.rows[r.next])
		r.next++
		return nil
	}
	if r.s.onEOF != nil {
		r.s.onEOF()
	}
	return io.EOF
}

const (
	upSub    = "123e4567-e89b-12d3-a456-426614174000"
	upAcct   = "623e4567-e89b-12d3-a456-426614174006"
	upChain  = "223e4567-e89b-12d3-a456-426614174001"
	upInc    = "323e4567-e89b-12d3-a456-426614174002"
	upNode   = "423e4567-e89b-12d3-a456-426614174003"
	upAsg    = "523e4567-e89b-12d3-a456-426614174004"
	upChain2 = "223e4567-e89b-12d3-a456-426614174011"
	upInc2   = "323e4567-e89b-12d3-a456-426614174012"
	upOther  = "723e4567-e89b-12d3-a456-426614174099"
)

var (
	upT0       = time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	upObs      = upT0.Add(-time.Minute)
	upReadCols = []string{"subscription_id", "epoch", "spent", "up", "down", "observed_at_ns"}
	upNilCtx   context.Context
)

func upCov(v driver.Value) upStep {
	return upStep{cols: []string{"covered"}, rows: [][]driver.Value{{v}}}
}

func upRead(up, down string, obs any) upStep {
	u, _ := strconv.ParseInt(up, 10, 64)
	d, _ := strconv.ParseInt(down, 10, 64)
	return upReadSpent(u+d, up, down, obs)
}

func upReadSpent(spent int64, up, down string, obs any) upStep {
	return upStep{cols: upReadCols, rows: [][]driver.Value{{upSub, int64(11), spent, up, down, obs}}}
}

type upWorld struct {
	key handoff.PublicationKey
	rc  feed.Receipt
	cov pgusage.Coverage
}

func upReporters() []pgusage.Reporter {
	return []pgusage.Reporter{
		{Chain: upChain, Incarnation: upInc, Node: upNode, Assignment: upAsg, Generation: 3, MinAck: 5},
		{Chain: upChain2, Incarnation: upInc2, Node: upNode, Assignment: upAsg, Generation: 4, MinAck: 6},
	}
}

func upBaseUsage(up, down string) upWorld {
	exp := upT0.Add(48 * time.Hour)
	return upWorld{
		key: handoff.PublicationKey{
			Scope:    delivery.ReadKey{AccountID: upAcct, SubscriptionID: upSub, BearerRevision: "3", Representation: "plain"},
			Revision: "9", ObjectID: "obj-9",
		},
		rc: feed.Receipt{
			AccountID: upAcct, SubscriptionID: upSub, Revision: "9", Representation: "plain",
			AuthorityWatermark: "5", BearerRevision: "3",
			AsOf: upT0, ValidUntil: upT0.Add(10 * time.Minute),
			Header: feed.Header{QuotaBytes: "1000", PendingDurationMs: "0", ExpiresAt: &exp,
				Usage: feed.Usage{UpBytes: up, DownBytes: down, ObservedAt: upObs}},
		},
		cov: pgusage.Coverage{Subscription: upSub, Epoch: 11, VerifiedAt: upT0.Add(-time.Minute),
			ValidUntil: upT0.Add(10 * time.Minute), Reporters: upReporters()},
	}
}

func upBase() upWorld { return upBaseUsage("10", "7") }

func upOpen(t *testing.T, steps ...upStep) (*upDB, *sql.Tx) {
	t.Helper()
	d := &upDB{steps: steps}
	db := sql.OpenDB(d)
	t.Cleanup(func() { db.Close() })
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	return d, tx
}

func upZero(p pgread.UsageProof) bool { return reflect.DeepEqual(p, pgread.UsageProof{}) }

func upConfirmSteps(up, down string) []upStep {
	return []upStep{upCov(true), upRead(up, down, upObs.UnixNano())}
}

func TestUsageConfirmPublication(t *testing.T) {
	w := upBase()
	want := upBase()
	d, tx := upOpen(t, upConfirmSteps("10", "7")...)
	p, err := pgread.ConfirmUsage(context.Background(), tx, w.key, &w.rc, w.cov)
	if err != nil || upZero(p) {
		t.Fatalf("got %v, zero=%v", err, upZero(p))
	}
	if len(d.sqls) != 2 || d.commits != 0 || d.rollbacks != 0 {
		t.Fatalf("queries=%d commits=%d rollbacks=%d", len(d.sqls), d.commits, d.rollbacks)
	}
	if !reflect.DeepEqual(d.args[1][0].Value, upSub) || !reflect.DeepEqual(d.args[1][1].Value, int64(11)) {
		t.Fatalf("read args %v", d.args[1])
	}
	if !reflect.DeepEqual(w, want) {
		t.Fatal("inputs mutated")
	}
}

func TestUsageConfirmBoundaries(t *testing.T) {
	w := upBase()
	w.cov.ValidUntil = w.rc.ValidUntil // equal is enough
	loc := time.FixedZone("x", 3600)
	w.rc.Header.Usage.ObservedAt = upObs.In(loc) // time.Equal, not ==
	_, tx := upOpen(t, upConfirmSteps("10", "7")...)
	if p, err := pgread.ConfirmUsage(context.Background(), tx, w.key, &w.rc, w.cov); err != nil || upZero(p) {
		t.Fatalf("equal validity / other zone: %v", err)
	}
}

func TestUsageConfirmRefuses(t *testing.T) {
	tm := func(f func(*feed.Receipt)) func(*upWorld) { return func(w *upWorld) { f(&w.rc) } }
	gap := []upStep{upCov(true), upReadSpent(30, "10", "7", upObs.UnixNano())}
	cases := map[string]struct {
		mut   func(*upWorld)
		steps []upStep
	}{
		"key bad account":        {mut: func(w *upWorld) { w.key.Scope.AccountID = "x" }},
		"key bad subscription":   {mut: func(w *upWorld) { w.key.Scope.SubscriptionID = upOther[:35] }},
		"key noncanonical bear":  {mut: func(w *upWorld) { w.key.Scope.BearerRevision = "03" }},
		"key blank repr":         {mut: func(w *upWorld) { w.key.Scope.Representation = " " }},
		"key noncanonical rev":   {mut: func(w *upWorld) { w.key.Revision = "09" }},
		"key blank object":       {mut: func(w *upWorld) { w.key.ObjectID = "" }},
		"receipt other account":  {mut: tm(func(r *feed.Receipt) { r.AccountID = upOther })},
		"receipt other sub":      {mut: tm(func(r *feed.Receipt) { r.SubscriptionID = upOther })},
		"receipt other repr":     {mut: tm(func(r *feed.Receipt) { r.Representation = "b64" })},
		"receipt other bearer":   {mut: tm(func(r *feed.Receipt) { r.BearerRevision = "4" })},
		"receipt other revision": {mut: tm(func(r *feed.Receipt) { r.Revision = "10" })},
		"watermark empty":        {mut: tm(func(r *feed.Receipt) { r.AuthorityWatermark = "" })},
		"watermark noncanonical": {mut: tm(func(r *feed.Receipt) { r.AuthorityWatermark = "05" })},
		"asof zero":              {mut: tm(func(r *feed.Receipt) { r.AsOf = time.Time{} })},
		"asof equals valid":      {mut: tm(func(r *feed.Receipt) { r.AsOf = r.ValidUntil })},
		"asof after valid":       {mut: tm(func(r *feed.Receipt) { r.AsOf = r.ValidUntil.Add(time.Second) })},
		"expiry zero":            {mut: tm(func(r *feed.Receipt) { z := time.Time{}; r.Header.ExpiresAt = &z })},
		"expiry equals asof":     {mut: tm(func(r *feed.Receipt) { e := r.AsOf; r.Header.ExpiresAt = &e })},
		"expiry before asof":     {mut: tm(func(r *feed.Receipt) { e := r.AsOf.Add(-time.Second); r.Header.ExpiresAt = &e })},
		"coverage other sub":     {mut: func(w *upWorld) { w.cov.Subscription = upOther }},
		"coverage ends early":    {mut: func(w *upWorld) { w.cov.ValidUntil = w.rc.ValidUntil.Add(-time.Nanosecond) }},
		"coverage starts late":   {mut: func(w *upWorld) { w.cov.VerifiedAt = w.rc.AsOf.Add(time.Nanosecond) }},
		"coverage empty roster":  {mut: func(w *upWorld) { w.cov.Reporters = nil }},
		"usage differs up":       {mut: tm(func(r *feed.Receipt) { r.Header.Usage.UpBytes = "11" })},
		"usage differs down":     {mut: tm(func(r *feed.Receipt) { r.Header.Usage.DownBytes = "8" })},
		"usage differs observed": {mut: tm(func(r *feed.Receipt) { r.Header.Usage.ObservedAt = upObs.Add(time.Nanosecond) })},
		"usage has reason":       {mut: tm(func(r *feed.Receipt) { r.Header.Usage.Reason = "USAGE_GAP" })},
		"usage zero time":        {mut: tm(func(r *feed.Receipt) { r.Header.Usage.ObservedAt = time.Time{} })},
		"ledger has gap":         {steps: gap},
		"ledger not observed":    {steps: []upStep{upCov(true), upReadSpent(0, "0", "0", nil)}},
		"ledger differs":         {steps: []upStep{upCov(true), upRead("10", "8", upObs.UnixNano())}},
		"ledger time differs":    {steps: []upStep{upCov(true), upRead("10", "7", upObs.Add(time.Second).UnixNano())}},
		"not covered":            {steps: []upStep{upCov(false), upRead("10", "7", upObs.UnixNano())}},
		"query error":            {steps: []upStep{{queryErr: errors.New("boom")}}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := upBase()
			if c.mut != nil {
				c.mut(&w)
			}
			steps := c.steps
			if steps == nil {
				steps = upConfirmSteps("10", "7")
			}
			d, tx := upOpen(t, steps...)
			p, err := pgread.ConfirmUsage(context.Background(), tx, w.key, &w.rc, w.cov)
			if err != feed.ErrUntrustedSnapshot || !upZero(p) {
				t.Fatalf("got %v, zero=%v", err, upZero(p))
			}
			if d.commits != 0 || d.rollbacks != 0 {
				t.Fatal("tx ended")
			}
		})
	}
}

func TestUsageConfirmInvalidDependencies(t *testing.T) {
	w := upBase()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	d, tx := upOpen(t, upConfirmSteps("10", "7")...)
	for name, f := range map[string]func() (pgread.UsageProof, error){
		"nil ctx": func() (pgread.UsageProof, error) { return pgread.ConfirmUsage(upNilCtx, tx, w.key, &w.rc, w.cov) },
		"nil tx": func() (pgread.UsageProof, error) {
			return pgread.ConfirmUsage(context.Background(), nil, w.key, &w.rc, w.cov)
		},
		"canceled": func() (pgread.UsageProof, error) { return pgread.ConfirmUsage(canceled, tx, w.key, &w.rc, w.cov) },
		"nil rcpt": func() (pgread.UsageProof, error) {
			return pgread.ConfirmUsage(context.Background(), tx, w.key, nil, w.cov)
		},
	} {
		if p, err := f(); err != feed.ErrUntrustedSnapshot || !upZero(p) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if len(d.sqls) != 0 {
		t.Fatalf("queried %d times", len(d.sqls))
	}
	// Cancellation while reading.
	ctx, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	steps := upConfirmSteps("10", "7")
	steps[1].onEOF = cancel2
	_, tx2 := upOpen(t, steps...)
	if p, err := pgread.ConfirmUsage(ctx, tx2, w.key, &w.rc, w.cov); err != feed.ErrUntrustedSnapshot || !upZero(p) {
		t.Fatalf("cancel during read: %v", err)
	}
}

// upScn drives one CoveredOwner read after a successful publication proof.
type upScn struct {
	origUp, origDown string
	view             func(*handoff.OwnerView)
	cov              func(*pgusage.Coverage)
	readKey          func(*delivery.ReadKey)
	afterConfirm     func(*upWorld)
	zeroProof        bool
	srcErr           error
	cover, read      *upStep
	clock            []time.Time
	cancelAt         string // "source", "clock" or "read"
}

type upOut struct {
	view, src handoff.OwnerView
	// orig is the scenario's own receipt usage, captured by value inside the
	// source before it returns; hasOrig is false if the receipt was nil.
	orig    feed.Usage
	hasOrig bool
	err     error
	calls   int
	d       *upDB
}

func upOwner(t *testing.T, s upScn) upOut {
	t.Helper()
	ou, od := s.origUp, s.origDown
	if ou == "" {
		ou, od = "10", "7"
	}
	w := upBaseUsage(ou, od)
	later := []upStep{upCov(true), upRead("14", "8", upObs.UnixNano())}
	if s.cover != nil {
		later[0] = *s.cover
	}
	if s.read != nil {
		later[1] = *s.read
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if s.cancelAt == "read" {
		later[1].onEOF = cancel
	}
	d, tx := upOpen(t, append(upConfirmSteps(ou, od), later...)...)
	proof, err := pgread.ConfirmUsage(ctx, tx, w.key, &w.rc, w.cov)
	if err != nil {
		t.Fatalf("publication proof: %v", err)
	}
	if s.afterConfirm != nil {
		s.afterConfirm(&w)
	}
	if s.zeroProof {
		proof = pgread.UsageProof{}
	}
	readKey := w.key.Scope
	if s.readKey != nil {
		s.readKey(&readKey)
	}
	var out upOut
	src := func(_ context.Context, gt *sql.Tx, k delivery.ReadKey) (handoff.OwnerView, pgread.UsageProof, pgusage.Coverage, error) {
		out.calls++
		if gt != tx || k != readKey {
			t.Error("source got different tx or key")
		}
		if len(d.sqls) != 2 {
			t.Errorf("%d queries before source", len(d.sqls))
		}
		b := upBaseUsage(ou, od)
		b.rc.Header.Usage = feed.Usage{UpBytes: ou, DownBytes: od, ObservedAt: upObs}
		v := handoff.OwnerView{
			Authority: feed.Authority{Receipt: &b.rc, Context: feed.ReadContext{CurrentAuthorityWatermark: b.rc.AuthorityWatermark}},
			ObjectID:  b.key.ObjectID,
		}
		cv := b.cov
		if s.view != nil {
			s.view(&v)
		}
		if s.cov != nil {
			s.cov(&cv)
		}
		out.src = v
		if v.Authority.Receipt != nil {
			out.orig, out.hasOrig = v.Authority.Receipt.Header.Usage, true
		}
		if s.cancelAt == "source" {
			cancel()
		}
		if s.srcErr != nil {
			return handoff.OwnerView{}, proof, cv, s.srcErr
		}
		return v, proof, cv, nil
	}
	clock := s.clock
	if clock == nil {
		clock = []time.Time{upT0.Add(time.Minute)}
	}
	i := 0
	now := func() time.Time {
		if s.cancelAt == "clock" {
			cancel()
		}
		v := clock[len(clock)-1]
		if i < len(clock) {
			v = clock[i]
		}
		i++
		return v
	}
	out.d = d
	out.view, out.err = pgread.CoveredOwner(src, now)(ctx, tx, readKey)
	if d.commits != 0 || d.rollbacks != 0 {
		t.Fatal("tx ended by callee")
	}
	return out
}

func upWantOK(t *testing.T, o upOut) {
	t.Helper()
	if o.err != nil || o.calls != 1 || len(o.d.sqls) != 4 {
		t.Fatalf("err=%v calls=%d queries=%d", o.err, o.calls, len(o.d.sqls))
	}
	if !reflect.DeepEqual(o.view, o.src) {
		t.Fatal("owner view was replaced")
	}
	r := o.view.Authority.Receipt
	if !o.hasOrig || r == nil {
		t.Fatal("no receipt captured from source")
	}
	// Exact equality with the value saved before return, including zone.
	if !reflect.DeepEqual(r.Header.Usage, o.orig) {
		t.Fatal("receipt header was updated")
	}
}

func upWantFail(t *testing.T, o upOut) {
	t.Helper()
	if o.err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(o.view, handoff.OwnerView{}) {
		t.Fatalf("got %v / %+v", o.err, o.view)
	}
}

func TestUsageOwnerSuccessAndLaterUsage(t *testing.T) {
	ns := upObs.UnixNano()
	ok := map[string]upScn{
		"same totals":             {read: ptr(upRead("10", "7", ns))},
		"17 to 22 equal time":     {},
		"newer event time":        {read: ptr(upRead("14", "8", upObs.Add(30*time.Second).UnixNano()))},
		"lexically smaller":       {origUp: "9", origDown: "7", read: ptr(upRead("10", "7", ns))},
		"at receipt asof":         {clock: []time.Time{upT0}},
		"coverage outlasts":       {cov: func(c *pgusage.Coverage) { c.ValidUntil = c.ValidUntil.Add(time.Hour) }},
		"coverage equals receipt": {cov: func(c *pgusage.Coverage) { c.ValidUntil = upT0.Add(10 * time.Minute) }},
		"receipt other zone": {view: func(v *handoff.OwnerView) {
			r := v.Authority.Receipt
			r.AsOf, r.ValidUntil = r.AsOf.In(time.FixedZone("z", 7200)), r.ValidUntil.In(time.FixedZone("z", 7200))
			r.Header.Usage.ObservedAt = r.Header.Usage.ObservedAt.In(time.FixedZone("z", 7200))
			e := r.Header.ExpiresAt.In(time.FixedZone("z", 7200))
			r.Header.ExpiresAt = &e
		}},
		"reporter added": {cov: func(c *pgusage.Coverage) {
			c.Reporters = append(c.Reporters, pgusage.Reporter{Chain: upOther, Incarnation: upInc, Node: upNode, Assignment: upAsg, Generation: 1, MinAck: 1})
		}},
		"reporters reordered": {cov: func(c *pgusage.Coverage) { c.Reporters[0], c.Reporters[1] = c.Reporters[1], c.Reporters[0] }},
		"floor raised":        {cov: func(c *pgusage.Coverage) { c.Reporters[1].MinAck++ }},
		"mutated after confirm": {afterConfirm: func(w *upWorld) {
			*w.rc.Header.ExpiresAt = upT0.Add(time.Second)
			w.rc.Header.Usage.UpBytes = "999"
			w.cov.Reporters[0].MinAck = 99
			w.cov.Reporters[1].Generation = 99
		}},
	}
	for name, s := range ok {
		t.Run(name, func(t *testing.T) { upWantOK(t, upOwner(t, s)) })
	}
}

func ptr[T any](v T) *T { return &v }

func TestUsageOwnerRefuses(t *testing.T) {
	ns := upObs.UnixNano()
	rcm := func(f func(*feed.Receipt)) func(*handoff.OwnerView) {
		return func(v *handoff.OwnerView) { f(v.Authority.Receipt) }
	}
	repm := func(f func(*[]pgusage.Reporter)) func(*pgusage.Coverage) {
		return func(c *pgusage.Coverage) { f(&c.Reporters) }
	}
	cases := map[string]upScn{
		"zero proof":        {zeroProof: true},
		"source error":      {srcErr: errors.New("boom")},
		"wrong object":      {view: func(v *handoff.OwnerView) { v.ObjectID = "other" }},
		"read key bearer":   {readKey: func(k *delivery.ReadKey) { k.BearerRevision = "4" }},
		"read key account":  {readKey: func(k *delivery.ReadKey) { k.AccountID = upOther }},
		"read key repr":     {readKey: func(k *delivery.ReadKey) { k.Representation = "b64" }},
		"missing receipt":   {view: func(v *handoff.OwnerView) { v.Authority.Receipt = nil }},
		"watermark moved":   {view: func(v *handoff.OwnerView) { v.Authority.Context.CurrentAuthorityWatermark = "6" }},
		"watermark unknown": {view: func(v *handoff.OwnerView) { v.Authority.Context.CurrentAuthorityWatermark = "" }},
		"receipt account":   {view: rcm(func(r *feed.Receipt) { r.AccountID = upOther })},
		"receipt sub":       {view: rcm(func(r *feed.Receipt) { r.SubscriptionID = upOther })},
		"receipt revision":  {view: rcm(func(r *feed.Receipt) { r.Revision = "10" })},
		"receipt repr":      {view: rcm(func(r *feed.Receipt) { r.Representation = "b64" })},
		"receipt watermark": {view: rcm(func(r *feed.Receipt) { r.AuthorityWatermark = "4" })},
		"receipt bearer":    {view: rcm(func(r *feed.Receipt) { r.BearerRevision = "4" })},
		"receipt asof":      {view: rcm(func(r *feed.Receipt) { r.AsOf = r.AsOf.Add(time.Nanosecond) })},
		"receipt valid":     {view: rcm(func(r *feed.Receipt) { r.ValidUntil = r.ValidUntil.Add(time.Nanosecond) })},
		"header quota":      {view: rcm(func(r *feed.Receipt) { r.Header.QuotaBytes = "1001" })},
		"header pending":    {view: rcm(func(r *feed.Receipt) { r.Header.PendingDurationMs = "1" })},
		"header expiry nil": {view: rcm(func(r *feed.Receipt) { r.Header.ExpiresAt = nil })},
		"header expiry":     {view: rcm(func(r *feed.Receipt) { e := r.Header.ExpiresAt.Add(time.Nanosecond); r.Header.ExpiresAt = &e })},
		"header up":         {view: rcm(func(r *feed.Receipt) { r.Header.Usage.UpBytes = "11" })},
		"header down":       {view: rcm(func(r *feed.Receipt) { r.Header.Usage.DownBytes = "8" })},
		"header reason":     {view: rcm(func(r *feed.Receipt) { r.Header.Usage.Reason = "USAGE_GAP" })},
		"header observed":   {view: rcm(func(r *feed.Receipt) { r.Header.Usage.ObservedAt = upObs.Add(time.Nanosecond) })},

		"coverage sub":        {cov: func(c *pgusage.Coverage) { c.Subscription = upOther }},
		"coverage epoch":      {cov: func(c *pgusage.Coverage) { c.Epoch = 12 }},
		"coverage too short":  {cov: func(c *pgusage.Coverage) { c.ValidUntil = upT0.Add(10*time.Minute - time.Nanosecond) }},
		"coverage not yet":    {cov: func(c *pgusage.Coverage) { c.VerifiedAt = upT0.Add(2 * time.Minute) }},
		"coverage expired":    {cov: func(c *pgusage.Coverage) { c.ValidUntil = upT0 }},
		"coverage bad uuid":   {cov: func(c *pgusage.Coverage) { c.Subscription = "x" }},
		"reporter omitted":    {cov: repm(func(r *[]pgusage.Reporter) { *r = (*r)[:1] })},
		"roster empty":        {cov: repm(func(r *[]pgusage.Reporter) { *r = nil })},
		"reporter chain":      {cov: repm(func(r *[]pgusage.Reporter) { (*r)[1].Chain = upOther })},
		"reporter incarnat.":  {cov: repm(func(r *[]pgusage.Reporter) { (*r)[1].Incarnation = upOther })},
		"reporter node":       {cov: repm(func(r *[]pgusage.Reporter) { (*r)[1].Node = upOther })},
		"reporter assignment": {cov: repm(func(r *[]pgusage.Reporter) { (*r)[1].Assignment = upOther })},
		"reporter generation": {cov: repm(func(r *[]pgusage.Reporter) { (*r)[1].Generation++ })},
		"reporter floor":      {cov: repm(func(r *[]pgusage.Reporter) { (*r)[1].MinAck-- })},
		"reporter duplicate":  {cov: repm(func(r *[]pgusage.Reporter) { *r = append(*r, (*r)[0]) })},

		"up regressed":        {read: ptr(upRead("9", "9", ns))},
		"down regressed":      {read: ptr(upRead("20", "6", ns))},
		"up regressed digits": {origUp: "10", origDown: "7", read: ptr(upRead("9", "20", ns))},
		"time regressed":      {read: ptr(upRead("14", "8", upObs.Add(-time.Second).UnixNano()))},
		"usage gap":           {read: ptr(upReadSpent(30, "14", "8", ns))},
		"not observed":        {read: ptr(upReadSpent(0, "0", "0", nil))},
		"event after now":     {read: ptr(upRead("14", "8", upT0.Add(2*time.Minute).UnixNano()))},
		"not covered":         {cover: ptr(upCov(false))},
		"coverage non-bool":   {cover: ptr(upCov("yes"))},
		"coverage query err":  {cover: &upStep{queryErr: errors.New("boom")}},
		"read query err":      {read: &upStep{queryErr: errors.New("boom")}},

		"clock before asof": {clock: []time.Time{upT0.Add(-time.Nanosecond)}},
		"clock at valid":    {clock: []time.Time{upT0.Add(10 * time.Minute)}},
		"clock zero":        {clock: []time.Time{{}}},
		"clock backward":    {clock: []time.Time{upT0.Add(2 * time.Minute), upT0.Add(time.Minute)}},
		"clock expires":     {clock: []time.Time{upT0.Add(time.Minute), upT0.Add(10 * time.Minute)}},
		"cancel in source":  {cancelAt: "source"},
		"cancel in clock":   {cancelAt: "clock"},
		"cancel in read":    {cancelAt: "read"},
	}
	for name, s := range cases {
		t.Run(name, func(t *testing.T) { upWantFail(t, upOwner(t, s)) })
	}
}

func TestUsageOwnerRejectsBeforeSource(t *testing.T) {
	w := upBase()
	d, tx := upOpen(t)
	calls := 0
	src := func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, pgread.UsageProof, pgusage.Coverage, error) {
		calls++
		return handoff.OwnerView{}, pgread.UsageProof{}, pgusage.Coverage{}, errors.New("unexpected")
	}
	clock := func() time.Time { return upT0 }
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	badKeys := map[string]func(*delivery.ReadKey){
		"account": func(k *delivery.ReadKey) { k.AccountID = "x" },
		"sub":     func(k *delivery.ReadKey) { k.SubscriptionID = "" },
		"bearer":  func(k *delivery.ReadKey) { k.BearerRevision = "01" },
		"repr":    func(k *delivery.ReadKey) { k.Representation = "\t" },
	}
	r := pgread.CoveredOwner(src, clock)
	check := func(name string, v handoff.OwnerView, err error) {
		if err != feed.ErrUntrustedSnapshot || !reflect.DeepEqual(v, handoff.OwnerView{}) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	v, err := r(upNilCtx, tx, w.key.Scope)
	check("nil ctx", v, err)
	v, err = r(context.Background(), nil, w.key.Scope)
	check("nil tx", v, err)
	v, err = r(canceled, tx, w.key.Scope)
	check("canceled", v, err)
	for n, f := range badKeys {
		k := w.key.Scope
		f(&k)
		v, err = r(context.Background(), tx, k)
		check("key "+n, v, err)
	}
	v, err = pgread.CoveredOwner(nil, clock)(context.Background(), tx, w.key.Scope)
	check("nil source", v, err)
	v, err = pgread.CoveredOwner(src, nil)(context.Background(), tx, w.key.Scope)
	check("nil clock", v, err)
	v, err = pgread.CoveredOwner(nil, nil)(context.Background(), tx, w.key.Scope)
	check("nil both", v, err)
	if calls != 0 || len(d.sqls) != 0 || d.commits != 0 || d.rollbacks != 0 {
		t.Fatalf("calls=%d queries=%d", calls, len(d.sqls))
	}
}
