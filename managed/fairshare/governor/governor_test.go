package governor

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	c "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/collector"
)

const gjTick = uint64(f.TickNS)

var (
	gjCtx = context.Background()

	gjAV   = f.Alias{Protocol: f.VLESS, Name: "a-v"}
	gjAW   = f.Alias{Protocol: f.WG, Name: "a-w"}
	gjAX   = f.Alias{Protocol: f.AWG, Name: "a-x"}
	gjBV   = f.Alias{Protocol: f.VLESS, Name: "b-v"}
	gjBW   = f.Alias{Protocol: f.WG, Name: "b-w"}
	gjTech = f.Alias{Protocol: f.VLESS, Name: "tech"}

	gjU = Limit{Unshaped: true}

	// Independent opening baseline, spelled out without package helpers.
	gjKeys = []Key{
		{Subscription: "sub-a", Protocol: f.AWG},
		{Subscription: "sub-a", Protocol: f.VLESS},
		{Subscription: "sub-a", Protocol: f.WG},
		{Subscription: "sub-b", Protocol: f.VLESS},
		{Subscription: "sub-b", Protocol: f.WG},
	}
)

func gjL(n uint64) Limit { return Limit{Bps: f.Bytes(n)} }

func gjScope(dir f.Direction) f.Scope {
	return f.Scope{Key: f.Key{Chain: "chain-1", Direction: dir}, Real: "real-1"}
}

func gjConfig(dir f.Direction) f.DirectionConfig {
	return f.DirectionConfig{Scope: gjScope(dir), CapacityBps: f.Bytes(1000), Bindings: []f.Binding{
		{Alias: gjAV, Subscription: "sub-a"},
		{Alias: gjAW, Subscription: "sub-a"},
		{Alias: gjAX, Subscription: "sub-a"},
		{Alias: gjBV, Subscription: "sub-b"},
		{Alias: gjBW, Subscription: "sub-b"},
		{Alias: gjTech, Technical: true},
	}}
}

func gjCells(l ...Limit) []Cell {
	out := make([]Cell, len(gjKeys))
	for i, k := range gjKeys {
		out[i] = Cell{Key: k, Limit: l[i]}
	}
	return out
}

func gjInitial() []Cell { return gjCells(gjU, gjU, gjU, gjU, gjU) }

func gjLimitEq(a, b Limit) bool { return a.Unshaped == b.Unshaped && a.Bps.Cmp(b.Bps) == 0 }

func gjCellsEq(a, b []Cell) bool {
	return slices.EqualFunc(a, b, func(x, y Cell) bool { return x.Key == y.Key && gjLimitEq(x.Limit, y.Limit) })
}

func gjCmdEq(a, b Command) bool {
	return a.Scope == b.Scope && a.Generation == b.Generation && a.EndNS == b.EndNS && a.Key == b.Key &&
		gjLimitEq(a.Before, b.Before) && gjLimitEq(a.After, b.After)
}

func gjWant(dir f.Direction, tick uint64, idx int, before, after Limit) Command {
	return Command{Scope: gjScope(dir), Generation: "gen-1", EndNS: tick * gjTick, Key: gjKeys[idx], Before: before, After: after}
}

func gjCheckCmds(t *testing.T, got, want []Command) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("commands = %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if !gjCmdEq(got[i], want[i]) {
			t.Fatalf("command %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func gjReduces(cmd Command) bool {
	return !cmd.After.Unshaped && (cmd.Before.Unshaped || cmd.After.Bps.Cmp(cmd.Before.Bps) < 0)
}

func gjOrdered(t *testing.T, cmds []Command) {
	t.Helper()
	// Ordering is enforced within each tick (EndNS); the phase resets for every new tick.
	increased := false
	var last uint64
	for i, cmd := range cmds {
		if i > 0 && cmd.EndNS < last {
			t.Fatalf("EndNS went backwards: %+v", cmds)
		}
		if i == 0 || cmd.EndNS > last {
			increased = false
			last = cmd.EndNS
		}
		if gjReduces(cmd) && increased {
			t.Fatalf("reduction after increase within tick %d: %+v", cmd.EndNS/gjTick, cmds)
		}
		if !gjReduces(cmd) {
			increased = true
		}
	}
}

// gjExec is a recorded in-memory executor; hooks may override each call.
type gjExec struct {
	mu        sync.Mutex
	applied   []Command
	inspected []Command
	apply     func(n int, cmd Command) (Evidence, error)
	inspect   func(n int, cmd Command) (Evidence, error)
}

func gjOK(cmd Command) Evidence {
	return Evidence{Command: cmd, State: c.Confirmed, EffectiveNS: cmd.EndNS}
}

func (e *gjExec) Apply(_ context.Context, cmd Command) (Evidence, error) {
	e.mu.Lock()
	e.applied = append(e.applied, cmd)
	n, hook := len(e.applied), e.apply
	e.mu.Unlock()
	if hook != nil {
		return hook(n, cmd)
	}
	return gjOK(cmd), nil
}

func (e *gjExec) Inspect(_ context.Context, cmd Command) (Evidence, error) {
	e.mu.Lock()
	e.inspected = append(e.inspected, cmd)
	n, hook := len(e.inspected), e.inspect
	e.mu.Unlock()
	if hook != nil {
		return hook(n, cmd)
	}
	return gjOK(cmd), nil
}

func (e *gjExec) applies() []Command {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.applied)
}

