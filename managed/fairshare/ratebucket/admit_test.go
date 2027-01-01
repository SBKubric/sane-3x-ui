package ratebucket

import (
	"errors"
	"math"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
)

const (
	raSec = uint64(1_000_000_000)
	raT0  = 7 * raSec
)

var (
	raA1   = f.Alias{Protocol: f.VLESS, Name: "a1"}
	raA2   = f.Alias{Protocol: f.VLESS, Name: "a2"}
	raAW   = f.Alias{Protocol: f.WG, Name: "aw"}
	raB1   = f.Alias{Protocol: f.VLESS, Name: "b1"}
	raTech = f.Alias{Protocol: f.AWG, Name: "tech"}

	raBillion = big.NewInt(1_000_000_000)
)

// raClock is a controllable, thread-safe trusted clock.
type raClock struct {
	mu    sync.Mutex
	ns    uint64
	calls int
	boom  bool
}

func (c *raClock) now() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.boom {
		panic("ra: clock failure")
	}
	return c.ns
}

func (c *raClock) set(ns uint64) { c.mu.Lock(); c.ns = ns; c.mu.Unlock() }
func (c *raClock) arm(b bool)    { c.mu.Lock(); c.boom = b; c.mu.Unlock() }
func (c *raClock) count() int    { c.mu.Lock(); defer c.mu.Unlock(); return c.calls }

func raScope(d f.Direction) f.Scope {
	return f.Scope{Key: f.Key{Chain: "chain", Direction: d}, Real: "real"}
}

func raCfg() f.DirectionConfig {
	return f.DirectionConfig{
		Scope:       raScope(f.Down),
		CapacityBps: f.Bytes(1000),
		Bindings: []f.Binding{
			{Alias: raA1, Subscription: "A"},
			{Alias: raA2, Subscription: "A"},
			{Alias: raAW, Subscription: "A"},
			{Alias: raB1, Subscription: "B"},
			{Alias: raTech, Technical: true},
		},
	}
}

func raSh(n uint64) g.Limit { return g.Limit{Bps: f.Bytes(n)} }

var raUn = g.Limit{Unshaped: true}

