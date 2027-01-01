package governor

import (
	"context"
	"errors"
	"strings"
	"testing"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	c "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/collector"
)

var geScope = f.Scope{Key: f.Key{Chain: "chain", Direction: f.Down}, Real: "real"}

const geGen = "gen-1"

func geBps(n uint64) Limit { return Limit{Bps: f.Bytes(n)} }

var geUn = Limit{Unshaped: true}

func geK(sub string, p f.Protocol) Key { return Key{Subscription: sub, Protocol: p} }

func geLimitEq(a, b Limit) bool {
	return a.Unshaped == b.Unshaped && a.Bps.Cmp(b.Bps) == 0
}

func geCmdEq(a, b Command) bool {
	return a.Scope == b.Scope && a.Generation == b.Generation && a.EndNS == b.EndNS &&
		a.Key == b.Key && geLimitEq(a.Before, b.Before) && geLimitEq(a.After, b.After)
}

func geCellsEq(a, b []Cell) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key || !geLimitEq(a[i].Limit, b[i].Limit) {
			return false
		}
	}
	return true
}

func geCells(keys []Key, limits ...Limit) []Cell {
	out := make([]Cell, len(keys))
	for i := range keys {
		out[i] = Cell{Key: keys[i], Limit: limits[i]}
	}
	return out
}

// geExec is a scripted per-cell executor that tracks actual effective limits.
type geExec struct {
	eff       map[Key]Limit
	applies   []Command
	inspects  []Command
	applyFn   func(*geExec, Command) (Evidence, error)
	inspectFn func(*geExec, Command) (Evidence, error)
}

func geNewExec(initial []Cell) *geExec {
	x := &geExec{eff: map[Key]Limit{}}
	for _, cell := range initial {
		x.eff[cell.Key] = cell.Limit
	}
	return x
}

func (x *geExec) Apply(ctx context.Context, cmd Command) (Evidence, error) {
	x.applies = append(x.applies, cmd)
	if x.applyFn != nil {
		return x.applyFn(x, cmd)
	}
	return x.confirm(cmd, cmd.EndNS), nil
}

func (x *geExec) confirm(cmd Command, at uint64) Evidence {
	x.eff[cmd.Key] = cmd.After
	return Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: at}
}

func (x *geExec) Inspect(ctx context.Context, cmd Command) (Evidence, error) {
	x.inspects = append(x.inspects, cmd)
	if x.inspectFn != nil {
		return x.inspectFn(x, cmd)
	}
	return Evidence{Command: cmd, State: c.Unknown}, nil
}

func geReject(_ *geExec, cmd Command) (Evidence, error) {
	return Evidence{Command: cmd, State: c.Rejected}, nil
}

func geRequirePendingFrozen(t *testing.T, e *engine, x *geExec, st Status, err error, cmd Command) {
	t.Helper()
	if !errors.Is(err, ErrUnverified) || st.State != Pending || st.Pending == nil || !geCmdEq(*st.Pending, cmd) {
		t.Fatalf("want pending/unverified with %+v, got %+v err=%v", cmd, st, err)
	}
	n := len(x.applies)
	ni := len(x.inspects)
	// Secondary target must be a full ordered roster: copy effective and change
	// only cmd.Key's limit, keeping every other key.
	second := make([]Cell, len(st.Effective))
	copy(second, st.Effective)
	for i := range second {
		if second[i].Key == cmd.Key {
			second[i].Limit = geBps(7777)
		}
	}
	st2, err2 := e.apply(context.Background(), cmd.EndNS+1, second)
	if !errors.Is(err2, ErrUnverified) || st2.State != Pending || st2.Pending == nil || !geCmdEq(*st2.Pending, cmd) {
		t.Fatalf("apply while pending must stay pending on the same command: %+v %v", st2, err2)
	}
	if len(x.applies) != n || len(x.inspects) != ni {
		t.Fatalf("apply while pending must not call executor: applies=%+v inspects=%+v", x.applies, x.inspects)
	}
	if !geCellsEq(st2.Effective, st.Effective) {
		t.Fatalf("effective changed by apply while pending: %+v want %+v", st2.Effective, st.Effective)
	}
}

