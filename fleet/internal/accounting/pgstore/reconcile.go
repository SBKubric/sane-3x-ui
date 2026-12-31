package pgstore

import (
	"context"
	"encoding/hex"
	"strings"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
)

// ReconciliationScope identifies one finite grant of a retired issuer. The
// owner must resolve it independently of requests, receipts and proofs, and
// fence reactivation and competing spenders through every call, even replay.
// This store cannot establish retirement. See RECONCILE.md.
type ReconciliationScope struct {
	Issuer                accounting.Issuer
	Subscription, GrantID string
	Epoch                 uint64
}

const reconcileGrant = `SELECT fleet_accounting.reconcile_grant(
	$1, $2, $3, $4, $5, $6, $7, $8, $9,
	pg_catalog.convert_from(pg_catalog.decode(pg_catalog.substr($10::text,2),'hex'),'UTF8'), $11, $12)`

// A mismatched proof fence must never reach the mutation, but a stale
// response would disclose grant membership unless ownership is checked first.
const checkGrantOwner = `SELECT CASE WHEN EXISTS (
	SELECT 1 FROM fleet_accounting.byte_grant
	WHERE (id, subscription_id, chain_id, node_id) = ($1, $2, $3, $4)
) THEN 'stale' ELSE 'scope' END`

// RecordStop records owner-verified termination, including restart prevention.
// A stop alone does not release capacity.
func (s *Store) RecordStop(ctx context.Context, scope ReconciliationScope, proof accounting.StopEvidence) error {
	return s.reconcile(ctx, scope, "stop", &proof, 0, 0)
}

// RecordFinalCheckpoint records the owner's independently verified durable
// cut in the original issuing stream, not the watermark at receipt time.
func (s *Store) RecordFinalCheckpoint(ctx context.Context, scope ReconciliationScope, cp accounting.FinalCheckpoint) error {
	return s.reconcile(ctx, scope, "checkpoint", &cp.StopEvidence, cp.Cursor, cp.Consumed)
}

// Reconcile releases only the unused remainder after both verified proofs.
// This is an owner operation, not an agent Close.
func (s *Store) Reconcile(ctx context.Context, scope ReconciliationScope) error {
	return s.reconcile(ctx, scope, "reconcile", nil, 0, 0)
}

func (s *Store) reconcile(ctx context.Context, scope ReconciliationScope, op string, proof *accounting.StopEvidence, cursor, consumed uint64) error {
	i := scope.Issuer
	if !uuid.MatchString(scope.Subscription) || !uuid.MatchString(scope.GrantID) ||
		!uuid.MatchString(i.Chain) || !uuid.MatchString(i.Node) ||
		!uuid.MatchString(i.Assignment) || !uuid.MatchString(i.Incarnation) {
		return accounting.ErrScope
	}
	if proof != nil && (proof.GrantID != scope.GrantID || proof.Issuer.Chain != i.Chain || proof.Issuer.Node != i.Node) {
		return accounting.ErrScope
	}
	if !fits(scope.Epoch, i.Generation, cursor, consumed) {
		return accounting.ErrOverflow
	}
	var ref string
	if proof != nil {
		ref = proof.Ref
		if !uuid.MatchString(proof.Issuer.Assignment) || !uuid.MatchString(proof.Issuer.Incarnation) ||
			ref == "" || !utf8.ValidString(ref) || strings.IndexByte(ref, 0) >= 0 {
			return accounting.ErrInvalid
		}
		if !fits(proof.Epoch, proof.Issuer.Generation) {
			return accounting.ErrOverflow
		}
		if proof.Issuer != i || proof.Epoch != scope.Epoch {
			return s.reconciliationOutcome(ctx, checkGrantOwner, scope.GrantID, scope.Subscription, i.Chain, i.Node)
		}
	}
	// Keep the bind token nonempty even for reconcile; decoding restores
	// the original UTF-8 bytes without escaping or normalizing the reference.
	token := "x" + hex.EncodeToString([]byte(ref))
	return s.reconciliationOutcome(ctx, reconcileGrant, op, scope.Subscription, scope.GrantID,
		int64(scope.Epoch), i.Chain, i.Node, i.Assignment, int64(i.Generation), i.Incarnation,
		token, int64(cursor), int64(consumed))
}

func (s *Store) reconciliationOutcome(ctx context.Context, query string, args ...any) error {
	if s == nil || s.db == nil || ctx == nil {
		return accounting.ErrUnavailable
	}
	// Pin a connection so database/sql cannot replay an ambiguous mutation
	// on another connection. The owner must renew the fence before retrying.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return safeError(ctx)
	}
	defer conn.Close()
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return safeError(ctx)
	}
	defer rows.Close()
	var outcome string
	// Require a completed scalar result, including any late driver failure.
	if !rows.Next() || rows.Scan(&outcome) != nil || rows.Next() || rows.NextResultSet() || rows.Err() != nil {
		return safeError(ctx)
	}
	if query == checkGrantOwner && outcome != "scope" && outcome != "stale" {
		return accounting.ErrUnavailable
	}
	switch outcome {
	case "scope":
		return accounting.ErrScope
	case "ok", "stale", "invalid", "conflict", "range":
		return outcomeError(outcome)
	default:
		return accounting.ErrUnavailable
	}
}
