# ADR-0002: Implement the daemon in Go

**Status:** Accepted — 2026-09-18

## Context

The system is a long-running, network-exposed daemon that maintains thousands
of concurrent HTTP requests against cloud APIs, performs erasure coding and
AEAD over every byte, and parses three untrusted wire protocols (S3, SFTP,
WebDAV).

C++ was the author's strongest language and was considered first.

## Decision

Go.

## Rationale

**The bottleneck is the network, not the CPU.** A cloud link delivers
10–100 MB/s. AES-GCM with AES-NI runs at 1.5–4 GB/s per core; Reed-Solomon
with SIMD exceeds 1 GB/s. Both are one to two orders of magnitude faster than
the pipe they feed, so raw language speed buys nothing that can be spent.

**The ecosystem for this exact problem is in Go.** `klauspost/reedsolomon`
(SIMD erasure coding, as used by MinIO), `pkg/sftp`, `x/net/webdav`,
`fclairamb/ftpserverlib`, official Google Drive and AWS SDKs, `coreos/go-oidc`.
In C++ there is no production S3 server library, SFTP *server* support is weak,
and there is no Google Drive SDK — all of which would have to be written.

**Memory safety on untrusted parsers.** A buffer overflow in a SigV4 header
parser on a daemon holding other people's data is a different class of
incident from a logic bug. The protocol surface is the highest-risk code in
the system and belongs in a memory-safe language.

**Goroutines fit the workload.** "Thousands of in-flight requests to flaky
cloud APIs" is what the concurrency model was designed for.

## Alternatives

**Rust** — viable and safe, with adequate libraries (`reed-solomon-simd`,
`object_store`, `russh`, `s3s`). Rejected for development velocity: async Rust
and lifetimes would meaningfully slow a first large project, and no official
Drive SDK exists. Reconsider if single-digit-millisecond p99 latency or
constrained hardware ever becomes a requirement.

**C++** — rejected. Estimated to double or triple calendar time for the same
feature set, in exchange for performance the network makes unusable, while
increasing the severity of the likely bug classes.

## Consequences

- GC pauses exist but are irrelevant for an I/O-bound proxy.
- The web application stays TypeScript/React and is unaffected.
- An S3 *server* must still be written by hand; no drop-in library exists.
