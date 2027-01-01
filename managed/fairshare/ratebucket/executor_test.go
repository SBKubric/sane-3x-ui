package ratebucket

import (
	"context"
	"math"
	"sync"
	"testing"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	c "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/collector"
	g "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/governor"
)

const reGen = "gen1"

var (
	reAV = f.Alias{Protocol: f.VLESS, Name: "a1"}
	reAW = f.Alias{Protocol: f.WG, Name: "aw"}
	reBV = f.Alias{Protocol: f.VLESS, Name: "b1"}

	reKAV = g.Key{Subscription: "A", Protocol: f.VLESS}
	reKAW = g.Key{Subscription: "A", Protocol: f.WG}
	reKBV = g.Key{Subscription: "B", Protocol: f.VLESS}
)

// reClock is a controllable trusted clock.
type reClock struct {
	mu    sync.Mutex
	ns    uint64
	calls int
	fail  bool
	hook  func()
}

func (k *reClock) now() uint64 {
	k.mu.Lock()
	k.calls++
	fail, hook, ns := k.fail, k.hook, k.ns
	k.mu.Unlock()
	if hook != nil {
		hook()
	}
	if fail {
		panic("re clock failure")
	}
	return ns
}

func (k *reClock) set(ns uint64) { k.mu.Lock(); k.ns = ns; k.mu.Unlock() }
func (k *reClock) count() int    { k.mu.Lock(); defer k.mu.Unlock(); return k.calls }
func (k *reClock) setFail(b bool) {
	k.mu.Lock()
	k.fail = b
	k.mu.Unlock()
}
func (k *reClock) setHook(h func()) { k.mu.Lock(); k.hook = h; k.mu.Unlock() }

func reCfg() f.DirectionConfig {
	return f.DirectionConfig{
		Scope:       f.Scope{Key: f.Key{Chain: "c1", Direction: f.Down}, Real: "r1"},
		CapacityBps: f.Bytes(1000),
		Bindings: []f.Binding{
			{Alias: reAV, Subscription: "A"},
			{Alias: reAW, Subscription: "A"},
			{Alias: reBV, Subscription: "B"},
		},
	}
}

func reUnsh() g.Limit         { return g.Limit{Unshaped: true} }
func reRate(n uint64) g.Limit { return g.Limit{Bps: f.Bytes(n)} }

// reNew builds a limiter (A/VLESS and A/WG burst 500 each, B/VLESS burst 1000)
// sampled at 1e9, all unshaped.
func reNew(t *testing.T) (*Limiter, *reClock) {
	t.Helper()
	clk := &reClock{ns: 1e9}
	initial := []g.Cell{
		{Key: reKAV, Limit: reUnsh()},
		{Key: reKAW, Limit: reUnsh()},
		{Key: reKBV, Limit: reUnsh()},
	}
	l, err := New(reCfg(), reGen, initial, 1000, clk.now)
	if err != nil || l == nil {
		t.Fatalf("New: %v", err)
	}
	return l, clk
}

func reCmd(k g.Key, end uint64, before, after g.Limit) g.Command {
	return g.Command{Scope: reCfg().Scope, Generation: reGen, EndNS: end, Key: k, Before: before, After: after}
}

func reSameLimit(a, b g.Limit) bool { return a.Unshaped == b.Unshaped && a.Bps.Cmp(b.Bps) == 0 }

func reSameCmd(a, b g.Command) bool {
	return a.Scope == b.Scope && a.Generation == b.Generation && a.EndNS == b.EndNS && a.Key == b.Key &&
		reSameLimit(a.Before, b.Before) && reSameLimit(a.After, b.After)
}

func reSameEv(a, b g.Evidence) bool {
	return a.State == b.State && a.EffectiveNS == b.EffectiveNS && reSameCmd(a.Command, b.Command)
}

func reIsZero(ev g.Evidence) bool {
	return ev.State == "" && ev.EffectiveNS == 0 && ev.Command.EndNS == 0 && ev.Command.Generation == "" &&
		ev.Command.Key == (g.Key{})
}

