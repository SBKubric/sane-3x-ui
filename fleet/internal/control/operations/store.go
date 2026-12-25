// Package operations persists E02's scoped operation and its audit/outbox history.
// Callers authorize the action and derive the scope before every use, including
// replays and reads. This is not a catalog, an authorization check or a saga engine.
package operations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
)

var (
	ErrInvalid             = errors.New("invalid operation input")
	ErrIdempotencyConflict = errors.New("operation idempotency conflict")
	ErrStaleRevision       = errors.New("operation state or revision is stale")
	ErrNotFound            = errors.New("operation not found")
	ErrUnavailable         = errors.New("operation persistence unavailable")
)

type Kind string

const (
	EdgeMove         Kind = "EDGE_MOVE"
	EdgeMoveRollback Kind = "EDGE_MOVE_ROLLBACK"
)

// Scope binds the operation and idempotency key to the original principal, the
// authorized target (assignment for CT), and the action. These are resolved by
// the server; do not construct scope directly from an untrusted request body.
type Scope struct {
	OwnerID  string
	TargetID string
	Kind     Kind
}

type State struct {
	Phase  string
	Status string
}

// Operation is a persistence projection, not a CT wire DTO. Revision fences
// this operation only; it is unrelated to desired or catalog revisions.
type Operation struct {
	ID       string
	Revision int64
	State    State
}

type RequestHash [sha256.Size]byte

// Fingerprint binds the exact canonical semantic request bytes to E02 v1. The
// caller supplies a deterministic encoding of every request field and guard
// (including representation version and If-Match, where applicable). Never
// include credentials, tokens, or arbitrary wire/log data in these bytes.
func Fingerprint(canonicalRequest []byte) RequestHash {
	h := sha256.New()
	_, _ = h.Write([]byte("fleet:E02:operation-request:v1\x00"))
	_, _ = h.Write(canonicalRequest)
	return RequestHash(h.Sum(nil))
}

// Store uses a caller-managed PostgreSQL 17 pool configured for READ COMMITTED.
// Each mutation executes one statement in autocommit. The caller supplies a
// deadline and must not interpret a connection failure as proof of rollback.
type Store struct{ db *sql.DB }

func New(db *sql.DB) *Store { return &Store{db: db} }

// Start creates PLAN/PENDING at revision 1 or replays the current projection
// for the same key and request in the same scope. Only creation records an event.
func (s *Store) Start(ctx context.Context, scope Scope, key string, hash RequestHash) (op Operation, replayed bool, err error) {
	if !scope.valid() || !uuid.MatchString(key) || hash == (RequestHash{}) {
		return Operation{}, false, ErrInvalid
	}
	const query = `SELECT * FROM fleet_core.start_operation($1, $2, $3, $4, pg_catalog.decode($5, 'hex'))`
	op, outcome, err := s.query(ctx, query, scope.OwnerID, scope.TargetID, string(scope.Kind), key, hex.EncodeToString(hash[:]))
	if err != nil {
		return Operation{}, false, safeError(ctx)
	}
	switch outcome {
	case "created", "replayed":
		return op, outcome == "replayed", nil
	case "conflict":
		return Operation{}, false, ErrIdempotencyConflict
	default:
		return Operation{}, false, ErrUnavailable
	}
}

// Advance compares the exact operation, scope, revision and prior state. It
// updates one row and records one event or updates nothing. The caller still
// owns saga policy and evidence; actorID is the authorized actor of this write
// and may differ from the original owner. After connection loss, read back
// state before taking further action; a stale CAS never retries the write.
func (s *Store) Advance(ctx context.Context, scope Scope, actorID string, expected Operation, next State) (Operation, error) {
	if !scope.valid() || !uuid.MatchString(actorID) || !expected.valid() || !next.valid() || expected.State == next {
		return Operation{}, ErrInvalid
	}
	const query = `SELECT * FROM fleet_core.advance_operation($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`
	op, outcome, err := s.query(ctx, query, scope.OwnerID, scope.TargetID, string(scope.Kind), expected.ID, actorID,
		expected.Revision, expected.State.Phase, expected.State.Status, next.Phase, next.Status)
	if err != nil {
		return Operation{}, safeError(ctx)
	}
	switch outcome {
	case "advanced":
		return op, nil
	case "stale":
		return Operation{}, ErrStaleRevision
	default:
		return Operation{}, ErrUnavailable
	}
}

// Get reads only the authorized scope. A foreign operation looks identical to
// a missing one; the projection contains neither key, fingerprint nor input.
func (s *Store) Get(ctx context.Context, scope Scope, id string) (Operation, error) {
	if !scope.valid() || !uuid.MatchString(id) {
		return Operation{}, ErrInvalid
	}
	const query = `SELECT 'found', id, revision, phase, status FROM fleet_core.operation
WHERE owner_id = $1 AND target_id = $2 AND kind = $3 AND id = $4`
	op, outcome, err := s.query(ctx, query, scope.OwnerID, scope.TargetID, string(scope.Kind), id)
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, ErrNotFound
	}
	if err != nil || outcome != "found" {
		return Operation{}, safeError(ctx)
	}
	return op, nil
}

func (s *Store) query(ctx context.Context, query string, args ...any) (Operation, string, error) {
	var outcome string
	var id, phase, status sql.NullString
	var revision sql.NullInt64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&outcome, &id, &revision, &phase, &status); err != nil {
		return Operation{}, "", err
	}
	op := Operation{id.String, revision.Int64, State{phase.String, status.String}}
	if !op.valid() && outcome != "conflict" && outcome != "stale" {
		return Operation{}, "", ErrUnavailable
	}
	return op, outcome, nil
}

// PostgreSQL diagnostics can include parameter values, submitted values and
// internals. Never wrap or log the driver error from this projection.
func safeError(ctx context.Context) error {
	switch ctx.Err() {
	case context.Canceled:
		return context.Canceled
	case context.DeadlineExceeded:
		return context.DeadlineExceeded
	default:
		return ErrUnavailable
	}
}

var uuid = regexp.MustCompile(`\A[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\z`)

func (s Scope) valid() bool {
	return uuid.MatchString(s.OwnerID) && uuid.MatchString(s.TargetID) && (s.Kind == EdgeMove || s.Kind == EdgeMoveRollback)
}

func (o Operation) valid() bool {
	return uuid.MatchString(o.ID) && o.Revision > 0 && o.State.valid()
}

func (s State) valid() bool {
	switch s.Phase {
	case "PLAN", "RESERVED", "STAGED", "SOURCE_REPLACED", "SOURCE_STOPPED", "SOURCE_FENCED", "TARGET_APPLIED", "TARGET_VERIFIED", "COMMITTED":
	default:
		return false
	}
	switch s.Status {
	case "PENDING", "RUNNING", "SUCCEEDED", "FAILED", "PAUSED", "QUARANTINED", "CANCELLED":
		return (s.Status == "SUCCEEDED") == (s.Phase == "COMMITTED")
	default:
		return false
	}
}