func TestGovernorEngineOrderReduceBeforeIncrease(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("a", f.WG), geK("b", f.AWG), geK("c", f.WG)}
	initial := geCells(keys, geBps(100), geBps(100), geBps(100), geBps(100))
	x := geNewExec(initial)
	e := newEngine(geScope, geGen, initial, x)
	target := geCells(keys, geBps(300), geBps(10), geBps(0), geBps(100))
	st, err := e.apply(context.Background(), 1000, target)
	if err != nil || st.State != Applied || !geCellsEq(st.Effective, target) || st.Pending != nil {
		t.Fatalf("got %+v %v", st, err)
	}
	want := []Command{
		{geScope, geGen, 1000, keys[1], geBps(100), geBps(10)},
		{geScope, geGen, 1000, keys[2], geBps(100), geBps(0)},
		{geScope, geGen, 1000, keys[0], geBps(100), geBps(300)},
	}
	if len(x.applies) != len(want) {
		t.Fatalf("applies=%+v", x.applies)
	}
	for i := range want {
		if !geCmdEq(x.applies[i], want[i]) {
			t.Fatalf("apply %d = %+v want %+v", i, x.applies[i], want[i])
		}
	}
	if len(x.inspects) != 0 {
		t.Fatal("inspect called")
	}
}

func TestGovernorEngineUnshapedIsInfinityZeroIsBlocked(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("b", f.VLESS), geK("c", f.VLESS)}
	initial := geCells(keys, geUn, geBps(100), geBps(0))
	x := geNewExec(initial)
	e := newEngine(geScope, geGen, initial, x)
	target := geCells(keys, geBps(100), geUn, geBps(5))
	st, err := e.apply(context.Background(), 50, target)
	if err != nil || st.State != Applied {
		t.Fatalf("got %+v %v", st, err)
	}
	if len(x.applies) != 3 || x.applies[0].Key != keys[0] || x.applies[1].Key != keys[1] || x.applies[2].Key != keys[2] {
		t.Fatalf("order %+v", x.applies)
	}
	if !x.applies[1].After.Unshaped || x.applies[2].Before.Unshaped || x.applies[2].Before.Bps.Cmp(f.Bytes(0)) != 0 {
		t.Fatalf("limits %+v", x.applies)
	}
}

func TestGovernorEngineUnchanged(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("b", f.WG)}
	initial := geCells(keys, geUn, geBps(9))
	x := geNewExec(initial)
	e := newEngine(geScope, geGen, initial, x)
	st, err := e.apply(context.Background(), 10, geCells(keys, geUn, geBps(9)))
	if err != nil || st.State != Unchanged || len(x.applies) != 0 || !geCellsEq(st.Effective, initial) {
		t.Fatalf("got %+v %v", st, err)
	}
	st, err = e.resolve(context.Background())
	if err != nil || st.State != Held || len(x.inspects) != 0 {
		t.Fatalf("resolve without pending: %+v %v", st, err)
	}
}

func TestGovernorEngineRejectionStopsThenOldTargetRestored(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("b", f.VLESS), geK("c", f.VLESS)}
	initial := geCells(keys, geBps(100), geBps(100), geBps(100))
	x := geNewExec(initial)
	e := newEngine(geScope, geGen, initial, x)
	x.applyFn = func(x *geExec, cmd Command) (Evidence, error) {
		if cmd.Key == keys[1] {
			return geReject(x, cmd)
		}
		return x.confirm(cmd, cmd.EndNS), nil
	}
	target := geCells(keys, geBps(10), geBps(20), geBps(500))
	st, err := e.apply(context.Background(), 1000, target)
	if !errors.Is(err, ErrRefused) || errors.Is(err, ErrUnverified) || st.State != Partial || st.Pending != nil {
		t.Fatalf("got %+v %v", st, err)
	}
	if len(x.applies) != 2 {
		t.Fatalf("increase after failed reduction: %+v", x.applies)
	}
	if !geCellsEq(st.Effective, geCells(keys, geBps(10), geBps(100), geBps(100))) {
		t.Fatalf("effective %+v", st.Effective)
	}
	x.applyFn = nil
	old := geCells(keys, geBps(100), geBps(100), geBps(100))
	st, err = e.apply(context.Background(), 2000, old)
	if err != nil || st.State != Applied || !geCellsEq(st.Effective, old) {
		t.Fatalf("restore %+v %v", st, err)
	}
	if len(x.applies) != 3 || x.applies[2].Key != keys[0] || x.applies[2].Before.Bps.Cmp(f.Bytes(10)) != 0 {
		t.Fatalf("restore applies %+v", x.applies)
	}
}

