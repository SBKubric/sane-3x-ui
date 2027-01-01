// Package governor locally applies a shared rate budget (not a finite byte
// quota) for one verified scope and monotonic generation.
package governor

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	c "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/collector"
)

// Governor is the sole writer for one scope and generation. Tick and Resolve
// are serialized by a non-blocking gate: a concurrent or reentrant call (for
// example from an Executor callback) returns a zero result and ErrBusy without
// consuming anything. The zero Governor is invalid (ErrInvalid).
type Governor struct {
	cfg  f.DirectionConfig
	col  *c.Collector
	eng  *engine
	busy atomic.Bool
}

// Result pairs the shadow collector's actual observation result (its
// Application is always NotAttempted) with the execution status.
type Result struct {
	Observation c.Result
	Execution   Status
}

// New validates cfg and owns copies of all inputs. initial must be the exact
// ordered roster baseline obtained independently from trusted executors; no
// cap is ever invented and no clean restart is assumed. Unshaped limits must
// carry zero Bps. Blank (incl. whitespace) generation, a nil or typed-nil
// executor, and a roster without user cells are rejected with ErrInvalid.
func New(cfg f.DirectionConfig, generation string, initial []Cell, executor Executor) (*Governor, error) {
	if strings.TrimSpace(generation) == "" || govNilExecutor(executor) {
		return nil, ErrInvalid
	}
	cfg.Bindings = slices.Clone(cfg.Bindings)
	col, err := c.New([]f.DirectionConfig{cfg}, nil)
	if err != nil {
		return nil, ErrInvalid
	}
	keys := roster(cfg)
	if len(keys) == 0 || len(keys) != len(initial) {
		return nil, ErrInvalid
	}
	zero := f.Bytes(0)
	for i, cell := range initial {
		if cell.Key != keys[i] || (cell.Limit.Unshaped && cell.Limit.Bps.Cmp(zero) != 0) {
			return nil, ErrInvalid
		}
	}
	return &Governor{cfg: cfg, col: col, eng: newEngine(cfg.Scope, generation, slices.Clone(initial), executor)}, nil
}

func govNilExecutor(e Executor) (nilish bool) {
	if e == nil {
		return true
	}
	defer func() {
		if recover() != nil {
			nilish = true
		}
	}()
	switch v := reflect.ValueOf(e); v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Chan, reflect.Slice, reflect.Interface, reflect.UnsafePointer:
		return v.IsNil()
	}
	return false
}

// govEnter performs API-entry checks and takes the gate.
func (g *Governor) govEnter(ctx context.Context) error {
	if g == nil || g.col == nil || g.eng == nil || ctx == nil || ctx.Err() != nil {
		return ErrInvalid
	}
	if !g.busy.CompareAndSwap(false, true) {
		return ErrBusy
	}
	return nil
}

// Tick feeds one scheduled observation (nil for a missing one) to the shadow
// collector and returns its actual result. Only a frame that is Ready,
// Accepted, free of observation error and carrying a non-nil policy is split
// and handed to the engine, with this very observation, even when the
// aggregate is unchanged. Any other frame never writes: the result carries
// Held (or Pending when unresolved) with the last confirmed caps and nil error.
// A Ready frame while a write is unresolved returns Pending, ErrUnverified
// without executor calls. If the ready policy cannot be split, nothing is
// written and ErrInvalid is returned. Executor errors are never surfaced;
// engine sentinels are returned as is. Nil receiver/context, a canceled
// context or a busy governor give a zero Result and ErrInvalid or ErrBusy.
func (g *Governor) Tick(ctx context.Context, endNS uint64, obs *c.Observation) (Result, error) {
	if err := g.govEnter(ctx); err != nil {
		return Result{}, err
	}
	defer g.busy.Store(false)

	res, err := g.col.Tick(ctx, g.cfg.Scope.Key, endNS, obs)
	if err != nil {
		return Result{}, ErrInvalid
	}
	d := res.Decision
	if d.Health != f.Ready || !res.Accepted || res.ObservationErr != nil || d.Policy == nil {
		return Result{Observation: res, Execution: g.eng.status(Held)}, nil
	}
	target, err := split(g.cfg, *d.Policy, obs)
	if err != nil {
		st := g.eng.status(Held)
		if st.State == Pending {
			return Result{Observation: res, Execution: st}, ErrUnverified
		}
		return Result{Observation: res, Execution: st}, ErrInvalid
	}
	st, err := g.eng.apply(ctx, endNS, target)
	return Result{Observation: res, Execution: st}, err
}

// Resolve inspects (read-only) the single unresolved command, if any. Without
// one it returns Held, nil. Exact terminal evidence yields Reconciled, nil for
// that one cell only (not policy success); ambiguity, mismatch or
// cancellation leaves Pending with ErrUnverified. It never replays a write.
func (g *Governor) Resolve(ctx context.Context) (Status, error) {
	if err := g.govEnter(ctx); err != nil {
		return Status{}, err
	}
	defer g.busy.Store(false)
	return g.eng.resolve(ctx)
}
