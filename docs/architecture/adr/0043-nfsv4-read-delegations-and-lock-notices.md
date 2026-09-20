# ADR-0043: NFSv4 read delegations and lock notices

**Status:** Accepted — 2026-12-04. Amends ADR-0031, which left out
delegations and waiting-lock callbacks (CB_NOTIFY_LOCK): NFSv4 clients now
get read delegations on files, recalled before any protocol changes them,
and are told when a lock they wait for may be free.

## Context

Two things NFSv4 offers were left out of ADR-0031.

- **Every open asked the server.** Without a delegation, Linux's client
  checks a file with the server each time it opens it (close-to-open): an
  OPEN with its attributes, then a CLOSE. A build reading the same headers,
  or a media library reading the same files, pays those round trips on
  every open, though nothing changed.
- **A waiting lock was asked for again.** A process waiting for a lock
  (`F_SETLKW`) another client or protocol holds is refused, and Linux's
  client asks again after 1, 3 and 7 s, then every 30 s. A lock freed is
  taken up to 30 s late.

The fork (`nfsv4/`) carried upstream's read delegations, but they could
not be turned on:

- **Delegations were kept by handle.** The same file has a handle for each
  share whose folder holds it, and NFSv3's handles too: one client's
  delegation through one share said nothing to a change through another.
- **Only the fork's own changes recalled them.** TritonDrive's other
  protocols -- SMB, WebDAV, SFTP, S3, NFSv3, the web app -- and its own
  work -- restoring from a snapshot, deleting a volume -- change files
  through `vfs`, unseen by the NFSv4 server. A client holding a delegation
  would have read a file as it was, for as long as it held it.

## Decision

- **Lock notices** (`nfsv4/notify_lock.go`).
  - OPEN tells 4.1 clients that notices may come
    (OPEN4_RESULT_MAY_NOTIFY_LOCK).
  - A blocking lock refused (READW_LT or WRITEW_LT) is noted: its client,
    lock owner and file. It is kept for a lease time, longer at each
    refusal, and forgotten once granted. A client has at most 256 noted;
    beyond them, it asks again by itself.
  - When one of the file's locks goes -- released over any protocol, or
    lapsed -- the client is sent CB_NOTIFY_LOCK, naming the file and its
    lock owner as Linux's client matches them, up to three times. `vfs`
    says when (`Volume.LockGone`); a lapsed lock is found within a second.
  - A notice is a hint, as RFC 8881 has it: the client asks again, and may
    be refused again.
  - A snapshot's files take locks without effect, so get no notices.
- **Read delegations on files.** An OPEN to read only, by a client with a
  backchannel, gets a read delegation, unless:
  - the file is a folder or a snapshot's;
  - the OPEN reclaims one after a restart (CLAIM_PREVIOUS), whatever it
    asks: changes made while the server was down recalled nothing;
  - an NFSv4 client has the file open to write;
  - the file's delegation was recalled for a change in the last minute: a
    file that changes often would otherwise make every change wait for a
    round trip to a client;
  - every delegation is being recalled (below).
- **Kept by file.** The fork keys delegations, recalls and share
  reservations by an object key the adapter gives (`ObjectKeyer`): the
  file's inode for a live file, its handle for anything else. One client
  opening a file through two shares holds one delegation.
- **Every change recalls first** (`vfs.FS.Guard`, `vfs/guard.go`).
  - `vfs` calls each guard before a change, with the inodes it touches,
    and lets it know when the change is made: creating, writing,
    truncating, committing, renaming, linking, removing, changing modes,
    times, owners, extended attributes or ACLs, putting an upload in place,
    restoring from a snapshot. The inodes are the file and the folders
    whose entries change.
  - Deleting a volume, and opening a pool, which may reuse inode numbers,
    guard every inode.
  - The NFS adapter's guard recalls the delegations those inodes have and
    waits until they come back; then the change is made.
  - A delegation not back 5 s after its recall began is revoked, and the
    change goes on. The NFS request making the change waits too, rather
    than answering NFS4ERR_DELAY.
  - A client's own changes over NFSv4 recall none of its own delegations:
    it knows what it changed. Other clients' are recalled.
  - A commit goes on whatever its guard says: acknowledged writes are kept.
  - With no delegation held, a guard costs two atomic operations, without
    a lock or an allocation; with no guard, a change costs one atomic load.