func (e *gjExec) inspects() []Command {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.inspected)
}

type gjRow struct {
	alias             f.Alias
	offered, achieved uint64
}

func gjObs(dir f.Direction, tick uint64, rows ...gjRow) *c.Observation {
	iv := c.Interval{Scope: gjScope(dir), StartNS: (tick - 1) * gjTick, EndNS: tick * gjTick}
	o := &c.Observation{Interval: iv, Complete: true, Expected: []c.Flow{}, Reads: []c.FlowRead{}}
	rows = append(rows, gjRow{gjTech, 100, 100})
	for _, r := range rows {
		fl := c.Flow{ID: "flow-" + r.alias.Name, Alias: r.alias}
		o.Expected = append(o.Expected, fl)
		// Blocked attempts are counted as offered bytes; achieved is link-limited.
		o.Reads = append(o.Reads, c.FlowRead{Flow: fl, Interval: iv, OfferedB: r.offered, AchievedB: r.achieved})
	}
	return o
}

// gjHigh saturates the link: two equal users, user a on protocol a.
func gjHigh(dir f.Direction, tick uint64, a f.Alias) *c.Observation {
	return gjObs(dir, tick, gjRow{a, 800, 450}, gjRow{gjBV, 800, 450})
}

func gjLow(dir f.Direction, tick uint64, a f.Alias) *c.Observation {
	return gjObs(dir, tick, gjRow{a, 100, 100}, gjRow{gjBV, 100, 100})
}

func gjNew(t *testing.T, dir f.Direction, ex Executor) *Governor {
	t.Helper()
	g, err := New(gjConfig(dir), "gen-1", gjInitial(), ex)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return g
}

func gjStep(t *testing.T, g *Governor, tick uint64, obs *c.Observation, state State, wantErr error) Result {
	t.Helper()
	r, err := g.Tick(gjCtx, tick*gjTick, obs)
	if !errors.Is(err, wantErr) || (wantErr == nil) != (err == nil) {
		t.Fatalf("tick %d err = %v, want %v", tick, err, wantErr)
	}
	if r.Execution.State != state {
		t.Fatalf("tick %d state = %q, want %q", tick, r.Execution.State, state)
	}
	if r.Observation.Application.State != c.NotAttempted {
		t.Fatalf("tick %d collector application = %q, want not_attempted", tick, r.Observation.Application.State)
	}
	return r
}

// gjWarm drives ticks 1..6: warming holds the baseline, first Ready unshaped is unchanged.
func gjWarm(t *testing.T, g *Governor, dir f.Direction, ex *gjExec) {
	t.Helper()
	for tick := uint64(1); tick <= 6; tick++ {
		if tick < 5 {
			r := gjStep(t, g, tick, gjHigh(dir, tick, gjAV), Held, nil)
			if !r.Observation.Accepted || r.Observation.Decision.Reason != f.WarmingWindow {
				t.Fatalf("tick %d not warming: %+v", tick, r.Observation)
			}
			if !gjCellsEq(r.Execution.Effective, gjInitial()) {
				t.Fatalf("tick %d effective changed: %+v", tick, r.Execution.Effective)
			}
			continue
		}
		r := gjStep(t, g, tick, gjHigh(dir, tick, gjAV), Unchanged, nil)
		if r.Observation.Decision.Health != f.Ready || r.Observation.Decision.Policy.Mode != f.Unshaped {
			t.Fatalf("tick %d decision = %+v", tick, r.Observation.Decision)
		}
	}
	if n := len(ex.applies()); n != 0 {
		t.Fatalf("writes before shaping = %d", n)
	}
}

func gjRate(t *testing.T, p *f.Policy, sub string) f.Amount {
	t.Helper()
	for _, r := range p.Rates {
		if r.Subscription == sub {
			return r.BytesPerSecond
		}
	}
	t.Fatalf("no rate for %s in %+v", sub, p.Rates)
	return f.Amount{}
}