func raAmt(t *testing.T, s string) f.Amount {
	t.Helper()
	a, err := f.ParseAmount(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func raCells(av, aw, b g.Limit) []g.Cell {
	return []g.Cell{
		{Key: g.Key{Subscription: "A", Protocol: f.VLESS}, Limit: av},
		{Key: g.Key{Subscription: "A", Protocol: f.WG}, Limit: aw},
		{Key: g.Key{Subscription: "B", Protocol: f.VLESS}, Limit: b},
	}
}

func raNew(t *testing.T, clk *raClock, burst uint64, cells []g.Cell) *Limiter {
	t.Helper()
	l, err := New(raCfg(), "gen", cells, burst, clk.now)
	if err != nil || l == nil {
		t.Fatalf("New: %v", err)
	}
	return l
}

func raAdmit(t *testing.T, l *Limiter, a f.Alias, req, want uint64) {
	t.Helper()
	got, err := l.Admit(a, req)
	if err != nil || got != want {
		t.Fatalf("Admit(%v,%d)=%d,%v want %d,nil", a, req, got, err, want)
	}
}

func raAll(t *testing.T, l *Limiter, a f.Alias, req uint64, want bool) {
	t.Helper()
	got, err := l.AdmitAll(a, req)
	if err != nil || got != want {
		t.Fatalf("AdmitAll(%v,%d)=%v,%v want %v,nil", a, req, got, err, want)
	}
}

// raModel is an independent exact model: credit in billionths of a byte.
type raModel struct {
	rate     *big.Int
	unshaped bool
	cap      *big.Int
	cred     *big.Int
	last     uint64
}

func raNewModel(l g.Limit, burst, at uint64) *raModel {
	r, _ := new(big.Int).SetString(l.Bps.String(), 10)
	c := new(big.Int).Mul(new(big.Int).SetUint64(burst), raBillion)
	return &raModel{rate: r, unshaped: l.Unshaped, cap: c, cred: new(big.Int), last: at}
}

func (m *raModel) step(ns, req uint64, all bool) (uint64, bool) {
	dt := ns - m.last
	m.last = ns
	if m.unshaped || m.rate.Sign() == 0 {
		m.cred.SetUint64(0)
	} else {
		m.cred.Add(m.cred, new(big.Int).Mul(new(big.Int).SetUint64(dt), m.rate))
		if m.cred.Cmp(m.cap) > 0 {
			m.cred.Set(m.cap)
		}
	}
	if m.unshaped {
		return req, true
	}
	tok := new(big.Int).Quo(m.cred, raBillion)
	r := new(big.Int).SetUint64(req)
	if all {
		if r.Cmp(tok) > 0 {
			return 0, false
		}
		m.cred.Sub(m.cred, new(big.Int).Mul(r, raBillion))
		return req, true
	}
	if r.Cmp(tok) < 0 {
		tok = r
	}
	m.cred.Sub(m.cred, new(big.Int).Mul(tok, raBillion))
	return tok.Uint64(), true
}

type raRng uint64

func (r *raRng) next() uint64 {
	x := uint64(*r)
	x ^= x << 13
	x ^= x >> 7
	x ^= x << 17
	*r = raRng(x)
	return x
}

func TestRateBucketAdmissionConstructor(t *testing.T) {
	if ErrInvalid == nil || ErrUnverified == nil || errors.Is(ErrInvalid, ErrUnverified) || errors.Is(ErrUnverified, ErrInvalid) {
		t.Fatal("errors must be non-nil and distinct")
	}
	ok := raCells(raSh(1), raSh(1), raSh(1))
	dupCfg := raCfg()
	dupCfg.Bindings = append(dupCfg.Bindings, f.Binding{Alias: raA1, Subscription: "B"})
	blankReal := raCfg()
	blankReal.Scope.Real = ""
	zeroCap := raCfg()
	zeroCap.CapacityBps = f.Amount{}
	badDir := raCfg()
	badDir.Scope.Key.Direction = "sideways"
	bad := g.Limit{Unshaped: true, Bps: f.Bytes(1)}
	cases := []struct {
		name  string
		cfg   f.DirectionConfig
		gen   string
		cells []g.Cell
		burst uint64
		nilck bool
	}{
		{"nil clock", raCfg(), "g", ok, 10, true},
		{"blank generation", raCfg(), " \t", ok, 10, false},
		{"empty generation", raCfg(), "", ok, 10, false},
		{"zero burst", raCfg(), "g", ok, 0, false},
		{"burst below protocols of A", raCfg(), "g", ok, 1, false},
		{"empty roster", raCfg(), "g", nil, 10, false},
		{"short roster", raCfg(), "g", ok[:2], 10, false},
		{"extra roster", raCfg(), "g", append(append([]g.Cell{}, ok...), ok[0]), 10, false},
		{"wrong order", raCfg(), "g", []g.Cell{ok[1], ok[0], ok[2]}, 10, false},
		{"duplicate", raCfg(), "g", []g.Cell{ok[0], ok[0], ok[2]}, 10, false},
		{"technical cell", raCfg(), "g", []g.Cell{{Key: g.Key{Protocol: f.AWG}, Limit: raSh(1)}, ok[0], ok[1], ok[2]}, 10, false},
		{"unshaped with rate", raCfg(), "g", raCells(bad, raSh(1), raSh(1)), 10, false},
		{"duplicate alias cfg", dupCfg, "g", ok, 10, false},
		{"blank real", blankReal, "g", ok, 10, false},
		{"zero capacity", zeroCap, "g", ok, 10, false},
		{"bad direction", badDir, "g", ok, 10, false},
		{"empty cfg", f.DirectionConfig{}, "g", ok, 10, false},
	}
	for _, tc := range cases {
		clk := &raClock{ns: raT0}
		now := clk.now
		if tc.nilck {
			now = nil
		}
		l, err := New(tc.cfg, tc.gen, tc.cells, tc.burst, now)
		if l != nil || err != ErrInvalid {
			t.Errorf("%s: got %v,%v want nil,ErrInvalid", tc.name, l, err)
		}
		if clk.count() != 0 {
			t.Errorf("%s: clock sampled on invalid input", tc.name)
		}
	}
	// Technical-only binding config has no user cells.
	techOnly := raCfg()
	techOnly.Bindings = techOnly.Bindings[4:]
	if l, err := New(techOnly, "g", nil, 10, (&raClock{}).now); l != nil || err != ErrInvalid {
		t.Errorf("technical only: %v,%v", l, err)
	}
	// Valid: sampled exactly once; burst == protocol count accepted.
	clk := &raClock{ns: raT0}
	l, err := New(raCfg(), "g", ok, 2, clk.now)
	if l == nil || err != nil || clk.count() != 1 {
		t.Fatalf("valid: %v,%v calls=%d", l, err, clk.count())
	}
	// Zero rate amount spelled through ParseAmount is a valid unshaped limit.
	zero := raAmt(t, "0")
	if _, err := New(raCfg(), "g", raCells(g.Limit{Unshaped: true, Bps: zero}, raSh(0), raUn), 5, clk.now); err != nil {
		t.Fatalf("unshaped zero Bps: %v", err)
	}
	// Clock panic at construction.
	pc := &raClock{ns: raT0, boom: true}
	l, err = New(raCfg(), "g", ok, 10, pc.now)
	if l != nil || err != ErrUnverified || pc.count() != 1 {
		t.Fatalf("panic clock: %v,%v,%d", l, err, pc.count())
	}
}

func TestRateBucketAdmissionStartsEmptyAtConstructionTime(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 1000, raCells(raSh(100), raSh(100), raSh(100)))
	raAll(t, l, raA1, 1, false) // no catch-up from time zero, empty at New
	raAll(t, l, raB1, 1, false)
	clk.set(raT0 - 1)
	if n, err := l.Admit(raA1, 1); n != 0 || err != ErrUnverified {
		t.Fatalf("before construction time: %d,%v", n, err)
	}
	clk.set(raT0 + raSec)
	raAdmit(t, l, raA1, 1000, 100)
}

func TestRateBucketAdmissionOwnsInputsAndCopiesShareState(t *testing.T) {
	cfg := raCfg()
	cells := raCells(raSh(100), raSh(0), raSh(0))
	clk := &raClock{ns: raT0}
	l, err := New(cfg, "g", cells, 1000, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	cells[0].Limit = raSh(0)
	cells[1].Limit = raUn
	cfg.Bindings[0].Alias.Name = "zz"
	cfg.Bindings[3].Subscription = "A"
	clk.set(raT0 + raSec)
	raAdmit(t, l, raA1, 1000, 100)
	if n, err := l.Admit(f.Alias{Protocol: f.VLESS, Name: "zz"}, 1); n != 0 || err != ErrInvalid {
		t.Fatalf("mutated input leaked: %d,%v", n, err)
	}
	raAll(t, l, raAW, 1, false) // still hard zero, not the mutated unshaped

	l2 := *l
	clk.set(raT0 + 2*raSec)
	raAdmit(t, &l2, raA2, 60, 60)
	raAdmit(t, l, raA1, 1000, 40) // the copy drained the same bucket
	clk.set(raT0 + 3*raSec)
	raAdmit(t, l, raA1, 30, 30)
	raAdmit(t, &l2, raA1, 1000, 70)
}

func TestRateBucketAdmissionInvalidCallsBeforeClock(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 100, raCells(raSh(10), raSh(10), raUn))
	base := clk.count()
	var nilL *Limiter
	var zero Limiter
	for _, tc := range []struct {
		name string
		l    *Limiter
		a    f.Alias
		req  uint64
	}{
		{"nil receiver", nilL, raA1, 1},
		{"zero receiver", &zero, raA1, 1},
		{"zero request", l, raA1, 0},
		{"zero request unshaped", l, raB1, 0},
		{"unknown name", l, f.Alias{Protocol: f.VLESS, Name: "nope"}, 1},
		{"name under wrong protocol", l, f.Alias{Protocol: f.WG, Name: "a1"}, 1},
		{"empty alias", l, f.Alias{}, 1},
		{"technical", l, raTech, 1},
		{"technical max", l, raTech, math.MaxUint64},
	} {
		if n, err := tc.l.Admit(tc.a, tc.req); n != 0 || err != ErrInvalid {
			t.Errorf("%s Admit: %d,%v", tc.name, n, err)
		}
		if ok, err := tc.l.AdmitAll(tc.a, tc.req); ok || err != ErrInvalid {
			t.Errorf("%s AdmitAll: %v,%v", tc.name, ok, err)
		}
	}
	if clk.count() != base {
		t.Fatalf("clock sampled %d times for invalid calls", clk.count()-base)
	}
	// Known valid calls sample exactly once each, even when unshaped.
	raAdmit(t, l, raB1, 5, 5)
	raAll(t, l, raB1, 5, true)
	raAll(t, l, raA1, 5, false)
	raAdmit(t, l, raA1, 5, 0)
	if clk.count() != base+4 {
		t.Fatalf("calls=%d want %d", clk.count(), base+4)
	}
}

func TestRateBucketAdmissionClockPanicRollbackAndEqual(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 2000, raCells(raSh(100), raSh(100), raUn))
	clk.set(raT0 + 5*raSec)
	clk.arm(true)
	if n, err := l.Admit(raA1, 10); n != 0 || err != ErrUnverified {
		t.Fatalf("panic Admit: %d,%v", n, err)
	}
	if ok, err := l.AdmitAll(raA1, 10); ok || err != ErrUnverified {
		t.Fatalf("panic AdmitAll: %v,%v", ok, err)
	}
	if n, err := l.Admit(raB1, 10); n != 0 || err != ErrUnverified {
		t.Fatalf("panic unshaped Admit: %d,%v", n, err)
	}
	clk.arm(false)
	// Failed calls left no mutation: an earlier (but not regressing) time works.
	clk.set(raT0 + raSec)
	raAdmit(t, l, raA1, 1000, 100)
	// Rollback rejected with no mutation, equal time allowed, zero credit.
	clk.set(raT0 + raSec - 1)
	if n, err := l.Admit(raA1, 1); n != 0 || err != ErrUnverified {
		t.Fatalf("rollback: %d,%v", n, err)
	}
	if ok, err := l.AdmitAll(raB1, 1); ok || err != ErrUnverified {
		t.Fatalf("rollback unshaped: %v,%v", ok, err)
	}
	clk.set(raT0 + raSec)
	raAdmit(t, l, raA1, 1, 0)
	raAll(t, l, raA1, 1, false)
	clk.set(raT0 + 2*raSec)
	raAdmit(t, l, raA1, 1000, 100)
	// The other bucket accrued independently across the failures.
	raAdmit(t, l, raAW, 1000, 200)
}

