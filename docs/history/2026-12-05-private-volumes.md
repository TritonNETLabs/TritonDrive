# 2026-12-05 — Private volumes

Locking at volume level: a volume's users read and write all of it, so a
volume should open for all of them, over every protocol, when one of them
signs in, and its administrator must always be able to open it. ADR-0045
records the design.

## What was found

- **The key must be sealed for people who are not signed in.** A volume's
  key is sealed for public keys, and a person's key pair comes from their
  password, so a new member, a new administrator or a new recovery key gets
  a copy while the volume is open, without anyone's password.
- **Someone who leaves takes the key with them.** Deleting their copy is
  not enough: the volume gets a new key the next time it is open, every
  file version's data key is re-wrapped by it, as in a master key rotation,
  and the old key is retired. It is recorded, and goes on after a restart.
- **A master key rotation must leave private volumes alone.** Their files'
  keys are wrapped by their own keys; the rotation's re-wrap passes over
  them, locked or open, and only a volume made private after the fact has
  versions still under the master key.
- **Reusing the key ring across a reopen kept volumes open.** Closing the
  file system now takes the volumes' keys out of the ring, so a restart,
  or the pool's file system replaced at an import, finds them locked.
- **Only password sign-ins can open one.** Samba checks an NT hash, NFS has
  no sign-in, S3 signs with a secret key: they use a volume someone else
  opened. The web app's password sign-in is for administrators; members
  sign in over WebDAV or SFTP, or open it from the web app with their share
  password when they sign in through the identity provider.
- **SMB calls a locked volume's share not found.** Samba cannot enter the
  share's folder on the FUSE mount (`EACCES`) and answers that the share
  does not exist; NFS refuses the mount as access denied.
- **S3's hourly sweep of unfinished uploads warned about each locked
  volume** at every start. It passes locked volumes over now.

## What was built

- `keys.SealFor` and `OpenSealed`, `keys.PasswordKey`, `Ring.Remove` and
  `WrapWith`, `Keeper.Holders` and `SlotKey`; `crypto.WithKEK`.
- The metadata's volume key (`volumes.key`), `vfs.FS.CreatePrivateVolume`,
  `OpenVolume`, `LockVolume`, `SwitchVolumeKey`, `RewrapVolumeKeys`,
  `RetireVolumeKey`; `vfs.ErrVolumeLocked` from every read and change of a
  locked volume.
- The system database's key pairs (`users.key`) and copies
  (`volume_keys`), merged at an import; `server/private.go`: holders,
  copies kept in step, the key change, opening at sign-in, `OpenVolume` and
  `LockVolume`.
- `POST /api/volumes` with `private`, `POST /api/volumes/{name}/open` and
  `/lock`, 403 `volume_locked`; *Create volume → Private*, the *Locked*
  badge, *Open* and *Lock* on the card, and the file browser's locked state
  with *Open*.
- The recovery bench's `TestRecoveryPrivateVolumeAfterARestart`.

## Checked

- The Go suite; the private volumes' server tests with the race detector;
  the web app's 147 tests.
- `20261204-113113-recovery`: 2 of 2. After a restart the web app was
  answered 403 `volume_locked`, NFS 4.2 and 3 were refused their mounts,
  and SMB's found no share. The share user's WebDAV sign-in opened the
  volume, and SMB, NFS 4.2 and NFS 3 read all 10 files right. Locked from
  the web app, NFS was refused again; the administrator's password opened
  it. The master key rotation and the import after it passed as before,
  with the private volume in the pool.
- A throwaway node from the bench's image: after a restart the private
  volume's card said *Locked* with *Open*, the file browser said it was
  locked and offered *Open*, a wrong password was refused in the dialog, a
  password sign-in opened it, and *Lock* locked it again.
- Not done: service accounts that open private volumes for unattended
  clients such as Kubernetes; making a volume private after it is made.