func reWantErr(t *testing.T, what string, ev g.Evidence, err, want error) {
	t.Helper()
	if err != want || !reIsZero(ev) {
		t.Fatalf("%s: got (%+v, %v), want zero evidence and %v", what, ev, err, want)
	}
}

func reApplyOK(t *testing.T, l *Limiter, clk *reClock, cmd g.Command, ns uint64) g.Evidence {
	t.Helper()
	clk.set(ns)
	ev, err := l.Apply(context.Background(), cmd)
	if err != nil || ev.State != c.Confirmed || ev.EffectiveNS != ns || !reSameCmd(ev.Command, cmd) {
		t.Fatalf("Apply at %d: got (%+v, %v)", ns, ev, err)
	}
	return ev
}

func reAdmit(t *testing.T, l *Limiter, clk *reClock, a f.Alias, ns, req uint64) uint64 {
	t.Helper()
	clk.set(ns)
	n, err := l.Admit(a, req)
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	return n
}

func reWant(t *testing.T, what string, got, want uint64) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %d, want %d", what, got, want)
	}
}

func TestRateBucketExecutorInvalidReceiverContext(t *testing.T) {
	cmd := reCmd(reKAV, 2e9, reUnsh(), reRate(10))
	var nilL *Limiter
	var zero Limiter
	for name, l := range map[string]*Limiter{"nil": nilL, "zero": &zero} {
		ev, err := l.Apply(context.Background(), cmd)
		reWantErr(t, name+" Apply", ev, err, ErrInvalid)
		ev, err = l.Inspect(context.Background(), cmd)
		reWantErr(t, name+" Inspect", ev, err, ErrInvalid)
	}
	l, clk := reNew(t)
	var nilCtx context.Context
	before := clk.count()
	ev, err := l.Apply(nilCtx, cmd)
	reWantErr(t, "nil ctx Apply", ev, err, ErrInvalid)
	ev, err = l.Inspect(nilCtx, cmd)
	reWantErr(t, "nil ctx Inspect", ev, err, ErrInvalid)
	reWant(t, "clock calls", uint64(clk.count()), uint64(before))
	reWant(t, "still unshaped", reAdmit(t, l, clk, reAV, 1e9, 77), 77)
}

func TestRateBucketExecutorFencing(t *testing.T) {
	l, clk := reNew(t)
	huge, _ := f.ParseAmount("36893488147419103232")
	badScope := reCmd(reKAV, 2e9, reUnsh(), reRate(10))
	badScope.Scope.Real = "other"
	badGen := reCmd(reKAV, 2e9, reUnsh(), reRate(10))
	badGen.Generation = "gen0"
	badDir := reCmd(reKAV, 2e9, reUnsh(), reRate(10))
	badDir.Scope.Key.Direction = f.Up
	cases := map[string]g.Command{
		"scope":         badScope,
		"generation":    badGen,
		"direction":     badDir,
		"unknown key":   reCmd(g.Key{Subscription: "Z", Protocol: f.VLESS}, 2e9, reUnsh(), reRate(10)),
		"unconfigured":  reCmd(g.Key{Subscription: "B", Protocol: f.WG}, 2e9, reUnsh(), reRate(10)),
		"zero end":      reCmd(reKAV, 0, reUnsh(), reRate(10)),
		"wrong before":  reCmd(reKAV, 2e9, reRate(5), reRate(10)),
		"same limits":   reCmd(reKAV, 2e9, reUnsh(), reUnsh()),
		"bad before":    reCmd(reKAV, 2e9, g.Limit{Unshaped: true, Bps: f.Bytes(1)}, reRate(10)),
		"bad after":     reCmd(reKAV, 2e9, reUnsh(), g.Limit{Unshaped: true, Bps: huge}),
		"huge mismatch": reCmd(reKAV, 2e9, g.Limit{Bps: huge}, reRate(1)),
	}
	calls := clk.count()
	for name, cmd := range cases {
		ev, err := l.Apply(context.Background(), cmd)
		reWantErr(t, name+" Apply", ev, err, ErrUnverified)
		ev, err = l.Inspect(context.Background(), cmd)
		reWantErr(t, name+" Inspect", ev, err, ErrUnverified)
	}
	reWant(t, "clock untouched", uint64(clk.count()), uint64(calls))
	// No mutation and no fence: a valid command at a low tick still works.
	reWant(t, "still unshaped", reAdmit(t, l, clk, reAV, 1e9, 55), 55)
	reApplyOK(t, l, clk, reCmd(reKAV, 1500000000, reUnsh(), reRate(10)), 1500000000)
}

