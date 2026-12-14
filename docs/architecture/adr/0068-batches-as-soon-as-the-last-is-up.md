# ADR-0068: Batches as soon as the last is up

**Status:** Accepted — 2026-12-15. Amends ADR-0067: a save's batch is cut
as soon as the batch before it is up, at most ten a second, and less
often while accounts refuse uploads for sending too fast -- not at most
one a second.

## Context

ADR-0067 made a save wait for the batch of changes cut after it, and cut
batches at most once a second, so that saves made together would share
one. The journal already sends one batch at a time: a cut waits until the
batch before it is in the accounts.

For a program saving files one at a time, nothing shares that second: it
is pure waiting. In the server's test, 40 files of 20 KiB saved one after
another, to accounts answering in 50 ms, took 39 seconds, against 0.8
with faster saves. Each save cost a second, where its two round trips --
its data, then its batch -- take about a tenth of that.

Faster batches cost requests. A provider that gets too many refuses them
for rate; after the driver's retries, the account rests for 30 seconds or
more (ADR-0041), and in a pool with no spare account, saves stop. Google
publishes per-minute quotas, not a per-second write rate; the limits that
bite are not published.

## Decision

**A save's batch is cut as soon as the batch before it is in the
accounts.** Saves made while a batch goes up share the next one: grouping
comes from the round trip, not a timer.

- **At most ten a second** (`JournalOptions.Gap`, 100 ms): it bounds the
  batches when the accounts answer at once, as on a local network.
- **Less often while accounts refuse uploads for rate.** The server counts
  every upload an account refused for rate, retried ones included
  (`Metrics.UploadRefusals`). A cut that finds new refusals waits a
  second before the next, doubling at each cut that finds more, up to
  five. After ten seconds with none, the wait halves at each cut, back to
  100 ms.
  - Refusals from any upload count: a snapshot's, a copy's, a move's. The
    batches add to whatever the accounts are taking.
  - Ten seconds, not a minute: the pool's snapshot, every 15 minutes, can
    make a burst of refusals, and saves should not pay for it for a
    minute.
- **Visible.** The pool page says when changes are slowed, to what, and
  why; `journal_gap_seconds` gives the least time between batches now.
  The gap comes down only at cuts, so a pool that has stopped saving
  reports it back at 100 ms once ten quiet seconds and the gap have
  passed: its next save's cut goes at once.

## Consequences

- A save costs its round trips: its data, then its batch. 40 files one
  after another, 50 ms a request: 5.9 seconds, against 39.
- Under constant saving, up to ten batches a second, each to its copies:
  864,000 a day per copy at most, against 86,400. Most providers don't
  charge per request; Amazon S3 does, about $4 a day per copy at that
  rate. A volume that saves all day should have faster saves.
- While an account refuses, saves wait up to five seconds more, and get
  quicker again ten seconds after the refusals stop.
- An account that refuses for long enough still rests, as before. Keep
  one account more than the strongest protection needs.

## Alternatives

- **A fixed gap of a second** (ADR-0067): a second a save for programs
  that save one file at a time.
- **No floor:** on a local network, hundreds of batches a second under
  constant saving.
- **Per-provider rates:** the limits that matter are not published, and
  they change.
- **Holding the wait for a minute after a refusal**, as first planned: the
  server's test showed a pool's first snapshot slowing every save to two
  seconds for that minute.

## Tests

`stack`: `TestPaceBacksOff` (the rule: a second, doubling, five at most,
held, then halving to the floor; idle after quiet seconds, not slowed), `TestRunJournalBacksOff` (a refusal
slows the next cut, and the status says so), `TestRunJournalCutsForSaves`.

`server`: `TestSavesEaseOffForBusyAccounts` (four accounts taking six
requests a second: every save succeeds, the pool says it is slowed, and
saves speed up again), `TestSmallFilesOverASlowProvider` (40 files one
after another, under 25 seconds). `observability.TestBackendMeasured`
counts refused uploads, not refused downloads;
`server.TestPerformanceAndPoolMetrics` scrapes the gap. The web app's
`ChangesLine` test.
