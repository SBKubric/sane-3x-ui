//go:build fleet_feed_lab

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"runtime"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/migrations"
	"github.com/lib/pq"
)

// Every failure is one fixed message; no driver error, role or value is kept.
var errReader = errors.New("feed lab reader preflight failed")

const (
	readerDatabase = "fleet_catalog_feed_test"
	readerRole     = "fleet_feed_reader"
	readerVersion  = "170005"
	readerMigrates = 14
)

// Explicit fields only: no DSN, environment, password file, TCP or tracing.
func readerConfig() pq.Config {
	return pq.Config{
		Host: "/var/run/postgresql", Port: 5432,
		User: readerRole, Database: readerDatabase,
		Passfile:       "/dev/null/pgpass-disabled",
		SSLMode:        pq.SSLModeDisable, // Unix domain socket only.
		ConnectTimeout: 2 * time.Second, ApplicationName: "fleet-feed-lab",
		ClientEncoding: "UTF8", Datestyle: "ISO, MDY",
		Runtime: map[string]string{
			"search_path": "pg_catalog,pg_temp", "default_transaction_read_only": "on",
			"lock_timeout": "1s", "statement_timeout": "3s", "idle_in_transaction_session_timeout": "5s",
		},
	}
}

const readerSessionSQL = `SELECT
	pg_catalog.current_database() = 'fleet_catalog_feed_test',
	current_user = 'fleet_feed_reader' AND session_user = 'fleet_feed_reader',
	pg_catalog.current_setting('server_version_num') = '170005',
	pg_catalog.inet_server_addr() IS NULL AND pg_catalog.inet_client_addr() IS NULL,
	pg_catalog.current_setting('default_transaction_read_only') = 'on'
		AND pg_catalog.current_setting('transaction_read_only') = 'on',
	r.rolcanlogin AND NOT (r.rolsuper OR r.rolcreatedb OR r.rolcreaterole OR r.rolbypassrls OR r.rolreplication OR r.rolinherit),
	NOT EXISTS (SELECT 1 FROM pg_catalog.pg_auth_members AS m WHERE m.member = r.oid OR m.roleid = r.oid),
	pg_catalog.has_database_privilege(d.oid, 'CONNECT')
		AND NOT pg_catalog.has_database_privilege(d.oid, 'CREATE')
		AND NOT pg_catalog.pg_has_role(d.datdba, 'MEMBER')
FROM pg_catalog.pg_roles AS r, pg_catalog.pg_database AS d
WHERE r.rolname = current_user AND d.datname = pg_catalog.current_database()`

// Effective privileges through has_*_privilege include PUBLIC and inherited
// grants. Column checks catch writable columns without a table-level grant.
const readerAccessSQL = `WITH rel AS (
	SELECT c.oid, c.relkind, c.relowner, c.relrowsecurity, n.nspname, c.relname
	FROM pg_catalog.pg_class AS c
	JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
	WHERE n.nspname IN ('fleet_core', 'fleet_accounting', 'fleet_feed')
), need(s, t) AS (VALUES
	('fleet_core', 'schema_migrations'), ('fleet_core', 'operation'),
	('fleet_core', 'account'), ('fleet_core', 'subscription'),
	('fleet_accounting', 'ledger'), ('fleet_accounting', 'usage_event'),
	('fleet_accounting', 'usage_cursor'),
	('fleet_feed', 'published_projection'), ('fleet_feed', 'published_usage'),
	('fleet_feed', 'published_sealed'), ('fleet_feed', 'bearer_credential'),
	('fleet_feed', 'owner_checkpoint'))
SELECT
	(SELECT pg_catalog.count(*) = 3 FROM pg_catalog.pg_namespace AS n
		WHERE n.nspname IN ('fleet_core', 'fleet_accounting', 'fleet_feed')
		AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')
		AND NOT pg_catalog.has_schema_privilege(n.oid, 'CREATE')
		AND NOT pg_catalog.pg_has_role(n.nspowner, 'MEMBER')),
	(SELECT pg_catalog.count(*) = 12 FROM rel JOIN need ON need.s = rel.nspname AND need.t = rel.relname
		WHERE rel.relkind = 'r' AND pg_catalog.has_table_privilege(rel.oid, 'SELECT')
		AND NOT pg_catalog.pg_has_role(rel.relowner, 'MEMBER')),
	NOT EXISTS (SELECT 1 FROM rel WHERE rel.relkind IN ('r', 'p', 'v', 'm', 'f')
		AND (pg_catalog.has_table_privilege(rel.oid, 'INSERT,UPDATE,DELETE,TRUNCATE')
			OR pg_catalog.has_any_column_privilege(rel.oid, 'INSERT,UPDATE'))),
	NOT EXISTS (SELECT 1 FROM rel WHERE rel.nspname = 'fleet_core' AND rel.relname IN ('audit', 'outbox')
		AND (pg_catalog.has_table_privilege(rel.oid, 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')
			OR pg_catalog.has_any_column_privilege(rel.oid, 'SELECT,INSERT,UPDATE,REFERENCES'))),
	NOT EXISTS (SELECT 1 FROM rel WHERE rel.relkind = 'S'
		AND CASE WHEN rel.relkind = 'S' THEN pg_catalog.has_sequence_privilege(rel.oid, 'USAGE,UPDATE') ELSE false END),
	EXISTS (SELECT 1 FROM rel WHERE rel.nspname = 'fleet_core' AND rel.relname = 'schema_migrations'
		AND rel.relkind = 'r' AND NOT rel.relrowsecurity)`