func TestGovernorEngineFirstRejectionIsRefused(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("b", f.VLESS)}
	initial := geCells(keys, geBps(100), geBps(100))
	x := geNewExec(initial)
	x.applyFn = geReject
	e := newEngine(geScope, geGen, initial, x)
	st, err := e.apply(context.Background(), 1000, geCells(keys, geBps(10), geBps(20)))
	if !errors.Is(err, ErrRefused) || errors.Is(err, ErrUnverified) || st.State != Refused || st.Pending != nil {
		t.Fatalf("got %+v %v", st, err)
	}
	if len(x.applies) != 1 || len(x.inspects) != 0 {
		t.Fatalf("must stop after first rejection: applies=%+v inspects=%+v", x.applies, x.inspects)
	}
	if !geCellsEq(st.Effective, initial) {
		t.Fatalf("effective %+v", st.Effective)
	}
}

func TestGovernorEngineLostReplyQuarantineAndReadback(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("b", f.VLESS)}
	initial := geCells(keys, geBps(100), geBps(100))
	secret := "secret-backend-detail"
	x := geNewExec(initial)
	x.applyFn = func(x *geExec, cmd Command) (Evidence, error) {
		x.eff[cmd.Key] = cmd.After // applied but reply lost
		return Evidence{}, errors.New(secret)
	}
	e := newEngine(geScope, geGen, initial, x)
	st, err := e.apply(context.Background(), 1000, geCells(keys, geBps(10), geBps(20)))
	want := Command{geScope, geGen, 1000, keys[0], geBps(100), geBps(10)}
	geRequirePendingFrozen(t, e, x, st, err, want)
	if strings.Contains(err.Error(), secret) {
		t.Fatal("backend error surfaced")
	}
	if !geCellsEq(st.Effective, initial) || len(x.applies) != 1 {
		t.Fatalf("effective is last confirmed only: %+v", st.Effective)
	}
	// Detached pending command.
	st.Pending.EndNS = 1
	if s2 := e.status(Held); s2.State != Pending || s2.Pending.EndNS != 1000 {
		t.Fatalf("pending aliased or not overriding: %+v", s2)
	}
	x.inspectFn = func(x *geExec, cmd Command) (Evidence, error) {
		return Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: 1500}, nil
	}
	napplies := len(x.applies)
	st, err = e.resolve(context.Background())
	if err != nil || st.State != Reconciled || st.Pending != nil {
		t.Fatalf("resolve %+v %v", st, err)
	}
	if len(x.applies) != napplies || len(x.inspects) != 1 || !geCmdEq(x.inspects[0], want) {
		t.Fatalf("resolve must only inspect pending: %+v %+v", x.applies, x.inspects)
	}
	if !geCellsEq(st.Effective, geCells(keys, geBps(10), geBps(100))) {
		t.Fatalf("effective %+v", st.Effective)
	}
	if st, err = e.resolve(context.Background()); err != nil || st.State != Held {
		t.Fatalf("after reconcile: %+v %v", st, err)
	}
}

func TestGovernorEngineResolveRejectedKeepsBefore(t *testing.T) {
	keys := []Key{geK("a", f.VLESS)}
	initial := geCells(keys, geBps(100))
	x := geNewExec(initial)
	x.applyFn = func(*geExec, Command) (Evidence, error) { return Evidence{}, errors.New("lost") }
	e := newEngine(geScope, geGen, initial, x)
	if _, err := e.apply(context.Background(), 100, geCells(keys, geBps(5))); !errors.Is(err, ErrUnverified) {
		t.Fatal(err)
	}
	x.inspectFn = func(x *geExec, cmd Command) (Evidence, error) {
		return Evidence{Command: cmd, State: c.Rejected}, nil
	}
	st, err := e.resolve(context.Background())
	if err != nil || st.State != Reconciled || st.Pending != nil || !geCellsEq(st.Effective, initial) {
		t.Fatalf("got %+v %v", st, err)
	}
}

