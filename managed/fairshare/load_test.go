package fairshare

import (
	"fmt"
	"slices"
	"testing"
)

// Exercise the actual frame interface with a memory-only workload. A policy
// computed at the end of one sample is consumed by the simulated streams for
// the next sample, never credited against the sample that selected it.
func TestInMemoryLoadWithUnequalStreamCounts(t *testing.T) {
	const (
		users        = 2048
		ticks        = 32
		firstShaped  = 7
		technicalB   = 17
		extra        = users / 2
		offerPerFlow = 2000
	)
	scopes := []Scope{
		{Key: Key{Chain: "A", Direction: Up}, Real: "real-A"},
		{Key: Key{Chain: "A", Direction: Down}, Real: "real-A"},
		{Key: Key{Chain: "B", Direction: Up}, Real: "real-B"},
		{Key: Key{Chain: "B", Direction: Down}, Real: "real-B"},
	}
	type streamGroup struct {
		alias Alias
		user  int
		flows int
	}
	ids := make([]string, users)
	flowCounts := make([]int, users)
	for i := range ids {
		ids[i] = fmt.Sprintf("sub-%04d", i)
	}
	var bindings []Binding
	var groups []streamGroup
	for user, id := range ids {
		protocols := []Protocol{VLESS}
		if user%2 == 0 {
			protocols = []Protocol{VLESS, AWG, WG}
		}
		for j, protocol := range protocols {
			alias := Alias{Protocol: protocol, Name: id}
			bindings = append(bindings, Binding{Alias: alias, Subscription: id})
			flows := 1 + (user+j)%3
			groups = append(groups, streamGroup{alias: alias, user: user, flows: flows})
			flowCounts[user] += flows
		}
	}
	bindings = append(bindings, Binding{Alias: probeW, Technical: true})
	// Deliberately pass the binding and read rows in noncanonical order.
	slices.Reverse(bindings)
	slices.Reverse(groups)
	configs := make([]DirectionConfig, len(scopes))
	baseShares := []uint64{127, 61, 93, 39}
	for i, scope := range scopes {
		configs[i] = DirectionConfig{Scope: scope, CapacityBps: Bytes(baseShares[i]*users + extra + technicalB), Bindings: bindings}
	}
	scheduler := newScheduler(t, configs...)
	for i, config := range configs {
		key := config.Scope.Key
		t.Run(fmt.Sprintf("%s/%s", key.Chain, key.Direction), func(t *testing.T) {
			t.Parallel()
			base := baseShares[i]
			budget := base*users + extra
			share := func(user int) uint64 {
				if user < extra {
					return base + 1
				}
				return base
			}
			reads := make([]AliasRead, len(groups)+1)
			available := make([]uint64, users)
			remainingFlows := make([]int, users)
			var policy *Policy
			for second := uint64(1); second <= ticks; second++ {
				if policy != nil && policy.Mode == Shaped {
					for user, rate := range policy.Rates {
						available[user], _ = rate.BytesPerSecond.Uint64()
					}
				}
				copy(remainingFlows, flowCounts)
				var achieved uint64
				for j, group := range groups {
					var offeredB, achievedB uint64
					for flow := 0; flow < group.flows; flow++ {
						offeredB += offerPerFlow
						left := uint64(remainingFlows[group.user])
						served := min(offerPerFlow, (available[group.user]+left-1)/left)
						if second > firstShaped && served == 0 {
							t.Fatalf("no simulated service for stream %d of group %d at second %d", flow, j, second)
						}
						remainingFlows[group.user]--
						achievedB += served
						available[group.user] -= served
					}
					achieved += achievedB
					reads[j] = AliasRead{Alias: group.alias, OfferedB: Bytes(offeredB), AchievedB: Bytes(achievedB)}
				}
				reads[len(groups)] = AliasRead{Alias: probeW, AchievedB: Bytes(technicalB)}
				if second > firstShaped && achieved != budget {
					t.Fatalf("second %d: served %d, want the net budget %d", second, achieved, budget)
				}
				decision := atSecond(t, scheduler, config, second, reads)
				policy = decision.Policy
				if second < firstShaped {
					if policy != nil && policy.Mode == Shaped {
						t.Fatalf("shaped too soon, at second %d", second)
					}
					continue
				}
				if decision.Health != Ready || policy == nil || policy.Mode != Shaped || policy.BudgetBps != Bytes(budget) || len(policy.Rates) != users {
					t.Fatalf("second %d: expected %d shaped shares with budget %d", second, users, budget)
				}
				for user, got := range policy.Rates {
					if got != (Rate{Subscription: ids[user], BytesPerSecond: Bytes(share(user))}) {
						t.Fatalf("second %d: subscription %s rate = %v, want %d", second, ids[user], got, share(user))
					}
				}
			}
			want := Usage{ValidIntervals: ticks, LastEndNS: ticks * TickNS, TechnicalB: Bytes(ticks * technicalB)}
			for user, id := range ids {
				want.Subscriptions = append(want.Subscriptions, SubscriptionUsage{id, Bytes(share(user) * (ticks - firstShaped))})
			}
			checkedUsage(t, scheduler, key, want)
		})
	}
}
