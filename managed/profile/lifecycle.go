// Package profile models the local, managed REAL profile lifecycle. It is not
// wired to standalone, agent transport, production runtimes or feed rendering.
package profile

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	ErrScope        = errors.New("profile scope denied")
	ErrStale        = errors.New("stale profile fence")
	ErrConflict     = errors.New("invalid or conflicting profile intent")
	ErrNotReady     = errors.New("profile transition not ready")
	ErrPolicy       = errors.New("profile policy or evidence window does not permit the transition")
	ErrRuntime      = errors.New("local profile runtime failed")
	ErrVerification = errors.New("local profile outcome not verified")
	ErrUnavailable  = errors.New("protected profile descriptor unavailable")
)

type Access string

const (
	Allow Access = "ALLOW"
	Deny  Access = "DENY"
)

// ProfileScope is the closed CE profile identity used by CF.
type ProfileScope struct {
	ProfileID      string `json:"profileId"`
	SubscriptionID string `json:"subscriptionId"`
	ChainID        string `json:"chainId"`
	Protocol       string `json:"protocol"`
	Role           string `json:"role"`
}

// RealScope is supplied by the trusted local assignment owner, not inferred
// from desired or claimed by an agent payload.
type RealScope struct {
	NodeID, ChainID, AssignmentID, Generation, AgentIncarnation string
	Role, Status                                                string
}

// Key identifies a resolved issued AND current intent in one assigned REAL.
// Revision fields are independent canonical decimal strings, not Go numbers.
type Key struct {
	Real                                                             RealScope
	Scope                                                            ProfileScope
	OperationID, DesiredRevision, DocumentRevision, TopologyRevision string
	ProfileGeneration, EntitlementRevision, RevocationRevision       string
}

// Intent is the owner's local projection of a prevalidated CE intent or
// tombstone, not an added wire type. QuotaBytes is empty only for CE null;
// Restricted reports the presence of any disable reason. ExpiresAt is nil
// when no absolute deadline is present; a non-nil zero time is a deadline.
// The expiry and evidence window come from trusted owner context.
type Intent struct {
	Key                       Key
	Access                    Access
	Tombstone                 bool
	EntitlementSubscriptionID string
	Enabled, Restricted       bool
	Deferred                  bool
	QuotaBytes                string
	ExpiresAt                 *time.Time
	IssuedAt, ValidUntil      time.Time
}

// owningExpiry detaches the deadline from the caller or runtime.
func (in Intent) owningExpiry() Intent {
	if in.ExpiresAt != nil {
		deadline := in.ExpiresAt.UTC()
		in.ExpiresAt = &deadline
	}
	return in
}

