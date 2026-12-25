// Package accounting models E07 central escrow. This is a deterministic,
// in-memory simulation, not a wire decoder, authority source or durable store.
package accounting

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"sort"
	"sync"
	"time"
)

var (
	ErrInvalid     = errors.New("INVALID_SYNTAX")
	ErrScope       = errors.New("SCOPE_DENIED")
	ErrStale       = errors.New("STALE_REVISION")
	ErrConflict    = errors.New("CONFLICT")
	ErrIdempotency = errors.New("IDEMPOTENCY_CONFLICT")
	ErrUnavailable = errors.New("UNAVAILABLE")
	ErrOverflow    = fmt.Errorf("%w: accounting counter out of range", ErrConflict)
)

const (
	trancheCap = 256 << 20 // CE initial lab values; not wire limits.
	trancheTTL = time.Hour
)

// Issuer must come from an independently authenticated, assigned REAL context,
// not from a request body. The caller owns mTLS and decoding of CE v1.
type Issuer struct {
	Chain, Node, Assignment, Incarnation string
	Generation                           uint64
}

type streamKey struct{ chain, incarnation string }

func (i Issuer) stream() streamKey { return streamKey{i.Chain, i.Incarnation} }
func (i Issuer) valid() bool {
	return i.Chain != "" && i.Node != "" && i.Assignment != "" && i.Incarnation != ""
}

// Quota is finite by default, including zero. Unlimited requires Bytes == 0.
type Quota struct {
	Bytes     uint64
	Unlimited bool
}

// Policy mirrors inputs from the entitlement owner; it grants no catalog or
// profile write authority. AllowClaims gates new issuance, not local access.
// Do not mutate ExpiresAt during SetPolicy or AdvanceEpoch; neither retains
// the caller's pointer.
type Policy struct {
	Subscription string
	Epoch        uint64
	Quota        Quota
	AllowClaims  bool
	ExpiresAt    *time.Time // nil means no expiry; a non-nil zero is an absolute deadline
}

type ClaimRequest struct {
	Subscription string
	Epoch        uint64
	Key          string // already validated matching header/body key
	Desired      uint64
}

// Receipt is immutable, including the original close-authority revision and
// window. A receipt represents Used=0 even after subsequent ledger debits.
type Receipt struct {
	ID, Subscription, ETag string
	Epoch, Amount          uint64
	Issuer                 Issuer
	NotBefore, NotAfter    time.Time
	Revision               uint64
}

type ClaimResult struct {
	Pending bool // CE RESERVED_PENDING, with no grant or precondition token
	Grant   Receipt
}

type RealBalance struct {
	Chain, Node           string
	Reserved, Quarantined uint64
}

type Balance struct {
	Quota                        Quota
	Spent, Reserved, Quarantined uint64
	Available                    *uint64 // nil for unlimited; pointer to a detached value otherwise
	ByReal                       []RealBalance
}

type policyKey struct {
	subscription string
	epoch        uint64
}

type streamState struct {
	issuer Issuer
	online bool
	cursor uint64
}

type credentialKey struct {
	stream streamKey
	local  string
}

type bindingKey struct {
	credentialKey
	epoch uint64
}

type scopeKey struct {
	stream       streamKey
	subscription string
}

type bucket struct {
	quota       Quota
	allowClaims bool
	expiresAt   time.Time
	hasExpiry   bool
	spent       uint64
}

type grantState struct {
	receipt     Receipt
	used        uint64
	lastSeq     uint64
	quarantined bool
	closed      bool
	stopRef     string
	checkpoint  FinalCheckpoint
}

type mutationKey struct {
	issuer Issuer
	key    string
}

type mutation struct {
	claim  ClaimRequest
	result ClaimResult
	close  CloseRequest
}

type state struct {
	nextGrant   uint64
	current     map[string]Issuer
	streams     map[streamKey]streamState
	credentials map[credentialKey]string
	bindings    map[bindingKey]bool
	scopes      map[scopeKey]uint64 // latest epoch independently bound to this REAL/subscription
	epochs      map[string]uint64
	buckets     map[policyKey]bucket
	grants      map[string]grantState
	mutations   map[mutationKey]mutation
	events      map[eventKey]Event
}

