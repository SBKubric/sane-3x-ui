// Package pgstore is E07's bounded PostgreSQL escrow persistence adapter.
// It does not own entitlement, assignment, authentication, or local admission.
package pgstore

import (
	"context"
	"database/sql"
	"math"
	"regexp"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
)

// Store uses a caller-managed PostgreSQL 17 pool configured for READ COMMITTED.
// Each call executes one statement in autocommit. The caller supplies deadlines.
// An interrupted call can have committed; retry using the original input/key.
// This adapter is not to be used alongside another spender for the same quota.
type Store struct{ db *sql.DB }

func New(db *sql.DB) *Store { return &Store{db: db} }

// ClaimScope is resolved by the caller from authenticated, current assigned
// REAL authority, the independent subscription binding and live owner policy.
// Never derive it from request fields. The caller must fence changes of issuer,
// binding and policy against this call, including replay, and withhold claims
// while offline or while predecessor spending rights are unresolved. Do not
// mutate Policy.ExpiresAt during the call. Only this input, not a row previously
// written by a claim, establishes scope.
type ClaimScope struct {
	Issuer accounting.Issuer
	Policy accounting.Policy
}

// Open installs one fixed, finite bucket for a subscription; it is not a
// policy write, quota change or renew. Only the owner calls this after verifying
// baseline spent and that no other spender or outstanding rights remain. An
// identical seed is a no-op, including after claims. A new epoch is rejected.
func (s *Store) Open(ctx context.Context, subscription string, epoch uint64, quota accounting.Quota, spent uint64) error {
	if !uuid.MatchString(subscription) || (quota.Unlimited && quota.Bytes != 0) {
		return accounting.ErrInvalid
	}
	if !fits(epoch, quota.Bytes, spent) {
		return accounting.ErrOverflow
	}
	if quota.Unlimited || spent > quota.Bytes {
		return accounting.ErrConflict
	}
	return s.execOutcome(ctx, `SELECT fleet_accounting.open_ledger($1, $2, $3, $4)`,
		subscription, int64(epoch), int64(quota.Bytes), int64(spent))
}

// OpenUnlimited installs one fixed, owner-verified unlimited bucket. The owner
// must fence migration and verify mode, epoch, baseline and absence of another
// spender or outstanding rights. It neither changes policy nor transitions an
// existing finite bucket. Do not reseed after usage advances.
func (s *Store) OpenUnlimited(ctx context.Context, subscription string, epoch, spent uint64) error {
	if !uuid.MatchString(subscription) {
		return accounting.ErrInvalid
	}
	if !fits(epoch, spent) {
		return accounting.ErrOverflow
	}
	if s == nil || s.db == nil {
		return accounting.ErrUnavailable
	}
	return s.execOutcome(ctx, `SELECT fleet_accounting.open_unlimited_ledger($1, $2, $3)`,
		subscription, int64(epoch), int64(spent))
}

// Claim accepts the validated CE-v1 claim (including matched header/body key)
// and caller-trusted now. It compares all claim fields exactly in the issuer
// key namespace. Replays return the original result, not a new spending right.
// The live owner policy gates new issuance; the persisted quota must match it.
// Unsupported live policy or time permits only a read of a committed result.
func (s *Store) Claim(ctx context.Context, scope ClaimScope, req accounting.ClaimRequest, now time.Time) (accounting.ClaimResult, error) {
	issuer, policy := scope.Issuer, scope.Policy
	if policy.Subscription != req.Subscription || !uuid.MatchString(policy.Subscription) ||
		!uuid.MatchString(issuer.Chain) || !uuid.MatchString(issuer.Node) ||
		!uuid.MatchString(issuer.Assignment) || !uuid.MatchString(issuer.Incarnation) {
		return accounting.ClaimResult{}, accounting.ErrScope
	}
	if !uuid.MatchString(req.Key) || req.Desired == 0 {
		return accounting.ClaimResult{}, accounting.ErrInvalid
	}
	if !fits(issuer.Generation, req.Epoch, req.Desired) {
		return accounting.ClaimResult{}, accounting.ErrOverflow
	}
	args := []any{req.Subscription, issuer.Chain, issuer.Node, issuer.Assignment, int64(issuer.Generation), issuer.Incarnation,
		req.Key, int64(req.Epoch), int64(req.Desired)}
	query := `SELECT * FROM fleet_accounting.claim_bytes($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`
	quota, expires, at, issuanceErr := issuanceBounds(policy, now)
	if issuanceErr != nil {
		// Do not substitute missing/unlimited or call a routine that can mint.
		query = readClaimReplay
	} else {
		args = append(args, int64(policy.Epoch), quota, policy.AllowClaims, expires, at)
	}
	var outcome string
	var id sql.NullString
	var amount, start, end sql.NullInt64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&outcome, &id, &amount, &start, &end); err != nil {
		if err == sql.ErrNoRows && issuanceErr != nil {
			return accounting.ClaimResult{}, issuanceErr
		}
		return accounting.ClaimResult{}, safeError(ctx)
	}
	if err := outcomeError(outcome); err != nil {
		return accounting.ClaimResult{}, err
	}
	if !id.Valid && !amount.Valid && !start.Valid && !end.Valid {
		return accounting.ClaimResult{Pending: true}, nil
	}
	if !id.Valid || !uuid.MatchString(id.String) || !amount.Valid || amount.Int64 <= 0 || uint64(amount.Int64) > req.Desired ||
		!start.Valid || !end.Valid || start.Int64 < 0 || end.Int64 <= start.Int64 {
		return accounting.ClaimResult{}, accounting.ErrUnavailable
	}
	return accounting.ClaimResult{Grant: accounting.Receipt{
		ID: id.String, Subscription: req.Subscription, Epoch: req.Epoch, Issuer: issuer, Amount: uint64(amount.Int64),
		NotBefore: time.Unix(0, start.Int64).UTC(), NotAfter: time.Unix(0, end.Int64).UTC(),
		Revision: 1, ETag: `"` + id.String + `-r1"`, // initial close authority; no close operation in this adapter
	}}, nil
}

