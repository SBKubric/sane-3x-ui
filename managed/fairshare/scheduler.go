// Package fairshare computes local, per-direction rate policy from complete
// one-second samples. It does not apply the policy or make admission decisions.
package fairshare

import (
	"errors"
	"fmt"
	"slices"
	"sync"
)

// TickNS is the duration of a sample in nanoseconds.
const TickNS = 1_000_000_000

const (
	windowTicks = 5
	entryPct    = 90
	entryTicks  = 3
	exitPct     = 70
	exitTicks   = 5
)

// Direction is relative to the client.
type Direction string

const (
	Up   Direction = "up"
	Down Direction = "down"
)

// Key scopes all policy and telemetry state to one chain and direction.
type Key struct {
	Chain     string
	Direction Direction
}

// Scope identifies the assigned real of a chain in the selected direction.
type Scope struct {
	Key  Key
	Real string
}

// Protocol identifies the authenticated measurement namespace of an alias.
type Protocol string

const (
	VLESS Protocol = "VLESS"
	AWG   Protocol = "AWG"
	WG    Protocol = "WG"
)

// Alias names a local identity within one protocol. Names need not be unique
// across protocols.
type Alias struct {
	Protocol Protocol
	Name     string
}

// Binding maps an authenticated alias to a canonical subscription identity,
// not a bearer token. A technical binding must explicitly set Technical and
// leave Subscription empty; a user binding must set Subscription instead.
type Binding struct {
	Alias        Alias
	Subscription string
	Technical    bool
}

// DirectionConfig declares payload capacity and the complete alias set for one
// scope. Up and down may have different capacities but must use the same real.
type DirectionConfig struct {
	Scope       Scope
	CapacityBps Amount
	Bindings    []Binding
}

// AliasRead includes fresh offered bytes (including blocked attempts), observed
// achieved bytes and the separately counted eligible backlog at interval start.
// Multiple flows of this alias must be aggregated once at the measurement seam.
type AliasRead struct {
	Alias     Alias
	OfferedB  Amount
	AchievedB Amount
	BacklogB  Amount
	Queued    bool
}

// Frame covers [EndNS-TickNS, EndNS) on the caller's monotonic clock in the
// declared payload scale. A complete frame contains one row per binding,
// including explicit zero rows for idle aliases.
type Frame struct {
	Scope    Scope
	EndNS    uint64
	Reads    []AliasRead
	Complete bool
}

type Health string

const (
	StartupDegraded Health = "startup_degraded"
	HoldLastSafe    Health = "hold_last_safe"
	Ready           Health = "ready"
)

type Reason string

const (
	WarmingWindow     Reason = "warming_window"
	InvalidTick       Reason = "invalid_tick"
	ClockNonmonotonic Reason = "clock_nonmonotonic"
	OffGrid           Reason = "off_grid"
	TickGap           Reason = "tick_gap"
	MissingFrame      Reason = "missing_frame"
	WrongScope        Reason = "wrong_scope"
	UnalignedSample   Reason = "unaligned_sample"
	PartialFrame      Reason = "partial_frame"
)

type Mode string

const (
	Unshaped Mode = "unshaped"
	Shaped   Mode = "shaped"
)

// Rate is the aggregate rate for one subscription across all its aliases.
type Rate struct {
	Subscription   string
	BytesPerSecond Amount
}

// Policy gives a computed budget and rates, not an acknowledgement that they
// were applied. Rates are ordered by canonical ID, and absent in Unshaped mode.
type Policy struct {
	Mode      Mode
	BudgetBps Amount
	Rates     []Rate
}

// Decision is a detached snapshot. A nil Policy means that no policy has yet
// been established, never an instruction to unshape or deny. HoldLastSafe
// preserves the preceding policy and reports the reason separately.
type Decision struct {
	Health Health
	Reason Reason // empty when Ready
	Policy *Policy
}

// SubscriptionUsage counts observed served payload bytes across a subscription's
// aliases. It is not a debit, reservation, or claim that a policy was applied.
type SubscriptionUsage struct {
	Subscription string
	AchievedB    Amount
}

// Usage is a detached, cumulative snapshot since New, for accepted frames only
// (including warm-up). Missing intervals contribute nothing; ValidIntervals and
// LastEndNS describe the observations, not the elapsed lifetime of the scope.
// Subscriptions contains all configured users, ordered by canonical ID.
type Usage struct {
	ValidIntervals uint64
	LastEndNS      uint64
	TechnicalB     Amount
	Subscriptions  []SubscriptionUsage
}

// ErrUnknownScope indicates a caller selected a key absent from configuration.
var ErrUnknownScope = errors.New("fairshare: unknown chain/direction")

// Scheduler maintains independent in-memory state per configured scope. Use
// New to configure it; calls for the same scope must be submitted in tick order.
// Calls for independent scopes can run concurrently.
type Scheduler struct {
	states map[Key]*directionState
}