func TestRateBucketAdmissionExtremeMaxima(t *testing.T) {
	max := uint64(math.MaxUint64)
	clk := &raClock{}
	cells := raCells(raSh(max), raSh(max), raSh(max))
	l := raNew(t, clk, max, cells)
	clk.set(max)
	raAdmit(t, l, raB1, max, max) // B gets the whole burst; elapsed*rate far exceeds it
	raAdmit(t, l, raB1, max, 0)
	raAll(t, l, raB1, max, false)
	// A has two protocols: VLESS gets the remainder.
	raAdmit(t, l, raA1, max, max/2+1)
	raAdmit(t, l, raAW, max, max/2)

	// Rate of exactly MaxUint64 B/s over one second is exactly MaxUint64 bytes.
	clk = &raClock{ns: raT0}
	l = raNew(t, clk, max, raCells(raSh(max), raSh(max), raSh(max)))
	clk.set(raT0 + raSec)
	raAdmit(t, l, raB1, max-1, max-1)
	// One byte is retained. Each 1ns adds MaxUint64/1e9 = 18446744073 bytes
	// remainder 709551615 billionths, so the full-drain grants are:
	//   1 + 18446744073 (fraction .709551615)
	//   18446744073 + carry (1.419103230) => 18446744074, fraction .419103230
	//   18446744073 + carry (1.128654845) => 18446744074, fraction .128654845
	//   18446744073 + no carry (.838206460) => 18446744073
	clk.set(raT0 + raSec + 1)
	raAdmit(t, l, raB1, max, 18446744074)
	clk.set(raT0 + raSec + 2)
	raAdmit(t, l, raB1, max, 18446744074)
	clk.set(raT0 + raSec + 3)
	raAdmit(t, l, raB1, max, 18446744074)
	clk.set(raT0 + raSec + 4)
	raAdmit(t, l, raB1, max, 18446744073)
}

