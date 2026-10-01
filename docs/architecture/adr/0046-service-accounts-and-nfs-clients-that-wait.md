# ADR-0046: Service accounts, and NFS clients that wait

**Status:** Accepted — 2026-12-05. Builds on ADR-0045: unattended clients
open the private volumes they use with a token of their own, and NFS
clients can wait for a locked volume rather than be refused. Amends Layer
3's NFS (L3-R9, L3-R18) and Layer 4's users and shares (L4-R5, L4-R11).

## Context

A private volume (ADR-0045) is locked after every restart, and opens when
one of its holders signs in with a password, or opens it with a password,
recovery key or passphrase. Some of its users are not people: a Kubernetes
cluster mounting a share as a persistent volume, a backup job over NFS.
Nobody is there to type a password, and their clients mount at start: a
mount refused while the volume is locked is a pod that fails and restarts,
or a job that gives up.

Such a client needs a credential of its own that opens the volumes it uses
-- and only those -- that an administrator can give it, replace and take
away; and its NFS mounts should wait for the volume rather than fail.

## Decision

### Service accounts

- **A service account is a user with no password** (*Users → Add service
  account*, `POST /api/service-accounts` with its `name`). Like any user it
  has a user id, may be on shares' access lists, and NFS clients may act as
  it -- usually that: a cluster's NFS clients act as its service account,
  and own what they make by its id. It signs in nowhere: a password, a
  share password, an SMB password, an S3 key or the administrators' role
  are refused (400), and nothing it is given lets it into the web app.
- **Its token is a key pair's private half**: an X25519 key, written as a
  recovery key is (base32 with a checksum, ignoring case, spaces and
  dashes) after `TDSA1-`, and shown once. The node keeps only the public
  half, as the account's key pair (`users.key`, a `keys.PasswordKey` with
  no password to make it), so private volumes' keys are sealed for it as
  for a person: a member's copy, made while the volume is open.
- **The token opens what the account holds.** `POST /api/service/open`,
  with the token as a bearer token (`Authorization: Bearer TDSA1-...`), no
  session and no CSRF header -- browsers never send that header by
  themselves. It opens the locked volumes of the account's shares that it
  holds a copy for -- only the share named by `{"share": ...}`, if one is
  -- then answers the account's shares with each volume's state. A share
  whose volume stays locked is `403 volume_locked`: the account has no
  copy yet, and gets one the next time a member or an administrator opens
  the volume. `GET /api/service/shares` (`?share=`) lists them without
  opening anything. A wrong token, or one since replaced, is `401
  bad_token`. Opening costs one X25519 agreement per copy: no Argon2.
- **A new token** (*Make a new token*, `POST
  /api/service-accounts/{name}/token`) stops the old one at once. Whoever
  had the old one could have kept the keys it opened, so its copies are
  deleted and each private volume it held changes key at its next opening,
  as when a member leaves (ADR-0045). If the volume is open, the account
  gets a copy for its new token at once; if not, the next time someone
  opens it. Deleting the account is a member leaving.

### NFS clients that wait

- **A share may have its NFS clients wait while its volume is locked**
  (*Clients wait while the volume is locked*, offered when the share's
  volume is private; `nfs_wait`). Its NFS grants use a waiting handle of
  the volume (`vfs.Volume.WaitWhileLocked`), whose refusals are
  `vfs.ErrVolumeLockedWait`; NFS answers it "try again later" --
  `NFS4ERR_DELAY` over NFSv4.1 and 4.2, `NFS3ERR_JUKEBOX` over NFSv3 --
  rather than `ACCES`. Clients retry: reads and writes on a mount made
  earlier stall and go on, over NFSv3 and NFSv4. An NFSv4 mount made while
  the volume is locked waits, and completes once it is open; **an NFSv3
  mount fails** (`mount system call failed`): Linux asks FSINFO when it
  mounts and does not retry it on JUKEBOX. Unattended clients mount over
  NFSv4.2. NFSv3 answers JUKEBOX for any procedure whose error carries
  `EAGAIN`, whatever status the procedure chose (`nfsv3.tryAgain`), and
  ACCESS asks first whether the volume is waiting: it used to answer OK,
  granting nothing, which Linux takes for "permission denied".
- **An option, not the default.** A waiting client hangs -- NFS mounts are
  hard -- which to a person looks like a hung machine, while a refusal says
  at once that the volume is locked. For a cluster the wait is what is
  wanted: a pod's start waits for its volume rather than failing over and
  over. A share's other protocols are refused as before; Samba cannot be
  told to wait.
- Without the option, a locked volume's NFS clients are refused as in
  ADR-0045. NFSv3 now answers `ACCES` where it answered `IO` (GETATTR),
  `NOTDIR` (LOOKUP in a locked folder) or `NOENT` (LOOKUP of a locked
  volume's name), which Linux remembers: the files would seem gone for a
  while after the volume opened.

## Consequences

- **A token is as good as a member's password for its account's volumes**:
  whoever has it opens them from anywhere the API is reached, and reads
  them over NFS from the share's networks. Keep it as a secret -- a
  Kubernetes Secret -- and make a new one if it may have leaked.
- **The node does not keep the token**, so a restart -- or a stolen
  machine started elsewhere -- still finds the volume locked: ADR-0045's
  protection holds. Something must send the token after each restart.
  Until a CSI driver does so when a volume is mounted, a script calling
  `POST /api/service/open` does.
- **A new service account holds nothing until the volume is next open**,
  as with any new member. Make it, give it the share, and open the volume
  once.
- **Clients go on within seconds of the opening, not at once**: Linux
  retries `NFS4ERR_DELAY` with a growing pause, up to 15 seconds.
- On the bench (`20261204-123301-recovery`): NFS 4.2 and NFS 3 clients
  that had mounted the share before a restart, and an NFS 4.2 client
  mounting it after, were all still waiting 30 seconds into the lock; a
  new NFS 3 mount failed. The service account's token opened the volume,
  and the three read all 10 files right: NFS 3 0.8 s after it opened, the
  NFS 4.2 clients 11.2 s and 11.3 s after.
- **Not done**: the TritonDrive CSI driver, which sends the token when
  kubelet mounts a volume; Tang servers that open a private volume with no
  token at all.
- Tests: `keys.TestServiceTokenText` (a token read back as typed; a
  recovery key is not one); `systemtest`'s users and shares (service
  accounts and `nfs_wait` kept, changed and merged at an import);
  `nfs.TestLockedVolume` (locked: GETATTR and LOOKUP refused `ACCES`;
  waiting: GETATTR and WRITE `JUKEBOX`, LOOKUP `NFS4ERR_DELAY`; open again,
  the same handles work); `server.TestServiceAccounts` (no sign-in,
  password, share password or role; a token opens after a restart,
  listing does not; a new token stops the old, changes the volume's key,
  and while the volume is locked holds nothing until someone opens it;
  deleting it changes the key), `TestNFSWait`;
  `httpapi.TestServiceAccountRoutes`; the web app's service account and
  waiting share tests; the bench's `TestRecoveryServiceAccountAfterARestart`.
