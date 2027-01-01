package governor

import (
	"errors"
	"fmt"
	"math"
	"testing"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	c "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/collector"
)

type gpRead struct {
	proto       f.Protocol
	name        string
	off, back   uint64
	achieved    uint64
	hasAchieved bool
}

func gpA(p f.Protocol, n string) f.Alias { return f.Alias{Protocol: p, Name: n} }

func gpScope() f.Scope {
	return f.Scope{Key: f.Key{Chain: "chain", Direction: f.Down}, Real: "real"}
}

// gpCfg has deliberately scrambled bindings, several aliases per protocol and
// one technical alias.
func gpCfg() f.DirectionConfig {
	return f.DirectionConfig{Scope: gpScope(), CapacityBps: f.Bytes(1000), Bindings: []f.Binding{
		{Alias: gpA(f.WG, "bw"), Subscription: "b"},
		{Alias: gpA(f.VLESS, "a2"), Subscription: "a"},
		{Alias: gpA(f.WG, "aw"), Subscription: "a"},
		{Alias: gpA(f.VLESS, "tech"), Technical: true},
		{Alias: gpA(f.AWG, "aa"), Subscription: "a"},
		{Alias: gpA(f.VLESS, "a1"), Subscription: "a"},
		{Alias: gpA(f.VLESS, "bv"), Subscription: "b"},
	}}
}

func gpObs(cfg f.DirectionConfig, reads ...gpRead) *c.Observation {
	iv := c.Interval{Scope: cfg.Scope, StartNS: f.TickNS, EndNS: 2 * f.TickNS}
	o := &c.Observation{Interval: iv, Complete: true, Expected: []c.Flow{}, Reads: []c.FlowRead{}}
	for i, r := range reads {
		fl := c.Flow{ID: fmt.Sprintf("flow-%d", i), Alias: gpA(r.proto, r.name)}
		ach := r.achieved
		o.Expected = append(o.Expected, fl)
		o.Reads = append(o.Reads, c.FlowRead{Flow: fl, Interval: iv, OfferedB: r.off,
			OpeningBacklogB: r.back, AchievedB: ach})
	}
	return o
}

func gpPol(budget f.Amount, rates ...f.Rate) f.Policy {
	return f.Policy{Mode: f.Shaped, BudgetBps: budget, Rates: rates}
}

func gpRate(sub string, bps uint64) f.Rate {
	return f.Rate{Subscription: sub, BytesPerSecond: f.Bytes(bps)}
}

func gpC(sub string, p f.Protocol, bps uint64) Cell {
	return Cell{Key: Key{Subscription: sub, Protocol: p}, Limit: Limit{Bps: f.Bytes(bps)}}
}

func gpU(sub string, p f.Protocol) Cell {
	return Cell{Key: Key{Subscription: sub, Protocol: p}, Limit: Limit{Unshaped: true}}
}

func gpSame(t *testing.T, got, want []Cell) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d cells %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Key != w.Key || g.Limit.Unshaped != w.Limit.Unshaped || g.Limit.Bps.Cmp(w.Limit.Bps) != 0 {
			t.Fatalf("cell %d: got %v/%v/%s, want %v/%v/%s", i, g.Key, g.Limit.Unshaped,
				g.Limit.Bps, w.Key, w.Limit.Unshaped, w.Limit.Bps)
		}
	}
}

func gpOK(t *testing.T, pol f.Policy, obs *c.Observation, want []Cell) {
	t.Helper()
	got, err := split(gpCfg(), pol, obs)
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	gpSame(t, got, want)
}

