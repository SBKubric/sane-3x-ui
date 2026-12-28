# E14 #310 — executable neutral heartbeat acceptance

The `fleet_neutral_process` build tag enables a standalone Go standard-library runner. It does not import the Fleet or managed packages. Build from the root of the reviewed combined tree, with a compatible local Go toolchain:

```sh
# Requires Go 1.26.2 or newer on PATH and a private, absolute TMPDIR.
export GOWORK=off GOPROXY=off GOTOOLCHAIN=local GO111MODULE=on GOMAXPROCS=2
export GOCACHE="$TMPDIR/e14-it3-go"
pkg=./tests/fleet/neutral_process
go test -mod=readonly -race -p 1 -count=1 -tags=fleet_neutral_process "$pkg"
go vet -mod=readonly -p 1 -tags=fleet_neutral_process "$pkg"
CGO_ENABLED=0 go build -mod=readonly -p 1 -tags=fleet_neutral_process -o "$TMPDIR/neutral-process" "$pkg"
```

The Go tests check fail-closed inputs, announcement parsing and bounded output, the synthetic PKI/files, and SQL fixture construction. They do **not** run the acceptance scenario, PostgreSQL, or either application executable.

## Disposable lab only

The integration owner supplies a fresh, private Linux container with PostgreSQL **17.5**, no container network, no host database/socket mounts, no credentials and a clean environment. Run as the non-root OS user `postgres`, using the corresponding local PostgreSQL role and socket-only authentication. PostgreSQL must have `listen_addresses=''` and its Unix socket at `/var/run/postgresql` on port `5432`. The runner finds `psql` only at `/usr/lib/postgresql/17/bin/psql`, `/usr/local/bin/psql`, or `/usr/bin/psql` and uses `-X -w`; it does not read a DSN, credentials, or caller `PG*` settings.

Provision `fleet_neutral_lab` before invoking the runner: apply the reviewed registered migrations and checksum ledger (using the parent-provided `fleet print-lab-bootstrap`), and leave `fleet_core.node` empty. Give the non-owner, unprivileged login role `fleet_neutral` local socket authentication, database `CONNECT`, `USAGE` on `fleet_core`, `SELECT` on `fleet_core.node` and `fleet_core.schema_migrations`, and `UPDATE(revision)` on `fleet_core.node` solely for `SELECT … FOR UPDATE`. The role/session needs `synchronous_commit=on`. The runner performs no database creation, migrations or grants. Give `postgres` a writable `/tmp` and supply the two **real, distinct** executables built from the same combined tree at absolute paths. In that container, with all three binaries available in `/tmp`:

```sh
cd /tmp
env -i FLEET_NEUTRAL_PROCESS_TEST=1 ./neutral-process /tmp/fleet /tmp/fleet-report
```

The marker is mandatory and must be exactly `1`; it does not establish isolation on its own. The runner checks the actual database, role, server version, absence of TCP listening, and empty node table before mutation. The insert checks emptiness again under a transaction table lock. All writes are synchronous, and the runner reads back state through separate local SQL sessions. Only a single synthetic pending binding is inserted from the generated TLS leaf's DER SHA-256; no invite, token, or real enrollment is used.

## Acceptance and cleanup

- Start `fleet serve --lab-dir` using a fresh private server directory and parse only one exact `LISTEN https://127.0.0.1:PORT` announcement. That line is not readiness: `fleet-report` must reach the real service and exit zero with exactly `ACCEPTED` on stdout.
- Require real `fleet-report` to reject a foreign node UUID and an untrusted client leaf. Independent probes distinguish `403 SCOPE_DENIED` over valid mTLS from a server TLS unknown-CA alert. The untrusted leaf's issuer name matches the advertised CA name but its signing key is different, so it is actually presented rather than omitted.
- Send SIGTERM, require a clean exit and a closed listener, then start a new `fleet` process on the **same running database** and lab files. Require another real `ACCEPTED`; commit a revision increment and deactivate that binding. Without restarting the service or changing the client files, require reporter rejection and verify `401 UNAUTHENTICATED` over still-trusted TLS. The application binding was revoked, not the certificate.
- Require clean SIGTERM exit and port closure again. Delete only the row matching this run's enrolled identity and verify its absence from another connection. Remove all temporary keys/files. Teardown runs on errors and intercepted SIGINT/SIGTERM; it has independent bounded deadlines, tries SIGKILL if the server does not exit, and cannot guarantee cleanup after external SIGKILL, host failure, or DB loss. The integration owner must discard the entire fixture afterwards.

The scenario is limited to 75 seconds before teardown; launch, report, SQL, probe and shutdown steps also have their own bounds. Child stdout needed for assertions is capped; errors identify the stage without printing raw child/SQL output, command paths, certificate details or keys. `PASS neutral process acceptance` is emitted only after the actual scenario and verified cleanup. It is not a claim about production PKI, real enrollment, operator sessions, assignment, inventory, tunnels, a PostgreSQL restart, or a deployed panel/data plane.
