# Layer 3 — volumes, files and shares: requirements and design

Layer 3 is the filesystem of the NAS. **3a** (`vfs`) keeps the namespace —
volumes, directories, files — and turns file reads and writes into Layer 2
calls. **3b** (`adapter/...`) serves volumes to clients as file shares.

## Requirements

| # | Requirement | NAS equivalent |
| --- | --- | --- |
| L3-R1 | **Volumes** on the pool: each with a name, a durability profile and an optional quota; usage tracked; free space reported from the quota and the pool's free space for the profile. The profile and the name change after it's made, and a volume can be made private (ADR-0052). | Volume / shared folder |
| L3-R2 | **Directories, files, symbolic links (L3-R12) and hard links (L3-R14)** with POSIX-like semantics: create, list, stat, mkdir, remove, recursive remove, atomic rename (replacing a file or empty directory), chmod, chtimes, truncate. | Filesystem |
| L3-R3 | **File handles** with random-access read and write, append, seek, truncate and sync. Writes are buffered per block and committed copy-on-write, so a 32 KiB client write does not re-encrypt a block; a full buffer commits only complete blocks. A sync, flush or close returns once what it saved is in the accounts (ADR-0067). On a volume with faster saves, what a sync stores waits on the cache's disk a few seconds instead, so a block is stored once, not once per sync (ADR-0035), and with the cache a sync of small writes within a file appends them to a write log, merged into the file's blocks a second later, many at once; every handle reads them meanwhile, and a crash loses none (ADR-0054). Readers see a consistent committed version. | File I/O |
| L3-R4 | **Block lifetime** (ADR-0009, ADR-0013): pin before `Put`, publish after; reference counts per block; released blocks deleted after a grace period; reconciliation deletes blocks nothing knows. | Space reclamation |
| L3-R5 | **Quotas** enforced at commit: a write that would exceed a volume's quota fails with "no space" and changes nothing. | Quota |
| L3-R6 | **Metadata durability**: the namespace database is sealed by Layer 2 and attached to every pool snapshot, and its changes reach the accounts within seconds between snapshots (ADR-0066), so importing the pool restores every volume and file, to within seconds of the loss. | Pool import |
| L3-R7 | **File shares** over WebDAV (mountable as a network drive on Windows, macOS, Linux) and SFTP, each share a volume folder with per-user read-write or read-only access. | SMB/AFP/NFS shares |
| L3-R8 | **SMB shares** (ADR-0020) through Samba over a FUSE mount: SMB3 with encryption required, a separate random SMB password per user, the user's grants checked on every request, and a user's sessions ended when their SMB password changes or goes, or when they are given write access to a share they could only read (Samba keeps an open connection read-only). Names typed in another case are found through the mount, not by reading the folder (ADR-0033); new shares let SMB clients cache nothing (ADR-0036). | SMB shares |
| L3-R9 | **NFS shares** (ADR-0020): NFSv3 served by the daemon, access per share by client network, checked on every request; file handles that survive renames and restarts and never reach another file; unstable writes held until COMMIT. | NFS exports |
| L3-R10 | **File ids**: every file and directory has an id, kept across renames and never reused, and its paths can be found from it -- a file has one for each hard link (`Entry.ID`, `Volume.PathOf`, `PathsOf`, `PathIn`). | Inode numbers |
| L3-R11 | **Volume snapshots** (ADR-0021): read-only states of a whole volume, taken in one small transaction whatever its size, by a per-volume schedule (keep N hourly, daily, weekly, monthly) or by hand; browsable; restorable in place or beside, instantly, without copying content; optionally locked against deletion for N days; shown over SMB as Windows' Previous Versions, and to every protocol's clients in each share's hidden snapshots folder, read-only, with the permissions files had then (ADR-0029). They cost space only as what they saw changes. | Snapshots, Previous Versions |
| L3-R12 | **Symbolic links** (ADR-0024): made and read over NFS and SFTP, stored as given and kept by snapshots, restores and pool imports. Followed where clients do not follow them themselves -- SMB, SFTP, WebDAV, the web application -- but never out of the share: not an absolute target, not one that climbs above the share's folder, and at most 40 in a row. | Symbolic links |
| L3-R13 | **Extended attributes** (ADR-0024): `user.*` attributes on files and folders, up to 64 KiB an entry, changed only with a writable grant and kept by snapshots, restores and pool imports; over SMB they hold Windows' file attributes and streams and Macs' metadata. | Extended attributes, alternate data streams |
| L3-R14 | **Hard links** (ADR-0025): a file or symbolic link can have several names, in one share, made over SMB, NFS and SFTP. Its content, attributes and id are one file's whichever name reached it; it counts once towards the quota and goes with its last name. Link counts show over SMB and NFS. Snapshots, restores and pool imports keep the names together. Directories have one name. | Hard links |
| L3-R15 | **Owners and ACLs** (ADR-0026): every file and folder may have an owner, a group and an ACL -- ordered allow and deny entries for users, groups, the owner, the file's group or everyone, with Windows' and NFSv4's rights and inheritance -- checked for the user each request acts for, over every protocol, inside the share's grant. No ACL lets in everyone the share lets in. New entries inherit their folder's ACL. Users and groups have numeric ids, never reused. Snapshots, restores, hard links and pool imports keep owners and ACLs. | File ownership, ACLs, permission inheritance |
| L3-R16 | **Locks and changes across protocols** (ADR-0028): a lock taken over one protocol binds the others -- an exclusive byte-range lock refuses their reads and writes over its range, a shared lock or a WebDAV lock their writes, any lock their renames and deletes of its file or a folder it is in -- while each protocol's own server decides among its own clients. SMB byte-range locks (through the FUSE mount) and WebDAV locks take part; NFS and SFTP clients and the web app are held to them. Another protocol's change shows over SMB at once; a share edited over several protocols can turn SMB client caching off. | Byte-range locks, oplocks and leases across protocols |
| L3-R17 | **Locks that last, NFS locks, changes told** (ADR-0030): WebDAV and NFS clients' locks are saved and held again after a restart; NFS clients lock through the server (NLM 4 and NSM 1 on the NFS port, a port mapper on 111), POSIX locks among themselves that bind every other protocol, with a waiting lock granted by calling the client back and a rebooted client's locks freed; every lock held can be listed with its holder, and WebDAV and NFS ones released. Other protocols' changes reach SMB clients watching a folder -- Explorer -- as change notifications. | NFS locking, lock persistence, directory change notifications |
| L3-R18 | **NFSv4.2 and 4.1** (ADR-0031), on the NFS port beside NFSv3, for the same shares, by client address, with the same handles: a pseudo-root of the shares the client's network may use; files and folders made, written, renamed, linked and removed, with change attributes that follow every change; extended attributes (user.*, over 4.2) and ACLs (acl, dacl) in the volume's model; byte-range locks in the shared lock table, binding and bound by every protocol and NFSv3, saved and reclaimed after a restart in a grace period that ends when every client has, and clients waiting for one told when it may be free (ADR-0043); leases; share reservations among NFSv4 clients; read delegations on files, recalled before any protocol changes them (ADR-0043). | NFSv4, extended attributes over NFS, NFSv4 ACLs |
| L3-R19 | **S3** (ADR-0032), on an embedded versitygw: each share a bucket for the users it lets in, keys its paths, signed with users' own access keys (several each, secrets sealed, deleted keys refused at once); objects written whole and put in place atomically, held to other protocols' locks and ACLs; ranges, conditions, checksums and S3's metadata; listings in S3's order; multipart uploads that survive a restart; copies, between shares and out of snapshots; the snapshots folder read-only; unfinished uploads cleared. Buckets made and deleted over S3 by administrators and the users they allow, each a new share in a place an administrator picks; object tags, bucket tags and CORS rules (ADR-0072). Versioning: what S3 writes and deletes replace kept, with version ids and delete markers, in a hidden area of the volume, sharing blocks (ADR-0073). Object Lock: retentions in governance or compliance mode and legal holds, set over S3, keep a file unchanged over every protocol (ADR-0074). Lifecycle rules, applied daily, delete objects, earlier versions, lone delete markers and unfinished uploads by prefix, tag and size; transitions refused (ADR-0075). Bucket policies naming users by ARN take away what shares give, by action, address or HTTPS, never give more; one can let anyone read a bucket without a key, read-only and as who set it, while an administrator has public buckets on (ADR-0076). | Object storage access (MinIO/S3 gateways) |
| L3-R20 | **Kubernetes volumes** (ADR-0047): a CSI driver, `csi.tritondrive`, mounts a share for a pod over NFS 4.2, a PersistentVolume made by hand naming TritonDrive's address, the share and a Secret with a service account's token (ADR-0046). It opens the share's private volume with the token when the pod starts and at each of kubelet's calls while it runs, so after a restart the volume opens again with nobody signing in; a refused token is the pod's event. | CSI drivers for NAS shares (Synology CSI, csi-driver-nfs) |
| L3-R21 | **Disks** (ADR-0056): a volume keeps disks -- runs of 4 KiB sectors, of a size fixed when made -- as pieces in a hidden area no path reaches, each piece a file of about 64 MiB, of 4 MiB blocks, made when first written, so a disk takes no space until written. Writes are buffered as a disk's write cache and made durable by a flush or FUA, small ones through the write log; trimmed ranges give space back; snapshots keep disks. A locked private volume's disks don't open. Served over NVMe/TCP to one machine at a time, each disk to the machines it lists by host NQN and network. | iSCSI LUNs, NVMe-oF namespaces |

