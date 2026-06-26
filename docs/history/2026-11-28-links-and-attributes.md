# 2026-11-28 — Symbolic links and extended attributes

After faster reads, the maintainer triaged what was left and chose symbolic
links and extended attributes: first on the list, and what clients hit most
(git and rsync over NFS and SFTP, `._` files from Macs over SMB). The plan
was agreed before building, with resource forks in `._` files and hard links
left out. ADR-0024 records the result.

## What was decided

- **Two columns of the record**, a link's target and the attributes, so the
  snapshot history (ADR-0021) keeps them with no new mechanism, and restores
  and pool imports carry them.
- **Nothing follows a link but `Volume.Resolve`** (AGENTS rule 18). Path
  operations treat a link as itself. `Resolve` follows them as POSIX does,
  rooted at the share's folder: absolute targets and climbs above the root
  are never followed. NFS clients and the kernel under Samba resolve links
  themselves.
- **`user.*` attributes only, 64 KiB an entry**, no quota, none on links.
- **Samba keeps Windows and Mac metadata in them**: DOS attributes,
  `streams_xattr`, `fruit` with Finder info as a stream and resource forks in
  `._` files (any size; few files have one).
- **No hard links**: an entry with one parent runs through the schema, file
  handles, snapshots and grants.

## What went wrong, and what it taught

- **An edit that did not apply.** The FUSE mount still disabled attributes
  (`DisableXAttrs`) after a scripted replacement that was not checked, so
  `setfattr` said "not supported" and the requests never reached the code.
  Every scripted replacement since asserts that it matched.
- **A Finder info test with the wrong version.** Samba's `AfpInfo` version
  is `0x00000100`; the test wrote `0x00010000` and fruit refused it with
  NOT_FOUND. Samba's VFS debug log (`log level = 1 vfs:10 fruit:10`) showed
  why.
- **The hidden flag cleared by a stream.** In the real run, a file hidden
  before its streams were written was not hidden in the snapshot. Plain
  Samba 4.17 on a local disk does the same: a new stream's create
  attributes are applied to its file. The run now hides the file after
  writing streams; ADR-0024 and the operations guide say so.
- **curl's SFTP `symlink` reports failure when it succeeds.** curl 7.88 with
  libssh2 1.10 says "symlink command failed" against OpenSSH's own server
  too, and the link is made. The real run uses OpenSSH's `sftp` instead.
- **A second after a restore**, SMB could not open the restored file: the
  mount lets the kernel keep a name for a second, and a restore makes a new
  entry. This predates this work; the guide mentions it.

## Checked

- New tests in `vfs/meta` (the conformance suite: links, attributes,
  snapshots, restores, concurrent changes), `sqlitemeta` (an upgrade from
  schema 1, the column's encoding), `vfs`, `fuse` (including setxattr's
  flags from a helper process run as a test user), `smb`, `nfs`, `sftp`,
  `webdav`, `httpapi` and the web application. The new tests that run
  concurrently were repeated with `-race -count=10 -cpu=1,2,8`.
- 57 deliberate bugs, each run against a copy of the repository on a
  read-only mount: 55 caught by a test, 2 that behave the same either way.
- The full suites: `make check`, the `shares` service and the web app.
- A real run of the SMB image (scratch tooling): links made with OpenSSH's
  `sftp`, read through over SFTP, SMB and WebDAV, refused out of the share;
  the web API and the file browser showing them; a hidden flag, a Windows
  stream, Finder info and a resource fork over SMB, the fork's `._` file
  hidden from SMB; a snapshot restore bringing the flag and stream back; and
  the pool imported on a fresh node with the recovery key, links and
  attributes intact.

## Not done

- Hard links, owners and ACLs, locks across protocols, attributes over NFS
  (NFSv4.2) and SFTP.
- Real Windows Explorer and macOS Finder against the SMB image.
- Telling the kernel when a restore replaces a file, so SMB sees it at once.
