# ADR-0028: Locks and caches across protocols

**Status:** Accepted — 2026-11-28. Amends ADR-0020, whose locks held within
one protocol only (`posix locking = no`, a WebDAV lock table per share);
and ADR-0027, whose Samba run directory was 0700. Amended by ADR-0030:
WebDAV and NFS locks are saved and outlive a restart, NFS clients lock (NLM
and a port mapper), WebDAV keeps a lock table of its own, and other
protocols' changes -- deletions included -- are replayed through the mount
so Samba tells SMB clients of them.

## Context

One file can be open over SMB, WebDAV, SFTP, NFS and the web app at once.
Until now each protocol kept its own locks. Samba kept SMB clients'
byte-range locks to itself, x/net/webdav kept a lock table per share, and
NFS clients mount with locks off. A range Word locked over SMB did not stop
a WebDAV, SFTP or web-app writer, and a WebDAV lock did not stop SMB
writers. Two shares of one folder had separate WebDAV lock tables.

Caches had the same gap. The FUSE mount lets the kernel keep names and
attributes for a second (`CacheFor`). After another protocol changed a
file, Samba could serve the old size for up to that second, cutting a fresh
read short, or still serve a deleted name. SMB clients cache too, through
leases. Samba revokes a lease only when it learns of a conflicting open:
from its own clients, or from the kernel through `kernel oplocks`
(`F_SETLEASE`), when another process opens the file.

A trial run on a copy, with Samba 4.17 over the mount, found the following.

- **Byte-range locks.** With `posix locking = yes`, SMB2 byte-range locks
  reach the mount as POSIX locks (open file description locks), carrying the
  kernel's lock owner, with inclusive ranges. A refusal (`EAGAIN`) makes
  Samba refuse the SMB lock. Before any read or write a lease does not
  cover, Samba asks the mount (`F_GETLK`) whether a lock is in the way.
