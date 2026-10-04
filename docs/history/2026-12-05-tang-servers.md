# 2026-12-05 — Tang servers that open private volumes

Private volumes open with a password, a recovery key or passphrase, or a
service account's token. This adds a way with no one and nothing sending a
secret: a Tang server on the network, chosen per volume, as clevis binds a
disk to one. ADR-0048 records the design.

## What was found

- **Tang's exchange needs point addition**, which `crypto/ecdh` does not
  offer: recovering sends C + E and takes eS from the answer. The keys
  package uses `crypto/elliptic`'s P-521 for those two steps, after checking
  every point with `crypto/ecdh`, which `elliptic` would panic on.
- **Real tangd (15, Debian trixie)** answers as the protocol says: its
  advertisement is a flattened JWS signed ES512, with `cty`
  `jwk-set+json`; `tang-show-keys` prints the signing key's RFC 7638
  thumbprint, which is also its key file's name; `/rec/{kid}` answers a
  JWK, and 404 for a key it does not have. It reads its key directory at
  each request: after `tangd-rotate-keys`, the new keys are advertised at
  once, the old ones still answer `/rec`, and `/adv/{old thumbprint}` is
  signed by the old signing key too.

## What was built

- `keys/tang.go`: `ParseTangAdv`, `TangKey.Thumbprint`, `TangBind`,
  `TangBinding.Recover`, and `TangClient` (`Adv`, `Recover`);
  `keys/tangtest`, a Tang server for tests, with rotation, deleted keys
  and a switch that stops it answering.
- `server/tang.go`: the `tang_servers` setting; `AddTang`, `CheckTang`,
  `TrustTang`, `RemoveTang`, `SetVolumeTang`, `TangServers`; the `tang:`
  holder in `holdersOf`; `tangLoop`, a fourth maintenance loop, asking at
  start and every minute, following key rotations.
- Routes under `/api/tang` and `PUT /api/volumes/{name}/tang`.
- The web app: *Settings → Tang servers*, and *Tang servers* in a private
  volume's menu, its card saying *Opens through Tang*.
- The bench's `tang` service (Debian's tang) and
  `TestRecoveryTangAfterARestart` in the recovery suite.

## Checked

- The keys package's tests against `tangtest`, and `TestTangInterop`
  against tangd 15 in a container: thumbprint as `tang-show-keys` prints
  it, binding and recovery, the advertisement by thumbprint, a key it
  never had refused.
- `20261204-140127-recovery`: 4 of 4. The volume opened through Tang 5.7 s
  after TritonDrive was killed, at its first asking as it started. The
  Tang server stopped, it stayed locked through a restart, Settings
  saying why; started again, it opened the volume 23.0 s later. Its keys
  rotated, TritonDrive trusted the new signing key 60.1 s later; the old
  keys deleted, a restart opened the volume in 5.6 s. NFS 4.2 read all 10
  files right each time. The other recovery scenarios passed as before.
- In a browser, against tangd 15: adding a server, its thumbprint as
  `tang-show-keys` printed it, a second time refused; two volumes opted
  in from their menus, their cards and Settings saying so, and Remove
  disabled while it opens them. The server's keys replaced outright: at
  its next asking Settings said its keys changed; *Check its keys*
  showed the new thumbprint, and once trusted TritonDrive bound a new key
  pair and both open volumes got copies for it. A row with that warning
  was wider than a phone's screen: the badge now sits beside the address,
  and the thumbprint wraps rather than being cut short.
- Not done: Tang or a TPM opening the node's own key slot (ADR-0044).