func TestRateBucketAdmissionRateBeyondUint64(t *testing.T) {
	huge := raAmt(t, "18446744073709551616000") // 2^64 * 1000 B/s
	big1 := g.Limit{Bps: huge}
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 1<<63, raCells(raSh(0), raSh(0), big1))
	m := raNewModel(big1, 1<<63, raT0)
	ns := raT0
	for i := 0; i < 5; i++ {
		ns++
		clk.set(ns)
		want, _ := m.step(ns, math.MaxUint64, false)
		raAdmit(t, l, raB1, math.MaxUint64, want)
	}
	// 1ns at this rate is 18446744073709.551616 bytes: first grant is the floor.
	clk2 := &raClock{ns: raT0}
	l2 := raNew(t, clk2, 1<<63, raCells(raSh(0), raSh(0), big1))
	clk2.set(raT0 + 1)
	raAdmit(t, l2, raB1, math.MaxUint64, 18446744073709)
	clk2.set(raT0 + 2)
	raAdmit(t, l2, raB1, math.MaxUint64, 18446744073710) // carried .551616 + .551616
	// Whole-second elapsed with a >64-bit rate clamps to the burst exactly.
	clk2.set(raT0 + 2 + raSec)
	raAdmit(t, l2, raB1, math.MaxUint64, 1<<63)
	raAdmit(t, l2, raB1, 1, 0)
}

