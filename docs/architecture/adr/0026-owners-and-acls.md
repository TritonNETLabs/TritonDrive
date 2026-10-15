# ADR-0026: Owners and ACLs

**Status:** Accepted — 2026-11-28. Amends ADR-0020, whose shares had no
owners and whose FUSE mount showed everything as root's; ADR-0024, whose
Samba kept no ACLs (`nt acl support = no`); and ADR-0021, whose history now
keeps owners and ACLs too. Amended by ADR-0027: Samba's name service
starts, so Windows' name lookups work; and by ADR-0031: NFSv4 clients read
and set ACLs (the acl and dacl attributes).

## Context

A share's grant -- read-write or read-only, per user -- was the only
permission. Windows' Security tab did nothing, `chown` succeeded and
changed nothing, every file showed as root's over SMB and as the client's
own over NFS, and nobody could keep a folder of a shared volume to
themselves without a share of its own.

## Decision

### One model: Windows' and NFSv4.1's ACLs

Package `vfs/acl` is the model. An ACL is an ordered list of allow and deny
entries, each for a user, a group, the file's owner, the file's group or
everyone, with Windows' and NFSv4's rights (read and write data, append,
named attributes, execute, delete, delete child, attributes, read and
write the ACL, take ownership) and inheritance flags (files, folders, one
level, inherit only, inherited). Entries are read in order: the first that
mentions a right for someone decides it, and a right no entry allows is
denied. The owner always may read and change the ACL.

POSIX ACLs were the alternative: simpler, but Samba's translation from
Windows loses deny entries and most inheritance, so the Security tab would
misbehave on a NAS whose clients are mostly Windows and Macs.

- **No ACL is the old behaviour.** An entry without one lets in everyone
  the share lets in. Existing data and new volumes start so, and Samba
  shows it as "Everyone: Full control".
- **The grant stays the outer limit.** A read-only grant refuses writes
  before an ACL is read.