func (in Intent) sameAs(other Intent) bool {
	left, right := in.ExpiresAt, other.ExpiresAt
	in.ExpiresAt, other.ExpiresAt = nil, nil
	if in != other {
		return false
	}
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

// ConfigBinding is independently resolved by the owner from the protected CF
// registry. It carries no credential material; zero means no binding.
type ConfigBinding struct {
	Key       Key
	ConfigRef string
}

// Attempt distinguishes a fresh disabled stage from a previous failed attempt
// at the same owner fence. It is local-only, never an ACK field.
type Attempt struct {
	Key   Key
	token *byte
}

// Runtime is a synchronous, in-process seam. Disable must close and clear
// only the named slot, including partially applied state, without failure.
// StageDisabled, Apply and Verify must leave access disabled. Verify inspects
// this attempt's installed state and enforcement (limiter for ALLOW,
// stop/fence for DENY). Activate opens only the exact verified ALLOW attempt
// under its applied policy and confirms the same evidence handle. The runtime
// samples the supplied trusted clock at confirmation: in Verify for a closed
// DENY, in Activate for an effective ALLOW. It must not retain the clock.
// No raw config, credential, or resolver is passed to the runtime here.
type Runtime interface {
	Disable(RealScope, ProfileScope)
	StageDisabled(Attempt) error
	Apply(Attempt, Intent) error
	Verify(Attempt, func() time.Time) (Outcome, error)
	Activate(Attempt, func() time.Time) (Outcome, error)
}

// Outcome is trusted runtime evidence, not an ACK. RuntimeDigest must be an
// opaque, non-secret CT evidence handle, never runtime diagnostics or config.
// VerifiedAt is the instant of the final access confirmation, not a policy
// check time; disabled ALLOW verification does not yet have one.
type Outcome struct {
	Attempt             Attempt
	Access              Access
	EnforcementVerified bool
	RuntimeDigest       string
	VerifiedAt          time.Time
}

// AckCore mirrors the existing assignment-scoped CT fields. This package
// neither accepts nor emits standalone TopologyAck.
type AckCore struct {
	OperationID       string    `json:"operationId"`
	ScopeID           string    `json:"scopeId"`
	AgentIncarnation  string    `json:"agentIncarnation"`
	DesiredGeneration string    `json:"desiredGeneration"`
	AppliedGeneration string    `json:"appliedGeneration"`
	TopologyRevision  string    `json:"topologyRevision"`
	DocumentRevision  string    `json:"documentRevision"`
	RuntimeDigest     string    `json:"runtimeDigest"`
	Status            string    `json:"status"`
	VerifiedAt        time.Time `json:"verifiedAt"`
}

// ProfileAck is the existing closed CE ACK shape, without a descriptor field.
type ProfileAck struct {
	AckCore
	ChainID                  string `json:"chainId"`
	ProfileID                string `json:"profileId"`
	SubscriptionID           string `json:"subscriptionId"`
	DesiredRevision          string `json:"desiredRevision"`
	DesiredProfileGeneration string `json:"desiredProfileGeneration"`
	AppliedProfileGeneration string `json:"appliedProfileGeneration"`
	EffectiveAccess          Access `json:"effectiveAccess"`
}

// ProtectedDescriptor is the protected CF projection, not config or authority.
type ProtectedDescriptor struct {
	ConfigRef string       `json:"configRef"`
	Scope     ProfileScope `json:"scope"`
}

// DescriptorProfileAck is the CF variant emitted here only when the optional
// descriptor is available. The base path returns ProfileAck instead.
type DescriptorProfileAck struct {
	ProfileAck
	ProfileDescriptor ProtectedDescriptor `json:"profileDescriptor"`
}

type phase uint8

const (
	idle phase = iota
	staged
	applied
	verified
	blocked
	retired
)

// Adapter serializes one REAL/profile slot. Its owner must route every update
// of current authority through Stage and retire the old slot before replacing
// an assignment/incarnation; no global or durable registry is added.
type Adapter struct {
	mu         sync.Mutex
	real       RealScope
	scope      ProfileScope
	negotiated bool
	runtime    Runtime
	now        func() time.Time
	current    Intent
	binding    ConfigBinding
	attempt    Attempt
	phase      phase
	ack        ProfileAck
}

// NewAdapter requires an explicit current assigned REAL. negotiated is the
// result of the trusted CT PROFILE_DESCRIPTOR_V1 selection for this REAL; it
// is not taken from input shape. The trusted clock returns zero if unavailable.
func NewAdapter(real RealScope, scope ProfileScope, negotiated bool, runtime Runtime, now func() time.Time) (*Adapter, error) {
	if real.Role != "REAL" || real.Status != "ASSIGNED" || scope.ChainID != real.ChainID ||
		!uuids(real.NodeID, real.ChainID, real.AssignmentID, real.AgentIncarnation, scope.ProfileID, scope.SubscriptionID) ||
		(scope.Protocol != "VLESS" && scope.Protocol != "AWG" && scope.Protocol != "WG") ||
		(scope.Role != "DEFAULT" && scope.Role != "ROUTE") {
		return nil, ErrScope
	}
	if !decimals(real.Generation) || runtime == nil || now == nil {
		return nil, ErrConflict
	}
	return &Adapter{real: real, scope: scope, negotiated: negotiated, runtime: runtime, now: now}, nil
}

// Retire permanently fences this local slot on loss or replacement of its REAL.
func (a *Adapter) Retire() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.phase != retired {
		a.reset(retired)
		a.current, a.binding = Intent{}, ConfigBinding{}
	}
}

