# 2026-11-28 — Owners and ACLs

After hard links, the maintainer asked for owners and ACLs to be designed
and then built with the recommended choices: Windows/NFSv4.1 ACLs as the
one model, NFS clients acting as the user their network names,
administrators bypassing ACLs in the web application only, existing data
without ACLs (everyone with share access, as before), chmod on an entry
with an ACL accepted and ignored, and groups from the identity provider
later. ADR-0026 records the result.

## What was decided

- **Ids for everyone.** Every user gets a user id when made (users from
  before get one at startup); groups have group ids and members. Ids are
  never given out twice, and a pool import brings them, so the pool's
  files stay their owners'.
- **One model, checked in `vfs`.** `vfs/acl` holds ordered allow and deny
  entries with Windows' rights and inheritance; every `vfs` operation acts
  for the context's `vfs.Actor` and checks the rights it needs. No actor
  is nobody, so a forgotten one can only refuse.
- **No ACL, as before.** An entry without an ACL lets in everyone the
  share lets in. New entries inherit their folder's ACL when made, in the
  transaction that makes them.
- **Stored once.** Inodes and their history carry owner, group and an ACL
  id (namespace schema 6); each distinct ACL is stored once, counted by
  triggers, and goes with its last use.
- **Samba sees the volume's ACLs** through nfs4acl_xattr and an attribute
  the FUSE mount answers.

## What went wrong, and what it taught

- **The spike changed the design in three places.** Run first, against
  Samba 4.17 over a patched FUSE mount:
  - Linux lets only privileged processes write `security.*` attributes,
    and Samba writes as the user: the ACL lives in a `user.*` attribute
    the mount intercepts.
  - Samba rewrites a new file's ACL without the inherited marks, and as
    root when the creator may not change permissions, which the mount
    refuses: so `vfs` inherits when it makes the file, and the mount
    keeps the marks when a write only drops them.
  - Samba stores the owner's own entries as OWNER@, so a new owner would
    take them over: entries are kept for the user they named.
- **Samba's RPC services do not start in Docker Desktop.** samba-dcerpcd
  fails to bind its pipe sockets (EINTR) on Samba 4.17 and 4.22 alike, on
  tmpfs too and without seccomp. Name lookups (and `smbclient -L`'s share
  list) fail; SIDs work. Tests use SIDs and `smbcacls --numeric`; one
  flaky test came from lookups that sometimes worked.
- **Test mistakes, not product ones.** A file read back without an actor
  looked emptied; a JSON reply decoded into a reused variable kept an old
  name; Bob's delete in a folder giving him "delete contents" was allowed,
  as Windows allows it. Each was the test's.
- **x/net/webdav's statuses.** A refused PUT is 404, a refused DELETE or
  MKCOL 405: the library's choice, documented, not changed.

## Checked

- The ACL model against bytes Samba 4.17 wrote; conformance cases for
  owners and ACLs in every namespace driver, with snapshots, restores and
  concurrency; upgrades from system schema 3 and namespace schema 5.
- `vfs` rights for every operation; FUSE (`setfattr`, `chown`), Samba
  (`smbcacls`: ACLs set, enforced by Samba and the volume, inherited marks
  kept, ownership taken), NFS (ACCESS, owners, chown, shared open files),
  SFTP, WebDAV, the API and the web app.
- Deliberate bugs, benchmarks and real runs: see ADR-0026.

## Not done

- Groups from the identity provider; per-user quotas; audit entries
  (SACLs); ACLs over NFS (NFSv4) and WebDAV (RFC 3744).
- Windows' own Security tab and object picker, which need Samba's name
  service: untested here.
