// Package meta is the transactional metadata store behind the VFS.
//
// It holds the namespace, per-file block lists, placement records and
// durability profiles. Start on SQLite in WAL mode: it is fully transactional
// and removes an operational dependency. Keep every query behind this package
// so Postgres remains an option when a second node appears.
//
// The invariant that matters: block storage and metadata must never disagree
// about what exists. Orphaned blocks are recoverable garbage; a metadata
// pointer to a block that was never written is data loss. Write metadata last,
// and let a sweeper reclaim orphans.
package meta
