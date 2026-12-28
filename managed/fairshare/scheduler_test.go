package fairshare

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
)

var (
	alphaV = Alias{Protocol: VLESS, Name: "a"}
	alphaA = Alias{Protocol: AWG, Name: "a"}
	betaW  = Alias{Protocol: WG, Name: "b"}
	probeW = Alias{Protocol: WG, Name: "probe"}
)

func configFor(chain string, dir Direction, capacity Amount) DirectionConfig {
	return DirectionConfig{
		Scope: Scope{Key: Key{Chain: chain, Direction: dir}, Real: "real-" + chain}, CapacityBps: capacity,
		Bindings: []Binding{{Alias: betaW, Subscription: "beta"}, {Alias: alphaA, Subscription: "alpha"},
			{Alias: probeW, Technical: true}, {Alias: alphaV, Subscription: "alpha"}},
	}
}

func newScheduler(t *testing.T, configs ...DirectionConfig) *Scheduler {
	t.Helper()
	scheduler, err := New(configs)
	if err != nil {
		t.Fatal(err)
	}
	return scheduler
}

func frameAt(c DirectionConfig, tick uint64, reads []AliasRead) *Frame {
	return &Frame{Scope: c.Scope, EndNS: tick, Reads: reads, Complete: true}
}

func tickStep(t *testing.T, s *Scheduler, c DirectionConfig, tick uint64, frame *Frame) Decision {
	t.Helper()
	decision, err := s.Step(c.Scope.Key, tick, frame)
	if err != nil {
		t.Fatal(err)
	}
	return decision
}

func atSecond(t *testing.T, s *Scheduler, c DirectionConfig, second uint64, reads []AliasRead) Decision {
	t.Helper()
	tick := second * TickNS
	return tickStep(t, s, c, tick, frameAt(c, tick, reads))
}

func checkedUsage(t *testing.T, s *Scheduler, key Key, want Usage) {
	t.Helper()
	got, err := s.Usage(key)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("usage = %+v (%v), want %+v", got, err, want)
	}
}

func TestUsageCountsAchievedOnlyForAcceptedSamples(t *testing.T) {
	c := configFor("A", Up, Bytes(100))
	s := newScheduler(t, c)
	key := c.Scope.Key
	want := Usage{Subscriptions: []SubscriptionUsage{{Subscription: "alpha"}, {Subscription: "beta"}}}
	checkedUsage(t, s, key, want)
	reads := []AliasRead{
		{Alias: alphaV, OfferedB: Bytes(400), AchievedB: Bytes(7), BacklogB: Bytes(20)},
		{Alias: alphaA, AchievedB: Bytes(5)}, {Alias: betaW, AchievedB: Bytes(3)},
		{Alias: probeW, OfferedB: Bytes(30), AchievedB: Bytes(9), Queued: true},
	}
	verify := func(count, second uint64) {
		t.Helper()
		want.ValidIntervals, want.LastEndNS, want.TechnicalB = count, second*TickNS, Bytes(9*count)
		want.Subscriptions[0].AchievedB, want.Subscriptions[1].AchievedB = Bytes(12*count), Bytes(3*count)
		checkedUsage(t, s, key, want)
	}
	if got := atSecond(t, s, c, 1, reads); got.Health != StartupDegraded {
		t.Fatal(got)
	}
	verify(1, 1)

	// All faults contain apparently achieved bytes in otherwise valid rows. None may
	// commit a partial sample, even the duplicate found after the user rows.
	bad := []struct {
		second uint64
		edit   func(*Frame)
		reason Reason
	}{
		{1, func(*Frame) {}, ClockNonmonotonic},
		{2, func(f *Frame) { f.Reads[3] = reads[0] }, PartialFrame},
		{3, func(f *Frame) { f.Scope.Real = "other" }, WrongScope},
		{4, func(f *Frame) { f.EndNS-- }, UnalignedSample},
		{6, func(*Frame) {}, TickGap},
	}
	for _, tc := range bad {
		tick := tc.second * TickNS
		frame := frameAt(c, tick, append([]AliasRead(nil), reads...))
		tc.edit(frame)
		if got := tickStep(t, s, c, tick, frame); got.Reason != tc.reason {
			t.Fatalf("second %d: %+v, want %s", tc.second, got, tc.reason)
		}
		verify(1, 1)
	}
	atSecond(t, s, c, 7, reads)
	verify(2, 7)

	// Snapshots do not alias the counters.
	first, err := s.Usage(key)
	if err != nil {
		t.Fatal(err)
	}
	first.Subscriptions[0] = SubscriptionUsage{Subscription: "tampered"}
	verify(2, 7)
	if _, err := s.Usage(Key{Chain: "other", Direction: Up}); !errors.Is(err, ErrUnknownScope) {
		t.Fatalf("unknown usage error = %v", err)
	}
}

