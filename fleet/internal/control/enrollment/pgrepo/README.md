# E02 #300: neutral enrollment on PostgreSQL

`New(*sql.DB)` uses a caller-owned PostgreSQL pool. `SeedInvite` accepts only
unused, unrevoked metadata and a trusted, non-secret, non-reused row ID, not
an invite token. The verifier is responsible for making that distinction.
Retain invite rows; deleting them would let the owner reinsert their IDs.
`fleet_core.agent` may contain multiple invite rows for one stable node, even
before it is registered. `fleet_core.node` contains one neutral registration
per node. Expiry is an absolute timestamp with a submicrosecond remainder so
the service's exclusive nanosecond boundary survives storage unchanged.

Enrollment takes the invite row lock first, then the node's transaction-level
advisory lock (E02 two-key namespace `300`) and, if present, its row lock. The
advisory lock also serializes work on an absent node. `SERIALIZABLE` may still
supply an older snapshot after a wait; a plain PK-checked insert is the final
arbiter and never replaces an existing registration. A failed insert rolls
back invite consumption. Approval and trusted binding mutations take the same
node locks; invoke `Tx.Node` and make lifecycle decisions inside the callback.
`PutNode` preserves the original enrolled identity and rejects a decreasing
local revision. It does not issue credentials or implement the lifecycle
policy that prevents reuse of retired current bindings.

`Transact` invokes the callback once after begin, checks affected rows, rolls
back failures (even when a callback ignores a failed repository operation),
and acknowledges success only after commit returns nil. Callback errors are
returned unchanged. PostgreSQL SQLSTATE `23505`, `40001`, and `40P01` map to
`enrollment.ErrConflict` at the repository boundary; other storage errors are
redacted as `enrollment.ErrUnavailable`. The existing service maps unexpected
adapter errors to `ErrUnavailable`, so a racing loser may see it even where a
later sequential attempt would see a domain denial. Neither layer retries
callbacks. After a lost connection or cancellation at commit, even without a
receipt, do not assume rollback: reconcile both durable rows before taking
further action. Tables, configuration, migration registration and credential
wiring are not auto-created by the repository.

## Verification

The regular Go suite uses a scripted `database/sql` connector (no external
driver). It covers checked writes, failure and rollback, typed results,
approval, and concurrent calls with a blocked commit. It cannot prove SQL,
driver encoding, PostgreSQL snapshot/lock behavior, or durability.

The parent integration test should call `runPostgresEnrollmentProbes(t, db)`
from a same-package test with the pinned driver, at least four pool connections,
and a freshly migrated disposable PostgreSQL 17.5 database. The probe observes
two server-side lock waiters before releasing each race (one shared invite and
two invites for one node). It checks one receipt, the exact durable winner and
non-consumption of a distinct losing invite, suppressed insert and deferred
commit failures with readback, exact expiry, approval, binding change and
revocation. Destroy the fixture database afterwards. Run the linked mTLS
handoff separately with independently supplied fixture evidence; the repo
probes do not exercise certificate verification or issuance.

The migration registrar must explicitly add E02 version `3`. Verify both a
fresh bootstrap and an upgrade from applied `1,2,200` (with the linked E07
migration), including unchanged checksums/timestamps for old ledger entries,
second bootstrap as a no-op, and rejection of other unregistered versions.
