# E14 #310 — neutral heartbeat handoff

From the reviewed combined source export (a Git checkout is not needed):

```sh
# Requires Go 1.26.2 or newer on PATH and a private, absolute TMPDIR.
export GOCACHE="${TMPDIR:?}/fleet-neutral-go-cache"
sh tests/fleet/neutral_handoff/run.sh
```

Use an absolute, private `TMPDIR` and a local Go toolchain/C compiler with race support. The runner checks that the joint export has non-test Go sources for enrollment, `pgrepo`, heartbeat, neutralserver and managed/neutral. Missing/nonlocal inputs give exit 2 before creating scratch or invoking Go. `pgrepo` is an export completeness check only; it is not copied, built or exercised by this harness. There is no DB, driver, dependency download, peer-worktree fallback or source patching. The scratch module retains Fleet's module name and Go version. It copies production Go files verbatim; only the layout of `managed/neutral` changes (`internal/localneutral`) so the test can use both modules' interfaces. The runner runs the tagged tests with `-mod=readonly -race -p 1 -count=1` and then offline vet, and removes its private scratch directory on exit.

The fixture calls real `enrollment.Service.Enroll` for two synthetic nodes with injected bootstrap verifier inputs. Its only fake repository is a synchronous, transactional in-memory implementation. It runs `neutral.Report` against the real `neutralserver.Serve` and `heartbeat.New`/`Service.Agent` on `127.0.0.1:0`. Roots, private keys and leaves are ephemeral and in memory; both sides verify TLS with dedicated pools. Separate direct HTTPS probes assert exact wire outcomes without relying on the managed agent's deliberately redacted error:

- A matching pending or unassigned credential is accepted; the wire reply is empty `204`, not a selection or ACK. Reporting does not change the enrollment record.
- The same authenticated leaf and unsupported offer get `403 SCOPE_DENIED` for another active neutral node and `426 UNSUPPORTED_PROTOCOL` for its own node.
- The immutable registry maps each verified leaf's DER fingerprint to the exact registered identity. The resolver checks current active neutral membership per request, before the handler reads the body. Stale generation and stale incarnation are isolated changes; the fingerprint stays the same and the old leaf is not rebound. Either change yields `409 STALE_REVISION`. Revoked bindings get `401`, even though TLS still trusts the leaf; a revocation between peer resolution and body parsing also gets `401` through the real service recheck. The other enrolled node still works.
- A CA-trusted but unregistered leaf with the same subject gets an HTTP `401`; an untrusted leaf or missing certificate fails TLS before any HTTP response. Assigned status is refused before a body read. Cancellation must stop the server within a bound and close its listener.

This is a synthetic transport/domain handoff. It does not exercise live bootstrap, CA issuance/revocation, PostgreSQL, monitoring, UI, or a deployed panel/data plane. Until this runner is executed on the combined export, the behavior assertions remain unverified.
