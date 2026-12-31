# pgpublish

`Record(ctx, db, key, ref) error` writes one already acknowledged, opaque publication coordinate (`handoff.PublicationKey` plus the protected object reference) into `fleet_feed.published_projection` (migration 0300).

## Contract

- Trusted internal storage primitive. It is not evidence of access or publication authority, and it must not be fed values derived from a public request. Provider and wiring are separate.
- Standard library `database/sql` only; no driver import. The caller supplies no SQL or driver settings. All SQL is parameterized.
- Inputs are validated before any database access, using the same canonical rules as `pgread`: non-nil `ctx` (not canceled) and `db`; UUID fields canonical lowercase (version 1-8, RFC variant); `bearer_revision` and `revision` canonical unsigned decimal strings (not bounded to machine integers); `representation` and `object_id` opaque, case-sensitive, non-blank, valid UTF-8, no NUL.

## Behavior

1. `READ COMMITTED` transaction; select the row by the five-column primary key.
2. Row present: it must match all seven fields exactly; then commit. No INSERT.
3. Row absent: one plain `INSERT` (exactly one affected row), re-select the key in the same transaction, require exactly one exact row, check `ctx`, commit, check `ctx` again.
4. If, and only if, the INSERT fails with SQLSTATE `23505` (concurrent writer), the transaction is explicitly rolled back (must succeed). A new read-only `READ COMMITTED` transaction then requires exactly one fully matching row and commits. It never writes.

There is no `ON CONFLICT`, update, delete, "latest" lookup, dynamic SQL, or implicit write retry.

## Errors and retries

Success is `nil` only after a verified commit of (or confirmation of) the exact row. Every failure is exactly `feed.ErrUntrustedSnapshot`; nothing is wrapped and no detail leaks. The error does not prove that nothing was committed (for example a commit failure or a lost connection may leave the row stored). A caller may retry the identical call: an exact replay succeeds, a conflicting coordinate (same scope key with a different object or reference, or a globally duplicate `object_id` or `protected_ref`) keeps failing.

## Limits

The writer does not grant permissions, run migrations, log, or order publications. The service role needs only `INSERT` and `SELECT`; immutability and uniqueness are enforced by the table.
