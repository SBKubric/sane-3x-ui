package migrations

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// RegisteredBootstrapSQL renders one PostgreSQL 17 transaction from RegisteredPlan.
// It does not open a connection. Execute the whole script in a fresh session with
// stop-on-error enabled, outside any existing transaction. Only reviewed,
// transactional SQL for fleet_core, E07's 0200 through 0203 and E08's 0300 through 0304 is supported.
func RegisteredBootstrapSQL() (string, error) {
	plan, err := RegisteredPlan()
	if err != nil {
		return "", err
	}
	return renderBootstrapSQL(plan)
}

// renderBootstrapSQL takes a plan already validated and sorted by Plan.
func renderBootstrapSQL(plan []Migration) (string, error) {
	if len(plan) == 0 || plan[0].Version != 1 {
		return "", fmt.Errorf("fleet_core bootstrap requires migration 1")
	}
	versions := make([]string, 0, len(plan))
	hasLedger, hasUsage, hasUnlimited := false, false, false
	hasProjection, hasPublishedUsage, hasBearerDirectory, hasSealed := false, false, false, false
	for _, m := range plan {
		// Plan validates the owner/package/schema tuple. A reserved range alone
		// does not opt an entire package into execution.
		accounting := m.Schema == "fleet_accounting" && (m.Version == 200 ||
			(m.Version == 201 && hasLedger) || (m.Version == 202 && hasLedger && hasUsage) ||
			(m.Version == 203 && hasLedger && hasUsage && hasUnlimited))
		// Admit only the registered E08 prefix, in order.
		publication := m.Schema == "fleet_feed" && (m.Version == 300 ||
			(m.Version == 301 && hasProjection) ||
			(m.Version == 302 && hasProjection && hasPublishedUsage) ||
			(m.Version == 303 && hasProjection && hasPublishedUsage && hasBearerDirectory) ||
			(m.Version == 304 && hasProjection && hasPublishedUsage && hasBearerDirectory && hasSealed))
		if (m.Schema != "fleet_core" && !accounting && !publication) || validate(m) != nil {
			return "", fmt.Errorf("migration %d is outside fleet_core and supported E07/E08 bootstrap order", m.Version)
		}
		switch m.Version {
		case 200:
			hasLedger = true
		case 201:
			hasUsage = true
		case 202:
			hasUnlimited = true
		case 300:
			hasProjection = true
		case 301:
			hasPublishedUsage = true
		case 302:
			hasBearerDirectory = true
		case 303:
			hasSealed = true
		}
		versions = append(versions, fmt.Sprint(m.Version))
	}

	var body strings.Builder
	body.WriteString(`DECLARE
    recorded_sha256 bytea;
    unknown_version integer;
BEGIN
    IF pg_catalog.to_regclass('fleet_core.schema_migrations') IS NULL THEN
`)
	// Let the registered 0001 create the schema. Without a ledger, an existing
	// fleet_core is a conflict, not proof of an applied migration.
	writeMigrationSQL(&body, plan[0])
	body.WriteString(`        CREATE TABLE fleet_core.schema_migrations (
            version integer PRIMARY KEY,
            sha256 bytea NOT NULL CHECK (pg_catalog.octet_length(sha256) = 32),
            applied_at timestamptz NOT NULL DEFAULT pg_catalog.clock_timestamp()
        );
`)
	writeMigrationRecord(&body, plan[0])
	fmt.Fprintf(&body, `    END IF;

    SELECT version INTO unknown_version FROM fleet_core.schema_migrations
        WHERE version NOT IN (%s) ORDER BY version LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'unknown applied fleet_core migration %%', unknown_version;
    END IF;
`, strings.Join(versions, ", "))

	for _, m := range plan {
		fmt.Fprintf(&body, `
    SELECT sha256 INTO recorded_sha256 FROM fleet_core.schema_migrations WHERE version = %d;
    IF FOUND THEN
        IF recorded_sha256 IS DISTINCT FROM %s THEN
            RAISE EXCEPTION 'fleet_core migration %d checksum mismatch';
        END IF;
    ELSE
`, m.Version, checksumSQL(m), m.Version)
		if m.Version == 1 {
			body.WriteString("        RAISE EXCEPTION 'missing fleet_core bootstrap migration 1 in ledger';\n")
		} else {
			writeMigrationSQL(&body, m)
			writeMigrationRecord(&body, m)
		}
		body.WriteString("    END IF;\n")
	}
	body.WriteString("END;\n")

	// READ COMMITTED and the separate lock statement let a waiter get a new
	// snapshot for the DO after the preceding owner commits the initial DDL.
	const header = `BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL search_path = pg_catalog, pg_temp;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '30s';
SET LOCAL transaction_timeout = '60s';
-- Database-local, transaction-scoped key reserved for Fleet E02 bootstrap.
SELECT pg_catalog.pg_advisory_xact_lock(1179403589, 4538418);
`
	return header + "DO " + dollarQuote("fleet_bootstrap", body.String()) + " LANGUAGE plpgsql;\nCOMMIT;\n", nil
}

func writeMigrationSQL(body *strings.Builder, m Migration) {
	fmt.Fprintf(body, "        EXECUTE %s;\n", dollarQuote("fleet_sql", m.SQL))
}

func writeMigrationRecord(body *strings.Builder, m Migration) {
	fmt.Fprintf(body, "        INSERT INTO fleet_core.schema_migrations (version, sha256) VALUES (%d, %s);\n", m.Version, checksumSQL(m))
}

func checksumSQL(m Migration) string {
	return fmt.Sprintf("pg_catalog.decode('%x', 'hex')", sha256.Sum256([]byte(m.SQL)))
}

func dollarQuote(tag, text string) string {
	for i := 0; ; i++ {
		delimiter := fmt.Sprintf("$%s_%d$", tag, i)
		if !strings.Contains(text, delimiter) {
			// Line breaks keep a trailing SQL comment from swallowing appended
			// text and keep delimiters from overlapping with the payload.
			return delimiter + "\n" + text + "\n" + delimiter
		}
	}
}
