# Container builds

`Dockerfile` is multi-stage, built from the repository root:

| Target | Contents | Used for |
| --- | --- | --- |
| `dev` | Go toolchain (with gcc, for `-race`), modules, sources | Tests and tooling, locally and in CI |
| `web` | Node 24; `npm ci` and the web application's production build | Intermediate |
| `build` | Static binaries, `CGO_ENABLED=0`, with the web build embedded | Intermediate |
| `runtime` | `tritond` and `tritonctl` on distroless (nonroot), about 33 MB, health check included; linux/amd64 and linux/arm64 | Deployment |

The toolchain stages run on the build machine's platform and cross-compile,
so a multi-platform build needs no emulation:

```bash
docker buildx build --platform linux/amd64,linux/arm64 \
  -f build/docker/Dockerfile --target runtime -t tritondrive .
```

CI publishes the image to Docker Hub from `master` and version tags; see
[docs/operations/releasing.md](../../docs/operations/releasing.md).

```bash
# Go tests (what CI runs)
docker compose -f build/docker/compose.test.yaml run --rm test

# Web application: type-check, tests, build (also in CI)
docker compose -f build/docker/compose.test.yaml run --rm web

# Runtime image
docker build -f build/docker/Dockerfile --target runtime -t tritondrive .

# Run a node (builds the image): http://localhost:8080, SFTP on 2222
docker compose -f deployments/compose.yaml up -d --build
```

`compose.test.yaml` bind-mounts the repository and keeps the Go module and
build caches and `node_modules` in named volumes, so edits need no rebuild
and reruns are fast. The `web` service writes the build into
`src/internal/webui/dist`, so a following Go build embeds it.

All state — system, metadata and placement databases, the cache, the key
file and the SSH host key — lives in `/var/lib/tritondrive`: mount a volume
there in deployments (the compose file does).
