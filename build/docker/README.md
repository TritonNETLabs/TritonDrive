# Container builds

`Dockerfile` is multi-stage, built from the repository root:

| Target | Contents | Used for |
| --- | --- | --- |
| `dev` | Go toolchain (with gcc, for `-race`), modules, sources | Tests and tooling, locally and in CI |
| `shares` | Go toolchain, Samba (Debian 13's, as `runtime-smb`), smbclient and getfattr/setfattr; sources mounted | The FUSE and SMB tests, as root with `/dev/fuse` |
| `web` | Node 24; `npm ci` and the web application's production build | Intermediate |
| `build` | Static binaries, `CGO_ENABLED=0`, with the web build embedded | Intermediate |
| `runtime-smb` | `tritond` with Samba and tini on Debian 13, whose Samba needs no Python, running as root, about 310 MB (81 MB compressed); `TD_SMB=on` (ADR-0020); linux/amd64 and linux/arm64 | Deployment with SMB shares (tags ending in `-smb`) |
| `runtime` | `tritond` and `tritonctl` on distroless (nonroot), about 40 MB, health check included; linux/amd64 and linux/arm64. The last stage, so the default | Deployment |

The toolchain stages run on the build machine's platform and cross-compile,
so a multi-platform build of `runtime` needs no emulation; `runtime-smb`
installs Samba for each platform, which needs QEMU for arm64:

```bash
docker buildx build --platform linux/amd64,linux/arm64 \
  -f build/docker/Dockerfile --target runtime -t tritondrive .
```

CI publishes the image to Docker Hub from `master` and version tags, and
updates its page there from `dockerhub.md` with `dockerhub-page.sh`; see
[docs/operations/releasing.md](../../docs/operations/releasing.md).

```bash
# Go tests (what CI runs)
docker compose -f build/docker/compose.test.yaml run --rm test

# FUSE and SMB tests: root, /dev/fuse and CAP_SYS_ADMIN (also in CI)
docker compose -f build/docker/compose.test.yaml run --rm shares

# Web application: type-check, tests, build (also in CI)
docker compose -f build/docker/compose.test.yaml run --rm web

# Runtime images
docker build -f build/docker/Dockerfile --target runtime -t tritondrive .
docker build -f build/docker/Dockerfile --target runtime-smb -t tritondrive:smb .

# Run a node (builds the image): http://localhost:8080, SFTP on 2222
docker compose -f deployments/compose.yaml up -d --build
# ... with SMB on 445 and NFS on 2049
docker compose -f deployments/compose.yaml -f deployments/compose.smb.yaml up -d --build
```

The FUSE tests mount filesystems in the container. A test that leaves a
process holding a file in a mount whose server has gone can wedge the
container; `TestChildrenDoNotInheritTheDevice` guards the cause.

`compose.test.yaml` bind-mounts the repository and keeps the Go module and
build caches and `node_modules` in named volumes, so edits need no rebuild
and reruns are fast. The `web` service writes the build into
`src/internal/webui/dist`, so a following Go build embeds it.

All state — system, metadata and placement databases, the cache, the key
file and the SSH host key — lives in `/var/lib/tritondrive`: mount a volume
there in deployments (the compose file does).
