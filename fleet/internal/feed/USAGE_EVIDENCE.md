# E08 usage evidence (`fleet_feed.published_usage`, migration 0301)

The migration supplies storage only. [`pgread.RecordUsage` and `pgread.StoredOwner`](pgread/README.md) provide the optional transactional writer and reader. Neither component issues a grant, establishes the trusted current owner, registers a route or deploys a service.

E02 owns only the registration of version `301` (`fleet/migrations/README.md`). E08 owns the SQL in `fleet/migrations/e08/0301_published_usage.sql`, the table and the validator. `0300` ([`PUBLICATION.md`](PUBLICATION.md)) is a prerequisite.

## Immutability and no retroactive proof

One immutable row per acknowledged protected reference, for all time. A later publication must use a new revision (a new `protected_ref`); a row is never updated, deleted or truncated. One `BEFORE UPDATE OR DELETE OR TRUNCATE FOR EACH STATEMENT` trigger calls the existing `reject_publication_mutation()`, including for statements with an empty `WHERE`.

The migration inserts nothing, backfills nothing and re-creates no history. A projection published before `0301` has no usage proof, and none may be inferred. Row existence is data, not authority.

## Table contract

`protected_ref uuid` is the primary key and references `published_projection(protected_ref)` (already `UNIQUE`). The projection must be committed or in the same transaction. There is no cascade. A reader MUST join through that index on the full key **and** `object_id`, not the reference alone.

All columns are `NOT NULL` except `quota_bytes`, `pending_duration_ms` and `expires_at_ns`. Pending and expiry are mutually exclusive. No column carries independent authority or configuration material.

| Column | Rule |
| --- | --- |
| `epoch` | `bigint`, `>= 0` |
| `authority_watermark` | `text COLLATE "C"`, canonical unsigned decimal |
| `quota_bytes`, `pending_duration_ms` | `text COLLATE "C"`, canonical positive decimal, or `NULL` |
| `as_of_ns`, `valid_until_ns`, `expires_at_ns` | `numeric`, exact finite whole nanoseconds in `0..253402300799999999999` (year 9999 UTC). NaN, Infinity and fractions, including negative ones, are rejected. Nothing is rounded by a typemod. `as_of_ns < valid_until_ns`; when present, `expires_at_ns > as_of_ns` |
| `up_bytes`, `down_bytes` | `bigint`, `>= 0`; the sum, computed after promotion to `numeric`, is `<= 9223372036854775807` |
| `observed_at_ns` | `bigint`, `0 <= observed_at_ns <= as_of_ns` |
| `reporters` | `jsonb`, see below |

Canonical decimals have no sign, no leading zeros (except `0` where zero is allowed) and ASCII digits only.

## Reporters roster

`fleet_feed.valid_usage_reporters(jsonb) returns boolean` is pure: `IMMUTABLE STRICT SECURITY INVOKER`, `SET search_path = pg_catalog, pg_temp`, deterministic collations, schema-qualified application names, no dynamic SQL. It rejects a malformed structure by returning false rather than raising, and does not rely on condition evaluation order before an unsafe cast.

`reporters` is a non-empty array of objects with exactly the fields `chain`, `incarnation`, `node`, `assignment` (canonical lowercase UUID strings, UUID version 1-8, RFC variant), `generation` (integer `0..9223372036854775807`) and `min_ack` (integer `1..9223372036854775807`). Rules:

- JSON numbers only; strings, booleans, null, arrays and objects are not coerced. A mathematically integral `1.0` is accepted, other fractions are not.
- No extra or missing fields.
- A repeated `(chain, incarnation)` is rejected; two different incarnations of the same chain are allowed.
- Order does not matter.
- The check applies to the stored `jsonb` representation. It does not validate duplicate keys of the original wire text; that is a writer concern.

## Privileges and role prerequisites

`REVOKE ALL ... FROM PUBLIC` is applied to the table and the function. The migration adds no grants, extensions, DML or adoption of pre-existing objects. The E08 writer will need operational `INSERT` and `SELECT` on the table and `EXECUTE` on the validator. The reader needs `SELECT` (and `EXECUTE` if it validates). Those grants are an explicit, separate, reviewed decision and are **not** made here. The migration role must own the objects.

## Opt-in and upgrade

`0301` is applied only through the registered, explicit bootstrap, after `0300` in the same or a prior bootstrap. `301` alone is rejected. The separate bearer directory (`302`) is admitted only after `300` and `301`; `303` adds optional sealed storage only after the full `300`–`302` prefix; `304` adds separate operator-supplied evidence after `303`; `305` is not registered. Upgrade runs in one transaction; a failure rolls back the new objects and ledger row, and a retry is safe. Earlier bootstrap scripts refuse the new applied version. Never edit applied SQL and never remove ledger rows to downgrade. The historical `0300` test remains an exact eight-version prefix test.
