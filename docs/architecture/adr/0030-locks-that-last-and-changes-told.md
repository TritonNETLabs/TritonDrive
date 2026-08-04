# ADR-0030: Locks that last, NFS locks, and changes told

**Status:** Accepted — 2026-11-28. Amends ADR-0028, which kept locks in
memory, left NFS clients' locks on each client (`nolock`), and could not
make Explorer refresh for files made, renamed or changed over other
protocols. Amended by ADR-0031: NFSv4 clients lock in the protocol, their
locks saved as "nfs4" records and reclaimed in a grace period; lock
records are kept and restored whenever NFS is on, and `TD_NFS_LOCKS`
governs only NFSv3's lock manager and the port mapper.

## Context

ADR-0028 made a lock taken over one protocol bind the others, but left
three gaps.

- **Locks were lost on restart.** The lock table lived in memory, so a
  restart dropped every WebDAV lock. Office, editing over WebDAV, kept its
  lock token, but nothing held the file for it any more.
- **NFS clients did not lock.** They mounted with `nolock`, so their locks
  stayed on each client. Two NFS clients never saw each other's, and other
  protocols never saw them at all.
- **Explorer did not refresh.** Explorer asks Samba to tell it of changes
  to each folder it shows, and Samba asks inotify. The kernel tells inotify
  only of changes made through it, so changes made over other protocols
  went untold.
  - ADR-0028 told deletions by deleting the name in the kernel
    (`NotifyDelete`). On the kernels tried here that tells inotify nothing,
    and it fails for a folder whose children the kernel knows.

Administrators also had no way to see who had what locked, or to free a
file a client had left locked.

A trial (Linux 6.6, WSL2's kernel under Docker Desktop; Samba 4.17; the kernel's NFS client)
settled two things.

- **Replaying changes works.** Tritond's own process can create, rename,
  touch and delete a name through the mount, with the mount answering
  those calls without doing anything. The kernel then tells inotify, and
  Samba tells the SMB client ADDED, MODIFIED, OLD_NAME and NEW_NAME, and
  REMOVED.
- **The kernel's NFS client locks against a server that serves NLM and a
  port mapper itself**, with no rpcbind on the host. The port mapper has to
  take the client's own registrations, as rpcbind does, because the client
  registers its lock manager with the port mapper on 111, and here that is
  ours.

## Decision

- **Lock records are kept** (systemstore schema 6, a `locks` table of
  protocol, key and data).
  - A protocol saves the locks that should outlive a restart through
    `adapter.LockKeeper` (`SaveLock`, `SavedLocks`, `HandleRelease`).
  - The server writes them behind, in batches every 200 ms, and flushes
    what is waiting when it closes.
  - When it starts, each protocol takes its own back (`Restore`). A lock
    whose volume is gone is forgotten. One that another protocol has since
    locked against is reported and kept for the next start.
  - **WebDAV** has its own lock table, by volume, in place of x/net/webdav's
    memory one. It saves the locks LOCK takes, tokens and timeouts
    included. It does not save the short locks x/net/webdav takes for one
    request.
  - **NFS** saves each client process's locks on a file: the client's
    name, its process id (svid) and its owner handle.
  - **SMB locks stay Samba's.** Samba keeps them, and a restart restarts
    Samba.
