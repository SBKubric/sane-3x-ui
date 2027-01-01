# catalog

Internal service adapter for E02 #300 / E07: creates and reads subscription catalog
rows. No schema, HTTP or accounting changes.

- `Create(ctx, key, Request)` runs one READ COMMITTED transaction: a terminal
  `SUBSCRIPTION_CREATE` operation (revision 1, COMMITTED/SUCCEEDED) is inserted with
  `ON CONFLICT DO NOTHING`. Only the fresh row inserts the account and subscription,
  seeds the E07 ledger once (`open_ledger` / `open_unlimited_ledger`, epoch 1, spent 0)
  and records one audit/outbox event with the owner as actor. Everything is read back
  and checked before commit. An existing key is re-read by its full scope: a different
  fingerprint is `ErrIdempotencyConflict`; a match returns the original IDs
  (`replayed == true`) after verifying linked rows, audit/outbox and the ledger
  (spent may have grown). Nothing is retried. On `ErrUnavailable` the commit outcome
  may be unknown: retry with the same key.
- `Get(ctx, subscriptionID)` is one SQL statement (one snapshot) scoped by owner,
  target, kind and result subscription. It returns current values even if the
  subscription is disabled, revoked, expired or exhausted. Foreign and missing are
  both `ErrNotFound`; an inconsistent ledger/epoch/quota is `ErrUnavailable`.
- `GetInTx(ctx, tx, subscriptionID)` is `Get` on a caller-owned `*sql.Tx` (the caller
  opens a REPEATABLE READ READ ONLY transaction on the authorized DB and never
  exposes the Store to a public caller). The same single lookup and exact-scope
  logic runs through `tx`; the pool is never queried. A nil store, db, tx or
  context, a canceled context, a closed tx or any SQL error is `ErrUnavailable`
  with a zero snapshot. `Authorize` runs exactly once per eligible call, before any
  SQL, and the context is re-checked after it. No scope is inferred.
- `Authorize` is called exactly once per live request with a non-nil db and valid
  input, before any SQL or replay. A missing callback, an error or a malformed scope
  is `ErrDenied`. Scope is never inferred or reused. Context is re-checked after it.
- Errors are fixed sentinels; payloads are zero on any error. Driver errors are never
  returned or logged.

## Bound creation

`CreateWithBearer(ctx, key, Request, bearer.Initial)` is `Create` plus the initial
`fleet_feed.bearer_credential` row (generation `'1'`, unrevoked) in the same
transaction. The trusted internal provisioner prepares `Initial` (not part of
`Request`). An invalid `Initial` is `ErrInvalid` before authorization; authorization
is called exactly once with `CreateBoundSubscription` (`SUBSCRIPTION_CREATE_BOUND`),
a capability that is not `CreateSubscription` and is never a fallback. Operation
kind, scope and idempotency key space are those of `Create`; the fingerprint is
domain-separated over the request hash and the digest, so the same key with a
different digest or switching plain/bound is `ErrIdempotencyConflict`. Plain
`Create` is unchanged and never writes a bearer row.

The fresh path inserts the binding after the ledger seed and before the event; no
adoption: any prior row for either new ID, or a digest collision (even revoked), is
`ErrUnavailable` with everything rolled back and no driver detail. After the event
the exact row and both ID histories are re-read. A same-key replay returns the
original receipt only after the original binding (digest, account, subscription,
generation 1) is found; revocation and consistent newer generations are allowed and
nothing is mutated or restored. Missing, mismatched or contradictory identity is
`ErrUnavailable`. The digest is never returned or logged. The role additionally needs
`USAGE` on `fleet_feed` and `SELECT, INSERT` on `fleet_feed.bearer_credential`
(not granted here).

## Required privileges (not granted here)

Create role: `USAGE` on schemas `fleet_core`, `fleet_accounting`; `SELECT, INSERT` on
`fleet_core.operation`, `account`, `subscription`, `audit`, `outbox` and
`fleet_accounting.ledger`; `EXECUTE` on `fleet_core.record_operation_event`,
`fleet_accounting.open_ledger` and `open_unlimited_ledger` (all SECURITY INVOKER).
Read role: `USAGE` on both schemas and `SELECT` on `operation`, `subscription`,
`account` and `ledger` only.

## Limits

No built-in authorizer, no update, renewal, revocation or entitlement issuance. A
Snapshot or Receipt is catalog state, not authorization for a feed or runtime. Expired
and zero-quota subscriptions are representable but not eligibility decisions.
