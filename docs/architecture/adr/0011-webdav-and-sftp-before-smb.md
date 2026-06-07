# ADR-0011: File shares start with WebDAV and SFTP; SMB and NFS come later

**Status:** Accepted — 2026-11-26. Amended by ADR-0020: SMB came through
Samba over a FUSE mount as planned; NFS is served by the daemon itself.

## Context

A NAS is expected to offer SMB (Windows, macOS) and NFS (Linux). Neither has
a mature server library in Go. Implementing SMB2/3 ourselves would be a large
security-sensitive project of its own.

## Decision

The first shares are **WebDAV** (`golang.org/x/net/webdav`) and **SFTP**
(`pkg/sftp` over `x/crypto/ssh`). Both are pure Go, run inside the single
daemon, and can be mounted as drives: Windows "Map network drive" and macOS
Finder "Connect to server" speak WebDAV; Linux has `davfs2` and `sshfs`; every
platform has SFTP clients.

SMB and NFS will come through a **FUSE adapter**: a volume mounted as a local
filesystem by the daemon, with Samba and an NFS server serving that mount.
That keeps the protocol implementations mature and outside our code.

## Consequences

- Windows' built-in WebDAV client requires HTTPS for Basic authentication
  unless a registry setting is changed; production deployments put a TLS
  terminator (or the daemon's own TLS, later) in front.
- The FUSE route needs a privileged container (`/dev/fuse`, `SYS_ADMIN`). It
  is a separate deployment mode, not a requirement for everyone.
