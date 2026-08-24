# syntax=docker/dockerfile:1
#
# The bench's client: the programs a person's machine uses to reach a NAS,
# and Go, which runs the scenarios. It runs privileged, for kernel mounts.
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
      fio attr jq rsync ca-certificates \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /e2e
