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

> **Status: a working NAS.** All four layers are implemented and tested
> against their specifications. Register Google Drive, S3-compatible and
> local-folder accounts and see their space; combine them into a pool;
> create volumes with mirror or parity redundancy; share folders with users
> over WebDAV (map a network drive) and SFTP; browse files in the web
> application; import the whole pool on a new machine from the cloud and the
> recovery key. Layer 1 ([layer1.md](docs/architecture/layer1.md)) is the
> pool: placement, repair, scrubs, drain, import. Layer 2
> ([layer2.md](docs/architecture/layer2.md)) is encryption. Layer 3
> ([layer3.md](docs/architecture/layer3.md)) is volumes, files and shares.
> Layer 4 ([layer4.md](docs/architecture/layer4.md)) is the server and web
> application. Not yet: SMB and NFS shares (ADR-0011), volume snapshots,
> cloud KMS drivers.

## Quick start

```bash
docker compose -f deployments/compose.yaml up -d --build
```

Open <http://localhost:8080>, create the administrator, then follow
*Getting started*: add cloud accounts, create the pool, create a volume,
share a folder. [docs/operations](docs/operations/README.md) covers HTTPS,
Google sign-in, the recovery key and moving to new hardware.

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
    memory/                 mock provider with fault injection
    gdrive/ s3/ folder/     Google Drive, S3-compatible, local directory
  redundancy/        L1b  replication / erasure coding, placement, repair,
                          capacity, drain / rebalance / migrate, recovery
  cache/             L1c  local disk cache
  pool/                   superblock and metadata snapshots in the cloud
  stack/                  pool lifecycle: create, open, import, maintenance
crypto/              L2   framed AEAD, per-file data keys, copy-on-write,
                          sealed blobs
  keys/                   KEKs: key ring, local key, mock KMS, registry
vfs/                 L3a  volumes, directories, files, copy-on-write, quotas
  meta/                   transactional namespace database, block lifetime
adapter/             L3b  file shares and the API
  webdav/ sftp/           shares
  httpapi/                the web application's JSON API
server/              L4   control plane: users, accounts, pool lifecycle,
                          shares, maintenance
webui/               L4   the embedded web application (built from web/)
sqlitedb/ keylock/        shared helpers
auth/ config/ observability/   cross-cutting (placeholders)
e2e/                      tests spanning layers (no production code)
```

The web application is React + TypeScript in `web/`; `tritond` embeds its
build.

## Getting started

Everything runs in Docker; no local Go toolchain is needed. From the
repository root:

```bash
docker compose -f build/docker/compose.test.yaml run --rm test
```

That runs what CI runs: gofmt check, `go vet`, and every unit test with the
race detector. The web application's tests and build run the same way:

```bash
docker compose -f build/docker/compose.test.yaml run --rm web
```

See [test/README.md](test/README.md) for running a subset.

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
- [Layer 2 specification](docs/architecture/layer2.md) — encryption: design,
  threat model and the scenario-to-test matrix
- [Layer 3 specification](docs/architecture/layer3.md) — volumes, files,
  block lifetime, WebDAV and SFTP shares
- [Layer 4 specification](docs/architecture/layer4.md) — the control plane,
  API, web application and redundancy profiles
- [Decision records](docs/architecture/adr/) — why Go, why two granularities,
  why the cache holds ciphertext, where placement lives, how providers plug
  in, who verifies range reads, the pool format, who owns block lifetime,
  per-block keys, WebDAV and SFTP before SMB, the control plane, delayed
  block deletion, provider accounts and Google sign-in
- [Session history](docs/history/) — what was decided in each working session
- [Operations](docs/operations/README.md) — running, setting up and
  recovering a node

## Build order

Bottom up. The milestone that proves the foundation is **write a file, destroy
a backend, read it back byte-identical** — before a line of S3 or SFTP is
written. The adapters are the easy part; the block store and the VFS are where
this succeeds or fails.

That milestone passes at the block level:
`TestMilestoneDestroyABackend` in `src/internal/blockstore/stack` writes
blocks, destroys a provider account, reads everything back byte-identical
with an empty cache, then rebuilds full redundancy and survives losing a
second account. At the system level, `TestNASEndToEnd` in `src/cmd/tritond`
sets a node up through its API and moves files through WebDAV and SFTP
across a restart.

## License

MIT. See [LICENSE](LICENSE).
