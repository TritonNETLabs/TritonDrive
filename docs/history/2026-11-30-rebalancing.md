# 2026-11-30 — Rebalancing, daily limits and daily traffic

ADR-0037. A pool's accounts have different free space, and it changes on
its own: owners keep their files in the same accounts, Drives grow, and
accounts are added. Data already written stays where it went, and every
block needs room in several accounts at once, so an account with far more
free space than the others holds room no new block can use. Providers also
cap a day's transfers -- Google Drive 750 GiB of uploads -- and refuse the
rest with what looks like ordinary rate limiting.

## What was built

- **Balance** (`redundancy/balance.go`). The target is every account left
  with the same free space, none holding more than one shard of every
  block; an account smaller than that level holds none of the pool's data.
  The estimate gives each profile's room now, after rebalancing every
  account and after automatic rebalancing between the ticked ones, the data
  each moves, and the UTC days that takes within the daily limits.
- **Rebalancing** (`redundancy/rebalance.go`) replaces the fill-ratio
  rebalance nothing called. It moves a shard at a time from the account
  furthest over its target to those under theirs, never rebuilding a shard
  it cannot read. A manual run takes over from an automatic one; either can
  be stopped. A manual run waiting for the next UTC day goes on at once
  when a limit changes.
- **Automatic rebalancing**, a maintenance task every hour, and at once
  when an account is ticked or its daily limits change: between the
  accounts ticked for it, when it would add at least 1 GiB of room, or 1%.
- **Daily limits and rests** (`redundancy/limits.go`). An account that
  moved its upload limit today takes no new shards until the next UTC day;
  one that refuses uploads for rate rests for 30 seconds, doubling to an
  hour. A block with nowhere else to go is stored without that shard and
  repaired when the rest ends (`WakeRested`, every minute). An account past
  its download limit is read last. Rebalancing stops at 90% of a limit, an
  automatic run once its own moves reach 25%.
- **A reserve** for the owner: the larger of 1 GiB and 2% of the account.
- **Daily traffic** (`observability/daily.go`, `server/traffic.go`): each
  account's bytes up and down per UTC day, the part that was upkeep
  (`backend.WithUpkeep`: repair, scrub, drain, rebalancing, compaction,
  snapshots, speed tests), requests, refusals and transfer speed, saved to
  the system database every minute (schema 8).
- **The API**: `PATCH /api/accounts/{name}` takes `daily_upload`,
  `daily_download` and `auto_rebalance` as well as `quota`, applying the
  limits without reopening the pool; `GET /api/accounts/{name}/traffic`;
  `POST` and `DELETE /api/pool/rebalance`; the pool's `space`.
- **The web app**: the Pool page's Space card (data, room, what
  rebalancing adds and moves, a run's progress, each account's space and
  today's traffic, the ticks for automatic rebalancing); the Accounts
  page's *Limits* dialog, today's traffic on each card, and *Traffic
  history* by day.
- **The bench**: `TestSmokeDailyUploadCap` caps a Drive account in
  cloudsim, as Google does, and checks TritonDrive rests it, keeps writing,
  and takes it back whole once the cap lifts. End-to-end tests for the
  rest followed the same day (below).

## Decisions

The user chose: rebalancing both by hand and automatically between ticked
accounts; the most room rather than even fullness; the reserve; budgets of
90% and 25% of the limits, none for accounts without one; and, for a block
whose only failure domains rest, storing it without that shard rather than
holding it in the local cache.

Google documents 750 GB of uploads a day; rclone, which meets the limit
often, measures it as 750 GiB, the 1024s Google's storage quotas count in,
and downloads as stopping at about 10 TiB, which Google does not publish.
Google does not say when its day starts: TritonDrive counts UTC days, and
an account still refusing after midnight rests on its refusals.

## End to end

The bench then got the rest of it (`test/e2e/README.md`):

