# TritonDrive — guide for contributors and AI coding agents

Read this first. It is the project's working memory: what the system is, how
it is built and tested, the rules that are not negotiable, and where the
reasoning behind past decisions lives. Keep it current when any of that
changes.

## What TritonDrive is

A NAS whose disks are cloud storage accounts. A **pool** spreads encrypted,
erasure-coded blocks across many accounts (several Google Drives, S3, R2, B2,
…) so that no provider can read the data and losing an account loses nothing.
**Volumes**, directories and files live on the pool and are served over
ordinary NAS protocols.

| NAS concept | TritonDrive | Where |
| --- | --- | --- |
| Disks | Cloud accounts | L1a `blockstore/backend` |
| RAID / storage pool | Redundancy profiles, placement, repair | L1b `blockstore/redundancy`, pool format in `blockstore/pool` |
| SSD cache | Local cache of ciphertext | L1c `blockstore/cache` |
| Encryption | Framed AEAD, per-file keys | L2 `crypto` |
| Volumes, directories, files, snapshots | Namespace and metadata | L3a `vfs` |
| SMB / NFS / S3 / SFTP / WebDAV shares | Protocol adapters | L3b `adapter` |
| Management UI | Web app | L4 `web/` |

## Status

- **Layer 1 (the pool) is complete**: `docs/architecture/layer1.md`,
  requirements R1–R14. Only the mock provider exists; real provider drivers
  (Google Drive, S3) are not written.
- **Layer 2 (encryption) is complete**: `docs/architecture/layer2.md`,
  requirements L2-R1–R11, with a scenario-to-test matrix. Only local and
  mock KEKs exist; cloud KMS drivers are not written.
- Layers 3–4 are not started. Build order is bottom-up: L3 (VFS) next, after
  designing volumes, the SMB/NFS route and a fuller `vfs.FS`.
- Known design work above Layer 1 (from the NAS gap analysis, Nov 2026):
  - **Volumes** are not yet designed: intended as top-level L3 namespaces, each
    with a durability profile, quota and snapshot schedule.
  - **SMB and NFS** are needed for a NAS. Intended route: a FUSE adapter with
    Samba / an NFS server on top (no mature SMB server library in Go).
  - **`vfs.FS` is too thin** for NAS protocols: needs chmod/chown/chtimes,
    truncate, fsync, statfs, symlinks, xattrs, byte-range locks.
  - **Small files** must be packed into shared blocks by L3 (ADR-0009).

## Building and testing

Everything runs in Docker; no local Go is needed. From the repository root:

```bash
docker compose -f build/docker/compose.test.yaml run --rm test           # what CI runs
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -race -count=1 -v ./src/internal/blockstore/...                 # Layer 1 only
```

CI (`.github/workflows/ci.yml`) runs the same command plus a runtime image
build. `test/README.md` maps every test package to what it proves.

Tooling notes:

- Go ≥ 1.26 (the image uses 1.27). Dependencies: `klauspost/reedsolomon`,
  `modernc.org/sqlite` (pure Go: keep the daemon cgo-free and static).
- Sources must stay LF (`.gitattributes`); gofmt runs in CI.
- `.gitignore` starts with the Visual Studio template, which ignores folders
  like `log/`, `debug/`, `out/` and `bin/` anywhere. The block at its end
  re-includes those names under `src/` and `test/` so Go packages are never
  silently dropped; keep it when editing the file. Check with
  `git check-ignore -v <path>`.
- On Windows, run docker from WSL or Git Bash. In Git Bash prefix with
  `MSYS_NO_PATHCONV=1` when passing container paths. Windows PowerShell 5.1
  mangles nested quotes in `sh -c '...'` arguments.
- Before declaring a change done: run the full suite, and for concurrency
  changes stress it (`-race -count=10 -cpu=1,2,8`). A flaky test is a bug.
- Tests that span layers live in `src/internal/e2e`. Every new scenario in a
  layer spec gets a named test, listed in that spec's matrix.
- Experiments that modify code (mutation testing, scratch builds) must run on
  a copy against a **read-only** mount of the repository
  (`docker run -v <repo>:/src:ro ...`), never in the bind-mounted checkout.
  A script that edits files must stop on the first error (`set -eu`).

## Rules that are not negotiable

1. **Each layer talks only to the one directly below it.** Adapters never
   reach past the VFS; nothing above Layer 1 touches a backend.
2. **Nothing below Layer 2 ever holds plaintext.** The cache holds ciphertext
   (ADR-0004). `e2e.TestNoPlaintextBelowLayer2` checks it.
3. **Blocks are immutable and content-addressed.** Never add an operation that
   changes a block's bytes in place.
4. **Metadata is written last.** Data first, then the record that points at
   it; a crash may leave garbage, never a dangling pointer.
5. **Layer 1 never touches objects outside its pool prefix** `td/<pool-id>/`.
6. **Failure domains are configuration**; placement never puts two shards of
   a stripe in one domain.
7. **Every BlockStore runs `blockstoretest.Run`; every provider driver runs
   `backendtest.Run`.** New implementations do not merge without them.
8. Significant decisions get an ADR in `docs/architecture/adr/` (immutable;
   supersede rather than edit).
9. **Never seal two different plaintexts under the same key and nonce.**
   Every block write draws a fresh salt (ADR-0010); never derive a block key
   without one. The known-answer test freezes the construction.

## Where knowledge lives

| Question | Read |
| --- | --- |
| How the layers fit | `docs/architecture/README.md` and `layers.svg` |
| What Layer 1 must do and how | `docs/architecture/layer1.md` |
| What Layer 2 must do, its threat model, which test covers each scenario | `docs/architecture/layer2.md` |
| Why a decision was made | `docs/architecture/adr/` |
| What happened in past working sessions | `docs/history/` |
| How to run things | `README.md`, `test/README.md`, `build/docker/README.md` |
| Config shape | `configs/tritond.example.hcl` |

## Working agreements with the maintainer

- Present a plan for multi-part work with real design choices before coding,
  unless asked to go ahead.
- Everything must run in Docker and in GitHub Actions.
- Provider integrations are plugins: one package implementing
  `backend.Backend`, registered by name (ADR-0006).
- At the end of a substantial session, add a dated record to `docs/history/`
  and update this file if status or rules changed.
