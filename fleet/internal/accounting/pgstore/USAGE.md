# E07: durable usage (0201 + private unlimited candidate)

`(*pgstore.Store).ApplyUsage(ctx, pgstore.UsageScope, accounting.Batch) (uint64, error)` takes the existing CE accounting types and returns the highest **durable contiguous** ACK for that stream, not just the last sequence in the supplied batch. A failure returns no ACK. After an ambiguous disconnect or deadline, retry the same events with freshly resolved authority; do not make a new event for the same delta.

## Caller contract

- Decode the CE request, authenticate the **current assigned REAL**, and derive `UsageScope.Issuer` from its independent authoritative identity, not from the batch. Resolve each relevant opaque local credential to its subscription and independently proven epochs in `UsageScope.Bindings`. An explicitly proven historical epoch is usable only with its matching stored bucket and, if finite, grant. Populate `UsageBinding.UnlimitedEpochs` only for epochs already in `Epochs` whose unlimited mode was independently verified at the sample. Do not infer this from an omitted `grantId`, current policy alone, a receipt or a previous ACK. A finite event requires its grant; a proven unlimited event must omit it.
- Fence changes to the issuer, local bindings and applicable policy through completion of the call, including exact replay. The storage adapter has no read or write authority over E02/E05 and cannot turn an unfenced snapshot into current authorization. The caller verifies the one client-boundary sample, trusted observation time and applicable entitlement at that time (including any absolute expiry for unlimited); refuses unknown/mixed policy; applies input-size/deadline limits; and keeps scope and batch immutable for the call. Buffered permitted usage is not new access or a policy extension. Do not report the same source delta under a second sequence, mode or incarnation.
- Use a caller-managed PostgreSQL 17 `database/sql` pool with `READ COMMITTED`. The call is a single parameterized autocommit statement. Use canonical IDs per `pgstore`, nonnegative signed `bigint` counters and Unix nanoseconds, and a positive first sequence. Timestamps are compared by exact nanosecond instant; the two direction counts and opaque local ID are compared separately and exactly. The private SQL projection is not a new wire format.
- Use the existing domain errors: scope denial for missing/foreign bindings or out-of-scope grants; stale for a superseded assignment, incarnation or unproved/mismatched epoch; conflict for gaps, changed authorized replay, conflicting modes/grant presence, sample outside the grant window or insufficient grant remainder. Range failure returns no ACK. Unexpected SQL errors are redacted; a runtime pool and narrowly granted DB role are an integration concern, not provisioned here.

## Commit and expiry

- The implicit empty cursor is `0`; the first committed event is `1`. `(chain_id, agent_incarnation)` has a permanent node/assignment/generation binding. One stream row lock orders all appends; all affected ledger rows are then locked in UUID order, before checking or changing grants. Claim and quarantine use the same ledger lock. For an authorized replay every stored event field must match; only the contiguous new suffix writes. A rejected suffix or missing write rolls back the cursor, events, ledger and grant counters together.
- Consumption moves bytes from **one** issuing tranche's held bucket to `spent`. The issuing subscription, epoch, chain, node, assignment, generation and incarnation must all match, and `observedAt` must be within `[notBefore, notAfter)`. Zero deltas still occupy sequence numbers. No timestamp or freshness is inferred from receipt time. The owner calls `QuarantineExpired` with a trusted cutoff; it moves only `amount - used` from reserved to quarantined, once. A late authorized sample debits that grant's unspent quarantine if already classified, or its reservation if classification has not run. Neither path draws on sibling grants or releases capacity. Original claim receipts/ETags stay unchanged.
- `0201_usage.sql` adds the assigned E07 `usage_cursor` and `usage_event` tables and `byte_grant.used`, installs invoker-only `apply_usage` with no PUBLIC execute, and replaces `quarantine_expired(uuid,bigint,bigint)` without changing its ACL, signature, SQL search path or invoker rights. `0200` and the existing Store methods are unchanged. Register `0201` through E02 with its exact bytes; do not rewrite history. `Open` remains the 0200 one-time seed, not a way to reapply a baseline after `spent` advances.
- The private `testdata/0202_unlimited_usage.candidate.sql` extends the **same** ledger, event journal and stream cursor. `ledger.quota IS NULL` identifies an owner-seeded unlimited bucket; finite zero remains finite. An unlimited debit increments only `spent` and records an event with no grant. No hold, grant or pending grant receipt is created. The single subscription key and immutable mode through the accounting routines prevent dual buckets; mixed batches may span *different* subscriptions. Replays compare all fields, including nullable grant presence, before any debit. The candidate rejects an unseeded bucket and signed `bigint` cumulative overflow, rolling back the whole suffix.
- Only a fenced owner may call `OpenUnlimited(ctx, subscription, epoch, spent)` after independently verifying the fixed unlimited epoch, baseline and absence of another spender or outstanding rights. It never picks an epoch, changes policy or converts an existing bucket. Reapplying the original seed after consumption may conflict; do not reseed or reset spent. This unlimited slice does not support a mode transition, multiple stored epochs per subscription, reset, close/reclaim, a recovery protocol, or a wire endpoint. Do not enable it for ambiguous or transitioning subscriptions. Separate [owner reconciliation](RECONCILE.md) applies only to finite grants of retired issuers; it does not authorize them to call `ApplyUsage`, even for replay.