func initialState() state {
	return state{
		current: make(map[string]Issuer), streams: make(map[streamKey]streamState),
		credentials: make(map[credentialKey]string), bindings: make(map[bindingKey]bool), scopes: make(map[scopeKey]uint64),
		epochs: make(map[string]uint64), buckets: make(map[policyKey]bucket),
		grants: make(map[string]grantState), mutations: make(map[mutationKey]mutation), events: make(map[eventKey]Event),
	}
}

func (s state) clone() state {
	s.current = maps.Clone(s.current)
	s.streams = maps.Clone(s.streams)
	s.credentials = maps.Clone(s.credentials)
	s.bindings = maps.Clone(s.bindings)
	s.scopes = maps.Clone(s.scopes)
	s.epochs = maps.Clone(s.epochs)
	s.buckets = maps.Clone(s.buckets)
	s.grants = maps.Clone(s.grants)
	s.mutations = maps.Clone(s.mutations)
	s.events = maps.Clone(s.events)
	return s
}

// Escrow is the fake transaction boundary. Construct it with NewEscrow; do not
// copy it. All owner and agent commands serialize against one committed state.
type Escrow struct {
	mu sync.Mutex
	s  state
}

func NewEscrow() *Escrow { return &Escrow{s: initialState()} }

// Snapshot is an opaque, detached, in-process copy of committed state. It has
// no serialization or crash-durability guarantee. Restoring it copies the
// simulated state; it does not refresh authority or reverify evidence.
type Snapshot struct{ state *state }

func (e *Escrow) Snapshot() Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.s.clone()
	return Snapshot{state: &s}
}

func RestoreEscrow(snapshot Snapshot) (*Escrow, error) {
	if snapshot.state == nil {
		return nil, ErrInvalid
	}
	return &Escrow{s: snapshot.state.clone()}, nil
}

func transact[T any](e *Escrow, apply func(*state) (T, error)) (T, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	candidate := e.s.clone()
	result, err := apply(&candidate)
	if err != nil {
		var zero T
		return zero, err
	}
	e.s = candidate
	return result, nil
}

func (e *Escrow) update(apply func(*state) error) error {
	_, err := transact(e, func(s *state) (struct{}, error) { return struct{}{}, apply(s) })
	return err
}

// InstallReal and Bind mirror owner-verified identities and bindings; these are
// not agent actions. A stream and local credential are never rebound in place.
func (e *Escrow) InstallReal(issuer Issuer) error {
	return e.update(func(s *state) error { return s.installReal(issuer) })
}

func (s *state) installReal(issuer Issuer) error {
	if !issuer.valid() {
		return ErrInvalid
	}
	if current, ok := s.current[issuer.Chain]; ok {
		if current == issuer {
			return nil
		}
		return ErrConflict
	}
	if _, seen := s.streams[issuer.stream()]; seen {
		return ErrStale
	}
	for _, current := range s.current {
		if current.Node == issuer.Node {
			return ErrConflict
		}
	}
	for _, stream := range s.streams {
		prior := stream.issuer
		if prior.Chain == issuer.Chain && prior.Node == issuer.Node && prior.Assignment == issuer.Assignment && prior.Generation > issuer.Generation {
			return ErrStale
		}
	}
	s.streams[issuer.stream()] = streamState{issuer: issuer, online: true}
	s.current[issuer.Chain] = issuer
	return nil
}

func (e *Escrow) Bind(issuer Issuer, local, subscription string, epoch uint64) error {
	return e.update(func(s *state) error {
		if _, err := s.authorize(issuer); err != nil {
			return err
		}
		if local == "" || subscription == "" {
			return ErrInvalid
		}
		if current, ok := s.epochs[subscription]; !ok || current != epoch {
			return ErrStale
		}
		key := credentialKey{issuer.stream(), local}
		if existing, seen := s.credentials[key]; seen && existing != subscription {
			return ErrConflict
		}
		s.credentials[key] = subscription
		s.bindings[bindingKey{key, epoch}] = true
		s.scopes[scopeKey{issuer.stream(), subscription}] = epoch
		return nil
	})
}

func (s *state) authorize(issuer Issuer) (streamState, error) {
	current, found := s.current[issuer.Chain]
	stream, known := s.streams[issuer.stream()]
	if found && current == issuer {
		return stream, nil
	}
	if (known && stream.issuer == issuer) || (found && current.Node == issuer.Node) {
		return streamState{}, ErrStale
	}
	return streamState{}, ErrScope
}

