package governor

import (
	"context"
	"errors"

	f "github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
	c "github.com/coinman-dev/3ax-ui/v2/managed/fairshare/collector"
)

// Fixed sentinel errors; they never carry backend or customer data.
var (
	ErrInvalid    = errors.New("governor: invalid")
	ErrBusy       = errors.New("governor: busy")
	ErrUnverified = errors.New("governor: unverified")
	// ErrRefused means the executor definitively and permanently rejected a
	// command; nothing is in flight for it.
	ErrRefused = errors.New("governor: refused")
)

// Command is one compare-and-set rate change for one cell.
type Command struct {
	Scope      f.Scope
	Generation string
	EndNS      uint64
	Key        Key
	Before     Limit
	After      Limit
}

// Evidence is an executor's report about exactly one Command.
type Evidence struct {
	Command     Command
	State       c.ApplyState
	EffectiveNS uint64
}

// Executor applies and inspects single-cell commands. Inspect must never write.
//
// Executor obligations (the engine relies on them and cannot verify them):
//   - Generation fencing: a command whose Scope/Generation is not the
//     executor's current one must not change anything and must not be
//     reported as Confirmed.
//   - Compare-and-set: Apply changes a cell only if its live limit still equals
//     Command.Before; otherwise it must leave the cell untouched and must not
//     report Confirmed.
//   - Monotonic clocks: Evidence.EffectiveNS comes from a monotonic clock that
//     never moves backwards across commands and is not earlier than
//     Command.EndNS for a Confirmed result.
//   - Actual readback: Confirmed means the executor read the live limit back
//     from the backend and it equals Command.After (exact Unshaped flag and
//     Bps); a successful write call alone is not evidence. Inspect reports the
//     same readback without ever writing.
//   - Permanent rejection: Rejected (with EffectiveNS == 0) is only for a
//     definite, permanent refusal where nothing was changed and nothing can
//     still land later. Any uncertain outcome must be an error or a
//     non-Confirmed, non-Rejected state.
//   - Echo: Evidence.Command must repeat the received Command exactly.
//   - Cancellation: if the context is cancelled the result is treated as
//     unverified regardless of what is returned.
type Executor interface {
	Apply(context.Context, Command) (Evidence, error)
	Inspect(context.Context, Command) (Evidence, error)
}

// State is the outcome class of an engine operation.
type State string

const (
	Held      State = "held"
	Applied   State = "applied"
	Unchanged State = "unchanged"
	Partial   State = "partial"
	// Refused is terminal for a synchronous Apply: the executor definitively
	// rejected a command before any change was confirmed this tick, so nothing
	// changed and nothing is pending. It is returned with ErrRefused.
	Refused    State = "refused"
	Pending    State = "pending"
	Reconciled State = "reconciled"
)

// Status is a detached snapshot. Effective is the last confirmed limit per
// cell (not a claim about Pending). Desired is the last ready target.
type Status struct {
	State     State
	Effective []Cell
	Desired   []Cell
	Pending   *Command
}

type engine struct {
	scope      f.Scope
	generation string
	effective  []Cell
	desired    []Cell
	pending    *Command
	pendingIdx int // index into effective of the pending command's cell
	lastEff    uint64
	exec       Executor
}

func newEngine(scope f.Scope, generation string, initial []Cell, executor Executor) *engine {
	return &engine{scope: scope, generation: generation, effective: engineCopy(initial), exec: executor}
}

// engineCmd is a command bound to its validated roster index.
type engineCmd struct {
	idx int
	cmd Command
}

func engineCopy(in []Cell) []Cell {
	if in == nil {
		return nil
	}
	return append([]Cell(nil), in...)
}

// engineCmp orders limits; unshaped is infinity.
func engineCmp(a, b Limit) int {
	switch {
	case a.Unshaped && b.Unshaped:
		return 0
	case a.Unshaped:
		return 1
	case b.Unshaped:
		return -1
	}
	return a.Bps.Cmp(b.Bps)
}

// engineWellFormed reports whether an unshaped limit carries zero Bps.
func engineWellFormed(l Limit) bool {
	return !l.Unshaped || l.Bps.Cmp(f.Bytes(0)) == 0
}

// engineSameLimit is exact equality: same flag and same Bps.
func engineSameLimit(a, b Limit) bool {
	return engineWellFormed(a) && engineWellFormed(b) && a.Unshaped == b.Unshaped && a.Bps.Cmp(b.Bps) == 0
}

func engineSameCmd(a, b Command) bool {
	return a.Scope == b.Scope && a.Generation == b.Generation && a.EndNS == b.EndNS &&
		a.Key == b.Key && engineSameLimit(a.Before, b.Before) && engineSameLimit(a.After, b.After)
}

