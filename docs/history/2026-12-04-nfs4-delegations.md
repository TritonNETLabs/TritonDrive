# 2026-12-04 — NFSv4 read delegations and lock notices

A follow-up from `2026-11-28-nfsv4.md`, which left out delegations and
waiting-lock callbacks (CB_NOTIFY_LOCK). ADR-0043 records the design.

## What was found

- **Upstream's delegations could not be turned on as they were.** They
  were kept by handle, and recalled only for the fork's own opens. The
  same file has a handle per share, and NFSv3's; and every other protocol
  changes files through `vfs`, unseen by the NFSv4 server.
- **A change and a grant can cross.** A change that finds no delegation
  must not let one be granted while it is made. The change counts itself
  before looking for delegations, a grant counts itself before looking
  for changes, so one of them sees the other. A grant also refuses when a
  change began after the OPEN fetched the file's attributes.
- **An NFS write waited for itself.** A write holds its open file's lock
  while in `vfs`, so while its guard recalls. The client returning the
  delegation asks for the file's size first, which took the same lock: the
  change would have waited out the 5 s and revoked the delegation. The
  size of writes not yet committed is now read without the lock.
- **A client's own change would recall its own delegation**, and wait for
  the client while the client waited for the change. A client's changes now
  spare its own delegations.
- **Another pool's inode numbers.** A pool opened in place of another may
  reuse inode numbers, so every delegation is recalled first.
- **Linux's client (6.6) under a delegation** sent no OPEN, READ or ACCESS
  for three more reads of a file, and still a GETATTR for its folder,
  which is not delegated. A change over SMB waited 4 ms for the
  delegation's return. A waiting lock came at once with notices, where
  Linux otherwise asks again after 1, 3 and 7 s.
- **A file the OPEN itself makes is not delegated.** The daemon's test
  found it: making the file is a change after the OPEN began, which
  refuses the grant. Linux's client makes files to write, which gets none
  anyway, so it stays.
- **The bench's summary left out the new scenarios.** It showed only the
  groups it listed; groups not listed now come after them.

## What was built

- The fork: lock notices (`notify_lock.go`); delegations, recalls and
  share reservations kept by object (`ObjectKeyer`); `RecallKeys`,
  `RecallAll` and `QuietChange`; `RecallTimeout`, a hard deadline, and
  `RecallHoldoff`; no delegation to reclaims or while the file is open to
  write. The test client answers callbacks (`nfs4client/callbacks.go`).
- `vfs`: guards called before every change with the inodes it touches
  (`FS.Guard`), and `Volume.LockGone`.
- `server.GuardFiles`, on whichever filesystem the pool opens.
- The NFS adapter: object keys by inode, the guard, attributes read
  without the open file's lock, and `TD_NFS_DELEGATIONS`.
- The bench: `TestSpeedReread...`, and `E2E_NFS_DELEGATIONS=off` for a run
  to compare.

## Checked

- `20261203-220233-speed`, delegations on: the reread scenarios and the six
  `TestBrowseAcross...` scenarios, 9 of 9. NFS 4.2 read 2,000 files of
  20 KiB again at 3,468 to 3,908 files a second, a file's p50 0.21 to
  0.23 ms; NFSv3 at 2,549 to 2,827.
- `20261203-220625-speed`, delegations off: 3 of 3. NFS 4.2 read them
  again at 1,148 to 1,383 files a second, p50 0.67 to 0.77 ms, slower than
  NFSv3 (2,122 to 2,508): an OPEN and a CLOSE each, where NFSv3 checks
  the file's attributes. Half the files changed in the web app: 8.9 s on, 9.0 s off.
- SMB, whose clients cache under leases on the main share, read them
  again at about 300 files a second, as fast as the first read.
- Every package and Linux kernel test passes.
- The mutation check: 40 deliberate bugs, 38 caught, four of them only
  once the tests were extended (`test/README.md`).
- `vfs`'s benchmarks against the commit before, alternating, six runs of
  each: lookups, listings and reads within 4%; `WriteFileParallel` 2.83 ms
  a file before, 3.02 ms after over 12 runs (2.71 to 3.65 ms), and
  `Overwrite` 16% faster -- both within the commits' spread on Docker
  Desktop. With a guard as the NFS server's, 2.94 ms.
- Not checked: macOS's NFSv4.1 client, which cannot run in Docker.
