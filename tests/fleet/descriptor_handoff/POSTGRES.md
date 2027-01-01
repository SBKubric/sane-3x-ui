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
`GOPROXY=off`, `-mod=readonly`, so the build does not use external services.

## What it does

1. Stages non-test sources of `internal/accounting`, `feed` (+`bearer`, `delivery`,
   `vlesslist`, `handoff`, `pgpublish`, `pgread`), `control/profileack`, `control/catalog`,
   `control/operations`, `managed/profile`
   and `migrations` (+ `e02`, `e07`, `e08` SQL) into a private copy of the
   `fleet` module with the original `go.mod`/`go.sum`.
2. Copies the six base tests and the publication, usage, reopen, finite, catalog, catalog-feed, role and process tests into
   `internal/descriptorhandoff`.
3. `go vet` with each tag set, then `go test -c -race` with both tags.
4. Starts a pinned-image container (same lifecycle as `usage_handoff/run.sh`):
   label `fleet.publication.handoff=<scratch>`, `--network=none`, no host
   mounts, no published ports, tmpfs data, `listen_addresses` empty. Label,
   network mode, ports and mounts are verified through `docker inspect`.
5. Creates `fleet_publication_test`, copies in the test binary, tagged lab command and four
   official JSONs (`ct/fixtures/negotiation.json`, `cf/scenarios.golden.json`,
   `cf/wire.golden.json`, `ce/entitlement.golden.json`) with
   world-readable modes, and checks as `postgres` that they are readable.
6. Runs the writer journey and then the reopen test in separate processes
   as `postgres` under `env -i` with only
   `FLEET_PUBLICATION_TEST_PG=yes` and `HANDOFF_CONTRACTS_V1=/tmp/handoff-contracts`,
   `-test.timeout=120s` and an outer `timeout 180`.
7. Creates a second empty database `fleet_finite_test` in the same container
   for `TestFiniteFeedDebit`, also under `env -i` and the same deadlines.
   The `TestCatalogCreate` case runs in a third empty database `fleet_catalog_test`
   with the same identity checks and deadlines. It exercises scoped create/replay,
   two concurrent writers, suppressed inserts and a commit-time refusal. Real
   grants and usage submissions are checked against the new subscription ID;
   the authorizer is synthetic. No public endpoint or database role is enabled.
   `TestCatalogFeed` uses a fourth empty database, `fleet_catalog_feed_test`.
   It creates a finite subscription and its generation-1 credential in one
   `CreateWithBearer` transaction. No direct insert supplies the initial binding.
   The test remaps copies of the synthetic inputs to the minted IDs and the
   initial bearer revision before profile issuance and the original descriptor
   checks. `TestCatalogCreate` also exercises concurrent binding, conflicting
   requests and rollback of the complete operation, including the ledger.
   Both output formats use the same stored proof as the ledger advances. A held
   connection leaves just one connection for a bounded request, so a separate
   pool lookup cannot silently substitute for reading within the transaction.
   The test also checks catalog restrictions and mismatches, using direct SQL
   only in its disposable database to exercise state changes. The authenticated
   caller, service authorization, clock, protected objects and reporter roster
   are synthetic; this does not exercise a live URL or data-plane enforcement.
   At 17 spent, a separate in-process `ServeMux` uses `bearer.New` with a
   synthetic digest lookup instead of the fixture header. Both formats check
   success, an unknown segment and an excluded probe, withdrawal between the
   two checks, and lookup failure on either check. A second pass uses
   `bearer.Postgres` with a disposable server key and a database-backed
   directory. It verifies both formats, commits revocation between the
   publication read and final authentication, checks subsequent rejection
   before a load, and checks generation ordering and conflicting history.
   Revocation and later generations use fixture SQL. After 17 bytes have been
   spent, replaying creation must not revive the original credential, change
   its replacement or reset the ledger. No production route is registered.
   The same test also runs `pgread.NewEndpoint` as the direct handler of
   temporary HTTPS servers on loopback **inside** this isolated container.
   The client trusts the test certificate, requires verified TLS, disables
   proxies and refuses redirects. It checks both exact bodies and the logical
   header, a new handler and server against the same database, and denial of
   the original path after revocation. No host listener or public route is
   involved; this in-process pass alone does not demonstrate a restart.
   For these HTTPS reads the test seals a previously validated synthetic
   publication. `RecordSealed` writes the projection, usage evidence and
   ciphertext in one transaction. Suppression or substitution of the stored
   row rolls back all three writes. A counting trigger checks that neither
   replay nor an attempt with the wrong key inserts a new object. A held
   connection sees the committed counts and ciphertext. With that connection
   still reserved, the other connection reopens the object in a read-only
   transaction. With the original in-memory provider
   unavailable, a separate codec reads the ciphertext from `published_sealed`
   in the reader's transaction. Substituting an empty table returns 503 in
   both formats. Retrying publication cannot add a missing payload to an
   older pair. Restoring the original table restores service. Only the
   isolated database owner can perform this fixture operation. No production
   key management, provider permissions or runtime activation are tested.
   A second TLS pass uses the online-only `CheckpointOwner` with an
   independently supplied test record and no in-memory owner receipt,
   profile map, bindings or publication. A sealed object alone cannot supply
   authority. The provisioning copy excludes one foreign binding; the
   unfiltered copy is rejected. Read-committed or writable transactions
   and offline policy are rejected. A valid but different usage header is
   refused by the stored evidence check before object access. A malformed
   newer checkpoint never falls back to the earlier one. A pinned transaction
   keeps its original snapshot; a new one refuses after withdrawal even when
   a later valid-looking record exists.

   The runner also builds `fleet/cmd/feed-lab` with `-tags=fleet_feed_lab`,
   verifies the copied executable and starts it only inside this container.
   The parent supplies synthetic scope, exclusion probe, keys, clock and
   format over a private pipe, not the subscriber credential, profiles,
   authority or configuration. The client sends its request over verified
   loopback TLS 1.3. It checks both encodings and restarts the plain reader
   with the same database. That process must switch from 200 to 503 for
   conflicting usage, malformed evidence and withdrawal without restarting.
   The same child also serves `/json/` for the same credential. There is no
   fallback to the list: the client sees 503 before JSON publication and
   again before JSON approval. After approval, both a plain and a Base64
   list reader must also serve the same exact, non-Base64 JSON array with
   the same single usage header. Withdrawing list authority makes only the
   list unavailable; JSON stays at 200. New processes must refuse both
   routes with 401 after bearer revocation. The two example objects test
   framing and profile order, not whether a client can import a config.
   The parent closes stdin and requires clean exit without extra output.

   The database owner sets up three fresh roles. Only the authority role
   inserts checkpoint records in this test. It can select that same table
   to compare the previous approvals. It has no publication or ledger grants.
   The test suppresses the second insert and verifies that the first did not
   commit. On retry the original process sees Default alone in both formats,
   including a single JSON object instead of an array. A fresh Base64 reader
   agrees. Recovery restores both profiles without changing the subscription
   URL or the 17 spent and 3 reserved bytes. A delayed replay is refused.
   The child reads through the
   separate read-only role. The original fixture owner still publishes the
   list. A separate publisher role writes the JSON projection, usage proof
   and ciphertext together. Totals must go from one to exactly two of each,
   with stable per-format rows and ciphertext and no second debit.
   These are database privilege checks, not OS isolation: the disposable
   server trusts its local socket. The fixed scope and clock, online policy
   and operator records are synthetic. This does not establish a deployed
   identity provider, database restart, real client import or public route.
   Requires `--- PASS`, rejects any SKIP, and queries all four databases for
   `fleet_core.schema_migrations` in a separate session: exactly
   `{1,2,3,4,5,200,201,202,203,300,301,302,303,304}`.
