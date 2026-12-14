# Layer 1 — the storage pool: requirements and design

Layer 1 is TritonDrive's equivalent of a NAS storage pool. Cloud accounts play
the part of disks; redundancy profiles play the part of RAID levels; the local
cache plays the part of an SSD cache. Everything above — encryption (L2),
volumes, directories and files (L3), protocols and UI (L3b, L4) — stores its
data as blocks in this pool.

This document is the specification Layer 1 is built and tested against.
Decisions with lasting consequences are also recorded as ADRs (0003–0009).

## Requirements

| # | Requirement | NAS equivalent |
| --- | --- | --- |
| R1 | Store and return immutable, content-addressed blocks through one `BlockStore` interface; reject malformed input; whole-block reads are verified. | Block device |
| R2 | Named durability profiles: N-way replication or Reed-Solomon k+m, with a write quorum. | RAID level |
| R3 | Spread each block's shards over distinct failure domains, at account or provider granularity. | Disks in separate enclosures |
| R4 | Heal: rebuild lost or corrupt shards on read, by a repair queue, and by scrubbing; reclaim orphaned shards. | Resilver, scrub |
| R5 | Local cache of ciphertext: verified whole-block hits, range hits read straight from disk (ADR-0018), a reader's first miss fetching only its range (ADR-0034), scan-resistant eviction, write-through or journalled write-back, blocks a sync stores waiting a few seconds so those replaced never go up (ADR-0035); blocks fetched ahead of readers -- a pack's other pieces, read once for misses in parallel (ADR-0034), the next blocks of a file read in order (ADR-0023). | SSD cache, prefetch, ZIL |
| R6 | A pool has an identity. Its objects live under its own prefix; nothing outside that prefix is ever touched, so pools can share a bucket or account. | Pool GUID |
| R7 | A pool can be imported on new hardware from the cloud alone, with nothing but backend credentials. | `zpool import` |
| R8 | Capacity: report per-account and per-profile free space; honour provider limits and operator quotas; place data by free space; fail a write with "no space" rather than degrade when the pool is full. | `df`, pool usage |
| R9 | Ride out transient provider errors and throttling by retrying with backoff before treating a shard as failed. | Disk timeouts and retries |
| R10 | Pool management: drain an account before removing it without losing redundancy; rebalance after adding one; move a block to another profile. | Remove/replace disk, expand, change RAID level |
| R11 | Instant pool status from the placement database: per-account usage, health, degraded block count — no scrub needed. | `zpool status` |
| R12 | Scrubs that respect cloud costs: a light mode that checks existence without downloading, a deep mode that verifies content, both rate-limited, parallel and resumable. | Scheduled scrub |
| R13 | One maintenance runner that schedules repair, scrubs, snapshots, sweeping, usage refresh and draining. | NAS background tasks |
| R14 | Documented contracts Layer 3 must honour: block lifetime and reference counting, metadata snapshots alongside Layer 1's. | Filesystem on top of the pool |
| R15 | **Small blocks packed together** (ADR-0022): blocks under 1 MiB are acknowledged once journalled on local disk and stored side by side, about 4 MiB to a stored object, each still addressed by its own id; deleted pieces' space is given back by compaction; metadata snapshots wait for waiting blocks. | Small-file packing, SLOG |

All requirements R1–R15 are implemented. Out of scope for Layer 1: real
provider drivers (Google Drive, OneDrive, S3 — each is one package passing
`backendtest`), reading the HCL config file (`internal/config`), exporting
metrics (`internal/observability`).

A driver whose provider replaces a credential on its own -- OneDrive's
refresh token, new at each use -- hands the new one to
`backend.Config.SaveSettings`. Its owner keeps it only where it still holds
the old one, so a driver opened with older settings never overwrites newer
ones (ADR-0053).

## Object namespace (pool format 1)

Every object Layer 1 writes lives under `td/<pool-id>/`:

