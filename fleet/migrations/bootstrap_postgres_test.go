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

	t.Run("first_run_repeat_and_drift", func(t *testing.T) {
		db := pg.createDB(t, "fleet_repeat")
		pg.must(t, db, script)
		const state = `SELECT version, encode(sha256, 'hex'), xmin, ctid, applied_at FROM fleet_core.schema_migrations ORDER BY version;`
		before := pg.must(t, db, state)
		rows := strings.Split(before, "\n")
		if len(rows) != 2 || len(plan) != 2 || plan[1].Version != 2 {
			t.Fatalf("expected exactly registrations and ledger rows 0001 and 0002; got %q", before)
		}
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

		changed := core
		changed.SQL += "\n-- byte-level drift even though DDL is unchanged"
		pg.wantError(t, db, fixtureScript(t, changed, plan[1]), "fleet_core migration 1 checksum mismatch")
		changed = plan[1]
		changed.SQL += "\n-- byte-level drift even though DDL is unchanged"
		pg.wantError(t, db, fixtureScript(t, core, changed), "fleet_core migration 2 checksum mismatch")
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
		if got := pg.must(t, db, `SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != "{1,2}" {
			t.Fatalf("upgrade ledger has %q; want {1,2}", got)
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
		if got := pg.must(t, db, `SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != "{1,2}" {
			t.Fatalf("parallel bootstrap recorded %q; want {1,2}", got)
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
		if got := pg.must(t, db, `SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != "{1,2}" {
			t.Fatalf("retry after lock timeout recorded %q; want {1,2}", got)
		}
	})

	t.Run("failed_batch_rolls_back_and_retries", func(t *testing.T) {
		db := pg.createDB(t, "fleet_retry")
		next := core
		next.Version = 3
		next.SQL = `CREATE TABLE fleet_core.retry_probe (message text);
INSERT INTO fleet_core.retry_probe VALUES ('$fleet_sql_0$ $fleet_bootstrap_0$ ''quoted''');`
		broken := next
		broken.SQL += "\nSELECT 1 / 0;"
		pg.wantError(t, db, fixtureScript(t, broken, plan[1], core), "division by zero")
		if got := pg.must(t, db, `SELECT to_regnamespace('fleet_core') IS NULL;`); got != "t" {
			t.Fatal("failed transaction left the fleet_core schema (ledger and DDL were not rolled back)")
		}
		pg.must(t, db, fixtureScript(t, next, plan[1], core))
		if got := pg.must(t, db, `SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;`); got != "{1,2,3}" {
			t.Fatalf("retry ledger has %q; want {1,2,3}", got)
		}
		if got := pg.must(t, db, `SELECT message FROM fleet_core.retry_probe;`); got != "$fleet_sql_0$ $fleet_bootstrap_0$ 'quoted'" {
			t.Fatalf("retry SQL was not executed intact: %q", got)
		}
		pg.wantError(t, db, script, "unknown applied fleet_core migration 3")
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
