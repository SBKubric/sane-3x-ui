# pgusage

Internal read primitive: `Read(ctx, tx, subscription, epoch, asOf) (feed.Usage, error)` returns the committed E07 up/down byte totals for one `fleet_accounting.ledger` bucket. It runs exactly one parameterized query in a transaction the caller owns and never begins, commits, rolls back, logs or caches. It mounts no route and adds no API, config, migration or dependency.

## Caller contract

- The caller has already established, as the current fenced owner, the subscription and epoch, and supplies a trusted `asOf` (nonzero, at or after the Unix epoch).
- `tx` is the caller's own `REPEATABLE READ READ ONLY` transaction (see `pgread`).
- **Before using any number** the caller independently proves that every relevant reporter is covered and current. The returned `ObservedAt` is the newest *event* time only. It is not a refresh time and does not show that all reporters are up to date.

## Results

| Database state | Result |
| --- | --- |
| Event totals equal `spent` and at least one event exists (epoch 0 and timestamp 0 included) | canonical decimal `UpBytes`/`DownBytes`, UTC `ObservedAt`, empty `Reason` |
| Event totals below `spent` | `Usage{Reason: "USAGE_GAP"}` |
| No events and `spent` is zero | `Usage{Reason: "NOT_OBSERVED"}` |
| Anything else (see below) | `Usage{}` and `feed.ErrUntrustedSnapshot` |

Failures include invalid input, cancellation (also after the read), query/scan/row/close errors, a missing, duplicate or wrong-bucket row, malformed or negative values, totals above `spent`, a future or negative timestamp, and nonzero sums without a timestamp. Malformed data is rejected even when it would otherwise be a gap. Errors carry no database detail.

## What the database cannot prove

- **Retention:** events pruned or never retained are indistinguishable from usage never reported. A gap may hide missing history.
- **Baseline:** `spent` may include a seed (`OpenUnlimited`/`Open`) or a reconciliation debit that has no events. Such a bucket is `USAGE_GAP`; no up/down split is invented.
- **Source completeness:** the ledger cannot show that every client, node or incarnation has reported, or that a delta is not yet buffered elsewhere.
- **Expiry and entitlement:** quota, reserved and quarantined bytes are never counted as spend. Nothing here establishes expiry, enablement, quota or authority.
- **Network and client authentication:** no claim is made about who reported the data. The schema, storage routines and owner authority are trusted inputs.
- **Route:** the result is not a feed or HTTP response and is unreachable from any endpoint.
