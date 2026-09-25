# ADR-0044: Key slots and master key rotation

**Status:** Accepted — 2026-12-04. Amends Layer 2's key management
(L2-R9): the master keys (KEKs) are kept in key slots, opened by this
node's key file, recovery keys and passphrases, and rotated from Settings,
with no key management service. Replaces Layer 4's recovery key download
(L4-R7, `POST /api/recovery-key`), which handed out the KEK itself, and
ADR-0012's key file as the recovery key.

## Context

TritonDrive is self-hosted: the clouds are off-site storage for the pool,
not a place to trust with its keys. A cloud KMS would make one provider the
holder of everything's keys, and a self-hosted one (Vault, OpenBao) is
another service to run, back up and unseal, which moves the question --
what opens it? -- without answering it.

Until now a node's one KEK was a key file in its data directory
(`kek.key`), or the key `TD_KEK` named, and *Settings → Recovery key*
downloaded that file. So:

- **Every copy of the recovery key was the master key.** Nothing could
  take one back: anyone holding a copy, and the clouds, could read
  everything for good.
- **Nothing rotated.** L2-R9's rotation was `keys.Ring` and
  `Engine.Rewrap`, used by tests; the node had no way to replace its KEK,
  and nothing re-wrapped the file keys, or re-sealed the stored secrets and
  metadata snapshots under another.
- **One way in.** The file was the only way to import the pool on a new
  machine: no second copy for another place or person, no passphrase
  someone can remember.

## Decision

### Key slots

- **The master keys are stored only sealed**, in a slot table,
  `keyslots.json` in the data directory. A master key is 256 random bits,
  named by its fingerprint. Each slot holds every master key, sealed for one
  unlocker: an X25519 key pair whose public half the slot keeps. Sealing
  agrees a key with an ephemeral X25519 key (HKDF-SHA256), and seals with
  AES-256-GCM, binding the slot and the master keys the table lists as
  additional data.
- **Three kinds of slot**:
  - `node`: this node's key file -- `kek.key`, or the key `TD_KEK` names --
    opens the table unattended at start, as the KEK file did. It is kept on
    the node only, never with the pool.
  - `recovery`: a recovery key, shown once: `TDRK1-`, then the private key
    and a 3-byte checksum in base32, in groups of four. Case, spaces and
    dashes do not matter, and 0, 1 and 8 typed for O, I and B are read as
    them; a mistyped one is refused as such.
  - `passphrase`: Argon2id (64 MiB, 3 passes, 4 threads, its own salt)
    makes the private key from a passphrase of 12 characters or more.
- **The node seals for every slot without its secret.** It holds every
  slot's public key, so it seals a new master key into a recovery key's
  slot while the key stays offline, and into a passphrase's while nobody
  types it: a rotation needs neither.
- **The table vouches for itself.** An HMAC-SHA256, keyed by HKDF from the
  current master key, covers the master keys the table lists and its
  recovery and passphrase slots.
  A node taking a pool's slots from the clouds checks it, so someone who can
  only write to the clouds cannot add a slot of their own and be handed the
  master keys at the next import (`keys.ErrTampered`).
- **The pool keeps a copy**, without the node slot: the vault object
  `td/<pool>/keys`, on every account, with a generation; a majority must
  take it. It is written after every slot change, when a pool is created
  or imported, and with every metadata snapshot. The setting `keys_saved`
  records the generation written; Settings says when the copy is behind.
- **Rules.** The node's slot cannot be removed, nor the last recovery key
  or passphrase (`keys.ErrSlotRule`). Adding or removing one asks for the
  administrator's password again, or, with an identity provider, a sign-in
  there in the last five minutes, as the recovery key did (ADR-0015).
