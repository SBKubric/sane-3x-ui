//go:build fleet_neutral_process

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	psqlTimeout = 5 * time.Second
	labWhere    = `current_database() = 'fleet_neutral_lab'
    AND current_user = 'postgres' AND session_user = 'postgres'
    AND current_setting('server_version_num') = '170005'
    AND inet_server_addr() IS NULL AND inet_client_addr() IS NULL
    AND current_setting('listen_addresses') = '' AND NOT pg_is_in_recovery()
    AND current_setting('transaction_read_only') = 'off'`
	sessionSettings  = "SET search_path = pg_catalog;\nSET statement_timeout = '3s';\nSET lock_timeout = '1s';\n"
	transactionStart = "BEGIN;\nSET LOCAL synchronous_commit = on;\n"
	emptyNodesSQL    = "SELECT NOT EXISTS (SELECT 1 FROM fleet_core.node);\n"
)

type labDB struct{ psql string }

type rowFixture struct{ fingerprint string }

var fingerprintPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func fixtureRow(fingerprint string) (rowFixture, error) {
	if !fingerprintPattern.MatchString(fingerprint) {
		return rowFixture{}, errors.New("synthetic leaf fingerprint is not canonical")
	}
	return rowFixture{fingerprint}, nil
}

func findLabDB() (labDB, error) {
	account, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil || os.Geteuid() == 0 || os.Getuid() != os.Geteuid() || account.Username != "postgres" {
		return labDB{}, errors.New("fixture runner must be the non-root OS user postgres")
	}
	// Never use PATH from the caller to choose a program allowed to mutate SQL.
	for _, path := range []string{"/usr/lib/postgresql/17/bin/psql", "/usr/local/bin/psql", "/usr/bin/psql"} {
		if executable(path) != nil {
			return labDB{path}, nil
		}
	}
	return labDB{}, errors.New("psql not found at a supported absolute fixture path")
}

func guardedSQL(body string) string {
	// gset emits no rows; a false guard never executes the body and cannot
	// produce its required success sentinel. Check on each new local connection.
	return "SELECT (" + labWhere + ") AS safe_lab\n\\gset\n\\if :safe_lab\n" + body + "\\endif\n"
}

func (db labDB) expect(ctx context.Context, phase, sql, want string) error {
	ctx, cancel := context.WithTimeout(ctx, psqlTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, db.psql, "-X", "-w", "-h", "/var/run/postgresql", "-p", "5432", "-U", "postgres",
		"-d", "fleet_neutral_lab", "-v", "ON_ERROR_STOP=1", "-qAt", "-f", "-")
	cmd.Env = append(childEnv(), "PGPASSFILE=/dev/null", "PGSERVICEFILE=/dev/null", "PGCONNECT_TIMEOUT=3", "PGGSSENCMODE=disable")
	cmd.Stdin = strings.NewReader(sessionSettings + sql)
	var stdout outputCapture
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &stdout, io.Discard, childWaitDelay
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New(phase + ": PostgreSQL deadline or cancellation")
	}
	if err != nil {
		return errors.New(phase + ": local psql failed (check socket, role, migrations and SQL privileges)")
	}
	if value, overflow := stdout.snapshot(); overflow || value != want {
		return errors.New(phase + ": PostgreSQL did not confirm the expected lab state")
	}
	return nil
}

func (db labDB) preflight(ctx context.Context) error {
	if err := db.expect(ctx, "fixture preflight (PG17.5, lab database, postgres role, writable Unix-only instance)", "SELECT ("+labWhere+");\n", "t\n"); err != nil {
		return err
	}
	return db.expect(ctx, "fixture preflight (node table must be empty)", guardedSQL(emptyNodesSQL), "t\n")
}

func (r rowFixture) owned() string {
	return "id = '" + nodeID + "' AND enrolled_fingerprint = '" + r.fingerprint +
		"' AND enrolled_incarnation = '" + incarnation + "' AND enrolled_generation = '" + generation + "'"
}

func (r rowFixture) unchanged() string {
	return r.owned() + " AND status = 'PENDING_APPROVAL' AND current_fingerprint = '" + r.fingerprint +
		"' AND current_incarnation = '" + incarnation + "' AND current_generation = '" + generation + "'"
}

func (r rowFixture) insertSQL() string {
	return transactionStart + `LOCK TABLE fleet_core.node IN SHARE ROW EXCLUSIVE MODE;
WITH changed AS (
    INSERT INTO fleet_core.node (id, status, revision, active,
        enrolled_fingerprint, enrolled_incarnation, enrolled_generation,
        current_fingerprint, current_incarnation, current_generation)
    SELECT '` + nodeID + `'::uuid, 'PENDING_APPROVAL', 1, TRUE,
        '` + r.fingerprint + `', '` + incarnation + `'::uuid, '` + generation + `',
        '` + r.fingerprint + `', '` + incarnation + `'::uuid, '` + generation + `'
    WHERE NOT EXISTS (SELECT 1 FROM fleet_core.node)
    RETURNING 1
)
SELECT count(*) FROM changed;
COMMIT;
`
}

func (r rowFixture) revokeSQL() string {
	return transactionStart + "WITH changed AS (\n" +
		"    UPDATE fleet_core.node SET active = FALSE, revision = revision + 1 WHERE " + r.unchanged() + " AND active = TRUE AND revision = 1\n" +
		"    RETURNING 1\n)\nSELECT count(*) FROM changed;\nCOMMIT;\n"
}

func (r rowFixture) readbackSQL(revoked bool) string {
	state := "active = TRUE AND revision = 1"
	if revoked {
		state = "active = FALSE AND revision = 2"
	}
	return "SELECT (count(*) = 1 AND count(*) FILTER (WHERE " + r.unchanged() + " AND " + state + ") = 1) FROM fleet_core.node;\n"
}

func (r rowFixture) cleanupSQL() string {
	return transactionStart + "WITH removed AS (DELETE FROM fleet_core.node WHERE " + r.owned() +
		" RETURNING 1)\nSELECT count(*) <= 1 FROM removed;\nCOMMIT;\n"
}

func (r rowFixture) absentSQL() string {
	return "SELECT NOT EXISTS (SELECT 1 FROM fleet_core.node WHERE " + r.owned() + ");\n"
}
