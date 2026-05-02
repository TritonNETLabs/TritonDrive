// Package meta is the transactional metadata store behind the VFS: volumes,
// the directory tree, each file's Layer 2 metadata, and the reference counts,
// pins and deferred deletions that manage block lifetime (ADR-0009).
//
// SQLite in WAL mode, behind this package so Postgres remains an option when
// a second node appears. The invariant that matters: block storage and
// metadata must never disagree about what exists. Orphaned blocks are
// recoverable garbage; a metadata pointer to a block that was never written is
// data loss. Blocks are pinned before they are stored, and referenced only
// once stored, in the same transaction that publishes the file version.
package meta