// openReader opens the fixed reader pool after a read-only preflight. It
// touches only catalog metadata and the migration ledger, never client data.
func openReader(ctx context.Context) (*sql.DB, error) {
	if ctx == nil || ctx.Err() != nil || runtime.GOOS != "linux" || os.Getenv("PQGO_DEBUG") != "" {
		return nil, errReader
	}
	plan, err := migrations.RegisteredPlan()
	if err != nil || len(plan) != readerMigrates {
		return nil, errReader
	}
	connector, err := pq.NewConnectorConfig(readerConfig())
	if err != nil {
		return nil, errReader
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(30 * time.Second)
	db.SetConnMaxLifetime(2 * time.Minute)
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := preflightReader(pctx, db, plan); err != nil {
		_ = db.Close()
		return nil, errReader
	}
	return db, nil
}

func preflightReader(ctx context.Context, db *sql.DB, plan []migrations.Migration) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return errReader
	}
	defer tx.Rollback()

	var s [8]bool
	if err := tx.QueryRowContext(ctx, readerSessionSQL).Scan(&s[0], &s[1], &s[2], &s[3], &s[4], &s[5], &s[6], &s[7]); err != nil {
		return errReader
	}
	for _, ok := range s {
		if !ok {
			return errReader
		}
	}
	var a [6]bool
	if err := tx.QueryRowContext(ctx, readerAccessSQL).Scan(&a[0], &a[1], &a[2], &a[3], &a[4], &a[5]); err != nil {
		return errReader
	}
	for _, ok := range a {
		if !ok {
			return errReader
		}
	}
	if err := readerLedger(ctx, tx, plan); err != nil {
		return err
	}
	if tx.Commit() != nil {
		return errReader
	}
	return nil
}

// The ledger must hold exactly the registered versions with matching bytea
// digests; surplus, duplicate or missing rows are rejected.
func readerLedger(ctx context.Context, tx *sql.Tx, plan []migrations.Migration) error {
	expected := make(map[int][sha256.Size]byte, len(plan))
	for _, m := range plan {
		expected[m.Version] = sha256.Sum256([]byte(m.SQL))
	}
	if len(expected) != readerMigrates {
		return errReader
	}
	rows, err := tx.QueryContext(ctx, `SELECT version, sha256 FROM fleet_core.schema_migrations LIMIT $1`, len(plan)+1)
	if err != nil {
		return errReader
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var version int
		var raw any
		if rows.Scan(&version, &raw) != nil {
			return errReader
		}
		digest, known := expected[version]
		applied, binary := raw.([]byte)
		if n++; !known || !binary || !bytes.Equal(applied, digest[:]) {
			return errReader
		}
		delete(expected, version)
	}
	if rows.Err() != nil || n != len(plan) || len(expected) != 0 {
		return errReader
	}
	return nil
}
