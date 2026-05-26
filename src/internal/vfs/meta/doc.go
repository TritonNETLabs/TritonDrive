// Package meta is the transactional metadata store behind the VFS: volumes,
// the directory tree, each file's Layer 2 metadata, and the reference counts,
// pins and deferred deletions that manage block lifetime (ADR-0009).
//
// Store is an interface with drivers chosen by name (ADR-0016). SQLite
// (package sqlitemeta) is built in and the default; another database is a
// new driver that passes the conformance suite in package metatest. The
// invariant every driver must keep: block storage and metadata never
// disagree about what exists. Orphaned blocks are recoverable garbage; a
// metadata pointer to a block that was never written is data loss. Blocks
// are pinned before they are stored, and referenced only once stored, in
// the same transaction that publishes the file version.
package meta
