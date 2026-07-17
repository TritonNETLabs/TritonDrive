# 2026-11-28 — Locks and changes across protocols

A file can be open over SMB, WebDAV, SFTP, NFS and the web app at once, and
until now each protocol kept its own locks. This session put every
protocol's locks in one place, `vfs`, so a lock taken over one protocol
binds the others. It also made other protocols' changes show over SMB at
once. ADR-0028 records the decisions.

## The trial run

The trial ran on a copy of the code, with Samba 4.17 over the mount and an
impacket client (smbclient cannot take byte-range locks over SMB3).

- **Byte-range locks reach the mount.** With `posix locking = yes`, SMB2
  byte-range locks arrive as open file description locks, carrying the
  kernel's lock owner and inclusive ranges. A refusal from the mount makes
  Samba refuse the SMB lock. Samba also asks the mount before any read or
  write a lease does not cover.
- **Leases cannot be broken through the kernel.**
  - `F_SETLEASE` works on the mount, and another process opening the file
    starts a lease break.
  - Samba's kernel oplocks need CAP_LEASE, which Docker leaves out.
  - Worse, Samba grants no SMB2 lease at all while `kernel oplocks` is on,
    for the server or for one share. A lease request got state 0, against
    7 without it.
  - So we followed the fallback agreed for that case: leases stay on, and
    a share can turn client caching off. `oplocks = no` stops leases too:
    the probe got none.
- **The kernel drops what it is told to.** Without a drop, a fresh open
  read up to the old cached size, and a deleted file stayed visible.
  `NotifyContent` and `NotifyEntry` fixed both. `NotifyDelete` also
  reaches inotify.
- **A bug that had been there since SMB arrived.** SMB clients of
  different users did not see each other's opens or locks: Bob opening and
  closing a file wiped Alice's byte-range locks. Samba's log showed
  `e.stale=1`, then `ndr_pull_error` and `Could not get share mode lock`.
  - The cause was Samba's run directory and lock directory: `adapter/smb`
    made them 0700. An smbd acting as Bob could not look into the lock
    directory, so it took Alice's smbd for dead and dropped her entries as
    stale.
  - With both directories at 0755, Bob's overlapping lock was refused.
  - Bisecting Samba's settings in a plain Samba, with no FUSE, ruled the
    VFS modules and global options out.

## What was done

- **`vfs` (`locks.go`).**
  - A lock table: shared and exclusive byte ranges, and WebDAV's write
    lock on a whole file. Each lock belongs to an owner (a protocol and a
    client), may expire, and follows POSIX rules within its owner.
  - Checks on reads, writes, truncation, truncating opens, removes,
    renames and in-place restores, against other protocols' locks only.
    Who acts is `Actor.Protocol`.
  - A change feed (`FS.Watch`), told after every change.
- **The mount.**
  - `EnableLocks`. `Getlk`, `Setlk` and `Setlkw` on handles; a handle's
    locks are released with it.
  - A registry of the kernel's inodes, by volume entry and share.
  - A goroutine that drops what the kernel cached of other protocols'
    changes.
- **Samba.** `posix locking = yes`. The run and lock directories are 0755.
  A share with caching off gets `oplocks = no` and `level2 oplocks = no`.
- **WebDAV.**
  - x/net/webdav keeps one lock table per volume, by volume path.
  - Its locks on files are mirrored into `vfs` and follow their path.
  - Another protocol's lock is answered with 423, also where x/net/webdav
    would answer something else.
  - Downloads are checked before they start.
- **SFTP, NFS and the web app.** Lock refusals come back as permission
  denied, `NFS3ERR_ACCES` (reads too, which had come back as an I/O error)
  and 423 "in use". Web downloads are checked first.
- **The server.** `WatchFiles` passes changes on to the SMB mount from
  whichever filesystem the pool opens. Shares have `smb_no_caching`
  (system store schema 5, kept by import). The web app's share form has
  "Edited over SMB and other protocols at once".
- **Tests.**
  - The shares image now has `python3-impacket` for real SMB lock checks
    (`adapter/smb/testdata/smbc.py`).
  - 45 deliberate bugs; 44 are caught. The one missed is NFS grants left
    without their protocol, which changes nothing.
  - The bugs prompted several test extensions: an owner's lock giving way,
    a waiting lock that is woken (not merely found on the next look),
    the mount's own writes inside its own lock, 423 for WebDAV folder
    deletes, the server's change feed, and share modes across users. With
    `posix locking = yes`, the lock table had hidden a closed lock
    directory from byte-range locks, so only the share-mode check exposes
    it.
- **Benchmarks.** HEAD was compared with the working tree, run
  alternately five times; all figures are medians. Reads, writes, lookups
  and overwrites were within ±3.4%. Reads with locks held elsewhere ran as
  fast as with none. A lock plus an unlock costs about 143 ns.

## Left for later

- **NFS clients' own locks** (NLM, which needs a port mapper on port 111).
- **Explorer refreshing by itself** for files made or renamed over other
  protocols.
- **Two SMB shares of one folder** seeing each other's changes at once.
- **Locks surviving a restart.**
