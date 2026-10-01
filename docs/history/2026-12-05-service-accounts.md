# 2026-12-05 — Service accounts, and NFS clients that wait

Private volumes (ADR-0045) lock at every restart and open only with a
password. A Kubernetes cluster's NFS mounts, or a backup job, have nobody
to type one. This is the first step towards private volumes as Kubernetes
volumes: a credential such a client holds, and NFS mounts that wait for the
volume rather than fail. ADR-0046 records the design; a CSI driver that
uses them comes next.

## What was found

- **A service account's key pair can be its token.** Copies of a volume's
  key are sealed for public keys, so an account whose token is an X25519
  private key gets copies like a person, and the node keeps only the
  public half: a restart still finds the volume locked.
- **A replaced token is a member leaving.** Whoever had the old token may
  have kept the volume's key, so each volume the account held changes key
  at its next opening. Replaced while the volume is locked, the account
  holds nothing until someone opens it.
- **"Try again later" is the NFS answer for a locked volume whose clients
  should wait**: `NFS4ERR_DELAY` and `NFS3ERR_JUKEBOX`. go-nfs's NFSv3
  procedures each choose their own status for an error, so the JUKEBOX
  answer is made in one place, for any error that carries `EAGAIN`.
- **NFSv3 hid a locked volume behind other errors.** GETATTR answered
  `IO`, LOOKUP `NOTDIR` for a locked folder and `NOENT` for a locked
  volume's names -- which Linux remembers, so files seemed gone -- and
  ACCESS answered OK granting nothing, which Linux takes for "permission
  denied" and does not retry. The bench found the last: an NFS 3 mount made
  before the restart failed its reads at once instead of waiting. They
  answer `ACCES`, or JUKEBOX when the share's clients wait.
- **Linux does not wait at an NFSv3 mount.** It asks FSINFO when it mounts
  and does not retry it on JUKEBOX: the mount fails (`mount system call
  failed`). NFSv4 mounts wait, and NFSv3 mounts made earlier wait in their
  reads and writes. Unattended clients mount over NFSv4.2.

## What was built

- `keys.NewServiceToken`, `ParseServiceToken` (`TDSA1-`, the recovery
  keys' text form); `PasswordKey.Private` refuses a key pair no password
  makes.
- The system database's `users.service` and `shares.nfs_wait`, merged at
  an import.
- `server/service.go`: `CreateServiceAccount`, `NewServiceToken`,
  `ServiceShares`; service accounts refused passwords, share and SMB
  passwords, S3 keys and the administrators' role.
- `vfs.Volume.WaitWhileLocked` and `ErrVolumeLockedWait`; NFS's `EAGAIN`
  for it, `nfsv3.tryAgain`; a share's `nfs_wait` giving waiting grants.
- `POST /api/service-accounts`, `POST /api/service-accounts/{name}/token`,
  `GET /api/service/shares` and `POST /api/service/open` with a bearer
  token; *Users → Add service account*, *Make a new token*, and the share
  dialog's *Clients wait while the volume is locked*.
- The recovery bench's `TestRecoveryServiceAccountAfterARestart`.

## Checked

- The Go suite with the race detector; the web app's 149 tests.
- `20261204-123301-recovery`: 3 of 3. After a restart, NFS 4.2 and NFS 3
  clients that had mounted the share before, and an NFS 4.2 client
  mounting it, were all still waiting 30 seconds into the lock; a new NFS
  3 mount failed. The service account's token opened the volume with
  nobody signing in, and the three read all 10 files right, NFS 3 0.8 s
  after the opening and NFS 4.2 11.2 s and 11.3 s after: Linux's pause
  between NFSv4 retries grows to 15 seconds. Two earlier runs found the
  NFSv3 mount that does not wait and the ACCESS answer that failed reads.
- Not done: the CSI driver; Tang.