- **Leases.** `F_SETLEASE` works on a FUSE file, and when another process
  opens it through the mount, a lease break starts. Samba's `kernel
  oplocks` needs CAP_LEASE, which Docker's default capabilities lack. But
  while `kernel oplocks` is on, for the server or for a share, Samba grants
  no SMB2 lease at all. An impacket client asking for a read, write and
  handle lease got none, against state 7 with it off. Only old-style
  oplocks could be broken this way, and Windows and macOS clients ask for
  leases.
- **Kernel caches.** The kernel drops what it cached when told
  (`NotifyContent`, `NotifyEntry`, `NotifyDelete`).
- **A bug, there since ADR-0020.** SMB clients of different users did not
  see each other's opens or locks. Bob opening and closing a file wiped
  Alice's byte-range locks, and her deny-write open did not stop his
  writes. Samba's log showed `e.stale=1` and `Could not get share mode
  lock`. `adapter/smb` made Samba's run directory and lock directory 0700.
  An smbd acting as one user could not look into the lock directory, so it
  took the other users' smbd processes for dead and dropped their entries.
  With both directories at 0755, the overlapping lock and the open were
  refused.

## Decision

- **One lock manager, in `vfs`.** It is per filesystem, kept in memory, and
  keyed by file id, so two shares of one folder and hard links are covered.
  - A lock is a byte range: shared, exclusive, or WebDAV's write lock over
    the whole file.
  - Each lock has an owner: a protocol, and a client within it.
  - A lock may expire.
  - Within one owner, locks behave as POSIX locks do: a new lock replaces
    the owner's own over its range, and an unlock splits.
  - A lock request can wait for a lock in its way (`F_SETLKW`).
  - With no locks anywhere, the check costs one atomic load per read or
    write.
- **Windows' rules, across protocols.**
  - An exclusive lock refuses other protocols' reads and writes over its
    range.
  - A shared lock or a WebDAV lock refuses their writes.
  - Any lock refuses other protocols' renames and deletes of its file, or
    of a folder it is in.
  - Within one protocol, that protocol's server decides: Samba among SMB
    clients, x/net/webdav among WebDAV clients. Nothing is refused because
    of a lock the same protocol holds.
  - `vfs.Actor.Protocol` says who acts. Adapters stamp it on their grants
    (`adapter.Through`), and the web app uses `web`. An actor without a
    protocol is held to every lock.
  - A refusal is `vfs.ErrLockConflict`, which matches `fs.ErrPermission`.
    Each protocol answers it as follows.

| Protocol | Refused lock | Refused I/O, rename or delete |
| --- | --- | --- |
| SMB (the mount) | `EAGAIN`: Samba answers LOCK_NOT_GRANTED | `EACCES`, which Samba answers ACCESS_DENIED; its own check before I/O answers FILE_LOCK_CONFLICT |
| WebDAV | 423 Locked | 423 Locked |
| NFS | — | `NFS3ERR_ACCES` |
| SFTP | — | permission denied |
| Web app | — | 423, "in use" |

  - Downloads over WebDAV and the web app are checked before they start:
    once a download has sent its status, it can no longer fail.
- **The mount.**
  - The mount is set up with `EnableLocks`. `F_GETLK`, `F_SETLK` and
    `F_SETLKW` on an open file go to the manager, owned by the kernel's
    lock owner.
  - A handle's locks go when the handle is released. Samba takes open file
    description locks, and the kernel tells a FUSE filesystem nothing more
    when their file closes.
  - `F_GETLK` answers as I/O would: a read test does not see a WebDAV lock.
  - Samba runs with `posix locking = yes`.
- **WebDAV.**
  - x/net/webdav keeps its own rules (tokens, If headers, depth) in one
    lock table per volume, keyed by the path in the volume, so every share
    of a volume sees the same locks.
  - Each lock on a file is also taken in the manager, as a write lock on
    the whole file. If another protocol holds a lock there, the WebDAV lock
    is refused with 423.
  - A lock follows its path. When a MOVE or a PUT puts another file there,
    the lock moves to that file.
  - Locks on folders bind WebDAV clients only.
  - x/net/webdav also takes a temporary lock for each request that has no
    If header, and those go to the manager too. A write that another
    protocol's lock forbids is therefore refused with 423 before it starts.
- **NFS keeps no locks** (no NLM). Clients go on mounting with locks off
  (`nolock`), and NFS is held to the other protocols' locks.
- **Changes are announced.**
  - `vfs` reports each change after it is made (`FS.Watch`).
    `server.WatchFiles` carries the reports across pool opens.
  - The mount drops what the kernel cached of other protocols' changes. It
    does this on a goroutine of its own, through a queue of 4,096 changes;
    when the queue is full, the caches simply lapse within `CacheFor`.
  - Deletions are passed to the kernel as deletions (`NotifyDelete`). That
    tells inotify, and so Samba's change notifications too.
- **SMB client caching.**
  - Leases stay on (`kernel oplocks = no`): breaking them through the
    kernel would mean having none.
  - A share edited over SMB and other protocols at once can turn SMB
    client caching off. The setting is `Share.SMBNoCaching`, shown in the
    web app as "Edited over SMB and other protocols at once". The share
    then gets `oplocks = no` and `level2 oplocks = no`, so no client gets a
    lease or an oplock on it.
- **Samba's run directory and lock directory are 0755.** The files in them
  stay root's, and the private directory stays root's alone.

## Consequences

- **What now holds across protocols.**
  - A range Word locks over SMB is refused to WebDAV, SFTP, NFS and web-app
    writers, and so are renames and deletes of the file.
  - A file someone has locked over WebDAV refuses SMB, SFTP, NFS and
    web-app writers.
  - SMB clients of different users refuse each other's overlapping
    byte-range locks and share modes again.
  - Another protocol's change shows over SMB at once, not after a second.
    A deletion also shows in Explorer by itself.
- **Speed, on in-memory blocks, against the commit before.**
  - Reads, writes, lookups and overwrites are within ±3.4%, which is noise.
  - Reads with locks held on other files, or elsewhere in the same file,
    run as fast as reads with no locks at all.
  - A lock taken and released costs about 140 ns.
  - On a share with caching off, Samba asks the mount about locks before
    each read and write: one more FUSE request each.
- **Limits.**
  - Locks are kept in memory, so a restart drops them all.
  - Share modes (deny read, deny write) stay Samba's. `kernel share modes`
    would need `flock(LOCK_MAND)`, which Linux 5.15 removed.
  - NFS clients' own locks stay on each client. Their attribute caches
    lapse on their own schedule (`actimeo`).
  - SMB clients holding a lease may show old content of a file changed
    over another protocol until they open it again. The share setting
    turns that caching off.
  - Explorer does not refresh by itself for files made or renamed over
    other protocols.
  - The mount skips its own changes, so two SMB shares of one folder see
    each other's after `CacheFor`, as before.
  - A WebDAV lock with an infinite timeout binds until it is unlocked, or
    until a restart.
  - Locks on a snapshot's files are granted but have no effect.
  - A POSIX process lock goes when the handle it was taken through is
    released, not at any close of the file (Samba takes open file
    description locks).
  - The manager covers one node. Multi-node needs shared locks
    (ADR-0016).
- **Tests.**
  - `vfs.TestLock*`, `TestTestLock`, `TestSnapshotsIgnoreLocks` and
    `TestChanges` cover the manager and the change reports.
  - `fuse.TestLocksThroughTheMount` covers POSIX and OFD locks, `F_GETLK`,
    release on close and WebDAV locks on the mount.
    `fuse.TestOtherProtocolsChangesShowAtOnce` covers cache drops with
    hour-long caches.
  - `smb.TestLocksAcrossProtocols` uses impacket through Samba. It covers
    SMB locks binding WebDAV, other users' locks and share modes, and
    WebDAV locks binding SMB. `smb.TestClientCaching` covers leases and the
    share setting.
  - The protocols' answers are covered by `webdav.TestWebDAVLocks*`,
    `sftp.TestOtherProtocolsLocks`, `nfs.TestOtherProtocolsLocks`,
    `httpapi.TestFilesInUse` and `server.TestFileChanges`.
  - Of 45 deliberate bugs, the tests catch 44. The one they miss leaves NFS
    grants without their protocol, which changes nothing: NFS holds no
    locks.