func TestRateBucketExecutorConfirmInspectReadOnly(t *testing.T) {
	l, clk := reNew(t)
	cmd := reCmd(reKBV, 2e9, reUnsh(), reRate(400))
	ev := reApplyOK(t, l, clk, cmd, 2e9)
	reWant(t, "no instant credit", reAdmit(t, l, clk, reBV, 2e9, 100), 0)

	clk.setFail(true) // Inspect must never sample the clock
	calls := clk.count()
	for i := 0; i < 3; i++ {
		got, err := l.Inspect(context.Background(), cmd)
		if err != nil || !reSameEv(got, ev) {
			t.Fatalf("Inspect: got (%+v, %v), want %+v", got, err, ev)
		}
	}
	reWant(t, "Inspect clock calls", uint64(clk.count()), uint64(calls))
	clk.setFail(false)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := l.Inspect(ctx, cmd)
	reWantErr(t, "canceled Inspect", got, err, ErrUnverified)

	// Another command's proof cannot be read through a different command.
	other := reCmd(reKBV, 2e9, reUnsh(), reRate(401))
	got, err = l.Inspect(context.Background(), other)
	reWantErr(t, "other command", got, err, ErrUnverified)
	// Inspect did not replay or change credit: exactly one second at 400.
	reWant(t, "credit", reAdmit(t, l, clk, reBV, 3e9, 1000), 400)
}

