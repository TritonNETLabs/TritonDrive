# ADR-0020: SMB and NFS shares

**Status:** Accepted — 2026-11-27. Amends ADR-0011: NFS is served by the
daemon itself, not through the FUSE mount; SMB comes through Samba over a
FUSE mount, as ADR-0011 planned. Amended by ADR-0024: symbolic links
and extended attributes are kept; by ADR-0025: hard links are kept; by
ADR-0026: files have owners and ACLs, and NFS clients act as a user; and
by ADR-0027: `adapter/smb` runs Samba's RPC servers too (share lists,
names and SIDs), each in a samba-dcerpcd of its own; and by ADR-0028:
locks bind every protocol (Samba hands its byte-range locks to the mount,
`posix locking = yes`), other protocols' changes reach the kernel's caches
at once, and Samba's run and lock directories are 0755; and by ADR-0030:
NFS clients lock (NLM and NSM on the NFS port, a port mapper on 111), so
they mount without `nolock`, and other protocols' changes are told to SMB
clients watching a folder; and by ADR-0031: the NFS port serves NFSv4.2
and 4.1 too, for the same shares, with the same handles; and by ADR-0039:
the control plane keeps its answers to every request's checks until
anything changes, a node's path is found in one read, the mount answers
the requests that follow a listing from the listing, and an NFS request
finds a handle's path once and reads entries by id.

## Context

ADR-0011 started shares with WebDAV and SFTP and planned SMB and NFS through
one FUSE mount of the volumes, with Samba and an NFS server serving it.
Building them showed the two protocols want different routes, and that each
brings security trade-offs a NAS whose first priority is security must make
explicit:

- **NFS in a container.** The kernel NFS server needs host modules and a
  privileged container; userspace NFS servers export FUSE mounts poorly,
  because NFS file handles must stay valid across renames and restarts. A
  Go NFSv3 server, go-nfs (what `rclone serve nfs` uses), can talk to the
  VFS directly -- but as published it writes every WRITE straight through
  (a file copied in 1 MiB pieces would re-encrypt each 4 MiB block four
  times), and its handler cannot tell which client a request came from
  after MOUNT.
- **NFSv3 has no user sign-in and no encryption.** The client says which
  user it acts for; the server cannot check. Only Kerberos (sec=krb5p)
  changes that, and no Go server offers it.
- **SMB** is the most attacked protocol on a NAS. The only Go SMB server is
  young and written for macOS clients; Samba is mature. Samba needs a local
  filesystem, root, and each user's NT hash -- an unsalted MD4 of the
  password, which bcrypt hashes cannot give it.

## Decision

### NFS: in the daemon, by client address

- **A fork of go-nfs** (`adapter/nfs/nfsv3`, Apache-2.0, changes listed in
  its README) serves NFSv3 and MOUNT on one port (`TD_NFS_LISTEN`, off by
  default; clients mount with `port=` and `mountport=` set to it, `nolock`).
  The fork passes each request's client address to the handler, honours
  unstable writes and COMMIT, bounds request sizes, and keeps errors'
  meaning.
- **Access is by client network**, per share and read-only or read-write
  (`share_nfs` in the system store; the most specific network decides). It
  is checked at MOUNT and on every request, so taking a network off a share
  stops its clients at once. Networks covering every address (`/0`) are
  refused.
- **File handles** are a share id and an inode id. Inode ids are never
  reused (namespace schema 2, AUTOINCREMENT), so a handle never reaches a
  newer file; a handle is honoured only while the inode is inside the
  share's folder.
- **Files stay open between requests**: READs share a handle, so they read
  ahead (ADR-0018); unstable WRITEs gather in it and are committed at the
  client's COMMIT, when they are stable writes, or when the file has been
  idle ten seconds. The write verifier changes on restart, so clients resend
  what they had not committed.
- Files show as owned by the user the client acts for; there are no links,
  owners or locks.

### SMB: Samba over a FUSE mount, in its own image

- **`adapter/fuse`** mounts the shares (go-fuse, as root, `allow_other`):
  one directory per share. **`adapter/smb`** writes Samba's configuration,
  runs smbd (`--foreground`), restarts it if it stops, and reloads it when
  users, shares or SMB passwords change (`adapter.SMBDirectory.Changed`):
  with SIGHUP for new connections, and `smbcontrol` for the smbd of each
  client already connected, so new shares open for them too (2026-12-23).
- **Samba acts as each user's own Unix account**, `td-<name>` (the prefix
  keeps a TritonDrive user called `root` from ever being the system's), with
  a user id given once and never again (`smb_uid`, `smb.last-uid`). The
  FUSE layer maps the caller's id back to the user and asks for their
  grants **on every request**: a revoked share, a read-only grant or a
  removed SMB password applies at once, whatever Samba or the kernel
  cached. Samba's own share list (`valid users`, `write list`) only turns
  people away earlier -- but Samba decides whether a connection to a share
  is read-only when it is opened and keeps that through a reload, so a
  user given write access to a share they could only read loses their
  open sessions, and their client reconnects with it (2026-12-14). Samba resolves a share's path as root, so root may
  look names up and read attributes in any share, and do nothing else.
- **SMB passwords are separate and random**: made by the person, or by an
  administrator for a user who does not sign in to the web app, and shown
  once. Their NT hash is sealed at rest like every secret (ADR-0012) and
  written unsealed only to Samba's password file, in a tmpfs. A random
  password's MD4 gives nothing away; a new password, or none, ends the
  user's open sessions.
- **Locked down:** SMB3 only, encryption required (the server demands it of
  every session), NTLMv2 only, no guest, no NetBIOS, `invalid users = root`.
- **Writes** are buffered per open file and committed when the client
  flushes (`strict sync`), when Samba closes the file, or when its writes
  pause for two seconds while Samba keeps it open -- so other protocols and
  the pool see them promptly.
- **A separate image** (`runtime-smb`, tags `*-smb`): Debian with Samba and
  tini, running as root with `/dev/fuse` and `CAP_SYS_ADMIN`. The default
  image stays distroless, unprivileged and free of Samba.

## Consequences

- NFS is for trusted networks and VPNs: anyone on a listed network can use
  the share, and traffic is not encrypted. The web app and the operations
  guide say so where networks are listed.
- The SMB image is privileged and about ten times the default image's size;
  a Samba hole runs as root next to the daemon that holds the keys. Only
  those who want SMB pay that.
- Windows clients use port 445 only, so the SMB container needs the host's
  port 445.
- No extended attributes, owners, ACLs or links: Windows file attributes are
  not kept, macOS keeps its metadata in `._` files, and everything shows as
  owned by root (SMB) or by the user the client claims (NFS). Locks hold
  within a protocol only: Samba keeps its own; NFS clients mount `nolock`.
- SMB passwords are not carried over by a pool import: their user ids could
  clash with the new node's. People make new ones.
- tritond must never start a program whose working directory is inside the
  mount: until the program starts, the FUSE server it would wait for --
  tritond -- waits for it. go-fuse opens `/dev/fuse` without close-on-exec;
  the mount marks it so, or smbd would inherit it and hang on a dead mount
  after tritond stopped.