// SetPolicy opens the initial epoch or patches a policy in the current epoch.
// Finite/unlimited conversion is not modeled as an in-place operation.
func (e *Escrow) SetPolicy(policy Policy) error {
	return e.update(func(s *state) error {
		if !policy.valid() {
			return ErrInvalid
		}
		if epoch, exists := s.epochs[policy.Subscription]; exists && epoch != policy.Epoch {
			return ErrStale
		}
		key := policyKey{policy.Subscription, policy.Epoch}
		b, exists := s.buckets[key]
		if exists && (b.quota.Unlimited != policy.Quota.Unlimited ||
			(policy.ExpiresAt != nil && s.hasSpendingRight(key, policy.ExpiresAt))) {
			return ErrConflict
		}
		s.writePolicy(key, policy, b.spent)
		_, err := s.balance(key)
		return err
	})
}

// AdvanceEpoch applies the owner's authorized reset after checking the old
// finite spending rights. The caller must fence any other (e.g. unlimited)
// admission rights externally, and owns authorization and renew idempotency.
func (e *Escrow) AdvanceEpoch(expected uint64, next Policy) error {
	return e.update(func(s *state) error {
		if !next.valid() {
			return ErrInvalid
		}
		current, exists := s.epochs[next.Subscription]
		if !exists || current != expected {
			return ErrStale
		}
		epoch, err := add(expected, 1)
		if err != nil {
			return err
		}
		if next.Epoch != epoch {
			return ErrStale
		}
		if s.hasSpendingRight(policyKey{next.Subscription, expected}, nil) {
			return ErrConflict
		}
		s.writePolicy(policyKey{next.Subscription, next.Epoch}, next, 0)
		return nil
	})
}

func (s *state) hasSpendingRight(key policyKey, deadline *time.Time) bool {
	for _, g := range s.grants {
		r := g.receipt
		if r.Subscription == key.subscription && r.Epoch == key.epoch && !g.closed && g.used < r.Amount &&
			g.stopRef == "" && (deadline == nil || r.NotAfter.After(*deadline)) {
			return true
		}
	}
	return false
}

func (p Policy) valid() bool {
	return p.Subscription != "" && (!p.Quota.Unlimited || p.Quota.Bytes == 0) &&
		(p.ExpiresAt == nil || timestampYearInRange(p.ExpiresAt.UTC()))
}

func (s *state) writePolicy(key policyKey, p Policy, spent uint64) {
	b := bucket{quota: p.Quota, allowClaims: p.AllowClaims, spent: spent}
	if p.ExpiresAt != nil {
		b.expiresAt, b.hasExpiry = p.ExpiresAt.UTC(), true
	}
	s.buckets[key] = b
	s.epochs[p.Subscription] = p.Epoch
}

func (e *Escrow) Claim(issuer Issuer, request ClaimRequest, now time.Time) (ClaimResult, error) {
	return transact(e, func(s *state) (ClaimResult, error) { return s.claim(issuer, request, now.UTC()) })
}