func TestRateBucketExecutorReplay(t *testing.T) {
	l, clk := reNew(t)
	cmd := reCmd(reKAV, 2e9, reUnsh(), reRate(100))
	ev := reApplyOK(t, l, clk, cmd, 2e9)

	clk.setFail(true) // exact replay uses neither clock nor credit
	calls := clk.count()
	got, err := l.Apply(context.Background(), cmd)
	if err != nil || !reSameEv(got, ev) {
		t.Fatalf("replay: got (%+v, %v), want %+v", got, err, ev)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err = l.Apply(ctx, cmd)
	reWantErr(t, "canceled replay", got, err, ErrUnverified)
	got, err = l.Inspect(context.Background(), cmd)
	if err != nil || !reSameEv(got, ev) {
		t.Fatalf("Inspect after canceled replay: got (%+v, %v)", got, err)
	}
	reWant(t, "clock calls", uint64(clk.count()), uint64(calls))
	clk.setFail(false)
	reWant(t, "replay added no credit", reAdmit(t, l, clk, reAV, 2e9, 1000), 0)
	reWant(t, "one second", reAdmit(t, l, clk, reAV, 3e9, 1000), 100)
}

func TestRateBucketExecutorSameTickStaleConflictSuperseded(t *testing.T) {
	l, clk := reNew(t)
	cAV := reCmd(reKAV, 2e9, reUnsh(), reRate(100))
	cAW := reCmd(reKAW, 2e9, reUnsh(), reRate(100))
	evAW := func() g.Evidence { reApplyOK(t, l, clk, cAV, 2e9); return reApplyOK(t, l, clk, cAW, 2e9) }()

	// Older than the highest tick on another cell.
	stale := reCmd(reKBV, 1500000000, reUnsh(), reRate(5))
	ev, err := l.Apply(context.Background(), stale)
	reWantErr(t, "stale", ev, err, ErrUnverified)
	reWant(t, "B unchanged", reAdmit(t, l, clk, reBV, 2e9, 77), 77)

	// Same tick or older, conflicting on the same cell.
	for name, cmd := range map[string]g.Command{
		"same tick other after": reCmd(reKAV, 2e9, reRate(100), reRate(50)),
		"older":                 reCmd(reKAV, 1500000000, reRate(100), reRate(50)),
	} {
		ev, err = l.Apply(context.Background(), cmd)
		reWantErr(t, name, ev, err, ErrUnverified)
	}
	// Newer than the cell but below the global high tick.
	cAW2 := reCmd(reKAW, 2500000000, reRate(100), reRate(50))
	cAV2 := reCmd(reKAV, 3e9, reRate(100), reRate(200))
	reApplyOK(t, l, clk, cAV2, 3e9)
	ev, err = l.Apply(context.Background(), cAW2)
	reWantErr(t, "below high tick", ev, err, ErrUnverified)

	// Superseded proof is gone; an exact replay on an unsuperseded cell
	// is still allowed even though another cell advanced.
	ev, err = l.Apply(context.Background(), cAV)
	reWantErr(t, "superseded Apply", ev, err, ErrUnverified)
	ev, err = l.Inspect(context.Background(), cAV)
	reWantErr(t, "superseded Inspect", ev, err, ErrUnverified)
	clk.setFail(true)
	got, err := l.Apply(context.Background(), cAW)
	if err != nil || !reSameEv(got, evAW) {
		t.Fatalf("replay after other cell advanced: got (%+v, %v)", got, err)
	}
	clk.setFail(false)
}

func TestRateBucketExecutorClockRefusal(t *testing.T) {
	l, clk := reNew(t)
	cmd := reCmd(reKBV, 2e9, reUnsh(), reRate(100))
	clk.set(1500000000) // trusted clock behind the command tick
	ev, err := l.Apply(context.Background(), cmd)
	want := g.Evidence{Command: cmd, State: c.Rejected}
	if err != nil || !reSameEv(ev, want) {
		t.Fatalf("refusal: got (%+v, %v)", ev, err)
	}
	reWant(t, "limit unchanged", reAdmit(t, l, clk, reBV, 2e9, 10), 10)

	clk.set(5e9)
	clk.setFail(true)
	calls := clk.count()
	ev, err = l.Apply(context.Background(), cmd)
	if err != nil || !reSameEv(ev, want) {
		t.Fatalf("refusal replay: got (%+v, %v)", ev, err)
	}
	ev, err = l.Inspect(context.Background(), cmd)
	if err != nil || !reSameEv(ev, want) {
		t.Fatalf("refusal Inspect: got (%+v, %v)", ev, err)
	}
	reWant(t, "clock calls", uint64(clk.count()), uint64(calls))
	clk.setFail(false)

	// The fenced tick cannot be changed by a retry, nor an older tick used.
	ev, err = l.Apply(context.Background(), reCmd(reKBV, 2e9, reUnsh(), reRate(200)))
	reWantErr(t, "retry conflict", ev, err, ErrUnverified)
	ev, err = l.Apply(context.Background(), reCmd(reKAV, 1900000000, reUnsh(), reRate(200)))
	reWantErr(t, "fenced older", ev, err, ErrUnverified)
	// A later tick with the same still-current Before proceeds and supersedes.
	reApplyOK(t, l, clk, reCmd(reKBV, 6e9, reUnsh(), reRate(200)), 6e9)
	ev, err = l.Inspect(context.Background(), cmd)
	reWantErr(t, "superseded refusal", ev, err, ErrUnverified)
}

func TestRateBucketExecutorClockPanicRollback(t *testing.T) {
	l, clk := reNew(t)
	cmd := reCmd(reKAV, 2e9, reUnsh(), reRate(100))
	clk.setFail(true)
	ev, err := l.Apply(context.Background(), cmd)
	want := g.Evidence{Command: cmd, State: c.Rejected}
	if err != nil || !reSameEv(ev, want) {
		t.Fatalf("panic Apply: got (%+v, %v), want exactly %+v and nil", ev, err, want)
	}
	// The refusal is durable and resolvable without sampling the clock.
	calls := clk.count()
	ev, err = l.Inspect(context.Background(), cmd)
	if err != nil || !reSameEv(ev, want) {
		t.Fatalf("panic Inspect: got (%+v, %v), want exactly %+v and nil", ev, err, want)
	}
	reWant(t, "Inspect clock calls", uint64(clk.count()), uint64(calls))
	clk.setFail(false)
	reWant(t, "limit unchanged", reAdmit(t, l, clk, reAV, 1e9, 42), 42)
	reApplyOK(t, l, clk, reCmd(reKAV, 3e9, reUnsh(), reRate(100)), 3e9)
	reWant(t, "no credit", reAdmit(t, l, clk, reAV, 3e9, 100), 0)
}

func TestRateBucketExecutorClockRegressionRefusal(t *testing.T) {
	// EndNS < regressed clock < previous sample: the refusal can only be due
	// to the regression, not to the clock being behind the command tick.
	l, clk := reNew(t)
	reApplyOK(t, l, clk, reCmd(reKBV, 2e9, reUnsh(), reRate(400)), 2e9)
	reWant(t, "no instant credit", reAdmit(t, l, clk, reBV, 2e9, 100), 0)
	// Time advances via Admit: 3s at 400 clips to the 1000 burst; spend 100.
	reWant(t, "advance", reAdmit(t, l, clk, reBV, 5e9, 100), 100)

	const endNS, regressed, prev = uint64(3e9), uint64(4e9), uint64(5e9)
	if !(endNS < regressed && regressed < prev) {
		t.Fatal("bad fixture ordering")
	}
	cmd := reCmd(reKBV, endNS, reRate(400), reRate(200))
	clk.set(regressed)
	ev, err := l.Apply(context.Background(), cmd)
	want := g.Evidence{Command: cmd, State: c.Rejected}
	if err != nil || !reSameEv(ev, want) {
		t.Fatalf("regressed Apply: got (%+v, %v), want exactly %+v and nil", ev, err, want)
	}
	clk.setFail(true) // Inspect is read-only: no clock sample
	calls := clk.count()
	ev, err = l.Inspect(context.Background(), cmd)
	if err != nil || !reSameEv(ev, want) {
		t.Fatalf("regressed Inspect: got (%+v, %v), want exactly %+v and nil", ev, err, want)
	}
	reWant(t, "Inspect clock calls", uint64(clk.count()), uint64(calls))
	clk.setFail(false)

	// Limits and credit are unchanged: 900 left, then the old 400 rate.
	reWant(t, "credit unchanged", reAdmit(t, l, clk, reBV, 5e9, 1000), 900)
	reWant(t, "old limit kept", reAdmit(t, l, clk, reBV, 6e9, 1000), 400)
	reWant(t, "other cell unshaped", reAdmit(t, l, clk, reAV, 6e9, 77), 77)
}

func TestRateBucketExecutorConcurrentDuplicateApply(t *testing.T) {
	l, clk := reNew(t)
	cmd := reCmd(reKAV, 2e9, reUnsh(), reRate(100))
	clk.set(2e9)
	before := clk.count()

	const callers = 64
	type res struct {
		ev  g.Evidence
		err error
	}
	results := make([]res, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ev, err := l.Apply(context.Background(), cmd)
			results[i] = res{ev, err}
		}(i)
	}
	close(start)
	wg.Wait()

	first := results[0]
	if first.err != nil || first.ev.State != c.Confirmed || first.ev.EffectiveNS != 2e9 || !reSameCmd(first.ev.Command, cmd) {
		t.Fatalf("caller 0: got (%+v, %v)", first.ev, first.err)
	}
	for i, r := range results {
		if r.err != nil || !reSameEv(r.ev, first.ev) {
			t.Fatalf("caller %d: got (%+v, %v), want %+v", i, r.ev, r.err, first.ev)
		}
	}
	reWant(t, "one additional clock sample", uint64(clk.count()-before), 1)

	got, err := l.Inspect(context.Background(), cmd)
	if err != nil || !reSameEv(got, first.ev) {
		t.Fatalf("Inspect: got (%+v, %v)", got, err)
	}
	reWant(t, "duplicates added no credit", reAdmit(t, l, clk, reAV, 2e9, 1000), 0)
	reWant(t, "one second", reAdmit(t, l, clk, reAV, 3e9, 1000), 100)
}