- **Smoke**: `TestSmokeDailyUploadLimit`, a Drive account given a limit in
  TritonDrive, and `TestSmokeTrafficMatchesTheClouds`, each account's
  count of a day's traffic against cloudsim's, across a restart.
- **A pool suite** (`run.sh pool`, `topologies/pool.yaml`): four Drive
  accounts of 4 GiB that fill up, and a spare of 12 GiB the bench keeps out
  of the pool (`spare: true`). `TestPoolRebalanceAfterAddingAnAccount`,
  `TestPoolRebalanceAfterAnAccountGrows`,
  `TestPoolRebalancePausesAtDailyLimits` and `TestPoolAutoRebalance`, each
  checking the moves in cloudsim's stored bytes and reading every file
  back cold.

Building and running them changed TritonDrive:

- **Ticking an account checks automatic rebalancing at once**, and so
  does changing an account's daily limits, instead of within the hour (the
  user's choice, over a setting only the bench would use).
- **Refresh shows the pool a new size at once.** It saved the account's
  size but the pool kept its own view until its next usage refresh, up to
  five minutes on.
- **A day's budget that ended part way through a shard ended the run
  stuck** instead of pausing for the next day: a destination with less than
  a shard of budget left still counted as one, and the run tried every
  shard against it.
- **Runs ended stuck at 98.5 to 99.8% of the move.** An account set to
  hold a shard of every block needed the last few blocks it lacked, and
  those were held only by accounts already at their target, while those
  over theirs held only blocks it had. Four changes: an account is set to
  hold a shard of at most 99% of the blocks; when nothing over its target
  can move, an account within half a shard of its target gives one up and
  takes another from one over; every move must narrow the spread, so runs
  cannot go round in circles; and a run, and the estimate, count an
  account within a shard of its target as there. Unit tests at a small
  scale found every run of five placements ending stuck before, and
  balanced after (`TestRebalanceFinishesTheLastBlocks`).

Last runs: pool 4 of 4 in 4 min 16 s, the room after each run within
0.02% of its estimate (10,229.9 MiB against 10,229.6; 15,293 against
15,296) and nothing left to gain; smoke 14 of 14; browsing 27 of 27,
every figure within the baseline's noise; `make check`, the web app's
130 tests and its build.

## The last shard

Later that day `TestPoolRebalanceAfterAddingAnAccount` ended `stuck` in 2
of 8 runs, each having moved 506 of the estimate's 506.85 shards.
Writes go in parallel, so where blocks land varies from run to run.

**The cause.** At the bench's shape -- 512 blocks on four accounts, a
large one added -- 26 of 200 placements ended stuck at a small scale, and
3 copies did too; 2 of 200 when an account grew. Every one in the same
state:

- one old account 1.72 shards over its target, the other three 0.28
  under, and the new account 0.88 under;
- the six blocks the new account still lacked held only by the three a
  little under their target.

The account over its target held only blocks the new one had. A shard
passed through one of the others would have finished the run: the account
over its target gives it one, and it gives the new account a block it
lacks. But the destination of the first move was less than half a shard
short, and moving first from the other side widened the spread.

**The fix.** When nothing over its target can move, the half-shard
threshold now drops for destinations too, as it did for sources. A
backend less than half a shard under its target may take a shard, still
only by a move that narrows the spread. Across the same five layouts, 0 of
1,000 placements end stuck, moving at most 5 shards more than the
estimate. `TestRebalanceRelaysTheLastShard` runs 25 placements at the
bench's shape. Without the fix it fails at the eighth, stuck after 506
moves of an estimated 506.9 shards. The pool scenarios also log each
account's figures before a run, and again when one does not end balanced.

With the fix, the full pool suite passed 4 of 4 twice, and the first
scenario alone passed every run after the fix was in. Several of those
runs moved 1,016.1 MiB rather than the usual 1,014.1. That is one more
shard, as two moves pass one through an account near its target, and the
room still came within 0.003% of its estimate.
