# pgread

`New` builds `handoff.LoadRecords` for the E08 managed feed from one read-only
PostgreSQL transaction. The separate `RecordUsage` function writes confirmed
publication pairs. Neither registers a listener, changes authentication or
imports a database driver.

Status: implementation only. The PostgreSQL handoff tests use synthetic
owner/object providers; no live acceptance is claimed. Migration 0300 (table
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

With `CoveredOwner` alone the proof is held in memory and lost on restart.
Use the persisted pair below to revalidate it in a new reader process. Never derive a past proof by treating a current database snapshot as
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

## Persisted proof (`store.go`, migration 0301)

```go
func RecordUsage(ctx context.Context, db *sql.DB, p UsageProof, ref string) error
type CurrentOwner func(context.Context, *sql.Tx, delivery.ReadKey) (handoff.OwnerView, pgusage.Coverage, error)
func StoredOwner(source CurrentOwner, now func() time.Time) OwnerReader
```

`RecordUsage` is the sole creator of a projection/usage pair. The trusted
publisher calls it after acknowledgement, with the opaque proof from
`ConfirmUsage` and the independent protected reference. It does not call
`pgpublish.Record` (that is a separate transaction) and grants nothing.

Writer, in one READ COMMITTED transaction it owns:

1. Before any DB access it refuses nil or cancelled input, the zero proof, a
   malformed ref, and anything 0301 would reject: zero quota or pending, both
   pending and expiry, timestamps outside 1970..9999 UTC, observed after
   `AsOf` or beyond int64 nanoseconds, bad counters or roster. Times are exact
   nanosecond decimals (no `UnixNano`, rounding, float or lossy JSON); quota,
   watermark and pending stay C0 text. The roster is encoded with explicit
   lower snake-case keys, never `pgusage.Reporter` directly.
2. `INSERT` of the coordinates `ON CONFLICT DO NOTHING`, verifying
   `RowsAffected`. Only when exactly one row was inserted is `published_usage`
   inserted (and `RowsAffected` must be 1). Zero means no usage write.
3. Before commit the joined row is re-read by full key, object and ref and must
   equal the proof: receipt times, epoch, header (including NULL semantics),
   usage and the exact roster incl. `MinAck`, ignoring order. A pair that
   already exists is only confirmed, never overwritten, and a coordinate that
   exists without usage (for example an old proofless publication) is refused,
   never backfilled. Any error, suppressed insert (e.g. trigger returning NULL)
   or mismatch rolls back.

Every failure is exactly `feed.ErrUntrustedSnapshot`. A failed commit is
ambiguous: it may or may not have persisted. Recheck through `StoredOwner` with a
trusted independent owner (this also works after a restart). Identical
concurrent replays succeed; conflicts fail closed. Never recreate a proof for a
past snapshot from current data and never read "latest" to write.

`StoredOwner` is `CoveredOwner` whose proof is the persisted row, in the
caller's transaction. It resolves `CurrentOwner` exactly once for the current
receipt, object, coverage and entitlement, then `INNER JOIN`s
`published_projection` and `published_usage` on `protected_ref` with every
publication key field and `object_id`. The row's epoch and full receipt must
equal the independent ones, with exactly one row per roster entry and none
duplicate or missing. Original reporters are decoded with `jsonb_to_recordset`
(numeric, so `1.0` and `1e2` are accepted, then a guarded bounded `bigint`).
Only that matched proof goes to `CoveredOwner`, which still checks the clock,
`keepsReporters` (new reporters and higher counters are allowed, lower floors,
stale rosters and changed receipts are not) and coverage. There is no fallback
or cached proof, and the owner still authenticates and revalidates rights.
The reader never begins or ends a transaction.

### Current ledger fence for stored publications

`StoredOwner` also reads the E07 ledger in that same transaction. The current
owner, receipt and ledger must agree on subscription and quota, and the ledger
must match the confirmed epoch. A missing or inconsistent row fails closed.
The reader needs SELECT on the ledger in addition to the usage and projection
reads. No roles or grants are created here.

Only committed spending counts toward exhaustion. A reservation, including
quarantined bytes, is not a debit. When spending reaches a finite limit the
reader adds `QUOTA_EXHAUSTED` to a copy of the owner's restrictions. It never
removes restrictions or updates the stored header. With verified coverage,
`feed.Project` denies that request (403); untrusted coverage still yields 503
before object access. The 403 rule controls delivery, not object lookup or
active data-plane connections. A subsequent read needs fresh owner information.
This fence does not establish entitlement by itself.

## Opt-in catalog restrictions (`catalog.go`)

```go
func CatalogOwner(source CurrentOwner, store *catalog.Store, now func() time.Time) OwnerReader
```

`CatalogOwner` is `StoredOwner`, unmodified, over a narrowing wrapper around
`source`. Clock, exact stored pair, epoch, coverage, the final quota fence and
error handling are `StoredOwner`'s. Existing `New`, `StoredOwner` and
`feed.Project` are unchanged.

The wrapper, in the caller's transaction:

1. Resolves `source` once and copies the result (caller, receipt, entitlement,
   reasons, expiry, profiles, bindings, reporters). It requires a current
   caller and a receipt bound to the full account, subscription, bearer
   revision and representation, and coverage for the same subscription, all
   before any catalog lookup. The bearer is never used for catalog access.
2. Calls `store.GetInTx` once with the same `tx` and the requested
   subscription. Its authorizer must be a trusted server-side callback that
   checks that subscription in a server-resolved scope (operator IDs, not the
   account ID or the request body). The snapshot account, subscription and
   epoch must equal the key and `coverage.Epoch`.
3. If the snapshot is retired, disabled or revoked, the copied
   `Entitlement.Enabled` is forced to `false`, even for an old revision.
4. Otherwise the snapshot must match the owner's entitlement exactly:
   subscription, quota, no pending duration, nullable expiry and the decimal
   entitlement revision. A nonmatching active snapshot is untrusted (503). The
   receipt and fences are never overwritten to make it match.

It only narrows: independent disable reasons, expiry and restrictions are kept,
and nothing is re-enabled. Enabled-false and exact expiry are enforced by
`feed.Project` (403) against the matching owner and receipt, with no client
metadata on refusal.

Every nil dependency or failure is zero and exactly `feed.ErrUntrustedSnapshot`.

Limits: the external resolver and authorizer are trusted and not verified here.
There is no standalone or cached fallback, no bearer-to-catalog admin access,
and catalog and public permissions are not mixed. The caller must never expose
the `catalog.Store` publicly, and the transaction must be the
`REPEATABLE READ READ ONLY` one `New` opens on the authorized database. No
production acceptance is claimed.

## Opt-in endpoint (`endpoint.go`)

```go
type EndpointConfig struct {
    DB *sql.DB; Key []byte; Probe string; Authorize catalog.Authorize
    Source CurrentOwner; Object ObjectReader; Now func() time.Time
    Representation string; EncodeBase64 bool
}
func NewEndpoint(c EndpointConfig) (http.Handler, error)
```

`NewEndpoint` composes `bearer.New(key, probe, bearer.Postgres(db))`,
`catalog.New(db, Authorize)`, `CatalogOwner`, `New` and `handoff.NewManaged`
with a fixed `VLESS` query. It opens no listener and registers no route.

- Nil `DB`, `Authorize`, `Source`, `Object` or `Now`, an invalid
  `Representation` (`validText`) or a bad key/probe return `nil` and exactly
  `feed.ErrUntrustedSnapshot` before any database access.
- `EndpointConfig` redacts under every fmt verb (value-receiver
  `fmt.Formatter`). Closures do not capture the config, key or probe.
- No `ServeMux`: it would redirect noncanonical paths. The managed `404`
  (`managedPath`), method guards and exact `401`/`403`/`503` are unchanged.
- The inner authenticator runs only after `managedPath` accepts the request. It
  takes the segment with `strings.CutPrefix(r.URL.Path, "/sub/")` (no further
  decoding or cleaning) and rejects a pre-set nonempty `PathValue("subid")`
  that differs with `feed.ErrUnauthenticated` before any database access. The
  value is set only on `r.Clone`; the original request is never mutated. There
  is no header, query or cookie fallback.
- Every authentication call does a fresh PostgreSQL lookup of the exact
  segment; nothing is cached.

- Server-side deadline: before invoking the managed handler the endpoint runs
  `ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)` with a
  deferred `cancel` and passes `r.WithContext(ctx)`. The fixed 5 second budget
  covers both credential checks and the whole loader, so `pgLab.probe` and the
  loader always see a deadline (without one a real HTTPS request returned
  `503`). An earlier caller deadline or cancellation is preserved because the
  child context never outlives its parent. It is neither a socket write
  timeout nor a timeout goroutine, and it does not mutate the request or
  capture the raw config.

Integration obligations (not enforced here): origin validation, rate limiting,
access-log suppression of the path, TLS, primary-DB choice, catalog service
scope, and the authoritative `Source` and `Object` retrieval. No production
activation is claimed.

## Sealed object storage adapter (`sealed.go`)

```go
type ObjectCodec struct{ /* private */ }
func NewObjectCodec(key []byte) (*ObjectCodec, error)
func (*ObjectCodec) Seal(view handoff.OwnerView, obj Protected) ([]byte, error)
func (*ObjectCodec) Open(pk handoff.PublicationKey, ref string, sealed []byte) (Protected, error)
type SealedSource func(context.Context, *sql.Tx, handoff.PublicationKey, string) ([]byte, error)
func (*ObjectCodec) Reader(source SealedSource) ObjectReader
```

Authenticated private storage for immutable protected publications, using only
the Go standard library (`crypto/aes`, `cipher.NewGCMWithRandomNonce`; the
library generates the nonce). No key service, schema, grant or route is added.

- Key: exactly 32 non-zero bytes, dedicated and supplied by the trusted server
  operator. It is not a bearer key, is not retained beyond the cipher and is
  not authority. `ObjectCodec` renders `[REDACTED]` under every fmt verb.
  One key domain: rotate before 2^32 seals per key across all writers
  (operational obligation).
- Payload: `encoding/json` of format version 1 plus exactly `Protected` (ref,
  publication, fragments, confirmed missing). Private storage only, not CF wire.
  `Seal` rejects any value that does not round-trip exactly (deep equality,
  including times, nil vs empty and year-1 times) and enforces a 4 MiB
  plaintext ceiling; `Open` rejects oversized, empty, unauthenticated,
  malformed, unknown-field, trailing, noncanonical (re-marshal differs) or
  unsupported-version input.
- AAD: `json.Marshal` of a fixed domain label followed by account,
  subscription, bearer revision, representation, revision, object ID and ref.
  Scope, canonical UUIDs/decimals, distinct account and subscription, and valid
  text are required on both paths.
- `Seal` runs `handoff.NewReadSet` against an independent owner view before
  encrypting; the owner, caller, receipt, authority and bearer are never sealed.
  Seal only previously acknowledged, verified objects with a stable immutable
  ref and a matching independent view.
- `Open` revalidates the exact key and ref against the payload.
- `Reader` calls `source` once in the supplied transaction (context checked
  before and after), never commits, rolls back or queries again, and returns an
  independently decoded copy. It is meant for `New`, which still performs the
  full owner and `NewReadSet` cross-check.
- All failures are zero output and exactly `feed.ErrUntrustedSnapshot`, with no
  ciphertext, key or input in errors; nothing is logged.

### Durable sealed storage (`sealed_store.go`, migration 0303)

```go
func (*ObjectCodec) RecordSealed(ctx context.Context, db *sql.DB, p UsageProof, view handoff.OwnerView, obj Protected) error
func (*ObjectCodec) StoredObject() ObjectReader
```

`RecordSealed` runs the `RecordUsage` transaction (shared internal body, via a
post-fetch hook; `RecordUsage` is unchanged) and, only when that call freshly
inserts the projection and usage, inserts the ciphertext into
`fleet_feed.published_sealed` (exactly one row, no upsert). Before any database
access it requires a valid codec, context, db, proof and roster,
`p.key == obj.Publication.Key`, a non-nil view receipt equal to the proof's,
and a successful `Seal`; the ref comes only from `obj.Ref`. For a fresh insert
and for a replay, before commit the stored ciphertext is read back inside the
same transaction via `StoredObject` and the decrypted value must be deeply equal
to `obj`. Fresh random ciphertext is never compared, so an exact repeat succeeds
with the original ciphertext unchanged; different keys or content fail without
mutation. A legacy pair with no sealed row is never retrofitted: publish fresh.
Every failure rolls back and is exactly `feed.ErrUntrustedSnapshot`.

`StoredObject` selects only `sealed` through the supplied transaction, joining
projection, usage and sealed rows on `protected_ref` with all seven coordinates
bound; it requires one column, one row of `[]byte` (no coercion) within the
size bound, checks iteration and close errors, and never commits. The reference
alone authorizes nothing. No grants or key custody are added here.

Limits: AEAD proves only that a keyholder sealed this payload for these
coordinates. It is not fresh authority and not per-entry provenance, and it does
not protect against an authorized keyholder. Provider pinning: the same ref must
never be used for different content. Raw bearer values are never stored.

## Independent current owner (`checkpoint_source.go`, migration 0304)

```go
func CheckpointOwner(now func() time.Time, online func(context.Context) bool) CurrentOwner
```

A `CurrentOwner` for composition only with `CatalogOwner` (fresh catalog
rights), `StoredOwner` (ledger, stored pair), `feed.Project` and bearer
authentication. It is not a shortcut around any of them and grants nothing.

Per call, in the supplied `REPEATABLE READ READ ONLY` transaction only (no pool,
no commit or rollback): nil dependencies, cancelled context and `validScope`
are refused before data; `online(ctx)` (live server policy, never offline) is
required before and again after the read. One `SELECT` on
`fleet_feed.owner_checkpoint` returns, in order, `sequence_no, withdrawn,
evidence, prior_withdrawal, directory_current` for the newest sequence of the
exact four-field scope (`LIMIT 1`, `ORDER BY sequence_no DESC`). The
`current_setting` isolation and read-only checks are in that statement's
`WHERE`. Types must be exactly `int64, bool, []byte, bool, bool`, one row, with
iteration and close checked.

- `prior_withdrawal` is an `EXISTS` over every row of the exact scope. A
  withdrawal is final for that bearer and representation: a later sequence,
  however valid, never revives it. Missing, malformed or newest rows are never
  skipped to reach an older one.
- `directory_current` requires the exact account, subscription and generation
  bearer row, not revoked, no higher generation on the subscription (decimal
  length then `"C"` text, revoked or not) and no inconsistent account or
  subscription history (as `bearer.Postgres`).
- Nil or empty evidence is refused unless withdrawn, and withdrawn always
  denies.
- `decodeCheckpoint(raw, key, sequence)` checks canonical structure, sequence
  and scope only. It does NOT check authenticity: there are no signatures or
  encryption. Trust comes solely from the independent, permissioned writer and
  the database that holds the row. `now` must lie in `[AsOf, ValidUntil)` of the
  receipt and in `[VerifiedAt, ValidUntil)` of the coverage. Only then is the
  caller built (`FEED_BEARER`, current), with IDs and revision from the decoded
  receipt, which must equal the key. The result sets `Context.Now`,
  `WriterOnline=true` and `OfflineEntitlementConfirmed=false`.
- The internal result does contain the runtime digest in the profile ACK and the
  stored metadata. Only the bearer digest, bearer key, raw path segment and
  protected client bodies are absent from the evidence and the result.
- Every error, nil or panic is zero output and exactly
  `feed.ErrUntrustedSnapshot`. No partial authority.

### Change profile availability in both formats

`SetProfileAvailability` is an internal operation for the trusted online
operator, not an HTTP endpoint. Supply both exact current approvals, coverage,
their common sequence, the profile ID, the new availability and a trusted
clock. The operator must independently verify a recovery before requesting
`AVAILABLE`. The function neither performs a health probe nor issues credentials.

The list and JSON must already have current approvals for the same account,
subscription, credential generation, receipt revision and profile set. The
operator uses a dedicated pool with `SELECT` and `INSERT` on `owner_checkpoint`.
A serializable transaction compares both current records byte for byte and
appends both next records or neither. Only one VLESS profile's availability
changes. Nothing rewrites the publication, expiry, usage or credential. A retry
after an uncertain commit is accepted only at the exact next pair with the
original predecessor. A mixed pair, a withdrawal or a later change requires
reconciliation, not an automatic retry at a higher sequence.

Each request reads one database snapshot. Requests on opposite sides of the
commit can see different states. The reader still checks authorization,
accounting, acknowledgements and live evidence independently on each read.

### Operator obligations (not enforced here)

- Privileged `INSERT` into `owner_checkpoint` is trusted as authority. Use a
  dedicated authority-table writer role, separated from the publication and
  service roles; the reader role is unprivileged (`SELECT` only). The isolated
  process fixture tests these database roles, not deployment permissions.
- The external writer provides a fenced, monotone sequence, independent
  approval, refresh before `ValidUntil`, retirement and no stale revival. The
  checkpoint must come from independently verified provisioning (full roster
  with retired streams, fences, accepted ACK/probe, binding, watermark,
  entitlement, receipt and freshness), never from the published object, tables,
  ledger, cursors or request. This slice proves no production publisher.
- Metadata secrecy: the table holds operator-only authority metadata, never raw
  config, keys, credentials, bearer values, bearer digests, raw path segments or
  protected client bodies. Runtime digests in the profile ACK and stored
  metadata are part of the evidence, so restrict read access accordingly.
- Single authoritative primary. A standby or stale snapshot can only be as
  current as its transaction. A checkpoint withdrawal affects new transactions
  only; an in-flight read pinned to an earlier `REPEATABLE READ` snapshot keeps
  its view until it ends, and a new snapshot refuses. Writer loss is a
  separate concern and this source refuses without current online policy.

## Paired usage refresh (online only)

The published header describes the acknowledged snapshot, not an unrestricted
read of current totals. For a usage-only advance, the trusted owner supplies
both generations independently, including matching list and JSON approvals,
unchanged profile authority, higher publication revision, advancing usage and
reporter floors. Confirm both new receipts against the same current covered
ledger snapshot with `ConfirmUsage`. The trusted clock must match the new
`AsOf` at staging; do not use these proofs for historical queries. This path
cannot extend validity, renew a subscription, change quota or grant a profile.

1. `ObjectCodec.StageUsageRefresh` uses the publisher connection. It reopens
   both old protected objects and records their successors with fresh object IDs
   and private references. Content comes from the existing publications, not
   a new client or node request. The two storage transactions are **not** one
   transaction: a failure can leave an inactive object. Retain the same trusted
   inputs for an exact retry. No live checkpoint changes during staging.
2. `ActivateUsageRefresh` requires separate reader and authority pools, an
   independently authorized catalog store, a trusted clock and a writer-health
   callback. The callback must be fast, nonblocking and make no database calls.
   On **every** attempt, including replay, a read-only repeatable-read transaction
   verifies the directory and both checkpoint versions, reauthorizes each scope
   against the live catalog and checks each staged usage proof, coverage, quota
   and exact usage totals. If spend advanced, prepare a new revision rather than
   installing the stale header. A rolled-back activation leaves staged rows inert.
3. The reader transaction closes before the authority transaction begins.
   This is a snapshot check, **not** atomicity across the catalog, ledger and
   checkpoint store. Only the two checkpoints advance together. The serializable
   transaction compares both exact versions and rejects superseded, mixed or
   withdrawn state. It rechecks writer health and time before the writes and
   before commit. Neither a check nor the token can guarantee future liveness.
   Commit errors may be ambiguous: reconcile before retrying; an exact replay
   rechecks current authority. Already pinned reads keep their original snapshot.

The publisher, reader and authority must use the same trusted primary. The token is
not a signature, a persistent job, evidence of a complete reporter roster or
an offline grant. Normal authentication, entitlement, current quota, snapshot
and ingress checks still run at delivery. There is no background job or public
endpoint here.
