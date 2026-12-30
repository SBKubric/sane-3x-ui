# E14 — durable usage delivery across the two Go modules

Use a clean source export, Go 1.26.2 or newer with a C compiler and race support, cached modules (`lib/pq` v1.12.3, `go-sqlite3` v1.14.44), a private absolute TMPDIR and GOCACHE, and the same local PostgreSQL 17.5 Linux image as `fleet/migrations/bootstrap_postgres_test.go`. This opt-in test needs access to a local Docker daemon. It never pulls an image or takes an operator DSN.

```sh
FLEET_TEST_POSTGRES=1 bash tests/fleet/usage_handoff/run.sh
```

The runner copies the unmodified Go sources, migrations and module metadata into scratch, adds only a test-local module replacement and builds the tagged test under Fleet's `internal` boundary. The executable runs as the postgres OS user in a fresh container with no external network, ports or host mounts. It creates two SQLite files, a loopback mutual TLS server and temporary test identities. The ledger uses the isolated PostgreSQL Unix socket. A separate connection checks the committed totals. Only this fixture is removed.

Both streams lose the first response **after** commit. The test reopens SQLite and the PostgreSQL pool, restarts the HTTP service, rejects changed replay, sibling identity and revoked access, then sends one event at a time. The first cumulative receipt cannot clear beyond the sent prefix; sending the next outstanding event completes recovery. Two grants of 50 must yield a shared spent amount of 20, reserved 80 and no quarantine. An independent unlimited subscription records 10 with no reservation. Four unique events remain after all retries.

The sample source, permissions and policy are test fixtures. This is not a production listener, a database server restart, a speed test, live byte enforcement or proof of cloud acceptance.