## Parent handoff

- Confirm E02's next E07 slot (candidate `0202`), apply exactly after registered `0200`/`0201`, and keep the original migration bytes unchanged. Review registration/render/bootstrap and upgrade from the exact previous registered set. New routine `open_unlimited_ledger(uuid,bigint,bigint)` is invoker-only with PUBLIC execution revoked; the three replaced routines retain signatures and ACLs. The Go adapter is safe against the old plan but does not ingest unlimited events until the successor is applied.
- After a successful autocommit, the existing CE delivery boundary should return `UsageAck{agentIncarnation: <authenticated stream incarnation>, ackSeq: <decimal string from ApplyUsage>}`. Return no ACK on any error (including deadline/connection ambiguity); the sender keeps pending events and retries the same batch. The sender must match the incarnation and advance its durable acknowledgement with `max(previous, ackSeq)` because responses may arrive out of order. An ACK is not entitlement, and this package adds neither an endpoint nor a new outbox.

## Verification

From `fleet/`, using the pinned offline Go toolchain and environment in the iteration contract:

```sh
go test -mod=readonly -race -p 1 -count=1 ./...
go vet -p 1 -mod=readonly ./...
# Parent only: pinned disposable PostgreSQL fixture, no host DB/prod credentials.
FLEET_TEST_POSTGRES=1 go test -mod=readonly -race -p 1 -count=1 -run '^TestPostgres17Usage$' -v ./migrations
```

The opt-in test uses the real migration SQL and existing Unix-socket PostgreSQL fixture, upgrades a populated 0200 schema, and checks transaction rollback, scope and replay, exact window edges, repeat/full/partial quarantine and concurrent writes. It does not substitute for the registrar's registered bootstrap/upgrade test.

For the private candidate, feed the following files in order to the **same** `psql -X -w -v ON_ERROR_STOP=1` session on a fresh isolated fixture (from `fleet/`, with the parent's existing local socket runner):

1. `migrations/e07/0200_create_accounting.sql`, `migrations/e07/0201_usage.sql`
2. `internal/accounting/pgstore/testdata/unlimited_before.sql`
3. `internal/accounting/pgstore/testdata/0202_unlimited_usage.candidate.sql` (one transaction)
4. `internal/accounting/pgstore/testdata/unlimited_after.sql` (separate autocommitted test statements)

Before enabling, also run the existing finite upgrade/usage controls with `0202` installed, race a finite/unlimited seed against one absent subscription, and race duplicate same-stream reports and distinct streams for one unlimited bucket using independent connections. Reconnect and verify exactly one bucket mode, per-stream ACKs, journal cardinality and the final total. Go boundary tests validate projection and error/ACK handling; they are not PostgreSQL acceptance.
