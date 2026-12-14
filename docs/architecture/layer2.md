# Layer 2 — encryption: requirements and design

Layer 2 is where plaintext becomes ciphertext. Layer 3 (files and
directories) hands it file content; it encrypts that content into blocks and
stores them in the Layer 1 pool. On the way back it fetches only the
ciphertext a read needs, authenticates every byte, and returns plaintext.
**Nothing below this layer ever sees plaintext** — not the providers, not the
local cache, not the placement database, not the metadata snapshots.

This document is the specification Layer 2 is built and tested against.
**Status: implemented.** Every requirement and every scenario below has a
test; statement coverage is 95.8% (`crypto`) and 98.2% (`crypto/keys`).
ADR-0010 records the cryptographic construction and why it differs from the
first sketch.

## Requirements

| # | Requirement |
| --- | --- |
| L2-R1 | **Envelope encryption.** Each file gets a random 256-bit data key (DEK). The DEK is stored only wrapped by a key-encryption key (KEK), bound to its file key id. |
| L2-R2 | **Framed AEAD.** File content is AES-256-GCM in 256 KiB wire frames (16-byte tag), a whole number of frames per block (64 → 16 MiB by default; 16 → 4 MiB for small blocks and for files made before ADR-0071). Every frame is authenticated on its own, so any byte range can be read and verified without the rest of the file. |
| L2-R3 | **Never reuse a nonce, even under copy-on-write.** Every block write uses a fresh key derived from the DEK and a random 256-bit salt; frame nonces are derived from the frame index and never stored. |
| L2-R4 | **Detect every tampering a provider can do**: modified, truncated, extended, reordered or swapped frames; blocks moved between positions or files; and rollback to an older version of a block. |
| L2-R5 | **Write** files streaming or in one call, into Layer 1, honouring the durability profile in the context and a hook that runs before every block is stored (Layer 3's pin, ADR-0009). |
| L2-R6 | **Read** any byte range, fetching only the frames that cover it; on an authentication failure, re-read the whole block — which Layer 1 verifies and heals — before giving up (ADR-0007). A reader that moves forward fetches ahead (`ReadAhead`, ADR-0018): a window of frames doubling up to the rest of the block, so a file read sequentially in small pieces costs about one request per block. Once the window is a whole block, the next `PrefetchBlocks` (4) blocks are asked of a store that is a `blockstore.Prefetcher`, to be fetched in the background, then one more per block; closing the reader cancels them (ADR-0023). |
| L2-R7 | **Copy-on-write updates**: overwrite a range, extend, or truncate a file by rewriting only the blocks affected, reporting the blocks added and no longer referenced so Layer 3 can manage their lifetime. |
| L2-R8 | **Sparse files**: all-zero blocks are not stored; they read as zeros. |
| L2-R9 | **Key management**: a key ring (one current KEK for wrapping, older ones for unwrapping); KEKs kept only sealed, in key slots -- this node's key file, recovery keys, passphrases -- with a copy in the pool, and, by the node's security level, slots that stay on the node for administrators, service accounts, users and Tang servers in place of the key file (ADR-0049), and rotated by re-wrapping DEKs and sealing secrets and metadata snapshots again, without touching data (ADR-0044); a private volume's own KEK, which the node does not keep, sealed for each of its holders and wrapping its files' DEKs (ADR-0045); a bounded, expiring cache of unwrapped DEKs; KEK providers plugged in by URI scheme (local key file or variable now; cloud KMS drivers later). |
| L2-R10 | **Sealed blobs**: self-contained encrypted files for Layer 3's metadata snapshots, detecting any tampering, truncation or extension without external metadata. |
| L2-R11 | **Versioned, validated file metadata** that Layer 3 stores per file version. |

## Construction (ADR-0010)

```
DEK        = 32 random bytes, per file                   (wrapped by the KEK in FileKey)
keyID      = 16 random bytes, per file key               (binds wrapped DEK and frames to one key)
salt_b     = 32 random bytes, per block *write*          (kept in Layer 3's trusted metadata)
K_b        = HKDF-SHA256(secret=DEK, salt=salt_b, info="TritonDrive L2 v1 block key" ‖ keyID)
nonce(f)   = 0x00000000 ‖ uint64_be(f)                   f = frame index within the file
AAD(f)     = "TD-L2-FRAME-v1" ‖ keyID ‖ uint64_be(f)
frame(f)   = AES-256-GCM-Seal(K_b, nonce(f), plaintext_f, AAD(f))
```

- **Geometry.** A frame is 256 KiB on the wire: 262,128 bytes of plaintext
  plus a 16-byte tag. A block holds `BlockFrames` frames (default 64, so a full
  block is exactly 16 MiB on the wire; small blocks 16, 4 MiB). Each file
  records its own, so files of either size are read and written alike. Every
  block except a file's last holds exactly `BlockFrames × 262,128` plaintext
  bytes, so offsets map to blocks and
  frames by integer arithmetic. Only a block's last frame may be short.
- **Why per-block keys.** Copy-on-write rewrites a block in place. With one
  key per file and nonces derived from the frame index, the rewrite would
  reuse a nonce, which breaks AES-GCM. A fresh salt per block write gives every
  write its own key, so the derived nonces never repeat under any key.
- **Why the salt lives in Layer 3's metadata, not in the block.** Range reads
  are not verified by Layer 1 (ADR-0007). If the salt were stored with the
  block, a provider could replay an old version of a block — old salt and old
  frames together — and it would authenticate. With the salt in trusted
  metadata, old frames fail under the current key.
- **Truncation.** Layer 3's metadata is trusted and records the file size and
  each block's key salt. Lengths of every block and frame follow from it, so a
  short or long object is detected without binding the total frame count into
  every frame — which would force rewriting the whole file on every append.
- **Holes.** A block whose plaintext is all zeros is recorded with a zero block
  id and no salt, stored nowhere, and read as zeros.

## File metadata

`FileMeta` is what Layer 3 stores per file version: format version, frame size,
blocks-per-frame, plaintext size, the `FileKey` (key id, KEK id, wrapped DEK),
and per block its id and salt (64 bytes a block). It has a compact,
versioned binary encoding with full validation. **It must be stored as
trusted state**; it is integrity-critical but not secret (the DEK is wrapped).

## Writes at once (ADR-0069)

`Engine.WriteBlocks` makes several writes into one new version, as
`WriteAt` would one after another; no two may touch the same block. The
blocks are made, and salted, in order, one at a time; each is sealed and
stored on a goroutine of its own, up to `Options.ParallelPuts` (default 8)
at once. Each write's blocks go under its own context (profile, wait); a
block none touches that is stored again -- the old last block, grown --
under the call's. The version is returned once every block is stored; on
a failure, the blocks stored, for the caller to release. `WriteAt` is
`WriteBlocks` with one write, so a write over many blocks stores them at
once too.

## Block sizes (ADR-0071)

A new file's blocks are 16 MiB (`Options.BlockFrames`, default 64 frames):
a quarter of the requests, and on Google Drive a quarter of the files, of
4 MiB blocks. Small blocks, 4 MiB (`Options.SmallBlockFrames`, default 16,
or `BlockFrames` if fewer), are for files written in small scattered
pieces or by several writers at once, where a big block would be stored
again for each: `Engine.NewFile(ctx, block)` makes an empty file of either
(`BlockPlainSize`, `SmallBlockPlainSize`), and Layer 3 chooses. A file
keeps the blocks it was made with; those made before ADR-0071 have 4 MiB
ones. Fetching ahead counts small blocks: `PrefetchBlocks` 4 is 16 MiB
ahead, one block of a file of 16 MiB blocks.

## Reads and the ADR-0007 contract

A read maps its range to blocks and frames and asks Layer 1 for exactly those
frames' bytes. If any frame fails authentication, or Layer 1 returns the wrong
length, Layer 2 re-reads the whole block: Layer 1 verifies that against the
block id and rebuilds it from other shards if a copy is bad. Only if the
verified block still fails is the read an error (`ErrAuth`): then the metadata,
the key, or every copy is wrong.

## Key management

- `keys.Wrapper` is one KEK. `keys.Local` keeps a 256-bit KEK in process
  memory (from a file or an environment variable) and wraps with AES-256-GCM;
  `keys.Mock` adds fault injection for tests. Cloud KMS drivers register under
  their URI scheme the same way provider drivers do (ADR-0006).
- `keys.Ring` wraps with the current KEK and unwraps with whichever KEK a
  `FileKey` names.
- `keys.Keeper` keeps the KEKs -- the master keys -- only sealed, in key
  slots (ADR-0044): this node's key file opens them at start, a recovery key
  or a passphrase anywhere else. The slots, without the node's, go with the
  pool, so a new machine imports it with either.
- Security levels (ADR-0049): `Keeper.SetWays` makes the node's own slots
  what a level wants -- the key file's at Automatic; administrators',
  service accounts', users' and Tang servers' (sealed for an X25519 public
  key each) above it -- in one write, refusing a level that would leave too
  few ways in (`RuleError`). The level and every slot are under a MAC made
  with the master keys (`LocalMAC`); the pool's copy holds neither, and an
  import takes only recovery keys and passphrases. Without a slot it can
  open at start, the keeper is locked: its ring refuses with `ErrLocked`
  until `Unlock` (a private key) or `UnlockSecret` (a recovery key or
  passphrase) opens one.
