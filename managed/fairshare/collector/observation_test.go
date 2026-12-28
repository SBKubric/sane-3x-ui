package collector

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
)

func acceptedUsage(t *testing.T, c *Collector, key fairshare.Key) fairshare.Usage {
	t.Helper()
	u, err := c.scheduler.Usage(key)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestInvalidObservationDoesNotApplyOrPublishPartialVolume(t *testing.T) {
	cfg := config("A", fairshare.Up, 101)
	for _, tc := range []struct {
		name   string
		second uint64
		edit   func(*Observation) *Observation
		err    error
		reason fairshare.Reason
	}{
		{"duplicate interval", 7, func(o *Observation) *Observation { return o }, nil, fairshare.ClockNonmonotonic},
		{"skipped interval", 9, func(o *Observation) *Observation { return o }, nil, fairshare.TickGap},
		{"missing interval", 8, func(*Observation) *Observation { return nil }, nil, fairshare.MissingFrame},
		{"partial source", 8, func(o *Observation) *Observation { o.Complete = false; return o }, ErrIncomplete, fairshare.PartialFrame},
		{"missing inventory", 8, func(o *Observation) *Observation { o.Expected = nil; o.Reads = nil; return o }, ErrIncomplete, fairshare.PartialFrame},
		{"lost flow", 8, func(o *Observation) *Observation { o.Reads = o.Reads[:len(o.Reads)-1]; return o }, ErrIncomplete, fairshare.PartialFrame},
		{"duplicate flow replaces another", 8, func(o *Observation) *Observation { o.Reads[4] = o.Reads[0]; return o }, ErrDuplicateFlow, fairshare.PartialFrame},
		{"duplicate inventory across aliases", 8, func(o *Observation) *Observation { o.Expected[1].ID = o.Expected[0].ID; return o }, ErrDuplicateFlow, fairshare.PartialFrame},
		{"unexpected flow", 8, func(o *Observation) *Observation { o.Reads[4].Flow.ID = "unknown"; return o }, ErrFlowIdentity, fairshare.PartialFrame},
		{"rebound flow", 8, func(o *Observation) *Observation { o.Reads[4].Flow.Alias = betaW; return o }, ErrFlowIdentity, fairshare.PartialFrame},
		{"one flow overdelivered despite spare bytes on same alias", 8, func(o *Observation) *Observation {
			o.Reads[1].AchievedB = 36 // own 25 + 10, not the other alias member's 60
			return o
		}, ErrImpossibleFlow, fairshare.PartialFrame},
		{"wrong real", 8, func(o *Observation) *Observation { o.Interval.Scope.Real = "other"; return o }, ErrObservationScope, fairshare.WrongScope},
		{"flow from opposite direction", 8, func(o *Observation) *Observation { o.Reads[4].Interval.Scope.Key.Direction = fairshare.Down; return o }, ErrObservationScope, fairshare.PartialFrame},
		{"wrong start", 8, func(o *Observation) *Observation { o.Interval.StartNS++; return o }, ErrObservationWindow, fairshare.PartialFrame},
		{"opening sample replayed in another interval", 8, func(o *Observation) *Observation { o.Reads[4].Interval.StartNS -= fairshare.TickNS; return o }, ErrObservationWindow, fairshare.PartialFrame},
		{"stale closing time", 8, func(o *Observation) *Observation { o.Interval.EndNS--; return o }, ErrObservationWindow, fairshare.UnalignedSample},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := newCollector(t, fakeAdapter{apply: func(req Request) (Report, error) { calls++; return confirmed(req) }}, cfg)
			var prior Result
			for second := uint64(1); second <= 7; second++ {
				prior = tick(t, c, cfg.Scope, second, observe(cfg.Scope, second))
			}
			u := acceptedUsage(t, c, cfg.Scope.Key)
			if u.ValidIntervals != 7 || u.TechnicalB != fairshare.Bytes(70) || u.Subscriptions[0].AchievedB != fairshare.Bytes(280) ||
				u.Subscriptions[1].AchievedB != fairshare.Bytes(14) || prior.Application.Receipt == nil {
				t.Fatalf("shared-alias positive control failed: %+v %+v", u, prior)
			}
			got := tick(t, c, cfg.Scope, tc.second, tc.edit(observe(cfg.Scope, tc.second)))
			if got.Accepted || !errors.Is(got.ObservationErr, tc.err) || got.Decision.Health != fairshare.HoldLastSafe ||
				got.Decision.Reason != tc.reason || !equalPolicy(got.Decision.Policy, prior.Decision.Policy) ||
				got.Application.State != NotAttempted || got.Application.Receipt != nil || calls != 2 {
				t.Fatalf("bad observation had a side effect: %+v calls=%d, want %v/%s", got, calls, tc.err, tc.reason)
			}
			if after := acceptedUsage(t, c, cfg.Scope.Key); !reflect.DeepEqual(after, u) {
				t.Fatalf("bad observation changed counters: before %+v, after %+v", u, after)
			}
		})
	}
}