func TestGovernorEngineInvalidApplyEvidenceQuarantines(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("b", f.WG)}
	initial := geCells(keys, geBps(100), geBps(100))
	target := geCells(keys, geBps(10), geBps(100))
	other := f.Scope{Key: geScope.Key, Real: "other"}
	cases := map[string]func(*Evidence){
		"generation": func(v *Evidence) { v.Command.Generation = "gen-0" },
		"scope":      func(v *Evidence) { v.Command.Scope = other },
		"key":        func(v *Evidence) { v.Command.Key = keys[1] },
		"endns":      func(v *Evidence) { v.Command.EndNS++ },
		"before":     func(v *Evidence) { v.Command.Before = geBps(99) },
		"after":      func(v *Evidence) { v.Command.After = geUn },
		"unknown":    func(v *Evidence) { v.State = c.Unknown },
		"unchanged":  func(v *Evidence) { v.State = c.Unchanged },
		"notattempt": func(v *Evidence) { v.State = c.NotAttempted },
		"badstate":   func(v *Evidence) { v.State = "bogus" },
		"early":      func(v *Evidence) { v.EffectiveNS = 999 },
		"rejectedts": func(v *Evidence) { v.State = c.Rejected; v.EffectiveNS = 1000 },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			x := geNewExec(initial)
			x.applyFn = func(x *geExec, cmd Command) (Evidence, error) {
				ev := Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: 1000}
				mut(&ev)
				return ev, nil
			}
			e := newEngine(geScope, geGen, initial, x)
			st, err := e.apply(context.Background(), 1000, target)
			want := Command{geScope, geGen, 1000, keys[0], geBps(100), geBps(10)}
			geRequirePendingFrozen(t, e, x, st, err, want)
			if !geCellsEq(st.Effective, initial) {
				t.Fatalf("effective changed on unverified evidence: %+v", st.Effective)
			}
		})
	}
}

func TestGovernorEngineEffectiveTimeNeverRegresses(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("b", f.VLESS)}
	initial := geCells(keys, geBps(100), geBps(100))
	x := geNewExec(initial)
	x.applyFn = func(x *geExec, cmd Command) (Evidence, error) {
		if cmd.Key == keys[0] {
			return x.confirm(cmd, 5000), nil
		}
		return x.confirm(cmd, 2000), nil
	}
	e := newEngine(geScope, geGen, initial, x)
	st, err := e.apply(context.Background(), 1000, geCells(keys, geBps(10), geBps(10)))
	want := Command{geScope, geGen, 1000, keys[1], geBps(100), geBps(10)}
	geRequirePendingFrozen(t, e, x, st, err, want)
	if !geCellsEq(st.Effective, geCells(keys, geBps(10), geBps(100))) {
		t.Fatalf("effective %+v", st.Effective)
	}
	// Inspect confirming earlier than a known effective time stays pending.
	x.inspectFn = func(x *geExec, cmd Command) (Evidence, error) {
		return Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: 3000}, nil
	}
	st, err = e.resolve(context.Background())
	if !errors.Is(err, ErrUnverified) || st.State != Pending || st.Pending == nil {
		t.Fatalf("got %+v %v", st, err)
	}
}

func TestGovernorEngineFailClosedPaths(t *testing.T) {
	keys := []Key{geK("a", f.VLESS)}
	initial := geCells(keys, geBps(100))
	target := geCells(keys, geBps(1))
	want := Command{geScope, geGen, 10, keys[0], geBps(100), geBps(1)}
	t.Run("panic", func(t *testing.T) {
		x := geNewExec(initial)
		x.applyFn = func(*geExec, Command) (Evidence, error) { panic("boom") }
		e := newEngine(geScope, geGen, initial, x)
		st, err := e.apply(context.Background(), 10, target)
		geRequirePendingFrozen(t, e, x, st, err, want)
	})
	t.Run("cancel during apply", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		x := geNewExec(initial)
		x.applyFn = func(*geExec, Command) (Evidence, error) { cancel(); return Evidence{}, ctx.Err() }
		e := newEngine(geScope, geGen, initial, x)
		st, err := e.apply(ctx, 10, target)
		geRequirePendingFrozen(t, e, x, st, err, want)
	})
	t.Run("precanceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		x := geNewExec(initial)
		e := newEngine(geScope, geGen, initial, x)
		st, err := e.apply(ctx, 10, target)
		if !errors.Is(err, ErrUnverified) || st.State != Partial || st.Pending != nil || len(x.applies) != 0 {
			t.Fatalf("got %+v %v", st, err)
		}
		if st, err = e.apply(context.Background(), 11, target); err != nil || st.State != Applied {
			t.Fatalf("next ready tick: %+v %v", st, err)
		}
	})
}