func checkRates(t *testing.T, got Decision, mode Mode, budget Amount, rates ...Rate) {
	t.Helper()
	want := Decision{Health: Ready, Policy: &Policy{Mode: mode, BudgetBps: budget, Rates: rates}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v policy=%+v; want %+v policy=%+v", got, got.Policy, want, want.Policy)
	}
}

func TestCanonicalDemandDoesNotDependOnAliasSplitOrReadOrder(t *testing.T) {
	c := configFor("A", Up, Bytes(110))
	split := newScheduler(t, c)
	whole := c
	whole.Bindings = []Binding{{Alias: betaW, Subscription: "beta"}, {Alias: alphaV, Subscription: "alpha"}, {Alias: probeW, Technical: true}}
	control := newScheduler(t, whole)
	combined := []AliasRead{{Alias: alphaV, OfferedB: Bytes(10), AchievedB: Bytes(70)},
		{Alias: betaW, OfferedB: Bytes(32)}, {Alias: probeW}}
	separated := []AliasRead{{Alias: betaW, OfferedB: Bytes(32)}, {Alias: alphaA, AchievedB: Bytes(70)},
		{Alias: probeW}, {Alias: alphaV, OfferedB: Bytes(10)}}
	var got Decision
	for second := uint64(1); second <= 7; second++ {
		got = atSecond(t, split, c, second, separated)
		if want := atSecond(t, control, whole, second, combined); !reflect.DeepEqual(got, want) {
			t.Fatalf("second %d: %+v != %+v", second, got, want)
		}
		slices.Reverse(separated)
	}
	checkRates(t, got, Shaped, Bytes(110), Rate{"alpha", Bytes(70)}, Rate{"beta", Bytes(32)})
}

func TestExitBoundaryAndUserQueueBreakTheExitStreak(t *testing.T) {
	c := configFor("A", Up, Bytes(100))
	s := newScheduler(t, c)
	reads := []AliasRead{{Alias: alphaV}, {Alias: alphaA}, {Alias: betaW}, {Alias: probeW}}
	for second := uint64(1); second <= 27; second++ {
		var offered uint64
		switch {
		case second <= 7:
			offered = 100
		case second <= 17:
			offered = 70
		default:
			offered = 69
		}
		// Backlog alone means queued and interrupts the already accumulated exit votes.
		reads[0].OfferedB, reads[0].BacklogB = Bytes(offered), Bytes(0)
		if second == 22 {
			reads[0].OfferedB, reads[0].BacklogB = Bytes(offered-1), Bytes(1)
		}
		got := atSecond(t, s, c, second, reads)
		if second >= 7 && second < 27 {
			checkRates(t, got, Shaped, Bytes(100), Rate{"alpha", Bytes(offered)})
		}
		if second == 27 {
			checkRates(t, got, Unshaped, Bytes(100))
		}
	}
}

func TestDirectionsAndChainsRecoverIndependently(t *testing.T) {
	aUp := configFor("A", Up, Bytes(111))
	aDown := configFor("A", Down, Bytes(42))
	bUp := configFor("B", Up, Bytes(61))
	bDown := configFor("B", Down, Bytes(31))
	configs := []DirectionConfig{aUp, aDown, bUp, bDown}
	s := newScheduler(t, configs...)
	control := newScheduler(t, configs...)
	previous := make(map[Key]*Policy)
	for second := uint64(1); second <= 13; second++ {
		for _, c := range configs {
			key := c.Scope.Key
			reads := []AliasRead{{Alias: alphaV, OfferedB: Bytes(150)}, {Alias: alphaA, OfferedB: Bytes(100)},
				{Alias: betaW, OfferedB: Bytes(100)}, {Alias: probeW, AchievedB: Bytes(1)}}
			if key == aUp.Scope.Key && second > 7 {
				reads[2].OfferedB = Bytes(0) // beta leaves only A/up
			}
			want := atSecond(t, control, c, second, reads)
			switch {
			case key == aUp.Scope.Key && second == 8:
				got := tickStep(t, s, c, second*TickNS, nil)
				if !reflect.DeepEqual(got, Decision{HoldLastSafe, MissingFrame, previous[key]}) {
					t.Fatal(got)
				}
			case key == aUp.Scope.Key && second >= 9 && second <= 12:
				got := atSecond(t, s, c, second, reads)
				if !reflect.DeepEqual(got, Decision{HoldLastSafe, WarmingWindow, previous[key]}) {
					t.Fatal(got)
				}
			default:
				got := atSecond(t, s, c, second, reads)
				if !reflect.DeepEqual(want, got) {
					t.Fatalf("%+v second %d: got %+v, unaffected control %+v", key, second, got, want)
				}
				if second == 7 {
					previous[key] = got.Policy
					capacity, _ := c.CapacityBps.Uint64()
					net := capacity - 1
					checkRates(t, got, Shaped, Bytes(net), Rate{"alpha", Bytes((net + 1) / 2)}, Rate{"beta", Bytes(net / 2)})
				}
				if key == aUp.Scope.Key && second == 13 {
					checkRates(t, got, Shaped, Bytes(110), Rate{"alpha", Bytes(110)})
				}
			}
		}
	}
}

