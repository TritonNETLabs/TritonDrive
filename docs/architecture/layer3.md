# Layer 3 — volumes, files and shares: requirements and design

Layer 3 is the filesystem of the NAS. **3a** (`vfs`) keeps the namespace —
volumes, directories, files — and turns file reads and writes into Layer 2
calls. **3b** (`adapter/...`) serves volumes to clients as file shares.

## Requirements

| # | Requirement | NAS equivalent |
| --- | --- | --- |
| L3-R1 | **Volumes** on the pool: each with a name, a durability profile and an optional quota; usage tracked; free space reported from the quota and the pool's free space for the profile. | Volume / shared folder |
| L3-R2 | **Directories and files** with POSIX-like semantics: create, list, stat, mkdir, remove, recursive remove, atomic rename (replacing a file or empty directory), chmod, chtimes, truncate. | Filesystem |
| L3-R3 | **File handles** with random-access read and write, append, seek, truncate and sync. Writes are buffered per block and committed copy-on-write, so a 32 KiB client write does not re-encrypt a 4 MiB block. Readers see a consistent committed version. | File I/O |
| L3-R4 | **Block lifetime** (ADR-0009, ADR-0013): pin before `Put`, publish after; reference counts per block; released blocks deleted after a grace period; reconciliation deletes blocks nothing knows. | Space reclamation |
| L3-R5 | **Quotas** enforced at commit: a write that would exceed a volume's quota fails with "no space" and changes nothing. | Quota |
| L3-R6 | **Metadata durability**: the namespace database is sealed by Layer 2 and attached to every pool snapshot, so importing the pool restores every volume and file. | Pool import |
| L3-R7 | **File shares** over WebDAV (mountable as a network drive on Windows, macOS, Linux) and SFTP, each share a volume folder with per-user read-write or read-only access. | SMB/AFP/NFS shares |

Out of scope for now, recorded in ADR-0011: SMB and NFS (route: a FUSE
mount of a volume with Samba and an NFS server on top), snapshots of
volumes, small-file packing, symlinks and hard links, POSIX ACLs, ownership.

## Design

### The namespace database (`vfs/meta`)

`meta.Store` is an interface with drivers chosen by name (ADR-0016); every
driver passes the `metatest` suite. The built-in driver (`sqlitemeta`) is
SQLite `metadata.db` in WAL mode, with parallel read connections for lookups
and listings and one writer for changes. Its schema is also the snapshot
format every driver writes:

| Table | Holds |
| --- | --- |
| `volumes` | name, profile, quota, used bytes, root inode |
| `inodes` | volume, parent, name (unique per parent), kind, mode, size, times, and for files the encoded Layer 2 `FileMeta` |
| `blocks` | reference count per block id |
| `pins` | blocks being stored for a commit, with an expiry |
| `released` | blocks whose last reference went away, with the time |

Every change is one `Apply` transaction (`meta.Change`): a content commit
names the exact version it replaces (`ErrConflict` otherwise) and moves
usage, checked against the quota; deletes remove whole subtrees and release
every file's blocks, read inside the transaction; a rename can replace a
target it deletes and refuses cycles; dropping a volume releases all of it.
Filenames are plaintext on the local disk and sealed in pool snapshots.

### Files (`vfs.File`)

A handle buffers the blocks it touches, each from its start. A write that
covers only part of a block first loads that block's committed bytes; a
write covering all of it loads nothing. Reads see the handle's own buffered
writes and the committed version elsewhere; truncation remembers the lowest
size so bytes past it never reappear. Each handle reads the committed
version through its own Layer 2 read-ahead (ADR-0018), replaced at every
commit, so programs reading 32 KiB at a time cost about one block request
per block.

A commit (Sync, Close, or more than `MaxDirtyBlocks` buffered) takes the
file's lock, re-reads the latest committed version, refuses early if the
quota cannot take the growth, then applies — with Layer 2 under the
volume's profile — a truncation if the handle shrank the file, each
buffered block as a whole block (zero-padded to the handle's view of the
file so it is encrypted once), and an extension. It publishes the new
version, references and usage in one transaction. Blocks stored and
superseded within the commit, and all of a failed commit's blocks, are
discarded into the released list. A failed commit keeps the writes
buffered for a retry. A handle whose file was deleted commits nowhere.

Handles on one file commit whole blocks; the last commit of a block wins.

### Block lifetime

Layer 2's `BeforePut` hook pins each block (one hour) before it is stored;
the commit swaps the pin for a reference. A block at zero references is
released and deleted by `Purge` after `DeleteGrace` (the server sets at
least three snapshot intervals), so the newest metadata snapshot never
points at a deleted block (ADR-0013). `Reconcile` lists the pool and deletes
blocks that are neither referenced, pinned nor released — after an import,
and to collect what a crash left.

### Shares (`adapter`, `adapter/webdav`, `adapter/sftp`)

Adapters ask an `adapter.Directory` (the control plane) on every request who
the user is and which `Grant`s — share name, volume, folder, writable — they
hold, so access changes apply to open sessions at once. `Grant.Path` maps a
client path into the share's folder; `..` can never climb out.