```
td/<pool>/sb                                              superblock, on every backend
td/<pool>/b/<block>_<gen>_<scheme>_<k>_<m>_<size>_<idx>   one shard
td/<pool>/m/<snapshot-gen>/<part>/<chunk>                 metadata snapshot chunk
td/<pool>/j/<epoch>/<number>                              a batch of changes (ADR-0066)
```

- `<pool>` is a random 16-hex-digit id, fixed when the pool is created.
- Shard names are **self-describing**: block id, encoding generation, scheme,
  data and parity counts, block size and shard index. From a listing alone the
  placement of every block can be rebuilt (R7).
- `<gen>` increases when a block is re-encoded (profile migration). Old and new
  shards never share a name, so a crash mid-migration cannot overwrite a shard
  the current placement still depends on.
- The sweeper only ever lists `td/<pool>/b/` and only deletes names it can
  parse (R6).

## Placement database

`placements.db` (SQLite, WAL, full fsync) holds, per block: size, profile,
scheme, k, m, shard size, generation; per shard: backend, object name,
SHA-256, missing flag; and a `meta` table (pool id, pool name, scrub cursors,
last scrub results). It is Layer 1's own database (ADR-0005).

Since schema 2 it also holds **packs** (ADR-0022): a pack is a placement
marked as one, with its live pieces counted on it and the time it was
retired, if it has been; `pieces` maps each small block's id to (pack,
offset, size). `PlacementStore.Locate` finds either kind in one read
transaction. `ListVisible` -- what `ListBlocks` and Layer 3's reconcile see
-- lists plain blocks and pieces, never packs; `List`, which scrubs and
repairs walk, lists plain blocks and packs, never pieces. Every driver
passes `placementtest`, pack cases included.

## Packs of small blocks (R15)

A pack is an ordinary block to everything below the placement record --
encoded under its profile, scrubbed, repaired, drained, swept -- whose bytes
are small blocks side by side. Each keeps its own id, so Layers 2 and 3,
their files and their snapshots never learn it moved. The pieces are Layer
2's ciphertext, each under its file's own key and salt; packing and
compaction copy ciphertext and never need a key, and providers see one
object of about 4 MiB instead of one per small file.

- **Writing.** With packing on, the cache acknowledges a block under 1 MiB
  once it is fsync'd and journalled, like a write-back block, then uploads
  its profile's small blocks together (`blockstore.Packer.PutPacked`) when
  4 MiB have gathered, when the oldest has waited 5 s, or when `Flush` asks.
  `PutPacked` stores the pack, then saves its placement and the pieces in
  one transaction; a block already stored is skipped, a single one stored on
  its own. A pack that fails is retried with backoff; its blocks stay
  journalled and readable meanwhile, and survive restarts.
- **Reading.** A piece is a range read of its pack. A whole piece is
  verified against its id; one that fails is taken from the whole pack,
  which is verified and repaired like any block. When the cache misses a
  second piece of one pack within 30 s, the whole pack is read instead and
  its other live pieces go into the cache (ADR-0023, below).
- **Deleting.** Deleting a piece removes its record. A pack with no pieces
  left is retired, not deleted: reads already under way finish, and the
  newest metadata snapshot keeps pointing at something real.
- **Compaction** (maintenance, hourly) rewrites packs whose live pieces fill
  less than half of them: the live ciphertext goes into new packs of the
  same profile, and the pieces move there in one transaction per new pack.
  A piece deleted meanwhile stays deleted. Retired packs are purged once
  their grace -- the same as released blocks', at least three snapshot
  intervals (ADR-0013) -- has passed.
- **Snapshots** flush the cache first, waiting up to two minutes, so the
  placement copy has every block the attachments name; one that cannot is
  not taken, and the previous one stands. Batches of changes do the same
  for the blocks waiting when they are cut (ADR-0066).
- **Import** restores pieces with the placement snapshot. Packs are
  described only there; a pack written after the snapshot is found by the
  scan as an ordinary block that Layer 3 does not know, and reconciled away
  with the files written after the snapshot.