// Stage installs only disabled state. A newer current fence retires the
// previous ACK before calling the runtime, even if disabled staging fails.
// For the identical current intent, a zero binding withdraws only the CF
// reference; a subsequent retry cannot attach a reference at that revision.
func (a *Adapter) Stage(in Intent, binding ConfigBinding) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	key := in.Key
	if !a.owns(key) || in.EntitlementSubscriptionID != a.scope.SubscriptionID {
		return ErrScope
	}
	if binding != (ConfigBinding{}) && (!a.owns(binding.Key) || !uuids(binding.ConfigRef)) {
		return ErrScope
	}
	if a.phase == retired || key.Real != a.real || (binding != (ConfigBinding{}) && binding.Key != key) {
		return ErrStale
	}
	if !uuids(key.OperationID) || !decimals(key.revisions()...) ||
		(in.QuotaBytes != "" && !decimals(in.QuotaBytes)) ||
		(in.Access != Allow && in.Access != Deny) || (in.Tombstone && in.Access != Deny) ||
		(in.Access == Deny && binding != (ConfigBinding{})) ||
		(in.Deferred && in.ExpiresAt != nil) || in.IssuedAt.IsZero() || !in.IssuedAt.Before(in.ValidUntil) {
		return ErrConflict
	}
	in = in.owningExpiry()
	in.IssuedAt, in.ValidUntil = in.IssuedAt.UTC(), in.ValidUntil.UTC()
	if old := a.current; old.Key.OperationID != "" {
		if older(key, old.Key) || (old.Tombstone && !in.Tombstone) {
			return ErrStale
		}
		if key.DesiredRevision == old.Key.DesiredRevision {
			if !in.sameAs(old) || (binding != (ConfigBinding{}) && binding != a.binding) {
				return ErrConflict
			}
			a.binding = binding // Exact replay or owner withdrawal, never a new nonempty binding.
			if err := a.checkPolicy(a.now()); err != nil {
				return err
			}
			if a.phase != idle {
				return nil // No reapply and no refreshed ACK for an exact retry.
			}
		} else {
			a.reset(idle)
		}
	}
	a.current, a.binding = in, binding
	if err := a.checkPolicy(a.now()); err != nil {
		return err
	}
	a.attempt = Attempt{Key: key, token: new(byte)}
	if err := a.runtime.StageDisabled(a.attempt); err != nil {
		a.reset(idle)
		return ErrRuntime
	}
	a.phase = staged
	return nil
}

// Apply installs the staged candidate without acknowledging or exporting it.
func (a *Adapter) Apply(key Key) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.checkKey(key); err != nil {
		return err
	}
	if err := a.checkPolicy(a.now()); err != nil {
		return err
	}
	switch a.phase {
	case applied, verified:
		return nil
	case staged:
		if err := a.runtime.Apply(a.attempt, a.current.owningExpiry()); err != nil {
			a.reset(idle)
			return ErrRuntime
		}
		a.phase = applied
		return nil
	default:
		return ErrNotReady
	}
}

// Verify returns the CE ACK only after the runtime proves the exact effective
// outcome. Failed proof clears partial state and requires a disabled restage.
func (a *Adapter) Verify(key Key) (ProfileAck, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.checkKey(key); err != nil {
		return ProfileAck{}, err
	}
	if err := a.checkPolicy(a.now()); err != nil {
		return ProfileAck{}, err
	}
	if a.phase == verified {
		return a.ack, nil
	}
	if a.phase != applied {
		return ProfileAck{}, ErrNotReady
	}
	outcome, err := a.runtime.Verify(a.attempt, a.now)
	if err != nil || outcome.Attempt != a.attempt || outcome.Access != a.current.Access ||
		!outcome.EnforcementVerified || outcome.RuntimeDigest == "" || !utf8.ValidString(outcome.RuntimeDigest) {
		a.reset(idle)
		return ProfileAck{}, ErrVerification
	}
	now := a.now()
	if err := a.checkPolicy(now); err != nil {
		return ProfileAck{}, err
	}
	if outcome.Access == Allow {
		activation, err := a.runtime.Activate(a.attempt, a.now)
		if err != nil {
			a.reset(idle)
			return ProfileAck{}, ErrRuntime
		}
		now = a.now()
		if err := a.checkPolicy(now); err != nil {
			return ProfileAck{}, err
		}
		if activation.Attempt != outcome.Attempt || activation.Access != outcome.Access ||
			!activation.EnforcementVerified || activation.RuntimeDigest != outcome.RuntimeDigest {
			a.reset(idle)
			return ProfileAck{}, ErrVerification
		}
		outcome = activation
	}
	verifiedAt := outcome.VerifiedAt.UTC()
	if verifiedAt.IsZero() || verifiedAt.Before(a.current.IssuedAt) || verifiedAt.After(now) {
		a.reset(idle)
		return ProfileAck{}, ErrVerification
	}
	a.ack = ProfileAck{
		AckCore: AckCore{
			OperationID: key.OperationID, ScopeID: key.Real.AssignmentID, AgentIncarnation: key.Real.AgentIncarnation,
			DesiredGeneration: key.Real.Generation, AppliedGeneration: key.Real.Generation,
			TopologyRevision: key.TopologyRevision, DocumentRevision: key.DocumentRevision,
			RuntimeDigest: outcome.RuntimeDigest, Status: "APPLIED", VerifiedAt: verifiedAt,
		},
		ChainID: key.Scope.ChainID, ProfileID: key.Scope.ProfileID, SubscriptionID: key.Scope.SubscriptionID,
		DesiredRevision: key.DesiredRevision, DesiredProfileGeneration: key.ProfileGeneration,
		AppliedProfileGeneration: key.ProfileGeneration, EffectiveAccess: outcome.Access,
	}
	a.phase = verified
	return a.ack, nil
}

