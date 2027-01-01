//go:build fleet_descriptor_handoff && fleet_publication_pg

// Separated PostgreSQL roles for the isolated feed process check. Everything
// here runs only against the disposable fleet_catalog_feed_test database of the
// socket-only PostgreSQL 17.5 fixture, after explicit identity checks. Roles and
// grants are synthetic and passwordless (the fixture uses trust over the socket).
// Failures print fixed step names only, never database error text or values.
package descriptorhandoff_test

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
)

const (
	frlDB        = "fleet_catalog_feed_test"
	frlReader    = "fleet_feed_reader"
	frlAuthority = "fleet_feed_authority"
	frlPublisher = "fleet_feed_publisher"
	frlValidator = "fleet_feed.valid_usage_reporters(jsonb)"
)

var (
	frlSchemas   = []string{"fleet_core", "fleet_accounting", "fleet_feed"}
	frlPubTables = []string{"fleet_feed.published_projection", "fleet_feed.published_usage", "fleet_feed.published_sealed"}
	frlReadTable = []string{
		"fleet_core.schema_migrations", "fleet_core.operation", "fleet_core.account", "fleet_core.subscription",
		"fleet_accounting.ledger", "fleet_accounting.usage_event", "fleet_accounting.usage_cursor",
		"fleet_feed.published_projection", "fleet_feed.published_usage", "fleet_feed.published_sealed",
		"fleet_feed.bearer_credential", "fleet_feed.owner_checkpoint",
	}
	frlRoleNames = []string{frlReader, frlAuthority, frlPublisher}
)

const frlAttrs = `LOGIN NOSUPERUSER NOINHERIT NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD NULL`

// frlWant is the exact expected grant set of one role.
type frlWant struct {
	usage  []string // schemas with USAGE
	sel    []string // tables with SELECT
	ins    []string // tables with INSERT
	exec   []string // functions with EXECUTE (regprocedure text)
	config string   // role-level settings
}

func frlExpect(role string) frlWant {
	switch role {
	case frlReader:
		return frlWant{usage: frlSchemas, sel: frlReadTable, config: "default_transaction_read_only=on"}
	case frlAuthority:
		return frlWant{usage: []string{"fleet_feed"}, sel: []string{"fleet_feed.owner_checkpoint"}, ins: []string{"fleet_feed.owner_checkpoint"}}
	default:
		return frlWant{usage: []string{"fleet_feed"}, sel: frlPubTables, ins: frlPubTables, exec: []string{frlValidator}}
	}
}

