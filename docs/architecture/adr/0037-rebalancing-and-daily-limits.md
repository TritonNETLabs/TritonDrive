# ADR-0037: Rebalancing, daily limits and daily traffic

**Status:** Accepted — 2026-11-30. Replaces the fill-ratio rebalance of
`docs/architecture/layer1.md` (R10), which nothing called. Amended by
ADR-0065: a stripe with no other failure domain is no longer stored without
a resting account's shard; the write fails, saying which account rests.

## Context

A pool is built from accounts whose free space differs and changes on its
own: a 15 GB Google Drive, a 2 TB one, an S3 bucket with no limit, and
owners who keep their own files in the same accounts. Placement weighs new
shards by free space, but data already placed stays where it went, and
every stripe needs room in n failure domains at once. When one account has
much more free space than the others, the part of it no stripe can use is
lost room: after adding an account, after an owner deletes their files, or
after an account grows.

Providers also limit how much an account may move in a day. Google Drive
takes 750 GiB of uploads a day and refuses the rest with a 403 that looks
like ordinary rate limiting, without saying when it lifts; downloads stop
at about 10 TiB, a limit it does not publish. Uploads the owner makes
elsewhere count too. Before this, a capped account was retried like a
rate-limited one: four tries, then 30 seconds out, then tried again, all
day. In a pool exactly as wide as its stripes no write could complete.

Nothing recorded how much each account moved per day.

## Decision

**Rebalancing evens free space.** Its target is every account left with
the same free space -- an account smaller than that holds none of the
pool's data -- and no account holding more than one shard of every block.
That is what lets the most new stripes find room; even fullness is not.
An account is set to hold a shard of at most 99% of the blocks: to hold
every one it would need the last few blocks it lacks, and those may be
held only by accounts that should keep theirs. `redundancy.Balance`
computes the targets, the room each profile would have, the data to move
and how many UTC days it takes within the daily limits. A run moves a
shard at a time, from the account furthest over its target to the one
furthest under it whose failure domain the block does not use, with the
primitive Drain uses. It never rebuilds a shard it cannot read from the
others: that costs several downloads for one. Every move narrows the
spread -- the source's excess and the destination's lack come to more
than the shard -- so a run cannot go round in circles. When nothing over
its target can move, the half-shard thresholds drop: an account within
half a shard of its target may give one up, and one less than half a shard
under it may take one. The account over its target can then pass a shard
through one a little under its target, which gives the account that lacks
blocks one of them: near the end those blocks may be held only by accounts
near their target. A run ends balanced with every
account within a shard of its target, and the estimate then has nothing
to move.

- **Rebalance now**, from the Pool page, moves between all accounts.
- **Automatic rebalancing** moves only between accounts ticked for it. It
  checks as soon as an account is ticked or an account's daily limits
  change, and every hour, and runs when it would add at least 1 GiB of
  room, or 1% of the room there is if more. A manual run takes over from
  it.

**An account's daily limits are a setting** (Google Drive's by default;
none for others), and the daemon counts each account's traffic per UTC day.

- When today's uploads reach the limit, the account **rests** until the
  next UTC day: placement leaves it out. A stripe with no other failure
  domain to go to is stored without that shard, never below the shards
  needed to read it, and repaired when the rest ends. The other choice, to
  hold the data in the local cache, keeps a single copy on one disk and
  stalls writes once the cache fills.
- An account that refuses uploads for rate after the retries rests too:
  30 seconds, doubling with each refusal in a row up to an hour. This is
  how a limit TritonDrive did not count -- the owner's own uploads --
  shows.
- An account past its download limit is read last.
- Rebalancing stops at 90% of a limit, keeping the rest for files;
  automatic rebalancing also stops once its own moves reach 25%. A manual
  run pauses until the next UTC day, or until a limit changes.

**Traffic is counted per account and UTC day**: bytes up and down, the part
that was upkeep (repair, scrub, drain, rebalancing, compaction, snapshots,
speed tests; `backend.WithUpkeep`), requests, refusals, and the transfer
speed of data requests. The counts are saved to the system database every
minute and kept with the account.

**A reserve stays free for the owner**: the larger of 1 GiB and 2% of an
account the provider reports the size of.

## Consequences

- The Pool page's Space card shows the data, the room for more, what
  rebalancing would add and move, a run's progress, and each account's
  space and today's traffic. The Accounts page sets the daily limits and
  shows an account's traffic by day.
- The room the pool reports is smaller by the reserves.
- Refreshing an account shows the pool its new size at once, rather than
  at the next usage refresh, up to five minutes on: an owner who bought
  storage sees what rebalancing would add.
- Days are UTC days. Google does not say when its day starts; an account
  refused past midnight rests on refusals instead.
- Upkeep traffic is counted against the same limits as files, so a large
  repair can rest an account.
- **Tests.** `redundancy.TestRebalanceFillsANewBackend`,
  `TestRebalanceAfterTheOwnerFreesSpace`, `TestRebalanceStopsAtDailyLimits`,
  `TestAutoRebalanceMovesOnlyBetweenTickedBackends`,
  `TestManualRebalanceTakesOver`, `TestPausedRebalanceGoesOnWhenALimitRises`,
  `TestRebalanceStopsWithLessThanAShardLeft`, `TestRebalanceFinishesTheLastBlocks`,
  `TestRebalanceRelaysTheLastShard`,
  `TestTickingABackendAsksForACheck`,
  `TestDailyUploadLimitRestsABackend`, `TestRefusedUploadsRestABackend`,
  `TestDownloadLimitReadsOthersFirst`, `TestReserveKeepsRoomForTheOwner`,
  `TestLevel`; `observability.TestDailyCountsByUTCDay`,
  `TestDailyFlushAndLoad`, `TestBackendCountsUpkeepApart`; the system
  store's `Traffic` conformance test and
  `sqlitesystem.TestDailyLimitsFromSchemaSeven`;
  `server.TestAccountLimitsApplyAtOnce`, `TestTrafficByDay`,
  `TestRebalanceJob`, `TestRefreshShowsThePoolANewSize`; the API's
  `TestNASWorkflow`; the web app's `space.test.tsx`. End to end, against
  cloudsim's Drive accounts (`test/e2e/README.md`): the smoke suite's
  `TestSmokeDailyUploadCap` -- a Drive account capped as Google caps it
  rested, writes went on, and it took data again 30 s after the cap
  lifted -- `TestSmokeDailyUploadLimit` and
  `TestSmokeTrafficMatchesTheClouds`; and the pool suite's
  `TestPoolRebalanceAfterAddingAnAccount`,
  `TestPoolRebalanceAfterAnAccountGrows`,
  `TestPoolRebalancePausesAtDailyLimits` and `TestPoolAutoRebalance`.
