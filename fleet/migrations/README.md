# Fleet control-plane bootstrap (E02 / #300)

`fleet/` is a separate Go module. The CLI uses the PostgreSQL driver pinned in `go.mod` and `go.sum`. Populate the module cache with `go mod download` in a trusted build environment before using the offline commands below. They require neither the root Go module nor the legacy panel, SQLite or a running database. This is a bounded E02 lab slice, not full #300 acceptance or authorization to deploy.

From `fleet/`, with Go 1.26.2:

```sh
export GOWORK=off GOPROXY=off GOTOOLCHAIN=local GOMAXPROCS=2
go test -race -count=1 ./...
go vet ./...
go run ./cmd/fleet check-migrations
```

`fleet check-migrations` lists validated **registrations**, not applied migrations. `fleet print-lab-bootstrap` writes the exact registered bootstrap SQL to stdout. Both commands are offline; neither connects to a database. No CLI command executes bootstrap SQL.

## Explicit local neutral heartbeat (Linux lab only)

Only `fleet serve --lab-dir /absolute/private` enables a listener. Use a disposable network-isolated lab with its own PostgreSQL 17 Unix socket at `/var/run/postgresql`, port 5432, database `fleet_neutral_lab` and login `fleet_neutral`. No DSN, passwords or connection overrides are accepted. Do not mount a host socket. Disable driver protocol tracing. The runtime role is not the migration owner: grant CONNECT, USAGE on `fleet_core`, SELECT on `fleet_core.schema_migrations` and `fleet_core.node`, and UPDATE on the `revision` column of `fleet_core.node` for `SELECT FOR UPDATE`. This last permission also permits writes to that column: isolate the role; it is not read-only. Keep synchronous commit on. Bootstrap and provision the synthetic node separately before starting the process.

Provide a private (0700) directory with `server.crt`, `server.key`, `client-ca.crt` and `bindings.json` owned by the service user, mode 0600. The binding array pins each client leaf by its lowercase SHA-256 DER fingerprint to the enrolled `nodeId`, `incarnation` and decimal-string `generation`. The server certificate needs IP SAN `127.0.0.1`. Use fresh test roots and keys, never production identities. Restart to replace files. Revocation in PostgreSQL applies without restarting.

`LISTEN https://127.0.0.1:<port>` announces a bound socket, not readiness. The only endpoint is the mTLS neutral report. A successful empty `204` acknowledges receipt only, not assignment, configuration or chain health. Stop with SIGINT or SIGTERM. There is no operator, enrollment, quota write or routing API here.

Startup verifies one read-only database snapshot, not all ACLs or every future session. In the disposable database revoke TEMPORARY from PUBLIC and grant no unrelated privileges. There is a five-second preflight deadline; a stalled socket also has a per-operation timeout. Neither replaces server-side statement and lock timeouts.

## Registration rules

- C0 [`ownership.json`](../contracts/v1/ownership.json) is authoritative. `TestReservationsMatchC0` compares the compiled owner/package/schema/range allowlist against it; the built binary does not read a potentially modified manifest in its working directory.
- Only E02 registers migrations (`registered.go`). Package owners supply their own reviewed SQL. `Plan` checks declared owner, authoring package and PostgreSQL schema against the **inclusive** global number reservation, and rejects duplicate versions, out-of-range versions and blank SQL. It returns a separate copy sorted numerically; unused numbers are allowed.
- `0001` creates only the E02 `fleet_core` namespace. The runner owns its migration ledger. `0002` adds only E02's `fleet_core.operation`, `fleet_core.audit` and `fleet_core.outbox` and their write routines. `0200` adds E07's `fleet_accounting.ledger`, `byte_grant` and routines for fixed finite buckets, reservations and quarantine. There is no second migration ledger. Registration checks do not parse SQL or prove ownership of statements: the compiled SQL still requires review.

- `0003` adds neutral invite metadata (`fleet_core.agent`) and bindings (`fleet_core.node`). `0201` adds usage events and cursors, tracks the spent part of each grant, and replaces the quarantine routine so that only its remainder moves.
- `0202` registers the exact bytes of the [reviewed E07 candidate](../internal/accounting/pgstore/testdata/0202_unlimited_usage.candidate.sql) after `0200` and `0201`. It uses the same ledger and journal: a `NULL` quota denotes an owner-seeded unlimited bucket, and finite zero stays finite. Unlimited events carry no grant and add only to `spent`. The migration does not convert an existing bucket, change its epoch or establish entitlement. Follow the [E07 caller contract](../internal/accounting/pgstore/USAGE.md) before enabling writes; do not mix old and new spenders.
- `0203` adds owner-only reconciliation of finite grants for a historical issuer. It records termination and final usage separately. A verified checkpoint seals the grant against new usage without blocking exact replay in the ledger. Only matching evidence permits the owner to release the unused remainder once. See [the reconciliation caller contract](../internal/accounting/pgstore/RECONCILE.md). Expiry, a lost connection or an ACK does not release quota. No agent route is added.