func (e *engine) status(state State) Status {
	s := Status{State: state, Effective: engineCopy(e.effective), Desired: engineCopy(e.desired)}
	if e.pending != nil {
		p := *e.pending
		s.State, s.Pending = Pending, &p
	}
	return s
}

// engineCall runs fn, converting panic into failure.
func engineCall(fn func() (Evidence, error)) (ev Evidence, ok bool) {
	defer func() {
		if recover() != nil {
			ev, ok = Evidence{}, false
		}
	}()
	var err error
	ev, err = fn()
	return ev, err == nil
}

// engineJudge classifies evidence: 1 confirmed, 0 definite rejection, -1 ambiguous.
func (e *engine) engineJudge(cmd Command, ev Evidence) int {
	if !engineSameCmd(ev.Command, cmd) {
		return -1
	}
	switch ev.State {
	case c.Confirmed:
		if ev.EffectiveNS >= cmd.EndNS && ev.EffectiveNS >= e.lastEff {
			return 1
		}
	case c.Rejected:
		if ev.EffectiveNS == 0 {
			return 0
		}
	}
	return -1
}

func (e *engine) engineConfirm(idx int, cmd Command, ev Evidence) {
	e.effective[idx].Limit = cmd.After
	e.lastEff = ev.EffectiveNS
}

func (e *engine) engineValid(target []Cell) bool {
	if len(target) != len(e.effective) {
		return false
	}
	for i, t := range target {
		if t.Key != e.effective[i].Key || (t.Limit.Unshaped && t.Limit.Bps.Cmp(f.Bytes(0)) != 0) {
			return false
		}
	}
	return true
}

func (e *engine) apply(ctx context.Context, endNS uint64, target []Cell) (Status, error) {
	if ctx == nil || e.exec == nil || !e.engineValid(target) {
		return e.status(Held), ErrInvalid
	}
	e.desired = engineCopy(target)
	if e.pending != nil {
		return e.status(Pending), ErrUnverified
	}
	var reduce, raise []engineCmd
	for i, t := range target {
		cur := e.effective[i]
		cmd := Command{Scope: e.scope, Generation: e.generation, EndNS: endNS, Key: t.Key, Before: cur.Limit, After: t.Limit}
		switch engineCmp(t.Limit, cur.Limit) {
		case -1:
			reduce = append(reduce, engineCmd{i, cmd})
		case 1:
			raise = append(raise, engineCmd{i, cmd})
		}
	}
	if len(reduce)+len(raise) == 0 {
		return e.status(Unchanged), nil
	}
	confirmed := 0
	for _, ec := range append(reduce, raise...) {
		cmd := ec.cmd
		if ctx.Err() != nil {
			return e.status(Partial), ErrUnverified
		}
		ev, ok := engineCall(func() (Evidence, error) { return e.exec.Apply(ctx, cmd) })
		// Cancellation after the call: the write may have landed, so quarantine.
		if !ok || ctx.Err() != nil {
			return e.enginePend(ec), ErrUnverified
		}
		switch e.engineJudge(cmd, ev) {
		case 1:
			e.engineConfirm(ec.idx, cmd, ev)
			confirmed++
		case 0:
			// Definite rejection: stop at once, nothing pending. Refused if
			// no change was confirmed this tick, Partial if some were.
			if confirmed == 0 {
				return e.status(Refused), ErrRefused
			}
			return e.status(Partial), ErrRefused
		default:
			return e.enginePend(ec), ErrUnverified
		}
	}
	return e.status(Applied), nil
}

func (e *engine) enginePend(ec engineCmd) Status {
	p := ec.cmd
	e.pending, e.pendingIdx = &p, ec.idx
	return e.status(Pending)
}

func (e *engine) resolve(ctx context.Context) (Status, error) {
	if e.pending == nil {
		return e.status(Held), nil
	}
	if ctx == nil || ctx.Err() != nil || e.exec == nil {
		return e.status(Pending), ErrUnverified
	}
	cmd := *e.pending
	ev, ok := engineCall(func() (Evidence, error) { return e.exec.Inspect(ctx, cmd) })
	if !ok || ctx.Err() != nil {
		return e.status(Pending), ErrUnverified
	}
	switch e.engineJudge(cmd, ev) {
	case 1:
		e.engineConfirm(e.pendingIdx, cmd, ev)
	case 0:
	default:
		return e.status(Pending), ErrUnverified
	}
	e.pending = nil
	return e.status(Reconciled), nil
}