func TestRateBucketExecutorCancellationRefusal(t *testing.T) {
	l, clk := reNew(t)
	cmd := reCmd(reKAV, 2e9, reUnsh(), reRate(100))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := clk.count()
	ev, err := l.Apply(ctx, cmd)
	reWantErr(t, "pre-canceled", ev, err, ErrUnverified)
	reWant(t, "pre-cancel clock calls", uint64(clk.count()), uint64(calls))
	reWant(t, "unchanged", reAdmit(t, l, clk, reAV, 1e9, 9), 9)

	want := g.Evidence{Command: cmd, State: c.Rejected}
	ev, err = l.Inspect(context.Background(), cmd)
	if err != nil || !reSameEv(ev, want) {
		t.Fatalf("Inspect resolves refusal: got (%+v, %v)", ev, err)
	}
	ev, err = l.Apply(context.Background(), cmd)
	if err != nil || !reSameEv(ev, want) {
		t.Fatalf("Apply replay of refusal: got (%+v, %v)", ev, err)
	}
	ev, err = l.Apply(context.Background(), reCmd(reKBV, 1500000000, reUnsh(), reRate(5)))
	reWantErr(t, "fenced", ev, err, ErrUnverified)

	// Cancellation observed after the clock but before any write.
	cmd2 := reCmd(reKAW, 3e9, reUnsh(), reRate(100))
	ctx2, cancel2 := context.WithCancel(context.Background())
	clk.set(3e9)
	clk.setHook(cancel2)
	ev, err = l.Apply(ctx2, cmd2)
	clk.setHook(nil)
	reWantErr(t, "canceled during clock", ev, err, ErrUnverified)
	reWant(t, "AW unchanged", reAdmit(t, l, clk, reAW, 3e9, 33), 33)
	want2 := g.Evidence{Command: cmd2, State: c.Rejected}
	ev, err = l.Inspect(context.Background(), cmd2)
	if err != nil || !reSameEv(ev, want2) {
		t.Fatalf("Inspect after clock cancel: got (%+v, %v)", ev, err)
	}
}

