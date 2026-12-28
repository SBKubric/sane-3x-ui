package collector

import (
	"context"
	"errors"
	"slices"

	"github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
)

// Adapter owns local rate-policy writes and read-back, not usage accounting.
// At most one call is in flight per scope, and calls can be concurrent across
// scopes. Callbacks targeting a busy scope see Unknown with ErrAdapterBusy,
// not another adapter call. The adapter must coordinate any underlying
// sub-budgets so reductions are confirmed before increases and confirm only
// the complete aggregate policy.
type Adapter interface {
	Apply(context.Context, Request) (Report, error)
	// Inspect is read-only. Report Rejected only when the pending request had
	// no effect and cannot later take effect; partial or unproved state is Unknown.
	Inspect(context.Context, Request) (Report, error)
}

// ApplyID binds a local request to its scope and the closing decision tick in
// this collector's monotonic generation. It is not a wire or durable ID.
type ApplyID struct {
	Scope         fairshare.Scope
	DecisionEndNS uint64
}

// Request asks for replacement of one scope's aggregate policy. It must not be
// effective before ID.DecisionEndNS and is never credit for the closing sample.
type Request struct {
	ID     ApplyID
	Policy fairshare.Policy
}

func (r Request) detached() Request {
	r.Policy = copyPolicy(r.Policy)
	return r
}

type ApplyState string

const (
	NotAttempted ApplyState = "not_attempted"
	Unchanged    ApplyState = "unchanged"
	Confirmed    ApplyState = "confirmed"
	Rejected     ApplyState = "rejected"
	Unknown      ApplyState = "unknown"
)

// Report is adapter evidence. Confirmed requires the actual effective policy,
// exact ID and its effective monotonic time. Rejected requires the exact ID
// and guarantees no effect or later application (Policy nil, EffectiveNS 0).
// Unknown is safe when evidence is unavailable. An error is always ambiguous,
// even if accompanied by a success-looking report.
type Report struct {
	ID          ApplyID
	State       ApplyState
	EffectiveNS uint64
	Policy      *fairshare.Policy
}

// Receipt is emitted only for an adapter-confirmed application, never for
// accepted telemetry, an unchanged policy, or an unresolved outcome.
type Receipt struct {
	ID          ApplyID
	EffectiveNS uint64
	Policy      fairshare.Policy
}

// Application reports the result of a policy operation. ID is present for a
// confirmed, rejected or unknown attempt, including the unresolved attempt
// that blocks subsequent writes. Err is diagnostic, not proof of no effect.
type Application struct {
	State   ApplyState
	ID      ApplyID
	Receipt *Receipt
	Err     error
}

// ErrUnverifiedReport indicates a claimed outcome that could not be tied to the
// exact pending request.
var ErrUnverifiedReport = errors.New("fairshare collector: unverified adapter report")

// ErrAdapterBusy marks an operation skipped because the same scope already has
// an adapter call in flight. Its Application.ID identifies that call.
var ErrAdapterBusy = errors.New("fairshare collector: adapter call in flight")

func (s *scopeState) busy() Application {
	return Application{State: Unknown, ID: s.pending.ID, Err: ErrAdapterBusy}
}

// runAdapter owns the in-flight reservation made under mu. No other operation
// may change pending until the call returns and its report is handled under mu.
func (s *scopeState) runAdapter(ctx context.Context, req *Request, call func(context.Context, Request) (Report, error)) Application {
	returned := false
	defer func() {
		if !returned {
			// An interrupted call gives no proof of outcome. Keep pending for
			// read-back if the caller recovers from an adapter panic.
			s.mu.Lock()
			s.inFlight = false
			s.mu.Unlock()
		}
	}()
	report, err := call(ctx, req.detached())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight = false
	returned = true
	return s.finish(report, err)
}

func (s *scopeState) finish(report Report, err error) Application {
	req := s.pending
	if err != nil {
		return Application{State: Unknown, ID: req.ID, Err: err}
	}
	if report.State == Unknown {
		return Application{State: Unknown, ID: req.ID}
	}
	if report.ID == req.ID {
		switch {
		case report.State == Confirmed && report.EffectiveNS >= req.ID.DecisionEndNS && equalPolicy(&req.Policy, report.Policy):
			s.pending, s.confirmed = nil, &req.Policy
			return Application{State: Confirmed, ID: req.ID,
				Receipt: &Receipt{ID: req.ID, EffectiveNS: report.EffectiveNS, Policy: copyPolicy(req.Policy)}}
		case report.State == Rejected && report.Policy == nil && report.EffectiveNS == 0:
			s.pending = nil
			return Application{State: Rejected, ID: req.ID}
		}
	}
	return Application{State: Unknown, ID: req.ID, Err: ErrUnverifiedReport}
}

func copyPolicy(p fairshare.Policy) fairshare.Policy {
	p.Rates = slices.Clone(p.Rates)
	return p
}

func equalPolicy(a, b *fairshare.Policy) bool {
	return a != nil && b != nil && a.Mode == b.Mode && a.BudgetBps.Cmp(b.BudgetBps) == 0 &&
		slices.EqualFunc(a.Rates, b.Rates, func(x, y fairshare.Rate) bool {
			return x.Subscription == y.Subscription && x.BytesPerSecond.Cmp(y.BytesPerSecond) == 0
		})
}
