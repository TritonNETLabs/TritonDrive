# ADR-0019: File content is not compressed

**Status:** Accepted — 2026-11-27

## Context

Compressing file content before encrypting it would store less and upload
less. Backup tools commonly do it. The project's priorities are security
first, then speed, so the question is whether compression costs either.

**What a provider sees today.** Encryption hides content, not size. Each
storage account sees the names of the objects it holds (random-looking block
ids), their sizes, and when they are written and read. Every full block is 4
MiB on the wire and every frame 256 KiB (ADR-0003), so all of a file's blocks
are the same size except its last, whose length follows from the file's
size. A provider can group the blocks written together and estimate how big
a file is, but learns nothing from the sizes of individual blocks. (Holes
are not stored, L2-R8, which shows that a 4 MiB stretch is all zeros.)

**What compression would add.** Compressed blocks vary in size with how
compressible their plaintext is, and every provider is shown those sizes:

- **Fingerprinting.** The sequence of block sizes is a signature of the
  content. A provider holding a copy of a known file -- a leaked document,
  an installer, a film -- could tell whether a pool stores it, where today
  it can only compare total sizes.
- **Content type.** Text, databases and disk images compress; photos,
  video, music and archives do not. Sizes would show which is which.
- **Recovering secrets.** When someone else can put their own bytes into a
  block that also holds a secret -- a log line, a database row, a mail --
  the compressed size shrinks when their bytes match part of the secret.
  Copy-on-write stores every changed block as a new object (L2-R7), so each
  write shows the provider a new size, and the secret can be recovered a
  piece at a time. The CRIME and BREACH attacks did this against HTTPS.

Padding compressed sizes up to fixed steps hides small differences but still
shows which step a block falls in, and gives back much of the space saved.
Compressing only when it helps does not hide anything either: whether a
block was stored compressed or raw is itself a signal.

**Speed.** Compression is extra CPU work on every write and every read.
zstd's fastest levels compress at roughly half a gigabyte per second per
core and decompress at about 1.5; local downloads now run at 1.0--1.4 GB/s
(ADR-0018), so decompressing would add real work to every read. It saves
time only when an upload link is the bottleneck *and* the data compresses.
Most of what fills a NAS -- photos, video, music, archives, Office documents
(zip files inside) -- is already compressed, so there it is cost without
gain.

**Format.** Fixed frames let Layer 2 find any byte by integer arithmetic,
which range reads (ADR-0007) and read-ahead (ADR-0018) rely on. Compressed
frames vary in size, so every block would need an index of where its frames
start, stored and authenticated, and read before any range. That is a new
format version and more code in the layer that holds the keys.

## Decision

**Layer 2 never compresses file content.** Blocks and frames keep their
fixed sizes, and a provider learns no more from sizes than it does today.

People who want space savings compress before storing: a zip, or a backup
tool's own compression. A provider then sees only the size of the archive,
which it would see anyway.

The pool's metadata snapshots stay gzip-compressed (ADR-0008). They hold
Layer 1's placement records, which contain no file content, and Layer 3's
namespace, which is sealed (L2-R10) before it is compressed; compression
reveals nothing about files there.

Compressing file content is revisited only through a new ADR. If it is ever
wanted, it should be a per-volume choice, off by default, that pads sizes,
documents what it reveals, and comes with a new file format version.

## Consequences

- Providers learn only what follows from file sizes and timing, as before.
- No CPU spent compressing; reads keep their arithmetic and their speed.
- Compressible data -- logs, databases, disk images, source code -- takes
  its full size in the pool and on the wire, where a compressing system
  would store and upload less.
- AGENTS.md lists this as a rule, so it is not added in passing.
