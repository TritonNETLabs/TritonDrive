# Tests

## Running them

Everything runs in Docker, the same way locally and in CI
(`.github/workflows/ci.yml`). From the repository root:

```bash
# Everything CI runs: gofmt check, go vet, all unit tests with -race
docker compose -f build/docker/compose.test.yaml run --rm test

# Layer 1 only, verbose
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -race -count=1 -v ./src/internal/blockstore/...

# One test or a pattern
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -race -count=1 -v -run Milestone ./src/internal/blockstore/stack/

# Coverage per package
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -count=1 -cover ./src/internal/blockstore/...

# Fuzz the Reed-Solomon codec for 30 seconds
docker compose -f build/docker/compose.test.yaml run --rm test \
  go test -run '^$' -fuzz FuzzRSRoundTrip -fuzztime 30s ./src/internal/blockstore/redundancy/
```

The first run builds the image and downloads modules (a minute or two); after
that the source is bind-mounted and caches live in Docker volumes, so reruns
take seconds. With make available, `make docker-test` is the first command.

With a local Go 1.26+ toolchain the `go test` commands work directly. On
Windows, `-race` needs cgo and a C compiler, so drop it there or use Docker.

## Layer 1 test map

| Package | What it proves |
| --- | --- |
| `blockstore` | Block ids, range arithmetic, the profile context. |
| `blockstore/blockstoretest` | The contract suite every BlockStore runs: round trips, idempotency, rejection of bad input, ranges, deletes, cancellation, concurrency. |
| `backend` | The provider registry, and the retry wrapper: backoff, jitter, retry-after hints, no replayed listings. |
| `backend/backendtest` | The contract suite every provider driver must pass. |
| `backend/memory` | The mock provider passes the contract (directly, through the registry and through the retry wrapper), and each fault it can inject, including capacity and foreign usage, behaves as documented. |
| `redundancy` | Profile validation; self-describing shard names; every erasure combination up to parity; placement across failure domains, weighted by free space, honouring quotas and provider limits, "no space" when full; degraded and failed writes; reads surviving every loss pattern; corruption detection; range reads fetching only what they need; repair, light/deep/resumable/rate-limited scrub; orphan sweeping that never touches another pool; drain, rebalance, migrate; status and free-space arithmetic; rebuilding placements from a listing, including corrupt shards found by search; SQLite placement persistence and snapshots. |
| `pool` | Superblocks survive lost and corrupt copies and need a majority to write; metadata snapshots restore through an offline backend and a rotten chunk; failed snapshots clean up; pool discovery. |
| `internal/ratelimit` | The token bucket used to pace scrubs. |
| `cache` | Hits, misses, verification and refetch of damaged copies, segmented-LRU eviction and scan resistance, write-through, write-back with backpressure and retries, delete racing an upload, crash recovery from the index and files. |
| `stack` | The whole pool through the provider registry, including the project milestone (**write, destroy a backend, read back byte-identical**, then restore full redundancy) and **import on new hardware from the cloud alone**: with and without a snapshot, with a provider lost, with two pools on the same accounts. Plus create/open rules, snapshot retention, the maintenance runner doing every task, a full pool, drain-then-remove, write-back through an outage and restart, and a randomised soak with injected faults. |

## Integration tests

Tests needing real infrastructure -- MinIO via testcontainers-go, a real SFTP
client, a real S3 client -- go in this tree, build-tagged `integration` so the
unit run stays fast and hermetic. Run them with `make test-integration`. A real
provider driver's integration test runs `backendtest.Run` against it.