func TestRateBucketExecutorElapsedAtPreviousRate(t *testing.T) {
	// Decrease: the elapsed second is credited at the old 400, not the new 10.
	l, clk := reNew(t)
	reApplyOK(t, l, clk, reCmd(reKBV, 2e9, reUnsh(), reRate(400)), 2e9)
	reApplyOK(t, l, clk, reCmd(reKBV, 3e9, reRate(400), reRate(10)), 3e9)
	reWant(t, "decrease keeps old-rate credit", reAdmit(t, l, clk, reBV, 3e9, 1000), 400)
	reWant(t, "new rate afterwards", reAdmit(t, l, clk, reBV, 4e9, 1000), 10)

	// Raise: the elapsed second is credited at the old 100, not the new 1000.
	l, clk = reNew(t)
	reApplyOK(t, l, clk, reCmd(reKAV, 2e9, reUnsh(), reRate(100)), 2e9)
	reApplyOK(t, l, clk, reCmd(reKAV, 3e9, reRate(100), reRate(1000)), 3e9)
	reWant(t, "raise is not retroactive", reAdmit(t, l, clk, reAV, 3e9, 1000), 100)
}

func TestRateBucketExecutorNoCatchupAcrossHardZeroUnshaped(t *testing.T) {
	// unshaped -> hard zero -> positive: nothing accrues while blocked.
	l, clk := reNew(t)
	reApplyOK(t, l, clk, reCmd(reKBV, 2e9, reUnsh(), reRate(0)), 2e9)
	reWant(t, "hard zero", reAdmit(t, l, clk, reBV, 3e9, 10), 0)
	reApplyOK(t, l, clk, reCmd(reKBV, 5e9, reRate(0), reRate(100)), 5e9)
	reWant(t, "no catch-up", reAdmit(t, l, clk, reBV, 5e9, 1000), 0)
	reWant(t, "then one second", reAdmit(t, l, clk, reBV, 6e9, 1000), 100)

	// positive -> hard zero discards accrued credit.
	l, clk = reNew(t)
	reApplyOK(t, l, clk, reCmd(reKBV, 2e9, reUnsh(), reRate(100)), 2e9)
	reApplyOK(t, l, clk, reCmd(reKBV, 3e9, reRate(100), reRate(0)), 3e9)
	reApplyOK(t, l, clk, reCmd(reKBV, 4e9, reRate(0), reRate(100)), 4e9)
	reWant(t, "discarded", reAdmit(t, l, clk, reBV, 4e9, 1000), 0)

	// positive -> unshaped -> positive discards credit and restarts empty.
	l, clk = reNew(t)
	reApplyOK(t, l, clk, reCmd(reKBV, 2e9, reUnsh(), reRate(100)), 2e9)
	reApplyOK(t, l, clk, reCmd(reKBV, 3e9, reRate(100), reUnsh()), 3e9)
	reWant(t, "unshaped permits all", reAdmit(t, l, clk, reBV, 3e9, 5000), 5000)
	reApplyOK(t, l, clk, reCmd(reKBV, 3500000000, reUnsh(), reRate(100)), 3500000000)
	reWant(t, "restart empty", reAdmit(t, l, clk, reBV, 3500000000, 1000), 0)
	reWant(t, "then 1s", reAdmit(t, l, clk, reBV, 4500000000, 1000), 100)
}

