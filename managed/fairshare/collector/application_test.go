package collector

import (
	"context"
	"errors"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
)

func TestUnknownApplyRequiresExactReadbackAndNeverReplays(t *testing.T) {
	up := config("A", fairshare.Up, 101)
	down := config("A", fairshare.Down, 63)
	lostACK := errors.New("adapter response lost")
	var upCalls, downCalls, inspections int
	var pending Request
	adapter := fakeAdapter{
		apply: func(req Request) (Report, error) {
			if req.ID.Scope == down.Scope {
				downCalls++
				return confirmed(req)
			}
			upCalls++
			if req.ID.DecisionEndNS == 7*fairshare.TickNS {
				pending = req
				report, _ := confirmed(req) // positive-looking ACK with error is still unknown
				return report, lostACK
			}
			return confirmed(req)
		},
		inspect: func(req Request) (Report, error) {
			inspections++
			if req.ID != pending.ID || !equalPolicy(&req.Policy, &pending.Policy) {
				t.Fatalf("inspected a different request: %+v", req)
			}
			report, _ := confirmed(req)
			if inspections == 1 {
				report.ID.Scope = down.Scope
			} else {
				report.EffectiveNS += 1
			}
			return report, nil
		},
	}
	c := newCollector(t, adapter, up, down)
	for second := uint64(1); second <= 7; second++ {
		res := tick(t, c, up.Scope, second, observe(up.Scope, second))
		if second == 7 && (res.Decision.Policy.Mode != fairshare.Shaped || !res.Accepted ||
			res.Application.Receipt != nil || res.Application.State != Unknown || !errors.Is(res.Application.Err, lostACK)) {
			t.Fatalf("accepted sample or desired policy obscured uncertain apply: %+v", res)
		}
		oth := tick(t, c, down.Scope, second, observe(down.Scope, second))
		if second == 7 && (oth.Application.State != Confirmed || oth.Application.Receipt.ID.Scope != down.Scope ||
			oth.Application.Receipt.Policy.BudgetBps != fairshare.Bytes(53)) {
			t.Fatalf("upload uncertainty contaminated download: %+v", oth)
		}
	}
	up8 := observe(up.Scope, 8)
	// Demand moves only on the last tick; it yields a different desired policy
	// but cannot overwrite an unresolved application or its effective time.
	up8.Reads[1].OfferedB, up8.Reads[1].OpeningBacklogB, up8.Reads[1].AchievedB = 1, 0, 1
	up8.Reads[2].OfferedB, up8.Reads[2].AchievedB = 1, 1
	up8.Reads[3].OfferedB, up8.Reads[3].AchievedB = 1, 1
	res := tick(t, c, up.Scope, 8, up8)
	if res.Application.State != Unknown || res.Application.ID != pending.ID || res.Application.Receipt != nil ||
		res.Decision.Policy.Rates[0].BytesPerSecond != fairshare.Bytes(3) || upCalls != 2 || downCalls != 2 || inspections != 0 {
		t.Fatalf("blocked write lost identity or latest demand: %+v, calls %d/%d/%d", res, upCalls, downCalls, inspections)
	}
	if u := acceptedUsage(t, c, up.Scope.Key); u.ValidIntervals != 8 || u.Subscriptions[0].AchievedB != fairshare.Bytes(283) ||
		u.Subscriptions[1].AchievedB != fairshare.Bytes(16) {
		t.Fatalf("a closing decision or an unknown apply changed observed bytes: %+v", u)
	}
	ctx := context.Background()
	bad, err := c.Resolve(ctx, up.Scope.Key)
	if err != nil || bad.State != Unknown || bad.Receipt != nil || !errors.Is(bad.Err, ErrUnverifiedReport) {
		t.Fatalf("wrong-scope read-back accepted: %+v %v", bad, err)
	}
	good, err := c.Resolve(ctx, up.Scope.Key)
	if err != nil || good.State != Confirmed || good.Receipt == nil || good.Receipt.ID != pending.ID ||
		good.Receipt.EffectiveNS != 7*fairshare.TickNS+1 || good.Receipt.Policy.Rates[0].BytesPerSecond != fairshare.Bytes(46) {
		t.Fatalf("wrong read-back receipt: %+v %v", good, err)
	}
	if again, err := c.Resolve(ctx, up.Scope.Key); err != nil || again.State != NotAttempted || again.Receipt != nil {
		t.Fatalf("reissued confirmation: %+v %v", again, err)
	}
	// Mutating the caller's receipt must not change the retained policy.
	good.Receipt.Policy.Rates[0].BytesPerSecond = fairshare.Bytes(7)
	if res := tick(t, c, up.Scope, 9, observe(up.Scope, 9)); res.Application.State != Unchanged ||
		res.Application.Receipt != nil || inspections != 2 || upCalls != 2 {
		t.Fatalf("read-back or returned receipt caused a replay: %+v", res)
	}
}

