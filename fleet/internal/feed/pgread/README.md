# pgread

Read-only Go package that builds `handoff.LoadRecords` for the E08 managed
feed from one PostgreSQL transaction. It adds no listener, no wire schema, no
writes, no auth change, and imports no database driver (standard library and
existing packages only).

Status: implementation only. No real owner/object provider exists in this
slice, and no PostgreSQL or live acceptance is claimed. Migration 0300 (table
`fleet_feed.published_projection`) is a prerequisite tested separately.

## API

```go
type OwnerReader  func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, error)
type ObjectReader func(context.Context, *sql.Tx, handoff.PublicationKey, string) (Protected, error)
type Protected struct {
    Ref         string
    Publication handoff.Publication
    Fragments   []handoff.Fragment
    Missing     []handoff.FragmentKey
}
func New(db *sql.DB, owner OwnerReader, object ObjectReader) handoff.LoadRecords
```

## Per-call flow

1. Validate before any transaction: non-nil DB, callbacks and context, context
   not cancelled, and the authenticated `ReadKey` (account and subscription
   canonical UUIDs, bearer revision canonical unsigned decimal, nonblank
   representation).
2. `BeginTx` with `ReadOnly: true`, `sql.LevelRepeatableRead`; rollback is
   always deferred.
3. `OwnerReader` is called once. Its receipt must be non-nil and match the
   `ReadKey` account, subscription, bearer revision and representation exactly;
   the receipt revision must be a canonical unsigned decimal and `ObjectID`
   nonblank. Identity is never copied from the request in place of validation.
4. One query on `fleet_feed.published_projection` selecting `account_id,
   subscription_id, bearer_revision, representation, revision, object_id,
   protected_ref` with an exact `WHERE` on the first five key columns
   (arguments in that order, as strings, so large decimals are not cast). No
   join, fallback or "latest". Exactly one row is required; iteration and close
   errors are checked, and the rows are closed before the object callback.
5. Every returned column is re-verified against the independent authority
   (the key, the receipt revision and the owner `ObjectID`); `protected_ref`
   must be a valid UUID and equal the `Ref` the object callback returns.
6. `ObjectReader` is called once in the same transaction with the expected key
   and the opaque ref. Its `Publication.Key` must equal the exact scoped owner
   key (not an echo; the callback must read it from the stored object).
7. `handoff.NewReadSet` checks consistency, then the transaction commits.
   Records are returned only after a successful commit and a final context check.

Any failure returns zero `handoff.Records` and exactly
`feed.ErrUntrustedSnapshot`. No SQL error, data or input is leaked and nothing is
logged. A callback `feed.ErrUnavailable` is not treated as a confirmed miss.
Only `Protected.Missing` conveys confirmed absence.

## Value rules

- UUIDs (including `protected_ref`): canonical lowercase, version 1-8, RFC
  variant.
- Revisions (bearer and receipt): `0` or a decimal without leading zero or sign.
- Representation and `ObjectID`: not blank, valid UTF-8, no NUL; compared
  exactly, never trimmed.

## Provider preconditions (trusted, not enforced here)

- Callbacks use only the supplied `*sql.Tx`, never commit it, and return stable
  owned results.
- The owner callback independently verifies current authority; the object
  callback independently verifies protected object provenance and returns the
  actually stored `Ref` and `Publication.Key`.
- The caller supplies a trusted context deadline. No state is kept across
  requests. Clock, authentication and authorization stay in `delivery`.

## Opt-in covered usage (`usage.go`)

```go
type UsageProof struct{ /* unexported fields only */ }
func ConfirmUsage(ctx context.Context, tx *sql.Tx, key handoff.PublicationKey, receipt *feed.Receipt, coverage pgusage.Coverage) (UsageProof, error)
type UsageSource func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, UsageProof, pgusage.Coverage, error)
func CoveredOwner(source UsageSource, now func() time.Time) OwnerReader
```

Use it as `New(db, CoveredOwner(source, now), object)`. It is numeric usage
proof internal to the trusted owner process: not durable, never cached or
serialized, never a grant, and it registers no route. The managed handler keeps
its independent checks and reauthentication.

The proof is trusted-only and held in process memory, so it is lost on
restart. Never derive a past proof by treating a current database snapshot as
a historical read.

`ConfirmUsage` runs at trusted publication time, with an independently
confirmed receipt, and the proof is kept only after publication succeeded. It
requires a valid key, a receipt matching the key scope and revision with a
canonical watermark, `AsOf` < `ValidUntil`, any expiry after `AsOf`, coverage
for the same subscription valid through `receipt.ValidUntil`, and
`pgusage.ReadCovered` at `receipt.AsOf` returning numeric totals with a nonzero
observed time that equal `Header.Usage` exactly. The proof freezes the key,
a deep copy of the receipt (including expiry), the epoch and the reporters.
It is not a time-travel query, and the zero proof is invalid.

`CoveredOwner` resolves the source once per read in the caller's transaction and
admits its owner view unchanged only if:

- the receipt equals the proof's receipt field by field, the scope and object
  match, the current authority watermark equals the receipt's, and the
  coverage subscription and epoch match;
- the injected `now` is in `[AsOf, ValidUntil)` and coverage stays valid
  through `receipt.ValidUntil`. `now` must be the same trusted clock delivery
  uses, because delivery overwrites `Context.Now`; the source's value is ignored;
- every original reporter remains with the same identity and generation and a
  floor no lower (streams may be added or reordered);
- `pgusage.ReadCovered` at `now` is numeric and neither direction nor
  `ObservedAt` regressed. Larger totals are accepted and the snapshot and
  header are never updated;
- the clock does not move backward or past expiry before return.

The clock is checked only against `receipt.ValidUntil`. Entitlement
`ExpiresAt` and revocation are enforced by the owner and by `feed.Project` at
delivery, not here. Authentication, header validation and profile checks also
stay with the source and `feed.Project`. All failures, including cancellation
and nil dependencies, return zero and exactly `feed.ErrUntrustedSnapshot`
without causes or logging. The transaction is never opened or ended here.
