package pgrepo

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

var (
	uuid    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	decimal = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

func nonemptyText(s string) bool {
	return s != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// SeedInvite inserts new, unused owner metadata. id is a trusted internal
// row ID; never pass a bearer token, proof or other secret in any field.
func (r *Repository) SeedInvite(ctx context.Context, id string, invite enrollment.Invite) error {
	expires := invite.ExpiresAt.UTC()
	if !nonemptyText(id) || !uuid.MatchString(invite.NodeID) || expires.IsZero() ||
		expires.Year() < 1 || expires.Year() > 9999 || invite.Consumed || invite.Revoked {
		return enrollment.ErrInvalidSyntax
	}
	return r.transact(ctx, func(tx *ownerTx) error {
		// Store the submicrosecond remainder separately: C0 allows nine digits,
		// and rounding the exclusive deadline could extend an invite's life.
		return tx.write(`INSERT INTO fleet_core.agent (id, node_id, expires_at, expiry_submicro_nanos)
			VALUES ($1, $2::text::uuid, $3, $4)`, id, invite.NodeID, expires.Truncate(time.Microsecond), expires.Nanosecond()%1000)
	})
}

func (tx *ownerTx) Invite(id string) (enrollment.Invite, bool, error) {
	if tx.failed != nil {
		return enrollment.Invite{}, false, tx.failed
	}
	if !nonemptyText(id) {
		return enrollment.Invite{}, false, nil
	}
	var i enrollment.Invite
	var nanos int
	err := tx.db.QueryRowContext(tx.ctx, `SELECT node_id::text, expires_at, expiry_submicro_nanos, consumed, revoked
		FROM fleet_core.agent WHERE id = $1 FOR UPDATE`, id).
		Scan(&i.NodeID, &i.ExpiresAt, &nanos, &i.Consumed, &i.Revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return enrollment.Invite{}, false, nil
	}
	if err != nil {
		return enrollment.Invite{}, false, tx.fail(storeError(err))
	}
	i.ExpiresAt = i.ExpiresAt.UTC().Add(time.Duration(nanos) * time.Nanosecond)
	return i, true, nil
}

func (tx *ownerTx) ConsumeInvite(id string) error {
	i, found, err := tx.Invite(id)
	if err != nil {
		return err
	}
	if !found || i.Consumed || i.Revoked {
		return tx.fail(enrollment.ErrConflict)
	}
	return tx.write(`UPDATE fleet_core.agent SET consumed = true WHERE id = $1 AND NOT consumed AND NOT revoked`, id)
}

func (tx *ownerTx) Node(id string) (enrollment.NodeRecord, bool, error) {
	if tx.failed != nil {
		return enrollment.NodeRecord{}, false, tx.failed
	}
	if !uuid.MatchString(id) {
		return enrollment.NodeRecord{}, false, nil
	}
	// Row locks cannot lock absence. Use a transaction-scoped lock in E02's
	// two-key namespace (hash collisions only serialize unrelated nodes).
	// An older SERIALIZABLE snapshot may still see absence after waiting;
	// the primary-key insert must reject such a competing registration.
	if _, err := tx.db.ExecContext(tx.ctx, `SELECT pg_catalog.pg_advisory_xact_lock(300, pg_catalog.hashtext($1))`, id); err != nil {
		return enrollment.NodeRecord{}, false, tx.fail(storeError(err))
	}
	var n enrollment.NodeRecord
	err := tx.db.QueryRowContext(tx.ctx, `SELECT id::text, status, revision::text, active,
		enrolled_fingerprint, enrolled_incarnation::text, enrolled_generation,
		current_fingerprint, current_incarnation::text, current_generation
		FROM fleet_core.node WHERE id = $1::text::uuid FOR UPDATE`, id).
		Scan(&n.NodeID, &n.Status, &n.Revision, &n.Active,
			&n.Enrolled.Fingerprint, &n.Enrolled.Incarnation, &n.Enrolled.Generation,
			&n.Current.Fingerprint, &n.Current.Incarnation, &n.Current.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return enrollment.NodeRecord{}, false, nil
	}
	if err != nil {
		return enrollment.NodeRecord{}, false, tx.fail(storeError(err))
	}
	n.Enrolled.NodeID, n.Current.NodeID = n.NodeID, n.NodeID
	return n, true, nil
}

func validIdentity(i enrollment.Identity, nodeID string) bool {
	return i.NodeID == nodeID && nonemptyText(i.Fingerprint) && uuid.MatchString(i.Incarnation) && decimal.MatchString(i.Generation)
}

func (tx *ownerTx) PutNode(n enrollment.NodeRecord) error {
	if tx.failed != nil {
		return tx.failed
	}
	if !uuid.MatchString(n.NodeID) || n.Revision == 0 || (n.Status != enrollment.PendingApproval && n.Status != enrollment.Unassigned) ||
		!validIdentity(n.Enrolled, n.NodeID) || !validIdentity(n.Current, n.NodeID) {
		return tx.fail(enrollment.ErrInvalidSyntax)
	}
	old, found, err := tx.Node(n.NodeID)
	if err != nil {
		return err
	}
	revision := strconv.FormatUint(n.Revision, 10)
	if !found {
		// Never upsert: under an older snapshot, ON CONFLICT DO UPDATE could
		// conflate creation and replacement; a losing invite must roll back.
		return tx.write(`INSERT INTO fleet_core.node (id, status, revision, active,
			enrolled_fingerprint, enrolled_incarnation, enrolled_generation,
			current_fingerprint, current_incarnation, current_generation)
			VALUES ($1::text::uuid, $2, $3::text::numeric, $4, $5, $6::text::uuid, $7, $8, $9::text::uuid, $10)`,
			n.NodeID, n.Status, revision, n.Active, n.Enrolled.Fingerprint, n.Enrolled.Incarnation, n.Enrolled.Generation,
			n.Current.Fingerprint, n.Current.Incarnation, n.Current.Generation)
	}
	if old.Enrolled != n.Enrolled || n.Revision < old.Revision {
		return tx.fail(enrollment.ErrConflict)
	}
	return tx.write(`UPDATE fleet_core.node SET status = $2, revision = $3::text::numeric, active = $4,
		current_fingerprint = $5, current_incarnation = $6::text::uuid, current_generation = $7 WHERE id = $1::text::uuid`,
		n.NodeID, n.Status, revision, n.Active, n.Current.Fingerprint, n.Current.Incarnation, n.Current.Generation)
}

func (tx *ownerTx) write(query string, args ...any) error {
	if tx.failed != nil {
		return tx.failed
	}
	result, err := tx.db.ExecContext(tx.ctx, query, args...)
	if err != nil {
		return tx.fail(storeError(err))
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return tx.fail(enrollment.ErrUnavailable)
	}
	return nil
}

func (tx *ownerTx) fail(err error) error {
	tx.failed = err
	return err
}