- **NFS clients lock** (NLM version 4, NSM version 1).
  - The lock manager and the status monitor are served on the NFS port,
    over TCP (a `Programs` hook in the NFSv3 fork) and over UDP.
  - A port mapper (versions 2 to 4) on port 111, TCP and UDP, tells
    clients where they are. Clients mount without `nolock`.
  - NFS clients' locks are POSIX locks among themselves, and bind every
    other protocol, as theirs bind NFS.
  - A lock that has to wait is granted as soon as it can be, and the
    client is called back (GRANTED), through the client's own port mapper.
    If the client cannot be reached, it asks again by itself (every 30 s
    for Linux).
  - A client that reboots tells the server (SM_NOTIFY), and its locks go.
  - **The port mapper takes registrations from the machine itself only**,
    as rpcbind does, so an NFS client on the NAS can lock too. The
    server's own entries answer first and cannot be unset, and a callback
    to a client on the same machine goes where that client registered.
  - `TD_NFS_LOCKS=off` turns all of this off. If port 111 is taken (by the
    host's rpcbind, say), tritond logs it and carries on without locks.
    `/api/state` then says `nfs_locks: false`, and the *How to connect*
    dialog adds `nolock` to the mount command.
- **Files in use.**
  - `GET /api/locks` lists every lock held, over every protocol. Each lock
    shows its volume and path, its protocol, who holds it ("alice over
    WebDAV", "alice over SMB", an NFS client's name), its kind and range,
    when it was taken, when it expires, and whether it can be released.
  - `POST /api/locks/release` releases a WebDAV or NFS lock through its
    protocol, which forgets it too.
  - SMB locks are listed, with the user who holds them, but cannot be
    released: they go when the client closes the file.
  - The web app shows the list on the Shares page (*Files in use*).
- **Changes are told through the mount** (`fuse/replay.go`).
  - The goroutine that drops the kernel's caches also replays each change
    another protocol makes. For each share the kernel knows the folder in,
    it creates, makes the folder, links, renames, deletes, or sets times
    through the mount, and the kernel tells inotify as it would of any
    change made there.
  - A content or attribute change sets the file's times, under each of its
    names in a folder the kernel knows. The names are found in the volumes
    of the shares the kernel was asked for, so the kernel need not know the
    file itself. A file changed several times before the mount gets to it
    is touched once, after the last change.
  - The goroutine runs locked to an OS thread of its own, and the mount
    knows its calls by that thread's id. For those calls only, it answers
    the names being replayed as if it had made the change, and does
    nothing. Anything else the thread asks is answered as root's asking
    is, and root can only look, so a replay that goes astray changes
    nothing.
  - Deletions are replayed too. They delete the name in the kernel, which
    `NotifyDelete` did before, and also where the kernel knows a deleted
    folder's children. A deletion that cannot be replayed falls back to
    `NotifyDelete`.
  - `vfs.Change` now states what happened. `Removed`, `IsDir` and `Gone`
    describe a deletion, and a rename is one change, with `OldDir` and
    `OldName`, so it is replayed as a rename.

## Consequences

- **What now works.**
  - WebDAV locks outlive a restart, with their tokens. Office goes on
    editing, and other protocols are still held to the lock.
  - NFS clients lock. Linux's own NFS client was checked end to end: its
    locks refuse other protocols, other protocols' locks refuse it, and a
    lock it waits for is granted by calling it back.
  - Explorer refreshes by itself. An SMB client watching a folder is told
    of files made, changed (even ones nothing over SMB looked at),
    renamed (as a rename), and deleted, and of folders made, over every
    other protocol.
  - Administrators see what is locked and by whom, and can free a file
    that a WebDAV or NFS client left locked.
- **Costs.**
  - Each lock taken or released is one row written, batched with others
    within 200 ms.
  - Each change another protocol makes costs one system call through the
    mount for each share the kernel knows the folder in. A content change
    also costs a few metadata lookups for each share the kernel was asked
    for. Replays share the queue of 4,096 changes, and when it is full
    they are skipped, as cache drops are.
- **Limits.**
  - SMB locks are not saved.
  - Only NLM version 4 (NFSv3) is served. Share reservations (NLM SHARE)
    are granted and not kept. Clients reclaiming locks after a restart get
    no grace period, and need none, since their locks are still held.
  - macOS's and Windows' NFS clients are not tested.
  - The port mapper serves this server's programs and registrations from
    its own machine only. Port 111 must be free, so on a host whose
    rpcbind owns it, NFS clients mount with `nolock`, as before.
  - A blocked lock's callback needs the client's port mapper to be
    reachable from the NAS. If it is not, the client waits for its own
    retry.
  - A WebDAV or NFS client whose lock an administrator released is not
    told. It still believes it holds the lock.
  - Replays reach only folders the kernel knows, and a folder someone is
    watching is one the kernel knows. Changes that overflow the queue go
    untold. Samba may tell an SMB client of a deletion twice.
  - The mount's own changes are not replayed, so two SMB shares of one
    folder still see each other's within `CacheFor`, as before.
- **Tests.**
  - The record store: `systemtest` (`Locks`), run by
    `sqlitesystem.TestConformance`.
  - WebDAV across a restart, and release: `webdav.TestWebDAVLocksAcrossRestarts`
    and `TestWebDAVLocksExpiredOrGone`.
  - NLM and NSM over the wire: `nfs.TestNLMLocks`, `TestNLMWaitingLocks`,
    `TestNLMRebootsAndRestarts` and `TestPortmapper`. Linux's own client:
    `nfs.TestKernelClientLocks`, in the shares service.
  - The list and release API: `httpapi.TestLocksList`. The web app: web
    `locks.test.tsx`.
  - Replays: `fuse.TestOtherProtocolsChangesAreTold` (inotify, every kind
    of change, each once), `TestReplayAnswersOnlyItsThread`, and
    `smb.TestChangeNotifications` (an SMB client's change notifications
    through Samba).
  - 38 deliberate bugs, all caught (`test/README.md`). SMB lock holders:
    `fuse.TestLocksThroughTheMount`.
  - The daemon: `tritond.TestNASEndToEnd` (a WebDAV lock across a restart,
    listed and released) and `TestNFSLocksServed`.
