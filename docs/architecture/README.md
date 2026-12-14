# Architecture

TritonDrive is a storage gateway that stores encrypted, redundantly-coded data
across consumer and commercial cloud accounts, and presents it back through
ordinary storage protocols.

## Layers

![TritonDrive layer architecture: each layer, its job, and the contract at each boundary](layers.svg)

The diagram shows each layer's job, the Go contract at each boundary, the
plaintext/ciphertext trust line, and how much of each layer exists in code
today. The source is [`layers.svg`](layers.svg); edit it by hand, and keep it in
step with the packages under `src/internal/`.

Compact form:

```
┌──────────────────────────────────────────────────────────────┐
│ L4   Web application (React) over the JSON API; the control  │
│      plane (server): users, accounts, pool lifecycle, shares │
├──────────────────────────────────────────────────────────────┤
│ L3b  Shares and API       SMB │ NFS │ WebDAV │ SFTP │ HTTP   │
│ L3a  VFS core             volumes, files, CoW, quotas, refs  │
├──────────────────────────────────────────────────────────────┤
│ L2   Crypto               framed AEAD, per-file DEK, KEK     │
├──────────────────────────────────────────────────────────────┤
│ L1c  Cache                local disk, holds ciphertext       │
│ L1b  Redundancy           replication / erasure coding       │
│ L1a  Backends             Google Drive │ S3 │ R2 │ B2        │
└──────────────────────────────────────────────────────────────┘
```

Source layout mirrors this exactly, under `src/internal/`.

## The rule that keeps it honest

**Each layer talks only to the one directly below it.**

An adapter that reaches past the VFS into the crypto or block layer will
invent its own consistency rules, and overlapping access through two protocols
will corrupt data in ways that are very hard to diagnose. This is the one
architectural constraint worth being inflexible about.

## Layer 1 composes as decorators

Layer 1 is the storage pool. Its full requirements and design are in
[layer1.md](layer1.md). Every part implements the same
`blockstore.BlockStore` interface, and the `stack` package assembles and runs
it:

```go
backends, _ := stack.OpenBackends(ctx, cfg)        // L1a via the registry, with retries
pool, _     := stack.Create(ctx, cfg, backends)    // or stack.Open, or stack.Import
var store blockstore.BlockStore = pool             // cache (L1c) over redundancy (L1b)
go pool.RunMaintenance(ctx, stack.MaintenanceOptions{})
```

Callers see one interface and never learn whether a read came from local disk,
from a single provider, or from reconstruction across parity shards. Each layer
is independently testable: redundancy and cache are exercised entirely against
the `memory` mock provider, with no network and no credentials.

### What each part of Layer 1 does

| Part | Package | Job |
| --- | --- | --- |
| L1a | `backend` | The generic provider interface (`Put`/`Get`/`Delete`/`Stat`/`List` of opaque objects, optional usage reporting), the registry drivers plug into ([ADR-0006](adr/0006-provider-drivers-are-compile-time-plugins.md)), and the retry wrapper. Every driver passes the `backendtest` contract suite. |
| L1a | `backend/memory` | The mock provider: in-memory, with fault injection — outages, failed or ambiguous writes, bit rot, lost objects, throttling, full accounts. |
| L1b | `redundancy` | Replication or Reed-Solomon per named profile; capacity-weighted placement across failure domains, honouring quotas and provider limits; per-shard checksums; rebuild from parity on read; repair, light and deep scrubs, orphan sweep; drain, rebalance and profile migration; pool status and free space; rebuilding placements from a listing. Placement records live in Layer 1's own SQLite database ([ADR-0005](adr/0005-layer1-placement-database.md)). |
| L1c | `cache` | Whole blocks on local disk, as ciphertext; whole-block hits verified, range hits read only the range (ADR-0018); a reader's first miss fetches only its range (ADR-0034). Scan-resistant eviction. Write-through, or write-back with a journal, a dirty cap with backpressure, and retrying uploads that survive restarts; blocks a writer's sync stores wait on local disk a few seconds, and those replaced meanwhile never go up (ADR-0035). Blocks fetched ahead of readers: the next blocks of a file read in order, a pack's other pieces (ADR-0023), parallel misses sharing one read of a pack (ADR-0034). |
| — | `pool` | The pool's on-cloud identity: a superblock and metadata snapshots replicated to every backend ([ADR-0008](adr/0008-self-describing-pool-format.md)). |
| — | `stack` | Creates, opens and imports pools; snapshots; status; the maintenance runner. |