// Match the exact CE-v1 request as in claim_bytes, using the issuer/key primary
// key (at most one committed row). An independently authorized change of target
// conflicts too; suppress all receipt fields for a non-matching request.
const readClaimReplay = `SELECT CASE WHEN exact THEN 'ok' ELSE 'idempotency' END,
    CASE WHEN exact THEN id END, CASE WHEN exact THEN amount END,
    CASE WHEN exact THEN not_before_ns END, CASE WHEN exact THEN not_after_ns END
FROM (
    SELECT id, amount, not_before_ns, not_after_ns,
        (subscription_id, epoch, desired) = ($1::uuid, $8::bigint, $9::bigint) AS exact
    FROM fleet_accounting.byte_grant
    WHERE (chain_id, node_id, assignment_id, assignment_generation, agent_incarnation, idempotency_key)
        = ($2::uuid, $3::uuid, $4::uuid, $5::bigint, $6::uuid, $7::uuid)
) AS prior`

func issuanceBounds(policy accounting.Policy, now time.Time) (quota, expires, at int64, err error) {
	if policy.Quota.Unlimited && policy.Quota.Bytes != 0 {
		return 0, 0, 0, accounting.ErrInvalid
	}
	if !fits(policy.Epoch, policy.Quota.Bytes) {
		return 0, 0, 0, accounting.ErrOverflow
	}
	quota, expires = int64(policy.Quota.Bytes), -1
	if policy.Quota.Unlimited {
		quota = -1 // valid unlimited owner policy is incompatible with a finite bucket
	}
	if policy.ExpiresAt != nil {
		expires, err = nanos(*policy.ExpiresAt)
		if err != nil {
			return 0, 0, 0, err
		}
	}
	at, err = nanos(now)
	return quota, expires, at, err
}

// QuarantineExpired classifies held bytes for one owner-resolved bucket using a
// trusted time. It does not close a grant, release capacity or advance an epoch.
func (s *Store) QuarantineExpired(ctx context.Context, subscription string, epoch uint64, now time.Time) error {
	if !uuid.MatchString(subscription) {
		return accounting.ErrInvalid
	}
	if !fits(epoch) {
		return accounting.ErrOverflow
	}
	at, err := nanos(now)
	if err != nil {
		return err
	}
	return s.execOutcome(ctx, `SELECT fleet_accounting.quarantine_expired($1, $2, $3)`, subscription, int64(epoch), at)
}

func (s *Store) execOutcome(ctx context.Context, query string, args ...any) error {
	var result string
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&result); err != nil {
		return safeError(ctx)
	}
	return outcomeError(result)
}

func outcomeError(outcome string) error {
	switch outcome {
	case "ok":
		return nil
	case "stale":
		return accounting.ErrStale
	case "invalid":
		return accounting.ErrInvalid
	case "conflict":
		return accounting.ErrConflict
	case "idempotency":
		return accounting.ErrIdempotency
	case "range":
		return accounting.ErrOverflow
	default:
		return accounting.ErrUnavailable
	}
}

func safeError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Never expose driver/SQL details or parameter values.
	return accounting.ErrUnavailable
}

var uuid = regexp.MustCompile(`\A[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\z`)

func fits(values ...uint64) bool {
	for _, v := range values {
		if v > math.MaxInt64 {
			return false
		}
	}
	return true
}

// Limit instants to the nonnegative signed Unix-nanosecond range. This preserves
// exact CE boundaries; UnixNano alone does not detect out-of-range values.
func nanos(t time.Time) (int64, error) {
	if t.Before(time.Unix(0, 0)) || t.After(time.Unix(0, math.MaxInt64)) {
		return 0, accounting.ErrOverflow
	}
	return t.UnixNano(), nil
}
