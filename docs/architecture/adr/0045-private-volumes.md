# ADR-0045: Private volumes

**Status:** Accepted — 2026-12-05. Builds on ADR-0044: a volume may have a
key of its own, which the node does not keep, sealed for the volume's
members, the administrators, and the node's recovery keys and
passphrases. Amends Layer 2's key management (L2-R9) and Layer 4's volumes
(L4-R4).

## Context

ADR-0044 keeps the master keys in key slots. The node's own slot opens at
start, from its key file, so the node reads every volume unattended: anyone
who has the machine -- its disk, or the key file and a copy of the clouds --
reads everything.

Users are given volumes through shares, and read and write a whole volume.
Some volumes should be readable only while someone who may use them is
there: a person's or a team's files, not the media library. That person may
use the web app, WebDAV, SFTP, SMB or NFS, and the volume should open for
all of them at once, from one sign-in. Several users share a volume, and the
administrator who made it must always be able to open it.

## Decision

### A volume's own key

- **A private volume has a key of its own**, 256 random bits, named by its
  fingerprint like a master key. Its files' data keys are wrapped by it, not
  by the master key (`crypto.WithKEK`). The volume's record in the metadata
  names the key (`volumes.key`), so the node knows at start which volumes are
  private, and holds none of their keys: every private volume starts
  **locked**.
- **Private is chosen when the volume is made** (*Create volume → Private*,
  `POST /api/volumes` with `private`). The file system can make a volume
  private later (`vfs.FS.SwitchVolumeKey` from the master key, then the
  re-wrap below); nothing offers it yet.
- **A locked volume refuses everything**: listings, reads, changes, through
  new handles and ones already open (`vfs.ErrVolumeLocked`, which is
  `fs.ErrPermission`). The web app answers `403 volume_locked`, WebDAV 403,
  SFTP permission denied, and NFS refuses the mount (`access denied by
  server`) or, on one already made, answers `ACCES`. Samba cannot enter the
  share's folder on the FUSE mount (`EACCES`), and says the share does not
  exist: Linux's `mount -t cifs` fails with `mount error(2)`, Windows with
  "the network name cannot be found". Its snapshots' schedule goes on,
  other volumes are untouched, and S3's sweep of unfinished uploads passes
  it over until it is open.

### Who holds it

- **Holders**: the volume's members -- the users its shares give access
  to, and those NFS clients of its shares act as -- every administrator, and
  each of this node's recovery keys and passphrases. Not the node's own
  slot: that is what keeps a restart from opening it.
- **The key is sealed once for each holder** (`keys.SealFor`: X25519, HKDF,
  AES-GCM), bound to the volume, the key and the holder, and kept in the
  system database (`volume_keys`). Sealing needs only a holder's public key,
  so copies are made for people who are not signed in.
- **A person's key pair comes from their password** (`keys.PasswordKey`):
  the private key is Argon2id of the password and a salt, as a passphrase
  slot's is, and only the public key and the salt are stored (`users.key`).
  Setting a password, or a share password for someone who signs in through
  the identity provider, makes a new key pair; their copies are sealed again
  for it. A user from before private volumes gets one at their next
  password sign-in.
- **Copies follow the holders.** After a change to users, shares or key
  slots, each private volume's copies are brought in step: a holder who is
  gone loses theirs, one whose key pair changed loses the old, and while the
  volume is open new holders get one. A volume nobody could open is
  refused: one needs an administrator with a password, or a recovery key or
  passphrase.
- **Someone who stops being a holder takes the key with them** -- they could
  have kept the key itself -- so the volume gets a new key the next time it
  is open: the new key is sealed for every holder, made current, every file
  version's data key, live and kept for snapshots, re-wrapped by it
  (`vfs.FS.RewrapVolumeKeys`; only metadata changes), three metadata
  snapshots taken, then the old key's copies deleted and the key retired.
  It is recorded (`volume_key_change:<volume>`) and goes on after a restart,
  at the next opening. As with ADR-0044's rotation, files are not encrypted
  again: someone who kept the old key and a copy of the old metadata still
  reads what has not changed since.

### Opening and locking

- **A password sign-in opens what its user holds**: the web app's, and a
  share's over WebDAV or SFTP. While a private volume is locked, each such
  sign-in makes the user's private key and opens the locked volumes it has
  copies for, before the request is served. Argon2id runs at most two at a
  time.
