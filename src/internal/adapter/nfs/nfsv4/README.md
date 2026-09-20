# nfsv4: a fork of tailscale/nfsv4

This package is [github.com/tailscale/nfsv4](https://github.com/tailscale/nfsv4)
v0.0.0-20261009133106-e2e063347e86 (BSD 3-Clause License, see `LICENSE`),
copied in and changed for TritonDrive's NFSv4.1 and 4.2 shares (ADR-0031).
Upstream is a read-only NFSv4.1 server for virtual filesystems: sessions,
COMPOUND, attributes, opens, callbacks and read delegations. The adapter
around it is the parent package, `adapter/nfs`, which serves it on the NFS
port beside NFSv3.

Changes from upstream, most of them in files of their own
(`tritondrive.go`, `ops_write.go`, `ops_lock.go`, `ops_xattr.go`):

- **Changes.** An FS that implements `Writer` is changed through CREATE
  (folders and symbolic links), REMOVE, RENAME, LINK, SETATTR, WRITE and
  COMMIT, with each folder's change information, and OPEN makes files
  (UNCHECKED4, GUARDED4, EXCLUSIVE4 and EXCLUSIVE4_1) and opens them for
  writing. Upstream answered all of them with NFS4ERR_ROFS. WRITE replies
  with a write verifier new each start, so clients resend what was not
  committed. A resent exclusive create, with the same verifier, gets the
  file it made, for ten minutes (the session's reply cache covers most
  resends anyway). Settable attributes are size, mode, owner, group, the
  modification and access times, and the ACL (`SetAttrs`); SETATTR's
  result holds the attributes set whatever its status, as RFC 8881 has it.
  ALLOCATE, DEALLOCATE, COPY, CLONE and WRITE_SAME are NFS4ERR_NOTSUPP.
- **Share reservations.** OPEN's deny bits are kept and enforced among
  NFSv4 clients (NFS4ERR_SHARE_DENIED); a WRITE with the anonymous
  stateid against an open that denies writing is NFS4ERR_LOCKED. A WRITE
  through an open, or lock state, without write access is
  NFS4ERR_OPENMODE. Stateids the server does not know are taken as the
  anonymous one for WRITE, as upstream takes them for READ.
- **Byte-range locks that conflict.** An FS that implements `Locker` takes
  LOCK, LOCKT and LOCKU; a refused lock replies NFS4ERR_DENIED with the
  lock in the way, named by its NFSv4 client and lock owner if it is one's,
  or else by who holds it. Upstream granted every lock (read-only files
  cannot conflict) and refused write locks. A lock needs its open's
  access. Lock owners are `LockOwnerOf` the client's name for itself and
  the lock owner's, which outlive a restart. A lock state still holding
  locks is not freed (NFS4ERR_LOCKS_HELD); closing a file, or the server
  dropping a client, releases its locks (`Locker.Forget`).
- **Leases.** A client holding locks or share reservations loses its state
  when its lease runs out, not after upstream's hour of courtesy, as its
  state keeps others out.
- **Grace period** (`Server.Grace`, `InGrace`). After a restart, the
  clients that held locks may reclaim them until each says
  RECLAIM_COMPLETE, or the lease time passes; then the FS is told. A lock
  reclaim at other times, or by another client, is NFS4ERR_NO_GRACE. Opens
  are reclaimable at any time, as upstream had it.
- **Revoked locks** (`Server.RevokeLocks`): an administrator's release
  drops the lock state, without telling the client. Linux clients (6.6),
  told with SEQ4_STATUS_ADMIN_STATE_REVOKED, test only their open states
  and reopen their files for as long as the flag stays.
- **Extended attributes** (RFC 8276). An FS that implements `Xattrer`
  answers GETXATTR, SETXATTR, LISTXATTRS and REMOVEXATTR over NFSv4.2,
  with the xattr_support attribute and ACCESS's XAREAD, XAWRITE and XALIST
  bits. Names are without a namespace; values up to 64 KiB. Upstream
  answered NFS4ERR_NOTSUPP.
- **ACLs.** With `Server.ACLs`, the acl and dacl attributes are supported
  (aclsupport: allow and deny entries), read from `Attrs.ACL` and set
  through `SetAttrs.ACL`.
- **Lock notices** (`notify_lock.go`, ADR-0043). An FS whose Locker is a
  `LockWatcher` says when one of a file's locks goes. OPEN then sets
  OPEN4_RESULT_MAY_NOTIFY_LOCK, and a client refused a blocking lock
  (READW_LT, WRITEW_LT) is sent CB_NOTIFY_LOCK, naming the file and its
  lock owner, once one of the file's locks goes: for a lease time after the
  refusal, at most 256 waits a client. Upstream sent none.
- **Delegations kept by object** (ADR-0043). With an FS that is an
  `ObjectKeyer`, delegations, recalls, share reservations and the opens
  that refuse a delegation are kept by the object a handle names, not by
  the handle: two handles of one file share them.
  - Read delegations are not granted to reclaims (CLAIM_PREVIOUS), while
    any client has the object open to write, or for `RecallHoldoff` after
    a recall for a change.
  - `RecallKeys` recalls an object's delegations but those of the client
    making the change, and returns once they are back or revoked;
    `RecallAll` recalls every one. `QuietChange` is the lock-free path
    for a change while none is held: a grant racing it is refused.
  - `RecallTimeout` is a deadline from the recall's start, after which the
    delegation is revoked. Upstream waited a lease time from its first
    CB_RECALL, and recalled only for its own opens.
- **Attributes** the server supports depend on the FS (`fsAttrs.supported`):
  time_access_set and time_modify_set, which are never read, when it is a
  Writer; cansettime is true then.
- `Opener.Open` is told the access asked for, and a reopen for writing is
  checked again.
- **A listing's short first page** (ADR-0039). A READDIR from cookie 0
  that asks for the entries' handles returns at most 17 entries
  (`FirstPageWithHandles`); upstream filled every page. Linux's client
  ends a listing's first getdents call after 19 entries, the "." and ".."
  it makes itself among them, when its first reply holds more. Its later
  calls ask for attributes only once the process has looked entries up,
  which `find` does not; before Linux 6.8 they ask for no file types
  either, and `find` then looks every file up. Pages after the first are
  filled as before.
- **The FS's own data for a COMPOUND** (`Request.FSData`, ADR-0039). Every
  COMPOUND gets a Request of its own, so an FS can keep what one operation
  found for the next: TritonDrive keeps where each handle PUTFH put is,
  for the LOOKUP, OPEN, ACCESS and READ after it.
- **Attributes reused across a COMPOUND** (`AttrOmitter`, ADR-0039). An FS
  whose GetAttr and Lookup return every attribute but a few, whatever they
  are asked for, says which; a GETATTR after PUTFH, LOOKUP or OPEN then
  uses what they fetched unless it asks for one of those. Upstream reused
  PUTFH's only for the basic attributes, so Linux's GETATTR, which asks for
  space_used, rawdev and mounted_on_fileid besides, called GetAttr again;
  and it took LOOKUP's attributes for all of them, ACLs included, which
  Lookup does not return.
- The implementation id is TritonDrive's. Upstream's command, conformance
  tests, local-directory filesystem (`osfs`) and kernel mount tests are
  left out; its protocol tests stay, with the in-memory filesystems they
  use (`memfs`, `nodefs`, `internal/testfs`), and pass. Its test client is
  `nfs4client`, out of `internal/` so the adapter's tests can use it.