- Rotation (ADR-0044): a new master key goes into every slot and becomes
  current; every `FileKey` is re-wrapped (`Engine.Rewrap`, metadata only),
  every sealed secret sealed again and fresh metadata snapshots taken; then
  the old master key leaves the slots. Data keys and blocks stay.
- Tang (ADR-0048): a secret bound to a Tang server's P-521 exchange key
  (`keys.TangBind`) is recovered only through the server, which sees a
  blinded key each time (`TangBinding.Recover`, `TangClient`); an
  advertisement is a JWS checked against its own signing keys and those
  trusted before (`ParseTangAdv`, `SignedBy`).
- Private volumes (ADR-0045): a volume's own key wraps its files' DEKs
  (`crypto.WithKEK`), and is held in the ring only while the volume is
  open. It is sealed for each holder's X25519 public key (`keys.SealFor`):
  a person's key pair comes from their password (`keys.PasswordKey`,
  Argon2id), a recovery key's or passphrase's is its slot's
  (`Keeper.Holders`, `SlotKey`).
- Unwrapped DEKs are cached in memory, bounded in count and time, so a file
  open costs one KMS call, not one per read.

## Sealed blobs

A blob is a standalone encrypted file: a header (format, frame size, plaintext
size, file key with wrapped DEK, salt) followed by frames whose additional data
includes a hash of the header. Changing any header field, any frame, the
frame order, or the length is detected. Layer 3 seals its metadata database
this way before handing it to `stack.Snapshot`, so the namespace is never
stored in the clear.