- **The first start with key slots** keeps everything readable: the key file
  becomes the master key unchanged, so all that was sealed with it still
  opens, and the node gets a new key file for its slot (`kek.key.new`,
  moved in place last, so a start stopped between finds it). The old master
  is marked `legacy`: a recovery file downloaded before is that key, and
  opens everything until it is rotated away; Settings says so. With
  `TD_KEK`, the key it names becomes the master key and also opens the
  node's slot. A node with no key file makes a random master key, and logs
  that a recovery key should be added.
- Routes: `GET /api/keys`, `POST /api/keys/recovery`,
  `POST /api/keys/passphrase`, `DELETE /api/keys/slots/{id}`;
  *Settings → Encryption keys*.

### Importing

- **Looking for pools says what an import needs**: `held`, nothing, as
  this node holds the pool's master keys; `slots`, a recovery key or a
  passphrase, of the kinds the pool's slots have; `legacy`, a pool from
  before key slots, which needs the key file downloaded then. The import
  form asks for it.
- **An import opens the pool's slots with the secret** (`keys.Unlock`),
  checks their MAC, holds the master keys to restore the metadata, then
  adopts the pool's slots: the node's table becomes the pool's, with a node
  slot of its own and its own first master key kept, so what it sealed
  before -- the accounts' credentials just entered -- still opens. A wrong
  secret is refused, and nothing changes.

### Rotation

`POST /api/keys/rotate` (*Settings → Encryption keys → Rotate master key*),
with proof as for a slot change, starts a rotation in the background. Its
stages:

1. **Saving.** A new master key is sealed into every slot, beside the old,
   here and in the pool's copy. It must reach the clouds before anything is
   wrapped with it: a recovery key then opens whatever the clouds hold, at
   any point of the rotation.
2. **Switching.** The new master key becomes current while no commit is
   between wrapping a file key and publishing it (`vfs.FS.SwitchKey`, the
   key gate). A commit wraps its file key with the current master key just
   before it publishes, under the gate, so after the switch none publishes
   one wrapped with the old.
3. **Re-wrapping.** Every file version's data key -- live, and kept for
   snapshots, in every volume -- is wrapped again with the new master key
   (`vfs.FS.RewrapKeys`). Only metadata changes: no block is read or
   written. A version is replaced only if its content is still what was read
   and names the same blocks (`meta.Store.ReplaceContent`), a live one under
   its file's commit lock. It repeats until one consistent read of every
   version finds none under another master key, ten passes at most: a
   restore copies versions as they are, and a commit keeps the version it
   replaces for snapshots.
4. **Re-sealing.** The stored secrets -- accounts' credentials, the Google
   client, SMB passwords, S3 keys' secrets -- sealed with another master
   key are sealed again, in one transaction. A sealed value's header names
   its master key (`crypto.SealedKEK`).
5. **Snapshots.** Three metadata snapshots, as many as the pool keeps, so
   none sealed with the old master key is left.
6. **Retiring.** If nothing is left under an old master key, it leaves every
   slot, here and in the pool's copy.

The rotation is recorded (the setting `key_rotation`) until it is done. A
restart goes on with it, and so does asking for another while one is
recorded: each stage is safe to run again. Settings shows the stage and how
far it has got, and a rotation that stopped, with *Rotate again*.

## Consequences

- **No key service, and unattended starts as before.** The node's key file
  opens its slot at start; off the machine, a recovery key or a passphrase
  opens the pool from the clouds alone.
- **A recovery key or passphrase can be taken back** by removing its slot.
  A copy of the table taken before still opens with it -- the pool's copy is
  in the clouds -- so one that may have leaked is removed, then the master
  key rotated. Settings says so.