func TestClockPhaseAndEntryStreakRecoverWithoutInventingPolicy(t *testing.T) {
	c := configFor("A", Down, Bytes(100))
	s := newScheduler(t, c)
	reads := []AliasRead{{Alias: alphaV, OfferedB: Bytes(90)}, {Alias: alphaA}, {Alias: betaW}, {Alias: probeW}}
	if got := tickStep(t, s, c, TickNS+1, nil); got != (Decision{StartupDegraded, MissingFrame, nil}) {
		t.Fatal(got)
	}
	for _, tick := range []uint64{TickNS + 1, TickNS} {
		got := tickStep(t, s, c, tick, frameAt(c, tick, reads))
		if got != (Decision{StartupDegraded, ClockNonmonotonic, nil}) {
			t.Fatal(got)
		}
	}
	for second := uint64(2); second <= 7; second++ {
		got := atSecond(t, s, c, second, reads)
		if second <= 5 && got != (Decision{StartupDegraded, WarmingWindow, nil}) {
			t.Fatal(got)
		}
		if second >= 6 {
			checkRates(t, got, Unshaped, Bytes(100))
		}
	}
	for _, f := range []struct {
		tick   uint64
		reason Reason
	}{{7*TickNS + 1, OffGrid}, {9 * TickNS, TickGap}} {
		got := tickStep(t, s, c, f.tick, frameAt(c, f.tick, reads))
		if got.Health != HoldLastSafe || got.Reason != f.reason || got.Policy == nil || got.Policy.Mode != Unshaped {
			t.Fatalf("at %d: %+v", f.tick, got)
		}
	}
	for second := uint64(10); second <= 16; second++ {
		got := atSecond(t, s, c, second, reads)
		switch {
		case second <= 13:
			if got.Health != HoldLastSafe || got.Reason != WarmingWindow || got.Policy.Mode != Unshaped {
				t.Fatal(got)
			}
		case second <= 15:
			checkRates(t, got, Unshaped, Bytes(100))
		default:
			checkRates(t, got, Shaped, Bytes(100), Rate{"alpha", Bytes(90)})
		}
	}
}

func TestConfigValidation(t *testing.T) {
	up := configFor("A", Up, Bytes(100))
	for name, bad := range map[string]func(*DirectionConfig){
		"no chain":           func(c *DirectionConfig) { c.Scope.Key.Chain = "" },
		"no real":            func(c *DirectionConfig) { c.Scope.Real = "" },
		"direction":          func(c *DirectionConfig) { c.Scope.Key.Direction = "rx" },
		"capacity":           func(c *DirectionConfig) { c.CapacityBps = Amount{} },
		"duplicate alias":    func(c *DirectionConfig) { c.Bindings[1].Alias = c.Bindings[0].Alias },
		"no alias name":      func(c *DirectionConfig) { c.Bindings[0].Alias.Name = "" },
		"unknown protocol":   func(c *DirectionConfig) { c.Bindings[0].Alias.Protocol = "wg" },
		"implicit technical": func(c *DirectionConfig) { c.Bindings[0].Subscription = "" },
		"ambiguous user":     func(c *DirectionConfig) { c.Bindings[0].Technical = true },
	} {
		t.Run(name, func(t *testing.T) {
			c := configFor("A", Up, Bytes(100))
			bad(&c)
			if s, err := New([]DirectionConfig{c}); err == nil || s != nil {
				t.Fatalf("invalid declaration accepted: %+v", c)
			}
		})
	}
	other := configFor("A", Down, Bytes(55))
	other.Scope.Real = "other-real"
	for i, configs := range [][]DirectionConfig{{up, up}, {up, other}} {
		if s, err := New(configs); err == nil || s != nil {
			t.Fatalf("invalid declarations accepted in case %d", i)
		}
	}
}