## Fetching ahead (R5, ADR-0023)

Two optional interfaces let the cache have blocks before they are asked
for. Both bring whole blocks, verified, into the probation segment as clean
entries marked *ahead* until first read; `Stats` counts `Prefetched`,
`Kept`, `AheadUsed`, `AheadUnused` (evicted unread) and `PrefetchSkipped`.

- **`blockstore.NeighbourReader`** (redundancy). On a miss the cache calls
  `GetWithNeighbours`. A piece of a pack is read alone the first time; a
  second piece of the same pack within `NeighbourWindow` (30 s; negative
  turns it off) reads the whole pack, verified and repaired like any read,
  and returns the pack's other live pieces too. The cache keeps them,
  taking each one's lock with `TryLock` and skipping any that another
  operation holds, so a read never waits on its neighbours.
  `Stats.PacksReadWhole` counts these reads.
- **`blockstore.Prefetcher`** (cache, forwarded by `stack.Stack` and the
  server's pool). `Prefetch(ctx, ids)` fetches each id not cached and not
  being fetched in the background, at most `PrefetchLimit` (16) at once
  across the cache; ids over the limit are skipped, not queued. A read of a
  block being fetched waits on its lock for that fetch. The fetch ends when
  `ctx` does or the cache closes. Layer 2 calls it for files read in order
  (layer2.md, L2-R6).

## Superblock and metadata snapshots (R7)

The superblock is a small JSON document written to **every** backend: format
version, pool id and name, a generation counter, the backend list (name,
provider, domain — never credentials), the profiles, and a reference to the
latest metadata snapshot. It carries its own SHA-256. A write must reach a
majority of backends; a reader takes the highest valid generation it can find.

A metadata snapshot is a consistent copy of `placements.db` (SQLite
`VACUUM INTO`) plus any attachments Layer 3 hands over (its own database). Each
part is split into 8 MiB chunks, gzip-compressed, checksummed, and replicated
to every backend. Snapshots are taken on a schedule and on demand; the last two
are kept. Attachments are captured **before** the placement database, so a
Layer 3 snapshot never refers to a block the placement snapshot lacks.

The placement data contains block ids, sizes and backend names — what the
providers can already see from object names and sizes — and nothing from the
namespace. Layer 3 attachments must be encrypted by Layer 2 before hand-over.

**Import** on new hardware: discover pools by listing `td/`, read the newest
superblock, restore the snapshot, then **scan** every backend's shard listing
for blocks written after the snapshot and rebuild their placements from the
self-describing names. Backends that cannot be listed are reported and
skipped; shards on them are recorded missing and repaired elsewhere. A block found only by the scan is verified by
reconstructing it and checking its id; the expected shards are re-encoded from
the verified block, so every stored shard is classified good or bad exactly.
The scan can also run alone (no snapshot), which downloads the whole pool.

### Changes between snapshots (ADR-0066)

Between snapshots, `Stack.RunJournal` sends the changes to the placements
and to Layer 3's databases as they are made. `sqlitedb.Watched` names a
database before it is opened; SQLite's pre-update hook then records the
keys of the rows each write touches. Every 5 seconds -- or at once when a
save waits, but no sooner than the gap after the last cut -- if something
changed and no batch waits to go up, a cycle:

1. cuts Layer 3's changes: the touched rows as they are now, or their
   deletion;
2. uploads every block still waiting in the cache, packs included
   (`Cache.Settle`);
3. cuts the placements' changes;
4. seals the batch through Layer 2 and queues it, numbered.

A batch goes whole to one more failure domain than the strongest profile
in use survives losing (`Store.PutRecord`, `SetRecordProfiles`), and the
queue's head is retried until every copy is stored. While the journal
runs, `storeAs` refuses a block when fewer domains take uploads than a
batch needs.

Each start of the journal is a new **epoch**; it asks for a snapshot at
once, and its batches go up only once one is committed. A snapshot taken
with `SnapshotWith` holds the cuts while it copies, and adds a part named
`journal` giving its epoch and the first batch after it. Once the
superblock names it, older batches and other epochs are deleted
(`Vault.PruneJournal`).

**Import** reads that part, lists the epoch's batches, and opens them in
order from the first after the snapshot, stopping at the first missing or
unreadable one. It applies them to the placements before the scan, and
`ImportReport.ApplyJournal` applies them to each of Layer 3's parts before
Layer 3 installs it. `ImportReport.Journal` says how many, up to when, and
why it stopped. A journal that can't be read never fails an import.

### Saves (ADR-0067)

`Stack.Saving(ids)` (`blockstore.Saver`) is how Layer 3 waits for a save.
Called once the save's records are written, it takes a **ticket**: the
number of the next cut, which it asks for at once. Its wait uploads the
blocks named (`Cache.Settle`, packs included), then returns once that
cut's batch and every batch before it are in the accounts, or the epoch's
first snapshot holds them. A cut that finds nothing changed ends at once.
Each queued batch remembers the cut it ends (`cutEnd`); the head's upload
and a snapshot's commit move `saved` on. A restart drops them: its
waiters wait for the next epoch's first snapshot. If the journal stops, a
save waits for the next one, when `Config.Journal` says one will run;
closing the stack ends the wait with `ErrClosed`. Without a journal a save
waits for its blocks alone.

**The gap** (ADR-0068). Since one batch goes up at a time, a save's cut
comes as soon as the batch before it is up, and saves made meanwhile share
it. `JournalOptions.Gap` (100 ms) is the least time between cuts. While
accounts refuse uploads for rate -- `JournalOptions.Refusals`, a count the
server's metrics keep of refused upload attempts, retries included -- each
cut that finds new refusals raises the gap: to a second, then doubling, to
five. After ten seconds with none, each cut halves it, back to `Gap`.
`JournalStatus` gives the gap now and whether it is raised (`Slowed`); a
journal idle for ten quiet seconds and the gap is not slowed, since its
next cut goes at once.

## Capacity (R8)

Per backend, Layer 1 tracks the bytes of its own shards (from the placement
database at start-up, then live). Available space is the smaller of:

- the provider's free space, when the driver can report it (optional
  `backend.UsageReporter`), corrected for what Layer 1 wrote since the last
  refresh;