func TestGovernorJourneySeven(t *testing.T) {
	ex := &gjExec{}
	g := gjNew(t, f.Down, ex)
	gjWarm(t, g, f.Down, ex)

	r := gjStep(t, g, 7, gjHigh(f.Down, 7, gjAV), Applied, nil)
	p := r.Observation.Decision.Policy
	if p == nil || p.Mode != f.Shaped || p.BudgetBps.Cmp(f.Bytes(900)) != 0 {
		t.Fatalf("policy = %+v", p)
	}
	// All five cells leave the unshaped baseline, in canonical order; idle protocols are hard zero.
	gjCheckCmds(t, ex.applies(), []Command{
		gjWant(f.Down, 7, 0, gjU, gjL(0)),
		gjWant(f.Down, 7, 1, gjU, gjL(450)),
		gjWant(f.Down, 7, 2, gjU, gjL(0)),
		gjWant(f.Down, 7, 3, gjU, gjL(450)),
		gjWant(f.Down, 7, 4, gjU, gjL(0)),
	})
	want := gjCells(gjL(0), gjL(450), gjL(0), gjL(450), gjL(0))
	if !gjCellsEq(r.Execution.Effective, want) || !gjCellsEq(r.Execution.Desired, want) || r.Execution.Pending != nil {
		t.Fatalf("execution = %+v", r.Execution)
	}
	// Exact sum equals the scheduler budget; the three aliases of sub-a do not triple its share.
	var total, subA uint64
	for _, cell := range r.Execution.Effective {
		n, ok := cell.Limit.Bps.Uint64()
		if !ok {
			t.Fatalf("cell %+v limit does not fit uint64", cell)
		}
		total += n
		if cell.Key.Subscription == "sub-a" {
			subA += n
		}
	}
	sum, a := f.Bytes(total), f.Bytes(subA)
	if sum.Cmp(p.BudgetBps) != 0 || a.Cmp(gjRate(t, p, "sub-a")) != 0 {
		t.Fatalf("sum=%s sub-a=%s budget=%s", sum, a, p.BudgetBps)
	}

	// Same traffic next tick: nothing to write.
	gjStep(t, g, 8, gjHigh(f.Down, 8, gjAV), Unchanged, nil)
	if len(ex.applies()) != 5 {
		t.Fatalf("unexpected writes: %d", len(ex.applies()))
	}
}

func TestGovernorProtocolShift(t *testing.T) {
	ex := &gjExec{}
	g := gjNew(t, f.Down, ex)
	gjWarm(t, g, f.Down, ex)
	r7 := gjStep(t, g, 7, gjHigh(f.Down, 7, gjAV), Applied, nil)
	before := len(ex.applies())

	// Tick 8: sub-a moves VLESS -> WG at 50/50; the aggregate policy is identical but cells move.
	r := gjStep(t, g, 8, gjHigh(f.Down, 8, gjAW), Applied, nil)
	p7, p8 := r7.Observation.Decision.Policy, r.Observation.Decision.Policy
	if p8 == nil || p8.Mode != f.Shaped || len(p8.Rates) != 2 || p8.BudgetBps.Cmp(p7.BudgetBps) != 0 ||
		gjRate(t, p8, "sub-a").Cmp(gjRate(t, p7, "sub-a")) != 0 || gjRate(t, p8, "sub-b").Cmp(f.Bytes(450)) != 0 {
		t.Fatalf("aggregate changed: %+v vs %+v", p8, p7)
	}
	gjCheckCmds(t, ex.applies()[before:], []Command{
		gjWant(f.Down, 8, 1, gjL(450), gjL(0)), // reduction first
		gjWant(f.Down, 8, 2, gjL(0), gjL(450)), // then increase
	})
	if want := gjCells(gjL(0), gjL(0), gjL(450), gjL(450), gjL(0)); !gjCellsEq(r.Execution.Effective, want) {
		t.Fatalf("effective = %+v", r.Execution.Effective)
	}

	// Tick 9: WG -> AWG; the reduction (WG) precedes the lower-ordered increase (AWG).
	before = len(ex.applies())
	r = gjStep(t, g, 9, gjHigh(f.Down, 9, gjAX), Applied, nil)
	gjCheckCmds(t, ex.applies()[before:], []Command{
		gjWant(f.Down, 9, 2, gjL(450), gjL(0)),
		gjWant(f.Down, 9, 0, gjL(0), gjL(450)),
	})
	if want := gjCells(gjL(450), gjL(0), gjL(0), gjL(450), gjL(0)); !gjCellsEq(r.Execution.Effective, want) {
		t.Fatalf("effective = %+v", r.Execution.Effective)
	}
	gjOrdered(t, ex.applies())
}