- **SMB, NFS and S3 sign-ins cannot open one**: Samba checks an NT hash, NFS
  has no sign-in, and S3 signs with a secret key, so none has the password.
  They use the volume once someone has opened it.
- **Opening by hand**: *Volumes → Open* (`POST /api/volumes/{name}/open`)
  with the password of whoever is signed in, or, for an administrator, one
  of the node's recovery keys or passphrases. People who sign in through
  the identity provider use their share password.
- **Locking**: *Volumes → Lock* (`POST /api/volumes/{name}/lock`), by an
  administrator or a holder. The key leaves memory; open files fail from
  then on. A volume stays open until locked, or until the node stops.
- **A master key rotation leaves private volumes alone**: their data keys
  are wrapped by their own keys, which the master key does not open.
- **An import brings the copies along**, in the system database. On the new
  machine the volume is locked; a recovery key or passphrase, or a member's
  password, opens it, and the new administrator gets a copy from then on.

## Consequences

- **What it protects**: a private volume's file contents, against someone
  who has the machine, its key file or its disk, and the clouds, but no
  holder's password, recovery key or passphrase. A restart -- a stolen
  machine started elsewhere -- finds it locked.
- **What it does not**:
  - **Names, sizes and the folder tree are not encrypted by the volume's
    key.** They are in the metadata, sealed with the master key in the
    clouds' snapshots and plain in the node's database. Only file contents
    need a holder's secret; the node's refusal to list a locked volume is a
    rule, not cryptography.
  - **Administrators can always open every private volume**, as asked:
    the volume protects against the machine, not against its administrator.
  - **While open, the key is in the node's memory**, and someone who
    controls the running node reads the volume.
  - **A forgotten password** leaves the volume to the other holders, and to
    the recovery keys and passphrases.
- **Unattended starts no longer serve private volumes**: they wait for a
  sign-in. Kubernetes volumes and other unattended users of a share need
  someone, or something, to open it; nothing does yet.
- **Costs.** A sign-in that opens volumes runs Argon2id once (64 MiB);
  later ones, while nothing is locked, run nothing extra. Copies are small
  rows: holders times keys. On the bench (`20261204-113113-recovery`), after
  a restart the web app was answered `403 volume_locked`, NFS 4.2 and 3
  were refused their mounts and SMB's found no share; the share user's
  WebDAV sign-in opened the volume, and SMB, NFS 4.2 and NFS 3 then read
  all 10 files right. Locked from the web app, NFS was refused again, and
  the administrator's password opened it.
- **Not done**: making a volume private, or not private, after it is made;
  service accounts that open volumes for unattended clients such as a
  Kubernetes cluster.
- Tests: `keys.TestSealFor`, `TestPasswordKey`, `TestRingWrapWithAndRemove`,
  `TestKeeperHolders` (sealed for one key and no other, bound to its AAD;
  a password's key pair; a key added to and removed from a ring, the
  current one refused); `crypto.TestWithKEK`; `metatest`'s volumes (a
  volume's key kept and changed); `systemtest`'s `VolumeKeys` and the merge
  (copies kept, replaced and deleted; key pairs and copies merged at an
  import); `vfs.TestPrivateVolume` (every read and change refused while
  locked, through open handles too; snapshots go on; other volumes and a
  master key rotation untouched; locked after a restart, and opened only by
  its key), `TestVolumeKeyChange` (writers throughout; every version
  re-wrapped by the new key, a restart in between opening with both),
  `TestMakeVolumePrivate`; `server.TestPrivateVolumes` (copies for every
  administrator, member and recovery key; a restart locks; a share sign-in,
  an administrator and a recovery key open; a member who leaves loses their
  copy and the volume gets a new key), `TestPrivateVolumeChangesWhileLocked`,
  `TestPrivateVolumeNeedsAHolder`, `TestImportPrivateVolume`;
  `httpapi.TestPrivateVolumeRoutes`, `TestStatusMapping`; `s3.TestMultipart`'s
  sweep (a locked volume passed over); the web app's
  Volumes and Files tests; and on the bench, the recovery suite's
  `TestRecoveryPrivateVolumeAfterARestart`.
