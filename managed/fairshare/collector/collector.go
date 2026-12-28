// Package collector bridges verified per-flow payload observations and the
// local fair-share scheduler. Only an injected adapter can confirm application.
package collector

import (
	"context"
	"sync"

	"github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
)

// Collector owns the real scheduler and serializes observation, calculation
// and application per scope. Use a single owner on an established monotonic
// generation, submitting observations in scheduled tick order per scope.
type Collector struct {
	scheduler *fairshare.Scheduler
	adapter   Adapter
	scopes    map[fairshare.Key]*scopeState
}

type scopeState struct {
	mu      sync.Mutex
	scope   fairshare.Scope
	aliases []fairshare.Alias
	byAlias map[fairshare.Alias]int

	confirmed *fairshare.Policy
	pending   *Request
	inFlight  bool // guarded by mu; implies pending != nil during the call
}

// New validates configuration using the scheduler and copies the alias roster.
// A nil adapter selects shadow mode: calculate policy but never apply it.
func New(configs []fairshare.DirectionConfig, adapter Adapter) (*Collector, error) {
	scheduler, err := fairshare.New(configs)
	if err != nil {
		return nil, err
	}
	c := &Collector{scheduler: scheduler, adapter: adapter, scopes: make(map[fairshare.Key]*scopeState, len(configs))}
	for _, cfg := range configs {
		s := &scopeState{scope: cfg.Scope, aliases: make([]fairshare.Alias, len(cfg.Bindings)), byAlias: make(map[fairshare.Alias]int, len(cfg.Bindings))}
		for i, b := range cfg.Bindings {
			s.aliases[i], s.byAlias[b.Alias] = b.Alias, i
		}
		c.scopes[cfg.Scope.Key] = s
	}
	return c, nil
}

// Result separates acceptance of a telemetry frame, computed policy, and
// application. Accepted never means applied. It also never publishes a volume
// event, even when the real scheduler accounted for a valid observation.
type Result struct {
	Accepted       bool
	ObservationErr error // assembly failures; see Decision.Reason for scheduler faults
	Decision       fairshare.Decision
	Application    Application
}

// Tick processes one scheduled observation. Pass nil for a missing reading;
// a bad snapshot is passed to the scheduler only as an incomplete frame, with
// no byte rows. Only a Ready decision can cause a write via Adapter. The caller
// owns obs and must not mutate it during this call. Unknown keys are errors and
// do not touch any scope; other failures are in the returned Result.
// If an adapter call is in flight on key, Tick reports ErrAdapterBusy in
// Application and does not consume the observation or timestamp.
func (c *Collector) Tick(ctx context.Context, key fairshare.Key, endNS uint64, obs *Observation) (Result, error) {
	s := c.scopes[key]
	if s == nil {
		return Result{}, fairshare.ErrUnknownScope
	}
	result, req, err := c.prepareTick(ctx, s, endNS, obs)
	if req != nil {
		result.Application = s.runAdapter(ctx, req, c.adapter.Apply)
	}
	return result, err
}

func (c *Collector) prepareTick(ctx context.Context, s *scopeState, endNS uint64, obs *Observation) (Result, *Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.inFlight {
		return Result{Application: s.busy()}, nil, nil
	}
	frame, observationErr := s.frame(endNS, obs)
	decision, err := c.scheduler.Step(s.scope.Key, endNS, frame)
	if err != nil {
		return Result{}, nil, err
	}
	result := Result{Decision: decision, ObservationErr: observationErr,
		Accepted: decision.Health == fairshare.Ready || decision.Reason == fairshare.WarmingWindow}

	switch {
	case s.pending != nil:
		result.Application = Application{State: Unknown, ID: s.pending.ID}
	case decision.Health != fairshare.Ready || c.adapter == nil:
		result.Application = Application{State: NotAttempted}
	case equalPolicy(s.confirmed, decision.Policy):
		result.Application = Application{State: Unchanged}
	case ctx.Err() != nil:
		result.Application = Application{State: NotAttempted, Err: ctx.Err()}
	default:
		req := &Request{ID: ApplyID{Scope: s.scope, DecisionEndNS: endNS}, Policy: copyPolicy(*decision.Policy)}
		s.pending, s.inFlight = req, true
		return result, req, nil
	}
	return result, nil, nil
}

// Resolve requests read-only evidence for an ambiguous application. It never
// replays a write, advances the scheduler, or emits a receipt for a request
// that was already resolved. Without exact evidence, the write remains fenced.
// An adapter call already in flight is reported as ErrAdapterBusy without inspection.
func (c *Collector) Resolve(ctx context.Context, key fairshare.Key) (Application, error) {
	s := c.scopes[key]
	if s == nil {
		return Application{}, fairshare.ErrUnknownScope
	}
	app, req := s.prepareInspect(ctx)
	if req != nil {
		app = s.runAdapter(ctx, req, c.adapter.Inspect)
	}
	return app, nil
}

func (s *scopeState) prepareInspect(ctx context.Context) (Application, *Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.inFlight {
		return s.busy(), nil
	}
	if s.pending == nil {
		return Application{State: NotAttempted}, nil
	}
	if err := ctx.Err(); err != nil {
		return Application{State: Unknown, ID: s.pending.ID, Err: err}, nil
	}
	s.inFlight = true
	return Application{}, s.pending
}
