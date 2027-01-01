# PostgreSQL-to-list integration journey

`postgres.sh` runs `TestPublicationPostgresJourney`
(`testdata/publication_test.go`, tags `fleet_descriptor_handoff` and
`fleet_publication_pg`) against a single-use, socket-only PostgreSQL 17.5
container. It proves the real chain `pgpublish.Record` → `pgread.New` → `handoff.NewManaged` over
`httptest` with synthetic data. It is not proof of real authorities or of
live client acceptance. `run.sh` is unchanged.

The required `directional_usage` subtest (`testdata/usage_test.go`) exercises
`pgusage.Read` on the same disposable database, separately from the HTTP
fixture. It writes through `pgstore`, checks exact replay, subscription and
epoch isolation, and holds a read-only snapshot across an independent write.
It distinguishes unobserved usage and an unexplained starting balance from
real zeroes, and checks that a finite reservation is not treated as traffic.
The nested `reporter_coverage` check uses an independently specified roster.
The snapshot held over the second writer must refuse the two-stream read;
a fresh snapshot sees both streams. Wrong assignments, missing or unlisted
contributors, a cursor below its required sequence, expired evidence, and
unsafe transaction settings yield no counters. Unrelated buckets stay isolated.
The roster and its validity window are fixture inputs, not inferred from traffic.

The feed still needs current owner authority and evidence that **all** relevant
reporters are current. The newest event timestamp alone cannot establish that.

## Run

```sh
FLEET_TEST_POSTGRES=1 TMPDIR=/abs/private/tmp GOCACHE=/abs/private/gocache \
  bash tests/fleet/descriptor_handoff/postgres.sh
```

No arguments, database names, DSNs or targets are accepted. `TMPDIR` and
`GOCACHE` must be absolute, existing, caller-owned and closed to group/others.
A prewarmed `GOMODCACHE` (the ambient one, or `go env GOMODCACHE`) is used;
`GOPROXY=off`, `-mod=readonly`, so nothing touches the network.

## What it does

1. Stages non-test sources of `internal/accounting`, `feed` (+`delivery`,
   `vlesslist`, `handoff`, `pgpublish`, `pgread`), `control/profileack`, `managed/profile`
   and `migrations` (+ `e02`, `e07`, `e08` SQL) into a private copy of the
   `fleet` module with the original `go.mod`/`go.sum`.
2. Copies the six existing `*_test.go` and `testdata/publication_test.go` into
   `internal/descriptorhandoff`.
3. `go vet` with each tag set, then `go test -c -race` with both tags.
4. Starts a pinned-image container (same lifecycle as `usage_handoff/run.sh`):
   label `fleet.publication.handoff=<scratch>`, `--network=none`, no host
   mounts, no published ports, tmpfs data, `listen_addresses` empty. Label,
   network mode, ports and mounts are verified through `docker inspect`.
5. Creates `fleet_publication_test`, copies in only the test binary and four
   official JSONs (`ct/fixtures/negotiation.json`, `cf/scenarios.golden.json`,
   `cf/wire.golden.json`, `ce/entitlement.golden.json`) with
   world-readable modes, and checks as `postgres` that they are readable.
6. Runs the test as `postgres` under `env -i` with only
   `FLEET_PUBLICATION_TEST_PG=yes` and `HANDOFF_CONTRACTS_V1=/tmp/handoff-contracts`,
   `-test.timeout=120s` and an outer `timeout 180`.
7. Requires `--- PASS`, rejects any SKIP, and queries
   `fleet_core.schema_migrations` in a separate session: exactly
   `{1,2,3,200,201,202,203,300,301}`.
8. On every exit removes only the container whose id matches the saved cidfile
   and label, verifies none remain, and prints `PG teardown confirmed`
   (or fails with `unconfirmed`).

The `covered_feed` case uses the real `pgread.ConfirmUsage` and `CoveredOwner`
with the managed HTTP handler. A receipt for 17 bytes cannot be confirmed
until the second reporter arrives. Replay does not increase usage. After a
third stream raises the committed total to 22, both formats still serve the
previously confirmed 17-byte header inside its original window. A fresh proof
for the old amount cannot be issued from that newer snapshot. Incomplete
coverage, an unacknowledged floor and the exact expiry boundary must return
503 without calling the protected object reader. The clock, authority, roster,
publication and object provider are test inputs, not a deployed feed.

The acknowledged fixture publications go through the actual index writer;
raw SQL is reserved for deliberately inconsistent fixture rows. The test
replays writes, rejects conflicting keys and reused references, and holds
two concurrent inserts behind a PostgreSQL table lock. Both inserts must
be visible as waiting in `pg_locks` before release. Identical writes must
converge on one row, and conflicting writes must preserve only the winner.
This fixture runs as the disposable database owner, not a deployed service
role. The authority and protected object providers remain synthetic.

The runner prints no data, URLs or credentials; the test log is kept only in
the scratch directory, which is deleted on exit.