- **Attributes without the open file's lock.** An NFS write holds its open
  file's lock while in `vfs`, so while its guard recalls. A client
  returning a delegation asks for the file's attributes first. The size and
  time that writes not yet committed give the file are now kept apart, and
  read without the lock, or the change would wait out the 5 s.
- **`TD_NFS_DELEGATIONS`**, on by default: `off` grants none, and changes
  are not guarded.
- **Not offered.** Write delegations; directory delegations, which Linux's
  client asks for only from 7.0 (the test kernel is 6.6), though the guard
  already covers folders.

## Consequences

- **What now works.**
  - Linux's client reads a file it holds a delegation for again without
    an OPEN, READ or ACCESS: repeated opens of unchanged files cost no
    round trips.
  - On the bench (`TestSpeedRereadNFS42Kernel`), 2,000 files of 20 KiB read
    again over NFS 4.2, each opened, read and closed: 3,500 to 3,900
    files a second, a file's p50 0.22 ms. With `TD_NFS_DELEGATIONS=off`,
    1,150 to 1,380, p50 0.7 ms; NFSv3 does 2,100 to 2,800.
  - A change over any protocol is seen at once: the delegation comes back
    first, in a few milliseconds when the client answers. On the bench,
    half the files changed in the web app took 8.9 s with delegations and
    9.0 s without; each byte read after was the new one.
  - A waiting lock is taken within a second of its release, not up to 30 s
    later.
- **Costs.**
  - A change to a delegated file waits one round trip to each client
    holding it; one that never answers holds it 5 s.
  - Each delegation, and each file recalled in the last minute (up to
    4,096), is a small record in memory.
  - `vfs`'s benchmarks did not move beyond their run-to-run spread: lookups,
    listings and reads within 4% of before; writes, which wait for the
    database's commits, from 16% faster to 7% slower over 6 to 12 runs
    each. `BenchmarkWriteFileParallelGuarded`, with a guard as the NFS
    server's while nothing is delegated, took 2.94 ms a file, against
    3.02 ms without one.
- **Limits.**
  - macOS's NFSv4.1 client is still not tested: it cannot run in Docker.
  - One node only: a change made by another node would not recall, as
    ADR-0039's answers from memory are not told of one.
  - Removing a folder recalls the folder and its parent's delegations, not
    those of the files below it.
  - A file an NFSv4 client has open to write is delegated to no one, that
    client included.
  - A snapshot's files are not delegated.
  - A file the OPEN itself makes is not delegated: making it is a change
    after the OPEN began. Linux's client makes files to write anyway.
- **Tests.**
  - The wire, with the fork's test client and a callback server
    (`nfs4client/callbacks.go`): `nfs.TestNFSv4LockNotices`,
    `TestNFSv4Delegations`, `TestNFSv4DelegationsRecalled` (a change over
    SMB, WebDAV, SFTP, NFSv3, another NFSv4 client, a restore and a volume
    deleted, each recalled at once), `TestNFSv4DelegationsGuard` (one guard
    while the server runs).
  - The fork: `nfsv4.TestDelegationRacesAChange`, a change made, or still
    being made, while an OPEN runs refusing its grant.
  - `vfs.TestGuards`: every change made inside its guard, naming the inodes
    it touches; `TestGuardFails`: a change its guard refuses is not made,
    a commit is. `server.TestGuardFiles`: guards called for every file as
    the pool opens, then for each change, whenever registered.
  - Linux's own client (shares service): `nfs.TestKernelNFSv4LockNotices`,
    `TestKernelNFSv4Delegations`, `TestKernelNFSv4DelegationsAcrossRestarts`.
  - The bench: `TestSpeedReread...`, and the `TestBrowseAcross...`
    scenarios with NFS 4.2 readers (`test/e2e/README.md`).
  - The daemon: `tritond.TestOptions` for `TD_NFS_DELEGATIONS`, and
    `TestNFSv4DelegationsServed`: a delegation on, recalled for a move in
    the web app; none off.
  - 40 deliberate bugs, 38 caught (`test/README.md`).