// Capacity 100, two users at exactly 50 each; user a moves VLESS -> WG at the same 50/50 aggregate.
func TestGovernorProtocolShiftSmallCapacity(t *testing.T) {
	cfg := gjConfig(f.Down)
	cfg.CapacityBps = f.Bytes(100)
	cfg.Bindings = cfg.Bindings[:5] // no technical alias: the whole capacity is shareable
	ex := &gjExec{}
	g, err := New(cfg, "gen-1", gjInitial(), ex)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	obs := func(tick uint64, a f.Alias) *c.Observation {
		o := gjObs(f.Down, tick, gjRow{a, 80, 50}, gjRow{gjBV, 80, 50})
		o.Expected, o.Reads = o.Expected[:2], o.Reads[:2] // drop the technical row
		return o
	}
	for tick := uint64(1); tick <= 6; tick++ {
		state := Held
		if tick >= 5 {
			state = Unchanged
		}
		gjStep(t, g, tick, obs(tick, gjAV), state, nil)
	}
	gjStep(t, g, 7, obs(7, gjAV), Applied, nil)
	before := len(ex.applies())

	r := gjStep(t, g, 8, obs(8, gjAW), Applied, nil)
	p := r.Observation.Decision.Policy
	if p == nil || len(p.Rates) != 2 || gjRate(t, p, "sub-a").Cmp(f.Bytes(50)) != 0 || gjRate(t, p, "sub-b").Cmp(f.Bytes(50)) != 0 {
		t.Fatalf("policy = %+v", p)
	}
	gjCheckCmds(t, ex.applies()[before:], []Command{
		gjWant(f.Down, 8, 1, gjL(50), gjL(0)),
		gjWant(f.Down, 8, 2, gjL(0), gjL(50)),
	})
	if want := gjCells(gjL(0), gjL(0), gjL(50), gjL(50), gjL(0)); !gjCellsEq(r.Execution.Effective, want) {
		t.Fatalf("effective = %+v", r.Execution.Effective)
	}
	gjOrdered(t, ex.applies())
}

func TestGovernorJourneyIncompleteHold(t *testing.T) {
	ex := &gjExec{}
	g := gjNew(t, f.Down, ex)
	gjWarm(t, g, f.Down, ex)
	r7 := gjStep(t, g, 7, gjHigh(f.Down, 7, gjAV), Applied, nil)

	bad := gjHigh(f.Down, 8, gjAW)
	bad.Complete = false
	r := gjStep(t, g, 8, bad, Held, nil)
	if r.Observation.Accepted || r.Observation.ObservationErr == nil {
		t.Fatalf("incomplete window accepted: %+v", r.Observation)
	}
	if !gjCellsEq(r.Execution.Effective, r7.Execution.Effective) || len(ex.applies()) != 5 {
		t.Fatalf("incomplete tick wrote: %+v", r.Execution)
	}
	for tick := uint64(9); tick <= 12; tick++ {
		r = gjStep(t, g, tick, gjHigh(f.Down, tick, gjAW), Held, nil)
		if !gjCellsEq(r.Execution.Effective, r7.Execution.Effective) {
			t.Fatalf("tick %d effective moved: %+v", tick, r.Execution.Effective)
		}
	}
	if len(ex.applies()) != 5 {
		t.Fatalf("warming wrote: %d", len(ex.applies()))
	}
	gjStep(t, g, 13, gjHigh(f.Down, 13, gjAW), Applied, nil)
	if len(ex.applies()) != 7 {
		t.Fatalf("writes after recovery = %d, want 7", len(ex.applies()))
	}
}

func TestGovernorJourneyScopeSeparation(t *testing.T) {
	ex := &gjExec{}
	down, up := gjNew(t, f.Down, ex), gjNew(t, f.Up, ex)
	for tick := uint64(1); tick <= 7; tick++ {
		for _, p := range []struct {
			g   *Governor
			dir f.Direction
		}{{down, f.Down}, {up, f.Up}} {
			if _, err := p.g.Tick(gjCtx, tick*gjTick, gjHigh(p.dir, tick, gjAV)); err != nil {
				t.Fatalf("tick %d %s: %v", tick, p.dir, err)
			}
		}
	}
	var nd, nu int
	for _, cmd := range ex.applies() {
		switch cmd.Scope {
		case gjScope(f.Down):
			nd++
		case gjScope(f.Up):
			nu++
		default:
			t.Fatalf("foreign scope: %+v", cmd)
		}
		if cmd.Generation != "gen-1" || cmd.EndNS != 7*gjTick {
			t.Fatalf("command = %+v", cmd)
		}
	}
	if nd != 5 || nu != 5 {
		t.Fatalf("down=%d up=%d, want 5/5", nd, nu)
	}
	// A frame from the other scope is invalid telemetry: hold, never write.
	r := gjStep(t, down, 8, gjHigh(f.Up, 8, gjAV), Held, nil)
	if r.Observation.Accepted || len(ex.applies()) != 10 {
		t.Fatalf("foreign frame: %+v writes=%d", r.Observation, len(ex.applies()))
	}
}

