# Shared local rate admission (E06)

`ratebucket.Limiter` is an opt-in, in-memory `governor.Executor` for one
verified chain, REAL, direction and generation. It does not install traffic
rules. It measures **permission to send bytes now**, not usage, payment or a
finite byte allowance. Never use a renewable rate bucket as a quota ledger.

## Ownership and measurement

The caller authenticates each local alias before using it. An alias here is a
lookup key, not proof of identity. Never accept it from a request, header, SNI
or untrusted address. Technical aliases have no bucket. Operate one writer and
one limiter per scope. Use the same verified config, generation and ordered
initial limits for `New` and `governor.New`. Struct copies share the state.
The caller must fence any earlier instance; this package has no durable state,
recovery journal or cross-process lock. Do not assume a restart means unshaped.

Use a trusted, fast, non-reentrant nanosecond clock on the scheduler timeline.
A clock that calls back into the limiter can deadlock. Observe offered bytes
including blocked attempts, keep backlog distinct from fresh demand, and count
actual delivery separately. Queueing, backpressure, retries and cancellation of
I/O are the caller's responsibility. A zero grant is not EOF. Never spin on an
empty bucket. Do not refund unused credit after a short or failed write.

## Rate and burst

All aliases and flows of one subscription and protocol share a bucket. The
configured burst is per subscription in each direction, **not per flow**.
Divide it evenly across the subscription's configured protocols, including
idle ones. Give remainder bytes in ascending protocol order. Each cell needs
at least one byte. Size each datagram cell for the largest permitted packet;
a packet above its burst can never fit while shaped. Use `AdmitAll` for a
whole datagram and `Admit` for a stream prefix. No data leaves this package.

Credit starts empty. Refill at the previous rate through the effective time
of a change. Retain up to the cell burst on positive-to-positive changes,
including sub-byte credit, but discard excess at saturation. Entering or
leaving hard zero or unshaped resets credit. Hard zero blocks all requests;
unshaped removes this rate gate only. Partial policy transitions are not
atomic and a rate limit is not a bound on total physical link traffic.

## Confirmation and recovery

Commands compare the exact current limit, identity, generation and decision
time. The last terminal result per cell is retained. An exact replay returns
that same proof without changing credit. Different cells can change on the
same tick. A valid new command refused before writing because of cancellation
or a bad clock is fenced for that tick. A fresh `Inspect` distinguishes this
refusal from a confirmed write whose reply was lost. Inspection is read-only.
An unexpected baseline mismatch or conflicting command cannot be certified:
keep the scope quarantined and reconcile the authority and live state instead
of assuming the old cap or blindly retrying.

The tests exercise the real local limiter with controlled time. Loopback
receiver counts are independent of bucket credit. These are not measurements
of wall-clock goodput, queue latency, Xray or peer traffic control. W07P/R,
restart fencing and finite byte safety require separate acceptance.
