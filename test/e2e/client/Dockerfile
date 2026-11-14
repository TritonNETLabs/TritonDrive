# syntax=docker/dockerfile:1
#
# The bench's client: the programs a person's machine uses to reach a NAS,
# and Go, which runs the scenarios. It runs privileged, for kernel mounts
# and for connecting disks over NVMe/TCP (nvme-cli; ADR-0056).
# Build context: test/e2e.

ARG GO_VERSION=1.27

FROM golang:${GO_VERSION}-bookworm
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      cifs-utils smbclient \
      nfs-common nfs4-acl-tools \
      curl davfs2 \
      openssh-client sshpass \
      rclone awscli \
      fio attr jq rsync ca-certificates       nvme-cli e2fsprogs \
 && rm -rf /var/lib/apt/lists/*
# The k8s suite (ADR-0047): kind makes a Kubernetes cluster in Docker,
# through the engine's socket, with Docker's command line.
COPY --from=docker:29-cli /usr/local/bin/docker /usr/local/bin/docker
RUN go install sigs.k8s.io/kind@v0.33.0
WORKDIR /e2e
