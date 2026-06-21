# 2026-11-27 — Fetching ahead

The maintainer chose faster reads next. The plan was agreed before
building: measure first; for small files, read the whole pack on the second
miss in it within 30 seconds; for large files, fetch the next four blocks in
the background once a file has been read in order for about a block, at
most 16 fetches at once per node, cancelled when the file closes. ADR-0023
records the result. It amends ADR-0018 and ADR-0022.

## What was decided

- **Measure before changing anything.** The memory provider got a download
  line shared by the accounts it is given to (`memory.Link`), and
  `e2e.TestReadSpeedOverASlowProvider` reads a 48 MiB file and 150 small
  files from a cold cache over two networks. The baseline is in ADR-0023.
- **Two optional Layer 1 interfaces.** `NeighbourReader` (redundancy: a
  block and its pack's other pieces) and `Prefetcher` (cache: fetch these
  in the background). Both are discovered by type assertion. A store
  without them reads as before, so nothing above Layer 1 depends on them.
- **Keeping never waits.** Neighbours are taken with `keylock.TryLock` and
  skipped when busy. Fetches over the limit are dropped, not queued. Both
  are optional work, and neither may hold up a read.
- **Readers close.** `crypto.ReadAhead.Close` cancels its fetches;
  `vfs.File` calls it on Close, Abort and every commit (AGENTS rule 17).

## What went wrong, and what it taught

- **A time bound that only held without the race detector.** The first
  version of the speed test failed under `make check`: with `-race`,
  decrypting 48 MiB took 1.6 s by itself, longer than the 650 ms that
  latency alone would cost. The timing bounds now apply only without the
  race detector. The counters (blocks fetched ahead, none wasted, three
  requests for the small files) are checked either way.
- **A flaky test from the packing round.** `server.TestPackedSmallFiles`
  failed once in the full suite: with a 20 ms pack linger and slow writes
  under `-race`, packs held one or two blocks, and a pack of one is stored
  plainly, so the accounts held more objects than there were blocks. The
  committed code failed the same way in one run of three, so this work did
  not cause it. Its linger is now 500 ms, and runs store 66 to 144 objects
  for 1,695 blocks.
- **Mutants a test could not see.** Four deliberate bugs first survived:
  - The kept blocks were not written to the index. A restart adopts
    unindexed block files anyway, so the restart test could not tell. The
    test now checks the index itself.
  - A cached block started a background fetch. The fetch re-checks under
    the block's lock and stops, so nothing was fetched twice. The only
    visible effect is a cached block taking a fetch slot, and a test now
    holds that slot to show it.
  - Two survivors behave the same either way, so they cannot be caught:
    `Prefetch` after `Close` (the closed cache's context ends the fetch
    before any request) and a negative `PrefetchBlocks` (the arithmetic
    asks for nothing anyway). Both checks are kept for clarity.

## Checked

- New tests in `cache`, `redundancy`, `keylock`, `memory`, `crypto`,
  `vfs`, `server` and `e2e`. Those that run concurrently were repeated with
  `-race -count=10 -cpu=1,2,8`.
- 38 deliberate bugs, each run against a copy of the repository on a
  read-only mount: 36 caught by a test (not a build failure), 2 that
  behave the same either way (above).
- The full suites: `make check`, the `shares` service and the web app.
- A real run of the runtime image: a node over three S3 accounts on an
  in-memory S3 stand-in (gofakes3, scratch tooling) that answered each
  request after 50 ms, compared with an image of the commit before. With a
  cold cache, the 48 MiB file read in 849 ms before and 308 ms after, and
  the 150 small files in 9.15 s and 151 requests before, 1.10 s and 3
  requests after. Every file read back identical, and nothing was fetched
  ahead for nothing.

## Not done

- Upload bandwidth, throttling and per-account variance in the test
  providers; measurements against real cloud accounts.
- Small files stored before packing still cost one request each.