func TestGovernorJourneyLowDemandExit(t *testing.T) {
	ex := &gjExec{}
	g := gjNew(t, f.Down, ex)
	gjWarm(t, g, f.Down, ex)
	gjStep(t, g, 7, gjHigh(f.Down, 7, gjAV), Applied, nil)

	// Low demand is satisfied below its equal share: both users fall to their demand.
	r := gjStep(t, g, 8, gjLow(f.Down, 8, gjAV), Applied, nil)
	if want := gjCells(gjL(0), gjL(100), gjL(0), gjL(100), gjL(0)); !gjCellsEq(r.Execution.Effective, want) {
		t.Fatalf("effective = %+v", r.Execution.Effective)
	}
	for tick := uint64(9); tick <= 14; tick++ {
		r = gjStep(t, g, tick, gjLow(f.Down, tick, gjAV), Unchanged, nil)
		if r.Observation.Decision.Policy.Mode != f.Shaped {
			t.Fatalf("tick %d left shaped early", tick)
		}
	}
	if len(ex.applies()) != 7 {
		t.Fatalf("writes before exit = %d", len(ex.applies()))
	}
	r = gjStep(t, g, 15, gjLow(f.Down, 15, gjAV), Applied, nil)
	if r.Observation.Decision.Policy.Mode != f.Unshaped {
		t.Fatalf("policy = %+v", r.Observation.Decision.Policy)
	}
	exit := ex.applies()[7:]
	if len(exit) != 5 {
		t.Fatalf("exit commands = %d", len(exit))
	}
	for _, cmd := range exit {
		if !cmd.After.Unshaped || cmd.Before.Unshaped {
			t.Fatalf("exit command = %+v", cmd)
		}
	}
	if !gjCellsEq(r.Execution.Effective, gjInitial()) {
		t.Fatalf("effective = %+v", r.Execution.Effective)
	}
}

func TestGovernorJourneyRejection(t *testing.T) {
	ex := &gjExec{}
	ex.apply = func(n int, cmd Command) (Evidence, error) {
		if n == 1 {
			return Evidence{Command: cmd, State: c.Rejected}, nil
		}
		return gjOK(cmd), nil
	}
	g := gjNew(t, f.Down, ex)
	gjWarm(t, g, f.Down, ex)

	// Definite synchronous rejection of the first command: nothing confirmed this tick, so Refused.
	r := gjStep(t, g, 7, gjHigh(f.Down, 7, gjAV), Refused, ErrRefused)
	if r.Execution.Pending != nil || len(ex.applies()) != 1 || !gjCellsEq(r.Execution.Effective, gjInitial()) {
		t.Fatalf("rejection: %+v writes=%d", r.Execution, len(ex.applies()))
	}
	if rr, err := g.Resolve(gjCtx); err != nil || rr.State != Held || len(ex.inspects()) != 0 {
		t.Fatalf("resolve after rejection = %+v, %v", rr, err)
	}
	// No automatic replay: the next Ready tick recomputes from known state.
	r = gjStep(t, g, 8, gjHigh(f.Down, 8, gjAV), Applied, nil)
	cmds := ex.applies()
	if len(cmds) != 6 || !gjCmdEq(cmds[1], gjWant(f.Down, 8, 0, gjU, gjL(0))) {
		t.Fatalf("commands = %+v", cmds)
	}
	if want := gjCells(gjL(0), gjL(450), gjL(0), gjL(450), gjL(0)); !gjCellsEq(r.Execution.Effective, want) {
		t.Fatalf("effective = %+v", r.Execution.Effective)
	}
}

// A definite rejection after earlier commands were confirmed this tick is Partial, still ErrRefused.
func TestGovernorJourneyRejectionPartial(t *testing.T) {
	ex := &gjExec{}
	ex.apply = func(n int, cmd Command) (Evidence, error) {
		if n == 3 {
			return Evidence{Command: cmd, State: c.Rejected}, nil
		}
		return gjOK(cmd), nil
	}
	g := gjNew(t, f.Down, ex)
	gjWarm(t, g, f.Down, ex)

	r := gjStep(t, g, 7, gjHigh(f.Down, 7, gjAV), Partial, ErrRefused)
	if r.Execution.Pending != nil || len(ex.applies()) != 3 {
		t.Fatalf("partial rejection: %+v writes=%d", r.Execution, len(ex.applies()))
	}
	if want := gjCells(gjL(0), gjL(450), gjU, gjU, gjU); !gjCellsEq(r.Execution.Effective, want) {
		t.Fatalf("effective = %+v", r.Execution.Effective)
	}
	if len(ex.inspects()) != 0 {
		t.Fatalf("inspected after definite rejection: %d", len(ex.inspects()))
	}
}