## Out of scope

Cloud KMS drivers (GCP, AWS, Vault) — each a package registering a URI scheme;
hardware-backed key storage; metadata (filename) encryption inside Layer 3's
own database, which is Layer 3's design.

**Compression is not done, by decision** (ADR-0019): compressed sizes would
tell every provider how compressible each block's plaintext is, and variable
frames would end offset arithmetic. Frames and blocks keep their fixed sizes.

## Test scenarios

Every scenario below has at least one test. Unit tests run Layer 2 against an
in-memory block store with fault hooks; cross-layer tests (`src/internal/e2e`)
run it over the real Layer 1 stack — cache, redundancy, placement database,
mock providers.

### Layer 2 unit tests (`src/internal/crypto`, `src/internal/crypto/keys`)

| Scenario | Test |
| --- | --- |
| Round trip at every size boundary (0, 1, frame ±1, block ±1, many blocks) | `TestWriteReadSizes` |
| Streaming writes in any chunking equal one-shot writes | `TestStreamingWriteChunks` |
| Every byte range of a file reads correctly | `TestReadEveryRange` |
| `io.ReaderAt` semantics (EOF, offsets past the end) | `TestFileReadAtSemantics` |
| Range reads fetch only the frames they need | `TestRangeReadFetchesOnlyNeededFrames` |
| All-zero blocks become holes; holes read as zeros | `TestZeroBlocksBecomeHoles` |
| Block sizes (ADR-0071): 16 MiB blocks by default, 4 MiB small ones; a new file of either, written, changed (one block of its size stored again) and read alike; sizes that are not whole frames, or too big, refused; fetching ahead as many bytes for either | `TestBlockSizesByDefault`, `TestNewFileBlockSizes`, `TestFetchAheadInBytes` |
| Writes at once (ADR-0069): a write's blocks stored together, up to `ParallelPuts`; several writes the same as one after another, each block under its write's context; overlaps refused; a failure reports the blocks stored | `TestWriteBlocksStoresAtOnce`, `TestWriteBlocksAsOneAfterAnother`, `TestWriteBlocksRefusesOverlaps`, `TestWriteBlocksFailureReports` |
| Any modified byte of a frame is detected | `TestTamperedFrameDetected` |
| Frames bound to index, key id and block key | `TestFrameBinding` |
| Corrupt range read falls back to a verified whole-block read | `TestRangeReadFallsBackToVerifiedBlock` |
| Read-ahead: one request per block for sequential reads of any size, only the frames read for random access, a seek restarts it, out-of-order concurrent reads, failures leave nothing behind, tampered frames fall back | `TestReadAheadSequential`, `TestReadAheadRandomAccessFetchesOnlyWhatIsRead`, `TestReadAheadConcurrentReadsOutOfOrder`, `TestReadAheadErrorsAndEnds` |
| Fetching ahead: every later block asked for once, in order, holes and the end skipped; only after a block read in order; never for random reads; again after a seek; the depth option; the fetches outlive the read and end at `Close` | `TestFetchAheadForSequentialReads`, `TestFetchAheadStartsAfterABlockInOrder`, `TestNoFetchAheadForRandomReads`, `TestFetchAheadAgainAfterASeek`, `TestFetchAheadDepth`, `TestCloseCancelsFetchingAhead` |
| Corruption that survives the fallback is `ErrAuth` | `TestCorruptBlockFailsAuthentication` |
| Blocks swapped within a file's metadata | `TestSwappedBlocksDetected` |
| A block from another file | `TestForeignBlockDetected` |
| A tampered salt in metadata | `TestTamperedSaltDetected` |
| Rollback to an older version of a block | `TestRollbackDetected` |
| Tampered or wrong wrapped key | `TestTamperedFileKey` |
| Layer 1 errors reach the caller unchanged | `TestStoreErrorsPropagate` |
| Random overwrite / extend / truncate sequences match a model | `TestCopyOnWriteAgainstModel`, `FuzzCopyOnWrite` |
| Only affected blocks are rewritten | `TestWriteAtRewritesOnlyAffectedBlocks` |
| Every rewrite gets a fresh salt (no nonce reuse) | `TestRewriteUsesFreshSalt` |
| Truncate down and up, at and between boundaries | `TestTruncate` |
| Failed writes report the blocks already stored | `TestFailedWriteReportsBlocks` |
| Pin hook runs before every store, and can veto it | `TestBeforePutHook` |
| Durability profile reaches Layer 1 | `TestProfilePassesThrough` |
| Aborted writer deletes its blocks | `TestWriterAbort` |
| Format frozen by a known-answer test | `TestKnownAnswer` |
| Metadata encoding round trip and rejection of malformed input | `TestFileMetaRoundTrip`, `TestFileMetaRejectsMalformed`, `FuzzDecodeFileMeta` |
| Geometry arithmetic | `TestGeometry` |
| Production geometry (256 KiB frames, 16 MiB blocks; 4 MiB small ones) | `TestProductionGeometry`, `TestGeometry` |
| Concurrent reads and writes | `TestConcurrentReadsAndWrites` |
| Cancelled contexts | `TestCancelledContext` |
| Local KEK wrap/unwrap and tampering | `TestLocalWrapUnwrap` |
| Key ring: current, older and unknown KEKs | `TestRing` |
| KMS faults (outage, failures, latency) | `TestMockFaults`, `TestKMSOutage` |
| DEK cache: hits, expiry, size bound, outage tolerance | `TestDEKCache` |
| KEK rotation re-wraps without changing data | `TestRewrap` |
| KEK URIs (file, hex, variable) and the registry | `TestOpenURIs`, `TestRegistry` |
| Key slots (ADR-0044): each unlocker opens its own slot and no other; a stored table changed anywhere fails; a reseal; the MAC over recovery keys and passphrases; a recovery key's text and checksum | `TestSlotsOpen`, `TestSlotsTampered`, `TestSlotsReseal`, `TestSlotsMAC`, `TestRecoveryKeyText` |
| The keeper (ADR-0044): a first start with and without a key file and with `TD_KEK`, a start stopped part way, the slot rules, a pool's slots adopted (from before key slots; tampered, refused), a new master key made current and the old retired | `TestKeeperFresh`, `TestKeeperMigrates`, `TestKeeperInterrupted`, `TestKeeperSlots`, `TestKeeperAdopt`, `TestKeeperAdoptLegacy`, `TestKeeperAdoptTampered`, `TestKeeperRotation`, `TestKeeperRetiresLegacy` |
| Security levels (ADR-0049): each level refused while it would leave too few ways in, with its reason; above Automatic no key file, and after a restart each way in unlocks and nothing else does; the pool's copy holds only recovery keys and passphrases, and an import ignores a slot slipped into it; a slot added or the level lowered in the file refused at the next unlock; `TD_KEK` only at Automatic; a lost key file unlocked with a recovery key and replaced | `TestKeeperLevels`, `TestKeeperLevelTampered`, `TestKeeperLevelWithTDKEK`, `TestKeeperLostKeyFile` |
| A sealed value names the KEK that sealed it | `TestSealBytesAndStorelessEngine` |
| Private volumes (ADR-0045): a key sealed for one public key and bound to its AAD, opened by no other; a password's key pair; a key added to a ring and removed, the current one kept; the keeper's holders and the slot a secret opens; a file key wrapped by the KEK the context names; a service account's token read back as typed, and not taken for a recovery key (ADR-0046) | `TestSealFor`, `TestPasswordKey`, `TestRingWrapWithAndRemove`, `TestKeeperHolders`, `TestWithKEK`, `TestServiceTokenText` |
| Tang (ADR-0048): an advertisement's keys, their thumbprints as go-jose makes them, signatures by its own keys and no others; a changed payload, a foreign signer, no exchange key refused; a secret bound without the server and recovered through it, each request blinded afresh; another AAD, a changed binding, another server, a point off the curve, the server down refused; after a rotation the old binding recovered and the new keys signed by the old, refused once the old keys are deleted; against tangd itself | `TestTangAdv`, `TestTangAdvRefused`, `TestTangRecover`, `TestTangRotation`, `TestTangInterop` (`TD_TANG_URL`) |
| Blob round trip at every size boundary | `TestBlobRoundTrip` |
| Blob tampering: header, frames, order, truncation, extension | `TestBlobTamperDetected`, `FuzzOpenBlob` |
| Blob file helpers leave nothing on failure | `TestSealFileHelpers` |

