package collector

import (
	"fmt"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
)

func TestInMemoryConcurrentDirectionsWithManyFlows(t *testing.T) {
	const users = 512
	const background = 13
	up := config("A", fairshare.Up, users*17+users/2+background)
	down := config("A", fairshare.Down, users*7+users/2+background)
	var userIDs []string
	var bindings []fairshare.Binding
	var flows []Flow
	for i := 0; i < users; i++ {
		id := fmt.Sprintf("sub-%04d", i)
		userIDs = append(userIDs, id)
		protocols := []fairshare.Protocol{fairshare.VLESS}
		if i%2 == 0 {
			protocols = append(protocols, fairshare.AWG, fairshare.WG)
		}
		for _, protocol := range protocols {
			alias := fairshare.Alias{Protocol: protocol, Name: id}
			bindings = append(bindings, fairshare.Binding{Alias: alias, Subscription: id})
			for k := 0; k < 2; k++ {
				flows = append(flows, Flow{ID: fmt.Sprintf("%s/%s/%d", id, protocol, k), Alias: alias})
			}
		}
	}
	bindings = append(bindings, fairshare.Binding{Alias: probeW, Technical: true})
	flows = append(flows, Flow{ID: "probe", Alias: probeW})
	up.Bindings, down.Bindings = bindings, bindings

	// Supply independent effective policies, not copies of the request's rates.
	policies := make(map[fairshare.Scope]map[uint64]fairshare.Policy)
	for _, cfg := range []fairshare.DirectionConfig{up, down} {
		capacity, _ := cfg.CapacityBps.Uint64()
		budget := capacity - background
		final := fairshare.Policy{Mode: fairshare.Shaped, BudgetBps: fairshare.Bytes(budget)}
		for i, sub := range userIDs {
			rate := budget / users
			if i < users/2 {
				rate++
			}
			final.Rates = append(final.Rates, fairshare.Rate{Subscription: sub, BytesPerSecond: fairshare.Bytes(rate)})
		}
		policies[cfg.Scope] = map[uint64]fairshare.Policy{
			5 * fairshare.TickNS: {Mode: fairshare.Unshaped, BudgetBps: fairshare.Bytes(budget)},
			7 * fairshare.TickNS: final,
		}
	}
	c := newCollector(t, fakeAdapter{apply: func(req Request) (Report, error) {
		p, ok := policies[req.ID.Scope][req.ID.DecisionEndNS]
		if !ok {
			return Report{}, fmt.Errorf("unexpected write to %+v", req.ID)
		}
		return Report{ID: req.ID, State: Confirmed, EffectiveNS: req.ID.DecisionEndNS + 1, Policy: &p}, nil
	}}, up, down)

	for _, cfg := range []fairshare.DirectionConfig{up, down} {
		t.Run(string(cfg.Scope.Key.Direction), func(t *testing.T) {
			t.Parallel()
			reads := make([]FlowRead, len(flows))
			for second := uint64(1); second <= 10; second++ {
				end := second * fairshare.TickNS
				win := Interval{Scope: cfg.Scope, StartNS: end - fairshare.TickNS, EndNS: end}
				for i, flow := range flows {
					reads[len(flows)-1-i] = FlowRead{Flow: flow, Interval: win, OfferedB: 64, AchievedB: 1}
				}
				reads[0].AchievedB = background
				res := tick(t, c, cfg.Scope, second, &Observation{Interval: win, Complete: true, Expected: flows, Reads: reads})
				if !res.Accepted {
					t.Fatalf("valid many-flow sample rejected at %d: %+v", second, res)
				}
				if second == 5 || second == 7 {
					want := policies[cfg.Scope][end]
					if res.Application.State != Confirmed || res.Application.Receipt == nil || !equalPolicy(&res.Application.Receipt.Policy, &want) {
						t.Fatalf("wrong confirmation at %d: %+v", second, res.Application)
					}
				} else if res.Application.Receipt != nil || res.Application.Err != nil {
					t.Fatalf("unexpected result at %d: %+v", second, res.Application)
				}
			}
			u := acceptedUsage(t, c, cfg.Scope.Key)
			if u.ValidIntervals != 10 || u.TechnicalB != fairshare.Bytes(10*background) || len(u.Subscriptions) != users {
				t.Fatalf("incorrect scoped counters: %d intervals %s background %d users", u.ValidIntervals, u.TechnicalB, len(u.Subscriptions))
			}
			for i, sub := range u.Subscriptions {
				want := uint64(20)
				if i%2 == 0 {
					want = 60
				}
				if sub.Subscription != userIDs[i] || sub.AchievedB != fairshare.Bytes(want) {
					t.Fatalf("applied rate contaminated measured usage: %+v, want %d B", sub, want)
				}
			}
		})
	}
}