Writes pick a profile with `blockstore.WithProfile(ctx, "mirror")`; without
one, the default profile applies. Reads need no profile: the placement record
says how the block was stored. Whole-block reads are verified; partial ranges
are verified by Layer 2 ([ADR-0007](adr/0007-range-reads-are-verified-above-layer-1.md)).

## Two granularities

| Unit | Size | Owner | Why |
| --- | --- | --- | --- |
| Frame | 256 KiB | L2 | AEAD unit. Gives seekable, individually authenticated random access. Matches Google's 256 KiB resumable-chunk requirement. |
| Block | 16 MiB (4 MiB small) | L1 | Storage and erasure-coding unit. One block is a whole number of frames. New files' blocks are 16 MiB; disks, S3 uploads' staging files and files made before ADR-0071 have 4 MiB ones. |

Block size is the parameter most likely to sink the project if chosen badly.
At 64 KiB, a 1 GB file becomes 16,384 objects, which Google Drive's per-user
request quota will not tolerate. Too large and repair becomes expensive and
random access poor. See [ADR-0003](adr/0003-block-and-frame-sizes.md).

## Properties worth stating explicitly

**Blocks are immutable and content-addressed.** This is load-bearing. It makes
`Put` idempotent, gives deduplication, lets any reconstruction be verified
against the ID it claims to be, and removes cache invalidation entirely — a
cached block can never be stale.

**The cache holds ciphertext.** Local disk sits at the same trust level as
Google Drive. See [ADR-0004](adr/0004-cache-stores-ciphertext.md).

**Failure domains are configuration, not an implementation detail.** Six Google
Drive accounts owned by one person are *one* failure domain: a single account
suspension takes them all. Placement must spread shards across genuinely
independent domains or the redundancy is theatre.

**Metadata confidentiality is separate from content confidentiality.** Layer 2
encrypts content. Filenames, sizes, directory structure and timestamps live in
the Layer 3 metadata store in plaintext. "Google Drive exposed leaks nothing"
holds; the database now holds the secrets, and must be protected accordingly.

## Layers 3 and 4

Layer 3 ([layer3.md](layer3.md)) turns the pool into volumes of files:
`vfs/meta` is the namespace store (an interface with drivers chosen by name,
SQLite built in — ADR-0016) and owns block lifetime (pins,
reference counts, released blocks with a grace period — ADR-0009,
ADR-0013); `vfs` buffers writes per block and commits them copy-on-write
through Layer 2; `adapter/webdav`, `adapter/sftp` and `adapter/nfs` serve
folders of volumes as shares, and `adapter/smb` runs Samba over a FUSE mount
of them (`adapter/fuse`, ADR-0020), all asking the control plane who may see
what on every request. Symbolic links and extended attributes live in the
namespace's records; only `Volume.Resolve` follows a link, never out of a
share (ADR-0024). Names live in a table of their own, so a file can have
several (hard links, ADR-0025). Every file may have an owner, a group and an
ACL, checked in `vfs` for the user each request acts for, whatever the
protocol (ADR-0026). Locks live in `vfs` too, so a lock taken over one
protocol binds the others, and the FUSE mount hears of their changes at
once (ADR-0028); WebDAV and NFS clients' locks outlive restarts, NFS clients
lock through the server, and the mount replays other protocols' changes so
Explorer refreshes (ADR-0030). NFSv4.2 and 4.1 share the NFS port with
NFSv3, and carry locks, extended attributes and ACLs (ADR-0031). Samba asks
the mount for a name typed in another case rather than reading the folder
(ADR-0033); new shares let SMB clients cache nothing (ADR-0036). A commit
stores only complete blocks while a file is being written, and S3 parts are
written in place (ADR-0035).