### Cross-layer tests (`src/internal/e2e`): Layer 2 over the real Layer 1

| Scenario | Test |
| --- | --- |
| Files of every size and every range, through cache and redundancy | `TestFilesOverFullStack` |
| No plaintext in any provider object, cache file, database or snapshot | `TestNoPlaintextBelowLayer2` |
| Reads survive losing a provider | `TestReadsSurviveProviderLoss` |
| A corrupt shard: unverified range read caught by Layer 2, healed by Layer 1 | `TestCorruptShardCaughtAndHealed` |
| A provider replays an old block version | `TestProviderRollbackDetected` |
| Machine lost: import the pool, restore sealed metadata, read every file | `TestDisasterRecoveryAcrossLayers` |
| KEK rotation touches no stored data | `TestKEKRotationTouchesNoData` |
| Copy-on-write versions and block lifetime | `TestCopyOnWriteBlockLifetime` |
| Encrypted writes through a write-back cache during an outage | `TestWriteBackOutageWithEncryption` |
| Durability profiles chosen per file | `TestProfilesThroughLayer2` |
| A full pool surfaces as "no space" and leaves nothing behind | `TestPoolFullThroughLayer2` |
| Sparse files store nothing for holes | `TestSparseFilesOverStack` |
| Many files written and read concurrently | `TestConcurrentFilesOverStack` |
| Production geometry over the real stack | `TestProductionGeometryOverStack` |
| Random file operations with provider faults, against a model | `TestSoakFilesWithFaults` |
| Reads over slow providers: a large file faster than one block after another, small files from whole packs (ADR-0023) | `TestReadSpeedOverASlowProvider` |
