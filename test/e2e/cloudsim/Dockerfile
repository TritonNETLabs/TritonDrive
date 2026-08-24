# syntax=docker/dockerfile:1
#
# cloudsim, the bench's simulated cloud accounts. Build context: test/e2e.

ARG GO_VERSION=1.27

FROM golang:${GO_VERSION}-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cloudsim ./cloudsim
COPY cmd ./cmd
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -o /out/cloudsim ./cmd/cloudsim

FROM debian:bookworm-slim
COPY --from=build /out/cloudsim /usr/local/bin/cloudsim
# S3; the control API; Google, over TLS.
EXPOSE 9100 9101 443
HEALTHCHECK --interval=2s --timeout=3s --retries=30 CMD ["cloudsim", "healthcheck"]
ENTRYPOINT ["cloudsim"]
CMD ["serve"]