func TestRateBucketAdmissionCarryEdge(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 100, raCells(raSh(0), raSh(0), raSh(1)))
	// 1 B/s: 999_999_999ns is just under one byte, one more ns completes it.
	clk.set(raT0 + raSec - 1)
	raAdmit(t, l, raB1, 1, 0)
	raAll(t, l, raB1, 1, false)
	clk.set(raT0 + raSec)
	raAll(t, l, raB1, 2, false) // exactly 1 byte: a 2-byte datagram is refused, no debit
	raAll(t, l, raB1, 1, true)
	raAdmit(t, l, raB1, 1, 0)
	// 3 B/s in 333_333_333 ns steps: 0.999999999 B per step.
	clk3 := &raClock{ns: raT0}
	l3 := raNew(t, clk3, 100, raCells(raSh(0), raSh(0), raSh(3)))
	// Each step accrues 0.999999999 B; cumulative floor is 0,1,2,3,... so grants 0,1,1,1...
	want := []uint64{0, 1, 1, 1, 1, 1, 1, 1, 1}
	ns := raT0
	for _, w := range want {
		ns += 333_333_333
		clk3.set(ns)
		raAdmit(t, l3, raB1, 5, w)
	}
}

func TestRateBucketAdmissionFractionAcrossTinySteps(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 100, raCells(raSh(0), raSh(0), raSh(1)))
	ns := raT0
	var got uint64
	for i := 1; i <= 1000; i++ {
		ns += 1_000_000 // 1ms at 1 B/s: 0.001 byte
		clk.set(ns)
		n, err := l.Admit(raB1, 1)
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 && i != 1000 {
			t.Fatalf("early credit at step %d", i)
		}
		got += n
	}
	if got != 1 {
		t.Fatalf("1000 x 1ms at 1 B/s granted %d, want exactly 1", got)
	}
	// Steps of 1ns at 999_999_999 B/s never lose a billionth.
	clk = &raClock{ns: raT0}
	l = raNew(t, clk, math.MaxUint64, raCells(raSh(0), raSh(0), raSh(999_999_999)))
	ns, got = raT0, 0
	for i := 0; i < 100000; i++ {
		ns++
		clk.set(ns)
		n, _ := l.Admit(raB1, 10)
		got += n
	}
	// 100000 * 999_999_999 billionths = 99999.9999 bytes => floor 99999.
	if want := uint64(99999); got != want {
		t.Fatalf("granted %d want %d", got, want)
	}
}