// frlConnect opens a strict, fixed, passwordless socket pool for one fixture role.
func frlConnect(t *testing.T, role string) *sql.DB {
	t.Helper()
	c, err := pq.NewConnectorConfig(pq.Config{
		Host: "/var/run/postgresql", Port: 5432, User: role, Database: frlDB,
		Passfile: "/dev/null/pgpass-disabled", SSLMode: pq.SSLModeDisable,
		ConnectTimeout: 3 * time.Second, ApplicationName: "fleet-feed-roles-test", ClientEncoding: "UTF8",
		Runtime: map[string]string{"search_path": "pg_catalog,pg_temp", "statement_timeout": "5s", "lock_timeout": "2s"},
	})
	pgMust(t, err, "role connector "+role)
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(time.Minute)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func feedRoles(t *testing.T, ctx context.Context, db *sql.DB) *sql.DB {
	t.Helper()
	if !pgBounded(ctx) {
		t.Fatal("test context must be bounded")
	}

	// 1. Explicit identity: superuser fixture session on the disposable database,
	// socket only, exact server, exact 14 registered migrations.
	var ok bool
	pgMust(t, db.QueryRowContext(ctx, `SELECT current_setting('server_version_num') = '170005'
 AND inet_server_addr() IS NULL AND current_setting('listen_addresses') = ''
 AND current_database() = $1 AND current_user = 'postgres' AND session_user = 'postgres'
 AND (SELECT rolsuper FROM pg_roles WHERE rolname = current_user)
 AND current_setting('unix_socket_directories') = '/var/run/postgresql'
 AND (SELECT array_agg(version ORDER BY version)::text FROM fleet_core.schema_migrations) = '{1,2,3,4,5,200,201,202,203,300,301,302,303,304}'`,
		frlDB).Scan(&ok), "roles fixture identity")
	if !ok {
		t.Fatal("unexpected DB fixture for roles")
	}

	// 2. Roles: only fresh ones. A preexisting role of the same name is never
	// resumed or altered; it fails the fixture.
	for _, r := range frlRoleNames {
		var exists bool
		pgMust(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, r).Scan(&exists), "role lookup")
		if exists {
			t.Fatal("fixture role already exists: " + r)
		}
		_, err := db.ExecContext(ctx, `CREATE ROLE `+r+` `+frlAttrs)
		pgMust(t, err, "role create")
	}

	// 3. Grants: exact, table by table. Nothing is granted to PUBLIC.
	var b strings.Builder
	b.WriteString(`GRANT USAGE ON SCHEMA fleet_core, fleet_accounting, fleet_feed TO ` + frlReader + `;
GRANT SELECT ON TABLE ` + strings.Join(frlReadTable, ", ") + ` TO ` + frlReader + `;
ALTER ROLE ` + frlReader + ` SET default_transaction_read_only = on;
GRANT USAGE ON SCHEMA fleet_feed TO ` + frlAuthority + `;
GRANT INSERT, SELECT ON TABLE fleet_feed.owner_checkpoint TO ` + frlAuthority + `;
GRANT USAGE ON SCHEMA fleet_feed TO ` + frlPublisher + `;
GRANT INSERT, SELECT ON TABLE ` + strings.Join(frlPubTables, ", ") + ` TO ` + frlPublisher + `;
GRANT EXECUTE ON FUNCTION ` + frlValidator + ` TO ` + frlPublisher + `;`)
	_, err := db.ExecContext(ctx, b.String())
	pgMust(t, err, "role grants")

	// 4. Effective privileges, read from the catalog for every role against every
	// object of the three application schemas, must equal the expectation exactly
	// (this also exposes any PUBLIC or default grant that interferes).
	for _, r := range frlRoleNames {
		frlVerifyCatalog(t, ctx, db, r, frlExpect(r))
	}

	// 5. Passive session identity check as each role (SELECT only). Only the
	// authority pool (SELECT and INSERT on owner_checkpoint only) is returned; the parent exercises real reads and inserts.
	readerDB, authorityDB, publisherDB := frlConnect(t, frlReader), frlConnect(t, frlAuthority), frlConnect(t, frlPublisher)
	for r, p := range map[string]*sql.DB{frlReader: readerDB, frlAuthority: authorityDB, frlPublisher: publisherDB} {
		frlVerifySession(t, ctx, p, r, r == frlReader)
	}
	return authorityDB
}

