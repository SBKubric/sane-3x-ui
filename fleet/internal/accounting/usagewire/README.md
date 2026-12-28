# E07 CE usage wire boundary

`usagewire.Apply(ctx, store, scope, body)` accepts one raw CE `UsageBatch` and returns the encoded CE `UsageAck` on confirmed success. `*pgstore.Store` implements `usagewire.Store`. The wire contract is [CE accounting](../../../contracts/v1/ce/accounting.schema.json) with [C0 common types](../../../contracts/v1/common.schema.json); the storage contract is [pgstore usage](../pgstore/USAGE.md).

## Caller prerequisites

- Before calling, authenticate the **current assigned REAL** and independently resolve `pgstore.UsageScope` (chain, node, assignment, generation, incarnation, credential bindings, and proven epochs and unlimited modes). Keep that authority and the applicable policy fenced through commit, including replay. Never construct or extend scope from the body. `agentIncarnation` in the body is a claim checked against scope, not authority. Keep body and scope immutable for the call.
- Verify the client-boundary sample, trusted observation time and applicable entitlement, including absolute expiry for unlimited use. An absent `grantId` is not proof of unlimited mode. Apply body-size and deadline limits at the transport before calling; this adapter takes in-memory bytes and has no independent transport limits.
- Use the existing configured PostgreSQL store with the registered usage migrations appropriate for the verified modes. This package does not register migrations, open a listener or pool, implement authentication/fencing, or change ledger, grant, replay or sender semantics.

## Result and error behavior

- Malformed C0/CE data (including duplicate decoded member names, non-UTF-8 or unpaired surrogate escapes, additional fields, `grantId: null`, noncanonical counters, or inexact timestamps) is `accounting.ErrInvalid` (`INVALID_SYNTAX`). A gap, duplicate or mismatch within the sequence is `accounting.ErrConflict`, not syntax. Lexically valid counters outside `uint64` are `accounting.ErrOverflow`; the store retains its narrower signed PostgreSQL ranges and epoch/grant checks. No malformed or discontinuous batch is handed to the store.
- The adapter invokes `ApplyUsage` at most once per call. Only a confirmed result with `ackSeq` at least the last submitted sequence yields the two fields `agentIncarnation` (from authenticated scope) and `ackSeq` (the store's decimal cursor). A cumulative ACK can be greater than the last submitted sequence when replaying a prefix. It is not proof of current data-plane access.
- Any error or an invalid store receipt returns `nil` ACK bytes. Known error classes use fixed diagnostics; unknown store errors become `accounting.ErrUnavailable`, with no driver, payload or wrapped details. The transport owns any error-envelope/status mapping. A canceled or interrupted call can have committed; do not infer rollback. If retrying, re-verify and fence authority and send the same events, not a fresh sequence for the same bytes. This adapter does not retry, cache a response or change the sender's sent ceiling.

The offline package tests use the checked-in CE wire and continuity fixtures, synthetic store outcomes and `pgstore.New(nil)` for validation without a database. They do not prove the real SQLite → PostgreSQL commit or sender dequeue loop.