// A genuine nil observation is a missing frame: hold, keep caps, then recover via a fresh window.
func TestGovernorJourneyNilObservation(t *testing.T) {
	ex := &gjExec{}
	g := gjNew(t, f.Down, ex)
	gjWarm(t, g, f.Down, ex)
	r7 := gjStep(t, g, 7, gjHigh(f.Down, 7, gjAV), Applied, nil)
	shaped := gjCells(gjL(0), gjL(450), gjL(0), gjL(450), gjL(0))
	if len(ex.applies()) != 5 || !gjCellsEq(r7.Execution.Effective, shaped) {
		t.Fatalf("tick 7: %+v writes=%d", r7.Execution, len(ex.applies()))
	}
	noRelease := func(tick uint64, r Result) {
		t.Helper()
		if !gjCellsEq(r.Execution.Effective, shaped) {
			t.Fatalf("tick %d effective moved: %+v", tick, r.Execution.Effective)
		}
		for _, cell := range r.Execution.Effective {
			if cell.Limit.Unshaped {
				t.Fatalf("tick %d released cap: %+v", tick, cell)
			}
		}
		if len(ex.applies()) != 5 || len(ex.inspects()) != 0 {
			t.Fatalf("tick %d calls: applies=%d inspects=%d", tick, len(ex.applies()), len(ex.inspects()))
		}
	}

	var nilObs *c.Observation
	r := gjStep(t, g, 8, nilObs, Held, nil)
	if r.Observation.Accepted || r.Observation.Decision.Reason != f.MissingFrame {
		t.Fatalf("nil observation: %+v", r.Observation)
	}
	noRelease(8, r)

	// The fault discards the window: four warming ticks hold, then the fifth is Ready.
	for tick := uint64(9); tick <= 12; tick++ {
		r = gjStep(t, g, tick, gjHigh(f.Down, tick, gjAW), Held, nil)
		if !r.Observation.Accepted || r.Observation.Decision.Reason != f.WarmingWindow {
			t.Fatalf("tick %d not warming: %+v", tick, r.Observation)
		}
		noRelease(tick, r)
	}

	r = gjStep(t, g, 13, gjHigh(f.Down, 13, gjAW), Applied, nil)
	cmds := ex.applies()
	if len(cmds) != 7 {
		t.Fatalf("writes after recovery = %d, want 7", len(cmds))
	}
	gjCheckCmds(t, cmds[5:], []Command{
		gjWant(f.Down, 13, 1, gjL(450), gjL(0)),
		gjWant(f.Down, 13, 2, gjL(0), gjL(450)),
	})
	if want := gjCells(gjL(0), gjL(0), gjL(450), gjL(450), gjL(0)); !gjCellsEq(r.Execution.Effective, want) {
		t.Fatalf("effective = %+v", r.Execution.Effective)
	}
	gjOrdered(t, cmds)
}

// gjPending leaves tick 7 with a lost reply for the first command.
func gjPending(t *testing.T) (*Governor, *gjExec, Command) {
	t.Helper()
	ex := &gjExec{}
	ex.apply = func(n int, cmd Command) (Evidence, error) {
		if n == 1 {
			return Evidence{}, errors.New("backend secret detail")
		}
		return gjOK(cmd), nil
	}
	g := gjNew(t, f.Down, ex)
	gjWarm(t, g, f.Down, ex)
	_, err := g.Tick(gjCtx, 7*gjTick, gjHigh(f.Down, 7, gjAV))
	if !errors.Is(err, ErrUnverified) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err = %v", err)
	}
	cmds := ex.applies()
	if len(cmds) != 1 {
		t.Fatalf("writes = %d", len(cmds))
	}
	return g, ex, cmds[0]
}

func TestGovernorJourneyPendingResume(t *testing.T) {
	g, ex, first := gjPending(t)
	if !gjCmdEq(first, gjWant(f.Down, 7, 0, gjU, gjL(0))) {
		t.Fatalf("first = %+v", first)
	}

	// Ready while pending: no calls, latest desired recorded.
	r := gjStep(t, g, 8, gjHigh(f.Down, 8, gjAV), Pending, ErrUnverified)
	if len(ex.applies()) != 1 || r.Execution.Pending == nil || !gjCmdEq(*r.Execution.Pending, first) ||
		len(r.Execution.Desired) != 5 || !gjCellsEq(r.Execution.Effective, gjInitial()) {
		t.Fatalf("pending tick: %+v", r.Execution)
	}

	// Ambiguous inspect keeps the fence; it never writes.
	ex.inspect = func(n int, cmd Command) (Evidence, error) {
		if n == 1 {
			return Evidence{Command: cmd, State: c.Unknown}, nil
		}
		return gjOK(cmd), nil
	}
	st, err := g.Resolve(gjCtx)
	if !errors.Is(err, ErrUnverified) || st.State != Pending || st.Pending == nil {
		t.Fatalf("resolve unknown = %+v, %v", st, err)
	}
	st, err = g.Resolve(gjCtx)
	if err != nil || st.State != Reconciled || st.Pending != nil {
		t.Fatalf("resolve = %+v, %v", st, err)
	}
	if want := gjCells(gjL(0), gjU, gjU, gjU, gjU); !gjCellsEq(st.Effective, want) {
		t.Fatalf("effective = %+v", st.Effective)
	}
	ins := ex.inspects()
	if len(ins) != 2 || !gjCmdEq(ins[0], first) || !gjCmdEq(ins[1], first) || len(ex.applies()) != 1 {
		t.Fatalf("inspects=%+v applies=%d", ins, len(ex.applies()))
	}

	// Next Ready tick resumes from actual state: the four remaining cells.
	r = gjStep(t, g, 9, gjHigh(f.Down, 9, gjAV), Applied, nil)
	cmds := ex.applies()
	if len(cmds) != 5 || !gjCmdEq(cmds[1], gjWant(f.Down, 9, 1, gjU, gjL(450))) {
		t.Fatalf("commands = %+v", cmds)
	}
	if want := gjCells(gjL(0), gjL(450), gjL(0), gjL(450), gjL(0)); !gjCellsEq(r.Execution.Effective, want) {
		t.Fatalf("effective = %+v", r.Execution.Effective)
	}
}

