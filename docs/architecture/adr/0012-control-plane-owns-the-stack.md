# ADR-0012: A control plane owns the layer stack; secrets are sealed by Layer 2

**Status:** Accepted — 2026-11-26. Amended by ADR-0066: the records reach
the accounts within seconds of each change, not only with each snapshot.

## Context

A NAS is configured by a person in a web application, not by editing a file:
accounts are signed into, the pool grows and shrinks, volumes and shares come
and go while clients are connected. Something has to hold that state, build
the layers from it, and change them without dropping open files. Provider
credentials (S3 secret keys, Google refresh tokens) must be stored somewhere
on the node.

## Decision

- `internal/server` is the control plane. Its SQLite `system.db` holds users
  (bcrypt), sessions (only a SHA-256 of each token), registered accounts,
  the pool record, shares and their access lists, and settings.
- **Secrets are sealed with `crypto.Engine.SealBytes`** under the node's KEK
  before they reach the database, so the database alone reveals no
  credentials. A storeless Layer 2 engine does this, so it works before a
  pool exists.
- **Layer 1 is swappable underneath a long-lived Layer 3.** The filesystem
  talks to a small `switchStore`; adding, draining or removing an account
  reassembles the Layer 1 stack from the accounts marked as pool members and
  swaps it in while block operations are briefly held. Open files, WebDAV
  requests and SFTP sessions continue. If the new stack cannot open, the
  previous one is reopened and the change is rolled back.
- Durability profiles are a fixed catalogue (single, mirror, mirror3, parity
  2+1, parity2 4+2). Layer 1 is given only those its failure domains can
  satisfy; volumes may use those, and an account cannot be drained below what
  the volumes need.
- Both `metadata.db` and `system.db` are sealed and attached to every pool
  metadata snapshot, so importing the pool on new hardware restores volumes,
  files, shares and share users.
- The web UI may only be used by administrators. Share users sign in to
  shares (WebDAV, SFTP) only.

## Consequences

- One process serves everything, with state in one directory: the container
  image stays a single static binary on distroless.
- The KEK protects both data and credentials; losing it loses both. The
  web application offers the key file for download as the recovery key.
- HTTP lives in `adapter/httpapi`; the control plane is plain Go and tested
  without a network.