- the operator's `quota` for that backend, minus Layer 1's own usage.

The provider's figure leaves a reserve free for the account's owner: the
larger of 1 GiB and 2% of the account (ADR-0037). A provider that keeps
deleted objects for a while reports them in `Usage.Bin`, a part of `Used`:
OneDrive's recycle bin, when it refuses to delete for good (ADR-0053).
Status gives it per backend (`ProviderBin`). Unknown on both counts
means unlimited -- which the server keeps a pool from having: an account
that reports no size joins only with a quota (ADR-0038). A draining backend
has none.

**Daily limits** (ADR-0037). A backend that moved its daily upload limit
today, as the daemon counts it, rests until the next UTC day, and one that
keeps refusing uploads for rate rests from 30 seconds to an hour: placement
leaves it out. A stripe with no other failure domain fails, before
uploading anything, and says which backend rests (ADR-0065). A shard
refused for rate by the last domain it could go to rests its backend from
that refusal on; the write waits for that first rest, up to 45 s from its
start, and asks again, and fails if the shard still has nowhere to go. A
backend past its download limit is read last.

**Placement** ranks failure-domain groups by weighted rendezvous hashing,
weight = available bytes (unlimited groups weigh as much as the largest known
one). Healthy groups come first; full, draining and resting ones, and ones
whose credentials are refused, are skipped. When too
few domains can take a shard, the write fails with `blockstore.ErrNoSpace`.