func TestGovernorEngineResolveAmbiguityStaysPending(t *testing.T) {
	keys := []Key{geK("a", f.VLESS)}
	initial := geCells(keys, geBps(100))
	want := Command{geScope, geGen, 10, keys[0], geBps(100), geBps(1)}
	cases := map[string]func(*geExec, Command) (Evidence, error){
		"unknown": func(_ *geExec, cmd Command) (Evidence, error) {
			return Evidence{Command: cmd, State: c.Unknown}, nil
		},
		"unchanged": func(_ *geExec, cmd Command) (Evidence, error) {
			return Evidence{Command: cmd, State: c.Unchanged, EffectiveNS: 10}, nil
		},
		"error": func(*geExec, Command) (Evidence, error) { return Evidence{}, errors.New("nope") },
		"panic": func(*geExec, Command) (Evidence, error) { panic("boom") },
		"mismatch": func(_ *geExec, cmd Command) (Evidence, error) {
			cmd.After = geBps(2)
			return Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: 10}, nil
		},
		"early": func(_ *geExec, cmd Command) (Evidence, error) {
			return Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: 9}, nil
		},
		"rejected with time": func(_ *geExec, cmd Command) (Evidence, error) {
			return Evidence{Command: cmd, State: c.Rejected, EffectiveNS: 10}, nil
		},
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			x := geNewExec(initial)
			x.applyFn = func(*geExec, Command) (Evidence, error) { return Evidence{}, errors.New("lost") }
			e := newEngine(geScope, geGen, initial, x)
			if _, err := e.apply(context.Background(), 10, geCells(keys, geBps(1))); !errors.Is(err, ErrUnverified) {
				t.Fatal(err)
			}
			x.inspectFn = fn
			n := len(x.applies)
			st, err := e.resolve(context.Background())
			if !errors.Is(err, ErrUnverified) || st.State != Pending || st.Pending == nil || !geCmdEq(*st.Pending, want) {
				t.Fatalf("got %+v %v", st, err)
			}
			if !geCellsEq(st.Effective, initial) || len(x.applies) != n {
				t.Fatalf("effective %+v applies %d", st.Effective, len(x.applies))
			}
		})
	}
	t.Run("cancel in inspect", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		x := geNewExec(initial)
		x.applyFn = func(*geExec, Command) (Evidence, error) { return Evidence{}, errors.New("lost") }
		e := newEngine(geScope, geGen, initial, x)
		_, _ = e.apply(context.Background(), 10, geCells(keys, geBps(1)))
		x.inspectFn = func(*geExec, Command) (Evidence, error) { cancel(); return Evidence{}, ctx.Err() }
		st, err := e.resolve(ctx)
		if !errors.Is(err, ErrUnverified) || st.State != Pending {
			t.Fatalf("got %+v %v", st, err)
		}
	})
}

func TestGovernorEngineCancelWithValidConfirmedEvidenceNilError(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("b", f.WG)}
	initial := geCells(keys, geBps(100), geBps(100))
	// keys[0] is reduced, keys[1] is an increase that must never be applied.
	target := geCells(keys, geBps(10), geBps(300))
	want := Command{geScope, geGen, 10, keys[0], geBps(100), geBps(10)}
	t.Run("apply", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		x := geNewExec(initial)
		x.applyFn = func(x *geExec, cmd Command) (Evidence, error) {
			cancel()
			return Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: cmd.EndNS}, nil
		}
		e := newEngine(geScope, geGen, initial, x)
		st, err := e.apply(ctx, 10, target)
		if len(x.applies) != 1 {
			t.Fatalf("increase applied after cancel: %+v", x.applies)
		}
		geRequirePendingFrozen(t, e, x, st, err, want)
		if !geCellsEq(st.Effective, initial) {
			t.Fatalf("effective updated on canceled context: %+v", st.Effective)
		}
	})
	t.Run("inspect", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		x := geNewExec(initial)
		x.applyFn = func(*geExec, Command) (Evidence, error) { return Evidence{}, errors.New("lost") }
		e := newEngine(geScope, geGen, initial, x)
		st, err := e.apply(context.Background(), 10, target)
		geRequirePendingFrozen(t, e, x, st, err, want)
		x.inspectFn = func(_ *geExec, cmd Command) (Evidence, error) {
			cancel()
			return Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: cmd.EndNS}, nil
		}
		n := len(x.applies)
		st, err = e.resolve(ctx)
		if !errors.Is(err, ErrUnverified) || st.State != Pending || st.Pending == nil || !geCmdEq(*st.Pending, want) {
			t.Fatalf("got %+v %v", st, err)
		}
		if !geCellsEq(st.Effective, initial) || len(x.applies) != n {
			t.Fatalf("effective %+v applies %d", st.Effective, len(x.applies))
		}
	})
}