func TestRateBucketAdmissionDiscardsFractionAtSaturation(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 10, raCells(raSh(0), raSh(0), raSh(1)))
	half := raSec / 2
	clk.set(raT0 + 9*raSec + half) // 9.5 bytes, below cap; fraction retained
	raAll(t, l, raB1, 11, false)
	clk.set(raT0 + 10*raSec + raSec) // would be 10.5+; clamped to 10 exactly, .5 discarded
	raAll(t, l, raB1, 11, false)
	raAdmit(t, l, raB1, 10, 10)
	clk.set(raT0 + 11*raSec + half)
	raAdmit(t, l, raB1, 1, 0) // a retained fraction would have made this 1
	clk.set(raT0 + 12*raSec)
	raAdmit(t, l, raB1, 1, 1)
}

func TestRateBucketAdmissionHardZeroAndUnshaped(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 100, raCells(raSh(0), raUn, raSh(5)))
	clk.set(math.MaxUint64)
	raAdmit(t, l, raA1, math.MaxUint64, 0)
	raAll(t, l, raA2, 1, false)
	raAdmit(t, l, raAW, math.MaxUint64, math.MaxUint64)
	raAll(t, l, raAW, math.MaxUint64, true)
	raAdmit(t, l, raAW, 1, 1)
	raAdmit(t, l, raB1, math.MaxUint64, 100)
	// Hard zero never accumulates anything, shaped neighbours unaffected.
	raAdmit(t, l, raA1, 1, 0)
}