**Free space for a profile** with n shards of which k carry data: with domain
capacities c₁…c_d, every stripe puts at most one shard in each domain, so the
largest T with Σ min(cᵢ, T) ≥ n·T bounds the shard bytes per domain, and the
profile can still store k·T bytes of new data. This is what a volume's `df`
should show.

## Retries (R9)

`backend.WithRetry` wraps every backend: transient errors (`ErrUnavailable`,
`ErrThrottled`) are retried with exponential backoff and jitter, honouring a
provider's retry-after hint, and stopping at the context deadline. A `List`
is retried only if it failed before delivering any object. Only after retries
are exhausted does the redundancy layer see a failure.

**Uploads at once** (ADR-0069). Inside the retries, `backend.LimitUploads`
limits each backend's uploads at once: 4 at first, one more after as many
taken in a row, to 16; half, at least one, when one is refused for rate --
once for uploads begun before the last halving. A refused upload's retry
goes ahead of uploads not yet tried. `backend.UploadsAtOnce` reports the
limit, `BackendStatus.UploadsAtOnce` and the metric
`account_uploads_at_once` show it. Once a backend refuses one for rate,
its uploads are paced a second too (ADR-0070): no faster than half what
it took in the second before, at least one a second, a quarter more
after a second's worth taken in a row, no pace past 32 a second. A
refused upload's retry waits its turn in the pace, ahead of the rest; a
provider's Retry-After holds every upload until it has passed.
`backend.UploadPace`, `BackendStatus.UploadsPerSecond` and
`account_uploads_per_second` show the pace. The Google Drive and OneDrive
drivers have connections of their own per account (`backend.Connections`);
Drive's are HTTP/1.1.

**No answer** (ADR-0041). The HTTP drivers watch their requests
(`backend.Watch`): one that moves nothing, either way, for 20 s fails with
`ErrNoAnswer`, a kind of `ErrUnavailable` that `WithRetry` does not retry,
so a write's shard goes to another backend at once. A slow transfer that
keeps moving never fails for it.

**Throttled reads** (ADR-0041). A whole-block read that falls short only
because backends refused shards for rate -- the shards it read and the ones
refused would rebuild the block -- waits and asks for those shards again:
about a second, doubling up to 8 s, or as long as the provider asked. It
starts no wait that would end more than 30 s after the read began, then
fails as unavailable. A read short for any other reason fails at once.
Range reads fall back to a whole-block read, so they wait the same way;
migrations and compaction, which read whole blocks too, as well.
`Stats.ThrottledReads` counts the reads that waited.

**Health** (ADR-0041). Each transient failure makes a backend unhealthy for
a cool-down that doubles with each failure in a row, from 30 s to 8
minutes; it is then tried after healthy ones, never left out. Refused
credentials (`ErrCredentials`, never retried) make it unhealthy, and keep
new shards off it, until a request to it succeeds. `Status` gives each
backend's problem: refused or unreachable, since when, and what its latest
failure said.

## Pool management (R10)

All three move shards with the same primitive: get the shard (from its current
home, or rebuilt from the others), write it to the new home, switch the
placement record, then delete the old copy. Redundancy never drops during a
move.

- **Drain** a backend (config `drain = true` or at run time): it takes no new
  shards, and every shard it holds is moved to a backend in a domain the block
  does not use. When it holds nothing it can be removed from configuration.
- **Rebalance** (ADR-0037) moves shards so that every backend is left with
  the same free space -- or none of the pool's data, if it is smaller --
  each holding at most one shard of every block: the most room for new
  stripes. `Balance` estimates the room it adds and the data it moves. It
  spends a share of each backend's daily limits, never rebuilds a shard it
  cannot read, and pauses for the next UTC day. Automatic rebalancing moves
  only between the backends ticked for it, every hour, when it would add
  enough room.