func TestOnlyExactEffectiveConfirmationYieldsAReceipt(t *testing.T) {
	cfg := config("A", fairshare.Up, 101)
	for _, tc := range []struct {
		name string
		edit func(*Report)
	}{
		{"wrong real", func(r *Report) { r.ID.Scope.Real = "other" }},
		{"reused tick", func(r *Report) { r.ID.DecisionEndNS-- }},
		{"retroactive effective time", func(r *Report) { r.EffectiveNS-- }},
		{"no effective policy", func(r *Report) { r.Policy = nil }},
		{"changed target rate", func(r *Report) { r.Policy.Rates[0].BytesPerSecond = fairshare.Bytes(1) }},
		{"partial target", func(r *Report) { r.Policy.Rates = r.Policy.Rates[:1] }},
		{"implicit success", func(r *Report) { r.State = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			c := newCollector(t, fakeAdapter{apply: func(req Request) (Report, error) {
				attempts++
				report, _ := confirmed(req)
				if req.Policy.Mode == fairshare.Shaped {
					tc.edit(&report)
				}
				return report, nil
			}}, cfg)
			for second := uint64(1); second <= 9; second++ {
				res := tick(t, c, cfg.Scope, second, observe(cfg.Scope, second))
				if second >= 7 && (res.Application.State != Unknown || res.Application.Receipt != nil ||
					res.Application.ID.DecisionEndNS != 7*fairshare.TickNS || attempts != 2) {
					t.Fatalf("unverified confirmation escaped or retried at %d: %+v", second, res.Application)
				}
				if second == 7 && !errors.Is(res.Application.Err, ErrUnverifiedReport) {
					t.Fatalf("expected verification error, got %+v", res.Application)
				}
			}
		})
	}
}

func TestDefiniteRejectionDoesNotBecomeAReceipt(t *testing.T) {
	cfg := config("A", fairshare.Up, 101)
	var calls []ApplyID
	c := newCollector(t, fakeAdapter{apply: func(req Request) (Report, error) {
		calls = append(calls, req.ID)
		if req.ID.DecisionEndNS == 7*fairshare.TickNS {
			return Report{ID: req.ID, State: Rejected}, nil
		}
		return confirmed(req)
	}}, cfg)
	for second := uint64(1); second <= 8; second++ {
		res := tick(t, c, cfg.Scope, second, observe(cfg.Scope, second))
		if second == 7 && (res.Application.State != Rejected || res.Application.Receipt != nil || !res.Accepted) {
			t.Fatalf("rejected application was not distinguished from accepted input: %+v", res)
		}
		if second == 8 && (res.Application.State != Confirmed || res.Application.Receipt.ID.DecisionEndNS != 8*fairshare.TickNS) {
			t.Fatalf("definite rejection prevented a fresh application: %+v", res)
		}
	}
	if len(calls) != 3 || calls[1] == calls[2] {
		t.Fatalf("wanted two distinct shaped attempts, got %+v", calls)
	}
}

func TestCanceledCallsDoNotInventAnAdapterResult(t *testing.T) {
	cfg := config("A", fairshare.Up, 101)
	var calls int
	c := newCollector(t, fakeAdapter{apply: func(req Request) (Report, error) {
		calls++
		return Report{ID: req.ID, State: Unknown}, nil
	}}, cfg)
	for second := uint64(1); second <= 4; second++ {
		tick(t, c, cfg.Scope, second, observe(cfg.Scope, second))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := c.Tick(ctx, cfg.Scope.Key, 5*fairshare.TickNS, observe(cfg.Scope, 5))
	if err != nil || !got.Accepted || got.Application.State != NotAttempted || got.Application.Receipt != nil ||
		!errors.Is(got.Application.Err, context.Canceled) || calls != 0 {
		t.Fatalf("already canceled write was not skipped: %+v %v, calls %d", got, err, calls)
	}
	uncertain := tick(t, c, cfg.Scope, 6, observe(cfg.Scope, 6)).Application
	if uncertain.State != Unknown || uncertain.Receipt != nil || calls != 1 {
		t.Fatalf("adapter uncertainty was lost: %+v", uncertain)
	}
	app, err := c.Resolve(ctx, cfg.Scope.Key)
	if err != nil || app.State != Unknown || app.ID != uncertain.ID || app.Receipt != nil || !errors.Is(app.Err, context.Canceled) {
		t.Fatalf("canceled read-back changed uncertainty: %+v %v", app, err)
	}
}
