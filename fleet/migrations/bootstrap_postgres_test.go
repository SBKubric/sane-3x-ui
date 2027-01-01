package migrations

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// currentLedgerLiteral is the single current-plan ledger literal; the pinned
// independent array is wantVersions in TestPostgres17Bootstrap.
const currentLedgerLiteral = "{1,2,3,4,5,200,201,202,203,300,301,302,303,304}"

const postgres17Image = "sha256:8663c6099632b20b61322e6f9a0a6aa4034ed061bfec05949566f352b92dc5fa"

func TestPostgres17Bootstrap(t *testing.T) {
	if os.Getenv("FLEET_TEST_POSTGRES") != "1" {
		t.Skip("set FLEET_TEST_POSTGRES=1 to run against a disposable local PostgreSQL 17 container")
	}
	pg := startPostgres17(t)
	script, err := RegisteredBootstrapSQL()
	if err != nil {
		t.Fatal(err)
	}
	plan := registeredBootstrapPlan(t)
	core := plan[0]
	wantVersions := []int{1, 2, 3, 4, 5, 200, 201, 202, 203, 300, 301, 302, 303, 304}
	if len(plan) != len(wantVersions) {
		t.Fatalf("registered plan has %d migrations; want %d", len(plan), len(wantVersions))
	}
	for i, m := range plan {
		if int(m.Version) != wantVersions[i] {
			t.Fatalf("registered plan[%d] is %d; want %d", i, m.Version, wantVersions[i])
		}
	}
	// Exact historical thirteen-entry predecessor (full plan excluding 0304) in a fresh slice.
	prior13 := make([]Migration, 0, len(plan)-1)
	for _, m := range plan {
		if m.Version != 304 {
			prior13 = append(prior13, m)
		}
	}
	want13 := []int{1, 2, 3, 4, 5, 200, 201, 202, 203, 300, 301, 302, 303}
	if len(prior13) != len(want13) {
		t.Fatal("historical thirteen-entry plan must omit exactly 0304")
	}
	for i, m := range prior13 {
		if int(m.Version) != want13[i] {
			t.Fatalf("historical thirteen-entry plan[%d] is %d; want %d", i, m.Version, want13[i])
		}
	}
	prior13Script := fixtureScript(t, prior13...)
	// Exact historical twelve-entry predecessor (prior13 excluding 0303) in a fresh slice.
	prior12 := make([]Migration, 0, len(prior13)-1)
	for _, m := range prior13 {
		if m.Version != 303 {
			prior12 = append(prior12, m)
		}
	}
	want12 := []int{1, 2, 3, 4, 5, 200, 201, 202, 203, 300, 301, 302}
	if len(prior12) != len(want12) {
		t.Fatal("historical twelve-entry plan must omit exactly 0303")
	}
	for i, m := range prior12 {
		if int(m.Version) != want12[i] {
			t.Fatalf("historical twelve-entry plan[%d] is %d; want %d", i, m.Version, want12[i])
		}
	}
	prior12Script := fixtureScript(t, prior12...)
	// Exact historical eleven-entry predecessor (prior12 excluding 0302) in a fresh slice.
	prior11 := make([]Migration, 0, len(prior12)-1)
	for _, m := range prior12 {
		if m.Version != 302 {
			prior11 = append(prior11, m)
		}
	}
	want11 := []int{1, 2, 3, 4, 5, 200, 201, 202, 203, 300, 301}
	if len(prior11) != len(want11) {
		t.Fatal("historical eleven-entry plan must omit exactly 0302")
	}
	for i, m := range prior11 {
		if int(m.Version) != want11[i] {
			t.Fatalf("historical eleven-entry plan[%d] is %d; want %d", i, m.Version, want11[i])
		}
	}
	prior11Script := fixtureScript(t, prior11...)
	// Historical ten-entry 0004 predecessor (no 0005) derived from prior11; plan is never mutated.
	prior10 := make([]Migration, 0, len(prior11)-1)
	for _, m := range prior11 {
		if m.Version != 5 {
			prior10 = append(prior10, m)
		}
	}
	want10 := []int{1, 2, 3, 4, 200, 201, 202, 203, 300, 301}
	if len(prior10) != len(want10) {
		t.Fatal("historical ten-entry plan must omit exactly 0005")
	}
	for i, m := range prior10 {
		if int(m.Version) != want10[i] {
			t.Fatalf("historical ten-entry plan[%d] is %d; want %d", i, m.Version, want10[i])
		}
	}
	priorScript := fixtureScript(t, prior10...)
	// Historical nine-entry plan (no 0004, no 0005) in another fresh slice.
	oldPlan := make([]Migration, 0, len(prior11)-2)
	for _, m := range prior11 {
		if m.Version != 4 && m.Version != 5 {
			oldPlan = append(oldPlan, m)
		}
	}
	want9 := []int{1, 2, 3, 200, 201, 202, 203, 300, 301}
	if len(oldPlan) != len(want9) {
		t.Fatal("historical plan must omit exactly 0004 and 0005")
	}
	for i, m := range oldPlan {
		if int(m.Version) != want9[i] {
			t.Fatalf("historical nine-entry plan[%d] is %d; want %d", i, m.Version, want9[i])
		}
	}
	oldScript := fixtureScript(t, oldPlan...)

	t.Run("reconcile_upgrade_rollback_and_retry", func(t *testing.T) {
		// Historical 0202 -> 0203 upgrade: exact seven-version prefix, not the full plan.
		if len(oldPlan) != 9 || oldPlan[6].Version != 203 {
			t.Fatal("missing registered 0203 prefix")
		}
		checkReconcileUpgrade(t, pg, oldPlan[:7], fixtureScript(t, oldPlan[:7]...))
	})

	t.Run("publication_upgrade_rollback_and_retry", func(t *testing.T) {
		if len(oldPlan) != 9 || oldPlan[7].Version != 300 || oldPlan[8].Version != 301 {
			t.Fatal("missing registered E08 0300")
		}
		checkPublicationUpgrade(t, pg, oldPlan[:8], fixtureScript(t, oldPlan[:8]...))
	})

	t.Run("published_usage_upgrade_rollback_and_retry", func(t *testing.T) {
		checkUsageUpgrade(t, pg, oldPlan, oldScript)
	})

	t.Run("catalog_upgrade_rollback_and_retry", func(t *testing.T) {
		checkCatalogUpgrade(t, pg, prior10, priorScript)
	})

	t.Run("single_subscription_upgrade_rollback_and_retry", func(t *testing.T) {
		checkSingleUpgrade(t, pg, prior11, prior11Script)
	})

	t.Run("bearer_directory_upgrade_rollback_and_retry", func(t *testing.T) {
		checkBearerUpgrade(t, pg, prior12, prior12Script)
	})

	t.Run("sealed_upgrade_rollback_and_retry", func(t *testing.T) {
		checkSealedUpgrade(t, pg, prior13, prior13Script)
	})

	t.Run("owner_checkpoint_upgrade_rollback_and_retry", func(t *testing.T) {
		checkCheckpointUpgrade(t, pg, plan, script)
	})

	t.Run("first_run_repeat_and_drift", func(t *testing.T) {
		db := pg.createDB(t, "fleet_repeat")
		pg.must(t, db, script)
		const state = `SELECT version, encode(sha256, 'hex'), xmin, ctid, applied_at FROM fleet_core.schema_migrations ORDER BY version;`
		before := pg.must(t, db, state)
		rows := strings.Split(before, "\n")
		if len(rows) != 14 || len(plan) != 14 {
			t.Fatalf("expected ledger rows 1,2,3,4,5,200,201,202,203,300,301,302,303,304; got %q", before)
		}
		// Ledger rows are ordered by version; plan order is asserted above.
		for i, m := range plan {
			if !strings.HasPrefix(rows[i], fmt.Sprintf("%d|%x|", m.Version, sha256.Sum256([]byte(m.SQL)))) {
				t.Fatalf("unexpected checksum for migration %04d: %q", m.Version, rows[i])
			}
		}
		if got := pg.must(t, db, `SELECT count(*) FROM pg_catalog.pg_tables WHERE schemaname = 'fleet_core' AND tablename IN ('operation', 'audit', 'outbox');`); got != "3" {
			t.Fatalf("expected operation, audit and outbox tables, got %s", got)
		}
		pg.must(t, db, script)
		if after := pg.must(t, db, state); after != before {
			t.Fatalf("repeat changed ledger: %q -> %q", before, after)
		}

		for i, m := range plan {
			changed := append([]Migration(nil), plan...)
			changed[i].SQL += "\n-- byte-level drift even though DDL is unchanged"
			pg.wantError(t, db, fixtureScript(t, changed...), fmt.Sprintf("fleet_core migration %d checksum mismatch", m.Version))
		}
		if after := pg.must(t, db, state); after != before {
			t.Fatalf("rejected migration changed ledger: %q -> %q", before, after)
		}
	})

	t.Run("upgrade_from_0001", func(t *testing.T) {
		db := pg.createDB(t, "fleet_upgrade")
		pg.must(t, db, fixtureScript(t, core))
		const first = `SELECT sha256, xmin, ctid, applied_at FROM fleet_core.schema_migrations WHERE version = 1;`
		before := pg.must(t, db, first)
		pg.must(t, db, script)
		if after := pg.must(t, db, first); before == "" || after != before {
			t.Fatalf("upgrade changed the 0001 record: %q -> %q", before, after)
		}
		if got := pg.must(t, db, `SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != currentLedgerLiteral {
			t.Fatalf("upgrade ledger has %q; want %s", got, currentLedgerLiteral)
		}
	})

	t.Run("upgrade_from_0001_0002_0200", func(t *testing.T) {
		if len(plan) != 14 || plan[5].Version != 200 || plan[6].Version != 201 {
			t.Fatal("missing enrollment or usage registration")
		}
		db := pg.createDB(t, "fleet_upgrade_usage")
		previous := fixtureScript(t, plan[0], plan[1], plan[5])
		pg.must(t, db, previous)
		const history = `SELECT version,sha256,xmin,ctid,applied_at FROM fleet_core.schema_migrations WHERE version IN (1,2,200) ORDER BY version;`
		before := pg.must(t, db, history)
		bad := append([]Migration(nil), plan...)
		bad[6].SQL += "\nSELECT 1 / 0;"
		pg.wantError(t, db, fixtureScript(t, bad...), "division by zero")
		if got := pg.must(t, db, `SELECT to_regclass('fleet_core.node') IS NULL AND to_regclass('fleet_core.agent') IS NULL AND to_regclass('fleet_accounting.usage_cursor') IS NULL AND to_regclass('fleet_accounting.usage_event') IS NULL, array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != "t|{1,2,200}" {
			t.Fatalf("failed 0201 did not roll back both owners: %s", got)
		}
		pg.must(t, db, script)
		if got := pg.must(t, db, `SELECT to_regclass('fleet_core.node') IS NOT NULL AND to_regclass('fleet_core.agent') IS NOT NULL AND to_regclass('fleet_accounting.usage_cursor') IS NOT NULL AND to_regclass('fleet_accounting.usage_event') IS NOT NULL, array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != "t|"+currentLedgerLiteral {
			t.Fatalf("missing upgraded state: %s", got)
		}
		pg.wantError(t, db, previous, "unknown applied fleet_core migration 3")
		pg.must(t, db, script)
		if before == "" || before != pg.must(t, db, history) {
			t.Fatal("upgrade rewrote an existing migration")
		}
	})

	t.Run("unlimited_upgrade_rollback_and_retry", func(t *testing.T) {
		if len(oldPlan) != 9 || oldPlan[5].Version != 202 || oldPlan[6].Version != 203 {
			t.Fatal("missing registered 0202 or 0203")
		}
		// Exercise the exact historical 0201 -> 0202 upgrade, without 0203.
		through202 := oldPlan[:6]
		script202 := fixtureScript(t, through202...)
		db := pg.createDB(t, "fleet_upgrade_unlimited")
		previous := fixtureScript(t, oldPlan[:5]...)
		pg.must(t, db, previous)
		const history = `SELECT version, encode(sha256, 'hex'), xmin, ctid, applied_at FROM fleet_core.schema_migrations ORDER BY version;`
		const schema = `SELECT
    (SELECT attnotnull FROM pg_attribute WHERE attrelid = 'fleet_accounting.ledger'::regclass AND attname = 'quota'),
    (SELECT attnotnull FROM pg_attribute WHERE attrelid = 'fleet_accounting.usage_event'::regclass AND attname = 'grant_id'),
    EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'fleet_accounting.ledger'::regclass AND conname = 'ledger_unlimited_no_holds'),
    to_regprocedure('fleet_accounting.open_unlimited_ledger(uuid,bigint,bigint)') IS NOT NULL;`
		const routines = `SELECT oid, pg_get_functiondef(oid), proacl FROM pg_proc WHERE oid IN (
    'fleet_accounting.open_ledger(uuid,bigint,bigint,bigint)'::regprocedure,
    'fleet_accounting.claim_bytes(uuid,uuid,uuid,uuid,bigint,uuid,uuid,bigint,bigint,bigint,bigint,boolean,bigint,bigint)'::regprocedure,
    'fleet_accounting.apply_usage(uuid,uuid,uuid,bigint,uuid,bigint,jsonb)'::regprocedure) ORDER BY oid;`
		if got := pg.must(t, db, `SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != "{1,2,3,200,201}" {
			t.Fatalf("unexpected starting ledger versions: %s", got)
		}
		if got := pg.must(t, db, schema); got != "t|t|f|f" {
			t.Fatalf("unexpected 0201 schema: %s", got)
		}
		before, beforeRoutines := pg.must(t, db, history), pg.must(t, db, routines)

		broken := append([]Migration(nil), through202...)
		broken[5].SQL += "\nSELECT 1 / 0;"
		pg.wantError(t, db, fixtureScript(t, broken...), "division by zero")
		if got := pg.must(t, db, schema); got != "t|t|f|f" {
			t.Fatalf("failed 0202 left schema changes: %s", got)
		}
		if pg.must(t, db, history) != before || pg.must(t, db, routines) != beforeRoutines {
			t.Fatal("failed 0202 changed migration history or replaced a routine")
		}

		pg.must(t, db, script202)
		if got := pg.must(t, db, schema); got != "f|f|t|t" {
			t.Fatalf("missing 0202 schema after retry: %s", got)
		}
		after := pg.must(t, db, history)
		added, ok := strings.CutPrefix(after, before+"\n")
		if !ok || strings.Contains(added, "\n") || !strings.HasPrefix(added, fmt.Sprintf("202|%x|", sha256.Sum256([]byte(oldPlan[5].SQL)))) {
			t.Fatalf("upgrade did not append exactly the 0202 checksum record: %q", after)
		}
		afterRoutines := pg.must(t, db, routines)
		if afterRoutines == beforeRoutines {
			t.Fatal("upgrade did not replace the accounting routines")
		}
		pg.wantError(t, db, previous, "unknown applied fleet_core migration 202")
		pg.must(t, db, script202)
		if pg.must(t, db, history) != after || pg.must(t, db, routines) != afterRoutines || pg.must(t, db, schema) != "f|f|t|t" {
			t.Fatal("rejected downgrade or current repeat changed 0202 state")
		}
	})

	t.Run("accounting_upgrade_rollback_and_retry", func(t *testing.T) {
		if len(plan) != 14 || plan[5].Version != 200 {
			t.Fatal("missing accounting migration in registered plan")
		}
		db := pg.createDB(t, "fleet_upgrade_accounting")
		pg.must(t, db, fixtureScript(t, plan[:2]...))
		const earlier = `SELECT version, sha256, xmin, ctid, applied_at FROM fleet_core.schema_migrations WHERE version IN (1,2) ORDER BY version;`
		before := pg.must(t, db, earlier)
		broken := plan[5]
		broken.SQL += "\nSELECT 1 / 0;"
		pg.wantError(t, db, fixtureScript(t, core, plan[1], broken), "division by zero")
		if got := pg.must(t, db, `SELECT to_regnamespace('fleet_accounting') IS NULL, array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != "t|{1,2}" {
			t.Fatalf("failed accounting upgrade left partial state: %s", got)
		}
		pg.must(t, db, script)
		if after := pg.must(t, db, earlier); before == "" || before != after {
			t.Fatal("accounting upgrade rewrote core history")
		}
		if got := pg.must(t, db, `SELECT array_agg(tablename ORDER BY tablename) FROM pg_catalog.pg_tables WHERE schemaname='fleet_accounting';`); got != "{byte_grant,ledger,usage_cursor,usage_event}" {
			t.Fatalf("accounting tables after retry: %s", got)
		}
		const open = `SELECT fleet_accounting.open_ledger('10000000-0000-4000-8000-000000000001', 8, 100, 10);`
		if got := pg.must(t, db, open); got != "ok" {
			t.Fatalf("registered accounting function returned %s", got)
		}
		pg.must(t, db, script)
		if got := pg.must(t, db, `SELECT quota, spent, reserved, quarantined FROM fleet_accounting.ledger;`); got != "100|10|0|0" {
			t.Fatalf("repeat changed accounting state: %s", got)
		}
	})

	t.Run("untracked_accounting_schema_is_not_adopted", func(t *testing.T) {
		db := pg.createDB(t, "fleet_existing_accounting")
		pg.must(t, db, `CREATE SCHEMA fleet_accounting; CREATE TABLE fleet_accounting.preexisting (id int);`)
		pg.wantError(t, db, script, `schema "fleet_accounting" already exists`)
		if got := pg.must(t, db, `SELECT to_regclass('fleet_accounting.preexisting') IS NOT NULL AND to_regnamespace('fleet_core') IS NULL;`); got != "t" {
			t.Fatal("untracked accounting conflict left partial bootstrap")
		}
	})

	t.Run("parallel_first_runs", func(t *testing.T) {
		db := pg.createDB(t, "fleet_parallel")
		// A database default must not pin the waiters to a pre-commit snapshot.
		pg.must(t, db, `ALTER DATABASE fleet_parallel SET default_transaction_isolation TO 'repeatable read';`)
		// Hold the same lock in a third session so both callers have to wait.
		// Separate client processes and observed server-side waiters avoid a
		// false pass caused by sequential client scheduling.
		release := pg.holdBootstrapLock(t, db)
		results := make(chan error, 2)
		var workers sync.WaitGroup
		for range 2 {
			workers.Go(func() {
				_, err := pg.query(db, script)
				results <- err
			})
		}
		defer func() {
			release()
			workers.Wait()
		}()
		awaitPostgres(t, 4*time.Second, func() bool {
			return pg.must(t, db, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory';`) == "2"
		}, "two concurrent advisory lock waiters")
		release()
		for range 2 {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
		if t.Failed() {
			return
		}
		if got := pg.must(t, db, `SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != currentLedgerLiteral {
			t.Fatalf("parallel bootstrap recorded %q; want %s", got, currentLedgerLiteral)
		}
	})

	t.Run("lock_timeout_can_be_retried", func(t *testing.T) {
		db := pg.createDB(t, "fleet_contention")
		release := pg.holdBootstrapLock(t, db)
		pg.wantError(t, db, script, "canceling statement due to lock timeout")
		if got := pg.must(t, db, `SELECT to_regnamespace('fleet_core') IS NULL;`); got != "t" {
			t.Fatal("bootstrap wrote before acquiring the lock")
		}
		release()
		pg.must(t, db, script)
		if got := pg.must(t, db, `SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != currentLedgerLiteral {
			t.Fatalf("retry after lock timeout recorded %q; want %s", got, currentLedgerLiteral)
		}
	})

	t.Run("failed_batch_rolls_back_and_retries", func(t *testing.T) {
		db := pg.createDB(t, "fleet_retry")
		next := core
		next.Version = 99
		next.SQL = `CREATE TABLE fleet_core.retry_probe (message text);
INSERT INTO fleet_core.retry_probe VALUES ('$fleet_sql_0$ $fleet_bootstrap_0$ ''quoted''');`
		broken := next
		broken.SQL += "\nSELECT 1 / 0;"
		pg.wantError(t, db, fixtureScript(t, broken, plan[1], core), "division by zero")
		if got := pg.must(t, db, `SELECT to_regnamespace('fleet_core') IS NULL;`); got != "t" {
			t.Fatal("failed transaction left the fleet_core schema (ledger and DDL were not rolled back)")
		}
		pg.must(t, db, fixtureScript(t, next, plan[1], core))
		if got := pg.must(t, db, `SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != "{1,2,99}" {
			t.Fatalf("retry ledger has %q; want {1,2,99}", got)
		}
		if got := pg.must(t, db, `SELECT message FROM fleet_core.retry_probe;`); got != "$fleet_sql_0$ $fleet_bootstrap_0$ 'quoted'" {
			t.Fatalf("retry SQL was not executed intact: %q", got)
		}
		pg.wantError(t, db, script, "unknown applied fleet_core migration 99")
	})

	t.Run("untracked_schema_is_not_adopted", func(t *testing.T) {
		db := pg.createDB(t, "fleet_existing")
		pg.must(t, db, `CREATE SCHEMA fleet_core; CREATE TABLE fleet_core.preexisting (id int);`)
		pg.wantError(t, db, script, `schema "fleet_core" already exists`)
		if got := pg.must(t, db, `SELECT to_regclass('fleet_core.preexisting') IS NOT NULL AND to_regclass('fleet_core.schema_migrations') IS NULL;`); got != "t" {
			t.Fatal("bootstrap modified untracked schema")
		}
	})
}

func fixtureScript(t *testing.T, migrations ...Migration) string {
	t.Helper()
	plan, err := Plan(migrations...)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := renderBootstrapSQL(plan)
	if err != nil {
		t.Fatal(err)
	}
	return sql
}

func dockerCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"--host=unix:///var/run/docker.sock"}, args...)...)
	// Do not inherit settings that can redirect Docker to another daemon.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "DOCKER_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	return cmd
}

func docker(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	out, err := dockerCommand(ctx, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

type postgresTest string

func startPostgres17(t *testing.T) postgresTest {
	t.Helper()
	name := "fleet-e02-" + strings.ToLower(rand.Text())
	label := "fleet.e02.test=" + name
	owned := func() (string, error) {
		return docker("container", "ls", "-aq", "--no-trunc", "--filter", "label="+label)
	}
	t.Cleanup(func() {
		id, err := owned()
		if err != nil {
			t.Error(err)
			return
		}
		if id == "" {
			return
		}
		if strings.ContainsAny(id, " \r\n\t") {
			t.Errorf("unexpected multiple containers with test label %q; not removing: %q", label, id)
			return
		}
		if _, err := docker("rm", "-f", id); err != nil {
			t.Error(err)
		}
		if remaining, err := owned(); err != nil || remaining != "" {
			t.Errorf("container cleanup verification: %q, %v", remaining, err)
		}
	})
	id, err := docker("run", "--detach", "--rm", "--pull=never", "--network=none", "--cpus=1", "--memory=512m",
		"--name", name, "--label", label, "--log-driver=local",
		"--tmpfs", "/var/lib/postgresql/data:rw,nosuid,nodev,size=256m",
		"-e", "PGDATA=/var/lib/postgresql/data/pgdata", "-e", "POSTGRES_HOST_AUTH_METHOD=trust",
		postgres17Image, "-c", "listen_addresses=", "-c", "unix_socket_directories=/var/run/postgresql")
	if err != nil {
		t.Fatalf("disposable PostgreSQL 17 unavailable: %v", err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			logs, err := docker("logs", "--tail=50", id)
			t.Logf("test server logs: %s (%v)", logs, err)
		}
	})
	// The entrypoint briefly runs a temporary server. Only probe once the final
	// postgres is PID 1; docker exec uses the container's local Unix socket.
	awaitPostgres(t, 30*time.Second, func() bool {
		_, err := docker("exec", id, "sh", "-ec", `read -r name < /proc/1/comm; test "$name" = postgres`)
		return err == nil
	}, "final PostgreSQL process")
	pg := postgresTest(id)
	var version string
	awaitPostgres(t, 15*time.Second, func() bool {
		var err error
		version, err = pg.query("postgres", "SHOW server_version_num;")
		return err == nil
	}, "PostgreSQL Unix socket")
	n, err := strconv.Atoi(version)
	if err != nil || n < 170000 || n >= 180000 {
		t.Fatalf("not PostgreSQL 17: %q", version)
	}
	if got := pg.must(t, "postgres", `SHOW listen_addresses;`); got != "" {
		t.Fatalf("PostgreSQL must not listen on TCP, got %q", got)
	}
	t.Logf("PostgreSQL server_version_num=%s; disposable container %.12s", version, id)
	return pg
}

func (pg postgresTest) query(db, sql string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	cmd := pg.psql(ctx, db)
	cmd.Stdin = strings.NewReader(sql)
	out, err := cmd.Output()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("psql on %s: %w: %s", db, err, e.Stderr)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (pg postgresTest) psql(ctx context.Context, db string) *exec.Cmd {
	return dockerCommand(ctx, "exec", "-i", string(pg), "psql", "-XqAt", "-v", "ON_ERROR_STOP=1", "-w",
		"-h", "/var/run/postgresql", "-U", "postgres", "-d", db, "-f", "-")
}

func (pg postgresTest) must(t *testing.T, db, sql string) string {
	t.Helper()
	out, err := pg.query(db, sql)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (pg postgresTest) wantError(t *testing.T, db, sql, want string) {
	t.Helper()
	if _, err := pg.query(db, sql); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("expected psql error containing %q; got %v", want, err)
	}
}

func (pg postgresTest) createDB(t *testing.T, name string) string {
	t.Helper()
	// Test-local static identifiers only.
	pg.must(t, "postgres", "CREATE DATABASE "+name+";")
	return name
}

func (pg postgresTest) holdBootstrapLock(t *testing.T, db string) func() {
	t.Helper()
	release := pg.holdTransaction(t, db, "SELECT pg_catalog.pg_advisory_xact_lock(1179403589, 4538418);")
	awaitPostgres(t, 3*time.Second, func() bool {
		return pg.must(t, db, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND granted;`) == "1"
	}, "test session's advisory lock")
	return release
}

func (pg postgresTest) competeForOperation(t *testing.T, db string, write func(int)) {
	t.Helper()
	release := pg.holdTransaction(t, db, "LOCK TABLE fleet_core.operation IN SHARE MODE;")
	const relation = `SELECT count(*) FROM pg_locks WHERE locktype = 'relation' AND relation = 'fleet_core.operation'::regclass
AND database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND `
	awaitPostgres(t, 3*time.Second, func() bool {
		return pg.must(t, db, relation+`mode = 'ShareLock' AND granted;`) == "1"
	}, "fixture's table lock")
	var workers sync.WaitGroup
	defer func() {
		release()
		workers.Wait()
	}()
	for i := range 2 {
		workers.Go(func() { write(i) })
	}
	awaitPostgres(t, 4*time.Second, func() bool {
		return pg.must(t, db, relation+`mode = 'RowExclusiveLock' AND NOT granted;`) == "2"
	}, "two concurrent operation writers waiting for the table")
}

func (pg postgresTest) holdTransaction(t *testing.T, db, stmt string) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	cmd := pg.psql(ctx, db)
	input, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	closed := false
	release := func() {
		if !closed {
			closed = true
			// EOF closes the session and rolls back its open transaction.
			_ = input.Close()
			if err := cmd.Wait(); err != nil {
				t.Error(err)
			}
			cancel()
		}
	}
	t.Cleanup(release)
	if _, err := fmt.Fprintln(input, "BEGIN; "+stmt); err != nil {
		t.Fatal(err)
	}
	return release
}

func awaitPostgres(t *testing.T, timeout time.Duration, condition func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}