- `0300` registers E08's `fleet_feed.published_projection` publication index (`e08/0300_published_projection.sql`). E02 owns only this registration point, not the table or its contents. It is a storage primitive, not a runtime loader or deployment, and is independent of E07. See [`PUBLICATION.md`](../internal/feed/PUBLICATION.md). The bootstrap accepts only versions `300` and `301` for E08 in `fleet_feed`, in that order, not other numbers in 300-399. An existing `fleet_feed` schema without an applied `0300` is a conflict, not something to adopt.

- `0301` registers E08's `fleet_feed.published_usage` (`e08/0301_published_usage.sql`), one immutable table of usage evidence keyed by `protected_ref`, which references `fleet_feed.published_projection(protected_ref)`. E02 owns only this registration; E08 owns the table, the validator `fleet_feed.valid_usage_reporters(jsonb)` and the contents. It requires `0300` applied first, inserts no rows on upgrade, and performs no backfill. The migration creates storage only; the opt-in proof writer and reader are documented in [pgread](../internal/feed/pgread/README.md). The bootstrap accepts only `300` and then `301` for E08 in `fleet_feed`, not other numbers in 300-399 (`302` is not admitted). Registration grants no role anything and implies no authority. See [`USAGE_EVIDENCE.md`](../internal/feed/USAGE_EVIDENCE.md) for constraints and role prerequisites.

## Explicit PostgreSQL 17 execution

`migrations.RegisteredBootstrapSQL() (string, error)` renders deterministic SQL from `RegisteredPlan`; it opens no connections. It requires `0001` first. Outside `fleet_core`, only E07 `0200` through `0203` (in order, each requiring all preceding E07 migrations) and E08 `0300` then `0301` (in that order) are admitted. The caller must execute the entire script in a fresh PostgreSQL 17 session, outside an existing transaction, with stop-on-error and a client deadline. For example, with the reviewed SQL supplied on stdin and the target connection selected explicitly by the caller, use `psql -X -w -v ON_ERROR_STOP=1 -f -`. Do not add `--single-transaction`. The migration role must be able to create all three schemas and own the migration ledger. An existing `fleet_accounting` without an applied `0200` is a conflict, not a bucket to adopt.

- One database-local transaction advisory lock serializes cooperating callers before any ledger read or DDL. Lock, statement and transaction timeouts are 5 s, 30 s and 60 s respectively. The lock is automatically released on commit, rollback or disconnect.
- In one transaction, `0001` creates the schema, and the runner records each applied version in `fleet_core.schema_migrations` with SHA-256 of the exact registered SQL bytes and the application timestamp. An installation recorded at `1,2,3,200,201` gains `202,203,300,301`; one recorded at `1,2,200` gains `3,201,202,203,300,301`. A repeat with identical bytes does not execute the migration or rewrite its ledger row. A changed checksum or unrecognized applied version aborts the transaction. An existing `fleet_core` without the ledger is not adopted.
- On an error, the transaction does not commit. Correct the cause and rerun in a fresh session; after an ambiguous disconnect, rerunning the same reviewed plan also checks the committed ledger. Never use an edit to previously applied SQL as a repair. This is not a schema-drift detector or general migration runner; only trusted, schema-qualified, transactional SQL is supported.
- Registration does not activate a spender. Never use a second writer for the same quota. Live issuer authorization, owner-policy fencing through commit, usage ingestion, epoch changes and final grant settlement are separate gates. Earlier bootstrap scripts reject the new applied version; do not remove ledger rows to downgrade.

## E02 operation transaction primitive (`0002`)