- **What a rotation does not do:**
  - **Data keys stay.** Files are not encrypted again: someone who already
    has an old master key and an old copy of the metadata can still read
    the files that have not changed since. Re-encrypting means rewriting
    the pool.
  - **Old snapshots may survive where a provider keeps deleted objects**: a
    versioned bucket, a trash. They are sealed with the old master key.
  - **`TD_KEK`'s key keeps opening the node slot.** A rotation replaces the
    master key, not the node's key; with `TD_KEK`, which was the master key
    too, someone holding it and the node's `keyslots.json` gets the new one.
    To replace it, start a node with a new `TD_KEK` and an empty data
    directory, and import the pool with a recovery key. A legacy `TD_KEK`
    with `?id=` names its master key, and the node must keep starting with
    the same `TD_KEK`.
  - Retired master keys stay in memory until the node restarts.
- **Costs.** A rotation rewrites each file version's metadata once and takes
  three snapshots; slot changes write a small object to every account. On
  the bench (`20261204-035624-recovery`), the recovery suite's 322 files
  (194 MiB on seven accounts) and 10 secrets rotated in 1.25 s: 123 cloud
  requests and 5.8 MiB uploaded, the snapshots and the slots' copies, and
  no block.
- **Not done**: a TPM or a Tang server opening the node's slot, a start
  that waits for a passphrase, and disk encryption for the data directory.
- Tests: `keys.TestSlotsOpen`, `TestSlotsTampered`, `TestSlotsReseal`,
  `TestSlotsMAC`, `TestRecoveryKeyText` (each unlocker opens its own slot
  and nothing else any; a stored table changed anywhere fails; a reseal;
  the MAC over recovery keys and passphrases; the text, its checksum and
  look-alike letters); `TestKeeperFresh`,
  `TestKeeperMigrates`, `TestKeeperInterrupted`, `TestKeeperSlots`,
  `TestKeeperAdopt`, `TestKeeperAdoptLegacy`, `TestKeeperAdoptTampered`,
  `TestKeeperRotation`, `TestKeeperRetiresLegacy` (the keeper: a first
  start with and without a key file and with `TD_KEK`, `vault://` refused,
  a start stopped between writing the table and the key file, the slot
  rules, adopting a pool's slots -- a legacy pool's, a tampered table's
  refused -- a new master key, switching and retiring, the legacy mark
  cleared);
  `pool.TestKeysRoundTrip`, `TestWriteKeysNeedsMajority`,
  `TestKeysNotAPool`; `crypto.TestSealBytesAndStorelessEngine`
  (`SealedKEK`); `metatest`'s `ReplacingContent` (every version reported,
  a stale or other-blocks replacement refused, nothing else changed);
  `vfs.TestRewrapKeys` (live, kept and empty files, no block stored, every
  file and the snapshot read with the new key alone, a restore after),
  `TestRewrapKeysWhileWriting` (four writers throughout: none stale after,
  every last write read with the new key alone),
  `TestRewrapKeysCommitAcrossTheSwitch` (a file key taken before the switch,
  published after the re-wrap: wrapped with the new key);
  `server.TestKeySlots`, `TestImportWithKeySlots`, `TestImportHeldKeys`,
  `TestImportLegacyPool`, `TestImportTamperedSlots`, `TestRotateKeys` (the
  file and its snapshot's version, the accounts, the Google client, an SMB
  password and an S3 key's secret, read after a restart without the old
  key; a new machine imports with the recovery key made before),
  `TestRotationGoesOnAfterARestart`, `TestRotateWithoutAPool`,
  `TestSSOKeySlotsNeedAFreshSignIn`; `httpapi.TestNASWorkflow` (the routes,
  a wrong password refused, a rotation followed to the end),
  `TestSSOKeySlots`; `tritond.TestKeys` (the key file made, kept, missing;
  `TD_KEK` opening the slot, another key refused, `vault://` refused),
  `TestNASEndToEnd` (a new machine imports with a recovery key); the web
  app's Settings and import tests; and on the bench, the recovery suite's
  `TestRecoveryFromTheClouds`: a recovery key added, the master key
  rotated, the machine lost, and the pool imported with that key. Leaving
  out the commit's re-wrap fails `TestRewrapKeysWhileWriting` and
  `TestRewrapKeysCommitAcrossTheSwitch`.