// New validates declarations and owns a private copy of the configuration.
func New(configs []DirectionConfig) (*Scheduler, error) {
	scheduler := &Scheduler{states: make(map[Key]*directionState, len(configs))}
	reals := make(map[string]string)
	for i, config := range configs {
		key, real := config.Scope.Key, config.Scope.Real
		if key.Chain == "" || real == "" || (key.Direction != Up && key.Direction != Down) || config.CapacityBps.isZero() {
			return nil, fmt.Errorf("fairshare: invalid scope or capacity in config %d", i)
		}
		if assigned := reals[key.Chain]; scheduler.states[key] != nil || (assigned != "" && assigned != real) {
			return nil, fmt.Errorf("fairshare: expected one real per chain and one config per direction (config %d)", i)
		}
		state, err := newDirection(config)
		if err != nil {
			return nil, fmt.Errorf("fairshare: config %d: %w", i, err)
		}
		reals[key.Chain], scheduler.states[key] = real, state
	}
	return scheduler, nil
}

// Step evaluates one scheduled tick using a complete sample or nil if missing.
// Sample faults are decisions, not errors; unknown keys return ErrUnknownScope
// and do not advance any state. The caller retains the frame and must not
// mutate it during the call. A decision cannot have served the closing sample.
func (s *Scheduler) Step(key Key, tickNS uint64, frame *Frame) (Decision, error) {
	d := s.states[key]
	if d == nil {
		return Decision{}, ErrUnknownScope
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.step(tickNS, frame), nil
}

// Usage snapshots accepted achieved bytes without resetting the counters.
func (s *Scheduler) Usage(key Key) (Usage, error) {
	d := s.states[key]
	if d == nil {
		return Usage{}, ErrUnknownScope
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.usage
	out.Subscriptions = slices.Clone(out.Subscriptions)
	return out, nil
}

type directionState struct {
	mu       sync.Mutex
	scope    Scope
	capacity Amount
	bindings map[Alias]bindingIndex
	users    []string // sorted canonical IDs
	seen     []bool
	samples  []sample
	active   []demand // scratch; rebuilt from samples each accepted frame
	usage    Usage

	highWaterNS, alignedTickNS uint64
	window                     [windowTicks]interval
	windowSize, next, streak   int
	policy                     *Policy
}

type bindingIndex struct {
	row, user int // user == -1 for a technical binding
}

type sample struct{ offered, achieved Amount }

type interval struct{ demand, budget Amount }

type frameTotals struct {
	interval
	technical Amount
	queued    bool
}

type demand struct {
	index  int // position in the canonically sorted output
	amount Amount
}

func newDirection(config DirectionConfig) (*directionState, error) {
	d := &directionState{scope: config.Scope, capacity: config.CapacityBps,
		bindings: make(map[Alias]bindingIndex, len(config.Bindings)), seen: make([]bool, len(config.Bindings))}
	users := make(map[string]int)
	for i, b := range config.Bindings {
		_, duplicate := d.bindings[b.Alias]
		if duplicate || b.Alias.Name == "" || b.Technical != (b.Subscription == "") ||
			(b.Alias.Protocol != VLESS && b.Alias.Protocol != AWG && b.Alias.Protocol != WG) {
			return nil, fmt.Errorf("invalid or duplicate alias binding at row %d", i)
		}
		d.bindings[b.Alias] = bindingIndex{row: i, user: -1}
		if !b.Technical {
			users[b.Subscription] = 0
		}
	}
	d.users = make([]string, 0, len(users))
	for id := range users {
		d.users = append(d.users, id)
	}
	slices.Sort(d.users)
	for i, id := range d.users {
		users[id] = i
	}
	for _, b := range config.Bindings {
		if !b.Technical {
			index := d.bindings[b.Alias]
			index.user = users[b.Subscription]
			d.bindings[b.Alias] = index
		}
	}
	d.samples = make([]sample, len(users))
	d.active = make([]demand, 0, len(users))
	for _, id := range d.users {
		d.usage.Subscriptions = append(d.usage.Subscriptions, SubscriptionUsage{Subscription: id})
	}
	return d, nil
}

func (d *directionState) step(tickNS uint64, frame *Frame) Decision {
	if reason := d.clockFault(tickNS); reason != "" {
		return d.fault(reason)
	}
	switch {
	case frame == nil:
		return d.fault(MissingFrame)
	case frame.Scope != d.scope:
		return d.fault(WrongScope)
	case frame.EndNS != tickNS:
		return d.fault(UnalignedSample)
	case !frame.Complete:
		return d.fault(PartialFrame)
	}
	now, ok := d.aggregate(frame.Reads)
	if !ok {
		return d.fault(PartialFrame)
	}
	if d.alignedTickNS == 0 {
		d.alignedTickNS = tickNS // only the first valid frame establishes the grid
	}
	// Commit the counters only after validating the entire frame.
	d.usage.ValidIntervals++
	d.usage.LastEndNS = tickNS
	d.usage.TechnicalB = d.usage.TechnicalB.add(now.technical)
	for i, s := range d.samples {
		usage := &d.usage.Subscriptions[i]
		usage.AchievedB = usage.AchievedB.add(s.achieved)
	}
	d.window[d.next] = now.interval
	d.next = (d.next + 1) % windowTicks
	if d.windowSize < windowTicks {
		d.windowSize++
	}
	if d.windowSize < windowTicks {
		return d.degraded(WarmingWindow)
	}

	var offered, usable Amount
	for _, interval := range d.window {
		offered, usable = offered.add(interval.demand), usable.add(interval.budget)
	}
	shaped := d.policy != nil && d.policy.Mode == Shaped
	numerator := offered.mul(100)
	var vote bool
	var threshold int
	if shaped {
		vote, threshold = !now.queued && numerator.Cmp(usable.mul(exitPct)) < 0, exitTicks
	} else {
		vote, threshold = !numerator.isZero() && numerator.Cmp(usable.mul(entryPct)) >= 0, entryTicks
	}
	if vote {
		d.streak++
	} else {
		d.streak = 0
	}
	if d.streak == threshold {
		shaped, d.streak = !shaped, 0
	}
	policy := &Policy{Mode: Unshaped, BudgetBps: now.budget}
	if shaped {
		policy.Mode = Shaped
		policy.Rates = d.allocate(now.budget)
	}
	d.policy = policy
	return d.decision(Ready, "")
}

func (d *directionState) clockFault(tickNS uint64) Reason {
	if tickNS < TickNS {
		return InvalidTick
	}
	if tickNS <= d.highWaterNS {
		return ClockNonmonotonic
	}
	d.highWaterNS = tickNS
	if d.alignedTickNS == 0 {
		return ""
	}
	elapsed := tickNS - d.alignedTickNS
	if elapsed%TickNS != 0 {
		return OffGrid
	}
	d.alignedTickNS = tickNS
	if elapsed != TickNS {
		return TickGap
	}
	return ""
}

func (d *directionState) fault(reason Reason) Decision {
	d.window = [windowTicks]interval{}
	d.windowSize, d.next, d.streak = 0, 0, 0
	return d.degraded(reason)
}

func (d *directionState) degraded(reason Reason) Decision {
	if d.policy == nil {
		return d.decision(StartupDegraded, reason)
	}
	return d.decision(HoldLastSafe, reason)
}

func (d *directionState) decision(health Health, reason Reason) Decision {
	out := Decision{Health: health, Reason: reason}
	if d.policy != nil {
		policy := *d.policy
		policy.Rates = slices.Clone(policy.Rates)
		out.Policy = &policy
	}
	return out
}

func (d *directionState) aggregate(reads []AliasRead) (frameTotals, bool) {
	if len(reads) != len(d.bindings) {
		return frameTotals{}, false
	}
	clear(d.samples)
	clear(d.seen)
	var technical Amount
	var queued bool
	for _, read := range reads {
		index, ok := d.bindings[read.Alias]
		if !ok || d.seen[index.row] {
			return frameTotals{}, false
		}
		d.seen[index.row] = true
		if index.user == -1 {
			technical = technical.add(read.AchievedB)
			continue
		}
		queued = queued || read.Queued || !read.BacklogB.isZero()
		s := &d.samples[index.user]
		s.offered = s.offered.add(read.OfferedB).add(read.BacklogB)
		s.achieved = s.achieved.add(read.AchievedB)
	}
	d.active = d.active[:0]
	var total Amount
	for i, s := range d.samples {
		value := s.offered
		if value.Cmp(s.achieved) < 0 {
			value = s.achieved
		}
		if !value.isZero() {
			d.active = append(d.active, demand{index: i, amount: value})
			total = total.add(value)
		}
	}
	var budget Amount
	if d.capacity.Cmp(technical) > 0 {
		budget = d.capacity.sub(technical)
	}
	return frameTotals{interval: interval{demand: total, budget: budget}, technical: technical, queued: queued}, true
}

// allocate is integer water filling. Working in ascending demand reveals where
// all remaining subscriptions need at least one more unit than their equal
// share. Give the remainder to those subscriptions in canonical order.
func (d *directionState) allocate(budget Amount) []Rate {
	if len(d.active) == 0 {
		return nil
	}
	rates := make([]Rate, len(d.active))
	for i := range d.active {
		active := &d.active[i]
		rates[i].Subscription = d.users[active.index]
		active.index = i
	}
	slices.SortFunc(d.active, func(a, b demand) int { return a.amount.Cmp(b.amount) })
	remaining := budget
	for i, a := range d.active {
		share, extra := remaining.divmod(uint64(len(d.active) - i))
		if a.amount.Cmp(share) <= 0 {
			rates[a.index].BytesPerSecond = a.amount
			remaining = remaining.sub(a.amount)
			continue
		}
		unsatisfied := d.active[i:]
		if extra == 0 {
			for _, a := range unsatisfied {
				rates[a.index].BytesPerSecond = share
			}
		} else {
			slices.SortFunc(unsatisfied, func(a, b demand) int { return a.index - b.index })
			withExtra := share.add(Bytes(1))
			for j, a := range unsatisfied {
				value := share
				if uint64(j) < extra {
					value = withExtra
				}
				rates[a.index].BytesPerSecond = value
			}
		}
		break
	}
	return rates
}
