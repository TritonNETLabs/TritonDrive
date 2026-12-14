# ADR-0070: Uploads a second

**Status:** Accepted — 2026-12-15. Amends ADR-0069: an account's uploads
are paced a second too, once it refuses one for rate.

## Context

ADR-0069 limits how many uploads each account takes at once, halving the
limit when the account refuses one for rate. That is not enough for an
account that takes only so many requests a second. One at a time, uploads
that take 200 ms are five a second; Google Drive takes about two new files
a second, rclone says.

Measured with in-memory accounts: 128 MiB, Parity, 4 MiB blocks, three
accounts that take 200 ms a request and 3 requests a second. Four runs
each:

| | Time | Refused | Accounts rested | Failed |
| --- | --- | --- | --- | --- |
| Before ADR-0069 | 14–20 s | 30–36 | none | none |
| ADR-0069 | 33–67 s | 45–131 | 2 or 3, every run | 3 of 4 |

A refused upload waits out its retry delay, 0.1 to 0.8 s. Meanwhile the
uploads not yet tried took what the account allowed, and the retry was
refused again, until it ran out of tries. The account rested for 30 s
(ADR-0041). With Parity over three accounts each piece needs its own
account (ADR-0065), so the file's saves waited out the rest, or failed.
One block at a time, before ADR-0069, a refused upload had less to
compete with.

## Decision

1. **Once an account refuses an upload for rate, its uploads are paced
   too** (`backend.LimitUploads`): they start no faster than half what it
   took in the second before, and at least one a second. The pace grows
   by a quarter after about a second's worth are taken in a row; past 32
   a second it is dropped. Uploads refused together, in one rush, count
   once, as for the limit at once. An account that never refuses is never
   paced.
2. **A refused upload's retry waits for its turn in the pace**, ahead of
   uploads not yet tried, so it is not refused again at once.
3. **A provider's own wait** (Retry-After) holds every upload to the
   account until it has passed, not only the refused one's retry.
4. **Visible:** `account_uploads_per_second`, per account, while it is
   paced.

## Consequences

- The same 128 MiB, four runs: 18.5–19.4 s, 8 to 13 uploads refused, no
  account rested, none failed. With 16 MiB blocks (ADR-0071), 6.4 s.
- With 4 MiB blocks it is a little slower than before ADR-0069, which took
  more refusals for it. Half what the account took is cautious: a resting
  account costs more than a slower upload.
- Accounts that don't refuse, S3 and most others, are unchanged.

## Alternatives

- **More retries:** each is another refused request, and a rush longer
  than the retries still rests the account.
- **A fixed pace per provider:** the limits are not published, differ
  between accounts, and the account's owner uses it too.
- **Pacing from the start:** it would slow every account that never
  refuses.

## Tests

`backend`: `TestPaceUploads` (no pace before a refusal; half what was
taken in the second before; starts spaced by it; a quarter more after a
second's worth; the provider's wait holds every upload; dropped past the
most, at once or as it grows), `TestLimitUploadsRetryFirst` (the least
pace, and the retry first). `server`: `TestBigFileToBusyAccounts` (64 MiB
to accounts taking three requests a second: saved, no account rested,
each paced, the metric), `TestPerformanceAndPoolMetrics` (no pace while
nothing is refused).