8. After verifying teardown of the first cluster, starts a **fresh** isolated
   PostgreSQL container with the same verified executables but a separate
   container ID file. `TestCatalogUsageRefresh` recreates the catalog fixture
   and the three cluster-wide roles. One committed usage event moves the ledger
   from 17 spent / 3 reserved to 19 / 1. Its replay is a no-op. Both served
   headers remain at 17 until two staged objects have been activated. The
   existing trigger suppresses the second checkpoint insert once; the test
   checks a rollback. A writer outage right before commit, a denied catalog
   read, a disabled subscription, cancellation, expiry and clock rollback must
   also leave both old checkpoints in place. Successful activation reauthorizes
   each format; a later denied replay is not a success. The test then
   reads 19 on both paths in the same child,
   retries the activation and checks Base64 and JSON in a new child. Making B
   unavailable supersedes the refresh: replay cannot bring back B. The old
   objects and new objects stay immutable. The new database ledger is read
   independently. The earlier test of 17 served at a current 19 is unchanged.
9. On every exit removes only the container whose id matches the saved cidfile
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

`covered_feed/stored_feed` uses `RecordUsage` as the sole creator of a new
projection and its usage row. It refuses to attach evidence to a legacy row,
checks replay and conflicts, and suppresses a usage insert with a fixture-only
trigger to prove both writes roll back. After the writer process exits,
`TestStoredFeedReopen` checks the same PostgreSQL instance from another process.
It reconstructs the synthetic owner and object independently, reads 22 bytes
from the ledger and serves the original 17-byte header in both formats. A
raised floor must refuse before object access. This is a reader process
restart check, not a database restart or a production recovery exercise.

`TestFiniteFeedDebit` uses the real grant and usage APIs with two issuers,
each holding 10 of 20 bytes. Direct ledger checks distinguish reservations
from spending. With 17 and then 19 spent, both formats still serve the original
17-byte header and both profiles. At 20 spent, including an exact replay, the
verified request returns 403 with no subscription header or client data. An
unconfirmed sequence instead returns 503, even at exhaustion. The owner and
profiles are synthetic. This does not measure live traffic or access cutoff
on an already connected client.

The coordinate-only fixture uses `pgpublish.Record`; raw SQL for failure
injection stays inside the disposable database. The test
replays writes, rejects conflicting keys and reused references, and holds
two concurrent inserts behind a PostgreSQL table lock. Both inserts must
be visible as waiting in `pg_locks` before release. Identical writes must
converge on one row, and conflicting writes must preserve only the winner.
This fixture runs as the disposable database owner, not a deployed service
role. The authority and protected object providers remain synthetic.

The runner prints no data, URLs or credentials; the test log is kept only in
the scratch directory, which is deleted on exit.
