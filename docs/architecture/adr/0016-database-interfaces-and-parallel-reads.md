# ADR-0016: Databases behind interfaces, with parallel reads

**Status:** Accepted — 2026-11-27. Amended by ADR-0039: a prepared
statement is still re-prepared when a parameter in a term its plan does not
look up by changes between 0 or 1 and another value, so hot queries keep
every parameter in a term the plan looks up by.

## Context

Speed is the feature that matters most in a file system, and every file
operation goes through a database: path lookups and listings in the
namespace (`metadata.db`), block placements in Layer 1 (`placements.db`),
sessions and share access in the control plane (`system.db`).

Each of those SQLite databases was opened with a single connection. That made
SQLITE_BUSY impossible, but it also meant one query at a time per database: a
directory listing waited behind another client's commit, including its
fsync, and Layer 1 read placements inside write transactions. The control
plane's SQL was spread over the server package, so nothing but SQLite could
ever stand behind it.

We want two things: calls that run in parallel now, and the option of a
server database (PostgreSQL or a distributed SQL database) if TritonDrive
grows into a large, multi-node file system later.

## Decision

**Parallel readers, one writer** (`sqlitedb`). Each database is one file in
WAL mode with two connection pools: several read-only connections (one per
CPU, 2 to 8), which read in parallel from consistent snapshots even while a
write is in progress; and one writer, because SQLite allows one writer at a
time. Write transactions begin `IMMEDIATE`, taking the lock up front, so they
never fail half-way upgrading a read lock (another process, such as
`tritond login-link`, waits on the busy timeout instead). `Read` and `Write`
run a function in a read or write transaction. Snapshots (`VACUUM INTO`) copy
from a read transaction, so writes carry on. Full syncing stays everywhere,
including the cache index, which is also the write-back journal.

**Statements are prepared once.** Profiling a single caller's lookups found
SQLite parsing the same SQL on every call: about a third of the CPU time.
Each pool keeps a cache of prepared statements, used by the read and write
helpers, so a query is parsed once per connection. Inside a transaction only
statements prepared ahead (`Prepare`, when a store opens) are used, because
preparing one there would need a second connection while the transaction
holds the first -- on the single writer, a deadlock. The hot transactional
reads are prepared ahead: the placement lookup of every block read, and the
session, user and grant lookups of every request and share sign-in.

**Memory-mapped I/O stays off.** It made reads up to 10% faster again, but
an I/O error on a mapped page crashes the process instead of failing the
query, and data directories can sit on network storage.

**Three stores behind interfaces, chosen by driver name** (`dbdriver`):

| Store | Interface | SQLite driver | Conformance suite |
| --- | --- | --- | --- |
| Control plane | `server/systemstore.Store` | `systemstore/sqlitesystem` | `systemstore/systemtest` |
| Namespace | `vfs/meta.Store` | `vfs/meta/sqlitemeta` | `vfs/meta/metatest` |
| Placements | `redundancy.DurablePlacementStore` | `redundancy.SQLitePlacements` | `redundancy/placementtest` |

- The system store is a unit of work: `View(fn)` runs in a read transaction,
  `Update(fn)` in a write transaction, with typed methods (users, sessions,
  accounts, the pool record, shares, settings, sign-in states). The rules
  (the last administrator, who may sign in) stay in package `server`; the
  store keeps records. Session checks, which every request makes, are views.
- Each driver also manages its locations (`dbdriver.Lifecycle`: exists,
  install a snapshot, set aside, remove), so the server and Layer 1 never
  touch database files themselves.
- A location is a string in the driver's terms: a file path for SQLite, a
  connection URL for a server database. `TD_DATABASE` names the driver
  (`sqlite`, the only one built in), `TD_DATABASE_URL` the server database.
- A driver is done when it passes its store's suite, which includes
  concurrent use: many writers and readers at once, checked for lost updates
  and torn reads.

**Snapshots are SQLite files whatever the driver.** The pool's metadata
snapshots (ADR-0008) carry the namespace, the placements and the system
records; every driver exports to, and installs or merges from, the SQLite
schema of its store. A pool snapshotted on one database imports on another,
and the format in the cloud does not change.

**No disk work under process-wide locks on the hot path.** The audit of the
read and write paths found one: cache eviction deleted the evicted block's
file and committed its index row while holding the cache's lock, so every
cache hit and miss waited behind it. Eviction now only updates the in-memory
index; a background worker deletes files and rows, each under that block's
own lock, skipping blocks admitted again meanwhile.

**Rules for driver authors.** Do not rely on a failed statement leaving the
transaction usable (PostgreSQL aborts it): check, then insert. Writes in a
view must fail. Updates must behave as if serialised -- `Apply` reads the
state it changes -- so a server database needs `SERIALIZABLE` or explicit row
locks.

## Consequences

Measured with the file layer's benchmarks (`vfs/bench_test.go`, blocks in
memory, Docker on 16 CPUs, median of three runs), before and after:

| Benchmark | 1 caller | 4 callers | 8 callers |
| --- | --- | --- | --- |
| Stat | 51 → 30 µs | 52 → 13 µs | 54 → 13 µs |
| List a directory | 126 → 92 µs | 104 → 29 µs | 104 → 36 µs |
| Stat while another caller writes | 1.25 ms → 62 µs | 396 → 13 µs | 218 → 13 µs |

- Reads are faster for a single caller, scale with callers, and no longer
  wait behind commits. (An earlier measurement without prepared statements
  showed a single caller 5–33% slower; repeated runs and CPU profiles put
  most of that down to noise, about ±15% between runs here, and the rest to
  parsing, which prepared statements removed.)
- Writes to one database are still one at a time; a commit is still a
  synced transaction. Small writes are bounded by the disk's sync rate:
  on this Docker disk a commit took about 4 ms or about 14 ms depending on
  the run, before and after alike, which swamps any difference between
  the versions.
- Snapshotting a server database means exporting it to a SQLite file, which
  costs time in proportion to its size.
- A large, multi-node file system needs more than a database driver: a
  namespace shared by every node, per-file locks shared between nodes (the
  file layer's are in-process), cache coherence between nodes, and a single
  node running maintenance (scrubs, repair, snapshots). These interfaces are
  where that work starts, not the whole of it.
