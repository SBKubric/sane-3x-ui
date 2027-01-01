# Local Xray buffer writer (E06)

`ratewriter.New` wraps an existing `common/buf.Writer`. It does not register
a dispatcher, authenticate a client, select a route or change a running core.
Use it only at a trusted payload boundary. The caller must bind the verified
VLESS alias, direction and generation to the correct limiter and select stream
or datagram semantics independently of the payload. Apply it **once** per
payload, not again at a relay. Do not mix technical and subscriber traffic.

Each flow has its own writer. Flows for the same scope share one limiter.
The context must be live with a deadline. The caller also sets downstream
I/O deadlines and owns `Close` and `Interrupt`; cancellation cannot wake an
arbitrary blocking sink or observer. Overlapping calls on one writer fail
with `ErrBusy`. Keep the observer nonblocking. Do not reenter the writer.

- Stream writes wait for additional credit in 5 ms retry intervals. Hard zero
  can hold a write until cancellation. Large buffers are forwarded in order
  in pieces no larger than `buf.Size`. A failed write can follow a successful
  prefix. Never blindly replay the batch or refund credit on a failed handoff.
- Datagram mode treats each buffer as a separate packet and preserves its UDP
  metadata. Insufficient credit drops that packet, then processing continues.
  A nil result therefore does not promise every datagram was delivered. Set
  the per-protocol burst large enough for a whole permitted datagram.
- Input ownership transfers on entry, even on failure. No pointer may occur
  twice. Valid batches contain at most 1,024 nonempty buffers and at most
  4 MiB in total. Stream buffers cannot carry datagram metadata. The sink owns
  every handed-off buffer, even on error. Unsent buffers are released locally.

## Observation and scope

`Offered` counts the complete validated batch once, not every retry. `Blocked`
counts the remaining portion at the first zero grant for each stream buffer;
these bytes can later be `Forwarded`. For a refused datagram, `Blocked` and
`Dropped` describe the same bytes. Do not add these fields together. A
`Forwarded` event means the next writer returned success, not that the remote
peer received the bytes. On interrupted writes the caller must reconcile any
unobserved progress. The events do not establish complete telemetry, durable
usage accounting, finite quota safety or a new entitlement.

The tests use real Xray buffer types and TCP/UDP loopback sockets with a
controlled credit clock. They do not measure throughput under wall time,
link saturation, p95 queue latency, or live W07 acceptance. The stable writer
interface alone does not establish dispatcher compatibility across releases.