- **Migrate** re-encodes one block under another profile at generation + 1
  and switches the record. The old generation's shards stay as **former
  shards**, recorded beside the placements, which the sweeper leaves and
  which count as stored on their backends; `PurgeFormer`, in the hourly
  compaction, deletes those older than the released blocks' grace, as the
  newest metadata snapshot may still name them (ADR-0052).
  `MigrateBlocks` moves a volume's blocks, as Layer 3 lists them: a block of
  its own through Migrate, a pack all of whose pieces move re-encoded
  whole, and other pieces into new packs of the new profile, the pack
  keeping other volumes' pieces. It spends a share of each backend's daily
  limits and stops when one runs out, reporting the blocks and bytes moved
  as it goes. `Share` says how much of a set of blocks is stored under a
  profile already: a piece counts under its pack's.

## Status (R11)

`Status` answers from the placement database and in-memory state: pool id,
blocks and logical bytes, degraded blocks, lost blocks, per-backend shards,
bytes, available space, health, problem and draining state, per-profile
usage and free space, repair queue depth, last scrub results, packs and
pieces (and the space deleted pieces still hold), the cache's blocks waiting
for a pack, and the event counters.

**Lost blocks** (ADR-0040). A repair that finds fewer intact shards than a
block needs, with no unreachable ones that could make up the count, records
the block lost in the placement database and fails with
`blockstore.ErrLost`, a kind of `ErrCorrupt`. A read fails so too, and
queues that repair. A light scrub checks a lost block fully; a repair that
finds it whole or rebuilds it, or a read that returns it, records it found;
deleting it forgets it. `LostBlocks` lists them as Layer 3 knows them: a
lost pack by its pieces. The repair that finds a pack lost moves its pieces
that still read -- wholly in intact data shards, checked against their ids
-- into a new pack (ADR-0063), so only the pieces really lost stay listed.

## Scrub (R12)

| | Light | Deep |
| --- | --- | --- |
| Checks | every shard exists with the right size (`Stat`) | every shard's content against its checksum |
| Downloads | only shards needed to rebuild damage | everything |
| Rate limit | requests per second | bytes per second |

Both run blocks in parallel, save a cursor after each page so an interrupted
scrub resumes, and record their last result in the placement database.

## Maintenance (R13)

`stack.RunMaintenance` runs until cancelled:

| Task | Default interval |
| --- | --- |
| Repair queue | continuous |
| Usage refresh | 5 min |
| Metadata snapshot | 15 min |
| Batch of changes (`RunJournal`, alongside) | 5 s |
| Drain (when a backend is draining) | 1 min |
| Light scrub | 24 h |
| Sweep (grace 1 h) | 24 h |
| Compact sparse packs, purge retired ones | 1 h |
| Deep scrub | 30 days |

On start-up every degraded block is queued for repair.

## Contracts with Layer 3 (R14)

Recorded in ADR-0009:

1. **Block lifetime belongs to Layer 3.** `Delete` is unconditional and `Put`
   of an existing block succeeds silently. Layer 3 pins a block id before
   `Put`, publishes the file metadata after it, and never garbage-collects a
   pinned block or one gaining a new reference.
2. **Small blocks are packed by Layer 1** (ADR-0022, which moves this from
   Layer 3): Layer 3 keeps addressing every block by its own id, and its
   reference counts, deletes and reconciles work on pieces unchanged.
3. **Range reads are verified by Layer 2** (ADR-0007).
4. **Layer 3 snapshots its metadata through `Stack.Snapshot`**, so the namespace
   and the placements are captured together; with the journal, through
   `Stack.SnapshotWith`, which takes Layer 3's copies in step with the
   batches, and Layer 3 applies `ImportReport.ApplyJournal` to its parts
   before installing them (ADR-0066).
5. **After an import, Layer 3 reconciles**: blocks Layer 1 knows but Layer 3
   does not reference are deleted (`Stack.ListBlocks`).

## Test plan

Every requirement has tests in the package that implements it, plus the
end-to-end tests in `stack`. See [test/README.md](../../test/README.md) for the
map and how to run them.
