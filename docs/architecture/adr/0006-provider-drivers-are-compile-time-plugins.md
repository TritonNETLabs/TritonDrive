# ADR-0006: Storage providers plug in through a compile-time registry

**Status:** Accepted — 2026-11-26

## Context

Layer 1 must treat every storage provider the same way, so that adding one —
Google Drive, S3-compatible stores, OneDrive, a local disk — never touches the
redundancy or cache code. That calls for a generic provider interface and a
plugin-style way to add implementations.

Go offers three ways to do plugins:

1. The standard `plugin` package: shared objects loaded at runtime.
2. Out-of-process plugins over RPC, such as `hashicorp/go-plugin`.
3. A registry that drivers join at compile time, as `database/sql` drivers do.

## Decision

Option 3. `backend.Backend` is the generic interface. A driver is one package
that implements it and calls `backend.Register("<provider>", factory)` from
`init`. Configuration names the provider; `backend.Open` looks it up. The
daemon links the drivers it ships with blank imports.

Every driver must pass `backendtest.Run`, the contract suite. The `memory`
driver — the mock provider used to test everything above it — is registered
the same way, so the plugin path itself is under test.

## Rationale

- **`plugin` is fragile.** Linux and macOS only, cgo required, and the plugin
  must be built with exactly the same toolchain and dependency versions as the
  host. It would also stop the daemon being a static binary on distroless.
- **Out-of-process plugins cost too much here.** Every shard would cross a
  process boundary and be serialised twice, for an isolation benefit that
  matters little: drivers are our own code, not third-party extensions.
- **A registry gives the useful part of plugins** — adding a provider is
  one new package, with no change anywhere else — while staying type-safe,
  static and easy to test.

## Consequences

- Adding a provider means rebuilding the daemon. Revisit if third parties ever
  need to ship drivers separately; the interface would stay the same and only
  the loading mechanism would change.
- Driver-specific settings arrive as a string map, validated by the driver's
  factory, which must name the bad key in its error.
