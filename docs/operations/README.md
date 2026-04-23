# Operations

Mostly to be written alongside the daemon. Layer 1 procedures that already
exist in code are summarised first; `docs/architecture/layer1.md` has the
detail.

## Layer 1 procedures

- **Create a pool**: `stack.Create`. Writes a superblock to every backend;
  needs a majority reachable.
- **Move to new hardware, or recover from a lost machine**: `stack.Import`
  with only the backend credentials. It finds the pool, restores the latest
  metadata snapshot, and scans for blocks written since. Name the pool id if
  the accounts hold more than one pool.
- **Retire an account**: set `drain = true`, let maintenance (or `Drain`)
  move its shards until `Status` shows 0 shards on it, then remove it from
  configuration. Redundancy never drops meanwhile.
- **Add an account**: add it to configuration; new data uses it at once.
  `Rebalance` spreads existing data onto it (backends need a known capacity:
  a provider report or a quota).
- **Change a volume's durability**: Layer 3 calls `Migrate` per block.
- **Watch**: `Status`: degraded blocks, per-account usage and health, free
  space per profile, last scrub results, repair queue depth, `LostDirty`.

## Layer 2 procedures

- **Keep the KEK off the machine.** Recovery after losing the machine needs
  the backend credentials *and* the KEK (a key file, or access to the KMS
  key). Without the KEK the pool's data is unreadable by design.
- **Rotate the KEK**: add the new KEK as current and keep the old one in
  `previous_keks`; Layer 3 re-wraps every file key (`Engine.Rewrap`, a
  metadata-only change); then remove the old KEK. No stored block is
  rewritten.
- **Revoke cached keys**: `Engine.ForgetKeys` empties the in-memory data-key
  cache, for example after removing a KEK.
- **Watch**: `Engine.Stats` -- `RangeFallbacks` (range reads that failed
  authentication and were re-read verified: a provider returning bad data)
  and `AuthFailures` (should always be zero: an incident).

## Planned contents

- Deployment topology and sizing
- Backend onboarding, credential rotation, failure-domain planning
- Durability reporting: reading shard health and repair queue depth
- Scrub scheduling and interpreting results
- Backup and restore of the metadata store (losing it loses the namespace)
  (Layer 1's `placements.db` is already snapshotted into the pool and can be
  rebuilt from the providers; see ADR-0008)
- Watching `LostDirty` in cache stats: any non-zero value means an
  acknowledged write-back block was lost and is an incident
- Capacity planning for the local cache
