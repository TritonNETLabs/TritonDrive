# Planned for later

Work that is planned but not started, with the choices made so far and
what was found while planning. Each piece gets its own ADR when it is
built. Remove a piece from here once it is.

These are what is left of the protocol gaps planned on 2026-12-15. The S3
pieces of that plan are built: buckets, tags and CORS (ADR-0072),
versioning (ADR-0073), Object Lock (ADR-0074), lifecycle rules
(ADR-0075) and bucket policies (ADR-0076).

## F. Links made over SMB

**Size:** small to medium.

**The gap.** Windows (`mklink`) and macOS can make symbolic links on an SMB
share. Samba takes the request, but saves the link as an empty file and
keeps the link itself in an extended attribute. SMB clients see a link;
NFS, SFTP, WebDAV and the web app see an empty file.

**What was found.** A throwaway Samba was sent the request Windows sends
for `mklink` (`FSCTL_SET_REPARSE_POINT`). Samba 4.22 and 4.25 both accept
it and do the same: an empty file, with DOS attributes `0x420`, and the
reparse data in `user.SmbReparse`.

**Plan.**
- When Samba closes one of these files, TritonDrive's mount turns it into
  a real symbolic link (ADR-0024). This covers Windows' and macOS' links,
  and Linux's NFS-style and WSL-style ones, which use the same reparse
  data with other tags.
- Targets: `\` becomes `/`. An absolute Windows target like `C:\...` is
  kept as written, but never followed, as other links outside the share
  aren't today.
- What SMB clients see doesn't change: links stay followed for them.
  Windows doesn't follow links on a server unless someone changes its
  settings (`fsutil behavior set SymlinkEvaluation`), so showing them as
  links would mostly break things.

**Testing.** With impacket, which sends what Windows sends. Real Windows
and Finder stay untested; say so in the ADR.

## G. NFSv4.0

**Size:** large.

**The gap.** TritonDrive serves NFSv4.1 and 4.2 (ADR-0031), not 4.0. macOS
15 and older, and older Linux and BSD clients, speak only 4.0. Today they
fall back to NFSv3, or fail. The server refuses minor version 0 in
`nfsv4/compound.go` (the `cp.minor != 1 && cp.minor != 2` check).

**Plan.**
- Add 4.0's own way of keeping track of clients beside 4.1's sessions:
  `SETCLIENTID` and `SETCLIENTID_CONFIRM`, `RENEW`, `OPEN_CONFIRM`,
  `RELEASE_LOCKOWNER`, and replies kept per open and lock owner's sequence
  number, since 4.0 has no session slots to replay from. Files, locks and
  ACLs work as for 4.1, and bind the other protocols the same way.
- **No delegations for 4.0 clients** (the pick). In 4.0 the server has to
  open a new connection back to the client to recall one, which
  firewalls and NAT usually block. 4.1 calls back over the client's own
  connection, so it keeps them.
- After a restart, 4.0 clients get a fixed grace period to reclaim their
  locks, as 4.1 clients do (ADR-0043).

**Testing.** Linux mounts with `vers=4.0` in the `shares` test service,
like the existing kernel tests. A macOS client stays untested unless one is
at hand.

## H. NFS with Kerberos

**Size:** large. Deferred on 2026-12-15 for its size.

**The gap.** NFS has no sign-in: access is by the client's address, and
everyone on a machine acts as the network's user (ADR-0026). Kerberos
makes the client prove which user it is.

**Plan.**
- `krb5`, `krb5i` (signed) and `krb5p` (encrypted), on NFSv3 and NFSv4.
- You bring your own realm (Active Directory, FreeIPA or MIT) and upload
  a keytab in *Settings → NFS*. TritonDrive doesn't run a Kerberos server.
- Names: `alice@REALM` is the user named alice (the pick), with an
  optional Kerberos name per user for when they differ.
- Shares: each share's networks list which levels they may use (`sys`,
  `krb5`, `krb5i`, `krb5p`). With Kerberos, each user's own share access
  applies, as over SMB, instead of the network's user.
- Still to decide: what a machine's own key gets. Linux mounts, and acts
  for root, with the machine's key. One choice is the network's user, as
  without Kerberos.
- MOUNT's reply and NFSv4's `SECINFO` must list the levels a share allows;
  NFSv4 answers `WRONGSEC` for the others.

**What was found.**
- Each NFS server reads the caller's credentials in one place:
  `nfsv3/conn.go` (`handle`, through `unixCred`) and `nfsv4/conn.go`
  (`handleCall`, through `parseCred`). Both refuse other kinds today.
  RPCSEC_GSS (RFC 2203) goes there: setting up a context, checking each
  call's signature, and signing or encrypting the arguments and results.
- It would add gokrb5. Not yet checked: whether gokrb5 builds the reply
  that proves the server to the client (AP-REP), and whether it can make
  encrypted tokens (needed for `krb5p`). Either may need writing.
- Testing needs a test realm (MIT's KDC) and `rpc.gssd` in the `shares`
  test service, and two kernel modules, `auth_rpcgss` and
  `rpcsec_gss_krb5`, loaded in Docker's kernel and on CI's runner.
  Loading them on a developer's machine needs its owner's OK.

## Left out on purpose

- **SMB locks that survive a restart.** Samba's persistent handles are
  the only way. They would stop SMB locks binding the other protocols, and
  Samba warns they cost a lot of speed (they need `posix locking = no`).
  Worth another look if Samba drops that need.
- **Viewing and changing ACLs over WebDAV and SFTP.** ACLs already apply
  over both, and SFTP shows what an ACL allows as permission bits. No
  common client could use more: SFTP version 3 (OpenSSH, WinSCP,
  FileZilla) has no ACLs, and Explorer, Finder, davfs2 and rclone don't use
  WebDAV's ACL extension. ACLs are changed in the web app, over SMB or over
  NFSv4.
