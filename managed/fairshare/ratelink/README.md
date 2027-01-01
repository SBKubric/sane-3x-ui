# Bidirectional VLESS payload adapter (E06)

`Attach` returns a pair of Xray buffer interfaces for one already authenticated
plain TCP or direct UDP flow. Use the `Reader` for client upload and the
`Writer` for download. Applying a writer alone does not constrain uploads.
Supply the original request command, not the transfer type: multiplexing
also uses a stream. Unsupported commands, reverse accounts, flows such as
Vision, and splice-capable sessions are rejected rather than sent unshaped.

## Caller contract

- Call after VLESS authentication and payload decoding, before `DispatchLink`.
  The inbound, command, deadline and verified `Binding` come from trusted
  local code, never request fields. The binding establishes which account
  owns which alias. This adapter checks it against session metadata and both
  limiter rosters. It cannot establish that the authority itself is current.
- Share the two limiters across all flows on the same REAL, chain and
  generation. Do not construct one pair per connection. Never meter the same
  payload again on a relay. Do not fall back to the original endpoints on
  failure. Revoke active links separately when authority changes.
- Use both returned endpoints in a new native link. The current core uses
  `transport.Link`; the S01 candidate uses `buf.Link`. Neither type is part
  of this package's API. The caller owns registration and native dispatch.
- Always defer `Link.Close`, including on a dispatch error. It cancels credit
  waits and releases any retained input. It cannot wake arbitrary blocking
  I/O: set deadlines and arrange interruption and closure of the raw endpoints
  separately. Use nonblocking observers and one reader and writer per flow.

## What the counters mean

The reader validates at most one batch at a time (1,024 buffers, 4 MiB),
charges a stream prefix before returning it and retains the rest until the next
read. A blocked prefix is not a new offer on every retry. A datagram is passed
intact or dropped for insufficient credit. Size the protocol burst accordingly.
The reader drains valid data before reporting a terminal source error. Xray's
single nil buffer with exact EOF means clean end of input, not a payload.

`Forwarded` means handoff to the reader's consumer or success at the next
writer. It does not mean end-to-end delivery. No refund is made for an
interrupted grant. These events do not prove complete demand coverage or
replace the usage ledger. This opt-in adapter does not install a core, enable
finite quotas, change standalone defaults or constitute W07 acceptance.
