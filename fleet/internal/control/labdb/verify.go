// Package labdb checks the pre-provisioned database for the neutral lab.
package labdb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"

	"github.com/SBKubric/sane-3x-ui/fleet/migrations"
)

var (
	errTransaction = errors.New("lab database preflight transaction failed")
	errSession     = errors.New("lab database session check failed")
	errTarget      = errors.New("lab database or role rejected")
	errVersion     = errors.New("lab database requires PostgreSQL 17")
	errDurability  = errors.New("lab database requires synchronous commit")
	errLedger      = errors.New("lab database migration ledger check failed")
	errAccess      = errors.New("lab database schema access check failed")
)

const sessionSQL = `SELECT pg_catalog.current_database() = 'fleet_neutral_lab',
	current_user = 'fleet_neutral' AND NOT (rolsuper OR rolcreatedb OR rolcreaterole OR rolbypassrls),
	pg_catalog.current_setting('server_version_num')::integer / 10000 = 17,
	pg_catalog.current_setting('synchronous_commit') = 'on',
	pg_catalog.current_setting('transaction_read_only') = 'on'
FROM pg_catalog.pg_roles WHERE rolname = current_user`

// PostgreSQL requires UPDATE on at least one column of node for SELECT FOR
// UPDATE. The lab grants it only on revision. Check the effective column
// privilege without issuing a locking statement (even with LIMIT 0, SELECT
// FOR UPDATE is not permitted in a read-only transaction).
// Check only CREATE and ownership relevant to these objects, not all ACLs.
// A ledger subject to RLS cannot prove that the visible set is the entire set.
const accessSQL = `SELECT
	pg_catalog.has_column_privilege('fleet_core.node', 'revision', 'UPDATE')
	AND node.relkind = 'r' AND ledger.relkind = 'r' AND NOT ledger.relrowsecurity
	AND pg_catalog.has_database_privilege(d.oid, 'CONNECT')
	AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')
	AND NOT pg_catalog.has_database_privilege(d.oid, 'CREATE')
	AND NOT pg_catalog.has_schema_privilege(n.oid, 'CREATE')
	AND NOT pg_catalog.pg_has_role(d.datdba, 'MEMBER')
	AND NOT pg_catalog.pg_has_role(n.nspowner, 'MEMBER')
	AND NOT pg_catalog.pg_has_role(node.relowner, 'MEMBER')
	AND NOT pg_catalog.pg_has_role(ledger.relowner, 'MEMBER')
FROM pg_catalog.pg_database AS d
JOIN pg_catalog.pg_namespace AS n ON n.nspname = 'fleet_core'
JOIN pg_catalog.pg_class AS node ON node.relnamespace = n.oid AND node.relname = 'node'
JOIN pg_catalog.pg_class AS ledger ON ledger.relnamespace = n.oid AND ledger.relname = 'schema_migrations'
WHERE d.datname = pg_catalog.current_database()`

// Keep this projection aligned with pgrepo's Node lookup. PostgreSQL checks
// SELECT access to each projected column without returning any node data.
const nodeSQL = `SELECT id::text, status, revision::text, active,
	enrolled_fingerprint, enrolled_incarnation::text, enrolled_generation,
	current_fingerprint, current_incarnation::text, current_generation
FROM fleet_core.node LIMIT 0`

// Verify checks one session with a read-only snapshot before startup. The
// caller owns db, the connector configuration and the startup deadline. This
// is not an ACL audit, a migration runner, or a readiness check for the pool.
func Verify(ctx context.Context, db *sql.DB) error {
	if db == nil || ctx == nil || ctx.Err() != nil {
		return errTransaction
	}
	plan, err := migrations.RegisteredPlan()
	if err != nil || len(plan) == 0 {
		return errLedger
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return errTransaction
	}
	defer tx.Rollback()

	var database, role, version, sync, readOnly bool
	if err := tx.QueryRowContext(ctx, sessionSQL).Scan(&database, &role, &version, &sync, &readOnly); err != nil {
		return errSession
	}
	switch {
	case !readOnly:
		return errTransaction
	case !database || !role:
		return errTarget
	case !version:
		return errVersion
	case !sync:
		return errDurability
	}

	var canAccess bool
	if err := tx.QueryRowContext(ctx, accessSQL).Scan(&canAccess); err != nil || !canAccess {
		return errAccess
	}
	if err := checkLedger(ctx, tx, plan); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, nodeSQL)
	if err != nil {
		return errAccess
	}
	if rows.Next() || rows.Err() != nil {
		_ = rows.Close()
		return errAccess
	}
	if err := tx.Commit(); err != nil {
		return errTransaction
	}
	return nil
}

func checkLedger(ctx context.Context, tx *sql.Tx, plan []migrations.Migration) error {
	expected := make(map[int][sha256.Size]byte, len(plan))
	for _, m := range plan {
		expected[m.Version] = sha256.Sum256([]byte(m.SQL))
	}
	// The extra row is necessary to distinguish a complete set from one
	// with surplus entries, while keeping the result bounded.
	rows, err := tx.QueryContext(ctx, `SELECT version, sha256 FROM fleet_core.schema_migrations LIMIT $1`, len(plan)+1)
	if err != nil {
		return errLedger
	}
	defer rows.Close()
	for rows.Next() {
		var version int
		var raw any
		if err := rows.Scan(&version, &raw); err != nil {
			return errLedger
		}
		digest, ok := expected[version]
		applied, binary := raw.([]byte) // Require bytea, not hex or text from the driver.
		if !ok || !binary || !bytes.Equal(applied, digest[:]) {
			return errLedger
		}
		delete(expected, version)
	}
	if rows.Err() != nil || len(expected) != 0 {
		return errLedger
	}
	return nil
}