- **Inheritance is copied when something is made** (`acl.Inherit`, RFC 8881
  section 6.4.3, as Windows does): a new file or folder gets its folder's
  inheritable entries, marked inherited, in the same transaction that
  makes it (`meta.CreateNew`). CREATOR OWNER entries become entries for the
  maker. With nothing to inherit, the maker gets full control. Changing a
  folder's ACL changes what is made from then on; `Volume.SetACLTree`
  (Windows' "replace all child object permission entries") rewrites what
  is below.
- **Entries for the owner stay theirs** (`acl.Normalize`): an entry for the
  owner or the file's group that applies to the file is kept as the user
  or group it named, so a new owner does not take over the old one's
  rights, as on Windows.

### Users and groups have ids

Every user has a numeric id from creation (users from before get one at
startup; the SMB user id of ADR-0020 became everyone's). Groups have ids
and members (system schema 4). Owners and ACL entries name these ids;
they are never given out twice, so a deleted user's entries grant nobody.
A pool import brings the ids: a user or group on the new node with the
same name takes the imported id, and one holding an imported id under
another name gets a new one, so the pool's files stay their owners'.

### Who is asking

Every `vfs` operation is done for the `vfs.Actor` its context carries --
a user id and group ids. A context without one acts as nobody, whom only
entries for everyone let in, so a forgotten actor can only refuse.
`vfs.System` skips the checks.

| Where | Acts as |
| --- | --- |
| SMB (the FUSE mount), SFTP, WebDAV | The signed-in user, with their groups (`Grant.Actor`) |
| NFS | The user the client's network names on the share, or nobody; never the ids the client sends |
| The web application | Administrators, as `vfs.System` with their own id: what they make is theirs, and no ACL keeps them out |
| The web application's *My shares* (ADR-0051) | Everyone else: the signed-in user, with their groups, inside their share's folder, as over WebDAV |
| Snapshots, restores, the server's own work | `vfs.System`; only it restores |

### What each operation needs

Listing needs ListDirectory; opening, ReadData, WriteData or AppendData
(checked when opened, as POSIX and Windows do); making, AddFile or
AddSubdirectory on the folder; deleting, Delete on the entry or
DeleteChild on its folder -- everything below, for a tree; renaming, the
delete and the add; a hard link, AddFile and WriteAttributes; times and
DOS flags, WriteAttributes; streams, the data rights; other extended
attributes, the named-attribute rights; ACLs, ReadACL and WriteACL.
Stat and lookups are not checked: Windows does not check passing through
folders either. Ownership: anyone with WriteOwner may make themselves the
owner, and nobody may give a file away; the owner, or someone with
WriteOwner, may move it to a group they are in.

`chmod` on an entry with an ACL is accepted and changes nothing, and the
mode NFS and SFTP show is what the ACL amounts to (`acl.ACL.Mode`), so
`cp -p`, `rsync -a` and SFTP clients keep working.

### Stored once

Inodes and their history records carry owner, group and an ACL id
(namespace schema 6, by `ALTER TABLE`: nothing is rewritten). Each distinct
ACL is stored once in `acls`; triggers count the inode and history records
naming it and remove it with the last, and its id is never reused, so
`vfs` keeps decoded ACLs by id. Thousands of files inheriting one ACL
store it once. Snapshots keep owners and ACLs as they keep every record
(ADR-0021); restores copy them; hard links share them (ADR-0025).

### Samba sees the volume's ACLs

Samba 4.17's `nfs4acl_xattr` keeps Windows ACLs as NFSv4.1 ACLs with
numeric ids (`encoding = xdr`, `version = 41`) in an extended attribute we
name. A spike on a patched mount decided three things:

- **A `user.*` attribute** (`user.tritondrive.acl`): Linux lets only
  privileged processes write `security.*` ones, and Samba writes as the
  user. The FUSE mount answers it from the volume's ACL and writes changes
  back through `Volume.SetACL`, as the user; no volume stores it, and
  `vfs` refuses the name as an ordinary attribute.
- **`vfs` inherits, and the mount keeps the marks.** After making a file,
  Samba writes the ACL it inherits, worked out itself without the
  inherited marks Windows shows -- and as root when the maker may not
  change permissions, which the mount refuses. The file already has its
  inherited ACL; a write that only drops the marks
  (`acl.DropsOnlyInherited`) leaves it.
- **Owner entries normalized**, as above: Samba stores the owner's own
  entries as OWNER@.

The mount shows owners and groups (nobody's for none), keeps modes 0666 and
0777 (`validate_mode = no` covers snapshots' read-only modes), lets owners
change by the rules (`nfs4:chown = yes`; Samba sets a new file's group to
the caller's Unix group, which changes nothing; `fruit:ignore_zero_aces =
no`, as Samba 4.22.6's Mac support otherwise ignores a new owner sent alone,
an ACL without entries, while reporting success), and answers `access(2)`
from the ACL. Samba checks the ACLs itself, and the mount checks them
again. Groups become Unix groups (`tdg-<name>`) in `/etc/group` with their
members, so Samba's sessions are in them; a change of members applies at
the member's next connection.

| Protocol | Owners | ACLs |
| --- | --- | --- |
| SMB | Windows' Owner; taking ownership | Windows' Security tab, enforced by Samba and the volume; inheritance marks kept |
| NFS | GETATTR's owner and group; the client's own ids for entries with none, as before | ACCESS answers from the ACL; every operation checked; a file another client opened is checked before it is used; chown to the network's user or their groups |
| SFTP | Owner and group ids; chown by the rules | Checked |
| WebDAV | -- | Checked; refusals are x/net/webdav's 403, 404 (PUT) or 405 (DELETE, MKCOL) |
| Web application | Owners in listings; set any | A Permissions dialog; groups; the user NFS clients act as |
| Web application, *My shares* (ADR-0051) | -- | Checked; refusals are `403 denied` |

### Speed

Benchmarks against the last commit, the two alternated five times
(medians): path lookups 5.7 → 6.0 µs (+5%); lookups while another caller
writes 7.2 → 7.6 µs; writes and overwrites within noise; listings of 30
entries 32.2 → 37.5 µs (+17%). A listing reads three more columns per
entry and carries larger records; the profile shows the cost spread
through the SQLite driver's scanning and allocation, with no single
hot spot. A check on an entry without an ACL costs a context lookup.

## Consequences

- `meta.Store` gains `CreateNew`, `SetOwner`, `SetACL` and `ACL`; `vfs`
  gains `Actor`, `WithActor`, `System`, `Permissions`, `SetACL`,
  `SetACLTree`, `Chown` and `Access`, and `Entry` owners; `adapter.Grant`
  an `Actor`; the system store groups and user ids for everyone.
- Administrators cannot be locked out from the web application; over
  shares they are ordinary users.
- Windows finds users and groups by name, and shows their names, through
  Samba's name service (lsarpc, samr). In Docker Desktop samba-dcerpcd
  fails to bind its pipe sockets (EINTR, on Samba 4.17 and 4.22 alike),
  so it could not be checked; SIDs work, and the web app sets
  permissions by name. The same failure leaves `smbclient -L` without a
  share list, which predates this ADR.
- Not done: groups from the identity provider, per-user quotas, audit
  entries (SACLs), ACLs over NFS (NFSv4) and WebDAV (RFC 3744).
- Tests: the model against Samba 4.17's own bytes; conformance cases in
  every namespace driver (owners and ACLs stored once and counted, kept by
  snapshots and restores, changed concurrently); upgrades from system
  schema 3 and namespace schema 5; `vfs` rights for every operation;
  FUSE, Samba (`smbcacls`), NFS, SFTP, WebDAV, the API and the web app.
  Of 60 deliberate bugs, 59 were caught by a test -- two only after a
  test was added for them: a reader opening a file with O_TRUNC, and an
  NFS client writing through a file another client left open. The other
  behaves the same either way: Samba 4.17 does not rewrite the ACL of a
  file the volume made with its inherited ACL, so the guard that keeps the
  inherited marks (`acl.DropsOnlyInherited`) is a safety net.
- A real run of the SMB image: a folder made over SMB owned by its maker;
  an ACL set in the web app that Samba, SFTP and WebDAV hold two users to;
  a file made over SMB inheriting it, marked inherited for `smbcacls`; a
  deny set over SMB; a snapshot keeping the ACL it saw, and restoring it;
  a user leaving a group refused at their next connection; ownership
  taken over SMB; the pool imported on a fresh node with its owners,
  groups and ACLs; and data written by the last commit's image opened by
  this one -- users given ids, files without owners or ACLs open to
  everyone with share access, and an ACL set afterwards holding.
- Not tested: Windows Explorer and macOS Finder themselves; `smbcacls`
  sends the same requests.