func TestGovernorJourneyPendingNonready(t *testing.T) {
	g, ex, _ := gjPending(t)
	bad := gjHigh(f.Down, 8, gjAV)
	bad.Complete = false
	r := gjStep(t, g, 8, bad, Pending, nil)
	if r.Execution.Pending == nil || len(ex.applies()) != 1 {
		t.Fatalf("execution = %+v", r.Execution)
	}
	// Valid telemetry keeps being accepted while writes are frozen.
	r = gjStep(t, g, 9, gjHigh(f.Down, 9, gjAV), Pending, nil)
	if !r.Observation.Accepted || len(ex.applies()) != 1 {
		t.Fatalf("frozen tick: %+v", r.Observation)
	}
	st, err := g.Resolve(gjCtx)
	if err != nil || st.State != Reconciled {
		t.Fatalf("resolve = %+v, %v", st, err)
	}
	gjStep(t, g, 10, gjHigh(f.Down, 10, gjAV), Held, nil)
}

func TestGovernorJourneyBusy(t *testing.T) {
	var g *Governor
	entered, release := make(chan struct{}), make(chan struct{})
	var reR Result
	var reS Status
	var reE1, reE2 error
	ex := &gjExec{}
	ex.apply = func(n int, cmd Command) (Evidence, error) {
		if n == 1 {
			reR, reE1 = g.Tick(gjCtx, 8*gjTick, gjHigh(f.Down, 8, gjAV))
			reS, reE2 = g.Resolve(gjCtx)
			close(entered)
			<-release
		}
		return gjOK(cmd), nil
	}
	g = gjNew(t, f.Down, ex)
	gjWarm(t, g, f.Down, ex)

	type out struct {
		r   Result
		err error
	}
	done := make(chan out, 1)
	go func() {
		r, err := g.Tick(gjCtx, 7*gjTick, gjHigh(f.Down, 7, gjAV))
		done <- out{r, err}
	}()
	<-entered
	cr, cerr := g.Tick(gjCtx, 8*gjTick, gjHigh(f.Down, 8, gjAV))
	cs, serr := g.Resolve(gjCtx)
	close(release)
	o := <-done

	for _, e := range []error{reE1, reE2, cerr, serr} {
		if !errors.Is(e, ErrBusy) {
			t.Fatalf("err = %v, want ErrBusy", e)
		}
	}
	if !reflect.DeepEqual(reR, Result{}) || !reflect.DeepEqual(cr, Result{}) ||
		!reflect.DeepEqual(reS, Status{}) || !reflect.DeepEqual(cs, Status{}) {
		t.Fatal("busy calls returned data")
	}
	if o.err != nil || o.r.Execution.State != Applied || len(ex.applies()) != 5 || len(ex.inspects()) != 0 {
		t.Fatalf("tick 7 = %+v, %v", o.r.Execution, o.err)
	}
	// Busy attempts consumed nothing: tick 8 is still the next scheduled frame.
	r := gjStep(t, g, 8, gjHigh(f.Down, 8, gjAV), Unchanged, nil)
	if r.Observation.Decision.Health != f.Ready {
		t.Fatalf("tick 8 decision = %+v", r.Observation.Decision)
	}
}

func TestGovernorJourneyInvalidAPI(t *testing.T) {
	ex := &gjExec{}
	g := gjNew(t, f.Down, ex)
	canceled, cancel := context.WithCancel(gjCtx)
	cancel()
	var nilCtx context.Context
	var nilGov *Governor
	var zero Governor
	obs := gjHigh(f.Down, 1, gjAV)

	for name, tc := range map[string]struct {
		g   *Governor
		ctx context.Context
	}{
		"nil ctx": {g, nilCtx}, "canceled": {g, canceled}, "nil receiver": {nilGov, gjCtx}, "zero": {&zero, gjCtx},
	} {
		r, err := tc.g.Tick(tc.ctx, gjTick, obs)
		if !errors.Is(err, ErrInvalid) || !reflect.DeepEqual(r, Result{}) {
			t.Fatalf("%s Tick = %+v, %v", name, r, err)
		}
		s, err := tc.g.Resolve(tc.ctx)
		if !errors.Is(err, ErrInvalid) || !reflect.DeepEqual(s, Status{}) {
			t.Fatalf("%s Resolve = %+v, %v", name, s, err)
		}
	}
	if len(ex.applies())+len(ex.inspects()) != 0 {
		t.Fatal("callbacks on invalid call")
	}
	// Invalid calls consumed nothing: tick 1 is still accepted.
	gjStep(t, g, 1, obs, Held, nil)
}