Layer 4 ([layer4.md](layer4.md)) is how a person runs it: `server` holds
users, accounts (credentials sealed by Layer 2), shares and the pool's
lifecycle, swapping Layer 1 underneath a long-lived filesystem when accounts
join or leave (ADR-0012); `adapter/httpapi` is its JSON API; `web/` is the
React application, embedded by `webui`; `cmd/tritond` runs it all in one
process.

## Build order

Bottom up, and resist adding adapters early:

1. `backend` — memory ✅, folder ✅, S3 ✅, Google Drive ✅, OneDrive ✅
   (ADR-0053)
2. `redundancy` — replication ✅, Reed-Solomon ✅, repair ✅
3. `cache` ✅
4. `crypto` ✅ — see [layer2.md](layer2.md)
5. `vfs` + `meta` ✅ — see [layer3.md](layer3.md)
6. Adapters ✅ (WebDAV, SFTP), then the web application ✅ — see
   [layer4.md](layer4.md); SMB ✅ and NFS ✅ (ADR-0020); volume snapshots ✅
   (ADR-0021); small blocks packed ✅ (ADR-0022); fetching ahead ✅
   (ADR-0023); symbolic links and extended attributes ✅ (ADR-0024); hard
   links ✅ (ADR-0025); owners and ACLs ✅ (ADR-0026); locks and changes
   across protocols ✅ (ADR-0028); snapshots over every protocol ✅
   (ADR-0029); locks that last, NFS locks and changes told ✅ (ADR-0030);
   NFSv4.2 and 4.1 ✅ (ADR-0031); S3 ✅ (ADR-0032); SMB names in another case
   ✅ (ADR-0033); reading only what is read ✅ (ADR-0034); storing each block
   once ✅ (ADR-0035); SMB caching off for new shares ✅ (ADR-0036);
   rebalancing, daily limits and daily traffic ✅ (ADR-0037); every account
   in the pool has a size ✅ (ADR-0038); share requests answered from
   memory ✅ (ADR-0039); lost blocks recorded and shown ✅ (ADR-0040);
   accounts that stop answering, refuse or fill up ✅ (ADR-0041); new
   credentials for an account in use ✅ (ADR-0042); NFSv4 read delegations
   and lock notices ✅ (ADR-0043); key slots and master key rotation ✅
   (ADR-0044); private volumes ✅ (ADR-0045); service accounts and NFS
   clients that wait ✅ (ADR-0046); a CSI driver for Kubernetes ✅
   (ADR-0047); Tang servers that open private volumes ✅ (ADR-0048);
   security levels: how TritonDrive unlocks after a restart ✅ (ADR-0049);
   alerts by email, ntfy and webhook ✅ (ADR-0050); web sign-in for users
   who aren't administrators ✅ (ADR-0051); changing a volume's protection
   and name, and making it private, after it's made ✅ (ADR-0052); small
   synced writes logged, not re-encrypted ✅ (ADR-0054); NFSv3 handling a
   connection's requests at once ✅ (ADR-0055); disks over NVMe/TCP ✅
   (ADR-0056); sign-in protection and sessions ✅ (ADR-0057); a second
   sign-in step and app passwords ✅ (ADR-0058); an activity log ✅
   (ADR-0059); a trash, uploads that ask and resume, zips, search and
   previews in the file browser ✅ (ADR-0060); public links ✅
   (ADR-0061); copies that share blocks, and thumbnails ✅ (ADR-0062).
   Next: a server database driver.

The milestone that proves the foundation: write a file, destroy a backend, read
it back byte-identical. Get that working before writing a line of S3 or SFTP —
the adapters are the easy part, and the block store and VFS are where this
succeeds or fails.

At the block level this milestone passes:
`stack.TestMilestoneDestroyABackend` and `TestMilestoneEveryProviderInTurn`.
At the system level `tritond.TestNASEndToEnd` drives a whole node through its
API, WebDAV and SFTP across a restart, and `server.TestImportPool` brings a
pool's volumes, files and shares back on a new machine.
