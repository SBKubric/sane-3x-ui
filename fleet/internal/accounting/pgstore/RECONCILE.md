# E07: owner reconciliation of a retired issuer (0203)

Only the fenced owner may call `RecordStop`, `RecordFinalCheckpoint` and
`Reconcile`. These are **not** agent Close, a recovery authorization or a way
for a replacement publisher to act as its predecessor. They apply to one
already provisioned, fixed finite epoch. Pending receipts, unlimited buckets
and unknown or ambiguous rights are not reclaimable. No policy, epoch, agent
identity or admission setting changes here.

## Before each call, including replay

- Resolve `ReconciliationScope` from independent owner authority: the original
  grant ID, subscription, epoch and issuing chain, node, assignment, generation
  and incarnation. Never derive authority from a request, receipt or proof
  handle. Confirm that the issuer is historical, **no longer current**. Hold
  the fence against reactivation and competing spenders through completion.
  The adapter cannot verify external retirement. Do not mix old and new
  spenders; freeze minting on stale recovery until authority and watermarks
  are reconciled.
- Independently verify the submitted evidence for that exact grant and issuer.
  A reference identifies a terminal cut; it is not proof by itself. Use the
  same nonempty UTF-8 bytes without NUL for both proofs. Case, whitespace and
  Unicode normalization forms are significant. Do not log proofs or bindings.
- Supply a bounded context and a caller-managed PostgreSQL 17 pool at
  `READ COMMITTED`. Use a database with `server_encoding = UTF8` so that
  PostgreSQL can represent every valid proof reference without loss.
  Identifiers are canonical lowercase UUIDs. Epoch,
  generation, cursor and consumed bytes must fit nonnegative signed `bigint`.

## Evidence and release

1. `RecordStop(ctx, scope, proof)` records verified termination of the spending
   right, including prevention of restart. Retirement alone is not a stop.
2. `RecordFinalCheckpoint(ctx, scope, cp)` records verified cumulative usage
   at the historical durable cut in the **issuing** stream. A replacement's
   cursor or the ACK at receipt time cannot establish that cut. Zero requires
   verified absence of committed events at the cut and zero consumption.
   The checkpoint accounts for any unrecorded difference and seals the grant
   against new events, including zero deltas. It creates no usage event or ACK.
3. Either proof may arrive first. The first quarantines the outstanding
   remainder if necessary. Only `Reconcile(ctx, scope)` with both matching
   proofs releases unused capacity, once. Timeout, loss of contact, expiry or
   ACK cannot substitute for either proof. Identical authorized retries have
   no further effect; conflicting evidence is rejected. A claim replay never
   restores spending rights. The [current REAL fence](USAGE.md) remains in
   force even for usage replay; historical issuers cannot submit usage.

Each mutation is one bound autocommit statement. A mismatched proof target is
out of scope. For a well-formed proof with a different assignment, generation,
incarnation or epoch, a single read-only lookup checks immutable ownership:
missing or foreign grants return scope denial, not stale. Matching proofs and
owner reconciliation use the scope tuple; SQL checks ownership before replay.
An interrupted call may have committed. On ambiguity, re-establish authority
and the fence before retrying identical input. Never infer release from a
failed call. The scripted Go tests check the adapter, not database state,
retirement or live admission.