func TestRateBucketAdmissionCanonicalBurstRemainder(t *testing.T) {
	huge := raSh(1 << 40)
	drain := func(l *Limiter, a f.Alias) uint64 {
		n, err := l.Admit(a, math.MaxUint64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, tc := range []struct{ burst, av, aw, b uint64 }{
		{100, 50, 50, 100},
		{101, 51, 50, 101},
		{2, 1, 1, 2},
		{3, 2, 1, 3},
		{7, 4, 3, 7},
	} {
		clk := &raClock{ns: raT0}
		l := raNew(t, clk, tc.burst, raCells(huge, huge, huge))
		clk.set(raT0 + raSec)
		if g1, g2, g3 := drain(l, raA1), drain(l, raAW), drain(l, raB1); g1 != tc.av || g2 != tc.aw || g3 != tc.b {
			t.Errorf("burst %d: A/B got %d,%d,%d want %d,%d,%d", tc.burst, g1, g2, g3, tc.av, tc.aw, tc.b)
		}
		if tc.burst < 3 {
			continue
		}
		// Three configured protocols, with AWG idle-capable: sorted AWG,VLESS,WG.
		cfg := f.DirectionConfig{Scope: raScope(f.Up), CapacityBps: f.Bytes(9), Bindings: []f.Binding{
			{Alias: f.Alias{Protocol: f.WG, Name: "z"}, Subscription: "C"},
			{Alias: f.Alias{Protocol: f.AWG, Name: "x"}, Subscription: "C"},
			{Alias: f.Alias{Protocol: f.VLESS, Name: "y"}, Subscription: "C"},
		}}
		cc := []g.Cell{
			{Key: g.Key{Subscription: "C", Protocol: f.AWG}, Limit: huge},
			{Key: g.Key{Subscription: "C", Protocol: f.VLESS}, Limit: huge},
			{Key: g.Key{Subscription: "C", Protocol: f.WG}, Limit: huge},
		}
		clk = &raClock{ns: raT0}
		l3, err := New(cfg, "g", cc, tc.burst, clk.now)
		if err != nil {
			t.Fatal(err)
		}
		clk.set(raT0 + raSec)
		a := drain(l3, f.Alias{Protocol: f.AWG, Name: "x"})
		v := drain(l3, f.Alias{Protocol: f.VLESS, Name: "y"})
		w := drain(l3, f.Alias{Protocol: f.WG, Name: "z"})
		base, rem := tc.burst/3, tc.burst%3
		wa, wv, ww := base, base, base
		if rem > 0 {
			wa++
		}
		if rem > 1 {
			wv++
		}
		if a != wa || v != wv || w != ww {
			t.Errorf("burst %d 3-proto: %d,%d,%d want %d,%d,%d", tc.burst, a, v, w, wa, wv, ww)
		}
	}
	// Burst below the largest subscription's protocol count is invalid.
	cfg := f.DirectionConfig{Scope: raScope(f.Up), CapacityBps: f.Bytes(9), Bindings: []f.Binding{
		{Alias: f.Alias{Protocol: f.WG, Name: "z"}, Subscription: "C"},
		{Alias: f.Alias{Protocol: f.AWG, Name: "x"}, Subscription: "C"},
		{Alias: f.Alias{Protocol: f.VLESS, Name: "y"}, Subscription: "C"},
		{Alias: f.Alias{Protocol: f.VLESS, Name: "q"}, Subscription: "D"},
	}}
	cc := []g.Cell{
		{Key: g.Key{Subscription: "C", Protocol: f.AWG}, Limit: huge},
		{Key: g.Key{Subscription: "C", Protocol: f.VLESS}, Limit: huge},
		{Key: g.Key{Subscription: "C", Protocol: f.WG}, Limit: huge},
		{Key: g.Key{Subscription: "D", Protocol: f.VLESS}, Limit: huge},
	}
	if l, err := New(cfg, "g", cc, 2, (&raClock{}).now); l != nil || err != ErrInvalid {
		t.Fatalf("burst 2 for 3 protocols: %v,%v", l, err)
	}
}

func TestRateBucketAdmissionDatagramRejectionDoesNotDebit(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 200, raCells(raSh(50), raSh(50), raSh(50)))
	clk.set(raT0 + raSec) // 50 bytes each (A buckets cap at 100)
	raAll(t, l, raA1, 51, false)
	raAll(t, l, raA2, math.MaxUint64, false)
	raAll(t, l, raA1, 50, true)
	raAll(t, l, raA1, 1, false)
	raAdmit(t, l, raA1, 5, 0)
	// A rejected datagram leaves the stream prefix credit intact.
	raAll(t, l, raAW, 60, false)
	raAdmit(t, l, raAW, 60, 50)
	// Successful datagram debits exactly.
	clk.set(raT0 + 2*raSec)
	raAll(t, l, raB1, 30, true) // B accrued 50 untouched + 50 = 100
	raAdmit(t, l, raB1, 200, 70)
}

func TestRateBucketAdmissionAliasAggregateConcurrent(t *testing.T) {
	for _, datagram := range []bool{false, true} {
		clk := &raClock{ns: raT0}
		l := raNew(t, clk, 1000, raCells(raSh(50), raSh(1), raSh(1)))
		clk.set(raT0 + raSec)
		base := clk.count()
		const workers, per = 64, 3
		var granted atomic.Uint64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				a := raA1
				if w%2 == 1 {
					a = raA2
				}
				<-start
				for i := 0; i < per; i++ {
					if datagram {
						ok, err := l.AdmitAll(a, 1)
						if err != nil {
							t.Error(err)
						}
						if ok {
							granted.Add(1)
						}
						continue
					}
					n, err := l.Admit(a, 1)
					if err != nil {
						t.Error(err)
					}
					granted.Add(n)
				}
			}(w)
		}
		close(start)
		wg.Wait()
		if granted.Load() != 50 {
			t.Fatalf("datagram=%v: aliases of one bucket granted %d, want exactly 50", datagram, granted.Load())
		}
		if got := clk.count() - base; got != workers*per {
			t.Fatalf("clock sampled %d times for %d calls", got, workers*per)
		}
	}
}