func gpAmt(t *testing.T, s string) f.Amount {
	t.Helper()
	a, err := f.ParseAmount(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestGovernorSplitRoster(t *testing.T) {
	got := roster(gpCfg())
	want := []Key{{"a", f.AWG}, {"a", f.VLESS}, {"a", f.WG}, {"b", f.VLESS}, {"b", f.WG}}
	if len(got) != len(want) {
		t.Fatalf("roster %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("roster %v, want %v", got, want)
		}
	}
}

func TestGovernorSplitMaxMinAcrossProtocols(t *testing.T) {
	obs := gpObs(gpCfg(),
		gpRead{proto: f.VLESS, name: "a1", off: 100},
		gpRead{proto: f.WG, name: "aw", off: 100})
	gpOK(t, gpPol(f.Bytes(100), gpRate("a", 100)), obs, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 50), gpC("a", f.WG, 50), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})

	// Small demand is satisfied first; the rest goes to the larger one.
	obs = gpObs(gpCfg(),
		gpRead{proto: f.VLESS, name: "a1", off: 20},
		gpRead{proto: f.WG, name: "aw", off: 500})
	gpOK(t, gpPol(f.Bytes(100), gpRate("a", 100)), obs, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 20), gpC("a", f.WG, 80), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})

	// Rate equal to total demand gives every protocol its full demand.
	obs = gpObs(gpCfg(),
		gpRead{proto: f.AWG, name: "aa", off: 10},
		gpRead{proto: f.VLESS, name: "a1", off: 20},
		gpRead{proto: f.WG, name: "aw", off: 30})
	gpOK(t, gpPol(f.Bytes(60), gpRate("a", 60)), obs, []Cell{
		gpC("a", f.AWG, 10), gpC("a", f.VLESS, 20), gpC("a", f.WG, 30), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
}

func TestGovernorSplitMultiAliasAndBacklogAreOneDemand(t *testing.T) {
	// Two VLESS aliases: 30+20 offered plus 10 opening backlog = 60, not x2.
	obs := gpObs(gpCfg(),
		gpRead{proto: f.VLESS, name: "a1", off: 30, back: 10},
		gpRead{proto: f.VLESS, name: "a2", off: 20},
		gpRead{proto: f.WG, name: "aw", off: 40})
	gpOK(t, gpPol(f.Bytes(80), gpRate("a", 80)), obs, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 40), gpC("a", f.WG, 40), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
	gpOK(t, gpPol(f.Bytes(60), gpRate("a", 60)), obs, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 30), gpC("a", f.WG, 30), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})

	// Backlog alone is demand; achieved does not add to it.
	obs = gpObs(gpCfg(), gpRead{proto: f.WG, name: "aw", back: 25, achieved: 25})
	gpOK(t, gpPol(f.Bytes(25), gpRate("a", 25)), obs, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 0), gpC("a", f.WG, 25), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
}

func TestGovernorSplitIdleAndExplicitZero(t *testing.T) {
	// Fully idle scope: shaped, no rates, every cell is a hard zero not unshaped.
	cells, err := split(gpCfg(), gpPol(f.Bytes(500)), gpObs(gpCfg()))
	if err != nil {
		t.Fatal(err)
	}
	gpSame(t, cells, []Cell{gpC("a", f.AWG, 0), gpC("a", f.VLESS, 0), gpC("a", f.WG, 0), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
	for _, cell := range cells {
		if cell.Limit.Unshaped {
			t.Fatalf("idle %v must not be unshaped", cell.Key)
		}
	}
	// Active user with explicit zero (technical exhausted budget) is allowed.
	obs := gpObs(gpCfg(), gpRead{proto: f.VLESS, name: "a1", off: 10}, gpRead{proto: f.WG, name: "bw", off: 10})
	gpOK(t, gpPol(f.Bytes(0), gpRate("a", 0), gpRate("b", 0)), obs, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 0), gpC("a", f.WG, 0), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
}

func TestGovernorSplitTechnicalIgnored(t *testing.T) {
	obs := gpObs(gpCfg(),
		gpRead{proto: f.VLESS, name: "tech", off: 900_000, achieved: 900_000},
		gpRead{proto: f.VLESS, name: "a1", off: 100})
	gpOK(t, gpPol(f.Bytes(100), gpRate("a", 100)), obs, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 100), gpC("a", f.WG, 0), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
}

func TestGovernorSplitTwoSubscriptionsIndependent(t *testing.T) {
	obs := gpObs(gpCfg(),
		gpRead{proto: f.VLESS, name: "a1", off: 100},
		gpRead{proto: f.WG, name: "aw", off: 100},
		gpRead{proto: f.VLESS, name: "bv", off: 7},
		gpRead{proto: f.WG, name: "bw", off: 70})
	gpOK(t, gpPol(f.Bytes(110), gpRate("a", 60), gpRate("b", 50)), obs, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 30), gpC("a", f.WG, 30), gpC("b", f.VLESS, 7), gpC("b", f.WG, 43)})
}