Small files are packed together by Layer 1 (ADR-0022), below everything
here: files keep addressing their blocks by id.

Out of scope for now: POSIX ACLs, audit entries, per-user quotas, extended
attributes over SFTP and WebDAV, NFSv4 write and directory delegations, NFSv4.0 and Kerberos,
and restoring in place over a protocol. NFSv4.0, Kerberos and links made
over SMB are planned in [planned.md](planned.md).

## Design

### The namespace database (`vfs/meta`)

`meta.Store` is an interface with drivers chosen by name (ADR-0016); every
driver passes the `metatest` suite. The built-in driver (`sqlitemeta`) is
SQLite `metadata.db` in WAL mode, with parallel read connections for lookups
and listings and one writer for changes. Its schema is also the snapshot
format every driver writes:

| Table | Holds |
| --- | --- |
| `volumes` | name, profile, quota, used bytes, root inode, current generation, snapshot schedule |
| `inodes` | volume, kind (directory, file or symbolic link), mode, size, times, for files the encoded Layer 2 `FileMeta`, a symbolic link's target, the extended attributes (one encoded column), how many names it has, its owner, group and ACL (ADR-0026), and the generation the record was written in |
| `acls` | each distinct encoded ACL once, with a count of the inode and history records naming it, kept by triggers; ids never reused |
| `names` | directory, name (the key), the inode it names, and the generation the name was made in: a directory has one, a volume's root none, a file any number (ADR-0025) |
| `snapshots` | volume, the generation it froze, label, automatic or not, time, lock |
| `history` | earlier inode records snapshots still see, with the generations they lived in |
| `names_history` | names snapshots still see, with the generations they lived in |
| `blocks` | reference count per block id: one per live or history record naming it |
| `pins` | blocks being stored for a commit, with an expiry |
| `released` | blocks whose last reference went away, with the time |

A volume's profile and name change in place (`FS.SetProfile`,
`FS.RenameVolume`; ADR-0052). Volumes already open see the change at once
through the FS's overlay of changed volumes, so new files get the new
profile, and protocols keep a volume by its id (`Volume.ID`), which never
changes. `FS.VolumeBlocks` lists every block a volume uses, its snapshots'
too, from the metadata alone, so a locked private volume's blocks move as
well.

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

A new file's blocks are the engine's, 16 MiB; a file opened new with
`WithSmallBlocks` -- a disk's piece, an S3 upload's staging file -- has
4 MiB ones, and every file keeps those it was made with (ADR-0071). A
handle buffers 32 MiB whatever its blocks: `MaxDirtyBlocks` (8) counts the
engine's small blocks, so 2 blocks of 16 MiB.

A commit (Sync, Close, or more buffered than the handle holds) takes the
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

### Saves (ADR-0067)