func TestRateBucketAdmissionSeparation(t *testing.T) {
	clk := &raClock{ns: raT0}
	l := raNew(t, clk, 1000, raCells(raSh(100), raSh(100), raSh(100)))
	// A different scope with the same alias names and same clock is independent.
	upCfg := raCfg()
	upCfg.Scope = raScope(f.Up)
	up, err := New(upCfg, "g", raCells(raSh(100), raSh(100), raSh(100)), 1000, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	clk.set(raT0 + raSec)
	raAdmit(t, l, raA1, 1000, 100)
	raAdmit(t, l, raA2, 1000, 0)   // same bucket as a1
	raAdmit(t, l, raAW, 1000, 100) // same subscription, other protocol
	raAdmit(t, l, raB1, 1000, 100) // other subscription
	raAdmit(t, up, raA1, 1000, 100)
	raAdmit(t, up, raB1, 1000, 100)
	// Draining B does not touch A.
	clk.set(raT0 + 2*raSec)
	raAdmit(t, l, raB1, 1000, 100)
	raAdmit(t, l, raA2, 1000, 100)
	raAdmit(t, up, raA1, 7, 7)
	raAdmit(t, l, raA1, 1000, 0)
}

func TestRateBucketAdmissionModelMatchesManyDeterministicSamples(t *testing.T) {
	huge := g.Limit{Bps: raAmt(t, "340282366920938463463374607431768211457")}
	sets := [][3]g.Limit{
		{raSh(3), raSh(0), raUn},
		{raSh(999_999_937), raSh(1), raSh(7)},
		{huge, raSh(math.MaxUint64), raSh(123_456_789)},
		{raSh(1_000_000_007), raSh(333_333_333), raSh(2)},
	}
	bursts := []uint64{2, 7, 1000, 1 << 40, math.MaxUint64}
	aliases := []struct {
		a f.Alias
		b int
	}{{raA1, 0}, {raA2, 0}, {raAW, 1}, {raB1, 2}}
	for si, set := range sets {
		for bi, burst := range bursts {
			rng := raRng(0x9E3779B97F4A7C15 + uint64(si*31+bi))
			clk := &raClock{ns: raT0}
			l := raNew(t, clk, burst, raCells(set[0], set[1], set[2]))
			caps := [3]uint64{burst/2 + burst%2, burst / 2, burst}
			var ms [3]*raModel
			for i := range ms {
				ms[i] = raNewModel(set[i], caps[i], raT0)
			}
			ns, expectCalls := raT0, 1
			for i := 0; i < 1500; i++ {
				var dt uint64
				switch r := rng.next(); r % 16 {
				case 0, 1, 2:
					dt = 0
				case 3, 4, 5, 6, 7:
					dt = rng.next() % 1000
				case 8, 9, 10, 11:
					dt = rng.next() % raSec
				case 12, 13:
					dt = rng.next() % (5 * raSec)
				case 14:
					dt = rng.next() % (1 << 40)
				default:
					dt = rng.next() % (1 << 50)
				}
				if dt > math.MaxUint64-ns {
					dt = math.MaxUint64 - ns
				}
				ns += dt
				clk.set(ns)
				var req uint64
				switch rng.next() % 6 {
				case 0:
					req = 1
				case 1:
					req = rng.next()%100 + 1
				case 2:
					req = rng.next()%100000 + 1
				case 3:
					req = rng.next()%math.MaxUint64 + 1
				case 4:
					req = math.MaxUint64
				default:
					req = rng.next()%3 + 1
				}
				if rng.next()%11 == 0 {
					if n, err := l.Admit(f.Alias{Protocol: f.WG, Name: "ghost"}, req); n != 0 || err != ErrInvalid {
						t.Fatalf("ghost: %d,%v", n, err)
					}
					continue
				}
				al := aliases[rng.next()%4]
				all := rng.next()&1 == 1
				wantN, wantOK := ms[al.b].step(ns, req, all)
				expectCalls++
				if all {
					ok, err := l.AdmitAll(al.a, req)
					if err != nil || ok != wantOK {
						t.Fatalf("set%d burst%d i=%d AdmitAll(%d)=%v,%v want %v", si, bi, i, req, ok, err, wantOK)
					}
				} else {
					n, err := l.Admit(al.a, req)
					if err != nil || n != wantN {
						t.Fatalf("set%d burst%d i=%d Admit(%d)=%d,%v want %d", si, bi, i, req, n, err, wantN)
					}
				}
			}
			if clk.count() != expectCalls {
				t.Fatalf("set%d burst%d: clock calls %d want %d", si, bi, clk.count(), expectCalls)
			}
		}
	}
}