func TestRateBucketExecutorCreditConserved(t *testing.T) {
	l, clk := reNew(t)
	reApplyOK(t, l, clk, reCmd(reKBV, 2e9, reUnsh(), reRate(100)), 2e9)
	reApplyOK(t, l, clk, reCmd(reKBV, 3e9, reRate(100), reRate(200)), 3e9) // credit 100
	reWant(t, "spend", reAdmit(t, l, clk, reBV, 3e9, 30), 30)              // 70 left
	cmd := reCmd(reKBV, 4e9, reRate(200), reRate(300))
	ev := reApplyOK(t, l, clk, cmd, 4e9) // + 200 = 270

	clk.set(9e9) // duplicate must not touch credit or clock
	clk.setFail(true)
	got, err := l.Apply(context.Background(), cmd)
	if err != nil || !reSameEv(got, ev) {
		t.Fatalf("duplicate: got (%+v, %v)", got, err)
	}
	clk.setFail(false)
	clk.set(4e9)
	reWant(t, "conserved credit", reAdmit(t, l, clk, reBV, 4e9, 1000), 270)

	// Rates above uint64 are exact, and credit clips at the burst.
	huge, err := f.ParseAmount("36893488147419103232")
	if err != nil {
		t.Fatal(err)
	}
	l, clk = reNew(t)
	hl := g.Limit{Bps: huge}
	reApplyOK(t, l, clk, reCmd(reKBV, 2e9, reUnsh(), reRate(100)), 2e9)
	reApplyOK(t, l, clk, reCmd(reKBV, 3e9, reRate(100), hl), 3e9)
	reWant(t, "preserved below huge", reAdmit(t, l, clk, reBV, 3e9, 1000), 100)
	reWant(t, "clipped at burst", reAdmit(t, l, clk, reBV, 4e9, math.MaxUint64), 1000)
}

func TestRateBucketExecutorCopySharesState(t *testing.T) {
	l, clk := reNew(t)
	cp := *l
	cmd := reCmd(reKAV, 2e9, reUnsh(), reRate(100))
	clk.set(2e9)
	ev, err := cp.Apply(context.Background(), cmd)
	if err != nil || ev.State != c.Confirmed {
		t.Fatalf("copy Apply: (%+v, %v)", ev, err)
	}
	got, err := l.Inspect(context.Background(), cmd)
	if err != nil || !reSameEv(got, ev) {
		t.Fatalf("original Inspect: (%+v, %v)", got, err)
	}
	reWant(t, "shared", reAdmit(t, &cp, clk, reAV, 3e9, 1000), 100)
}