func TestPolicySnapshotsAndConfigOwnership(t *testing.T) {
	c := configFor("A", Up, Bytes(100))
	s := newScheduler(t, c)
	c.Bindings[0].Subscription = "changed outside the scheduler"
	reads := []AliasRead{{Alias: alphaV, OfferedB: Bytes(100)}, {Alias: alphaA}, {Alias: betaW, OfferedB: Bytes(100)}, {Alias: probeW}}
	var got Decision
	for second := uint64(1); second <= 7; second++ {
		got = atSecond(t, s, c, second, reads)
	}
	checkRates(t, got, Shaped, Bytes(100), Rate{"alpha", Bytes(50)}, Rate{"beta", Bytes(50)})
	got.Policy.Mode = Unshaped
	got.Policy.BudgetBps = Bytes(999)
	got.Policy.Rates[0] = Rate{"changed outside the scheduler", Bytes(999)}
	if got, err := s.Step(Key{"other", Down}, 999*TickNS, nil); got != (Decision{}) || !errors.Is(err, ErrUnknownScope) {
		t.Fatalf("unknown scope = %+v (%v)", got, err)
	}
	for second := uint64(8); second <= 9; second++ {
		held := tickStep(t, s, c, second*TickNS, nil)
		if held.Health != HoldLastSafe || held.Reason != MissingFrame {
			t.Fatal(held)
		}
		checkRates(t, Decision{Health: Ready, Policy: held.Policy}, Shaped, Bytes(100), Rate{"alpha", Bytes(50)}, Rate{"beta", Bytes(50)})
		held.Policy.Rates[1] = Rate{}
	}
}

func TestExactArithmeticAboveUint64(t *testing.T) {
	for _, bad := range []string{"", "-1", "+1", "1.0", "1e3", " 1"} {
		if _, err := ParseAmount(bad); err == nil {
			t.Fatalf("parsed %q", bad)
		}
	}
	capacity := literalAmount(t, "100000000000000000000")
	if _, ok := capacity.Uint64(); ok || capacity.String() != "100000000000000000000" {
		t.Fatal(capacity)
	}
	for _, item := range []struct {
		offered string
		mode    Mode
	}{{"89999999999999999999", Unshaped}, {"90000000000000000000", Shaped}} {
		t.Run(item.offered, func(t *testing.T) {
			c := configFor("A", Up, capacity)
			s := newScheduler(t, c)
			offered := literalAmount(t, item.offered)
			reads := []AliasRead{{Alias: alphaV, OfferedB: offered}, {Alias: alphaA}, {Alias: betaW}, {Alias: probeW}}
			var got Decision
			for second := uint64(1); second <= 12; second++ {
				got = atSecond(t, s, c, second, reads)
			}
			if item.mode == Unshaped {
				checkRates(t, got, item.mode, capacity)
			} else {
				checkRates(t, got, item.mode, capacity, Rate{"alpha", offered})
			}
		})
	}
	c := configFor("A", Up, literalAmount(t, "18446744073709551616"))
	s := newScheduler(t, c)
	max := Bytes(^uint64(0))
	reads := []AliasRead{{Alias: alphaV, OfferedB: max, AchievedB: max}, {Alias: alphaA, BacklogB: max, AchievedB: max},
		{Alias: betaW, OfferedB: max}, {Alias: probeW, AchievedB: Bytes(1)}}
	var got Decision
	for second := uint64(1); second <= 7; second++ {
		got = atSecond(t, s, c, second, reads)
	}
	checkRates(t, got, Shaped, max, Rate{"alpha", Bytes(1 << 63)}, Rate{"beta", Bytes(1<<63 - 1)})
	want := Usage{ValidIntervals: 7, LastEndNS: 7 * TickNS, TechnicalB: Bytes(7), Subscriptions: []SubscriptionUsage{
		{"alpha", literalAmount(t, "258254417031933722610")}, {Subscription: "beta"},
	}}
	checkedUsage(t, s, c.Scope.Key, want)
}

func TestIntegerAllocationAgainstBytewiseOracle(t *testing.T) {
	for n := 0; n <= 4; n++ {
		d := &directionState{users: make([]string, n), active: make([]demand, n)}
		for i := 0; i < n; i++ {
			d.users[i] = fmt.Sprintf("sub-%d", i)
		}
		for combination := 0; combination < 1<<(2*n); combination++ {
			for budget := uint64(0); budget <= 8; budget++ {
				var values, want [4]uint64
				for i := 0; i < n; i++ {
					values[i] = uint64(combination >> (2 * i) & 3)
					d.active[i] = demand{index: i, amount: Bytes(values[i])}
				}
				for used := uint64(0); used < budget; used++ {
					pick := -1
					for i := 0; i < n; i++ {
						if want[i] < values[i] && (pick < 0 || want[i] < want[pick]) {
							pick = i
						}
					}
					if pick < 0 {
						break
					}
					want[pick]++
				}
				got := d.allocate(Bytes(budget))
				if len(got) != n {
					t.Fatalf("rates length = %d, want %d", len(got), n)
				}
				for i, r := range got {
					if r != (Rate{d.users[i], Bytes(want[i])}) {
						t.Fatalf("budget=%d demands=%v: %v, want %v", budget, values[:n], got, want[:n])
					}
				}
			}
		}
	}
}
