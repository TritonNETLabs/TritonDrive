# Container builds

`Dockerfile` is multi-stage, built from the repository root:

| Target | Contents | Used for |
| --- | --- | --- |
| `dev` | Go toolchain (with gcc, for `-race`), modules, sources | Tests and tooling, locally and in CI |
| `build` | Static binaries, `CGO_ENABLED=0` | Intermediate |
| `runtime` | `tritond` and `tritonctl` on distroless, about 11 MB | Deployment |

```bash
# Tests (what CI runs)
docker compose -f build/docker/compose.test.yaml run --rm test

# Runtime image
docker build -f build/docker/Dockerfile --target runtime -t tritondrive .
```

`compose.test.yaml` bind-mounts the repository into the `dev` image and keeps
the Go module and build caches in named volumes, so edits need no rebuild and
reruns are fast.

The cache directory, the placement database and the metadata database are
state: mount a volume at `/var/lib/tritondrive` in deployments.
