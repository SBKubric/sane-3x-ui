# Local protocol rate governor (E06)

`governor.New` is an opt-in controller for **one** verified chain, REAL,
direction and monotonic generation. It does not start a service or install
traffic rules. It controls bytes per second, not remaining quota bytes.

## Inputs and ownership

A caller supplies verified bindings, one independently observed initial limit
per nontechnical `(subscription, protocol)` in ascending string order, and a
single fenced executor for the scope. Multiple aliases share one cell. Do not
start from an invented baseline after a restart. Keep the prior safe limits,
resolve outstanding operations and fence old writers before starting another
generation. Keep up and down separate. Do not copy the governor or mutate an
observation while `Tick` is using it. The caller owns the sampling cadence,
complete flow roster, clock, deadlines and executor lifetime.

## Each observation

The existing collector runs without an aggregate adapter. Its `Application`
is therefore not evidence of physical enforcement. Use `Execution` instead.
A missing or invalid observation and a warming window do not trigger writes.
The first ready decision can be unshaped. In that case the governor explicitly
releases user rate caps, never accounting or entitlement controls.

For each ready shaped decision, divide each subscription's existing aggregate
allocation across protocols by integer max-min on offered bytes plus opening
backlog. Report blocked attempts even for hard-zero cells. Satisfy small
requests first; split a remaining indivisible byte per second in protocol
order among unsatisfied protocols. Technical traffic is subtracted once by
the upstream scheduler. Even if two users retain 50 bytes/s each, moving one
from VLESS to WG requires confirming VLESS 50 → 0 before WG 0 → 50.

## Failure and recovery

Changes are ordered, not atomic. All decreases in a tick precede increases.
Definite refusal stops that tick and returns `ErrRefused`: `Refused` when
nothing was confirmed in that tick, `Partial` when earlier changes succeeded.
Already confirmed changes stay in force.
`Effective` records the last confirmed state, not the current physical state
of a pending command. Reserve the larger of its before/after limits while
uncertain. No other write is allowed in that scope until `Resolve` obtains
exact terminal evidence via read-only inspection. Reconciliation does not
finish the old plan: only the next ready observation may issue new commands.
A busy call has not consumed its observation. A partial application or an
unverified result must never be reported as a successful aggregate change.

The executor must enforce compare-and-set, generation fencing and shared caps
across aliases and confirm actual limits on the same monotonic clock. Local
tests use recording executors. The physical dispatcher, peer traffic control,
queue and burst behavior, restart persistence and W07P/R performance gates
are separate requirements. Finite managed admission stays disabled without
independent byte-safety evidence.
