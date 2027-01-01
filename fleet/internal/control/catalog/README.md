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
