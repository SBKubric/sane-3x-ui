# Fleet control-plane bootstrap (E02 / #300)

`fleet/` is a separate Go module. Building it and running its offline checks requires no root Go module, legacy panel code, third-party packages, SQLite, or running infrastructure. This is a bounded E02 slice on the reviewed C0 snapshot, not full #300 acceptance or authorization to deploy.

From `fleet/`, with Go 1.26.2:

```sh
export GOWORK=off GOPROXY=off GOTOOLCHAIN=local GOMAXPROCS=2
go test -race -count=1 ./...
go vet ./...
go run ./cmd/fleet check-migrations
```

The CLI lists validated **registrations**, not applied migrations. `serve` exits unsuccessfully before opening any listener. Neither the CLI nor the service connects to PostgreSQL, accepts DB credentials or executes bootstrap SQL. The operations package accepts a caller-managed pool; nothing wires it to the service yet. There is no new managed or standalone wire behavior.

## Registration rules

- C0 [`ownership.json`](../contracts/v1/ownership.json) is authoritative. `TestReservationsMatchC0` compares the compiled owner/package/schema/range allowlist against it; the built binary does not read a potentially modified manifest in its working directory.
- Only E02 registers migrations (`registered.go`). Package owners supply their own reviewed SQL. `Plan` checks declared owner, authoring package and PostgreSQL schema against the **inclusive** global number reservation, and rejects duplicate versions, out-of-range versions and blank SQL. It returns a separate copy sorted numerically; unused numbers are allowed.
- `0001` creates only the E02 `fleet_core` namespace. The runner owns its migration ledger. `0002` adds only E02's `fleet_core.operation`, `fleet_core.audit` and `fleet_core.outbox` and their write routines. There are no fleet catalog tables, second topology store, or accounting ledger. Registration checks do not parse SQL or prove ownership of statements: the compiled SQL still requires review.

## Explicit PostgreSQL 17 execution

`migrations.RegisteredBootstrapSQL() (string, error)` renders deterministic SQL from `RegisteredPlan`; it opens no connections. It requires `0001` first and refuses registrations outside `fleet_core`. The caller must execute the entire script in a fresh PostgreSQL 17 session, outside an existing transaction, with stop-on-error and a client deadline. For example, with the reviewed SQL supplied on stdin and the target connection selected explicitly by the caller, use `psql -X -w -v ON_ERROR_STOP=1 -f -`. Do not add `--single-transaction`. The migration role must be able to create the schema on the first run and own its ledger for later runs.

- One database-local transaction advisory lock serializes cooperating callers before any ledger read or DDL. Lock, statement and transaction timeouts are 5 s, 30 s and 60 s respectively. The lock is automatically released on commit, rollback or disconnect.
- In one transaction, `0001` creates the schema, and the runner records each applied version in `fleet_core.schema_migrations` with SHA-256 of the exact registered SQL bytes and the application timestamp. A repeat with identical bytes does not execute the migration or rewrite its ledger row. A changed checksum or unrecognized applied version aborts the transaction. An existing `fleet_core` without the ledger is not adopted.
- On an error, the transaction does not commit. Correct the cause and rerun in a fresh session; after an ambiguous disconnect, rerunning the same reviewed plan also checks the committed ledger. Never use an edit to previously applied SQL as a repair. This is not a schema-drift detector or cross-owner migration runner; only trusted, schema-qualified, transactional SQL is supported.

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
