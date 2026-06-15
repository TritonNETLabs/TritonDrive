# ADR-0009: Block lifetime belongs to Layer 3

**Status:** Accepted — 2026-11-26. Point 3 amended by ADR-0022: small
blocks are packed by Layer 1.

## Context

Blocks are immutable and content-addressed, so one block can be referenced
many times: by several versions of a file after copy-on-write, and by
snapshots. Layer 1 cannot know who references a block; it stores bytes.

Two properties of Layer 1 make the reference bookkeeping above it
safety-critical:

- `Delete` is unconditional.
- `Put` of a block that already exists succeeds without writing anything.

So this interleaving loses data: Layer 3's garbage collector sees a block's
reference count reach zero; a writer, in the same moment, `Put`s identical
content (it exists, so nothing is written) and records a new reference; the
collector then calls `Delete`. The new reference now points at nothing.

A second Layer 3 concern shapes how it uses Layer 1: every block costs k+m
provider objects (3 for the standard 2+1 profile). A NAS holds many small
files; one block per file would mean 30,000 cloud objects for 10,000 small
files, far beyond what Google Drive's request quota allows at NAS speed.

## Decision

Layer 3 owns block lifetime, and must:

1. **Pin before `Put`, publish after.** Before writing a block, record a
   short-lived *pin* on its id (a lease with an expiry) in the metadata store.
   After `Put` succeeds, commit the file version that references the block and
   drop the pin. The collector never deletes a pinned block. This keeps the
   project-wide rule that metadata is written last: a crash leaves at most an
   expired pin, never a file pointing at a block that was not written.
2. **Serialise garbage collection against new pins on the same block.** The
   collector marks a block as being collected, in a transaction that fails if
   the block is pinned or referenced; a writer that finds the mark waits for
   the delete to finish and then writes the block afresh.
3. **Pack small files into shared blocks**, recording (block, offset, length)
   per file, and compact blocks whose live fraction falls low. Layer 1 already
   reads byte ranges of blocks.
4. **Snapshot its metadata through `Stack.Snapshot`**, capturing its own
   database first, so the namespace and the placements are restored together
   (ADR-0008).
5. **Reconcile after an import**: blocks Layer 1 knows (`Stack.ListBlocks`)
   but Layer 3 does not reference are deleted. Recovery by scanning can
   resurrect blocks whose deletion was in flight when the machine was lost.

## Consequences

- Layer 1 stays simple: no reference counts, no knowledge of files.
- Layer 3's metadata store becomes the authority on what data exists, and its
  tests must cover the collector-versus-writer race explicitly.