func (s *state) claim(issuer Issuer, request ClaimRequest, now time.Time) (ClaimResult, error) {
	// Resolve the subscription scope on the exact authenticated stream, even
	// if retired, before exposing a stale fence. Do not query the target policy
	// or the mutation log to determine scope.
	stream, known := s.streams[issuer.stream()]
	if !known || stream.issuer != issuer {
		return ClaimResult{}, ErrScope
	}
	boundEpoch, scoped := s.scopes[scopeKey{issuer.stream(), request.Subscription}]
	if !scoped {
		return ClaimResult{}, ErrScope
	}
	if s.current[issuer.Chain] != issuer {
		return ClaimResult{}, ErrStale
	}
	if request.Key == "" || request.Desired == 0 {
		return ClaimResult{}, ErrInvalid
	}
	if !stream.online {
		return ClaimResult{}, ErrUnavailable
	}
	key := mutationKey{issuer, request.Key}
	if prior, found := s.mutations[key]; found {
		if prior.claim != request {
			return ClaimResult{}, ErrIdempotency
		}
		return prior.result, nil
	}
	if s.epochs[request.Subscription] != request.Epoch {
		return ClaimResult{}, ErrStale
	}
	if boundEpoch != request.Epoch {
		return ClaimResult{}, ErrScope
	}
	for _, g := range s.grants {
		issuer := g.receipt.Issuer
		if !g.closed && g.receipt.Subscription == request.Subscription && s.current[issuer.Chain] != issuer {
			return ClaimResult{}, ErrUnavailable
		}
	}
	if !usableTime(now) {
		return ClaimResult{}, ErrUnavailable
	}
	bucketKey := policyKey{request.Subscription, request.Epoch}
	policy := s.buckets[bucketKey]
	if policy.quota.Unlimited || !policy.allowClaims || (policy.hasExpiry && !now.Before(policy.expiresAt)) {
		return ClaimResult{}, ErrConflict
	}
	b, err := s.balance(bucketKey)
	if err != nil {
		return ClaimResult{}, err
	}
	var result ClaimResult
	available := *b.Available // unlimited policy was rejected above
	if available == 0 {
		if b.Reserved == 0 && b.Quarantined == 0 {
			return ClaimResult{}, ErrConflict
		}
		result.Pending = true
	} else {
		next, err := add(s.nextGrant, 1)
		if err != nil {
			return ClaimResult{}, err
		}
		end := now.Add(trancheTTL)
		if policy.hasExpiry && policy.expiresAt.Before(end) {
			end = policy.expiresAt
		}
		if end.Year() > 9999 {
			return ClaimResult{}, ErrOverflow
		}
		id := fmt.Sprintf("sim-grant-%d", next)
		result.Grant = Receipt{
			ID: id, ETag: grantETag(id, 1), Subscription: request.Subscription, Epoch: request.Epoch,
			Amount: min(request.Desired, available, trancheCap), Issuer: issuer,
			NotBefore: now, NotAfter: end, Revision: 1,
		}
		s.nextGrant = next
		s.grants[result.Grant.ID] = grantState{receipt: result.Grant}
	}
	s.mutations[key] = mutation{claim: request, result: result}
	return result, nil
}

func (e *Escrow) Balance(subscription string, epoch uint64) (Balance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.s.balance(policyKey{subscription, epoch})
}

func (s *state) balance(key policyKey) (Balance, error) {
	bk, ok := s.buckets[key]
	if !ok {
		return Balance{}, ErrStale
	}
	b := Balance{Quota: bk.quota, Spent: bk.spent}
	if b.Quota.Unlimited {
		return b, nil
	}
	type realKey struct{ chain, node string }
	rows := make(map[realKey]RealBalance)
	for _, g := range s.grants {
		r := g.receipt
		if g.closed || r.Subscription != key.subscription || r.Epoch != key.epoch || g.used == r.Amount {
			continue
		}
		id := realKey{r.Issuer.Chain, r.Issuer.Node}
		row := rows[id]
		row.Chain, row.Node = id.chain, id.node
		remaining := r.Amount - g.used
		total, perReal := &b.Reserved, &row.Reserved
		if g.quarantined {
			total, perReal = &b.Quarantined, &row.Quarantined
		}
		n, err := add(*total, remaining)
		if err != nil {
			return Balance{}, err
		}
		*total = n
		*perReal += remaining // subset of the checked total
		rows[id] = row
	}
	held, err := add(b.Reserved, b.Quarantined)
	if err != nil {
		return Balance{}, err
	}
	accounted, err := add(b.Spent, held)
	if err != nil {
		return Balance{}, err
	}
	if accounted > b.Quota.Bytes {
		return Balance{}, ErrConflict
	}
	available := b.Quota.Bytes - accounted
	b.Available = &available
	for _, row := range rows {
		b.ByReal = append(b.ByReal, row)
	}
	sort.Slice(b.ByReal, func(i, j int) bool {
		a, z := b.ByReal[i], b.ByReal[j]
		return a.Chain < z.Chain || (a.Chain == z.Chain && a.Node < z.Node)
	})
	return b, nil
}

func add(a, b uint64) (uint64, error) {
	if math.MaxUint64-a < b {
		return 0, ErrOverflow
	}
	return a + b, nil
}

func usableTime(t time.Time) bool           { return !t.IsZero() && timestampYearInRange(t) }
func timestampYearInRange(t time.Time) bool { return t.Year() >= 0 && t.Year() <= 9999 }
