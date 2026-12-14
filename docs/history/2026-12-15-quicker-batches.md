# 2026-12-15: Batches as soon as the last is up

ADR-0068. Follows the same day's saves (ADR-0067).

## Why

With saves waiting for the accounts, the journal cut a batch at most once a
second. A program saving files one at a time waited that second for each:
40 small files to accounts 50 ms away took 39 seconds, against 0.8 with
faster saves. The save's own round trips take about a tenth of that.

## What changed

- **The journal cuts as soon as the batch before is up.** One batch still
  goes at a time; saves made while it goes share the next. At most ten a
  second (`JournalOptions.Gap`, 100 ms).
- **It eases off when accounts push back.** The server's metrics count
  every upload an account refused for rate, retries included
  (`Metrics.UploadRefusals`, passed as `JournalOptions.Refusals`). A cut
  that finds new refusals waits a second before the next, doubling at each
  such cut to five. After ten quiet seconds each cut halves it, back to
  100 ms.
- **Visible.** The pool's `changes.slowed_to`, shown on the pool page
  (*Recent changes: sent every 2 s for now, because an account said
  TritonDrive was sending too fast. Saves wait longer*), and the metric
  `journal_gap_seconds`.

The plan said a quiet minute before speeding up again. The server's test
showed why not: a pool's first snapshot, a burst of uploads, made accounts
taking six requests a second refuse some, and every save after it would
have taken two seconds for that minute. Ten seconds keeps the slowdown
short; a cut that finds new refusals raises the gap again at once.

Google publishes per-minute quotas (325,000 units a minute per user per
project; an edit costs 50) and 750 GB a day of uploads, but no rate per
second. So the journal reacts to refusals rather than to fixed numbers.

## Cost

Under constant saving, up to ten batches a second to each copy: 864,000 a
day per copy at most, against 86,400. Amazon S3 charges per request: about
$4 a day per copy at that rate. The operations guide says to give a volume
that saves all day faster saves.

## Checked

- `stack.TestPaceBacksOff`: the rule, step by step: a second, doubling,
  five at most, held while refusals come, halving after ten quiet seconds
  to the floor, and raised again by a new refusal. A pool that stopped
  saving is not reported slowed once ten quiet seconds and the gap have
  passed, since its next cut goes at once.
- `stack.TestRunJournalBacksOff`: a running journal, a refusal between two
  saves: the status says slowed, and the next cut comes a second later.
- `server.TestSavesEaseOffForBusyAccounts`: four memory accounts taking
  six requests a second. Twelve saves one after another, run four times:
  all succeed; the pool said it was slowed; saves took 2 s while slowed,
  then 1, 0.5, 0.25 and 0.12 as it eased back.
- `server.TestSmallFilesOverASlowProvider`: 40 files saved one after
  another, waiting for the accounts: 5.9 s, against 39.1 s. It fails above
  25 s.
- `observability.TestBackendMeasured`: refused uploads are counted, a
  refused download is not. `server.TestPerformanceAndPoolMetrics` scrapes
  `journal_gap_seconds` at 0.1.
- Web: `ChangesLine` says when changes are slowed. The type check and 258
  tests pass.
- gofmt and vet are clean; every Go package passes with the race detector
  (43). After the last two changes (an idle pool not reported slowed, the
  metric scraped), the stack package and the server's journal, metrics
  and saves tests again.

## Left for the bench

Scenarios that copy one file at a time get back most of what ADR-0067
cost them: about two round trips a file rather than a second.
`TestLossThrottlingStorm` now also checks, without saying so, that saves
ease off while accounts refuse.

## Next

Uploads in parallel, then bigger blocks. A small file's data inside its
batch would save one of a save's two round trips.
