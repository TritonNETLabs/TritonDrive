# ADR-0008: A self-describing pool format

**Status:** Accepted — 2026-11-26. Supersedes the object naming in
ADR-0005. Amended by ADR-0066: a pool also holds batches of changes,
`td/<pool>/j/<epoch>/<number>`, and a snapshot a part named `journal`
saying which follow it.

## Context

TritonDrive is a NAS whose disks are cloud accounts. Two failure modes of the
first Layer 1 design were unacceptable for that role:

1. **Shared accounts.** Shards were named `<block>.<shard>` with no pool
   prefix, and the sweeper deleted any such name its own placement database did
   not reference. Two pools in one bucket or Drive folder — a test pool next to
   a real one — would delete each other's data.
2. **Losing the machine lost the pool.** The placement database lived only on
   local disk. With the NAS hardware gone, every byte was still in the cloud
   and none of it could be found. A NAS pool must be importable on new
   hardware, as `zpool import` does.

## Decision

Every object a pool writes lives under `td/<pool-id>/`, with a random 16-hex
pool id. Within it:

- **Shards** are named `b/<block>_<gen>_<scheme>_<k>_<m>_<size>_<idx>`. The
  name records everything needed to decode the block, so placements can be
  rebuilt from a listing of the providers. `<gen>` changes when a block is
  re-encoded, so different encodings never share a name.
- **The superblock** `sb` is a small, self-checksummed JSON document on every
  backend: pool id and name, generation, backends (never credentials),
  profiles, and the latest metadata snapshot. Writes need a majority; readers
  take the newest valid copy.
- **Metadata snapshots** `m/<gen>/<part>/<chunk>` hold the placement database
  and any Layer 3 attachments, gzip-compressed, checksummed per chunk, and
  replicated to every backend.

Import = discover the pool, restore the latest snapshot, then scan the shard
listings for blocks written since, verifying each by reconstructing it and
checking its id, and classifying every stored shard by re-encoding the
verified block. The scan alone can recover a pool that never took a snapshot.

## Consequences

- The sweeper lists only `td/<pool>/b/` and deletes only names it can parse.
  Pools can share accounts safely.
- Shard names are long (~120 characters). Every supported provider accepts
  that; Google Drive treats `/` as an ordinary character and the driver maps
  names to file ids.
- Replicating snapshots to every backend costs N copies of the placement
  database (compressed). It is small next to the data — roughly 0.01% — and
  the interval and retention are configurable.
- Placement data is visible to providers in the snapshot. It reveals what
  object names and sizes already reveal (block ids, sizes, shard grouping) and
  nothing from the namespace. Layer 3 attachments must be encrypted by Layer 2
  before hand-over.
- Format changes from here on need a format version bump; the superblock
  carries it, and readers refuse formats newer than they understand.