func TestGovernorJourneyConstructor(t *testing.T) {
	var typedNil *gjExec
	noUsers := f.DirectionConfig{Scope: gjScope(f.Down), CapacityBps: f.Bytes(1000),
		Bindings: []f.Binding{{Alias: gjTech, Technical: true}}}
	badCap := gjConfig(f.Down)
	badCap.CapacityBps = f.Bytes(0)
	badDir := gjConfig("sideways")
	dupAlias := gjConfig(f.Down)
	dupAlias.Bindings = append(dupAlias.Bindings, dupAlias.Bindings[0])
	withBps := gjInitial()
	withBps[2].Limit = Limit{Unshaped: true, Bps: f.Bytes(5)}
	swapped := gjInitial()
	swapped[0], swapped[1] = swapped[1], swapped[0]
	dup := gjInitial()
	dup[1] = dup[0]
	renamed := gjInitial()
	renamed[4].Key.Subscription = "sub-z"
	extra := append(gjInitial(), Cell{Key: Key{Subscription: "sub-b", Protocol: f.AWG}, Limit: gjU})

	cases := map[string]struct {
		cfg  f.DirectionConfig
		gen  string
		init []Cell
		ex   Executor
	}{
		"blank":        {gjConfig(f.Down), "", gjInitial(), &gjExec{}},
		"spaces":       {gjConfig(f.Down), "  \t", gjInitial(), &gjExec{}},
		"nil executor": {gjConfig(f.Down), "g", gjInitial(), nil},
		"typed nil":    {gjConfig(f.Down), "g", gjInitial(), typedNil},
		"no users":     {noUsers, "g", nil, &gjExec{}},
		"zero cap":     {badCap, "g", gjInitial(), &gjExec{}},
		"bad dir":      {badDir, "g", gjInitial(), &gjExec{}},
		"dup alias":    {dupAlias, "g", gjInitial(), &gjExec{}},
		"no initial":   {gjConfig(f.Down), "g", nil, &gjExec{}},
		"missing":      {gjConfig(f.Down), "g", gjInitial()[:4], &gjExec{}},
		"extra":        {gjConfig(f.Down), "g", extra, &gjExec{}},
		"swapped":      {gjConfig(f.Down), "g", swapped, &gjExec{}},
		"duplicate":    {gjConfig(f.Down), "g", dup, &gjExec{}},
		"renamed":      {gjConfig(f.Down), "g", renamed, &gjExec{}},
		"unshaped bps": {gjConfig(f.Down), "g", withBps, &gjExec{}},
	}
	for name, tc := range cases {
		g, err := New(tc.cfg, tc.gen, tc.init, tc.ex)
		if err == nil || g != nil {
			t.Fatalf("%s: accepted (%v)", name, err)
		}
		if e, ok := tc.ex.(*gjExec); ok && e != nil && len(e.applies())+len(e.inspects()) != 0 {
			t.Fatalf("%s: callbacks during New", name)
		}
	}
	finite := gjCells(gjL(0), gjL(450), gjL(0), gjL(450), gjL(0))
	if g, err := New(gjConfig(f.Down), "g", finite, &gjExec{}); err != nil || g == nil {
		t.Fatalf("finite baseline rejected: %v", err)
	}
}

func TestGovernorJourneyNoAliasing(t *testing.T) {
	ex := &gjExec{}
	init := gjInitial()
	g, err := New(gjConfig(f.Down), "gen-1", init, ex)
	if err != nil {
		t.Fatal(err)
	}
	init[1].Limit = gjL(1)
	init[1].Key.Subscription = "zzz"
	gjWarm(t, g, f.Down, ex)

	r := gjStep(t, g, 7, gjHigh(f.Down, 7, gjAV), Applied, nil)
	if !gjCmdEq(ex.applies()[1], gjWant(f.Down, 7, 1, gjU, gjL(450))) {
		t.Fatalf("caller baseline leaked: %+v", ex.applies()[1])
	}
	want := gjCells(gjL(0), gjL(450), gjL(0), gjL(450), gjL(0))
	for i := range r.Execution.Effective {
		r.Execution.Effective[i].Limit = gjU
		r.Execution.Desired[i].Limit = gjL(7)
	}
	st, err := g.Resolve(gjCtx)
	if err != nil || st.State != Held || !gjCellsEq(st.Effective, want) || !gjCellsEq(st.Desired, want) {
		t.Fatalf("status = %+v, %v", st, err)
	}
	st.Effective[0].Limit = gjL(9)
	st2, _ := g.Resolve(gjCtx)
	if !gjCellsEq(st2.Effective, want) {
		t.Fatalf("status aliased: %+v", st2.Effective)
	}
	r2 := gjStep(t, g, 8, gjHigh(f.Down, 8, gjAV), Unchanged, nil)
	if !gjCellsEq(r2.Execution.Effective, want) {
		t.Fatalf("tick result aliased: %+v", r2.Execution.Effective)
	}
}
