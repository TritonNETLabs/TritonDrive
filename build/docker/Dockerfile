# syntax=docker/dockerfile:1
#
# TritonDrive -- one Dockerfile, four uses:
#
#   dev      Go toolchain + sources. Tests and tooling run here (gcc is
#            present, so the race detector works).
#   web      Node toolchain: builds the web application (Layer 4).
#   build    Static binaries, no cgo, with the web application embedded.
#   runtime  The daemon alone on distroless: tens of megabytes, no shell.
#
# Build context is the repository root:
#   docker build -f build/docker/Dockerfile --target runtime -t tritondrive .

ARG GO_VERSION=1.27
ARG NODE_VERSION=24

# The toolchain stages run on the build machine's own platform and
# cross-compile, so a multi-platform build (linux/amd64 + linux/arm64) needs
# no emulation: Go is static and pure Go, and the web build is
# platform-independent. Only the runtime stage is per-platform.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS dev
WORKDIR /src
ENV GOFLAGS=-buildvcs=false
# Dependencies in their own layer, so editing sources does not re-download.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
CMD ["make", "check"]

FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-bookworm-slim AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN mkdir -p ../src/internal/webui/dist && npm run build

FROM dev AS build
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH
COPY --from=web /src/src/internal/webui/dist/ ./src/internal/webui/dist/
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/ ./src/cmd/... \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot AS runtime
COPY --from=build /out/tritond /out/tritonctl /usr/local/bin/
# All state -- system, metadata and placement databases, the cache, the
# encryption key and the SSH host key -- lives here: mount a volume.
COPY --from=build --chown=65532:65532 /out/data /var/lib/tritondrive
ENV TD_DATA_DIR=/var/lib/tritondrive
VOLUME ["/var/lib/tritondrive"]
# Web application, API and WebDAV; SFTP.
EXPOSE 8080 2222
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s CMD ["/usr/local/bin/tritond", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/tritond"]