func TestGovernorEngineUnshapedWithNonzeroBpsEvidenceInvalid(t *testing.T) {
	keys := []Key{geK("a", f.VLESS)}
	bad := Limit{Unshaped: true, Bps: f.Bytes(5)}
	cases := map[string]struct {
		initial, target []Cell
		want            Command
		mut             func(*Command)
	}{
		"after": {
			initial: geCells(keys, geBps(100)),
			target:  geCells(keys, geUn),
			want:    Command{geScope, geGen, 10, keys[0], geBps(100), geUn},
			mut:     func(cmd *Command) { cmd.After = bad },
		},
		"before": {
			initial: geCells(keys, geUn),
			target:  geCells(keys, geBps(10)),
			want:    Command{geScope, geGen, 10, keys[0], geUn, geBps(10)},
			mut:     func(cmd *Command) { cmd.Before = bad },
		},
	}
	for name, tc := range cases {
		t.Run("apply "+name, func(t *testing.T) {
			x := geNewExec(tc.initial)
			x.applyFn = func(_ *geExec, cmd Command) (Evidence, error) {
				ev := Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: cmd.EndNS}
				tc.mut(&ev.Command)
				return ev, nil
			}
			e := newEngine(geScope, geGen, tc.initial, x)
			st, err := e.apply(context.Background(), 10, tc.target)
			geRequirePendingFrozen(t, e, x, st, err, tc.want)
			if !geCellsEq(st.Effective, tc.initial) {
				t.Fatalf("effective changed: %+v", st.Effective)
			}
		})
		t.Run("inspect "+name, func(t *testing.T) {
			x := geNewExec(tc.initial)
			x.applyFn = func(*geExec, Command) (Evidence, error) { return Evidence{}, errors.New("lost") }
			e := newEngine(geScope, geGen, tc.initial, x)
			if _, err := e.apply(context.Background(), 10, tc.target); !errors.Is(err, ErrUnverified) {
				t.Fatal(err)
			}
			x.inspectFn = func(_ *geExec, cmd Command) (Evidence, error) {
				ev := Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: cmd.EndNS}
				tc.mut(&ev.Command)
				return ev, nil
			}
			st, err := e.resolve(context.Background())
			if !errors.Is(err, ErrUnverified) || st.State != Pending || st.Pending == nil || !geCmdEq(*st.Pending, tc.want) {
				t.Fatalf("got %+v %v", st, err)
			}
			if !geCellsEq(st.Effective, tc.initial) {
				t.Fatalf("effective changed: %+v", st.Effective)
			}
		})
	}
}

func TestGovernorEngineDetachedInputsAndResults(t *testing.T) {
	keys := []Key{geK("a", f.VLESS), geK("b", f.WG)}
	initial := geCells(keys, geBps(100), geBps(50))
	x := geNewExec(initial)
	e := newEngine(geScope, geGen, initial, x)
	initial[0].Limit = geUn // caller mutation must not reach engine
	st := e.status(Held)
	if st.State != Held || st.Pending != nil || !geCellsEq(st.Effective, geCells(keys, geBps(100), geBps(50))) {
		t.Fatalf("initial not copied: %+v", st)
	}
	st.Effective[1].Limit = geUn
	if got := e.status(Held); !geCellsEq(got.Effective, geCells(keys, geBps(100), geBps(50))) {
		t.Fatal("status aliases engine state")
	}
	target := geCells(keys, geBps(60), geBps(50))
	st, err := e.apply(context.Background(), 5, target)
	if err != nil || st.State != Applied {
		t.Fatalf("%+v %v", st, err)
	}
	target[0].Limit = geBps(1)
	st.Effective[0].Limit = geBps(2)
	if got := e.status(Held); got.Effective[0].Limit.Bps.Cmp(f.Bytes(60)) != 0 {
		t.Fatalf("aliased: %+v", got.Effective)
	}
}
