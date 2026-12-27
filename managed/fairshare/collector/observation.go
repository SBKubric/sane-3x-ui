package collector

import (
	"errors"
	"math/big"

	"github.com/coinman-dev/3ax-ui/v2/managed/fairshare"
)

// Interval is a half-open payload-measurement window on the caller's monotonic
// clock. StartNS must be exactly one scheduler tick before EndNS.
type Interval struct {
	Scope          fairshare.Scope
	StartNS, EndNS uint64
}

// Flow identifies one authenticated flow in an interval. IDs must be unique
// within the interval across all aliases and protocols in its scope.
type Flow struct {
	ID    string
	Alias fairshare.Alias
}

// FlowRead contains verified deltas in bytes, in the same payload scale as the
// capacity. OfferedB is newly offered demand only; OpeningBacklogB is eligible
// backlog at StartNS, not the queue at EndNS. AchievedB cannot exceed their sum.
type FlowRead struct {
	Flow            Flow
	Interval        Interval
	OfferedB        uint64
	AchievedB       uint64
	OpeningBacklogB uint64
	Queued          bool
}

// Observation is a snapshot from a trusted measurement source. Expected is the
// independent inventory of all flows eligible during Interval, including new or
// closing flows and technical traffic. An explicitly empty inventory represents
// verified idleness; nil, incomplete, unaligned or missing rows are not idle.
// Complete attests that the source checked coverage and counter continuity for
// the whole interval; the collector does not infer either from the reads.
type Observation struct {
	Interval Interval
	Complete bool
	Expected []Flow
	Reads    []FlowRead
}

var (
	ErrObservationScope  = errors.New("fairshare collector: observation scope mismatch")
	ErrObservationWindow = errors.New("fairshare collector: observation window mismatch")
	ErrIncomplete        = errors.New("fairshare collector: incomplete flow coverage")
	ErrFlowIdentity      = errors.New("fairshare collector: unknown or mismatched flow identity")
	ErrDuplicateFlow     = errors.New("fairshare collector: duplicate flow identity")
	ErrImpossibleFlow    = errors.New("fairshare collector: achieved bytes exceed new offers plus opening backlog")
)

type flowClaim struct {
	index int
	seen  bool
}

type aliasTotals struct {
	offered, achieved, backlog big.Int
	queued                     bool
}

func (s *scopeState) frame(endNS uint64, obs *Observation) (*fairshare.Frame, error) {
	if obs == nil {
		return nil, nil // the scheduler reports a missing scheduled frame
	}
	iv := obs.Interval
	frame := &fairshare.Frame{Scope: iv.Scope, EndNS: iv.EndNS}
	if iv.Scope != s.scope {
		return frame, ErrObservationScope
	}
	if iv.EndNS != endNS || iv.EndNS < fairshare.TickNS || iv.StartNS != iv.EndNS-fairshare.TickNS {
		return frame, ErrObservationWindow
	}
	if !obs.Complete || obs.Expected == nil || len(obs.Expected) != len(obs.Reads) {
		return frame, ErrIncomplete
	}

	claims := make(map[string]flowClaim, len(obs.Expected))
	for _, flow := range obs.Expected {
		index, ok := s.byAlias[flow.Alias]
		if !ok || flow.ID == "" {
			return frame, ErrFlowIdentity
		}
		if _, duplicate := claims[flow.ID]; duplicate {
			return frame, ErrDuplicateFlow
		}
		claims[flow.ID] = flowClaim{index: index}
	}

	totals := make([]aliasTotals, len(s.aliases))
	var n big.Int
	for _, read := range obs.Reads {
		if read.Interval.Scope != iv.Scope {
			return frame, ErrObservationScope
		}
		if read.Interval != iv {
			return frame, ErrObservationWindow
		}
		claim, ok := claims[read.Flow.ID]
		if !ok || s.aliases[claim.index] != read.Flow.Alias {
			return frame, ErrFlowIdentity
		}
		if claim.seen {
			return frame, ErrDuplicateFlow
		}
		claim.seen = true
		claims[read.Flow.ID] = claim
		// Check each flow before aggregation. A different flow's unused demand
		// must not mask overdelivery. Subtraction avoids uint64 overflow.
		if read.AchievedB > read.OfferedB && read.AchievedB-read.OfferedB > read.OpeningBacklogB {
			return frame, ErrImpossibleFlow
		}
		t := &totals[claim.index]
		t.offered.Add(&t.offered, n.SetUint64(read.OfferedB))
		t.achieved.Add(&t.achieved, n.SetUint64(read.AchievedB))
		t.backlog.Add(&t.backlog, n.SetUint64(read.OpeningBacklogB))
		t.queued = t.queued || read.Queued
	}

	frame.Reads = make([]fairshare.AliasRead, len(s.aliases))
	for i, alias := range s.aliases {
		t := &totals[i]
		frame.Reads[i] = fairshare.AliasRead{Alias: alias, OfferedB: amount(&t.offered),
			AchievedB: amount(&t.achieved), BacklogB: amount(&t.backlog), Queued: t.queued}
	}
	frame.Complete = true
	return frame, nil
}

func amount(n *big.Int) fairshare.Amount {
	if n.IsUint64() {
		return fairshare.Bytes(n.Uint64())
	}
	a, err := fairshare.ParseAmount(n.String()) // nonnegative integer by construction
	if err != nil {
		panic(err)
	}
	return a
}
