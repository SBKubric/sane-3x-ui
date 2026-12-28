package collector

import (
	"context"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
)

var (
	alphaV = fairshare.Alias{Protocol: fairshare.VLESS, Name: "alpha"}
	alphaA = fairshare.Alias{Protocol: fairshare.AWG, Name: "alpha"}
	betaW  = fairshare.Alias{Protocol: fairshare.WG, Name: "beta"}
	probeW = fairshare.Alias{Protocol: fairshare.WG, Name: "probe"}
)

func config(chain string, dir fairshare.Direction, capacity uint64) fairshare.DirectionConfig {
	return fairshare.DirectionConfig{
		Scope:       fairshare.Scope{Key: fairshare.Key{Chain: chain, Direction: dir}, Real: "real-" + chain},
		CapacityBps: fairshare.Bytes(capacity), Bindings: []fairshare.Binding{
			{Alias: alphaV, Subscription: "alpha"}, {Alias: alphaA, Subscription: "alpha"},
			{Alias: betaW, Subscription: "beta"}, {Alias: probeW, Technical: true},
		},
	}
}

type fakeAdapter struct {
	apply   func(Request) (Report, error)
	inspect func(Request) (Report, error)
}

func (f fakeAdapter) Apply(_ context.Context, req Request) (Report, error) {
	return f.apply(req)
}

func (f fakeAdapter) Inspect(_ context.Context, req Request) (Report, error) {
	return f.inspect(req)
}

func confirmed(req Request) (Report, error) {
	return Report{ID: req.ID, State: Confirmed, EffectiveNS: req.ID.DecisionEndNS, Policy: &req.Policy}, nil
}

func newCollector(t *testing.T, a Adapter, configs ...fairshare.DirectionConfig) *Collector {
	t.Helper()
	c, err := New(configs, a)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func observe(scope fairshare.Scope, second uint64) *Observation {
	end := second * fairshare.TickNS
	interval := Interval{Scope: scope, StartNS: end - fairshare.TickNS, EndNS: end}
	reads := []FlowRead{
		{Flow: Flow{ID: "b", Alias: betaW}, Interval: interval, OfferedB: 150, AchievedB: 2},
		{Flow: Flow{ID: "a1", Alias: alphaV}, Interval: interval, OfferedB: 25, OpeningBacklogB: 10, AchievedB: 30},
		{Flow: Flow{ID: "a2", Alias: alphaV}, Interval: interval, OfferedB: 60, AchievedB: 7},
		{Flow: Flow{ID: "a3", Alias: alphaA}, Interval: interval, OfferedB: 20, AchievedB: 3},
		{Flow: Flow{ID: "probe", Alias: probeW}, Interval: interval, OfferedB: 10, AchievedB: 10},
	}
	expected := make([]Flow, len(reads))
	for i, row := range reads {
		expected[len(reads)-1-i] = row.Flow
	}
	return &Observation{Interval: interval, Complete: true, Expected: expected, Reads: reads}
}

func tick(t *testing.T, c *Collector, scope fairshare.Scope, second uint64, obs *Observation) Result {
	t.Helper()
	res, err := c.Tick(context.Background(), scope.Key, second*fairshare.TickNS, obs)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRealSchedulerAppliesCanonicalSharesThroughAdapter(t *testing.T) {
	cfg := config("A", fairshare.Up, 101)
	var requests []Request
	c := newCollector(t, fakeAdapter{apply: func(req Request) (Report, error) {
		requests = append(requests, req)
		return confirmed(req)
	}}, cfg)
	for second := uint64(1); second <= 8; second++ {
		res := tick(t, c, cfg.Scope, second, observe(cfg.Scope, second))
		if !res.Accepted || res.ObservationErr != nil {
			t.Fatalf("complete observation %d was rejected: %+v", second, res)
		}
		switch second {
		case 5, 7:
			if res.Application.State != Confirmed || res.Application.Receipt == nil || res.Application.Receipt.ID.DecisionEndNS != second*fairshare.TickNS {
				t.Fatalf("no exact confirmation at %d: %+v", second, res.Application)
			}
		case 6, 8:
			if res.Application.State != Unchanged || res.Application.Receipt != nil {
				t.Fatalf("new receipt for unchanged policy at %d: %+v", second, res.Application)
			}
		default:
			if res.Application.State != NotAttempted || res.Application.Receipt != nil || res.Decision.Policy != nil {
				t.Fatalf("application during warm-up at %d: %+v", second, res)
			}
		}
	}
	if len(requests) != 2 || requests[0].Policy.Mode != fairshare.Unshaped || len(requests[0].Policy.Rates) != 0 {
		t.Fatalf("expected warm unshaped followed by shaped, got %+v", requests)
	}
	p := requests[1].Policy
	if p.Mode != fairshare.Shaped || p.BudgetBps != fairshare.Bytes(91) || len(p.Rates) != 2 ||
		p.Rates[0] != (fairshare.Rate{Subscription: "alpha", BytesPerSecond: fairshare.Bytes(46)}) ||
		p.Rates[1] != (fairshare.Rate{Subscription: "beta", BytesPerSecond: fairshare.Bytes(45)}) {
		t.Fatalf("not one share per canonical user: %+v", p)
	}
}
