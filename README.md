# TritonDrive

An encrypted, redundant storage gateway. It spreads erasure-coded, encrypted
blocks across multiple cloud accounts — Google Drive, S3, R2, B2 — and presents
them back as ordinary storage over S3, SFTP, WebDAV and HTTP.

Two properties drive the design:

- **The provider learns nothing.** Data is encrypted before it leaves the
  process. A fully exposed Google Drive account yields bytes indistinguishable
  from random.
- **Losing a provider is not losing data.** Blocks are erasure-coded across
  independent failure domains, and a repair worker rebuilds missing shards.

> **Status: Layer 1, the storage pool, is complete** against its
> requirements ([layer1.md](docs/architecture/layer1.md)): replication and
> Reed-Solomon profiles, capacity-aware placement across failure domains,
> repair, light and deep scrubs, drain, rebalance, profile migration, a
> self-describing pool format that can be imported on new hardware from the
> cloud alone, and a local cache with write-back. It is tested against a mock
> cloud provider. Real provider drivers (Google Drive, S3) and Layers 2–4 are
> not written yet; `tritond` starts, prints its version and exits non-zero.

## Layout

```
build/       Container and packaging inputs
configs/     Example configuration (real configs are gitignored)
deployments/ Compose and orchestration manifests
docs/        Architecture, decision records, operations
scripts/     Developer scripts (POSIX sh)
src/         Go module sources
  cmd/         tritond (daemon), tritonctl (admin CLI)
  internal/    The layers -- see docs/architecture/README.md
test/        Integration and end-to-end tests
web/         Layer 4 web application
```

`src/internal/` mirrors the layer model one-to-one:

```
blockstore/          L1   durable, immutable, content-addressed blocks
  backend/           L1a  provider interface + registry; drivers:
    memory/                 mock provider with fault injection (implemented)
    gdrive/ s3/             real providers (not yet)
  redundancy/        L1b  replication / erasure coding, placement, repair,
                          capacity, drain / rebalance / migrate, recovery
  cache/             L1c  local disk cache
  pool/                   superblock and metadata snapshots in the cloud
  stack/                  pool lifecycle: create, open, import, maintenance
crypto/              L2   framed AEAD, per-file data keys
  keys/                   KEK handling via KMS
vfs/                 L3a  namespace, metadata, copy-on-write, locking
  meta/                   transactional metadata store
adapter/             L3b  protocol front ends
  s3/ sftp/ webdav/ httpapi/
auth/ config/ observability/   cross-cutting
```

## Getting started

Everything runs in Docker; no local Go toolchain is needed. From the
repository root:

```bash
docker compose -f build/docker/compose.test.yaml run --rm test
```

That runs what CI runs: gofmt check, `go vet`, and every unit test with the
race detector. See [test/README.md](test/README.md) for running a subset.

With Go 1.26+ and make installed locally, the same targets work directly:

```bash
make help     # list targets
make check    # gofmt check, vet, unit tests
make test-l1  # Layer 1 tests only, verbose
make build    # build into ./bin
```

## Documentation

- [AGENTS.md](AGENTS.md) — start here: project guide for people and AI tools
- [Architecture](docs/architecture/README.md) — layers, contracts, build order
- [Layer 1 specification](docs/architecture/layer1.md) — the storage pool's
  requirements and design
- [Decision records](docs/architecture/adr/) — why Go, why two granularities,
  why the cache holds ciphertext, where placement lives, how providers plug
  in, who verifies range reads, the pool format, who owns block lifetime
- [Session history](docs/history/) — what was decided in each working session
- [Operations](docs/operations/README.md) — to be written

## Build order

Bottom up. The milestone that proves the foundation is **write a file, destroy
a backend, read it back byte-identical** — before a line of S3 or SFTP is
written. The adapters are the easy part; the block store and the VFS are where
this succeeds or fails.

That milestone now passes at the block level:
`TestMilestoneDestroyABackend` in `src/internal/blockstore/stack` writes
blocks, destroys a provider account, reads everything back byte-identical
with an empty cache, then rebuilds full redundancy and survives losing a
second account.

## License

MIT. See [LICENSE](LICENSE).