// Export returns the protected CF handoff, never a renderer input on its own:
// E08 must still establish current authority and independent public path proof.
func (a *Adapter) Export(key Key) (DescriptorProfileAck, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.checkKey(key); err != nil {
		return DescriptorProfileAck{}, err
	}
	if err := a.checkPolicy(a.now()); err != nil {
		return DescriptorProfileAck{}, err
	}
	if a.phase != verified {
		return DescriptorProfileAck{}, ErrNotReady
	}
	if !a.negotiated || a.ack.EffectiveAccess != Allow || a.binding.Key != key || a.binding.ConfigRef == "" {
		return DescriptorProfileAck{}, ErrUnavailable
	}
	return DescriptorProfileAck{a.ack, ProtectedDescriptor{ConfigRef: a.binding.ConfigRef, Scope: key.Scope}}, nil
}

func (a *Adapter) owns(key Key) bool {
	r := key.Real
	return key.Scope == a.scope && r.NodeID == a.real.NodeID && r.ChainID == a.real.ChainID &&
		r.AssignmentID == a.real.AssignmentID && r.Role == a.real.Role && r.Status == a.real.Status
}

func (a *Adapter) checkKey(key Key) error {
	if !a.owns(key) {
		return ErrScope
	}
	if a.phase == retired || key.Real != a.real {
		return ErrStale
	}
	if a.current.Key.OperationID == "" {
		return ErrNotReady
	}
	if key != a.current.Key {
		return ErrStale
	}
	return nil
}

func (a *Adapter) checkPolicy(now time.Time) error {
	in := a.current
	if a.phase == blocked {
		return ErrPolicy
	}
	// For cached evidence the window must contain both the verification and
	// the current check, in that order: issuedAt <= verifiedAt <= now < validUntil.
	verifiedAt := a.ack.VerifiedAt
	if now.IsZero() || now.Before(in.IssuedAt) || !now.Before(in.ValidUntil) ||
		(a.phase == verified && (verifiedAt.Before(in.IssuedAt) || now.Before(verifiedAt))) ||
		(in.Access == Allow && (!in.Enabled || in.Restricted || in.Deferred || in.QuotaBytes == "0" ||
			(in.ExpiresAt != nil && !now.Before(*in.ExpiresAt)))) {
		a.reset(blocked)
		return ErrPolicy
	}
	return nil
}

func (a *Adapter) reset(next phase) {
	a.ack = ProfileAck{}
	a.attempt = Attempt{}
	a.phase = next
	a.runtime.Disable(a.real, a.scope)
}

func (k Key) revisions() []string {
	return []string{k.DesiredRevision, k.DocumentRevision, k.TopologyRevision, k.ProfileGeneration, k.EntitlementRevision, k.RevocationRevision}
}

func older(key, old Key) bool {
	previous := old.revisions()
	for i, v := range key.revisions() {
		p := previous[i]
		if len(v) < len(p) || (len(v) == len(p) && strings.Compare(v, p) < 0) {
			return true
		}
	}
	return false
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var decimalPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

func uuids(values ...string) bool {
	for _, v := range values {
		if !uuidPattern.MatchString(v) {
			return false
		}
	}
	return true
}

func decimals(values ...string) bool {
	for _, v := range values {
		if !decimalPattern.MatchString(v) {
			return false
		}
	}
	return true
}
