# ADR-0024: Symbolic links and extended attributes

**Status:** Accepted — 2026-11-28. Amends ADR-0020, whose shares kept no
links or extended attributes. Amended by ADR-0025: hard links are kept;
by ADR-0026: Samba keeps ACLs, through an attribute no volume stores; and
by ADR-0031: NFSv4.2 carries extended attributes.

## Context

Volumes kept directories and files only. Over NFS and SFTP that broke
symbolic links: `git checkout`, `rsync -a` and backups of Unix systems
failed or lost them. Over SMB, Windows' file attributes (hidden, read-only)
were not kept, alternate data streams (the "downloaded from the internet"
mark) could not be written, and Macs wrote a `._` file beside every file
they copied, to hold what they keep in extended attributes.

## Decision

### Stored in the entry's record

A symbolic link is a third kind of entry (`meta.Symlink`) whose target is
stored as the client gave it: any text up to 4,095 bytes, never checked. Its
size is the target's length; its permissions are 0777 and do not change, as
on Linux. Extended attributes are a map from name to value.

Both are columns of the entry's record (namespace schema 4: `target`,
`xattrs`). A volume snapshot keeps the record a snapshot saw before its
first change (ADR-0021), so a snapshot shows the links and attributes it
saw, a restore copies them back, and a pool import brings them, with nothing
new. Each attribute change is one transaction that reads, changes and writes
the entry's attributes, so concurrent changes are never lost.

### Links are followed, never out of a share

Path operations in `vfs` never follow links: a link names itself, as
`lstat(2)` sees it, and a link inside a path is not a directory. So nothing
follows a link by accident. `vfs.Volume.Resolve(root, path, followLast)`
follows them for the adapters whose clients do not:

- as a POSIX system would, one name at a time, `..` after a link going up
  from where the link led;
- never out of `root`, the share's folder (`/` for the web application):
  `..` in the path itself stops at the root, as it always has in a share;
  a link whose target is absolute, or climbs above the root, is not
  followed (`vfs.ErrLinkOutside`, which reads as "does not exist");
- at most 40 links (`vfs.ErrLoop`).

Absolute targets are not followed because they mean a path on whichever
machine made the link: an NFS client's `/home/alice/x` is not the share's.

| Protocol | Links | Extended attributes |
| --- | --- | --- |
| SMB | Samba follows them, inside the share only (`follow symlinks = yes`, `wide links = no`); clients cannot make them | `user.*`: DOS attributes, Windows streams, Mac metadata |
| NFS | made, read and followed by clients (SYMLINK, READLINK); FSINFO says there are symbolic links and no hard ones | none (NFSv3 has none) |
| SFTP | made (`symlink`), read (`readlink`, `lstat`); opens, listings and `stat` follow them with `Resolve` | none (SFTP v3 has none) |
| WebDAV | followed with `Resolve`; a link that leads nowhere is left out of listings; DELETE and MOVE act on the link | none |
| Web application | listed with their targets (`link`, `link_dir`, `link_broken`); opened, listed through and downloaded with `Resolve`; deleted and moved themselves; not made | not shown |

### Extended attributes: user.* only, 64 KiB an entry

Only the `user.` namespace is kept; others are refused ("not supported").
All of one entry's names and values, plus a byte each, may take at most
64 KiB, Linux's own limit for one value. They count towards no quota, like
names. Links have none, as on Linux. Changing them needs a writable grant.

The FUSE mount (ADR-0020) now serves them, and answers `security.*` and
`system.*` reads itself (no attribute), without a request to the volume:
the kernel asks for `security.capability` before writes.

### Samba keeps Windows and Mac metadata in them

- `store dos attributes = yes` and `ea support = yes`: hidden, read-only and
  system, and Windows' own extended attributes, are kept.
- `vfs objects = catia fruit streams_xattr shadow_copy2`: alternate data
  streams live in attributes (`user.DosStream.<name>:$DATA`), and Macs get
  Samba's Mac support, so they write no `._` files for their metadata.
- `fruit:metadata = stream`: Finder info is a stream, so an attribute.
- `fruit:resource = file`: a resource fork goes in a `._` file beside its
  file, which Macs never see over SMB. In an attribute it would be limited
  to 64 KiB, and some forks are larger; few files have one today.
  `fruit:delete_empty_adfiles` and `fruit:wipe_intentionally_left_blank_rfork`
  remove the empty ones Macs leave.

### No hard links

An entry has one parent: the schema, `PathOf`, NFS file handles (inode ids),
snapshot history and the grants' folder checks all rest on it. Hard links
would split names from entries throughout. NFS LINK and SFTP's hard link
extension keep failing with "not supported"; FSINFO now says so.

## Consequences

- SMB clients cannot make links: Windows' are reparse points and Macs write
  special files, neither of which Samba stores. They see and follow the ones
  made over NFS and SFTP.
- Samba gives a file the attributes a new stream on it is created with, so
  writing a stream clears the file's hidden flag. Samba does this on any
  disk (checked against Samba 4.17 on a local disk), and Windows writes its
  streams before setting attributes.
- A resource fork's `._` file shows over NFS, SFTP, WebDAV and the web
  application.
- After the web application restores a file over itself, SMB may fail to
  open it for about a second: the mount lets the kernel keep a name for a
  second, and the restored file is a new entry. This is not new with this
  ADR.
- Attributes are stored in the namespace database, not in blocks: 64 KiB an
  entry bounds them, and the database's size counts towards nothing.
- Tests: the namespace conformance suite (links, attributes, snapshots,
  restores, concurrent changes, an upgrade from schema 1), `vfs`
  (`TestSymlinks`, `TestResolve`, `TestExtendedAttributes`), every adapter
  (FUSE with `setfattr`, `getfattr` and setxattr's flags; SMB with
  `smbclient`: links, DOS attributes, a stream, Finder info, a resource
  fork; NFS, SFTP, WebDAV, the API) and the web application. Of 57
  deliberate bugs, 55 were caught by a test. The other 2 behave the same
  either way: go-fuse sets a node's type bits itself, and an SFTP stat
  reply carries no name (that line did nothing, and is gone).
- A real run of the SMB image: links made with OpenSSH's `sftp`, followed
  over SFTP, SMB and WebDAV and refused out of the share, a hidden flag,
  a Windows stream, Finder info and a resource fork over SMB, a snapshot
  restore bringing them back, and a pool import on a fresh node keeping
  links and attributes.
- Not tested: real Windows Explorer and macOS Finder. `smbclient` exercises
  the same protocol features.
