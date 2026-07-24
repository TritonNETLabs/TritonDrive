# 2026-11-28 — Locks that last, NFS locks, and changes told

ADR-0028 made a lock taken over one protocol bind the others, and left three
follow-ups: locks were lost on every restart, NFS clients mounted with
`nolock` and locked only on themselves, and Explorer did not refresh for
files made, renamed or changed over other protocols. All three are done,
and administrators can now see who has what locked. ADR-0030 records the
decisions.

## Decisions taken with the maintainer

- **NFS locks on by default** whenever NFS is: the lock manager and status
  monitor on the NFS port, and a port mapper of tritond's own on port 111.
  If 111 is taken, tritond logs it and carries on without; clients keep
  `nolock`, and the connect dialog says so. `TD_NFS_LOCKS=off` turns them
  off.
- **A lock that has to wait** is granted by calling the client back, with
  the client's own 30-second retry as the fallback.
- **WebDAV and NFS locks outlive a restart**, kept in the system database.
  SMB locks stay Samba's.
- **Administrators get a *Files in use* list** with *Release*.
- **Explorer refreshes** because other protocols' changes are replayed
  through the mount, which a trial showed works.

## The trial

Run on a throwaway copy, before any of this was built.

- **Replay.** Tritond's process created, touched, renamed and made a folder
  through the mount, with the FUSE handlers answering those calls as no-ops.
  An impacket client watching the share over SMB was told ADDED, MODIFIED,
  REMOVED and ADDED (for the rename), and ADDED. A deletion told only to
  the kernel (`NotifyDelete`) reached nobody, so deletions are replayed too.
- **The kernel's NFS client** mounted without `nolock` in the container,
  against a port mapper of our own. It needed the port mapper to take its
  registrations.
- **Samba still granted durable handles** with `posix locking = yes`.

## What was done

- **Lock records.**
  - Systemstore schema 6 adds a `locks` table (`Locks`, `PutLock`), with a
    conformance case.
  - `adapter.LockKeeper` is the interface protocols save through.
  - The server writes records behind, batched every 200 ms and flushed on
    Close. It lists every lock with its path (`Server.Locks`) and releases
    one through its protocol (`ReleaseLock`).
  - Each `vfs.Lock` carries who holds it and since when; `FS.Locks` lists
    them.
- **WebDAV.** A lock table of its own replaces x/net/webdav's. LOCK's locks
  are saved with their tokens and held again by `Restore`. Administrators
  release them.
- **NFS.**
  - The NFSv3 fork gains a `Programs` hook.
  - NLM 4 and NSM 1 are served on the NFS port over TCP and UDP (`nlm.go`,
    `rpc.go`), with a port mapper on 111 (`portmap.go`).
  - Waiting locks are granted by callback.
  - A reboot notice frees a client's locks. Locks are saved and restored.
- **The kernel client test.** Linux's NFS client registers its own lock
  manager with the port mapper on 111, which here is ours. It first unsets
  the lock manager's program. So the port mapper keeps the server's own
  entries apart and answers them first, and calls back to a client on the
  same machine go where it registered. Until then, the kernel asked our port
  mapper for the server's lock manager and was given its own.
- **The API and the web app.** `GET /api/locks`, `POST /api/locks/release`,
  *Shares → Files in use*, and `nfs_locks` in `/api/state`, so *How to
  connect* drops `nolock` when it can.
- **Replay** (`fuse/replay.go`).
  - The change goroutine runs locked to its thread and replays each change.
    Creating, making, linking, renaming and deleting use the folder's
    shares that the kernel knows. A content or attribute change sets times
    under every name in a folder the kernel knows.
  - Handlers answer that thread's calls on the replayed names.
  - `vfs.Change` gained `Removed`, `IsDir`, `OldDir` and `OldName`, and a
    rename became one change. Samba now tells a rename as OLD_NAME and
    NEW_NAME.
- **SMB lock holders.** Locks taken through the mount name their user
  ("alice over SMB").
- **The daemon.** It restores locks at start, serves the port mapper and
  NFS over UDP, and takes `TD_NFS_LOCKS`. Compose publishes 111 and 2049
  over TCP and UDP. The CI smoke test checks `nfs_locks`.

## Found on the way

- **The port mapper's first version** keyed mappings by protocol number,
  so the kernel's IPv6 UDP registration found its IPv4 one already there
  and was refused. The kernel then refused to mount
  (`failed to register lockdv1 RPC service`). Mappings are now kept by
  netid: tcp, udp, tcp6 and udp6.
- **Change notifications** found two gaps in the first replay.
  - A changed file the kernel didn't know was never touched. Touches now go
    by the folders the kernel knows.
  - Deletions announced only through the kernel produced no inotify event.
- **Plain `go test` in the `test` service runs as root without the right to
  mount**, so the kernel client test now checks for CAP_SYS_ADMIN as well.

## Checked

- 38 deliberate bugs, all caught. Four needed the tests extended first:
  - WebDAV saving every request's lock: the test counted the records kept,
    which a request's own lock leaves at none. It now counts writes.
  - An expired lock taken back after a restart.
  - The port mapper taking registrations from another machine.
  - A replay's answers given to any thread.
  Six of the deliberate bugs first failed to build, and were rewritten.
