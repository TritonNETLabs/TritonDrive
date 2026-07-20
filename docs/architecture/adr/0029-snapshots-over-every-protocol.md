# ADR-0029: Snapshots over every protocol

**Status:** Accepted — 2026-11-28. Amends ADR-0021, whose snapshots shares
showed over SMB only (Previous Versions); NFS, WebDAV and SFTP users had to
ask an administrator, who browses them in the web app.

## Context

The FUSE mount shows a hidden folder at the top of every share,
`.tritondrive-snapshots`. It holds one read-only folder per snapshot of the
share's volume, named `@GMT-YYYY.MM.DD-HH.MM.SS` in UTC. Each of those is
the share's folder as that snapshot saw it, and Samba offers them to
Windows as Previous Versions. macOS has no Previous Versions, and NFS,
WebDAV and SFTP showed no snapshots at all.

A snapshot's view (`Volume.Snapshot`) is already a read-only `vfs.Volume`.
It shows entries as they were, with the ids and ACLs they had then, and it
refuses every change. Each adapter works from a grant's volume and folder,
so what this needed was a way to send a path to the right view. NFS names
files by handle rather than by path, and a snapshot's entries keep the
live entries' inode ids, so NFS handles need the snapshot as well.

## Decision

- **The same folder over every protocol.** Every share has the hidden
  folder `.tritondrive-snapshots` at its top, with the same `@GMT-…` folder
  names as SMB, so one path works everywhere.
  - Listings never show the folder, so backup and sync tools, `rsync -a`,
    `du` and indexers do not walk every snapshot. Clients reach it by
    typing its path: Explorer's address bar, Finder's *Go to Folder*, `cd`.
  - The folder lists only the snapshots that have the share's folder,
    newest first. Its modification time is the newest snapshot's, so
    clients that cache listings by time see new snapshots.
  - Nothing at a share's top can take the folder's name.
- **Who sees them.** Anyone who may read the share may read its snapshots,
  as over SMB, with the permissions the files had when each snapshot was
  taken. A file locked down since is still readable in older snapshots by
  whoever could read it then: snapshots keep the past as it was.
- **Read-only.** Every change below the folder is refused:
  - NFS answers `NFS3ERR_ROFS`;
  - SFTP answers permission denied;
  - WebDAV answers 403, before x/net/webdav sees the request.

  Files are restored by copying them out. WebDAV's COPY does that on the
  server, and Explorer and Finder use COPY when you drag a file back.
  Restoring in place, or a whole volume, stays in the web app.
- **One router** (`adapter.Grant.Route`, in `adapter/snapshots.go`). It
  sends a path inside a share to one of three places:
  - the share itself;
  - the snapshots folder;
  - a snapshot, as a read-only grant whose volume is that snapshot's view,
    with the same folder and the same actor.

  WebDAV's file system and SFTP's path resolution route every path through
  it. The FUSE mount names snapshots with the same functions.
- **NFS.**
  - A snapshot's copy of the share is a file system of its own, with
    read-only capabilities, so the NFS code answers `ROFS` for every
    change. The snapshots folder is another such file system.
  - Handles below the folder are a new version, 28 bytes: the share's id,
    the snapshot's (0 for the folder itself) and the inode's. Today's
    20-byte handles still work.
  - A handle into a deleted snapshot is stale.
  - Files kept open between requests are keyed by snapshot too.
  - A snapshot's files have file ids of their own, above every live id, so
    `tar`, `du` and `cp -a` never take a snapshot's copy and the live file
    for hard links of each other.
  - Their modes show no write permission.
- **The web app's** *How to connect* dialog gives the snapshots folder's
  address.

## Consequences

- People get earlier versions of their files over every protocol, without
  an administrator, and can copy them back themselves.
- Each request below the snapshots folder looks the volume's snapshots up:
  one more small query.
- **Limits.**
  - Restoring is copying: there is no restore operation over the
    protocols.
  - NFS clients cache directory listings, so a new snapshot shows once
    their cache lapses (`actimeo`).
  - `..` from a snapshot's folder over NFS goes back by the client's own
    path. The server refuses to look up `..` from the top of a snapshot,
    as it does from the top of a share.
  - Of several snapshots taken in the same second, only the newest has a
    folder, as over SMB.
  - A share shows only its own volume's snapshots.
- **Tests.**
  - `adapter.TestRoute` covers routing, snapshots that are not there or
    predate the share's folder, order, and permissions as they were.
  - `webdav.TestSnapshotsOverWebDAV` covers the hidden folder, listings,
    reads, refusals, COPY out of a snapshot, and deleted snapshots.
  - `sftp.TestSnapshotsOverSFTP` and `nfs.TestSnapshotsOverNFS` cover the
    same; NFS adds file ids, modes, open files kept apart even while the
    live file has unstable writes, handles across a restart, and stale
    handles.
  - The web suite covers the connect dialog.
  - Of 23 deliberate bugs, the tests catch 22. The one they miss is
    WebDAV's check of a COPY into a snapshot, which changes nothing:
    x/net/webdav refuses the write with 403 by itself.
