# syntax=docker/dockerfile:1
#
# TritonDrive -- one Dockerfile, three uses:
#
#   dev      Go toolchain + sources. Tests and tooling run here (gcc is
#            present, so the race detector works).
#   build    Static binaries, no cgo.
#   runtime  The daemon alone on distroless: tens of megabytes, no shell.
#
# Build context is the repository root:
#   docker build -f build/docker/Dockerfile --target runtime -t tritondrive .

ARG GO_VERSION=1.27

FROM golang:${GO_VERSION}-bookworm AS dev
WORKDIR /src
ENV GOFLAGS=-buildvcs=false
# Dependencies in their own layer, so editing sources does not re-download.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
CMD ["make", "check"]

FROM dev AS build
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/ ./src/cmd/...

FROM gcr.io/distroless/static-debian12:nonroot AS runtime
COPY --from=build /out/tritond /out/tritonctl /usr/local/bin/
# Cache directory, placement database and metadata are state: mount a volume.
VOLUME ["/var/lib/tritondrive"]
ENTRYPOINT ["/usr/local/bin/tritond"]
