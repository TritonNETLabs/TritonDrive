# ADR-0048: Tang servers that open private volumes

**Status:** Accepted — 2026-12-05. Builds on ADR-0045 and ADR-0046: a
private volume an administrator chooses opens after a restart with no one
signing in and no token sent, while a Tang server on the network answers.
Amends Layer 4's volumes and recovery (L4-R4, L4-R7).

## Context

A private volume (ADR-0045) is locked after every restart until one of its
holders opens it: a person with a password, a recovery key or passphrase,
or a service account's client with its token (ADR-0046). For a Kubernetes
cluster the CSI driver sends the token (ADR-0047). Other volumes have no
client to send one -- a backup target, a share a household's devices use --
and someone must sign in after every power cut.

Linux disks have the same problem, and a common answer: clevis binds a
LUKS key to a **Tang** server on the local network. The disk opens at boot
while the server answers, and not where it cannot be reached: a stolen
machine, or disks taken out. Tang's exchange (McCallum-Relyea) keeps the
server from learning the key or anything that opens it, and lets it keep
no state about its clients.

Opening a volume this way should be the administrator's choice, per
volume, and nothing should change for anyone who does not make it.

## Decision

- **A Tang server is added in Settings** (*Tang servers → Add*,
  `POST /api/tang/check`, then `POST /api/tang`). TritonDrive fetches its
  advertisement (`GET /adv`), a JWS of its keys signed by its signing keys,
  and shows the signing keys' thumbprints (RFC 7638, SHA-256), which the
  administrator compares with what `tang-show-keys` prints on the server.
  Adding it takes the thumbprint and the administrator's password, or a
  fresh sign-in at the identity provider. Every signing key the
  advertisement lists must have signed it; those are then trusted.
- **The server becomes a holder of private volumes' keys**, like a person
  (holder `tang:<id>`): TritonDrive makes an X25519 key pair for it and
  binds the private half to the server's exchange key -- a P-521 key pair
  c, C = cG; the private half sealed under a key from cS, S the exchange
  key; C kept, c forgotten (`keys.TangBind`) -- and checks at once that the
  server recovers it. The binding is kept in the system store
  (`tang_servers`); the private key is not.
- **A private volume is opted in per volume** (its card's *Tang servers*,
  `PUT /api/volumes/{name}/tang` with the servers' ids and the password
  again). A server chosen gets a copy of the volume's key sealed for its
  public key (`keys.SealFor`) the next time the volume is open; several
  servers may be chosen, and any one opens it. Taken away, a server loses
  its copy and the volume gets a new key the next time it is open, as when
  a person leaves (ADR-0045). A server that opens a volume is not removed.
- **TritonDrive asks at start, then every minute** (`tangLoop`, with the
  pool's other maintenance). It fetches each server's advertisement; if a
  volume the server opens is locked and has a copy for it, it recovers the
  private key -- `POST /rec/{kid}` with X = C + E for a fresh E = eG; the
  server answers Y = sX; Y - eS is cS -- and opens the volume with it
  (`openAs`, as a password does). The server sees only X, blinded afresh
  each time. Each asking takes at most 10 seconds.
- **Its keys changing is followed.** After `tangd-rotate-keys` the server
  advertises new keys and keeps the old hidden. TritonDrive asks for the
  advertisement signed by a key it trusts (`GET /adv/{thumbprint}`) and,
  so signed, trusts the new signing keys; then it recovers the private key
  with the old exchange key and binds it to the new one. If the old
  exchange key is gone, it binds a new key pair, and each volume gets a
  copy for it the next time it is open; until then Settings says the
  volume opens through Tang only once it is next open. If no key it
  trusted signed the new ones, it asks nothing more of the server until an
  administrator checks the new thumbprint (*Check its keys*,
  `POST /api/tang/{id}/trust`).
- **Settings shows each server's state** since TritonDrive started
  (`GET /api/tang`): answering, not answering and why, or keys changed;
  its trusted thumbprints; the volumes it opens and whether each is bound.
  A volume's card says *Opens through Tang* and the servers.
- **Off unless an administrator adds a server and chooses a volume.**
  Without one, nothing is asked of any server and every volume opens as
  before.

## Consequences

- **A volume a Tang server opens is open whenever TritonDrive runs where
  the server answers** -- including a copy of TritonDrive's data started
  elsewhere on the same network, or the pool imported on a new machine
  there: the binding and the copy go with the system store. It stays
  locked where the server cannot be reached. This is what clevis gives a
  disk, and a weaker protection than ADR-0045's alone: choose it for
  volumes whose threat is a machine or disks taken away, not someone on
  the network.
- **The server learns nothing of the volume's key**, nor of the private
  key it recovers: what it is sent is blinded afresh each time, and what
  it answers is useless without the binding. A server that is replaced
  answers nothing TritonDrive can use: the binding names the exchange key.
- **An attacker who answers in the server's place gets nothing**, and opens
  nothing: an advertisement not signed by a trusted key is refused, and a
  wrong answer does not open the binding.
- **The opening is a minute late at most** after a server comes back, and
  immediate at start when it answers.
- **Rotate with `tangd-rotate-keys`, then wait** a few minutes before
  deleting the old keys, so TritonDrive moves to the new ones first. If
  they are deleted first, each volume needs opening once.
- **Not done**: a TPM or a Tang server opening the node's own key slot
  (ADR-0044), so the master keys need no key file; Shamir's secret sharing
  across servers (clevis `sss`) -- here any one chosen server opens a
  volume.
- On the bench (`20261204-140127-recovery`), against Debian's tangd 15:
  the volume opened through Tang 5.7 s after TritonDrive was killed,
  which took 5.7 s to start again: at its first asking. With the Tang
  server stopped, it was still locked a minute and a half after a
  restart, Settings saying the server's name did not resolve; started
  again, the server opened it 23.0 s later. After `tangd-rotate-keys`,
  TritonDrive trusted the new signing key 60.1 s later, signed by the old;
  with the old keys deleted, a restart opened the volume in 5.6 s. NFS
  4.2 read all 10 files right each time.
- Tests: `keys.TestTangAdv`, `TestTangAdvRefused`, `TestTangRecover`,
  `TestTangRotation`, against `keys/tangtest`, a Tang server in the test,
  and `TestTangInterop` against a real one (`TD_TANG_URL`);
  `server.TestTangServers`, `TestTangOptInWhileLocked`;
  `httpapi.TestTangRoutes`; the web app's `tang.test.tsx`; the bench's
  `TestRecoveryTangAfterARestart`, against Debian's tang.