- Call `internal/control/operations` only after independently resolving and authorizing the principal, target and action, including on read and replay. The storage scope is `(original principal UUID, target UUID, kind)`; for CT the target is the assignment and the kinds are `EDGE_MOVE` and `EDGE_MOVE_ROLLBACK`. A worker that advances an operation supplies its own trusted actor UUID for audit, but must still address the original scope. The primitive does not authorize either principal.
- `Start` atomically reserves the scoped key and creates an operation at `PLAN/PENDING`, revision `1`. Pass `Fingerprint` the same deterministic encoding of the entire validated semantic request and its preconditions (including the representation version and exact `If-Match` where used); encode decimal revisions losslessly. The fingerprint is SHA-256 over a versioned prefix and those bytes. Never include secrets in that encoding. Only the digest is stored, not the request; neither digest nor key is returned. A same-key/same-fingerprint call returns the same ID and **current** state; a different fingerprint returns a conflict with no operation details or writes.
- `Advance` is a compare-and-swap on the exact scoped operation, revision, phase and status. It increments the operation-local positive `bigint` revision by one; it does not accept no-op transitions. Each successful create/advance writes one audit snapshot and one outbox reference in the same PostgreSQL statement transaction. The outbox event identity is `(operation_id, revision)`; read its audit revision, never the mutable current operation, for the event's phase/status. There is no queue worker, delivery/ack protocol or retention in this slice.
- Use a PostgreSQL 17 `database/sql` pool with `READ COMMITTED` and pass deadlines. SQL routines use invoker rights and revoke `PUBLIC` execution; a runtime pool, driver, and database grants are not configured here. Unexpected storage errors have a fixed redacted message. If the connection drops, the outcome may be unknown: retry `Start` with the original scope/key/fingerprint, or re-read before attempting a new CAS. ETags, catalog revision checks, multi-resource locks, CT saga sequencing/evidence, and endpoint authorization are separate from this operation-local CAS and are not implemented here.

## Isolated PostgreSQL integration test

From `fleet/`, with Go 1.26.2 on `PATH`:

```sh
export GOWORK=off GOPROXY=off GOTOOLCHAIN=local GOMAXPROCS=2
FLEET_TEST_POSTGRES=1 go test -p 1 -race -count=1 -v ./migrations
```

The opt-in test requires the pinned PostgreSQL 17 image to be present in the local Docker daemon. It never pulls or falls back to a host database: it starts and removes its own `--rm` container with networking disabled, tmpfs `PGDATA`, resource limits, no host mounts or published ports, and runs `psql` over the container's Unix socket only. Without opt-in, the package tests stay offline and the real PostgreSQL test is skipped. With opt-in, an unavailable daemon or image fails the test rather than recording a pass.

The fixture exercises fresh, repeat and upgrade bootstrap, and drives the operation adapter through real PostgreSQL bind parameters. It checks readback in new sessions, concurrent replay/conflict and CAS losers, and rollback on both a failed and a silently skipped outbox write. It does not cover production connections/deployment, real admin session/CSRF/RBAC or mTLS. The subsequent API must consume the reviewed CT/CE/CF/CH contracts.

For `0202`, `TestPostgres17Bootstrap/unlimited_upgrade_rollback_and_retry` checks a failed upgrade from exactly `1,2,3,200,201`, successful retry, refusal by the previous bootstrap script, and an unchanged repeat. `TestPostgres17UnlimitedUsage` drives the Go store over independent PostgreSQL sessions. It waits for both database writers before releasing the fixture lock and checks `Open` vs. `OpenUnlimited`, duplicate batches, and two streams reporting the same unlimited subscriptions in opposite order. After reconnect, it checks durable ACKs, journal entries and spent totals with no grants or holds. These fixtures do not demonstrate policy fencing or live entitlement.

For `0203`, `TestPostgres17Bootstrap/reconcile_upgrade_rollback_and_retry` starts from the six-version plan through `0202` with a partly used grant. It checks transactional rollback, retry, rejection of the old bootstrap and an unchanged repeat. Each step reads the balance, grant, journal and cursor in fresh sessions before and after replaying the original claim and event. That check runs on the exact seven-version prefix.

For `0300`, `TestPostgres17Bootstrap/publication_upgrade_rollback_and_retry` upgrades a populated seven-version database to the exact eight-version prefix `1,2,3,200,201,202,203,300` (a historical prefix, not the current full plan), and checks rollback after DDL, retry, preserved E07 and ledger history, repeat, refusal of the old script, and the storage constraints and immutability of the index as data, not authority.

For `0301`, `TestPostgres17Bootstrap/published_usage_upgrade_rollback_and_retry` starts from the exact prefix `plan[:8]` (through `0300`) in its own database, populated with 12 valid projections. It checks one `301` ledger row after upgrade and repeat, no backfilled usage rows, refusal by the previous bootstrap script, and rollback of the new objects and history after a deliberate failure before a successful retry. It also checks positive and negative rows (including NULLs, decimals, nanosecond bounds, roster shape and duplicates), immutability and the absence of `PUBLIC` grants. Negative cases are constructed so they cannot fail on the primary key or an unrelated condition. The test never prints row data. It does not demonstrate a live writer, restart recovery or entitlement.