func frlVerifyCatalog(t *testing.T, ctx context.Context, db *sql.DB, role string, w frlWant) {
	t.Helper()
	step := "catalog " + role

	// Attributes, no membership, no ownership, no stored password, role settings.
	var ok bool
	pgMust(t, db.QueryRowContext(ctx, `SELECT r.rolcanlogin AND NOT r.rolsuper AND NOT r.rolinherit AND NOT r.rolcreatedb
 AND NOT r.rolcreaterole AND NOT r.rolreplication AND NOT r.rolbypassrls
 AND NOT EXISTS (SELECT 1 FROM pg_auth_members m WHERE m.member = r.oid OR m.roleid = r.oid)
 AND NOT EXISTS (SELECT 1 FROM pg_class c WHERE c.relowner = r.oid)
 AND NOT EXISTS (SELECT 1 FROM pg_proc p WHERE p.proowner = r.oid)
 AND NOT EXISTS (SELECT 1 FROM pg_namespace s WHERE s.nspowner = r.oid)
 AND NOT EXISTS (SELECT 1 FROM pg_database d WHERE d.datdba = r.oid)
 AND coalesce((SELECT string_agg(array_to_string(s.setconfig, ','), ';') FROM pg_db_role_setting s WHERE s.setrole = r.oid), '') = $2
 AND NOT has_database_privilege(r.rolname, current_database(), 'CREATE')
FROM pg_roles r WHERE r.rolname = $1`, role, w.config).Scan(&ok), step+" attributes")
	if !ok {
		t.Fatal("unexpected role attributes: " + role)
	}

	// Schemas: USAGE exactly as expected; CREATE nowhere (including public).
	rows, err := db.QueryContext(ctx, `SELECT n.nspname, has_schema_privilege($1::name, n.oid, 'USAGE'), has_schema_privilege($1::name, n.oid, 'CREATE')
FROM pg_namespace n WHERE n.nspname IN ('fleet_core','fleet_accounting','fleet_feed','public')`, role)
	pgMust(t, err, step+" schemas")
	seen := 0
	for rows.Next() {
		var n string
		var use, create bool
		if err := rows.Scan(&n, &use, &create); err != nil {
			_ = rows.Close()
			t.Fatal("fixture step failed: " + step + " schema scan")
		}
		seen++
		if create || (n != "public" && use != slices.Contains(w.usage, n)) {
			_ = rows.Close()
			t.Fatal("unexpected schema privilege: " + role)
		}
	}
	pgMust(t, rows.Err(), step+" schema rows")
	_ = rows.Close()
	if seen != 4 {
		t.Fatal("fixture step failed: schemas missing")
	}

	// Tables (and sequences): every privilege, table-level and any-column.
	for _, p := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"} {
		frlCheckRelations(t, ctx, db, role, step, p, false, frlTablePriv(p, w))
	}
	for _, p := range []string{"SELECT", "INSERT", "UPDATE", "REFERENCES"} {
		frlCheckRelations(t, ctx, db, role, step, p, true, frlTablePriv(p, w))
	}

	// Functions: EXECUTE only where listed (PUBLIC defaults would show here).
	frows, err := db.QueryContext(ctx, `SELECT p.oid::regprocedure::text, has_function_privilege($1::name, p.oid, 'EXECUTE')
FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname IN ('fleet_core','fleet_accounting','fleet_feed')`, role)
	pgMust(t, err, step+" functions")
	defer func() { _ = frows.Close() }()
	found := 0
	for frows.Next() {
		var name string
		var has bool
		pgMust(t, frows.Scan(&name, &has), step+" function scan")
		want := slices.Contains(w.exec, name)
		if want {
			found++
		}
		if has != want {
			t.Fatal("unexpected function privilege: " + role)
		}
	}
	pgMust(t, frows.Err(), step+" function rows")
	if found != len(w.exec) {
		t.Fatal("expected function is missing: " + role)
	}
}

func frlTablePriv(priv string, w frlWant) func(string) bool {
	return func(table string) bool {
		switch priv {
		case "SELECT":
			return slices.Contains(w.sel, table)
		case "INSERT":
			return slices.Contains(w.ins, table)
		}
		return false
	}
}

func frlCheckRelations(t *testing.T, ctx context.Context, db *sql.DB, role, step, priv string, anyColumn bool, want func(string) bool) {
	t.Helper()
	fn, kinds := `has_table_privilege`, `'r','p','v','m','f','S'`
	if anyColumn {
		fn, kinds = `has_any_column_privilege`, `'r','p','v','m','f'`
	}
	rows, err := db.QueryContext(ctx, `SELECT n.nspname || '.' || c.relname, `+fn+`($1::name, c.oid, $2)
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname IN ('fleet_core','fleet_accounting','fleet_feed') AND c.relkind IN (`+kinds+`)`, role, priv)
	pgMust(t, err, step+" relations "+priv)
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var name string
		var has bool
		pgMust(t, rows.Scan(&name, &has), step+" relation scan")
		n++
		if has != want(name) {
			t.Fatal("unexpected " + priv + " privilege: " + role)
		}
	}
	pgMust(t, rows.Err(), step+" relation rows")
	if n < len(frlReadTable) {
		t.Fatal("fixture step failed: relations missing")
	}
}

// frlVerifySession checks the real connection of one role.
func frlVerifySession(t *testing.T, ctx context.Context, db *sql.DB, role string, readOnly bool) {
	t.Helper()
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var ok bool
	pgMust(t, db.QueryRowContext(sctx, `SELECT current_user = $1 AND session_user = $1 AND current_database() = $2
 AND current_setting('server_version_num') = '170005' AND inet_server_addr() IS NULL
 AND NOT (SELECT rolsuper OR rolinherit OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls FROM pg_roles WHERE rolname = current_user)
 AND NOT pg_has_role(current_user, 'pg_read_all_data', 'MEMBER') AND NOT pg_has_role(current_user, 'pg_write_all_data', 'MEMBER')
 AND NOT pg_has_role(current_user, 'pg_database_owner', 'MEMBER')
 AND (current_setting('default_transaction_read_only') = 'on') = $3`, role, frlDB, readOnly).Scan(&ok), "session identity "+role)
	if !ok {
		t.Fatal("unexpected session identity: " + role)
	}
}
