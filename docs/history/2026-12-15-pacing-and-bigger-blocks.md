# 2026-12-15: Uploads a second, and bigger blocks

ADR-0070 and ADR-0071. The speed work after uploads at once (ADR-0069).

## Why

Planning bigger blocks, I measured 128 MiB going to three accounts that
take 3 requests a second, about what Google Drive takes. With uploads at
once, accounts were rested and most such files failed. The commit before
uploads at once had no such trouble:

| 128 MiB, 4 MiB blocks, 4 runs | Time | Refused | Rested | Failed |
| --- | --- | --- | --- | --- |
| Before uploads at once | 14–20 s | 30–36 | none | none |
| Uploads at once (ADR-0069) | 33–67 s | 45–131 | 2 or 3 accounts every run | 3 of 4 |
| Paced a second (ADR-0070) | 18.5–19.4 s | 8–13 | none | none |
| And 16 MiB blocks (ADR-0071) | 6.4 s | 0–6 | none | none |

Uploads at once limited how many ran together, not how many started each
second. A refused upload waited out its retry delay while uploads not yet
tried took the account's allowance, and ran out of tries.

## What changed

- **Uploads a second** (`backend.LimitUploads`): once an account refuses
  one for rate, its uploads start no faster than half what it took in the
  second before, at least one a second, a quarter more after a second's
  worth taken; no pace past 32 a second. Retries wait their turn, first.
  A provider's Retry-After holds every upload. Metric
  `account_uploads_per_second`, while paced.
- **16 MiB blocks for new files** (`crypto.DefaultBlockFrames` 64). Files
  keep the blocks they were made with. Disks' pieces and S3 uploads'
  staging files have 4 MiB ones (`vfs.WithSmallBlocks`,
  `crypto.Engine.NewFile`).
- **Buffers and fetching ahead counted in bytes:** a handle still buffers
  32 MiB, 2 big blocks; fetching ahead is still 16 MiB, 1 big block.
- **Web upload pieces of 16 MiB**, a block each.

## Found on the way

- Web uploads close the file after every piece. With 8 MiB pieces and
  16 MiB blocks, each block would have been stored twice: half, then
  whole. The pieces are now a block.
- The S3 test that completing in place stores less than a copy counted
  blocks; with blocks of two sizes it now counts bytes.
- Fetching ahead counted blocks: 4 blocks ahead would have been 64 MiB
  for new files. It is 16 MiB, as before.

## Checked

- gofmt and vet are clean; all 43 Go packages pass with the race
  detector; the web app's typecheck and 258 tests pass.
- `backend`: the pace from a refusal, its spacing, growth and drop, the
  provider's wait. `crypto`: 16 and 4 MiB blocks, new files of either,
  fetching ahead in bytes. `vfs`: new files' block sizes, small ones when
  asked, disks' pieces small, the buffer in bytes. `adapter/s3`: in place
  against a copy, in bytes.
- `server`, four runs each: 64 MiB to accounts 500 ms away in 2.4 s and
  19 requests (3.1 s and 55 requests with 4 MiB blocks); to accounts
  taking 3 requests a second, 9–13 s in 4 MiB blocks with 3 refused and
  4.1–5.8 s in 16 MiB blocks with none, no account resting; the ADR-0068
  saves test passing.
- The first full run found two tests still on the old size: the stack's
  production geometry test (4 MiB) and the busy-accounts test, which in
  16 MiB blocks was never refused. The second now runs both sizes, holding
  the 4 MiB run to the pacing.

## Left for the bench

The speed suite over the simulated clouds, with bandwidth limits; the
bench's Drive runs, for how real Drive refuses.

## Next

Letting a writer carry on while its last blocks go up, or reads.
