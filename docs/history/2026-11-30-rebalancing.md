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
- **Automatic rebalancing**, a maintenance task every hour: between the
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
  and takes it back whole once the cap lifts.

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