- **WebDAV** (`golang.org/x/net/webdav`) at `/dav/<share>/` with HTTP Basic
  authentication. Writes to read-only shares are refused before the library
  sees them and again in the filesystem; the share's root folder cannot be
  deleted or moved; one lock table per share.
- **SFTP** (`pkg/sftp` over `x/crypto/ssh`, password sign-in, Ed25519 host
  key created on first start). The top directory lists the user's shares;
  creating anything there is refused. Plain rename refuses to replace;
  `posix-rename` replaces; append-mode handles write at the end; links are
  unsupported. Shutdown drains sessions until its deadline.

The server remembers a correct share password for five minutes (WebDAV
clients send it on every request and bcrypt is deliberately slow) and
forgets it when the password changes.

## Scenario-to-test matrix

| Scenario | Test |
| --- | --- |
| Volumes: names, profiles, quotas, free space from quota and pool, delete releases blocks | `vfs.TestVolumeLifecycle` |
| Namespace operations and every error, as `*fs.PathError` that `os.Is*` understands | `vfs.TestNamespace`, `TestRemoveAllRoot` |
| Rename: replace file, replace empty dir, refuse non-empty, cycles, type mismatches | `vfs.TestRename`, `metatest` Rename |
| Round trips at block boundaries | `vfs.TestWriteReadRoundTrip` |
| A small write re-encrypts one block | `vfs.TestPartialWriteRewritesOneBlock` |
| Random writes, truncates, syncs and reopens against a byte model | `vfs.TestRandomOperationsMatchModel` |
| Sparse files store only written blocks | `vfs.TestSparseFiles` |
| Truncate then extend never resurrects old bytes | `vfs.TestTruncateThenExtendInOneHandle` |
| Open flags: O_EXCL, O_TRUNC atomic until commit, O_APPEND, access modes | `vfs.TestOpenFlags` |
| Handle API: seek, read loop, closed handles, abort, mtime | `vfs.TestHandleBasics` |
| Two handles on one file; concurrent readers and writers | `vfs.TestConcurrentHandles`, `TestParallelIO` |
| Sequential small reads fetch ahead, see the handle's own writes, and read the new version after a commit; a download through the whole stack reads each cached byte about once | `vfs.TestSequentialReadsFetchAhead`, `server.TestSequentialDownloadReadsEachBlockOnce`, `server.BenchmarkDownload` |
| Large writes publish in stages | `vfs.TestDirtyLimitCommitsInStages` |
| Quota refused before upload; rechecked at publish | `vfs.TestQuota`, `TestQuotaCheckedAgainAtPublish`, `metatest` ContentAndQuota |
| Pool full and store failures: nothing changes, writes stay buffered, retry succeeds | `vfs.TestPoolFullAndStoreFailures`, `TestWriteAfterLimitFailureReportsError` |
| Deleted while open; lost blocks; corrupt metadata | `vfs.TestDeletedWhileOpen`, `TestReadAndLoadFailures`, `TestCorruptContentRefusedAtOpen` |
| Profile travels with writes | `vfs.TestProfileTravelsWithWrites` |
| Purge after grace; reconcile deletes orphans and expired pins only | `vfs.TestPurgeAndReconcile`, `metatest` PinsAndDiscard, BlockReferences |
| Bookkeeping invariant after every vfs test: refs equal references, everything stored is known | `vfs` fixture `checkInvariants` |
| Snapshot is a complete namespace, in the SQLite format whatever the driver | `vfs.TestSnapshotTo`, `metatest` Snapshot |
| Deletes release in-transaction, including undecodable content | `metatest` Delete, DeleteUndecodableContent, DropVolume |
| Many writers creating, filling, moving and deleting files while readers list them: bookkeeping adds up exactly; concurrent updates of one file retry on conflict and release every superseded version once | `metatest` ConcurrentTreeChanges, ConcurrentContentUpdates |
| Every namespace driver passes the suite; drivers by name; set aside, install, remove | `sqlitemeta.TestConformance`, `TestDriver` |
| Parallel lookups, listings and writes; lookups during writes | `vfs.BenchmarkStatParallel`, `BenchmarkListParallel`, `BenchmarkStatDuringWrites`, `BenchmarkWriteFileParallel` |
| WebDAV: auth, read-write and read-only shares, range GET, MOVE/COPY/LOCK, confinement | `webdav.TestAuthenticationAndShares`, `TestReadWriteShare`, `TestReadOnlyShare`, `TestShareIsConfinedToItsFolder`, `TestFileSystemDirect` |
| SFTP: sign-in, share listing, every operation, read-only, confinement, revocation, quota errors, shutdown | `sftp.TestSignIn`, `TestTopDirectoryListsShares`, `TestFileOperations`, `TestReadOnlyShareAndConfinement`, `TestQuotaErrorReachesClient`, `TestServerLifecycle` |
| The whole system through WebDAV and SFTP across a restart | `tritond.TestNASEndToEnd` |
