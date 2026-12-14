# ADR-0069: Uploads at once

**Status:** Accepted — 2026-12-15. Amended by ADR-0070: once an account
refuses an upload for rate, its uploads are paced a second too; with only
the limit at once, accounts that take few requests a second rested.

## Context

A file's blocks went up one after another. Each block's pieces went to
their accounts at once (Layer 1), but a commit stored its blocks in turn
(Layer 2's `WriteAt`, one call a block, Layer 1's `Put` returning once the
block was in the accounts). So for one file, the time an account takes to
answer set the speed, not the bandwidth.

Measured with in-memory accounts, Parity, 64 MiB, no bandwidth limit:

| Each request takes | 1 file | 4 files at once |
| --- | --- | --- |
| nothing | 188 MiB/s | 318 MiB/s |
| 50 ms | 52 MiB/s | 128 MiB/s |
| 200 ms | 16 MiB/s | 43 MiB/s |
| 500 ms | 6.8 MiB/s | 17.7 MiB/s |

Files at once already went up together. Nothing paced an account: uploads
went at it as fast as files, packs and batches came, and an account that
refused them for rate, after the retries, rested (ADR-0041).

And the Google Drive and OneDrive drivers used Go's default HTTP transport,
shared by every account of the process. Over HTTP/2 that is one network
connection to Google for every Drive account's uploads: one connection's
pace for them all, and one stalled connection holds up every account.
rclone keeps Drive to HTTP/1.1 by default, citing an unsolved problem
between Drive and HTTP/2.

## Decision

1. **A commit stores its blocks at once.** `crypto.Engine.WriteBlocks`
   takes several writes and stores the blocks they touch together, up to
   `Options.ParallelPuts` (8, as many as a handle buffers). Blocks are made
   and salted in order, one at a time -- reads of the old content, and the
   randomness, stay sequential; each is sealed and stored on a goroutine
   of its own. The new version is returned once every block is stored, as
   before: a commit publishes nothing until then, and a failure reports the
   blocks stored, for the caller to release. `WriteAt` is `WriteBlocks`
   with one write. `vfs` commits a handle's buffered blocks with one call,
   and its patched blocks a handle's buffer at a time. The write log's
   merge (faster saves volumes, in the background) stays one block at a
   time.
2. **Each account takes so many uploads at once, a limit that adjusts
   itself** (`backend.LimitUploads`, wrapped by `stack.OpenBackends`
   inside the retries, so it sees each attempt):
   - 4 at first; one more after as many uploads in a row as the limit,
     taken; at most 16;
   - half, at least one, when one is refused for rate. Uploads refused that
     began before the last halving don't halve it again: they were
     answered for the same rush;
   - a refused upload's retry goes ahead of uploads not yet tried. Without
     this, the others took the places while it waited out its retry delay,
     and could keep them until it ran out of tries -- and the account
     rested.
   Every upload goes through it: files, packs, the cache's, the journal's
   batches, snapshots.
3. **Each Google Drive and OneDrive account has connections of its own**
   (`backend.Connections`), keeping open enough for its uploads at once
   and its reads. Google Drive's are HTTP/1.1, so uploads at once each have
   a connection. S3 accounts had their own already.
4. **Visible:** `account_uploads_at_once`, per account.

## Consequences

- One big file goes up several blocks at a time: 64 MiB to accounts taking
  half a second a request, 3.1 seconds, against at least eight one block
  after another.
- Real accounts are bounded by the uplink, and by what each takes. Google
  Drive is held to about two new files a second, rclone says; each piece
  is a Drive file, 2 MiB with 4 MiB blocks and Parity. Past that, bigger
  blocks are what would help on Drive.
- On Drive, a big copy will be refused now and then while each account's
  limit finds its level. While it is, saves of small files slow to about a
  second for a few seconds (ADR-0068).
- No more requests: the same ones, at once. Memory: up to 8 blocks in
  flight a file being written, about 80 MiB at worst.
- The protection is unchanged. A version names only blocks stored; a save
  returns once it is in the accounts (ADR-0067).

## Alternatives

- **Writing a big file's blocks to the cache and uploading them in the
  background** (write-back, until the save): the writer would not wait for
  each buffer, but a version would name blocks only on this machine. A
  lost cache would break the file, not just lose its latest writes.
- **A fixed rate per provider:** the limits that bite are not published,
  and each account's owner uses it too.
- **One limit for the pool, not per account:** a slow account would hold
  up the fast ones.

## Tests

`crypto`: `TestWriteBlocksStoresAtOnce` (8 at once by default, 3, 1),
`TestWriteBlocksAsOneAfterAnother` (the same file as one write after
another, blocks past the end, the old last block grown, each block under
its write's context), `TestWriteBlocksRefusesOverlaps`,
`TestWriteBlocksFailureReports`. `backend`: `TestLimitUploadsAdjusts` (4,
growth, one halving for a rush, the most), `TestLimitUploadsRetryFirst`
(a retry first, never below one, cancelled while waiting),
`TestConnections` (HTTP/1.1 to a server offering HTTP/2; accounts don't
share). `gdrive`, `onedrive`: `TestOwnConnections`. `server`:
`TestBigFileGoesUpAtOnce` (64 MiB to accounts 500 ms away under 6
seconds), `TestBigFileToBusyAccounts` (accounts taking ten requests a
second: refused, saved, no rest), `TestPerformanceAndPoolMetrics` (the
metric).
