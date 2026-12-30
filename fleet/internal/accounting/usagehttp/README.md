# E07 usage HTTP boundary

`usagehttp.New(store usagewire.Store, resolve usagehttp.ResolveREAL) http.Handler` accepts only `POST /agent/v1/usage/batch`. Supply the existing `*pgstore.Store`. This library does not register a route, operate a listener, open a database, implement an identity registry or read counters.

## Authority is a caller prerequisite

1. `ResolveREAL(ctx, leaf) (usagehttp.Acquire, error)` runs for every request, including replay, before reading the body. Map the verified TLS leaf to its immutable credential. Check active assigned REAL membership, negotiated authority and current issuer independently of the payload. Reject revoked, foreign or superseded identities. Do not follow a node to a new assignment. Return a closure bound to this credential and issuer; hold no lock during network input.
2. `Acquire(ctx) (usagehttp.Fence, error)` runs after the complete bounded read. Recheck that exact identity and acquire the owner's fence against changes to the issuer, bindings and applicable policy. On error release any resources yourself. A successful `Fence` requires all three fields:
   - `Scope pgstore.UsageScope` is independently resolved, including each credential's subscription, proven epochs and unlimited modes. Do not derive or extend it from the batch.
   - `Verify func(context.Context, accounting.Batch) error` runs under the fence on the events decoded by `usagewire.Apply`, before the one store call. Verify the client boundary, trusted observation time and entitlement at the sample, including absolute expiry and any historical policy. A late report is not a request for new access. Never mutate the batch or scope. The existing store still checks bindings, grant windows, continuity, replay and ledger constraints.
   - `Release func() error` runs once after successful acquisition, including on invalid input or store failure, before writing the response. Hold authority **through the store's return**, even on cancellation. Report any uncertainty as an error. Releasing a stale snapshot is not a fence.

Use `usagehttp.ErrUnauthenticated` for invalid credentials in resolution/acquisition; `accounting.ErrScope`, `ErrStale` and `ErrConflict` distinguish denial, superseded evidence and incompatible state. Use accounting errors for sample verification. Unknown failures and uncertain completion return `503 UNAVAILABLE` without internal diagnostics. No ACK on failure; a lost response or cancellation does not imply rollback. Retry identical events under freshly checked authority. Only the confirmed cumulative CE `UsageAck` is written on `200`.

## Transport and tests

Serve directly over TLS 1.3 with `tls.RequireAndVerifyClientCert` and dedicated roots. Preserve the original request and raw target; do not install redirects, rewriting, body decoding, proxy authentication or request logging. Require one bare `application/json`, no encoding, trailers or query. The body limit is 1 MiB. The two-field CE receipt and fixed C0 errors are below 4 KiB. No user data is logged by this handler.

One budget covers resolution, body, fence and commit: five seconds or the earlier request deadline or verified-chain expiry. Dependencies must honor cancellation and finish cleanup promptly. Set server header, read, write and idle timeouts and header limits independently. `http.ResponseController` sets socket deadlines where supported; wrappers must preserve deadline controls or enforce equivalent bounds. A transport timeout can prevent delivery even of the error envelope.

From `fleet/`, run `go test -buildvcs=false -mod=readonly -race -p 1 -count=1 ./internal/accounting/usagehttp` and `go vet -buildvcs=false -mod=readonly -p 1 ./internal/accounting/usagehttp`. The loopback mTLS tests exercise the real decoder and the existing in-memory accounting model, including lost ACK, replay and revocation during upload. They do not prove a PostgreSQL commit, durable SQLite delivery, production authority, runtime registration or physical enforcement.
