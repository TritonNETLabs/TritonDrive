# syntax=docker/dockerfile:1
#
# TritonDrive -- one Dockerfile, eight uses:
#
#   dev          Go toolchain + sources. Tests and tooling run here (gcc is
#                present, so the race detector works).
#   shares       Go toolchain + Samba, for the FUSE and SMB tests.
#   disks        Go toolchain + nvme-cli, for the NVMe/TCP tests with
#                Linux's own client.
#   web          Node toolchain: builds the web application (Layer 4).
#   build        Static binaries, no cgo, with the web application embedded.
#   runtime-smb  The daemon with Samba, for SMB shares (ADR-0020): runs as
#                root with /dev/fuse and CAP_SYS_ADMIN.
#   csi          The CSI driver for Kubernetes (ADR-0047), with the NFS
#                client's mount helper: deployments/kubernetes runs it.
#   runtime      The daemon alone on distroless: tens of megabytes, no
#                shell, no root. The default target.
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

# shares: the Go toolchain plus Samba, for the FUSE and SMB tests. They
# mount a filesystem and run smbd, so they run as root with /dev/fuse and
# CAP_SYS_ADMIN (compose.test.yaml, service "shares"). Sources are mounted.
# attr brings getfattr and setfattr, for the extended attribute tests;
# python3-impacket an SMB client that takes byte-range locks, for the lock
# tests (ADR-0028); nfs4-acl-tools reads and sets ACLs through Linux's NFSv4
# client (ADR-0031). Debian 13 and the same Samba packages as runtime-smb,
# so the tests run the Samba that ships.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-trixie AS shares
RUN apt-get update \
 && apt-get install -y --no-install-recommends samba samba-vfs-glusterfs smbclient attr python3-impacket nfs4-acl-tools \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
ENV GOFLAGS=-buildvcs=false

# disks: the Go toolchain plus nvme-cli and e2fsprogs, for the NVMe/TCP
# tests with Linux's own client (ADR-0056). They connect disks through the
# kernel, so they run privileged, with the nvme-tcp module loaded in the
# host's kernel (compose.test.yaml, service "disks"). Sources are mounted.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-trixie AS disks
RUN apt-get update  && apt-get install -y --no-install-recommends nvme-cli e2fsprogs util-linux  && rm -rf /var/lib/apt/lists/*
WORKDIR /src
ENV GOFLAGS=-buildvcs=false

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

# The daemon with Samba (ADR-0020). It mounts the shares with FUSE and runs
# smbd as each SMB user's own account, so it runs as root and needs
# /dev/fuse and CAP_SYS_ADMIN: deployments/compose.smb.yaml shows how. tini
# reaps the processes Samba leaves behind. Keep /run/tritondrive on a
# tmpfs: Samba's password file lives there. Debian 13's Samba file server
# comes without Python, which only Samba's administration tools need: the
# image is about a quarter smaller than on Debian 12. Its samba package has
# the VFS modules the shares use -- shadow_copy2 shows volume snapshots as
# Windows' Previous Versions (ADR-0021) -- but glusterfs_fuse, which finds
# names in another case (ADR-0033), is in samba-vfs-glusterfs.
# ca-certificates is the public CAs, which distroless has and Debian slim
# hasn't: without them every HTTPS call fails -- the clouds, the identity
# provider, alerts.
FROM debian:trixie-slim AS runtime-smb
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates samba samba-vfs-glusterfs tini \
 && rm -rf /var/lib/apt/lists/* /etc/samba/smb.conf
COPY --from=build /out/tritond /out/tritonctl /usr/local/bin/
COPY --from=build /out/data /var/lib/tritondrive
ENV TD_DATA_DIR=/var/lib/tritondrive TD_SMB=on
VOLUME ["/var/lib/tritondrive"]
# Web application, API and WebDAV; SFTP; SMB; NFS (when TD_NFS_LISTEN=:2049),
# its lock manager over UDP too, and the port mapper that finds it.
EXPOSE 8080 2222 9000 445 2049 2049/udp 111 111/udp
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s CMD ["/usr/local/bin/tritond", "healthcheck"]
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/tritond"]

# The CSI driver (ADR-0047), a Go module of its own. It mounts shares with
# mount.nfs, from nfs-common, in the node's mount namespace: its pod runs
# privileged. Build it with
#   docker build -f build/docker/Dockerfile --target csi -t tritondrive-csi .
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS csi-build
WORKDIR /src/src/cmd/tritondrive-csi
ENV GOFLAGS=-buildvcs=false
COPY src/cmd/tritondrive-csi/go.mod src/cmd/tritondrive-csi/go.sum ./
RUN go mod download
COPY src/cmd/tritondrive-csi/ ./
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" -o /out/tritondrive-csi .

FROM debian:trixie-slim AS csi
RUN apt-get update \
 && apt-get install -y --no-install-recommends nfs-common \
 && rm -rf /var/lib/apt/lists/*
COPY --from=csi-build /out/tritondrive-csi /usr/local/bin/
ENTRYPOINT ["/usr/local/bin/tritondrive-csi"]

FROM gcr.io/distroless/static-debian12:nonroot AS runtime
COPY --from=build /out/tritond /out/tritonctl /usr/local/bin/
# All state -- system, metadata and placement databases, the cache, the
# encryption key and the SSH host key -- lives here: mount a volume.
COPY --from=build --chown=65532:65532 /out/data /var/lib/tritondrive
ENV TD_DATA_DIR=/var/lib/tritondrive
VOLUME ["/var/lib/tritondrive"]
# Web application, API and WebDAV; SFTP.
EXPOSE 8080 2222 9000
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s CMD ["/usr/local/bin/tritond", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/tritond"]
