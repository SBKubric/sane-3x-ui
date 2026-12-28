package collector

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
)

func TestApplyCallbacksReturnBusyWithoutConsumingTick(t *testing.T) {
	testAdapterCallbacks(t, false)
}

func TestInspectCallbacksReturnBusyWithoutConsumingTick(t *testing.T) {
	testAdapterCallbacks(t, true)
}

func testAdapterCallbacks(t *testing.T, duringInspect bool) {
	t.Helper()
	up := config("A", fairshare.Up, 101).Scope
	down := config("A", fairshare.Down, 63).Scope
	ctx := context.Background()
	entered := make(chan ApplyID, 2)
	startCallbacks := make(chan struct{})
	releaseReport := make(chan struct{})
	type reentry struct {
		own                   ApplyID
		crossResolve, resolve Application
		duplicate, next       Result
		errs                  [4]error
	}
	callbacks := make(chan reentry, 2)
	var c *Collector
	var applies, inspects atomic.Int32
	callback := func(req Request) (Report, error) {
		entered <- req.ID
		<-startCallbacks
		own := req.ID.Scope
		other := up
		if own == up {
			other = down
		}
		test := reentry{own: req.ID}
		// Each adapter calls the other occupied scope synchronously. Then also
		// enter its own scope, and try a real future observation on the peer.
		test.crossResolve, test.errs[0] = c.Resolve(ctx, other.Key)
		test.resolve, test.errs[1] = c.Resolve(ctx, own.Key)
		test.duplicate, test.errs[2] = c.Tick(ctx, own.Key, 5*fairshare.TickNS, observe(own, 5))
		test.next, test.errs[3] = c.Tick(ctx, other.Key, 6*fairshare.TickNS, observe(other, 6))
		callbacks <- test
		<-releaseReport
		return confirmed(req)
	}
	c = newCollector(t, fakeAdapter{
		apply: func(req Request) (Report, error) {
			applies.Add(1)
			if req.ID.DecisionEndNS != 5*fairshare.TickNS {
				return confirmed(req)
			}
			if duringInspect {
				return Report{ID: req.ID, State: Unknown}, nil
			}
			return callback(req)
		},
		inspect: func(req Request) (Report, error) {
			inspects.Add(1)
			if !duringInspect || inspects.Load() > 2 {
				return Report{ID: req.ID, State: Unknown}, nil
			}
			return callback(req)
		},
	}, config("A", fairshare.Up, 101), config("A", fairshare.Down, 63))

	type completion struct {
		scope fairshare.Scope
		app   Application
		err   error
	}
	done := make(chan completion, 2)
	for _, scope := range []fairshare.Scope{up, down} {
		for second := uint64(1); second <= 4; second++ {
			tick(t, c, scope, second, observe(scope, second))
		}
		if duringInspect {
			if res := tick(t, c, scope, 5, observe(scope, 5)); !res.Accepted || res.Application.State != Unknown || res.Application.Receipt != nil {
				t.Fatalf("no unresolved request to inspect: %+v", res)
			}
		}
		go func() {
			if duringInspect {
				app, err := c.Resolve(ctx, scope.Key)
				done <- completion{scope, app, err}
			} else {
				res, err := c.Tick(ctx, scope.Key, 5*fairshare.TickNS, observe(scope, 5))
				done <- completion{scope, res.Application, err}
			}
		}()
	}
	for range 2 {
		waitCallback(t, entered, "both adapter calls to enter")
	}
	close(startCallbacks)
	// Do not release either adapter until BOTH synchronous callbacks return.
	// Timeouts only bound a failure; the barriers establish the interleaving.
	for range 2 {
		got := waitCallback(t, callbacks, "cross-scope callbacks while both adapter calls are in flight")
		for _, err := range got.errs {
			if err != nil {
				t.Fatalf("unexpected operation error: %v", err)
			}
		}
		other := up
		if got.own.Scope == up {
			other = down
		}
		atPeer := ApplyID{Scope: other, DecisionEndNS: got.own.DecisionEndNS}
		assertBusy(t, got.crossResolve, atPeer)
		assertBusy(t, got.resolve, got.own)
		assertBusy(t, got.duplicate.Application, got.own)
		assertBusy(t, got.next.Application, atPeer)
		for _, res := range []Result{got.duplicate, got.next} {
			if res.Accepted || res.ObservationErr != nil || res.Decision != (fairshare.Decision{}) {
				t.Fatalf("busy call returned an observation decision: %+v", res)
			}
		}
	}
	var wantInspects int32
	if duringInspect {
		wantInspects = 2
	}
	if applies.Load() != 2 || inspects.Load() != wantInspects {
		t.Fatalf("nested adapter call: apply=%d inspect=%d", applies.Load(), inspects.Load())
	}
	for _, scope := range []fairshare.Scope{up, down} {
		u := acceptedUsage(t, c, scope.Key)
		if u.ValidIntervals != 5 || u.LastEndNS != 5*fairshare.TickNS || u.Subscriptions[0].AchievedB != fairshare.Bytes(200) {
			t.Fatalf("busy callback consumed or corrupted a frame: %+v", u)
		}
	}
	close(releaseReport)
	for range 2 {
		got := waitCallback(t, done, "original adapter call to finish")
		want := ApplyID{Scope: got.scope, DecisionEndNS: 5 * fairshare.TickNS}
		if got.err != nil || got.app.State != Confirmed || got.app.Receipt == nil || got.app.Receipt.ID != want {
			t.Fatalf("original call lost its exact confirmation: %+v", got)
		}
	}
	for _, scope := range []fairshare.Scope{up, down} {
		if app, err := c.Resolve(ctx, scope.Key); err != nil || app.State != NotAttempted || app.Receipt != nil {
			t.Fatalf("confirmed operation was replayed: %+v %v", app, err)
		}
		// The rejected next tick can be submitted once after the adapter returns.
		if res := tick(t, c, scope, 6, observe(scope, 6)); !res.Accepted || res.Decision.Health != fairshare.Ready ||
			res.Application.State != Unchanged || res.Application.Receipt != nil {
			t.Fatalf("busy callback advanced the clock, or confirmation was lost: %+v", res)
		}
		if res := tick(t, c, scope, 7, observe(scope, 7)); !res.Accepted || res.Application.Receipt == nil ||
			res.Application.Receipt.Policy.Mode != fairshare.Shaped || res.Application.Receipt.ID.DecisionEndNS != 7*fairshare.TickNS {
			t.Fatalf("next changed policy could not be applied: %+v", res)
		}
		if u := acceptedUsage(t, c, scope.Key); u.ValidIntervals != 7 || u.Subscriptions[0].AchievedB != fairshare.Bytes(280) {
			t.Fatalf("busy callback duplicated observed bytes: %+v", u)
		}
	}
	if applies.Load() != 4 || inspects.Load() != wantInspects {
		t.Fatalf("unexpected adapter replay: apply=%d inspect=%d", applies.Load(), inspects.Load())
	}
}

func assertBusy(t *testing.T, got Application, want ApplyID) {
	t.Helper()
	if got.State != Unknown || got.Err != ErrAdapterBusy || got.ID != want || got.Receipt != nil {
		t.Fatalf("want busy unresolved request %+v, got %+v", want, got)
	}
}

func waitCallback[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case value := <-ch:
		return value
	case <-timer.C:
		t.Fatalf("deadlock waiting for %s", what)
		var zero T
		return zero
	}
}
