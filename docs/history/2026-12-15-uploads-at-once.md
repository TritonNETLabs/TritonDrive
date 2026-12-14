# 2026-12-15: Uploads at once

ADR-0069. The first speed item after the protection work (ADR-0065 to
ADR-0068).

## Why

A file's blocks went up one after another: each block's pieces at once, but
the next block only once the last was in the accounts. For one file, how
long an account took to answer set the speed. Measured with in-memory
accounts, Parity, 64 MiB, no bandwidth limit: 188 MiB/s with no delay,
52 at 50 ms a request, 16 at 200 ms, 6.8 at 500 ms. Four files at once went
2.5 times faster: files already went up together.

Nothing paced an account, and the Drive and OneDrive drivers shared Go's
default HTTP transport: over HTTP/2, one connection to Google for every
Drive account.

## What changed

- **A commit stores its blocks at once.** `crypto.Engine.WriteBlocks`
  makes several writes into one version, storing up to 8 blocks together
  (`Options.ParallelPuts`). Blocks are made and salted in order; each is
  sealed and stored on a goroutine. `WriteAt` uses it. `vfs` commits a
  handle's buffered blocks with one call, and patched blocks 8 at a time.
- **Each account's uploads at once adjust themselves**
  (`backend.LimitUploads`, inside the retries): 4 at first, up to 16, half
  on a refusal for rate (once for a rush), and a refused upload's retry
  first.
- **Each Drive and OneDrive account has connections of its own**
  (`backend.Connections`); Drive's are HTTP/1.1, as rclone's are by
  default.
- **Metric** `account_uploads_at_once`.

## Found on the way

The first limit let a refused upload's retry queue behind uploads not yet
tried: while it waited out its retry delay, the others took the places.
Against an account taking a few requests a second, an upload could run out
of tries, and the account rest. The retry now goes first.

The rclone check (its Drive page, read by an agent) gave one more fact:
Drive holds rclone to about two files a second. Each piece TritonDrive
stores is one Drive file, so on Drive, parallel uploads help up to that
limit, and bigger blocks are what would help past it.

## Checked

- `crypto`: blocks stored 8 at once by default, 3, and 1; several writes
  the same file as one after another, each block under its write's
  context; overlaps refused; a failure reports what was stored.
- `backend`: the limit's growth, halving, most and floor; a retry first; a
  wait cancelled; HTTP/1.1 to a test server offering HTTP/2, and HTTP/2
  without. `gdrive`, `onedrive`: accounts don't share connections.
- `server`: 64 MiB to accounts 500 ms away in 3.1 s (one block after
  another needs at least 8); 64 MiB to accounts taking ten requests a
  second: 22 uploads refused, saved, no account resting. The metric is
  scraped.
- gofmt and vet are clean; every Go package passes with the race detector
  (44).
- The ADR-0068 test against accounts refusing beyond six requests a second
  failed once, in the first run with these changes: a save waited 30 s.
  Why is not known. It passed the 14 runs since, 8 of them in a row with
  `TestBigFileToBusyAccounts` (22 to 28 uploads refused each time, no
  account resting). It now logs the accounts' rests if a save fails.

## Left for the bench

The speed suite over the simulated clouds will show the gain with
bandwidth limits; `TestLossThrottlingStorm` writes while accounts refuse.

## Next

Bigger blocks, which on Google Drive matter more than uploads at once.