A **save** -- `SyncContext`, `FlushContext`, `CloseContext` of a handle
that wrote, `SyncRangeContext` for NFS -- returns once what it saved is in
the accounts. It commits without waiting for the cache to upload, stores
what earlier syncs left on the node (`storeLeft`), then takes a ticket from
the pool (`blockstore.Saver`, `Volume.saver`) with the ids of the blocks
the handle committed since its last save that returned. The wait runs
after the handle's lock is let go, bounded by `Options.SaveWait` (30 s);
then it fails with `ErrNotSaved`, and the handle's next save waits for
the same blocks again. Commit generations (`commits`, `saved`) keep a
save on one handle from clearing what another's commit still needs.
`Volume.Save` (a folder's fsync) waits for the records only.

`CommitContext` commits without waiting: the mount's commit when a writer
pauses, and a disk's new piece. Renames, deletes and new folders go with
the next batch. A file written aside and put in place -- a web app or S3
upload -- closes with `CloseUnsaved`, which is not a save; `FinishUpload`,
and S3 once it has placed an object, then save it whole with
`Volume.SaveFile`: its blocks and its new name, in one wait.

A volume with **faster saves** (`meta.Volume.FastSaves`,
`FS.SetFastSaves`) keeps the earlier promise: a save returns once durable
on the node (ADR-0035, ADR-0054). So do snapshot views, and pools that
are not a `Saver`. `VolumeInfo.Saves` counts each volume's waits.

### Small synced writes (ADR-0054)

On volumes with faster saves, with `Options.WriteLog` (the server sets it
with the cache), a write to
part of a block within the file's committed size is kept as a *patch*: the
bytes written, the block not loaded. A sync whose changes are patches
alone, of a volume that isn't private, does not commit. It seals each
patch with the file's data key, bound to the file and offset, appends it to
the write log (`vfs/writelog`: segments of length-prefixed, CRC-checked
records on the node's disk) and waits for an fsync of the log; syncs
waiting at once share one. The file's logged writes are kept in memory
per file (`logged.go`), over its latest committed version: every handle
that has seen them reads them, and follows the file's later commits.

A *merge* reads each block the logged writes touch, as the latest version
has it, applies them, and commits the blocks in one transaction (cause
`merge`), under the file's lock. Then it marks the file's records merged
and waits for that mark to be durable before the lock is let go, so a
later commit is never undone by replaying them. Merges happen when the
file has been quiet a second, its oldest logged write is ten seconds old,
64 MiB of its writes or half the 256 MiB cap are logged, the handle that
logged them closes or flushes, or something needs them in the blocks: a
commit of the file (theirs first), a snapshot, a change of its time,
locking or switching the volume's key. At `Open` the records not merged
are read back, opened, and merged within a second; a torn tail was never
acknowledged and is dropped; records of a deleted file go nowhere. A
block a merge can't read, lost from the pool, drops what was logged of it.

### Block lifetime

Layer 2's `BeforePut` hook pins each block (one hour) before it is stored;
the commit swaps the pin for a reference. A block at zero references is
released and deleted by `Purge` after `DeleteGrace` (the server sets at
least three snapshot intervals), so the newest metadata snapshot never
points at a deleted block (ADR-0013). `Reconcile` lists the pool and deletes
blocks that are neither referenced, pinned nor released — after an import,
and to collect what a crash left.

### Volume snapshots (ADR-0021)

Snapshots are generations. A snapshot records its volume's current
generation, and the volume moves to the next. Before a record a snapshot
can see changes -- content, attributes, a rename, an entry added to its
directory -- it is copied to `history`, dying in the current generation,
and its blocks gain a reference; deleted ones move there with theirs. A
snapshot's view of generation g (`GetAt`, `LookupAt`, `ChildrenAt`) is the
live records born at or before g and the history records alive at g;
`Volume.Snapshot` wraps it as a read-only `vfs.Volume`, ids included.
Deleting a snapshot drops the history no remaining snapshot falls within,
releasing blocks nothing else references.

`Volume.Restore` copies a snapshot's entry and everything below it into the
live volume as new inodes referencing the same blocks: beside the original
(named after the snapshot's time) or in its place, in one transaction,
after an automatic "Before restore" snapshot; `/` in place rolls the volume
back. `FS.RunSchedule` takes each volume's automatic snapshot in each of
the finest period its policy keeps and deletes the automatic ones it no
longer keeps, restic-style; locked snapshots wait for their lock; manual
ones are left alone. Quotas count live data only, snapshots are never
deleted for space, and `FS.SnapshotSpace` reports what only snapshots hold.

Over SMB, the FUSE mount shows at the top of each share a hidden
`.tritondrive-snapshots` directory with an `@GMT-…` directory per snapshot
that has the share's folder; Samba's `shadow_copy2` offers them as Previous
Versions. They are read-only and grant-checked on every request.

### Shares (`adapter`, `adapter/webdav`, `adapter/sftp`)

Adapters ask an `adapter.Directory` (the control plane) on every request who
the user is and which `Grant`s — share name, volume, folder, writable — they
hold, so access changes apply to open sessions at once. The control plane
keeps its answers until anything changes, and answers from memory
(ADR-0039). `Grant.Path` maps a
client path into the share's folder; `..` can never climb out. Adapters that
follow links use `Volume.Resolve` with the share's folder as the root
instead (ADR-0024).

Every share shows its volume's snapshots in a hidden folder at its top,
`.tritondrive-snapshots` (ADR-0021, ADR-0029): `Grant.Route` sends a path
in it to the snapshot's read-only view of the volume, which WebDAV, SFTP
and NFS serve like the share itself; the FUSE mount names snapshots the
same way for SMB.

- **WebDAV** (`golang.org/x/net/webdav`) at `/dav/<share>/` with HTTP Basic
  authentication. Writes to read-only shares are refused before the library
  sees them and again in the filesystem; the share's root folder cannot be
  deleted or moved; one lock table per volume, whose locks on files bind
  the other protocols too (ADR-0028). The top level, `/dav/`, lists the
  user's shares as folders, as SFTP's does: nothing can be made or changed
  there, and a PROPFIND to every depth is refused (ADR-0064).
- **SFTP** (`pkg/sftp` over `x/crypto/ssh`, password sign-in, Ed25519 host
  key created on first start). The top directory lists the user's shares;
  creating anything there is refused. Plain rename refuses to replace;
  `posix-rename` replaces; append-mode handles write at the end; symbolic
  links are made, read, and followed except by `lstat`, removal and
  rename; hard links are made with OpenSSH's extension, in one share
  (ADR-0025); owners show by id (ADR-0026). Shutdown drains sessions until its
  deadline.

The server remembers a correct share password for five minutes (WebDAV
clients send it on every request and bcrypt is deliberately slow) and
forgets it when the password changes.

### NFS and SMB (`adapter/nfs`, `adapter/fuse`, `adapter/smb`; ADR-0020)

- **NFS** is a fork of go-nfs (`adapter/nfs/nfsv3`) over the VFS, on
  `TD_NFS_LISTEN`. NFS has no sign-in, so the control plane answers by
  client address (`adapter.HostDirectory`): each share lists networks, and
  the most specific one holding the address decides. MOUNT and every later
  request ask again. A file handle is the share's id and the inode's id
  (20 bytes); `Volume.PathIn` finds the inode's path and the handle works
  only while that is inside the share's folder. A request finds each
  handle's path once -- an NFSv4 COMPOUND once for all its operations --
  and then reads entries by id (`Volume.StatID`), and names by their
  folder's id (`StatAt`), instead of walking the path from the share's
  folder; it keeps only where entries are, and forgets that when it changes
  names (ADR-0039). A connection's NFS requests are handled at once, up to
  128, over NFSv3 as over NFSv4; NFSv3's MOUNT, lock manager and status
  monitor one at a time, in order. NFSv3 WRITE replies carry no
  attributes from before the write (ADR-0055). Files stay open between
  requests: READs share a handle and read ahead; unstable WRITEs gather in
  its buffers until COMMIT, a stable write, or ten idle seconds, and a
  failed background commit is reported at the client's next COMMIT. A
  directory's listing is kept while a client reads it page by page, for
  that client's share and user, over NFSv3 and NFSv4; a listing's first
  page with attributes is short, so Linux's client reads the rest with
  attributes too and `find` need not look each file up (ADR-0039).
  A private volume that is locked is refused (`ACCES`), unless its share's
  clients wait (ADR-0046): then the grant's volume is a waiting handle
  (`Volume.WaitWhileLocked`), `fsErr` turns `vfs.ErrVolumeLockedWait` into
  `EAGAIN`, and clients are told to try again later -- `NFS4ERR_DELAY`,
  and `NFS3ERR_JUKEBOX` for any NFSv3 procedure whose error carries
  `EAGAIN` (`nfsv3.tryAgain`). Linux waits at an NFSv4 mount, but not at
  an NFSv3 one: its FSINFO at mount does not retry JUKEBOX.
- **SMB** is Samba serving a FUSE mount of the shares (`adapter/fuse`), run
  by `adapter/smb`. Each SMB user has a Unix account `td-<name>` with a user
  id of its own; Samba acts as it, and the mount maps the id back to the
  user (`SMBDirectory.SMBUser`) and checks their grants on every operation,
  open files included. Root -- Samba resolving a share's path -- may look up
  names and read attributes, nothing else. Nodes keep their share and inode
  id and find their path on every request, in one read of the namespace
  (`meta.Store.NamesUp`, ADR-0039), so renames by other protocols are
  followed. A folder the mount lists is kept, for whoever listed it, until
  a change spoils it (`vfs.Folder`): the lookups and extended attribute
  reads Samba makes for each listed file are answered from it (ADR-0039). Writes are committed when the client flushes, when the file
  is closed, or when writes pause for two seconds. smb.conf, the password
  file, the user map and the accounts are rewritten at every change, and
  smbd reloads. `adapter/smb` also runs Samba's RPC servers -- share
  lists (srvsvc), names and SIDs (lsarpc, samr) -- each in a samba-dcerpcd
  of its own, restarted like smbd if it stops (ADR-0027).

NFS clients make, read and follow symbolic links themselves. Samba follows
them, inside a share only, and keeps DOS attributes, streams and Mac
metadata in `user.*` extended attributes, which the mount serves
(ADR-0024). Both make hard links, and show link counts (ADR-0025), and
both show owners and are held to ACLs (ADR-0026); locks bind every
protocol, and other protocols' changes reach the mount's kernel caches at
once (ADR-0028).

### Owners and ACLs (ADR-0026)

Every `vfs` operation is done for a `vfs.Actor` the context carries -- a
user id and group ids -- or for nobody if it carries none; `vfs.System`
skips the checks. Adapters act as the grant's actor (`Grant.Context`): the
signed-in user, or for NFS the user the client's network names. Checks
read the inode's ACL (package `vfs/acl`, cached by id) and need: listing,
ListDirectory; opening, ReadData, WriteData or AppendData; making, AddFile
or AddSubdirectory on the folder; deleting, Delete on the entry or
DeleteChild on its folder (all of a tree for RemoveAll); renaming, both;
hard links, AddFile and WriteAttributes; times and DOS flags,
WriteAttributes; streams, the data rights; other attributes, the named
attribute rights; ACLs, ReadACL and WriteACL (the owner always has them);
owners, WriteOwner to take a file. Stat and lookups are not checked, as
Windows does not check passing through folders. A new entry is owned by
its maker, in its folder's group, with the ACL inherited from its folder
(`acl.Inherit`), in the same transaction (`meta.CreateNew`).

The FUSE mount shows owners and groups and answers Samba's ACL attribute
(`acl.SambaAttr`, nfs4acl_xattr's xdr encoding) from the volume's ACLs;
Samba checks the ACLs too. NFS shows owners, answers ACCESS from the ACL,
and checks a client before it uses a file another client opened.

### Hard links (ADR-0025)

Names live in their own table, so a file can have several. An inode goes
when its last name does: `meta.Change.Unlink` removes names (a directory's
with everything below it) and drops the inodes left without one, releasing
their blocks and usage; `Delete` removes every name of an inode. Renames
move one name (`RenameUpdate.OldParent`/`OldName`). Every change to an
inode's names re-counts them into its `links` column after keeping the
record a snapshot can see, and a name a snapshot can see moves to
`names_history` when it goes, so snapshots show the names and link counts
they saw. A restore copies the names of one inode among its entries as names
of one copy. Lookups read the inode by a scalar subquery on the names table,
keyed by (directory, name), and do not read the root's record except for
"/".

NFS handles and FUSE nodes, which name inodes, stay valid while any of the
inode's names is inside the share (`Volume.PathIn`), never one in the
upload area. Once a caller has an entry's path, `Volume.StatID`, `StatAt`
and `AccessID` read the entry, a name in a folder, and the caller's rights
by id, as `Stat` and `Access` do by path, in one read.

### Symbolic links and extended attributes (ADR-0024)

A link is an inode of kind `Symlink` whose target is stored as given. Path
operations never follow one: `Stat` describes the link, `Open` refuses it
(`ErrSymlink`), and a link inside a path is not a directory, so nothing
follows a link by accident. `Volume.Resolve(root, path, followLast)` follows
them for SFTP, WebDAV and the web application: one name at a time, `..`
after a link going up from where it led, `..` in the path stopping at the
root, and a link that is absolute or climbs above the root not followed
(`ErrLinkOutside`, which matches `fs.ErrNotExist`); more than 40 links fail
with `ErrLoop`. NFS clients and the kernel under Samba resolve links
themselves, a name at a time.

Extended attributes live in the inode's record, so the history keeps them;
`SetXattr` and `RemoveXattr` read, change and write them in one transaction.
Only `user.*` names are stored, at most 64 KiB an entry (names, values and
a byte each), none on links.

### Locks and changes across protocols (ADR-0028)

`vfs` keeps every protocol's locks in one table per filesystem, in memory,
by file id (`locks.go`): byte ranges, shared or exclusive, and WebDAV's
write locks over a whole file, each owned by a protocol and a client in it,
with an optional expiry. An owner's own locks give way to its new ones and
split when part is unlocked, as POSIX locks do; `Lock` with wait waits for
those in the way. Reads, writes, truncation and truncating opens check the
range they touch against other protocols' locks -- an atomic load when
there are none anywhere -- and removes, recursive removes, renames and
in-place restores check the entry, or for a folder every locked file below
it. The actor's `Protocol` says whose locks bind it; adapters stamp their
grants with theirs (`adapter.Through`), and none means every lock binds.
Snapshots' files are never locked. Refusals are `vfs.ErrLockConflict`.

The FUSE mount (`adapter/fuse/locks.go`) takes Samba's POSIX locks into the
table, owned by the kernel's lock owner, and answers `F_GETLK` as I/O would;
a handle's locks go when it is released. WebDAV (`adapter/webdav/locks.go`)
keeps a lock table per volume, by volume path, and takes each lock on a file
in `vfs` too, moving it when another file comes to its path.

`vfs` tells of every change after it is made (`FS.Watch`, `Change`); the
server passes them on across pool opens (`WatchFiles`), and the mount tells
the kernel to drop what it cached of other protocols' changes -- attributes,
pages, names -- on a goroutine of its own. Samba keeps SMB2 leases
(`kernel oplocks` would turn them off); a share's `SMBNoCaching` gives its
clients none.

### Locks that last, NFS locks, changes told (ADR-0030)

Each lock carries who holds it and since when (`vfs.Lock.Holder`, `Since`),
and `FS.Locks` lists them all. Adapters save the locks that should outlive a
restart through `adapter.LockKeeper`: the server queues each record, writes
the queue every 200 ms into systemstore's `locks` table, and flushes it when
it closes; `Restore`, once at start, takes each protocol's back. WebDAV saves
its LOCK locks with their tokens (its own lock table, `webdav/locks.go`); NFS
each client process's locks on a file. `Server.Locks` resolves the files'
paths for administrators, and `ReleaseLock` releases through the protocol
that registered a releaser (`HandleRelease`): WebDAV and NFS. A record names
its volume in a `volume` member, which a rename rewrites (ADR-0052); in
memory, WebDAV, NFS and S3 keep locks by the volume's id.

NFS serves NLM 4 and NSM 1 on its port (`nfs/nlm.go`): over TCP through the
NFSv3 fork's `Programs` hook, over UDP beside it (`rpc.go`). A port mapper
(`portmap.go`, versions 2 to 4, TCP and UDP on 111) answers for the server's
services first and takes registrations from loopback only, keyed by
transport (tcp, udp, tcp6, udp6), so a client on the machine registers its
lock manager there. A lock that waits is taken by a goroutine and granted by
a GRANTED call, through the client's port mapper -- or straight to its
registration, for a client on this machine. NFS clients' locks are owned by
the client's name, process id and owner handle.

The FUSE mount replays other protocols' changes through itself
(`fuse/replay.go`): the change goroutine, locked to its thread, creates,
makes, links, renames, deletes or sets the times of a name through the mount
in each share the kernel knows the folder in, and the handlers answer that
thread's calls on those names without doing anything. `vfs.Change` says what
happened: `Removed`, `IsDir`, `Gone`, and `OldDir`/`OldName` for a rename,
one change.

### NFSv4.2 and 4.1 (ADR-0031)

`adapter/nfs/nfsv4` is a fork of tailscale/nfsv4, a read-only NFSv4.1 and
4.2 server, made to change files (`Writer`), take locks that conflict
(`Locker`), keep share reservations, carry extended attributes
(`Xattrer`) and ACLs, hold a grace period after a restart (`Grace`), and
drop an administrator's released locks (`RevokeLocks`). The NFS port routes
each connection by its first call (`demux.go`): NFS version 4 to the fork,
the rest to NFSv3.

`fs4.go` is the fork's FS. The pseudo-root (a handle of its own) lists the
shares the client's address may use; a share's handles are NFSv3's (share
and inode ids, the snapshot ones of ADR-0029), resolved and checked on
every request, once for all of a COMPOUND's operations (`handles4`,
ADR-0039); each share is an fsid of its own. GetAttr returns every
attribute but the ACL, which it reads only when asked, so a GETATTR after
PUTFH, LOOKUP or OPEN uses what they fetched (`nfsv4.AttrOmitter`). Reads and writes go
through NFSv3's open files. The change attribute hashes the entry's change
time (the inode's ctime, `vfs.Entry.ChangeTime`), modification time and
size. Folders list in id order, with ids as cookies. ACLs map entry for
entry, and an entry without one shows its mode as one. `locks4.go` keeps
NFSv4 locks in the lock table under owners hashed from the client's and
lock owner's names, saves them as "nfs4" records, holds them again at
start, and releases those not reclaimed when the grace period ends.

### S3 (ADR-0032)

`adapter/s3` embeds versitygw (`embedgw`), which does the protocol:
signatures in every form, chunked uploads and trailing checksums, XML and
S3's errors. TritonDrive supplies its account lookup (`keys.go`: access
keys from the server's `S3Directory`, not cached by the gateway) and its
storage backend:

- **Buckets and access.** The caller comes from the gateway's per-request
  account; their grants are asked for on every request, as the other
  adapters do. The bucket ACL the gateway checks is made from the grant:
  read for a read-only share; the caller's own for a writable one, as the
  gateway lets only owners list and abort multipart uploads. The volume's
  ACLs apply below, as the backend acts as the user.
- **Writes** go to the volume's upload area (`vfs.UploadArea`), hidden by
  the VFS on every path, with the MD5 and any checksum header checked as
  the body arrives; the S3 metadata is set there as the server; then
  `Volume.Place` moves the file where it belongs in one step, as if made
  there (that folder's group and inherited ACL, the rights making or
  replacing a file needs, other protocols' locks). A lock per path holds
  S3's If-Match and If-None-Match until the file lands.
- **Reads** follow links within the share, route the snapshots folder
  (`adapter.Route`), check other protocols' locks over the range, and
  stream the file as the client takes it.
- **Listings** are versitygw's walk over an `fs.FS` view of the share.
- **Multipart uploads** are a folder each in the upload area: a record, a
  staging file holding the parts of the upload's common size at their
  places, put in place at Complete without a copy, and the parts of other
  sizes, copied in at Complete (ADR-0035).
- **The sweep** clears, hourly, multipart uploads after 7 days and single
  uploads an interruption left behind after a day.
- **Buckets made over S3** (`buckets.go`, ADR-0072) are the Directory's:
  `MakeBucket` makes a share on a new folder in the place set for them,
  `DeleteBucket` removes an empty one, and the bucket's tags and CORS
  rules are kept with the share. The Directory decides who may; the
  backend turns its answers into S3's errors and clears a deleted bucket's
  multipart uploads. CORS rules come in the request's buffer, which
  fasthttp reuses, so they are copied before they are kept. A browser's
  unsigned preflight gets a bucket ACL that grants nothing, so versitygw
  can answer it from the rules, which the Directory serves from memory.
- **Versioning** (`versions.go`, ADR-0073) is a share's setting, carried
  in its grants. With it on, an S3 write or delete keeps the file it
  replaces in the volume's versions area (`vfs/versions.go`) as a copy
  sharing its blocks, in a folder mirroring the file's path, under its
  place in the order, a letter for a version or a delete marker, and its
  version id; the current object's id is in its metadata. The listing
  walks the share's folders and the area's together, so keys that only
  versions have left are listed. Deleting the current version or the
  latest delete marker puts the version before it back, keeping its owner
  and ACL.
- **Object Lock** (`locks.go`, `vfs/retention.go`, ADR-0074) is a
  share's setting, versitygw's configuration as it encodes it, carried in
  its grants. A version's retention and legal hold are a reserved extended
  attribute of its file, set on the staged file before it is put in place.
  The volume enforces them, so every protocol does: `mayChange` refuses a
  change to a locked file's data or name, `mayReplace` its replacement,
  unless S3 just kept it as a version, and `mayRetire` a restore over a
  folder holding one. Writes logged before a lock are merged first; ones
  after it are dropped. Deleting a share or volume walks its files for
  compliance retentions.
- **Bucket policies** (`policy.go`, ADR-0076) are a share's setting, with
  who set it. versitygw checks them; the backend answers `GetBucketPolicy`
  for any name, and its key service gives each account the user's ARN
  and resolves principals to users. Grants still decide what is served,
  so a policy only takes away. An unsigned request versitygw lets through
  for a public bucket gets an empty ACL and the share as the policy's
  setter has it, read-only; the server answers only while public buckets
  are on.
- **Lifecycle rules** (`lifecycle.go`, `expire.go`, ADR-0075) are a
  share's setting, kept as JSON. versitygw routes the calls to
  `NotImplemented` after its checks; a middleware answers them in its
  place. `Backend.Expire` runs on the gateway's backend at start and daily:
  for each bucket, as the System actor, it walks the share and the keys
  only versions have left, deletes current objects through `delete` (a
  delete marker when versioning is on), and earlier versions and lone
  markers through `RemoveVersion`, which Object Lock refuses. A version
  stopped being current when the next one was made: its own kept time, or
  for a marker the time of the version after it.
- **Object tags** (`tags.go`) are an extended attribute of their own, set
  on the staged file with the metadata, and kept when the file changes
  over another protocol.

### Disks (`vfs/disks.go`, `adapter/nvme`; ADR-0056)

- **In the volume.** `Volume.CreateDisk(key, size)` makes a folder in the
  hidden area `.tritondrive-disks`, its geometry -- format, size, piece
  size -- in an attribute; `OpenDisk` returns a `vfs.Disk`; `DeleteDisk`
  removes the folder. The key is the disk's UUID, which the control plane
  gives. A piece is named by its number, and made, its whole size with
  every block a hole, when first written, so a write to part of a block
  is a patch (ADR-0054).
- **Reads and writes.** `Disk.ReadAt`, `WriteAt` (with FUA), `Flush` and
  `Zero` split a range across pieces. Up to 256 pieces stay open; the
  least recently used close in the background, which commits them.
  `Flush` syncs every piece written since the last, their syncs sharing
  the write log's fsyncs. A piece never made reads as zeros; zeroing a
  whole block makes it a hole.
- **Locked.** A locked private volume refuses `OpenDisk`, `CreateDisk` and
  `DeleteDisk`, and an open disk's reads and writes, with
  `ErrVolumeLocked`. The server lets go of a volume's disks in use before
  it locks the volume, so what they hold is written first.
- **The target.** `adapter/nvme` speaks NVMe/TCP: PDUs and digests
  (`pdu.go`, `conn.go`), controllers and admin commands (`ctrl.go`,
  `identify.go`), I/O (`io.go`). An I/O queue's commands run at once, each
  on its own goroutine; R2T asks for a write's data past the capsule. A
  controller ends at a disconnect, a shutdown or a keep-alive running
  out, closing its disk, which commits what it buffers.
- **The control plane** (`server/disks.go`) keeps the records, answers
  `HostDisks(host, addr)` -- the disks a machine may use, with their
  volumes -- and learns who uses each through `DiskUsers`, the adapter's
  `Connections` and `Release`. Each change notifies `Changed()`; the
  adapter then checks every controller's access again and ends those
  that lost it.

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
| The write log (ADR-0054): records read back after a reopen unless merged, a torn tail dropped, segments deleted once merged, waiters sharing an fsync, a broken log refusing; a record opening only for its file and place | `writelog.TestReopenReturnsWhatIsNotMerged`, `TestTornTailIsDropped`, `TestSegmentsGoOnceMerged`, `TestWaitersShareAnFsync`, `TestBrokenLogRefuses`, `crypto.TestRecordsOpenOnlyForTheirFileAndPlace` |
| Logged writes (ADR-0054): read by every handle at once; back after a crash, and not over a later commit; held by a snapshot; a time set after them kept; of a deleted file, before and after a crash, going nowhere; patches loading nothing; truncation; many writers on one handle; the cap; a lost block's writes dropped. Every vfs test runs again with the log (`make test-writelog`) | `vfs.TestLoggedSyncIsReadEverywhere`, `TestLoggedWritesSurviveACrash`, `TestCommitAfterLoggedWriteWins`, `TestSnapshotHoldsLoggedWrites`, `TestTimeSetAfterLoggedWriteStays`, `TestLoggedWritesOfADeletedFileGoNowhere`, `TestLoggedWritesOfAFileDeletedBeforeACrash`, `TestPatchesLoadNothing`, `TestTruncateAfterLoggedWrites`, `TestManyWritersShareAHandle`, `TestLogTakesNothingPastItsCap`, `TestMergeDropsWhatALostBlockHad` |
| Synced 4 KiB writes by four handles on one file, committed and logged | `vfs.BenchmarkSyncedSmallWrites` |
| Saves (ADR-0067): a sync, flush and close wait for the pool, with the file free meanwhile; nothing new or a read-only handle waits for nothing; faster saves per volume, kept in the namespace; a save giving up after `SaveWait`, the next waiting again; a commit that is not a save; saves on a shared handle; a folder's sync; an upload put in place waits for its name | `vfs.TestSavesWaitForTheClouds`, `TestFastSaves`, `TestSaveGivesUp`, `TestCommitIsNoSave`, `TestSharedHandleSaves`, `TestFolderSave`, `TestUploadWaitsForItsName`, `metatest` SetFastSaves |
| WebDAV: auth, read-write and read-only shares, range GET, MOVE/COPY/LOCK, confinement | `webdav.TestAuthenticationAndShares`, `TestReadWriteShare`, `TestReadOnlyShare`, `TestShareIsConfinedToItsFolder`, `TestFileSystemDirect` |
| SFTP: sign-in, share listing, every operation, read-only, confinement, revocation, quota errors, shutdown | `sftp.TestSignIn`, `TestTopDirectoryListsShares`, `TestFileOperations`, `TestReadOnlyShareAndConfinement`, `TestQuotaErrorReachesClient`, `TestServerLifecycle` |
| The whole system through WebDAV and SFTP across a restart | `tritond.TestNASEndToEnd` |
| File ids survive renames, `PathOf` finds them, deleted and foreign ids are not found; inode ids are never reused, across a deletion, a dropped volume, a reopen and the schema migration | `vfs.TestPathOf`, `metatest` InodeIDsAreNeverReused, `sqlitemeta.TestInodeIDsSurviveMigration` |
| NFS: MOUNT and every request check the client's address; revoking stops a mounted client; unknown shares and subfolders refused | `nfs.TestMountAndAccessOnEveryRequest` |
| NFS: create, write, read back, mkdir, rename, readdirplus, rmdir of a full directory refused, no way out of the share | `nfs.TestFilesAndDirectories` |
| NFS: unstable writes wait for COMMIT, gather into whole blocks, are seen by the client before; stable writes stored at once; the verifier changes on restart; idle files committed | `nfs.TestUnstableWritesWaitForCommit`, `TestIdleFilesAreCommitted` |
| NFS: an entry read before a write through the open file keeps the file open, with and without the write log; a change made elsewhere opens it again (ADR-0054) | `nfs.TestEntryFromBeforeAWriteKeepsTheFileOpen` |
| NFSv3 requests at once (ADR-0055): replies as each ends, past one that waits; at most 128 being handled; the lock manager's calls in order; a wait for the requests being handled once the server's context ends; a record too large closing the connection. 64 stable WRITEs sent together on one connection, each answered without attributes from before, all in the file, committed or logged | `nfsv3.TestRequestsAnsweredAsTheyEnd`, `TestRequestsInFlightAreCapped`, `TestOtherProgramsAnsweredInOrder`, `TestTrackCountsRequests`, `TestOversizedRecordClosesTheConnection`; `nfs.TestNFSv3WritesOfOneConnectionAtOnce` |
| NFS: handles follow renames and restarts, go stale outside the share or when deleted; forged and garbage handles refused | `nfs.TestHandles` |
| NFS: ACCESS and owners as kernel clients need them; read-only shares; exclusive create; quota and NOTEMPTY errors | `nfs.TestAccessAndOwner`, `TestReadOnlyShare`, `TestExclusiveCreateAndErrors` |
| FUSE: reading, writing, the tree, truncation, times; nothing outside the share | `fuse.TestReadWriteAndTree` |
| FUSE: read-only users, callers without a user, and root's metadata-only access | `fuse.TestReadOnlyAndUnknownCallers` |
| FUSE: access checked on every request, open files included; renames elsewhere followed; full volumes; writes of files held open stored; children never inherit the device | `fuse.TestAccessIsCheckedOnEveryRequest`, `TestRenamedElsewhere`, `TestFullVolume`, `TestFilesHeldOpenAreStored`, `TestChildrenDoNotInheritTheDevice` |
| SMB: smb.conf, the password file, the user map and the accounts, from users and shares | `smb.TestRenderConf`, `TestRenderAccounts` |
| SMB through Samba: read-write and read-only users, wrong passwords, root, SMB2 refused, sessions encrypted, revocation, a password change ends live sessions, so does write access given to a reader; new shares reach connected clients, and ones made while Samba is told of another change | `smb.TestSMBReadWrite`, `TestSMBRefusals`, `TestSMBPasswordChange`, `TestSMBWriteGivenWhileConnected`, `TestSMBShareMadeWhileConnected`, `TestChangeWhileUpdating` |
| Samba's RPC servers (ADR-0027): each user's share list, a share added later; users' and groups' names to SIDs and back, the SIDs ACLs carry; a killed server started again | `smb.TestSMBShareListAndNames` |
| Snapshots in every driver: views of earlier generations (changed, moved, deleted and unchanged entries, directory times), history kept once per generation, references equal records, deletion in any order releases exactly what only it kept, locks, restores (copy, in place, whole volume, root as a folder; clashes, quota, other volumes refused), dropping a volume with snapshots, snapshots taken while writers create, move, delete and recreate files | `metatest` VolumeSnapshotViews, VolumeSnapshotDeletion, VolumeSnapshotLocks, VolumeSnapshotRestore, DropVolumeWithSnapshots, SnapshotsWhileWriting |
| Snapshots of a namespace upgraded from before them: default schedule, earlier entries kept | `sqlitemeta.TestSnapshotsOfAnUpgradedNamespace` |
| Snapshot views through real encryption: old contents and tree, paths, every change refused; space only snapshots hold; purge keeps their blocks until the snapshot goes; buffered writes not included | `vfs.TestSnapshotViews`, `TestSnapshotKeepsBlocksUntilDeleted`, `TestSnapshotHoldsCommittedData` |
| Restores: copies named after the snapshot keeping extensions, folders and the whole volume in place, an undo snapshot first, nothing uploaded, quota | `vfs.TestRestore`, `TestRestoreRespectsQuota`, `TestRestoredName` |
| Schedule over three days: what each period keeps, manual and locked snapshots left alone, schedule off, time zones; policy limits; locks hold against lowering and volume deletion | `vfs.TestSchedule`, `TestScheduleTimeZone`, `TestSnapshotLocksAndPolicy` |
| Cost of snapshots on writes | `vfs.BenchmarkOverwrite` |
| Snapshots through the FUSE mount: hidden, read-only, the share's folder only, root resolves only, grants on every read, newer shares and deleted snapshots | `fuse.TestSnapshots` |
| Snapshots over every protocol (ADR-0029): paths routed to a snapshot's read-only view, unknown snapshots and those older than the share's folder, newest first, the permissions files had then | `adapter.TestRoute` |
| Snapshots over WebDAV, SFTP and NFS: the folder hidden from listings, its snapshots listed, old content read, every change refused (403, permission denied, NFS3ERR_ROFS), a file copied out with WebDAV's COPY, deleted snapshots gone; NFS file ids and modes, open files kept apart from the live file's, handles across a restart and stale once the snapshot goes | `webdav.TestSnapshotsOverWebDAV`, `sftp.TestSnapshotsOverSFTP`, `nfs.TestSnapshotsOverNFS` |
| Previous Versions through Samba: listed for a file, readable by @GMT path, read-only | `smb.TestSMBPreviousVersions`, `TestRenderConf` |
| Links and attributes in every driver: links stored and listed, no quota; attributes set, created, replaced, removed, bounded, moved and deleted with their entry; snapshots and restores keep both; concurrent changes lose nothing; an upgrade from schema 1; the column's encoding and damaged bytes | `metatest` SymbolicLinks, ExtendedAttributes, LinksAndAttributesInSnapshots, ConcurrentXattrs; `sqlitemeta.TestLinksAndAttributesInAnUpgradedNamespace`, `TestXattrEncoding` |
| Links never followed by path operations; Readlink; bad targets; chmod and chtimes of a link; rename and removal of the link itself | `vfs.TestSymlinks` |
| Resolving: relative, absolute and dangling links, `..` after a link, chains to 40 and loops, links out of the root, missing and non-directory elements, snapshot views | `vfs.TestResolve` |
| Attributes: user.* only, name limits, room, links, snapshots read-only, restore | `vfs.TestExtendedAttributes` |
| FUSE: links made, read and followed by the kernel, none out of the caller's shares; attributes with getfattr and setfattr, sizes asked first, grants, room, snapshots read-only; setxattr's create and replace flags; security.* never there | `fuse.TestSymlinks`, `TestExtendedAttributes`, `TestSetxattrFlags` |
| Samba: links followed inside the share only; DOS attributes, a Windows stream, Finder info and a resource fork kept, the fork's `._` file hidden from SMB | `smb.TestSMBLinks`, `TestSMBAttributes` |
| NFS: FSINFO says symbolic links and no hard ones; SYMLINK, READLINK, link attributes; read-only shares | `nfs.TestSymlinks` |
| SFTP: symlink, readlink and lstat; stat, open, listing and creation through links; none out of the share; rename and removal of the link itself; read-only users | `sftp.TestSymlinks` |
| The ACL model: entries in order, deny before allow, the owner's implicit rights, inheritance to files and folders (one level, inherit only, CREATOR OWNER), owner entries kept for their user, Samba's rewrite without inherited marks, the encodings and Samba's (from Samba 4.17's own bytes) | `acl.TestGranted`, `TestInherit`, `TestNormalize`, `TestDropsOnlyInherited`, `TestEncoding`, `TestSamba` |
| Owners and ACLs in every driver: made with the inode, read everywhere, stored once and counted, removed with their last use (live, history, a dropped volume), kept by snapshots and restores, changed concurrently with snapshots; an upgrade from schema 5 | `metatest` Owners, OwnersInSnapshots, ConcurrentOwners; `sqlitemeta.TestOwnersFromSchemaFive` |
| vfs: the rights every operation needs, no ACL letting everyone in, deny entries, the owner's implicit rights, inheritance (MkdirAll's folders, files, links), delete and delete-child, rename and link rights, chown's rules, replacing a tree's ACLs, snapshots read with their ACLs, restores only by the server | `vfs.TestNoACL`, `TestACLChecks`, `TestDenyAndOwner`, `TestInheritance`, `TestDeleteRights`, `TestRenameAndLinkRights`, `TestChown`, `TestSetACLTree`, `TestACLsInSnapshots` |
| FUSE, Samba, NFS, SFTP, WebDAV: owners shown, ACLs held to for each user, Samba's ACL attribute read and written, smbcacls setting ACLs Samba and the volume both enforce, inheritance marks kept, taking ownership, NFS ACCESS and chown | `fuse.TestOwnersAndACLs`, `smb.TestSMBACLs`, `nfs.TestOwnersAndACLs`, `sftp.TestOwnersAndACLs`, `webdav.TestACLs` |
| Hard links in every driver: names added, counted, removed one at a time and by directory, the last taking the file; renames of one name; snapshots seeing the names they saw, restores keeping them together; linking while writing and snapshotting; the link count matching the names after every case that checks references; upgrades from schema 4 with snapshot history, and from an empty namespace | `metatest` HardLinks, RenamingLinks, HardLinksInSnapshots, ConcurrentLinks (and `checkLinks`); `sqlitemeta.TestNamesFromSchemaFour`, `TestIDsGoOnAfterUpgradingAnEmptyNamespace`, `TestDeletedSnapshotsLeaveNoNames` |
| vfs: Link, one file through both names, quota once, PathsOf and PathIn (a folder whose name starts with another's is not in it), renames of one name, removal by name and by folder; snapshots and restore | `vfs.TestHardLinks`, `TestHardLinksInSnapshots` |
| FUSE: `ln`, link counts and one inode number, writes through either name, readers and other shares refused, snapshots read-only; a file named in two shares; a file moved out of the share unreadable through a descriptor opened before | `fuse.TestHardLinks`, `TestMovedOutWhileOpen` |
| Samba, NFS, SFTP, WebDAV: smbclient's hardlink; LINK, link counts and NFS3ERR_XDEV across shares; OpenSSH's hard link extension, in one share; each name a file | `smb.TestSMBHardLinks`, `nfs.TestHardLinks`, `sftp.TestHardLinks`, `webdav.TestHardLinks` |
| WebDAV: links followed for GET, PROPFIND and PUT; those leading nowhere left out; DELETE and MOVE act on the link | `webdav.TestSymlinks` |
| The lock manager: shared and exclusive conflicts, an owner's locks giving way and splitting, WebDAV's lock against all, waiting (woken, and ended by its context), expiry, what a test reports, snapshots unlocked, concurrent lockers under the race detector | `vfs.TestLockConflicts`, `TestLockWait`, `TestLockExpiry`, `TestTestLock`, `TestSnapshotsIgnoreLocks`, `TestLocksConcurrently` |
| Locks binding other protocols in `vfs`: reads and writes in and beside a range, truncation and truncating opens, removes and renames, folders holding a locked file, a hard link's other name, the lock's own protocol free; changes told with their protocol, refused ones not | `vfs.TestLocksBindOtherProtocols`, `TestLocksInFolders`, `TestChanges` |
| The mount: POSIX and open file description locks binding other protocols, `F_GETLK` as Samba asks, locks going with their file, mount clients' locks conflicting as POSIX ones, a WebDAV lock refusing the mount's writes, locks and deletes; other protocols' changes, names and deletions shown at once with hour-long caches, the mount's own left alone | `fuse.TestLocksThroughTheMount`, `TestOtherProtocolsChangesShowAtOnce` |
| Samba: an SMB client's byte-range lock refusing another protocol's reads, another user's overlapping lock and deny-write open refused, a WebDAV lock refusing SMB locks and writes but not reads; leases, and none on a share with caching off | `smb.TestLocksAcrossProtocols`, `TestClientCaching`, `TestRenderConf` |
| WebDAV: its locks binding other protocols, another protocol's lock refusing WebDAV locks, writes, deletes, moves and downloads with 423, locks shared by the shares of a volume, a lock on nothing, a lock following a file moved onto its path, folder locks WebDAV's own | `webdav.TestWebDAVLocksBindOtherProtocols`, `TestWebDAVLocksAcrossShares`, `TestWebDAVLockFollowsItsPath` |
| NFS and SFTP held to other protocols' locks: reads, writes, renames and deletes refused with NFS3ERR_ACCES and permission denied | `nfs.TestOtherProtocolsLocks`, `sftp.TestOtherProtocolsLocks` |
| Lock records (ADR-0030): saved, replaced, listed by protocol, deleted | `sqlitesystem.TestConformance` (`systemtest` Locks) |
| WebDAV locks across a restart: LOCK's locks saved and a request's not, held again with their tokens and times, binding other protocols, released by an administrator; expired ones and those of deleted volumes forgotten | `webdav.TestWebDAVLocksAcrossRestarts`, `TestWebDAVLocksExpiredOrGone` |
| NLM over the wire: test, lock, unlock, cancel, the MSG variants, shared and exclusive locks among clients and against other protocols, locks on snapshots; waiting locks granted by callback, refused callbacks undone; NSM: a reboot freeing a client's locks; saved locks held again after a restart, over UDP too; the port mapper over TCP and UDP, versions 2 to 4, registrations from this machine, never shadowing the server's own | `nfs.TestNLMLocks`, `TestNLMWaitingLocks`, `TestNLMRebootsAndRestarts`, `TestPortmapper` |
| Linux's NFS client mounted without nolock: its locks refusing other protocols, theirs refusing it, a waited lock granted by callback | `nfs.TestKernelClientLocks` (shares service) |
| Guards (ADR-0043): every change to a volume made between its guards' call and done, naming the inodes it touches; a deleted volume guarding all; a change its guard refuses not made, a commit made | `vfs.TestGuards`, `vfs.TestGuardFails`, `server.TestGuardFiles` |
| NFSv4 lock notices and read delegations (ADR-0043): a waiting client told when another protocol's or client's lock goes or lapses; delegations granted to read only, kept by file across shares, refused to write, while another client writes, for snapshots, reclaims and soon after a recall; recalled at once for changes over SMB, WebDAV, SFTP, NFSv3, another NFSv4 client, a restore and a volume deleted, not for the client's own; revoked 5 s after a recall not answered. Linux's client: a waiting lock taken at once, files read again without asking, a change over SMB seen at once, a delegation across a restart | `nfs.TestNFSv4LockNotices`, `TestNFSv4Delegations`, `TestNFSv4DelegationsRecalled`, `TestNFSv4DelegationsGuard`, `nfsv4.TestDelegationRacesAChange`, `tritond.TestNFSv4DelegationsServed`, `nfs.TestKernelNFSv4LockNotices`, `TestKernelNFSv4Delegations`, `TestKernelNFSv4DelegationsAcrossRestarts` (shares service) |
| Master key rotation (ADR-0044): every file version's data key re-wrapped, live and kept for snapshots, no block stored, every file and snapshot read with the new key alone; writers committing throughout; a file key taken before the switch and published after; the store's versions listed and replaced in place, refused when stale or naming other blocks | `vfs.TestRewrapKeys`, `TestRewrapKeysWhileWriting`, `TestRewrapKeysCommitAcrossTheSwitch`, `metatest`'s `ReplacingContent` |
| Private volumes (ADR-0045): every read and change of a locked volume refused, through open handles too, while its snapshots go on and other volumes and a master key rotation leave it alone; locked after a restart and opened only by its key; its key changed while writers go on, a restart in between opening with both; a volume made private after the fact | `vfs.TestPrivateVolume`, `TestVolumeKeyChange`, `TestMakeVolumePrivate`, `metatest`'s volumes |
| NFS and a locked private volume (ADR-0046): GETATTR and LOOKUP refused `ACCES`; a share whose clients wait answered `NFS3ERR_JUKEBOX` and `NFS4ERR_DELAY`, the same handles working once the volume is open | `nfs.TestLockedVolume` |
| The CSI driver (ADR-0047): a pod's first call opens the volume and mounts the share, kubelet's calls after open it again and leave the mount; unpublishing unmounts it and removes the folder; a wrong or replaced token, a volume the account holds no key to, a share it is not a member of and TritonDrive out of reach refused with what kubelet shows, the pod's mount kept; a PersistentVolume's mistakes refused before TritonDrive is asked; mount options, read-only, the NFS server, a private CA, no redirects; the mount table read; csi-sanity's identity and node tests | `tritondrive-csi/driver`: `TestPublish`, `TestPublishRefused`, `TestPublishArguments`, `TestPrivateCA`, `TestRedirect`, `TestMountTable`, `TestSanity`; the bench's k8s suite |
| NFSv4 at the wire: the pseudo-root by client address, NFSv3's handles, stale ones once a share is taken away; files made by OPEN, unstable writes, COMMIT, SETATTR (over unstable writes too), folders, links, renames, removals, change attributes; exclusive, guarded and unchecked creates, a resent exclusive create, truncating opens; share reservations, OPENMODE; locks refused by an NFSv4 owner, NLM's and another protocol's holder, FREE_STATEID with locks held, NO_GRACE; extended attributes, pages of names, none over 4.1; read-only shares, ACCESS, a refused SETATTR's attributes; leases; saved locks held again, reclaimed, the grace period ended by RECLAIM_COMPLETE, locks not reclaimed released; listings in pages while names go | `nfs.TestNFSv4Shares`, `TestNFSv4Changes`, `TestNFSv4Creates`, `TestNFSv4ShareReservations`, `TestNFSv4Locks`, `TestNFSv4ExtendedAttributes`, `TestNFSv4ReadOnly`, `TestNFSv4LeasesAndGrace`, `TestNFSv4ListingPages` |
| Linux's NFSv4 client at 4.2 and 4.1: files, folders, links, truncation, changes elsewhere, extended attributes both ways (none at 4.1), read-only shares; snapshots; locks binding and bound by other protocols and NLM, reads and writes refused under SMB's; a lock across a restart, reclaimed, released by an administrator; nfs4_getfacl and nfs4_setfacl | `nfs.TestKernelNFSv4Files`, `TestKernelNFSv4Snapshots`, `TestKernelNFSv4Locks`, `TestKernelNFSv4LocksAcrossRestarts`, `TestKernelNFSv4ACLs` (shares service) |
| Answers from memory (ADR-0039): the control plane's answers dropped at every change, each kind reaching the next request; a file's paths in one read; a listed folder answering as the volume does, for readers with different rights, and spoiled by the changes that make it wrong; the mount's folders kept by reader, dropped at changes through every protocol and its own, and kept across the volume opened again | `server.TestAccessCache`, `TestShareAccessChangesAtOnce`, `metatest` NamesUp, `vfs.TestFolderAnswersAsTheVolume`, `TestFolderSpoiled`, `fuse.TestListedFolders`, `TestFoldersNeedChanges`, `TestFoldersKept` |
| NFS listings (ADR-0039): every name once, in pages of several sizes within the client's limits, from one read kept while the client pages, for its reader only; NFSv3's verifiers; NFSv4 pages going on after a listing is dropped; a listing's short first page with attributes; Linux's NFS 3 and 4.2 clients running find over a folder without looking its files up | `nfs.TestListingInPages`, `TestListingVerifiers`, `TestListingFirstPagePlus`, `TestNFSv4ListingInPages`, `nfsv4.TestReadDirFirstPageWithHandles`; `nfs.TestKernelFindNFS3`, `TestKernelFindNFSv42` (shares service) |
| NFS entries by id (ADR-0039): StatID, StatAt and AccessID answering as Stat and Access, for readers with different rights, in the live volume and a snapshot's view, and failing as they do; no handle reaching the upload area; a lookup, a check again and a read of an open file reading the same of the store six folders down as at the top, finding the handle's path once a request; a COMPOUND renaming onto a name it looked up; a request forgetting where entries are when it removes or renames; GETATTR reusing PUTFH's and LOOKUP's attributes, and fetching an ACL they lack | `vfs.TestStatByID`, `TestUploadAreaHidden`, `nfs.TestNFSv4ReadsByID`, `TestNFSv3ReadsByID`, `TestNFSv4NamesChangedInACompound`, `TestShareFSForgetsNames`, `nfsv4.TestAttrOmitter` |
| The fork's sessions, COMPOUND, attributes and reply cache, as upstream tests them | `nfsv4` package tests |
| Changes told through the mount: files and folders made, renamed, moved away and here, changed (known to the kernel or not), deleted (known or not), links made and dropped, each once; the mount's own not again; nothing changed by replaying; a replay's answers for its own thread only | `fuse.TestOtherProtocolsChangesAreTold`, `TestReplayAnswersOnlyItsThread` |
| Change notifications through Samba: an SMB client watching a folder told of files made, changed, renamed and deleted, folders made, over another protocol | `smb.TestChangeNotifications` |
| Lock holders: SMB locks named for their user | `fuse.TestLocksThroughTheMount` |
| The upload area: no path reaches it over any operation, in the live volume or snapshots; removing everything and restoring the whole volume leave it; Place puts a file where it belongs with that folder's group and inherited ACL, needs the rights making or replacing a file needs, exclusively when asked, and is held to other protocols' locks | `vfs.TestUploadAreaHidden`, `TestPlace`, `TestPlaceHeldToLocks` |
| S3 with the AWS SDK over HTTPS, its trailing checksums included: objects as files owned by the user; ranges, HEAD, If-Match and If-None-Match on reads and writes; a wrong checksum refused and nothing stored; rclone's mtime; keys a file system can't hold; folders; listings in S3's order, with delimiters, pages and version 1; copies keeping or replacing metadata; deletes pruning emptied folders; batch deletes; share metrics | `s3.TestObjects` |
| S3 access: buckets per user, read-only grants, another user's share, ACLs inside a share, wrong and unknown keys, a key deleted and access revoked at once | `s3.TestAccess` |
| S3 multipart: minio-go's chunk-signed streamed upload; parts by the AWS SDK, a part sent again, ListParts and ListMultipartUploads, order, ETag and size checks, a part copied from an object, abort, a read-only user refused; unfinished uploads swept. Parts of one size written in place, sent at once, completed without a copy; other uploads copied from the staging file; a part sent again in place; a failed condition leaving the upload to complete again (ADR-0035) | `s3.TestMultipart`, `s3.TestMultipartInPlace` |
| S3 buckets (ADR-0072): made by an allowed user, refused to others; strict names, names and folders taken, public ACLs and other regions refused; deleted when empty, with their unfinished uploads; the new-bucket place, the user switch, makers, administrators and the audit log; object tags on uploads, multipart uploads and copies, kept over other protocols' changes; bucket tags; CORS rules answering browsers' preflights and the page's requests | `s3.TestBuckets`, `s3.TestObjectTags`, `s3.TestBucketTagsAndCORS`, `server.TestBuckets`, `httpapi.TestBucketRoutes` |
| S3 versioning (ADR-0073): turned on and suspended by the maker or an administrator; writes, copies and multipart uploads keeping what they replace, without storing a block; ids, the null version, delete markers; old versions read, copied and tagged with their file's rights; deleting versions and markers putting the one before back; changes over other protocols making the null version; listings with prefixes, delimiters and pages; buckets with versions not deleted | `vfs.TestKeepVersion`, `vfs.TestKeptVersionsSurviveTheFile`, `s3.TestVersioning`, `s3.TestVersioningSuspended`, `s3.TestListObjectVersions`, `s3.TestVersionRights`, `server.TestBucketVersioning` |
| S3 Object Lock (ADR-0074): buckets made with it or given it, by the maker or an administrator, only with versioning, which then stays on; retentions and legal holds on writes, copies, multipart uploads and later, and the bucket's default; governance and compliance rules, no bypass over S3; a locked file unchanged over every protocol and by restores, its open handles stopped; copies not locked; administrators lifting governance; buckets and volumes kept by compliance | `vfs.TestRetentionKeepsAFile`, `vfs.TestRetentionRules`, `vfs.TestRetentionStopsOpenHandles`, `vfs.TestRetainedVersions`, `vfs.TestEndGovernance`, `s3.TestObjectLock`, `s3.TestObjectLockDefaults`, `server.TestBucketObjectLock`, `httpapi.TestRetainedFiles` |
| S3 bucket policies (ADR-0076): set by the maker or an administrator, who can always remove them; principals checked; denies by user and address; allows opening tags to readers but giving no one a share; public buckets only while on, reads only, as who set the policy, nothing once off; the switch and audit entries | `s3.TestBucketPolicy`, `s3.TestPublicBucket`, `server.TestBucketPolicy`, `httpapi.TestBucketRoutes` |
| S3 lifecycle rules (ADR-0075): set, read and removed by the maker or an administrator; every invalid rule and transitions refused; objects expired by prefix, tag and size, by days or date, a copied-in file waiting; earlier versions expired after their days, the newest kept; lone delete markers and unfinished uploads cleared; locked versions kept; audit entries | `s3.TestLifecycleRules`, `s3.TestLifecycleExpires`, `s3.TestLifecycleVersions`, `server.TestBucketLifecycle` |
| S3 and other protocols: files written over SMB read with opaque ETags, an S3 object changed over SMB loses its ETag, SMB's lock refusing S3's writes, reads and deletes, links within the share only, the upload area hidden | `s3.TestAcrossProtocols` |
| S3 and snapshots: hidden from root listings, listed and read by prefix, writes and deletes refused, a file copied out | `s3.TestSnapshots` |
| Changing a volume (ADR-0052): its profile and name changed, open volumes seeing both, the old name free; a locked private volume's blocks listed; a WebDAV lock held through a rename | `vfs.TestChangeVolume`, `TestVolumeBlocksOfALockedVolume`, `webdav.TestWebDAVLocksAcrossARename`; the bench's `TestSmokeVolumeRenamed` |
| Disks (ADR-0056): pieces of whole blocks and sectors; the area hidden; writes across pieces read back, a piece never written reading as zeros and never made; writes buffered until a flush or FUA; zeroing giving blocks back; pieces closing past the cap; deleting; snapshots keeping a disk; a locked private volume refusing its disks and an open one's reads and writes, which read back once it opens | `vfs.TestDiskPieceSize`, `TestNewFilesBlockSizes`, `TestDiskHidden`, `TestDiskReadWrite`, `TestDiskFlush`, `TestDiskZero`, `TestDiskPiecesClose`, `TestDiskDelete`, `TestDiskInSnapshots`, `TestDiskOfALockedVolume` |
| NVMe/TCP (ADR-0056): Identify as Linux expects; writes in the capsule and through R2T, across pieces, with and without digests; commands at once; trimming; writes never flushed committed at shutdown; one machine at a time; a machine told to try again while the disk's volume is locked, and connecting once it opens; a machine that lost access disconnected; keep-alive running out; discovery's log. Linux's own client making a file system, writing, trimming, and finding its files after connecting again | `nvme.TestIdentify`, `TestReadWrite`, `TestCommandsAtOnce`, `TestTrim`, `TestShutdownCommits`, `TestOneMachineAtATime`, `TestLockedVolume`, `TestAccessLost`, `TestKeepAliveRunsOut`, `TestDiscovery`, `TestKernelDisk` (service `disks`) |