func TestGovernorSplitRemainderCanonicalOrder(t *testing.T) {
	all := func(n uint64) []gpRead {
		return []gpRead{{proto: f.AWG, name: "aa", off: n}, {proto: f.VLESS, name: "a1", off: n}, {proto: f.WG, name: "aw", off: n}}
	}
	gpOK(t, gpPol(f.Bytes(10), gpRate("a", 10)), gpObs(gpCfg(), all(100)...), []Cell{
		gpC("a", f.AWG, 4), gpC("a", f.VLESS, 3), gpC("a", f.WG, 3), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
	gpOK(t, gpPol(f.Bytes(11), gpRate("a", 11)), gpObs(gpCfg(), all(100)...), []Cell{
		gpC("a", f.AWG, 4), gpC("a", f.VLESS, 4), gpC("a", f.WG, 3), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
	// Satisfied protocol does not take a remainder byte: 3 is met, 7 split 4/3.
	obs := gpObs(gpCfg(),
		gpRead{proto: f.AWG, name: "aa", off: 100},
		gpRead{proto: f.VLESS, name: "a1", off: 3},
		gpRead{proto: f.WG, name: "aw", off: 100})
	gpOK(t, gpPol(f.Bytes(10), gpRate("a", 10)), obs, []Cell{
		gpC("a", f.AWG, 4), gpC("a", f.VLESS, 3), gpC("a", f.WG, 3), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
	// Remainder only goes to unsatisfied ones: AWG demand 4 is exact share.
	obs = gpObs(gpCfg(),
		gpRead{proto: f.AWG, name: "aa", off: 4},
		gpRead{proto: f.VLESS, name: "a1", off: 100},
		gpRead{proto: f.WG, name: "aw", off: 100})
	gpOK(t, gpPol(f.Bytes(11), gpRate("a", 11)), obs, []Cell{
		gpC("a", f.AWG, 4), gpC("a", f.VLESS, 4), gpC("a", f.WG, 3), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
}

func TestGovernorSplitOverflowAmounts(t *testing.T) {
	// VLESS demand is 2*MaxUint64 across two aliases; AWG demand is 1.
	rate := gpAmt(t, "18446744073709551626") // 2^64+10
	obs := gpObs(gpCfg(),
		gpRead{proto: f.AWG, name: "aa", off: 1},
		gpRead{proto: f.VLESS, name: "a1", off: math.MaxUint64},
		gpRead{proto: f.VLESS, name: "a2", off: math.MaxUint64})
	pol := f.Policy{Mode: f.Shaped, BudgetBps: rate, Rates: []f.Rate{{Subscription: "a", BytesPerSecond: rate}}}
	got, err := split(gpCfg(), pol, obs)
	if err != nil {
		t.Fatal(err)
	}
	want := []Cell{gpC("a", f.AWG, 1), gpC("a", f.VLESS, 0), gpC("a", f.WG, 0), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)}
	want[1].Limit.Bps = gpAmt(t, "18446744073709551625")
	gpSame(t, got, want)

	// Sum of protocol caps equals the aggregate exactly.
	sum := f.Bytes(0)
	for _, cell := range got[:3] {
		v, _ := new(bigSum).add(sum, cell.Limit.Bps)
		sum = v
	}
	if sum.Cmp(rate) != 0 {
		t.Fatalf("caps sum to %s, want %s", sum, rate)
	}
}

// bigSum adds amounts through decimal strings so the test does not rely on
// unexported Amount arithmetic.
type bigSum struct{}

func (bigSum) add(a, b f.Amount) (f.Amount, error) {
	x, y := []byte(a.String()), []byte(b.String())
	if len(x) < len(y) {
		x, y = y, x
	}
	out := make([]byte, len(x)+1)
	carry := 0
	for i := 0; i < len(x); i++ {
		d := int(x[len(x)-1-i]-'0') + carry
		if i < len(y) {
			d += int(y[len(y)-1-i] - '0')
		}
		out[len(out)-1-i], carry = byte('0'+d%10), d/10
	}
	out[0] = byte('0' + carry)
	s := string(out)
	for len(s) > 1 && s[0] == '0' {
		s = s[1:]
	}
	return f.ParseAmount(s)
}

func TestGovernorSplitUnshapedReleasesEveryCell(t *testing.T) {
	pol := f.Policy{Mode: f.Unshaped, BudgetBps: f.Bytes(900)}
	obs := gpObs(gpCfg(), gpRead{proto: f.VLESS, name: "a1", off: 5})
	got, err := split(gpCfg(), pol, obs)
	if err != nil {
		t.Fatal(err)
	}
	gpSame(t, got, []Cell{gpU("a", f.AWG), gpU("a", f.VLESS), gpU("a", f.WG), gpU("b", f.VLESS), gpU("b", f.WG)})
	for _, cell := range got {
		if v, ok := cell.Limit.Bps.Uint64(); !ok || v != 0 {
			t.Fatalf("unshaped cell %v carries Bps %s", cell.Key, cell.Limit.Bps)
		}
	}
	// Unshaped with idle observation still releases everything.
	got, err = split(gpCfg(), pol, gpObs(gpCfg()))
	if err != nil || len(got) != 5 || !got[0].Limit.Unshaped {
		t.Fatalf("idle unshaped: %v %v", got, err)
	}
	// Unshaped must not carry rates.
	pol.Rates = []f.Rate{gpRate("a", 1)}
	if got, err = split(gpCfg(), pol, obs); got != nil || !errors.Is(err, ErrInvalid) {
		t.Fatalf("unshaped with rates: %v %v", got, err)
	}
}

func TestGovernorSplitRejectsBadPolicy(t *testing.T) {
	base := func() *c.Observation {
		return gpObs(gpCfg(),
			gpRead{proto: f.VLESS, name: "a1", off: 50},
			gpRead{proto: f.WG, name: "bw", off: 50})
	}
	good := []f.Rate{gpRate("a", 50), gpRate("b", 50)}
	cases := []struct {
		name string
		pol  f.Policy
		obs  *c.Observation
	}{
		{"nil observation", gpPol(f.Bytes(100), good...), nil},
		{"unknown mode", f.Policy{Mode: "turbo", BudgetBps: f.Bytes(100), Rates: good}, base()},
		{"empty mode", f.Policy{BudgetBps: f.Bytes(100), Rates: good}, base()},
		{"unknown alias", gpPol(f.Bytes(100), good...), gpObs(gpCfg(), gpRead{proto: f.VLESS, name: "ghost", off: 1})},
		{"unshaped unknown alias", f.Policy{Mode: f.Unshaped, BudgetBps: f.Bytes(100)},
			gpObs(gpCfg(), gpRead{proto: f.VLESS, name: "ghost", off: 1})},
		{"alias wrong protocol", gpPol(f.Bytes(100), good...), gpObs(gpCfg(), gpRead{proto: f.WG, name: "a1", off: 1})},
		{"unknown subscription", gpPol(f.Bytes(100), gpRate("a", 50), gpRate("zzz", 1)), base()},
		{"duplicate rate", gpPol(f.Bytes(100), gpRate("a", 25), gpRate("a", 25), gpRate("b", 50)), base()},
		{"unsorted rates", gpPol(f.Bytes(100), gpRate("b", 50), gpRate("a", 50)), base()},
		{"sum exceeds budget", gpPol(f.Bytes(99), good...), base()},
		{"rate beyond demand", gpPol(f.Bytes(200), gpRate("a", 51), gpRate("b", 50)), base()},
		{"missing rate for demand", gpPol(f.Bytes(100), gpRate("a", 50)), base()},
		{"rate for idle", gpPol(f.Bytes(100), gpRate("a", 50), gpRate("b", 1)),
			gpObs(gpCfg(), gpRead{proto: f.VLESS, name: "a1", off: 50})},
		{"rate for technical name", gpPol(f.Bytes(100), gpRate("a", 50), gpRate("tech", 1)),
			gpObs(gpCfg(), gpRead{proto: f.VLESS, name: "a1", off: 50})},
		{"huge rate beyond demand", f.Policy{Mode: f.Shaped, BudgetBps: gpAmt(t, "36893488147419103232"),
			Rates: []f.Rate{{Subscription: "a", BytesPerSecond: gpAmt(t, "36893488147419103232")}}},
			gpObs(gpCfg(), gpRead{proto: f.VLESS, name: "a1", off: math.MaxUint64})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := split(gpCfg(), tc.pol, tc.obs)
			if got != nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("got %v, %v; want nil, ErrInvalid", got, err)
			}
		})
	}
	// Control: the base case is valid.
	gpOK(t, gpPol(f.Bytes(100), good...), base(), []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 50), gpC("a", f.WG, 0), gpC("b", f.VLESS, 0), gpC("b", f.WG, 50)})
}

func TestGovernorSplitProtocolShiftSameAggregate(t *testing.T) {
	pol := gpPol(f.Bytes(100), gpRate("a", 100))
	before := gpObs(gpCfg(), gpRead{proto: f.VLESS, name: "a1", off: 100}, gpRead{proto: f.WG, name: "aw", off: 50})
	after := gpObs(gpCfg(), gpRead{proto: f.VLESS, name: "a1", off: 50}, gpRead{proto: f.WG, name: "aw", off: 100})
	gpOK(t, pol, before, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 50), gpC("a", f.WG, 50), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
	gpOK(t, pol, after, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 50), gpC("a", f.WG, 50), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
	// Traffic fully moves: the old protocol drops to a hard zero.
	moved := gpObs(gpCfg(), gpRead{proto: f.WG, name: "aw", off: 100})
	gpOK(t, pol, moved, []Cell{
		gpC("a", f.AWG, 0), gpC("a", f.VLESS, 0), gpC("a", f.WG, 100), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
}

func TestGovernorSplitDoesNotMutateInputs(t *testing.T) {
	cfg := gpCfg()
	pol := gpPol(f.Bytes(100), gpRate("a", 100))
	obs := gpObs(cfg, gpRead{proto: f.VLESS, name: "a1", off: 100})
	first, err := split(cfg, pol, obs)
	if err != nil {
		t.Fatal(err)
	}
	first[1].Limit = Limit{Unshaped: true}
	first[0].Key.Subscription = "mutated"
	second, err := split(cfg, pol, obs)
	if err != nil {
		t.Fatal(err)
	}
	gpSame(t, second, []Cell{gpC("a", f.AWG, 0), gpC("a", f.VLESS, 100), gpC("a", f.WG, 0), gpC("b", f.VLESS, 0), gpC("b", f.WG, 0)})
	if pol.Rates[0].Subscription != "a" || obs.Reads[0].OfferedB != 100 || cfg.Bindings[0].Subscription != "b" {
		t.Fatal("inputs mutated")
	}
}