func TestExplicitIdleInventoryAndExactFlowTotals(t *testing.T) {
	cfg := config("A", fairshare.Up, 101)
	c := newCollector(t, nil, cfg)
	idle := observe(cfg.Scope, 1)
	idle.Expected, idle.Reads = []Flow{}, nil
	if got := tick(t, c, cfg.Scope, 1, idle); !got.Accepted || got.ObservationErr != nil || got.Application.State != NotAttempted {
		t.Fatalf("verified idle interval not accepted: %+v", got)
	}
	o := observe(cfg.Scope, 2)
	o.Reads[1].OfferedB, o.Reads[1].AchievedB, o.Reads[1].OpeningBacklogB = ^uint64(0), ^uint64(0), 1
	if got := tick(t, c, cfg.Scope, 2, o); !got.Accepted || got.ObservationErr != nil {
		t.Fatalf("exact aggregation incorrectly rejected: %+v", got)
	}
	u := acceptedUsage(t, c, cfg.Scope.Key)
	if u.ValidIntervals != 2 || u.Subscriptions[0].AchievedB.String() != "18446744073709551625" || u.Subscriptions[1].AchievedB != fairshare.Bytes(2) {
		t.Fatalf("aggregation overflowed: %+v", u)
	}
}

func TestAffectedScopeRewarmsWithoutChangingAnotherDirectionOrChain(t *testing.T) {
	up := config("A", fairshare.Up, 101)
	down := config("A", fairshare.Down, 63)
	other := config("B", fairshare.Up, 31)
	calls := make(map[fairshare.Scope]int)
	c := newCollector(t, fakeAdapter{apply: func(req Request) (Report, error) { calls[req.ID.Scope]++; return confirmed(req) }}, up, down, other)
	for second := uint64(1); second <= 13; second++ {
		for _, cfg := range []fairshare.DirectionConfig{up, down, other} {
			o := observe(cfg.Scope, second)
			if cfg.Scope == up.Scope && second >= 8 {
				o.Reads[0].OfferedB, o.Reads[0].AchievedB = 0, 0 // beta leaves only A/up
				if second == 8 {
					o = nil
				}
			}
			got := tick(t, c, cfg.Scope, second, o)
			if cfg.Scope != up.Scope && second >= 7 && (got.Decision.Health != fairshare.Ready || !got.Accepted || len(got.Decision.Policy.Rates) != 2 ||
				got.Decision.Policy.BudgetBps.String() == "91") {
				t.Fatalf("affected scope leaked into %+v at %d: %+v", cfg.Scope, second, got)
			}
			if cfg.Scope == up.Scope && second >= 8 && second < 13 && (got.Decision.Health != fairshare.HoldLastSafe ||
				got.Application.State != NotAttempted || got.Accepted != (second > 8) || len(got.Decision.Policy.Rates) != 2) {
				t.Fatalf("held policy was applied again or unshaped at %d: %+v", second, got)
			}
			if cfg.Scope == up.Scope && second == 13 && (got.Application.Receipt == nil || got.Application.State != Confirmed ||
				!reflect.DeepEqual(got.Application.Receipt.Policy.Rates, []fairshare.Rate{{Subscription: "alpha", BytesPerSecond: fairshare.Bytes(91)}})) {
				t.Fatalf("valid samples did not restore fresh work-conserving policy: %+v", got)
			}
		}
	}
	if calls[up.Scope] != 3 || calls[down.Scope] != 2 || calls[other.Scope] != 2 {
		t.Fatalf("unexpected adapter calls by scope: %+v", calls)
	}
	if u := acceptedUsage(t, c, up.Scope.Key); u.ValidIntervals != 12 || u.Subscriptions[1].AchievedB != fairshare.Bytes(14) {
		t.Fatalf("gap or another scope changed upload telemetry: %+v", u)
	}
	if u := acceptedUsage(t, c, down.Scope.Key); u.ValidIntervals != 13 || u.Subscriptions[1].AchievedB != fairshare.Bytes(26) {
		t.Fatalf("upload fault changed download telemetry: %+v", u)
	}
}

func TestUnknownKeyCannotRouteObservationOrApplication(t *testing.T) {
	cfg := config("A", fairshare.Up, 101)
	c := newCollector(t, nil, cfg)
	wrong := fairshare.Key{Chain: "B", Direction: fairshare.Up}
	ctx := context.Background()
	if got, err := c.Tick(ctx, wrong, fairshare.TickNS, observe(cfg.Scope, 1)); !errors.Is(err, fairshare.ErrUnknownScope) || got.Accepted {
		t.Fatalf("unknown target changed observation: %+v %v", got, err)
	}
	if got, err := c.Resolve(ctx, wrong); !errors.Is(err, fairshare.ErrUnknownScope) || got.Receipt != nil {
		t.Fatalf("unknown target gave application result: %+v %v", got, err)
	}
	if u := acceptedUsage(t, c, cfg.Scope.Key); u.ValidIntervals != 0 {
		t.Fatalf("wrong requested key affected assigned scope: %+v", u)
	}
}
