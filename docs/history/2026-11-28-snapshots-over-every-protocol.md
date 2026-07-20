# 2026-11-28 — Snapshots over every protocol

Until now, people saw earlier versions of their files only over SMB, as
Windows' Previous Versions; NFS, WebDAV and SFTP users had to ask an
administrator. Every share now shows its volume's snapshots over every
protocol, in the same hidden folder SMB uses. ADR-0029 records the
decisions.

## Decisions taken with the maintainer

- **Name and place.** The same hidden `.tritondrive-snapshots` folder and
  the same `@GMT-…` names (UTC) as SMB, so one path works everywhere.
- **Hidden, not listed.** Backup and sync tools would otherwise walk every
  snapshot. People type the path; the web app's *How to connect* dialog
  shows it.
- **Who.** Anyone who may read the share, with the permissions the files
  had then, as over SMB.

## What was done

- **`adapter/snapshots.go`.**
  - Snapshot names, moved out of the FUSE mount.
  - `Grant.Route`, which sends a path inside a share to the share, the
    snapshots folder, or a snapshot's read-only grant (the snapshot's view
    as its volume, with the same folder and actor).
  - `SnapshotFolders` lists the snapshots that have the share's folder,
    newest first.
- **WebDAV.**
  - Its file system routes every name. The folder is a virtual directory.
  - Changes under the folder are refused with 403 before x/net/webdav
    sees them.
  - COPY copies a file out of a snapshot.
- **SFTP.** Path resolution routes. The folder lists, and describes,
  itself. Making anything inside it is refused rather than reported
  missing.
- **NFS.**
  - Each snapshot, and the folder itself, is a read-only file system of its
    own, so the NFS code answers `ROFS` to every change.
  - Handles below the folder are a new 28-byte version carrying the
    snapshot. Open files are keyed by snapshot too.
  - A snapshot's files have file ids of their own, above every live id,
    and modes without write bits.
- **The web app.** *How to connect* shows the snapshots folder's address.
- **Tests and deliberate bugs.**
  - A routing test, one test each for WebDAV, SFTP and NFS, and a web
    check.
  - 23 deliberate bugs; 22 are caught.
  - One bug was caught only after the NFS test read a snapshot while the
    live file held unstable writes. That bug shares the open file between
    a snapshot's copy and the live file, and NFS reopens a file whose size
    or time changed, which hides it otherwise.
  - The one missed is WebDAV's check of a COPY into a snapshot, which
    changes nothing: x/net/webdav refuses the write itself.

## Left for later

- **Restoring in place over a protocol.** People copy files out instead.
- **`..` from the top of a snapshot over NFS.** The server refuses to look
  it up, as it does from the top of a share. Clients go back by their own
  path.
