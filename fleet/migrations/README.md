# Fleet control-plane bootstrap (E02base / #300)

`fleet/` is a separate Go module. It needs no root Go module, legacy panel code, third-party packages, SQLite, or running infrastructure. This is conditional preparation on the reviewed C0 snapshot, not E02 acceptance or authorization to deploy.

From `fleet/`, with Go 1.26.2:

```sh
export GOWORK=off GOPROXY=off GOTOOLCHAIN=local GOMAXPROCS=2
go test -race -count=1 ./...
go vet ./...
go run ./cmd/fleet check-migrations
```

The CLI lists validated **registrations**, not applied migrations. `serve` exits unsuccessfully before opening any listener. No HTTP routes are registered, no credentials are accepted, and no PostgreSQL connection is attempted. There is no new managed or standalone wire behavior.

## Registration rules

- C0 [`ownership.json`](../contracts/v1/ownership.json) is authoritative. `TestReservationsMatchC0` compares the compiled owner/package/schema/range allowlist against it; the built binary does not read a potentially modified manifest in its working directory.
- Only E02 registers migrations (`registered.go`). Package owners supply their own reviewed SQL. `Plan` checks declared owner, authoring package and PostgreSQL schema against the **inclusive** global number reservation, and rejects duplicate versions, out-of-range versions and blank SQL. It returns a separate copy sorted numerically; unused numbers are allowed.
- `0001` creates only the E02 `fleet_core` namespace. There are no catalog tables, second topology store, or accounting ledger in this slice. Registration checks do not parse SQL, prove ownership of statements, or apply SQL. Cross-owner SQL dependencies and actual writes still require review.
- PostgreSQL execution, transactional migration bookkeeping (including repeat-run and failure/recovery tests), real admin session/CSRF/RBAC and mTLS, and durable CAS/idempotency/audit/outbox are not implemented or validated here. The subsequent API must consume the reviewed CT/CE/CF/CH contracts.
